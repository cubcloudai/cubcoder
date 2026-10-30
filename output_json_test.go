package main

import (
	"context"
	"errors"
	"testing"

	"cubcoder/internal/agent"
	"cubcoder/internal/tools"
)

func TestParseExitCode(t *testing.T) {
	cases := map[string]struct {
		code int
		ok   bool
	}{
		"exit_code=0\nhi":              {0, true},
		"exit_code=124 timed_out=true": {124, true},
		"exit_code=2":                  {2, true},
		"no header here":               {0, false},
	}
	for in, want := range cases {
		code, ok := parseExitCode(in)
		if ok != want.ok || (ok && code != want.code) {
			t.Errorf("parseExitCode(%q) = %d,%v; want %d,%v", in, code, ok, want.code, want.ok)
		}
	}
}

func TestJSONStatus(t *testing.T) {
	if jsonStatus(nil) != "done" {
		t.Error("nil -> done")
	}
	if jsonStatus(context.Canceled) != "done" {
		t.Error("canceled -> done")
	}
	if jsonStatus(&agent.MaxItersError{N: 30}) != "max_iters" {
		t.Error("max-iters")
	}
	if jsonStatus(&tools.AskUserError{Question: "q"}) != "question" {
		t.Error("question")
	}
	if jsonStatus(errors.New("boom")) != "error" {
		t.Error("error")
	}
}

func TestJSONRunCollectsCommands(t *testing.T) {
	jr := &jsonRun{}
	jr.onToolCall("run_command", `{"command":"echo hi"}`)
	jr.onToolResult("run_command", "exit_code=0\nhi")
	jr.onToolCall("read_file", `{"path":"x"}`) // ignored (not a command)
	jr.onToolCall("run_command", `{"command":"false"}`)
	jr.onToolResult("run_command", "exit_code=1\n")

	if len(jr.commands) != 2 {
		t.Fatalf("want 2 commands, got %d: %+v", len(jr.commands), jr.commands)
	}
	if jr.commands[0].Command != "echo hi" || *jr.commands[0].ExitCode != 0 {
		t.Errorf("first command wrong: %+v", jr.commands[0])
	}
	if jr.commands[1].Command != "false" || *jr.commands[1].ExitCode != 1 {
		t.Errorf("second command wrong: %+v", jr.commands[1])
	}
}
