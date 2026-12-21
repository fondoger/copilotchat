package localproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

func TestToolDiscoveryThroughGateway(t *testing.T) {
	for _, native := range []bool{false, true} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%v/stream=%v", native, streaming), func(t *testing.T) {
				calls := make(chan provider.RawRequest, 3)
				step := 0
				_, base := fixture(t, &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
					calls <- r
					src := parsed(t, string(r.Body))
					tools := array(src["tools"])
					nameKey := "name"
					if native && step > 0 {
						tools = append(tools, array(obj(array(obj(array(src["input"])[2])["tools"])[0])["tools"])...)
					}
					if step == 0 && len(tools) != 1 || step > 0 && len(tools) != 3 {
						t.Errorf("unexpected loaded tools: %s", r.Body)
					}
					var item object
					args := object{"query": "customer"}
					name := text(obj(tools[0])[nameKey])
					callID := "search1"
					if step > 0 {
						args = object{"customer": "42"}
						name = text(obj(tools[1])[nameKey])
						callID = "lookup1"
					}
					if native {
						if r.Endpoint != "/responses" {
							t.Errorf("wrong native endpoint: %s", r.Endpoint)
						}
						encoded, _ := json.Marshal(args)
						item = object{"type": "function_call", "id": "fc_" + callID, "call_id": callID, "name": name, "arguments": string(encoded), "status": "completed"}
						if step > 0 {
							item["namespace"] = "crm"
						}
					} else {
						if r.Endpoint != "/v1/messages" {
							t.Errorf("wrong bridge endpoint: %s", r.Endpoint)
						}
						item = object{"type": "tool_use", "id": callID, "name": name, "input": args}
					}
					if native && step == 0 {
						item = object{"type": "tool_search_call", "execution": "client", "id": "tsc_" + callID, "call_id": callID, "arguments": args, "status": "completed"}
					}
					step++
					result := object{"id": "r", "object": "response", "status": "completed", "output": []any{item}}
					if !native {
						result = object{"id": "r", "type": "message", "role": "assistant", "content": []any{item}, "stop_reason": "tool_use", "usage": object{}}
					}
					data, _ := json.Marshal(result)
					contentType := "application/json"
					if streaming {
						contentType = "text/event-stream"
						events := []object{}
						if native {
							initial := cloneToolObject(item)
							initial["arguments"], initial["status"] = "", "in_progress"
							events = []object{
								{"type": "response.output_item.added", "output_index": 0, "item": initial},
								{"type": "response.function_call_arguments.delta", "item_id": item["id"], "output_index": 0, "delta": item["arguments"]},
								{"type": "response.function_call_arguments.done", "item_id": item["id"], "output_index": 0, "arguments": item["arguments"]},
								{"type": "response.output_item.done", "output_index": 0, "item": item},
								{"type": "response.completed", "response": result},
							}
						} else {
							encoded, _ := json.Marshal(args)
							initial := cloneToolObject(item)
							initial["input"] = object{}
							events = []object{
								{"type": "message_start", "message": object{"id": "r", "type": "message", "role": "assistant", "content": []any{}, "usage": object{}}},
								{"type": "content_block_start", "index": 0, "content_block": initial},
								{"type": "content_block_delta", "index": 0, "delta": object{"type": "input_json_delta", "partial_json": string(encoded)}},
								{"type": "content_block_stop", "index": 0},
								{"type": "message_delta", "delta": object{"stop_reason": "tool_use"}, "usage": object{}},
								{"type": "message_stop"},
							}
						}
						var stream strings.Builder
						for _, e := range events {
							b, _ := json.Marshal(e)
							stream.WriteString(sse(string(b)))
						}
						data = []byte(stream.String())
					}
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
				}})
				model := "claude-fixture"
				if native {
					model = "gpt-fixture"
				}
				history := []any{object{"role": "user", "content": "Find a customer"}}
				body := object{"model": model, "input": history, "stream": streaming, "tools": []any{discoveryTool()}}
				exchange := func() object {
					data, _ := json.Marshal(body)
					res := send(t, "POST", base+"/responses", string(data), map[string]string{"Authorization": "Bearer fixture-key"})
					reply, _ := io.ReadAll(res.Body)
					if res.StatusCode != 200 {
						t.Fatal(res.Status, string(reply))
					}
					if !streaming {
						return parsed(t, string(reply))
					}
					var terminal object
					if err := readResponseEvents(strings.NewReader(string(reply)), func(e object) error {
						if e["type"] == "response.completed" {
							terminal = obj(e["response"])
						}
						if e["type"] == "error" || e["type"] == "response.failed" {
							t.Fatal(e)
						}
						return nil
					}); err != nil || terminal == nil {
						t.Fatal(err, string(reply))
					}
					return terminal
				}
				first := exchange()
				<-calls
				search := obj(array(first["output"])[0])
				if search["type"] != "tool_search_call" || obj(search["arguments"])["query"] != "customer" {
					t.Fatal(first)
				}
				history = append(history, array(first["output"])...)
				history = append(history, object{"type": "tool_search_output", "execution": "client", "call_id": "search1", "tools": discoveredTools()})
				body["input"] = history
				second := exchange()
				request := <-calls
				if !request.AgentInitiated {
					t.Fatal("search results lost continuation classification")
				}
				lookup := obj(array(second["output"])[0])
				if lookup["type"] != "function_call" || lookup["namespace"] != "crm" || lookup["name"] != "lookup" {
					t.Fatal(second)
				}
				history = append(history, array(second["output"])...)
				history = append(history, object{"type": "function_call_output", "call_id": "lookup1", "output": "found"})
				body["input"] = history
				exchange()
				<-calls
			})
		}
	}
}

func TestToolDiscoveryAuxiliaryHistoryAndNativeMessages(t *testing.T) {
	calls := make(chan provider.RawRequest, 3)
	_, base := fixture(t, &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
		calls <- r
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"input_tokens":5}`))}, nil
	}})
	headers := map[string]string{"Authorization": "Bearer fixture-key", "Anthropic-Beta": "advanced-tool-use-2025-11-20"}
	for _, endpoint := range []string{"/responses/compact", "/responses/input_tokens"} {
		body := object{"model": "gpt-fixture", "input": searchHistory()}
		res := send(t, "POST", base+endpoint, string(encodedDiscovery(t, body)), headers)
		data, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 {
			t.Fatal(res.Status, string(data))
		}
		req := <-calls
		src := parsed(t, string(req.Body))
		if req.Endpoint != endpoint || src["tools"] != nil || obj(array(src["input"])[1])["type"] != "tool_search_call" {
			t.Fatal(req.Endpoint, string(req.Body))
		}
	}
	native := `{"model":"claude-fixture","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"s","content":[{"type":"tool_reference","tool_name":"read"}]}]}],"tools":[{"name":"read","input_schema":{"type":"object"},"defer_loading":true}]}`
	res := send(t, "POST", base+"/v1/messages", native, headers)
	io.Copy(io.Discard, res.Body)
	req := <-calls
	if string(req.Body) != native || req.Header.Get("Anthropic-Beta") != headers["Anthropic-Beta"] {
		t.Fatal("native Messages discovery was rewritten", string(req.Body))
	}
}

func TestCustomToolLoweringThroughGateway(t *testing.T) {
	patch := "*** Begin Patch\n*** Add File: note.txt\n+hi\n*** End Patch"
	applyPatchTool := object{
		"type":        "custom",
		"name":        "apply_patch",
		"description": "The `apply_patch` tool can be used to edit files.",
		"format":      object{"type": "grammar", "syntax": "lark", "definition": "start: /.+/"},
	}
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", streaming), func(t *testing.T) {
			calls := make(chan provider.RawRequest, 4)
			step := 0
			s := New("fixture-key")
			s.Update(map[string]Target{"p1": {Client: &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
				calls <- r
				if r.Endpoint == "/responses/input_tokens" {
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"input_tokens":12}`))}, nil
				}
				src := parsed(t, string(r.Body))
				if text(src["model"]) == "gpt-5.4" || text(src["model"]) == "gpt-4.1" {
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"r","object":"response","status":"completed","output":[]}`))}, nil
				}
				var item object
				if step == 0 {
					encoded, _ := json.Marshal(object{"input": patch})
					item = object{"type": "function_call", "id": "fc_patch", "call_id": "call_p1", "name": "apply_patch", "arguments": string(encoded), "status": "completed"}
				} else {
					item = object{"type": "message", "id": "msg_1", "role": "assistant", "status": "completed", "content": []any{object{"type": "output_text", "text": "done"}}}
				}
				step++
				result := object{"id": "resp_1", "object": "response", "status": "completed", "output": []any{item}}
				data, _ := json.Marshal(result)
				contentType := "application/json"
				if streaming {
					contentType = "text/event-stream"
					var events []object
					if item["type"] == "function_call" {
						initial := cloneToolObject(item)
						initial["arguments"], initial["status"] = "", "in_progress"
						events = []object{
							{"type": "response.output_item.added", "output_index": 0, "item": initial},
							{"type": "response.function_call_arguments.delta", "item_id": item["id"], "output_index": 0, "delta": item["arguments"]},
							{"type": "response.function_call_arguments.done", "item_id": item["id"], "output_index": 0, "arguments": item["arguments"]},
							{"type": "response.output_item.done", "output_index": 0, "item": item},
							{"type": "response.completed", "response": result},
						}
					} else {
						events = []object{
							{"type": "response.output_item.done", "output_index": 0, "item": item},
							{"type": "response.completed", "response": result},
						}
					}
					var stream strings.Builder
					for _, e := range events {
						b, _ := json.Marshal(e)
						stream.WriteString(sse(string(b)))
					}
					data = []byte(stream.String())
				}
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
			}}}}, map[string]Profile{"fixture": {ID: "fixture-id", Models: []Model{
				{ProviderID: "p1", ID: "grok-4.7", Model: provider.Model{ID: "grok-4.7", Endpoint: "/responses", Tools: true}},
				{ProviderID: "p1", ID: "gpt-4.1", Model: provider.Model{ID: "gpt-4.1", Endpoint: "/responses", Tools: true}},
				{ProviderID: "p1", ID: "gpt-5.4", Model: provider.Model{ID: "gpt-5.4", Endpoint: "/responses", Tools: true}},
			}}})
			if err := s.Start(0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			base := "http://" + s.Address() + "/fixture"
			headers := map[string]string{"Authorization": "Bearer fixture-key"}

			history := []any{object{"role": "user", "content": "Add note.txt"}}
			exchange := func(model string) object {
				data, _ := json.Marshal(object{"model": model, "input": history, "stream": streaming, "tools": []any{applyPatchTool}})
				res := send(t, "POST", base+"/responses", string(data), headers)
				reply, _ := io.ReadAll(res.Body)
				if res.StatusCode != 200 {
					t.Fatal(res.Status, string(reply))
				}
				if !streaming {
					return parsed(t, string(reply))
				}
				var terminal object
				if err := readResponseEvents(strings.NewReader(string(reply)), func(e object) error {
					if e["type"] == "response.completed" {
						terminal = obj(e["response"])
					}
					if e["type"] == "error" || e["type"] == "response.failed" {
						t.Fatal(e)
					}
					return nil
				}); err != nil || terminal == nil {
					t.Fatal(err, string(reply))
				}
				return terminal
			}

			// Turn 1: non-GPT Responses lowers custom apply_patch -> function and restores custom_tool_call.
			first := exchange("grok-4.7")
			req1 := <-calls
			sent1 := parsed(t, string(req1.Body))
			if got := obj(array(sent1["tools"])[0]); got["type"] != "function" || got["name"] != "apply_patch" || got["format"] != nil {
				t.Fatal("custom tool was not lowered for non-GPT Responses", sent1["tools"])
			}
			callItem := obj(array(first["output"])[0])
			if callItem["type"] != "custom_tool_call" || callItem["call_id"] != "call_p1" || callItem["name"] != "apply_patch" || callItem["input"] != patch {
				t.Fatal("custom_tool_call was not restored", first)
			}

			// Turn 2: custom_tool_call + custom_tool_call_output history is lowered to function_call + function_call_output.
			history = append(history, callItem, object{"type": "custom_tool_call_output", "call_id": "call_p1", "name": "apply_patch", "output": "Success"})
			exchange("grok-4.7")
			req2 := <-calls
			if !req2.AgentInitiated {
				t.Fatal("custom_tool_call_output lost continuation classification")
			}
			sent2 := parsed(t, string(req2.Body))
			in2 := array(sent2["input"])
			if obj(in2[1])["type"] != "function_call" || obj(in2[2])["type"] != "function_call_output" || obj(in2[2])["name"] != nil {
				t.Fatal("custom history was not lowered", in2)
			}

			// Auxiliary /responses/input_tokens also lowers custom history for non-GPT Responses.
			auxBody, _ := json.Marshal(object{"model": "grok-4.7", "input": history})
			auxRes := send(t, "POST", base+"/responses/input_tokens", string(auxBody), headers)
			if auxRes.StatusCode != 200 {
				t.Fatal(auxRes.Status)
			}
			auxReq := <-calls
			auxIn := array(parsed(t, string(auxReq.Body))["input"])
			if obj(auxIn[1])["type"] != "function_call" || obj(auxIn[2])["type"] != "function_call_output" {
				t.Fatal("auxiliary endpoint did not lower custom history", auxIn)
			}

			// GPT-5+ native Responses passes custom tools through untouched; legacy GPT-4 lowers them.
			if !streaming {
				exchange("gpt-5.4")
				gptReq := <-calls
				gptTool := obj(array(parsed(t, string(gptReq.Body))["tools"])[0])
				if gptTool["type"] != "custom" || gptTool["format"] == nil {
					t.Fatal("GPT-5+ native custom tool was unexpectedly lowered", gptTool)
				}
				exchange("gpt-4.1")
				legacyReq := <-calls
				legacyTool := obj(array(parsed(t, string(legacyReq.Body))["tools"])[0])
				if legacyTool["type"] != "function" || legacyTool["format"] != nil {
					t.Fatal("legacy GPT-4 custom tool was not lowered", legacyTool)
				}
			}
		})
	}
}
