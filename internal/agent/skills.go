package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// skillDescCap bounds how much of a skill's description rides in the system
// prompt. The report found ~300 chars too short for the model to pick the right
// skill and ~700 enough, so the full description is kept up to this cap.
const skillDescCap = 700

// SkillsBlock scans ~/.agents/skills/<name>/SKILL.md and returns a system-prompt
// block listing each skill's name and description (F11/CC-24), plus the skills
// root so the host can grant read access to it. The model reads a SKILL.md in
// full when a task matches; the description alone is enough to decide. Both are
// empty when there are no skills.
func SkillsBlock() (block, dir string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", ""
	}
	dir = filepath.Join(home, ".agents", "skills")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", dir
	}
	var b strings.Builder
	n := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name(), "SKILL.md")
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		name, desc := parseSkillMeta(string(raw))
		if name == "" {
			name = e.Name()
		}
		desc = oneLineClamp(desc, skillDescCap)
		if desc == "" {
			continue // no description: the model couldn't tell when it applies
		}
		if n == 0 {
			b.WriteString("\n\nAvailable skills — when a task clearly matches one, read its SKILL.md in full with read_file and follow it; do not guess its steps. Use a skill only when it fits:")
		}
		fmt.Fprintf(&b, "\n- %s: %s (read_file %s)", name, desc, path)
		n++
	}
	if n == 0 {
		return "", dir
	}
	return b.String(), dir
}

// parseSkillMeta reads name and description from a SKILL.md YAML frontmatter
// block (--- … ---). Missing frontmatter yields empty strings.
func parseSkillMeta(content string) (name, desc string) {
	s := strings.TrimLeft(content, " \t\r\n")
	if !strings.HasPrefix(s, "---") {
		return "", ""
	}
	rest := s[3:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return "", ""
	}
	for _, line := range strings.Split(rest[:end], "\n") {
		line = strings.TrimSpace(line)
		if v, ok := frontmatterValue(line, "name"); ok {
			name = v
		}
		if v, ok := frontmatterValue(line, "description"); ok {
			desc = v
		}
	}
	return name, desc
}

// frontmatterValue returns the value for a `key: value` line, unquoted.
func frontmatterValue(line, key string) (string, bool) {
	if !strings.HasPrefix(strings.ToLower(line), key+":") {
		return "", false
	}
	v := strings.TrimSpace(line[len(key)+1:])
	v = strings.Trim(v, `"'`)
	return v, true
}

// oneLineClamp collapses whitespace and trims to at most n bytes.
func oneLineClamp(s string, n int) string {
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if len(s) > n {
		s = s[:n]
	}
	return s
}
