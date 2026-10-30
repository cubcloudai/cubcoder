package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"

	"cubcoder/internal/agent"
	"cubcoder/internal/orchestrator"
	"cubcoder/internal/provider"
	"cubcoder/internal/session"
	"cubcoder/internal/tools"
)

// jsonRun collects a one-shot run's commands for -output json (F5). Other fields
// of the result come from the tracker, the agent transcript, and the coordinator.
type jsonRun struct {
	commands []jsonCmd
}

type jsonCmd struct {
	Command  string `json:"command"`
	ExitCode *int   `json:"exit_code,omitempty"`
}

func (jr *jsonRun) onToolCall(name, args string) {
	if name != "run_command" {
		return
	}
	var a struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal([]byte(args), &a)
	jr.commands = append(jr.commands, jsonCmd{Command: a.Command})
}

func (jr *jsonRun) onToolResult(name, result string) {
	if name != "run_command" || len(jr.commands) == 0 {
		return
	}
	last := &jr.commands[len(jr.commands)-1]
	if code, ok := parseExitCode(result); ok {
		last.ExitCode = &code
	}
}

// parseExitCode reads the "exit_code=N" header that run_command emits.
func parseExitCode(result string) (int, bool) {
	head := result
	if i := strings.IndexByte(head, '\n'); i >= 0 {
		head = head[:i]
	}
	if !strings.HasPrefix(head, "exit_code=") {
		return 0, false
	}
	rest := strings.TrimPrefix(head, "exit_code=")
	if j := strings.IndexByte(rest, ' '); j >= 0 {
		rest = rest[:j]
	}
	n, err := strconv.Atoi(strings.TrimSpace(rest))
	return n, err == nil
}

// printJSONResult writes the single result object for a -output json run (F5).
func printJSONResult(jr *jsonRun, ag *agent.Agent, coord *orchestrator.Coordinator, sess *session.Session, err error) {
	commands := jr.commands
	if commands == nil {
		commands = []jsonCmd{}
	}
	result := map[string]any{
		"status":        jsonStatus(err),
		"text":          lastAssistantText(ag.Messages()),
		"files_changed": changedPaths(ag.Tools.Changes()),
		"commands":      commands,
		"tokens":        map[string]int{"input": usageIn, "output": usageOut, "cached": usageCached},
		"session":       sess.ID,
	}
	if ws := workerSummaries(coord.Records()); len(ws) > 0 {
		result["workers"] = ws
	}
	if qe := asQuestion(err); qe != nil {
		result["question"] = map[string]any{"question": qe.Question, "options": qe.Options}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(result)
}

// jsonStatus maps a run's error to a status string (F5).
func jsonStatus(err error) string {
	switch {
	case err == nil || errors.Is(err, context.Canceled):
		return "done"
	}
	var me *agent.MaxItersError
	if errors.As(err, &me) {
		return "max_iters"
	}
	if asQuestion(err) != nil {
		return "question"
	}
	return "error"
}

func lastAssistantText(msgs []provider.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" && strings.TrimSpace(msgs[i].Content) != "" {
			return msgs[i].Content
		}
	}
	return ""
}

func changedPaths(changes []tools.FileChange) []string {
	out := make([]string, 0, len(changes))
	for _, c := range changes {
		out = append(out, c.Path)
	}
	return out
}

func workerSummaries(records []orchestrator.Record) []map[string]any {
	var out []map[string]any
	for _, r := range records {
		w := map[string]any{"name": r.Name, "status": string(r.Status)}
		if r.ErrMsg != "" {
			w["error"] = r.ErrMsg
		}
		if r.Summary != "" {
			w["summary"] = r.Summary
		}
		out = append(out, w)
	}
	return out
}
