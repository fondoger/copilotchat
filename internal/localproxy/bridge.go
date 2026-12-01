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
