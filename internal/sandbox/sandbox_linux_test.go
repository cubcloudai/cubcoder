//go:build linux

package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Apply restricts the whole process irreversibly, so the real test runs in a
// child process: the parent re-execs this test with CUBCODER_SBX_CHILD set, the
// child applies the sandbox and reports whether an in-grant write succeeds and an
// out-of-grant write is blocked.
func TestSandboxEnforced(t *testing.T) {
	if os.Getenv("CUBCODER_SBX_CHILD") == "1" {
		sandboxChild()
		return
	}
	if !Available() {
		t.Skip("Landlock not available on this kernel")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=TestSandboxEnforced")
	cmd.Env = append(os.Environ(), "CUBCODER_SBX_CHILD=1", "CUBCODER_SBX_DIR="+dir)
	out, err := cmd.CombinedOutput()
	got := string(out)
	if !strings.Contains(got, "INSIDE_OK") {
		t.Errorf("in-grant write should succeed; child output:\n%s (err %v)", got, err)
	}
	if !strings.Contains(got, "OUTSIDE_BLOCKED") {
		t.Errorf("out-of-grant write should be blocked; child output:\n%s (err %v)", got, err)
	}
}

func sandboxChild() {
	dir := os.Getenv("CUBCODER_SBX_DIR")
	// Grant the test dir and /dev only — not the parent temp dir.
	if err := Apply([]string{dir, "/dev"}); err != nil {
		os.Stdout.WriteString("APPLY_ERR " + err.Error() + "\n")
		os.Exit(0)
	}
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("x"), 0o644); err == nil {
		os.Stdout.WriteString("INSIDE_OK\n")
	} else {
		os.Stdout.WriteString("INSIDE_FAIL " + err.Error() + "\n")
	}
	// A sibling under the (ungranted) parent temp dir must be blocked.
	outside := filepath.Join(filepath.Dir(dir), "cubcoder_sbx_outside.txt")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		os.Stdout.WriteString("OUTSIDE_BLOCKED\n")
	} else {
		os.Stdout.WriteString("OUTSIDE_LEAK\n")
		os.Remove(outside)
	}
}
