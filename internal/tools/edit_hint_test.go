package tools

import (
	"strings"
	"testing"
)

// TestAmbiguousMatchListsLocations: the "matches N places" error now names each
// location with a line number and text, so the model can disambiguate (CC-15).
func TestAmbiguousMatchListsLocations(t *testing.T) {
	content := "alpha\nfoo = 1\nbeta\nfoo = 1\ngamma\n"
	_, _, err := replaceSpan(content, "foo = 1", "foo = 2", false)
	if err == nil {
		t.Fatal("expected an ambiguity error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "matches 2 places") {
		t.Fatalf("want match count, got: %q", msg)
	}
	if !strings.Contains(msg, "line 2:") || !strings.Contains(msg, "line 4:") {
		t.Fatalf("want both locations listed, got: %q", msg)
	}
	if !strings.Contains(msg, "line=<n>") {
		t.Fatalf("want the line-anchor hint, got: %q", msg)
	}
}

// TestLineAnchorDisambiguates: passing the line of the intended match resolves
// an otherwise ambiguous edit.
func TestLineAnchorDisambiguates(t *testing.T) {
	content := "alpha\nfoo = 1\nbeta\nfoo = 1\ngamma\n"
	out, n, err := replaceSpanLine(content, "foo = 1", "foo = 2", false, 4)
	if err != nil {
		t.Fatalf("line anchor should resolve the match: %v", err)
	}
	if n != 1 {
		t.Fatalf("want 1 replacement, got %d", n)
	}
	want := "alpha\nfoo = 1\nbeta\nfoo = 2\ngamma\n"
	if out != want {
		t.Fatalf("wrong line replaced:\n got %q\nwant %q", out, want)
	}
}

// TestLineAnchorMissFallsThrough: a line anchor that hits no match leaves the
// ambiguity error in place rather than guessing.
func TestLineAnchorMissFallsThrough(t *testing.T) {
	content := "foo\nfoo\n"
	_, _, err := replaceSpanLine(content, "foo", "bar", false, 9)
	if err == nil || !strings.Contains(err.Error(), "matches 2 places") {
		t.Fatalf("a missed anchor should keep the ambiguity error, got: %v", err)
	}
}
