package agent

import (
	"context"
	"strings"
	"testing"

	"cubcoder/internal/provider"
	"cubcoder/internal/tools"
)

// stubProvider returns a scripted sequence of responses, one per Chat call,
// and records the messages it was sent so tests can assert on history.
type stubProvider struct {
	responses []*provider.Response
	calls     int
	lastSent  []provider.Message
}

func (s *stubProvider) Name() string { return "stub" }

func (s *stubProvider) Chat(_ context.Context, messages []provider.Message, _ []provider.ToolSchema, _ provider.StreamFunc) (*provider.Response, error) {
	s.lastSent = messages
	r := s.responses[s.calls]
	s.calls++
	return r, nil
}

// A truncated write_file call (unterminated JSON, like a real token-limit cut
// off) must never be recorded into history, and the model must be nudged to
// retry. Recording it would 400 the next request when the gateway re-parses
// the broken arguments.
func TestTruncatedToolCallDoesNotPoisonHistory(t *testing.T) {
	stub := &stubProvider{responses: []*provider.Response{
		{
			Truncated: true,
			ToolCalls: []provider.ToolCall{{
				ID:   "call_1",
				Name: "write_file",
				Args: `{"content": "package convert\n\nimport (`, // cut off mid-string
			}},
		},
		{Content: "done"}, // clean final turn after the retry nudge
	}}

	a := New(stub, tools.New())
	if err := a.Run(context.Background(), "write a big file"); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}

	// Every assistant message sent back to the provider must carry only valid
	// (or empty) tool-call arguments — never the truncated string.
	for _, m := range stub.lastSent {
		for _, tc := range m.ToolCalls {
			if hasIncompleteToolCall([]provider.ToolCall{tc}) {
				t.Fatalf("history was poisoned with incomplete tool call args: %q", tc.Args)
			}
		}
	}

	// The model should have been nudged to retry rather than left stuck.
	var nudged bool
	for _, m := range stub.lastSent {
		if m.Role == "user" && strings.Contains(m.Content, "cut off at the output token limit") {
			nudged = true
		}
	}
	if !nudged {
		t.Fatal("expected a truncation nudge in the conversation, found none")
	}
}

// A turn with no finish_reason flag but invalid JSON args (server didn't report
// the cut off) must still be caught by the structural check.
func TestIncompleteArgsCaughtWithoutTruncatedFlag(t *testing.T) {
	if !hasIncompleteToolCall([]provider.ToolCall{{Name: "write_file", Args: `{"content": "oops`}}) {
		t.Fatal("expected incomplete JSON args to be detected")
	}
	if hasIncompleteToolCall([]provider.ToolCall{{Name: "list_dir", Args: ""}}) {
		t.Fatal("empty args (no-param tool) must be treated as valid")
	}
	if hasIncompleteToolCall([]provider.ToolCall{{Name: "read_file", Args: `{"path":"x.go"}`}}) {
		t.Fatal("complete JSON args must be treated as valid")
	}
}
