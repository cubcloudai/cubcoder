package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A worker given write paths can modify files under them, is refused outside
// them (but still inside its worktree), and can still read anywhere (F12).
func TestWorkerWriteConfinement(t *testing.T) {
	wt := t.TempDir()
	for _, d := range []string{"src", "other"} {
		if err := os.MkdirAll(filepath.Join(wt, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := NewWorker(wt, []string{filepath.Join(wt, "src")})
	ctx := context.Background()

	wf, _ := r.Get("write_file")
	if _, err := wf.Run(ctx, writeArgs(t, "src/a.go", "package x")); err != nil {
		t.Fatalf("write inside assigned paths should succeed: %v", err)
	}
	if _, err := wf.Run(ctx, writeArgs(t, "other/b.go", "package x")); err == nil || !strings.Contains(err.Error(), "assigned paths") {
		t.Fatalf("write outside assigned paths should be refused, got: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, "other", "b.go")); !os.IsNotExist(err) {
		t.Fatal("refused write must not create the file")
	}

	// Reads anywhere in the worktree still work.
	if err := os.WriteFile(filepath.Join(wt, "other", "c.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	rf, _ := r.Get("read_file")
	out, err := rf.Run(ctx, writeArgs(t, "other/c.txt", ""))
	if err != nil || !strings.Contains(out, "hello") {
		t.Fatalf("read outside assigned paths should still work: out=%q err=%v", out, err)
	}
}

// With no assigned paths, a worker can write anywhere in its worktree (default).
func TestWorkerNoConfinement(t *testing.T) {
	wt := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wt, "any"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := NewWorker(wt, nil)
	wf, _ := r.Get("write_file")
	if _, err := wf.Run(context.Background(), writeArgs(t, "any/f.go", "package x")); err != nil {
		t.Fatalf("unconfined worker should write anywhere in its worktree: %v", err)
	}
}
