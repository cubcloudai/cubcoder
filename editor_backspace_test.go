package main

import (
	"strings"
	"testing"
)

func TestCsiEditKey(t *testing.T) {
	cases := map[string]string{
		"[127u":      "bs",  // kitty backspace
		"[127;5u":    "bs",  // kitty ctrl+backspace
		"[8u":        "bs",  // kitty BS codepoint
		"[27;1;127~": "bs",  // modifyOtherKeys backspace
		"[3~":        "del", // classic delete
		"[3;5~":      "del", // modified delete
		"[A":         "",    // up arrow
		"[13;2u":     "",    // shift-enter
		"[3u":        "",    // codepoint 3 (ctrl-c) in u-form is NOT delete
		"[C":         "",    // right arrow
	}
	for seq, want := range cases {
		if got := csiEditKey(seq); got != want {
			t.Errorf("csiEditKey(%q) = %q, want %q", seq, got, want)
		}
	}
}

// End-to-end: a kitty-protocol backspace now deletes through the editor.
func TestKittyBackspaceDeletes(t *testing.T) {
	rows, _ := box(t, 40, "> ", "abc\ndefgh\x1b[127u\x1b[127u\r")
	joined := strings.Join(rows, "\n")
	t.Logf("rows:\n%s", joined)
	if !strings.Contains(joined, "def\n") && !strings.Contains(rows[2], "def") {
		t.Fatalf("kitty backspace did not delete on 2nd line; rows=%q", rows)
	}
	if strings.Contains(joined, "defgh") {
		t.Fatalf("kitty backspace left 'defgh' intact; rows=%q", rows)
	}
}

func TestModifyOtherKeysBackspaceDeletes(t *testing.T) {
	rows, _ := box(t, 40, "> ", "hello\x1b[27;1;127~\x1b[27;1;127~\r")
	joined := strings.Join(rows, "\n")
	t.Logf("rows:\n%s", joined)
	if strings.Contains(joined, "hello") {
		t.Fatalf("modifyOtherKeys backspace left 'hello' intact; rows=%q", rows)
	}
}
