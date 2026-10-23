package main

import (
	"path/filepath"
	"testing"

	"cubcoder/internal/config"
)

// Saving a profile, then switching away and back, restores on next launch.
func TestProfilePersistRoundTrip(t *testing.T) {
	t.Setenv("CUBCODER_CONFIG", filepath.Join(t.TempDir(), "config.json"))

	// Save a profile: it becomes the remembered last profile.
	if err := saveProfile("qwen", config.Config{BaseURL: "http://box:8000/v1", Model: "Qwen3.6"}); err != nil {
		t.Fatal(err)
	}
	fc, _ := config.LoadFile()
	if n, r := resolveProfile("", fc); n != "qwen" || !r {
		t.Fatalf("after save: got (%q,%v), want (qwen,true)", n, r)
	}

	// Switching to another profile updates the remembered one.
	if err := saveProfile("claude", config.Config{Model: "claude-opus-5-5", AnthropicKey: "sk-x"}); err != nil {
		t.Fatal(err)
	}
	if err := rememberLastProfile("qwen"); err != nil {
		t.Fatal(err)
	}
	fc, _ = config.LoadFile()
	if n, _ := resolveProfile("", fc); n != "qwen" {
		t.Fatalf("after switch: got %q, want qwen", n)
	}

	// Removing the remembered profile clears it; launch falls back to defaults.
	if err := removeProfile("qwen"); err != nil {
		t.Fatal(err)
	}
	fc, _ = config.LoadFile()
	if n, r := resolveProfile("", fc); n != "" || r {
		t.Fatalf("after remove: got (%q,%v), want (\"\",false)", n, r)
	}
}

func TestResolveProfile(t *testing.T) {
	fc := config.FileConfig{
		Profiles:    map[string]config.Profile{"qwen": {Model: "Qwen3.6"}},
		LastProfile: "qwen",
	}
	// Explicit flag always wins, never flagged as restored.
	if n, r := resolveProfile("other", fc); n != "other" || r {
		t.Errorf("explicit flag: got (%q,%v), want (other,false)", n, r)
	}
	// No flag: restore the saved last profile.
	if n, r := resolveProfile("", fc); n != "qwen" || !r {
		t.Errorf("restore: got (%q,%v), want (qwen,true)", n, r)
	}
	// Stale last profile (since deleted): ignored, fall back to defaults.
	stale := config.FileConfig{LastProfile: "gone"}
	if n, r := resolveProfile("", stale); n != "" || r {
		t.Errorf("stale: got (%q,%v), want (\"\",false)", n, r)
	}
	// Nothing saved: defaults.
	if n, r := resolveProfile("", config.FileConfig{}); n != "" || r {
		t.Errorf("empty: got (%q,%v), want (\"\",false)", n, r)
	}
}
