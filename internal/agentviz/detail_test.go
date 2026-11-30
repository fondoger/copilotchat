package agentviz

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDetailWirePreservesLargeToolNumbers(t *testing.T) {
	d := TurnDetail{Instruction: json.RawMessage(`[{"type":"text","text":"<script>untrusted</script>"}]`), Calls: []ToolCall{{ID: "call", Input: json.RawMessage(`{"n":9007199254740993,"cache_control":"data"}`), Result: json.RawMessage(`"plain result"`)}}}
	encoded, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	// The browser uses ordinary JSON.parse: a payload string must retain all
	// digits without needing a custom JSON parser or an unsafe HTML renderer.
	var wire struct {
		Instruction string
		Calls       []struct{ Input, Result string }
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wire.Calls[0].Input, "9007199254740993") || wire.Calls[0].Result != "plain result" || !strings.Contains(wire.Instruction, "<script>untrusted</script>") {
		t.Fatalf("wire=%s", encoded)
	}
}

func TestDetailWirePreservesIndividualToolDefinitions(t *testing.T) {
	d := TurnDetail{Tools: json.RawMessage(`[
		{"name":"Read","description":"First line\nSecond line","input_schema":{"properties":{"n":{"const":9007199254740993}}}},
		{"type":"namespace","name":"files","tools":[{"type":"function","name":"write"}]},
		{"type":"function","function":{"name":"lookup"}},
		{"name":"Read","description":"Updated definition"},
		{"type":"web_search"}
	]`)}
	encoded, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Tools []toolDefinition
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	want := []string{"Read", "files.write", "lookup", "Read", "web_search"}
	if len(wire.Tools) != len(want) {
		t.Fatalf("tools = %+v", wire.Tools)
	}
	for i, name := range want {
		if wire.Tools[i].Name != name {
			t.Errorf("tool %d = %q, want %q", i, wire.Tools[i].Name, name)
		}
	}
	if !strings.Contains(wire.Tools[0].Definition, "9007199254740993") ||
		strings.Contains(wire.Tools[0].Definition, "Updated definition") ||
		!strings.Contains(wire.Tools[3].Definition, "Updated definition") ||
		strings.Contains(wire.Tools[1].Definition, "namespace") {
		t.Fatalf("definitions are not separate or lost original JSON: %+v", wire.Tools)
	}
}

func detailTools(t *testing.T, s *Store, id string) []toolDefinition {
	t.Helper()
	d, ok := s.Detail(id, epoch.Add(time.Minute))
	if !ok {
		t.Fatal("turn detail not found")
	}
	encoded, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct{ Tools []toolDefinition }
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	return wire.Tools
}

func TestDetailMarksClaudeDeferredToolsFromLaterRequests(t *testing.T) {
	s := New()
	h := http.Header{"X-Claude-Code-Session-Id": {"claude-deferred"}}
	history := []any{user("Look up tomorrow's events")}
	tools := []any{object{"name": "ToolSearch"}, object{"name": "Read", "defer_loading": false}}
	begin := func(at time.Time) *Capture {
		t.Helper()
		c := s.Begin("profile", "/v1/messages", h, raw(object{"model": "claude", "messages": history, "tools": tools}), at)
		if c == nil {
			t.Fatal("request was not captured")
		}
		return c
	}
	first := begin(epoch)
	search := object{"type": "tool_use", "name": "ToolSearch", "id": "search_1", "input": object{"query": "calendar"}}
	complete(first, epoch.Add(time.Second), "tool_use", search)
	history = append(history, assistant(search), object{"role": "user", "content": []any{
		object{"type": "tool_result", "tool_use_id": "search_1", "content": []any{object{"type": "tool_reference", "tool_name": "mcp__calendar__lookup"}}},
	}})
	tools = append(tools, object{"name": "mcp__calendar__lookup", "defer_loading": true, "input_schema": object{"type": "object"}})
	next := begin(epoch.Add(2 * time.Second))
	complete(next, epoch.Add(3*time.Second), "end_turn", textBlock("Done"))

	got := detailTools(t, s, first.turn.ID)
	if len(got) != 3 || got[0].Name != "ToolSearch" || got[0].Deferred || got[1].Name != "Read" || got[1].Deferred ||
		got[2].Name != "mcp__calendar__lookup" || !got[2].Deferred || !strings.Contains(got[2].Definition, `"input_schema"`) {
		t.Fatalf("Claude tool definitions = %+v", got)
	}
}

func TestDetailIncludesCodexToolSearchSchemas(t *testing.T) {
	s := New()
	h := http.Header{"Thread-Id": {"codex-deferred"}}
	first := s.Begin("profile", "/responses", h, []byte(`{"model":"codex","tools":[{"type":"tool_search","execution":"client"}],"input":[{"role":"user","content":"Look up calendar events"}]}`), epoch)
	if first == nil {
		t.Fatal("initial request was not captured")
	}
	w := first.Wrap(httptest.NewRecorder())
	_, _ = w.Write([]byte(`{"id":"resp_search","status":"completed","output":[{"type":"tool_search_call","execution":"client","call_id":"search_1","arguments":{"query":"calendar"}}]}`))
	first.Finish(epoch.Add(time.Second), nil)

	const lookup = `{"type":"function","name":"lookup","parameters":{"properties":{"id":{"const":9007199254740993}}}}`
	body := []byte(`{"model":"codex","tools":[{"type":"tool_search","execution":"client"}],"input":[
		{"role":"user","content":"Look up calendar events"},
		{"type":"tool_search_call","execution":"client","call_id":"search_1","arguments":{"query":"calendar"}},
		{"type":"tool_search_output","execution":"client","call_id":"search_1","status":"completed","tools":[{"type":"namespace","name":"calendar","tools":[` + lookup + `]}]},
		{"type":"tool_search_call","execution":"client","call_id":"search_2","arguments":{"query":"calendar events"}},
		{"type":"tool_search_output","execution":"client","call_id":"search_2","status":"completed","tools":[{"type":"namespace","name":"calendar","tools":[` + lookup + `,{"type":"function","name":"list","defer_loading":true}]}]}
	]}`)
	if c := s.Begin("profile", "/responses", h, body, epoch.Add(2*time.Second)); c == nil || c.turn.ID != first.turn.ID {
		t.Fatal("tool search results did not continue the captured turn")
	}

	got := detailTools(t, s, first.turn.ID)
	if len(got) != 3 || got[0].Name != "tool_search" || got[0].Deferred || got[1].Name != "calendar.lookup" || !got[1].Deferred ||
		got[2].Name != "calendar.list" || !got[2].Deferred || !strings.Contains(got[1].Definition, "9007199254740993") || strings.Contains(got[1].Definition, "defer_loading") {
		t.Fatalf("Codex tool definitions = %+v", got)
	}
}

func TestCacheLevelsRespectFixedBoundaries(t *testing.T) {
	for _, tc := range []struct {
		rate  float64
		level int
	}{{0, 1}, {.74999, 1}, {.75, 2}, {.89999, 2}, {.90, 3}, {.94999, 3}, {.95, 4}, {1, 4}} {
		sess := sessionAt("s", 0)
		sess.Turns[0].CacheHitRate = tc.rate
		sess.Turns[0].ToolCount = 1000
		s := Snapshot{Sessions: []SessionSummary{sess}}
		layout(&s)
		if got := s.Sessions[0].Turns[0].Level; got != tc.level {
			t.Fatalf("rate %v: level %d, want %d", tc.rate, got, tc.level)
		}
	}
}
