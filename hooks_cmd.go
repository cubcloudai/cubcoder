package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"cubcoder/internal/config"
)

// herdrStateScript maps cubcoder lifecycle events (F1) to herdr pane states and
// registers the session so herdr can reopen it after a restart (F2). It is
// written by `cubcoder hooks install herdr`. Non-pre_tool hooks are non-blocking,
// so its exit code never affects a turn; every herdr call is best-effort.
const herdrStateScript = `#!/bin/sh
# herdr-state.sh — map cubcoder lifecycle events to herdr pane states (F2).
# Installed by: cubcoder hooks install herdr
# Needs herdr and jq on PATH; a no-op outside a herdr pane.
[ -n "$HERDR_PANE_ID" ] || exit 0
command -v herdr >/dev/null 2>&1 || exit 0
command -v jq    >/dev/null 2>&1 || exit 0

p=$(cat)
event=$(printf '%s' "$p" | jq -r .event)
sid=$(printf '%s' "$p" | jq -r .session_id)

# Register the session (id + resume command) when it starts, so herdr can reopen
# this conversation after a server restart.
if [ "$event" = "session_start" ]; then
  herdr pane report-agent-session "$HERDR_PANE_ID" \
    --source custom:cubcoder --agent cubcoder \
    --agent-session-id "$sid" \
    --resume-command "cubcoder -resume $sid" >/dev/null 2>&1 || true
fi

case "$event" in
  prompt_submit)               state=working ;;
  permission_request|question) state=blocked ;;
  turn_end|session_start|session_end) state=idle ;;
  *) exit 0 ;;
esac

herdr pane report-agent "$HERDR_PANE_ID" \
  --source custom:cubcoder --agent cubcoder \
  --state "$state" --agent-session-id "$sid" >/dev/null 2>&1 || true
exit 0
`

// herdrEvents are the lifecycle events the herdr script is wired to react to.
var herdrEvents = []string{"session_start", "prompt_submit", "permission_request", "turn_end"}

// runHooksCmd implements `cubcoder hooks …`.
func runHooksCmd(args []string) error {
	if len(args) == 0 {
		printHooksUsage()
		return nil
	}
	switch args[0] {
	case "install":
		if len(args) < 2 {
			return fmt.Errorf("usage: cubcoder hooks install herdr")
		}
		switch args[1] {
		case "herdr":
			return installHerdr()
		default:
			return fmt.Errorf("unknown integration %q (known: herdr)", args[1])
		}
	case "-h", "--help", "help":
		printHooksUsage()
		return nil
	default:
		return fmt.Errorf("unknown hooks subcommand %q (try: cubcoder hooks install herdr)", args[0])
	}
}

func printHooksUsage() {
	fmt.Println("usage: cubcoder hooks install herdr")
	fmt.Println("  Writes ~/.cubcoder/hooks/herdr-state.sh and wires the config hook")
	fmt.Println("  entries so a cubcoder pane reports working/blocked/idle to herdr.")
}

// installHerdr writes the herdr state script and merges the hook entries that
// invoke it into the config file (F2).
func installHerdr() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	hooksDir := filepath.Join(home, ".cubcoder", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return err
	}
	scriptPath := filepath.Join(hooksDir, "herdr-state.sh")
	if err := os.WriteFile(scriptPath, []byte(herdrStateScript), 0o755); err != nil {
		return err
	}

	fc, err := config.LoadFile()
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	if fc.Hooks == nil {
		fc.Hooks = map[string][]config.HookEntry{}
	}
	added := 0
	for _, ev := range herdrEvents {
		if hasHookCommand(fc.Hooks[ev], scriptPath) {
			continue // idempotent: don't duplicate on re-install
		}
		fc.Hooks[ev] = append(fc.Hooks[ev], config.HookEntry{Command: scriptPath})
		added++
	}
	path, err := fc.Save()
	if err != nil {
		return fmt.Errorf("save config: %w", err)
	}

	fmt.Printf("%swrote%s %s\n", green, reset, scriptPath)
	if added > 0 {
		fmt.Printf("%swired%s %d hook entr%s in %s (%v)\n", green, reset, added, plural(added, "y", "ies"), path, herdrEvents)
	} else {
		fmt.Printf("%shook entries already present in %s%s\n", dim, path, reset)
	}
	if _, err := exec.LookPath("herdr"); err != nil {
		fmt.Printf("%snote: herdr is not on PATH — the script is a no-op until it is%s\n", yellow, reset)
	}
	if _, err := exec.LookPath("jq"); err != nil {
		fmt.Printf("%snote: jq is not on PATH — the herdr script needs it to parse events%s\n", yellow, reset)
	}
	fmt.Printf("%sIn a herdr pane the sidebar will show cubcoder as working / blocked / idle.%s\n", dim, reset)
	return nil
}

// hasHookCommand reports whether a list already runs the given command.
func hasHookCommand(entries []config.HookEntry, command string) bool {
	for _, e := range entries {
		if e.Command == command {
			return true
		}
	}
	return false
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
