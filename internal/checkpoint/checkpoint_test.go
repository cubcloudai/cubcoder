package checkpoint

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestToplevelRefusesHomeRootedRepo guards the fix for a stray `git init` in
// $HOME: cubcoder must not treat the home directory (or a subdir of it) as a
// snapshot target, or `git add -A` would stage all of $HOME and hang the REPL.
func TestToplevelRefusesHomeRootedRepo(t *testing.T) {
	repo := gitInit(t)
	top := strings.TrimSpace(gitOut(t, repo, "rev-parse", "--show-toplevel"))
	t.Setenv("HOME", top)
	t.Setenv("USERPROFILE", top) // os.UserHomeDir on Windows

	if _, err := Toplevel(top); err == nil {
		t.Fatal("Toplevel should refuse a repo rooted at $HOME")
	}
	if IsRepo(top) {
		t.Fatal("IsRepo should be false for a repo rooted at $HOME")
	}
	sub := filepath.Join(top, "win")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Toplevel(sub); err == nil {
		t.Fatal("Toplevel should refuse a subdir of a $HOME-rooted repo")
	}
}

func TestGitTimeoutEnvOverride(t *testing.T) {
	t.Setenv("CUBCODER_CHECKPOINT_TIMEOUT", "7")
	if got := gitTimeout(); got != 7*time.Second {
		t.Fatalf("gitTimeout = %s, want 7s", got)
	}
	t.Setenv("CUBCODER_CHECKPOINT_TIMEOUT", "bogus")
	if got := gitTimeout(); got != 20*time.Second {
		t.Fatalf("gitTimeout fallback = %s, want 20s", got)
	}
}

func gitInit(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.email", "t@t.test"},
		{"config", "user.name", "t"},
		{"config", "commit.gpgsign", "false"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "seed"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "seed"}, {"commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return dir
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func TestTakeRestoreDirtyAndUntracked(t *testing.T) {
	dir := gitInit(t)
	if err := os.WriteFile(filepath.Join(dir, "seed"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	snap, err := Take(dir, Ref("s1", 1), "cp1")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Head == "" || snap.Commit == "" || snap.Commit == snap.Head {
		// Commit can equal HEAD's tree but must be a distinct commit object
		if snap.Commit == snap.Head {
			t.Fatalf("snapshot commit should be a child of HEAD, got %s", snap.Commit)
		}
	}

	// Mutate after the snapshot: edit, add, delete.
	if err := os.WriteFile(filepath.Join(dir, "seed"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extra.go"), []byte("package extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "new.txt")); err != nil {
		t.Fatal(err)
	}
	gitOut(t, dir, "add", "-A")
	gitOut(t, dir, "commit", "-q", "-m", "agent work")

	if err := Restore(dir, snap.Head, snap.Commit); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dir, "seed"))
	if err != nil || string(got) != "dirty\n" {
		t.Fatalf("seed = %q err=%v", got, err)
	}
	got, err = os.ReadFile(filepath.Join(dir, "new.txt"))
	if err != nil || string(got) != "untracked\n" {
		t.Fatalf("new.txt = %q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "extra.go")); !os.IsNotExist(err) {
		t.Fatal("extra.go created after snapshot should be gone")
	}
	head := strings.TrimSpace(gitOut(t, dir, "rev-parse", "HEAD"))
	if head != snap.Head {
		t.Fatalf("HEAD = %s, want %s", head, snap.Head)
	}
}

func TestTakeRestoreDeletedFile(t *testing.T) {
	dir := gitInit(t)
	if err := os.Remove(filepath.Join(dir, "seed")); err != nil {
		t.Fatal(err)
	}
	snap, err := Take(dir, Ref("s1", 1), "deleted")
	if err != nil {
		t.Fatal(err)
	}
	// Put seed back (as if the agent recreated it).
	if err := os.WriteFile(filepath.Join(dir, "seed"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Restore(dir, snap.Head, snap.Commit); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "seed")); !os.IsNotExist(err) {
		t.Fatal("seed was deleted at snapshot and should stay deleted")
	}
}

// A plain (non-git) directory is checkpointed into a shadow repo so /undo works
// there too (F13): a snapshot, then an edit and a new file, then Restore brings
// the file back and drops the file created after the snapshot.
func TestShadowCheckpointNonRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("HOME", t.TempDir()) // isolate ~/.cubcoder/checkpoints
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap, err := Take(dir, Ref("s", 1), "cp1")
	if err != nil {
		t.Fatalf("shadow Take: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := Restore(dir, snap.Head, snap.Commit); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "a.txt")); string(b) != "original" {
		t.Errorf("a.txt not restored: %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.txt")); !os.IsNotExist(err) {
		t.Error("b.txt created after the snapshot should be removed on restore")
	}
}

func TestIsRepo(t *testing.T) {
	if IsRepo(t.TempDir()) {
		t.Fatal("empty dir is not a repo")
	}
	if !IsRepo(gitInit(t)) {
		t.Fatal("gitInit dir should be a repo")
	}
}
