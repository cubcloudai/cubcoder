//go:build linux || darwin

package tools

import (
	"context"
	"os/exec"
	"syscall"
)

// shellCmd builds the exec.Cmd that runs a command line through the platform
// shell. On Unix that is `sh -c`, with the child placed in its own process
// group so a timeout or Esc cancel kills the whole group (the command plus any
// children it spawned), not just the shell.
func shellCmd(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return cmd
}
