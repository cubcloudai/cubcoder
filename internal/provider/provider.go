// Package provider abstracts the model backend behind a single interface so
// the agent loop is provider-agnostic. The MVP ships an OpenAI-compatible
// client (LiteLLM → local model); a native Anthropic client is added later
// behind the same interface.
package provider

import "context"

// Message is a provider-agnostic chat message.
type Message struct {
	Role       string     // "system" | "user" | "assistant" | "tool"
	Content    string     // text content (may be empty when ToolCalls is set)
	ToolCalls  []ToolCall // assistant-issued tool calls
	ToolCallID string     // set on a "tool" message: which call it answers
	Name       string     // set on a "tool" message: the tool name
}

// ToolCall is a model request to run a tool.
type ToolCall struct {
	ID   string // provider call id (echoed back on the tool result)
	Name string
	Args string // raw JSON arguments
}

// ToolSchema describes a tool to the model (JSON Schema parameters).
type ToolSchema struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// Response is one model turn: either text, tool calls, or both.
type Response struct {
	Content   string
	ToolCalls []ToolCall
	// Truncated is set when the model stopped because it hit the output token
	// limit (OpenAI finish_reason "length" / Anthropic stop_reason "max_tokens").
	// A turn cut off mid-tool-call has incomplete JSON arguments, so the agent
	// must not record or execute them.
	Truncated bool
}

// StreamFunc receives assistant text as it streams. May be nil.
type StreamFunc func(textDelta string)

// Provider is a model backend.
type Provider interface {
	// Chat sends the conversation plus available tools and returns one turn.
	// If onText is non-nil, assistant text is delivered incrementally as it
	// streams; the assembled turn (text + tool calls) is still returned.
	Chat(ctx context.Context, messages []Message, tools []ToolSchema, onText StreamFunc) (*Response, error)
	// Name identifies the backend (for logs / status).
	Name() string
}
