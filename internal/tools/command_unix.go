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

// commandShellLabel names the shell in the run_command description. Unix always
// uses /bin/sh.
func commandShellLabel() string { return "sh -c" }

// runShell starts cmd and returns its combined output. On Unix the process
// group set up by shellCmd already gives the cancel hook a whole-tree kill, so
// the standard CombinedOutput is all that's needed.
func runShell(cmd *exec.Cmd) ([]byte, error) { return cmd.CombinedOutput() }
