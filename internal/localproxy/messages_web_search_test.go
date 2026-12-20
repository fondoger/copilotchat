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

func postMessages(t *testing.T, url string, payload object) *http.Response {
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
	req.Header.Set("Anthropic-Version", "2023-06-01")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

type plainRawClient struct{}

func (plainRawClient) Forward(context.Context, provider.RawRequest) (*http.Response, error) {
	return nil, nil
}

func TestAnthropicModelsAdvertisesWebSearchForWebSearcherProvider(t *testing.T) {
	gemini := provider.Model{ID: "gemini-4-neon", Name: "Gemini 4 Neon", Endpoint: "/interactions", Tools: true}
	other := provider.Model{ID: "other-gemini", Name: "Other Gemini", Endpoint: "/interactions", Tools: true}

	srv := New("test-key")
	srv.Update(
		map[string]Target{
			"gh":    {Client: &fakeSearchRawClient{}},
			"plain": {Client: plainRawClient{}},
		},
		map[string]Profile{
			"default": {
				ID: "prof-1",
				Models: []Model{
					{ID: "github-copilot/gemini-4-neon", ProviderID: "gh", Model: gemini},
					{ID: "plain/other-gemini", ProviderID: "plain", Model: other},
				},
			},
		},
	)
	defer srv.Close()
	ts := httptest.NewServer(srv)
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/default/v1/models", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, string(raw))
	}
	page := parsed(t, string(raw))
	byID := map[string]object{}
	for _, v := range array(page["data"]) {
		row := obj(v)
		byID[text(row["id"])] = row
	}
	ghServerTools := obj(obj(byID["github-copilot/gemini-4-neon"]["capabilities"])["server_tools"])
	if ghServerTools["supported"] != true || obj(ghServerTools["web_search"])["supported"] != true {
		t.Fatalf("expected web_search supported for WebSearcher provider, got %v", ghServerTools)
	}
	plainServerTools := obj(obj(byID["plain/other-gemini"]["capabilities"])["server_tools"])
	if plainServerTools["supported"] != false || obj(plainServerTools["web_search"])["supported"] != false {
		t.Fatalf("expected web_search unsupported for plain provider, got %v", plainServerTools)
	}
}

func TestMessagesWebSearchFallbackInteractions(t *testing.T) {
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
							Title:           "Go 1.27 is released",
							URL:             "https://go.dev/blog/go1.27",
							Snippets:        []string{"Go 1.27 was released on 19 August 2026."},
							LastUpdatedDate: "2026-08-19",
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
									{"type": "thought", "signature": "sig_1", "summary": [{"type": "text", "text": "Checking Go 1.27"}]},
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

			ts, _ := startFallbackTestServer(t, model, client)
			url := ts.URL + "/default/v1/messages"
			resp := postMessages(t, url, object{
				"model":      "gemini-4-neon",
				"max_tokens": 1024,
				"stream":     stream,
				"tools": []any{
					object{"type": "web_search_20250305", "name": "web_search"},
					object{"name": "read_file", "input_schema": object{"type": "object", "properties": object{"path": object{"type": "string"}}}},
				},
				"messages": []any{
					object{"role": "user", "content": "When was Go 1.27 released?"},
				},
			})
			defer resp.Body.Close()

			if resp.StatusCode != 200 {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("status=%d body=%s", resp.StatusCode, string(b))
			}

			var assistantContent []any
			if !stream {
				raw, _ := io.ReadAll(resp.Body)
				msg := parsed(t, string(raw))
				assistantContent = array(msg["content"])
				if len(assistantContent) != 4 {
					t.Fatalf("expected [thinking, server_tool_use, web_search_tool_result, text], got %v", assistantContent)
				}
				if text(obj(assistantContent[1])["type"]) != "server_tool_use" || text(obj(assistantContent[2])["type"]) != "web_search_tool_result" {
					t.Fatalf("unexpected block sequence: %v", assistantContent)
				}
				usage := obj(msg["usage"])
				if number(usage["input_tokens"]) != 280 || number(usage["output_tokens"]) != 50 || number(obj(usage["server_tool_use"])["web_search_requests"]) != 1 {
					t.Fatalf("unexpected usage: %v", usage)
				}
			} else {
				events := parseResponsesSSE(t, resp.Body)
				var seenServerTool, seenResult, seenStop bool
				var lastUsage object
				for _, ev := range events {
					switch text(ev["type"]) {
					case "content_block_start":
						cb := obj(ev["content_block"])
						switch text(cb["type"]) {
						case "server_tool_use":
							seenServerTool = true
						case "web_search_tool_result":
							seenResult = true
						}
					case "message_delta":
						lastUsage = obj(ev["usage"])
					case "message_stop":
						seenStop = true
					}
				}
				if !seenServerTool || !seenResult || !seenStop {
					t.Fatalf("missing SSE events: server_tool=%v result=%v stop=%v", seenServerTool, seenResult, seenStop)
				}
				if number(obj(lastUsage["server_tool_use"])["web_search_requests"]) != 1 {
					t.Fatalf("expected web_search_requests=1, got %v", lastUsage)
				}
				assistantContent = []any{
					object{"type": "server_tool_use", "id": "srvtoolu_call_ws_1", "name": "web_search", "input": object{"query": "Go 1.27 release date"}},
					object{"type": "web_search_tool_result", "tool_use_id": "srvtoolu_call_ws_1", "content": []any{}},
					object{"type": "text", "text": "Go 1.27 was released on August 19, 2026."},
				}
			}

			if len(searchQueries) != 1 || searchQueries[0] != "Go 1.27 release date" {
				t.Fatalf("unexpected search queries: %v", searchQueries)
			}
			if len(upstreamReqs) != 2 || upstreamReqs[0].AgentInitiated || !upstreamReqs[1].AgentInitiated {
				t.Fatalf("unexpected upstream AgentInitiated flags: len=%d", len(upstreamReqs))
			}

			// Follow-up user turn replaying server_tool_use + web_search_tool_result must succeed.
			resp2 := postMessages(t, url, object{
				"model":      "gemini-4-neon",
				"max_tokens": 1024,
				"stream":     false,
				"messages": []any{
					object{"role": "user", "content": "When was Go 1.27 released?"},
					object{"role": "assistant", "content": assistantContent},
					object{"role": "user", "content": "Thanks!"},
				},
			})
			defer resp2.Body.Close()
			if resp2.StatusCode != 200 {
				b, _ := io.ReadAll(resp2.Body)
				t.Fatalf("follow-up turn failed: status=%d body=%s", resp2.StatusCode, string(b))
			}
		})
	}
}

func TestMessagesWebSearchFallbackNativeMessagesAndErrors(t *testing.T) {
	// GitHub Copilot Claude model on /v1/messages without native search.
	model := provider.Model{ID: "claude-sonnet-4-6", Endpoint: "/v1/messages", Tools: true}

	t.Run("search-error-and-parallel-client-tool", func(t *testing.T) {
		var round int
		client := &fakeSearchRawClient{
			search: func(ctx context.Context, query string) ([]provider.WebSearchItem, error) {
				return nil, errors.New("504 timeout")
			},
			forward: func(ctx context.Context, req provider.RawRequest) (*http.Response, error) {
				round++
				if round == 1 {
					reply := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_ws","name":"cc_web_search","input":{"query":"docs"}},{"type":"tool_use","id":"toolu_rf","name":"read_file","input":{"path":"a.go"}}],"usage":{"input_tokens":50,"output_tokens":10}}`
					return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
				}
				reply := `{"id":"msg_2","type":"message","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"tool_use","content":[{"type":"tool_use","id":"toolu_rf_2","name":"read_file","input":{"path":"a.go"}}],"usage":{"input_tokens":120,"output_tokens":15}}`
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
			},
		}

		ts, _ := startFallbackTestServer(t, model, client)
		resp := postMessages(t, ts.URL+"/default/v1/messages", object{
			"model":      "claude-sonnet-4-6",
			"max_tokens": 1024,
			"stream":     false,
			"tools": []any{
				object{"type": "web_search_20250305", "name": "web_search", "max_uses": 2},
				object{"name": "read_file", "input_schema": object{"type": "object"}},
			},
			"tool_choice": object{"type": "tool", "name": "web_search"},
			"messages":    []any{object{"role": "user", "content": "check docs and a.go"}},
		})
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(raw))
		}
		got := parsed(t, string(raw))
		content := array(got["content"])
		if len(content) != 3 {
			t.Fatalf("expected [server_tool_use, web_search_tool_result(error), tool_use(read_file)], got %v", content)
		}
		if text(obj(obj(content[1])["content"])["type"]) != "web_search_tool_result_error" {
			t.Fatalf("expected web_search_tool_result_error, got %v", content[1])
		}
		if text(obj(content[2])["name"]) != "read_file" {
			t.Fatalf("expected deferred read_file in final output, got %v", content[2])
		}
	})
}
