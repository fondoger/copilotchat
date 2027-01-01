package localproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/fondoger/copilotchat/internal/provider"
)

func responsesToInteractionsRequest(body []byte, model provider.Model) ([]byte, bool, *responsesBridge, error) {
	fail := func(err error) ([]byte, bool, *responsesBridge, error) { return nil, false, nil, err }
	src, stream, _, err := prepareResponsesRequest(body, "Interactions bridge")
	if err != nil {
		return fail(err)
	}
	toolsCtx, err := normalizeResponsesTools(src, responsesToolOptions{trampoline: true, model: model})
	if err != nil {
		return fail(err)
	}
	bridge := &responsesBridge{custom: map[string]bool{}, tools: toolsCtx}
	if toolsCtx != nil {
		bridge.trampoline = toolsCtx.trampoline
		for name := range toolsCtx.deferredCustom {
			bridge.custom[name] = true
		}
	}

	dst := object{
		"model":  model.ID,
		"store":  false,
		"stream": stream,
	}

	if instructions := src["instructions"]; instructions != nil {
		s, ok := instructions.(string)
		if !ok {
			return fail(errors.New("instructions must be text"))
		}
		if s != "" {
			dst["system_instruction"] = s
		}
	}

	genConfig := object{}
	if src["max_output_tokens"] != nil {
		budget := number(src["max_output_tokens"])
		if budget <= 0 {
			return fail(errors.New("max_output_tokens must be a positive integer"))
		}
		if model.MaxOutputTokens > 0 {
			budget = min(budget, model.MaxOutputTokens)
		}
		genConfig["max_output_tokens"] = budget
	}
	copyNonReasoningSampling(genConfig, src, model)
	if format := obj(obj(src["text"])["format"]); format != nil && text(format["type"]) != "text" {
		if text(format["type"]) != "json_schema" {
			return fail(errors.New("model does not support this structured output format"))
		}
		dst["response_format"] = normalizeToolSchema(format["schema"])
		dst["response_mime_type"] = "application/json"
	}
	if effort := text(obj(src["reasoning"])["effort"]); effort != "" {
		if clamped := interactionsThinkingLevel(effort, model.ThinkingEfforts); clamped != "" {
			genConfig["thinking_level"] = clamped
			genConfig["thinking_summaries"] = "auto"
		}
	} else if model.Reasoning || len(model.ThinkingEfforts) > 0 {
		genConfig["thinking_summaries"] = "auto"
	}

	tools := []any{}
	if src["tools"] != nil && array(src["tools"]) == nil {
		return fail(errors.New("tools must be an array"))
	}
	names := map[string]bool{}
	for _, v := range array(src["tools"]) {
		tool := obj(v)
		switch kind := text(tool["type"]); kind {
		case "function", "custom":
			fn, isCustom, err := responsesToolToInteractionsFunction(tool, "", model)
			if err != nil {
				return fail(err)
			}
			name := text(fn["name"])
			if names[name] {
				return fail(fmt.Errorf("duplicate or conflicting tool name %q", name))
			}
			names[name] = true
			if isCustom {
				bridge.custom[name] = true
			}
			delete(fn, "strict")
			fn["type"] = "function"
			tools = append(tools, fn)
		case "web_search", "web_search_preview":
			continue
		default:
			return fail(fmt.Errorf("Responses tool %q is not supported by the Interactions bridge", kind))
		}
	}
	if len(tools) > 0 {
		dst["tools"] = tools
		if choice := src["tool_choice"]; choice != nil {
			mapped, err := mapResponsesInteractionsToolChoice(choice, names)
			if err != nil {
				return fail(err)
			}
			genConfig["tool_choice"] = mapped
		}
	} else if choice := src["tool_choice"]; choice != nil {
		if s, ok := choice.(string); !ok || (s != "auto" && s != "none") {
			if _, err := mapResponsesInteractionsToolChoice(choice, names); err != nil {
				return fail(err)
			}
			return fail(errors.New("tool_choice requires at least one supported tool"))
		}
	}

	input, err := responsesInputArray(src)
	if err != nil {
		return fail(err)
	}

	steps := []any{}
	inAssistantTurn := false
	turnSigned := false
	pending := map[string]bool{}
	seenCalls := map[string]bool{}
	callNames := map[string]string{}
	var deferredReminders []any

	endAssistantTurn := func() {
		inAssistantTurn = false
		turnSigned = false
	}

	registerCall := func(id, name string) error {
		if id == "" || seenCalls[id] {
			return errors.New("tool call has an empty or duplicate call ID")
		}
		seenCalls[id] = true
		pending[id] = true
		callNames[id] = name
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
				if !inAssistantTurn && len(pending) > 0 {
					return fail(errors.New("assistant turn precedes pending tool results"))
				}
				inAssistantTurn = true
				txt, err := responsesAssistantText(item["content"])
				if err != nil {
					return fail(err)
				}
				if txt != "" {
					textPart := object{"type": "text", "text": txt}
					if n := len(steps); n > 0 {
						if prev := obj(steps[n-1]); text(prev["type"]) == "model_output" {
							prev["content"] = append(array(prev["content"]), textPart)
							continue
						}
					}
					steps = append(steps, object{"type": "model_output", "content": []any{textPart}})
				}
			case "system", "developer":
				txt, err := responsesAssistantText(item["content"])
				if err != nil {
					return fail(err)
				}
				if strings.TrimSpace(txt) != "" {
					// Lift leading privileged instructions into system_instruction;
					// keep mid-conversation entries in place inside input[] so prefix caching stays stable.
					if len(steps) == 0 {
						if prev := text(dst["system_instruction"]); prev != "" {
							dst["system_instruction"] = prev + "\n\n" + txt
						} else {
							dst["system_instruction"] = txt
						}
					} else {
						part := object{"type": "text", "text": wrapSystemReminder(txt)}
						if len(pending) > 0 {
							deferredReminders = append(deferredReminders, part)
						} else {
							endAssistantTurn()
							steps = append(steps, object{"type": "user_input", "content": []any{part}})
						}
					}
				}
			case "user":
				endAssistantTurn()
				if len(pending) > 0 {
					return fail(errors.New("user message precedes pending tool results"))
				}
				parts, err := responsesToInteractionsContent(item["content"])
				if err != nil {
					return fail(err)
				}
				if len(parts) > 0 {
					steps = append(steps, object{"type": "user_input", "content": parts})
				}
			default:
				return fail(errors.New("message role must be user, assistant, system, or developer"))
			}

		case "reasoning":
			if !inAssistantTurn && len(pending) > 0 {
				return fail(errors.New("assistant reasoning precedes pending tool results"))
			}
			inAssistantTurn = true
			sig, decodedSummary, matched, err := decodeInteractionsThought(interactionsResponsesThoughtPrefix, model.ID, text(item["encrypted_content"]))
			if err != nil {
				return fail(err)
			}
			if matched && sig != "" {
				thought := object{"type": "thought", "signature": sig}
				summaryText := responsesReasoningSummaryText(item["summary"])
				if strings.TrimSpace(summaryText) == "" {
					summaryText = decodedSummary
				}
				if strings.TrimSpace(summaryText) != "" {
					thought["summary"] = []any{object{"type": "text", "text": summaryText}}
				}
				steps = append(steps, thought)
				turnSigned = true
			}

		case "function_call":
			if !inAssistantTurn && len(pending) > 0 {
				return fail(errors.New("tool call precedes pending tool results"))
			}
			inAssistantTurn = true
			id, name := text(item["call_id"]), text(item["name"])
			if id == "" || name == "" {
				return fail(errors.New("function_call needs call_id and name"))
			}
			if err := registerCall(id, name); err != nil {
				return fail(err)
			}
			args := text(item["arguments"])
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			argsObj, err := decodeObject([]byte(args))
			if err != nil {
				return fail(fmt.Errorf("function_call has invalid arguments JSON: %w", err))
			}
			if !turnSigned {
				steps = append(steps, object{"type": "thought", "signature": skipThoughtSignature})
				turnSigned = true
			}
			steps = append(steps, object{
				"type":      "function_call",
				"id":        id,
				"name":      name,
				"arguments": argsObj,
			})

		case "custom_tool_call":
			if !inAssistantTurn && len(pending) > 0 {
				return fail(errors.New("custom tool call precedes pending tool results"))
			}
			inAssistantTurn = true
			id, name := text(item["call_id"]), text(item["name"])
			if id == "" || name == "" {
				return fail(errors.New("custom tool call needs call_id and name"))
			}
			rawInput, ok := item["input"].(string)
			if !ok {
				return fail(errors.New("custom tool input must be text"))
			}
			if err := registerCall(id, name); err != nil {
				return fail(err)
			}
			if !turnSigned {
				steps = append(steps, object{"type": "thought", "signature": skipThoughtSignature})
				turnSigned = true
			}
			steps = append(steps, object{
				"type":      "function_call",
				"id":        id,
				"name":      name,
				"arguments": object{"input": rawInput},
			})

		case "function_call_output", "custom_tool_call_output":
			endAssistantTurn()
			id := text(item["call_id"])
			if !pending[id] {
				return fail(errors.New("tool output has no matching call"))
			}
			delete(pending, id)
			resultVal, err := responsesToInteractionsResult(item["output"])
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
			steps = append(steps, step)
			if len(pending) == 0 && len(deferredReminders) > 0 {
				steps = append(steps, object{"type": "user_input", "content": deferredReminders})
				deferredReminders = nil
			}

		case "web_search_call":
			continue

		default:
			return fail(fmt.Errorf("Responses input item %q is not supported by the Interactions bridge", kind))
		}
	}

	if len(steps) == 0 || len(pending) > 0 {
		return fail(errors.New("input needs a conversation with completed client tool results"))
	}
	if bridge.trampoline != nil && bridge.trampoline.forcedTool != "" {
		steps = append(steps, object{
			"type":    "user_input",
			"content": []any{object{"type": "text", "text": bridge.trampoline.forcedToolMessage(bridge.trampoline.forcedTool)}},
		})
	}
	if len(genConfig) > 0 {
		dst["generation_config"] = genConfig
	}
	dst["input"] = steps
	data, err := json.Marshal(dst)
	return data, stream, bridge, err
}

func mapResponsesInteractionsToolChoice(choice any, names map[string]bool) (any, error) {
	if s, ok := choice.(string); ok {
		switch s {
		case "auto", "none":
			return s, nil
		case "required":
			return "any", nil
		default:
			return nil, errors.New("unsupported tool_choice")
		}
	}
	c := obj(choice)
	switch kind := text(c["type"]); kind {
	case "function", "custom":
		name := text(c["name"])
		if !names[name] {
			return nil, errors.New("tool_choice names an undeclared tool")
		}
		return object{"allowed_tools": object{"mode": "any", "tools": []string{name}}}, nil
	case "web_search", "web_search_preview":
		return nil, fmt.Errorf("tool_choice %q is not supported by the Interactions bridge", kind)
	case "allowed_tools":
		mode := text(c["mode"])
		switch mode {
		case "", "auto":
			mode = "validated"
		case "required":
			mode = "any"
		default:
			return nil, errors.New("unsupported tool_choice")
		}
		allowed := []string{}
		for _, raw := range array(c["tools"]) {
			t := obj(raw)
			tk, name := text(t["type"]), text(t["name"])
			if tk == "web_search" || tk == "web_search_preview" {
				continue
			}
			if (tk != "function" && tk != "custom") || !names[name] {
				return nil, errors.New("tool_choice names an undeclared tool")
			}
			allowed = append(allowed, name)
		}
		if len(allowed) == 0 {
			return nil, errors.New("allowed_tools needs at least one tool")
		}
		return object{"allowed_tools": object{"mode": mode, "tools": allowed}}, nil
	default:
		return nil, errors.New("unsupported tool_choice")
	}
}

func responsesToolToInteractionsFunction(tool object, alias string, model provider.Model) (object, bool, error) {
	kind := text(tool["type"])
	if alias == "" {
		alias = text(tool["name"])
	}
	switch kind {
	case "function", "custom":
		if alias == "" {
			return nil, false, errors.New("tool needs a name")
		}
		fn := object{"name": alias}
		if desc := text(tool["description"]); desc != "" {
			fn["description"] = desc
		}
		if tool["strict"] == true {
			if !model.StructuredOutputs {
				return nil, false, errors.New("model does not advertise strict tool schemas")
			}
			fn["strict"] = true
		}
		if kind == "function" {
			if obj(tool["parameters"]) == nil {
				return nil, false, errors.New("function parameters must be a JSON schema object")
			}
			fn["parameters"] = normalizeToolSchema(tool["parameters"])
			return fn, false, nil
		}
		schema, desc, err := customToolSchemaAndDescription(tool)
		if err != nil {
			return nil, false, err
		}
		fn["parameters"] = schema
		if desc != "" {
			fn["description"] = desc
		}
		return fn, true, nil
	default:
		return nil, false, fmt.Errorf("Responses tool %q is not supported by the Interactions bridge", kind)
	}
}

func responsesReasoningSummaryText(value any) string {
	var parts []string
	for _, raw := range array(value) {
		if s := text(obj(raw)["text"]); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "")
}

func extractResponsesTextPart(p object) (string, bool) {
	switch text(p["type"]) {
	case "input_text", "output_text", "text":
		return text(p["text"]), true
	case "refusal":
		return text(p["refusal"]), true
	default:
		return "", false
	}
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
		s, ok := extractResponsesTextPart(p)
		if !ok {
			return "", fmt.Errorf("Responses content %q cannot be converted to Interactions text", text(p["type"]))
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "\n\n"), nil
}

func responsesToInteractionsContent(value any) ([]any, error) {
	if s, ok := value.(string); ok {
		if s == "" {
			return nil, nil
		}
		return []any{object{"type": "text", "text": s}}, nil
	}
	list := array(value)
	if list == nil {
		return nil, errors.New("content must be text or an array")
	}
	parts := make([]any, 0, len(list))
	for _, v := range list {
		p := obj(v)
		if s, ok := extractResponsesTextPart(p); ok {
			parts = append(parts, object{"type": "text", "text": s})
			continue
		}
		switch text(p["type"]) {
		case "input_image":
			u := text(p["image_url"])
			if u == "" {
				return nil, errors.New("input_image requires image_url")
			}
			block, err := interactionsMediaBlock("image", u)
			if err != nil {
				return nil, err
			}
			parts = append(parts, block)
		case "input_file":
			if fd := text(p["file_data"]); fd != "" {
				block, err := interactionsMediaBlock("document", fd)
				if err != nil {
					return nil, err
				}
				parts = append(parts, block)
				continue
			}
			if fu := text(p["file_url"]); fu != "" {
				block, err := interactionsMediaBlock("document", fu)
				if err != nil {
					return nil, err
				}
				parts = append(parts, block)
				continue
			}
			return nil, errors.New("input_file requires file_data or file_url")
		default:
			return nil, fmt.Errorf("Responses content %q cannot be converted to Interactions", text(p["type"]))
		}
	}
	return parts, nil
}

func responsesToInteractionsResult(value any) (any, error) {
	if s, ok := value.(string); ok {
		return s, nil
	}
	parts, err := responsesToInteractionsContent(value)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return "", nil
	}
	blocks := make([]object, 0, len(parts))
	for _, p := range parts {
		blocks = append(blocks, obj(p))
	}
	return interactionsTextOrBlocks(blocks), nil
}

func interactionsToolToResponseItem(id, name, rawArgs string, bridge *responsesBridge) (object, error) {
	if id == "" {
		id = "call_" + provider.RequestID()
	}
	if name == "" {
		return nil, errors.New("Interactions function_call is missing its name")
	}
	if bridge != nil && bridge.trampoline.isTrampoline(name) {
		targetName, _, targetArgsJSON, err := bridge.trampoline.unwrapCall(rawArgs)
		if err != nil {
			return nil, err
		}
		name, rawArgs = targetName, targetArgsJSON
	}
	if strings.TrimSpace(rawArgs) == "" {
		rawArgs = "{}"
	}
	if bridge != nil && bridge.custom[name] {
		parsed, err := decodeObject([]byte(rawArgs))
		if err != nil {
			return nil, fmt.Errorf("Interactions returned invalid custom tool arguments: %w", err)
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
		return nil, fmt.Errorf("Interactions returned invalid tool arguments: %w", err)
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

func interactionsReasoningResponseItem(itemID, upstreamModel, signature, summaryText string) object {
	summary := []any{}
	if summaryText != "" {
		summary = append(summary, object{"type": "summary_text", "text": summaryText})
	}
	return object{
		"type":              "reasoning",
		"id":                itemID,
		"summary":           summary,
		"encrypted_content": encodeInteractionsThought(interactionsResponsesThoughtPrefix, upstreamModel, signature, summaryText),
	}
}

func interactionsResponsesStatus(status string) (respStatus string, incomplete any) {
	if status == "incomplete" {
		return "incomplete", object{"reason": "max_output_tokens"}
	}
	return "completed", nil
}

func interactionToResponse(interaction object, model, upstreamModel string, bridge *responsesBridge) (object, error) {
	if err := interactionsStatusError(interaction); err != nil {
		return nil, err
	}
	if upstreamModel == "" {
		upstreamModel = model
	}
	respID := responsesID(interaction)
	interStatus := text(interaction["status"])
	status, incomplete := interactionsResponsesStatus(interStatus)

	output := []any{}
	msgSeq, rsSeq := 0, 0
	for _, raw := range array(interaction["steps"]) {
		step := obj(raw)
		switch text(step["type"]) {
		case "thought":
			sig := text(step["signature"])
			summary := interactionsThoughtSummary(step)
			if sig != "" || summary != "" {
				output = append(output, interactionsReasoningResponseItem(fmt.Sprintf("rs_%s_%d", respID, rsSeq), upstreamModel, sig, summary))
				rsSeq++
			}
		case "model_output":
			if s := interactionsModelOutputText(step); s != "" {
				output = append(output, object{
					"type":    "message",
					"id":      fmt.Sprintf("%s_msg_%d", respID, msgSeq),
					"role":    "assistant",
					"status":  "completed",
					"content": []any{object{"type": "output_text", "text": s, "annotations": []any{}}},
				})
				msgSeq++
			}
		case "function_call":
			rawArgs, err := interactionsFunctionArgsJSON(step["arguments"])
			if err != nil {
				if interStatus == "incomplete" {
					continue
				}
				return nil, err
			}
			item, err := interactionsToolToResponseItem(text(step["id"]), text(step["name"]), rawArgs, bridge)
			if err != nil {
				if interStatus == "incomplete" {
					continue
				}
				return nil, err
			}
			output = append(output, item)
		}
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
		"usage":              interactionsToResponsesUsage(obj(interaction["usage"])),
	}, nil
}

func writeInteractionsResponsesResponse(w http.ResponseWriter, response *http.Response, model, upstreamModel string, stream bool, bridge *responsesBridge) {
	writeInteractionsBridgeResponse(w, response, stream, writeResponsesError,
		func() interactionsBridgeStream { return newInteractionsResponsesStream(w, model, upstreamModel, bridge) },
		func(interaction object, s bool) { writeInteractionsResponseJSON(w, interaction, model, upstreamModel, s, bridge) },
	)
}

func writeInteractionsResponseJSON(w http.ResponseWriter, interaction object, model, upstreamModel string, stream bool, bridge *responsesBridge) {
	converted, err := interactionToResponse(interaction, model, upstreamModel, bridge)
	if err != nil {
		writeResponsesError(w, interactionsErrorStatus(err), err.Error())
		return
	}
	if !stream {
		writeJSON(w, converted)
		return
	}
	s := newInteractionsResponsesStream(w, model, upstreamModel, bridge)
	if err := s.emitCompleteResponse(converted); err != nil {
		s.fail(err)
	}
}

type interactionsRespStep struct {
	kind        string
	id          string
	name        string
	initArgs    object
	args        strings.Builder
	summary     strings.Builder
	signature   strings.Builder
	text        strings.Builder
	outputIndex int
	itemID      string
	streamed    bool
	deferred    bool
	stopped     bool
	deferredErr error
}

type interactionsResponsesStream struct {
	responsesEmitter
	upstreamModel string
	bridge        *responsesBridge
	status        string
	usage         object
	completed     bool
	output        []any
	msgSeq        int
	rsSeq         int
	steps         map[int]*interactionsRespStep
}

func newInteractionsResponsesStream(w http.ResponseWriter, model, upstreamModel string, bridge *responsesBridge) *interactionsResponsesStream {
	if upstreamModel == "" {
		upstreamModel = model
	}
	return &interactionsResponsesStream{
		responsesEmitter: responsesEmitter{w: w, model: model, streaming: true},
		upstreamModel:    upstreamModel,
		bridge:           bridge,
		output:           []any{},
		steps:            map[int]*interactionsRespStep{},
	}
}

func (s *interactionsResponsesStream) isCompleted() bool { return s.completed }

func (s *interactionsResponsesStream) ensureStarted() error {
	if s.started {
		return nil
	}
	s.started = true
	if s.responsesEmitter.id == "" {
		s.responsesEmitter.id = "resp_" + provider.RequestID()
	} else if !strings.HasPrefix(s.responsesEmitter.id, "resp_") {
		s.responsesEmitter.id = "resp_" + s.responsesEmitter.id
	}
	return s.emitStart()
}

func (s *interactionsResponsesStream) isDeferredTool(name string) bool {
	if s.bridge == nil {
		return false
	}
	if s.bridge.trampoline.isTrampoline(name) {
		return true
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

func (s *interactionsResponsesStream) event(ev object) error {
	if err := interactionsEventError(ev); err != nil {
		return err
	}
	switch text(ev["event_type"]) {
	case "interaction.created":
		if inter := obj(ev["interaction"]); inter != nil {
			if id := text(inter["id"]); id != "" && s.responsesEmitter.id == "" {
				s.responsesEmitter.id = id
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
		if id := text(inter["id"]); id != "" && s.responsesEmitter.id == "" {
			s.responsesEmitter.id = id
		}
		s.status = text(inter["status"])
		if u := obj(inter["usage"]); u != nil {
			s.usage = u
		}
		s.completed = true
	}
	return nil
}

func (s *interactionsResponsesStream) handleStepStart(index int, step object) error {
	if step == nil {
		return nil
	}
	kind := text(step["type"])
	st := &interactionsRespStep{kind: kind, outputIndex: -1}
	s.steps[index] = st
	switch kind {
	case "thought":
		if sig := text(step["signature"]); sig != "" {
			st.signature.WriteString(sig)
		}
		if sum := interactionsThoughtSummary(step); sum != "" {
			st.summary.WriteString(sum)
		}
	case "model_output":
		if err := s.ensureStarted(); err != nil {
			return err
		}
		st.outputIndex = len(s.output)
		st.itemID = fmt.Sprintf("%s_msg_%d", s.responsesEmitter.id, s.msgSeq)
		s.msgSeq++
		emptyPart := responsesEmptyPart(false)
		item := object{"type": "message", "id": st.itemID, "role": "assistant", "status": "in_progress", "content": []any{emptyPart}}
		s.output = append(s.output, item)
		st.streamed = true
		if err := s.send("response.output_item.added", object{"output_index": st.outputIndex, "item": item}); err != nil {
			return err
		}
		if err := s.send("response.content_part.added", object{"item_id": st.itemID, "output_index": st.outputIndex, "content_index": 0, "part": emptyPart}); err != nil {
			return err
		}
		if txt := interactionsModelOutputText(step); txt != "" {
			st.text.WriteString(txt)
			if err := s.send("response.output_text.delta", object{"item_id": st.itemID, "output_index": st.outputIndex, "content_index": 0, "delta": txt}); err != nil {
				return err
			}
		}
	case "function_call":
		st.id = text(step["id"])
		if st.id == "" {
			st.id = "call_" + provider.RequestID()
		}
		st.name = text(step["name"])
		st.initArgs = obj(step["arguments"])
		if st.name == "" || s.isDeferredTool(st.name) {
			st.deferred = true
			return nil
		}
		if err := s.ensureStarted(); err != nil {
			return err
		}
		st.itemID = "fc_" + st.id
		st.outputIndex = len(s.output)
		item, err := s.bridge.restoreToolItem(object{
			"type": "function_call", "id": st.itemID, "call_id": st.id,
			"name": st.name, "arguments": "", "status": "in_progress",
		})
		if err != nil {
			return err
		}
		s.output = append(s.output, item)
		st.streamed = true
		return s.send("response.output_item.added", object{"output_index": st.outputIndex, "item": item})
	}
	return nil
}

func (s *interactionsResponsesStream) handleStepDelta(index int, delta object) error {
	st := s.steps[index]
	if st == nil || delta == nil {
		return nil
	}
	switch text(delta["type"]) {
	case "thought_summary":
		if st.kind == "thought" {
			content := obj(delta["content"])
			if text(content["type"]) == "text" {
				st.summary.WriteString(text(content["text"]))
			}
		}
	case "thought_signature":
		if st.kind == "thought" {
			st.signature.WriteString(text(delta["signature"]))
		}
	case "text":
		if st.kind == "model_output" && st.streamed {
			chunk := text(delta["text"])
			if chunk == "" {
				return nil
			}
			st.text.WriteString(chunk)
			return s.send("response.output_text.delta", object{"item_id": st.itemID, "output_index": st.outputIndex, "content_index": 0, "delta": chunk})
		}
	case "arguments_delta":
		if st.kind == "function_call" {
			chunk := text(delta["arguments"])
			if chunk == "" {
				return nil
			}
			st.args.WriteString(chunk)
			if st.streamed {
				return s.send("response.function_call_arguments.delta", object{"item_id": st.itemID, "output_index": st.outputIndex, "delta": chunk})
			}
		}
	}
	return nil
}

func (s *interactionsResponsesStream) handleStepStop(index int) error {
	st := s.steps[index]
	if st == nil || st.stopped {
		return nil
	}
	st.stopped = true
	switch st.kind {
	case "thought":
		if st.signature.Len() == 0 && st.summary.Len() == 0 {
			return nil
		}
		if err := s.ensureStarted(); err != nil {
			return err
		}
		item := interactionsReasoningResponseItem(fmt.Sprintf("rs_%s_%d", s.responsesEmitter.id, s.rsSeq), s.upstreamModel, st.signature.String(), st.summary.String())
		s.rsSeq++
		outIdx := len(s.output)
		s.output = append(s.output, item)
		return s.emitOutputItem(outIdx, item)
	case "model_output":
		if !st.streamed {
			return nil
		}
		full := st.text.String()
		part := object{"type": "output_text", "text": full, "annotations": []any{}}
		if err := s.emitMessagePartClose(st.outputIndex, st.itemID, part, ""); err != nil {
			return err
		}
		item := object{"type": "message", "id": st.itemID, "role": "assistant", "status": "completed", "content": []any{part}}
		s.output[st.outputIndex] = item
		return s.send("response.output_item.done", object{"output_index": st.outputIndex, "item": item})
	case "function_call":
		rawArgs := st.args.String()
		if rawArgs == "" && len(st.initArgs) > 0 {
			encoded, _ := json.Marshal(st.initArgs)
			rawArgs = string(encoded)
		}
		item, err := interactionsToolToResponseItem(st.id, st.name, rawArgs, s.bridge)
		if err != nil {
			// Defer error until finish() so status="incomplete" truncations are tolerated.
			st.deferredErr = err
			return nil
		}
		if st.streamed {
			if err := s.send("response.function_call_arguments.done", object{"item_id": st.itemID, "output_index": st.outputIndex, "arguments": text(item["arguments"])}); err != nil {
				return err
			}
			s.output[st.outputIndex] = item
			return s.send("response.output_item.done", object{"output_index": st.outputIndex, "item": item})
		}
		if err := s.ensureStarted(); err != nil {
			return err
		}
		outIdx := len(s.output)
		s.output = append(s.output, item)
		return s.emitOutputItem(outIdx, item)
	}
	return nil
}

func (s *interactionsResponsesStream) finish() error {
	if err := s.ensureStarted(); err != nil {
		return err
	}
	status, incomplete := interactionsResponsesStatus(s.status)
	for _, idx := range orderedInts(s.steps) {
		st := s.steps[idx]
		if !st.stopped {
			if err := s.handleStepStop(idx); err != nil {
				return err
			}
		}
		if st.deferredErr != nil {
			if s.status == "incomplete" {
				if st.streamed && st.kind == "function_call" {
					partial := st.args.String()
					if err := s.send("response.function_call_arguments.done", object{"item_id": st.itemID, "output_index": st.outputIndex, "arguments": partial}); err != nil {
						return err
					}
					incItem := obj(s.output[st.outputIndex])
					incItem["arguments"], incItem["status"] = partial, "incomplete"
					if err := s.send("response.output_item.done", object{"output_index": st.outputIndex, "item": incItem}); err != nil {
						return err
					}
				}
				continue
			}
			return st.deferredErr
		}
	}
	response := object{
		"id":                 s.responsesEmitter.id,
		"object":             "response",
		"created_at":         0,
		"model":              s.model,
		"status":             status,
		"output":             s.output,
		"error":              nil,
		"incomplete_details": incomplete,
		"usage":              interactionsToResponsesUsage(s.usage),
	}
	return s.send("response."+status, object{"response": response})
}

func (s *interactionsResponsesStream) emitCompleteResponse(response object) error {
	s.responsesEmitter.id = text(response["id"])
	if err := s.ensureStarted(); err != nil {
		return err
	}
	for i, v := range array(response["output"]) {
		if err := s.emitOutputItem(i, obj(v)); err != nil {
			return err
		}
	}
	return s.send("response."+text(response["status"]), object{"response": response})
}

func (s *interactionsResponsesStream) fail(err error) {
	if !s.started {
		writeResponsesError(s.w, interactionsErrorStatus(err), err.Error())
		return
	}
	_ = s.send("error", object{"error": object{"type": "api_error", "message": err.Error(), "code": nil, "param": nil}})
}
