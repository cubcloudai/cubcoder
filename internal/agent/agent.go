// Package agent runs the model-driven tool loop: send the conversation plus
// tool schemas to the provider, execute any tool calls locally (gated by a
// permission callback for mutating tools), feed results back, repeat until the
// model returns a final answer.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"cubcoder/internal/provider"
	"cubcoder/internal/tools"
)

const SystemPrompt = `You are cubcoder, a coding assistant running locally in the user's working directory.

You have tools to read, search, write, and edit files and to run shell commands. They operate on the user's real files in the current directory. Use read_file and search_code to understand the code before changing it. Prefer edit_file over write_file for changes to existing files. Run commands to build and test your work.

Rules:
- Do not invent file contents or command output. Use the tools and read the real results.
- Make minimal, correct changes that match the surrounding code.
- Stop and give a short final summary once the task is done.
- Be concise.`

// Agent owns the conversation and drives the loop.
type Agent struct {
	Provider provider.Provider
	Tools    *tools.Registry
	MaxIters int

	// Confirm gates mutating tools (write/edit/run). Return false to deny.
	Confirm func(toolName, args string) bool
	// Output hooks.
	OnText       func(delta string) // streamed assistant text
	OnToolCall   func(name, args string)
	OnToolResult func(name, result string)
	// Spinner shows progress while waiting on the model or a running tool.
	Spinner Spinner

	systemPrompt string
	messages     []provider.Message
}

// Spinner is an in-place progress indicator. Implementations live in the UI.
type Spinner interface {
	Start(label string)
	Stop()
}

func (a *Agent) spin(label string) {
	if a.Spinner != nil {
		a.Spinner.Start(label)
	}
}
func (a *Agent) spinStop() {
	if a.Spinner != nil {
		a.Spinner.Stop()
	}
}

func New(p provider.Provider, t *tools.Registry) *Agent {
	return NewWithSystem(p, t, SystemPrompt)
}

// NewWithSystem is New with a caller-supplied system prompt. The lead
// (orchestrator) and a worker run the same loop with different instructions.
func NewWithSystem(p provider.Provider, t *tools.Registry, system string) *Agent {
	return &Agent{
		Provider:     p,
		Tools:        t,
		MaxIters:     30,
		systemPrompt: system,
		messages:     []provider.Message{{Role: "system", Content: system}},
	}
}

// Reset clears the conversation back to a fresh system prompt.
func (a *Agent) Reset() {
	a.messages = []provider.Message{{Role: "system", Content: a.systemPrompt}}
}

// Run sends one user turn and drives the tool loop to a final answer.
func (a *Agent) Run(ctx context.Context, userInput string) error {
	a.messages = append(a.messages, provider.Message{Role: "user", Content: userInput})
	schemas := a.Tools.Schemas()

	for i := 0; i < a.MaxIters; i++ {
		// Keep the conversation inside the model's window: when input grows past
		// the threshold, summarize the oldest rounds and drop their raw text.
		a.maybeCompact(ctx, schemas)

		// Wrap the text stream: drop leading whitespace so turns don't open
		// with blank lines, and track whether any real text was shown so we
		// only emit a trailing newline (and skip it on tool-only turns).
		printed := false
		stream := func(delta string) {
			if a.OnText == nil {
				return
			}
			if !printed {
				delta = strings.TrimLeft(delta, " \t\r\n")
				if delta == "" {
					return
				}
				printed = true
				a.spinStop() // clear "thinking" before the first text
			}
			a.OnText(delta)
		}

		a.spin("thinking")
		resp, err := a.Provider.Chat(ctx, a.messages, schemas, stream)
		a.spinStop() // also covers tool-only turns (no text streamed)
		if err != nil {
			return err
		}

		// A turn cut off at the output token limit has incomplete tool-call
		// arguments (unterminated JSON). Recording them would both run tools on
		// garbage and poison the history: the gateway re-parses the broken
		// arguments on the next request and rejects the whole conversation with
		// a 400. Drop the broken calls, keep only the safe text, and nudge the
		// model to retry with a smaller step.
		if (resp.Truncated || hasIncompleteToolCall(resp.ToolCalls)) && len(resp.ToolCalls) > 0 {
			if printed && a.OnText != nil {
				a.OnText("\n")
			}
			a.messages = append(a.messages,
				provider.Message{Role: "assistant", Content: resp.Content},
				provider.Message{Role: "user", Content: truncationNudge})
			if a.OnText != nil {
				a.OnText("[output truncated before the tool call finished — nothing was written; retrying with a smaller step]\n")
			}
			continue
		}

		// Record the assistant turn (text + any tool calls).
		a.messages = append(a.messages, provider.Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})
		// End the streamed line only if we actually printed text.
		if printed && a.OnText != nil {
			a.OnText("\n")
		}

		if len(resp.ToolCalls) == 0 {
			return nil // final answer
		}

		for _, tc := range resp.ToolCalls {
			result := a.dispatch(tc)
			a.messages = append(a.messages, provider.Message{
				Role:       "tool",
				Content:    result,
				ToolCallID: tc.ID,
				Name:       tc.Name,
			})
		}
	}
	return fmt.Errorf("stopped after %d iterations without finishing", a.MaxIters)
}

const truncationNudge = "Your previous response was cut off at the output token limit before the tool call finished, so the arguments were incomplete and nothing was run. Do not repeat that call verbatim. For large files, write them in smaller pieces (an initial write_file followed by edit_file appends), or split the work into smaller steps, then continue."

// hasIncompleteToolCall reports whether any tool call carries arguments that
// are not valid, complete JSON — the signature of a turn truncated mid-call.
// Empty arguments are valid (no-parameter tools), so they're skipped.
func hasIncompleteToolCall(calls []provider.ToolCall) bool {
	for _, tc := range calls {
		args := strings.TrimSpace(tc.Args)
		if args == "" {
			continue
		}
		if !json.Valid([]byte(args)) {
			return true
		}
	}
	return false
}

// ---- compaction ----
//
// When the conversation outgrows the model's window, replace the oldest rounds
// with a model-written summary and keep recent rounds verbatim. A "round" is a
// user message and everything it triggers (assistant turns + tool results) up
// to the next user message. Cutting only on round boundaries keeps every
// tool-call / tool-result pair intact, which both wire formats require.
const (
	compactThreshold = 0.75 // compact once estimated input exceeds this fraction of the window
	retainRounds     = 3    // most recent rounds kept verbatim...
	retainFraction   = 0.30 // ...but no more than this fraction of the window
)

const summarySystemPrompt = `You are compacting a coding session so the assistant can continue without the full transcript. Write a dense summary that preserves: the task and its current state, what has been done, what remains, key file contents and decisions, and any errors. List the paths of every file that was read or modified so they can be re-read if needed. Output only the summary, with no preamble.`

func (a *Agent) maybeCompact(ctx context.Context, schemas []provider.ToolSchema) {
	limit := a.Provider.ContextWindow()
	if limit <= 0 {
		return // unknown window: nothing to budget against
	}
	if provider.EstimateInputTokens(a.messages, schemas) <= int(compactThreshold*float64(limit)) {
		return
	}
	a.spin("compacting")
	a.compact(ctx, limit)
	a.spinStop()
}

func (a *Agent) compact(ctx context.Context, limit int) {
	if len(a.messages) == 0 || a.messages[0].Role != "system" {
		return
	}
	system := a.messages[0]
	rounds := splitRounds(a.messages[1:])
	if len(rounds) <= 1 {
		return // only the current round exists; nothing old enough to drop
	}

	// Retain the trailing rounds: always at least the most recent one, then back
	// to retainRounds, but only while they fit the retain budget.
	retainBudget := int(retainFraction * float64(limit))
	keep, used := 0, 0
	for i := len(rounds) - 1; i >= 0 && keep < retainRounds; i-- {
		cost := provider.EstimateInputTokens(rounds[i], nil)
		if keep >= 1 && used+cost > retainBudget {
			break
		}
		used += cost
		keep++
	}
	if keep >= len(rounds) {
		return // everything fits the retain set; nothing to summarize
	}
	older := rounds[:len(rounds)-keep]
	retained := flatten(rounds[len(rounds)-keep:])

	summary, err := a.summarize(ctx, older)
	if err != nil || strings.TrimSpace(summary) == "" {
		return // never corrupt history on a failed summarize; the cap is the backstop
	}

	// Prepend the summary into the first retained user turn. This avoids a
	// standalone message (which would break Anthropic's role-alternation rules)
	// and leaves the system prompt byte-identical so its prompt cache survives.
	head := "Summary of earlier work in this session:\n" + summary + "\n\n---\n\n"
	if len(retained) > 0 && retained[0].Role == "user" {
		retained[0].Content = head + retained[0].Content
		a.messages = append([]provider.Message{system}, retained...)
		return
	}
	// Defensive: round-based cutting should always leave a user turn first.
	rebuilt := append([]provider.Message{system}, provider.Message{Role: "user", Content: head})
	a.messages = append(rebuilt, retained...)
}

// summarize asks the model to compress the dropped rounds to plain text. No
// tools are advertised, so the response can't trip the truncated-tool-call path.
func (a *Agent) summarize(ctx context.Context, older [][]provider.Message) (string, error) {
	var b strings.Builder
	for _, r := range older {
		for _, m := range r {
			b.WriteString(m.Role)
			b.WriteString(": ")
			b.WriteString(m.Content)
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "\n[called %s %s]", tc.Name, tc.Args)
			}
			b.WriteByte('\n')
		}
	}
	resp, err := a.Provider.Chat(ctx, []provider.Message{
		{Role: "system", Content: summarySystemPrompt},
		{Role: "user", Content: b.String()},
	}, nil, nil)
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

// splitRounds groups messages into rounds, each starting with a user message.
// Any leading non-user messages (which shouldn't occur after the system prompt)
// form their own initial group.
func splitRounds(msgs []provider.Message) [][]provider.Message {
	var rounds [][]provider.Message
	var cur []provider.Message
	for _, m := range msgs {
		if m.Role == "user" && len(cur) > 0 {
			rounds = append(rounds, cur)
			cur = nil
		}
		cur = append(cur, m)
	}
	if len(cur) > 0 {
		rounds = append(rounds, cur)
	}
	return rounds
}

func flatten(rounds [][]provider.Message) []provider.Message {
	var out []provider.Message
	for _, r := range rounds {
		out = append(out, r...)
	}
	return out
}

func (a *Agent) dispatch(tc provider.ToolCall) string {
	if a.OnToolCall != nil {
		a.OnToolCall(tc.Name, tc.Args)
	}
	tool, ok := a.Tools.Get(tc.Name)
	if !ok {
		return fmt.Sprintf("Error: unknown tool %q", tc.Name)
	}
	if tool.Mutating && a.Confirm != nil && !a.Confirm(tc.Name, tc.Args) {
		return "Error: the user denied permission to run this tool."
	}
	a.spin("running " + tc.Name)
	out, err := tool.Run(tc.Args)
	a.spinStop()
	if err != nil {
		out = "Error: " + err.Error()
	}
	if a.OnToolResult != nil {
		a.OnToolResult(tc.Name, out)
	}
	return out
}
