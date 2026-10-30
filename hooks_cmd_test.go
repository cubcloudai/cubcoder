package main

import (
	"os"
	"path/filepath"
	"testing"

	"cubcoder/internal/config"
)

// installHerdr writes an executable script and wires the hook entries, and is
// idempotent on re-install (F2).
func TestInstallHerdr(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CUBCODER_CONFIG", "") // fall back to HOME/.cubcoder/config.json

	if err := installHerdr(); err != nil {
		t.Fatalf("install: %v", err)
	}

	script := filepath.Join(home, ".cubcoder", "hooks", "herdr-state.sh")
	fi, err := os.Stat(script)
	if err != nil {
		t.Fatalf("script not written: %v", err)
	}
	if fi.Mode()&0o111 == 0 {
		t.Fatalf("script is not executable: %v", fi.Mode())
	}

	fc, err := config.LoadFile()
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range herdrEvents {
		if !hasHookCommand(fc.Hooks[ev], script) {
			t.Errorf("event %q not wired to the herdr script", ev)
		}
	}

	// Re-install must not duplicate entries.
	if err := installHerdr(); err != nil {
		t.Fatalf("re-install: %v", err)
	}
	fc2, _ := config.LoadFile()
	for _, ev := range herdrEvents {
		if n := len(fc2.Hooks[ev]); n != 1 {
			t.Errorf("event %q has %d entries after re-install, want 1", ev, n)
		}
	}
}

// Unknown subcommands and integrations are rejected.
func TestHooksCmdErrors(t *testing.T) {
	if err := runHooksCmd([]string{"frobnicate"}); err == nil {
		t.Error("unknown subcommand should error")
	}
	if err := runHooksCmd([]string{"install", "notherdr"}); err == nil {
		t.Error("unknown integration should error")
	}
}
