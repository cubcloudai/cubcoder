package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestIsSecret covers the containment logic: the secret dir itself, a file
// inside it, and a sibling that must stay reachable.
func TestIsSecret(t *testing.T) {
	defer SetSecretPaths(nil)
	dir := t.TempDir()
	secret := filepath.Join(dir, ".cubcoder")
	if err := os.MkdirAll(secret, 0o700); err != nil {
		t.Fatal(err)
	}
	SetSecretPaths([]string{secret})

	for _, p := range []string{secret, filepath.Join(secret, "config.json"), filepath.Join(secret, "sessions", "x.json")} {
		if !isSecret(p) {
			t.Errorf("isSecret(%q) = false, want true", p)
		}
	}
	for _, p := range []string{dir, filepath.Join(dir, "ok.txt"), filepath.Join(dir, ".cubcoderx")} {
		if isSecret(p) {
			t.Errorf("isSecret(%q) = true, want false", p)
		}
	}
}

// TestSecretPathDeniesTools proves the read and write tools refuse cubcoder's
// own config/session data even when it sits inside the workspace (the $HOME
// launch case), while a sibling file is untouched (CC-11).
func TestSecretPathDeniesTools(t *testing.T) {
	defer SetSecretPaths(nil)
	dir := t.TempDir()
	secret := filepath.Join(dir, ".cubcoder")
	if err := os.MkdirAll(secret, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(secret, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"api_key":"sk-must-not-leak-000"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	SetSecretPaths([]string{secret})
	ctx := context.Background()

	// read_file refuses, and nothing about the key reaches the output.
	out, _, err := readFile(dir, nil).RunRich(ctx, writeArgs(t, ".cubcoder/config.json", ""))
	if err == nil || !strings.Contains(err.Error(), "off-limits") {
		t.Fatalf("read_file should refuse the config, got out=%q err=%v", out, err)
	}
	if strings.Contains(out, "sk-must-not-leak") {
		t.Fatalf("read_file leaked the key: %q", out)
	}

	// list_dir refuses the secret directory.
	if _, err := listDir(dir, nil).Run(ctx, writeArgs(t, ".cubcoder", "")); err == nil || !strings.Contains(err.Error(), "off-limits") {
		t.Fatalf("list_dir should refuse the secret dir, got: %v", err)
	}

	// write_file refuses to modify anything inside it, and the file is untouched.
	if _, err := writeFile(dir, nil, nil, nil).Run(ctx, writeArgs(t, ".cubcoder/config.json", "tampered")); err == nil || !strings.Contains(err.Error(), "off-limits") {
		t.Fatalf("write_file should refuse the config, got: %v", err)
	}
	if b, _ := os.ReadFile(cfgPath); !strings.Contains(string(b), "sk-must-not-leak-000") {
		t.Fatalf("config was modified: %q", b)
	}

	// A sibling outside the secret dir still reads.
	if err := os.WriteFile(filepath.Join(dir, "ok.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, _, err := readFile(dir, nil).RunRich(ctx, writeArgs(t, "ok.txt", ""))
	if err != nil || !strings.Contains(got, "hello") {
		t.Fatalf("sibling read should succeed, got out=%q err=%v", got, err)
	}
}
