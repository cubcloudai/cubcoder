package tools

import (
	"path/filepath"
	"strings"
	"sync"
)

// FileChange is one successful file mutation by a write tool.
type FileChange struct {
	Op   string // "write", "edit", "patch-add", "patch-update", "patch-delete"
	Path string // the path the model gave (for display)
	Abs  string // absolute resolved path
}

// IsTest reports whether the change touched a test file or fixture. Surfacing
// these prominently is what keeps a silently edited locked test from hiding in
// a long run (CC-13).
func (c FileChange) IsTest() bool { return looksLikeTest(c.Abs) }

// Tracker records every file a registry's write tools successfully change, so
// the lead and workers can report what they touched (CC-13) and a host can
// stream file-change events (the foundation F1 lifecycle hooks attach to).
// A nil *Tracker records nothing. Safe for concurrent use.
type Tracker struct {
	mu      sync.Mutex
	changes []FileChange
	seen    map[string]int // abs -> index in changes, to dedup and merge ops
	// OnChange, if set, is called with each change as it is recorded, off the
	// lock. This is the seam lifecycle hooks (F1) subscribe to.
	OnChange func(FileChange)
}

func newTracker() *Tracker { return &Tracker{seen: map[string]int{}} }

// record notes one successful change. display is the path the model used; abs
// is the resolved absolute path used for identity (dedup) and test detection.
func (t *Tracker) record(op, display, abs string) {
	if t == nil {
		return
	}
	ch := FileChange{Op: op, Path: display, Abs: abs}
	t.mu.Lock()
	if i, ok := t.seen[abs]; ok {
		t.changes[i].Op = op // same file touched again: keep first path, latest op
	} else {
		t.seen[abs] = len(t.changes)
		t.changes = append(t.changes, ch)
	}
	cb := t.OnChange
	t.mu.Unlock()
	if cb != nil {
		cb(ch)
	}
}

// Changes returns a snapshot of the files changed so far, in first-touched order.
func (t *Tracker) Changes() []FileChange {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]FileChange(nil), t.changes...)
}

// TestChanges returns only the changes that touched a test file or fixture.
func (t *Tracker) TestChanges() []FileChange {
	var out []FileChange
	for _, c := range t.Changes() {
		if c.IsTest() {
			out = append(out, c)
		}
	}
	return out
}

// Reset clears the recorded changes, e.g. at the start of a new user turn.
func (t *Tracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.changes = nil
	t.seen = map[string]int{}
}

// looksLikeTest matches common test-file and fixture conventions across
// languages: Go _test.go, *_test.* / *.test.* / *.spec.*, test_*.py, and the
// usual test/fixture directories.
func looksLikeTest(abs string) bool {
	p := filepath.ToSlash(strings.ToLower(abs))
	base := filepath.Base(p)
	switch {
	case strings.HasSuffix(base, "_test.go"):
		return true
	case strings.Contains(base, "_test.") || strings.Contains(base, ".test."):
		return true
	case strings.Contains(base, ".spec.") || strings.Contains(base, "_spec."):
		return true
	case strings.HasPrefix(base, "test_"):
		return true
	}
	for _, seg := range []string{"/testdata/", "/fixtures/", "/__tests__/", "/spec/", "/tests/", "/test/"} {
		if strings.Contains(p, seg) {
			return true
		}
	}
	return false
}
