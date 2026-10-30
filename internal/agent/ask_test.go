package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"cubcoder/internal/provider"
	"cubcoder/internal/tools"
)

// In a non-interactive run (no console), an ask_user call pauses the run with an
// AskUserError, and a valid tool result is recorded so -resume works (F4).
func TestAskUserStopsRun(t *testing.T) {
	stub := &stubProvider{responses: []*provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "c1", Name: "ask_user", Args: `{"question":"A or B?","options":["A","B"]}`}}},
		{Content: "should not be reached"},
	}}

	a := New(stub, tools.New()) // tools.New() has no console → ask_user pauses
	err := a.Run(context.Background(), "decide")

	var qe *tools.AskUserError
	if !errors.As(err, &qe) {
		t.Fatalf("expected AskUserError, got %v", err)
	}
	if stub.calls != 1 {
		t.Fatalf("run should have stopped after the ask_user turn, calls=%d", stub.calls)
	}

	msgs := a.Messages()
	last := msgs[len(msgs)-1]
	if last.Role != "tool" || !strings.Contains(last.Content, "Paused") {
		t.Fatalf("the ask_user call needs a recorded tool result for -resume, got %+v", last)
	}
}
