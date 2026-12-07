package localproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fondoger/copilotchat/internal/provider"
)

func parsed(t *testing.T, s string) object {
	t.Helper()
	o, err := decodeObject([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestMessagesRequestConversionPreservesToolsAndImages(t *testing.T) {
	body := `{"model":"public/model","stream":true,"system":[{"type":"text","text":"first","cache_control":{"type":"ephemeral"}},{"type":"text","text":"second"}],"messages":[{"role":"user","content":[{"type":"text","text":"read"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},{"type":"document","source":{"type":"url","url":"https://example.com/file.pdf"}}]},{"role":"assistant","content":[{"type":"text","text":"checking"},{"type":"tool_use","id":"call_1","name":"read","input":{"number":9007199254740993}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"result"},{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]}]}],"tools":[{"name":"read","description":"Read file","input_schema":{"type":"object","properties":{"number":{"type":"integer"}},"required":[]}}],"tool_choice":{"type":"any","disable_parallel_tool_use":true},"max_tokens":1,"output_config":{"effort":"max","format":{"type":"json_schema","schema":{"type":"object","properties":{}}}}}`
	encoded, stream, err := messagesToResponses([]byte(body), provider.Model{ID: "gpt-6.1-sol", Reasoning: true, ThinkingEfforts: []string{"low", "medium", "high", "xhigh"}})
	if err != nil || !stream {
		t.Fatal(err)
	}
	o := parsed(t, string(encoded))
	if text(o["model"]) != "gpt-6.1-sol" || number(o["max_output_tokens"]) != 16 || text(obj(o["reasoning"])["effort"]) != "xhigh" || o["store"] != false {
		t.Fatal(string(encoded))
	}
	input := array(o["input"])
	wantSystem := parsed(t, `{"role":"developer","content":[{"type":"input_text","text":"first\n\nsecond"}]}`)
	if _, hasInstructions := o["instructions"]; hasInstructions || len(input) != 5 || !reflect.DeepEqual(input[0], wantSystem) ||
		obj(o["prompt_cache_options"])["mode"] != "implicit" || strings.Contains(string(encoded), "prompt_cache_breakpoint") {
		t.Fatal(string(encoded))
	}
	parts := array(obj(input[1])["content"])
	if text(obj(parts[1])["image_url"]) != "data:image/png;base64,AAAA" || text(obj(parts[2])["file_url"]) != "https://example.com/file.pdf" {
		t.Fatal(parts)
	}
	if text(obj(input[3])["call_id"]) != "call_1" || text(obj(input[3])["arguments"]) != `{"number":9007199254740993}` {
		t.Fatal(input)
	}
	output := array(obj(input[4])["output"])
	if len(output) != 2 || text(obj(output[1])["type"]) != "input_image" {
		t.Fatal(output)
	}
	tool := obj(array(o["tools"])[0])
	if tool["strict"] != false || len(array(obj(tool["parameters"])["required"])) != 0 || o["parallel_tool_calls"] != false || o["tool_choice"] != "required" {
		t.Fatal(string(encoded))
	}
	if strings.Contains(string(encoded), "cache_control") || text(obj(obj(o["text"])["format"])["type"]) != "json_schema" {
		t.Fatal(string(encoded))
	}
}

const responsesReply = `{"id":"resp_fixture","status":"completed","output":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"Consider"}],"encrypted_content":"opaque-reasoning"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{\"number\":9007199254740993}"}],"usage":{"input_tokens":1000,"output_tokens":50,"input_tokens_details":{"cached_tokens":800}}}`

func TestResponsesReplyAndReasoningRoundTrip(t *testing.T) {
	response := parsed(t, responsesReply)
	message, err := responsesToMessage(response, "github-copilot/gpt-6.1-sol", nil)
	if err != nil {
		t.Fatal(err)
	}
	content := array(message["content"])
	if message["model"] != "github-copilot/gpt-6.1-sol" || message["stop_reason"] != "tool_use" || len(content) != 3 {
		t.Fatal(message)
	}
	u := obj(message["usage"])
	if u["input_tokens"] != 200 || u["cache_read_input_tokens"] != 800 || u["output_tokens"] != 50 {
		t.Fatal(u)
	}
	next, _ := json.Marshal(object{"model": "public", "messages": []any{object{"role": "assistant", "content": content}, object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "call_1", "content": "done"}}}}})
	encoded, _, err := messagesToResponses(next, provider.Model{ID: "gpt-6.1-sol"})
	if err != nil {
		t.Fatal(err)
	}
	input := array(parsed(t, string(encoded))["input"])
	if !reflect.DeepEqual(obj(input[0]), obj(array(response["output"])[0])) {
		t.Fatal("encrypted reasoning changed", string(encoded))
	}
	if text(obj(input[2])["call_id"]) != "call_1" || text(obj(input[2])["arguments"]) != `{"number":9007199254740993}` || text(obj(input[3])["output"]) != "done" {
		t.Fatal(string(encoded))
	}
}

func TestMessagesRequestConversionPreservesTurnInstructions(t *testing.T) {
	// Claude Code sends environment text and per-turn effort as system messages
	// inside messages, including empty messages that only carry output_config.
	body := `{"system":"Stable instructions","output_config":{"effort":"high"},"messages":[
		{"role":"user","content":"Read the file"},
		{"role":"system","content":[{"type":"text","text":"# Environment","cache_control":{"type":"ephemeral"}}],"output_config":{"effort":"high"}},
		{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"File contents"}]},
		{"role":"system","content":"Remember the instructions"},
		{"role":"developer","content":[{"type":"text","text":"Be concise"}]},
		{"role":"system","content":[],"output_config":{"effort":"low"}},
		{"role":"system","content":[{"type":"text","text":""}]}
	]}`
	model := provider.Model{ID: "mai-code-2-flash", ThinkingEfforts: []string{"low", "medium", "high"}}
	encoded, _, err := messagesToResponses([]byte(body), model)
	if err != nil {
		t.Fatal(err)
	}
	got := parsed(t, string(encoded))
	want := parsed(t, `{"input":[
		{"role":"developer","content":[{"type":"input_text","text":"Stable instructions"}]},
		{"role":"user","content":[{"type":"input_text","text":"Read the file"}]},
		{"role":"system","content":[{"type":"input_text","text":"# Environment"}]},
		{"type":"function_call","call_id":"c1","name":"read","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"File contents"},
		{"role":"system","content":[{"type":"input_text","text":"Remember the instructions"}]},
		{"role":"developer","content":[{"type":"input_text","text":"Be concise"}]}
	]}`)
	if _, hasInstructions := got["instructions"]; hasInstructions || !reflect.DeepEqual(got["input"], want["input"]) || text(obj(got["reasoning"])["effort"]) != "low" {
		t.Fatal(string(encoded))
	}
	if strings.Contains(string(encoded), "output_config") || strings.Contains(string(encoded), "cache_control") {
		t.Fatal("Anthropic-only fields sent to Responses", string(encoded))
	}

	// Keep new instructions in place rather than invalidating the cached prefix.
	src := parsed(t, body)
	src["messages"] = append(array(src["messages"]), object{"role": "system", "content": "Next turn context"})
	next, _ := json.Marshal(src)
	encoded, _, err = messagesToResponses(next, model)
	if err != nil {
		t.Fatal(err)
	}
	nextGot := parsed(t, string(encoded))
	if nextInput := array(nextGot["input"]); len(nextInput) != len(array(got["input"]))+1 || !reflect.DeepEqual(nextInput[:len(nextInput)-1], got["input"]) {
		t.Fatal("per-turn instructions changed the previous prompt prefix", string(encoded))
	}
	src["system"] = "Updated instructions"
	updated, _, err := messagesToResponses(encodedDiscovery(t, src), model)
	if err != nil {
		t.Fatal(err)
	}
	updatedInput := array(parsed(t, string(updated))["input"])
	wantSystem := parsed(t, `{"role":"developer","content":[{"type":"input_text","text":"Updated instructions"}]}`)
	if len(updatedInput) == 0 || !reflect.DeepEqual(updatedInput[0], wantSystem) || !reflect.DeepEqual(updatedInput[1:], array(nextGot["input"])[1:]) {
		t.Fatal("updating the top-level system changed more than the first input item", string(updated))
	}
	encoded, _, err = messagesToResponses(next, provider.Model{ID: model.ID})
	if err != nil || parsed(t, string(encoded))["reasoning"] != nil {
		t.Fatal("effort enabled reasoning on a model without advertised efforts", err, string(encoded))
	}
}

func TestMessagesRequestOmitsEmptyTopLevelSystem(t *testing.T) {
	for _, system := range []string{`""`, `[]`, `[{"type":"text","text":""}]`} {
		encoded, _, err := messagesToResponses([]byte(`{"system":`+system+`,"messages":[{"role":"user","content":"hi"}]}`), provider.Model{ID: "test"})
		if err != nil {
			t.Fatal(err)
		}
		o := parsed(t, string(encoded))
		if _, hasInstructions := o["instructions"]; hasInstructions || !reflect.DeepEqual(o["input"], parsed(t, `{"input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`)["input"]) {
			t.Fatal(string(encoded))
		}
	}
}

func TestMessagesRequestRejectsInvalidRolesAndInstructionContent(t *testing.T) {
	for _, message := range []string{
		`null`,
		`{"content":"missing role"}`,
		`{"role":"tool","content":"wrong protocol"}`,
		`{"role":"unknown","content":"bad"}`,
		`{"role":"system","content":[{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]}`,
		`{"role":"developer","content":[{"type":"tool_result","tool_use_id":"c1","content":"bad"}]}`,
	} {
		_, _, err := messagesToResponses([]byte(`{"messages":[{"role":"user","content":"hi"},`+message+`]}`), provider.Model{ID: "test"})
		if err == nil || !strings.Contains(err.Error(), "messages[1]") {
			t.Fatalf("invalid message %s: want indexed validation error, got %v", message, err)
		}
	}
}

func TestClaudeCodeTurnSystemMessagesThroughGateway(t *testing.T) {
	for _, endpoint := range []string{"/responses", "/v1/messages"} {
		t.Run(endpoint, func(t *testing.T) {
			calls := make(chan provider.RawRequest, 4)
			client := &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
				calls <- r
				res := response(responsesReply)
				res.Header.Set("Content-Type", "application/json")
				return res, nil
			}}
			s := New("fixture-key")
			s.Update(map[string]Target{"p1": {Client: client}}, map[string]Profile{"fixture": {ID: "fixture-id", Models: []Model{
				{ProviderID: "p1", ID: "github-copilot/mai-code-2-flash", Model: provider.Model{ID: "mai-code-2-flash", Endpoint: endpoint}},
			}}})
			if err := s.Start(0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			base := "http://" + s.Address() + "/fixture/v1/messages"
			headers := map[string]string{"X-Api-Key": "fixture-key", "X-Claude-Code-Session-Id": "fixture-session"}
			var conversation string
			for _, test := range []struct {
				messages string
				agent    bool
			}{
				{`{"role":"user","content":"Hi"},{"role":"system","content":[{"type":"text","text":"# Environment"}]}`, false},
				{`{"role":"user","content":"Hi"},{"role":"system","content":[],"output_config":{"effort":"low"}}`, false},
				{`{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"result"}]},{"role":"system","content":"Reminder"}`, true},
				{`{"role":"user","content":"Hi"},{"role":"developer","content":"Reminder"}`, false},
			} {
				res := send(t, "POST", base, `{"model":"github-copilot/mai-code-2-flash","system":"Stable instructions","messages":[`+test.messages+`]}`, headers)
				data, _ := io.ReadAll(res.Body)
				if res.StatusCode != 200 {
					t.Fatal(res.Status, string(data))
				}
				call := <-calls
				if call.Endpoint != endpoint || call.AgentInitiated != test.agent || call.ConversationID == "" || (conversation != "" && call.ConversationID != conversation) {
					t.Fatalf("wrong routing/session/initiator: endpoint=%s agent=%v conversation=%s", call.Endpoint, call.AgentInitiated, call.ConversationID)
				}
				conversation = call.ConversationID
				upstream := parsed(t, string(call.Body))
				if upstream["model"] != "mai-code-2-flash" {
					t.Fatal("public model prefix reached upstream", upstream["model"])
				}
				if endpoint == "/v1/messages" && (upstream["system"] != "Stable instructions" || upstream["messages"] == nil || upstream["input"] != nil || upstream["instructions"] != nil) {
					t.Fatal("native Messages unexpectedly converted")
				}
			}
		})
	}
}

func TestClaudeCompactionCacheMarkersThroughGateway(t *testing.T) {
	for _, endpoint := range []string{"/responses", "/v1/messages"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", endpoint, stream), func(t *testing.T) {
				calls := make(chan provider.RawRequest, 1)
				client := &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
					calls <- r
					res := response(`{"id":"summary","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Conversation summary"}]}],"usage":{}}`)
					res.Header.Set("Content-Type", "application/json")
					return res, nil
				}}
				_, base := fixture(t, client)
				model := "gpt-fixture"
				if endpoint == "/v1/messages" {
					model = "claude-fixture"
				}
				messages := []any{}
				for i := 0; i < 413; i++ {
					role := "user"
					if i%2 == 1 {
						role = "assistant"
					}
					messages = append(messages, object{"role": role, "content": fmt.Sprintf("History %d", i)})
				}
				marker := object{"type": "ephemeral"}
				reasoning := object{"type": "reasoning", "id": "rs_history", "encrypted_content": "opaque-history"}
				messages = append(messages,
					object{"role": "assistant", "content": []any{
						object{"type": "thinking", "thinking": "History reasoning", "signature": reasoningSignature(reasoning)},
						object{"type": "text", "text": "Reading the file"},
						object{"type": "tool_use", "id": "last_call", "name": "read", "input": object{"cache_control": "keep"}, "cache_control": marker},
					}},
					object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "last_call", "content": "File contents"}}},
					object{"role": "user", "content": "Summarize this conversation"},
				)
				src := object{"model": model, "stream": stream, "messages": messages,
					"system": []any{object{"type": "text", "text": "Summarize the full history", "cache_control": marker}},
					"tools":  []any{object{"name": "read", "input_schema": object{"type": "object"}}},
				}
				body := encodedDiscovery(t, src)
				res := send(t, "POST", base+"/v1/messages?beta=true", string(body), map[string]string{
					"X-Api-Key": "fixture-key", "X-Claude-Code-Session-Id": "compact-session",
				})
				data, err := io.ReadAll(res.Body)
				if err != nil || res.StatusCode != 200 || !strings.Contains(string(data), "Conversation summary") {
					t.Fatal("compaction request failed", res.Status, string(data), err)
				}
				raw := <-calls
				if raw.Endpoint != endpoint {
					t.Fatal("wrong upstream endpoint", raw.Endpoint)
				}
				if endpoint == "/v1/messages" {
					if string(raw.Body) != string(body) {
						t.Fatal("native Messages cache markers changed", string(raw.Body))
					}
					return
				}
				got := parsed(t, string(raw.Body))
				input := array(got["input"])
				wantSystem := parsed(t, `{"role":"developer","content":[{"type":"input_text","text":"Summarize the full history"}]}`)
				if len(input) != 419 || !reflect.DeepEqual(input[0], wantSystem) {
					t.Fatal("unexpected compaction system prefix or input length", len(input))
				}
				tail := input[len(input)-5:]
				if !reflect.DeepEqual(obj(tail[0]), reasoning) ||
					obj(tail[1])["role"] != "assistant" || obj(array(obj(tail[1])["content"])[0])["text"] != "Reading the file" ||
					obj(tail[2])["call_id"] != "last_call" || obj(tail[2])["arguments"] != `{"cache_control":"keep"}` ||
					obj(tail[3])["output"] != "File contents" || obj(array(obj(tail[4])["content"])[0])["text"] != "Summarize this conversation" {
					t.Fatal("compaction history, reasoning or tool arguments changed", string(raw.Body))
				}
				if !reflect.DeepEqual(got["prompt_cache_options"], object{"mode": "implicit"}) || strings.Contains(string(raw.Body), "prompt_cache_breakpoint") {
					t.Fatal("ordinary compaction used explicit cache boundaries", string(raw.Body))
				}
			})
		}
	}
}

func sse(values ...string) string {
	var out strings.Builder
	for _, value := range values {
		fmt.Fprintf(&out, "data: %s\n\n", value)
	}
	return out.String()
}

func TestResponsesStreamAndJSONFallback(t *testing.T) {
	upstream := sse(
		`{"type":"response.created","response":{"id":"resp_fixture"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1"}}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"delta":"Consider"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","content":[]}}`,
		`{"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"Hel"}`,
		`{"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"lo"}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"{\"number\":"}`,
		`{"type":"response.function_call_arguments.delta","output_index":2,"delta":"9007199254740993}"}`,
		`{"type":"response.completed","response":`+responsesReply+`}`,
	)
	for _, jsonFallback := range []bool{false, true} {
		t.Run(fmt.Sprint(jsonFallback), func(t *testing.T) {
			res := response(upstream)
			if jsonFallback {
				res.Header.Set("Content-Type", "application/json")
				res.Body = io.NopCloser(strings.NewReader(responsesReply))
			}
			w := httptest.NewRecorder()
			writeMessagesResponse(w, res, "github-copilot/gpt-6.1-sol", true, nil)
			var events []object
			if err := readResponseEvents(strings.NewReader(w.Body.String()), func(e object) error { events = append(events, e); return nil }); err != nil {
				t.Fatal(err)
			}
			texts := map[int]string{}
			starts, stops := 0, 0
			reason := ""
			signature := ""
			for _, e := range events {
				switch text(e["type"]) {
				case "content_block_start":
					starts++
				case "content_block_stop":
					stops++
				case "error":
					t.Fatal(e)
				case "content_block_delta":
					d := obj(e["delta"])
					texts[number(e["index"])] += text(d["text"]) + text(d["thinking"]) + text(d["partial_json"])
					signature += text(d["signature"])
				case "message_delta":
					reason = text(obj(e["delta"])["stop_reason"])
					u := obj(e["usage"])
					if number(u["input_tokens"]) != 200 || number(u["cache_read_input_tokens"]) != 800 {
						t.Fatal(u)
					}
				}
			}
			if starts != 3 || stops != 3 || reason != "tool_use" || text(events[len(events)-1]["type"]) != "message_stop" {
				t.Fatal(w.Body.String())
			}
			if texts[0] != "Consider" || texts[1] != "Hello" || texts[2] != `{"number":9007199254740993}` || !strings.HasPrefix(signature, reasoningSignaturePrefix) {
				t.Fatal(texts, signature)
			}
		})
	}
}

func TestResponsesFailuresAreNotSuccessfulEmptyReplies(t *testing.T) {
	for _, body := range []string{
		sse(`{"type":"response.output_text.delta","output_index":0,"delta":"partial"}`),
		sse(`{"type":"response.failed","response":{"status":"failed","error":{"message":"quota exceeded"}}}`),
		sse(`{"type":"error","message":"broken"}`),
		"data: broken\n\n",
		sse(`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[]}}`),
		sse(`{"type":"response.completed","response":{"status":"completed"}}`),
	} {
		w := httptest.NewRecorder()
		writeMessagesResponse(w, response(body), "public", true, nil)
		if !strings.Contains(w.Body.String(), "event: error") || strings.Contains(w.Body.String(), "event: message_stop") {
			t.Fatal(w.Body.String())
		}
	}
	res := response(`{"status":"failed","error":{"message":"quota exceeded"}}`)
	res.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	writeMessagesResponse(w, res, "public", false, nil)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "quota exceeded") {
		t.Fatal(w.Code, w.Body.String())
	}
	res.StatusCode = 429
	res.Body = io.NopCloser(strings.NewReader(`{"error":{"message":"slow down"}}`))
	w = httptest.NewRecorder()
	writeMessagesResponse(w, res, "public", true, nil)
	if w.Code != 429 || !strings.Contains(w.Body.String(), "slow down") || w.Header().Get("Content-Type") != "application/json" {
		t.Fatal(w)
	}
}

func TestStreamLateToolArgumentsAndMultipleThinkingParts(t *testing.T) {
	upstream := sse(
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"First"}`,
		`{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":1,"delta":"Second"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_late","summary":[{"type":"summary_text","text":"First"},{"type":"summary_text","text":"Second"}],"encrypted_content":"opaque"}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_late"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"x\":"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","id":"fc_late","call_id":"call_late","name":"read","arguments":"{\"x\":42}"}}`,
		`{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"rs_late","summary":[{"type":"summary_text","text":"First"},{"type":"summary_text","text":"Second"}],"encrypted_content":"opaque"},{"type":"function_call","id":"fc_late","call_id":"call_late","name":"read","arguments":"{\"x\":42}"}]}}`,
	)
	w := httptest.NewRecorder()
	writeMessagesResponse(w, response(upstream), "public", true, nil)
	if strings.Contains(w.Body.String(), "event: error") || !strings.Contains(w.Body.String(), `"id":"call_late"`) || !strings.Contains(w.Body.String(), `"partial_json":"{\"x\":42}"`) || !strings.Contains(w.Body.String(), "event: message_stop") {
		t.Fatal(w.Body.String())
	}
	// Non-streaming callers receive a JSON message even when the provider
	// responds with SSE. The terminal event must finish without waiting for EOF.
	w = httptest.NewRecorder()
	writeMessagesResponse(w, response(upstream), "public", false, nil)
	message := parsed(t, w.Body.String())
	if message["stop_reason"] != "tool_use" || text(obj(array(message["content"])[0])["thinking"]) != "First\nSecond" {
		t.Fatal(w.Body.String())
	}
}

func TestMessagesConversionValidationAndEffortBounds(t *testing.T) {
	model := provider.Model{ID: "gpt", MaxOutputTokens: 1024, ThinkingEfforts: []string{"none", "low", "high"}}
	for _, test := range []struct{ config, want string }{
		{`"output_config":{"effort":"max"}`, "high"},
		{`"output_config":{"effort":"medium"}`, "low"},
		{`"thinking":{"type":"disabled"}`, "none"},
		{`"thinking":{"type":"enabled","budget_tokens":16000}`, "high"},
	} {
		data, _, err := messagesToResponses([]byte(`{"messages":[{"role":"user","content":"hi"}],"max_tokens":50000,`+test.config+`}`), model)
		if err != nil {
			t.Fatal(err)
		}
		p := parsed(t, string(data))
		if number(p["max_output_tokens"]) != 1024 || text(obj(p["reasoning"])["effort"]) != test.want {
			t.Fatal(string(data))
		}
	}
	for _, body := range []string{
		`{"messages":[]}`,
		`{"messages":[{"role":"user","content":[{"type":"unknown"}]}]}`,
		`{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"code_execution_20250522","name":"code_execution"}]}`,
		`{"messages":[{"role":"user","content":"hi"}],"system":42}`,
	} {
		if _, _, err := messagesToResponses([]byte(body), model); err == nil {
			t.Fatal("invalid or unsupported request silently accepted", body)
		}
	}
	if _, err := decodeObject([]byte(`{} {}`)); err == nil {
		t.Fatal("multiple JSON objects accepted")
	}
}

func TestMessagesBridgeRoutesAndRetainsConversation(t *testing.T) {
	calls := make(chan provider.RawRequest, 5)
	client := &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
		calls <- r
		res := response(responsesReply)
		res.Header.Set("Content-Type", "application/json")
		return res, nil
	}}
	_, base := fixture(t, client)
	h := map[string]string{"X-Api-Key": "fixture-key", "X-Claude-Code-Session-Id": "thread-1", "Anthropic-Beta": "private-beta"}
	for _, stream := range []bool{false, true} {
		res := send(t, "POST", base+"/v1/messages?beta=true", fmt.Sprintf(`{"model":"gpt-fixture","stream":%v,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}]}`, stream), h)
		data, _ := io.ReadAll(res.Body)
		if res.StatusCode != 200 || !strings.Contains(string(data), "cache_read_input_tokens") {
			t.Fatal(res.Status, string(data))
		}
	}
	a, b := <-calls, <-calls
	if a.Endpoint != "/responses" || a.ConversationID != b.ConversationID || !a.AgentInitiated || !a.Vision || a.Header.Get("Anthropic-Beta") != "" || a.RawQuery != "" {
		t.Fatal(a, b)
	}
	res := send(t, "POST", base+"/v1/messages/count_tokens", `{"model":"gpt-fixture"}`, h)
	if res.StatusCode != 400 {
		t.Fatal("token counting accepted a request without messages", res.Status)
	}
}

func TestConvertedStreamFlushAndCancellation(t *testing.T) {
	cancelled := make(chan struct{})
	client := &rawClient{fn: func(ctx context.Context, _ provider.RawRequest) (*http.Response, error) {
		reader, writer := io.Pipe()
		go func() {
			defer writer.Close()
			io.WriteString(writer, sse(`{"type":"response.created","response":{"id":"resp_live"}}`))
			<-ctx.Done()
			close(cancelled)
		}()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
	}}
	s, base := fixture(t, client)
	res := send(t, "POST", base+"/v1/messages", `{"model":"gpt-fixture","stream":true,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Api-Key": "fixture-key"})
	first := make([]byte, len("event: message_start"))
	if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "event: message_start" {
		t.Fatal(string(first), err)
	}
	s.Update(nil, nil)
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("bridge failed to cancel revoked provider")
	}
}

func TestMessagesTranslationStripsAnthropicBillingHeader(t *testing.T) {
	reqWithHeader := func(hash string) []byte {
		return []byte(fmt.Sprintf(`{
			"model": "public/model",
			"stream": false,
			"system": [
				{"type": "text", "text": "x-anthropic-billing-header: cc_version=2.1.332.%s; cc_entrypoint=sdk-cli;"},
				{"type": "text", "text": "You are a Claude agent.", "cache_control": {"type": "ephemeral"}},
				{"type": "text", "text": "Follow instructions."}
			],
			"messages": [{"role": "user", "content": "hi"}]
		}`, hash))
	}

	interactionsModel := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions"}
	ixA, _, _, err := messagesToInteractionsRequest(reqWithHeader("5a7"), interactionsModel)
	if err != nil {
		t.Fatal(err)
	}
	ixB, _, _, err := messagesToInteractionsRequest(reqWithHeader("137"), interactionsModel)
	if err != nil {
		t.Fatal(err)
	}
	if string(ixA) != string(ixB) {
		t.Fatalf("different billing header hashes changed translated interactions payload:\nA: %s\nB: %s", ixA, ixB)
	}
	if strings.Contains(string(ixA), "x-anthropic-billing-header") {
		t.Fatalf("billing header leaked into interactions request: %s", ixA)
	}
	if sys := text(parsed(t, string(ixA))["system_instruction"]); sys != "You are a Claude agent.\n\nFollow instructions." {
		t.Fatalf("unexpected interactions system_instruction: %s", ixA)
	}

	responsesModel := provider.Model{ID: "gpt-6.1-sol", Endpoint: "/responses"}
	respA, _, err := messagesToResponses(reqWithHeader("5a7"), responsesModel)
	if err != nil {
		t.Fatal(err)
	}
	respB, _, err := messagesToResponses(reqWithHeader("137"), responsesModel)
	if err != nil {
		t.Fatal(err)
	}
	if string(respA) != string(respB) {
		t.Fatalf("different billing header hashes changed translated responses payload:\nA: %s\nB: %s", respA, respB)
	}
	if strings.Contains(string(respA), "x-anthropic-billing-header") {
		t.Fatalf("billing header leaked into responses request: %s", respA)
	}
	wantDev := parsed(t, `{"role":"developer","content":[{"type":"input_text","text":"You are a Claude agent.\n\nFollow instructions."}]}`)
	if !reflect.DeepEqual(array(parsed(t, string(respA))["input"])[0], wantDev) {
		t.Fatalf("unexpected responses developer message: %s", respA)
	}

	explicitResp, _, err := messagesToResponsesWithCache(reqWithHeader("5a7"), responsesModel, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(explicitResp), "x-anthropic-billing-header") {
		t.Fatalf("billing header leaked into explicit-cache responses request: %s", explicitResp)
	}
	explicitParts := array(obj(array(parsed(t, string(explicitResp))["input"])[0])["content"])
	if len(explicitParts) != 2 || text(obj(explicitParts[0])["text"]) != "You are a Claude agent." || obj(explicitParts[0])["prompt_cache_breakpoint"] == nil {
		t.Fatalf("unexpected explicit-cache developer parts: %s", explicitResp)
	}

	for name, body := range map[string]string{
		"array billing only":  `{"model":"m","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.332.5a7;"}],"messages":[{"role":"user","content":"hi"}]}`,
		"string billing only": `{"model":"m","system":"x-anthropic-billing-header: cc_version=2.1.332.5a7;","messages":[{"role":"user","content":"hi"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			outIx, _, _, err := messagesToInteractionsRequest([]byte(body), interactionsModel)
			if err != nil {
				t.Fatal(err)
			}
			ixObj := parsed(t, string(outIx))
			if _, hasSys := ixObj["system_instruction"]; hasSys {
				t.Fatalf("expected no system_instruction in interactions request, got: %s", outIx)
			}
			if steps := array(ixObj["input"]); len(steps) != 1 || text(obj(steps[0])["type"]) != "user_input" {
				t.Fatalf("expected only user_input step in interactions request, got: %s", outIx)
			}
			outResp, _, err := messagesToResponses([]byte(body), responsesModel)
			if err != nil {
				t.Fatal(err)
			}
			if input := array(parsed(t, string(outResp))["input"]); len(input) != 1 || text(obj(input[0])["role"]) != "user" {
				t.Fatalf("expected only user message in responses request, got: %s", outResp)
			}
		})
	}

	multiline := `{"model":"m","system":[{"type":"text","text":"x-anthropic-billing-header: example\nKeep real instructions."}],"messages":[{"role":"user","content":"hi"}]}`
	outMulti, _, _, err := messagesToInteractionsRequest([]byte(multiline), interactionsModel)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(outMulti), "Keep real instructions.") {
		t.Fatalf("multiline system block was unexpectedly dropped: %s", outMulti)
	}

	var forwarded string
	client := &rawClient{fn: func(_ context.Context, raw provider.RawRequest) (*http.Response, error) {
		forwarded = string(raw.Body)
		res := response(`{"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{}}`)
		res.Header.Set("Content-Type", "application/json")
		return res, nil
	}}
	s := New("key")
	s.Update(map[string]Target{"anthropic": {Client: client}}, map[string]Profile{"default": {ID: "default-id", Models: []Model{
		{ProviderID: "anthropic", ID: "claude-sonnet", Model: provider.Model{ID: "claude-sonnet", Endpoint: "/v1/messages"}},
	}}})
	if err := s.Start(0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	nativeBody := `{"model":"claude-sonnet","system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.332.5a7;"},{"type":"text","text":"sys"}],"messages":[{"role":"user","content":"hi"}]}`
	res := send(t, "POST", "http://"+s.Address()+"/default/v1/messages", nativeBody, map[string]string{"X-Api-Key": "key"})
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(forwarded, "x-anthropic-billing-header: cc_version=2.1.332.5a7;") {
		t.Fatalf("native /v1/messages pass-through must keep billing header: status=%d body=%s", res.StatusCode, forwarded)
	}
}

