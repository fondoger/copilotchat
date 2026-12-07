package localproxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

func TestGeminiGatewayInteractions(t *testing.T) {
	const publicID = "github-copilot/gemini-4-neon"
	var requests []provider.RawRequest
	client := &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
		requests = append(requests, r)
		if r.Stream {
			return response(`event: step.start
data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}

event: step.delta
data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Done."}}

event: step.stop
data: {"event_type":"step.stop","index":0}

event: interaction.completed
data: {"event_type":"interaction.completed","interaction":{"id":"","status":"completed","usage":{"total_input_tokens":20,"total_cached_tokens":12,"total_output_tokens":2}}}

`), nil
		}
		out := response(`{"status":"requires_action","steps":[{"type":"thought","signature":"opaque-signature"},{"type":"function_call","id":"call_184734","name":"lookup","arguments":{"id":9007199254740993}}],"usage":{"total_input_tokens":20,"total_cached_tokens":12,"total_output_tokens":2,"total_thought_tokens":3}}`)
		out.Header.Set("Content-Type", "application/json")
		return out, nil
	}}
	s := New("fixture-key")
	t.Cleanup(s.Close)
	s.Update(map[string]Target{"p1": {Client: client}}, map[string]Profile{"fixture": {ID: "fixture-id", Models: []Model{{
		ProviderID: "p1", ID: publicID, Model: provider.Model{ID: "gemini-4-neon", Endpoints: []string{provider.InteractionsEndpoint}, Tools: true, Vision: true},
	}}}})
	post := func(path string, data []byte) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/fixture"+path, strings.NewReader(string(data)))
		r.Host = "127.0.0.1:39321"
		r.Header.Set("X-Api-Key", "fixture-key")
		r.Header.Set("X-Claude-Code-Session-Id", "fixture-session")
		r.Header.Set("Anthropic-Beta", "anthropic-only")
		r.Header.Set("OpenAI-Beta", "openai-only")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}

	start := object{"model": publicID, "max_tokens": 256, "messages": []any{object{"role": "user", "content": "Look it up"}}}
	body, _ := json.Marshal(start)
	res := post("/v1/messages", body)
	if res.Code != http.StatusOK {
		t.Fatalf("Messages request: %d %s", res.Code, res.Body.String())
	}
	msg := parsed(t, res.Body.String())
	if msg["model"] != publicID || msg["stop_reason"] != "tool_use" || number(obj(msg["usage"])["input_tokens"]) != 8 || number(obj(msg["usage"])["output_tokens"]) != 5 {
		t.Fatalf("incorrect Messages result: %v", msg)
	}
	start["messages"] = append(array(start["messages"]), object{"role": "assistant", "content": msg["content"]}, object{"role": "user", "content": []any{
		object{"type": "tool_result", "tool_use_id": "call_184734", "content": []any{object{"type": "image", "source": object{"type": "base64", "media_type": "image/png", "data": "AAAA"}}}},
	}})
	start["stream"] = true
	body, _ = json.Marshal(start)
	res = post("/v1/messages", body)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Done.") || !strings.Contains(res.Body.String(), `"stop_reason":"end_turn"`) {
		t.Fatalf("Messages continuation: %d %s", res.Code, res.Body.String())
	}

	res = post("/v1/responses", []byte(`{"model":"`+publicID+`","input":"Look it up","stream":true}`))
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "event: response.completed") || !strings.Contains(res.Body.String(), publicID) {
		t.Fatalf("Responses stream: %d %s", res.Code, res.Body.String())
	}
	if len(requests) != 3 {
		t.Fatalf("requests = %d", len(requests))
	}
	for i, r := range requests {
		upstream := parsed(t, string(r.Body))
		if r.Endpoint != provider.InteractionsEndpoint || upstream["model"] != "gemini-4-neon" || upstream["store"] != false || r.Stream != (i != 0) || r.Header.Get("Anthropic-Beta") != "" || (i == 2 && r.Header.Get("OpenAI-Beta") != "") || r.ConversationID != requests[0].ConversationID {
			t.Fatalf("incorrect upstream request %d: %+v, %s", i, r, r.Body)
		}
	}
	follow := requests[1]
	steps := array(parsed(t, string(follow.Body))["input"])
	if !follow.AgentInitiated || !follow.Vision || len(steps) != 4 || obj(steps[1])["signature"] != "opaque-signature" || obj(obj(steps[2])["arguments"])["id"] != json.Number("9007199254740993") || obj(steps[3])["call_id"] != "call_184734" || obj(steps[3])["name"] != "lookup" {
		t.Fatalf("tool continuation lost history or routing hints: %s", follow.Body)
	}

	for path, want := range map[string]int{"/chat/completions": 400, "/v1/chat/completions": 400, "/interactions": 404, "/v1/messages/count_tokens": 404, "/responses/compact": 400} {
		w := post(path, body)
		if w.Code != want {
			t.Errorf("%s: got %d, want %d: %s", path, w.Code, want, w.Body.String())
		}
	}
	if len(requests) != 3 {
		t.Fatal("unsupported route contacted the upstream")
	}
}

func TestChatCompletionsPassthroughForOtherModels(t *testing.T) {
	const body = `{"model":"other-model","messages":[{"role":"user","content":"hello"}]}`
	var got provider.RawRequest
	s := New("fixture-key")
	t.Cleanup(s.Close)
	s.Update(map[string]Target{"p1": {Client: &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
		got = r
		return response("data: [DONE]\n\n"), nil
	}}}}, map[string]Profile{"fixture": {ID: "fixture-id", Models: []Model{{
		ProviderID: "p1", ID: "other-model", Model: provider.Model{ID: "other-model", Endpoint: "/chat/completions"},
	}}}})
	r := httptest.NewRequest(http.MethodPost, "/fixture/v1/chat/completions", strings.NewReader(body))
	r.Host = "127.0.0.1:39321"
	r.Header.Set("X-Api-Key", "fixture-key")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	out, _ := io.ReadAll(w.Result().Body)
	if w.Code != http.StatusOK || got.Endpoint != "/chat/completions" || string(got.Body) != body || string(out) != "data: [DONE]\n\n" {
		t.Fatalf("non-Gemini passthrough changed: %d, %s, %s", w.Code, got.Body, out)
	}
}
