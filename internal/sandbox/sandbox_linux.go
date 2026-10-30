//go:build linux

package sandbox

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Available reports whether Landlock is usable on this kernel (>= 5.13).
func Available() bool {
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, uintptr(unix.LANDLOCK_CREATE_RULESET_VERSION))
	return errno == 0 && int(abi) > 0
}

// Apply restricts the process so writes are allowed only under the given
// directories; every child it spawns inherits the restriction. Reads, execution
// and network are left open, so builds that fetch dependencies and HTTPS keep
// working. Paths that do not exist are skipped. Returns ErrUnsupported on a
// kernel without Landlock.
func Apply(writable []string) error {
	abiR, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, uintptr(unix.LANDLOCK_CREATE_RULESET_VERSION))
	if errno == unix.ENOSYS || errno == unix.EOPNOTSUPP {
		return ErrUnsupported
	}
	if errno != 0 {
		return fmt.Errorf("landlock version: %w", errno)
	}
	handled := handledAccess(int(abiR))

	attr := unix.LandlockRulesetAttr{Access_fs: handled}
	rulesetFD, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return fmt.Errorf("landlock create ruleset: %w", errno)
	}
	defer unix.Close(int(rulesetFD))

	for _, p := range writable {
		dfd, err := unix.Open(p, unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil {
			continue // not present (e.g. no ~/.cargo): nothing to grant
		}
		pb := unix.LandlockPathBeneathAttr{Allowed_access: handled, Parent_fd: int32(dfd)}
		_, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, rulesetFD,
			uintptr(unix.LANDLOCK_RULE_PATH_BENEATH), uintptr(unsafe.Pointer(&pb)), 0, 0, 0)
		unix.Close(dfd)
		if errno != 0 {
			return fmt.Errorf("landlock grant %s: %w", p, errno)
		}
	}

	// Apply to every OS thread, not just this one: os/exec forks a child from
	// whatever thread it runs on, and landlock_restrict_self / no_new_privs affect
	// only the calling thread — so a child forked from an unrestricted thread
	// would escape the sandbox. AllThreadsSyscall covers all current and future
	// threads (CGO must be off, which it is for cubcoder's build).
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); errno != 0 {
		return fmt.Errorf("no_new_privs: %w", errno)
	}
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_LANDLOCK_RESTRICT_SELF, rulesetFD, 0, 0); errno != 0 {
		return fmt.Errorf("landlock restrict self: %w", errno)
	}
	return nil
}

// handledAccess is the set of write-family filesystem rights to restrict, scaled
// to the kernel's Landlock ABI. Only write-ish rights are handled, so reads and
// execution everywhere remain allowed; a path granted these rights is writable,
// everywhere else is read-only.
func handledAccess(abi int) uint64 {
	a := uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM)
	if abi >= 2 {
		a |= unix.LANDLOCK_ACCESS_FS_REFER // cross-dir rename/link, re-enabled where granted
	}
	if abi >= 3 {
		a |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	return a
}
