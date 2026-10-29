package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"cubcoder/internal/provider"
	"cubcoder/internal/tools"
)

// A run that repeats the same failing step round after round must be stopped by
// the loop breaker, after one change-approach nudge (CC-14). An unknown tool
// yields an identical error every round without touching the filesystem.
func TestLoopBreakerStops(t *testing.T) {
	call := []provider.ToolCall{{ID: "c1", Name: "frobnicate", Args: `{}`}}
	resps := make([]*provider.Response, loopStopAt+2)
	for i := range resps {
		resps[i] = &provider.Response{ToolCalls: call}
	}
	stub := &stubProvider{responses: resps}

	a := New(stub, tools.New())
	err := a.Run(context.Background(), "do the thing")

	var re *RepeatError
	if !errors.As(err, &re) {
		t.Fatalf("expected RepeatError, got %v", err)
	}
	if stub.calls != loopStopAt {
		t.Fatalf("expected the loop to stop after %d rounds, got %d", loopStopAt, stub.calls)
	}
	var nudged bool
	for _, m := range stub.lastSent {
		if m.Role == "user" && strings.Contains(m.Content, "Change approach") {
			nudged = true
		}
	}
	if !nudged {
		t.Fatal("expected a change-approach nudge before the loop stopped")
	}
}

// A successful read repeated many times (legitimate polling) must NOT trip the
// loop breaker: only errors and mutating calls count.
func TestLoopBreakerIgnoresCleanReads(t *testing.T) {
	// list_dir on "." succeeds every time and is not mutating.
	call := []provider.ToolCall{{ID: "c1", Name: "list_dir", Args: `{"path":"."}`}}
	resps := make([]*provider.Response, loopStopAt+3)
	for i := range resps[:len(resps)-1] {
		resps[i] = &provider.Response{ToolCalls: call}
	}
	resps[len(resps)-1] = &provider.Response{Content: "done"} // finally stops on its own
	stub := &stubProvider{responses: resps}

	a := New(stub, tools.New())
	if err := a.Run(context.Background(), "poll the dir"); err != nil {
		t.Fatalf("clean polling should not be stopped as a loop: %v", err)
	}
}

// A run that stops with an open todo_write item is nudged once to continue or
// explain, then allowed to end (CC-14).
func TestIncompletePlanNudge(t *testing.T) {
	stub := &stubProvider{responses: []*provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "c1", Name: "todo_write", Args: `{"todos":[{"id":"1","content":"finish X","status":"in_progress"}]}`}}},
		{Content: "all done"},                // tries to stop with the item still open
		{Content: "leaving X for next time"}, // after the nudge, stops again
	}}

	a := New(stub, tools.New())
	if err := a.Run(context.Background(), "do X"); err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if stub.calls != 3 {
		t.Fatalf("expected 3 turns (plan, stop-nudged, stop), got %d", stub.calls)
	}
	var nudged bool
	for _, m := range stub.lastSent {
		if m.Role == "user" && strings.Contains(m.Content, "plan still has open items") {
			nudged = true
		}
	}
	if !nudged {
		t.Fatal("expected an incomplete-plan nudge")
	}
}

// At the iteration cap, the error lists the still-open plan items (CC-14).
func TestMaxItersListsOpenPlan(t *testing.T) {
	e := &MaxItersError{N: 30, Open: []string{"write the parser", "add tests"}}
	msg := e.Error()
	if !strings.Contains(msg, "remaining plan items") ||
		!strings.Contains(msg, "write the parser") ||
		!strings.Contains(msg, "add tests") {
		t.Fatalf("max-iters error should list open plan items, got: %q", msg)
	}
}
