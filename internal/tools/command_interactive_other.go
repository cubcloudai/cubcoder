//go:build !linux && !darwin

package tools

import (
	"context"
	"time"
)

// runInteractive has no pty-backed implementation off Unix: the pty bridge and
// the /dev/tty input handle it needs don't exist on Windows. Commands run
// captured instead, so a command that prompts for a password (sudo, ssh) can't
// be answered here — acceptable, since the sudo-prompt path is Unix-only anyway.
func runInteractive(ctx context.Context, root, command string, con *Console, timeout time.Duration) (string, error) {
	return runCaptured(ctx, root, command, timeout)
}
