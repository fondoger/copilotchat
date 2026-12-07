package localproxy

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/fondoger/copilotchat/internal/provider"
)

func decodeInteractionsTestRequest(t *testing.T, body []byte, err error) object {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	o, err := decodeObject(body)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestInteractionsMessagesHistoryAndMedia(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", MaxOutputTokens: 1000, ThinkingEfforts: []string{"low", "medium", "high", "xhigh"}}
	scope := interactionsReplayScope([]any{object{"name": "read"}})
	body := strings.ReplaceAll(`{
		"stream":true,"max_tokens":2000,"temperature":0.8,"top_p":0.9,"stop_sequences":["STOP"],
		"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=not-a-prompt"},{"type":"text","text":"home"}],
		"output_config":{"effort":"low","format":{"type":"json_schema","schema":{"type":"object"}}},
		"tools":[{"name":"read","input_schema":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n","ghost"]}}],
		"tool_choice":{"type":"tool","name":"read"},
		"messages":[
			{"role":"user","content":[{"type":"text","text":"look","cache_control":{"type":"ephemeral"}},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"cGRm"}}]},
			{"role":"assistant","content":[{"type":"thinking","thinking":"planning","signature":"SAME_MODEL"},{"type":"text","text":"I will read it"},{"type":"tool_use","id":"call_a","name":"read","input":{"n":9007199254740993}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_a","is_error":true,"content":[{"type":"text","text":"failed"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]},
			{"role":"system","content":"new instruction","output_config":{"effort":"max"}},
			{"role":"assistant","content":[{"type":"thinking","thinking":"foreign","signature":"OTHER_MODEL"},{"type":"tool_use","id":"call_b","name":"read","input":{}},{"type":"tool_use","id":"call_c","name":"read","input":{}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_c","content":"c"},{"type":"tool_result","tool_use_id":"call_b","content":"b"}]}
		]
	}`, "SAME_MODEL", encodeInteractionsSignature(model.ID, scope, "opaque+/="))
	body = strings.ReplaceAll(body, "OTHER_MODEL", encodeInteractionsSignature("another-model", scope, "not-gemini"))
	encoded, stream, _, err := messagesToInteractionsRequest([]byte(body), model)
	o := decodeInteractionsTestRequest(t, encoded, err)
	if !stream || o["stream"] != true || o["store"] != false || o["system_instruction"] != "home\n\nnew instruction" {
		t.Fatal(o)
	}
	if o["include"] != nil || o["stream_options"] != nil || strings.Contains(string(encoded), "cache_control") || strings.Contains(string(encoded), "billing-header") {
		t.Fatal(string(encoded))
	}
	config := obj(o["generation_config"])
	choice := obj(obj(config["tool_choice"])["allowed_tools"])
	if config["max_output_tokens"] != json.Number("1000") || config["thinking_level"] != "xhigh" || config["thinking_summaries"] != "auto" || config["temperature"] != json.Number("0.8") || config["top_p"] != json.Number("0.9") || !reflect.DeepEqual(config["stop_sequences"], []any{"STOP"}) || choice["mode"] != "any" || !reflect.DeepEqual(choice["tools"], []any{"read"}) {
		t.Fatal(config)
	}
	if fmt := obj(o["response_format"]); fmt["type"] != "text" || fmt["mime_type"] != "application/json" || obj(fmt["schema"])["type"] != "object" {
		t.Fatal(fmt)
	}
	input := array(o["input"])
	var kinds []string
	for _, v := range input {
		kinds = append(kinds, text(obj(v)["type"]))
	}
	want := []string{"user_input", "thought", "model_output", "function_call", "function_result", "thought", "function_call", "function_call", "function_result", "function_result"}
	if !reflect.DeepEqual(kinds, want) {
		t.Fatal(kinds)
	}
	pdf := obj(array(obj(input[0])["content"])[1])
	if pdf["type"] != "document" || pdf["mime_type"] != "application/pdf" || pdf["data"] != "cGRm" || obj(input[1])["signature"] != "opaque+/=" || obj(input[5])["signature"] != "skip_thought_signature_validator" {
		t.Fatal(input)
	}
	call, result := obj(input[3]), obj(input[4])
	image := obj(array(result["result"])[1])
	if call["id"] != "call_a" || obj(call["arguments"])["n"] != json.Number("9007199254740993") || result["name"] != "read" || result["call_id"] != "call_a" || result["is_error"] != true || image["type"] != "image" || image["data"] != "AAAA" || obj(input[8])["call_id"] != "call_c" || obj(input[9])["call_id"] != "call_b" {
		t.Fatal(input)
	}
}

func TestInteractionsMessagesDeferredDiscoveryRemainsInHistory(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon"}
	const tools = `"tools":[{"name":"ToolSearch","input_schema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}},{"name":"report","defer_loading":true,"strict":true,"input_schema":{"type":"object","properties":{"size":{"type":"integer"}}}}]`
	const start = `{"role":"user","content":"Find the report tool"}`
	bodyA := `{"messages":[` + start + `],` + tools + `}`
	encodedA, _, initialState, err := messagesToInteractionsRequest([]byte(bodyA), model)
	a := decodeInteractionsTestRequest(t, encodedA, err)
	bodyB := `{"messages":[` + start + `,
		{"role":"assistant","content":[{"type":"tool_use","id":"search","name":"ToolSearch","input":{"query":"report"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"search","content":[{"type":"tool_reference","tool_name":"report"}]}]},
		{"role":"assistant","content":[{"type":"thinking","signature":"DEFERRED_SIGNATURE"},{"type":"tool_use","id":"invoke","name":"report","input":{"size":9007199254740993}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"invoke","is_error":true,"content":"size unavailable"}]}],` + tools + `}`
	bodyB = strings.Replace(bodyB, "DEFERRED_SIGNATURE", encodeInteractionsSignature(model.ID, initialState.scope, "signed-deferred"), 1)
	encodedB, _, state, err := messagesToInteractionsRequest([]byte(bodyB), model)
	b := decodeInteractionsTestRequest(t, encodedB, err)
	input := array(b["input"])
	if !reflect.DeepEqual(a["tools"], b["tools"]) || !reflect.DeepEqual(array(a["input"]), input[:1]) {
		t.Fatal(string(encodedA), string(encodedB))
	}
	if !strings.Contains(text(obj(input[3])["result"]), `Loaded deferred tool "report".`) || !strings.Contains(text(obj(input[6])["result"]), `"size":{"type":"integer"}`) {
		t.Fatal(input)
	}
	call, result := obj(input[5]), obj(input[6])
	if obj(input[4])["signature"] != "signed-deferred" || call["name"] != "invoke_deferred_tool" || result["name"] != call["name"] || result["call_id"] != call["id"] || result["is_error"] != true {
		t.Fatal(call, result)
	}
	reply, err := state.messagesCall(text(call["id"]), text(call["name"]), obj(call["arguments"]))
	if err != nil || reply["name"] != "report" || reply["id"] != "invoke" || obj(reply["input"])["size"] != json.Number("9007199254740993") {
		t.Fatal(reply, err)
	}
	if _, err := state.messagesCall("id", "invoke_deferred_tool", object{"name": "not-loaded", "arguments": object{}}); err == nil {
		t.Fatal("undeclared deferred invocation passed through to the client")
	}

	changedBody := strings.Replace(bodyB, `"defer_loading":true,"strict":true,`, "", 1)
	changed, _, _, err := messagesToInteractionsRequest([]byte(changedBody), model)
	changedInput := array(decodeInteractionsTestRequest(t, changed, err)["input"])
	if obj(changedInput[4])["signature"] != interactionsSkipSignature || obj(changedInput[5])["name"] != "report" {
		t.Fatalf("a signature was replayed under changed tool routing: %s", changed)
	}

	const addition = `{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"publish","input_schema":{"type":"object"}}}}]}`
	bodyC := strings.Replace(bodyB, `],`+tools, `,`+addition+`],`+tools, 1)
	encodedC, _, _, err := messagesToInteractionsRequest([]byte(bodyC), model)
	c := decodeInteractionsTestRequest(t, encodedC, err)
	nextInput := array(c["input"])
	if !reflect.DeepEqual(b["tools"], c["tools"]) || b["system_instruction"] != c["system_instruction"] || len(nextInput) != len(input)+1 || !reflect.DeepEqual(input, nextInput[:len(input)]) {
		t.Fatal(string(encodedB), string(encodedC))
	}
	added := obj(nextInput[len(input)])
	if added["type"] != "user_input" || !strings.Contains(text(obj(array(added["content"])[0])["text"]), `Loaded deferred tool "publish".`) {
		t.Fatal(added)
	}
}

func TestInteractionsResponsesDiscoveryAndSignedReplay(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon", ThinkingEfforts: []string{"low", "medium", "high", "xhigh"}}
	const tools = `"tools":[{"type":"tool_search","execution":"client","parameters":{"type":"object"}},{"type":"function","name":"direct","parameters":{"type":"object"}}]`
	const user = `{"role":"user","content":[{"type":"input_text","text":"Find the patcher"},{"type":"input_image","image_url":"data:image/png;base64,AAAA"},{"type":"input_file","filename":"notes.pdf","file_data":"cGRm"}]}`
	initial, _, initialState, err := responsesToInteractionsRequest([]byte(`{"reasoning":{"effort":"minimal"},"input":[`+user+`],`+tools+`}`), model)
	a := decodeInteractionsTestRequest(t, initial, err)
	if obj(a["generation_config"])["thinking_level"] != "low" {
		t.Fatal(a)
	}
	searchAlias := initialState.search.names[searchIdentity()]
	search, err := initialState.responsesCall("search_opaque", searchAlias, `{"query":"patcher"}`, object{"query": "patcher"})
	if err != nil || search["call_id"] != "search_opaque" || search["type"] != "tool_search_call" || search["execution"] != "client" || obj(search["arguments"])["query"] != "patcher" {
		t.Fatal(search, err)
	}
	searchJSON, _ := json.Marshal(search)
	body := `{"input":[` + user + `,
		{"type":"reasoning","encrypted_content":"SIGNATURE","summary":[{"type":"summary_text","text":"searching"}]},` + string(searchJSON) + `,
		{"type":"tool_search_output","execution":"client","call_id":"search_opaque","status":"completed","tools":[{"type":"namespace","name":"work","tools":[{"type":"custom","name":"patch","format":{"type":"text"}},{"type":"function","name":"inspect","parameters":{"type":"object"}}]}]},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Found it"}]},
		{"type":"custom_tool_call","namespace":"work","name":"patch","call_id":"patch_opaque","input":"the patch"},
		{"type":"custom_tool_call_output","call_id":"patch_opaque","output":[{"type":"input_image","image_url":"https://example.com/out.png"}]}],
	   "tool_choice":{"type":"function","name":"direct"},` + tools + `}`
	body = strings.ReplaceAll(body, "SIGNATURE", encodeInteractionsSignature(model.ID, initialState.scope, "native-opaque"))
	encoded, stream, state, err := responsesToInteractionsRequest([]byte(body), model)
	b := decodeInteractionsTestRequest(t, encoded, err)
	in := array(b["input"])
	if stream || !reflect.DeepEqual(a["tools"], b["tools"]) || !reflect.DeepEqual(array(a["input"]), in[:1]) || obj(in[1])["signature"] != "native-opaque" || obj(array(obj(in[1])["summary"])[0])["text"] != "searching" {
		t.Fatal(string(initial), string(encoded))
	}
	patchAlias := state.search.names[toolIdentity{namespace: "work", name: "patch", kind: "custom"}]
	if obj(in[2])["name"] != searchAlias || obj(in[3])["name"] != searchAlias || !strings.Contains(text(obj(in[3])["result"]), patchAlias) || obj(in[5])["signature"] != "skip_thought_signature_validator" {
		t.Fatal(in)
	}
	call, result := obj(in[6]), obj(in[7])
	if call["id"] != "patch_opaque" || call["name"] != "invoke_deferred_tool" || obj(call["arguments"])["name"] != patchAlias || result["name"] != call["name"] || obj(array(result["result"])[0])["uri"] != "https://example.com/out.png" {
		t.Fatal(call, result)
	}
	direct := obj(obj(obj(b["generation_config"])["tool_choice"])["allowed_tools"])
	if direct["mode"] != "any" || !reflect.DeepEqual(direct["tools"], []any{"direct"}) {
		t.Fatal(direct)
	}
	if _, err := state.responsesCall("patch_new", text(call["name"]), "", obj(call["arguments"])); err == nil {
		t.Fatal("tool outside the native allowed set passed to the client")
	}
	// The same model-facing call is restored to Codex's namespace and custom
	// input after changing the current tool_choice to that deferred target.
	forced := strings.ReplaceAll(body, `"tool_choice":{"type":"function","name":"direct"}`, `"tool_choice":{"type":"custom","namespace":"work","name":"patch"}`)
	forcedRequest, _, state, err := responsesToInteractionsRequest([]byte(forced), model)
	c := decodeInteractionsTestRequest(t, forcedRequest, err)
	forcedChoice := obj(obj(obj(c["generation_config"])["tool_choice"])["allowed_tools"])
	if !reflect.DeepEqual(forcedChoice["tools"], []any{"invoke_deferred_tool"}) {
		t.Fatal(forcedChoice)
	}
	patch, err := state.responsesCall("patch_new", text(call["name"]), "", obj(call["arguments"]))
	if err != nil || patch["type"] != "custom_tool_call" || patch["namespace"] != "work" || patch["name"] != "patch" || patch["call_id"] != "patch_new" || patch["input"] != "the patch" {
		t.Fatal(patch, err)
	}
	inspect := state.search.names[toolIdentity{namespace: "work", name: "inspect", kind: "function"}]
	if !state.deferred.deferred[inspect] {
		t.Fatal("inspect is not loaded")
	}
	if _, err := state.responsesCall("inspect_new", text(call["name"]), "", object{"name": inspect, "arguments": object{}}); err == nil || !strings.Contains(err.Error(), "outside tool_choice") {
		t.Fatalf("another loaded tool must be rejected by the forced choice: %v", err)
	}
}

func TestInteractionsRejectsOrphanToolResults(t *testing.T) {
	model := provider.Model{ID: "gemini-4-neon"}
	_, _, _, messagesErr := messagesToInteractionsRequest([]byte(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"orphan","content":"result"}]}]}`), model)
	_, _, _, responsesErr := responsesToInteractionsRequest([]byte(`{"input":[{"type":"function_call_output","call_id":"orphan","output":"result"}]}`), model)
	if messagesErr == nil || responsesErr == nil {
		t.Fatal(messagesErr, responsesErr)
	}
}
