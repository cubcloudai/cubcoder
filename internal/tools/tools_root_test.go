package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolve(t *testing.T) {
	cases := []struct {
		root, path, want string
	}{
		{"", "foo.go", "foo.go"},                          // empty root: unchanged
		{"", "/abs/foo.go", "/abs/foo.go"},                // empty root: absolute unchanged
		{"/root", "foo.go", "/root/foo.go"},               // relative joined
		{"/root", "sub/foo.go", "/root/sub/foo.go"},       // nested relative joined
		{"/root", "/elsewhere/x", "/elsewhere/x"},         // absolute escapes root unchanged
		{"/root", ".", "/root"},                           // current dir → root
	}
	for _, c := range cases {
		if got := resolve(c.root, c.path); got != c.want {
			t.Errorf("resolve(%q,%q)=%q want %q", c.root, c.path, got, c.want)
		}
	}
}

// TestRootedWriteRead confirms a rooted registry's file ops land inside root,
// not the process CWD — the property that keeps concurrent agents isolated.
func TestRootedWriteRead(t *testing.T) {
	root := t.TempDir()
	r := NewIn(root)

	wf, ok := r.Get("write_file")
	if !ok {
		t.Fatal("write_file not registered")
	}
	if _, err := wf.Run(context.Background(), `{"path":"sub/hello.txt","content":"hi there"}`); err != nil {
		t.Fatalf("write_file: %v", err)
	}

	// The file must exist under root, addressed by its relative path.
	if data, err := os.ReadFile(filepath.Join(root, "sub", "hello.txt")); err != nil {
		t.Fatalf("file not under root: %v", err)
	} else if string(data) != "hi there" {
		t.Fatalf("content = %q", data)
	}

	// read_file with the same relative path reads it back through the root.
	rf, _ := r.Get("read_file")
	out, err := rf.Run(context.Background(), `{"path":"sub/hello.txt"}`)
	if err != nil {
		t.Fatalf("read_file: %v", err)
	}
	if !strings.Contains(out, "hi there") {
		t.Fatalf("read_file output = %q", out)
	}
}
