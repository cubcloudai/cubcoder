//go:build windows

package tools

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

// shellCmd runs a command line through the Windows shell. The model writes
// POSIX shell, so the default is Git Bash when installed; cmd.exe is the
// fallback and an explicit choice. See pickWindowsShell for selection.
//
// Three bugs the naive `exec.Command("cmd", "/C", command)` caused:
//   - CC-1: Go escapes inner quotes the C-runtime way (\"), which cmd.exe does
//     not parse, so `cat "sub dir/a.txt"` and quoted commit messages failed.
//     Git Bash expects Go's quoting; the cmd path sets the raw CmdLine itself.
//   - CC-18: "cmd" was resolved through PATH, so any cmd.exe early on PATH
//     hijacked every command. We launch the shell by absolute path.
//   - CC-2: the description claimed `sh -c` on every platform; commandShellLabel
//     now reports the shell actually in use.
func shellCmd(ctx context.Context, command string) *exec.Cmd {
	kind, path := pickWindowsShell(shellOverride, os.Getenv("ComSpec"), findGitBash, findPwsh)
	switch kind {
	case kindPOSIX:
		// Go's argv quoting is what bash.exe expects: inner quotes survive.
		return exec.CommandContext(ctx, path, "-c", command)
	case kindPwsh:
		return exec.CommandContext(ctx, path, "-NoProfile", "-NonInteractive", "-Command", command)
	default: // cmd.exe
		// Build the command line ourselves so Go does not re-escape the inner
		// quotes. /d skips AutoRun, /s keeps everything inside the outer quotes
		// verbatim, /c runs it. The leading token is argv[0] (cmd ignores it);
		// the real program is path (absolute), passed as lpApplicationName, so
		// nothing is resolved through PATH.
		cmd := exec.CommandContext(ctx, path)
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + command + `"`}
		return cmd
	}
}

// commandShellLabel names the shell in the run_command description so the model
// writes syntax the shell understands (CC-2).
func commandShellLabel() string {
	kind, _ := pickWindowsShell(shellOverride, os.Getenv("ComSpec"), findGitBash, findPwsh)
	switch kind {
	case kindPOSIX:
		return "POSIX shell via Git Bash, bash -c"
	case kindPwsh:
		return "PowerShell -Command"
	default:
		return "cmd.exe /d /s /c"
	}
}

// ntResumeProcess resumes every thread of a process. Used to release a child
// started CREATE_SUSPENDED once it has been placed in its job object.
var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// runShell starts cmd under a Windows job object so a timeout or Esc cancel
// kills the whole process tree, not just the shell (CC-3). On Windows, killing
// the shell alone orphans the children it spawned — a test runner, a dev server
// — and leaks them. A job object holds the shell and everything it launches, so
// TerminateJobObject takes the tree down together.
//
// The child is started suspended, assigned to the job, then resumed, so a
// process it spawns in its first instants cannot slip out of the job before the
// assignment lands. KILL_ON_JOB_CLOSE is deliberately left unset: a command
// that intentionally backgrounds a process should outlive run_command.
func runShell(cmd *exec.Cmd) ([]byte, error) {
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf

	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		// No job object available: run without tree control rather than fail.
		if err := cmd.Start(); err != nil {
			return buf.Bytes(), err
		}
		return buf.Bytes(), cmd.Wait()
	}
	defer windows.CloseHandle(job)

	// Cancel (fired by CommandContext on timeout or Esc) takes down the job.
	cmd.Cancel = func() error { return windows.TerminateJobObject(job, 1) }

	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED

	if err := cmd.Start(); err != nil {
		return buf.Bytes(), err
	}

	pid := uint32(cmd.Process.Pid)
	h, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME,
		false, pid)
	if err != nil {
		// Couldn't get a handle to assign/resume. The child is suspended, so
		// Wait would hang: resume it by a fresh handle, falling back to a kill so
		// the command fails fast instead of blocking forever.
		if !resumeByPID(pid) {
			_ = cmd.Process.Kill()
		}
		return buf.Bytes(), cmd.Wait()
	}
	_ = windows.AssignProcessToJobObject(job, h)
	ntResumeProcess.Call(uintptr(h))
	windows.CloseHandle(h)

	return buf.Bytes(), cmd.Wait()
}

// startJob starts a background command (F6) without waiting, under a job object
// (so its whole tree can be killed later), and returns a function that
// terminates that job. The child is started suspended, assigned, then resumed,
// mirroring runShell, so nothing escapes the job before assignment.
func startJob(cmd *exec.Cmd) (func(), error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		if e := cmd.Start(); e != nil {
			return nil, e
		}
		p := cmd.Process
		return func() { _ = p.Kill() }, nil
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	if err := cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return nil, err
	}
	pid := uint32(cmd.Process.Pid)
	if h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_SUSPEND_RESUME, false, pid); err == nil {
		_ = windows.AssignProcessToJobObject(job, h)
		ntResumeProcess.Call(uintptr(h))
		windows.CloseHandle(h)
	} else if !resumeByPID(pid) {
		_ = cmd.Process.Kill()
	}
	return func() {
		windows.TerminateJobObject(job, 1)
		windows.CloseHandle(job)
	}, nil
}

// resumeByPID resumes a process by opening a fresh suspend/resume handle. It
// reports whether the resume call was issued.
func resumeByPID(pid uint32) bool {
	h, err := windows.OpenProcess(windows.PROCESS_SUSPEND_RESUME, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	ntResumeProcess.Call(uintptr(h))
	return true
}

// findGitBash locates Git Bash: PATH first, then the usual install locations.
func findGitBash() (string, bool) {
	if p, err := exec.LookPath("bash.exe"); err == nil {
		return p, true
	}
	var cands []string
	for _, env := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)"} {
		if base := os.Getenv(env); base != "" {
			cands = append(cands, filepath.Join(base, "Git", "bin", "bash.exe"))
		}
	}
	if la := os.Getenv("LocalAppData"); la != "" {
		cands = append(cands, filepath.Join(la, "Programs", "Git", "bin", "bash.exe"))
	}
	for _, c := range cands {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c, true
		}
	}
	return "", false
}

// findPwsh locates PowerShell: pwsh (7+) first, then Windows PowerShell.
func findPwsh() (string, bool) {
	for _, name := range []string{"pwsh.exe", "powershell.exe"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, true
		}
	}
	return "", false
}
