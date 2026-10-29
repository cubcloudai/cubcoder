//go:build windows

package tools

import "testing"

func TestNormalizeSlashPath(t *testing.T) {
	cases := map[string]string{
		`/c/Users/me/x.txt`:     `C:\Users\me\x.txt`,
		`/mnt/c/Users/me/x.txt`: `C:\Users\me\x.txt`,
		`/d/data`:               `D:\data`,
		`/c`:                    `C:\`,
		`C:\already\win`:        `C:\already\win`,
		`C:/forward/slash`:      `C:/forward/slash`,
		`relative/path`:         `relative/path`,
		`/mnt/notdrive/x`:       `/mnt/notdrive/x`,
	}
	for in, want := range cases {
		if got := normalizeSlashPath(in); got != want {
			t.Errorf("normalizeSlashPath(%q) = %q, want %q", in, got, want)
		}
	}
}
