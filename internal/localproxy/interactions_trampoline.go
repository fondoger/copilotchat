package localproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	trampolineDefaultName  = "invoke_deferred_tool"
	trampolineFallbackBase = "cc_invoke_deferred_tool"

	trampolineToolDescription = "Invoke a dynamically loaded tool whose definition appeared in conversation history (for example via tool search results or mid-conversation tool additions). Call tools already listed in the top-level tool list directly."
	trampolineNameParamDesc   = "Exact name of the dynamically loaded tool to invoke."
	trampolineArgsParamDesc   = "JSON object of arguments matching the target tool's parameter schema. Use {} when the tool takes no arguments."
)

type trampolineInlineSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters"`
	Strict      bool   `json:"strict,omitempty"`
}

type trampolineCallPayload struct {
	Name      string `json:"name"`
	Arguments any    `json:"arguments"`
}

// deferredToolTrampoline keeps top-level Interactions tools invariant across
// dynamic tool discovery (Claude Code ToolSearch / defer_loading / tool_addition
// and Codex tool_search / tool_search_output) so upstream implicit prefix
// caching is never invalidated by tool-list mutations.
type deferredToolTrampoline struct {
	name       string            // Fixed top-level trampoline tool name.
	direct     map[string]bool   // Top-level direct tool names (excluding the trampoline itself).
	deferred   map[string]bool   // Deferred tools available via the trampoline in this request.
	expanded   map[string]string // Deferred tool name -> last emitted inline spec JSON.
	forcedTool string            // Non-empty when tool_choice targeted a deferred tool.
}

func newDeferredToolTrampoline(direct map[string]bool) *deferredToolTrampoline {
	return &deferredToolTrampoline{
		name:     pickTrampolineToolName(direct),
		direct:   direct,
		deferred: map[string]bool{},
		expanded: map[string]string{},
	}
}

func pickTrampolineToolName(direct map[string]bool) string {
	if !direct[trampolineDefaultName] {
		return trampolineDefaultName
	}
	if !direct[trampolineFallbackBase] {
		return trampolineFallbackBase
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s_%d", trampolineFallbackBase, i)
		if !direct[candidate] {
			return candidate
		}
	}
}

func (t *deferredToolTrampoline) isTrampoline(name string) bool {
	return t != nil && name != "" && name == t.name
}

func (t *deferredToolTrampoline) shouldWrapHistoryCall(name string) bool {
	// Client history only contains real client tool calls, never trampoline calls,
	// so any non-direct tool must be wrapped even if its name matches t.name.
	return t != nil && name != "" && !t.direct[name]
}

func trampolineParameters() object {
	return object{
		"type": "object",
		"properties": object{
			"name": object{
				"type":        "string",
				"description": trampolineNameParamDesc,
			},
			"arguments": object{
				"type":                 "object",
				"description":          trampolineArgsParamDesc,
				"additionalProperties": true,
			},
		},
		"required": []any{"name", "arguments"},
	}
}

func (t *deferredToolTrampoline) toolDefinition() object {
	return object{
		"type":        "function",
		"name":        t.name,
		"description": trampolineToolDescription,
		"parameters":  trampolineParameters(),
	}
}

// formatInlineTool renders a deterministic inline prompt for a deferred tool at
// the exact history position where it was discovered. Identical repeat
// references emit a short reminder so earlier turns stay untouched and later
// turns stay compact; schema changes re-expand the updated definition in place.
func (t *deferredToolTrampoline) formatInlineTool(fn object, namespace, originalName string) (string, error) {
	name := text(fn["name"])
	if name == "" {
		return "", errors.New("deferred tool is missing its name")
	}
	strict, _ := fn["strict"].(bool)
	spec := trampolineInlineSpec{
		Name:        name,
		Description: text(fn["description"]),
		Parameters:  fn["parameters"],
		Strict:      strict,
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	encodedStr := string(encoded)
	if prev, ok := t.expanded[name]; ok && prev == encodedStr {
		return fmt.Sprintf(
			"Deferred tool %q is already loaded above. Invoke it via %q with {\"name\": %q, \"arguments\": { ... }}.",
			name, t.name, name,
		), nil
	}
	t.expanded[name] = encodedStr
	header := fmt.Sprintf("Loaded deferred tool %q.", name)
	if namespace != "" && originalName != "" {
		header = fmt.Sprintf("Loaded deferred tool %q (namespace %q, tool %q).", name, namespace, originalName)
	}
	return fmt.Sprintf(
		"%s\nThis tool is not declared in the top-level tool list. To call it, invoke the %q tool with:\n{\"name\": %q, \"arguments\": { ... }}\nSchema:\n%s",
		header, t.name, name, encodedStr,
	), nil
}

func (t *deferredToolTrampoline) forcedToolMessage(targetName string) string {
	return fmt.Sprintf(
		"Required next tool call: invoke %q using the %q tool with {\"name\": %q, \"arguments\": { ... }}.",
		targetName, t.name, targetName,
	)
}

const maxTrampolineErrorSchemaBytes = 16 * 1024

// formatErrorSchemaReminder returns a deterministic schema reference appended
// to an errored deferred tool_result (is_error: true) so the model can verify
// arguments without scrolling far back to the original discovery turn. Using
// the schema snapshotted at tool_use time guarantees only already-loaded tools
// are reminded and keeps rendered history byte-invariant for prompt caching.
func (t *deferredToolTrampoline) formatErrorSchemaReminder(name, schema string) string {
	if t == nil || name == "" || schema == "" {
		return ""
	}
	if len(schema) > maxTrampolineErrorSchemaBytes {
		return fmt.Sprintf(
			"Deferred tool %q schema reference: if retrying, verify arguments against its schema loaded earlier and invoke via %q with {\"name\": %q, \"arguments\": { ... }}.",
			name, t.name, name,
		)
	}
	return fmt.Sprintf(
		"Deferred tool %q schema reference: if retrying, verify arguments against this schema and invoke via %q with {\"name\": %q, \"arguments\": { ... }}.\nSchema:\n%s",
		name, t.name, name, schema,
	)
}

func (t *deferredToolTrampoline) wrapArgumentsObject(targetName string, args any) object {
	if args == nil {
		args = object{}
	}
	return object{
		"name":      targetName,
		"arguments": args,
	}
}

func (t *deferredToolTrampoline) wrapArguments(targetName string, args any) (string, error) {
	if args == nil {
		args = object{}
	}
	encoded, err := json.Marshal(trampolineCallPayload{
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
func (t *deferredToolTrampoline) unwrapCall(rawArgs string) (string, object, string, error) {
	if strings.TrimSpace(rawArgs) == "" {
		return "", nil, "", errors.New("Interactions trampoline tool call is missing arguments")
	}
	parsed, err := decodeObject([]byte(rawArgs))
	if err != nil {
		return "", nil, "", fmt.Errorf("Interactions trampoline tool arguments are invalid: %w", err)
	}
	targetName := strings.TrimSpace(text(parsed["name"]))
	if targetName == "" {
		return "", nil, "", errors.New("Interactions trampoline tool call is missing target name")
	}
	if t != nil && targetName == t.name && !t.deferred[targetName] {
		return "", nil, "", errors.New("Interactions trampoline tool cannot invoke itself")
	}
	if t != nil && t.forcedTool != "" && targetName != t.forcedTool {
		return "", nil, "", fmt.Errorf("Interactions trampoline tool invoked %q instead of forced tool %q", targetName, t.forcedTool)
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
					return "", nil, "", fmt.Errorf("Interactions trampoline tool arguments string is invalid JSON: %w", err)
				}
				targetArgs = decoded
			}
		default:
			return "", nil, "", errors.New("Interactions trampoline tool arguments must be a JSON object")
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
