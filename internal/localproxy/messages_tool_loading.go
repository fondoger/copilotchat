package localproxy

import (
	"errors"
	"fmt"

	"github.com/fondoger/copilotchat/internal/provider"
)

func convertMessagesToolAddition(block object, model provider.Model) (object, error) {
	definition, err := extractToolAddition(block, "Responses bridge")
	if err != nil {
		return nil, err
	}
	return messagesFunctionTool(definition, model)
}

func messagesFunctionTool(tool object, model provider.Model) (object, error) {
	name, strict, err := validateMessagesFunctionTool(tool, model.StructuredOutputs, "Responses bridge")
	if err != nil {
		return nil, err
	}
	schema := tool["input_schema"]
	if schema == nil {
		schema = object{"type": "object", "properties": object{}}
	}
	mapped := object{"type": "function", "name": name, "parameters": schema, "strict": strict}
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
			return fmt.Errorf("%s is not supported on translated Messages requests", key)
		}
	}
	for _, value := range array(src["messages"]) {
		if obj(value)["context_management"] != nil {
			return errors.New("message context_management is not supported on translated Messages requests")
		}
	}
	return nil
}

func validateMessagesContextManagement(value any) error {
	config := obj(value)
	edits := array(config["edits"])
	if len(config) != 1 || edits == nil {
		return errors.New("context_management requires an edits array")
	}
	for _, value := range edits {
		edit := obj(value)
		// Claude Code sends keep: all even on ordinary requests. Retaining
		// every thinking block matches the bridge's existing reasoning replay.
		if len(edit) != 2 || edit["type"] != "clear_thinking_20251015" || edit["keep"] != "all" {
			return errors.New("context_management only supports clear_thinking_20251015 with keep: all on translated Messages requests")
		}
	}
	return nil
}
