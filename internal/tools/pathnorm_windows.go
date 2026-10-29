//go:build windows

package tools

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Git Bash writes a drive as /c/Users/... and WSL as /mnt/c/Users/...; neither
// is an absolute path to Windows, so the file tools would join them onto the
// working directory and fail (CC-8). normalizeSlashPath rewrites both forms to
// C:\Users\..., leaving everything else (including native C:\ and C:/ paths,
// which Windows already understands) untouched.
var (
	wslDrive     = regexp.MustCompile(`^/mnt/([a-zA-Z])(/|$)`)
	gitBashDrive = regexp.MustCompile(`^/([a-zA-Z])(/|$)`)
)

func normalizeSlashPath(p string) string {
	drive, rest, ok := splitUnixDrive(p)
	if !ok {
		return p
	}
	rest = strings.TrimPrefix(rest, "/")
	return strings.ToUpper(drive) + ":\\" + filepath.FromSlash(rest)
}

// splitUnixDrive detects a Git Bash or WSL drive-letter path and returns the
// drive letter and the remainder after it.
func splitUnixDrive(p string) (drive, rest string, ok bool) {
	if m := wslDrive.FindStringSubmatch(p); m != nil {
		return m[1], p[len("/mnt/"+m[1]):], true
	}
	if m := gitBashDrive.FindStringSubmatch(p); m != nil {
		return m[1], p[len("/"+m[1]):], true
	}
	return "", "", false
}
