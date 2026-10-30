package tools

import (
	"context"
	"errors"
	"testing"
)

func TestAskUserNonInteractive(t *testing.T) {
	_, err := askUser(nil).Run(context.Background(), `{"question":"A or B?","options":["A","B"]}`)
	var qe *AskUserError
	if !errors.As(err, &qe) {
		t.Fatalf("no console should pause the run with AskUserError, got %v", err)
	}
	if qe.Question != "A or B?" || len(qe.Options) != 2 {
		t.Fatalf("AskUserError lost the question/options: %+v", qe)
	}
}

func TestAskUserInteractive(t *testing.T) {
	con := &Console{AskChoice: func(q string, opts []string) int { return 1 }}
	out, err := askUser(con).Run(context.Background(), `{"question":"pick","options":["x","y"]}`)
	if err != nil {
		t.Fatalf("interactive ask_user should return the pick: %v", err)
	}
	if out != "The user chose: y" {
		t.Fatalf("wrong pick result: %q", out)
	}
}

func TestAskUserAbortPauses(t *testing.T) {
	con := &Console{AskChoice: func(q string, opts []string) int { return -1 }} // couldn't answer
	_, err := askUser(con).Run(context.Background(), `{"question":"q","options":["x","y"]}`)
	var qe *AskUserError
	if !errors.As(err, &qe) {
		t.Fatalf("a -1 pick should pause with AskUserError, got %v", err)
	}
}

func TestAskUserBadOptionCount(t *testing.T) {
	for _, args := range []string{
		`{"question":"q","options":["only"]}`,
		`{"question":"q","options":["a","b","c","d","e"]}`,
	} {
		_, err := askUser(nil).Run(context.Background(), args)
		if err == nil {
			t.Fatalf("expected an error for %s", args)
		}
		var qe *AskUserError
		if errors.As(err, &qe) {
			t.Fatalf("a bad option count is a usage error, not a pause: %s", args)
		}
	}
}
