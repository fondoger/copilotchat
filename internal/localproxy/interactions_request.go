package localproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/fondoger/copilotchat/internal/provider"
)

const (
	interactionsLabel         = "Interactions bridge"
	interactionsSkipSignature = "skip_thought_signature_validator"
)

// interactionsTools holds the per-request client-side tool identities. The
// signatures, steps, and discovered schemas themselves travel in client history.
type interactionsTools struct {
	deferred *deferredToolAdapter
	search   *toolSearchContext
	custom   map[string]bool
	allowed  map[string]bool
	serial   bool
	scope    string
}

func (t *interactionsTools) restoreCall(name, rawArgs string, args object) (string, string, object, error) {
	if name == "" {
		return "", "", nil, errors.New("Interactions function call is missing its name")
	}
	if args == nil {
		args = object{}
	}
	if t != nil && t.deferred.isInvocation(name) {
		if rawArgs == "" {
			encoded, err := json.Marshal(args)
			if err != nil {
				return "", "", nil, err
			}
			rawArgs = string(encoded)
		}
		var err error
		name, args, rawArgs, err = t.deferred.unwrapCall(rawArgs)
		if err != nil {
			return "", "", nil, err
		}
		if !t.deferred.deferred[name] {
			return "", "", nil, fmt.Errorf("Interactions invoked unavailable deferred tool %q", name)
		}
	}
	if t != nil && t.allowed != nil && !t.allowed[name] {
		return "", "", nil, fmt.Errorf("Interactions invoked tool %q outside tool_choice", name)
	}
	return name, rawArgs, args, nil
}

func (t *interactionsTools) messagesCall(id, name string, args object) (object, error) {
	name, _, args, err := t.restoreCall(name, "", args)
	if err != nil {
		return nil, err
	}
	return object{"type": "tool_use", "id": id, "name": name, "input": args}, nil
}

func (t *interactionsTools) responsesCall(id, name, rawArgs string, args object) (object, error) {
	name, rawArgs, args, err := t.restoreCall(name, rawArgs, args)
	if err != nil {
		return nil, err
	}
	var item object
	if t != nil && t.custom[name] {
		input, ok := args["input"].(string)
		if !ok || len(args) != 1 {
			return nil, errors.New("custom tool arguments must contain only a string input")
		}
		item = object{"type": "custom_tool_call", "id": "ctc_" + id, "call_id": id, "name": name, "input": input, "status": "completed"}
	} else {
		if rawArgs == "" {
			encoded, err := json.Marshal(args)
			if err != nil {
				return nil, err
			}
			rawArgs = string(encoded)
		}
		item = object{"type": "function_call", "id": "fc_" + id, "call_id": id, "name": name, "arguments": rawArgs, "status": "completed"}
	}
	if t != nil {
		if err := t.search.restoreOutputItem(item); err != nil {
			return nil, err
		}
	}
	return item, nil
}

// Interactions input is a flat sequence of steps. A signed thought covers the
// function calls of that assistant turn; the upstream explicitly allows a
// sentinel for unsigned (e.g. cross-model) history.
type interactionsHistory struct {
	steps   []any
	pending map[string]string
	seen    map[string]bool
	signed  bool
	scope   string
}

func newInteractionsHistory(scope string) *interactionsHistory {
	return &interactionsHistory{steps: []any{}, pending: map[string]string{}, seen: map[string]bool{}, scope: scope}
}

func (h *interactionsHistory) content(kind string, parts []any) {
	if len(parts) != 0 {
		h.steps = append(h.steps, object{"type": kind, "content": parts})
	}
}

// Copilot's stateless endpoint has been verified with a single top-level
// system_instruction. Fold privileged instructions into it in transcript order
// without lowering their priority to user input. A new instruction changes the
// cached prefix; ordinary turns and tool discovery leave it intact.
func appendInteractionsInstruction(dst object, s string) {
	if s != "" {
		if previous := text(dst["system_instruction"]); previous != "" {
			s = previous + "\n\n" + s
		}
		dst["system_instruction"] = s
	}
}

func (h *interactionsHistory) thought(model, encoded string, summary []any) error {
	sig, matched, err := decodeInteractionsSignature(model, h.scope, encoded)
	if err != nil {
		return err
	}
	if matched && sig != "" {
		step := object{"type": "thought", "signature": sig}
		if len(summary) != 0 {
			step["summary"] = summary
		}
		h.steps = append(h.steps, step)
		h.signed = true
	}
	return nil
}

func (h *interactionsHistory) call(id, name string, args object) error {
	if id == "" || name == "" || h.seen[id] {
		return errors.New("tool call needs a name and a unique call ID")
	}
	if !h.signed {
		h.steps = append(h.steps, object{"type": "thought", "signature": interactionsSkipSignature})
		h.signed = true
	}
	h.pending[id], h.seen[id] = name, true
	h.steps = append(h.steps, object{"type": "function_call", "id": id, "name": name, "arguments": args})
	return nil
}

func (h *interactionsHistory) result(id string, result any, isError bool) error {
	name := h.pending[id]
	if name == "" {
		return fmt.Errorf("tool result %q has no matching call", id)
	}
	delete(h.pending, id)
	h.signed = false
	step := object{"type": "function_result", "call_id": id, "name": name, "result": result}
	if isError {
		step["is_error"] = true
	}
	h.steps = append(h.steps, step)
	return nil
}

func (h *interactionsHistory) requireResults() error {
	if len(h.pending) != 0 {
		return errors.New("conversation has pending client tool results")
	}
	return nil
}

func newInteractionsRequest(model string, stream bool) (object, object) {
	config := object{"thinking_summaries": "auto"}
	dst := object{"model": model, "store": false, "stream": stream, "generation_config": config}
	return dst, config
}

func interactionsGeneration(src, config object, model provider.Model, budgetKey, effort string) error {
	if src[budgetKey] != nil {
		n := number(src[budgetKey])
		if n <= 0 {
			return fmt.Errorf("%s must be a positive integer", budgetKey)
		}
		if model.MaxOutputTokens > 0 {
			n = min(n, model.MaxOutputTokens)
		}
		config["max_output_tokens"] = n
	}
	for _, key := range []string{"temperature", "top_p", "stop_sequences"} {
		if value := src[key]; value != nil {
			config[key] = value
		}
	}
	// The Copilot adapter accepts these Gemini levels. In particular, none and
	// minimal cannot disable thinking on Gemini 4 Neon.
	var levels []string
	for _, level := range model.ThinkingEfforts {
		switch level {
		case "low", "medium", "high", "xhigh":
			levels = append(levels, level)
		}
	}
	if effort == "none" || effort == "minimal" {
		// Use the lowest advertised level when a client requests less thinking
		// than Gemini can provide.
		for _, level := range []string{"low", "medium", "high", "xhigh"} {
			if slices.Contains(levels, level) {
				effort = level
				break
			}
		}
	}
	if mapped := supportedEffort(effort, levels); mapped != "" {
		config["thinking_level"] = mapped
	}
	return nil
}

func interactionsStructuredOutput(dst object, schema any) error {
	if obj(schema) == nil {
		return errors.New("structured output schema must be an object")
	}
	dst["response_format"] = object{"type": "text", "mime_type": "application/json", "schema": schema}
	return nil
}

// allowedChoice lowers native and deferred names together. A deferred adapter
// shares one native function across targets, so keep the client restriction for
// output validation and supply the target constraint at the current turn.
func (t *interactionsTools) allowedChoice(names []string, mode string, direct map[string]bool, dst object) (object, error) {
	if len(names) == 0 {
		return nil, errors.New("tool_choice needs at least one tool")
	}
	t.allowed = map[string]bool{}
	seen := map[string]bool{}
	native, deferred := []string{}, []string{}
	for _, name := range names {
		if t.allowed[name] {
			continue
		}
		t.allowed[name] = true
		wire := name
		if !direct[name] {
			if t.deferred == nil || !t.deferred.deferred[name] {
				return nil, fmt.Errorf("tool_choice names unavailable tool %q", name)
			}
			wire = t.deferred.name
			deferred = append(deferred, name)
		}
		if !seen[wire] {
			seen[wire] = true
			native = append(native, wire)
		}
	}
	if t.deferred != nil && len(deferred) > 0 {
		constraint := fmt.Sprintf("If you invoke %q, the permitted target tools are: %q.", t.deferred.name, deferred)
		if len(names) == 1 && mode == "any" {
			t.deferred.forcedTool = deferred[0]
			constraint = t.deferred.forcedToolMessage(deferred[0])
		}
		appendInteractionsInstruction(dst, constraint)
	}
	return object{"allowed_tools": object{"mode": mode, "tools": native}}, nil
}

func interactionsSerialTools(dst object) {
	// Interactions has no parallel_tool_calls field. Keep the directive in a
	// stable position so appending another turn does not replace a cached step.
	const rule = "Make at most one tool call per response. Wait for the tool result before making another call."
	appendInteractionsInstruction(dst, rule)
}

func interactionsMessagesTool(tool object, model provider.Model, inline bool) (object, error) {
	if tool["allowed_callers"] != nil {
		return nil, errors.New("tool allowed_callers is not supported by the Interactions bridge")
	}
	// Inline schemas describe arguments to the model; they are not native strict declarations.
	name, strict, err := validateMessagesFunctionTool(tool, inline || model.StructuredOutputs, interactionsLabel)
	if err != nil {
		return nil, err
	}
	if tool["input_schema"] != nil && obj(tool["input_schema"]) == nil {
		return nil, errors.New("tool input_schema must be a JSON schema object")
	}
	fn := object{"type": "function", "name": name, "parameters": normalizeFunctionSchema(tool["input_schema"])}
	if inline && strict {
		fn["strict"] = true
	}
	if desc := text(tool["description"]); desc != "" {
		fn["description"] = desc
	}
	return fn, nil
}

func interactionsResponsesTool(tool object, alias string, model provider.Model) (object, bool, error) {
	if alias == "" {
		alias = text(tool["name"])
	}
	if alias == "" {
		return nil, false, errors.New("tool name is required")
	}
	if tool["strict"] == true && !model.StructuredOutputs {
		return nil, false, errors.New("model does not advertise strict tool schemas")
	}
	var schema object
	desc := text(tool["description"])
	kind := text(tool["type"])
	switch kind {
	case "function":
		if obj(tool["parameters"]) == nil {
			return nil, false, errors.New("function parameters must be a JSON schema object")
		}
		schema = normalizeFunctionSchema(tool["parameters"])
	case "custom":
		var err error
		schema, desc, err = customToolSchemaAndDescription(tool)
		if err != nil {
			return nil, false, err
		}
	default:
		return nil, false, fmt.Errorf("Responses tool %q is not supported by the Interactions bridge", kind)
	}
	fn := object{"type": "function", "name": alias, "parameters": schema}
	if desc != "" {
		fn["description"] = desc
	}
	return fn, kind == "custom", nil
}

func messagesToInteractionsRequest(body []byte, model provider.Model) ([]byte, bool, *interactionsTools, error) {
	fail := func(err error) ([]byte, bool, *interactionsTools, error) { return nil, false, nil, err }
	src, stream, _, err := prepareMessagesRequest(body, false)
	if err != nil {
		return fail(err)
	}
	dst, config := newInteractionsRequest(model.ID, stream)
	if err := interactionsGeneration(src, config, model, "max_tokens", responseEffort(src, model)); err != nil {
		return fail(err)
	}
	if schema, ok := messagesJSONSchema(src); ok {
		if err := interactionsStructuredOutput(dst, schema); err != nil {
			return fail(err)
		}
	}
	if src["tools"] != nil && array(src["tools"]) == nil {
		return fail(errors.New("tools must be an array"))
	}
	definitions, direct := map[string]object{}, map[string]bool{}
	tools := []any{}
	useDeferred := false
	for _, value := range array(src["tools"]) {
		tool := obj(value)
		if raw, exists := tool["defer_loading"]; exists {
			if _, ok := raw.(bool); !ok {
				return fail(errors.New("tool defer_loading must be a boolean"))
			}
		}
		if text(tool["name"]) == "DeferredToolPlaceholder" {
			useDeferred = true
			continue
		}
		fn, err := interactionsMessagesTool(tool, model, tool["defer_loading"] == true)
		if err != nil {
			return fail(err)
		}
		name := text(fn["name"])
		if definitions[name] != nil {
			return fail(fmt.Errorf("duplicate tool name %q", name))
		}
		definitions[name] = fn
		if tool["defer_loading"] == true {
			useDeferred = true
		} else {
			direct[name] = true
			tools = append(tools, fn)
		}
		useDeferred = useDeferred || isClientToolSearchDefinition(tool)
	}
	for _, value := range array(src["messages"]) {
		message := obj(value)
		if message["role"] == "system" {
			for _, value := range array(message["content"]) {
				useDeferred = useDeferred || obj(value)["type"] == "tool_addition"
			}
		}
	}
	state := &interactionsTools{}
	if useDeferred {
		state.deferred = newDeferredToolAdapter(direct)
		tools = append(tools, state.deferred.toolDefinition())
	}
	if len(tools) != 0 {
		dst["tools"] = tools
	}

	state.scope = interactionsReplayScope(tools)
	h := newInteractionsHistory(state.scope)
	if src["system"] != nil {
		s, err := systemText(src["system"])
		if err != nil {
			return fail(err)
		}
		appendInteractionsInstruction(dst, s)
	}
	type callSpec struct{ name, schema string }
	specs := map[string]callSpec{}
	for i, value := range array(src["messages"]) {
		role, blocks, err := normalizeMessageBlocks(obj(value), i)
		if err != nil {
			return fail(err)
		}
		switch role {
		case "system", "developer":
			var parts []string
			for _, value := range blocks {
				b := obj(value)
				switch b["type"] {
				case "text":
					if s := text(b["text"]); s != "" {
						parts = append(parts, s)
					}
				case "tool_addition":
					if role != "system" {
						return fail(fmt.Errorf("messages[%d]: tool_addition requires system role", i))
					}
					definition, err := extractToolAddition(b, interactionsLabel)
					if err != nil {
						return fail(err)
					}
					fn, err := interactionsMessagesTool(definition, model, true)
					if err != nil {
						return fail(err)
					}
					name := text(fn["name"])
					if definitions[name] != nil {
						return fail(fmt.Errorf("duplicate tool name %q in tool_addition", name))
					}
					definitions[name], state.deferred.deferred[name] = fn, true
					inline, err := state.deferred.formatInlineTool(fn, "", "")
					if err != nil {
						return fail(err)
					}
					// The tool schema is discovery metadata. Keep it at the point
					// of discovery so it does not rewrite the cached system prefix.
					h.content("user_input", []any{interactionsText(inline)})
				default:
					return fail(fmt.Errorf("messages[%d]: unsupported %s content %q", i, role, text(b["type"])))
				}
			}
			appendInteractionsInstruction(dst, strings.Join(parts, "\n\n"))

		case "assistant":
			if err := h.requireResults(); err != nil {
				return fail(err)
			}
			h.signed = false
			var parts []any
			flush := func() { h.content("model_output", parts); parts = nil }
			for _, value := range blocks {
				b := obj(value)
				switch b["type"] {
				case "text":
					if s := text(b["text"]); s != "" {
						parts = append(parts, interactionsText(s))
					}
				case "thinking", "redacted_thinking":
					flush()
					var summary []any
					if s := text(b["thinking"]); s != "" {
						summary = []any{interactionsText(s)}
					}
					if err := h.thought(model.ID, text(b["signature"]), summary); err != nil {
						return fail(err)
					}
				case "tool_use":
					flush()
					id, name := text(b["id"]), text(b["name"])
					args := obj(b["input"])
					if args == nil {
						if b["input"] != nil {
							return fail(errors.New("tool_use input must be a JSON object"))
						}
						args = object{}
					}
					if state.deferred.shouldWrapHistoryCall(name) {
						specs[id] = callSpec{name, state.deferred.expanded[name]}
						args = object{"name": name, "arguments": args}
						name = state.deferred.name
					}
					if err := h.call(id, name, args); err != nil {
						return fail(err)
					}
				default:
					return fail(fmt.Errorf("unsupported Messages assistant content %q", text(b["type"])))
				}
			}
			flush()

		case "user":
			h.signed = false
			var parts []any
			flush := func() { h.content("user_input", parts); parts = nil }
			reminded := map[callSpec]bool{}
			for _, value := range blocks {
				b := obj(value)
				if b["type"] != "tool_result" {
					part, err := interactionsMessagesContent(b)
					if err != nil {
						return fail(err)
					}
					parts = append(parts, part)
					continue
				}
				flush()
				id, isError := text(b["tool_use_id"]), b["is_error"] == true
				var reminder string
				if spec := specs[id]; isError && !reminded[spec] {
					reminder = state.deferred.formatErrorSchemaReminder(spec.name, spec.schema)
					reminded[spec] = true
				}
				delete(specs, id)
				content, err := interactionsMessagesResult(b["content"], reminder, definitions, direct, state.deferred)
				if err != nil {
					return fail(err)
				}
				if err := h.result(id, content, isError); err != nil {
					return fail(err)
				}
			}
			flush()
		}
	}
	if err := h.requireResults(); err != nil {
		return fail(err)
	}
	if len(h.steps) == 0 {
		return fail(errors.New("messages must contain at least one conversation step"))
	}
	if choice := obj(src["tool_choice"]); choice != nil && len(tools) != 0 {
		switch choice["type"] {
		case "auto", "none":
			config["tool_choice"] = choice["type"]
		case "any":
			config["tool_choice"] = "any"
		case "tool":
			mapped, err := state.allowedChoice([]string{text(choice["name"])}, "any", direct, dst)
			if err != nil {
				return fail(err)
			}
			config["tool_choice"] = mapped
		default:
			return fail(errors.New("unsupported tool_choice"))
		}
		if choice["disable_parallel_tool_use"] == true && choice["type"] != "none" {
			state.serial = true
			interactionsSerialTools(dst)
		}
	}
	dst["input"] = h.steps
	encoded, err := json.Marshal(dst)
	return encoded, stream, state, err
}

func responsesToInteractionsRequest(body []byte, model provider.Model) ([]byte, bool, *interactionsTools, error) {
	fail := func(err error) ([]byte, bool, *interactionsTools, error) { return nil, false, nil, err }
	src, stream, _, bridge, err := prepareResponsesRequest(body, interactionsLabel, toolSearchOptions{deferred: true, model: model})
	if err != nil {
		return fail(err)
	}
	state := &interactionsTools{search: bridge.tools, custom: map[string]bool{}}
	if state.search != nil {
		state.deferred = state.search.deferred
		for name := range state.search.deferredCustom {
			state.custom[name] = true
		}
	}
	dst, config := newInteractionsRequest(model.ID, stream)
	if err := interactionsGeneration(src, config, model, "max_output_tokens", text(obj(src["reasoning"])["effort"])); err != nil {
		return fail(err)
	}
	if format := obj(obj(src["text"])["format"]); format != nil && format["type"] != "text" {
		if format["type"] != "json_schema" {
			return fail(errors.New("unsupported structured output format"))
		}
		if err := interactionsStructuredOutput(dst, format["schema"]); err != nil {
			return fail(err)
		}
	}
	if src["tools"] != nil && array(src["tools"]) == nil {
		return fail(errors.New("tools must be an array"))
	}
	tools, direct := []any{}, map[string]bool{}
	for _, v := range array(src["tools"]) {
		tool := obj(v)
		name := text(tool["name"])
		if state.deferred.isInvocation(name) {
			tools = append(tools, tool)
			continue
		}
		fn, custom, err := interactionsResponsesTool(tool, "", model)
		if err != nil {
			return fail(err)
		}
		if direct[name] {
			return fail(fmt.Errorf("duplicate or conflicting tool name %q", name))
		}
		direct[name] = true
		if custom {
			state.custom[name] = true
		}
		tools = append(tools, fn)
	}
	if len(tools) != 0 {
		dst["tools"] = tools
	}

	state.scope = interactionsReplayScope(tools)
	h := newInteractionsHistory(state.scope)
	if value := src["instructions"]; value != nil {
		s, ok := value.(string)
		if !ok {
			return fail(errors.New("instructions must be text"))
		}
		appendInteractionsInstruction(dst, s)
	}
	input, err := responsesInputArray(src)
	if err != nil {
		return fail(err)
	}
	resolving := false
	for _, value := range input {
		item := obj(value)
		kind := text(item["type"])
		if resolving && kind != "function_call_output" && kind != "custom_tool_call_output" {
			if err := h.requireResults(); err != nil {
				return fail(err)
			}
			resolving = false
		}
		switch kind {
		case "", "message":
			role := text(item["role"])
			parts, err := interactionsResponsesContent(item["content"], role != "user")
			if err != nil {
				return fail(err)
			}
			switch role {
			case "system", "developer":
				var partsText []string
				for _, part := range parts {
					partsText = append(partsText, text(obj(part)["text"]))
				}
				appendInteractionsInstruction(dst, strings.Join(partsText, "\n\n"))
			case "user":
				if err := h.requireResults(); err != nil {
					return fail(err)
				}
				h.signed = false
				h.content("user_input", parts)
			case "assistant":
				h.content("model_output", parts)
			default:
				return fail(errors.New("message role must be user, assistant, system, or developer"))
			}

		case "reasoning":
			var summary []any
			for _, part := range array(item["summary"]) {
				if s := text(obj(part)["text"]); s != "" {
					summary = append(summary, interactionsText(s))
				}
			}
			if err := h.thought(model.ID, text(item["encrypted_content"]), summary); err != nil {
				return fail(err)
			}

		case "function_call", "custom_tool_call":
			var args object
			if kind == "custom_tool_call" {
				input, ok := item["input"].(string)
				if !ok {
					return fail(errors.New("custom tool input must be text"))
				}
				args = object{"input": input}
			} else {
				raw, ok := item["arguments"].(string)
				if !ok && item["arguments"] != nil {
					return fail(errors.New("function_call arguments must be JSON text"))
				}
				if strings.TrimSpace(raw) == "" {
					raw = "{}"
				}
				args, err = decodeObject([]byte(raw))
				if err != nil {
					return fail(fmt.Errorf("function_call has invalid arguments JSON: %w", err))
				}
			}
			if err := h.call(text(item["call_id"]), text(item["name"]), args); err != nil {
				return fail(err)
			}

		case "function_call_output", "custom_tool_call_output":
			resolving = true
			content, err := interactionsResponsesContent(item["output"], false)
			if err != nil {
				return fail(err)
			}
			if err := h.result(text(item["call_id"]), interactionsResultValue(content), false); err != nil {
				return fail(err)
			}
		default:
			return fail(fmt.Errorf("unsupported Responses input item %q", kind))
		}
	}
	if err := h.requireResults(); err != nil {
		return fail(err)
	}
	if len(h.steps) == 0 {
		return fail(errors.New("input needs at least one conversation step"))
	}
	if len(tools) != 0 {
		if err := interactionsResponsesChoice(src["tool_choice"], config, direct, state, dst); err != nil {
			return fail(err)
		}
		if src["parallel_tool_calls"] == false && config["tool_choice"] != "none" {
			state.serial = true
			interactionsSerialTools(dst)
		}
	}
	dst["input"] = h.steps
	encoded, err := json.Marshal(dst)
	return encoded, stream, state, err
}

func interactionsResponsesChoice(choice any, config object, direct map[string]bool, state *interactionsTools, dst object) error {
	if choice == nil {
		return nil
	}
	switch choice {
	case "auto", "none":
		config["tool_choice"] = choice
		return nil
	case "required":
		config["tool_choice"] = "any"
		return nil
	}
	c := obj(choice)
	name := func(c object) (string, error) {
		if c["type"] != "function" && c["type"] != "custom" {
			return "", errors.New("unsupported tool_choice")
		}
		return text(c["name"]), nil
	}
	mode, names := "any", []string{}
	if c["type"] == "allowed_tools" {
		switch c["mode"] {
		case "auto":
			mode = "validated"
		case "required":
		default:
			return errors.New("unsupported allowed_tools mode")
		}
		for _, v := range array(c["tools"]) {
			n, err := name(obj(v))
			if err != nil {
				return err
			}
			names = append(names, n)
		}
	} else {
		n, err := name(c)
		if err != nil {
			return err
		}
		names = append(names, n)
	}
	mapped, err := state.allowedChoice(names, mode, direct, dst)
	if err == nil {
		config["tool_choice"] = mapped
	}
	return err
}

func interactionsText(s string) object { return object{"type": "text", "text": s} }

func interactionsMessagesContent(b object) (object, error) {
	kind := text(b["type"])
	switch kind {
	case "text":
		return interactionsText(text(b["text"])), nil
	case "image", "document":
		source := obj(b["source"])
		switch source["type"] {
		case "text":
			if kind == "document" {
				return interactionsText(text(source["data"])), nil
			}
		case "base64":
			return interactionsInlineMedia(kind, text(source["media_type"]), text(source["data"]))
		case "url":
			return interactionsMediaURL(kind, text(source["url"]))
		}
		return nil, fmt.Errorf("unsupported %s source", kind)
	default:
		return nil, fmt.Errorf("unsupported Messages content %q", kind)
	}
}

func interactionsMessagesResult(value any, reminder string, definitions map[string]object, direct map[string]bool, deferred *deferredToolAdapter) (any, error) {
	if s, ok := value.(string); ok {
		if reminder != "" {
			if s != "" {
				s += "\n\n"
			}
			s += reminder
		}
		return s, nil
	}
	if value != nil && array(value) == nil {
		return nil, errors.New("tool_result content must be text or an array")
	}
	var parts []any
	for _, v := range array(value) {
		b := obj(v)
		if b["type"] == "tool_reference" {
			name := text(b["tool_name"])
			fn := definitions[name]
			if fn == nil {
				return nil, fmt.Errorf("unknown tool reference %q", name)
			}
			s := "Loaded tool: " + name
			if !direct[name] && deferred != nil {
				var err error
				deferred.deferred[name] = true
				s, err = deferred.formatInlineTool(fn, "", "")
				if err != nil {
					return nil, err
				}
			}
			parts = append(parts, interactionsText(s))
			continue
		}
		part, err := interactionsMessagesContent(b)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	if reminder != "" {
		parts = append(parts, interactionsText(reminder))
	}
	return interactionsResultValue(parts), nil
}

func interactionsResponsesContent(value any, textOnly bool) ([]any, error) {
	if s, ok := value.(string); ok {
		return []any{interactionsText(s)}, nil
	}
	if array(value) == nil {
		return nil, errors.New("content must be text or an array")
	}
	parts := []any{}
	for _, v := range array(value) {
		p := obj(v)
		kind := text(p["type"])
		var part object
		var err error
		switch kind {
		case "input_text", "output_text", "text":
			part = interactionsText(text(p["text"]))
		case "refusal":
			part = interactionsText(text(p["refusal"]))
		case "input_image":
			part, err = interactionsMediaURL("image", text(p["image_url"]))
		case "input_file":
			if u := text(p["file_url"]); u != "" {
				part, err = interactionsMediaURL("document", u)
			} else if data := text(p["file_data"]); data != "" {
				if strings.HasPrefix(data, "data:") {
					part, err = interactionsMediaURL("document", data)
				} else {
					mime := ""
					if strings.EqualFold(path.Ext(text(p["filename"])), ".pdf") {
						mime = "application/pdf"
					}
					part, err = interactionsInlineMedia("document", mime, data)
				}
			} else {
				err = errors.New("input_file requires file_data or file_url; file_id is not supported")
			}
		default:
			err = fmt.Errorf("unsupported Responses content %q", kind)
		}
		if err != nil {
			return nil, err
		}
		if textOnly && part["type"] != "text" {
			return nil, fmt.Errorf("only text can be used in assistant or instruction messages, got %q", kind)
		}
		parts = append(parts, part)
	}
	return parts, nil
}

func interactionsMediaURL(kind, url string) (object, error) {
	if url == "" {
		return nil, fmt.Errorf("%s requires a URL or base64 data", kind)
	}
	if u, ok := strings.CutPrefix(url, "data:"); ok {
		mime, payload, ok := strings.Cut(u, ";base64,")
		if !ok {
			return nil, fmt.Errorf("%s data URI must contain base64 data", kind)
		}
		return interactionsInlineMedia(kind, mime, payload)
	}
	return object{"type": kind, "uri": url}, nil
}

func interactionsInlineMedia(kind, mime, data string) (object, error) {
	if data == "" || mime == "" {
		return nil, fmt.Errorf("%s base64 source requires data and a MIME type", kind)
	}
	return object{"type": kind, "mime_type": mime, "data": data}, nil
}

func interactionsResultValue(parts []any) any {
	if len(parts) == 0 {
		return ""
	}
	if len(parts) == 1 && obj(parts[0])["type"] == "text" {
		return text(obj(parts[0])["text"])
	}
	return parts
}
