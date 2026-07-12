package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"cubcoder/internal/provider"
	"cubcoder/internal/tools"
)

// stubProvider returns a scripted sequence of responses, one per Chat call,
// and records the messages it was sent so tests can assert on history.
type stubProvider struct {
	responses []*provider.Response
	calls     int
	lastSent  []provider.Message
	window    int    // ContextWindow; 0 disables compaction
	summary   string // returned for the summarization call, if non-empty
}

func (s *stubProvider) Name() string       { return "stub" }
func (s *stubProvider) ContextWindow() int { return s.window }

func (s *stubProvider) Chat(_ context.Context, messages []provider.Message, _ []provider.ToolSchema, _ provider.StreamFunc) (*provider.Response, error) {
	// The summarization call is the one with the summary system prompt; answer
	// it from the configured summary (or fail, to exercise the skip path) so the
	// loop script isn't consumed by it.
	if len(messages) > 0 && messages[0].Content == summarySystemPrompt {
		if s.summary == "" {
			return nil, errors.New("summarize failed")
		}
		return &provider.Response{Content: s.summary}, nil
	}
	s.lastSent = messages
	r := s.responses[s.calls]
	s.calls++
	return r, nil
}

// A truncated write_file call (unterminated JSON, like a real token-limit cut
// off) must never be recorded into history, and the model must be nudged to
// retry. Recording it would 400 the next request when the gateway re-parses
// the broken arguments.
func TestTruncatedToolCallDoesNotPoisonHistory(t *testing.T) {
	stub := &stubProvider{responses: []*provider.Response{
		{
			Truncated: true,
			ToolCalls: []provider.ToolCall{{
				ID:   "call_1",
				Name: "write_file",
				Args: `{"content": "package convert\n\nimport (`, // cut off mid-string
			}},
		},
		{Content: "done"}, // clean final turn after the retry nudge
	}}

	a := New(stub, tools.New())
	if err := a.Run(context.Background(), "write a big file"); err != nil {
		t.Fatalf("Run returned error: %v", err)
	}

	// Every assistant message sent back to the provider must carry only valid
	// (or empty) tool-call arguments — never the truncated string.
	for _, m := range stub.lastSent {
		for _, tc := range m.ToolCalls {
			if hasIncompleteToolCall([]provider.ToolCall{tc}) {
				t.Fatalf("history was poisoned with incomplete tool call args: %q", tc.Args)
			}
		}
	}

	// The model should have been nudged to retry rather than left stuck.
	var nudged bool
	for _, m := range stub.lastSent {
		if m.Role == "user" && strings.Contains(m.Content, "cut off at the output token limit") {
			nudged = true
		}
	}
	if !nudged {
		t.Fatal("expected a truncation nudge in the conversation, found none")
	}
}

// A turn with no finish_reason flag but invalid JSON args (server didn't report
// the cut off) must still be caught by the structural check.
func TestIncompleteArgsCaughtWithoutTruncatedFlag(t *testing.T) {
	if !hasIncompleteToolCall([]provider.ToolCall{{Name: "write_file", Args: `{"content": "oops`}}) {
		t.Fatal("expected incomplete JSON args to be detected")
	}
	if hasIncompleteToolCall([]provider.ToolCall{{Name: "list_dir", Args: ""}}) {
		t.Fatal("empty args (no-param tool) must be treated as valid")
	}
	if hasIncompleteToolCall([]provider.ToolCall{{Name: "read_file", Args: `{"path":"x.go"}`}}) {
		t.Fatal("complete JSON args must be treated as valid")
	}
}

// ---- compaction ----

func TestSplitUnits(t *testing.T) {
	msgs := []provider.Message{
		{Role: "user", Content: "u1"},
		{Role: "assistant", Content: "a1", ToolCalls: []provider.ToolCall{{ID: "c1", Name: "read_file", Args: "{}"}}},
		{Role: "tool", Content: "r1", ToolCallID: "c1"},
		{Role: "assistant", Content: "a1b"},
		{Role: "user", Content: "u2"},
		{Role: "assistant", Content: "a2"},
	}
	units := splitUnits(msgs)
	if len(units) != 5 {
		t.Fatalf("got %d units, want 5", len(units))
	}
	if units[0][0].Content != "u1" || units[3][0].Content != "u2" {
		t.Fatal("user messages must each form their own unit")
	}
	if len(units[1]) != 2 || units[1][1].Role != "tool" {
		t.Fatal("a tool result must stay in its assistant's unit")
	}
}

// sixRounds builds system + 6 rounds (user -> assistant+tool_call -> tool
// result), each moderately sized so the last 3 fit the retain budget.
func sixRounds() []provider.Message {
	msgs := []provider.Message{{Role: "system", Content: SystemPrompt}}
	for r := 0; r < 6; r++ {
		id := fmt.Sprintf("call_%d", r)
		pad := strings.Repeat("x", 200)
		msgs = append(msgs,
			provider.Message{Role: "user", Content: fmt.Sprintf("round %d question %s", r, pad)},
			provider.Message{Role: "assistant", Content: "working " + pad, ToolCalls: []provider.ToolCall{{ID: id, Name: "read_file", Args: `{"path":"x"}`}}},
			provider.Message{Role: "tool", Content: "result " + pad, ToolCallID: id, Name: "read_file"},
		)
	}
	return msgs
}

func TestCompactSummarizesOldRoundsKeepsRecent(t *testing.T) {
	a := New(&stubProvider{window: 4000, summary: "SUMMARY-TEXT"}, tools.New())
	a.messages = sixRounds()

	a.compact(context.Background(), 4000)

	if a.messages[0].Role != "system" || a.messages[0].Content != SystemPrompt {
		t.Fatal("system prompt must be preserved verbatim at index 0")
	}
	if a.messages[1].Role != "user" || !strings.Contains(a.messages[1].Content, "SUMMARY-TEXT") {
		t.Fatalf("summary must splice into the first retained user turn; got %q", a.messages[1].Content)
	}
	for _, r := range []int{3, 4, 5} { // recent rounds retained
		if !containsMsg(a.messages, fmt.Sprintf("round %d question", r)) {
			t.Fatalf("recent round %d should be retained", r)
		}
	}
	for _, r := range []int{0, 1, 2} { // old rounds summarized away
		if containsMsg(a.messages, fmt.Sprintf("round %d question", r)) {
			t.Fatalf("old round %d should have been summarized away", r)
		}
	}
	assertToolPairing(t, a.messages)
}

func TestCompactSkipsWhenSummarizeFails(t *testing.T) {
	a := New(&stubProvider{window: 4000, summary: ""}, tools.New()) // summarize returns error
	a.messages = sixRounds()
	before := len(a.messages)

	a.compact(context.Background(), 4000)

	if len(a.messages) != before {
		t.Fatalf("history must be untouched on summarize failure: %d -> %d", before, len(a.messages))
	}
}

func TestMaybeCompactNoopBelowThreshold(t *testing.T) {
	a := New(&stubProvider{window: 1_000_000}, tools.New()) // huge window, tiny convo
	a.messages = []provider.Message{{Role: "system", Content: SystemPrompt}, {Role: "user", Content: "hi"}}
	before := len(a.messages)

	a.maybeCompact(context.Background(), nil)

	if len(a.messages) != before {
		t.Fatal("must not compact when well below the threshold")
	}
}

// A single agentic task — one user request driving many tool iterations with
// no further user messages — must still compact. This is the session-killer the
// round-based cutter could not handle: with one round, it gave up and the
// window filled until the pre-flight check refused to send.
func TestCompactInsideSingleUserTurn(t *testing.T) {
	a := New(&stubProvider{window: 4000, summary: "SUMMARY-TEXT"}, tools.New())
	msgs := []provider.Message{
		{Role: "system", Content: SystemPrompt},
		{Role: "user", Content: "build the todo app"},
	}
	pad := strings.Repeat("x", 400)
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("call_%d", i)
		msgs = append(msgs,
			provider.Message{Role: "assistant", Content: fmt.Sprintf("step %d %s", i, pad), ToolCalls: []provider.ToolCall{{ID: id, Name: "run_command", Args: `{"command":"ls"}`}}},
			provider.Message{Role: "tool", Content: fmt.Sprintf("result %d %s", i, pad), ToolCallID: id, Name: "run_command"},
		)
	}
	a.messages = msgs

	a.compact(context.Background(), 4000)

	if len(a.messages) >= len(msgs) {
		t.Fatalf("mid-task history must shrink: %d -> %d messages", len(msgs), len(a.messages))
	}
	if a.messages[0].Role != "system" || a.messages[0].Content != SystemPrompt {
		t.Fatal("system prompt must be preserved verbatim at index 0")
	}
	if a.messages[1].Role != "user" || !strings.Contains(a.messages[1].Content, "SUMMARY-TEXT") {
		t.Fatalf("summary must ride in a user message at index 1; got role=%s", a.messages[1].Role)
	}
	if !containsMsg(a.messages, "step 9") {
		t.Fatal("the most recent step must be retained verbatim")
	}
	if containsMsg(a.messages, "step 0 ") {
		t.Fatal("the oldest step should have been summarized away")
	}
	assertToolPairing(t, a.messages)
}

func TestCapToolResult(t *testing.T) {
	if got := capToolResult("short output"); got != "short output" {
		t.Fatalf("small results must pass through untouched, got %q", got)
	}
	huge := strings.Repeat("rm 'backend/node_modules/some/package/file.js'\n", 5000) // ~235KB
	capped := capToolResult(huge)
	if len(capped) > toolResultCapChars+200 { // marker text overhead
		t.Fatalf("capped result is %d bytes, want ≈%d", len(capped), toolResultCapChars)
	}
	if !strings.Contains(capped, "truncated") {
		t.Fatal("capped result must carry the truncation marker")
	}
	if !strings.HasSuffix(capped, "rm 'backend/node_modules/some/package/file.js'\n") {
		t.Fatal("the tail of the output must be preserved")
	}
	// Multi-byte content must not be split mid-rune.
	if capped := capToolResult(strings.Repeat("日本語テキスト", 10000)); !utf8.ValidString(capped) {
		t.Fatal("capping must respect UTF-8 rune boundaries")
	}
}

func containsMsg(msgs []provider.Message, sub string) bool {
	for _, m := range msgs {
		if strings.Contains(m.Content, sub) {
			return true
		}
	}
	return false
}

// assertToolPairing fails if any tool result lacks a preceding tool_call with a
// matching id — the invariant both wire formats require.
func assertToolPairing(t *testing.T, msgs []provider.Message) {
	t.Helper()
	seen := map[string]bool{}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			seen[tc.ID] = true
		}
		if m.Role == "tool" && m.ToolCallID != "" && !seen[m.ToolCallID] {
			t.Fatalf("orphaned tool result %q with no preceding tool_call", m.ToolCallID)
		}
	}
}

// A tool call missing a required argument must not run the tool (or prompt);
// the model gets a specific correction it can retry from.
func TestInvalidToolArgsReturnsCorrectionWithoutRunning(t *testing.T) {
	ran := false
	reg := tools.New()
	reg.Register(&tools.Tool{
		Name:        "needs_path",
		Description: "test tool",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
			"required":   []string{"path"},
		},
		Run: func(string) (string, error) { ran = true; return "ok", nil },
	})

	stub := &stubProvider{responses: []*provider.Response{
		{ToolCalls: []provider.ToolCall{{ID: "1", Name: "needs_path", Args: `{}`}}},
		{Content: "done"},
	}}
	a := New(stub, reg)

	var lastResult string
	a.OnToolResult = func(_, result string) { lastResult = result }

	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ran {
		t.Error("tool ran despite missing required argument")
	}
	if !strings.Contains(lastResult, "invalid arguments") || !strings.Contains(lastResult, "path") {
		t.Errorf("correction message missing or unhelpful: %q", lastResult)
	}
}

// A staged attachment must ride inside the next user message (fenced and
// named), be consumed by that turn, and not leak into later turns.
func TestAttachmentRidesNextUserTurnOnce(t *testing.T) {
	stub := &stubProvider{responses: []*provider.Response{{Content: "ok"}, {Content: "ok2"}}}
	a := New(stub, tools.New())
	a.Attach("notes.md", "DOC-CONTENT-MARKER\n")

	if err := a.Run(context.Background(), "summarize the doc"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	var userMsg string
	for _, m := range stub.lastSent {
		if m.Role == "user" {
			userMsg = m.Content
		}
	}
	for _, want := range []string{
		"--- attached document: notes.md ---",
		"DOC-CONTENT-MARKER",
		"--- end of document: notes.md ---",
		"summarize the doc",
	} {
		if !strings.Contains(userMsg, want) {
			t.Errorf("user message missing %q:\n%s", want, userMsg)
		}
	}
	if got := len(a.Attachments()); got != 0 {
		t.Errorf("attachments must be consumed by Run, %d still staged", got)
	}

	// The second turn's user message must not repeat the document.
	if err := a.Run(context.Background(), "now refactor"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	last := stub.lastSent[len(stub.lastSent)-1]
	if last.Role != "user" || strings.Contains(last.Content, "DOC-CONTENT-MARKER") {
		t.Errorf("attachment leaked into a later turn: %q", last.Content)
	}
}

// Staged attachments count toward the reported context usage before they are
// sent, so /status and the headroom warning see what's coming.
func TestContextUsageIncludesStagedAttachments(t *testing.T) {
	a := New(&stubProvider{window: 100000}, tools.New())
	before, _ := a.ContextUsage()
	a.Attach("big.txt", strings.Repeat("x", 30000))
	after, _ := a.ContextUsage()
	if after <= before+5000 {
		t.Errorf("usage must grow with a staged attachment: %d -> %d", before, after)
	}
	a.ClearAttachments()
	if cleared, _ := a.ContextUsage(); cleared != before {
		t.Errorf("usage must return to baseline after clear: %d != %d", cleared, before)
	}
}

func TestContextUsageAndMessageCountGrow(t *testing.T) {
	stub := &stubProvider{responses: []*provider.Response{{Content: "ok"}}, window: 100000}
	a := New(stub, tools.New())

	used0, window := a.ContextUsage()
	if window != 100000 {
		t.Fatalf("window = %d, want 100000", window)
	}
	msgs0 := a.MessageCount()

	if err := a.Run(context.Background(), strings.Repeat("x ", 5000)); err != nil {
		t.Fatalf("Run: %v", err)
	}

	used1, _ := a.ContextUsage()
	if used1 <= used0 {
		t.Errorf("context usage did not grow with conversation: %d -> %d", used0, used1)
	}
	if a.MessageCount() <= msgs0 {
		t.Errorf("message count did not grow: %d -> %d", msgs0, a.MessageCount())
	}
}
