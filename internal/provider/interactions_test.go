package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func fixtureInteractionModel() Model {
	return Model{ID: "fixture", Endpoint: InteractionsEndpoint, Vision: true, PDF: true, ThinkingEfforts: []string{"low", "high"}}
}

func TestInteractionsStreamAndSignedToolReplay(t *testing.T) {
	// Cover both SSE event names and JSON event types.
	stream := "event: interaction.created\ndata: {\"interaction\":{\"status\":\"in_progress\"}}\n\ndata: " + strings.Join([]string{
		`{"event_type":"step.start","index":0,"step":{"type":"thought"}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"Check "}}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"both."}}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig/"}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"native="}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`,
		`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"Before. "}}`,
		`{"event_type":"step.stop","index":1}`,
		`{"event_type":"step.start","index":2,"step":{"type":"function_call","id":"call_71","name":"mcp_lookup","arguments":{}}}`,
		`{"event_type":"step.start","index":3,"step":{"type":"function_call","id":"call_72","name":"mcp_other","arguments":{"key":42}}}`,
		`{"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"{\"key\":90071992"}}`,
		`{"event_type":"step.stop","index":3}`,
		`{"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"54740993}"}}`,
		`{"event_type":"step.stop","index":2}`,
		`{"event_type":"step.start","index":4,"step":{"type":"model_output","content":[{"type":"text","text":"After."}]}}`,
		`{"event_type":"step.stop","index":4}`,
		`{"event_type":"interaction.completed","interaction":{"status":"requires_action","usage":{"total_input_tokens":100,"total_cached_tokens":80,"total_output_tokens":5,"total_thought_tokens":10}}}`,
		`[DONE]`,
	}, "\n\ndata: ") + "\n\n"
	model := fixtureInteractionModel()
	backend := searchBackend{model: model, contentType: "text/event-stream", response: stream}
	user := Message{Role: "user", Content: "Use both tools"}
	var events []StreamEvent
	completion, err := NewEngine(backend).StreamWithEvents(context.Background(), Request{Model: model.ID, Messages: []Message{user}}, func(event StreamEvent) {
		events = append(events, event)
	})
	if err != nil {
		t.Fatal(err)
	}
	if completion.Content != "Before. After." || completion.Reasoning != "Check both." || completion.ReasoningOpaque != "" || completion.StopReason != "requires_action" {
		t.Fatalf("wrong completion: %+v", completion)
	}
	if want := []StreamEvent{{EventReasoning, "Check "}, {EventReasoning, "both."}, {EventText, "Before. "}, {EventText, "After."}}; !reflect.DeepEqual(events, want) {
		t.Fatalf("unexpected visible events: %+v", events)
	}
	wantCalls := []ToolCall{{"call_71", "mcp_lookup", `{"key":9007199254740993}`}, {"call_72", "mcp_other", `{"key":42}`}}
	if !reflect.DeepEqual(completion.ToolCalls, wantCalls) {
		t.Fatalf("tool IDs, names, or precision changed: %+v", completion.ToolCalls)
	}
	wantUsage := Usage{InputTokens: 100, CachedInputTokens: 80, OutputTokens: 15, Available: true, InputAvailable: true, CachedInputAvailable: true, OutputAvailable: true}
	if completion.Usage != wantUsage {
		t.Fatalf("wrong usage: %+v", completion.Usage)
	}
	if completion.Replay == nil || completion.Replay.Protocol != InteractionsEndpoint || completion.Replay.Model != model.ID || len(completion.Replay.Blocks) != 5 {
		t.Fatalf("missing native replay: %+v", completion.Replay)
	}
	// Persist/reload through the same provider.Message format used by desktop.
	encoded, err := json.Marshal(completion.AssistantMessage())
	if err != nil {
		t.Fatal(err)
	}
	var assistant Message
	if err := json.Unmarshal(encoded, &assistant); err != nil {
		t.Fatal(err)
	}
	request := Request{Model: model.ID, Messages: []Message{user, assistant,
		{Role: "tool", ToolCallID: "call_72", Content: "failed", ToolResultError: true},
		{Role: "tool", ToolCallID: "call_71", Content: "worked"},
	}}
	body, _, err := RequestBody(request, model)
	if err != nil {
		t.Fatal(err)
	}
	steps := body["input"].([]interactionStep)
	if len(steps) != 8 || steps[1].Signature != "sig/native=" || steps[6].Name != "mcp_other" || steps[6].CallID != "call_72" || !steps[6].IsError || steps[7].Name != "mcp_lookup" || steps[7].CallID != "call_71" || steps[7].IsError {
		t.Fatalf("signed assistant or tool results changed: %+v", steps)
	}
	for index, block := range completion.Replay.Blocks {
		if raw, _ := json.Marshal(steps[1+index]); string(raw) != string(block) {
			t.Fatalf("step %d changed on replay: %s != %s", index, raw, block)
		}
	}

	request.Model, model.ID = "switch-model", "switch-model"
	body, _, err = RequestBody(request, model)
	if err != nil {
		t.Fatal(err)
	}
	steps = body["input"].([]interactionStep)
	if len(steps) != 7 || steps[1].Type != "model_output" || steps[2].Signature != skipInteractionThoughtSignature || steps[3].ID != "call_71" || steps[4].ID != "call_72" {
		t.Fatalf("cross-model replay did not substitute only one signature: %+v", steps)
	}
}

func TestInteractionsRequestAttachmentsAndThinking(t *testing.T) {
	model := fixtureInteractionModel()
	request := Request{Model: model.ID, ReasoningEffort: "high", Tools: []Tool{{Name: "z_search"}, {Name: "a_lookup"}}, Messages: []Message{
		{Role: "system", Content: "Instruction one"}, {Role: "system", Content: "Instruction two"},
		{Role: "user", Content: "Look at these files", Attachments: []Attachment{{Name: "pic.png", MIME: "image/png", Data: "AAAA"}, {Name: "file.pdf", MIME: "application/pdf", Data: "AAAA"}, {Name: "note.txt", MIME: "text/plain", Data: "bm90ZQ=="}}},
	}}
	body, vision, err := RequestBody(request, model)
	if err != nil {
		t.Fatal(err)
	}
	if !vision || body["stream"] != true || body["store"] != false || body["system_instruction"] != "Instruction one\n\nInstruction two" || body["messages"] != nil {
		t.Fatalf("wrong Interactions envelope: %#v", body)
	}
	if got := body["generation_config"]; !reflect.DeepEqual(got, map[string]any{"thinking_level": "high", "thinking_summaries": "auto"}) {
		t.Fatalf("wrong thinking generation configuration: %#v", got)
	}
	parts := body["input"].([]interactionStep)[0].Content
	if len(parts) != 3 || !strings.Contains(*parts[0].Text, "Attachment: note.txt ---\nnote") || parts[1].Type != "image" || parts[1].MIMEType != "image/png" || parts[1].Data != "AAAA" || parts[2].Type != "document" || parts[2].MIMEType != "application/pdf" || parts[2].Data != "AAAA" {
		t.Fatalf("wrong attachment content: %+v", parts)
	}
	tools := body["tools"].([]any)
	if got := tools[0].(map[string]any); len(tools) != 2 || got["type"] != "function" || got["name"] != "a_lookup" || got["parameters"] == nil || got["strict"] != nil || request.Tools[0].Name != "z_search" {
		t.Fatalf("wrong tool definitions: %+v", tools)
	}
	request.ReasoningEffort = ""
	body, _, err = RequestBody(request, model)
	if err != nil || !reflect.DeepEqual(body["generation_config"], map[string]any{"thinking_summaries": "auto"}) {
		t.Fatalf("default effort should still request summaries: %#v, %v", body, err)
	}
	request.ReasoningEffort = "unadvertised"
	if _, _, err := RequestBody(request, model); err == nil || !strings.Contains(err.Error(), "does not advertise reasoning effort") {
		t.Fatalf("unadvertised effort passed validation: %v", err)
	}
	request.ReasoningEffort, request.ThinkingBudgetTokens, model.MaxThinkingBudget = "", 4096, 8192
	if _, _, err := RequestBody(request, model); err == nil || !strings.Contains(err.Error(), "does not support an explicit thinking budget") {
		t.Fatalf("explicit budget passed validation: %v", err)
	}
}

func TestInteractionsTerminalSnapshotsAndErrors(t *testing.T) {
	const complete = `{"status":"completed","steps":[{"type":"thought","signature":"opaque"},{"type":"model_output","content":[{"type":"text","text":"Answer."}]}],"usage":{"total_input_tokens":12,"total_output_tokens":2,"total_thought_tokens":4}}`
	const partial = `data: {"event_type":"step.start","index":0,"step":{"type":"model_output","content":[{"type":"text","text":"Answer."}]}}` + "\n\n"
	const invalidTool = `data: {"event_type":"step.start","index":0,"step":{"type":"function_call","id":"c1","name":"tool","arguments":{}}}` + "\n\n" +
		`data: {"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"[1,2]"}}` + "\n\n" +
		`data: {"event_type":"step.stop","index":0}` + "\n\n"
	for _, tc := range []struct {
		name, contentType, response, wantText, wantError string
		wantEOF                                          bool
	}{
		{"JSON response", "application/json", complete, "Answer.", "", false},
		{"terminal SSE snapshot", "text/event-stream", "event: interaction.completed\ndata: {\"interaction\":" + complete + "}\n\n", "Answer.", "", false},
		{"upstream SSE error", "text/event-stream", "event: error\ndata: {\"error\":{\"message\":\"missing thought signature\"}}\n\n", "", "missing thought signature", false},
		{"failed interaction", "text/event-stream", partial + "event: interaction.failed\ndata: {\"interaction\":{\"error\":{\"message\":\"model unavailable\"}}}\n\n", "Answer.", "model unavailable", false},
		{"upstream JSON error", "application/json", `{"error":{"message":"unknown model"}}`, "", "unknown model", false},
		{"EOF", "text/event-stream", partial, "Answer.", "before completion", true},
		{"premature DONE", "text/event-stream", partial + "data: [DONE]\n\n", "Answer.", "before completion", true},
		{"open step at completion", "text/event-stream", partial + "event: interaction.completed\ndata: {\"interaction\":{\"status\":\"completed\"}}\n\n", "Answer.", "unfinished steps", false},
		{"invalid tool arguments", "text/event-stream", invalidTool + "event: interaction.completed\ndata: {\"interaction\":{\"status\":\"requires_action\"}}\n\n", "", "invalid tool call", false},
		{"truncated tool at output limit", "text/event-stream", strings.Replace(invalidTool, "[1,2]", `{\"n\":`, 1) + "event: interaction.completed\ndata: {\"interaction\":{\"status\":\"incomplete\",\"usage\":{\"total_thought_tokens\":6}}}\n\n", "", "output limit", false},
		{"output limit", "text/event-stream", partial + "event: interaction.completed\ndata: {\"interaction\":{\"status\":\"incomplete\",\"usage\":{\"total_input_tokens\":12,\"total_thought_tokens\":6}}}\n\n", "Answer.", "output limit", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := fixtureInteractionModel()
			backend := searchBackend{model: model, contentType: tc.contentType, response: tc.response}
			completion, err := NewEngine(backend).StreamWithTools(context.Background(), Request{Model: model.ID, Messages: []Message{{Role: "user", Content: "question"}}}, nil)
			if completion.Content != tc.wantText {
				t.Fatalf("content: got %q, want %q", completion.Content, tc.wantText)
			}
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || errors.Is(err, io.ErrUnexpectedEOF) != tc.wantEOF || completion.Replay != nil {
					t.Fatalf("wanted error %q with no replay, got %v (%+v)", tc.wantError, err, completion)
				}
				if strings.Contains(tc.wantError, "output limit") && (completion.StopReason != "incomplete" || completion.Usage.OutputTokens != 6 || !completion.Usage.OutputAvailable || len(completion.ToolCalls) != 0) {
					t.Fatalf("did not account for thoughts after incomplete output: %+v", completion)
				}
				return
			}
			if err != nil || completion.Replay == nil || len(completion.Replay.Blocks) != 2 || completion.Reasoning != "" || !completion.Usage.CachedInputAvailable || completion.Usage.CachedInputTokens != 0 || completion.Usage.OutputTokens != 6 {
				t.Fatalf("expected native replay and usage without visible signature: %+v (%v)", completion, err)
			}
		})
	}
}
