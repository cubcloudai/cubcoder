// Package provider abstracts the model backend behind a single interface so
// the agent loop is provider-agnostic. The MVP ships an OpenAI-compatible
// client (LiteLLM → local model); a native Anthropic client is added later
// behind the same interface.
package provider

import (
	"context"
	"encoding/json"
)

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

// Token-budget tuning. The input estimate is deliberately rough: we don't ship
// the model's tokenizer, so we overestimate (code packs more tokens per byte
// than prose) and keep a margin for chat-template overhead the estimate misses.
const (
	estCharsPerToken = 3    // bytes per token; low ⇒ overestimate input ⇒ safer cap
	estPerMessage    = 4    // structural tokens (role markers, wrappers) per message
	budgetMargin     = 4096 // headroom for estimation error and template overhead
	budgetFloor      = 512  // below this, a turn isn't worth sending
)

// EstimateInputTokens approximates the prompt size of a turn so a provider can
// shrink its output cap to fit the model's context window. It counts message
// and tool-schema bytes, converts at a conservative ratio, and adds per-message
// structural overhead. It overestimates on purpose; exact accounting would need
// the model's own tokenizer.
func EstimateInputTokens(messages []Message, tools []ToolSchema) int {
	chars := 0
	for _, m := range messages {
		chars += len(m.Role) + len(m.Content) + len(m.Name) + len(m.ToolCallID)
		for _, tc := range m.ToolCalls {
			chars += len(tc.ID) + len(tc.Name) + len(tc.Args)
		}
	}
	for _, t := range tools {
		chars += len(t.Name) + len(t.Description)
		if b, err := json.Marshal(t.Parameters); err == nil {
			chars += len(b)
		}
	}
	return chars/estCharsPerToken + len(messages)*estPerMessage
}

// CapOutputTokens returns how many output tokens to request: the configured
// ceiling, shrunk to whatever the context window has left after the input. A
// contextLimit of 0 means "unknown" and the configured value passes through. ok
// is false when the remaining budget is below budgetFloor — the caller should
// surface a clear "context full" error rather than send a doomed request.
func CapOutputTokens(configured, contextLimit, inputTokens int) (max int, ok bool) {
	if contextLimit <= 0 {
		return configured, true
	}
	max = configured
	if budget := contextLimit - inputTokens - budgetMargin; budget < max {
		max = budget
	}
	if max < budgetFloor {
		return max, false
	}
	return max, true
}

// Provider is a model backend.
type Provider interface {
	// Chat sends the conversation plus available tools and returns one turn.
	// If onText is non-nil, assistant text is delivered incrementally as it
	// streams; the assembled turn (text + tool calls) is still returned.
	Chat(ctx context.Context, messages []Message, tools []ToolSchema, onText StreamFunc) (*Response, error)
	// Name identifies the backend (for logs / status).
	Name() string
	// ContextWindow is the model's total token budget (input + output), used to
	// decide when to compact history. 0 means unknown.
	ContextWindow() int
}
