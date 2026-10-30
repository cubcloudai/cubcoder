//go:build linux || darwin

package tools

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"syscall"
)

// unixShell resolves the shell once: bash when it is on PATH, otherwise
// /bin/sh. On Debian and Ubuntu /bin/sh is dash, which rejects bash-isms the
// model writes freely ([[ ]], arrays, `source`), so preferring bash makes the
// same prompt work across distros (CC-19). Arch already links sh to bash, so
// this is a no-op there.
var unixShell = sync.OnceValue(func() string {
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "/bin/sh"
})

// shellCmd builds the exec.Cmd that runs a command line through the platform
// shell, with the child placed in its own process group so a timeout or Esc
// cancel kills the whole group (the command plus any children it spawned), not
// just the shell.
func shellCmd(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, unixShell(), "-c", command)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return cmd
}

// commandShellLabel names the shell in the run_command description so the model
// writes syntax the shell understands.
func commandShellLabel() string {
	if strings.HasSuffix(unixShell(), "bash") {
		return "bash -c"
	}
	return "sh -c (POSIX only; no bash extensions)"
}

// runShell starts cmd and returns its combined output. On Unix the process
// group set up by shellCmd already gives the cancel hook a whole-tree kill, so
// the standard CombinedOutput is all that's needed.
func runShell(cmd *exec.Cmd) ([]byte, error) { return cmd.CombinedOutput() }

// startJob starts a background command (F6) without waiting and returns a
// function that kills its whole process group. shellCmd already set Setpgid, so
// the group id equals the pid.
func startJob(cmd *exec.Cmd) (func(), error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	return func() { _ = syscall.Kill(-pid, syscall.SIGKILL) }, nil
}
