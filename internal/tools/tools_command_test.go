package tools

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// runWith executes the run_command tool with shrunken timeouts and restores
// them afterwards.
func runWith(t *testing.T, timeout, waitDelay time.Duration, command string) (string, time.Duration) {
	t.Helper()
	savedT, savedW := commandTimeout, commandWaitDelay
	commandTimeout, commandWaitDelay = timeout, waitDelay
	t.Cleanup(func() { commandTimeout, commandWaitDelay = savedT, savedW })

	tool := runCommand("", nil)
	start := time.Now()
	out, err := tool.Run(fmt.Sprintf(`{"command": %q}`, command))
	if err != nil {
		t.Fatalf("run_command errored: %v", err)
	}
	return out, time.Since(start)
}

// A background child that inherits the output pipes (a dev server, a forgotten
// `&`) must not block the tool after sh exits. Without WaitDelay this blocked
// until the child died — the multi-minute "running" hang.
func TestRunCommandReturnsDespiteBackgroundPipeHolder(t *testing.T) {
	out, took := runWith(t, 30*time.Second, 300*time.Millisecond, "sleep 30 & echo started")
	if took > 5*time.Second {
		t.Fatalf("tool blocked %v on a background pipe holder; want prompt return", took)
	}
	if !strings.Contains(out, "started") {
		t.Fatalf("output captured before the pipes closed must be returned; got %q", out)
	}
	if !strings.Contains(out, "exit_code=0") {
		t.Fatalf("sh exited cleanly, want exit_code=0; got %q", out)
	}
}

// On timeout the whole process group must die, including children sh spawned —
// killing only sh left a `node server.js` alive holding the pipes forever.
func TestRunCommandTimeoutKillsProcessGroup(t *testing.T) {
	out, took := runWith(t, 300*time.Millisecond, 300*time.Millisecond, "cd . && sleep 30 && echo unreachable")
	if took > 5*time.Second {
		t.Fatalf("timeout took %v to enforce; want prompt group kill", took)
	}
	if !strings.Contains(out, "timed out") {
		t.Fatalf("timeout must be reported to the model; got %q", out)
	}
	if strings.Contains(out, "unreachable") {
		t.Fatalf("command continued past the kill; got %q", out)
	}
}
