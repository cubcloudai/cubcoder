// Package hooks fires cubcoder lifecycle events to user-configured commands and,
// optionally, as an NDJSON event stream (F1). Blocking pre_tool hooks can refuse
// a tool call; every other event runs in the background in per-session order, so
// a slow hook never stalls a turn.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sync"
	"time"

	"cubcoder/internal/config"
)

// Event names.
const (
	SessionStart      = "session_start"
	PromptSubmit      = "prompt_submit"
	PreTool           = "pre_tool"
	PostTool          = "post_tool"
	PermissionRequest = "permission_request"
	Question          = "question"
	TurnEnd           = "turn_end"
	WorkerStart       = "worker_start"
	WorkerEnd         = "worker_end"
	ErrorEvent        = "error"
	SessionEnd        = "session_end"
)

// Dispatcher fires events for one session. A nil *Dispatcher is a no-op, so
// callers can hold one unconditionally.
type Dispatcher struct {
	sessionID   string
	sessionPath string
	cwd         string
	hooks       map[string][]config.HookEntry
	out         io.Writer // NDJSON sink; nil when -events is off
	outMu       sync.Mutex

	queue   chan func()
	wg      sync.WaitGroup
	reMu    sync.Mutex
	reCache map[string]*regexp.Regexp
}

// New builds a dispatcher. hooks may be nil; out is the NDJSON sink (nil to
// disable). When both are empty it still returns a usable (silent) dispatcher.
func New(sessionID, sessionPath, cwd string, hooks map[string][]config.HookEntry, out io.Writer) *Dispatcher {
	d := &Dispatcher{
		sessionID:   sessionID,
		sessionPath: sessionPath,
		cwd:         cwd,
		hooks:       hooks,
		out:         out,
		queue:       make(chan func(), 1024),
		reCache:     map[string]*regexp.Regexp{},
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for fn := range d.queue {
			fn()
		}
	}()
	return d
}

// Close drains pending background hooks (bounded) and stops the runner. Call it
// once, after emitting session_end, at process exit.
func (d *Dispatcher) Close() {
	if d == nil {
		return
	}
	close(d.queue)
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second): // never hang exit on a stuck hook
	}
}

// payload builds the common event object plus any extra fields.
func (d *Dispatcher) payload(event, worker string, extra map[string]any) map[string]any {
	p := map[string]any{
		"event":        event,
		"session_id":   d.sessionID,
		"session_path": d.sessionPath,
		"cwd":          d.cwd,
		"worker":       nilIfEmpty(worker),
		"ts":           time.Now().UTC().Format(time.RFC3339),
	}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func (d *Dispatcher) writeNDJSON(payload map[string]any) {
	if d.out == nil {
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	d.outMu.Lock()
	d.out.Write(append(data, '\n'))
	d.outMu.Unlock()
}

// Emit fires a non-blocking event: it writes the NDJSON line synchronously (so
// the stream stays ordered) and queues any matching hooks to run in the
// background, in order.
func (d *Dispatcher) Emit(event, worker string, extra map[string]any) {
	if d == nil {
		return
	}
	payload := d.payload(event, worker, extra)
	d.writeNDJSON(payload)
	entries := d.hooks[event]
	if len(entries) == 0 {
		return
	}
	tool, _ := extra["tool"].(string)
	data, _ := json.Marshal(payload)
	fn := func() {
		for _, e := range entries {
			if !d.matches(e.Match, tool) {
				continue
			}
			d.runOne(event, e, data)
		}
	}
	select {
	case d.queue <- fn:
	default: // queue full: drop rather than block the turn
	}
}

// RunPreTool fires pre_tool synchronously and returns whether the call is
// allowed. On refusal the string is the message the model sees. Semantics:
// exit 0 allows; exit 2 refuses (stderr is the message); any other exit or a
// timeout warns and allows, unless the entry is fail=closed, which refuses.
func (d *Dispatcher) RunPreTool(worker, tool, args string) (bool, string) {
	if d == nil {
		return true, ""
	}
	payload := d.payload(PreTool, worker, map[string]any{"tool": tool, "args": rawArgs(args)})
	d.writeNDJSON(payload)
	entries := d.hooks[PreTool]
	if len(entries) == 0 {
		return true, ""
	}
	data, _ := json.Marshal(payload)
	for _, e := range entries {
		if !d.matches(e.Match, tool) {
			continue
		}
		code, stderr, timedOut := d.runOne(PreTool, e, data)
		switch {
		case code == 0 && !timedOut:
			continue // this hook allows; check the rest
		case code == 2 && !timedOut:
			return false, refusalText(stderr, tool)
		default:
			if e.Fail == "closed" {
				return false, refusalText(stderr, tool)
			}
			fmt.Fprintf(os.Stderr, "cubcoder: pre_tool hook failed (exit %d%s), allowing %s\n",
				code, timedOutNote(timedOut), tool)
		}
	}
	return true, ""
}

// RunPostTool fires post_tool (non-blocking) with the call's outcome. exitCode
// is nil when the tool has no meaningful exit code.
func (d *Dispatcher) RunPostTool(worker, tool, args string, exitCode *int, timedOut bool, ms int64) {
	if d == nil {
		return
	}
	extra := map[string]any{
		"tool":      tool,
		"args":      rawArgs(args),
		"ms":        ms,
		"timed_out": timedOut,
	}
	if exitCode != nil {
		extra["exit_code"] = *exitCode
	}
	d.Emit(PostTool, worker, extra)
}

// runOne executes one hook command with the payload on stdin and the event in
// the environment. Returns its exit code, stderr, and whether it timed out.
func (d *Dispatcher) runOne(event string, e config.HookEntry, stdin []byte) (int, string, bool) {
	timeout := time.Duration(e.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		shell := os.Getenv("ComSpec")
		if shell == "" {
			shell = "cmd.exe"
		}
		cmd = exec.CommandContext(ctx, shell, "/c", e.Command)
	} else {
		cmd = exec.CommandContext(ctx, "/bin/sh", "-c", e.Command)
	}
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Env = append(os.Environ(),
		"CUBCODER_EVENT="+event,
		"CUBCODER_SESSION_ID="+d.sessionID,
	)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	cmd.Stdout = io.Discard
	err := cmd.Run()
	timedOut := ctx.Err() == context.DeadlineExceeded
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	return code, errBuf.String(), timedOut
}

// matches tests a hook's match pattern against a tool name. An empty pattern or
// a non-tool event (empty tool) matches. An invalid regexp falls back to an
// exact string compare.
func (d *Dispatcher) matches(pattern, tool string) bool {
	if pattern == "" || tool == "" {
		return true
	}
	d.reMu.Lock()
	re, ok := d.reCache[pattern]
	if !ok {
		re, _ = regexp.Compile(pattern)
		d.reCache[pattern] = re
	}
	d.reMu.Unlock()
	if re == nil {
		return pattern == tool
	}
	return re.MatchString(tool)
}

// rawArgs embeds a tool's JSON argument string as a JSON object when it parses,
// else as a plain string, so the payload's "args" is structured when possible.
func rawArgs(args string) any {
	trimmed := bytes.TrimSpace([]byte(args))
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid(trimmed) {
		return json.RawMessage(trimmed)
	}
	return args
}

func refusalText(stderr, tool string) string {
	if s := trimSpace(stderr); s != "" {
		return s
	}
	return "a pre_tool hook refused the " + tool + " call"
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func timedOutNote(t bool) string {
	if t {
		return ", timed out"
	}
	return ""
}

func trimSpace(s string) string {
	return string(bytes.TrimSpace([]byte(s)))
}
