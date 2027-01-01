package localproxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

func interactionsSSE(events ...string) string {
	var b strings.Builder
	for _, ev := range events {
		var m struct {
			EventType string `json:"event_type"`
		}
		_ = json.Unmarshal([]byte(ev), &m)
		if m.EventType != "" {
			b.WriteString("event: " + m.EventType + "\n")
		}
		b.WriteString("data: " + ev + "\n\n")
	}
	b.WriteString("event: done\ndata: [DONE]\n\n")
	return b.String()
}

func TestNormalizeToolSchema(t *testing.T) {
	raw := object{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"$id":     "https://example.com/s",
		"$comment": "drop me",
		"type":    "object",
		"properties": object{
			"count": object{
				"type":             "integer",
				"minimum":          json.Number("1"),
				"exclusiveMinimum": true,
			},
			"nullable": object{
				"type":  []any{"string", "null"},
				"anyOf": []any{object{"minLength": json.Number("1")}},
			},
			"tuple": object{
				"type":  "array",
				"items": []any{object{"type": "string"}, object{"type": "integer"}},
			},
		},
		"required": []any{"count", "ghost_field"},
	}
	got := normalizeToolSchema(raw)
	if _, ok := got["$schema"]; ok {
		t.Fatalf("$schema must be stripped: %v", got)
	}
	if !reflect.DeepEqual(got["required"], []any{"count"}) {
		t.Fatalf("undeclared required field not pruned: %v", got["required"])
	}
	props := obj(got["properties"])
	count := obj(props["count"])
	if count["exclusiveMinimum"] != json.Number("1") || count["minimum"] != nil {
		t.Fatalf("Draft-04 boolean exclusiveMinimum not converted: %v", count)
	}
	nullable := obj(props["nullable"])
	if len(array(nullable["allOf"])) != 2 || nullable["anyOf"] != nil {
		t.Fatalf("type array + anyOf must combine via allOf: %v", nullable)
	}
	tuple := obj(props["tuple"])
	if len(array(tuple["prefixItems"])) != 2 || tuple["items"] != nil {
		t.Fatalf("tuple items array must become prefixItems: %v", tuple)
	}
}

func TestInteractionsThinkingLevelClamping(t *testing.T) {
	gemini4 := []string{"low", "medium", "high", "xhigh"}
	cases := []struct {
		effort string
		want   string
	}{
		{"xhigh", "xhigh"},
		{"max", "xhigh"},
		{"medium", "medium"},
		{"minimal", "low"},
		{"none", "low"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := interactionsThinkingLevel(tc.effort, gemini4); got != tc.want {
			t.Errorf("effort=%q: got %q, want %q", tc.effort, got, tc.want)
		}
	}
}

func TestMessagesToInteractionsRequestAndReplay(t *testing.T) {
	model := provider.Model{
		ID:              "gemini-4-neon",
		Endpoints:       []string{"/chat/completions", "/interactions"},
		Reasoning:       true,
		ThinkingEfforts: []string{"low", "medium", "high", "xhigh"},
		MaxOutputTokens: 65536,
		Vision:          true,
		PDF:             true,
	}

	reqBody := []byte(`{
		"model": "github-copilot/gemini-4-neon",
		"stream": true,
		"max_tokens": 4096,
		"temperature": 0.4,
		"stop_sequences": ["DONE"],
		"system": [{"type": "text", "text": "Be concise."}],
		"output_config": {
			"effort": "max",
			"format": {
				"type": "json_schema",
				"schema": {"type": "object", "properties": {"ok": {"type": "boolean"}}, "required": ["ok", "missing"]}
			}
		},
		"tools": [
			{
				"name": "get_weather",
				"description": "Get weather.",
				"input_schema": {
					"type": "object",
					"properties": {"city": {"type": "string"}},
					"required": ["city", "undeclared"]
				}
			}
		],
		"tool_choice": {"type": "tool", "name": "get_weather"},
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "Check this."},
					{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "iVBORw=="}},
					{"type": "document", "source": {"type": "base64", "media_type": "application/pdf", "data": "JVBERi0="}}
				]
			},
			{
				"role": "assistant",
				"content": [
					{"type": "thinking", "thinking": "Foreign model thought", "signature": "anthropic-sig-not-ours"},
					{"type": "text", "text": "Calling weather."},
					{"type": "tool_use", "id": "call_1", "name": "get_weather", "input": {"city": "Tokyo", "id": 9007199254740993}}
				]
			},
			{
				"role": "user",
				"content": [
					{"type": "tool_result", "tool_use_id": "call_1", "is_error": true, "content": "Timeout"}
				]
			}
		]
	}`)

	encoded, stream, _, err := messagesToInteractionsRequest(reqBody, model)
	if err != nil {
		t.Fatal(err)
	}
	if !stream {
		t.Fatal("expected stream=true")
	}
	got := parsed(t, string(encoded))
	if got["model"] != "gemini-4-neon" || got["store"] != false || got["stream"] != true {
		t.Fatalf("unexpected envelope: %s", encoded)
	}
	if got["system_instruction"] != "Be concise." {
		t.Fatalf("unexpected system_instruction: %v", got["system_instruction"])
	}
	gc := obj(got["generation_config"])
	if gc["thinking_level"] != "xhigh" || gc["thinking_summaries"] != "auto" {
		t.Fatalf("unexpected thinking config: %v", gc)
	}
	if gc["temperature"] != nil {
		t.Fatalf("reasoning model must omit sampling controls: %v", gc)
	}
	if !reflect.DeepEqual(gc["stop_sequences"], []any{"DONE"}) {
		t.Fatalf("unexpected stop_sequences: %v", gc["stop_sequences"])
	}
	wantChoice := object{"allowed_tools": object{"mode": "any", "tools": []any{"get_weather"}}}
	if !reflect.DeepEqual(gc["tool_choice"], wantChoice) {
		t.Fatalf("unexpected tool_choice: %#v", gc["tool_choice"])
	}
	if got["response_mime_type"] != "application/json" || obj(got["response_format"]) == nil {
		t.Fatalf("expected response_format and response_mime_type: %s", encoded)
	}
	if !reflect.DeepEqual(obj(got["response_format"])["required"], []any{"ok"}) {
		t.Fatalf("expected normalized response_format required: %v", got["response_format"])
	}

	steps := array(got["input"])
	if len(steps) != 5 {
		t.Fatalf("expected 5 steps (user_input, model_output, skip thought, function_call, function_result), got %d: %s", len(steps), encoded)
	}
	uParts := array(obj(steps[0])["content"])
	if len(uParts) != 3 || obj(uParts[1])["type"] != "image" || obj(uParts[2])["type"] != "document" || obj(uParts[2])["mime_type"] != "application/pdf" {
		t.Fatalf("unexpected multimodal user_input: %v", uParts)
	}
	if obj(steps[1])["type"] != "model_output" {
		t.Fatalf("expected model_output at step 1, got %v", steps[1])
	}
	if obj(steps[2])["type"] != "thought" || obj(steps[2])["signature"] != skipThoughtSignature {
		t.Fatalf("expected skip thought sentinel before foreign tool call, got %v", steps[2])
	}
	fc := obj(steps[3])
	if fc["type"] != "function_call" || fc["id"] != "call_1" || fc["name"] != "get_weather" {
		t.Fatalf("unexpected function_call: %v", fc)
	}
	if obj(fc["arguments"])["id"] != json.Number("9007199254740993") {
		t.Fatalf("function_call arguments must be object preserving 64-bit precision: %v", fc["arguments"])
	}
	fr := obj(steps[4])
	if fr["type"] != "function_result" || fr["call_id"] != "call_1" || fr["name"] != "get_weather" || fr["result"] != "Timeout" || fr["is_error"] != true {
		t.Fatalf("unexpected function_result: %v", fr)
	}
}

func TestInteractionsToMessagesStreamAndRoundTripThoughtSignature(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Reasoning: true, ThinkingEfforts: []string{"low", "medium", "high", "xhigh"}}
	sseBody := interactionsSSE(
		`{"event_type":"interaction.created","interaction":{"id":"","model":"gemini-4-neon","object":"interaction"}}`,
		`{"event_type":"interaction.status_update","status":"in_progress"}`,
		`{"event_type":"step.start","index":0,"step":{"type":"thought"}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"Need Tokyo weather."}}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"SIG_PART_1_"}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"SIG_PART_2"}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`,
		`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"Checking Tokyo."}}`,
		`{"event_type":"step.stop","index":1}`,
		`{"event_type":"step.start","index":2,"step":{"type":"function_call","id":"call_99","name":"get_weather","arguments":{}}}`,
		`{"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"{\"city\":"}}`,
		`{"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"\"Tokyo\"}"}}`,
		`{"event_type":"step.stop","index":2}`,
		`{"event_type":"interaction.completed","interaction":{"id":"","status":"requires_action","model":"gemini-4-neon","usage":{"total_input_tokens":1000,"total_cached_tokens":800,"total_output_tokens":30,"total_thought_tokens":50,"total_tokens":1080}}}`,
	)

	w := httptest.NewRecorder()
	resp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sseBody)),
	}
	writeInteractionsMessagesResponse(w, resp, "github-copilot/gemini-4-neon", "gemini-4-neon", true, nil)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}

	var signature, stopReason string
	var usage object
	var thinking, textOut, partialJSON strings.Builder
	for _, block := range strings.Split(w.Body.String(), "\n\n") {
		if !strings.Contains(block, "data: ") {
			continue
		}
		for _, line := range strings.Split(block, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				ev := parsed(t, data)
				switch text(ev["type"]) {
				case "content_block_delta":
					d := obj(ev["delta"])
					switch text(d["type"]) {
					case "thinking_delta":
						thinking.WriteString(text(d["thinking"]))
					case "signature_delta":
						signature = text(d["signature"])
					case "text_delta":
						textOut.WriteString(text(d["text"]))
					case "input_json_delta":
						partialJSON.WriteString(text(d["partial_json"]))
					}
				case "message_delta":
					stopReason = text(obj(ev["delta"])["stop_reason"])
					usage = obj(ev["usage"])
				}
			}
		}
	}

	if thinking.String() != "Need Tokyo weather." || textOut.String() != "Checking Tokyo." || partialJSON.String() != `{"city":"Tokyo"}` {
		t.Fatalf("unexpected stream content: thinking=%q text=%q args=%q", thinking.String(), textOut.String(), partialJSON.String())
	}
	if stopReason != "tool_use" {
		t.Fatalf("stop_reason=%q, want tool_use", stopReason)
	}
	if number(usage["input_tokens"]) != 200 || number(usage["cache_read_input_tokens"]) != 800 || number(usage["output_tokens"]) != 80 {
		t.Fatalf("unexpected usage: %v", usage)
	}
	if !strings.HasPrefix(signature, interactionsMessagesThoughtPrefix) {
		t.Fatalf("expected interactions signature prefix, got %q", signature)
	}

	// Turn 2 replay with same model preserves exact raw thought signature.
	turn2Req, _ := json.Marshal(object{
		"model":  "gemini-4-neon",
		"stream": false,
		"messages": []any{
			object{"role": "user", "content": "Weather in Tokyo?"},
			object{"role": "assistant", "content": []any{
				object{"type": "thinking", "thinking": "Need Tokyo weather.", "signature": signature},
				object{"type": "text", "text": "Checking Tokyo."},
				object{"type": "tool_use", "id": "call_99", "name": "get_weather", "input": object{"city": "Tokyo"}},
			}},
			object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "call_99", "content": "12C sunny"},
			}},
		},
	})
	replayed, _, _, err := messagesToInteractionsRequest(turn2Req, model)
	if err != nil {
		t.Fatal(err)
	}
	steps := array(parsed(t, string(replayed))["input"])
	if obj(steps[1])["type"] != "thought" || obj(steps[1])["signature"] != "SIG_PART_1_SIG_PART_2" {
		t.Fatalf("expected exact thought signature replay, got: %s", replayed)
	}

	// Switching to a different model drops the signature and inserts skip sentinel.
	otherModel := provider.Model{ID: "gemini-4-hydrogen", Endpoint: "/interactions"}
	replayedOther, _, _, err := messagesToInteractionsRequest(turn2Req, otherModel)
	if err != nil {
		t.Fatal(err)
	}
	otherSteps := array(parsed(t, string(replayedOther))["input"])
	if obj(otherSteps[2])["type"] != "thought" || obj(otherSteps[2])["signature"] != skipThoughtSignature {
		t.Fatalf("cross-model replay must insert skip sentinel, got: %s", replayedOther)
	}
}

func TestInteractionsStreamErrorsAndPrematureEOF(t *testing.T) {
	t.Run("in-stream error before first step returns HTTP 400", func(t *testing.T) {
		sseBody := interactionsSSE(
			`{"event_type":"interaction.created","interaction":{"id":"","model":"gemini-4-neon"}}`,
			`{"event_type":"error","error":{"code":"invalid_request","message":"Function call is missing a thought_signature"}}`,
		)
		w := httptest.NewRecorder()
		resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sseBody))}
		writeInteractionsMessagesResponse(w, resp, "gemini-4-neon", "gemini-4-neon", true, nil)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "missing a thought_signature") {
			t.Fatalf("expected HTTP 400 with error message, got status=%d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("EOF before interaction.completed fails stream", func(t *testing.T) {
		sseBody := "event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"model_output\"}}\n\n" +
			"event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"partial\"}}\n\n"
		w := httptest.NewRecorder()
		resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sseBody))}
		writeInteractionsMessagesResponse(w, resp, "gemini-4-neon", "gemini-4-neon", true, nil)
		if !strings.Contains(w.Body.String(), "event: error") || !strings.Contains(w.Body.String(), "interaction.completed") {
			t.Fatalf("expected SSE error on premature EOF, got: %s", w.Body.String())
		}
	})

	t.Run("non-stream client with SSE upstream accumulates full message", func(t *testing.T) {
		sseBody := interactionsSSE(
			`{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
			`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"OK."}}`,
			`{"event_type":"step.stop","index":0}`,
			`{"event_type":"interaction.completed","interaction":{"id":"","status":"completed","model":"gemini-4-neon","usage":{"total_input_tokens":40,"total_output_tokens":3,"total_thought_tokens":10}}}`,
		)
		w := httptest.NewRecorder()
		resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sseBody))}
		writeInteractionsMessagesResponse(w, resp, "gemini-4-neon", "gemini-4-neon", false, nil)
		if w.Code != 200 {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		msg := parsed(t, w.Body.String())
		if text(msg["stop_reason"]) != "end_turn" || text(obj(array(msg["content"])[0])["text"]) != "OK." {
			t.Fatalf("unexpected accumulated message: %s", w.Body.String())
		}
	})
}

func TestResponsesToInteractionsRoundTrip(t *testing.T) {
	model := provider.Model{
		ID:              "gemini-4-neon",
		Endpoints:       []string{"/chat/completions", "/interactions"},
		Reasoning:       true,
		ThinkingEfforts: []string{"low", "medium", "high", "xhigh"},
		Vision:          true,
		PDF:             true,
	}

	reqBody := []byte(`{
		"model": "gemini-4-neon",
		"stream": true,
		"instructions": "Use tools.",
		"max_output_tokens": 2048,
		"reasoning": {"effort": "high"},
		"tools": [
			{"type": "function", "name": "read_file", "description": "Read file", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]}},
			{"type": "custom", "name": "apply_patch", "description": "Apply patch"}
		],
		"tool_choice": {"type": "allowed_tools", "mode": "required", "tools": [{"type": "function", "name": "read_file"}]},
		"input": [
			{"type": "message", "role": "user", "content": [
				{"type": "input_text", "text": "Inspect"},
				{"type": "input_image", "image_url": "data:image/png;base64,iVBORw=="},
				{"type": "input_file", "file_data": "data:application/pdf;base64,JVBERi0="}
			]},
			{"type": "custom_tool_call", "call_id": "call_p1", "name": "apply_patch", "input": "*** Begin Patch\n*** End Patch"},
			{"type": "custom_tool_call_output", "call_id": "call_p1", "output": "patched"}
		]
	}`)

	encoded, stream, bridge, err := responsesToInteractionsRequest(reqBody, model)
	if err != nil {
		t.Fatal(err)
	}
	if !stream || !bridge.custom["apply_patch"] {
		t.Fatalf("unexpected bridge state: stream=%v custom=%v", stream, bridge.custom)
	}
	got := parsed(t, string(encoded))
	if got["system_instruction"] != "Use tools." || got["store"] != false {
		t.Fatalf("unexpected request: %s", encoded)
	}
	gc := obj(got["generation_config"])
	if gc["thinking_level"] != "high" || gc["thinking_summaries"] != "auto" {
		t.Fatalf("unexpected generation_config: %v", gc)
	}
	wantChoice := object{"allowed_tools": object{"mode": "any", "tools": []any{"read_file"}}}
	if !reflect.DeepEqual(gc["tool_choice"], wantChoice) {
		t.Fatalf("unexpected tool_choice: %#v", gc["tool_choice"])
	}
	steps := array(got["input"])
	if len(steps) != 4 || obj(steps[1])["type"] != "thought" || obj(steps[1])["signature"] != skipThoughtSignature {
		t.Fatalf("expected skip sentinel before unsigned custom tool call: %s", encoded)
	}
	if obj(steps[2])["type"] != "function_call" || obj(obj(steps[2])["arguments"])["input"] != "*** Begin Patch\n*** End Patch" {
		t.Fatalf("unexpected custom tool call step: %v", steps[2])
	}
	if obj(steps[3])["type"] != "function_result" || obj(steps[3])["name"] != "apply_patch" || obj(steps[3])["result"] != "patched" {
		t.Fatalf("unexpected function_result: %v", steps[3])
	}

	// Stream response back to Responses SSE with thought + text + custom tool call.
	sseBody := interactionsSSE(
		`{"event_type":"step.start","index":0,"step":{"type":"thought"}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_summary","content":{"type":"text","text":"Applying change"}}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"RESP_SIG_1"}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`,
		`{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"Patching now."}}`,
		`{"event_type":"step.stop","index":1}`,
		`{"event_type":"step.start","index":2,"step":{"type":"function_call","id":"call_p2","name":"apply_patch","arguments":{}}}`,
		`{"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":"{\"input\":\"diff\"}"}}`,
		`{"event_type":"step.stop","index":2}`,
		`{"event_type":"interaction.completed","interaction":{"id":"","status":"requires_action","model":"gemini-4-neon","usage":{"total_input_tokens":500,"total_cached_tokens":300,"total_output_tokens":20,"total_thought_tokens":40}}}`,
	)
	w := httptest.NewRecorder()
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sseBody))}
	writeInteractionsResponsesResponse(w, resp, "gemini-4-neon", "gemini-4-neon", true, bridge)
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}

	var completedResp object
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			ev := parsed(t, data)
			if text(ev["type"]) == "response.completed" {
				completedResp = obj(ev["response"])
			}
		}
	}
	if completedResp == nil {
		t.Fatalf("missing response.completed: %s", w.Body.String())
	}
	output := array(completedResp["output"])
	if len(output) != 3 || obj(output[0])["type"] != "reasoning" || obj(output[1])["type"] != "message" || obj(output[2])["type"] != "custom_tool_call" {
		t.Fatalf("unexpected Responses output items: %v", output)
	}
	if obj(output[2])["input"] != "diff" {
		t.Fatalf("expected restored custom_tool_call input, got %v", output[2])
	}
	usage := obj(completedResp["usage"])
	if number(usage["input_tokens"]) != 500 || number(usage["output_tokens"]) != 60 || number(obj(usage["input_tokens_details"])["cached_tokens"]) != 300 || number(obj(usage["output_tokens_details"])["reasoning_tokens"]) != 40 {
		t.Fatalf("unexpected Responses usage: %v", usage)
	}

	// Turn 2 replay restores reasoning encrypted_content into thought step.
	encSig := text(obj(output[0])["encrypted_content"])
	turn2, _ := json.Marshal(object{
		"model":  "gemini-4-neon",
		"stream": false,
		"input": []any{
			object{"type": "message", "role": "user", "content": "Inspect"},
			object{"type": "reasoning", "id": "rs_1", "summary": []any{object{"type": "summary_text", "text": "Applying change"}}, "encrypted_content": encSig},
			object{"type": "custom_tool_call", "call_id": "call_p2", "name": "apply_patch", "input": "diff"},
			object{"type": "custom_tool_call_output", "call_id": "call_p2", "output": "ok"},
		},
	})
	encoded2, _, _, err := responsesToInteractionsRequest(turn2, model)
	if err != nil {
		t.Fatal(err)
	}
	steps2 := array(parsed(t, string(encoded2))["input"])
	if obj(steps2[1])["type"] != "thought" || obj(steps2[1])["signature"] != "RESP_SIG_1" {
		t.Fatalf("expected replayed thought signature on turn 2, got: %s", encoded2)
	}
}

func TestMessagesInteractionsDeferredToolTrampolineAndErrorReminder(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}
	toolsDecl := []any{
		object{"name": "Read", "description": "Read file", "input_schema": object{"type": "object", "properties": object{"path": object{"type": "string"}}, "required": []any{"path"}}},
		object{"name": "ToolSearch", "description": "Search tools", "input_schema": object{"type": "object", "properties": object{"query": object{"type": "string"}}, "required": []any{"query"}}},
		object{"name": "SendMessage", "description": "Send a message", "defer_loading": true, "input_schema": object{"type": "object", "properties": object{"recipient": object{"type": "string"}, "body": object{"type": "string"}}, "required": []any{"recipient", "body"}}},
	}

	// Turn 1: before discovery. Top-level tools has [Read, ToolSearch, invoke_deferred_tool].
	turn1Body, _ := json.Marshal(object{
		"model":    "gemini-4-neon",
		"stream":   false,
		"tools":    toolsDecl,
		"messages": []any{object{"role": "user", "content": "Find SendMessage"}},
	})
	enc1, _, _, err := messagesToInteractionsRequest(turn1Body, model)
	if err != nil {
		t.Fatal(err)
	}
	tools1JSON, _ := json.Marshal(parsed(t, string(enc1))["tools"])

	// Turn 2: ToolSearch returns tool_reference("SendMessage"). Top-level tools MUST remain byte-identical!
	turn2Body, _ := json.Marshal(object{
		"model":  "gemini-4-neon",
		"stream": true,
		"tools":  toolsDecl,
		"messages": []any{
			object{"role": "user", "content": "Find SendMessage"},
			object{"role": "assistant", "content": []any{object{"type": "tool_use", "id": "call_s1", "name": "ToolSearch", "input": object{"query": "SendMessage"}}}},
			object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "call_s1", "content": []any{object{"type": "tool_reference", "tool_name": "SendMessage"}}}}},
		},
	})
	enc2, _, tramp2, err := messagesToInteractionsRequest(turn2Body, model)
	if err != nil {
		t.Fatal(err)
	}
	tools2JSON, _ := json.Marshal(parsed(t, string(enc2))["tools"])
	if string(tools1JSON) != string(tools2JSON) {
		t.Fatalf("top-level tools mutated after discovery:\n1: %s\n2: %s", tools1JSON, tools2JSON)
	}
	steps2 := array(parsed(t, string(enc2))["input"])
	if !strings.Contains(text(obj(steps2[len(steps2)-1])["result"]), `Loaded deferred tool "SendMessage".`) {
		t.Fatalf("expected inline schema expansion for SendMessage: %s", enc2)
	}

	// Upstream responds with trampoline call in SSE -> unwrapped to SendMessage.
	sseBody := interactionsSSE(
		`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_m1","name":"invoke_deferred_tool","arguments":{}}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"name\":\"SendMessage\",\"arguments\":{\"recipient\":\"alice\",\"body\":\"hi\"}}"}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"interaction.completed","interaction":{"id":"","status":"requires_action","model":"gemini-4-neon","usage":{"total_input_tokens":100,"total_output_tokens":10}}}`,
	)
	w := httptest.NewRecorder()
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sseBody))}
	writeInteractionsMessagesResponse(w, resp, "gemini-4-neon", "gemini-4-neon", true, tramp2)
	if !strings.Contains(w.Body.String(), `"name":"SendMessage"`) || strings.Contains(w.Body.String(), `"invoke_deferred_tool"`) {
		t.Fatalf("expected unwrapped SendMessage tool_use, got: %s", w.Body.String())
	}

	// Turn 3: SendMessage call errored -> re-wrapped to invoke_deferred_tool + error schema reminder attached!
	turn3Body, _ := json.Marshal(object{
		"model":  "gemini-4-neon",
		"stream": false,
		"tools":  toolsDecl,
		"messages": []any{
			object{"role": "user", "content": "Find SendMessage"},
			object{"role": "assistant", "content": []any{object{"type": "tool_use", "id": "call_s1", "name": "ToolSearch", "input": object{"query": "SendMessage"}}}},
			object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "call_s1", "content": []any{object{"type": "tool_reference", "tool_name": "SendMessage"}}}}},
			object{"role": "assistant", "content": []any{object{"type": "tool_use", "id": "call_m1", "name": "SendMessage", "input": object{"recipient": "alice"}}}},
			object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "call_m1", "is_error": true, "content": "missing required field body"}}},
		},
	})
	enc3, _, _, err := messagesToInteractionsRequest(turn3Body, model)
	if err != nil {
		t.Fatal(err)
	}
	steps3 := array(parsed(t, string(enc3))["input"])
	lastStep := obj(steps3[len(steps3)-1])
	prevStep := obj(steps3[len(steps3)-2])
	if prevStep["type"] != "function_call" || prevStep["name"] != "invoke_deferred_tool" {
		t.Fatalf("expected re-wrapped trampoline call, got: %v", prevStep)
	}
	if lastStep["type"] != "function_result" || lastStep["name"] != "invoke_deferred_tool" || lastStep["is_error"] != true {
		t.Fatalf("expected function_result matching trampoline name and is_error, got: %v", lastStep)
	}
	if !strings.Contains(text(lastStep["result"]), `Deferred tool "SendMessage" schema reference:`) {
		t.Fatalf("expected error schema reminder in function_result, got: %v", lastStep["result"])
	}
}

func TestResponsesInteractionsDeferredToolTrampolineWithNamespace(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}
	reqBody := []byte(`{
		"model": "gemini-4-neon",
		"stream": false,
		"tools": [
			{"type": "tool_search", "execution": "client", "parameters": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"]}}
		],
		"input": [
			{"type": "message", "role": "user", "content": "Lookup cust-77"},
			{"type": "tool_search_call", "call_id": "s1", "execution": "client", "arguments": {"query": "crm"}},
			{"type": "tool_search_output", "call_id": "s1", "execution": "client", "status": "completed", "tools": [
				{"type": "namespace", "name": "crm", "tools": [
					{"type": "function", "name": "lookup_customer", "description": "Lookup", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}, "required": ["id"]}}
				]}
			]}
		]
	}`)

	enc, _, bridge, err := responsesToInteractionsRequest(reqBody, model)
	if err != nil {
		t.Fatal(err)
	}
	reqObj := parsed(t, string(enc))
	tools := array(reqObj["tools"])
	if len(tools) != 2 || obj(tools[1])["name"] != "invoke_deferred_tool" {
		t.Fatalf("expected [search_alias, invoke_deferred_tool], got: %v", tools)
	}
	alias := bridge.tools.names[toolIdentity{namespace: "crm", name: "lookup_customer", kind: "function"}]
	if alias == "" {
		t.Fatal("missing namespace tool alias")
	}

	// Upstream invokes trampoline with the alias -> restored to function_call with namespace="crm", name="lookup_customer".
	interResp := object{
		"id":     "",
		"status": "requires_action",
		"steps": []any{
			object{"type": "function_call", "id": "call_77", "name": "invoke_deferred_tool", "arguments": object{"name": alias, "arguments": object{"id": "cust-77"}}},
		},
		"usage": object{"total_input_tokens": 50, "total_output_tokens": 10},
	}
	converted, err := interactionToResponse(interResp, "gemini-4-neon", "gemini-4-neon", bridge)
	if err != nil {
		t.Fatal(err)
	}
	item := obj(array(converted["output"])[0])
	if item["type"] != "function_call" || item["namespace"] != "crm" || item["name"] != "lookup_customer" {
		t.Fatalf("expected restored namespaced function_call, got: %v", item)
	}
}

func TestServerRoutesGeminiThroughInteractionsNotChatCompletions(t *testing.T) {
	var captured []provider.RawRequest
	client := &rawClient{fn: func(_ context.Context, raw provider.RawRequest) (*http.Response, error) {
		captured = append(captured, raw)
		body := `{"id":"","status":"completed","model":"gemini-4-neon","steps":[{"type":"model_output","content":[{"type":"text","text":"Hi"}]}],"usage":{"total_input_tokens":10,"total_output_tokens":2}}`
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	}}

	s := New("test-key")
	s.Update(map[string]Target{"p1": {Client: client}}, map[string]Profile{"default": {
		ID: "prof-1",
		Models: []Model{
			{
				ProviderID: "p1",
				ID:         "github-copilot/gemini-4-neon",
				Model: provider.Model{
					ID:        "gemini-4-neon",
					Name:      "Gemini 4 Neon",
					Endpoint:  "/interactions",
					Endpoints: []string{"/chat/completions", "/interactions"},
					Tools:     true,
					Vision:    true,
					PDF:       true,
				},
			},
			{
				ProviderID: "p1",
				ID:         "github-copilot/chat-only",
				Model: provider.Model{
					ID:        "chat-only",
					Name:      "Chat Only",
					Endpoint:  "/chat/completions",
					Endpoints: []string{"/chat/completions"},
				},
			},
		},
	}})
	if err := s.Start(0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base := "http://" + s.Address() + "/default"
	headers := map[string]string{"X-Api-Key": "test-key", "Anthropic-Beta": "interleaved-thinking-2025-05-14"}

	// 1. Anthropic /v1/messages -> /interactions
	res1 := send(t, "POST", base+"/v1/messages", `{"model":"github-copilot/gemini-4-neon","stream":false,"messages":[{"role":"user","content":"Hello"}]}`, headers)
	defer res1.Body.Close()
	if res1.StatusCode != 200 {
		body, _ := io.ReadAll(res1.Body)
		t.Fatalf("messages status=%d body=%s", res1.StatusCode, body)
	}

	// 2. OpenAI /responses with image inside function_call_output -> /interactions with Vision=true
	res2 := send(t, "POST", base+"/responses", `{"model":"github-copilot/gemini-4-neon","stream":false,"input":[{"type":"message","role":"user","content":"Go"},{"type":"function_call","call_id":"c1","name":"snap","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"data:image/png;base64,iVBORw=="}]}]}`, headers)
	defer res2.Body.Close()
	if res2.StatusCode != 200 {
		body, _ := io.ReadAll(res2.Body)
		t.Fatalf("responses status=%d body=%s", res2.StatusCode, body)
	}

	if len(captured) != 2 {
		t.Fatalf("expected 2 upstream calls, got %d", len(captured))
	}
	if captured[0].Endpoint != "/interactions" || captured[0].Header.Get("Anthropic-Beta") != "" {
		t.Fatalf("messages request did not route to /interactions cleanly: endpoint=%q beta=%q", captured[0].Endpoint, captured[0].Header.Get("Anthropic-Beta"))
	}
	if captured[1].Endpoint != "/interactions" || !captured[1].Vision {
		t.Fatalf("responses request did not route to /interactions with Vision=true: endpoint=%q vision=%v", captured[1].Endpoint, captured[1].Vision)
	}

	// 3. /v1/models lists gemini-4-neon with pdf_input=true and excludes chat-only model.
	res3 := send(t, "GET", base+"/v1/models", "", headers)
	defer res3.Body.Close()
	modelsBody, _ := io.ReadAll(res3.Body)
	modelsResp := parsed(t, string(modelsBody))
	data := array(modelsResp["data"])
	if len(data) != 1 || text(obj(data[0])["id"]) != "github-copilot/gemini-4-neon" {
		t.Fatalf("expected only gemini-4-neon in /v1/models, got: %s", modelsBody)
	}
	if obj(obj(obj(data[0])["capabilities"])["pdf_input"])["supported"] != true {
		t.Fatalf("expected pdf_input=true for /interactions model, got: %s", modelsBody)
	}

	// 4. chat-only model is rejected on /v1/messages.
	res4 := send(t, "POST", base+"/v1/messages", `{"model":"github-copilot/chat-only","stream":false,"messages":[{"role":"user","content":"Hello"}]}`, headers)
	defer res4.Body.Close()
	if res4.StatusCode != 400 {
		t.Fatalf("expected HTTP 400 for chat-only model on /v1/messages, got %d", res4.StatusCode)
	}
}

func TestMessagesInteractionsToolAdditionAndForcedDeferredChoice(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}
	reqBody := []byte(`{
		"model": "gemini-4-neon",
		"stream": false,
		"tools": [
			{"name": "Read", "description": "Read", "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}}}
		],
		"tool_choice": {"type": "tool", "name": "Skill"},
		"messages": [
			{"role": "user", "content": "Run skill"},
			{"role": "system", "content": [
				{"type": "text", "text": "New tool available."},
				{"type": "tool_addition", "tool": {"type": "tool_definition", "definition": {"name": "Skill", "description": "Run a skill", "input_schema": {"type": "object", "properties": {"skill": {"type": "string"}}, "required": ["skill"]}}}}
			]}
		]
	}`)
	enc, _, tramp, err := messagesToInteractionsRequest(reqBody, model)
	if err != nil {
		t.Fatal(err)
	}
	reqObj := parsed(t, string(enc))
	tools := array(reqObj["tools"])
	if len(tools) != 2 || obj(tools[1])["name"] != "invoke_deferred_tool" {
		t.Fatalf("expected [Read, invoke_deferred_tool], got: %v", tools)
	}
	wantChoice := object{"allowed_tools": object{"mode": "any", "tools": []any{"invoke_deferred_tool"}}}
	if !reflect.DeepEqual(obj(reqObj["generation_config"])["tool_choice"], wantChoice) {
		t.Fatalf("unexpected forced tool_choice: %#v", obj(reqObj["generation_config"])["tool_choice"])
	}
	if tramp == nil || tramp.forcedTool != "Skill" {
		t.Fatalf("expected forcedTool=Skill, got %+v", tramp)
	}
	steps := array(reqObj["input"])
	lastText := text(obj(array(obj(steps[len(steps)-1])["content"])[0])["text"])
	if !strings.Contains(lastText, `Required next tool call: invoke "Skill"`) {
		t.Fatalf("expected forced target prompt step, got %q", lastText)
	}
}

func TestInteractionsIncompleteTruncationToleratesTruncatedTrampoline(t *testing.T) {
	tramp := newDeferredToolTrampoline(map[string]bool{"Read": true})
	tramp.deferred["SendMessage"] = true

	sseBody := interactionsSSE(
		`{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Starting"}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"step.start","index":1,"step":{"type":"function_call","id":"call_trunc","name":"invoke_deferred_tool","arguments":{}}}`,
		`{"event_type":"step.delta","index":1,"delta":{"type":"arguments_delta","arguments":"{\"name\":\"SendMessage\",\"arguments\":{\"body\":\"cut off"}}`,
		`{"event_type":"step.stop","index":1}`,
		`{"event_type":"interaction.completed","interaction":{"id":"","status":"incomplete","model":"gemini-4-neon","usage":{"total_input_tokens":50,"total_output_tokens":100}}}`,
	)

	// Messages streaming -> stop_reason=max_tokens, no error event.
	wm := httptest.NewRecorder()
	rm := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sseBody))}
	writeInteractionsMessagesResponse(wm, rm, "gemini-4-neon", "gemini-4-neon", true, tramp)
	if strings.Contains(wm.Body.String(), "event: error") || !strings.Contains(wm.Body.String(), `"stop_reason":"max_tokens"`) {
		t.Fatalf("expected clean max_tokens termination for Messages, got: %s", wm.Body.String())
	}

	// Responses streaming -> response.incomplete, no error event.
	wr := httptest.NewRecorder()
	rr := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sseBody))}
	writeInteractionsResponsesResponse(wr, rr, "gemini-4-neon", "gemini-4-neon", true, &responsesBridge{trampoline: tramp})
	if strings.Contains(wr.Body.String(), "event: error") || !strings.Contains(wr.Body.String(), "event: response.incomplete") {
		t.Fatalf("expected clean response.incomplete termination for Responses, got: %s", wr.Body.String())
	}

	// Truncated direct function_call on Messages streaming is also dropped cleanly on incomplete.
	directTruncSSE := interactionsSSE(
		`{"event_type":"step.start","index":0,"step":{"type":"function_call","id":"call_direct_trunc","name":"Read","arguments":{}}}`,
		`{"event_type":"step.delta","index":0,"delta":{"type":"arguments_delta","arguments":"{\"path\":"}}`,
		`{"event_type":"step.stop","index":0}`,
		`{"event_type":"interaction.completed","interaction":{"id":"","status":"incomplete","model":"gemini-4-neon","usage":{"total_input_tokens":50,"total_output_tokens":100}}}`,
	)
	wDirect := httptest.NewRecorder()
	rDirect := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(directTruncSSE))}
	writeInteractionsMessagesResponse(wDirect, rDirect, "gemini-4-neon", "gemini-4-neon", true, nil)
	if strings.Contains(wDirect.Body.String(), "call_direct_trunc") || strings.Contains(wDirect.Body.String(), "event: error") || !strings.Contains(wDirect.Body.String(), `"stop_reason":"max_tokens"`) {
		t.Fatalf("expected truncated direct call dropped with max_tokens, got: %s", wDirect.Body.String())
	}
}

func TestResponsesInteractionsLiftsLeadingDeveloperInstructionOnly(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}
	body := []byte(`{
		"model": "gemini-4-neon",
		"instructions": "Base instructions.",
		"tools": [{"type": "function", "name": "read", "parameters": {"type": "object"}}],
		"input": [
			{"type": "message", "role": "developer", "content": "Leading developer rule."},
			{"type": "message", "role": "user", "content": "Hi"},
			{"type": "message", "role": "developer", "content": "Mid-turn environment note."},
			{"type": "function_call", "call_id": "c1", "name": "read", "arguments": "{}"},
			{"type": "message", "role": "developer", "content": "<system-reminder>\nMid-tool policy.\n</system-reminder>"},
			{"type": "function_call", "call_id": "c2", "name": "read", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "c1", "output": "ok1"},
			{"type": "function_call_output", "call_id": "c2", "output": "ok2"}
		]
	}`)
	enc, _, _, err := responsesToInteractionsRequest(body, model)
	if err != nil {
		t.Fatal(err)
	}
	req := parsed(t, string(enc))
	if got := text(req["system_instruction"]); got != "Base instructions.\n\nLeading developer rule." {
		t.Fatalf("system_instruction=%q, want leading developer lifted", got)
	}
	steps := array(req["input"])
	// user_input, reminder, thought, function_call(c1), function_call(c2), function_result(c1), function_result(c2), deferred reminder.
	if len(steps) != 8 {
		t.Fatalf("expected 8 input steps, got %d: %v", len(steps), steps)
	}
	if text(obj(array(obj(steps[1])["content"])[0])["text"]) != "<system-reminder>\nMid-turn environment note.\n</system-reminder>" {
		t.Fatalf("expected mid-turn developer wrapped in system-reminder, got: %v", steps[1])
	}
	// Deferred mid-tool developer message must neither break parallel function_calls nor appear before all function_results.
	if obj(steps[2])["type"] != "thought" ||
		obj(steps[3])["type"] != "function_call" || obj(steps[3])["id"] != "c1" ||
		obj(steps[4])["type"] != "function_call" || obj(steps[4])["id"] != "c2" ||
		obj(steps[5])["type"] != "function_result" || obj(steps[5])["call_id"] != "c1" ||
		obj(steps[6])["type"] != "function_result" || obj(steps[6])["call_id"] != "c2" ||
		obj(steps[7])["type"] != "user_input" ||
		text(obj(array(obj(steps[7])["content"])[0])["text"]) != "<system-reminder>\nMid-tool policy.\n</system-reminder>" {
		t.Fatalf("unexpected tool/reminder ordering: %v", steps[2:])
	}

	// Messages -> Interactions skips whitespace-only mid-conversation system messages.
	msgEnc, _, _, err := messagesToInteractionsRequest([]byte(`{
		"model": "gemini-4-neon",
		"messages": [
			{"role": "user", "content": "Hi"},
			{"role": "system", "content": "   \n  "},
			{"role": "assistant", "content": "Hello"}
		]
	}`), model)
	if err != nil {
		t.Fatal(err)
	}
	if msgSteps := array(parsed(t, string(msgEnc))["input"]); len(msgSteps) != 2 {
		t.Fatalf("expected whitespace-only system message skipped, got %d steps: %v", len(msgSteps), msgSteps)
	}
}

func TestResponsesInteractionsDropsOptionalWebSearchAndRejectsForced(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/interactions", Tools: true}

	// Codex/loomi attaches web_search alongside client tools (including tool_search + namespace) with tool_choice: auto.
	body := []byte(`{
		"model": "gemini-4-neon",
		"stream": true,
		"tool_choice": "auto",
		"tools": [
			{"type": "function", "name": "read_file", "parameters": {"type": "object", "properties": {"path": {"type": "string"}}}},
			{"type": "tool_search", "execution": "client", "parameters": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"]}},
			{"type": "web_search", "external_web_access": true},
			{"type": "web_search_preview"}
		],
		"input": [
			{"type": "message", "role": "user", "content": "Check the docs"},
			{"type": "web_search_call", "id": "ws_1", "status": "completed", "action": {"type": "search", "query": "go"}},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "Done."}]},
			{"type": "message", "role": "user", "content": "Now read main.go"}
		]
	}`)
	enc, _, _, err := responsesToInteractionsRequest(body, model)
	if err != nil {
		t.Fatalf("expected optional web_search and web_search_call history to be ignored, got error: %v", err)
	}
	req := parsed(t, string(enc))
	tools := array(req["tools"])
	if len(tools) != 3 { // read_file + lowered tool_search + invoke_deferred_tool trampoline
		t.Fatalf("expected 3 function tools after dropping web_search, got %d: %v", len(tools), tools)
	}
	for _, raw := range tools {
		if text(obj(raw)["type"]) != "function" {
			t.Fatalf("unexpected non-function tool in Interactions request: %v", raw)
		}
	}

	// allowed_tools containing web_search alongside a function tool keeps the function tool.
	allowedMixed := []byte(`{
		"model": "gemini-4-neon",
		"tools": [
			{"type": "function", "name": "read_file", "parameters": {"type": "object"}},
			{"type": "web_search"}
		],
		"tool_choice": {"type": "allowed_tools", "mode": "required", "tools": [{"type": "web_search"}, {"type": "function", "name": "read_file"}]},
		"input": "hi"
	}`)
	enc, _, _, err = responsesToInteractionsRequest(allowedMixed, model)
	if err != nil {
		t.Fatalf("allowed_tools with function + web_search failed: %v", err)
	}
	choice := obj(obj(obj(parsed(t, string(enc))["generation_config"])["tool_choice"])["allowed_tools"])
	if len(array(choice["tools"])) != 1 || text(array(choice["tools"])[0]) != "read_file" {
		t.Fatalf("unexpected allowed_tools after filtering web_search: %v", choice)
	}

	// Explicit forced web_search or required with no remaining tools must fail.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"forced-web_search", `{"model":"gemini-4-neon","tools":[{"type":"web_search"},{"type":"function","name":"f","parameters":{"type":"object"}}],"tool_choice":{"type":"web_search"},"input":"hi"}`},
		{"forced-web_search-only", `{"model":"gemini-4-neon","tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"},"input":"hi"}`},
		{"required-only-web_search", `{"model":"gemini-4-neon","tools":[{"type":"web_search"}],"tool_choice":"required","input":"hi"}`},
		{"allowed-only-web_search", `{"model":"gemini-4-neon","tools":[{"type":"web_search"},{"type":"function","name":"f","parameters":{"type":"object"}}],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]},"input":"hi"}`},
	} {
		if _, _, _, err := responsesToInteractionsRequest([]byte(tc.body), model); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

