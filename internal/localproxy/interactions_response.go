package localproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fondoger/copilotchat/internal/provider"
	eventsse "github.com/fondoger/copilotchat/internal/sse"
)

const interactionsUpstream = "Interactions"

func writeInteractionsMessagesResponse(w http.ResponseWriter, upstream *http.Response, model, upstreamModel string, stream bool, tools *interactionsTools) {
	writeInteractionsResponse(w, upstream, model, upstreamModel, stream, tools, true)
}

func writeInteractionsResponsesResponse(w http.ResponseWriter, upstream *http.Response, model, upstreamModel string, stream bool, tools *interactionsTools) {
	writeInteractionsResponse(w, upstream, model, upstreamModel, stream, tools, false)
}

func writeInteractionsResponse(w http.ResponseWriter, upstream *http.Response, model, upstreamModel string, stream bool, tools *interactionsTools, messages bool) {
	w.Header().Set("Cache-Control", "no-store")
	s := interactionsReply{
		responsesEmitter: responsesEmitter{w: w, model: model, streaming: stream},
		messages:         messages, upstreamModel: upstreamModel, tools: tools,
		output: []any{}, byIndex: map[int]*interactionsStep{}, calls: map[string]bool{},
	}
	if s.upstreamModel == "" {
		s.upstreamModel = model
	}
	if upstream.StatusCode >= 400 {
		s.writeError(upstream.StatusCode, readUpstreamError(upstream, interactionsUpstream))
		return
	}
	if !isEventStream(upstream) {
		reply, message := readUpstreamJSON(upstream, interactionsUpstream)
		if message != "" {
			s.writeError(http.StatusBadGateway, message)
			return
		}
		if text(reply["status"]) == "completed" && array(reply["steps"]) == nil && reply["error"] == nil {
			s.writeError(http.StatusBadGateway, "Interactions reply has no steps array")
			return
		}
		if err := s.finish(reply); err != nil {
			s.fail(err)
		}
		return
	}

	bytes := 0
	err := eventsse.Read(upstream.Body, MaxBody, func(kind, payload string) error {
		switch strings.TrimSpace(payload) {
		case "":
			return nil
		case "[DONE]":
			return errInteractionsPrematureEnd
		}
		bytes += len(payload)
		if bytes > MaxBody {
			return errors.New("Interactions stream exceeds response size limit")
		}
		event, err := decodeObject([]byte(payload))
		if err != nil {
			return errors.New("Provider returned invalid Interactions SSE JSON")
		}
		if name := text(event["event_type"]); name != "" {
			kind = name
		}
		return s.event(kind, event)
	})
	switch {
	case errors.Is(err, errInteractionsFinished):
		return
	case errors.Is(err, eventsse.ErrTooLarge):
		err = errors.New("Interactions SSE event exceeds response size limit")
	case err == nil:
		err = errInteractionsPrematureEnd
	}
	s.fail(err)
}

var (
	errInteractionsFinished     = errors.New("Interactions terminal event received")
	errInteractionsPrematureEnd = errors.New("Interactions stream ended before interaction.completed")
)

type interactionsStep struct {
	index                       int
	kind, callID, name          string
	value, signature, arguments strings.Builder
	initialArguments            any
	stopped                     bool
	// The emitter drains steps in wire index order. Later interleaved steps
	// can accumulate data while the current block is still open.
	opened, summaryOpened bool
	emitted               int
}

func (b *interactionsStep) load(step object) error {
	var parts []any
	switch b.kind = text(step["type"]); b.kind {
	case "thought":
		b.signature.WriteString(text(step["signature"]))
		parts = array(step["summary"])
	case "model_output":
		parts = array(step["content"])
	case "function_call":
		b.callID, b.name = text(step["id"]), text(step["name"])
		b.initialArguments = step["arguments"]
	default:
		return fmt.Errorf("Interactions output step %q cannot be converted", b.kind)
	}
	for _, value := range parts {
		part := obj(value)
		if kind := text(part["type"]); kind != "text" {
			return fmt.Errorf("Interactions %s content %q cannot be converted", b.kind, kind)
		}
		b.value.WriteString(text(part["text"]))
	}
	return nil
}

func (b *interactionsStep) delta(delta object) error {
	kind := text(delta["type"])
	switch {
	case b.kind == "model_output" && kind == "text":
		b.value.WriteString(text(delta["text"]))
	case b.kind == "model_output" && kind == "text_annotation_delta":
		// The bridge forwards the text without citation metadata.
	case b.kind == "thought" && kind == "thought_summary":
		if content := obj(delta["content"]); text(content["type"]) == "text" {
			b.value.WriteString(text(content["text"]))
		}
	case b.kind == "thought" && kind == "thought_signature":
		b.signature.WriteString(text(delta["signature"]))
	case b.kind == "function_call" && kind == "arguments_delta":
		b.arguments.WriteString(text(delta["arguments"]))
	default:
		return fmt.Errorf("Interactions delta %q is invalid for %s", kind, b.kind)
	}
	return nil
}

func (b *interactionsStep) functionArguments() (object, string, error) {
	if args := b.arguments.String(); args != "" {
		value, err := decodeObject([]byte(args))
		return value, args, err
	}
	if args := obj(b.initialArguments); args != nil {
		data, err := json.Marshal(args)
		return args, string(data), err
	}
	return nil, "", errors.New("expected function arguments object")
}

type interactionsReply struct {
	responsesEmitter
	messages      bool
	tools         *interactionsTools
	upstreamModel string
	upstreamID    string
	createdAt     int64
	usage         object
	status        string
	steps         []*interactionsStep
	byIndex       map[int]*interactionsStep
	nextStep      int
	output        []any
	calls         map[string]bool
}

func (s *interactionsReply) event(kind string, event object) error {
	switch kind {
	case "interaction.created", "interaction.status_update":
		s.metadata(obj(event["interaction"]))
		return nil
	case "interaction.completed":
		if err := s.finish(obj(event["interaction"])); err != nil {
			return err
		}
		return errInteractionsFinished
	case "error", "interaction.failed", "interaction.cancelled":
		return interactionsError(event, "Interactions stream failed")
	case "step.start", "step.delta", "step.stop":
	default:
		return nil
	}
	value, _ := event["index"].(json.Number)
	index, err := strconv.Atoi(string(value))
	if err != nil || index < 0 {
		return fmt.Errorf("Interactions %s has invalid step index", kind)
	}
	if kind == "step.start" {
		if len(s.steps) > 0 && index <= s.steps[len(s.steps)-1].index {
			return fmt.Errorf("Interactions step %d started out of order", index)
		}
		if err := s.addStep(index, obj(event["step"]), false); err != nil {
			return err
		}
	} else {
		b := s.byIndex[index]
		if b == nil || b.stopped {
			return fmt.Errorf("Interactions %s references an unopened step %d", kind, index)
		}
		if kind == "step.stop" {
			b.stopped = true
		} else if err := b.delta(obj(event["delta"])); err != nil {
			return err
		}
	}
	if s.streaming {
		return s.drain()
	}
	return nil
}

func (s *interactionsReply) addStep(index int, step object, stopped bool) error {
	b := &interactionsStep{index: index, stopped: stopped}
	if err := b.load(step); err != nil {
		return err
	}
	s.byIndex[index] = b
	s.steps = append(s.steps, b)
	return nil
}

func (s *interactionsReply) metadata(reply object) {
	if id := text(reply["id"]); id != "" && s.upstreamID == "" {
		s.upstreamID = id
	}
	if t, err := time.Parse(time.RFC3339, text(reply["created"])); err == nil && s.createdAt == 0 {
		s.createdAt = t.Unix()
	}
	if usage := obj(reply["usage"]); usage != nil {
		s.usage = usage
	}
}

func interactionsError(value object, fallback string) error {
	for _, message := range []string{text(obj(value["error"])["message"]), text(obj(obj(value["interaction"])["error"])["message"]), text(value["message"])} {
		if message != "" {
			return errors.New(message)
		}
	}
	return errors.New(fallback)
}

func (s *interactionsReply) usageCounts() (input, cached, output, thought int) {
	input = max(0, number(s.usage["total_input_tokens"]))
	cached = min(input, max(0, number(s.usage["total_cached_tokens"])))
	thought = max(0, number(s.usage["total_thought_tokens"]))
	output = max(0, number(s.usage["total_output_tokens"])) + thought
	return
}

func (s *interactionsReply) messageUsage() object {
	input, cached, output, _ := s.usageCounts()
	return object{"input_tokens": input - cached, "cache_read_input_tokens": cached, "cache_creation_input_tokens": 0, "output_tokens": output}
}

func (s *interactionsReply) responseUsage() object {
	input, cached, output, thought := s.usageCounts()
	return object{"input_tokens": input, "output_tokens": output, "total_tokens": input + output,
		"input_tokens_details": object{"cached_tokens": cached}, "output_tokens_details": object{"reasoning_tokens": thought}}
}

func (s *interactionsReply) response(status string) object {
	response := s.snapshot(status)
	response["created_at"] = s.createdAt
	return response
}

func (s *interactionsReply) start() error {
	if s.started {
		return nil
	}
	prefix := "resp_"
	if s.messages {
		prefix = "msg_"
	}
	if s.upstreamID == "" {
		s.id = prefix + provider.RequestID()
	} else {
		s.id = prefix + strings.TrimPrefix(s.upstreamID, prefix)
	}
	s.started = true
	if s.messages {
		usage := s.messageUsage()
		usage["output_tokens"] = 0
		return s.send("message_start", anthropicMessageStart(s.id, s.model, usage))
	}
	if err := s.send("response.created", object{"response": s.response("in_progress")}); err != nil {
		return err
	}
	return s.send("response.in_progress", object{"response": s.response("in_progress")})
}

func (s *interactionsReply) send(kind string, value object) error {
	if s.messages {
		if !s.streaming {
			return nil
		}
		return writeSSEEvent(s.w, kind, value)
	}
	return s.responsesEmitter.send(kind, value)
}

func (s *interactionsReply) writeError(status int, message string) {
	if s.messages {
		apiError(s.w, status, message)
	} else {
		writeResponsesError(s.w, status, message)
	}
}

func (s *interactionsReply) fail(err error) {
	if !s.streaming || !s.started {
		s.writeError(http.StatusBadGateway, err.Error())
		return
	}
	if s.messages {
		_ = s.send("error", object{"error": object{"type": "api_error", "message": err.Error()}})
		return
	}
	response := s.response("failed")
	response["error"] = object{"code": "server_error", "message": err.Error()}
	response["output"] = s.output
	_ = s.send("response.failed", object{"response": response})
}

func (s *interactionsReply) finish(reply object) error {
	status := text(reply["status"])
	if reply["error"] != nil {
		return interactionsError(reply, "Interactions request failed")
	}
	switch status {
	case "completed", "requires_action", "incomplete":
	default:
		return interactionsError(reply, fmt.Sprintf("Interactions ended with status %q", status))
	}
	if len(s.steps) == 0 {
		for i, value := range array(reply["steps"]) {
			if err := s.addStep(i, obj(value), true); err != nil {
				return err
			}
		}
	}
	if status != "incomplete" {
		for _, b := range s.steps[s.nextStep:] {
			if !b.stopped {
				return fmt.Errorf("Interactions completed with open step %d", b.index)
			}
		}
	}
	s.status = status
	s.metadata(reply)
	if s.tools != nil && s.tools.serial {
		validCalls := 0
		for _, b := range s.steps {
			if b.kind == "function_call" && b.stopped {
				if _, _, err := b.functionArguments(); err == nil && b.callID != "" && b.name != "" {
					validCalls++
					if validCalls > 1 {
						return errors.New("Interactions returned parallel tool calls after the client requested one at a time")
					}
				}
			}
		}
	}
	if err := s.drain(); err != nil {
		return err
	}
	if status == "requires_action" && len(s.calls) == 0 {
		return errors.New("Interactions requires action without a function call")
	}
	if err := s.start(); err != nil {
		return err
	}
	if s.messages {
		reason := "end_turn"
		if status == "incomplete" {
			reason = "max_tokens"
		} else if len(s.calls) > 0 {
			reason = "tool_use"
		}
		if s.streaming {
			if err := s.send("message_delta", anthropicMessageDelta(reason, s.messageUsage())); err != nil {
				return err
			}
			return s.send("message_stop", object{})
		}
		message := obj(anthropicMessageStart(s.id, s.model, s.messageUsage())["message"])
		message["content"], message["stop_reason"] = s.output, reason
		writeJSON(s.w, message)
		return nil
	}
	response := s.response("completed")
	response["output"], response["usage"] = s.output, s.responseUsage()
	if status == "incomplete" {
		response["status"] = "incomplete"
		response["incomplete_details"] = object{"reason": "max_output_tokens"}
	}
	if s.streaming {
		return s.send("response."+text(response["status"]), object{"response": response})
	}
	writeJSON(s.w, response)
	return nil
}

func (s *interactionsReply) drain() error {
	for s.nextStep < len(s.steps) {
		b := s.steps[s.nextStep]
		if b.kind == "function_call" {
			done, err := s.function(b)
			if err != nil || !done {
				return err
			}
		} else {
			if err := s.textStep(b); err != nil {
				return err
			}
			if !b.stopped && s.status == "" {
				return nil
			}
		}
		s.nextStep++
	}
	return nil
}

// Buffer a whole function call before publishing it: transformed tools need
// the arguments to resolve their client name, and an incomplete call must never
// appear to be a valid operation the client can execute.
func (s *interactionsReply) function(b *interactionsStep) (bool, error) {
	if s.tools != nil && s.tools.serial && s.status == "" {
		return false, nil
	}
	if !b.stopped {
		return s.status == "incomplete", nil
	}
	args, raw, err := b.functionArguments()
	if err != nil || b.callID == "" || b.name == "" {
		// Some providers close the last step even when its argument JSON was
		// cut off. Wait for the terminal status before deciding its fate.
		if s.status == "" {
			return false, nil
		}
		if s.status == "incomplete" {
			return true, nil
		}
		return false, fmt.Errorf("Interactions function call at step %d has invalid arguments or is missing its ID or name", b.index)
	}
	if s.calls[b.callID] {
		return false, fmt.Errorf("Interactions repeated function call ID %q", b.callID)
	}
	var item object
	if s.messages {
		item, err = s.tools.messagesCall(b.callID, b.name, args)
	} else {
		item, err = s.tools.responsesCall(b.callID, b.name, raw, args)
	}
	if err != nil {
		return false, err
	}
	if err := s.start(); err != nil {
		return false, err
	}
	s.calls[b.callID] = true
	index := len(s.output)
	s.output = append(s.output, item)
	if !s.streaming {
		return true, nil
	}
	if !s.messages {
		return true, s.emitOutputItem(index, item)
	}
	initial := object{"type": "tool_use", "id": item["id"], "name": item["name"], "input": object{}}
	if err := s.send("content_block_start", object{"index": index, "content_block": initial}); err != nil {
		return false, err
	}
	input, err := json.Marshal(item["input"])
	if err != nil {
		return false, err
	}
	if err := s.send("content_block_delta", object{"index": index, "delta": anthropicBlockDelta("tool_use", string(input))}); err != nil {
		return false, err
	}
	return true, s.send("content_block_stop", object{"index": index})
}

func (s *interactionsReply) textStep(b *interactionsStep) error {
	value := b.value.String()
	thinking := b.kind == "thought"
	complete := b.stopped || s.status == "incomplete"
	var signature string
	if thinking && b.stopped {
		var scope string
		if s.tools != nil {
			scope = s.tools.scope
		}
		signature = encodeInteractionsSignature(s.upstreamModel, scope, b.signature.String())
	}
	if value == "" && signature == "" {
		return nil
	}
	if err := s.start(); err != nil {
		return err
	}
	index := len(s.output)
	if s.messages {
		kind, field := "text", "text"
		if thinking {
			kind, field = "thinking", "thinking"
		}
		if !b.opened {
			initial := object{"type": kind, field: ""}
			if thinking {
				initial["signature"] = ""
			}
			if err := s.send("content_block_start", object{"index": index, "content_block": initial}); err != nil {
				return err
			}
			b.opened = true
		}
		if delta := value[b.emitted:]; delta != "" {
			if err := s.send("content_block_delta", object{"index": index, "delta": anthropicBlockDelta(kind, delta)}); err != nil {
				return err
			}
			b.emitted = len(value)
		}
		if !complete {
			return nil
		}
		item := object{"type": kind, field: value}
		if thinking {
			item["signature"] = signature
			if signature != "" {
				if err := s.send("content_block_delta", anthropicSignatureDelta(index, signature)); err != nil {
					return err
				}
			}
		}
		s.output = append(s.output, item)
		return s.send("content_block_stop", object{"index": index})
	}
	return s.responseTextStep(b, index, thinking, complete, value, signature)
}

func (s *interactionsReply) responseTextStep(b *interactionsStep, index int, thinking, complete bool, value, signature string) error {
	kind, idPrefix := "message", "msg_"
	if thinking {
		kind, idPrefix = "reasoning", "rs_"
	}
	id := idPrefix + s.id + "_" + strconv.Itoa(index)
	if !b.opened {
		item := object{"type": kind, "id": id, "status": "in_progress"}
		if thinking {
			item["summary"] = []any{}
		} else {
			item["role"], item["content"] = "assistant", []any{}
		}
		if err := s.send("response.output_item.added", object{"output_index": index, "item": item}); err != nil {
			return err
		}
		if !thinking {
			if err := s.send("response.content_part.added", object{"output_index": index, "item_id": id, "content_index": 0, "part": responsesEmptyPart(false)}); err != nil {
				return err
			}
		}
		b.opened = true
	}
	if thinking && value != "" && !b.summaryOpened {
		part := object{"type": "summary_text", "text": ""}
		if err := s.send("response.reasoning_summary_part.added", object{"output_index": index, "item_id": id, "summary_index": 0, "part": part}); err != nil {
			return err
		}
		b.summaryOpened = true
	}
	if delta := value[b.emitted:]; delta != "" {
		event, field := "response.output_text.delta", "content_index"
		if thinking {
			event, field = "response.reasoning_summary_text.delta", "summary_index"
		}
		if err := s.send(event, object{"output_index": index, "item_id": id, field: 0, "delta": delta}); err != nil {
			return err
		}
		b.emitted = len(value)
	}
	if !complete {
		return nil
	}
	item := object{"type": kind, "id": id, "status": "completed"}
	if !b.stopped {
		item["status"] = "incomplete"
	}
	if thinking {
		item["summary"] = []any{}
		if signature != "" {
			item["encrypted_content"] = signature
		}
		if b.summaryOpened {
			part := object{"type": "summary_text", "text": value}
			item["summary"] = []any{part}
			if err := s.send("response.reasoning_summary_text.done", object{"output_index": index, "item_id": id, "summary_index": 0, "text": value}); err != nil {
				return err
			}
			if err := s.send("response.reasoning_summary_part.done", object{"output_index": index, "item_id": id, "summary_index": 0, "part": part}); err != nil {
				return err
			}
		}
	} else {
		part := object{"type": "output_text", "text": value, "annotations": []any{}}
		item["role"], item["content"] = "assistant", []any{part}
		if err := s.emitMessagePartClose(index, id, part, ""); err != nil {
			return err
		}
	}
	s.output = append(s.output, item)
	return s.send("response.output_item.done", object{"output_index": index, "item": item})
}
