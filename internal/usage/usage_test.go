package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAppendWritesJSONL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "usage.jsonl") // dir created on demand
	for i := 0; i < 2; i++ {
		if err := Append(path, Record{Session: "s1", Model: "m", Input: 10 + i, Output: i, Cached: 0}); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := 0
	for _, line := range splitLines(data) {
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("line not valid JSON: %q (%v)", line, err)
		}
		if r.Session != "s1" || r.Time == "" {
			t.Fatalf("record missing fields: %+v", r)
		}
		lines++
	}
	if lines != 2 {
		t.Fatalf("want 2 lines, got %d", lines)
	}
}

func TestDefaultPathHonorsEnv(t *testing.T) {
	t.Setenv("CUBCODER_USAGE", "/tmp/custom-usage.jsonl")
	p, err := DefaultPath()
	if err != nil || p != "/tmp/custom-usage.jsonl" {
		t.Fatalf("DefaultPath = %q, %v", p, err)
	}
}

func splitLines(b []byte) []string {
	var out []string
	start := 0
	for i, c := range b {
		if c == '\n' {
			if i > start {
				out = append(out, string(b[start:i]))
			}
			start = i + 1
		}
	}
	return out
}
