package localproxy

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
)

const (
	chatMessagesReasoningPrefix  = "copilotchat-chat:"
	chatResponsesReasoningPrefix = "copilotchat-chat-v1:"
	chatReasoningZlib            = "z1:"
)

func encodeChatReasoning(prefix, modelID, opaque, rtext string) string {
	payload := object{}
	if modelID != "" {
		payload["model"] = modelID
	}
	if opaque != "" {
		payload["opaque"] = opaque
	}
	if rtext != "" {
		payload["text"] = rtext
	}
	data, _ := json.Marshal(payload)
	var compressed bytes.Buffer
	writer, _ := zlib.NewWriterLevel(&compressed, zlib.HuffmanOnly)
	_, _ = writer.Write(data)
	_ = writer.Close()
	if len(chatReasoningZlib)+base64.RawStdEncoding.EncodedLen(compressed.Len()) < base64.RawStdEncoding.EncodedLen(len(data)) {
		return prefix + chatReasoningZlib + base64.RawStdEncoding.EncodeToString(compressed.Bytes())
	}
	return prefix + base64.RawStdEncoding.EncodeToString(data)
}

func decodeChatReasoning(prefix, expectedModel, encoded string) (opaque, rtext string, ok bool, err error) {
	body, matched := strings.CutPrefix(encoded, prefix)
	if !matched {
		return "", "", false, nil
	}
	body, compressed := strings.CutPrefix(body, chatReasoningZlib)
	data, err := base64.RawStdEncoding.DecodeString(body)
	if err != nil {
		return "", "", true, errors.New("invalid Chat Completions reasoning signature")
	}
	if compressed {
		reader, err := zlib.NewReader(bytes.NewReader(data))
		if err != nil {
			return "", "", true, errors.New("invalid Chat Completions reasoning signature")
		}
		defer reader.Close()
		data, err = io.ReadAll(io.LimitReader(reader, MaxBody+1))
		if err != nil {
			return "", "", true, errors.New("invalid Chat Completions reasoning signature")
		}
		if len(data) > MaxBody {
			return "", "", true, errors.New("Chat Completions reasoning signature exceeds 32 MiB")
		}
	}
	item, err := decodeObject(data)
	if err != nil {
		return "", "", true, errors.New("invalid Chat Completions reasoning state")
	}
	if origin := text(item["model"]); origin != "" && expectedModel != "" && origin != expectedModel {
		return "", "", false, nil
	}
	return text(item["opaque"]), text(item["text"]), true, nil
}

// normalizeChatToolSchema produces a pure, deterministic JSON Schema safe for
// strict Chat Completions backends such as Gemini (e.g. pruning undeclared
// required fields, fixing Draft-04 boolean bounds and type arrays).
func normalizeChatToolSchema(schema any) object {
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
			// Draft-04 used booleans; strict validators expect numbers.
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
				// Draft-07 tuple items array -> Draft 2020-12 prefixItems.
				prefix := make([]any, 0, len(list))
				for _, elem := range list {
					prefix = append(prefix, normalizeSchemaNode(elem))
				}
				dst["prefixItems"] = prefix
			} else if val != nil {
				dst[k] = normalizeSchemaNode(val)
			}
		case "prefixItems", "anyOf", "oneOf", "allOf":
			if list := array(val); list != nil {
				copied := make([]any, 0, len(list))
				for _, elem := range list {
					copied = append(copied, normalizeSchemaNode(elem))
				}
				dst[k] = copied
			}
		case "not":
			if val != nil {
				dst[k] = normalizeSchemaNode(val)
			}
		case "type":
			// Type arrays are converted deterministically after the loop so they
			// never collide with an existing anyOf depending on map iteration order.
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
	// Draft-04 boolean exclusiveMinimum/exclusiveMaximum -> Draft-07+ numeric form.
	if b, ok := src["exclusiveMinimum"].(bool); ok && b {
		if minVal, exists := dst["minimum"]; exists {
			dst["exclusiveMinimum"] = minVal
			delete(dst, "minimum")
		}
	}
	if b, ok := src["exclusiveMaximum"].(bool); ok && b {
		if maxVal, exists := dst["maximum"]; exists {
			dst["exclusiveMaximum"] = maxVal
			delete(dst, "maximum")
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
			if props != nil {
				if _, declared := props[name]; !declared {
					continue
				}
			} else {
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

func readChatEvents(r io.Reader, onChunk func(object) error) (bool, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), MaxBody)
	var data []string
	size := 0
	done := false
	dispatch := func() error {
		if len(data) == 0 {
			return nil
		}
		payload := strings.Join(data, "\n")
		data, size = nil, 0
		if strings.TrimSpace(payload) == "[DONE]" {
			done = true
			return nil
		}
		chunk, err := decodeObject([]byte(payload))
		if err != nil {
			return errors.New("Provider returned invalid Chat Completions SSE JSON")
		}
		return onChunk(chunk)
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := dispatch(); err != nil {
				return false, err
			}
			if done {
				return true, nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			line = strings.TrimPrefix(line, "data:")
			line = strings.TrimPrefix(line, " ")
			size += len(line)
			if size > MaxBody {
				return false, errors.New("Chat Completions SSE event exceeds 32 MiB")
			}
			data = append(data, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	if err := dispatch(); err != nil {
		return false, err
	}
	return done, nil
}

func chatToMessagesUsage(u object) object {
	prompt := max(0, number(u["prompt_tokens"]))
	cached := max(0, number(obj(u["prompt_tokens_details"])["cached_tokens"]))
	cached = min(cached, prompt)
	output := max(0, number(u["completion_tokens"]))
	return object{
		"input_tokens":                prompt - cached,
		"output_tokens":               output,
		"cache_read_input_tokens":     cached,
		"cache_creation_input_tokens": 0,
	}
}

func chatToResponsesUsage(u object) object {
	prompt := max(0, number(u["prompt_tokens"]))
	cached := max(0, number(obj(u["prompt_tokens_details"])["cached_tokens"]))
	cached = min(cached, prompt)
	output := max(0, number(u["completion_tokens"]))
	reasoning := max(0, number(obj(u["completion_tokens_details"])["reasoning_tokens"]))
	if reasoning == 0 {
		reasoning = max(0, number(u["reasoning_tokens"]))
	}
	return object{
		"input_tokens":          prompt,
		"output_tokens":         output,
		"total_tokens":          prompt + output,
		"input_tokens_details":  object{"cached_tokens": cached},
		"output_tokens_details": object{"reasoning_tokens": reasoning},
	}
}

// chatTextOrParts returns a deterministic wire shape: plain string when all
// parts are text, and a content-part array only when non-text parts exist.
func chatTextOrParts(parts []object) any {
	hasNonText := slices.ContainsFunc(parts, func(p object) bool { return text(p["type"]) != "text" })
	if !hasNonText {
		var texts []string
		for _, p := range parts {
			texts = append(texts, text(p["text"]))
		}
		return strings.Join(texts, "\n\n")
	}
	out := make([]any, 0, len(parts))
	for _, p := range parts {
		out = append(out, p)
	}
	return out
}

func chatStreamError(chunk object) error {
	if chunk["error"] == nil {
		return nil
	}
	message := text(obj(chunk["error"])["message"])
	if message == "" {
		message = text(chunk["error"])
	}
	if message == "" {
		message = "Upstream Chat Completions stream error"
	}
	return errors.New(message)
}
