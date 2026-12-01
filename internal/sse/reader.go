// Package sse reads event-stream framing without interpreting event payloads.
package sse

import (
	"bufio"
	"errors"
	"io"
	"strings"
)

var ErrTooLarge = errors.New("SSE event exceeds size limit")

// Read supports CRLF, comments, multiline data, a UTF-8 BOM, and EOF dispatch.
// maxBytes bounds both a single line and the joined data of one event.
func Read(reader io.Reader, maxBytes int, handle func(event, data string) error) error {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, min(4096, maxBytes)), maxBytes)
	var event string
	var data strings.Builder
	hasData, first := false, true
	dispatch := func() error {
		if !hasData {
			event = ""
			return nil
		}
		err := handle(event, data.String())
		event, hasData = "", false
		data.Reset()
		return err
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if first {
			line = strings.TrimPrefix(line, "\ufeff")
			first = false
		}
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			extra := len(value)
			if hasData {
				extra++
			}
			if data.Len()+extra > maxBytes {
				return ErrTooLarge
			}
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			hasData = true
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return ErrTooLarge
		}
		return err
	}
	return dispatch()
}
