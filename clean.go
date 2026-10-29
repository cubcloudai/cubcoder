package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"cubcoder/internal/checkpoint"
)

// runClean implements `cubcoder clean`: it removes cubcoder worker worktrees and
// branches that are safe to drop (merged into HEAD and with no uncommitted
// changes) and prunes old checkpoint refs (CC-9). It is a dry run by default —
// nothing is removed unless -f/--force is given — and it never touches a
// worktree with uncommitted changes or a branch that isn't fully merged, so
// in-flight work is always kept.
func runClean(args []string) error {
	apply := false
	days := 14
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-f", "--force", "-y", "--yes":
			apply = true
		case "-days", "--days":
			if i+1 < len(args) {
				i++
				fmt.Sscanf(args[i], "%d", &days)
			}
		case "-h", "--help":
			fmt.Println("usage: cubcoder clean [-f] [-days N]\n  -f       apply (default: dry run)\n  -days N  prune checkpoint refs older than N days (default 14)")
			return nil
		default:
			return fmt.Errorf("unknown argument %q (clean takes -f and -days N)", args[i])
		}
	}

	cwd, _ := os.Getwd()
	if !checkpoint.IsRepo(cwd) {
		return fmt.Errorf("not a git repository: %s", cwd)
	}

	mode := "dry run (pass -f to apply)"
	if apply {
		mode = "applying"
	}
	fmt.Printf("%scubcoder clean — %s%s\n", dim, mode, reset)

	removed, kept := cleanWorktreesAndBranches(cwd, apply)
	for _, line := range removed {
		fmt.Printf("  %s%s %s%s\n", green, actionWord(apply, "remove", "removed"), line, reset)
	}
	for _, line := range kept {
		fmt.Printf("  %skeep   %s%s\n", dim, line, reset)
	}

	// Checkpoint refs older than the window.
	if apply {
		pruned := checkpoint.PruneRefs(cwd, time.Duration(days)*24*time.Hour)
		fmt.Printf("  %spruned %d checkpoint ref(s) older than %dd%s\n", dim, len(pruned), days, reset)
	} else {
		old := countOldRefs(cwd, days)
		fmt.Printf("  %s%d checkpoint ref(s) older than %dd would be pruned%s\n", dim, old, days, reset)
	}

	if !apply && (len(removed) > 0) {
		fmt.Printf("%snothing changed — re-run with -f to apply%s\n", dim, reset)
	}
	return nil
}

// cleanWorktreesAndBranches finds cubcoder/* worktrees and branches and, when
// apply is true, removes the ones that are merged into HEAD and clean. It
// returns a line per removed item and a line per kept item (with the reason).
func cleanWorktreesAndBranches(repo string, apply bool) (removed, kept []string) {
	merged := mergedBranches(repo)
	handled := map[string]bool{}

	// Worktrees first: a branch checked out in a worktree can't be deleted until
	// the worktree is gone.
	for _, wt := range cubcoderWorktrees(repo) {
		handled[wt.branch] = true
		switch {
		case !gitClean(wt.path):
			kept = append(kept, wt.branch+" (worktree has uncommitted changes)")
		case !merged[wt.branch]:
			kept = append(kept, wt.branch+" (branch not merged into HEAD)")
		default:
			if apply {
				gitQuiet(repo, "worktree", "remove", wt.path)
				gitQuiet(repo, "branch", "-D", wt.branch)
			}
			removed = append(removed, wt.branch+" (worktree + branch)")
		}
	}

	// Branches with no worktree left behind.
	for _, br := range cubcoderBranches(repo) {
		if handled[br] {
			continue
		}
		if !merged[br] {
			kept = append(kept, br+" (branch not merged into HEAD)")
			continue
		}
		if apply {
			gitQuiet(repo, "branch", "-D", br)
		}
		removed = append(removed, br+" (branch)")
	}
	return removed, kept
}

type worktree struct{ path, branch string }

// cubcoderWorktrees parses `git worktree list --porcelain` for worktrees whose
// branch is under refs/heads/cubcoder/.
func cubcoderWorktrees(repo string) []worktree {
	out, err := gitOut(repo, "worktree", "list", "--porcelain")
	if err != nil {
		return nil
	}
	var wts []worktree
	var cur worktree
	flush := func() {
		if cur.path != "" && strings.HasPrefix(cur.branch, "cubcoder/") {
			wts = append(wts, cur)
		}
		cur = worktree{}
	}
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			cur.path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch "):
			cur.branch = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
		}
	}
	flush()
	return wts
}

// cubcoderBranches lists local branches under cubcoder/.
func cubcoderBranches(repo string) []string {
	out, err := gitOut(repo, "for-each-ref", "--format=%(refname:short)", "refs/heads/cubcoder")
	if err != nil {
		return nil
	}
	var brs []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			brs = append(brs, line)
		}
	}
	return brs
}

// mergedBranches is the set of branches fully merged into HEAD.
func mergedBranches(repo string) map[string]bool {
	out, err := gitOut(repo, "branch", "--merged", "HEAD", "--format=%(refname:short)")
	if err != nil {
		return map[string]bool{}
	}
	set := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			set[line] = true
		}
	}
	return set
}

// gitClean reports whether a worktree has no uncommitted changes.
func gitClean(dir string) bool {
	out, err := gitOut(dir, "status", "--porcelain")
	return err == nil && strings.TrimSpace(out) == ""
}

func countOldRefs(repo string, days int) int {
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	out, err := gitOut(repo, "for-each-ref", "--format=%(committerdate:unix)", "refs/cubcoder/cp")
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ts int64
		if _, err := fmt.Sscanf(line, "%d", &ts); err == nil && ts < cutoff {
			n++
		}
	}
	return n
}

func actionWord(apply bool, dry, done string) string {
	if apply {
		return done
	}
	return dry
}

func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func gitQuiet(dir string, args ...string) {
	_, _ = gitOut(dir, args...)
}
