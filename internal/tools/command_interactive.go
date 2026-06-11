package tools

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/creack/pty"
)

// runInteractive runs the command on a pseudo-terminal wired to the user's
// real terminal, so a command that prompts for input — most commonly a sudo or
// ssh password — can be answered by the user. The command's output streams live
// to con.Out (so the prompt is visible) and is captured in parallel for the
// model.
//
// A pty is what makes the prompt work: pty.Start puts the child in its own
// session with the pty as its controlling terminal, so it is the foreground
// process group of that pty and its reads from the terminal do not raise SIGTTIN
// (which would stop a backgrounded child reading our real terminal and hang the
// command). We then bridge bytes both ways. If there is no controlling terminal
// to read input from, this falls back to the captured, non-interactive run.
func runInteractive(ctx context.Context, root, command string, con *Console) (string, error) {
	// A fresh handle on the controlling terminal for input. Opening /dev/tty
	// (rather than reusing os.Stdin) gives us a descriptor we fully own: we can
	// unblock and close it the instant the command exits, so the input pump never
	// lingers to swallow the user's next keystroke at the REPL prompt.
	//
	// O_NONBLOCK is essential: it makes Go register the fd with the runtime
	// poller, so the input pump's blocked Read can be interrupted by a read
	// deadline (and by Close). Without it the Read is uninterruptible and the
	// <-inDone wait below would hang the whole REPL after the command finishes.
	tin, err := os.OpenFile("/dev/tty", os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return runCaptured(ctx, root, command)
	}

	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = root
	// pty.Start adds Setsid+Setctty, so the child's process group id equals its
	// pid; kill the whole group on timeout, matching runCaptured's behavior.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = commandWaitDelay

	ptmx, err := pty.Start(cmd)
	if err != nil {
		tin.Close()
		return runCaptured(ctx, root, command)
	}
	_ = pty.InheritSize(ptmx, tin) // size the pty to the real terminal

	// Pump the user's keystrokes (the typed password) into the command.
	inDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(ptmx, tin)
		close(inDone)
	}()

	// Mirror the command's output to the terminal while capturing it. This
	// returns when the child exits and the pty master reports EOF/EIO, so it is
	// also where we block until the command finishes.
	var buf bytes.Buffer
	_, _ = io.Copy(io.MultiWriter(con.Out, &buf), ptmx)

	err = cmd.Wait()

	// Stop the input pump before returning control to the REPL: the read deadline
	// wakes a poll-managed Read, and the Close is the reliable backstop.
	_ = tin.SetReadDeadline(time.Now())
	tin.Close()
	<-inDone
	ptmx.Close()

	code := 0
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	_ = err
	return commandResult(ctx, code, buf.String()), nil
}
