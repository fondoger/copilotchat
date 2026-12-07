package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const skipInteractionThoughtSignature = "skip_thought_signature_validator"

// Interactions represents history as one flat, ordered list of input and output steps.
type interactionStep struct {
	Type      string               `json:"type"`
	Content   []interactionContent `json:"content,omitempty"`
	Summary   []interactionContent `json:"summary,omitempty"`
	Signature string               `json:"signature,omitempty"`
	ID        string               `json:"id,omitempty"`
	Name      string               `json:"name,omitempty"`
	Arguments json.RawMessage      `json:"arguments,omitempty"`
	CallID    string               `json:"call_id,omitempty"`
	Result    any                  `json:"result,omitempty"`
	IsError   bool                 `json:"is_error,omitempty"`
	Error     json.RawMessage      `json:"error,omitempty"`
}

type interactionContent struct {
	Type        string            `json:"type"`
	Text        *string           `json:"text,omitempty"`
	MIMEType    string            `json:"mime_type,omitempty"`
	Data        string            `json:"data,omitempty"`
	URI         string            `json:"uri,omitempty"`
	Annotations []json.RawMessage `json:"annotations,omitempty"`
}

func interactionContentParts(text string, files []Attachment) (parts []interactionContent, vision bool) {
	if text != "" {
		parts = append(parts, interactionContent{Type: "text", Text: &text})
	}
	for _, file := range files {
		kind := "document"
		if strings.HasPrefix(file.MIME, "image/") {
			kind, vision = "image", true
		}
		parts = append(parts, interactionContent{Type: kind, MIMEType: file.MIME, Data: file.Data})
	}
	return parts, vision
}

func interactionRequest(body map[string]any, request Request, model Model) (map[string]any, bool, error) {
	if err := applyThinking(body, request, model); err != nil {
		return nil, false, err
	}
	tools, err := requestTools(request.Tools, model)
	if err != nil {
		return nil, false, err
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}

	var input []interactionStep
	var systems []string
	vision := false
	pending := make(map[string]string)
	for _, message := range request.Messages {
		text, files, err := prepareAttachments(message.Content, message.Attachments, model)
		if err != nil {
			return nil, false, err
		}
		parts, images := interactionContentParts(text, files)
		vision = vision || images
		switch message.Role {
		case "system":
			if len(files) > 0 {
				return nil, false, errors.New("Interactions system instructions only support text")
			}
			if text != "" {
				systems = append(systems, text)
			}
		case "user":
			if len(parts) > 0 {
				input = append(input, interactionStep{Type: "user_input", Content: parts})
			}
		case "assistant":
			steps, err := interactionAssistantSteps(message, request.Model, parts)
			if err != nil {
				return nil, false, err
			}
			signed := false
			for _, step := range steps {
				switch step.Type {
				case "thought":
					signed = signed || step.Signature != ""
				case "function_call":
					if _, exists := pending[step.ID]; exists {
						return nil, false, fmt.Errorf("duplicate Interactions tool call ID %q", step.ID)
					}
					pending[step.ID] = step.Name
					if !signed {
						// Older or cross-model tool history has no signature for this turn.
						input = append(input, interactionStep{Type: "thought", Signature: skipInteractionThoughtSignature})
						signed = true
					}
				}
				input = append(input, step)
			}
		case "tool":
			if message.ToolCallID == "" {
				return nil, false, errors.New("tool result is missing its call ID")
			}
			name, ok := pending[message.ToolCallID]
			if !ok {
				return nil, false, fmt.Errorf("Interactions tool result has no matching call for ID %q", message.ToolCallID)
			}
			delete(pending, message.ToolCallID)
			var result any = text
			if len(files) > 0 {
				result = parts
			}
			input = append(input, interactionStep{Type: "function_result", CallID: message.ToolCallID, Name: name, Result: result, IsError: message.ToolResultError})
		default:
			return nil, false, fmt.Errorf("unsupported message role %q", message.Role)
		}
	}
	if len(input) == 0 {
		return nil, false, errors.New("the conversation has no Interactions input")
	}
	body["store"], body["input"] = false, input
	if len(systems) > 0 {
		body["system_instruction"] = strings.Join(systems, "\n\n")
	}
	return body, vision, nil
}

func interactionAssistantSteps(message Message, model string, content []interactionContent) ([]interactionStep, error) {
	if replay := message.Replay; replay != nil && replay.Protocol == InteractionsEndpoint && replay.Model == model && len(replay.Blocks) != 0 {
		steps := make([]interactionStep, 0, len(replay.Blocks))
		for _, raw := range replay.Blocks {
			var step interactionStep
			if err := json.Unmarshal(raw, &step); err != nil {
				return nil, fmt.Errorf("invalid Interactions assistant replay: %w", err)
			}
			if err := step.validateOutput(); err != nil {
				return nil, err
			}
			steps = append(steps, step)
		}
		return steps, nil
	}
	var steps []interactionStep
	if len(content) > 0 {
		steps = append(steps, interactionStep{Type: "model_output", Content: content})
	}
	for _, call := range message.ToolCalls {
		step := interactionStep{Type: "function_call", ID: call.ID, Name: call.Name, Arguments: json.RawMessage(call.Arguments)}
		if err := step.validateOutput(); err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	return steps, nil
}

func (step interactionStep) validateOutput() error {
	if err := streamError(step.Error); err != nil {
		return err
	}
	switch step.Type {
	case "thought", "model_output":
		return nil
	case "function_call":
		if step.ID == "" || step.Name == "" || !validToolArguments(step.Arguments) {
			return errors.New("Interactions returned an incomplete or invalid tool call")
		}
		return nil
	default:
		return fmt.Errorf("unsupported Interactions output step %q", step.Type)
	}
}
