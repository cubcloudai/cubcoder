package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeArgs marshals write_file arguments.
func writeArgs(t *testing.T, path, content string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"path": path, "content": content})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGuardInsideWorkspaceNeverPrompts(t *testing.T) {
	ws := t.TempDir()
	asked := 0
	con := &Console{AskAccess: func(string, string) Grant { asked++; return GrantNone }}
	g := newGuard([]string{ws}, nil, con)

	tool := writeFile("", g, nil, nil)
	if _, err := tool.Run(context.Background(), writeArgs(t, filepath.Join(ws, "a.txt"), "hi")); err != nil {
		t.Fatalf("write inside workspace: %v", err)
	}
	if asked != 0 {
		t.Fatalf("prompted %d times for an in-workspace write", asked)
	}
}

func TestGuardOutsideNonInteractiveDenies(t *testing.T) {
	ws := t.TempDir()
	outside := filepath.Join(t.TempDir(), "x.txt")
	g := newGuard([]string{ws}, nil, nil) // no console => one-shot run

	_, err := writeFile("", g, nil, nil).Run(context.Background(), writeArgs(t, outside, "hi"))
	if err == nil {
		t.Fatal("expected out-of-workspace write to be denied")
	}
	if !strings.Contains(err.Error(), "-allow-path") {
		t.Fatalf("denial should hint -allow-path, got: %v", err)
	}
	if _, statErr := os.Stat(outside); statErr == nil {
		t.Fatal("file was written despite denial")
	}
}

func TestGuardGrantOnceIsCached(t *testing.T) {
	ws := t.TempDir()
	outDir := t.TempDir()
	asked := 0
	con := &Console{AskAccess: func(verb, path string) Grant {
		asked++
		if verb != "write" {
			t.Fatalf("expected write prompt, got %q", verb)
		}
		return GrantOnce
	}}
	g := newGuard([]string{ws}, nil, con)
	tool := writeFile("", g, nil, nil)

	target := filepath.Join(outDir, "x.txt")
	for i := 0; i < 2; i++ {
		if _, err := tool.Run(context.Background(), writeArgs(t, target, "hi")); err != nil {
			t.Fatalf("granted write %d: %v", i, err)
		}
	}
	if asked != 1 {
		t.Fatalf("GrantOnce should prompt exactly once, prompted %d times", asked)
	}
	// A different file in the same dir is a separate path: it prompts again.
	if _, err := tool.Run(context.Background(), writeArgs(t, filepath.Join(outDir, "y.txt"), "hi")); err != nil {
		t.Fatalf("second file: %v", err)
	}
	if asked != 2 {
		t.Fatalf("GrantOnce should not cover a sibling file, prompts=%d", asked)
	}
}

func TestGuardGrantDirCoversSubtree(t *testing.T) {
	ws := t.TempDir()
	outDir := t.TempDir()
	asked := 0
	con := &Console{AskAccess: func(string, string) Grant { asked++; return GrantDir }}
	g := newGuard([]string{ws}, nil, con)
	tool := writeFile("", g, nil, nil)

	if _, err := tool.Run(context.Background(), writeArgs(t, filepath.Join(outDir, "a.txt"), "hi")); err != nil {
		t.Fatalf("first grant: %v", err)
	}
	if _, err := tool.Run(context.Background(), writeArgs(t, filepath.Join(outDir, "sub", "b.txt"), "hi")); err != nil {
		t.Fatalf("subtree write after GrantDir: %v", err)
	}
	if asked != 1 {
		t.Fatalf("GrantDir should cover the subtree with one prompt, prompts=%d", asked)
	}
}

func TestGuardReadGrantDoesNotCoverWrite(t *testing.T) {
	ws := t.TempDir()
	outDir := t.TempDir()
	// Seed a readable file outside the workspace.
	target := filepath.Join(outDir, "x.txt")
	if err := os.WriteFile(target, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	var verbs []string
	con := &Console{AskAccess: func(verb, path string) Grant {
		verbs = append(verbs, verb)
		return GrantOnce
	}}
	g := newGuard([]string{ws}, nil, con)

	if _, err := readFile("", g).Run(context.Background(), writeArgs(t, target, "")); err != nil {
		t.Fatalf("read after grant: %v", err)
	}
	if _, err := writeFile("", g, nil, nil).Run(context.Background(), writeArgs(t, target, "new")); err != nil {
		t.Fatalf("write after read grant: %v", err)
	}
	if len(verbs) != 2 || verbs[0] != "read" || verbs[1] != "write" {
		t.Fatalf("a read grant must not authorize a write; prompts=%v", verbs)
	}
}

func TestGuardDenyReturnsError(t *testing.T) {
	ws := t.TempDir()
	con := &Console{AskAccess: func(string, string) Grant { return GrantNone }}
	g := newGuard([]string{ws}, nil, con)
	_, err := writeFile("", g, nil, nil).Run(context.Background(), writeArgs(t, filepath.Join(t.TempDir(), "x.txt"), "hi"))
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("expected a denial error, got: %v", err)
	}
}

func TestGuardAllowPathExtendsWorkspace(t *testing.T) {
	ws := t.TempDir()
	extra := t.TempDir()
	asked := 0
	con := &Console{AskAccess: func(string, string) Grant { asked++; return GrantNone }}
	g := newGuard([]string{ws, extra}, nil, con) // extra pre-granted via -allow-path

	if _, err := writeFile("", g, nil, nil).Run(context.Background(), writeArgs(t, filepath.Join(extra, "a.txt"), "hi")); err != nil {
		t.Fatalf("write into -allow-path dir: %v", err)
	}
	if asked != 0 {
		t.Fatalf("an -allow-path directory must not prompt, prompts=%d", asked)
	}
}

func TestGuardNilAuthorizesEverything(t *testing.T) {
	var g *Guard
	if err := g.authorize("/anywhere/at/all", true); err != nil {
		t.Fatalf("nil guard should authorize everything, got: %v", err)
	}
}
