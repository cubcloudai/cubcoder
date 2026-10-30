//go:build !linux

package sandbox

// Available reports Landlock support; always false off Linux.
func Available() bool { return false }

// Apply is unsupported off Linux (Landlock is a Linux feature). The report's
// fallback is bubblewrap, else the Fix 1 workspace guard on Windows.
func Apply(writable []string) error { return ErrUnsupported }
