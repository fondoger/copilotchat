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
	encoded1, stream, _, err := messagesToChatRequest([]byte(turn1), model)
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
	encoded2, _, _, err := messagesToChatRequest([]byte(turn2), model)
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
	writeChatMessagesResponse(w, response(sse), "github-copilot/gemini-4-neon", "gemini-4-neon", true, nil)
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
	replayed, _, _, err := messagesToChatRequest(nextReq, provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions"})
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
	writeChatMessagesResponse(wm, response(trunc), "github-copilot/gemini-4-neon", "gemini-4-neon", true, nil)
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
	if _, _, _, err := messagesToChatRequest([]byte(pdfReq), provider.Model{ID: "gemini-4-neon"}); err == nil {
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
	writeChatMessagesResponse(wRefM, response(sseRef), "github-copilot/gemini-4-neon", "gemini-4-neon", true, nil)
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

func TestMessagesChatTrampolinePrefixInvarianceAndRoundTrip(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions", Tools: true}
	toolsDef := []any{
		object{"name": "read", "description": "Read a file", "input_schema": object{"type": "object", "properties": object{"path": object{"type": "string"}}, "required": []any{"path"}}},
		object{"name": "ToolSearch", "description": "Find deferred tools", "input_schema": object{"type": "object", "properties": object{"query": object{"type": "string"}}, "required": []any{"query"}}},
		object{"name": "SendMessage", "description": "Send a message", "defer_loading": true, "input_schema": object{"type": "object", "properties": object{"id": object{"type": "integer"}, "body": object{"type": "string"}}, "required": []any{"id", "body", "ghost"}}},
		object{"name": "UnloadedTool", "description": "Never loaded", "defer_loading": true, "input_schema": object{"type": "object", "properties": object{}}},
	}

	// Turn 1: before any deferred tool is loaded, top-level tools already include
	// direct tools + ToolSearch + invoke_deferred_tool, excluding deferred tools.
	req1, _ := json.Marshal(object{
		"model":    "github-copilot/gemini-4-neon",
		"stream":   true,
		"system":   "You are Claude Code.",
		"tools":    toolsDef,
		"messages": []any{object{"role": "user", "content": "find SendMessage"}},
	})
	encoded1, _, tr1, err := messagesToChatRequest(req1, model)
	if err != nil {
		t.Fatal(err)
	}
	if tr1 == nil || tr1.name != chatTrampolineDefaultName {
		t.Fatalf("expected active default trampoline, got %#v", tr1)
	}
	o1 := parsed(t, string(encoded1))
	t1Names := chatToolNames(o1["tools"])
	if !reflect.DeepEqual(t1Names, []string{"read", "ToolSearch", "invoke_deferred_tool"}) {
		t.Fatalf("turn 1 tools = %v, want [read ToolSearch invoke_deferred_tool]", t1Names)
	}

	// Turn 2: ToolSearch returns tool_reference("SendMessage"). Top-level tools
	// must be byte-for-byte identical to Turn 1, and SendMessage's normalized
	// schema + calling instructions appear inline in the tool message.
	req2, _ := json.Marshal(object{
		"model":  "github-copilot/gemini-4-neon",
		"stream": true,
		"system": "You are Claude Code.",
		"tools":  toolsDef,
		"messages": []any{
			object{"role": "user", "content": "find SendMessage"},
			object{"role": "assistant", "content": []any{
				object{"type": "tool_use", "id": "tu_search", "name": "ToolSearch", "input": object{"query": "SendMessage"}},
			}},
			object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "tu_search", "content": []any{
					object{"type": "tool_reference", "tool_name": "SendMessage"},
				}},
			}},
		},
	})
	encoded2, _, tr2, err := messagesToChatRequest(req2, model)
	if err != nil {
		t.Fatal(err)
	}
	o2 := parsed(t, string(encoded2))
	bTools1, _ := json.Marshal(o1["tools"])
	bTools2, _ := json.Marshal(o2["tools"])
	if string(bTools1) != string(bTools2) {
		t.Fatalf("top-level tools changed after tool_reference:\n  turn1: %s\n  turn2: %s", bTools1, bTools2)
	}
	msgs2 := array(o2["messages"])
	toolMsg2 := text(obj(msgs2[3])["content"])
	if !strings.Contains(toolMsg2, `Loaded deferred tool "SendMessage".`) || !strings.Contains(toolMsg2, `invoke the "invoke_deferred_tool" tool`) || strings.Contains(toolMsg2, `"ghost"`) {
		t.Fatalf("unexpected inline deferred tool prompt: %s", toolMsg2)
	}
	// Earlier prefix messages[0..1] stay byte-for-byte identical.
	for i := 0; i < 2; i++ {
		m1, _ := json.Marshal(array(o1["messages"])[i])
		m2, _ := json.Marshal(msgs2[i])
		if string(m1) != string(m2) {
			t.Fatalf("message[%d] drifted between turn 1 and turn 2:\n  %s\n  %s", i, m1, m2)
		}
	}

	// Streaming response unwrapping: trampoline call at index 0 followed by a
	// direct tool at index 1 must unwrap in upstream order and preserve precision.
	sse := strings.Join([]string{
		`data: {"id":"chatcmpl-tr","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c_def","type":"function","function":{"name":"invoke_deferred_tool","arguments":"{\"name\":\"SendMessage\",\"arguments\":"}}]}}]}`,
		`data: {"id":"chatcmpl-tr","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c_dir","type":"function","function":{"name":"read","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
		`data: {"id":"chatcmpl-tr","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"id\":9007199254740993,\"body\":\"hi\"}}"}}]}}]}`,
		`data: {"id":"chatcmpl-tr","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	wStream := httptest.NewRecorder()
	writeChatMessagesResponse(wStream, response(sse), "github-copilot/gemini-4-neon", "gemini-4-neon", true, tr2)
	if wStream.Code != 200 {
		t.Fatalf("stream status %d: %s", wStream.Code, wStream.Body.String())
	}
	var gotTools []string
	var gotJSON []string
	for _, frame := range strings.Split(strings.TrimSpace(wStream.Body.String()), "\n\n") {
		for _, line := range strings.Split(frame, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			ev := parsed(t, strings.TrimPrefix(line, "data: "))
			if text(ev["type"]) == "content_block_start" && text(obj(ev["content_block"])["type"]) == "tool_use" {
				gotTools = append(gotTools, text(obj(ev["content_block"])["name"]))
			}
			if text(ev["type"]) == "content_block_delta" && text(obj(ev["delta"])["type"]) == "input_json_delta" {
				gotJSON = append(gotJSON, text(obj(ev["delta"])["partial_json"]))
			}
		}
	}
	if !reflect.DeepEqual(gotTools, []string{"SendMessage", "read"}) {
		t.Fatalf("unwrapped tool order = %v, want [SendMessage read]\nbody: %s", gotTools, wStream.Body.String())
	}
	if len(gotJSON) != 2 || !strings.Contains(gotJSON[0], "9007199254740993") || gotJSON[1] != `{"path":"a.go"}` {
		t.Fatalf("unexpected unwrapped tool args: %v", gotJSON)
	}

	// Turn 3: replay SendMessage tool_use, repeat SendMessage tool_reference,
	// add mid-conversation tool_addition, and force tool_choice on SendMessage.
	req3, _ := json.Marshal(object{
		"model":  "github-copilot/gemini-4-neon",
		"stream": false,
		"system": "You are Claude Code.",
		"tools":  toolsDef,
		"tool_choice": object{"type": "tool", "name": "SendMessage"},
		"messages": []any{
			object{"role": "user", "content": "find SendMessage"},
			object{"role": "assistant", "content": []any{
				object{"type": "tool_use", "id": "tu_search", "name": "ToolSearch", "input": object{"query": "SendMessage"}},
			}},
			object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "tu_search", "content": []any{
					object{"type": "tool_reference", "tool_name": "SendMessage"},
				}},
			}},
			object{"role": "assistant", "content": []any{
				object{"type": "tool_use", "id": "c_def", "name": "SendMessage", "input": object{"id": json.Number("9007199254740993"), "body": "hi"}},
				object{"type": "tool_use", "id": "c_dir", "name": "read", "input": object{"path": "a.go"}},
			}},
			object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "c_def", "content": "sent"},
				object{"type": "tool_result", "tool_use_id": "c_dir", "content": []any{
					object{"type": "tool_reference", "tool_name": "SendMessage"},
				}},
			}},
			object{"role": "system", "content": []any{
				object{"type": "tool_addition", "tool": object{
					"type": "tool_definition",
					"definition": object{
						"name": "WebFetch", "description": "Fetch URL",
						"input_schema": object{"type": "object", "properties": object{"url": object{"type": "string"}}, "required": []any{"url"}},
					},
				}},
			}},
		},
	})
	encoded3, _, tr3, err := messagesToChatRequest(req3, model)
	if err != nil {
		t.Fatal(err)
	}
	o3 := parsed(t, string(encoded3))
	bTools3, _ := json.Marshal(o3["tools"])
	if string(bTools1) != string(bTools3) {
		t.Fatalf("top-level tools drifted on turn 3 (tool_addition/replay):\n  turn1: %s\n  turn3: %s", bTools1, bTools3)
	}
	msgs3 := array(o3["messages"])
	// Verify historical assistant calls: SendMessage wrapped, read unwrapped.
	asstCalls := array(obj(msgs3[4])["tool_calls"])
	if text(obj(obj(asstCalls[0])["function"])["name"]) != "invoke_deferred_tool" || !strings.Contains(text(obj(obj(asstCalls[0])["function"])["arguments"]), `"name":"SendMessage"`) || !strings.Contains(text(obj(obj(asstCalls[0])["function"])["arguments"]), `9007199254740993`) {
		t.Fatalf("historical deferred tool_use was not re-wrapped properly: %v", asstCalls[0])
	}
	if text(obj(obj(asstCalls[1])["function"])["name"]) != "read" {
		t.Fatalf("direct tool_use must not be wrapped: %v", asstCalls[1])
	}
	// Repeat reference emits compact reminder instead of repeating full schema.
	repeatToolResult := text(obj(msgs3[6])["content"])
	if !strings.Contains(repeatToolResult, `Deferred tool "SendMessage" is already loaded above.`) {
		t.Fatalf("repeat tool_reference should emit concise reminder, got: %s", repeatToolResult)
	}
	// Mid-conversation tool_addition stays inline inside the system message.
	sysAddition := obj(msgs3[7])
	if text(sysAddition["role"]) != "system" || !strings.Contains(text(sysAddition["content"]), `Loaded deferred tool "WebFetch".`) {
		t.Fatalf("tool_addition not expanded inline in system message: %v", sysAddition)
	}
	// tool_choice targeting deferred SendMessage forces invoke_deferred_tool + trailing nudge.
	if text(obj(obj(o3["tool_choice"])["function"])["name"]) != "invoke_deferred_tool" {
		t.Fatalf("tool_choice did not target trampoline: %v", o3["tool_choice"])
	}
	lastMsg := obj(msgs3[len(msgs3)-1])
	if text(lastMsg["role"]) != "system" || !strings.Contains(text(lastMsg["content"]), `Required next tool call: invoke "SendMessage"`) {
		t.Fatalf("missing forced deferred tool instruction: %v", lastMsg)
	}

	// Forced tool_choice rejects an unwrapped call to a different tool.
	if _, err := chatCompletionToMessage(parsed(t, `{
		"id":"cmpl-wrong",
		"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"invoke_deferred_tool","arguments":"{\"name\":\"WebFetch\",\"arguments\":{\"url\":\"https://example.com\"}}"}}
		]}}],
		"usage":{"prompt_tokens":100,"completion_tokens":20}
	}`), "github-copilot/gemini-4-neon", "gemini-4-neon", tr3); err == nil {
		t.Fatal("expected error when trampoline unwrapped a tool other than forced tool_choice")
	}

	// Non-streaming JSON response unwrapping (including double-encoded arguments string)
	// when no tool_choice restriction is active (tr2).
	msg, err := chatCompletionToMessage(parsed(t, `{
		"id":"cmpl-ns",
		"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
			{"id":"c1","type":"function","function":{"name":"invoke_deferred_tool","arguments":"{\"name\":\"WebFetch\",\"arguments\":\"{\\\"url\\\":\\\"https://example.com\\\"}\"}"}}
		]}}],
		"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":90}}
	}`), "github-copilot/gemini-4-neon", "gemini-4-neon", tr2)
	if err != nil {
		t.Fatal(err)
	}
	c0 := obj(array(msg["content"])[0])
	if text(c0["type"]) != "tool_use" || text(c0["name"]) != "WebFetch" || text(obj(c0["input"])["url"]) != "https://example.com" {
		t.Fatalf("non-streaming trampoline unwrap failed: %v", msg)
	}

	// tool_choice targeting an unloaded deferred tool must be rejected.
	reqBadChoice, _ := json.Marshal(object{
		"model":       "github-copilot/gemini-4-neon",
		"tools":       toolsDef,
		"tool_choice": object{"type": "tool", "name": "UnloadedTool"},
		"messages":    []any{object{"role": "user", "content": "hi"}},
	})
	if _, _, _, err := messagesToChatRequest(reqBadChoice, model); err == nil {
		t.Fatal("expected error for tool_choice targeting unloaded deferred tool")
	}
}

func TestMessagesChatTrampolineCollisionAndTruncation(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions", Tools: true}
	req, _ := json.Marshal(object{
		"model": "github-copilot/gemini-4-neon",
		"tools": []any{
			object{"name": "invoke_deferred_tool", "description": "User's own direct tool", "input_schema": object{"type": "object", "properties": object{}}},
			object{"name": "SecretTool", "description": "Deferred", "defer_loading": true, "input_schema": object{"type": "object", "properties": object{}}},
		},
		"messages": []any{object{"role": "user", "content": "hi"}},
	})
	encoded, _, tr, err := messagesToChatRequest(req, model)
	if err != nil {
		t.Fatal(err)
	}
	if tr == nil || tr.name != chatTrampolineFallbackBase {
		t.Fatalf("expected fallback trampoline name %q, got %#v", chatTrampolineFallbackBase, tr)
	}
	names := chatToolNames(parsed(t, string(encoded))["tools"])
	if !reflect.DeepEqual(names, []string{"invoke_deferred_tool", "cc_invoke_deferred_tool"}) {
		t.Fatalf("unexpected tools after name collision: %v", names)
	}

	// Truncated trampoline JSON on finish_reason="length" must drop cleanly without failing.
	truncSSE := strings.Join([]string{
		`data: {"id":"c-len","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c0","type":"function","function":{"name":"cc_invoke_deferred_tool","arguments":"{\"name\":\"SecretTool\",\"arguments\":{\"k\":"}}]}}]}`,
		`data: {"id":"c-len","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	w := httptest.NewRecorder()
	writeChatMessagesResponse(w, response(truncSSE), "github-copilot/gemini-4-neon", "gemini-4-neon", true, tr)
	if strings.Contains(w.Body.String(), "event: error") || !strings.Contains(w.Body.String(), `"stop_reason":"max_tokens"`) {
		t.Fatalf("truncated trampoline call on length should finish cleanly as max_tokens: %s", w.Body.String())
	}

	// Deferred tool literally named invoke_deferred_tool must both unwrap and re-wrap on history replay.
	reqSelfNamed, _ := json.Marshal(object{
		"model": "github-copilot/gemini-4-neon",
		"tools": []any{
			object{"name": "ToolSearch", "description": "Search", "input_schema": object{"type": "object", "properties": object{"query": object{"type": "string"}}, "required": []any{"query"}}},
			object{"name": "invoke_deferred_tool", "description": "Deferred tool sharing trampoline name", "defer_loading": true, "input_schema": object{"type": "object", "properties": object{"foo": object{"type": "string"}}, "required": []any{"foo"}}},
		},
		"messages": []any{
			object{"role": "user", "content": "find"},
			object{"role": "assistant", "content": []any{object{"type": "tool_use", "id": "s1", "name": "ToolSearch", "input": object{"query": "invoke"}}}},
			object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "s1", "content": []any{object{"type": "tool_reference", "tool_name": "invoke_deferred_tool"}}}}},
			object{"role": "assistant", "content": []any{object{"type": "tool_use", "id": "c1", "name": "invoke_deferred_tool", "input": object{"foo": "bar"}}}},
			object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": "c1", "content": "ok"}}},
		},
	})
	encSelf, _, trSelf, err := messagesToChatRequest(reqSelfNamed, model)
	if err != nil {
		t.Fatal(err)
	}
	oSelf := parsed(t, string(encSelf))
	asstSelf := obj(array(oSelf["messages"])[3])
	callSelf := obj(obj(array(asstSelf["tool_calls"])[0])["function"])
	if text(callSelf["name"]) != "invoke_deferred_tool" || text(callSelf["arguments"]) != `{"name":"invoke_deferred_tool","arguments":{"foo":"bar"}}` {
		t.Fatalf("deferred tool named invoke_deferred_tool was not re-wrapped in history: %v", callSelf)
	}
	msgSelf, err := chatCompletionToMessage(parsed(t, `{
		"id":"cmpl-self",
		"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
			{"id":"c2","type":"function","function":{"name":"invoke_deferred_tool","arguments":"{\"name\":\"invoke_deferred_tool\",\"arguments\":{\"foo\":\"baz\"}}"}}
		]}}]
	}`), "github-copilot/gemini-4-neon", "gemini-4-neon", trSelf)
	if err != nil {
		t.Fatal(err)
	}
	blockSelf := obj(array(msgSelf["content"])[0])
	if text(blockSelf["name"]) != "invoke_deferred_tool" || text(obj(blockSelf["input"])["foo"]) != "baz" {
		t.Fatalf("deferred tool named invoke_deferred_tool failed to unwrap: %v", msgSelf)
	}
}

func TestResponsesChatTrampolineNamespacesCustomToolsAndReplay(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions", Tools: true}
	baseTools := []any{
		object{"type": "function", "name": "shell", "description": "Run command", "parameters": object{"type": "object", "properties": object{"cmd": object{"type": "string"}}, "required": []any{"cmd"}}},
		object{"type": "tool_search", "execution": "client", "description": "Search tools", "parameters": object{"type": "object", "properties": object{"query": object{"type": "string"}}, "required": []any{"query"}}},
	}

	// Turn 1: before discovery, top-level tools are [shell, cc_tool_<search>, invoke_deferred_tool].
	req1, _ := json.Marshal(object{
		"model":        "github-copilot/gemini-4-neon",
		"stream":       true,
		"instructions": "You are Codex.",
		"tools":        baseTools,
		"input":        []any{object{"type": "message", "role": "user", "content": "search crm and patch"}},
	})
	encoded1, _, _, err := responsesToChatRequest(req1, model)
	if err != nil {
		t.Fatal(err)
	}
	o1 := parsed(t, string(encoded1))
	t1Names := chatToolNames(o1["tools"])
	if len(t1Names) != 3 || t1Names[0] != "shell" || !strings.HasPrefix(t1Names[1], "cc_tool_") || t1Names[2] != "invoke_deferred_tool" {
		t.Fatalf("turn 1 responses tools = %v", t1Names)
	}

	// Turn 2: tool_search_output returns a namespaced function + a custom tool.
	req2, _ := json.Marshal(object{
		"model":        "github-copilot/gemini-4-neon",
		"stream":       true,
		"instructions": "You are Codex.",
		"tools":        baseTools,
		"tool_choice":  object{"type": "function", "namespace": "crm", "name": "lookup"},
		"input": []any{
			object{"type": "message", "role": "user", "content": "search crm and patch"},
			object{"type": "tool_search_call", "call_id": "ts_1", "execution": "client", "arguments": object{"query": "crm patch"}},
			object{"type": "tool_search_output", "call_id": "ts_1", "execution": "client", "status": "completed", "tools": []any{
				object{"type": "namespace", "name": "crm", "tools": []any{
					object{"type": "function", "name": "lookup", "description": "Lookup customer", "parameters": object{"type": "object", "properties": object{"id": object{"type": "string"}}, "required": []any{"id"}}},
				}},
				object{"type": "custom", "name": "patcher", "description": "Apply patch", "format": object{"type": "text"}},
			}},
		},
	})
	encoded2, _, bridge2, err := responsesToChatRequest(req2, model)
	if err != nil {
		t.Fatal(err)
	}
	o2 := parsed(t, string(encoded2))
	bTools1, _ := json.Marshal(o1["tools"])
	bTools2, _ := json.Marshal(o2["tools"])
	if string(bTools1) != string(bTools2) {
		t.Fatalf("Responses top-level tools drifted after tool_search_output:\n  turn1: %s\n  turn2: %s", bTools1, bTools2)
	}
	crmAlias := bridge2.tools.names[toolIdentity{namespace: "crm", name: "lookup", kind: "function"}]
	msgs2 := array(o2["messages"])
	searchOutText := text(obj(msgs2[3])["content"])
	if !strings.Contains(searchOutText, fmt.Sprintf(`Loaded deferred tool %q (namespace "crm", tool "lookup").`, crmAlias)) ||
		!strings.Contains(searchOutText, `Loaded deferred tool "patcher".`) {
		t.Fatalf("tool_search_output missing inline schemas: %s", searchOutText)
	}
	if text(obj(obj(o2["tool_choice"])["function"])["name"]) != "invoke_deferred_tool" {
		t.Fatalf("tool_choice on deferred namespaced tool did not route to trampoline: %v", o2["tool_choice"])
	}
	if last := obj(msgs2[len(msgs2)-1]); text(last["role"]) != "system" || !strings.Contains(text(last["content"]), crmAlias) {
		t.Fatalf("missing forced deferred tool instruction in Responses request: %v", last)
	}

	// Forced tool_choice on crm.lookup rejects an unwrapped call to a different tool (patcher).
	wrongChoiceSSE := strings.Join([]string{
		fmt.Sprintf(`data: {"id":"cr-bad","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c_pat","type":"function","function":{"name":"invoke_deferred_tool","arguments":%q}}]}}]}`, `{"name":"patcher","arguments":{"input":"*** Begin Patch"}}`),
		`data: {"id":"cr-bad","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	wWrong := httptest.NewRecorder()
	writeChatResponsesResponse(wWrong, response(wrongChoiceSSE), "github-copilot/gemini-4-neon", "gemini-4-neon", true, bridge2)
	if !strings.Contains(wWrong.Body.String(), "event: error") || !strings.Contains(wWrong.Body.String(), "instead of forced tool") {
		t.Fatalf("expected forced tool_choice mismatch error, got: %s", wWrong.Body.String())
	}

	// Streamed response unwrapping without forced tool_choice: both namespaced function_call
	// and deferred custom_tool_call restore cleanly.
	bridge2.trampoline.forcedTool = ""
	sse := strings.Join([]string{
		fmt.Sprintf(`data: {"id":"cr-1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c_crm","type":"function","function":{"name":"invoke_deferred_tool","arguments":%q}}]}}]}`, fmt.Sprintf(`{"name":%q,"arguments":{"id":"cust-7"}}`, crmAlias)),
		fmt.Sprintf(`data: {"id":"cr-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c_pat","type":"function","function":{"name":"invoke_deferred_tool","arguments":%q}}]}}]}`, `{"name":"patcher","arguments":{"input":"*** Begin Patch"}}`),
		`data: {"id":"cr-1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	wResp := httptest.NewRecorder()
	writeChatResponsesResponse(wResp, response(sse), "github-copilot/gemini-4-neon", "gemini-4-neon", true, bridge2)
	var completed object
	for _, frame := range strings.Split(strings.TrimSpace(wResp.Body.String()), "\n\n") {
		if strings.Contains(frame, "event: response.completed") {
			for _, line := range strings.Split(frame, "\n") {
				if strings.HasPrefix(line, "data: ") {
					completed = obj(parsed(t, strings.TrimPrefix(line, "data: "))["response"])
				}
			}
		}
	}
	if completed == nil {
		t.Fatalf("no response.completed event: %s", wResp.Body.String())
	}
	outItems := array(completed["output"])
	if len(outItems) != 2 {
		t.Fatalf("expected 2 output items, got %v", outItems)
	}
	fc := obj(outItems[0])
	if text(fc["type"]) != "function_call" || text(fc["namespace"]) != "crm" || text(fc["name"]) != "lookup" || text(fc["arguments"]) != `{"id":"cust-7"}` {
		t.Fatalf("namespaced function_call unwrap mismatch: %v", fc)
	}
	ctc := obj(outItems[1])
	if text(ctc["type"]) != "custom_tool_call" || text(ctc["name"]) != "patcher" || text(ctc["input"]) != "*** Begin Patch" {
		t.Fatalf("deferred custom_tool_call unwrap mismatch: %v", ctc)
	}

	// Turn 3: replay both deferred calls + a direct shell call -> deferred calls wrap, shell stays direct.
	req3, _ := json.Marshal(object{
		"model":        "github-copilot/gemini-4-neon",
		"stream":       false,
		"instructions": "You are Codex.",
		"tools":        baseTools,
		"input": []any{
			object{"type": "message", "role": "user", "content": "search crm and patch"},
			object{"type": "tool_search_call", "call_id": "ts_1", "execution": "client", "arguments": object{"query": "crm patch"}},
			object{"type": "tool_search_output", "call_id": "ts_1", "execution": "client", "status": "completed", "tools": []any{
				object{"type": "namespace", "name": "crm", "tools": []any{
					object{"type": "function", "name": "lookup", "description": "Lookup customer", "parameters": object{"type": "object", "properties": object{"id": object{"type": "string"}}, "required": []any{"id"}}},
				}},
				object{"type": "custom", "name": "patcher", "description": "Apply patch", "format": object{"type": "text"}},
			}},
			object{"type": "function_call", "call_id": "c_crm", "namespace": "crm", "name": "lookup", "arguments": `{"id":"cust-7"}`},
			object{"type": "custom_tool_call", "call_id": "c_pat", "name": "patcher", "input": "*** Begin Patch"},
			object{"type": "function_call", "call_id": "c_sh", "name": "shell", "arguments": `{"cmd":"ls"}`},
			object{"type": "function_call_output", "call_id": "c_crm", "output": "found"},
			object{"type": "custom_tool_call_output", "call_id": "c_pat", "output": "patched"},
			object{"type": "function_call_output", "call_id": "c_sh", "output": "ok"},
		},
	})
	encoded3, _, _, err := responsesToChatRequest(req3, model)
	if err != nil {
		t.Fatal(err)
	}
	o3 := parsed(t, string(encoded3))
	bTools3, _ := json.Marshal(o3["tools"])
	if string(bTools1) != string(bTools3) {
		t.Fatalf("Responses top-level tools drifted on turn 3:\n  turn1: %s\n  turn3: %s", bTools1, bTools3)
	}
	asst3 := obj(array(o3["messages"])[4])
	calls3 := array(asst3["tool_calls"])
	if len(calls3) != 3 {
		t.Fatalf("expected 3 assistant tool_calls, got %v", calls3)
	}
	if text(obj(obj(calls3[0])["function"])["name"]) != "invoke_deferred_tool" || !strings.Contains(text(obj(obj(calls3[0])["function"])["arguments"]), crmAlias) {
		t.Fatalf("replayed namespaced call not wrapped: %v", calls3[0])
	}
	if text(obj(obj(calls3[1])["function"])["name"]) != "invoke_deferred_tool" || !strings.Contains(text(obj(obj(calls3[1])["function"])["arguments"]), `"name":"patcher"`) || !strings.Contains(text(obj(obj(calls3[1])["function"])["arguments"]), `"input":"*** Begin Patch"`) {
		t.Fatalf("replayed deferred custom tool call not wrapped: %v", calls3[1])
	}
	if text(obj(obj(calls3[2])["function"])["name"]) != "shell" {
		t.Fatalf("direct shell call must not be wrapped: %v", calls3[2])
	}

	// Schema update on re-discovery must re-expand the updated schema in place
	// while an identical repeat still collapses to the short reminder.
	reqSchemaUpdate, _ := json.Marshal(object{
		"model":        "github-copilot/gemini-4-neon",
		"instructions": "You are Codex.",
		"tools":        baseTools,
		"input": []any{
			object{"type": "message", "role": "user", "content": "search crm"},
			object{"type": "tool_search_call", "call_id": "ts_1", "execution": "client", "arguments": object{"query": "crm"}},
			object{"type": "tool_search_output", "call_id": "ts_1", "execution": "client", "status": "completed", "tools": []any{
				object{"type": "namespace", "name": "crm", "tools": []any{
					object{"type": "function", "name": "lookup", "description": "Lookup v1", "parameters": object{"type": "object", "properties": object{"id": object{"type": "string"}}, "required": []any{"id"}}},
				}},
			}},
			object{"type": "tool_search_call", "call_id": "ts_2", "execution": "client", "arguments": object{"query": "crm"}},
			object{"type": "tool_search_output", "call_id": "ts_2", "execution": "client", "status": "completed", "tools": []any{
				object{"type": "namespace", "name": "crm", "tools": []any{
					object{"type": "function", "name": "lookup", "description": "Lookup v1", "parameters": object{"type": "object", "properties": object{"id": object{"type": "string"}}, "required": []any{"id"}}},
				}},
			}},
			object{"type": "tool_search_call", "call_id": "ts_3", "execution": "client", "arguments": object{"query": "crm"}},
			object{"type": "tool_search_output", "call_id": "ts_3", "execution": "client", "status": "completed", "tools": []any{
				object{"type": "namespace", "name": "crm", "tools": []any{
					object{"type": "function", "name": "lookup", "description": "Lookup v2", "parameters": object{"type": "object", "properties": object{"customer_id": object{"type": "string"}}, "required": []any{"customer_id"}}},
				}},
			}},
		},
	})
	encUpd, _, _, err := responsesToChatRequest(reqSchemaUpdate, model)
	if err != nil {
		t.Fatal(err)
	}
	msgsUpd := array(parsed(t, string(encUpd))["messages"])
	if !strings.Contains(text(obj(msgsUpd[5])["content"]), "is already loaded above.") {
		t.Fatalf("identical repeat discovery should collapse to reminder, got: %s", text(obj(msgsUpd[5])["content"]))
	}
	if !strings.Contains(text(obj(msgsUpd[7])["content"]), `"customer_id"`) || strings.Contains(text(obj(msgsUpd[7])["content"]), "is already loaded above.") {
		t.Fatalf("updated tool schema should re-expand in place, got: %s", text(obj(msgsUpd[7])["content"]))
	}

	// Compaction / tool-removed request containing historical tool_search_output
	// must NOT inject invoke_deferred_tool or instruct the model to invoke old tools.
	reqCompact, _ := json.Marshal(object{
		"model":        "github-copilot/gemini-4-neon",
		"instructions": "Summarize this conversation.",
		"input": []any{
			object{"type": "message", "role": "user", "content": "search crm"},
			object{"type": "tool_search_call", "call_id": "ts_1", "execution": "client", "arguments": object{"query": "crm"}},
			object{"type": "tool_search_output", "call_id": "ts_1", "execution": "client", "status": "completed", "tools": []any{
				object{"type": "namespace", "name": "crm", "tools": []any{
					object{"type": "function", "name": "lookup", "description": "Lookup", "parameters": object{"type": "object", "properties": object{"id": object{"type": "string"}}, "required": []any{"id"}}},
				}},
			}},
			object{"type": "message", "role": "user", "content": "compact now"},
		},
	})
	encCompact, _, bridgeCompact, err := responsesToChatRequest(reqCompact, model)
	if err != nil {
		t.Fatal(err)
	}
	if bridgeCompact.trampoline != nil {
		t.Fatalf("tool-less compaction request should not activate trampoline")
	}
	oCompact := parsed(t, string(encCompact))
	if oCompact["tools"] != nil {
		t.Fatalf("tool-less compaction request should not emit top-level tools: %v", oCompact["tools"])
	}
	if strings.Contains(string(encCompact), "invoke_deferred_tool") {
		t.Fatalf("tool-less compaction request should not mention invoke_deferred_tool: %s", string(encCompact))
	}
}

func TestServerEndToEndChatTrampolineUnwrapsDeferredToolCall(t *testing.T) {
	var upstreamBody []byte
	client := &rawClient{fn: func(_ context.Context, r provider.RawRequest) (*http.Response, error) {
		upstreamBody = r.Body
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{
				"id":"chatcmpl-tr-srv",
				"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[
					{"id":"call_9","type":"function","function":{"name":"invoke_deferred_tool","arguments":"{\"name\":\"SendMessage\",\"arguments\":{\"to\":\"alice\"}}"}}
				]}}],
				"usage":{"prompt_tokens":200,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":180}}
			}`)),
		}, nil
	}}
	s := New("fixture-key")
	s.Update(map[string]Target{"p1": {Client: client}}, map[string]Profile{"fixture": {ID: "fixture-id", Models: []Model{
		{ProviderID: "p1", ID: "github-copilot/gemini-4-neon", Model: provider.Model{ID: "gemini-4-neon", Name: "Gemini 4 Neon", Endpoint: "/chat/completions", Tools: true}},
	}}})
	if err := s.Start(0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	base := "http://" + s.Address() + "/fixture"

	reqBody := `{
		"model":"github-copilot/gemini-4-neon",
		"max_tokens":128,
		"tools":[
			{"name":"ToolSearch","description":"Search","input_schema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
			{"name":"SendMessage","description":"Send","defer_loading":true,"input_schema":{"type":"object","properties":{"to":{"type":"string"}},"required":["to"]}}
		],
		"messages":[
			{"role":"user","content":"send to alice"},
			{"role":"assistant","content":[{"type":"tool_use","id":"ts1","name":"ToolSearch","input":{"query":"SendMessage"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"ts1","content":[{"type":"tool_reference","tool_name":"SendMessage"}]}]}
		]
	}`
	res := send(t, "POST", base+"/v1/messages", reqBody, map[string]string{
		"x-api-key":         "fixture-key",
		"anthropic-version": "2023-06-01",
	})
	defer res.Body.Close()
	resBody, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		t.Fatalf("status %d: %s", res.StatusCode, resBody)
	}
	// Upstream must only see [ToolSearch, invoke_deferred_tool], never SendMessage.
	upNames := chatToolNames(parsed(t, string(upstreamBody))["tools"])
	if !reflect.DeepEqual(upNames, []string{"ToolSearch", "invoke_deferred_tool"}) {
		t.Fatalf("upstream tools = %v, want [ToolSearch invoke_deferred_tool]", upNames)
	}
	// Client must receive unwrapped tool_use for SendMessage.
	reply := parsed(t, string(resBody))
	c0 := obj(array(reply["content"])[0])
	if text(c0["type"]) != "tool_use" || text(c0["name"]) != "SendMessage" || text(obj(c0["input"])["to"]) != "alice" {
		t.Fatalf("client did not receive unwrapped SendMessage tool_use: %s", resBody)
	}
}

func TestChatTrampolineMessagesErrorSchemaReminder(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions", Tools: true}
	reqBody := `{
		"model":"gemini-4-neon",
		"max_tokens":128,
		"tools":[
			{"name":"ToolSearch","description":"Search","input_schema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},
			{"name":"SendMessage","description":"Send a message","defer_loading":true,"input_schema":{"type":"object","properties":{"recipient":{"type":"string"},"body":{"type":"string"}},"required":["recipient","body"]}},
			{"name":"UploadImage","description":"Upload image","defer_loading":true,"input_schema":{"type":"object","properties":{"url":{"type":"string"}},"required":["url"]}},
			{"name":"SecretTool","description":"Unloaded secret","defer_loading":true,"input_schema":{"type":"object","properties":{"secret":{"type":"string"}},"required":["secret"]}},
			{"name":"invoke_deferred_tool","description":"Same-named deferred tool","defer_loading":true,"input_schema":{"type":"object","properties":{"flag":{"type":"boolean"}},"required":["flag"]}}
		],
		"messages":[
			{"role":"user","content":"start"},
			{"role":"assistant","content":[{"type":"tool_use","id":"ts1","name":"ToolSearch","input":{"query":"SendMessage"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"ts1","content":[
				{"type":"tool_reference","tool_name":"SendMessage"},
				{"type":"tool_reference","tool_name":"UploadImage"},
				{"type":"tool_reference","tool_name":"invoke_deferred_tool"}
			]}]},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"c_err_str","name":"SendMessage","input":{"recipient":"alice"}},
				{"type":"tool_use","id":"c_err_dup","name":"SendMessage","input":{"recipient":"bob"}},
				{"type":"tool_use","id":"c_err_mm","name":"UploadImage","input":{}},
				{"type":"tool_use","id":"c_err_empty","name":"invoke_deferred_tool","input":{}},
				{"type":"tool_use","id":"c_ok","name":"SendMessage","input":{"recipient":"alice","body":"hi"}},
				{"type":"tool_use","id":"c_direct_err","name":"ToolSearch","input":{}},
				{"type":"tool_use","id":"ts_parallel","name":"ToolSearch","input":{"query":"SecretTool"}},
				{"type":"tool_use","id":"c_unloaded_err","name":"SecretTool","input":{}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"c_err_str","is_error":true,"content":"InputValidationError: missing body"},
				{"type":"tool_result","tool_use_id":"c_err_dup","is_error":true,"content":"InputValidationError: missing body 2"},
				{"type":"tool_result","tool_use_id":"c_err_mm","is_error":true,"content":[
					{"type":"text","text":"bad payload"},
					{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}
				]},
				{"type":"tool_result","tool_use_id":"c_err_empty","is_error":true,"content":""},
				{"type":"tool_result","tool_use_id":"c_ok","content":"sent"},
				{"type":"tool_result","tool_use_id":"c_direct_err","is_error":true,"content":"missing query"},
				{"type":"tool_result","tool_use_id":"ts_parallel","content":[{"type":"tool_reference","tool_name":"SecretTool"}]},
				{"type":"tool_result","tool_use_id":"c_unloaded_err","is_error":true,"content":"tool not loaded"}
			]},
			{"role":"assistant","content":[
				{"type":"tool_use","id":"c_err_str","name":"ToolSearch","input":{}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"c_err_str","is_error":true,"content":"reused id direct error"}
			]}
		]
	}`
	out, _, _, err := messagesToChatRequest([]byte(reqBody), model)
	if err != nil {
		t.Fatalf("messagesToChatRequest: %v", err)
	}
	toolsByCallID := map[string][]object{}
	for _, raw := range array(parsed(t, string(out))["messages"]) {
		msg := obj(raw)
		if text(msg["role"]) == "tool" {
			id := text(msg["tool_call_id"])
			toolsByCallID[id] = append(toolsByCallID[id], msg)
		}
	}

	// 1. Errored deferred tool with string content gets conditional reference + schema.
	strContent := text(toolsByCallID["c_err_str"][0]["content"])
	if !strings.HasPrefix(strContent, "[Tool error]\nInputValidationError: missing body\n\nDeferred tool \"SendMessage\" schema reference: if retrying,") {
		t.Fatalf("c_err_str missing conditional schema reference: %q", strContent)
	}
	if !strings.Contains(strContent, `"required":["recipient","body"]`) {
		t.Fatalf("c_err_str missing SendMessage schema: %q", strContent)
	}

	// 2. Second parallel error for the same deferred tool in the same user batch is deduplicated.
	if got := text(toolsByCallID["c_err_dup"][0]["content"]); got != "[Tool error]\nInputValidationError: missing body 2" {
		t.Fatalf("c_err_dup should not duplicate schema in same batch: %q", got)
	}

	// 3. Errored deferred tool with multimodal content keeps image and appends reminder text part.
	mmParts := array(toolsByCallID["c_err_mm"][0]["content"])
	if len(mmParts) != 4 {
		t.Fatalf("c_err_mm parts len = %d, want 4: %#v", len(mmParts), mmParts)
	}
	if text(obj(mmParts[2])["type"]) != "image_url" {
		t.Fatalf("c_err_mm image part lost: %#v", mmParts)
	}
	lastMM := text(obj(mmParts[3])["text"])
	if !strings.Contains(lastMM, `Deferred tool "UploadImage" schema reference:`) || !strings.Contains(lastMM, `"required":["url"]`) {
		t.Fatalf("c_err_mm trailing reminder invalid: %q", lastMM)
	}

	// 4. Same-named deferred tool with empty string error content gets reminder with no extra blank break.
	emptyContent := text(toolsByCallID["c_err_empty"][0]["content"])
	if !strings.HasPrefix(emptyContent, "[Tool error]\n\nDeferred tool \"invoke_deferred_tool\" schema reference:") {
		t.Fatalf("c_err_empty unexpected content: %q", emptyContent)
	}
	if !strings.Contains(emptyContent, `"flag"`) {
		t.Fatalf("c_err_empty missing schema: %q", emptyContent)
	}

	// 5. Successful deferred tool gets no reminder.
	if got := text(toolsByCallID["c_ok"][0]["content"]); got != "sent" {
		t.Fatalf("c_ok content = %q, want %q", got, "sent")
	}

	// 6. Direct tool error gets no reminder.
	if got := text(toolsByCallID["c_direct_err"][0]["content"]); got != "[Tool error]\nmissing query" {
		t.Fatalf("c_direct_err content = %q, want %q", got, "[Tool error]\nmissing query")
	}

	// 7. Parallel ToolSearch returning first must not leak schema to a sibling call that ran before discovery.
	if got := text(toolsByCallID["c_unloaded_err"][0]["content"]); got != "[Tool error]\ntool not loaded" {
		t.Fatalf("c_unloaded_err leaked schema from parallel ToolSearch: %q", got)
	}

	// 8. Reused tool_use_id in a later turn for a direct tool must not inherit the earlier deferred tool.
	if got := text(toolsByCallID["c_err_str"][1]["content"]); got != "[Tool error]\nreused id direct error" {
		t.Fatalf("reused call ID leaked earlier deferred schema: %q", got)
	}
}

func TestChatTrampolineErrorSchemaReminderSizeCap(t *testing.T) {
	trampoline := newChatToolTrampoline(map[string]bool{"ToolSearch": true})
	hugeSchema := `{"name":"HugeTool","parameters":{"type":"object","description":"` + strings.Repeat("x", maxTrampolineErrorSchemaBytes+1) + `"}}`
	got := trampoline.formatErrorSchemaReminder("HugeTool", hugeSchema)
	if !strings.Contains(got, `Deferred tool "HugeTool" schema reference: if retrying, verify arguments against its schema loaded earlier`) {
		t.Fatalf("oversized schema should emit compact reference, got: %q", got)
	}
	if strings.Contains(got, "xxxx") {
		t.Fatalf("oversized schema body should not be repeated in reminder")
	}
}

func TestChatTrampolineErrorSchemaReminderChronologicalPrefix(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", Endpoint: "/chat/completions", Tools: true}
	turn1 := `{
		"model":"gemini-4-neon",
		"max_tokens":128,
		"tools":[
			{"name":"ToolSearch","description":"Search","input_schema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}
		],
		"messages":[
			{"role":"user","content":"start"},
			{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Deploy","description":"Deploy service","input_schema":{"type":"object","properties":{"env":{"type":"string"}},"required":["env"]}}}}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Deploy","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"missing env"}]}
		]
	}`
	turn2 := `{
		"model":"gemini-4-neon",
		"max_tokens":128,
		"tools":[
			{"name":"ToolSearch","description":"Search","input_schema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}}
		],
		"messages":[
			{"role":"user","content":"start"},
			{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"Deploy","description":"Deploy service","input_schema":{"type":"object","properties":{"env":{"type":"string"}},"required":["env"]}}}}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"c1","name":"Deploy","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","is_error":true,"content":"missing env"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"c2","name":"Deploy","input":{"env":"prod"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"c2","content":"deployed"}]}
		]
	}`
	out1, _, _, err := messagesToChatRequest([]byte(turn1), model)
	if err != nil {
		t.Fatalf("turn1: %v", err)
	}
	out2, _, _, err := messagesToChatRequest([]byte(turn2), model)
	if err != nil {
		t.Fatalf("turn2: %v", err)
	}
	msgs1 := array(parsed(t, string(out1))["messages"])
	msgs2 := array(parsed(t, string(out2))["messages"])
	// Prefix of turn2 must be byte-identical to turn1 (preserving prompt cache across error recovery).
	b1, _ := json.Marshal(msgs1)
	b2Prefix, _ := json.Marshal(msgs2[:len(msgs1)])
	if string(b1) != string(b2Prefix) {
		t.Fatalf("prefix mutated across turns:\nturn1: %s\nturn2: %s", b1, b2Prefix)
	}
	// c1 error includes Deploy's schema reminder; c2 success does not.
	c1Content := text(obj(msgs2[3])["content"])
	c2Content := text(obj(msgs2[5])["content"])
	if !strings.Contains(c1Content, `Deferred tool "Deploy" schema reference:`) || !strings.Contains(c1Content, `"required":["env"]`) {
		t.Fatalf("c1 reminder missing Deploy schema: %q", c1Content)
	}
	if c2Content != "deployed" {
		t.Fatalf("c2 content = %q, want %q", c2Content, "deployed")
	}
}

func chatToolNames(raw any) []string {
	list := array(raw)
	names := make([]string, 0, len(list))
	for _, v := range list {
		names = append(names, text(obj(obj(v)["function"])["name"]))
	}
	return names
}
