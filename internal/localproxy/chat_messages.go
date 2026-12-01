package localproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/fondoger/copilotchat/internal/provider"
)

func messagesToChatRequest(body []byte, model provider.Model) ([]byte, bool, error) {
	src, stream, _, err := prepareMessagesRequest(body, false)
	if err != nil {
		return nil, false, err
	}
	loadedTools, err := resolveMessagesTools(src)
	if err != nil {
		return nil, false, err
	}

	dst := object{"model": model.ID, "stream": stream}
	if stream {
		dst["stream_options"] = object{"include_usage": true}
	}

	messages := []any{}
	if system := src["system"]; system != nil {
		instructions, err := systemText(system)
		if err != nil {
			return nil, false, err
		}
		if instructions != "" {
			messages = append(messages, object{"role": "system", "content": instructions})
		}
	}

	var inlineTools []any
	for index, value := range array(src["messages"]) {
		role, blocks, err := normalizeMessageBlocks(obj(value), index)
		if err != nil {
			return nil, false, err
		}

		switch role {
		case "system", "developer":
			var parts []string
			for _, v := range blocks {
				block := obj(v)
				if role == "system" && block["type"] == "tool_addition" {
					tool, err := convertChatToolAddition(block, model)
					if err != nil {
						return nil, false, fmt.Errorf("messages[%d]: %w", index, err)
					}
					inlineTools = append(inlineTools, tool)
					continue
				}
				if text(block["type"]) != "text" {
					return nil, false, fmt.Errorf("messages[%d]: only text blocks are supported for role %q", index, role)
				}
				if s := text(block["text"]); s != "" {
					parts = append(parts, s)
				}
			}
			// Keep mid-conversation system/developer messages in place so
			// appending turns never invalidates the cached prompt prefix.
			if len(parts) > 0 {
				messages = append(messages, object{"role": role, "content": strings.Join(parts, "\n\n")})
			}

		case "user":
			var userParts []object
			flushUser := func() {
				if len(userParts) > 0 {
					messages = append(messages, object{"role": "user", "content": chatTextOrParts(userParts)})
					userParts = nil
				}
			}
			for _, v := range blocks {
				block := obj(v)
				switch text(block["type"]) {
				case "tool_result":
					flushUser()
					id := text(block["tool_use_id"])
					if id == "" {
						return nil, false, errors.New("tool_result needs tool_use_id")
					}
					toolContent, err := chatToolResultContent(block)
					if err != nil {
						return nil, false, err
					}
					messages = append(messages, object{"role": "tool", "tool_call_id": id, "content": toolContent})
				case "text", "image", "document":
					part, err := chatContentPart(block)
					if err != nil {
						return nil, false, err
					}
					userParts = append(userParts, part)
				default:
					return nil, false, fmt.Errorf("Messages content block %q cannot be converted to Chat Completions", text(block["type"]))
				}
			}
			flushUser()

		case "assistant":
			var texts []string
			var toolCalls []any
			var reasoningOpaque, reasoningText string
			for _, v := range blocks {
				block := obj(v)
				switch text(block["type"]) {
				case "text":
					if s := text(block["text"]); s != "" {
						texts = append(texts, s)
					}
				case "tool_use":
					id, name := text(block["id"]), text(block["name"])
					if id == "" || name == "" {
						return nil, false, errors.New("invalid tool_use block")
					}
					args := block["input"]
					if args == nil {
						args = object{}
					}
					encoded, err := json.Marshal(args)
					if err != nil {
						return nil, false, err
					}
					toolCalls = append(toolCalls, object{
						"id":   id,
						"type": "function",
						"function": object{
							"name":      name,
							"arguments": string(encoded),
						},
					})
				case "thinking", "redacted_thinking":
					opaque, rtext, matched, err := decodeChatReasoning(chatMessagesReasoningPrefix, model.ID, text(block["signature"]))
					if err != nil {
						return nil, false, err
					}
					if matched {
						if opaque != "" {
							reasoningOpaque = opaque
						}
						if rtext != "" {
							reasoningText = rtext
						}
					}
				case "server_tool_use", "tool_search_tool_result":
					return nil, false, errors.New("hosted server tool history is not supported by the Chat Completions bridge")
				default:
					return nil, false, fmt.Errorf("Messages content block %q cannot be converted to Chat Completions", text(block["type"]))
				}
			}
			if len(texts) == 0 && len(toolCalls) == 0 && reasoningOpaque == "" && reasoningText == "" {
				continue
			}
			messages = append(messages, buildChatAssistantMessage(texts, toolCalls, reasoningOpaque, reasoningText))
		}
	}
	if len(messages) == 0 {
		return nil, false, errors.New("messages must contain at least one non-empty message")
	}
	dst["messages"] = messages

	if n := number(src["max_tokens"]); n > 0 {
		if model.MaxOutputTokens > 0 {
			n = min(n, model.MaxOutputTokens)
		}
		dst["max_tokens"] = n
	}
	copyNonReasoningSampling(dst, src, model)
	if stops := array(src["stop_sequences"]); len(stops) > 0 {
		stopList := make([]string, 0, len(stops))
		for _, s := range stops {
			if str, ok := s.(string); ok {
				stopList = append(stopList, str)
			}
		}
		if len(stopList) > 0 {
			dst["stop"] = stopList
		}
	}
	if effort := responseEffort(src, model); effort != "" {
		dst["reasoning_effort"] = effort
	}

	tools := []any{}
	toolNames := map[string]bool{}
	for _, value := range loadedTools {
		tool := obj(value)
		if tool["allowed_callers"] != nil {
			return nil, false, errors.New("tool allowed_callers is not supported by the Chat Completions bridge")
		}
		mapped, err := chatFunctionTool(tool, model)
		if err != nil {
			return nil, false, err
		}
		name := text(obj(mapped["function"])["name"])
		toolNames[name] = true
		tools = append(tools, mapped)
	}
	for _, value := range inlineTools {
		name := text(obj(obj(value)["function"])["name"])
		if toolNames[name] {
			return nil, false, fmt.Errorf("duplicate tool name %q in tool_addition", name)
		}
		toolNames[name] = true
		tools = append(tools, value)
	}
	if len(tools) > 0 {
		dst["tools"] = tools
		if choice := obj(src["tool_choice"]); choice != nil {
			mapped, parallel, err := mapMessagesToolChoice(choice, false, func(name string) object {
				return object{"type": "function", "function": object{"name": name}}
			})
			if err != nil {
				return nil, false, err
			}
			dst["tool_choice"] = mapped
			if parallel != nil {
				dst["parallel_tool_calls"] = *parallel
			}
		}
	}

	if schema, ok := messagesJSONSchema(src); ok {
		dst["response_format"] = object{
			"type": "json_schema",
			"json_schema": object{
				"name":   "response",
				"schema": schema,
				"strict": true,
			},
		}
	}

	encoded, err := json.Marshal(dst)
	return encoded, stream, err
}

func convertChatToolAddition(block object, model provider.Model) (object, error) {
	definition, err := extractToolAddition(block, "Chat Completions bridge")
	if err != nil {
		return nil, err
	}
	return chatFunctionTool(definition, model)
}

func chatFunctionTool(tool object, model provider.Model) (object, error) {
	name, strict, err := validateMessagesFunctionTool(tool, model, "Chat Completions bridge")
	if err != nil {
		return nil, err
	}
	fn := object{
		"name":       name,
		"parameters": normalizeChatToolSchema(tool["input_schema"]),
	}
	if desc, ok := tool["description"]; ok && text(desc) != "" {
		fn["description"] = desc
	}
	if strict {
		fn["strict"] = true
	}
	return object{"type": "function", "function": fn}, nil
}

func chatContentPart(b object) (object, error) {
	switch text(b["type"]) {
	case "text":
		return object{"type": "text", "text": text(b["text"])}, nil
	case "image":
		u, err := imageSourceURL(b)
		if err != nil {
			return nil, err
		}
		return object{"type": "image_url", "image_url": object{"url": u}}, nil
	case "document":
		source := obj(b["source"])
		if text(source["type"]) == "text" {
			return object{"type": "text", "text": text(source["data"])}, nil
		}
		return nil, errors.New("PDF and binary documents are not supported by the Chat Completions bridge")
	}
	return nil, fmt.Errorf("Messages content block %q cannot be converted to Chat Completions", text(b["type"]))
}

func chatToolResultContent(block object) (any, error) {
	errorResult, _ := block["is_error"].(bool)
	if s, ok := block["content"].(string); ok {
		if errorResult {
			return "[Tool error]\n" + s, nil
		}
		return s, nil
	}
	var parts []object
	if errorResult {
		parts = append(parts, object{"type": "text", "text": "[Tool error]"})
	}
	for _, value := range array(block["content"]) {
		part, err := chatContentPart(obj(value))
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return "", nil
	}
	return chatTextOrParts(parts), nil
}

func chatFinishToStopReason(finishReason string, hasTools, hasRefusal bool) string {
	switch finishReason {
	case "length":
		return "max_tokens"
	case "content_filter":
		return "refusal"
	case "tool_calls":
		return "tool_use"
	}
	if hasTools {
		return "tool_use"
	}
	if hasRefusal {
		return "refusal"
	}
	return "end_turn"
}

func chatCompletionToMessage(completion object, model, upstreamModel string) (object, error) {
	msg, finishReason, upstreamModel, err := extractChatChoice(completion, model, upstreamModel)
	if err != nil {
		return nil, err
	}
	content := []any{}
	opaque := text(msg["reasoning_opaque"])
	rtext := text(msg["reasoning_text"])
	if opaque != "" || rtext != "" {
		content = append(content, object{
			"type":      "thinking",
			"thinking":  rtext,
			"signature": encodeChatReasoning(chatMessagesReasoningPrefix, upstreamModel, opaque, rtext),
		})
	}
	if s := text(msg["content"]); s != "" {
		content = append(content, object{"type": "text", "text": s})
	}
	hasRefusal := false
	if r := text(msg["refusal"]); r != "" {
		hasRefusal = true
		content = append(content, object{"type": "text", "text": r})
	}
	hasTools := false
	for _, v := range array(msg["tool_calls"]) {
		tc := obj(v)
		fn := obj(tc["function"])
		id, name := text(tc["id"]), text(fn["name"])
		if id == "" {
			id = "toolu_" + provider.RequestID()
		}
		if name == "" {
			if finishReason == "length" {
				continue
			}
			return nil, errors.New("Chat Completions tool call is missing its name")
		}
		rawArgs := text(fn["arguments"])
		if strings.TrimSpace(rawArgs) == "" {
			rawArgs = "{}"
		}
		input, err := decodeObject([]byte(rawArgs))
		if err != nil {
			if finishReason == "length" {
				continue
			}
			return nil, fmt.Errorf("Chat Completions returned invalid tool arguments: %w", err)
		}
		content = append(content, object{"type": "tool_use", "id": id, "name": name, "input": input})
		hasTools = true
	}
	id := text(completion["id"])
	if id == "" {
		id = "msg_" + provider.RequestID()
	}
	return object{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   chatFinishToStopReason(finishReason, hasTools, hasRefusal),
		"stop_sequence": nil,
		"usage":         chatToMessagesUsage(obj(completion["usage"])),
	}, nil
}

func writeChatMessagesResponse(w http.ResponseWriter, response *http.Response, model, upstreamModel string, stream bool) {
	writeChatBridgeResponse(w, response, stream, apiError,
		func() chatBridgeStream { return newChatMessagesStream(w, model, upstreamModel) },
		func(completion object, s bool) { writeChatMessageJSON(w, completion, model, upstreamModel, s) },
	)
}

func writeChatMessageJSON(w http.ResponseWriter, completion object, model, upstreamModel string, stream bool) {
	message, err := chatCompletionToMessage(completion, model, upstreamModel)
	if err != nil {
		apiError(w, 502, err.Error())
		return
	}
	if !stream {
		writeJSON(w, message)
		return
	}
	s := newChatMessagesStream(w, model, upstreamModel)
	if err := s.emitCompleteMessage(message); err != nil {
		s.fail(err)
	}
}

type chatToolAccum struct {
	index   int
	id      string
	name    string
	args    strings.Builder
	started bool
	block   *messageBlock
}

type chatAccumulator struct {
	chatStreamMeta
	content   strings.Builder
	refusal   strings.Builder
	toolCalls map[int]*chatToolAccum
}

func newChatAccumulator() *chatAccumulator {
	return &chatAccumulator{toolCalls: map[int]*chatToolAccum{}}
}

func (a *chatAccumulator) chunk(c object) error {
	delta, err := a.applyChunk(c)
	if err != nil || delta == nil {
		return err
	}
	if s := text(delta["content"]); s != "" {
		a.content.WriteString(s)
	}
	if s := text(delta["refusal"]); s != "" {
		a.refusal.WriteString(s)
	}
	for _, v := range array(delta["tool_calls"]) {
		tc := obj(v)
		idx := number(tc["index"])
		acc := a.toolCalls[idx]
		if acc == nil {
			acc = &chatToolAccum{index: idx}
			a.toolCalls[idx] = acc
		}
		applyChatToolDelta(tc, &acc.id, &acc.name, &acc.args, false)
	}
	return nil
}

func (a *chatAccumulator) completion() object {
	msg := object{"role": "assistant"}
	if a.content.Len() > 0 {
		msg["content"] = a.content.String()
	} else {
		msg["content"] = nil
	}
	if a.refusal.Len() > 0 {
		msg["refusal"] = a.refusal.String()
	}
	if a.reasoningText.Len() > 0 {
		msg["reasoning_text"] = a.reasoningText.String()
	}
	if a.reasoningOpaque != "" {
		msg["reasoning_opaque"] = a.reasoningOpaque
	}
	if keys := orderedInts(a.toolCalls); len(keys) > 0 {
		list := make([]any, 0, len(keys))
		for _, k := range keys {
			tc := a.toolCalls[k]
			list = append(list, object{
				"id":   tc.id,
				"type": "function",
				"function": object{
					"name":      tc.name,
					"arguments": tc.args.String(),
				},
			})
		}
		msg["tool_calls"] = list
	}
	out := object{
		"id":      a.id,
		"choices": []any{object{"index": 0, "message": msg, "finish_reason": a.finishReason}},
	}
	if a.usage != nil {
		out["usage"] = a.usage
	}
	return out
}

type chatMessagesStream struct {
	chatStreamMeta
	w                 http.ResponseWriter
	model             string
	upstreamModel     string
	started, finished bool
	blocks            []*messageBlock
	active            *messageBlock
	thinkingBlock     *messageBlock
	textBlock         *messageBlock
	tools             map[int]*chatToolAccum
	hasRefusal        bool
	signatureEmitted  bool
}

func newChatMessagesStream(w http.ResponseWriter, model, upstreamModel string) *chatMessagesStream {
	if upstreamModel == "" {
		upstreamModel = model
	}
	return &chatMessagesStream{w: w, model: model, upstreamModel: upstreamModel, tools: map[int]*chatToolAccum{}}
}

func (s *chatMessagesStream) send(kind string, value object) error {
	return writeSSEEvent(s.w, kind, value)
}

func (s *chatMessagesStream) ensureStarted() error {
	if s.started {
		return nil
	}
	s.started = true
	return s.send("message_start", anthropicMessageStart(s.id, s.model, nil))
}

func (s *chatMessagesStream) closeActive() error {
	if s.active == nil || s.active.stopped {
		return nil
	}
	if s.active == s.thinkingBlock && !s.signatureEmitted && (s.reasoningOpaque != "" || s.reasoningText.Len() > 0) {
		sig := encodeChatReasoning(chatMessagesReasoningPrefix, s.upstreamModel, s.reasoningOpaque, s.reasoningText.String())
		if err := s.send("content_block_delta", anthropicSignatureDelta(s.active.index, sig)); err != nil {
			return err
		}
		if s.reasoningOpaque != "" {
			s.signatureEmitted = true
		}
	}
	s.active.stopped = true
	err := s.send("content_block_stop", object{"index": s.active.index})
	s.active = nil
	return err
}

func (s *chatMessagesStream) openBlock(kind string, initial object) (*messageBlock, error) {
	if err := s.ensureStarted(); err != nil {
		return nil, err
	}
	if err := s.closeActive(); err != nil {
		return nil, err
	}
	b := &messageBlock{index: len(s.blocks), kind: kind}
	s.blocks = append(s.blocks, b)
	s.active = b
	return b, s.send("content_block_start", object{"index": b.index, "content_block": initial})
}

func (s *chatMessagesStream) delta(b *messageBlock, value string) error {
	if value == "" {
		return nil
	}
	b.value.WriteString(value)
	return s.send("content_block_delta", object{"index": b.index, "delta": anthropicBlockDelta(b.kind, value)})
}

func (s *chatMessagesStream) openToolBlock(initial object) (*messageBlock, error) {
	if err := s.ensureStarted(); err != nil {
		return nil, err
	}
	if s.active != nil && s.active.kind != "tool_use" {
		if err := s.closeActive(); err != nil {
			return nil, err
		}
	}
	b := &messageBlock{index: len(s.blocks), kind: "tool_use"}
	s.blocks = append(s.blocks, b)
	return b, s.send("content_block_start", object{"index": b.index, "content_block": initial})
}

func (s *chatMessagesStream) closeBlock(b *messageBlock) error {
	if b == nil || b.stopped {
		return nil
	}
	b.stopped = true
	if s.active == b {
		s.active = nil
	}
	return s.send("content_block_stop", object{"index": b.index})
}

func (s *chatMessagesStream) appendText(value string) error {
	if s.textBlock == nil || s.textBlock.stopped {
		b, err := s.openBlock("text", object{"type": "text", "text": ""})
		if err != nil {
			return err
		}
		s.textBlock = b
	}
	return s.delta(s.textBlock, value)
}

func (s *chatMessagesStream) chunk(c object) error {
	delta, err := s.applyChunk(c)
	if err != nil || delta == nil {
		return err
	}
	if rtext := text(delta["reasoning_text"]); rtext != "" {
		if s.thinkingBlock == nil || s.thinkingBlock.stopped {
			b, err := s.openBlock("thinking", object{"type": "thinking", "thinking": ""})
			if err != nil {
				return err
			}
			s.thinkingBlock = b
		}
		if err := s.delta(s.thinkingBlock, rtext); err != nil {
			return err
		}
	}
	if content := text(delta["content"]); content != "" {
		if err := s.appendText(content); err != nil {
			return err
		}
	}
	if refusal := text(delta["refusal"]); refusal != "" {
		s.hasRefusal = true
		if err := s.appendText(refusal); err != nil {
			return err
		}
	}
	for _, v := range array(delta["tool_calls"]) {
		tc := obj(v)
		idx := number(tc["index"])
		acc := s.tools[idx]
		if acc == nil {
			acc = &chatToolAccum{index: idx}
			s.tools[idx] = acc
		}
		newArgs := applyChatToolDelta(tc, &acc.id, &acc.name, &acc.args, acc.started)
		if !acc.started && acc.name != "" && acc.args.Len() > 0 {
			if acc.id == "" {
				acc.id = "toolu_" + provider.RequestID()
			}
			b, err := s.openToolBlock(object{"type": "tool_use", "id": acc.id, "name": acc.name, "input": object{}})
			if err != nil {
				return err
			}
			acc.started, acc.block = true, b
			if err := s.delta(b, acc.args.String()); err != nil {
				return err
			}
		} else if acc.started && acc.block != nil && !acc.block.stopped && newArgs != "" {
			if err := s.delta(acc.block, newArgs); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *chatMessagesStream) finish() error {
	if err := s.ensureStarted(); err != nil {
		return err
	}
	if err := s.closeActive(); err != nil {
		return err
	}
	hasTools := false
	for _, k := range orderedInts(s.tools) {
		acc := s.tools[k]
		if acc.name == "" {
			continue
		}
		hasTools = true
		if !acc.started {
			if acc.id == "" {
				acc.id = "toolu_" + provider.RequestID()
			}
			b, err := s.openToolBlock(object{"type": "tool_use", "id": acc.id, "name": acc.name, "input": object{}})
			if err != nil {
				return err
			}
			acc.started, acc.block = true, b
		}
		full := acc.args.String()
		if strings.TrimSpace(full) == "" {
			full = "{}"
		}
		if !acc.block.stopped {
			if current := acc.block.value.String(); strings.HasPrefix(full, current) && len(full) > len(current) {
				if err := s.delta(acc.block, full[len(current):]); err != nil {
					return err
				}
			}
			if err := s.closeBlock(acc.block); err != nil {
				return err
			}
		}
	}
	for _, b := range s.blocks {
		if err := s.closeBlock(b); err != nil {
			return err
		}
	}
	if s.reasoningOpaque != "" && !s.signatureEmitted {
		b, err := s.openBlock("thinking", object{"type": "thinking", "thinking": ""})
		if err != nil {
			return err
		}
		sig := encodeChatReasoning(chatMessagesReasoningPrefix, s.upstreamModel, s.reasoningOpaque, s.reasoningText.String())
		if err := s.send("content_block_delta", anthropicSignatureDelta(b.index, sig)); err != nil {
			return err
		}
		s.signatureEmitted = true
		if err := s.closeActive(); err != nil {
			return err
		}
	}
	if err := s.send("message_delta", anthropicMessageDelta(chatFinishToStopReason(s.finishReason, hasTools, s.hasRefusal), chatToMessagesUsage(s.usage))); err != nil {
		return err
	}
	s.finished = true
	return s.send("message_stop", object{})
}

func (s *chatMessagesStream) emitCompleteMessage(message object) error {
	s.id = text(message["id"])
	if err := s.ensureStarted(); err != nil {
		return err
	}
	for _, v := range array(message["content"]) {
		block := obj(v)
		kind := text(block["type"])
		var initial object
		var body string
		switch kind {
		case "thinking":
			initial, body = object{"type": "thinking", "thinking": ""}, text(block["thinking"])
		case "text":
			initial, body = object{"type": "text", "text": ""}, text(block["text"])
		case "tool_use":
			initial = object{"type": "tool_use", "id": block["id"], "name": block["name"], "input": object{}}
			encoded, _ := json.Marshal(block["input"])
			body = string(encoded)
		default:
			continue
		}
		b, err := s.openBlock(kind, initial)
		if err != nil {
			return err
		}
		if err := s.delta(b, body); err != nil {
			return err
		}
		if kind == "thinking" {
			if sig := text(block["signature"]); sig != "" {
				if err := s.send("content_block_delta", anthropicSignatureDelta(b.index, sig)); err != nil {
					return err
				}
				s.signatureEmitted = true
			}
		}
		if err := s.closeActive(); err != nil {
			return err
		}
	}
	if err := s.send("message_delta", anthropicMessageDelta(message["stop_reason"], message["usage"])); err != nil {
		return err
	}
	s.finished = true
	return s.send("message_stop", object{})
}

func (s *chatMessagesStream) fail(err error) {
	if !s.started {
		apiError(s.w, 502, err.Error())
		return
	}
	_ = s.send("error", object{"error": object{"type": "api_error", "message": err.Error()}})
}
