package localproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	chatTrampolineDefaultName  = "invoke_deferred_tool"
	chatTrampolineFallbackBase = "cc_invoke_deferred_tool"

	chatTrampolineToolDescription = "Invoke a dynamically loaded tool whose definition appeared in conversation history (for example via tool search results or mid-conversation tool additions). Call tools already listed in the top-level tool list directly."
	chatTrampolineNameParamDesc   = "Exact name of the dynamically loaded tool to invoke."
	chatTrampolineArgsParamDesc   = "JSON object of arguments matching the target tool's parameter schema. Use {} when the tool takes no arguments."
)

type chatTrampolineInlineSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters"`
	Strict      bool   `json:"strict,omitempty"`
}

type chatTrampolineCallPayload struct {
	Name      string `json:"name"`
	Arguments any    `json:"arguments"`
}

// chatToolTrampoline keeps top-level Chat Completions tools invariant across
// dynamic tool discovery (Claude Code ToolSearch / defer_loading / tool_addition
// and Codex tool_search / tool_search_output) so upstream implicit prefix
// caching is never invalidated by tool-list mutations.
type chatToolTrampoline struct {
	name       string          // Fixed top-level trampoline tool name.
	direct     map[string]bool // Top-level direct tool names (excluding the trampoline itself).
	deferred   map[string]bool // Deferred tools available via the trampoline in this request.
	expanded   map[string]bool // Deferred tools whose full inline schema has already been emitted.
	forcedTool string          // Non-empty when tool_choice targeted a deferred tool.
}

func newChatToolTrampoline(direct map[string]bool) *chatToolTrampoline {
	return &chatToolTrampoline{
		name:     pickTrampolineToolName(direct),
		direct:   direct,
		deferred: map[string]bool{},
		expanded: map[string]bool{},
	}
}

func pickTrampolineToolName(direct map[string]bool) string {
	if !direct[chatTrampolineDefaultName] {
		return chatTrampolineDefaultName
	}
	if !direct[chatTrampolineFallbackBase] {
		return chatTrampolineFallbackBase
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s_%d", chatTrampolineFallbackBase, i)
		if !direct[candidate] {
			return candidate
		}
	}
}

func (t *chatToolTrampoline) isTrampoline(name string) bool {
	return t != nil && name != "" && name == t.name
}

func (t *chatToolTrampoline) shouldWrapHistoryCall(name string) bool {
	return t != nil && name != "" && name != t.name && !t.direct[name]
}

func chatTrampolineParameters() object {
	return object{
		"type": "object",
		"properties": object{
			"name": object{
				"type":        "string",
				"description": chatTrampolineNameParamDesc,
			},
			"arguments": object{
				"type":                 "object",
				"description":          chatTrampolineArgsParamDesc,
				"additionalProperties": true,
			},
		},
		"required": []any{"name", "arguments"},
	}
}

func (t *chatToolTrampoline) chatToolDefinition() object {
	return object{
		"type": "function",
		"function": object{
			"name":        t.name,
			"description": chatTrampolineToolDescription,
			"parameters":  chatTrampolineParameters(),
		},
	}
}

func (t *chatToolTrampoline) responsesToolDefinition() object {
	return object{
		"type":        "function",
		"name":        t.name,
		"description": chatTrampolineToolDescription,
		"parameters":  chatTrampolineParameters(),
	}
}

// formatInlineTool renders a deterministic inline prompt for a deferred tool at
// the exact history position where it was discovered. Repeat references emit a
// short reminder so earlier turns stay untouched and later turns stay compact.
func (t *chatToolTrampoline) formatInlineTool(fn object, namespace, originalName string) (string, error) {
	name := text(fn["name"])
	if name == "" {
		return "", errors.New("deferred tool is missing its name")
	}
	if t.expanded[name] {
		return fmt.Sprintf(
			"Deferred tool %q is already loaded above. Invoke it via %q with {\"name\": %q, \"arguments\": { ... }}.",
			name, t.name, name,
		), nil
	}
	strict, _ := fn["strict"].(bool)
	spec := chatTrampolineInlineSpec{
		Name:        name,
		Description: text(fn["description"]),
		Parameters:  fn["parameters"],
		Strict:      strict,
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	t.expanded[name] = true
	header := fmt.Sprintf("Loaded deferred tool %q.", name)
	if namespace != "" && originalName != "" {
		header = fmt.Sprintf("Loaded deferred tool %q (namespace %q, tool %q).", name, namespace, originalName)
	}
	return fmt.Sprintf(
		"%s\nThis tool is not declared in the top-level tool list. To call it, invoke the %q tool with:\n{\"name\": %q, \"arguments\": { ... }}\nSchema:\n%s",
		header, t.name, name, string(encoded),
	), nil
}

func (t *chatToolTrampoline) forcedToolMessage(targetName string) string {
	return fmt.Sprintf(
		"Required next tool call: invoke %q using the %q tool with {\"name\": %q, \"arguments\": { ... }}.",
		targetName, t.name, targetName,
	)
}

func (t *chatToolTrampoline) wrapArguments(targetName string, args any) (string, error) {
	if args == nil {
		args = object{}
	}
	encoded, err := json.Marshal(chatTrampolineCallPayload{
		Name:      targetName,
		Arguments: args,
	})
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// unwrapCall decodes a trampoline call's arguments JSON into the real target
// tool name and arguments object, preserving json.Number precision.
func (t *chatToolTrampoline) unwrapCall(rawArgs string) (string, object, string, error) {
	if strings.TrimSpace(rawArgs) == "" {
		return "", nil, "", errors.New("Chat Completions trampoline tool call is missing arguments")
	}
	parsed, err := decodeObject([]byte(rawArgs))
	if err != nil {
		return "", nil, "", fmt.Errorf("Chat Completions trampoline tool arguments are invalid: %w", err)
	}
	targetName := strings.TrimSpace(text(parsed["name"]))
	if targetName == "" {
		return "", nil, "", errors.New("Chat Completions trampoline tool call is missing target name")
	}
	if t != nil && targetName == t.name && !t.deferred[targetName] {
		return "", nil, "", errors.New("Chat Completions trampoline tool cannot invoke itself")
	}

	var targetArgs object
	if rawVal, hasArgs := parsed["arguments"]; hasArgs {
		switch v := rawVal.(type) {
		case nil:
			targetArgs = object{}
		case map[string]any:
			targetArgs = v
		case string:
			if strings.TrimSpace(v) == "" {
				targetArgs = object{}
			} else {
				decoded, err := decodeObject([]byte(v))
				if err != nil {
					return "", nil, "", fmt.Errorf("Chat Completions trampoline tool arguments string is invalid JSON: %w", err)
				}
				targetArgs = decoded
			}
		default:
			return "", nil, "", errors.New("Chat Completions trampoline tool arguments must be a JSON object")
		}
	} else if len(parsed) == 1 {
		targetArgs = object{}
	} else {
		// Salvage flattened parameters if the model omitted the "arguments" wrapper.
		targetArgs = make(object, len(parsed)-1)
		for k, v := range parsed {
			if k != "name" {
				targetArgs[k] = v
			}
		}
	}

	encoded, err := json.Marshal(targetArgs)
	if err != nil {
		return "", nil, "", err
	}
	return targetName, targetArgs, string(encoded), nil
}

// isClientToolSearchDefinition matches Claude Code's client ToolSearch schema.
func isClientToolSearchDefinition(tool object) bool {
	if tool == nil {
		return false
	}
	kind, name := text(tool["type"]), text(tool["name"])
	if (kind != "" && kind != "custom") || name != "ToolSearch" {
		return false
	}
	schema := obj(tool["input_schema"])
	properties := obj(schema["properties"])
	if schema["type"] != "object" || text(obj(properties["query"])["type"]) != "string" {
		return false
	}
	for _, v := range array(schema["required"]) {
		if v == "query" {
			return true
		}
	}
	return false
}
