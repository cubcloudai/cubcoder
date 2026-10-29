package tools

import "testing"

func found(path string) func() (string, bool) { return func() (string, bool) { return path, true } }
func missing() (string, bool)                 { return "", false }

func TestPickWindowsShell(t *testing.T) {
	const bash = `C:\Program Files\Git\bin\bash.exe`
	const pwsh = `C:\pwsh.exe`
	const comspec = `C:\Windows\System32\cmd.exe`

	cases := []struct {
		name     string
		override string
		findBash func() (string, bool)
		findPwsh func() (string, bool)
		wantKind shellKind
		wantPath string
	}{
		{"auto prefers git bash", "", found(bash), missing, kindPOSIX, bash},
		{"auto falls back to cmd by absolute comspec", "", missing, missing, kindCmd, comspec},
		{"explicit cmd ignores bash", "cmd", found(bash), found(pwsh), kindCmd, comspec},
		{"explicit bash when present", "bash", found(bash), missing, kindPOSIX, bash},
		{"explicit bash falls back to cmd when absent", "bash", missing, missing, kindCmd, comspec},
		{"explicit pwsh when present", "pwsh", missing, found(pwsh), kindPwsh, pwsh},
		{"explicit pwsh falls back to cmd when absent", "pwsh", missing, missing, kindCmd, comspec},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			kind, path := pickWindowsShell(c.override, comspec, c.findBash, c.findPwsh)
			if kind != c.wantKind || path != c.wantPath {
				t.Fatalf("pick(%q) = (%d, %q), want (%d, %q)", c.override, kind, path, c.wantKind, c.wantPath)
			}
		})
	}
}

// Without %ComSpec%, the cmd fallback must still name a concrete program rather
// than an empty string (which would make exec fail obscurely).
func TestComspecFallback(t *testing.T) {
	kind, path := pickWindowsShell("cmd", "", missing, missing)
	if kind != kindCmd || path != "cmd.exe" {
		t.Fatalf("empty comspec: got (%d, %q), want (cmd, \"cmd.exe\")", kind, path)
	}
}

func TestSetShellNormalizes(t *testing.T) {
	defer SetShell("")
	SetShell("  BASH ")
	if shellOverride != "bash" {
		t.Fatalf("SetShell did not normalize: %q", shellOverride)
	}
}
