//go:build !windows

package tools

// normalizeSlashPath is a no-op off Windows: on Unix a path like /c/Users is a
// genuine absolute path and must never be rewritten (CC-8 is Windows-only).
func normalizeSlashPath(p string) string { return p }
