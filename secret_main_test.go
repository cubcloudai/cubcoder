package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSameDir checks the home/root comparison that gates the -yes refusal.
func TestSameDir(t *testing.T) {
	dir := t.TempDir()
	if !sameDir(dir, dir) {
		t.Errorf("sameDir(x, x) = false")
	}
	if !sameDir(dir, dir+string(filepath.Separator)) {
		t.Errorf("sameDir should ignore a trailing separator")
	}
	if sameDir(dir, filepath.Join(dir, "sub")) {
		t.Errorf("sameDir matched a subdirectory")
	}
}

// TestCubcoderSecretPaths confirms the config file is always among the paths the
// tools are told to refuse.
func TestCubcoderSecretPaths(t *testing.T) {
	paths := cubcoderSecretPaths()
	if len(paths) == 0 {
		t.Fatal("cubcoderSecretPaths returned nothing")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir in this environment")
	}
	want := filepath.Join(home, ".cubcoder")
	found := false
	for _, p := range paths {
		if p == want {
			found = true
		}
	}
	if !found {
		t.Errorf("secret paths %v missing %q", paths, want)
	}
}
