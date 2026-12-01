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

func TestNormalizeChatToolSchema(t *testing.T) {
	raw := parsed(t, `{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"$id": "urn:tool",
		"$comment": "ignored",
		"type": "object",
		"properties": {
			"path": {"type": "string"},
			"mode": {"type": ["string", "null"]},
			"pair": {"type": "array", "items": [{"type": "string"}, {"type": "integer"}]},
			"limit": {"type": "integer", "minimum": 0, "exclusiveMinimum": true, "maximum": 10, "exclusiveMaximum": true},
			"nested": {"type": "object"}
		},
		"required": ["path", "undeclared", "path"]
	}`)
	got := normalizeChatToolSchema(raw)
	if _, ok := got["$schema"]; ok {
		t.Fatal("$schema was not stripped", got)
	}
	if _, ok := got["$id"]; ok {
		t.Fatal("$id was not stripped", got)
	}
	if _, ok := got["$comment"]; ok {
		t.Fatal("$comment was not stripped", got)
	}
	req := array(got["required"])
	if len(req) != 1 || text(req[0]) != "path" {
		t.Fatalf("required = %v, want [path]", req)
	}
	props := obj(got["properties"])
	mode := obj(props["mode"])
	if _, hasType := mode["type"]; hasType || len(array(mode["anyOf"])) != 2 {
		t.Fatalf("nullable type array not normalized to anyOf: %v", mode)
	}
	pair := obj(props["pair"])
	if _, hasItems := pair["items"]; hasItems || len(array(pair["prefixItems"])) != 2 {
		t.Fatalf("tuple items not normalized to prefixItems: %v", pair)
	}
	limit := obj(props["limit"])
	if _, hasMin := limit["minimum"]; hasMin || number(limit["exclusiveMinimum"]) != 0 || number(limit["exclusiveMaximum"]) != 10 {
		t.Fatalf("Draft-04 boolean exclusive bounds not converted: %v", limit)
	}
	if obj(obj(props["nested"])["properties"]) == nil {
		t.Fatalf("nested object missing properties map: %v", props["nested"])
	}
	empty := normalizeChatToolSchema(nil)
	if text(empty["type"]) != "object" || obj(empty["properties"]) == nil {
		t.Fatalf("nil schema must normalize to empty object schema: %v", empty)
	}
}

func TestMessagesToChatRequestConversionAndPrefixStability(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions", Reasoning: true, ThinkingEfforts: []string{"low", "medium", "high", "xhigh"}}
	turn1 := `{"model":"public/gemini","stream":true,"max_tokens":2048,"system":[{"type":"text","text":"sys-1","cache_control":{"type":"ephemeral"}},{"type":"text","text":"sys-2"}],"messages":[{"role":"user","content":[{"type":"text","text":"inspect","cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"foreign-signature"},{"type":"text","text":"reading"},{"type":"tool_use","id":"call_1","name":"read","input":{"n":9007199254740993}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"ok"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}],"tools":[{"name":"read","description":"Read file","input_schema":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n","ghost"]},"cache_control":{"type":"ephemeral"}}],"tool_choice":{"type":"any","disable_parallel_tool_use":true},"output_config":{"effort":"max"}}`
	encoded1, stream, err := messagesToChatRequest([]byte(turn1), model)
	if err != nil || !stream {
		t.Fatal(err)
	}
	o1 := parsed(t, string(encoded1))
	if text(o1["model"]) != "gemini-4-neon" || text(o1["reasoning_effort"]) != "xhigh" || text(o1["tool_choice"]) != "required" || o1["parallel_tool_calls"] != false {
		t.Fatal(string(encoded1))
	}
	if obj(o1["stream_options"])["include_usage"] != true {
		t.Fatal("streaming request must enable stream_options.include_usage", string(encoded1))
	}
	if strings.Contains(string(encoded1), "cache_control") {
		t.Fatal("cache_control must be stripped for chat completions", string(encoded1))
	}
	msgs := array(o1["messages"])
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages (system, user, assistant, tool), got %d: %s", len(msgs), encoded1)
	}
	if text(obj(msgs[0])["role"]) != "system" || text(obj(msgs[0])["content"]) != "sys-1\n\nsys-2" {
		t.Fatal(msgs[0])
	}
	if text(obj(msgs[1])["content"]) != "inspect" {
		t.Fatal("text-only user message must serialize as plain string", msgs[1])
	}
	assistant := obj(msgs[2])
	if _, hasOpaque := assistant["reasoning_opaque"]; hasOpaque {
		t.Fatal("foreign thinking signature must be ignored", assistant)
	}
	tc := obj(array(assistant["tool_calls"])[0])
	if text(tc["id"]) != "call_1" || text(obj(tc["function"])["arguments"]) != `{"n":9007199254740993}` {
		t.Fatal("tool call precision or id lost", tc)
	}
	toolMsg := obj(msgs[3])
	if text(toolMsg["role"]) != "tool" || text(toolMsg["tool_call_id"]) != "call_1" {
		t.Fatal(toolMsg)
	}
	toolParts := array(toolMsg["content"])
	if len(toolParts) != 2 || text(obj(obj(toolParts[1])["image_url"])["url"]) != "data:image/png;base64,AAAA" {
		t.Fatal("tool image must stay inline in role=tool content", toolMsg)
	}
	toolSchema := obj(obj(obj(array(o1["tools"])[0])["function"])["parameters"])
	if req := array(toolSchema["required"]); len(req) != 1 || text(req[0]) != "n" {
		t.Fatal("undeclared required property was not pruned", toolSchema)
	}

	// Prefix stability: moving cache_control to the latest message must leave
	// tools and messages[0..3] byte-for-byte identical.
	turn2 := `{"model":"public/gemini","stream":true,"max_tokens":2048,"system":[{"type":"text","text":"sys-1"},{"type":"text","text":"sys-2"}],"messages":[{"role":"user","content":[{"type":"text","text":"inspect"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"foreign-signature"},{"type":"text","text":"reading"},{"type":"tool_use","id":"call_1","name":"read","input":{"n":9007199254740993}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":[{"type":"text","text":"ok"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}],"cache_control":{"type":"ephemeral"}}]},{"role":"assistant","content":"next"},{"role":"user","content":[{"type":"text","text":"follow-up","cache_control":{"type":"ephemeral"}}]}],"tools":[{"name":"read","description":"Read file","input_schema":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n","ghost"]}}],"tool_choice":{"type":"any","disable_parallel_tool_use":true},"output_config":{"effort":"max"}}`
	encoded2, _, err := messagesToChatRequest([]byte(turn2), model)
	if err != nil {
		t.Fatal(err)
	}
	o2 := parsed(t, string(encoded2))
	if !reflect.DeepEqual(o1["tools"], o2["tools"]) {
		t.Fatal("tools prefix drifted when cache_control moved")
	}
	msgs2 := array(o2["messages"])
	for i := range msgs {
		b1, _ := json.Marshal(msgs[i])
		b2, _ := json.Marshal(msgs2[i])
		if string(b1) != string(b2) {
			t.Fatalf("message[%d] prefix drifted:\n  turn1: %s\n  turn2: %s", i, b1, b2)
		}
	}
}

func TestMessagesChatReasoningOpaqueRoundTripAndInterleavedTools(t *testing.T) {
	// Gemini frequently emits reasoning_opaque WITHOUT reasoning_text and on the final chunk,
	// plus interleaved parallel tool calls and trailing usage with cached_tokens.
	sse := strings.Join([]string{
		`data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"role":"assistant","content":"Checking..."}}]}`,
		`data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c0","type":"function","function":{"name":"read","arguments":"{\"a\":"}}]}}]}`,
		`data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c1","type":"function","function":{"name":"stat","arguments":"{\"b\":"}}]}}]}`,
		`data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]}}]}`,
		`data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"reasoning_opaque":"opaque-token-v1"},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":4000,"completion_tokens":80,"prompt_tokens_details":{"cached_tokens":3400}}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	w := httptest.NewRecorder()
	writeChatMessagesResponse(w, response(sse), "github-copilot/gemini-4-neon", "gemini-4-neon", true)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}

	// Reconstruct Anthropic assistant content blocks and usage from emitted SSE.
	type blockState struct {
		kind, id, name string
		text, sig      strings.Builder
		stopped        bool
	}
	blocks := map[int]*blockState{}
	var stopReason string
	var finalUsage object
	for _, frame := range strings.Split(strings.TrimSpace(w.Body.String()), "\n\n") {
		var dataLine string
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "data: ") {
				dataLine = strings.TrimPrefix(line, "data: ")
			}
		}
		if dataLine == "" {
			continue
		}
		e := parsed(t, dataLine)
		switch text(e["type"]) {
		case "content_block_start":
			idx := number(e["index"])
			cb := obj(e["content_block"])
			blocks[idx] = &blockState{kind: text(cb["type"]), id: text(cb["id"]), name: text(cb["name"])}
		case "content_block_delta":
			idx := number(e["index"])
			d := obj(e["delta"])
			switch text(d["type"]) {
			case "text_delta":
				blocks[idx].text.WriteString(text(d["text"]))
			case "input_json_delta":
				blocks[idx].text.WriteString(text(d["partial_json"]))
			case "signature_delta":
				blocks[idx].sig.WriteString(text(d["signature"]))
			}
		case "content_block_stop":
			blocks[number(e["index"])].stopped = true
		case "message_delta":
			stopReason = text(obj(e["delta"])["stop_reason"])
			finalUsage = obj(e["usage"])
		}
	}

	if stopReason != "tool_use" {
		t.Fatalf("stop_reason = %q, want tool_use", stopReason)
	}
	if number(finalUsage["input_tokens"]) != 600 || number(finalUsage["cache_read_input_tokens"]) != 3400 || number(finalUsage["output_tokens"]) != 80 {
		t.Fatalf("unexpected usage: %v", finalUsage)
	}
	// Expect: block 0 text, block 1 tool c0 ({"a":1}), block 2 tool c1 ({"b":2}), block 3 signed thinking.
	if len(blocks) != 4 {
		t.Fatalf("expected 4 content blocks, got %d: %s", len(blocks), w.Body.String())
	}
	if blocks[0].kind != "text" || blocks[0].text.String() != "Checking..." || !blocks[0].stopped {
		t.Fatal("text block mismatch", blocks[0])
	}
	if blocks[1].kind != "tool_use" || blocks[1].name != "read" || blocks[1].text.String() != `{"a":1}` || !blocks[1].stopped {
		t.Fatal("interleaved tool 0 corrupted", blocks[1])
	}
	if blocks[2].kind != "tool_use" || blocks[2].name != "stat" || blocks[2].text.String() != `{"b":2}` || !blocks[2].stopped {
		t.Fatal("interleaved tool 1 corrupted", blocks[2])
	}
	if blocks[3].kind != "thinking" || !strings.HasPrefix(blocks[3].sig.String(), chatMessagesReasoningPrefix) || !blocks[3].stopped {
		t.Fatal("late reasoning_opaque signature block missing", blocks[3])
	}

	// Replay the assistant turn back into messagesToChatRequest and confirm reasoning_opaque round-trips.
	nextReq, _ := json.Marshal(object{
		"model": "github-copilot/gemini-4-neon",
		"messages": []any{
			object{"role": "user", "content": "hi"},
			object{"role": "assistant", "content": []any{
				object{"type": "text", "text": blocks[0].text.String()},
				object{"type": "tool_use", "id": "c0", "name": "read", "input": object{"a": 1}},
				object{"type": "tool_use", "id": "c1", "name": "stat", "input": object{"b": 2}},
				object{"type": "thinking", "thinking": "", "signature": blocks[3].sig.String()},
			}},
			object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "c0", "content": "r0"},
				object{"type": "tool_result", "tool_use_id": "c1", "content": "r1"},
			}},
		},
	})
	replayed, _, err := messagesToChatRequest(nextReq, provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions"})
	if err != nil {
		t.Fatal(err)
	}
	replayedMsgs := array(parsed(t, string(replayed))["messages"])
	if text(obj(replayedMsgs[1])["reasoning_opaque"]) != "opaque-token-v1" {
		t.Fatalf("reasoning_opaque failed to round-trip: %s", replayed)
	}
}

func TestResponsesToChatRequestPreservesOrderCustomToolsAndPrefixCache(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions", Reasoning: true, ThinkingEfforts: []string{"low", "medium", "high", "xhigh"}}
	encrypted := encodeChatReasoning(chatResponsesReasoningPrefix, "gemini-4-neon", "resp-opaque-42", "thought summary")
	body1, _ := json.Marshal(object{
		"model":        "github-copilot/gemini-4-neon",
		"stream":       true,
		"instructions": "You are Codex.",
		"reasoning":    object{"effort": "high"},
		"prompt_cache_options": object{"mode": "implicit"},
		"tools": []any{
			object{"type": "function", "name": "shell", "description": "Run command", "parameters": object{"type": "object", "properties": object{"cmd": object{"type": "string"}}, "required": []any{"cmd", "missing"}}},
			object{"type": "custom", "name": "apply_patch", "description": "Patch files"},
		},
		"input": []any{
			object{"type": "message", "role": "user", "content": []any{object{"type": "input_text", "text": "fix bug"}}},
			object{"type": "reasoning", "id": "rs_1", "encrypted_content": encrypted, "summary": []any{object{"type": "summary_text", "text": "thought summary"}}},
			object{"type": "message", "role": "assistant", "content": []any{object{"type": "output_text", "text": "Applying patch"}}},
			object{"type": "function_call", "call_id": "call_shell", "name": "shell", "arguments": `{"cmd":"ls"}`},
			object{"type": "custom_tool_call", "call_id": "call_patch", "name": "apply_patch", "input": "*** Begin Patch\n*** End Patch"},
			object{"type": "function_call_output", "call_id": "call_shell", "output": []any{
				object{"type": "input_text", "text": "ok"},
				object{"type": "input_image", "image_url": "data:image/png;base64,BBBB"},
			}},
			object{"type": "custom_tool_call_output", "call_id": "call_patch", "output": "patched"},
			object{"type": "message", "role": "developer", "content": []any{object{"type": "input_text", "text": "permissions updated"}}},
			object{"type": "message", "role": "user", "content": []any{object{"type": "input_text", "text": "continue"}}},
		},
	})
	encoded1, stream, bridge, err := responsesToChatRequest(body1, model)
	if err != nil || !stream || !bridge.custom["apply_patch"] {
		t.Fatal(err)
	}
	o1 := parsed(t, string(encoded1))
	msgs := array(o1["messages"])
	// Expected order: system, user, ONE merged assistant (reasoning + content + 2 tool_calls), tool(shell), tool(patch), developer (in place!), user.
	if len(msgs) != 7 {
		t.Fatalf("expected 7 messages, got %d: %s", len(msgs), encoded1)
	}
	if text(obj(msgs[0])["role"]) != "system" || text(obj(msgs[0])["content"]) != "You are Codex." {
		t.Fatal("instructions must be messages[0] system", msgs[0])
	}
	assistant := obj(msgs[2])
	if text(assistant["role"]) != "assistant" || text(assistant["reasoning_opaque"]) != "resp-opaque-42" || text(assistant["reasoning_text"]) != "thought summary" || text(assistant["content"]) != "Applying patch" {
		t.Fatal("consecutive assistant items were not merged with reasoning", assistant)
	}
	tcs := array(assistant["tool_calls"])
	if len(tcs) != 2 || text(obj(tcs[0])["id"]) != "call_shell" || text(obj(tcs[1])["id"]) != "call_patch" {
		t.Fatal("tool_calls mismatch", tcs)
	}
	patchArgs := parsed(t, text(obj(obj(tcs[1])["function"])["arguments"]))
	if text(patchArgs["input"]) != "*** Begin Patch\n*** End Patch" {
		t.Fatal("custom tool input was not wrapped in {input}", patchArgs)
	}
	shellOut := obj(msgs[3])
	if text(shellOut["role"]) != "tool" || len(array(shellOut["content"])) != 2 {
		t.Fatal("tool output with image must stay inline in role=tool", shellOut)
	}
	if text(obj(msgs[5])["role"]) != "developer" || text(obj(msgs[5])["content"]) != "permissions updated" {
		t.Fatal("mid-conversation developer message must stay in place to preserve prefix cache", msgs[5])
	}

	// Prefix stability: adding prompt_cache_breakpoint must produce byte-identical output.
	body2 := parsed(t, string(body1))
	body2["prompt_cache_breakpoint"] = object{"type": "ephemeral"}
	raw2, _ := json.Marshal(body2)
	encoded2, _, _, err := responsesToChatRequest(raw2, model)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded1) != string(encoded2) {
		t.Fatalf("prompt_cache_breakpoint changed wire payload:\n  1: %s\n  2: %s", encoded1, encoded2)
	}
}

func TestResponsesChatStreamCustomToolReasoningAndUsage(t *testing.T) {
	bridge := &responsesBridge{custom: map[string]bool{"apply_patch": true}}
	sse := strings.Join([]string{
		`data: {"id":"chatcmpl-r1","choices":[{"index":0,"delta":{"role":"assistant","content":"Done."}}]}`,
		`data: {"id":"chatcmpl-r1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c_patch","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"patch-body\"}"}}]}}]}`,
		`data: {"id":"chatcmpl-r1","choices":[{"index":0,"delta":{"reasoning_opaque":"resp-sig-99"},"finish_reason":"tool_calls"}]}`,
		`data: {"id":"chatcmpl-r1","choices":[],"usage":{"prompt_tokens":3000,"completion_tokens":120,"prompt_tokens_details":{"cached_tokens":2500},"completion_tokens_details":{"reasoning_tokens":70}}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")

	w := httptest.NewRecorder()
	writeChatResponsesResponse(w, response(sse), "github-copilot/gemini-4-neon", "gemini-4-neon", true, bridge)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}

	var completed object
	for _, frame := range strings.Split(strings.TrimSpace(w.Body.String()), "\n\n") {
		var dataLine string
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "data: ") {
				dataLine = strings.TrimPrefix(line, "data: ")
			}
		}
		if dataLine == "" {
			continue
		}
		e := parsed(t, dataLine)
		if text(e["type"]) == "response.completed" {
			completed = obj(e["response"])
		}
	}
	if completed == nil {
		t.Fatal("missing response.completed", w.Body.String())
	}
	usage := obj(completed["usage"])
	if number(usage["input_tokens"]) != 3000 || number(obj(usage["input_tokens_details"])["cached_tokens"]) != 2500 || number(obj(usage["output_tokens_details"])["reasoning_tokens"]) != 70 {
		t.Fatalf("usage mapping mismatch: %v", usage)
	}
	output := array(completed["output"])
	if len(output) != 3 {
		t.Fatalf("expected message + custom_tool_call + reasoning, got %d: %v", len(output), output)
	}
	ctc := obj(output[1])
	if text(ctc["type"]) != "custom_tool_call" || text(ctc["name"]) != "apply_patch" || text(ctc["input"]) != "patch-body" {
		t.Fatalf("custom_tool_call not restored: %v", ctc)
	}
	rs := obj(output[2])
	opaque, _, ok, err := decodeChatReasoning(chatResponsesReasoningPrefix, "gemini-4-neon", text(rs["encrypted_content"]))
	if text(rs["type"]) != "reasoning" || err != nil || !ok || opaque != "resp-sig-99" {
		t.Fatalf("reasoning encrypted_content not round-trippable: %v (err=%v)", rs, err)
	}
	// Switching to a different Chat-only model must ignore the previous model's reasoning state.
	if foreignOpaque, _, foreignOK, foreignErr := decodeChatReasoning(chatResponsesReasoningPrefix, "other-chat-model", text(rs["encrypted_content"])); foreignErr != nil || foreignOK || foreignOpaque != "" {
		t.Fatalf("foreign model unexpectedly decoded reasoning state: ok=%v opaque=%q err=%v", foreignOK, foreignOpaque, foreignErr)
	}

	// Replay completed["output"] (where reasoning follows custom_tool_call) back into
	// responsesToChatRequest on the next turn, as Codex does.
	turn2, _ := json.Marshal(object{
		"model": "github-copilot/gemini-4-neon",
		"tools": []any{object{"type": "custom", "name": "apply_patch", "description": "Patch files"}},
		"input": append(append([]any{
			object{"type": "message", "role": "user", "content": []any{object{"type": "input_text", "text": "go"}}},
		}, output...), object{"type": "custom_tool_call_output", "call_id": "c_patch", "output": "ok"}),
	})
	encoded2, _, _, err := responsesToChatRequest(turn2, provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions"})
	if err != nil {
		t.Fatalf("turn 2 replay after streamed reasoning failed: %v", err)
	}
	msgs2 := array(parsed(t, string(encoded2))["messages"])
	if len(msgs2) != 3 || text(obj(msgs2[1])["reasoning_opaque"]) != "resp-sig-99" {
		t.Fatalf("replayed turn 2 lost reasoning_opaque or split assistant turn: %s", encoded2)
	}
}

func TestChatBridgeRejectsTruncatedStreamsAndPDFs(t *testing.T) {
	// Truncated SSE stream without [DONE] or finish_reason must fail cleanly.
	trunc := "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"
	wm := httptest.NewRecorder()
	writeChatMessagesResponse(wm, response(trunc), "github-copilot/gemini-4-neon", "gemini-4-neon", true)
	if !strings.Contains(wm.Body.String(), "event: error") {
		t.Fatalf("truncated messages stream did not emit error: %s", wm.Body.String())
	}
	wr := httptest.NewRecorder()
	writeChatResponsesResponse(wr, response(trunc), "github-copilot/gemini-4-neon", "gemini-4-neon", true, nil)
	if !strings.Contains(wr.Body.String(), "event: error") {
		t.Fatalf("truncated responses stream did not emit error: %s", wr.Body.String())
	}

	// PDF documents must be rejected cleanly with 400 on chat-completions-only models.
	pdfReq := `{"model":"m","messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}]}`
	if _, _, err := messagesToChatRequest([]byte(pdfReq), provider.Model{ID: "gemini-4-neon"}); err == nil {
		t.Fatal("PDF document should be rejected for chat completions bridge")
	}

	// /v1/models capability metadata must advertise pdf_input.supported = false for chat-only models.
	caps := obj(anthropicModel(Model{
		ID:    "github-copilot/gemini-4-neon",
		Model: provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions", Vision: true},
	})["capabilities"])
	if obj(caps["pdf_input"])["supported"] != false {
		t.Fatalf("chat-only model must report pdf_input.supported=false: %v", caps)
	}
}

func TestServerRoutesMessagesAndResponsesToChatCompletionsAndSetsVisionHeader(t *testing.T) {
	var captured []provider.RawRequest
	client := &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
		captured = append(captured, r)
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{
				"id":"chatcmpl-srv",
				"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":10,"completion_tokens":2}
			}`)),
		}, nil
	}}
	s := New("fixture-key")
	s.Update(map[string]Target{"p1": {Client: client}}, map[string]Profile{"fixture": {ID: "fixture-id", Models: []Model{
		{ProviderID: "p1", ID: "github-copilot/gemini-4-neon", Model: provider.Model{ID: "gemini-4-neon", Name: "Gemini 4 Neon", Endpoint: "/chat/completions", Tools: true, Vision: true}},
	}}})
	if err := s.Start(0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base := "http://" + s.Address() + "/fixture"

	// 1. Anthropic /v1/messages -> /chat/completions
	res1 := send(t, "POST", base+"/v1/messages", `{"model":"github-copilot/gemini-4-neon","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{
		"x-api-key":         "fixture-key",
		"anthropic-version": "2023-06-01",
		"anthropic-beta":    "interleaved-thinking-2025-05-14",
	})
	body1, _ := io.ReadAll(res1.Body)
	if res1.StatusCode != 200 || text(obj(array(parsed(t, string(body1))["content"])[0])["text"]) != "hello" {
		t.Fatalf("messages->chat failed (%d): %s", res1.StatusCode, body1)
	}

	// 2. OpenAI /responses with image inside function_call_output -> /chat/completions with Vision=true
	res2 := send(t, "POST", base+"/responses", `{"model":"github-copilot/gemini-4-neon","input":[{"type":"function_call","call_id":"c1","name":"snap","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]}`, map[string]string{
		"Authorization": "Bearer fixture-key",
	})
	body2, _ := io.ReadAll(res2.Body)
	if res2.StatusCode != 200 || text(parsed(t, string(body2))["object"]) != "response" {
		t.Fatalf("responses->chat failed (%d): %s", res2.StatusCode, body2)
	}

	if len(captured) != 2 {
		t.Fatalf("expected 2 upstream requests, got %d", len(captured))
	}
	if captured[0].Endpoint != "/chat/completions" || captured[0].Header.Get("Anthropic-Beta") != "" {
		t.Fatalf("messages upstream request wrong path or leaked anthropic headers: %+v", captured[0])
	}
	if captured[1].Endpoint != "/chat/completions" || !captured[1].Vision {
		t.Fatalf("responses upstream request wrong path or missing Vision flag: %+v", captured[1])
	}
}

func TestNormalizeChatToolSchemaTypeArrayWithAnyOfIsDeterministic(t *testing.T) {
	input := object{
		"type": "object",
		"properties": object{
			"mode": object{
				"type":  []any{"string", "null"},
				"anyOf": []any{object{"enum": []any{"fast", "safe"}}, object{"type": "null"}},
			},
		},
	}
	var baseline string
	for i := 0; i < 25; i++ {
		got := normalizeChatToolSchema(input)
		raw, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			baseline = string(raw)
		} else if string(raw) != baseline {
			t.Fatalf("schema normalization was non-deterministic:\n  1: %s\n  %d: %s", baseline, i+1, raw)
		}
		mode := obj(obj(got["properties"])["mode"])
		if mode["anyOf"] != nil || len(array(mode["allOf"])) != 2 {
			t.Fatalf("expected type array + anyOf to be preserved under allOf, got: %s", raw)
		}
	}
}

func TestResponsesChatStreamPreservesOrderAfterCustomToolAndTextAfterTool(t *testing.T) {
	bridge := &responsesBridge{custom: map[string]bool{"apply_patch": true}}
	// Index 0 is a deferred custom tool; index 1 is an ordinary function tool.
	sseOrder := strings.Join([]string{
		`data: {"id":"chatcmpl-ord","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c_patch","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"diff\"}"}}]}}]}`,
		`data: {"id":"chatcmpl-ord","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c_shell","type":"function","function":{"name":"shell","arguments":"{\"cmd\":\"go test\"}"}}]}}]}`,
		`data: {"id":"chatcmpl-ord","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	w := httptest.NewRecorder()
	writeChatResponsesResponse(w, response(sseOrder), "github-copilot/gemini-4-neon", "gemini-4-neon", true, bridge)
	var completed object
	for _, frame := range strings.Split(strings.TrimSpace(w.Body.String()), "\n\n") {
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "data: ") {
				e := parsed(t, strings.TrimPrefix(line, "data: "))
				if text(e["type"]) == "response.completed" {
					completed = obj(e["response"])
				}
			}
		}
	}
	output := array(completed["output"])
	if len(output) != 2 || text(obj(output[0])["name"]) != "apply_patch" || text(obj(output[1])["name"]) != "shell" {
		t.Fatalf("tool order was reversed: %v", output)
	}

	// Text A -> tool call -> text B must emit two distinct message items in output.
	sseInterleaved := strings.Join([]string{
		`data: {"id":"chatcmpl-ab","choices":[{"index":0,"delta":{"role":"assistant","content":"Part A"}}]}`,
		`data: {"id":"chatcmpl-ab","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c_read","type":"function","function":{"name":"read_"}},{"index":0,"type":"function","function":{"name":"file"}}]}}]}`,
		`data: {"id":"chatcmpl-ab","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"arguments":"{\"p\":\"a.go\"}"}}]}}]}`,
		`data: {"id":"chatcmpl-ab","choices":[{"index":0,"delta":{"content":"Part B"},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	w2 := httptest.NewRecorder()
	writeChatResponsesResponse(w2, response(sseInterleaved), "github-copilot/gemini-4-neon", "gemini-4-neon", true, nil)
	var completed2 object
	for _, frame := range strings.Split(strings.TrimSpace(w2.Body.String()), "\n\n") {
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "data: ") {
				e := parsed(t, strings.TrimPrefix(line, "data: "))
				if text(e["type"]) == "response.completed" {
					completed2 = obj(e["response"])
				}
			}
		}
	}
	out2 := array(completed2["output"])
	if len(out2) != 3 {
		t.Fatalf("expected [msg A, tool read_file, msg B], got %d: %v", len(out2), out2)
	}
	if text(obj(array(obj(out2[0])["content"])[0])["text"]) != "Part A" ||
		text(obj(out2[1])["name"]) != "read_file" ||
		text(obj(array(obj(out2[2])["content"])[0])["text"]) != "Part B" {
		t.Fatalf("unexpected interleaved output items: %v", out2)
	}
}

func TestChatBridgeTruncatedToolOnLengthAndContentFilterRefusal(t *testing.T) {
	// 1. finish_reason=length mid-tool-JSON must emit response.incomplete, not response.failed / 502.
	bridge := &responsesBridge{custom: map[string]bool{"apply_patch": true}}
	sseLen := strings.Join([]string{
		`data: {"id":"chatcmpl-len","choices":[{"index":0,"delta":{"role":"assistant","content":"Starting patch"}}]}`,
		`data: {"id":"chatcmpl-len","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c_p","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"*** Begin"}}]}}]}`,
		`data: {"id":"chatcmpl-len","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	wLen := httptest.NewRecorder()
	writeChatResponsesResponse(wLen, response(sseLen), "github-copilot/gemini-4-neon", "gemini-4-neon", true, bridge)
	var incResp object
	for _, frame := range strings.Split(strings.TrimSpace(wLen.Body.String()), "\n\n") {
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "data: ") {
				e := parsed(t, strings.TrimPrefix(line, "data: "))
				if text(e["type"]) == "response.incomplete" {
					incResp = obj(e["response"])
				}
			}
		}
	}
	if incResp == nil || text(obj(incResp["incomplete_details"])["reason"]) != "max_output_tokens" || len(array(incResp["output"])) != 1 {
		t.Fatalf("length-truncated tool call did not produce clean response.incomplete: %s", wLen.Body.String())
	}

	// 2. content_filter + explicit refusal field in Responses and Messages streams.
	sseRef := strings.Join([]string{
		`data: {"id":"chatcmpl-ref","choices":[{"index":0,"delta":{"role":"assistant","refusal":"Cannot assist."}}]}`,
		`data: {"id":"chatcmpl-ref","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	wRefR := httptest.NewRecorder()
	writeChatResponsesResponse(wRefR, response(sseRef), "github-copilot/gemini-4-neon", "gemini-4-neon", true, nil)
	var refResp object
	for _, frame := range strings.Split(strings.TrimSpace(wRefR.Body.String()), "\n\n") {
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "data: ") {
				e := parsed(t, strings.TrimPrefix(line, "data: "))
				if text(e["type"]) == "response.incomplete" {
					refResp = obj(e["response"])
				}
			}
		}
	}
	if refResp == nil || text(obj(refResp["incomplete_details"])["reason"]) != "content_filter" {
		t.Fatalf("content_filter did not produce response.incomplete: %s", wRefR.Body.String())
	}
	refPart := obj(array(obj(array(refResp["output"])[0])["content"])[0])
	if text(refPart["type"]) != "refusal" || text(refPart["refusal"]) != "Cannot assist." {
		t.Fatalf("refusal content lost in Responses stream: %v", refResp)
	}

	wRefM := httptest.NewRecorder()
	writeChatMessagesResponse(wRefM, response(sseRef), "github-copilot/gemini-4-neon", "gemini-4-neon", true)
	if !strings.Contains(wRefM.Body.String(), "Cannot assist.") || !strings.Contains(wRefM.Body.String(), `"stop_reason":"refusal"`) {
		t.Fatalf("refusal lost in Messages stream: %s", wRefM.Body.String())
	}
}

func TestReadChatEventsSkipsEmptySSEFrames(t *testing.T) {
	stream := "data: {\"n\":1}\n\ndata\n\ndata:\n\ndata: {\"n\":2}\n\ndata: [DONE]\n\n"
	var got []int
	done, err := readChatEvents(strings.NewReader(stream), func(c object) error {
		got = append(got, number(c["n"]))
		return nil
	})
	if err != nil || !done || len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("readChatEvents() = (done=%v, err=%v, got=%v), want done=true, [1 2]", done, err, got)
	}
}
