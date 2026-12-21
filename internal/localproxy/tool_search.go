package localproxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/fondoger/copilotchat/internal/provider"
)

func usesNativeToolSearch(modelID string) bool {
	lower := strings.ToLower(modelID)
	return strings.Contains(lower, "gpt") &&
		!strings.Contains(lower, "gpt-3") &&
		!strings.Contains(lower, "gpt-4") &&
		!strings.Contains(lower, "gpt-oss")
}

type toolSearchOptions struct {
	replay      bool
	native      bool
	lowerCustom bool
	trampoline  bool
	model       provider.Model
}

type toolIdentity struct {
	namespace, name, kind string
}

type toolSearchContext struct {
	aliases        map[string]toolIdentity
	names          map[toolIdentity]string
	lowerCustom    bool
	customCalls    map[string]bool
	trampoline     *deferredToolTrampoline
	deferredCustom map[string]bool
}

func newToolSearchContext() *toolSearchContext {
	return &toolSearchContext{
		aliases:     map[string]toolIdentity{},
		names:       map[toolIdentity]string{},
		customCalls: map[string]bool{},
	}
}

func (c *toolSearchContext) register(id toolIdentity) (string, error) {
	if id.name == "" {
		return "", errors.New("tool name is required")
	}
	if alias, ok := c.names[id]; ok {
		return alias, nil
	}
	alias := id.name
	if id.namespace != "" || id.kind == "tool_search" {
		sum := sha256.Sum256([]byte(id.kind + "\x00" + id.namespace + "\x00" + id.name))
		alias = "cc_tool_" + hex.EncodeToString(sum[:16])
	}
	if previous, exists := c.aliases[alias]; exists && previous != id {
		return "", fmt.Errorf("tool alias collision for %q", id.name)
	}
	c.names[id], c.aliases[alias] = alias, id
	return alias, nil
}

func decodeCustomToolInput(raw string) (string, error) {
	parsed, err := decodeObject([]byte(raw))
	if err != nil {
		return "", fmt.Errorf("invalid custom tool arguments: %w", err)
	}
	value, ok := parsed["input"].(string)
	if !ok || len(parsed) != 1 {
		return "", errors.New("custom tool arguments must contain only a string input")
	}
	return value, nil
}

func decodeLoweredCustomInput(raw any, status string, final bool) (string, error) {
	inProgress := status == "in_progress" || (!final && status == "")
	if raw == nil {
		if inProgress || status == "incomplete" {
			return "", nil
		}
		return "", errors.New("custom tool function arguments must be JSON text")
	}
	args, ok := raw.(string)
	if !ok {
		return "", errors.New("custom tool function arguments must be JSON text")
	}
	if inProgress && (args == "" || args == "{}") {
		return "", nil
	}
	value, err := decodeCustomToolInput(args)
	if err != nil {
		if status == "incomplete" {
			return args, nil
		}
		return "", err
	}
	return value, nil
}

func callItemKind(itemType string) string {
	if itemType == "custom_tool_call" {
		return "custom"
	}
	return "function"
}

func (c *toolSearchContext) restoreOutputItem(item object) error {
	_, err := c.restoreItem(item, true)
	return err
}

func (c *toolSearchContext) restoreItem(item object, final bool) (bool, error) {
	if c == nil {
		return false, nil
	}
	kind := text(item["type"])
	if kind == "function_call_output" {
		if c.lowerCustom && c.customCalls[text(item["call_id"])] {
			item["type"] = "custom_tool_call_output"
			return true, nil
		}
		return false, nil
	}
	if kind != "function_call" && kind != "custom_tool_call" {
		return false, nil
	}
	id, ok := c.aliases[text(item["name"])]
	if !ok {
		return false, nil
	}
	if id.kind == "tool_search" {
		args, ok := item["arguments"].(string)
		if !ok {
			return false, errors.New("tool search function arguments must be JSON text")
		}
		var value object
		if args == "" && (item["status"] == "in_progress" || (!final && text(item["status"]) == "")) {
			value = object{}
		} else {
			var err error
			value, err = decodeObject([]byte(args))
			if err != nil {
				return false, fmt.Errorf("invalid tool search arguments: %w", err)
			}
		}
		item["type"], item["execution"], item["arguments"] = "tool_search_call", "client", value
		if s := text(item["id"]); s != "" {
			item["id"] = "tsc_" + strings.TrimPrefix(s, "fc_")
		}
		delete(item, "name")
		delete(item, "namespace")
		return true, nil
	}
	if id.kind == "custom" && c.lowerCustom && kind == "function_call" {
		rawInput, err := decodeLoweredCustomInput(item["arguments"], text(item["status"]), final)
		if err != nil {
			return false, err
		}
		item["type"] = "custom_tool_call"
		item["name"] = id.name
		if id.namespace != "" {
			item["namespace"] = id.namespace
		} else {
			delete(item, "namespace")
		}
		item["input"] = rawInput
		delete(item, "arguments")
		if s := text(item["id"]); s != "" {
			item["id"] = "ctc_" + strings.TrimPrefix(s, "fc_")
		}
		return true, nil
	}
	mutated := false
	if text(item["name"]) != id.name {
		item["name"] = id.name
		mutated = true
	}
	if id.namespace != "" && text(item["namespace"]) != id.namespace {
		item["namespace"] = id.namespace
		mutated = true
	}
	return mutated, nil
}

func (b *responsesBridge) restoreToolItem(item object) (object, error) {
	if b != nil && b.tools != nil {
		if err := b.tools.restoreOutputItem(item); err != nil {
			return nil, err
		}
	}
	return item, nil
}

func searchIdentity() toolIdentity { return toolIdentity{name: "tool_search", kind: "tool_search"} }

// normalizeResponsesTools lowers client-side discovery, not hosted search. All
// state is reconstructed from the request; the client retains execution/permissions.
// Replay is validated before touching visible items, whose original shapes are
// part of the Anthropic envelope's match key.
func normalizeResponsesTools(src object, options toolSearchOptions) (*toolSearchContext, error) {
	if options.native {
		return nil, nil // Native Responses owns client/server discovery and namespace replay.
	}
	original := array(src["input"])
	relevant, searchDeclared, hasDeferred := false, false, false
	for _, v := range array(src["tools"]) {
		t := obj(v)
		if t["type"] == "tool_search" {
			searchDeclared = true
		}
		if t["defer_loading"] == true {
			hasDeferred = true
		}
		if t["type"] == "namespace" {
			for _, member := range array(t["tools"]) {
				if obj(member)["defer_loading"] == true {
					hasDeferred = true
				}
			}
		}
		if t["type"] == "tool_search" || t["type"] == "namespace" || t["defer_loading"] == true || (options.lowerCustom && t["type"] == "custom") {
			relevant = true
		}
	}
	for _, v := range original {
		t := obj(v)
		if t["type"] == "tool_search_call" || t["type"] == "tool_search_output" || t["namespace"] != nil ||
			(options.lowerCustom && (t["type"] == "custom_tool_call" || t["type"] == "custom_tool_call_output")) {
			relevant = true
		}
	}
	if options.lowerCustom {
		if choice := obj(src["tool_choice"]); choice != nil {
			if choice["type"] == "custom" {
				relevant = true
			} else if choice["type"] == "allowed_tools" {
				for _, v := range array(choice["tools"]) {
					if obj(v)["type"] == "custom" {
						relevant = true
					}
				}
			}
		}
	}
	useTrampoline := options.trampoline && (searchDeclared || hasDeferred)
	var c *toolSearchContext
	if relevant {
		c = newToolSearchContext()
		c.lowerCustom = options.lowerCustom
	}
	input := original
	if options.replay && input != nil {
		var err error
		input, err = restoreAnthropicInput(input)
		if err != nil {
			return nil, err
		}
		src["input"] = input
	}
	if c == nil {
		return nil, nil
	}
	if src["previous_response_id"] != nil || src["conversation"] != nil {
		return nil, errors.New("tool search bridging requires full input history, not previous_response_id or conversation")
	}
	if src["background"] == true {
		return nil, errors.New("background tool search bridging is not supported")
	}

	loaded := map[toolIdentity]bool{}
	discovered := []any{}
	calls := map[string]bool{}
	// Index the original visible calls as well as outputs, before replay folds
	// assistant content into its signed/opaque block sequence.
	for _, v := range original {
		item := obj(v)
		switch text(item["type"]) {
		case "tool_search_call":
			if text(item["execution"]) != "client" || text(item["call_id"]) == "" {
				return nil, errors.New("only client tool_search_call with call_id can be bridged")
			}
			call := text(item["call_id"])
			if calls[call] {
				return nil, errors.New("duplicate tool search call_id")
			}
			calls[call] = true
			if obj(item["arguments"]) == nil {
				return nil, errors.New("tool search arguments must be an object")
			}
			if _, err := c.register(searchIdentity()); err != nil {
				return nil, err
			}
		case "tool_search_output":
			call := text(item["call_id"])
			if text(item["execution"]) != "client" || call == "" || !calls[call] {
				return nil, errors.New("tool search output has no matching client search call")
			}
			delete(calls, call)
			if item["status"] != nil && item["status"] != "completed" {
				return nil, errors.New("unsupported tool search output status")
			}
			if array(item["tools"]) == nil {
				return nil, errors.New("tool search output tools must be an array")
			}
			discovered = append(discovered, array(item["tools"])...)
		case "function_call", "custom_tool_call":
			kind := callItemKind(text(item["type"]))
			if _, err := c.register(toolIdentity{text(item["namespace"]), text(item["name"]), kind}); err != nil {
				return nil, err
			}
		}
	}
	if len(calls) > 0 {
		return nil, errors.New("input has unfinished client tool search calls")
	}

	// Catalog entries are flattened deterministically. Search outputs provide the
	// schemas, unlike Anthropic tool_reference blocks which only contain names.
	type definition struct {
		id   toolIdentity
		tool object
	}
	flatten := func(values []any) ([]definition, error) {
		out := []definition{}
		for _, v := range values {
			tool := obj(v)
			if tool == nil {
				return nil, errors.New("tool definition must be an object")
			}
			if tool["cache_control"] != nil || tool["prompt_cache_breakpoint"] != nil {
				return nil, errors.New("cache boundaries on discovery tool definitions are not supported")
			}
			namespace := ""
			members := []any{tool}
			if tool["type"] == "namespace" {
				namespace = text(tool["name"])
				if namespace == "" || array(tool["tools"]) == nil {
					return nil, errors.New("namespace needs a name and tools array")
				}
				members = array(tool["tools"])
			}
			for _, member := range members {
				t := obj(member)
				if t == nil {
					return nil, errors.New("tool definition must be an object")
				}
				if t["cache_control"] != nil || t["prompt_cache_breakpoint"] != nil {
					return nil, errors.New("cache boundaries on discovery tool definitions are not supported")
				}
				if value, exists := t["defer_loading"]; exists {
					if _, ok := value.(bool); !ok {
						return nil, errors.New("defer_loading must be a boolean")
					}
				}
				kind := text(t["type"])
				if namespace != "" && kind != "function" && kind != "custom" {
					return nil, errors.New("namespace supports only function and custom tools")
				}
				id := toolIdentity{namespace, text(t["name"]), kind}
				if kind == "function" || kind == "custom" {
					if _, err := c.register(id); err != nil {
						return nil, err
					}
				}
				out = append(out, definition{id, t})
			}
		}
		return out, nil
	}
	historical, err := flatten(discovered)
	if err != nil {
		return nil, err
	}
	historyIndex := map[toolIdentity]int{}
	latest := make([]definition, 0, len(historical))
	for _, d := range historical {
		if d.id.kind != "function" && d.id.kind != "custom" {
			return nil, errors.New("tool search may return only function/custom tools or namespaces")
		}
		loaded[d.id] = true
		if index, exists := historyIndex[d.id]; exists {
			latest[index] = d
		} else {
			historyIndex[d.id] = len(latest)
			latest = append(latest, d)
		}
	}
	historical = latest
	current, err := flatten(array(src["tools"]))
	if err != nil {
		return nil, err
	}
	tools := []any{}
	seen := map[toolIdentity]bool{}
	available := map[string]bool{}
	directNames := map[string]bool{}
	deferredLoaded := map[string]bool{}
	deferredCustom := map[string]bool{}
	emit := func(d definition, fromHistory bool) error {
		t := cloneToolObject(d.tool)
		switch d.id.kind {
		case "tool_search":
			if text(t["execution"]) != "client" {
				return errors.New("hosted tool_search cannot be lowered to client tool search")
			}
			if obj(t["parameters"]) == nil {
				return errors.New("client tool_search needs parameters")
			}
			alias, err := c.register(searchIdentity())
			if err != nil {
				return err
			}
			t["type"], t["name"] = "function", alias
			delete(t, "execution")
		case "function", "custom":
			alias := c.names[d.id]
			if useTrampoline && (fromHistory || t["defer_loading"] == true) {
				if t["defer_loading"] == true && !loaded[d.id] {
					return nil
				}
				if !directNames[alias] {
					if _, isCustom, err := responsesToolToInteractionsFunction(d.tool, alias, options.model); err != nil {
						return err
					} else if isCustom {
						deferredCustom[alias] = true
					}
					available[alias] = true
					deferredLoaded[alias] = true
				}
				return nil
			}
			if t["defer_loading"] == true && !loaded[d.id] {
				return nil
			}
			if d.id.kind == "custom" && options.lowerCustom {
				schema, desc, err := customToolSchemaAndDescription(d.tool)
				if err != nil {
					return err
				}
				t["type"] = "function"
				t["name"] = alias
				t["description"] = desc
				t["parameters"] = schema
				delete(t, "format")
			} else {
				t["name"] = alias
			}
		}
		delete(t, "defer_loading")
		alias := text(t["name"])
		if alias != "" {
			available[alias] = true
			directNames[alias] = true
		}
		if !seen[d.id] {
			tools = append(tools, t)
			seen[d.id] = true
		}
		return nil
	}
	declared := map[toolIdentity]bool{}
	for _, d := range current {
		if declared[d.id] {
			return nil, fmt.Errorf("duplicate tool declaration %q", d.id.name)
		}
		declared[d.id] = true
		if err := emit(d, false); err != nil {
			return nil, err
		}
	}
	// When Codex removes discovery (e.g. compaction), keep the history readable
	// but do not resurrect its entire tool catalog.
	if searchDeclared {
		for _, d := range historical {
			if err := emit(d, true); err != nil {
				return nil, err
			}
		}
	}
	var trampoline *deferredToolTrampoline
	if useTrampoline {
		trampoline = newDeferredToolTrampoline(directNames)
		for name := range deferredLoaded {
			trampoline.deferred[name] = true
		}
		tools = append(tools, trampoline.toolDefinition())
		c.trampoline = trampoline
		c.deferredCustom = deferredCustom
	}
	if _, exists := src["tools"]; exists || len(tools) > 0 {
		src["tools"] = tools
	}

	converted := []any{}
	for _, v := range input {
		item := obj(v)
		mapped := item
		switch text(item["type"]) {
		case "tool_search_call":
			mapped = cloneToolObject(item)
			args, _ := json.Marshal(item["arguments"])
			mapped["type"], mapped["name"], mapped["arguments"] = "function_call", c.names[searchIdentity()], string(args)
			delete(mapped, "execution")
			delete(mapped, "id")
		case "tool_search_output":
			definitions, err := flatten(array(item["tools"]))
			if err != nil {
				return nil, err
			}
			if useTrampoline {
				outputText := "Tools loaded by client search: []"
				if len(definitions) > 0 {
					sections := make([]string, 0, len(definitions))
					for _, d := range definitions {
						alias := c.names[d.id]
						if directNames[alias] {
							sections = append(sections, fmt.Sprintf("Tool %q is already available directly in the top-level tool list.", alias))
							continue
						}
						if !deferredLoaded[alias] {
							sections = append(sections, fmt.Sprintf("Historical tool search result %q (not currently available).", alias))
							continue
						}
						fn, _, err := responsesToolToInteractionsFunction(d.tool, alias, options.model)
						if err != nil {
							return nil, err
						}
						inline, err := trampoline.formatInlineTool(fn, d.id.namespace, d.id.name)
						if err != nil {
							return nil, err
						}
						sections = append(sections, inline)
					}
					outputText = strings.Join(sections, "\n\n")
				}
				mapped = object{"type": "function_call_output", "call_id": item["call_id"], "output": outputText}
			} else {
				loadedNames := []string{}
				for _, d := range definitions {
					loadedNames = append(loadedNames, c.names[d.id])
				}
				data, _ := json.Marshal(loadedNames)
				mapped = object{"type": "function_call_output", "call_id": item["call_id"], "output": "Tools loaded by client search: " + string(data)}
			}
		case "function_call", "custom_tool_call":
			kind := callItemKind(text(item["type"]))
			alias := c.names[toolIdentity{text(item["namespace"]), text(item["name"]), kind}]
			if useTrampoline && trampoline.shouldWrapHistoryCall(alias) {
				var wrapped string
				if kind == "custom" {
					rawInput, ok := item["input"].(string)
					if !ok {
						return nil, errors.New("custom tool input must be text")
					}
					var err error
					wrapped, err = trampoline.wrapArguments(alias, object{"input": rawInput})
					if err != nil {
						return nil, err
					}
				} else {
					rawArgs := text(item["arguments"])
					if strings.TrimSpace(rawArgs) == "" {
						rawArgs = "{}"
					}
					parsedArgs, err := decodeObject([]byte(rawArgs))
					if err != nil {
						return nil, fmt.Errorf("function_call has invalid arguments JSON: %w", err)
					}
					wrapped, err = trampoline.wrapArguments(alias, parsedArgs)
					if err != nil {
						return nil, err
					}
				}
				mapped = object{
					"type":      "function_call",
					"call_id":   item["call_id"],
					"name":      trampoline.name,
					"arguments": wrapped,
				}
			} else if kind == "custom" && options.lowerCustom {
				rawInput, ok := item["input"].(string)
				if !ok {
					return nil, errors.New("custom tool input must be text")
				}
				encoded, err := json.Marshal(object{"input": rawInput})
				if err != nil {
					return nil, err
				}
				if callID := text(item["call_id"]); callID != "" {
					c.customCalls[callID] = true
				}
				mapped = cloneToolObject(item)
				mapped["type"] = "function_call"
				mapped["name"] = alias
				mapped["arguments"] = string(encoded)
				delete(mapped, "input")
				delete(mapped, "namespace")
				delete(mapped, "id")
			} else {
				mapped = cloneToolObject(item)
				mapped["name"] = alias
				delete(mapped, "namespace")
			}
		case "custom_tool_call_output":
			if options.lowerCustom {
				if callID := text(item["call_id"]); callID != "" {
					c.customCalls[callID] = true
				}
				mapped = cloneToolObject(item)
				mapped["type"] = "function_call_output"
				delete(mapped, "id")
				delete(mapped, "name")
			}
		}
		converted = append(converted, mapped)

	}
	if original != nil {
		src["input"] = converted
	}
	mapChoice := func(choice object) (object, error) {
		kind := text(choice["type"])
		if kind != "function" && kind != "custom" && kind != "tool_search" {
			return choice, nil
		}
		id := toolIdentity{text(choice["namespace"]), text(choice["name"]), kind}
		if kind == "tool_search" {
			id = searchIdentity()
		}
		alias, ok := c.names[id]
		if !ok || !available[alias] {
			return nil, errors.New("tool_choice names an unavailable tool")
		}
		choice = cloneToolObject(choice)
		if useTrampoline && !directNames[alias] {
			trampoline.forcedTool = alias
			choice["type"] = "function"
			choice["name"] = trampoline.name
			delete(choice, "namespace")
			return choice, nil
		}
		choice["name"] = alias
		if kind == "tool_search" || (options.lowerCustom && kind == "custom") {
			choice["type"] = "function"
		}
		delete(choice, "namespace")
		return choice, nil
	}
	if choice := obj(src["tool_choice"]); choice != nil {
		if choice["type"] == "allowed_tools" {
			if array(choice["tools"]) == nil {
				return nil, errors.New("allowed_tools needs a tools array")
			}
			allowed := []any{}
			for _, v := range array(choice["tools"]) {
				mapped, err := mapChoice(obj(v))
				if err != nil {
					return nil, err
				}
				allowed = append(allowed, mapped)
			}
			choice = cloneToolObject(choice)
			choice["tools"] = allowed
			src["tool_choice"] = choice
		} else {
			mapped, err := mapChoice(choice)
			if err != nil {
				return nil, err
			}
			src["tool_choice"] = mapped
		}
	}
	return c, nil
}

func cloneToolObject(src object) object {
	if src == nil {
		return object{}
	}
	return maps.Clone(src)
}
