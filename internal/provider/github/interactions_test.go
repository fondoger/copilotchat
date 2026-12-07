package github

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

func TestModelEndpointPrefersInteractionsOverChatCompletions(t *testing.T) {
	if got := modelEndpoint("gemini-4-neon", []string{"/chat/completions", "/interactions"}); got != "/interactions" {
		t.Fatalf("got %q, want /interactions", got)
	}
	if got := modelEndpoint("gpt-4o", []string{"/chat/completions"}); got != "/chat/completions" {
		t.Fatalf("got %q, want /chat/completions", got)
	}
	if got := modelEndpoint("claude-opus-5-5", []string{"/v1/messages", "/interactions", "/chat/completions"}); got != "/v1/messages" {
		t.Fatalf("got %q, want /v1/messages", got)
	}
}

func TestNativeInteractionsStreamAndReplay(t *testing.T) {
	var requests []map[string]any
	var endpoints []string
	var accepts []string

	client := NewClient("token")
	client.accountLoaded = true
	client.models["gemini-4-neon"] = provider.Model{
		ID:              "gemini-4-neon",
		Name:            "Gemini 4 Neon",
		Endpoint:        "/interactions",
		Endpoints:       []string{"/chat/completions", "/interactions"},
		Reasoning:       true,
		ThinkingEfforts: []string{"low", "medium", "high", "xhigh"},
		Tools:           true,
		Vision:          true,
		PDF:             true,
	}
	turn := 0
	client.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(body, &parsed)
		requests = append(requests, parsed)
		endpoints = append(endpoints, r.URL.Path)
		accepts = append(accepts, r.Header.Get("Accept"))
		turn++
		if turn == 1 {
			sse := strings.Join([]string{
				"event: interaction.created\ndata: {\"event_type\":\"interaction.created\",\"interaction\":{\"id\":\"\",\"model\":\"gemini-4-neon\"}}\n\n",
				"event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"thought\"}}\n\n",
				"event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"thought_summary\",\"content\":{\"type\":\"text\",\"text\":\"Checking weather.\"}}}\n\n",
				"event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"thought_signature\",\"signature\":\"SIG_NATIVE_1\"}}\n\n",
				"event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":0}\n\n",
				"event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":1,\"step\":{\"type\":\"function_call\",\"id\":\"call_1\",\"name\":\"get_weather\",\"arguments\":{}}}\n\n",
				"event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":1,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"city\\\":\\\"Tokyo\\\"}\"}}\n\n",
				"event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":1}\n\n",
				"event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"\",\"status\":\"requires_action\",\"model\":\"gemini-4-neon\",\"usage\":{\"total_input_tokens\":100,\"total_cached_tokens\":40,\"total_output_tokens\":12,\"total_thought_tokens\":28}}}\n\n",
				"event: done\ndata: [DONE]\n\n",
			}, "")
			return mockResponse(r, "text/event-stream", sse), nil
		}
		jsonBody := `{"id":"","status":"completed","model":"gemini-4-neon","steps":[{"type":"model_output","content":[{"type":"text","text":"12C sunny."}]}],"usage":{"total_input_tokens":150,"total_cached_tokens":100,"total_output_tokens":5,"total_thought_tokens":10}}`
		return mockResponse(r, "application/json", jsonBody), nil
	})}

	var reasoningOut, textOut strings.Builder
	comp1, err := client.StreamWithEvents(context.Background(), provider.Request{
		Model:           "gemini-4-neon",
		ReasoningEffort: "medium",
		Messages: []provider.Message{
			{Role: "system", Content: "Be helpful."},
			{Role: "user", Content: "Weather in Tokyo?", Attachments: []provider.Attachment{{Name: "doc.pdf", MIME: "application/pdf", Data: "JVBERi0="}}},
		},
		Tools: []provider.Tool{{Name: "get_weather", Description: "Weather", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}}},
	}, func(ev provider.StreamEvent) {
		switch ev.Kind {
		case provider.EventReasoning:
			reasoningOut.WriteString(ev.Delta)
		case provider.EventText:
			textOut.WriteString(ev.Delta)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if reasoningOut.String() != "Checking weather." {
		t.Fatalf("reasoning=%q", reasoningOut.String())
	}
	if len(comp1.ToolCalls) != 1 || comp1.ToolCalls[0].ID != "call_1" || comp1.ToolCalls[0].Name != "get_weather" {
		t.Fatalf("tool calls=%+v", comp1.ToolCalls)
	}
	if comp1.Usage.InputTokens != 100 || comp1.Usage.CachedInputTokens != 40 || comp1.Usage.OutputTokens != 40 {
		t.Fatalf("usage=%+v", comp1.Usage)
	}
	if comp1.Replay == nil || comp1.Replay.Protocol != "/interactions" {
		t.Fatalf("expected /interactions replay, got %+v", comp1.Replay)
	}

	// Turn 2 replays thought + function_call + function_result with name populated.
	comp2, err := client.StreamWithEvents(context.Background(), provider.Request{
		Model: "gemini-4-neon",
		Messages: []provider.Message{
			{Role: "system", Content: "Be helpful."},
			{Role: "user", Content: "Weather in Tokyo?"},
			comp1.AssistantMessage(),
			{Role: "tool", ToolCallID: "call_1", Content: "12C sunny"},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if comp2.Content != "12C sunny." || comp2.Usage.OutputTokens != 15 {
		t.Fatalf("comp2=%+v", comp2)
	}
	if endpoints[0] != "/interactions" || endpoints[1] != "/interactions" {
		t.Fatalf("endpoints=%v", endpoints)
	}
	req2Steps := requests[1]["input"].([]any)
	thoughtStep := req2Steps[1].(map[string]any)
	if thoughtStep["type"] != "thought" || thoughtStep["signature"] != "SIG_NATIVE_1" {
		t.Fatalf("turn 2 did not replay thought signature: %+v", req2Steps)
	}
	resultStep := req2Steps[3].(map[string]any)
	if resultStep["type"] != "function_result" || resultStep["name"] != "get_weather" || resultStep["call_id"] != "call_1" {
		t.Fatalf("turn 2 function_result missing name/call_id: %+v", resultStep)
	}

	// Forward sets Accept based on RawRequest.Stream without re-parsing the body.
	res, err := client.Forward(context.Background(), provider.RawRequest{
		Endpoint: "/interactions",
		Body:     []byte(`{"model":"gemini-4-neon","stream":false,"store":false,"input":"hi"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if accepts[len(accepts)-1] != "application/json" {
		t.Fatalf("expected Accept: application/json for non-streaming /interactions, got %q", accepts[len(accepts)-1])
	}
	res, err = client.Forward(context.Background(), provider.RawRequest{
		Endpoint: "/interactions",
		Stream:   true,
		Body:     []byte(`{"model":"gemini-4-neon","stream":true,"store":false,"input":"hi"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if accepts[len(accepts)-1] != "text/event-stream" {
		t.Fatalf("expected Accept: text/event-stream for streaming /interactions, got %q", accepts[len(accepts)-1])
	}
}

func TestNativeInteractionsPreservesLargeIntAndInitialModelOutput(t *testing.T) {
	var rawBodies []string
	client := NewClient("token")
	client.accountLoaded = true
	client.models["gemini-4-neon"] = provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}
	turn := 0
	client.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		rawBodies = append(rawBodies, string(body))
		turn++
		if turn == 1 {
			sse := strings.Join([]string{
				"event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"model_output\",\"content\":[{\"type\":\"text\",\"text\":\"Hello \"}]}}\n\n",
				"event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"world\"}}\n\n",
				"event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":0}\n\n",
				"event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":1,\"step\":{\"type\":\"function_call\",\"id\":\"call_int\",\"name\":\"lookup\",\"arguments\":{}}}\n\n",
				"event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":1,\"delta\":{\"type\":\"arguments_delta\",\"arguments\":\"{\\\"id\\\":9007199254740993}\"}}\n\n",
				"event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":1}\n\n",
				"event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"status\":\"requires_action\"}}\n\n",
			}, "")
			return mockResponse(r, "text/event-stream", sse), nil
		}
		return mockResponse(r, "application/json", `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"}]}]}`), nil
	})}

	var streamed strings.Builder
	comp1, err := client.StreamWithEvents(context.Background(), provider.Request{
		Model:    "gemini-4-neon",
		Messages: []provider.Message{{Role: "user", Content: "hi"}},
	}, func(ev provider.StreamEvent) {
		if ev.Kind == provider.EventText {
			streamed.WriteString(ev.Delta)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if streamed.String() != "Hello world" || comp1.Content != "Hello world" {
		t.Fatalf("lost initial model_output text: streamed=%q content=%q", streamed.String(), comp1.Content)
	}
	if len(comp1.ToolCalls) != 1 || comp1.ToolCalls[0].Arguments != `{"id":9007199254740993}` {
		t.Fatalf("large int precision lost in tool call: %+v", comp1.ToolCalls)
	}
	_, err = client.StreamWithEvents(context.Background(), provider.Request{
		Model: "gemini-4-neon",
		Messages: []provider.Message{
			{Role: "user", Content: "hi"},
			comp1.AssistantMessage(),
			{Role: "tool", ToolCallID: "call_int", Content: "ok"},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rawBodies[1], "9007199254740993") || !strings.Contains(rawBodies[1], "Hello world") {
		t.Fatalf("replay lost precision or initial text: %s", rawBodies[1])
	}
}
