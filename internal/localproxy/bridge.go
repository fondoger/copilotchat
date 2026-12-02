package localproxy

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/fondoger/copilotchat/internal/provider"
	eventsse "github.com/fondoger/copilotchat/internal/sse"
)

type object = map[string]any

func text(v any) string { s, _ := v.(string); return s }
func obj(v any) object  { o, _ := v.(map[string]any); return o }
func array(v any) []any { a, _ := v.([]any); return a }
func number(v any) int  { n, _ := v.(json.Number); i, _ := n.Int64(); return int(i) }

func decodeObject(data []byte) (object, error) {
	var o object
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber() // Tool arguments and schemas may contain integers above 2^53.
	err := d.Decode(&o)
	if err == nil && o == nil {
		err = errors.New("expected a JSON object")
	}
	if err == nil {
		var extra any
		if d.Decode(&extra) != io.EOF {
			err = errors.New("expected exactly one JSON object")
		}
	}
	return o, err
}

func orderedInts[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

const envelopeZlib = "z1:"

// encodeZlibEnvelope encodes a JSON object with optional Huffman zlib compression
// when compression actually shrinks the raw base64 representation.
func encodeZlibEnvelope(prefix string, payload object) string {
	data, _ := json.Marshal(payload)
	var compressed bytes.Buffer
	writer, _ := zlib.NewWriterLevel(&compressed, zlib.HuffmanOnly)
	_, _ = writer.Write(data)
	_ = writer.Close()
	if len(envelopeZlib)+base64.RawStdEncoding.EncodedLen(compressed.Len()) < base64.RawStdEncoding.EncodedLen(len(data)) {
		return prefix + envelopeZlib + base64.RawStdEncoding.EncodeToString(compressed.Bytes())
	}
	return prefix + base64.RawStdEncoding.EncodeToString(data)
}

func decodeZlibEnvelope(prefix, label, encoded string) (object, bool, error) {
	body, matched := strings.CutPrefix(encoded, prefix)
	if !matched {
		return nil, false, nil
	}
	body, compressed := strings.CutPrefix(body, envelopeZlib)
	data, err := base64.RawStdEncoding.DecodeString(body)
	if err != nil {
		return nil, true, fmt.Errorf("invalid %s", label)
	}
	if compressed {
		reader, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, true, fmt.Errorf("invalid %s", label)
		}
		defer reader.Close()
		data, err = io.ReadAll(io.LimitReader(reader, MaxBody+1))
		if err != nil {
			return nil, true, fmt.Errorf("invalid %s", label)
		}
		if len(data) > MaxBody {
			return nil, true, fmt.Errorf("%s exceeds 32 MiB", label)
		}
	}
	item, err := decodeObject(data)
	if err != nil {
		return nil, true, fmt.Errorf("invalid %s", label)
	}
	return item, true, nil
}

func isEventStream(r *http.Response) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "text/event-stream")
}

func readUpstreamError(r *http.Response, label string) string {
	data, _ := io.ReadAll(io.LimitReader(r.Body, MaxBody))
	parsed, _ := decodeObject(data)
	if message := text(obj(parsed["error"])["message"]); message != "" {
		return message
	}
	return fmt.Sprintf("Upstream %s request failed (%d)", label, r.StatusCode)
}

func readUpstreamJSON(r *http.Response, label string) (object, string) {
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxBody+1))
	if err != nil || len(data) > MaxBody {
		return nil, fmt.Sprintf("Could not read %s reply", label)
	}
	parsed, err := decodeObject(data)
	if err != nil {
		return nil, fmt.Sprintf("Provider returned invalid %s JSON", label)
	}
	return parsed, ""
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func writeSSEEvent(w http.ResponseWriter, kind string, value object) error {
	w.Header().Set("Content-Type", "text/event-stream")
	value["type"] = kind
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

func anthropicMessageStart(id, model string, usage object) object {
	if id == "" {
		id = "msg_" + provider.RequestID()
	}
	if usage == nil {
		usage = object{"input_tokens": 0, "output_tokens": 0, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
	}
	return object{
		"message": object{
			"id": id, "type": "message", "role": "assistant", "model": model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": usage,
		},
	}
}

func anthropicSignatureDelta(index int, signature string) object {
	return object{"index": index, "delta": object{"type": "signature_delta", "signature": signature}}
}

func anthropicMessageDelta(stopReason, usage any) object {
	return object{"delta": object{"stop_reason": stopReason, "stop_sequence": nil}, "usage": usage}
}

type responsesEmitter struct {
	w         http.ResponseWriter
	model     string
	id        string
	streaming bool
	started   bool
	sequence  int
}

func (e *responsesEmitter) send(kind string, value object) error {
	if !e.streaming {
		return nil
	}
	value["sequence_number"] = e.sequence
	e.sequence++
	return writeSSEEvent(e.w, kind, value)
}

func (e *responsesEmitter) snapshot(status string) object {
	return responseSnapshot(e.id, e.model, status)
}

func (e *responsesEmitter) emitStart() error {
	if err := e.send("response.created", object{"response": e.snapshot("in_progress")}); err != nil {
		return err
	}
	return e.send("response.in_progress", object{"response": e.snapshot("in_progress")})
}

func responsesEmptyPart(refusal bool) object {
	if refusal {
		return object{"type": "refusal", "refusal": ""}
	}
	return object{"type": "output_text", "text": "", "annotations": []any{}}
}

func (e *responsesEmitter) emitMessagePartClose(outIdx int, itemID string, part object, suffix string) error {
	isRefusal := text(part["type"]) == "refusal"
	kind, field, full := "response.output_text", "text", text(part["text"])
	if isRefusal {
		kind, field, full = "response.refusal", "refusal", text(part["refusal"])
	}
	if suffix != "" {
		if err := e.send(kind+".delta", object{"item_id": itemID, "output_index": outIdx, "content_index": 0, "delta": suffix}); err != nil {
			return err
		}
	}
	for i, annotation := range array(part["annotations"]) {
		if err := e.send("response.output_text.annotation.added", object{
			"item_id": itemID, "output_index": outIdx, "content_index": 0, "annotation_index": i, "annotation": annotation,
		}); err != nil {
			return err
		}
	}
	doneFields := object{"item_id": itemID, "output_index": outIdx, "content_index": 0, field: full}
	if !isRefusal {
		annotations := part["annotations"]
		if annotations == nil {
			annotations = []any{}
		}
		doneFields["annotations"] = annotations
	}
	if err := e.send(kind+".done", doneFields); err != nil {
		return err
	}
	return e.send("response.content_part.done", object{"item_id": itemID, "output_index": outIdx, "content_index": 0, "part": part})
}

func (e *responsesEmitter) emitToolItem(outIdx int, item object, field, eventPrefix string) error {
	initial := cloneToolObject(item)
	initial[field], initial["status"] = "", "in_progress"
	if err := e.send("response.output_item.added", object{"output_index": outIdx, "item": initial}); err != nil {
		return err
	}
	val := text(item[field])
	if val != "" {
		if err := e.send(eventPrefix+".delta", object{"item_id": item["id"], "output_index": outIdx, "delta": val}); err != nil {
			return err
		}
	}
	if err := e.send(eventPrefix+".done", object{"item_id": item["id"], "output_index": outIdx, field: val}); err != nil {
		return err
	}
	return e.send("response.output_item.done", object{"output_index": outIdx, "item": item})
}

func (e *responsesEmitter) emitOutputItem(outIdx int, item object) error {
	switch text(item["type"]) {
	case "message":
		part := obj(array(item["content"])[0])
		isRefusal := text(part["type"]) == "refusal"
		empty := responsesEmptyPart(isRefusal)
		initial := object{"type": "message", "id": item["id"], "role": "assistant", "status": "in_progress", "content": []any{empty}}
		if err := e.send("response.output_item.added", object{"output_index": outIdx, "item": initial}); err != nil {
			return err
		}
		if err := e.send("response.content_part.added", object{"item_id": item["id"], "output_index": outIdx, "content_index": 0, "part": empty}); err != nil {
			return err
		}
		full := text(part["text"])
		if isRefusal {
			full = text(part["refusal"])
		}
		if err := e.emitMessagePartClose(outIdx, text(item["id"]), part, full); err != nil {
			return err
		}
		return e.send("response.output_item.done", object{"output_index": outIdx, "item": item})
	case "function_call":
		return e.emitToolItem(outIdx, item, "arguments", "response.function_call_arguments")
	case "custom_tool_call":
		return e.emitToolItem(outIdx, item, "input", "response.custom_tool_call_input")
	default:
		if err := e.send("response.output_item.added", object{"output_index": outIdx, "item": item}); err != nil {
			return err
		}
		return e.send("response.output_item.done", object{"output_index": outIdx, "item": item})
	}
}

var errSSEDone = errors.New("sse done")

func readSSEObjects(r io.Reader, label string, stopOnDone bool, onEvent func(object) error) (bool, error) {
	done := false
	err := eventsse.Read(r, MaxBody, func(_, payload string) error {
		trimmed := strings.TrimSpace(payload)
		if trimmed == "" {
			return nil
		}
		if trimmed == "[DONE]" {
			if stopOnDone {
				done = true
				return errSSEDone
			}
			return nil
		}
		item, err := decodeObject([]byte(payload))
		if err != nil {
			return fmt.Errorf("Provider returned invalid %s SSE JSON", label)
		}
		return onEvent(item)
	})
	if errors.Is(err, errSSEDone) {
		return true, nil
	}
	if errors.Is(err, eventsse.ErrTooLarge) {
		return false, fmt.Errorf("%s SSE event exceeds 32 MiB", label)
	}
	return done, err
}

func responseSnapshot(id, model, status string) object {
	return object{
		"id": id, "object": "response", "created_at": 0, "model": model,
		"status": status, "output": []any{}, "error": nil, "incomplete_details": nil, "usage": nil,
	}
}

func imageSourceURL(b object) (string, error) {
	source := obj(b["source"])
	u := text(source["url"])
	if text(source["type"]) == "base64" {
		u = "data:" + text(source["media_type"]) + ";base64," + text(source["data"])
	}
	if u == "" {
		return "", errors.New("image needs a URL or base64 source")
	}
	return u, nil
}

func messagesJSONSchema(src object) (any, bool) {
	format := obj(obj(src["output_config"])["format"])
	if format == nil {
		format = obj(src["output_format"])
	}
	if text(format["type"]) == "json_schema" {
		return format["schema"], true
	}
	return nil, false
}

func anthropicBlockDelta(blockKind, value string) object {
	field, deltaType := "text", "text_delta"
	switch blockKind {
	case "thinking":
		field, deltaType = "thinking", "thinking_delta"
	case "tool_use":
		field, deltaType = "partial_json", "input_json_delta"
	}
	return object{"type": deltaType, field: value}
}

type chatBridgeStream interface {
	chunk(object) error
	endedUnexpectedly(done bool) bool
	finish() error
	fail(error)
}

func writeChatBridgeResponse(
	w http.ResponseWriter,
	response *http.Response,
	stream bool,
	writeErr func(http.ResponseWriter, int, string),
	newStream func() chatBridgeStream,
	writeComplete func(completion object, stream bool),
) {
	w.Header().Set("Cache-Control", "no-store")
	if response.StatusCode >= 400 {
		writeErr(w, response.StatusCode, readUpstreamError(response, "Chat Completions"))
		return
	}
	if isEventStream(response) {
		if stream {
			s := newStream()
			done, err := readChatEvents(response.Body, s.chunk)
			if err != nil {
				s.fail(err)
				return
			}
			if s.endedUnexpectedly(done) {
				s.fail(errors.New("Chat Completions stream ended unexpectedly"))
				return
			}
			if err := s.finish(); err != nil {
				s.fail(err)
			}
			return
		}
		acc := newChatAccumulator()
		done, err := readChatEvents(response.Body, acc.chunk)
		if err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		if !acc.seenChunk || (!done && acc.finishReason == "") {
			writeErr(w, 502, "Chat Completions stream ended unexpectedly")
			return
		}
		writeComplete(acc.completion(), false)
		return
	}
	parsed, errMsg := readUpstreamJSON(response, "Chat Completions")
	if errMsg != "" {
		writeErr(w, 502, errMsg)
		return
	}
	writeComplete(parsed, stream)
}

type chatChunk struct {
	id           string
	usage        object
	finishReason string
	delta        object
}

func parseChatChunk(c object) (chatChunk, error) {
	if err := chatStreamError(c); err != nil {
		return chatChunk{}, err
	}
	out := chatChunk{id: text(c["id"])}
	if u := obj(c["usage"]); len(u) > 0 {
		out.usage = u
	}
	if choices := array(c["choices"]); len(choices) > 0 {
		choice := obj(choices[0])
		out.finishReason = text(choice["finish_reason"])
		out.delta = obj(choice["delta"])
	}
	return out, nil
}

func chatUsageCounts(u object) (prompt, cached, output int) {
	prompt = max(0, number(u["prompt_tokens"]))
	cached = min(max(0, number(obj(u["prompt_tokens_details"])["cached_tokens"])), prompt)
	output = max(0, number(u["completion_tokens"]))
	return prompt, cached, output
}

func buildChatAssistantMessage(texts []string, toolCalls []any, opaque, rtext string) object {
	msg := object{"role": "assistant"}
	if len(texts) > 0 {
		msg["content"] = strings.Join(texts, "\n\n")
	} else if len(toolCalls) > 0 {
		msg["content"] = nil
	} else {
		msg["content"] = ""
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}
	if opaque != "" {
		msg["reasoning_opaque"] = opaque
	}
	if rtext != "" {
		msg["reasoning_text"] = rtext
	}
	return msg
}

type chatStreamMeta struct {
	id              string
	seenChunk       bool
	finishReason    string
	usage           object
	reasoningText   strings.Builder
	reasoningOpaque string
}

func (m *chatStreamMeta) applyChunk(c object) (object, error) {
	ch, err := parseChatChunk(c)
	if err != nil {
		return nil, err
	}
	m.seenChunk = true
	if ch.id != "" && m.id == "" {
		m.id = ch.id
	}
	if ch.usage != nil {
		m.usage = ch.usage
	}
	if ch.finishReason != "" {
		m.finishReason = ch.finishReason
	}
	if ch.delta != nil {
		if opaque := text(ch.delta["reasoning_opaque"]); opaque != "" {
			m.reasoningOpaque = opaque
		}
		if rtext := text(ch.delta["reasoning_text"]); rtext != "" {
			m.reasoningText.WriteString(rtext)
		}
	}
	return ch.delta, nil
}

func (m *chatStreamMeta) endedUnexpectedly(done bool) bool {
	return !m.seenChunk || (!done && m.finishReason == "")
}

func applyChatToolDelta(tc object, id, name *string, args *strings.Builder, lockIdentity bool) string {
	if !lockIdentity {
		if v := text(tc["id"]); v != "" {
			*id = v
		}
	}
	fn := obj(tc["function"])
	if fn == nil {
		return ""
	}
	if !lockIdentity {
		if v := text(fn["name"]); v != "" {
			*name += v
		}
	}
	deltaArgs := text(fn["arguments"])
	if deltaArgs != "" {
		args.WriteString(deltaArgs)
	}
	return deltaArgs
}

func extractChatChoice(completion object, model, upstreamModel string) (msg object, finishReason, resolvedUpstream string, err error) {
	if err := chatStreamError(completion); err != nil {
		return nil, "", "", err
	}
	choices := array(completion["choices"])
	if len(choices) == 0 {
		return nil, "", "", errors.New("Chat Completions reply has no choices")
	}
	choice := obj(choices[0])
	msg = obj(choice["message"])
	if msg == nil {
		return nil, "", "", errors.New("Chat Completions choice has no message")
	}
	if upstreamModel == "" {
		upstreamModel = model
	}
	return msg, text(choice["finish_reason"]), upstreamModel, nil
}

const anthropicBillingHeaderPrefix = "x-anthropic-billing-header:"

func isAnthropicBillingHeaderText(s string) bool {
	trimmed := strings.TrimSpace(s)
	return strings.HasPrefix(trimmed, anthropicBillingHeaderPrefix) && !strings.ContainsAny(trimmed, "\r\n")
}

// Claude Code and Claude Desktop prepend an Anthropic-only billing metadata
// block to system prompts. Strip it on translated routes so non-Anthropic
// upstreams do not see it and session-specific suffixes do not bust prefix caches.
func stripAnthropicBillingHeader(src object) {
	system, ok := src["system"]
	if !ok || system == nil {
		return
	}
	if s, ok := system.(string); ok {
		if isAnthropicBillingHeaderText(s) {
			delete(src, "system")
		}
		return
	}
	blocks := array(system)
	if blocks == nil {
		return
	}
	filtered := make([]any, 0, len(blocks))
	for _, value := range blocks {
		block := obj(value)
		if text(block["type"]) == "text" && isAnthropicBillingHeaderText(text(block["text"])) {
			continue
		}
		filtered = append(filtered, value)
	}
	if len(filtered) == 0 {
		delete(src, "system")
		return
	}
	if len(filtered) != len(blocks) {
		src["system"] = filtered
	}
}

func prepareMessagesRequest(body []byte, explicitCache bool) (object, bool, *bridgeCache, error) {
	src, err := decodeObject(body)
	if err != nil {
		return nil, false, nil, err
	}
	stream, _ := src["stream"].(bool)
	if len(array(src["messages"])) == 0 {
		return nil, false, nil, errors.New("messages must be a non-empty array")
	}
	if err := validateMessagesBridgeFeatures(src); err != nil {
		return nil, false, nil, err
	}
	stripAnthropicBillingHeader(src)
	cache, err := newBridgeCache(src, true)
	if err != nil {
		return nil, false, nil, err
	}
	if err := cache.validateMessages(src, explicitCache); err != nil {
		return nil, false, nil, err
	}
	if !explicitCache {
		removeMessagesCacheMarkers(src)
	}
	return src, stream, cache, nil
}

func normalizeMessageBlocks(message object, index int) (string, []any, error) {
	role := text(message["role"])
	switch role {
	case "user", "assistant", "system", "developer":
	default:
		return "", nil, fmt.Errorf("messages[%d].role %q is unsupported; expected user, assistant, system or developer", index, role)
	}
	content := message["content"]
	if s, ok := content.(string); ok {
		content = []any{object{"type": "text", "text": s}}
	}
	blocks := array(content)
	if blocks == nil {
		return "", nil, errors.New("message content must be text or an array")
	}
	return role, blocks, nil
}

func copyNonReasoningSampling(dst, src object, model provider.Model) {
	if model.Reasoning || len(model.ThinkingEfforts) > 0 {
		return
	}
	for _, k := range []string{"temperature", "top_p"} {
		if v, ok := src[k]; ok && v != nil {
			dst[k] = v
		}
	}
}

func mapMessagesToolChoice(choice object, allowWebSearch bool, formatTool func(name string) object) (any, *bool, error) {
	var mapped any
	switch text(choice["type"]) {
	case "auto", "none":
		mapped = choice["type"]
	case "any":
		mapped = "required"
	case "tool":
		name := text(choice["name"])
		if allowWebSearch && name == "web_search" {
			mapped = object{"type": "web_search"}
		} else {
			if name == "" {
				return nil, nil, errors.New("tool_choice tool requires a name")
			}
			mapped = formatTool(name)
		}
	default:
		return nil, nil, errors.New("unsupported tool_choice")
	}
	var parallel *bool
	if disabled, ok := choice["disable_parallel_tool_use"].(bool); ok {
		v := !disabled
		parallel = &v
	}
	return mapped, parallel, nil
}

func prepareResponsesRequest(body []byte, bridgeLabel string, toolOpts toolSearchOptions) (object, bool, *bridgeCache, *responsesBridge, error) {
	src, err := decodeObject(body)
	if err != nil {
		return nil, false, nil, nil, err
	}
	stream, _ := src["stream"].(bool)
	if err := validateResponsesUnsupported(src, bridgeLabel); err != nil {
		return nil, false, nil, nil, err
	}
	cache, err := newBridgeCache(src, false)
	if err != nil {
		return nil, false, nil, nil, err
	}
	if err := cache.validateResponses(src); err != nil {
		return nil, false, nil, nil, err
	}
	tools, err := normalizeResponsesTools(src, toolOpts)
	if err != nil {
		return nil, false, nil, nil, err
	}
	return src, stream, cache, &responsesBridge{custom: map[string]bool{}, tools: tools}, nil
}

func responsesInputArray(src object) ([]any, error) {
	if s, ok := src["input"].(string); ok {
		return []any{object{"role": "user", "content": s}}, nil
	}
	if input := array(src["input"]); input != nil {
		return input, nil
	}
	return nil, errors.New("input must be text or an array")
}

func mapResponsesFunctionOrCustomTool(tool object, model provider.Model, bridge *responsesBridge, schemaKey string, normalizeSchema bool) (string, object, error) {
	kind, name := text(tool["type"]), text(tool["name"])
	if name == "" {
		return "", nil, errors.New("tool needs a name")
	}
	out := object{"name": name}
	if desc := text(tool["description"]); desc != "" || !normalizeSchema {
		out["description"] = desc
	}
	if tool["strict"] == true {
		if !model.StructuredOutputs {
			return "", nil, errors.New("model does not advertise strict tool schemas")
		}
		out["strict"] = true
	}
	if kind == "function" {
		if obj(tool["parameters"]) == nil {
			return "", nil, errors.New("function parameters must be a JSON schema object")
		}
		if normalizeSchema {
			out[schemaKey] = normalizeChatToolSchema(tool["parameters"])
		} else {
			out[schemaKey] = tool["parameters"]
		}
	} else {
		bridge.custom[name] = true
		schema, desc, err := customToolSchemaAndDescription(tool)
		if err != nil {
			return "", nil, err
		}
		out[schemaKey] = schema
		if desc != "" || !normalizeSchema {
			out["description"] = desc
		}
	}
	return name, out, nil
}

func validateResponsesUnsupported(src object, bridge string) error {
	for _, key := range []string{"previous_response_id", "conversation", "context_management", "max_tool_calls"} {
		if src[key] != nil {
			return fmt.Errorf("Responses %s is not supported by the %s", key, bridge)
		}
	}
	if src["background"] == true || text(src["truncation"]) == "auto" {
		return fmt.Errorf("background execution and automatic truncation are not supported by the %s", bridge)
	}
	return nil
}

func customToolSchemaAndDescription(tool object) (object, string, error) {
	schema := object{
		"type":                 "object",
		"properties":           object{"input": object{"type": "string"}},
		"required":             []string{"input"},
		"additionalProperties": false,
	}
	desc := text(tool["description"])
	if format := obj(tool["format"]); format != nil && text(format["type"]) != "text" {
		if text(format["type"]) != "grammar" || !slices.Contains([]string{"lark", "regex"}, text(format["syntax"])) {
			return nil, "", errors.New("unsupported custom tool format")
		}
		desc += "\nReturn the raw tool input in the input string. Input format (" + text(format["syntax"]) + "):\n" + text(format["definition"])
	}
	return schema, desc, nil
}

func extractToolAddition(block object, bridge string) (object, error) {
	wrapper := obj(block["tool"])
	definition := obj(wrapper["definition"])
	if wrapper["type"] != "tool_definition" || definition == nil {
		return nil, errors.New("tool_addition requires a tool_definition")
	}
	if v, exists := definition["defer_loading"]; exists && v != false {
		return nil, errors.New("tool_addition requires an immediately available tool")
	}
	if definition["allowed_callers"] != nil {
		return nil, fmt.Errorf("tool allowed_callers is not supported by the %s", bridge)
	}
	return definition, nil
}

func validateMessagesFunctionTool(tool object, model provider.Model, bridge string) (name string, strict bool, err error) {
	if kind := text(tool["type"]); kind != "" && kind != "custom" {
		return "", false, fmt.Errorf("server tool %q is not supported by the %s; use client-side tools", kind, bridge)
	}
	name = text(tool["name"])
	if name == "" {
		return "", false, errors.New("tool name is required")
	}
	if value, exists := tool["strict"]; exists {
		var ok bool
		strict, ok = value.(bool)
		if !ok {
			return "", false, errors.New("tool strict must be a boolean")
		}
	}
	if strict && !model.StructuredOutputs {
		return "", false, errors.New("model does not advertise strict tool schemas")
	}
	return name, strict, nil
}
