package orchestrator

import "testing"

// TestWorkerAuthor covers the CC-10 author resolution: the default marks a
// worker commit as AI-written, "user" opts out, a plain string is used as-is,
// and a "%s" template is filled with the worker name.
func TestWorkerAuthor(t *testing.T) {
	cases := []struct {
		tmpl, name, want string
	}{
		{"", "frontend", "cubcoder (frontend) <cubcoder@local>"},
		{"user", "frontend", ""},
		{"Bot <bot@ci>", "db", "Bot <bot@ci>"},
		{"ai-%s <ai@local>", "db", "ai-db <ai@local>"},
	}
	for _, c := range cases {
		co := &Coordinator{CommitAuthor: c.tmpl}
		if got := co.workerAuthor(c.name); got != c.want {
			t.Errorf("workerAuthor(tmpl=%q, name=%q) = %q, want %q", c.tmpl, c.name, got, c.want)
		}
	}
}
