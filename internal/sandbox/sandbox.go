// Package sandbox confines cubcoder (and every command it runs) so that only a
// chosen set of directories is writable — the project, its git dir, worker
// worktrees, cubcoder's own state, and the package caches builds need (F7). On
// Linux it uses Landlock, which restricts the process from the inside with no
// helper program and is inherited by children. Reads and network stay open; only
// writes outside the allowed set are denied.
package sandbox

import "errors"

// ErrUnsupported means the platform or kernel can't enforce the sandbox, so the
// caller should warn and fall back (the Fix 1 workspace guard still limits the
// lead agent's file tools, though not raw shell writes).
var ErrUnsupported = errors.New("sandbox: not supported on this platform/kernel")
