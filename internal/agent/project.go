// Project instructions: an agents.md file in the working directory carries
// repo-specific guidance (build commands, conventions, layout). It is loaded
// once at startup and appended to the system prompt, so it survives /reset and
// compaction (both preserve the system message byte-identical).
package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// projectInstructionsCap bounds how much of an agents.md rides in the system
// prompt. Instructions files are normally a page or two; the cap only guards
// against a pathological file eating the served context window.
const projectInstructionsCap = 32 * 1024

// ProjectInstructions looks for an agents.md file in dir (any casing, with
// AGENTS.md preferred when several casings exist) and returns its filename and
// a block ready to append to a system prompt. Both are empty when no readable,
// non-empty file exists — a missing file is the normal case, not an error.
func ProjectInstructions(dir string) (name, block string) {
	name = findAgentsFile(dir)
	if name == "" {
		return "", ""
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", ""
	}
	content := strings.TrimSpace(string(raw))
	if content == "" {
		return "", ""
	}
	truncated := ""
	if len(content) > projectInstructionsCap {
		content = content[:projectInstructionsCap]
		truncated = "\n[truncated]"
	}
	block = fmt.Sprintf("\n\nThe project provides instructions in %s (below). Follow them where they apply.\n\n--- %s ---\n%s%s\n--- end of %s ---",
		name, name, content, truncated, name)
	return name, block
}

// ProjectInstructionsTree collects AGENTS.md guidance from more than the start
// folder (F11/CC-24): the user-level ~/.cubcoder/AGENTS.md first (most general),
// then every AGENTS.md from the git root down to dir (most specific last), so a
// rule set in the repo root applies even when cubcoder starts in a subfolder. It
// returns the source paths (for a startup line) and one block for the system
// prompt, capped in total. When dir is not in a repo, only dir's own file and the
// user-level file are read.
func ProjectInstructionsTree(dir string) (sources []string, block string) {
	var files []string
	if home, err := os.UserHomeDir(); err == nil {
		if p := filepath.Join(home, ".cubcoder", "AGENTS.md"); isFile(p) {
			files = append(files, p)
		}
	}
	files = append(files, agentsChain(dir)...)

	var b strings.Builder
	total := 0
	seen := map[string]bool{}
	for _, f := range files {
		if seen[f] {
			continue
		}
		seen[f] = true
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		content := strings.TrimSpace(string(raw))
		if content == "" {
			continue
		}
		if total+len(content) > projectInstructionsCap {
			content = content[:projectInstructionsCap-total]
			content += "\n[truncated]"
		}
		disp := displayPath(f)
		fmt.Fprintf(&b, "\n\nInstructions from %s (follow them where they apply):\n--- %s ---\n%s\n--- end of %s ---", disp, disp, content, disp)
		sources = append(sources, disp)
		total += len(content)
		if total >= projectInstructionsCap {
			break
		}
	}
	return sources, b.String()
}

// agentsChain returns the AGENTS.md files from dir's git root down to dir, in
// general-to-specific order. Without a repo, it returns only dir's own file.
func agentsChain(dir string) []string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	root := gitRootOf(abs)
	var dirs []string
	for d := abs; ; {
		dirs = append(dirs, d)
		if root == "" || d == root {
			break
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	// dirs is specific→general; walk it reversed so files come general→specific.
	var out []string
	for i := len(dirs) - 1; i >= 0; i-- {
		if name := findAgentsFile(dirs[i]); name != "" {
			out = append(out, filepath.Join(dirs[i], name))
		}
	}
	return out
}

// gitRootOf walks up from dir to the nearest directory containing .git (a dir for
// a normal repo, a file for a worktree/submodule), or "" when none is found.
func gitRootOf(dir string) string {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return ""
		}
		d = parent
	}
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// displayPath shortens a $HOME-rooted path to ~/… for readability.
func displayPath(p string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(p, home+string(filepath.Separator)) {
		return "~" + p[len(home):]
	}
	return p
}

// findAgentsFile returns the agents.md filename present in dir. Exact casings
// are preferred in a fixed order so the pick is deterministic when a
// case-sensitive filesystem holds more than one variant.
func findAgentsFile(dir string) string {
	for _, want := range []string{"AGENTS.md", "agents.md"} {
		if fi, err := os.Stat(filepath.Join(dir, want)); err == nil && !fi.IsDir() {
			return want
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() && strings.EqualFold(e.Name(), "agents.md") {
			return e.Name()
		}
	}
	return ""
}
