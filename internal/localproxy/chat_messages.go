package localproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/fondoger/copilotchat/internal/provider"
)

func messagesToChatRequest(body []byte, model provider.Model) ([]byte, bool, error) {
	src, err := decodeObject(body)
	if err != nil {
		return nil, false, err
	}
	stream, _ := src["stream"].(bool)
	if len(array(src["messages"])) == 0 {
		return nil, false, errors.New("messages must be a non-empty array")
	}
	if err := validateMessagesBridgeFeatures(src); err != nil {
		return nil, false, err
	}
	cache, err := newBridgeCache(src, true)
	if err != nil {
		return nil, false, err
	}
	if err := cache.validateMessages(src, false); err != nil {
		return nil, false, err
	}
	// Implicit prefix caching on Chat Completions benefits from stable wire
	// shapes. Strip moving Anthropic cache_control markers after validation.
	removeMessagesCacheMarkers(src)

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
		message := obj(value)
		role := text(message["role"])
		switch role {
		case "user", "assistant", "system", "developer":
		default:
			return nil, false, fmt.Errorf("messages[%d].role %q is unsupported; expected user, assistant, system or developer", index, role)
		}
		content := message["content"]
		if s, ok := content.(string); ok {
			content = []any{object{"type": "text", "text": s}}
		}
		blocks := array(content)
		if blocks == nil {
			return nil, false, errors.New("message content must be text or an array")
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
			asst := object{"role": "assistant"}
			if len(texts) > 0 {
				asst["content"] = strings.Join(texts, "\n\n")
			} else if len(toolCalls) > 0 {
				asst["content"] = nil
			} else {
				asst["content"] = ""
			}
			if len(toolCalls) > 0 {
				asst["tool_calls"] = toolCalls
			}
			if reasoningOpaque != "" {
				asst["reasoning_opaque"] = reasoningOpaque
			}
			if reasoningText != "" {
				asst["reasoning_text"] = reasoningText
			}
			messages = append(messages, asst)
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
	if !model.Reasoning && len(model.ThinkingEfforts) == 0 {
		for _, k := range []string{"temperature", "top_p"} {
			if v, ok := src[k]; ok {
				dst[k] = v
			}
		}
	}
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
	}
	if choice := obj(src["tool_choice"]); choice != nil {
		if len(tools) > 0 {
			switch text(choice["type"]) {
			case "auto", "none":
				dst["tool_choice"] = choice["type"]
			case "any":
				dst["tool_choice"] = "required"
			case "tool":
				name := text(choice["name"])
				if name == "" {
					return nil, false, errors.New("tool_choice tool requires a name")
				}
				dst["tool_choice"] = object{"type": "function", "function": object{"name": name}}
			default:
				return nil, false, errors.New("unsupported tool_choice")
			}
			if disabled, ok := choice["disable_parallel_tool_use"].(bool); ok {
				dst["parallel_tool_calls"] = !disabled
			}
		}
	}

	format := obj(obj(src["output_config"])["format"])
	if format == nil {
		format = obj(src["output_format"])
	}
	if text(format["type"]) == "json_schema" {
		dst["response_format"] = object{
			"type": "json_schema",
			"json_schema": object{
				"name":   "response",
				"schema": format["schema"],
				"strict": true,
			},
		}
	}

	encoded, err := json.Marshal(dst)
	return encoded, stream, err
}

func convertChatToolAddition(block object, model provider.Model) (object, error) {
	wrapper := obj(block["tool"])
	definition := obj(wrapper["definition"])
	if wrapper["type"] != "tool_definition" || definition == nil {
		return nil, errors.New("tool_addition requires a tool_definition")
	}
	if v, exists := definition["defer_loading"]; exists && v != false {
		return nil, errors.New("tool_addition requires an immediately available tool")
	}
	if definition["allowed_callers"] != nil {
		return nil, errors.New("tool allowed_callers is not supported by the Chat Completions bridge")
	}
	return chatFunctionTool(definition, model)
}

func chatFunctionTool(tool object, model provider.Model) (object, error) {
	if kind := text(tool["type"]); kind != "" && kind != "custom" {
		return nil, fmt.Errorf("server tool %q is not supported by the Chat Completions bridge; use client-side tools", kind)
	}
	name := text(tool["name"])
	if name == "" {
		return nil, errors.New("tool name is required")
	}
	strict := false
	if value, exists := tool["strict"]; exists {
		var ok bool
		strict, ok = value.(bool)
		if !ok {
			return nil, errors.New("tool strict must be a boolean")
		}
	}
	if strict && !model.StructuredOutputs {
		return nil, errors.New("model does not advertise strict tool schemas")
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
		source := obj(b["source"])
		u := text(source["url"])
		if text(source["type"]) == "base64" {
			u = "data:" + text(source["media_type"]) + ";base64," + text(source["data"])
		}
		if u == "" {
			return nil, errors.New("image needs a URL or base64 source")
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
	if err := chatStreamError(completion); err != nil {
		return nil, err
	}
	choices := array(completion["choices"])
	if len(choices) == 0 {
		return nil, errors.New("Chat Completions reply has no choices")
	}
	choice := obj(choices[0])
	msg := obj(choice["message"])
	if msg == nil {
		return nil, errors.New("Chat Completions choice has no message")
	}
	if upstreamModel == "" {
		upstreamModel = model
	}
	finishReason := text(choice["finish_reason"])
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
	w.Header().Set("Cache-Control", "no-store")
	if response.StatusCode >= 400 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, MaxBody))
		parsed, _ := decodeObject(data)
		message := text(obj(parsed["error"])["message"])
		if message == "" {
			message = fmt.Sprintf("Upstream Chat Completions request failed (%d)", response.StatusCode)
		}
		apiError(w, response.StatusCode, message)
		return
	}
	if strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		if stream {
			s := newChatMessagesStream(w, model, upstreamModel)
			done, err := readChatEvents(response.Body, s.chunk)
			if err != nil {
				s.fail(err)
				return
			}
			if !s.seenChunk || (!done && s.finishReason == "") {
				s.fail(errors.New("Chat Completions stream ended unexpectedly"))
				return
			}
			if err := s.finish(); err != nil {
				s.fail(err)
			}
			return
		}
		// Upstream streamed even though client requested JSON: assemble complete reply.
		acc := newChatAccumulator()
		done, err := readChatEvents(response.Body, acc.chunk)
		if err != nil {
			apiError(w, 502, err.Error())
			return
		}
		if !acc.seenChunk || (!done && acc.finishReason == "") {
			apiError(w, 502, "Chat Completions stream ended unexpectedly")
			return
		}
		writeChatMessageJSON(w, acc.completion(), model, upstreamModel, false)
		return
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxBody+1))
	if err != nil || len(data) > MaxBody {
		apiError(w, 502, "Could not read Chat Completions reply")
		return
	}
	parsed, err := decodeObject(data)
	if err != nil {
		apiError(w, 502, "Provider returned invalid Chat Completions JSON")
		return
	}
	writeChatMessageJSON(w, parsed, model, upstreamModel, stream)
}

func writeChatMessageJSON(w http.ResponseWriter, completion object, model, upstreamModel string, stream bool) {
	message, err := chatCompletionToMessage(completion, model, upstreamModel)
	if err != nil {
		apiError(w, 502, err.Error())
		return
	}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(message)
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
	id              string
	seenChunk       bool
	finishReason    string
	content         strings.Builder
	refusal         strings.Builder
	reasoningText   strings.Builder
	reasoningOpaque string
	toolCalls       map[int]*chatToolAccum
	usage           object
}

func newChatAccumulator() *chatAccumulator {
	return &chatAccumulator{toolCalls: map[int]*chatToolAccum{}}
}

func (a *chatAccumulator) chunk(c object) error {
	if err := chatStreamError(c); err != nil {
		return err
	}
	a.seenChunk = true
	if id := text(c["id"]); id != "" && a.id == "" {
		a.id = id
	}
	if u := obj(c["usage"]); len(u) > 0 {
		a.usage = u
	}
	choices := array(c["choices"])
	if len(choices) == 0 {
		return nil
	}
	choice := obj(choices[0])
	if fr := text(choice["finish_reason"]); fr != "" {
		a.finishReason = fr
	}
	delta := obj(choice["delta"])
	if delta == nil {
		return nil
	}
	if s := text(delta["content"]); s != "" {
		a.content.WriteString(s)
	}
	if s := text(delta["refusal"]); s != "" {
		a.refusal.WriteString(s)
	}
	if s := text(delta["reasoning_text"]); s != "" {
		a.reasoningText.WriteString(s)
	}
	if s := text(delta["reasoning_opaque"]); s != "" {
		a.reasoningOpaque = s
	}
	for _, v := range array(delta["tool_calls"]) {
		tc := obj(v)
		idx := number(tc["index"])
		acc := a.toolCalls[idx]
		if acc == nil {
			acc = &chatToolAccum{index: idx}
			a.toolCalls[idx] = acc
		}
		if id := text(tc["id"]); id != "" {
			acc.id = id
		}
		if fn := obj(tc["function"]); fn != nil {
			if name := text(fn["name"]); name != "" {
				acc.name += name
			}
			if args := text(fn["arguments"]); args != "" {
				acc.args.WriteString(args)
			}
		}
	}
	return nil
}

func (a *chatAccumulator) orderedTools() []*chatToolAccum {
	keys := make([]int, 0, len(a.toolCalls))
	for k := range a.toolCalls {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]*chatToolAccum, 0, len(keys))
	for _, k := range keys {
		out = append(out, a.toolCalls[k])
	}
	return out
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
	ordered := a.orderedTools()
	if len(ordered) > 0 {
		list := make([]any, 0, len(ordered))
		for _, tc := range ordered {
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
	w                 http.ResponseWriter
	model             string
	upstreamModel     string
	id                string
	seenChunk         bool
	started, finished bool
	blocks            []*messageBlock
	active            *messageBlock
	thinkingBlock     *messageBlock
	textBlock         *messageBlock
	tools             map[int]*chatToolAccum
	finishReason      string
	hasRefusal        bool
	usage             object
	reasoningText     strings.Builder
	reasoningOpaque   string
	signatureEmitted  bool
}

func newChatMessagesStream(w http.ResponseWriter, model, upstreamModel string) *chatMessagesStream {
	if upstreamModel == "" {
		upstreamModel = model
	}
	return &chatMessagesStream{w: w, model: model, upstreamModel: upstreamModel, tools: map[int]*chatToolAccum{}}
}

func (s *chatMessagesStream) send(kind string, value object) error {
	s.w.Header().Set("Content-Type", "text/event-stream")
	value["type"] = kind
	data, _ := json.Marshal(value)
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", kind, data); err != nil {
		return err
	}
	return http.NewResponseController(s.w).Flush()
}

func (s *chatMessagesStream) ensureStarted() error {
	if s.started {
		return nil
	}
	s.started = true
	id := s.id
	if id == "" {
		id = "msg_" + provider.RequestID()
	}
	return s.send("message_start", object{
		"message": object{
			"id":            id,
			"type":          "message",
			"role":          "assistant",
			"model":         s.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage":         object{"input_tokens": 0, "output_tokens": 0, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0},
		},
	})
}

func (s *chatMessagesStream) closeActive() error {
	if s.active == nil || s.active.stopped {
		return nil
	}
	// If closing the thinking block and we already received reasoning_opaque,
	// attach the signature right before closing it.
	if s.active == s.thinkingBlock && !s.signatureEmitted && (s.reasoningOpaque != "" || s.reasoningText.Len() > 0) {
		sig := encodeChatReasoning(chatMessagesReasoningPrefix, s.upstreamModel, s.reasoningOpaque, s.reasoningText.String())
		if err := s.send("content_block_delta", object{
			"index": s.active.index,
			"delta": object{"type": "signature_delta", "signature": sig},
		}); err != nil {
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
	field, kind := "text", "text_delta"
	if b.kind == "thinking" {
		field, kind = "thinking", "thinking_delta"
	} else if b.kind == "tool_use" {
		field, kind = "partial_json", "input_json_delta"
	}
	return s.send("content_block_delta", object{"index": b.index, "delta": object{"type": kind, field: value}})
}

func (s *chatMessagesStream) openToolBlock(initial object) (*messageBlock, error) {
	if err := s.ensureStarted(); err != nil {
		return nil, err
	}
	// Close any non-tool block (thinking/text), but keep sibling tool_use blocks
	// open so interleaved parallel tool_call deltas can stream by index.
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

func (s *chatMessagesStream) chunk(c object) error {
	if err := chatStreamError(c); err != nil {
		return err
	}
	s.seenChunk = true
	if id := text(c["id"]); id != "" && s.id == "" {
		s.id = id
	}
	if u := obj(c["usage"]); len(u) > 0 {
		s.usage = u
	}
	choices := array(c["choices"])
	if len(choices) == 0 {
		return nil
	}
	choice := obj(choices[0])
	if fr := text(choice["finish_reason"]); fr != "" {
		s.finishReason = fr
	}
	delta := obj(choice["delta"])
	if delta == nil {
		return nil
	}
	if opaque := text(delta["reasoning_opaque"]); opaque != "" {
		s.reasoningOpaque = opaque
	}
	if rtext := text(delta["reasoning_text"]); rtext != "" {
		s.reasoningText.WriteString(rtext)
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
		if s.textBlock == nil || s.textBlock.stopped {
			b, err := s.openBlock("text", object{"type": "text", "text": ""})
			if err != nil {
				return err
			}
			s.textBlock = b
		}
		if err := s.delta(s.textBlock, content); err != nil {
			return err
		}
	}
	if refusal := text(delta["refusal"]); refusal != "" {
		s.hasRefusal = true
		if s.textBlock == nil || s.textBlock.stopped {
			b, err := s.openBlock("text", object{"type": "text", "text": ""})
			if err != nil {
				return err
			}
			s.textBlock = b
		}
		if err := s.delta(s.textBlock, refusal); err != nil {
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
		// Keep tool identity stable once published to the client.
		if !acc.started {
			if id := text(tc["id"]); id != "" {
				acc.id = id
			}
		}
		var newArgs string
		if fn := obj(tc["function"]); fn != nil {
			if !acc.started {
				if name := text(fn["name"]); name != "" {
					acc.name += name
				}
			}
			if args := text(fn["arguments"]); args != "" {
				acc.args.WriteString(args)
				newArgs = args
			}
		}
		// Wait until arguments begin (or finish) before announcing a tool_use
		// block so split name/id preamble chunks complete before publication.
		if !acc.started && acc.name != "" && acc.args.Len() > 0 {
			if acc.id == "" {
				acc.id = "toolu_" + provider.RequestID()
			}
			b, err := s.openToolBlock(object{"type": "tool_use", "id": acc.id, "name": acc.name, "input": object{}})
			if err != nil {
				return err
			}
			acc.started = true
			acc.block = b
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
	// Close any non-tool active block before finalizing tool blocks.
	if err := s.closeActive(); err != nil {
		return err
	}
	// Emit any buffered tool calls and close open tool blocks in index order.
	keys := make([]int, 0, len(s.tools))
	for k := range s.tools {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	hasTools := false
	for _, k := range keys {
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
	// Gemini frequently emits reasoning_opaque without reasoning_text, or only
	// on the final chunk after text/tool deltas. Emit a signed thinking block so
	// Claude Code preserves and replays reasoning_opaque on the next turn.
	if s.reasoningOpaque != "" && !s.signatureEmitted {
		b, err := s.openBlock("thinking", object{"type": "thinking", "thinking": ""})
		if err != nil {
			return err
		}
		sig := encodeChatReasoning(chatMessagesReasoningPrefix, s.upstreamModel, s.reasoningOpaque, s.reasoningText.String())
		if err := s.send("content_block_delta", object{
			"index": b.index,
			"delta": object{"type": "signature_delta", "signature": sig},
		}); err != nil {
			return err
		}
		s.signatureEmitted = true
		if err := s.closeActive(); err != nil {
			return err
		}
	}
	if err := s.send("message_delta", object{
		"delta": object{"stop_reason": chatFinishToStopReason(s.finishReason, hasTools, s.hasRefusal), "stop_sequence": nil},
		"usage": chatToMessagesUsage(s.usage),
	}); err != nil {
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
		switch text(block["type"]) {
		case "thinking":
			b, err := s.openBlock("thinking", object{"type": "thinking", "thinking": ""})
			if err != nil {
				return err
			}
			if t := text(block["thinking"]); t != "" {
				if err := s.delta(b, t); err != nil {
					return err
				}
			}
			if sig := text(block["signature"]); sig != "" {
				if err := s.send("content_block_delta", object{
					"index": b.index,
					"delta": object{"type": "signature_delta", "signature": sig},
				}); err != nil {
					return err
				}
				s.signatureEmitted = true
			}
			if err := s.closeActive(); err != nil {
				return err
			}
		case "text":
			b, err := s.openBlock("text", object{"type": "text", "text": ""})
			if err != nil {
				return err
			}
			if err := s.delta(b, text(block["text"])); err != nil {
				return err
			}
			if err := s.closeActive(); err != nil {
				return err
			}
		case "tool_use":
			b, err := s.openBlock("tool_use", object{"type": "tool_use", "id": block["id"], "name": block["name"], "input": object{}})
			if err != nil {
				return err
			}
			encoded, _ := json.Marshal(block["input"])
			if err := s.delta(b, string(encoded)); err != nil {
				return err
			}
			if err := s.closeActive(); err != nil {
				return err
			}
		}
	}
	if err := s.send("message_delta", object{
		"delta": object{"stop_reason": message["stop_reason"], "stop_sequence": nil},
		"usage": message["usage"],
	}); err != nil {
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
