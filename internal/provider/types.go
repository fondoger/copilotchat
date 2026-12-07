// Package provider contains the shared model types and streaming protocols used
// by native provider clients. Authentication belongs to each provider.
package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Client is one account's model catalog and inference connection. Implementations
// keep provider-specific authentication and endpoint policies separate.
type Client interface {
	Host() string
	Account(context.Context) (AccountInfo, error)
	Models(context.Context) ([]Model, error)
	Stream(context.Context, Request, func(string)) error
	StreamWithTools(context.Context, Request, func(string)) (Completion, error)
	StreamWithEvents(context.Context, Request, func(StreamEvent)) (Completion, error)
}

type Model struct {
	ID                string            `json:"id"`
	Name              string            `json:"name"`
	Vision            bool              `json:"vision"`
	PDF               bool              `json:"pdf"`
	Endpoint          string            `json:"endpoint"`
	Endpoints         []string          `json:"endpoints,omitempty"` // All advertised protocols, for external clients.
	MaxOutputTokens   int               `json:"max_output_tokens"`
	ContextWindow     int               `json:"context_window,omitempty"`
	CreatedAt         string            `json:"created_at,omitempty"`
	Lifecycle         string            `json:"lifecycle,omitempty"`
	DeprecatedAt      string            `json:"deprecated_at,omitempty"`
	RetiresAt         string            `json:"retires_at,omitempty"`
	Line              string            `json:"line,omitempty"`
	Capabilities      json.RawMessage   `json:"capabilities,omitempty"` // Native Anthropic capability metadata, when supplied.
	StructuredOutputs bool              `json:"structured_outputs,omitempty"`
	Tools             bool              `json:"tools"`
	Reasoning         bool              `json:"reasoning"`
	VisionKnown       bool              `json:"vision_known"`
	PDFKnown          bool              `json:"pdf_known"`
	ToolsKnown        bool              `json:"tools_known"`
	NativeSearch      bool              `json:"native_search"`
	NativeSearchKnown bool              `json:"native_search_known"`
	ReasoningKnown    bool              `json:"reasoning_known"`
	ThinkingEfforts   []string          `json:"thinking_efforts,omitempty"`
	ThinkingLabels    map[string]string `json:"thinking_labels,omitempty"` // Optional display labels, including "default".
	AdaptiveThinking  bool              `json:"adaptive_thinking"`
	MinThinkingBudget int               `json:"min_thinking_budget,omitempty"`
	MaxThinkingBudget int               `json:"max_thinking_budget,omitempty"`
}

type AccountInfo struct {
	ID    string `json:"id,omitempty"`
	Login string `json:"login"`
	Host  string `json:"host"`
}

type Attachment struct {
	Name string `json:"name"`
	MIME string `json:"mime"`
	Data string `json:"data"` // Base64 file bytes, without a data URL prefix.
}

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // A complete JSON object once streaming finishes.
}

type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"input_schema"`
}

type Message struct {
	Role            string            `json:"role"`
	Content         string            `json:"content"`
	Attachments     []Attachment      `json:"attachments,omitempty"`
	ToolCalls       []ToolCall        `json:"tool_calls,omitempty"`
	ToolCallID      string            `json:"tool_call_id,omitempty"`
	ToolResultError bool              `json:"tool_result_error,omitempty"`
	Reasoning       string            `json:"reasoning,omitempty"`
	ReasoningOpaque string            `json:"reasoning_opaque,omitempty"`
	ProviderData    []json.RawMessage `json:"provider_data,omitempty"`
	Replay          *Replay           `json:"replay,omitempty"`
}

type Request struct {
	// ConversationState is opaque, provider-owned continuation metadata for native chat.
	ConversationState     json.RawMessage `json:"-"`
	AccountID             string          `json:"-"`
	Model                 string          `json:"model"`
	Messages              []Message       `json:"messages"`
	Tools                 []Tool          `json:"tools,omitempty"`
	NativeSearch          bool            `json:"native_search,omitempty"`
	ConversationID        string          `json:"conversation_id,omitempty"`
	Background            bool            `json:"background,omitempty"`
	ReasoningEffort       string          `json:"reasoning_effort,omitempty"`
	ThinkingBudgetTokens  int             `json:"thinking_budget_tokens,omitempty"`
	WantConversationTitle bool            `json:"-"`
}

type Usage struct {
	InputTokens          int  `json:"input_tokens"`
	OutputTokens         int  `json:"output_tokens"`
	CachedInputTokens    int  `json:"cached_input_tokens"`
	Available            bool `json:"available"`
	InputAvailable       bool `json:"input_available"`
	OutputAvailable      bool `json:"output_available"`
	CachedInputAvailable bool `json:"cached_input_available"`
}

type Metrics struct {
	Duration         time.Duration `json:"duration"`
	TimeToFirstToken time.Duration `json:"time_to_first_token"`
}

const (
	EventText      = "text"
	EventReasoning = "reasoning"
)

type StreamEvent struct {
	Kind  string `json:"kind"`
	Delta string `json:"delta"`
}

// Replay is the complete, ordered assistant output in its native protocol.
// Unlike ProviderData (legacy reasoning only), it replaces normalized history.
type Replay struct {
	Protocol string            `json:"protocol"`
	Model    string            `json:"model,omitempty"` // Set when native replay is bound to a model.
	Blocks   []json.RawMessage `json:"blocks"`
}

type Citation struct {
	URL   string `json:"url"`
	Title string `json:"title,omitempty"`
}

type Completion struct {
	ConversationState json.RawMessage   `json:"-"`
	ConversationTitle string            `json:"-"`
	Citations         []Citation        `json:"citations,omitempty"`
	StopReason        string            `json:"stop_reason,omitempty"`
	Content           string            `json:"content"`
	Reasoning         string            `json:"reasoning,omitempty"`
	ReasoningOpaque   string            `json:"reasoning_opaque,omitempty"`
	ToolCalls         []ToolCall        `json:"tool_calls,omitempty"`
	ProviderData      []json.RawMessage `json:"provider_data,omitempty"`
	Replay            *Replay           `json:"replay,omitempty"`
	Usage             Usage             `json:"usage"`
	Metrics           Metrics           `json:"metrics"`
}

// AssistantMessage preserves provider reasoning signatures for subsequent turns.
func (c Completion) AssistantMessage() Message {
	return Message{Role: "assistant", Content: c.Content, ToolCalls: c.ToolCalls,
		Reasoning: c.Reasoning, ReasoningOpaque: c.ReasoningOpaque, ProviderData: c.ProviderData, Replay: c.Replay}
}

type HTTPError struct {
	StatusCode int
	Message    string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("Copilot request failed (%d): %s", e.StatusCode, e.Message)
}
