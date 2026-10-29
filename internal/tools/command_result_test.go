package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestCommandResultTimeoutReports124(t *testing.T) {
	// An expired deadline makes ctx.Err() == DeadlineExceeded.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	// code -1 is what a Unix signal-kill yields; the result must normalize it.
	out := commandResult(ctx, -1, "partial output", 5*time.Second)
	if !strings.Contains(out, "exit_code=124") {
		t.Fatalf("timed-out command must report exit_code=124, got: %q", out)
	}
	if !strings.Contains(out, "timed_out=true") {
		t.Fatalf("timed-out command must carry timed_out=true, got: %q", out)
	}
	if !strings.Contains(out, "timed out after 5s") {
		t.Fatalf("note must quote the deadline, got: %q", out)
	}
}

func TestCommandResultCleanExitUnchanged(t *testing.T) {
	out := commandResult(context.Background(), 0, "ok", time.Minute)
	if !strings.Contains(out, "exit_code=0") {
		t.Fatalf("clean exit should report its real code, got: %q", out)
	}
	if strings.Contains(out, "timed_out") {
		t.Fatalf("clean exit must not claim timed_out, got: %q", out)
	}
}

func TestCommandResultNonzeroExitPreserved(t *testing.T) {
	out := commandResult(context.Background(), 2, "boom", time.Minute)
	if !strings.Contains(out, "exit_code=2") {
		t.Fatalf("a real nonzero code must be preserved, got: %q", out)
	}
}
