package localproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/fondoger/copilotchat/internal/provider"
)

func messagesToInteractionsRequest(body []byte, model provider.Model) ([]byte, bool, *deferredToolTrampoline, error) {
	fail := func(err error) ([]byte, bool, *deferredToolTrampoline, error) { return nil, false, nil, err }
	src, stream, _, err := prepareMessagesRequest(body, false)
	if err != nil {
		return fail(err)
	}
	definitions, tools, trampoline, err := prepareInteractionsMessagesTools(src, model)
	if err != nil {
		return fail(err)
	}

	dst := object{
		"model":  model.ID,
		"store":  false,
		"stream": stream,
	}

	if system := src["system"]; system != nil {
		instructions, err := systemText(system)
		if err != nil {
			return fail(err)
		}
		if instructions != "" {
			dst["system_instruction"] = instructions
		}
	}

	type deferredCallSnapshot struct {
		name   string
		schema string
	}
	steps := []any{}
	callNames := map[string]string{}
	pendingDeferredCalls := map[string]deferredCallSnapshot{}

	for index, value := range array(src["messages"]) {
		role, blocks, err := normalizeMessageBlocks(obj(value), index)
		if err != nil {
			return fail(err)
		}

		switch role {
		case "system", "developer":
			var parts []string
			for _, v := range blocks {
				block := obj(v)
				if role == "system" && block["type"] == "tool_addition" {
					mapped, strict, err := convertInteractionsToolAddition(block, model)
					if err != nil {
						return fail(fmt.Errorf("messages[%d]: %w", index, err))
					}
					name := text(mapped["name"])
					if trampoline.direct[name] || trampoline.deferred[name] {
						return fail(fmt.Errorf("duplicate tool name %q in tool_addition", name))
					}
					trampoline.deferred[name] = true
					inlineSpec := cloneToolObject(mapped)
					if strict {
						inlineSpec["strict"] = true
					}
					inline, err := trampoline.formatInlineTool(inlineSpec, "", "")
					if err != nil {
						return fail(fmt.Errorf("messages[%d]: %w", index, err))
					}
					parts = append(parts, inline)
					continue
				}
				if text(block["type"]) != "text" {
					return fail(fmt.Errorf("messages[%d]: only text blocks are supported for role %q", index, role))
				}
				if s := text(block["text"]); s != "" {
					parts = append(parts, s)
				}
			}
			// Keep mid-conversation system/developer text in place inside input[]
			// so appending turns never invalidates the cached prompt prefix.
			if len(parts) > 0 {
				steps = append(steps, object{
					"type":    "user_input",
					"content": []any{object{"type": "text", "text": strings.Join(parts, "\n\n")}},
				})
			}

		case "user":
			var userParts []any
			remindedErrors := map[deferredCallSnapshot]bool{}
			flushUser := func() {
				if len(userParts) > 0 {
					steps = append(steps, object{"type": "user_input", "content": userParts})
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
						return fail(errors.New("tool_result needs tool_use_id"))
					}
					pending := pendingDeferredCalls[id]
					delete(pendingDeferredCalls, id)
					errorResult, _ := block["is_error"].(bool)
					errorReminder := ""
					if errorResult && pending.name != "" && pending.schema != "" && !remindedErrors[pending] {
						errorReminder = trampoline.formatErrorSchemaReminder(pending.name, pending.schema)
						if errorReminder != "" {
							remindedErrors[pending] = true
						}
					}
					resultVal, err := interactionsToolResultContent(block, definitions, model, trampoline, errorReminder)
					if err != nil {
						return fail(err)
					}
					step := object{
						"type":    "function_result",
						"call_id": id,
						"result":  resultVal,
					}
					if name := callNames[id]; name != "" {
						step["name"] = name
					}
					if errorResult {
						step["is_error"] = true
					}
					steps = append(steps, step)
				case "text", "image", "document":
					part, err := interactionsMessagesContentPart(block)
					if err != nil {
						return fail(err)
					}
					userParts = append(userParts, part)
				default:
					return fail(fmt.Errorf("Messages content block %q cannot be converted to Interactions", text(block["type"])))
				}
			}
			flushUser()

		case "assistant":
			signed := false
			for _, v := range blocks {
				block := obj(v)
				switch text(block["type"]) {
				case "thinking", "redacted_thinking":
					sig, decodedSummary, matched, err := decodeInteractionsThought(interactionsMessagesThoughtPrefix, model.ID, text(block["signature"]))
					if err != nil {
						return fail(err)
					}
					if matched && sig != "" {
						thought := object{"type": "thought", "signature": sig}
						summaryText := text(block["thinking"])
						if strings.TrimSpace(summaryText) == "" {
							summaryText = decodedSummary
						}
						if strings.TrimSpace(summaryText) != "" {
							thought["summary"] = []any{object{"type": "text", "text": summaryText}}
						}
						steps = append(steps, thought)
						signed = true
					}
				case "text":
					s := text(block["text"])
					if s == "" {
						continue
					}
					textPart := object{"type": "text", "text": s}
					if n := len(steps); n > 0 {
						if prev := obj(steps[n-1]); text(prev["type"]) == "model_output" {
							prev["content"] = append(array(prev["content"]), textPart)
							continue
						}
					}
					steps = append(steps, object{"type": "model_output", "content": []any{textPart}})
				case "tool_use":
					id, name := text(block["id"]), text(block["name"])
					if id == "" || name == "" {
						return fail(errors.New("invalid tool_use block"))
					}
					if !signed {
						steps = append(steps, object{"type": "thought", "signature": skipThoughtSignature})
						signed = true
					}
					argsObj := obj(block["input"])
					if argsObj == nil {
						argsObj = object{}
					}
					callName := name
					wireArgs := argsObj
					if trampoline.shouldWrapHistoryCall(name) {
						pendingDeferredCalls[id] = deferredCallSnapshot{
							name:   name,
							schema: trampoline.expanded[name],
						}
						callName = trampoline.name
						wireArgs = trampoline.wrapArgumentsObject(name, argsObj)
					} else {
						delete(pendingDeferredCalls, id)
					}
					callNames[id] = callName
					steps = append(steps, object{
						"type":      "function_call",
						"id":        id,
						"name":      callName,
						"arguments": wireArgs,
					})
				case "server_tool_use", "tool_search_tool_result":
					return fail(errors.New("hosted server tool history is not supported by the Interactions bridge"))
				default:
					return fail(fmt.Errorf("Messages content block %q cannot be converted to Interactions", text(block["type"])))
				}
			}
		}
	}
	if len(steps) == 0 {
		return fail(errors.New("messages must contain at least one non-empty message"))
	}

	genConfig := object{}
	if n := number(src["max_tokens"]); n > 0 {
		if model.MaxOutputTokens > 0 {
			n = min(n, model.MaxOutputTokens)
		}
		genConfig["max_output_tokens"] = n
	}
	copyNonReasoningSampling(genConfig, src, model)
	if stops := array(src["stop_sequences"]); len(stops) > 0 {
		stopList := make([]string, 0, len(stops))
		for _, s := range stops {
			if str, ok := s.(string); ok {
				stopList = append(stopList, str)
			}
		}
		if len(stopList) > 0 {
			genConfig["stop_sequences"] = stopList
		}
	}
	if level := interactionsMessagesThinkingLevel(src, model); level != "" {
		genConfig["thinking_level"] = level
		genConfig["thinking_summaries"] = "auto"
	} else if model.Reasoning || len(model.ThinkingEfforts) > 0 {
		genConfig["thinking_summaries"] = "auto"
	}

	if len(tools) > 0 {
		dst["tools"] = tools
		if choice := obj(src["tool_choice"]); choice != nil {
			mapped, err := mapMessagesInteractionsToolChoice(choice, trampoline, func(forced string) {
				steps = append(steps, object{
					"type":    "user_input",
					"content": []any{object{"type": "text", "text": trampoline.forcedToolMessage(forced)}},
				})
			})
			if err != nil {
				return fail(err)
			}
			genConfig["tool_choice"] = mapped
		}
	}

	if len(genConfig) > 0 {
		dst["generation_config"] = genConfig
	}
	dst["input"] = steps

	if schema, ok := messagesJSONSchema(src); ok {
		dst["response_format"] = normalizeToolSchema(schema)
		dst["response_mime_type"] = "application/json"
	}

	encoded, err := json.Marshal(dst)
	return encoded, stream, trampoline, err
}

func interactionsMessagesThinkingLevel(src object, model provider.Model) string {
	if len(model.ThinkingEfforts) == 0 {
		return ""
	}
	effort := text(obj(src["output_config"])["effort"])
	messages := array(src["messages"])
	for i := len(messages) - 1; i >= 0; i-- {
		message := obj(messages[i])
		role := text(message["role"])
		if role == "system" || role == "developer" {
			if turnEffort := text(obj(message["output_config"])["effort"]); turnEffort != "" {
				effort = turnEffort
				break
			}
		}
	}
	if effort == "" {
		effort = text(src["reasoning_effort"])
	}
	if effort == "" {
		thinking := obj(src["thinking"])
		switch text(thinking["type"]) {
		case "disabled":
			effort = "none"
		case "enabled":
			effort = "medium"
			if budget := number(thinking["budget_tokens"]); budget >= 10000 {
				effort = "high"
			} else if budget > 0 && budget < 4000 {
				effort = "low"
			}
		case "adaptive":
			effort = "medium"
		default:
			return ""
		}
	}
	return interactionsThinkingLevel(effort, model.ThinkingEfforts)
}

func mapMessagesInteractionsToolChoice(choice object, trampoline *deferredToolTrampoline, onForced func(string)) (any, error) {
	switch text(choice["type"]) {
	case "auto", "none", "any":
		return text(choice["type"]), nil
	case "tool":
		name := text(choice["name"])
		if name == "" {
			return nil, errors.New("tool_choice tool requires a name")
		}
		if trampoline != nil && !trampoline.direct[name] {
			if !trampoline.deferred[name] {
				return nil, fmt.Errorf("tool_choice names unavailable tool %q", name)
			}
			trampoline.forcedTool = name
			if onForced != nil {
				onForced(name)
			}
			return object{"allowed_tools": object{"mode": "any", "tools": []string{trampoline.name}}}, nil
		}
		return object{"allowed_tools": object{"mode": "any", "tools": []string{name}}}, nil
	default:
		return nil, errors.New("unsupported tool_choice")
	}
}

func prepareInteractionsMessagesTools(src object, model provider.Model) (map[string]object, []any, *deferredToolTrampoline, error) {
	definitions := map[string]object{}
	hasToolSearch, hasDeferred := false, false
	for _, value := range array(src["tools"]) {
		tool := obj(value)
		name := text(tool["name"])
		if name != "" {
			if definitions[name] != nil {
				return nil, nil, nil, fmt.Errorf("duplicate tool name %q", name)
			}
			definitions[name] = tool
		}
		if raw, exists := tool["defer_loading"]; exists {
			b, ok := raw.(bool)
			if !ok {
				return nil, nil, nil, errors.New("tool defer_loading must be a boolean")
			}
			if b {
				hasDeferred = true
			}
		}
		if isClientToolSearchDefinition(tool) {
			hasToolSearch = true
		}
	}
	hasToolAddition := false
	for _, value := range array(src["messages"]) {
		message := obj(value)
		if text(message["role"]) != "system" {
			continue
		}
		for _, blockVal := range array(message["content"]) {
			if obj(blockVal)["type"] == "tool_addition" {
				hasToolAddition = true
			}
		}
	}

	useTrampoline := hasToolSearch || hasDeferred || hasToolAddition
	tools := []any{}
	directNames := map[string]bool{}
	for _, value := range array(src["tools"]) {
		tool := obj(value)
		name := text(tool["name"])
		if name == "DeferredToolPlaceholder" || tool["defer_loading"] == true {
			continue
		}
		if tool["allowed_callers"] != nil {
			return nil, nil, nil, errors.New("tool allowed_callers is not supported by the Interactions bridge")
		}
		mapped, _, err := interactionsFunctionTool(tool, model)
		if err != nil {
			return nil, nil, nil, err
		}
		fnName := text(mapped["name"])
		directNames[fnName] = true
		tools = append(tools, mapped)
	}

	var trampoline *deferredToolTrampoline
	if useTrampoline {
		trampoline = newDeferredToolTrampoline(directNames)
		tools = append(tools, trampoline.toolDefinition())
	}
	return definitions, tools, trampoline, nil
}

func convertInteractionsToolAddition(block object, model provider.Model) (object, bool, error) {
	definition, err := extractToolAddition(block, "Interactions bridge")
	if err != nil {
		return nil, false, err
	}
	return interactionsFunctionTool(definition, model)
}

func interactionsFunctionTool(tool object, model provider.Model) (object, bool, error) {
	name, strict, err := validateMessagesFunctionTool(tool, model, "Interactions bridge")
	if err != nil {
		return nil, false, err
	}
	fn := object{
		"type":       "function",
		"name":       name,
		"parameters": normalizeToolSchema(tool["input_schema"]),
	}
	if desc, ok := tool["description"]; ok && text(desc) != "" {
		fn["description"] = desc
	}
	return fn, strict, nil
}

func interactionsMessagesContentPart(b object) (object, error) {
	switch text(b["type"]) {
	case "text":
		return object{"type": "text", "text": text(b["text"])}, nil
	case "image":
		source := obj(b["source"])
		switch text(source["type"]) {
		case "base64":
			mt, data := text(source["media_type"]), text(source["data"])
			if mt == "" || data == "" {
				return nil, errors.New("base64 image requires media_type and data")
			}
			return object{"type": "image", "mime_type": mt, "data": data}, nil
		case "url":
			u := text(source["url"])
			if u == "" {
				return nil, errors.New("image URL source requires url")
			}
			return object{"type": "image", "uri": u}, nil
		default:
			return nil, errors.New("image needs a URL or base64 source")
		}
	case "document":
		source := obj(b["source"])
		switch text(source["type"]) {
		case "text":
			return object{"type": "text", "text": text(source["data"])}, nil
		case "base64":
			mt, data := text(source["media_type"]), text(source["data"])
			if mt == "" || data == "" {
				return nil, errors.New("base64 document requires media_type and data")
			}
			return object{"type": "document", "mime_type": mt, "data": data}, nil
		case "url":
			u := text(source["url"])
			if u == "" {
				return nil, errors.New("document URL source requires url")
			}
			return object{"type": "document", "uri": u}, nil
		default:
			return nil, errors.New("unsupported document source")
		}
	}
	return nil, fmt.Errorf("Messages content block %q cannot be converted to Interactions", text(b["type"]))
}

func interactionsToolResultContent(block object, definitions map[string]object, model provider.Model, trampoline *deferredToolTrampoline, errorReminder string) (any, error) {
	errorResult, _ := block["is_error"].(bool)
	reminder := ""
	if errorResult {
		reminder = errorReminder
	}
	if s, ok := block["content"].(string); ok {
		if reminder != "" {
			if s == "" {
				return reminder, nil
			}
			return s + "\n\n" + reminder, nil
		}
		return s, nil
	}
	var parts []object
	for _, value := range array(block["content"]) {
		item := obj(value)
		if text(item["type"]) == "tool_reference" {
			name := text(item["tool_name"])
			def := definitions[name]
			if def == nil || name == "DeferredToolPlaceholder" {
				return nil, fmt.Errorf("unknown tool reference %q", name)
			}
			if kind := text(def["type"]); kind != "" && kind != "custom" {
				return nil, fmt.Errorf("tool reference %q must refer to a client-side tool", name)
			}
			if trampoline == nil || trampoline.direct[name] {
				parts = append(parts, object{"type": "text", "text": "Loaded tool: " + name})
				continue
			}
			if def["allowed_callers"] != nil {
				return nil, errors.New("tool allowed_callers is not supported by the Interactions bridge")
			}
			mapped, strict, err := interactionsFunctionTool(def, model)
			if err != nil {
				return nil, err
			}
			trampoline.deferred[name] = true
			inlineSpec := cloneToolObject(mapped)
			if strict {
				inlineSpec["strict"] = true
			}
			inline, err := trampoline.formatInlineTool(inlineSpec, "", "")
			if err != nil {
				return nil, err
			}
			parts = append(parts, object{"type": "text", "text": inline})
			continue
		}
		part, err := interactionsMessagesContentPart(item)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	if reminder != "" {
		parts = append(parts, object{"type": "text", "text": reminder})
	}
	if len(parts) == 0 {
		return "", nil
	}
	return interactionsTextOrBlocks(parts), nil
}

func interactionsStatusToStopReason(status string, hasTools bool) string {
	switch status {
	case "incomplete":
		return "max_tokens"
	case "requires_action":
		return "tool_use"
	}
	if hasTools {
		return "tool_use"
	}
	return "end_turn"
}

func interactionToMessage(interaction object, model, upstreamModel string, trampoline *deferredToolTrampoline) (object, error) {
	if err := interactionsStatusError(interaction); err != nil {
		return nil, err
	}
	if upstreamModel == "" {
		upstreamModel = model
	}
	status := text(interaction["status"])
	content := []any{}
	hasTools := false
	for _, raw := range array(interaction["steps"]) {
		step := obj(raw)
		switch text(step["type"]) {
		case "thought":
			sig := text(step["signature"])
			summary := interactionsThoughtSummary(step)
			if sig != "" || summary != "" {
				content = append(content, object{
					"type":      "thinking",
					"thinking":  summary,
					"signature": encodeInteractionsThought(interactionsMessagesThoughtPrefix, upstreamModel, sig, summary),
				})
			}
		case "model_output":
			if s := interactionsModelOutputText(step); s != "" {
				content = append(content, object{"type": "text", "text": s})
			}
		case "function_call":
			id, name := text(step["id"]), text(step["name"])
			if id == "" {
				id = "toolu_" + provider.RequestID()
			}
			if name == "" {
				if status == "incomplete" {
					continue
				}
				return nil, errors.New("Interactions function_call is missing its name")
			}
			rawArgs, err := interactionsFunctionArgsJSON(step["arguments"])
			if err != nil {
				if status == "incomplete" {
					continue
				}
				return nil, err
			}
			if trampoline.isTrampoline(name) {
				targetName, targetInput, _, err := trampoline.unwrapCall(rawArgs)
				if err != nil {
					if status == "incomplete" {
						continue
					}
					return nil, err
				}
				content = append(content, object{"type": "tool_use", "id": id, "name": targetName, "input": targetInput})
				hasTools = true
				continue
			}
			input, err := decodeObject([]byte(rawArgs))
			if err != nil {
				if status == "incomplete" {
					continue
				}
				return nil, fmt.Errorf("Interactions returned invalid tool arguments: %w", err)
			}
			content = append(content, object{"type": "tool_use", "id": id, "name": name, "input": input})
			hasTools = true
		}
	}
	id := text(interaction["id"])
	if id == "" {
		id = "msg_" + provider.RequestID()
	}
	return object{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   interactionsStatusToStopReason(status, hasTools),
		"stop_sequence": nil,
		"usage":         interactionsToMessagesUsage(obj(interaction["usage"])),
	}, nil
}

func writeInteractionsMessagesResponse(w http.ResponseWriter, response *http.Response, model, upstreamModel string, stream bool, trampoline *deferredToolTrampoline) {
	writeInteractionsBridgeResponse(w, response, stream, apiError,
		func() interactionsBridgeStream { return newInteractionsMessagesStream(w, model, upstreamModel, trampoline) },
		func(interaction object, s bool) { writeInteractionsMessageJSON(w, interaction, model, upstreamModel, s, trampoline) },
	)
}

func writeInteractionsMessageJSON(w http.ResponseWriter, interaction object, model, upstreamModel string, stream bool, trampoline *deferredToolTrampoline) {
	message, err := interactionToMessage(interaction, model, upstreamModel, trampoline)
	if err != nil {
		apiError(w, interactionsErrorStatus(err), err.Error())
		return
	}
	if !stream {
		writeJSON(w, message)
		return
	}
	s := newInteractionsMessagesStream(w, model, upstreamModel, trampoline)
	if err := s.emitCompleteMessage(message); err != nil {
		s.fail(err)
	}
}

type interactionsMsgStep struct {
	kind           string
	id             string
	name           string
	initArgs       object
	args           strings.Builder
	summary        strings.Builder
	signature      strings.Builder
	block          *messageBlock
	buffered       bool
	stopped        bool
	streamedArgs   bool
	deferredErr    error
}

type interactionsMessagesStream struct {
	w             http.ResponseWriter
	model         string
	upstreamModel string
	trampoline    *deferredToolTrampoline
	id            string
	status        string
	usage         object
	started       bool
	completed     bool
	hasTools      bool
	blocks        []*messageBlock
	steps         map[int]*interactionsMsgStep
}

func newInteractionsMessagesStream(w http.ResponseWriter, model, upstreamModel string, trampoline *deferredToolTrampoline) *interactionsMessagesStream {
	if upstreamModel == "" {
		upstreamModel = model
	}
	return &interactionsMessagesStream{
		w:             w,
		model:         model,
		upstreamModel: upstreamModel,
		trampoline:    trampoline,
		steps:         map[int]*interactionsMsgStep{},
	}
}

func (s *interactionsMessagesStream) isCompleted() bool { return s.completed }

func (s *interactionsMessagesStream) send(kind string, value object) error {
	return writeSSEEvent(s.w, kind, value)
}

func (s *interactionsMessagesStream) ensureStarted() error {
	if s.started {
		return nil
	}
	s.started = true
	return s.send("message_start", anthropicMessageStart(s.id, s.model, nil))
}

func (s *interactionsMessagesStream) openBlock(kind string, initial object) (*messageBlock, error) {
	if err := s.ensureStarted(); err != nil {
		return nil, err
	}
	b := &messageBlock{index: len(s.blocks), kind: kind}
	s.blocks = append(s.blocks, b)
	return b, s.send("content_block_start", object{"index": b.index, "content_block": initial})
}

func (s *interactionsMessagesStream) delta(b *messageBlock, value string) error {
	if value == "" {
		return nil
	}
	b.value.WriteString(value)
	return s.send("content_block_delta", object{"index": b.index, "delta": anthropicBlockDelta(b.kind, value)})
}

func (s *interactionsMessagesStream) closeBlock(b *messageBlock) error {
	if b == nil || b.stopped {
		return nil
	}
	b.stopped = true
	return s.send("content_block_stop", object{"index": b.index})
}

func (s *interactionsMessagesStream) event(ev object) error {
	if err := interactionsEventError(ev); err != nil {
		return err
	}
	switch text(ev["event_type"]) {
	case "interaction.created":
		if inter := obj(ev["interaction"]); inter != nil {
			if id := text(inter["id"]); id != "" && s.id == "" {
				s.id = id
			}
		}
	case "step.start":
		return s.handleStepStart(number(ev["index"]), obj(ev["step"]))
	case "step.delta":
		return s.handleStepDelta(number(ev["index"]), obj(ev["delta"]))
	case "step.stop":
		return s.handleStepStop(number(ev["index"]))
	case "interaction.completed":
		inter := obj(ev["interaction"])
		if inter == nil {
			return errors.New("interaction.completed is missing interaction payload")
		}
		if err := interactionsStatusError(inter); err != nil {
			return err
		}
		if id := text(inter["id"]); id != "" && s.id == "" {
			s.id = id
		}
		s.status = text(inter["status"])
		if u := obj(inter["usage"]); u != nil {
			s.usage = u
		}
		s.completed = true
	}
	return nil
}

func (s *interactionsMessagesStream) handleStepStart(index int, step object) error {
	if step == nil {
		return nil
	}
	kind := text(step["type"])
	st := &interactionsMsgStep{kind: kind}
	s.steps[index] = st
	switch kind {
	case "thought":
		if sig := text(step["signature"]); sig != "" {
			st.signature.WriteString(sig)
		}
		b, err := s.openBlock("thinking", object{"type": "thinking", "thinking": ""})
		if err != nil {
			return err
		}
		st.block = b
		if sum := interactionsThoughtSummary(step); sum != "" {
			st.summary.WriteString(sum)
			if err := s.delta(b, sum); err != nil {
				return err
			}
		}
	case "model_output":
		b, err := s.openBlock("text", object{"type": "text", "text": ""})
		if err != nil {
			return err
		}
		st.block = b
		if txt := interactionsModelOutputText(step); txt != "" {
			if err := s.delta(b, txt); err != nil {
				return err
			}
		}
	case "function_call":
		st.id = text(step["id"])
		if st.id == "" {
			st.id = "toolu_" + provider.RequestID()
		}
		st.name = text(step["name"])
		st.initArgs = obj(step["arguments"])
		if s.trampoline.isTrampoline(st.name) {
			st.buffered = true
			return nil
		}
		if st.name == "" {
			st.buffered = true
			return nil
		}
		b, err := s.openBlock("tool_use", object{"type": "tool_use", "id": st.id, "name": st.name, "input": object{}})
		if err != nil {
			return err
		}
		st.block = b
		s.hasTools = true
	}
	return nil
}

func (s *interactionsMessagesStream) handleStepDelta(index int, delta object) error {
	st := s.steps[index]
	if st == nil || delta == nil {
		return nil
	}
	switch text(delta["type"]) {
	case "thought_summary":
		if st.kind == "thought" && st.block != nil {
			content := obj(delta["content"])
			if text(content["type"]) == "text" {
				if txt := text(content["text"]); txt != "" {
					st.summary.WriteString(txt)
					return s.delta(st.block, txt)
				}
			}
		}
	case "thought_signature":
		if st.kind == "thought" {
			if sig := text(delta["signature"]); sig != "" {
				st.signature.WriteString(sig)
			}
		}
	case "text":
		if st.kind == "model_output" && st.block != nil {
			return s.delta(st.block, text(delta["text"]))
		}
	case "arguments_delta":
		if st.kind == "function_call" {
			chunk := text(delta["arguments"])
			if chunk == "" {
				return nil
			}
			st.args.WriteString(chunk)
			if !st.buffered && st.block != nil {
				st.streamedArgs = true
				return s.delta(st.block, chunk)
			}
		}
	}
	return nil
}

func (s *interactionsMessagesStream) handleStepStop(index int) error {
	st := s.steps[index]
	if st == nil || st.stopped {
		return nil
	}
	st.stopped = true
	switch st.kind {
	case "thought":
		if st.block == nil {
			return nil
		}
		if st.signature.Len() > 0 || st.summary.Len() > 0 {
			sig := encodeInteractionsThought(interactionsMessagesThoughtPrefix, s.upstreamModel, st.signature.String(), st.summary.String())
			if err := s.send("content_block_delta", anthropicSignatureDelta(st.block.index, sig)); err != nil {
				return err
			}
		}
		return s.closeBlock(st.block)
	case "model_output":
		return s.closeBlock(st.block)
	case "function_call":
		rawArgs := st.args.String()
		if rawArgs == "" && len(st.initArgs) > 0 {
			encoded, _ := json.Marshal(st.initArgs)
			rawArgs = string(encoded)
		}
		if st.buffered {
			if s.trampoline.isTrampoline(st.name) {
				targetName, _, targetArgsJSON, err := s.trampoline.unwrapCall(rawArgs)
				if err != nil {
					// Defer error until finish() so status="incomplete" truncations are tolerated.
					st.deferredErr = err
					return nil
				}
				b, err := s.openBlock("tool_use", object{"type": "tool_use", "id": st.id, "name": targetName, "input": object{}})
				if err != nil {
					return err
				}
				st.block = b
				s.hasTools = true
				if err := s.delta(b, targetArgsJSON); err != nil {
					return err
				}
				return s.closeBlock(b)
			}
			if st.name == "" {
				st.deferredErr = errors.New("Interactions function_call is missing its name")
				return nil
			}
			return nil
		}
		if st.block != nil {
			if !st.streamedArgs {
				if strings.TrimSpace(rawArgs) == "" {
					rawArgs = "{}"
				}
				if err := s.delta(st.block, rawArgs); err != nil {
					return err
				}
			}
			return s.closeBlock(st.block)
		}
	}
	return nil
}

func (s *interactionsMessagesStream) finish() error {
	if err := s.ensureStarted(); err != nil {
		return err
	}
	for _, idx := range orderedInts(s.steps) {
		st := s.steps[idx]
		if !st.stopped {
			if err := s.handleStepStop(idx); err != nil {
				return err
			}
		}
		if st.deferredErr != nil {
			if s.status == "incomplete" {
				continue
			}
			return st.deferredErr
		}
	}
	for _, b := range s.blocks {
		if err := s.closeBlock(b); err != nil {
			return err
		}
	}
	if err := s.send("message_delta", anthropicMessageDelta(interactionsStatusToStopReason(s.status, s.hasTools), interactionsToMessagesUsage(s.usage))); err != nil {
		return err
	}
	return s.send("message_stop", object{})
}

func (s *interactionsMessagesStream) emitCompleteMessage(message object) error {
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
			}
		}
		if err := s.closeBlock(b); err != nil {
			return err
		}
	}
	if err := s.send("message_delta", anthropicMessageDelta(message["stop_reason"], message["usage"])); err != nil {
		return err
	}
	return s.send("message_stop", object{})
}

func (s *interactionsMessagesStream) fail(err error) {
	if !s.started {
		apiError(s.w, interactionsErrorStatus(err), err.Error())
		return
	}
	_ = s.send("error", object{"error": object{"type": "api_error", "message": err.Error()}})
}
