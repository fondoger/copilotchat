package localproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

type fakeSearchRawClient struct {
	forward func(context.Context, provider.RawRequest) (*http.Response, error)
	search  func(context.Context, string) ([]provider.WebSearchItem, error)
}

func (f *fakeSearchRawClient) Forward(ctx context.Context, req provider.RawRequest) (*http.Response, error) {
	return f.forward(ctx, req)
}

func (f *fakeSearchRawClient) WebSearch(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
	return f.search(ctx, query)
}

func startFallbackTestServer(t *testing.T, model provider.Model, client provider.RawClient) (*httptest.Server, string) {
	t.Helper()
	srv := New("test-key")
	srv.Update(
		map[string]Target{"gh": {Client: client}},
		map[string]Profile{
			"default": {
				ID:     "prof-1",
				Models: []Model{{ID: model.ID, ProviderID: "gh", Model: model}},
			},
		},
	)
	t.Cleanup(srv.Close)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, ts.URL + "/default/responses"
}

func postResponses(t *testing.T, url string, payload object) *http.Response {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Thread-Id", "codex-thread-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func parseResponsesSSE(t *testing.T, body io.Reader) []object {
	t.Helper()
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	var events []object
	for _, frame := range bytes.Split(raw, []byte("\n\n")) {
		var dataLines []string
		for _, line := range bytes.Split(frame, []byte("\n")) {
			s := strings.TrimSuffix(string(line), "\r")
			if strings.HasPrefix(s, "data:") {
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(s, "data:")))
			}
		}
		if len(dataLines) == 0 {
			continue
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		ev, err := decodeObject([]byte(payload))
		if err != nil {
			t.Fatalf("invalid SSE JSON %q: %v", payload, err)
		}
		events = append(events, ev)
	}
	return events
}

func TestResponsesWebSearchFallbackInteractions(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			var upstreamReqs []provider.RawRequest
			var searchQueries []string

			client := &fakeSearchRawClient{
				search: func(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
					searchQueries = append(searchQueries, query)
					return []provider.WebSearchItem{
						{
							Title:    "Go 1.27 is released",
							URL:      "https://go.dev/blog/go1.27",
							Snippets: []string{"Go 1.27 was released on 19 August 2026."},
						},
					}, nil
				},
				forward: func(ctx context.Context, req provider.RawRequest) (*http.Response, error) {
					upstreamReqs = append(upstreamReqs, req)
					turn := len(upstreamReqs)
					if !stream {
						if turn == 1 {
							reply := `{
								"id": "int_1",
								"status": "completed",
								"steps": [
									{"type": "thought", "signature": "sig_1", "summary": [{"type": "text", "text": "Need to check Go 1.27 release date."}]},
									{"type": "function_call", "id": "call_ws_1", "name": "cc_web_search", "arguments": {"query": "Go 1.27 release date"}}
								],
								"usage": {"total_input_tokens": 100, "total_output_tokens": 20}
							}`
							return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
						}
						reply := `{
							"id": "int_2",
							"status": "completed",
							"steps": [
								{"type": "model_output", "content": [{"type": "text", "text": "Go 1.27 was released on August 19, 2026."}]}
							],
							"usage": {"total_input_tokens": 180, "total_output_tokens": 30}
						}`
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
					}

					if turn == 1 {
						sse := strings.Join([]string{
							`data: {"event_type":"interaction.created","interaction":{"id":"int_1"}}`,
							`data: {"event_type":"step.start","index":0,"step":{"type":"thought","signature":"sig_1"}}`,
							`data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"Checking Go 1.27"}}}`,
							`data: {"event_type":"step.stop","index":0}`,
							`data: {"event_type":"step.start","index":1,"step":{"type":"function_call","id":"call_ws_1","name":"cc_web_search","arguments":{"query":"Go 1.27 release date"}}}`,
							`data: {"event_type":"step.stop","index":1}`,
							`data: {"event_type":"interaction.completed","interaction":{"id":"int_1","status":"completed","usage":{"total_input_tokens":100,"total_output_tokens":20}}}`,
							"",
						}, "\n\n")
						return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
					}
					sse := strings.Join([]string{
						`data: {"event_type":"interaction.created","interaction":{"id":"int_2"}}`,
						`data: {"event_type":"step.start","index":0,"step":{"type":"model_output","content":[]}}`,
						`data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Go 1.27 was released on August 19, 2026."}}`,
						`data: {"event_type":"step.stop","index":0}`,
						`data: {"event_type":"interaction.completed","interaction":{"id":"int_2","status":"completed","usage":{"total_input_tokens":180,"total_output_tokens":30}}}`,
						"",
					}, "\n\n")
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
				},
			}

			_, url := startFallbackTestServer(t, model, client)
			resp := postResponses(t, url, object{
				"model":  "gemini-4-neon",
				"stream": stream,
				"tools": []any{
					object{"type": "function", "name": "read_file", "parameters": object{"type": "object", "properties": object{"path": object{"type": "string"}}}},
					object{"type": "web_search", "external_web_access": true},
				},
				"input": []any{
					object{"type": "message", "role": "user", "content": "When was Go 1.27 released?"},
				},
			})
			defer resp.Body.Close()

			if resp.StatusCode != 200 {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
			}

			var finalResp object
			if !stream {
				raw, _ := io.ReadAll(resp.Body)
				finalResp = parsed(t, string(raw))
			} else {
				events := parseResponsesSSE(t, resp.Body)
				var seenSearching, seenCompleted bool
				prevSeq := -1
				for _, ev := range events {
					seq := number(ev["sequence_number"])
					if seq <= prevSeq {
						t.Fatalf("non-monotonic sequence_number: prev=%d cur=%d ev=%v", prevSeq, seq, ev)
					}
					prevSeq = seq
					switch text(ev["type"]) {
					case "response.web_search_call.searching":
						seenSearching = true
					case "response.completed":
						seenCompleted = true
						finalResp = obj(ev["response"])
					}
				}
				if !seenSearching || !seenCompleted {
					t.Fatalf("missing expected SSE events: searching=%v completed=%v", seenSearching, seenCompleted)
				}
			}

			if len(searchQueries) != 1 || searchQueries[0] != "Go 1.27 release date" {
				t.Fatalf("unexpected search queries: %v", searchQueries)
			}
			if len(upstreamReqs) != 2 {
				t.Fatalf("expected 2 upstream rounds, got %d", len(upstreamReqs))
			}
			if upstreamReqs[0].AgentInitiated {
				t.Fatalf("expected round 1 AgentInitiated=false")
			}
			if !upstreamReqs[1].AgentInitiated {
				t.Fatalf("expected round 2 AgentInitiated=true")
			}

			// Verify round 2 input contains the function_result with the MCP search output.
			round2 := parsed(t, string(upstreamReqs[1].Body))
			foundResult := false
			for _, raw := range array(round2["input"]) {
				step := obj(raw)
				if text(step["type"]) == "function_result" && text(step["call_id"]) == "call_ws_1" {
					if strings.Contains(text(step["result"]), "https://go.dev/blog/go1.27") {
						foundResult = true
					}
				}
			}
			if !foundResult {
				t.Fatalf("round 2 input missing web_search function_result: %s", string(upstreamReqs[1].Body))
			}

			output := array(finalResp["output"])
			if len(output) != 3 {
				t.Fatalf("expected [reasoning, web_search_call, message], got %d items: %v", len(output), output)
			}
			if text(obj(output[0])["type"]) != "reasoning" || text(obj(output[1])["type"]) != "web_search_call" || text(obj(output[2])["type"]) != "message" {
				t.Fatalf("unexpected output sequence: %v", output)
			}
			if text(obj(output[1])["status"]) != "completed" || text(obj(obj(output[1])["action"])["query"]) != "Go 1.27 release date" {
				t.Fatalf("unexpected web_search_call item: %v", output[1])
			}
			usage := obj(finalResp["usage"])
			if number(usage["input_tokens"]) != 280 || number(usage["output_tokens"]) != 50 {
				t.Fatalf("expected accumulated usage 280/50, got %v", usage)
			}

			// Follow-up user turn replaying the client output must succeed.
			followUpInput := append([]any{object{"type": "message", "role": "user", "content": "When was Go 1.27 released?"}}, output...)
			followUpInput = append(followUpInput, object{"type": "message", "role": "user", "content": "Thanks!"})
			resp2 := postResponses(t, url, object{
				"model":  "gemini-4-neon",
				"stream": false,
				"tools":  []any{object{"type": "web_search"}},
				"input":  followUpInput,
			})
			defer resp2.Body.Close()
			if resp2.StatusCode != 200 {
				b, _ := io.ReadAll(resp2.Body)
				t.Fatalf("follow-up turn failed: status=%d body=%s", resp2.StatusCode, string(b))
			}
		})
	}
}

func TestResponsesWebSearchFallbackMixedParallelToolsAndErrors(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}

	t.Run("mixed-parallel-defers-client-tool", func(t *testing.T) {
		var round int
		client := &fakeSearchRawClient{
			search: func(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
				return []provider.WebSearchItem{{Title: "Docs", URL: "https://example.com", Snippets: []string{"info"}}}, nil
			},
			forward: func(ctx context.Context, req provider.RawRequest) (*http.Response, error) {
				round++
				if round == 1 {
					reply := `{
						"id": "int_1",
						"status": "completed",
						"steps": [
							{"type": "function_call", "id": "call_ws", "name": "cc_web_search", "arguments": {"query": "docs"}},
							{"type": "function_call", "id": "call_rf", "name": "read_file", "arguments": {"path": "main.go"}}
						]
					}`
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
				}
				// Verify round 2 has function_result for both call_ws and deferred call_rf.
				body := parsed(t, string(req.Body))
				results := map[string]string{}
				for _, raw := range array(body["input"]) {
					step := obj(raw)
					if text(step["type"]) == "function_result" {
						results[text(step["call_id"])] = text(step["result"])
					}
				}
				if !strings.Contains(results["call_rf"], "deferred") {
					t.Fatalf("expected deferred result for read_file, got %v", results)
				}
				reply := `{
					"id": "int_2",
					"status": "completed",
					"steps": [
						{"type": "function_call", "id": "call_rf_2", "name": "read_file", "arguments": {"path": "main.go"}}
					]
				}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
			},
		}

		_, url := startFallbackTestServer(t, model, client)
		resp := postResponses(t, url, object{
			"model":  "gemini-4-neon",
			"stream": false,
			"tools": []any{
				object{"type": "function", "name": "read_file", "parameters": object{"type": "object", "properties": object{"path": object{"type": "string"}}}},
				object{"type": "web_search"},
			},
			"input": "check docs and main.go",
		})
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(raw))
		}
		got := parsed(t, string(raw))
		out := array(got["output"])
		if len(out) != 2 || text(obj(out[0])["type"]) != "web_search_call" || text(obj(out[1])["name"]) != "read_file" {
			t.Fatalf("unexpected output: %v", out)
		}
	})

	t.Run("search-error-returns-failed-item-and-continues", func(t *testing.T) {
		var round int
		client := &fakeSearchRawClient{
			search: func(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
				return nil, errors.New("upstream 504 timeout")
			},
			forward: func(ctx context.Context, req provider.RawRequest) (*http.Response, error) {
				round++
				if round == 1 {
					reply := `{"id":"int_1","status":"completed","steps":[{"type":"function_call","id":"call_ws","name":"cc_web_search","arguments":{"query":"news"}}]}`
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
				}
				reply := `{"id":"int_2","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"Search timed out, answering from memory."}]}]}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
			},
		}

		_, url := startFallbackTestServer(t, model, client)
		resp := postResponses(t, url, object{
			"model":  "gemini-4-neon",
			"stream": false,
			"tools":  []any{object{"type": "web_search"}},
			"input":  "latest news",
		})
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(raw))
		}
		got := parsed(t, string(raw))
		out := array(got["output"])
		if len(out) != 2 || text(obj(out[0])["status"]) != "failed" || text(obj(out[1])["type"]) != "message" {
			t.Fatalf("unexpected output: %v", out)
		}
	})
}

func TestResponsesWebSearchFallbackBypassesNativeSearchModels(t *testing.T) {
	model := provider.Model{ID: "gpt-5.4", Endpoint: "/responses", Tools: true}
	var gotBody string
	searchCalled := false
	client := &fakeSearchRawClient{
		search: func(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
			searchCalled = true
			return nil, nil
		},
		forward: func(ctx context.Context, req provider.RawRequest) (*http.Response, error) {
			gotBody = string(req.Body)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"resp_1","object":"response","status":"completed","output":[]}`)),
			}, nil
		},
	}

	_, url := startFallbackTestServer(t, model, client)
	resp := postResponses(t, url, object{
		"model":  "gpt-5.4",
		"stream": false,
		"tools":  []any{object{"type": "web_search"}},
		"input":  "hi",
	})
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("unexpected status %d", resp.StatusCode)
	}
	if searchCalled {
		t.Fatal("fallback search must not run for native-search models")
	}
	if !strings.Contains(gotBody, `"web_search"`) || strings.Contains(gotBody, defaultWebSearchToolName) {
		t.Fatalf("expected native web_search tool preserved, got %s", gotBody)
	}
}

func TestResponsesWebSearchFallbackCollisionForcedAndMaxRounds(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}

	t.Run("name-collision-and-forced-tool-choice", func(t *testing.T) {
		var reqs []object
		client := &fakeSearchRawClient{
			search: func(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
				return []provider.WebSearchItem{{Title: "Result", URL: "https://example.com", Snippets: []string{"ok"}}}, nil
			},
			forward: func(ctx context.Context, req provider.RawRequest) (*http.Response, error) {
				reqs = append(reqs, parsed(t, string(req.Body)))
				if len(reqs) == 1 {
					reply := `{"id":"int_1","status":"completed","steps":[{"type":"function_call","id":"c1","name":"cc_web_search_2","arguments":{"query":"q"}}]}`
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
				}
				reply := `{"id":"int_2","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"done"}]}]}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
			},
		}

		_, url := startFallbackTestServer(t, model, client)
		resp := postResponses(t, url, object{
			"model":  "gemini-4-neon",
			"stream": false,
			"tools": []any{
				object{"type": "function", "name": "cc_web_search", "parameters": object{"type": "object"}},
				object{"type": "web_search"},
			},
			"tool_choice": object{"type": "web_search"},
			"input":       "search q",
		})
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(b))
		}
		if len(reqs) != 2 {
			t.Fatalf("expected 2 rounds, got %d", len(reqs))
		}
		choice1 := obj(obj(obj(reqs[0]["generation_config"])["tool_choice"])["allowed_tools"])
		if tools := array(choice1["tools"]); len(tools) != 1 || text(tools[0]) != "cc_web_search_2" {
			t.Fatalf("expected forced cc_web_search_2 on round 1, got %v", choice1)
		}
		if tc2 := obj(reqs[1]["generation_config"])["tool_choice"]; tc2 != "auto" {
			t.Fatalf("expected tool_choice reset to auto on round 2, got %v", tc2)
		}
	})

	t.Run("max-rounds-removes-synthetic-tool", func(t *testing.T) {
		var round int
		var lastReq object
		client := &fakeSearchRawClient{
			search: func(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
				return []provider.WebSearchItem{{Title: "R", URL: "https://example.com", Snippets: []string{"s"}}}, nil
			},
			forward: func(ctx context.Context, req provider.RawRequest) (*http.Response, error) {
				round++
				lastReq = parsed(t, string(req.Body))
				if round <= maxWebSearchRounds {
					reply := fmt.Sprintf(`{"id":"int_%d","status":"completed","steps":[{"type":"function_call","id":"c_%d","name":"cc_web_search","arguments":{"query":"q%d"}}]}`, round, round, round)
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
				}
				reply := `{"id":"int_final","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"final"}]}]}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
			},
		}

		_, url := startFallbackTestServer(t, model, client)
		resp := postResponses(t, url, object{
			"model":  "gemini-4-neon",
			"stream": false,
			"tools":  []any{object{"type": "web_search"}},
			"input":  "loop",
		})
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(b))
		}
		if round != maxWebSearchRounds+1 {
			t.Fatalf("expected %d rounds, got %d", maxWebSearchRounds+1, round)
		}
		if len(array(lastReq["tools"])) != 0 {
			t.Fatalf("expected synthetic search tool removed on final round, got %v", lastReq["tools"])
		}
	})
}

func TestResponsesWebSearchFallbackMessagesBridge(t *testing.T) {
	// GitHub Copilot Claude models route via /v1/messages without native server_tools web_search.
	model := provider.Model{ID: "claude-sonnet-4-6", Endpoint: "/v1/messages", Tools: true}
	var turn int
	client := &fakeSearchRawClient{
		search: func(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
			return []provider.WebSearchItem{{Title: "Anthropic", URL: "https://anthropic.com", Snippets: []string{"Claude info"}}}, nil
		},
		forward: func(ctx context.Context, req provider.RawRequest) (*http.Response, error) {
			turn++
			if req.Endpoint != "/v1/messages" {
				t.Fatalf("expected /v1/messages, got %q", req.Endpoint)
			}
			switch turn {
			case 1:
				reply := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_ws_1","name":"cc_web_search","input":{"query":"Claude news"}}],"usage":{"input_tokens":50,"output_tokens":15}}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
			case 2:
				reply := `{"id":"msg_2","type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"Here is the latest Claude news."}],"usage":{"input_tokens":120,"output_tokens":20}}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
			default:
				reply := `{"id":"msg_3","type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"Follow-up reply."}],"usage":{"input_tokens":150,"output_tokens":10}}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
			}
		},
	}

	_, url := startFallbackTestServer(t, model, client)
	resp := postResponses(t, url, object{
		"model":  "claude-sonnet-4-6",
		"stream": false,
		"tools":  []any{object{"type": "web_search"}},
		"input":  []any{object{"type": "message", "role": "user", "content": "What is the latest Claude news?"}},
	})
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, string(raw))
	}
	got := parsed(t, string(raw))
	out := array(got["output"])
	// Expect [web_search_call, message, reasoning(anthropic_replay for message only)].
	if len(out) != 3 || text(obj(out[0])["type"]) != "web_search_call" || text(obj(out[1])["type"]) != "message" || text(obj(out[2])["type"]) != "reasoning" {
		t.Fatalf("unexpected output: %v", out)
	}

	// Follow-up user turn replaying the client output (with and without web_search tool) must succeed.
	followUpInput := append([]any{object{"type": "message", "role": "user", "content": "What is the latest Claude news?"}}, out...)
	followUpInput = append(followUpInput, object{"type": "message", "role": "user", "content": "Tell me more."})
	resp2 := postResponses(t, url, object{
		"model":  "claude-sonnet-4-6",
		"stream": false,
		"input":  followUpInput,
	})
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		b, _ := io.ReadAll(resp2.Body)
		t.Fatalf("follow-up turn failed: status=%d body=%s", resp2.StatusCode, string(b))
	}
}
