package tools

import (
	"context"
	"fmt"
)

// AskUserError is returned by the ask_user tool when it cannot prompt — a
// one-shot or -yes run, or a worker (F4). The agent stops the run on it so a
// human (or, for a worker, the lead) can answer and continue with -resume.
type AskUserError struct {
	Question string
	Options  []string
}

func (e *AskUserError) Error() string { return "ask_user: " + e.Question }

// askUser lets the model put a genuine either/or decision to the user. In an
// interactive session (con.AskChoice set) it returns the user's pick and the
// run continues; otherwise it returns an AskUserError, pausing the run.
func askUser(con *Console) *Tool {
	return &Tool{
		Name:        "ask_user",
		Description: "Ask the user to choose between 2-4 options, for a decision that genuinely changes the outcome and can't be settled by reading a file or running a command. Use sparingly — at most once or twice per run. In an interactive session it returns the user's choice and the run continues; otherwise the run pauses for the user (or, for a worker, the lead) to answer and resume.",
		Parameters: obj(map[string]any{
			"question": str("the decision to put to the user"),
			"options":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "2 to 4 options to choose from"},
		}, "question", "options"),
		Run: func(_ context.Context, args string) (string, error) {
			var a struct {
				Question string   `json:"question"`
				Options  []string `json:"options"`
			}
			if err := parse(args, &a); err != nil {
				return "", err
			}
			if a.Question == "" {
				return "", fmt.Errorf("ask_user needs a question")
			}
			if len(a.Options) < 2 || len(a.Options) > 4 {
				return "", fmt.Errorf("ask_user needs 2 to 4 options, got %d", len(a.Options))
			}
			if con == nil || con.AskChoice == nil {
				return "", &AskUserError{Question: a.Question, Options: a.Options}
			}
			pick := con.AskChoice(a.Question, a.Options)
			if pick < 0 || pick >= len(a.Options) {
				return "", &AskUserError{Question: a.Question, Options: a.Options}
			}
			return "The user chose: " + a.Options[pick], nil
		},
	}
}
