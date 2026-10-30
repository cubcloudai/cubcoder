//go:build !linux && !darwin && !windows

package tools

import (
	"context"
	"os/exec"
)

// shellCmd is the fallback for exotic non-Unix, non-Windows targets (plan9,
// js/wasm). Windows has its own builder in command_windows.go. This keeps the
// binary buildable; it is not expected to run real shells.
func shellCmd(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "cmd", "/C", command)
}

func commandShellLabel() string { return "cmd /C" }

// runShell starts cmd and returns its combined output. These targets get no
// special process-tree handling; the plain CombinedOutput keeps them building.
func runShell(cmd *exec.Cmd) ([]byte, error) { return cmd.CombinedOutput() }

// startJob starts a background command without waiting (F6). These targets get
// only a single-process kill.
func startJob(cmd *exec.Cmd) (func(), error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := cmd.Process
	return func() { _ = p.Kill() }, nil
}
