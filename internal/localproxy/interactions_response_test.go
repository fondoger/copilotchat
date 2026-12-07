package localproxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

func interactionsTestResponse(contentType, body string, code int) *http.Response {
	return &http.Response{Header: http.Header{"Content-Type": {contentType}}, StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}
}

func interactionsTestEvents(t *testing.T, body string) []object {
	t.Helper()
	var events []object
	err := readSSEObjects(strings.NewReader(body), "downstream", func(event object) error {
		events = append(events, event)
		return nil
	})
	if err != nil || len(events) == 0 {
		t.Fatalf("bad event stream: %v, %s", err, body)
	}
	return events
}

func interactionsTestEvent(events []object, kind string) object {
	for _, event := range events {
		if text(event["type"]) == kind {
			return event
		}
	}
	return nil
}

func TestInteractionsResponseOrderedStreaming(t *testing.T) {
	const fixture = `data: {"event_type":"interaction.created","interaction":{"id":"","created":"2026-12-07T10:32:23Z"}}

data: {"event_type":"step.start","index":0,"step":{"type":"thought"}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"Considering."}}}

data: {"event_type":"step.start","index":1,"step":{"type":"model_output"}}

data: {"event_type":"step.delta","index":1,"delta":{"type":"text","text":"Looking up."}}

data: {"event_type":"step.delta","index":1,"delta":{"type":"text_annotation_delta","annotations":[{"type":"url_citation","url":"https://example.com/source"}]}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig/"}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"+native=="}}

data: {"event_type":"step.stop","index":0}

data: {"event_type":"step.stop","index":1}

data: {"event_type":"step.start","index":2,"step":{"type":"function_call","id":"call_184734","name":"lookup","arguments":{}}}

data: {"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"{\"n\":"}}

data: {"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"9007199254740993}"}}

data: {"event_type":"step.stop","index":2}

data: {"event_type":"interaction.completed","interaction":{"status":"requires_action","usage":{"total_input_tokens":20,"total_cached_tokens":13,"total_output_tokens":4,"total_thought_tokens":9}}}

event: done
data: [DONE]
`
	for _, protocol := range []string{"messages", "responses"} {
		t.Run(protocol, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := interactionsTestResponse("text/event-stream", fixture, 200)
			var encrypted string
			if protocol == "messages" {
				writeInteractionsMessagesResponse(w, r, "alias", "gemini-4-neon", true, nil)
				events := interactionsTestEvents(t, w.Body.String())
				var kinds []string
				for _, e := range events {
					if text(e["type"]) == "content_block_start" {
						kinds = append(kinds, text(obj(e["content_block"])["type"]))
					}
					if text(e["type"]) == "content_block_delta" {
						delta := obj(e["delta"])
						if text(delta["type"]) == "signature_delta" {
							encrypted = text(delta["signature"])
						}
					}
				}
				start := obj(events[0]["message"])
				if !slices.Equal(kinds, []string{"thinking", "text", "tool_use"}) || start["model"] != "alias" || !strings.HasPrefix(text(start["id"]), "msg_") || !strings.Contains(w.Body.String(), "9007199254740993") || !strings.Contains(w.Body.String(), "call_184734") {
					t.Fatalf("bad Messages output: %s", w.Body)
				}
				last := events[len(events)-2]
				u := obj(last["usage"])
				if obj(last["delta"])["stop_reason"] != "tool_use" || number(u["input_tokens"]) != 7 || number(u["cache_read_input_tokens"]) != 13 || number(u["output_tokens"]) != 13 || events[len(events)-1]["type"] != "message_stop" {
					t.Fatalf("bad Messages terminal: %#v", last)
				}
			} else {
				writeInteractionsResponsesResponse(w, r, "alias", "gemini-4-neon", true, nil)
				events := interactionsTestEvents(t, w.Body.String())
				last := events[len(events)-1]
				resp := obj(last["response"])
				items := array(resp["output"])
				u := obj(resp["usage"])
				if len(items) != 3 || last["type"] != "response.completed" || resp["model"] != "alias" || obj(events[0]["response"])["id"] != resp["id"] || number(u["input_tokens"]) != 20 || number(obj(u["input_tokens_details"])["cached_tokens"]) != 13 || number(u["output_tokens"]) != 13 || number(obj(u["output_tokens_details"])["reasoning_tokens"]) != 9 || number(u["total_tokens"]) != 33 {
					t.Fatalf("bad Responses terminal: %s", w.Body)
				}
				if obj(items[0])["type"] != "reasoning" || obj(items[1])["type"] != "message" || obj(items[2])["call_id"] != "call_184734" || obj(items[2])["arguments"] != `{"n":9007199254740993}` {
					t.Fatalf("bad Responses ordered items: %#v", items)
				}
				encrypted = text(obj(items[0])["encrypted_content"])
				if interactionsTestEvent(events, "response.reasoning_summary_text.delta")["delta"] != "Considering." || interactionsTestEvent(events, "response.output_text.delta")["delta"] != "Looking up." {
					t.Fatalf("reasoning/text did not stream: %s", w.Body)
				}
			}
			if signature, matched, err := decodeInteractionsSignature("gemini-4-neon", "", encrypted); err != nil || !matched || signature != "sig/+native==" {
				t.Fatalf("native signature did not round-trip: %q, %v, %v", signature, matched, err)
			}
			if _, matched, err := decodeInteractionsSignature("another-gemini-model", "", encrypted); err != nil || matched {
				t.Fatalf("foreign model unexpectedly recognized signature: %v, %v", matched, err)
			}
		})
	}
}

func TestInteractionsResponseErrorsAndTruncation(t *testing.T) {
	const textOutput = `event: step.start
data: {"index":0,"step":{"type":"model_output"}}

event: step.delta
data: {"index":0,"delta":{"type":"text","text":"partial"}}

`
	const errorFrame = `event: error
data: {"error":{"code":"invalid_request","message":"provider rejected signature"}}

`
	const truncatedCall = `data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_unsafe","name":"lookup","arguments":{}}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"n\":"}}

data: {"event_type":"step.stop","index":0}

data: {"event_type":"interaction.completed","interaction":{"status":"incomplete","usage":{"total_thought_tokens":16}}}

`
	for _, tc := range []struct {
		name, fixture, detail string
		wantCode              int
		messages, responses   string
	}{
		{"early provider error", errorFrame, "provider rejected signature", 502, "", ""},
		{"late provider error", textOutput + errorFrame, "provider rejected signature", 200, "error", "response.failed"},
		{"truncated transport", textOutput, "before interaction.completed", 200, "error", "response.failed"},
		{"premature done", textOutput + "data: [DONE]\n\n", "before interaction.completed", 200, "error", "response.failed"},
		{"budget truncated arguments", truncatedCall, "", 200, "message_stop", "response.incomplete"},
	} {
		for _, messages := range []bool{true, false} {
			name := "Responses"
			write := writeInteractionsResponsesResponse
			wantEvent := tc.responses
			if messages {
				name, write, wantEvent = "Messages", writeInteractionsMessagesResponse, tc.messages
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				w := httptest.NewRecorder()
				write(w, interactionsTestResponse("text/event-stream", tc.fixture, 200), "alias", "upstream", true, nil)
				if w.Code != tc.wantCode || tc.detail != "" && !strings.Contains(w.Body.String(), tc.detail) || strings.Contains(w.Body.String(), "call_unsafe") {
					t.Fatalf("unexpected result: %d %s", w.Code, w.Body)
				}
				if wantEvent != "" {
					events := interactionsTestEvents(t, w.Body.String())
					if last := events[len(events)-1]["type"]; last != wantEvent {
						t.Fatalf("terminal event %s, want %s: %s", last, wantEvent, w.Body)
					}
					if wantEvent == "message_stop" && obj(events[len(events)-2]["delta"])["stop_reason"] != "max_tokens" {
						t.Fatalf("wrong Messages incomplete stop reason: %s", w.Body)
					}
				}
			})
		}
	}
}

func TestInteractionsResponseTransportMismatch(t *testing.T) {
	const jsonBody = `{"status":"completed","steps":[{"type":"thought","signature":"native"},{"type":"model_output","content":[{"type":"text","text":"yes"}]}],"usage":{"total_input_tokens":4}}`
	w := httptest.NewRecorder()
	writeInteractionsResponsesResponse(w, interactionsTestResponse("application/json", jsonBody, 200), "alias", "upstream", true, nil)
	events := interactionsTestEvents(t, w.Body.String())
	final := obj(events[len(events)-1]["response"])
	output := array(final["output"])
	if len(output) != 2 || text(obj(output[0])["encrypted_content"]) == "" || interactionsTestEvent(events, "response.output_text.delta")["delta"] != "yes" {
		t.Fatalf("failed to stream JSON reply: %s", w.Body)
	}
	const sseBody = `data: {"event_type":"step.start","index":0,"step":{"type":"thought","signature":"native"}}

data: {"event_type":"step.stop","index":0}

data: {"event_type":"interaction.completed","interaction":{"status":"completed","usage":{"total_input_tokens":4}}}

`
	w = httptest.NewRecorder()
	writeInteractionsMessagesResponse(w, interactionsTestResponse("text/event-stream", sseBody, 200), "alias", "upstream", false, nil)
	msg, err := decodeObject(w.Body.Bytes())
	if err != nil {
		t.Fatalf("failed to turn SSE into JSON: %s", w.Body)
	}
	content := array(msg["content"])
	if len(content) != 1 || text(obj(content[0])["signature"]) == "" || obj(content[0])["thinking"] != "" || obj(msg["usage"])["input_tokens"] != json.Number("4") || msg["stop_reason"] != "end_turn" {
		t.Fatalf("lost signed-only thought/usage: %s", w.Body)
	}
}

func TestInteractionsSerialToolsRejectsParallelUpstreamCalls(t *testing.T) {
	const calls = `data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"c1","name":"lookup","arguments":{}}}

data: {"event_type":"step.stop","index":0}

data: {"event_type":"step.start","index":1,"step":{"type":"function_call","id":"c2","name":"lookup","arguments":{}}}

data: {"event_type":"step.stop","index":1}

`
	const done = "data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"status\":\"requires_action\"}}\n\n"
	for _, tc := range []struct {
		name, body string
		translate  func([]byte, provider.Model) ([]byte, bool, *interactionsTools, error)
		write      func(http.ResponseWriter, *http.Response, string, string, bool, *interactionsTools)
	}{
		{"messages", `{"messages":[{"role":"user","content":"lookup"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":true},"stream":true}`, messagesToInteractionsRequest, writeInteractionsMessagesResponse},
		{"responses", `{"input":"lookup","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"parallel_tool_calls":false,"stream":true}`, responsesToInteractionsRequest, writeInteractionsResponsesResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stream, tools, err := tc.translate([]byte(tc.body), provider.Model{ID: "gemini-4-neon"})
			if err != nil || !stream {
				t.Fatalf("translate: stream=%v err=%v", stream, err)
			}
			w := httptest.NewRecorder()
			tc.write(w, interactionsTestResponse("text/event-stream", calls+done, 200), "alias", "gemini-4-neon", stream, tools)
			if body := w.Body.String(); w.Code != http.StatusBadGateway || !strings.Contains(body, "parallel tool calls") || strings.Contains(body, `"c1"`) || strings.Contains(body, `"c2"`) {
				t.Fatalf("the gateway exposed tools before rejecting a parallel response: %d %s", w.Code, body)
			}
		})
	}
}
