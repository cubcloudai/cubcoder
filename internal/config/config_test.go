package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMaxIters(t *testing.T) {
	// Point at a path with no config file so loadFile() can't pull in a real
	// ~/.cubcoder/config.json and skew the precedence checks.
	t.Setenv("CUBCODER_CONFIG", "/nonexistent/cubcoder-config.json")
	t.Setenv("CUBCODER_MAX_ITERS", "")

	if got := Load("", "", "", "", "", 0, 0, 0, 0, false, false).MaxIters; got != DefaultMaxIters {
		t.Errorf("default MaxIters = %d, want %d", got, DefaultMaxIters)
	}
	if got := Load("", "", "", "", "", 0, 0, 42, 0, false, false).MaxIters; got != 42 {
		t.Errorf("explicit MaxIters = %d, want 42", got)
	}

	t.Setenv("CUBCODER_MAX_ITERS", "77")
	if got := Load("", "", "", "", "", 0, 0, 0, 0, false, false).MaxIters; got != 77 {
		t.Errorf("env MaxIters = %d, want 77", got)
	}
	if got := Load("", "", "", "", "", 0, 0, 9, 0, false, false).MaxIters; got != 9 {
		t.Errorf("explicit arg should beat env: got %d, want 9", got)
	}
}

func TestLoadProfile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	t.Setenv("CUBCODER_CONFIG", path)
	// Clear env so it doesn't skew precedence.
	for _, k := range []string{"CUBCODER_API_URL", "CUBCODER_API_KEY", "CUBCODER_MODEL"} {
		t.Setenv(k, "")
	}

	fc := FileConfig{
		BaseURL: "https://file.example/v1",
		Model:   "file-model",
		Profiles: map[string]Profile{
			"dsv4f": {BaseURL: "https://agency.example/v1", Model: "DSV4F", APIKey: "pk-123"},
		},
	}
	if _, err := fc.Save(); err != nil {
		t.Fatal(err)
	}

	// No profile selected: the file's own values win.
	base := Load("", "", "", "", "", 0, 0, 0, 0, false, false)
	if base.BaseURL != "https://file.example/v1" || base.Model != "file-model" {
		t.Errorf("no profile: base_url=%q model=%q", base.BaseURL, base.Model)
	}

	// Profile selected: its fields beat the file's top-level fields.
	p := Load("", "", "", "", "dsv4f", 0, 0, 0, 0, false, false)
	if p.BaseURL != "https://agency.example/v1" || p.Model != "DSV4F" || p.APIKey != "pk-123" {
		t.Errorf("profile: base_url=%q model=%q api_key=%q", p.BaseURL, p.Model, p.APIKey)
	}

	// An explicit arg still beats the profile.
	o := Load("", "", "override-model", "", "dsv4f", 0, 0, 0, 0, false, false)
	if o.Model != "override-model" {
		t.Errorf("explicit model should beat profile: got %q", o.Model)
	}

	// An unknown profile contributes nothing; fall through to the file.
	u := Load("", "", "", "", "nope", 0, 0, 0, 0, false, false)
	if u.BaseURL != "https://file.example/v1" {
		t.Errorf("unknown profile should fall through: base_url=%q", u.BaseURL)
	}
	if !HasProfile("dsv4f") || HasProfile("nope") {
		t.Errorf("HasProfile wrong: dsv4f=%v nope=%v", HasProfile("dsv4f"), HasProfile("nope"))
	}
	_ = os.Remove(path)
}
