package localproxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// writeToolSearchResponse keeps the native Responses transport: an upstream SSE
// reply stays SSE, regardless of the request's stream flag.
func writeToolSearchResponse(w http.ResponseWriter, response *http.Response, c *toolSearchContext) {
	w.Header().Set("Cache-Control", "no-store")
	if contentType := response.Header.Get("Content-Type"); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if response.StatusCode >= 400 {
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(response.Body, MaxBody))
		return
	}
	if isEventStream(response) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(response.StatusCode)
		s := toolSearchResponseStream{w: w, context: c, ids: map[string]*loweredStreamItem{}, indexes: map[string]*loweredStreamItem{}}
		if err := s.write(response.Body); err != nil && !s.writeFailed {
			// The headers may already have been sent. Report invalid arguments or
			// malformed upstream frames as a diagnostic SSE event, not HTTP JSON.
			_ = writeSSEEvent(w, "error", object{"code": "tool_search_response_error", "message": err.Error()})
		}
		return
	}
	body, errMsg := readUpstreamJSON(response, "Responses")
	if errMsg != "" {
		writeResponsesError(w, http.StatusBadGateway, errMsg)
		return
	}
	if err := restoreToolSearchResponse(body, c); err != nil {
		writeResponsesError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(response.StatusCode)
	_ = json.NewEncoder(w).Encode(body)
}

// Restore response and compact-response output arrays, including responses
// nested in event/envelope objects. Output item payloads (arguments, text, etc.)
// are opaque: they are not response envelopes themselves.
func restoreToolSearchResponse(value any, c *toolSearchContext) error {
	if c == nil {
		return nil
	}
	switch value := value.(type) {
	case map[string]any:
		for _, item := range array(value["output"]) {
			if item := obj(item); item != nil {
				if err := c.restoreOutputItem(item); err != nil {
					return err
				}
			}
		}
		for key, child := range value {
			if key != "output" {
				if err := restoreToolSearchResponse(child, c); err != nil {
					return err
				}
			}
		}
	case []any:
		for _, child := range value {
			if err := restoreToolSearchResponse(child, c); err != nil {
				return err
			}
		}
	}
	return nil
}

type loweredStreamItem struct {
	kind     string
	id       string
	callID   string
	doneSent bool
}

type toolSearchResponseStream struct {
	w           http.ResponseWriter
	context     *toolSearchContext
	ids         map[string]*loweredStreamItem
	indexes     map[string]*loweredStreamItem
	writeFailed bool
}

func (s *toolSearchResponseStream) lookup(itemID string, outputIndex any, hasIndex bool) *loweredStreamItem {
	if itemID != "" {
		if entry := s.ids[itemID]; entry != nil {
			return entry
		}
	}
	if hasIndex {
		return s.indexes[fmt.Sprint(outputIndex)]
	}
	return nil
}

func customInputEvents(itemID, callID string, outputIndex any, hasIndex bool, rawInput string) []object {
	makeEvent := func(kind string) object {
		ev := object{"type": kind}
		if itemID != "" {
			ev["item_id"] = itemID
		}
		if hasIndex {
			ev["output_index"] = outputIndex
		}
		if callID != "" {
			ev["call_id"] = callID
		}
		return ev
	}
	events := make([]object, 0, 2)
	if rawInput != "" {
		delta := makeEvent("response.custom_tool_call_input.delta")
		delta["delta"] = rawInput
		events = append(events, delta)
	}
	done := makeEvent("response.custom_tool_call_input.done")
	done["input"] = rawInput
	events = append(events, done)
	return events
}

func (s *toolSearchResponseStream) restoreEvent(event object) ([]object, bool, error) {
	kind := text(event["type"])
	outputIndex, hasIndex := event["output_index"]
	var extra []object
	if kind == "response.output_item.added" || kind == "response.output_item.done" {
		item := obj(event["item"])
		if item != nil && s.context != nil {
			originalKind := text(item["type"])
			originalID := text(item["id"])
			if err := s.context.restoreOutputItem(item); err != nil {
				return nil, false, err
			}
			restoredKind := text(item["type"])
			if originalKind == "function_call" && (restoredKind == "tool_search_call" || restoredKind == "custom_tool_call") {
				entry := s.lookup(originalID, outputIndex, hasIndex)
				if entry == nil {
					entry = &loweredStreamItem{kind: restoredKind}
				}
				entry.kind = restoredKind
				if id := text(item["id"]); id != "" {
					entry.id = id
				}
				if callID := text(item["call_id"]); callID != "" {
					entry.callID = callID
				}
				if originalID != "" {
					s.ids[originalID] = entry
				}
				if hasIndex {
					s.indexes[fmt.Sprint(outputIndex)] = entry
				}
				if kind == "response.output_item.done" && restoredKind == "custom_tool_call" && !entry.doneSent {
					entry.doneSent = true
					extra = customInputEvents(entry.id, entry.callID, outputIndex, hasIndex, text(item["input"]))
				}
			}
		}
	}
	if entry := s.lookup(text(event["item_id"]), outputIndex, hasIndex); entry != nil {
		if kind == "response.function_call_arguments.delta" {
			return nil, true, nil
		}
		if kind == "response.function_call_arguments.done" {
			if entry.kind == "tool_search_call" {
				return nil, true, nil
			}
			args, ok := event["arguments"].(string)
			if !ok {
				return nil, false, errors.New("custom tool function arguments must be JSON text")
			}
			rawInput, err := decodeCustomToolInput(args)
			if err != nil {
				return nil, false, err
			}
			entry.doneSent = true
			callID := entry.callID
			if callID == "" {
				callID = text(event["call_id"])
			}
			return customInputEvents(entry.id, callID, outputIndex, hasIndex, rawInput), true, nil
		}
		if entry.id != "" {
			if _, ok := event["item_id"]; ok {
				event["item_id"] = entry.id
			}
		}
	}
	if err := restoreToolSearchResponse(event["response"], s.context); err != nil {
		return nil, false, err
	}
	return extra, false, nil
}

func (s *toolSearchResponseStream) write(r io.Reader) error {
	reader := bufio.NewReader(r)
	for {
		frame, readErr := readToolSearchFrame(reader)
		if len(frame) != 0 {
			var replacement []byte
			var extra []object
			suppressed := false
			// The shared parser owns data-line joining, JSON decoding, [DONE],
			// and final-frame handling. Keep raw framing for untouched events.
			if err := readResponseEvents(bytes.NewReader(frame), func(event object) error {
				before, err := json.Marshal(event)
				if err != nil {
					return err
				}
				extra, suppressed, err = s.restoreEvent(event)
				if err != nil || suppressed {
					return err
				}
				after, err := json.Marshal(event)
				if err == nil && !bytes.Equal(before, after) {
					replacement = after
				}
				return err
			}); err != nil {
				return err
			}
			for _, ev := range extra {
				if err := writeSSEEvent(s.w, text(ev["type"]), ev); err != nil {
					s.writeFailed = true
					return err
				}
			}
			if !suppressed {
				if replacement != nil {
					frame = replaceToolSearchFrameData(frame, replacement)
				}
				if _, err := s.w.Write(frame); err != nil {
					s.writeFailed = true
					return err
				}
				if err := http.NewResponseController(s.w).Flush(); err != nil {
					s.writeFailed = true
					return err
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

// Segment one bounded frame only, rather than buffering the stream. This lets
// readResponseEvents parse each frame without losing comments, IDs, event names,
// original JSON formatting, or [DONE] on passthrough frames.
func readToolSearchFrame(r *bufio.Reader) ([]byte, error) {
	var frame []byte
	lineStart := 0
	for {
		line, err := r.ReadSlice('\n')
		if len(frame)+len(line) > MaxBody {
			return nil, errors.New("Responses SSE event exceeds 32 MiB")
		}
		frame = append(frame, line...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return frame, err
		}
		if len(bytes.TrimRight(frame[lineStart:], "\r\n")) == 0 {
			return frame, nil
		}
		lineStart = len(frame)
	}
}

func replaceToolSearchFrameData(frame, data []byte) []byte {
	var out bytes.Buffer
	written := false
	for _, line := range bytes.SplitAfter(frame, []byte("\n")) {
		if !bytes.HasPrefix(line, []byte("data:")) {
			out.Write(line)
			continue
		}
		if written {
			continue
		}
		written = true
		out.WriteString("data: ")
		out.Write(data)
		if bytes.HasSuffix(line, []byte("\r\n")) {
			out.WriteString("\r\n")
		} else if bytes.HasSuffix(line, []byte("\n")) {
			out.WriteByte('\n')
		}
	}
	return out.Bytes()
}
