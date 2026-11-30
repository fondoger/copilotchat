package agentviz

import (
	"bytes"
	"cmp"
	"encoding/json"
	"strings"
)

// Payloads travel to the browser as display strings. Parsing tool arguments into
// JavaScript numbers would round integers above 2^53, even though the observer and
// gateway preserve them exactly. Keep JSON structure in the in-memory model and
// pretty-print its original numeric spelling only at this presentation boundary.
func displayJSON(data json.RawMessage) any {
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return nil
	}
	var text string
	if json.Unmarshal(data, &text) == nil {
		return text
	}
	var out bytes.Buffer
	if json.Indent(&out, data, "", "  ") != nil {
		return string(data)
	}
	return out.String()
}

func environmentDisplay(data json.RawMessage) string {
	var text string
	if json.Unmarshal(data, &text) == nil {
		return text
	}
	var clipped struct {
		Preview string `json:"preview"`
	}
	if json.Unmarshal(data, &clipped) == nil && clipped.Preview != "" {
		return clipped.Preview + "\n…"
	}
	return ""
}

func previewInstruction(data json.RawMessage) string {
	var blocks []object
	if decode(data, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if text := str(b["text"]); text != "" {
			parts = append(parts, text)
		}
		if str(b["type"]) == "image" || str(b["type"]) == "input_image" {
			parts = append(parts, "[Image]")
		}
	}
	preview := []rune(strings.Join(parts, "\n"))
	if len(preview) > 800 {
		return string(preview[:800]) + "…"
	}
	return string(preview)
}

func (t ToolCall) MarshalJSON() ([]byte, error) {
	type alias ToolCall
	return json.Marshal(struct {
		alias
		Input  any `json:"input"`
		Result any `json:"result"`
	}{alias: alias(t), Input: displayJSON(t.Input), Result: displayJSON(t.Result)})
}

type toolDefinition struct {
	Name       string `json:"name"`
	Definition string `json:"definition"`
	Deferred   bool   `json:"deferred,omitempty"`
}

func toolDefinitions(declared, discovered json.RawMessage) []toolDefinition {
	var result []toolDefinition
	// A namespace can reappear with more tools after each search. Deduplicate
	// individual schemas so its unchanged members don't look like new versions.
	type key struct{ name, definition string }
	seen := map[key]int{}
	var add func(json.RawMessage, string, bool)
	add = func(data json.RawMessage, prefix string, deferred bool) {
		var tools []json.RawMessage
		if json.Unmarshal(data, &tools) != nil {
			return
		}
		for _, rawTool := range tools {
			var tool struct {
				Name         string          `json:"name"`
				Type         string          `json:"type"`
				Tools        json.RawMessage `json:"tools"`
				DeferLoading json.RawMessage `json:"defer_loading"`
				Function     struct {
					Name string `json:"name"`
				} `json:"function"`
			}
			if json.Unmarshal(rawTool, &tool) != nil || len(rawTool) == 0 || rawTool[0] != '{' {
				continue
			}
			isDeferred := deferred || bytes.Equal(tool.DeferLoading, []byte("true"))
			if tool.Type == "namespace" && len(tool.Tools) > 0 && tool.Tools[0] == '[' {
				name := tool.Name
				if name == "" {
					name = "namespace"
				}
				add(tool.Tools, prefix+name+".", isDeferred)
				continue
			}
			name := prefix + cmp.Or(tool.Name, tool.Function.Name, tool.Type, "Unnamed tool")
			k := key{name, string(rawTool)}
			if i, ok := seen[k]; ok {
				result[i].Deferred = result[i].Deferred || isDeferred
				continue
			}
			var definition bytes.Buffer
			if json.Indent(&definition, rawTool, "", "  ") == nil {
				seen[k] = len(result)
				result = append(result, toolDefinition{Name: name, Definition: definition.String(), Deferred: isDeferred})
			}
		}
	}
	add(declared, "", false)
	add(discovered, "", true)
	return result
}

func (d TurnDetail) MarshalJSON() ([]byte, error) {
	type alias TurnDetail
	injections := make([]any, 0, len(d.Injections))
	for _, v := range d.Injections {
		injections = append(injections, displayJSON(v))
	}
	return json.Marshal(struct {
		alias
		System      any              `json:"system"`
		Tools       []toolDefinition `json:"tools"`
		Instruction any              `json:"instruction"`
		Reply       any              `json:"reply"`
		Injections  []any            `json:"injections"`
	}{alias: alias(d), System: displayJSON(d.System), Tools: toolDefinitions(d.Tools, d.discoveredTools), Instruction: displayJSON(d.Instruction), Reply: displayJSON(d.Reply), Injections: injections})
}
