package localproxy

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

func TestMessagesDeferredToolsLoadFromReferences(t *testing.T) {
	body := `{
		"tools":[
			{"name":"discover_anything","description":"Find tools","input_schema":{"type":"object","properties":{"query":{"type":"string"}}}},
			{"name":"read_file","defer_loading":true,"description":"Read a file","input_schema":{"type":"object","properties":{"path":{"type":"string"},"large":{"const":9007199254740993}},"required":["path"],"additionalProperties":false}},
			{"name":"unused","defer_loading":true,"input_schema":{"type":"object"}},
			{"name":"DeferredToolPlaceholder","input_schema":{"type":"object"}}
		],
		"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"s1","name":"discover_anything","input":{"query":"read"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"s1","cache_control":{"type":"ephemeral","ttl":"1h"},"content":[
				{"type":"text","text":"before"},
				{"type":"tool_reference","tool_name":"read_file"},
				{"type":"text","text":"between"},
				{"type":"tool_reference","tool_name":"read_file"},
				{"type":"text","text":"after"}
			]}]}
		]}`
	encoded, _, err := messagesToResponses([]byte(body), provider.Model{ID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	got := parsed(t, string(encoded))
	tools := array(got["tools"])
	if len(tools) != 2 || obj(tools[0])["name"] != "discover_anything" || obj(tools[1])["name"] != "read_file" {
		t.Fatal("search entry must remain an ordinary function; only referenced tools load", tools)
	}
	original := parsed(t, body)
	if !reflect.DeepEqual(obj(tools[1])["parameters"], obj(array(original["tools"])[1])["input_schema"]) || obj(tools[1])["description"] != "Read a file" {
		t.Fatal("full current tool schema/description must be retained", tools)
	}
	input := array(got["input"])
	output := array(obj(input[1])["output"])
	if len(output) != 5 || obj(output[0])["text"] != "before" || obj(output[2])["text"] != "between" || obj(output[4])["text"] != "after" {
		t.Fatal("mixed tool result order changed", output)
	}
	for _, index := range []int{1, 3} {
		if obj(output[index])["type"] != "input_text" || !strings.Contains(text(obj(output[index])["text"]), "read_file") {
			t.Fatal("reference was not replaced in place with loading information", output)
		}
	}
	if obj(output[4])["prompt_cache_breakpoint"] != nil {
		t.Fatal("ordinary request retained an explicit boundary", output)
	}
	if strings.Contains(string(encoded), "DeferredToolPlaceholder") || strings.Contains(string(encoded), "tool_reference") || strings.Contains(string(encoded), "defer_loading") {
		t.Fatal("internal loading protocol leaked", string(encoded))
	}
}

func TestMessagesDeferredToolsWithoutReferences(t *testing.T) {
	body := `{"tools":[{"name":"lookup","input_schema":{"type":"object"}},{"name":"later","defer_loading":true,"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hello"}]}`
	encoded, _, err := messagesToResponses([]byte(body), provider.Model{ID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	got := parsed(t, string(encoded))
	if tools := array(got["tools"]); len(tools) != 1 || obj(tools[0])["name"] != "lookup" {
		t.Fatal("unreferenced tool was exposed", string(encoded))
	}
	// A non-deferred tool called ToolSearch is not a special server tool.
	body = `{"tools":[{"name":"ToolSearch","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hello"}]}`
	encoded, _, err = messagesToResponses([]byte(body), provider.Model{ID: "test"})
	if err != nil || obj(array(parsed(t, string(encoded))["tools"])[0])["type"] != "function" {
		t.Fatal("tool name must not choose a protocol", string(encoded), err)
	}
}

func TestMessagesInlineToolAddition(t *testing.T) {
	const addition = `{"type":"tool_addition","cache_control":{"type":"ephemeral"},"tool":{"type":"tool_definition","definition":{"name":"Skill","description":"Run a skill","input_schema":{"type":"object","properties":{"skill":{"type":"string"}},"required":["skill"]}}}}`
	for _, test := range []struct {
		model  string
		native bool
	}{
		{"gpt-6.1-terra", true},
		{"grok-4.7", false},
	} {
		t.Run(test.model, func(t *testing.T) {
			src := parsed(t, `{"messages":[
				{"role":"user","content":"start"},
				{"role":"assistant","content":[{"type":"tool_use","id":"s","name":"ToolSearch","input":{"query":"read"}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"s","content":[{"type":"tool_reference","tool_name":"read"}]}]},
				{"role":"system","content":[{"type":"text","text":"Skill is now available"},`+addition+`,{"type":"text","text":"after addition"}]},
				{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"Skill","input":{"skill":"example"}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"done"}]}
			]}`)
			src["tools"] = []any{claudeSearchTool(), object{"name": "read", "defer_loading": true, "input_schema": object{"type": "object"}}}
			encoded, _, err := messagesToResponses(encodedDiscovery(t, src), provider.Model{ID: test.model})
			if err != nil {
				t.Fatal(err)
			}
			got := parsed(t, string(encoded))
			input, tools := array(got["input"]), array(got["tools"])
			if len(input) < 7 || obj(array(obj(input[3])["content"])[0])["text"] != "Skill is now available" {
				t.Fatalf("system text was not preserved: %s", encoded)
			}
			var skill object
			after := 4
			if test.native {
				if len(tools) != 1 || obj(tools[0])["type"] != "tool_search" || obj(input[2])["type"] != "tool_search_output" {
					t.Fatalf("native search did not remain intact: %s", encoded)
				}
				item := obj(input[4])
				if item["type"] != "additional_tools" || item["role"] != "developer" || len(array(item["tools"])) != 1 {
					t.Fatalf("missing in-place Responses tool declaration: %s", encoded)
				}
				skill = obj(array(item["tools"])[0])
				after++
			} else {
				if len(tools) != 3 || obj(tools[1])["name"] != "read" || obj(input[2])["type"] != "function_call_output" {
					t.Fatalf("compatible tool loading did not remain intact: %s", encoded)
				}
				skill = obj(tools[2])
			}
			definition := obj(obj(parsed(t, addition)["tool"])["definition"])
			want := object{"type": "function", "name": "Skill", "description": "Run a skill", "parameters": definition["input_schema"], "strict": false}
			if !reflect.DeepEqual(skill, want) ||
				obj(array(obj(input[after])["content"])[0])["text"] != "after addition" ||
				obj(input[after+1])["call_id"] != "a" || obj(input[after+2])["call_id"] != "a" ||
				obj(got["prompt_cache_options"])["mode"] != "implicit" {
				t.Fatalf("tool definition, message order, call history or cache mode changed: %s", encoded)
			}
		})
	}
}

func TestMessagesInlineToolAdditionRejectsMalformedDefinitions(t *testing.T) {
	for _, test := range []struct{ role, tool, want string }{
		{"system", `{"type":"unknown"}`, "requires a tool_definition"},
		{"system", `{"type":"tool_definition","definition":{"name":"later","defer_loading":true}}`, "requires an immediately available tool"},
		{"user", `{"type":"tool_definition","definition":{"name":"Skill"}}`, "cannot be converted"},
	} {
		body := `{"messages":[{"role":"` + test.role + `","content":[{"type":"tool_addition","tool":` + test.tool + `}]}]}`
		_, _, err := messagesToResponses([]byte(body), provider.Model{ID: "gpt-6.1-terra"})
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("expected %q, got %v", test.want, err)
		}
	}
}

func TestMessagesToolLoadingRejectsUnknownReferencesAndInvalidCacheMarkers(t *testing.T) {
	for _, test := range []struct {
		name, tools, content, want string
	}{
		{"unknown", `[]`, `[{"type":"tool_reference","tool_name":"missing"}]`, "unknown tool reference"},
		{"missing name", `[]`, `[{"type":"tool_reference"}]`, "unknown tool reference"},
		{"placeholder", `[{"name":"DeferredToolPlaceholder"}]`, `[{"type":"tool_reference","tool_name":"DeferredToolPlaceholder"}]`, "unknown tool reference"},
		{"unloaded marker", `[{"name":"later","defer_loading":true,"cache_control":{"type":"invalid"}}]`, `[{"type":"text","text":"ok"}]`, "tools[0]"},
		{"loaded marker", `[{"name":"later","defer_loading":true,"cache_control":{"type":"invalid"}}]`, `[{"type":"tool_reference","tool_name":"later"}]`, "tools[0]"},
		{"placeholder marker", `[{"name":"DeferredToolPlaceholder","cache_control":{"type":"invalid"}}]`, `[{"type":"text","text":"ok"}]`, "tools[0]"},
		{"reference marker", `[{"name":"later","defer_loading":true}]`, `[{"type":"tool_reference","tool_name":"later","cache_control":{"type":"invalid"}}]`, "cache marker requires"},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := `{"tools":` + test.tools + `,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"s1","content":` + test.content + `}]}]}`
			_, _, err := messagesToResponses([]byte(body), provider.Model{ID: "test"})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected %q, got %v", test.want, err)
			}
		})
	}
}

func TestMessagesToolLoadingLeavesOrdinaryResultsUnchanged(t *testing.T) {
	body := `{"stream":true,"tools":[{"name":"find","description":"An ordinary tool","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"ordinary","is_error":true,"cache_control":{"type":"ephemeral"},"content":[{"type":"text","text":"first"},{"type":"image","source":{"type":"url","url":"https://example.com/result.png"}},{"type":"text","text":"last"}]}]}]}`
	src := parsed(t, body)
	original := parsed(t, body)
	loading, err := resolveMessagesTools(src)
	if err != nil || !reflect.DeepEqual(src, original) || !reflect.DeepEqual(loading, original["tools"]) {
		t.Fatal("ordinary request mutated by loading pass", src, err)
	}
	encoded, stream, err := messagesToResponses([]byte(body), provider.Model{ID: "test"})
	if err != nil || !stream {
		t.Fatal("ordinary result rejected", string(encoded), err)
	}
	output := array(obj(array(parsed(t, string(encoded))["input"])[0])["output"])
	if len(output) != 4 || obj(output[0])["text"] != "[Tool error]" || obj(output[1])["text"] != "first" || obj(output[2])["image_url"] != "https://example.com/result.png" || obj(output[3])["text"] != "last" || obj(output[3])["prompt_cache_breakpoint"] != nil {
		t.Fatal("ordinary mixed result/cache boundary changed", output)
	}
}

func TestMessagesToolStrictCapability(t *testing.T) {
	for _, supported := range []bool{false, true} {
		for _, strict := range []string{"", `,"strict":false`, `,"strict":true`, `,"strict":"true"`} {
			body := `{"tools":[{"name":"read","input_schema":{"type":"object","properties":{},"additionalProperties":false}` + strict + `}],"messages":[{"role":"user","content":"hi"}]}`
			encoded, _, err := messagesToResponses([]byte(body), provider.Model{ID: "test", StructuredOutputs: supported})
			wantStrict := strict == `,"strict":true`
			if strict == `,"strict":"true"` || (wantStrict && !supported) {
				if err == nil {
					t.Fatal("unsupported strictness accepted", body)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if obj(array(parsed(t, string(encoded))["tools"])[0])["strict"] != wantStrict {
				t.Fatal("tool strictness was not preserved", string(encoded))
			}
		}
	}
}

func TestMessagesBridgeRejectsUnsupportedExperimentalSemantics(t *testing.T) {
	for _, key := range []string{"context_management", "container", "mcp_servers", "inference_geo", "speed"} {
		body, _ := json.Marshal(object{key: object{}, "messages": []any{object{"role": "user", "content": "hi"}}})
		if _, _, err := messagesToResponses(body, provider.Model{ID: "test"}); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("%s silently discarded: %v", key, err)
		}
	}

	body := `{"tools":[{"name":"run","allowed_callers":["code_execution_20260120"]}],"messages":[{"role":"user","content":"hi"}]}`
	if _, _, err := messagesToResponses([]byte(body), provider.Model{ID: "test"}); err == nil || !strings.Contains(err.Error(), "allowed_callers") {
		t.Fatal("programmatic execution semantics silently discarded", err)
	}
}

func TestMessagesContextManagementPreservesReasoningReplay(t *testing.T) {
	reasoning := object{
		"type": "reasoning", "id": "rs_1", "encrypted_content": "opaque",
		"summary": []any{object{"type": "summary_text", "text": "Thinking"}},
	}
	src := object{
		"stream": true,
		"messages": []any{
			object{"role": "user", "content": "first"},
			object{"role": "assistant", "content": []any{
				object{"type": "thinking", "thinking": "Thinking", "signature": reasoningSignature(reasoning)},
				object{"type": "tool_use", "id": "call_1", "name": "read", "input": object{"n": json.Number("9007199254740993")}},
			}},
			object{"role": "user", "content": []any{
				object{"type": "tool_result", "tool_use_id": "call_1", "content": "result"},
			}},
		},
	}
	body, err := json.Marshal(src)
	if err != nil {
		t.Fatal(err)
	}
	baseline, _, err := messagesToResponses(body, provider.Model{ID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, edits := range []any{
		[]any{},
		[]any{object{"type": "clear_thinking_20251015", "keep": "all"}},
	} {
		src["context_management"] = object{"edits": edits}
		body, err := json.Marshal(src)
		if err != nil {
			t.Fatal(err)
		}
		encoded, stream, err := messagesToResponses(body, provider.Model{ID: "test"})
		if err != nil || !stream {
			t.Fatal("Claude Code retention configuration rejected", err)
		}
		if !reflect.DeepEqual(parsed(t, string(encoded)), parsed(t, string(baseline))) {
			t.Fatal("retention configuration changed the upstream request", string(encoded))
		}
		input := array(parsed(t, string(encoded))["input"])
		if !reflect.DeepEqual(obj(input[1]), reasoning) {
			t.Fatal("encrypted reasoning replay was not retained", input)
		}
	}
}

func TestMessagesContextManagementRejectsUnsupportedEdits(t *testing.T) {
	for _, config := range []string{
		`true`,
		`[]`,
		`{}`,
		`{"edits":null}`,
		`{"edits":{}}`,
		`{"edits":[],"extra":true}`,
		`{"edits":[null]}`,
		`{"edits":[{"type":"clear_thinking_20251015"}]}`,
		`{"edits":[{"type":"clear_thinking_20251015","keep":"none"}]}`,
		`{"edits":[{"type":"clear_thinking_20251015","keep":{"type":"thinking_turns","value":1}}]}`,
		`{"edits":[{"type":"clear_thinking_20251015","keep":"all","extra":true}]}`,
		`{"edits":[{"type":"clear_tool_uses_20250919"}]}`,
		`{"edits":[{"type":"compact_20260112"}]}`,
		`{"edits":[{"type":"clear_thinking_20251015","keep":"all"},{"type":"compact_20260112"}]}`,
	} {
		t.Run(config, func(t *testing.T) {
			body := `{"context_management":` + config + `,"messages":[{"role":"user","content":"hi"}]}`
			if _, _, err := messagesToResponses([]byte(body), provider.Model{ID: "test"}); err == nil || !strings.Contains(err.Error(), "context_management") {
				t.Fatal("unsupported context management accepted", err)
			}
		})
	}
	body := `{"messages":[{"role":"user","content":"hi","context_management":{"edits":[]}}]}`
	if _, _, err := messagesToResponses([]byte(body), provider.Model{ID: "test"}); err == nil || !strings.Contains(err.Error(), "message context_management") {
		t.Fatal("per-message context management accepted", err)
	}
}
