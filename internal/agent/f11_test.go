package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// AGENTS.md is collected from the user level, the git root, and down to the
// start folder, general-to-specific (F11).
func TestProjectInstructionsTree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".cubcoder"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, ".cubcoder", "AGENTS.md"), "USER_RULE")

	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(repo, "AGENTS.md"), "ROOT_RULE")
	sub := filepath.Join(repo, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(sub, "AGENTS.md"), "SUB_RULE")

	srcs, block := ProjectInstructionsTree(sub)
	for _, w := range []string{"USER_RULE", "ROOT_RULE", "SUB_RULE"} {
		if !strings.Contains(block, w) {
			t.Errorf("block missing %q:\n%s", w, block)
		}
	}
	if strings.Index(block, "ROOT_RULE") > strings.Index(block, "SUB_RULE") {
		t.Error("root rule should appear before the subfolder rule")
	}
	if len(srcs) != 3 {
		t.Errorf("want 3 sources, got %v", srcs)
	}
}

// Non-repo dir: only its own AGENTS.md (plus user-level) is read, not a walk up
// to the filesystem root.
func TestProjectInstructionsTreeNoRepo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	write(t, filepath.Join(dir, "AGENTS.md"), "LOCAL_RULE")
	_, block := ProjectInstructionsTree(dir)
	if !strings.Contains(block, "LOCAL_RULE") {
		t.Errorf("local rule missing:\n%s", block)
	}
}

// Skills are listed by name + description; a descriptionless skill is skipped,
// and the read path is given (F11).
func TestSkillsBlock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	deploy := filepath.Join(home, ".agents", "skills", "deploy")
	if err := os.MkdirAll(deploy, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(deploy, "SKILL.md"), "---\nname: deploy\ndescription: Ship the app to production safely\n---\n# steps")
	empty := filepath.Join(home, ".agents", "skills", "empty")
	if err := os.MkdirAll(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(empty, "SKILL.md"), "---\nname: empty\n---\n")

	block, dir := SkillsBlock()
	if dir != filepath.Join(home, ".agents", "skills") {
		t.Errorf("skills dir = %q", dir)
	}
	if !strings.Contains(block, "deploy") || !strings.Contains(block, "Ship the app to production safely") {
		t.Errorf("deploy skill not listed:\n%s", block)
	}
	if !strings.Contains(block, filepath.Join(deploy, "SKILL.md")) {
		t.Errorf("read path missing:\n%s", block)
	}
	if strings.Contains(block, "empty") {
		t.Errorf("a skill with no description should be skipped:\n%s", block)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
