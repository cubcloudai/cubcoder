package hooks

import (
	"bytes"
	"encoding/json"
	"io"
	"runtime"
	"strings"
	"testing"

	"cubcoder/internal/config"
)

func newD(t *testing.T, hooks map[string][]config.HookEntry, out *bytes.Buffer) *Dispatcher {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("hook commands use /bin/sh")
	}
	var w io.Writer // true nil when out is nil (avoids a typed-nil interface)
	if out != nil {
		w = out
	}
	d := New("sid-123456", "/p/sid.json", "/cwd", hooks, w)
	t.Cleanup(d.Close)
	return d
}

// pre_tool exit-code semantics (F1).
func TestRunPreToolSemantics(t *testing.T) {
	cases := []struct {
		name       string
		entry      config.HookEntry
		tool       string
		wantAllow  bool
		wantMsgSub string
	}{
		{"allow on 0", config.HookEntry{Command: "exit 0"}, "run_command", true, ""},
		{"refuse on 2", config.HookEntry{Command: `echo "nope rm" >&2; exit 2`}, "run_command", false, "nope rm"},
		{"fail-open on other", config.HookEntry{Command: "exit 7"}, "run_command", true, ""},
		{"fail-closed on other", config.HookEntry{Command: `echo boom >&2; exit 7`, Fail: "closed"}, "run_command", false, "boom"},
		{"non-matching tool allowed", config.HookEntry{Match: "run_command", Command: "exit 2"}, "write_file", true, ""},
		{"matching tool refused", config.HookEntry{Match: "run_command", Command: "exit 2"}, "run_command", false, "pre_tool hook refused"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := newD(t, map[string][]config.HookEntry{"pre_tool": {c.entry}}, nil)
			allow, msg := d.RunPreTool("", c.tool, `{"command":"rm -rf x"}`)
			if allow != c.wantAllow {
				t.Fatalf("allow=%v, want %v (msg=%q)", allow, c.wantAllow, msg)
			}
			if c.wantMsgSub != "" && !strings.Contains(msg, c.wantMsgSub) {
				t.Fatalf("msg %q should contain %q", msg, c.wantMsgSub)
			}
		})
	}
}

// NDJSON carries the session id, the worker (null when empty), and event fields.
func TestNDJSONStream(t *testing.T) {
	var buf bytes.Buffer
	d := newD(t, nil, &buf)
	d.Emit(SessionStart, "", nil)
	d.RunPostTool("w1", "run_command", `{"command":"ls"}`, intp(0), false, 12)

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 NDJSON lines, got %d: %q", len(lines), buf.String())
	}

	var start map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &start); err != nil {
		t.Fatal(err)
	}
	if start["event"] != "session_start" || start["session_id"] != "sid-123456" {
		t.Fatalf("session_start payload wrong: %v", start)
	}
	if start["worker"] != nil {
		t.Fatalf("empty worker should be null, got %v", start["worker"])
	}

	var post map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &post); err != nil {
		t.Fatal(err)
	}
	if post["event"] != "post_tool" || post["tool"] != "run_command" || post["worker"] != "w1" {
		t.Fatalf("post_tool payload wrong: %v", post)
	}
	if post["exit_code"] != float64(0) || post["ms"] != float64(12) {
		t.Fatalf("post_tool should carry exit_code and ms: %v", post)
	}
	// args embedded as a structured object, not a string.
	if _, ok := post["args"].(map[string]any); !ok {
		t.Fatalf("args should be an object: %v", post["args"])
	}
}

// A nil dispatcher is a no-op and never panics.
func TestNilDispatcher(t *testing.T) {
	var d *Dispatcher
	d.Emit(TurnEnd, "", nil)
	d.RunPostTool("", "x", "{}", nil, false, 0)
	if allow, _ := d.RunPreTool("", "x", "{}"); !allow {
		t.Fatal("nil dispatcher should allow")
	}
	d.Close()
}

func intp(n int) *int { return &n }
