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

func responsesToChatRequest(body []byte, model provider.Model) ([]byte, bool, *responsesBridge, error) {
	src, err := decodeObject(body)
	if err != nil {
		return nil, false, nil, err
	}
	stream, _ := src["stream"].(bool)
	bridge := &responsesBridge{custom: map[string]bool{}}
	fail := func(err error) ([]byte, bool, *responsesBridge, error) { return nil, false, nil, err }

	for _, key := range []string{"previous_response_id", "conversation", "context_management", "max_tool_calls"} {
		if src[key] != nil {
			return fail(fmt.Errorf("Responses %s is not supported by the Chat Completions bridge", key))
		}
	}
	if src["background"] == true || text(src["truncation"]) == "auto" {
		return fail(errors.New("background execution and automatic truncation are not supported by the Chat Completions bridge"))
	}
	cache, err := newBridgeCache(src, false)
	if err != nil {
		return fail(err)
	}
	if err := cache.validateResponses(src); err != nil {
		return fail(err)
	}
	// Lower Codex client tool_search, namespaces, and defer_loading into plain
	// function tools and standard call/output items.
	bridge.tools, err = normalizeResponsesTools(src, toolSearchOptions{})
	if err != nil {
		return fail(err)
	}

	dst := object{"model": model.ID, "stream": stream}
	if stream {
		dst["stream_options"] = object{"include_usage": true}
	}
	if src["max_output_tokens"] != nil {
		budget := number(src["max_output_tokens"])
		if budget <= 0 {
			return fail(errors.New("max_output_tokens must be a positive integer"))
		}
		if model.MaxOutputTokens > 0 {
			budget = min(budget, model.MaxOutputTokens)
		}
		dst["max_tokens"] = budget
	}
	if !model.Reasoning && len(model.ThinkingEfforts) == 0 {
		for _, key := range []string{"temperature", "top_p"} {
			if src[key] != nil {
				dst[key] = src[key]
			}
		}
	}
	if format := obj(obj(src["text"])["format"]); format != nil && text(format["type"]) != "text" {
		if text(format["type"]) != "json_schema" {
			return fail(errors.New("model does not support this structured output format"))
		}
		name := text(format["name"])
		if name == "" {
			name = "response"
		}
		js := object{"name": name, "schema": format["schema"]}
		if strict, ok := format["strict"].(bool); ok {
			js["strict"] = strict
		}
		dst["response_format"] = object{"type": "json_schema", "json_schema": js}
	}
	if effort := text(obj(src["reasoning"])["effort"]); effort != "" {
		if effort == "none" {
			if slices.Contains(model.ThinkingEfforts, "none") {
				dst["reasoning_effort"] = "none"
			}
		} else if clamped := supportedEffort(effort, model.ThinkingEfforts); clamped != "" {
			dst["reasoning_effort"] = clamped
		}
	}

	tools := []any{}
	if src["tools"] != nil && array(src["tools"]) == nil {
		return fail(errors.New("tools must be an array"))
	}
	names := map[string]bool{}
	for _, v := range array(src["tools"]) {
		tool := obj(v)
		kind, name := text(tool["type"]), text(tool["name"])
		switch kind {
		case "function", "custom":
			if name == "" {
				return fail(errors.New("tool needs a name"))
			}
			fn := object{"name": name}
			if desc := text(tool["description"]); desc != "" {
				fn["description"] = desc
			}
			if tool["strict"] == true {
				if !model.StructuredOutputs {
					return fail(errors.New("model does not advertise strict tool schemas"))
				}
				fn["strict"] = true
			}
			if kind == "function" {
				if obj(tool["parameters"]) == nil {
					return fail(errors.New("function parameters must be a JSON schema object"))
				}
				fn["parameters"] = normalizeChatToolSchema(tool["parameters"])
			} else {
				bridge.custom[name] = true
				fn["parameters"] = object{
					"type":                 "object",
					"properties":           object{"input": object{"type": "string"}},
					"required":             []string{"input"},
					"additionalProperties": false,
				}
				if format := obj(tool["format"]); format != nil && text(format["type"]) != "text" {
					if text(format["type"]) != "grammar" || !slices.Contains([]string{"lark", "regex"}, text(format["syntax"])) {
						return fail(errors.New("unsupported custom tool format"))
					}
					fn["description"] = text(tool["description"]) + "\nReturn the raw tool input in the input string. Input format (" + text(format["syntax"]) + "):\n" + text(format["definition"])
				}
			}
			if names[name] {
				return fail(fmt.Errorf("duplicate or conflicting tool name %q", name))
			}
			names[name] = true
			tools = append(tools, object{"type": "function", "function": fn})
		default:
			return fail(fmt.Errorf("Responses tool %q is not supported by the Chat Completions bridge", kind))
		}
	}
	if len(tools) > 0 {
		dst["tools"] = tools
		if choice := src["tool_choice"]; choice != nil {
			if s, ok := choice.(string); ok {
				switch s {
				case "auto", "none", "required":
					dst["tool_choice"] = s
				default:
					return fail(errors.New("unsupported tool_choice"))
				}
			} else {
				c := obj(choice)
				kind, name := text(c["type"]), text(c["name"])
				if kind != "function" && kind != "custom" {
					return fail(errors.New("unsupported tool_choice"))
				}
				if !names[name] {
					return fail(errors.New("tool_choice names an undeclared tool"))
				}
				dst["tool_choice"] = object{"type": "function", "function": object{"name": name}}
			}
		}
		if parallel, ok := src["parallel_tool_calls"].(bool); ok {
			dst["parallel_tool_calls"] = parallel
		}
	}

	messages := []any{}
	if instructions := src["instructions"]; instructions != nil {
		s, ok := instructions.(string)
		if !ok {
			return fail(errors.New("instructions must be text"))
		}
		if s != "" {
			messages = append(messages, object{"role": "system", "content": s})
		}
	}

	input := array(src["input"])
	if s, ok := src["input"].(string); ok {
		input = []any{object{"role": "user", "content": s}}
	}
	if input == nil {
		return fail(errors.New("input must be text or an array"))
	}

	// Consecutive Responses assistant items (reasoning, message, function_call,
	// custom_tool_call) belong to a single Chat Completions assistant turn.
	var asstTexts []string
	var asstTools []any
	var asstOpaque, asstRText string
	pending := map[string]bool{}
	currentTurnCalls := map[string]bool{}
	seenCalls := map[string]bool{}

	flushAssistant := func() {
		if len(asstTexts) == 0 && len(asstTools) == 0 && asstOpaque == "" && asstRText == "" {
			return
		}
		msg := object{"role": "assistant"}
		if len(asstTexts) > 0 {
			msg["content"] = strings.Join(asstTexts, "\n\n")
		} else if len(asstTools) > 0 {
			msg["content"] = nil
		} else {
			msg["content"] = ""
		}
		if len(asstTools) > 0 {
			msg["tool_calls"] = asstTools
		}
		if asstOpaque != "" {
			msg["reasoning_opaque"] = asstOpaque
		}
		if asstRText != "" {
			msg["reasoning_text"] = asstRText
		}
		messages = append(messages, msg)
		for id := range currentTurnCalls {
			pending[id] = true
			delete(currentTurnCalls, id)
		}
		asstTexts, asstTools, asstOpaque, asstRText = nil, nil, "", ""
	}

	registerCall := func(id string) error {
		if id == "" || seenCalls[id] {
			return errors.New("tool call has an empty or duplicate call ID")
		}
		seenCalls[id] = true
		currentTurnCalls[id] = true
		return nil
	}

	for _, v := range input {
		item := obj(v)
		kind := text(item["type"])
		switch kind {
		case "", "message":
			role := text(item["role"])
			switch role {
			case "assistant":
				if len(pending) > 0 {
					return fail(errors.New("assistant turn precedes pending tool results"))
				}
				txt, err := responsesAssistantText(item["content"])
				if err != nil {
					return fail(err)
				}
				if txt != "" {
					asstTexts = append(asstTexts, txt)
				}
			case "system", "developer":
				flushAssistant()
				txt, err := responsesAssistantText(item["content"])
				if err != nil {
					return fail(err)
				}
				// Keep mid-conversation system/developer items in place to
				// preserve prefix caching.
				if txt != "" {
					messages = append(messages, object{"role": role, "content": txt})
				}
			case "user":
				flushAssistant()
				if len(pending) > 0 {
					return fail(errors.New("user message precedes pending tool results"))
				}
				content, err := responsesToChatContent(item["content"])
				if err != nil {
					return fail(err)
				}
				messages = append(messages, object{"role": "user", "content": content})
			default:
				return fail(errors.New("message role must be user, assistant, system, or developer"))
			}

		case "reasoning":
			if len(pending) > 0 {
				return fail(errors.New("assistant reasoning precedes pending tool results"))
			}
			opaque, rtext, matched, err := decodeChatReasoning(chatResponsesReasoningPrefix, model.ID, text(item["encrypted_content"]))
			if err != nil {
				return fail(err)
			}
			if matched {
				if opaque != "" {
					asstOpaque = opaque
				}
				if rtext != "" {
					asstRText = rtext
				}
			}

		case "function_call":
			if len(pending) > 0 {
				return fail(errors.New("tool call precedes pending tool results"))
			}
			id, name := text(item["call_id"]), text(item["name"])
			if id == "" || name == "" {
				return fail(errors.New("function_call needs call_id and name"))
			}
			if err := registerCall(id); err != nil {
				return fail(err)
			}
			args := text(item["arguments"])
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			if _, err := decodeObject([]byte(args)); err != nil {
				return fail(fmt.Errorf("function_call has invalid arguments JSON: %w", err))
			}
			asstTools = append(asstTools, object{
				"id":   id,
				"type": "function",
				"function": object{
					"name":      name,
					"arguments": args,
				},
			})

		case "custom_tool_call":
			if len(pending) > 0 {
				return fail(errors.New("custom tool call precedes pending tool results"))
			}
			id, name := text(item["call_id"]), text(item["name"])
			if id == "" || name == "" {
				return fail(errors.New("custom tool call needs call_id and name"))
			}
			rawInput, ok := item["input"].(string)
			if !ok {
				return fail(errors.New("custom tool input must be text"))
			}
			if err := registerCall(id); err != nil {
				return fail(err)
			}
			encoded, _ := json.Marshal(object{"input": rawInput})
			asstTools = append(asstTools, object{
				"id":   id,
				"type": "function",
				"function": object{
					"name":      name,
					"arguments": string(encoded),
				},
			})

		case "function_call_output", "custom_tool_call_output":
			flushAssistant()
			id := text(item["call_id"])
			if !pending[id] {
				return fail(errors.New("tool output has no matching call"))
			}
			delete(pending, id)
			content, err := responsesToChatContent(item["output"])
			if err != nil {
				return fail(err)
			}
			messages = append(messages, object{"role": "tool", "tool_call_id": id, "content": content})

		default:
			return fail(fmt.Errorf("Responses input item %q is not supported by the Chat Completions bridge", kind))
		}
	}
	flushAssistant()

	if len(messages) == 0 || len(pending) > 0 {
		return fail(errors.New("input needs a conversation with completed client tool results"))
	}
	dst["messages"] = messages
	data, err := json.Marshal(dst)
	return data, stream, bridge, err
}

func responsesAssistantText(value any) (string, error) {
	if s, ok := value.(string); ok {
		return s, nil
	}
	list := array(value)
	if list == nil {
		return "", errors.New("content must be text or an array")
	}
	var parts []string
	for _, v := range list {
		p := obj(v)
		switch text(p["type"]) {
		case "input_text", "output_text", "text":
			parts = append(parts, text(p["text"]))
		case "refusal":
			parts = append(parts, text(p["refusal"]))
		default:
			return "", fmt.Errorf("Responses content %q cannot be converted to Chat Completions text", text(p["type"]))
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

func responsesToChatContent(value any) (any, error) {
	if s, ok := value.(string); ok {
		return s, nil
	}
	list := array(value)
	if list == nil {
		return nil, errors.New("content must be text or an array")
	}
	var parts []object
	for _, v := range list {
		p := obj(v)
		switch text(p["type"]) {
		case "input_text", "output_text", "text":
			parts = append(parts, object{"type": "text", "text": text(p["text"])})
		case "refusal":
			parts = append(parts, object{"type": "text", "text": text(p["refusal"])})
		case "input_image":
			u := text(p["image_url"])
			if u == "" {
				return nil, errors.New("input_image requires image_url")
			}
			parts = append(parts, object{"type": "image_url", "image_url": object{"url": u}})
		default:
			return nil, fmt.Errorf("Responses content %q cannot be converted to Chat Completions", text(p["type"]))
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return chatTextOrParts(parts), nil
}

func chatToolToResponseItem(id, name, rawArgs string, bridge *responsesBridge) (object, error) {
	if id == "" {
		id = "call_" + provider.RequestID()
	}
	if name == "" {
		return nil, errors.New("Chat Completions tool call is missing its name")
	}
	if strings.TrimSpace(rawArgs) == "" {
		rawArgs = "{}"
	}
	if bridge != nil && bridge.custom[name] {
		parsed, err := decodeObject([]byte(rawArgs))
		if err != nil {
			return nil, fmt.Errorf("Chat Completions returned invalid custom tool arguments: %w", err)
		}
		val, ok := parsed["input"].(string)
		if !ok || len(parsed) != 1 {
			return nil, errors.New("custom tool arguments must contain only a string input")
		}
		return bridge.restoreToolItem(object{
			"type":    "custom_tool_call",
			"id":      "ctc_" + id,
			"call_id": id,
			"name":    name,
			"input":   val,
			"status":  "completed",
		})
	}
	if _, err := decodeObject([]byte(rawArgs)); err != nil {
		return nil, fmt.Errorf("Chat Completions returned invalid tool arguments: %w", err)
	}
	return bridge.restoreToolItem(object{
		"type":      "function_call",
		"id":        "fc_" + id,
		"call_id":   id,
		"name":      name,
		"arguments": rawArgs,
		"status":    "completed",
	})
}

func chatReasoningResponseItem(respID, upstreamModel, opaque, rtext string) object {
	summary := []any{}
	if rtext != "" {
		summary = append(summary, object{"type": "summary_text", "text": rtext})
	}
	return object{
		"type":              "reasoning",
		"id":                "rs_" + respID,
		"summary":           summary,
		"encrypted_content": encodeChatReasoning(chatResponsesReasoningPrefix, upstreamModel, opaque, rtext),
	}
}

func chatCompletionToResponse(completion object, model, upstreamModel string, bridge *responsesBridge) (object, error) {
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
	respID := responsesID(completion)
	finish := text(choice["finish_reason"])
	status := "completed"
	var incomplete any
	switch finish {
	case "length":
		status = "incomplete"
		incomplete = object{"reason": "max_output_tokens"}
	case "content_filter":
		status = "incomplete"
		incomplete = object{"reason": "content_filter"}
	}

	output := []any{}
	opaque := text(msg["reasoning_opaque"])
	rtext := text(msg["reasoning_text"])
	if opaque != "" || rtext != "" {
		output = append(output, chatReasoningResponseItem(respID, upstreamModel, opaque, rtext))
	}
	msgSeq := 0
	if s := text(msg["content"]); s != "" {
		output = append(output, object{
			"type":    "message",
			"id":      fmt.Sprintf("%s_msg_%d", respID, msgSeq),
			"role":    "assistant",
			"status":  status,
			"content": []any{object{"type": "output_text", "text": s, "annotations": []any{}}},
		})
		msgSeq++
	}
	if r := text(msg["refusal"]); r != "" {
		output = append(output, object{
			"type":    "message",
			"id":      fmt.Sprintf("%s_msg_%d", respID, msgSeq),
			"role":    "assistant",
			"status":  status,
			"content": []any{object{"type": "refusal", "refusal": r}},
		})
		msgSeq++
	}
	for _, v := range array(msg["tool_calls"]) {
		tc := obj(v)
		fn := obj(tc["function"])
		item, err := chatToolToResponseItem(text(tc["id"]), text(fn["name"]), text(fn["arguments"]), bridge)
		if err != nil {
			if finish == "length" {
				continue
			}
			return nil, err
		}
		output = append(output, item)
	}
	return object{
		"id":                 respID,
		"object":             "response",
		"created_at":         0,
		"model":              model,
		"status":             status,
		"output":             output,
		"error":              nil,
		"incomplete_details": incomplete,
		"usage":              chatToResponsesUsage(obj(completion["usage"])),
	}, nil
}

func writeChatResponsesResponse(w http.ResponseWriter, response *http.Response, model, upstreamModel string, stream bool, bridge *responsesBridge) {
	w.Header().Set("Cache-Control", "no-store")
	if response.StatusCode >= 400 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, MaxBody))
		parsed, _ := decodeObject(data)
		message := text(obj(parsed["error"])["message"])
		if message == "" {
			message = fmt.Sprintf("Upstream Chat Completions request failed (%d)", response.StatusCode)
		}
		writeResponsesError(w, response.StatusCode, message)
		return
	}
	if strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		if stream {
			s := newChatResponsesStream(w, model, upstreamModel, bridge)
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
		acc := newChatAccumulator()
		done, err := readChatEvents(response.Body, acc.chunk)
		if err != nil {
			writeResponsesError(w, 502, err.Error())
			return
		}
		if !acc.seenChunk || (!done && acc.finishReason == "") {
			writeResponsesError(w, 502, "Chat Completions stream ended unexpectedly")
			return
		}
		writeChatResponseJSON(w, acc.completion(), model, upstreamModel, false, bridge)
		return
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxBody+1))
	if err != nil || len(data) > MaxBody {
		writeResponsesError(w, 502, "Could not read Chat Completions reply")
		return
	}
	parsed, err := decodeObject(data)
	if err != nil {
		writeResponsesError(w, 502, "Provider returned invalid Chat Completions JSON")
		return
	}
	writeChatResponseJSON(w, parsed, model, upstreamModel, stream, bridge)
}

func writeChatResponseJSON(w http.ResponseWriter, completion object, model, upstreamModel string, stream bool, bridge *responsesBridge) {
	converted, err := chatCompletionToResponse(completion, model, upstreamModel, bridge)
	if err != nil {
		writeResponsesError(w, 502, err.Error())
		return
	}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(converted)
		return
	}
	s := newChatResponsesStream(w, model, upstreamModel, bridge)
	if err := s.emitCompleteResponse(converted); err != nil {
		s.fail(err)
	}
}

type chatResponsesToolState struct {
	index       int
	id          string
	name        string
	args        strings.Builder
	streamed    bool
	deferred    bool // True for custom tools and tool_search aliases that must be parsed before emission.
	outputIndex int
	itemID      string
}

type chatResponsesStream struct {
	w               http.ResponseWriter
	model           string
	upstreamModel   string
	bridge          *responsesBridge
	id              string
	seenChunk       bool
	started         bool
	sequence        int
	output          []any
	msgAdded        bool
	msgClosed       bool
	msgIsRefusal    bool
	msgSeq          int
	msgOutputIndex  int
	msgItemID       string
	msgText         strings.Builder
	tools           map[int]*chatResponsesToolState
	finishReason    string
	usage           object
	reasoningText   strings.Builder
	reasoningOpaque string
}

func newChatResponsesStream(w http.ResponseWriter, model, upstreamModel string, bridge *responsesBridge) *chatResponsesStream {
	if upstreamModel == "" {
		upstreamModel = model
	}
	return &chatResponsesStream{w: w, model: model, upstreamModel: upstreamModel, bridge: bridge, output: []any{}, tools: map[int]*chatResponsesToolState{}}
}

func (s *chatResponsesStream) send(kind string, value object) error {
	s.w.Header().Set("Content-Type", "text/event-stream")
	value["type"], value["sequence_number"] = kind, s.sequence
	s.sequence++
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", kind, data); err != nil {
		return err
	}
	return http.NewResponseController(s.w).Flush()
}

func (s *chatResponsesStream) snapshot(status string) object {
	return object{
		"id": s.id, "object": "response", "created_at": 0, "model": s.model,
		"status": status, "output": []any{}, "error": nil, "incomplete_details": nil, "usage": nil,
	}
}

func (s *chatResponsesStream) ensureStarted() error {
	if s.started {
		return nil
	}
	s.started = true
	if s.id == "" {
		s.id = "resp_" + provider.RequestID()
	} else if !strings.HasPrefix(s.id, "resp_") {
		s.id = "resp_" + s.id
	}
	if err := s.send("response.created", object{"response": s.snapshot("in_progress")}); err != nil {
		return err
	}
	return s.send("response.in_progress", object{"response": s.snapshot("in_progress")})
}

func (s *chatResponsesStream) isDeferredTool(name string) bool {
	if s.bridge == nil {
		return false
	}
	if s.bridge.custom[name] {
		return true
	}
	if s.bridge.tools != nil {
		if id, ok := s.bridge.tools.aliases[name]; ok && id.kind == "tool_search" {
			return true
		}
	}
	return false
}

func (s *chatResponsesStream) hasEarlierUnstreamedTool(idx int) bool {
	for i := 0; i < idx; i++ {
		if st := s.tools[i]; st == nil || !st.streamed {
			return true
		}
	}
	return false
}

func (s *chatResponsesStream) openMessage(refusal bool) error {
	if s.msgAdded && !s.msgClosed {
		if s.msgIsRefusal == refusal {
			return nil
		}
		if err := s.closeMessage("completed"); err != nil {
			return err
		}
	}
	if err := s.ensureStarted(); err != nil {
		return err
	}
	s.msgAdded = true
	s.msgClosed = false
	s.msgIsRefusal = refusal
	s.msgText.Reset()
	s.msgOutputIndex = len(s.output)
	s.msgItemID = fmt.Sprintf("%s_msg_%d", s.id, s.msgSeq)
	s.msgSeq++
	emptyPart := object{"type": "output_text", "text": "", "annotations": []any{}}
	if refusal {
		emptyPart = object{"type": "refusal", "refusal": ""}
	}
	item := object{
		"type":    "message",
		"id":      s.msgItemID,
		"role":    "assistant",
		"status":  "in_progress",
		"content": []any{emptyPart},
	}
	s.output = append(s.output, item)
	if err := s.send("response.output_item.added", object{"output_index": s.msgOutputIndex, "item": item}); err != nil {
		return err
	}
	return s.send("response.content_part.added", object{
		"item_id":       s.msgItemID,
		"output_index":  s.msgOutputIndex,
		"content_index": 0,
		"part":          emptyPart,
	})
}

func (s *chatResponsesStream) closeMessage(status string) error {
	if !s.msgAdded || s.msgClosed {
		return nil
	}
	s.msgClosed = true
	full := s.msgText.String()
	var part object
	if s.msgIsRefusal {
		part = object{"type": "refusal", "refusal": full}
		if err := s.send("response.refusal.done", object{
			"item_id":       s.msgItemID,
			"output_index":  s.msgOutputIndex,
			"content_index": 0,
			"refusal":       full,
		}); err != nil {
			return err
		}
	} else {
		part = object{"type": "output_text", "text": full, "annotations": []any{}}
		if err := s.send("response.output_text.done", object{
			"item_id":       s.msgItemID,
			"output_index":  s.msgOutputIndex,
			"content_index": 0,
			"text":          full,
			"annotations":   []any{},
		}); err != nil {
			return err
		}
	}
	if err := s.send("response.content_part.done", object{
		"item_id":       s.msgItemID,
		"output_index":  s.msgOutputIndex,
		"content_index": 0,
		"part":          part,
	}); err != nil {
		return err
	}
	item := object{
		"type":    "message",
		"id":      s.msgItemID,
		"role":    "assistant",
		"status":  status,
		"content": []any{part},
	}
	s.output[s.msgOutputIndex] = item
	return s.send("response.output_item.done", object{"output_index": s.msgOutputIndex, "item": item})
}

func (s *chatResponsesStream) chunk(c object) error {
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
	}
	if content := text(delta["content"]); content != "" {
		if err := s.openMessage(false); err != nil {
			return err
		}
		s.msgText.WriteString(content)
		if err := s.send("response.output_text.delta", object{
			"item_id":       s.msgItemID,
			"output_index":  s.msgOutputIndex,
			"content_index": 0,
			"delta":         content,
		}); err != nil {
			return err
		}
	}
	if refusal := text(delta["refusal"]); refusal != "" {
		if err := s.openMessage(true); err != nil {
			return err
		}
		s.msgText.WriteString(refusal)
		if err := s.send("response.refusal.delta", object{
			"item_id":       s.msgItemID,
			"output_index":  s.msgOutputIndex,
			"content_index": 0,
			"delta":         refusal,
		}); err != nil {
			return err
		}
	}
	for _, v := range array(delta["tool_calls"]) {
		tc := obj(v)
		idx := number(tc["index"])
		st := s.tools[idx]
		if st == nil {
			st = &chatResponsesToolState{index: idx, outputIndex: -1}
			s.tools[idx] = st
		}
		// Keep tool identity stable once published to the client.
		if !st.streamed {
			if id := text(tc["id"]); id != "" {
				st.id = id
			}
		}
		var newArgs string
		if fn := obj(tc["function"]); fn != nil {
			if !st.streamed {
				if name := text(fn["name"]); name != "" {
					st.name += name
				}
			}
			if args := text(fn["arguments"]); args != "" {
				st.args.WriteString(args)
				newArgs = args
			}
		}
		// Wait until arguments begin (or finish) before announcing a tool item
		// so split name/id preamble settles, and buffer whenever an earlier
		// tool call (such as a custom tool) has not been emitted yet so output
		// ordering always matches upstream.
		if !st.streamed && !st.deferred && st.name != "" && st.args.Len() > 0 {
			if s.isDeferredTool(st.name) || s.hasEarlierUnstreamedTool(idx) {
				st.deferred = true
				continue
			}
			if err := s.ensureStarted(); err != nil {
				return err
			}
			if err := s.closeMessage("completed"); err != nil {
				return err
			}
			if st.id == "" {
				st.id = "call_" + provider.RequestID()
			}
			st.itemID = "fc_" + st.id
			st.outputIndex = len(s.output)
			item, err := s.bridge.restoreToolItem(object{
				"type":      "function_call",
				"id":        st.itemID,
				"call_id":   st.id,
				"name":      st.name,
				"arguments": "",
				"status":    "in_progress",
			})
			if err != nil {
				return err
			}
			s.output = append(s.output, item)
			st.streamed = true
			if err := s.send("response.output_item.added", object{"output_index": st.outputIndex, "item": item}); err != nil {
				return err
			}
			if err := s.send("response.function_call_arguments.delta", object{
				"item_id":      st.itemID,
				"output_index": st.outputIndex,
				"delta":        st.args.String(),
			}); err != nil {
				return err
			}
		} else if st.streamed && newArgs != "" {
			if err := s.send("response.function_call_arguments.delta", object{
				"item_id":      st.itemID,
				"output_index": st.outputIndex,
				"delta":        newArgs,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *chatResponsesStream) finish() error {
	if err := s.ensureStarted(); err != nil {
		return err
	}
	status := "completed"
	var incomplete any
	switch s.finishReason {
	case "length":
		status = "incomplete"
		incomplete = object{"reason": "max_output_tokens"}
	case "content_filter":
		status = "incomplete"
		incomplete = object{"reason": "content_filter"}
	}
	if err := s.closeMessage(status); err != nil {
		return err
	}
	keys := make([]int, 0, len(s.tools))
	for k := range s.tools {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		st := s.tools[k]
		if st.name == "" {
			continue
		}
		item, err := chatToolToResponseItem(st.id, st.name, st.args.String(), s.bridge)
		if err != nil {
			if s.finishReason == "length" {
				// Output limit truncated the tool arguments mid-JSON. Finalize
				// any already-announced tool as incomplete and omit unannounced
				// truncated tool calls instead of turning truncation into a failure.
				if st.streamed {
					partial := st.args.String()
					if err := s.send("response.function_call_arguments.done", object{
						"item_id":      st.itemID,
						"output_index": st.outputIndex,
						"arguments":    partial,
					}); err != nil {
						return err
					}
					incItem := obj(s.output[st.outputIndex])
					incItem["arguments"] = partial
					incItem["status"] = "incomplete"
					if err := s.send("response.output_item.done", object{"output_index": st.outputIndex, "item": incItem}); err != nil {
						return err
					}
				}
				continue
			}
			return err
		}
		if st.streamed {
			args := text(item["arguments"])
			if err := s.send("response.function_call_arguments.done", object{
				"item_id":      st.itemID,
				"output_index": st.outputIndex,
				"arguments":    args,
			}); err != nil {
				return err
			}
			s.output[st.outputIndex] = item
			if err := s.send("response.output_item.done", object{"output_index": st.outputIndex, "item": item}); err != nil {
				return err
			}
		} else {
			outIdx := len(s.output)
			switch text(item["type"]) {
			case "custom_tool_call":
				initial := object{
					"type":    "custom_tool_call",
					"id":      item["id"],
					"call_id": item["call_id"],
					"name":    item["name"],
					"input":   "",
					"status":  "in_progress",
				}
				if item["namespace"] != nil {
					initial["namespace"] = item["namespace"]
				}
				s.output = append(s.output, initial)
				if err := s.send("response.output_item.added", object{"output_index": outIdx, "item": initial}); err != nil {
					return err
				}
				input := text(item["input"])
				if input != "" {
					if err := s.send("response.custom_tool_call_input.delta", object{
						"item_id":      item["id"],
						"output_index": outIdx,
						"delta":        input,
					}); err != nil {
						return err
					}
				}
				if err := s.send("response.custom_tool_call_input.done", object{
					"item_id":      item["id"],
					"output_index": outIdx,
					"input":        input,
				}); err != nil {
					return err
				}
				s.output[outIdx] = item
				if err := s.send("response.output_item.done", object{"output_index": outIdx, "item": item}); err != nil {
					return err
				}
			case "function_call":
				initial := object{
					"type":      "function_call",
					"id":        item["id"],
					"call_id":   item["call_id"],
					"name":      item["name"],
					"arguments": "",
					"status":    "in_progress",
				}
				if item["namespace"] != nil {
					initial["namespace"] = item["namespace"]
				}
				s.output = append(s.output, initial)
				if err := s.send("response.output_item.added", object{"output_index": outIdx, "item": initial}); err != nil {
					return err
				}
				args := text(item["arguments"])
				if args != "" {
					if err := s.send("response.function_call_arguments.delta", object{
						"item_id":      item["id"],
						"output_index": outIdx,
						"delta":        args,
					}); err != nil {
						return err
					}
				}
				if err := s.send("response.function_call_arguments.done", object{
					"item_id":      item["id"],
					"output_index": outIdx,
					"arguments":    args,
				}); err != nil {
					return err
				}
				s.output[outIdx] = item
				if err := s.send("response.output_item.done", object{"output_index": outIdx, "item": item}); err != nil {
					return err
				}
			default:
				// tool_search_call
				s.output = append(s.output, item)
				if err := s.send("response.output_item.added", object{"output_index": outIdx, "item": item}); err != nil {
					return err
				}
				if err := s.send("response.output_item.done", object{"output_index": outIdx, "item": item}); err != nil {
					return err
				}
			}
		}
	}
	if s.reasoningOpaque != "" || s.reasoningText.Len() > 0 {
		item := chatReasoningResponseItem(s.id, s.upstreamModel, s.reasoningOpaque, s.reasoningText.String())
		outIdx := len(s.output)
		s.output = append(s.output, item)
		if err := s.send("response.output_item.added", object{"output_index": outIdx, "item": item}); err != nil {
			return err
		}
		if err := s.send("response.output_item.done", object{"output_index": outIdx, "item": item}); err != nil {
			return err
		}
	}
	response := object{
		"id":                 s.id,
		"object":             "response",
		"created_at":         0,
		"model":              s.model,
		"status":             status,
		"output":             s.output,
		"error":              nil,
		"incomplete_details": incomplete,
		"usage":              chatToResponsesUsage(s.usage),
	}
	return s.send("response."+status, object{"response": response})
}

func (s *chatResponsesStream) emitCompleteResponse(response object) error {
	s.id = text(response["id"])
	if err := s.ensureStarted(); err != nil {
		return err
	}
	for i, v := range array(response["output"]) {
		item := obj(v)
		switch text(item["type"]) {
		case "message":
			part := obj(array(item["content"])[0])
			empty := object{"type": "output_text", "text": "", "annotations": []any{}}
			if text(part["type"]) == "refusal" {
				empty = object{"type": "refusal", "refusal": ""}
			}
			initial := object{"type": "message", "id": item["id"], "role": "assistant", "status": "in_progress", "content": []any{empty}}
			if err := s.send("response.output_item.added", object{"output_index": i, "item": initial}); err != nil {
				return err
			}
			if err := s.send("response.content_part.added", object{"item_id": item["id"], "output_index": i, "content_index": 0, "part": empty}); err != nil {
				return err
			}
			if text(part["type"]) == "refusal" {
				val := text(part["refusal"])
				if val != "" {
					if err := s.send("response.refusal.delta", object{"item_id": item["id"], "output_index": i, "content_index": 0, "delta": val}); err != nil {
						return err
					}
				}
				if err := s.send("response.refusal.done", object{"item_id": item["id"], "output_index": i, "content_index": 0, "refusal": val}); err != nil {
					return err
				}
			} else {
				val := text(part["text"])
				if val != "" {
					if err := s.send("response.output_text.delta", object{"item_id": item["id"], "output_index": i, "content_index": 0, "delta": val}); err != nil {
						return err
					}
				}
				if err := s.send("response.output_text.done", object{"item_id": item["id"], "output_index": i, "content_index": 0, "text": val, "annotations": []any{}}); err != nil {
					return err
				}
			}
			if err := s.send("response.content_part.done", object{"item_id": item["id"], "output_index": i, "content_index": 0, "part": part}); err != nil {
				return err
			}
			if err := s.send("response.output_item.done", object{"output_index": i, "item": item}); err != nil {
				return err
			}
		case "function_call":
			initial := cloneToolObject(item)
			initial["arguments"], initial["status"] = "", "in_progress"
			if err := s.send("response.output_item.added", object{"output_index": i, "item": initial}); err != nil {
				return err
			}
			args := text(item["arguments"])
			if args != "" {
				if err := s.send("response.function_call_arguments.delta", object{"item_id": item["id"], "output_index": i, "delta": args}); err != nil {
					return err
				}
			}
			if err := s.send("response.function_call_arguments.done", object{"item_id": item["id"], "output_index": i, "arguments": args}); err != nil {
				return err
			}
			if err := s.send("response.output_item.done", object{"output_index": i, "item": item}); err != nil {
				return err
			}
		case "custom_tool_call":
			initial := cloneToolObject(item)
			initial["input"], initial["status"] = "", "in_progress"
			if err := s.send("response.output_item.added", object{"output_index": i, "item": initial}); err != nil {
				return err
			}
			val := text(item["input"])
			if val != "" {
				if err := s.send("response.custom_tool_call_input.delta", object{"item_id": item["id"], "output_index": i, "delta": val}); err != nil {
					return err
				}
			}
			if err := s.send("response.custom_tool_call_input.done", object{"item_id": item["id"], "output_index": i, "input": val}); err != nil {
				return err
			}
			if err := s.send("response.output_item.done", object{"output_index": i, "item": item}); err != nil {
				return err
			}
		default:
			if err := s.send("response.output_item.added", object{"output_index": i, "item": item}); err != nil {
				return err
			}
			if err := s.send("response.output_item.done", object{"output_index": i, "item": item}); err != nil {
				return err
			}
		}
	}
	return s.send("response."+text(response["status"]), object{"response": response})
}

func (s *chatResponsesStream) fail(err error) {
	if !s.started {
		writeResponsesError(s.w, 502, err.Error())
		return
	}
	_ = s.send("error", object{"error": object{"type": "api_error", "message": err.Error(), "code": nil, "param": nil}})
}
