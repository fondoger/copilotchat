package localproxy

import (
	"errors"
	"fmt"

	"github.com/fondoger/copilotchat/internal/provider"
)

func convertMessagesToolAddition(block object, model provider.Model) (object, error) {
	wrapper := obj(block["tool"])
	definition := obj(wrapper["definition"])
	if wrapper["type"] != "tool_definition" || definition == nil {
		return nil, errors.New("tool_addition requires a tool_definition")
	}
	if v, exists := definition["defer_loading"]; exists && v != false {
		return nil, errors.New("tool_addition requires an immediately available tool")
	}
	if definition["allowed_callers"] != nil {
		return nil, errors.New("tool allowed_callers is not supported by the Responses bridge")
	}
	return messagesFunctionTool(definition, model)
}

func messagesFunctionTool(tool object, model provider.Model) (object, error) {
	if kind := text(tool["type"]); kind != "" && kind != "custom" {
		return nil, fmt.Errorf("server tool %q is not supported by the Responses bridge; use client-side tools", kind)
	}
	if text(tool["name"]) == "" {
		return nil, errors.New("tool name is required")
	}
	schema := tool["input_schema"]
	if schema == nil {
		schema = object{"type": "object", "properties": object{}}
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
	mapped := object{"type": "function", "name": tool["name"], "parameters": schema, "strict": strict}
	if v, ok := tool["description"]; ok {
		mapped["description"] = v
	}
	return mapped, nil
}

// Resolve references in place while retaining the original tool definitions.
func resolveMessagesTools(src object) ([]any, error) {
	definitions := map[string]object{}
	for _, value := range array(src["tools"]) {
		tool := obj(value)
		name := text(tool["name"])
		if name != "" {
			if definitions[name] != nil {
				return nil, fmt.Errorf("duplicate tool name %q", name)
			}
			definitions[name] = tool
		}
		if value, exists := tool["defer_loading"]; exists {
			if _, ok := value.(bool); !ok {
				return nil, errors.New("tool defer_loading must be a boolean")
			}
		}
	}
	loaded := map[string]bool{}
	for _, value := range array(src["messages"]) {
		for _, value := range array(obj(value)["content"]) {
			result := obj(value)
			if result["type"] != "tool_result" {
				continue
			}
			for _, value := range array(result["content"]) {
				ref := obj(value)
				if ref["type"] != "tool_reference" {
					continue
				}
				name := text(ref["tool_name"])
				tool := definitions[name]
				if tool == nil || name == "DeferredToolPlaceholder" {
					return nil, fmt.Errorf("unknown tool reference %q", name)
				}
				if kind := text(tool["type"]); kind != "" && kind != "custom" {
					return nil, fmt.Errorf("tool reference %q must refer to a client-side tool", name)
				}
				loaded[name] = true
				// Rewrite only the reference, in place. Text, images, result
				// metadata and cache boundaries around it retain their positions.
				ref["type"], ref["text"] = "text", "Loaded tool: "+name
				delete(ref, "tool_name")
			}
		}
	}
	tools := []any{}
	for _, value := range array(src["tools"]) {
		tool := obj(value)
		name := text(tool["name"])
		if name == "DeferredToolPlaceholder" || (tool["defer_loading"] == true && !loaded[name]) {
			continue
		}
		tools = append(tools, value)
	}
	return tools, nil
}

func validateMessagesBridgeFeatures(src object) error {
	if value := src["context_management"]; value != nil {
		if err := validateMessagesContextManagement(value); err != nil {
			return err
		}
	}
	// These alter server-side state/execution, not just transport hints. Never
	// silently discard them when clients enable experimental API features.
	for _, key := range []string{"container", "mcp_servers", "inference_geo", "speed"} {
		if src[key] != nil {
			return fmt.Errorf("%s is not supported by the Responses bridge", key)
		}
	}
	for _, value := range array(src["messages"]) {
		if obj(value)["context_management"] != nil {
			return errors.New("message context_management is not supported by the Responses bridge")
		}
	}
	return nil
}

func validateMessagesContextManagement(value any) error {
	config := obj(value)
	edits := array(config["edits"])
	if len(config) != 1 || edits == nil {
		return errors.New("context_management requires an edits array for the Responses bridge")
	}
	for _, value := range edits {
		edit := obj(value)
		// Claude Code sends keep: all even on ordinary requests. Retaining
		// every thinking block matches the bridge's existing reasoning replay.
		if len(edit) != 2 || edit["type"] != "clear_thinking_20251015" || edit["keep"] != "all" {
			return errors.New("context_management only supports clear_thinking_20251015 with keep: all in the Responses bridge")
		}
	}
	return nil
}
