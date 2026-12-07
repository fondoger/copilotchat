package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type interactionOutput struct {
	model string
	steps map[int]*streamedInteractionStep
}

type streamedInteractionStep struct {
	interactionStep
	arguments strings.Builder
	closed    bool
}

type interactionResponse struct {
	Status string            `json:"status"`
	Steps  []interactionStep `json:"steps"`
	Usage  *interactionUsage `json:"usage"`
	Error  json.RawMessage   `json:"error"`
}

type interactionDelta struct {
	Type        string              `json:"type"`
	Text        string              `json:"text"`
	Content     *interactionContent `json:"content"`
	Signature   string              `json:"signature"`
	Arguments   string              `json:"arguments"`
	Annotations []json.RawMessage   `json:"annotations"`
}

func (p *streamParser) interactionEvent(event string, data []byte) error {
	var chunk struct {
		EventType   string               `json:"event_type"`
		Index       *int                 `json:"index"`
		Step        interactionStep      `json:"step"`
		Delta       interactionDelta     `json:"delta"`
		Interaction *interactionResponse `json:"interaction"`
		Error       json.RawMessage      `json:"error"`
	}
	if err := json.Unmarshal(data, &chunk); err != nil {
		return fmt.Errorf("invalid Copilot Interactions event: %w", err)
	}
	if err := streamError(chunk.Error); err != nil {
		return err
	}
	if chunk.EventType != "" {
		event = chunk.EventType
	}
	switch event {
	case "step.start", "step.delta", "step.stop":
		if chunk.Index == nil || *chunk.Index < 0 {
			return errors.New("Copilot Interactions event has no valid step index")
		}
		index := *chunk.Index
		switch event {
		case "step.start":
			return p.interactionStart(index, chunk.Step)
		case "step.delta":
			return p.interactionDelta(index, chunk.Delta)
		default:
			return p.interactionStop(index)
		}
	case "interaction.completed":
		if err := p.interactionComplete(chunk.Interaction); err != nil {
			return err
		}
		return errStreamDone
	case "interaction.failed":
		if chunk.Interaction != nil {
			if err := streamError(chunk.Interaction.Error); err != nil {
				return err
			}
		}
		return errors.New("Copilot Interactions request failed")
	case "interaction.cancelled":
		return errors.New("Copilot Interactions request was cancelled")
	case "error":
		return errors.New("Copilot reported an Interactions streaming error")
	}
	return nil
}

func (p *streamParser) interactionSingle(data []byte) error {
	var result interactionResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("invalid Copilot Interactions response: %w", err)
	}
	return p.interactionComplete(&result)
}

func (p *streamParser) interactionStart(index int, step interactionStep) error {
	if p.interactions.steps == nil {
		p.interactions.steps = make(map[int]*streamedInteractionStep)
	}
	if p.interactions.steps[index] != nil {
		return fmt.Errorf("Copilot started Interactions step %d twice", index)
	}
	if err := streamError(step.Error); err != nil {
		return err
	}
	switch step.Type {
	case "thought":
		for _, part := range step.Summary {
			if part.Type == "text" && part.Text != nil {
				p.reasoning(*part.Text)
			}
		}
	case "model_output":
		for _, part := range step.Content {
			if part.Type == "text" && part.Text != nil {
				p.text(*part.Text)
			}
		}
	case "function_call":
		// The terminal status distinguishes truncated arguments from invalid calls.
	default:
		return fmt.Errorf("unsupported Interactions output step %q", step.Type)
	}
	p.interactions.steps[index] = &streamedInteractionStep{interactionStep: step}
	return nil
}

func (p *streamParser) interactionDelta(index int, delta interactionDelta) error {
	step := p.interactions.steps[index]
	if step == nil || step.closed {
		return fmt.Errorf("Copilot sent a delta for Interactions step %d that is not open", index)
	}
	switch {
	case delta.Type == "text" && step.Type == "model_output":
		if delta.Text != "" {
			appendInteractionContent(&step.Content, interactionContent{Type: "text", Text: &delta.Text})
			p.text(delta.Text)
		}
	case delta.Type == "text_annotation_delta" && step.Type == "model_output":
		if len(delta.Annotations) > 0 {
			empty := ""
			appendInteractionContent(&step.Content, interactionContent{Type: "text", Text: &empty, Annotations: delta.Annotations})
		}
	case delta.Type == "thought_summary" && step.Type == "thought":
		if part := delta.Content; part != nil {
			appendInteractionContent(&step.Summary, *part)
			if part.Type == "text" && part.Text != nil {
				p.reasoning(*part.Text)
			}
		}
	case delta.Type == "thought_signature" && step.Type == "thought":
		step.Signature += delta.Signature
	case delta.Type == "arguments_delta" && step.Type == "function_call":
		step.arguments.WriteString(delta.Arguments)
	default:
		return fmt.Errorf("unsupported Interactions delta %q for step type %q", delta.Type, step.Type)
	}
	return nil
}

func appendInteractionContent(parts *[]interactionContent, part interactionContent) {
	if n := len(*parts); n > 0 && part.Type == "text" && part.Text != nil {
		last := &(*parts)[n-1]
		if last.Type == "text" && last.Text != nil {
			*last.Text += *part.Text
			last.Annotations = append(last.Annotations, part.Annotations...)
			return
		}
	}
	*parts = append(*parts, part)
}

func (p *streamParser) interactionStop(index int) error {
	step := p.interactions.steps[index]
	if step == nil || step.closed {
		return fmt.Errorf("Copilot stopped Interactions step %d that is not open", index)
	}
	if step.arguments.Len() > 0 {
		step.Arguments = json.RawMessage(step.arguments.String())
	}
	step.closed = true
	return nil
}

func (p *streamParser) interactionComplete(result *interactionResponse) error {
	if result == nil {
		return errors.New("Copilot Interactions terminal event is missing the interaction")
	}
	p.interactionsUsage(result.Usage)
	p.completion.StopReason = result.Status
	if err := streamError(result.Error); err != nil {
		return err
	}
	// JSON completions and snapshot-only streams both carry a full step list.
	if len(p.interactions.steps) == 0 {
		for index, step := range result.Steps {
			if err := p.interactionStart(index, step); err != nil {
				return err
			}
			if err := p.interactionStop(index); err != nil {
				return err
			}
		}
	}
	switch result.Status {
	case "completed", "requires_action":
	case "incomplete":
		return errors.New("Copilot reached the model's output limit; the response is incomplete")
	default:
		return fmt.Errorf("Copilot Interactions finished with unexpected status %q", result.Status)
	}
	// Live events follow arrival order; persisted assistant content follows step order.
	var text, reasoning strings.Builder
	callIDs := make(map[string]bool)
	calls := make(map[int]*ToolCall)
	for expected, index := range sortedIndices(p.interactions.steps) {
		step := p.interactions.steps[index]
		if index != expected || !step.closed {
			return errors.New("Copilot Interactions completed with missing or unfinished steps")
		}
		if err := step.validateOutput(); err != nil {
			return err
		}
		if step.Type == "function_call" {
			if callIDs[step.ID] {
				return fmt.Errorf("Copilot returned duplicate Interactions tool call ID %q", step.ID)
			}
			callIDs[step.ID] = true
			calls[index] = &ToolCall{ID: step.ID, Name: step.Name, Arguments: string(step.Arguments)}
		}
		for _, part := range step.Content {
			if part.Type == "text" && part.Text != nil {
				text.WriteString(*part.Text)
			}
		}
		for _, part := range step.Summary {
			if part.Type == "text" && part.Text != nil {
				reasoning.WriteString(*part.Text)
			}
		}
	}
	if result.Status == "requires_action" && len(calls) == 0 {
		return errors.New("Copilot Interactions requires action but returned no tool calls")
	}
	p.calls = calls
	p.completion.Content, p.completion.Reasoning = text.String(), reasoning.String()
	p.done = true
	return nil
}

func (o *interactionOutput) replay() *Replay {
	if len(o.steps) == 0 {
		return nil
	}
	replay := &Replay{Protocol: InteractionsEndpoint, Model: o.model, Blocks: make([]json.RawMessage, 0, len(o.steps))}
	for index := range len(o.steps) {
		raw, err := json.Marshal(o.steps[index].interactionStep)
		if err != nil {
			return nil
		}
		replay.Blocks = append(replay.Blocks, raw)
	}
	return replay
}
