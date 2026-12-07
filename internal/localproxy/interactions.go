package localproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

const (
	interactionsMessagesThoughtPrefix  = "copilotchat-interactions:"
	interactionsResponsesThoughtPrefix = "copilotchat-interactions-v1:"
	skipThoughtSignature               = "skip_thought_signature_validator"
)

type interactionsError struct {
	status  int
	message string
}

func (e *interactionsError) Error() string { return e.message }

func interactionsErrorStatus(err error) int {
	var ie *interactionsError
	if errors.As(err, &ie) && ie.status >= 400 {
		return ie.status
	}
	return 502
}

func encodeInteractionsThought(prefix, modelID, signature, summary string) string {
	payload := object{}
	if modelID != "" {
		payload["model"] = modelID
	}
	if signature != "" {
		payload["signature"] = signature
	}
	if summary != "" {
		payload["summary"] = summary
	}
	return encodeZlibEnvelope(prefix, payload)
}

func decodeInteractionsThought(prefix, expectedModel, encoded string) (signature, summary string, ok bool, err error) {
	item, matched, err := decodeZlibEnvelope(prefix, "Interactions thought signature", encoded)
	if !matched || err != nil {
		return "", "", matched, err
	}
	if origin := text(item["model"]); origin != "" && expectedModel != "" && origin != expectedModel {
		return "", "", false, nil
	}
	return text(item["signature"]), text(item["summary"]), true, nil
}

// interactionsThinkingLevel maps a requested reasoning effort to a level accepted
// by the Interactions API ("minimal", "low", "medium", "high", "xhigh"). When a
// model cannot disable thinking (e.g. Gemini 4 supports low..xhigh), lower values
// clamp up to the lowest supported level instead of sending an unsupported value.
func interactionsThinkingLevel(effort string, supported []string) string {
	if effort == "" || len(supported) == 0 {
		return ""
	}
	validOrder := []string{"minimal", "low", "medium", "high", "xhigh"}
	var validSupported []string
	for _, level := range validOrder {
		if slices.Contains(supported, level) {
			validSupported = append(validSupported, level)
		}
	}
	if len(validSupported) == 0 {
		return ""
	}
	if slices.Contains(validSupported, effort) {
		return effort
	}
	levels := []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
	index := slices.Index(levels, effort)
	for i := index; i >= 0; i-- {
		if slices.Contains(validSupported, levels[i]) {
			return levels[i]
		}
	}
	return validSupported[0]
}

// normalizeToolSchema produces a pure, deterministic JSON Schema safe for
// strict Gemini backends (pruning undeclared required fields, fixing Draft-04
// boolean bounds and type arrays).
func normalizeToolSchema(schema any) object {
	out := normalizeSchemaNode(schema)
	if out == nil {
		out = object{}
	}
	if _, hasType := out["type"]; !hasType {
		if _, hasAny := out["anyOf"]; !hasAny {
			if _, hasOne := out["oneOf"]; !hasOne {
				out["type"] = "object"
			}
		}
	}
	if out["type"] == "object" {
		if _, hasProps := out["properties"]; !hasProps {
			out["properties"] = object{}
		}
	}
	return out
}

func normalizeSchemaList(list []any) []any {
	out := make([]any, len(list))
	for i, elem := range list {
		out[i] = normalizeSchemaNode(elem)
	}
	return out
}

func normalizeSchemaNode(v any) object {
	if _, isBool := v.(bool); isBool {
		return object{}
	}
	src := obj(v)
	if src == nil {
		return object{}
	}
	dst := make(object, len(src))
	for k, val := range src {
		switch k {
		case "$schema", "$id", "$comment":
			continue
		case "exclusiveMinimum", "exclusiveMaximum":
			if _, isBool := val.(bool); isBool {
				continue
			}
			dst[k] = val
		case "properties", "$defs", "definitions":
			if m := obj(val); m != nil {
				copied := make(object, len(m))
				for pk, pv := range m {
					copied[pk] = normalizeSchemaNode(pv)
				}
				dst[k] = copied
			}
		case "additionalProperties":
			if _, isBool := val.(bool); isBool {
				dst[k] = val
			} else if val != nil {
				dst[k] = normalizeSchemaNode(val)
			}
		case "items":
			if list := array(val); list != nil {
				dst["prefixItems"] = normalizeSchemaList(list)
			} else if val != nil {
				dst[k] = normalizeSchemaNode(val)
			}
		case "prefixItems", "anyOf", "oneOf", "allOf":
			if list := array(val); list != nil {
				dst[k] = normalizeSchemaList(list)
			}
		case "not":
			if val != nil {
				dst[k] = normalizeSchemaNode(val)
			}
		case "type":
			if array(val) == nil {
				dst[k] = val
			}
		default:
			dst[k] = val
		}
	}
	if list := array(src["type"]); list != nil {
		branches := make([]any, 0, len(list))
		seen := make(map[string]bool, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" && !seen[s] {
				seen[s] = true
				branches = append(branches, object{"type": s})
			}
		}
		if len(branches) == 1 {
			dst["type"] = obj(branches[0])["type"]
		} else if len(branches) > 1 {
			if existing := array(dst["anyOf"]); existing != nil {
				delete(dst, "anyOf")
				allOf := append([]any(nil), array(dst["allOf"])...)
				allOf = append(allOf, object{"anyOf": existing}, object{"anyOf": branches})
				dst["allOf"] = allOf
			} else {
				dst["anyOf"] = branches
			}
		}
	}
	for _, pair := range [][2]string{{"exclusiveMinimum", "minimum"}, {"exclusiveMaximum", "maximum"}} {
		if b, ok := src[pair[0]].(bool); ok && b {
			if bound, exists := dst[pair[1]]; exists {
				dst[pair[0]] = bound
				delete(dst, pair[1])
			}
		}
	}
	// Gemini rejects any required field that is not declared in properties.
	if req := array(dst["required"]); req != nil {
		props := obj(dst["properties"])
		filtered := make([]any, 0, len(req))
		seen := make(map[string]bool, len(req))
		for _, item := range req {
			name, ok := item.(string)
			if !ok || name == "" || seen[name] {
				continue
			}
			if _, declared := props[name]; !declared {
				continue
			}
			seen[name] = true
			filtered = append(filtered, name)
		}
		if len(filtered) > 0 {
			dst["required"] = filtered
		} else {
			delete(dst, "required")
		}
	}
	if text(dst["type"]) == "object" && dst["properties"] == nil && dst["additionalProperties"] == nil {
		dst["properties"] = object{}
	}
	return dst
}

func interactionsUsageCounts(u object) (totalInput, cached, output, thought int) {
	totalInput = max(0, number(u["total_input_tokens"]))
	cached = min(max(0, number(u["total_cached_tokens"])), totalInput)
	output = max(0, number(u["total_output_tokens"]))
	thought = max(0, number(u["total_thought_tokens"]))
	return totalInput, cached, output, thought
}

func interactionsToMessagesUsage(u object) object {
	totalInput, cached, output, thought := interactionsUsageCounts(u)
	return object{
		"input_tokens":                totalInput - cached,
		"output_tokens":               output + thought,
		"cache_read_input_tokens":     cached,
		"cache_creation_input_tokens": 0,
	}
}

func interactionsToResponsesUsage(u object) object {
	totalInput, cached, output, thought := interactionsUsageCounts(u)
	billedOutput := output + thought
	return object{
		"input_tokens":          totalInput,
		"output_tokens":         billedOutput,
		"total_tokens":          totalInput + billedOutput,
		"input_tokens_details":  object{"cached_tokens": cached},
		"output_tokens_details": object{"reasoning_tokens": thought},
	}
}

func interactionsEventError(ev object) error {
	if text(ev["event_type"]) != "error" && ev["error"] == nil {
		return nil
	}
	errObj := obj(ev["error"])
	code := text(errObj["code"])
	message := text(errObj["message"])
	if message == "" {
		message = text(ev["error"])
	}
	if message == "" {
		message = "Upstream Interactions stream error"
	}
	status := 502
	if code == "invalid_request" || code == "invalid_argument" {
		status = 400
	}
	return &interactionsError{status: status, message: message}
}

func interactionsStatusError(interaction object) error {
	status := text(interaction["status"])
	switch status {
	case "completed", "requires_action", "incomplete":
		return nil
	}
	for _, raw := range array(interaction["errors"]) {
		if msg := text(obj(raw)["message"]); msg != "" {
			return &interactionsError{status: 502, message: msg}
		}
	}
	if status == "" {
		return &interactionsError{status: 502, message: "Interactions response is missing status"}
	}
	return &interactionsError{status: 502, message: "Interaction ended with status " + status}
}

func interactionsTextOrBlocks(blocks []object) any {
	hasNonText := slices.ContainsFunc(blocks, func(b object) bool { return text(b["type"]) != "text" })
	if !hasNonText {
		texts := make([]string, 0, len(blocks))
		for _, b := range blocks {
			texts = append(texts, text(b["text"]))
		}
		return strings.Join(texts, "\n\n")
	}
	out := make([]any, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, b)
	}
	return out
}

func parseDataURL(raw string) (mimeType, data string, ok bool) {
	rest, matched := strings.CutPrefix(raw, "data:")
	if !matched {
		return "", "", false
	}
	header, payload, found := strings.Cut(rest, ",")
	if !found {
		return "", "", false
	}
	if !strings.HasSuffix(header, ";base64") {
		return "", "", false
	}
	mimeType = strings.TrimSpace(strings.TrimSuffix(header, ";base64"))
	if mimeType == "" || payload == "" {
		return "", "", false
	}
	return mimeType, payload, true
}

func interactionsMediaBlock(kind, rawURL string) (object, error) {
	if mimeType, data, ok := parseDataURL(rawURL); ok {
		return object{"type": kind, "mime_type": mimeType, "data": data}, nil
	}
	if strings.HasPrefix(rawURL, "http://") || strings.HasPrefix(rawURL, "https://") {
		return object{"type": kind, "uri": rawURL}, nil
	}
	return nil, fmt.Errorf("%s requires a base64 data URL or HTTP(S) URL", kind)
}

func interactionsThoughtSummary(step object) string {
	var parts []string
	for _, raw := range array(step["summary"]) {
		item := obj(raw)
		if text(item["type"]) == "text" || item["type"] == nil {
			if s := text(item["text"]); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, "")
}

func interactionsModelOutputText(step object) string {
	if s, ok := step["content"].(string); ok {
		return s
	}
	var parts []string
	for _, raw := range array(step["content"]) {
		item := obj(raw)
		if text(item["type"]) == "text" {
			if s := text(item["text"]); s != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.Join(parts, "")
}

func interactionsFunctionArgsJSON(raw any) (string, error) {
	switch v := raw.(type) {
	case nil:
		return "{}", nil
	case string:
		if strings.TrimSpace(v) == "" {
			return "{}", nil
		}
		return v, nil
	case map[string]any:
		encoded, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return string(encoded), nil
	default:
		return "", errors.New("Interactions function_call arguments must be a JSON object")
	}
}

func readInteractionsEvents(r io.Reader, onEvent func(object) error) error {
	_, err := readSSEObjects(r, "Interactions", true, onEvent)
	return err
}

type interactionsBridgeStream interface {
	event(object) error
	isCompleted() bool
	finish() error
	fail(error)
}

func writeInteractionsBridgeResponse(
	w http.ResponseWriter,
	response *http.Response,
	stream bool,
	writeErr func(http.ResponseWriter, int, string),
	newStream func() interactionsBridgeStream,
	writeComplete func(interaction object, stream bool),
) {
	w.Header().Set("Cache-Control", "no-store")
	if response.StatusCode >= 400 {
		writeErr(w, response.StatusCode, readUpstreamError(response, "Interactions"))
		return
	}
	if isEventStream(response) {
		if stream {
			s := newStream()
			if err := readInteractionsEvents(response.Body, s.event); err != nil {
				s.fail(err)
				return
			}
			if !s.isCompleted() {
				s.fail(errors.New("Interactions stream ended before interaction.completed"))
				return
			}
			if err := s.finish(); err != nil {
				s.fail(err)
			}
			return
		}
		acc := newInteractionsAccumulator()
		if err := readInteractionsEvents(response.Body, acc.event); err != nil {
			writeErr(w, interactionsErrorStatus(err), err.Error())
			return
		}
		if !acc.completed {
			writeErr(w, 502, "Interactions stream ended before interaction.completed")
			return
		}
		writeComplete(acc.interaction(), false)
		return
	}
	parsed, errMsg := readUpstreamJSON(response, "Interactions")
	if errMsg != "" {
		writeErr(w, 502, errMsg)
		return
	}
	if err := interactionsEventError(parsed); err != nil {
		writeErr(w, interactionsErrorStatus(err), err.Error())
		return
	}
	writeComplete(parsed, stream)
}

type interactionsAccumStep struct {
	kind      string
	id        string
	name      string
	sig       strings.Builder
	summary   strings.Builder
	text      strings.Builder
	args      strings.Builder
	initArgs  object
	stopped   bool
}

type interactionsAccumulator struct {
	id        string
	model     string
	status    string
	usage     object
	errors    []any
	completed bool
	steps     map[int]*interactionsAccumStep
}

func newInteractionsAccumulator() *interactionsAccumulator {
	return &interactionsAccumulator{steps: map[int]*interactionsAccumStep{}}
}

func (a *interactionsAccumulator) event(ev object) error {
	if err := interactionsEventError(ev); err != nil {
		return err
	}
	switch text(ev["event_type"]) {
	case "interaction.created":
		if inter := obj(ev["interaction"]); inter != nil {
			if id := text(inter["id"]); id != "" {
				a.id = id
			}
			if m := text(inter["model"]); m != "" {
				a.model = m
			}
		}
	case "step.start":
		idx := number(ev["index"])
		step := obj(ev["step"])
		if step == nil {
			return nil
		}
		st := &interactionsAccumStep{
			kind:     text(step["type"]),
			id:       text(step["id"]),
			name:     text(step["name"]),
			initArgs: obj(step["arguments"]),
		}
		if sig := text(step["signature"]); sig != "" {
			st.sig.WriteString(sig)
		}
		if sum := interactionsThoughtSummary(step); sum != "" {
			st.summary.WriteString(sum)
		}
		if txt := interactionsModelOutputText(step); txt != "" {
			st.text.WriteString(txt)
		}
		a.steps[idx] = st
	case "step.delta":
		idx := number(ev["index"])
		st := a.steps[idx]
		delta := obj(ev["delta"])
		if st == nil || delta == nil {
			return nil
		}
		switch text(delta["type"]) {
		case "text":
			st.text.WriteString(text(delta["text"]))
		case "thought_summary":
			content := obj(delta["content"])
			if text(content["type"]) == "text" {
				st.summary.WriteString(text(content["text"]))
			}
		case "thought_signature":
			st.sig.WriteString(text(delta["signature"]))
		case "arguments_delta":
			st.args.WriteString(text(delta["arguments"]))
		}
	case "step.stop":
		if st := a.steps[number(ev["index"])]; st != nil {
			st.stopped = true
		}
	case "interaction.completed":
		inter := obj(ev["interaction"])
		if inter == nil {
			return errors.New("interaction.completed is missing interaction payload")
		}
		if id := text(inter["id"]); id != "" {
			a.id = id
		}
		if m := text(inter["model"]); m != "" {
			a.model = m
		}
		a.status = text(inter["status"])
		if u := obj(inter["usage"]); u != nil {
			a.usage = u
		}
		if errs := array(inter["errors"]); len(errs) > 0 {
			a.errors = errs
		}
		a.completed = true
	}
	return nil
}

func (a *interactionsAccumulator) interaction() object {
	steps := make([]any, 0, len(a.steps))
	for _, idx := range orderedInts(a.steps) {
		st := a.steps[idx]
		switch st.kind {
		case "thought":
			step := object{"type": "thought"}
			if st.sig.Len() > 0 {
				step["signature"] = st.sig.String()
			}
			if st.summary.Len() > 0 {
				step["summary"] = []any{object{"type": "text", "text": st.summary.String()}}
			}
			steps = append(steps, step)
		case "model_output":
			step := object{"type": "model_output", "content": []any{}}
			if st.text.Len() > 0 {
				step["content"] = []any{object{"type": "text", "text": st.text.String()}}
			}
			steps = append(steps, step)
		case "function_call":
			var args any
			if st.args.Len() > 0 {
				if decoded, err := decodeObject([]byte(st.args.String())); err == nil {
					args = decoded
				} else {
					args = st.args.String()
				}
			} else if st.initArgs != nil {
				args = st.initArgs
			} else {
				args = object{}
			}
			steps = append(steps, object{
				"type":      "function_call",
				"id":        st.id,
				"name":      st.name,
				"arguments": args,
			})
		}
	}
	out := object{
		"id":     a.id,
		"model":  a.model,
		"status": a.status,
		"steps":  steps,
	}
	if a.usage != nil {
		out["usage"] = a.usage
	}
	if len(a.errors) > 0 {
		out["errors"] = a.errors
	}
	return out
}
