package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestLooksLikeTest(t *testing.T) {
	yes := []string{
		"/r/pkg/foo_test.go",
		"/r/src/button.test.tsx",
		"/r/src/button.spec.ts",
		"/r/tests/test_api.py",
		"/r/app/testdata/golden.json",
		"/r/pkg/__tests__/x.js",
		"/r/spec/models/user_spec.rb",
	}
	no := []string{
		"/r/pkg/foo.go",
		"/r/src/button.tsx",
		"/r/main.py",
		"/r/contestant.go", // not "test_" prefixed basename
	}
	for _, p := range yes {
		if !looksLikeTest(p) {
			t.Errorf("looksLikeTest(%q) = false, want true", p)
		}
	}
	for _, p := range no {
		if looksLikeTest(p) {
			t.Errorf("looksLikeTest(%q) = true, want false", p)
		}
	}
}

func TestTrackerRecordsAndDedups(t *testing.T) {
	tr := newTracker()
	var events []FileChange
	tr.OnChange = func(c FileChange) { events = append(events, c) }

	tr.record("write", "a.go", "/r/a.go")
	tr.record("edit", "a.go", "/r/a.go") // same file: dedup, op updates
	tr.record("write", "b_test.go", "/r/b_test.go")

	got := tr.Changes()
	if len(got) != 2 {
		t.Fatalf("want 2 unique changes, got %d: %+v", len(got), got)
	}
	if got[0].Op != "edit" {
		t.Errorf("latest op should win on a repeat: got %q", got[0].Op)
	}
	if len(events) != 3 {
		t.Errorf("OnChange should fire per record call (incl. repeats): got %d", len(events))
	}
	if tests := tr.TestChanges(); len(tests) != 1 || tests[0].Path != "b_test.go" {
		t.Errorf("TestChanges wrong: %+v", tests)
	}

	tr.Reset()
	if len(tr.Changes()) != 0 {
		t.Error("Reset should clear changes")
	}
}

// A nil tracker is a no-op, so tools built without one don't panic.
func TestNilTrackerNoop(t *testing.T) {
	var tr *Tracker
	tr.record("write", "x", "/x") // must not panic
	if tr.Changes() != nil {
		t.Error("nil tracker should return nil changes")
	}
}

// The write tools feed the registry's tracker on success.
func TestWriteToolsFeedTracker(t *testing.T) {
	dir := t.TempDir()
	tr := newTracker()

	if _, err := writeFile(dir, nil, tr, nil).Run(context.Background(), writeArgs(t, "pkg/api_test.go", "package pkg")); err != nil {
		t.Fatal(err)
	}
	if _, err := writeFile(dir, nil, tr, nil).Run(context.Background(), writeArgs(t, "pkg/api.go", "package pkg")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	changes := tr.Changes()
	if len(changes) != 2 {
		t.Fatalf("want 2 tracked changes, got %d: %+v", len(changes), changes)
	}
	tests := tr.TestChanges()
	if len(tests) != 1 || tests[0].Path != "pkg/api_test.go" {
		t.Fatalf("expected the _test.go file flagged, got: %+v", tests)
	}
}
