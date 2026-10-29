package main

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"cubcoder/internal/agent"
)

func TestExitCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"success", nil, 0},
		{"interrupted", context.Canceled, 130},
		{"interrupted wrapped", fmt.Errorf("turn: %w", context.Canceled), 130},
		{"max iters", &agent.MaxItersError{N: 150}, 3},
		{"max iters wrapped", fmt.Errorf("lead: %w", &agent.MaxItersError{N: 30}), 3},
		{"api/auth error", errors.New("model returned 401: invalid key"), 1},
		{"gateway error", errors.New("gateway returned 500"), 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := exitCode(c.err); got != c.want {
				t.Fatalf("exitCode(%v) = %d, want %d", c.err, got, c.want)
			}
		})
	}
}
