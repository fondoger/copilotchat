package localproxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// writeToolSearchResponse keeps the native Responses transport: an upstream SSE
// reply stays SSE, regardless of the request's stream flag.
func writeToolSearchResponse(w http.ResponseWriter, response *http.Response, c *responsesToolContext) {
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
		s := toolSearchResponseStream{w: w, context: c, ids: map[string]*loweredStreamItem{}, indexes: map[int]*loweredStreamItem{}}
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
	if _, err := restoreToolSearchResponse(body, c); err != nil {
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
func restoreToolSearchResponse(value any, c *responsesToolContext) (bool, error) {
	if c == nil {
		return false, nil
	}
	mutated := false
	switch value := value.(type) {
	case map[string]any:
		for _, item := range array(value["output"]) {
			if item := obj(item); item != nil {
				changed, err := c.restoreItem(item, true)
				if err != nil {
					return false, err
				}
				mutated = mutated || changed
			}
		}
		for key, child := range value {
			if key != "output" {
				changed, err := restoreToolSearchResponse(child, c)
				if err != nil {
					return false, err
				}
				mutated = mutated || changed
			}
		}
	case []any:
		for _, child := range value {
			changed, err := restoreToolSearchResponse(child, c)
			if err != nil {
				return false, err
			}
			mutated = mutated || changed
		}
	}
	return mutated, nil
}

type loweredStreamItem struct {
	kind     string
	id       string
	callID   string
	doneSent bool
}

type streamEventAction struct {
	before  []object
	drop    bool
	mutated bool
}

type toolSearchResponseStream struct {
	w           http.ResponseWriter
	context     *responsesToolContext
	ids         map[string]*loweredStreamItem
	indexes     map[int]*loweredStreamItem
	writeFailed bool
}

func (s *toolSearchResponseStream) lookup(itemID string, index int, hasIndex bool) *loweredStreamItem {
	if itemID != "" {
		if entry := s.ids[itemID]; entry != nil {
			return entry
		}
	}
	if hasIndex {
		return s.indexes[index]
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

func (s *toolSearchResponseStream) restoreEvent(event object) (streamEventAction, error) {
	kind := text(event["type"])
	rawIndex := event["output_index"]
	_, hasIndex := rawIndex.(json.Number)
	index := number(rawIndex)
	var action streamEventAction
	if kind == "response.output_item.added" || kind == "response.output_item.done" {
		item := obj(event["item"])
		if item != nil && s.context != nil {
			originalKind := text(item["type"])
			originalID := text(item["id"])
			mutated, err := s.context.restoreItem(item, kind == "response.output_item.done")
			if err != nil {
				return streamEventAction{}, err
			}
			action.mutated = action.mutated || mutated
			restoredKind := text(item["type"])
			if originalKind == "function_call" && (restoredKind == "tool_search_call" || restoredKind == "custom_tool_call") {
				var entry *loweredStreamItem
				if kind == "response.output_item.done" {
					entry = s.lookup(originalID, index, hasIndex)
				}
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
					if kind == "response.output_item.done" {
						delete(s.indexes, index)
					} else {
						s.indexes[index] = entry
					}
				}
				if kind == "response.output_item.done" && restoredKind == "custom_tool_call" && !entry.doneSent {
					entry.doneSent = true
					action.before = customInputEvents(entry.id, entry.callID, rawIndex, hasIndex, text(item["input"]))
				}
			} else if hasIndex {
				delete(s.indexes, index)
			}
		}
	}
	if entry := s.lookup(text(event["item_id"]), index, hasIndex); entry != nil {
		if kind == "response.function_call_arguments.delta" {
			return streamEventAction{drop: true}, nil
		}
		if kind == "response.function_call_arguments.done" {
			if entry.kind == "tool_search_call" {
				return streamEventAction{drop: true}, nil
			}
			rawInput, err := decodeLoweredCustomInput(event["arguments"], "", true)
			if err != nil {
				// Defer truncated or malformed arguments to output_item.done,
				// which knows whether the item is incomplete or completed.
				return streamEventAction{drop: true}, nil
			}
			entry.doneSent = true
			callID := entry.callID
			if callID == "" {
				callID = text(event["call_id"])
			}
			return streamEventAction{
				before: customInputEvents(entry.id, callID, rawIndex, hasIndex, rawInput),
				drop:   true,
			}, nil
		}
		if entry.id != "" {
			if cur, ok := event["item_id"]; ok && text(cur) != entry.id {
				event["item_id"] = entry.id
				action.mutated = true
			}
		}
	}
	if respMutated, err := restoreToolSearchResponse(event["response"], s.context); err != nil {
		return streamEventAction{}, err
	} else if respMutated {
		action.mutated = true
	}
	return action, nil
}

func (s *toolSearchResponseStream) write(r io.Reader) error {
	reader := bufio.NewReader(r)
	for {
		frame, readErr := readToolSearchFrame(reader)
		if len(frame) != 0 {
			var replacement []byte
			var action streamEventAction
			// The shared parser owns data-line joining, JSON decoding, [DONE],
			// and final-frame handling. Keep raw framing for untouched events.
			if err := readResponseEvents(bytes.NewReader(frame), func(event object) error {
				var err error
				action, err = s.restoreEvent(event)
				if err != nil || action.drop || !action.mutated {
					return err
				}
				replacement, err = json.Marshal(event)
				return err
			}); err != nil {
				return err
			}
			for _, ev := range action.before {
				if err := writeSSEEvent(s.w, text(ev["type"]), ev); err != nil {
					s.writeFailed = true
					return err
				}
			}
			if !action.drop {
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
