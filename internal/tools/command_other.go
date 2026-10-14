//go:build !linux && !darwin

package tools

import (
	"context"
	"os/exec"
)

// shellCmd builds the exec.Cmd that runs a command line through the platform
// shell. On Windows (and any non-Unix target) that is `cmd /C`. There is no
// process-group kill here: CommandContext's default cancel terminates the
// process on timeout or Esc. POSIX shell syntax won't translate to cmd.exe, so
// command behavior differs from the Unix build — this exists to keep the
// Windows binary functional, not to match sh semantics.
func shellCmd(ctx context.Context, command string) *exec.Cmd {
	return exec.CommandContext(ctx, "cmd", "/C", command)
}
