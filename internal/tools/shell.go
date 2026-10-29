package tools

import "strings"

// ShellLabel names the shell run_command uses, for the system-prompt
// environment block (CC-16). Same value the tool description shows.
func ShellLabel() string { return commandShellLabel() }

// shellKind is how a command line is handed to the platform shell. It drives
// both argv construction and the run_command description.
type shellKind int

const (
	// kindPOSIX runs `<sh> -c <command>`: sh or bash, where Go's argv quoting
	// is exactly what the shell expects, so inner quotes survive.
	kindPOSIX shellKind = iota
	// kindCmd runs cmd.exe. Go's exec would re-escape inner quotes the
	// C-runtime way, which cmd.exe does not parse, so the Windows builder sets
	// the raw command line itself (see command_windows.go).
	kindCmd
	// kindPwsh runs PowerShell with -Command (best-effort; opt-in).
	kindPwsh
)

// shellOverride is the user's shell choice (-shell / CUBCODER_SHELL): "bash",
// "cmd", "pwsh", or "" for auto. It only affects Windows, where more than one
// shell is plausible; Unix always uses /bin/sh. Set once at startup before any
// registry is built, so the run_command description matches the shell in use.
var shellOverride string

// SetShell records the preferred shell for run_command. Empty means auto-detect
// (Git Bash when present, else cmd). Mirrors SetCommandTimeout: call before
// building registries, since the tool description names the shell.
func SetShell(s string) { shellOverride = strings.ToLower(strings.TrimSpace(s)) }

// pickWindowsShell chooses the Windows shell from the override and what is
// installed. comspec is %ComSpec% (the absolute cmd.exe path, so the command
// is not resolved through PATH — CC-18). findBash and findPwsh locate those
// shells, returning false when absent. It is pure (lookups injected) so the
// selection is testable off Windows. Auto and an unavailable explicit choice
// both fall back to cmd, which always exists.
func pickWindowsShell(override, comspec string, findBash, findPwsh func() (string, bool)) (shellKind, string) {
	switch override {
	case "cmd":
		return kindCmd, comspecOr(comspec)
	case "bash", "sh":
		if p, ok := findBash(); ok {
			return kindPOSIX, p
		}
		return kindCmd, comspecOr(comspec)
	case "pwsh", "powershell":
		if p, ok := findPwsh(); ok {
			return kindPwsh, p
		}
		return kindCmd, comspecOr(comspec)
	default: // auto: the model writes POSIX shell, so prefer Git Bash.
		if p, ok := findBash(); ok {
			return kindPOSIX, p
		}
		return kindCmd, comspecOr(comspec)
	}
}

func comspecOr(c string) string {
	if c != "" {
		return c
	}
	return "cmd.exe"
}
