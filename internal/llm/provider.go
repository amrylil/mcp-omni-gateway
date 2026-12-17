package llm

import (
	"context"
	"encoding/json"
)

// Message roles used across all LLM providers.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// ToolDef describes a callable tool using JSON Schema.
type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ToolCall represents a tool invocation requested by an LLM.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// Message is the canonical chat turn across providers.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolName   string     `json:"tool_name,omitempty"`
}

// ChatRequest encapsulates an LLM completion or streaming request.
type ChatRequest struct {
	Messages    []Message
	Tools       []ToolDef
	Model       string  // optional per-request override
	Temperature float64 // <= 0 uses provider default
	MaxTokens   int     // <= 0 uses provider default
}

// Usage tracks token consumption when reported by the provider.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
	TotalTokens      int `json:"total_tokens,omitempty"`
}

// ChatResponse holds the completed text and/or requested tool calls.
type ChatResponse struct {
	Content      string     `json:"content,omitempty"`
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	FinishReason string     `json:"finish_reason,omitempty"`
	Model        string     `json:"model,omitempty"`
	Usage        Usage      `json:"usage,omitempty"`
}

// StreamDelta delivers incremental text chunks during ChatStream.
type StreamDelta struct {
	Text string
}

// Provider is the pluggable LLM adapter interface (OpenAI-compat, Gemini, Anthropic, etc.).
type Provider interface {
	Name() string
	Chat(ctx context.Context, req ChatRequest) (ChatResponse, error)
	ChatStream(ctx context.Context, req ChatRequest, onDelta func(StreamDelta) error) (ChatResponse, error)
}
