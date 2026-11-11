// Package checkpoint snapshots a git worktree so a cubcoder session can rewind
// the tree, not just the transcript. Each snapshot is a dangling commit
// hanging off refs/cubcoder/cp/<session>/<n>, built with a temporary index so
// the user's HEAD, index, and worktree are not touched while taking it.
package checkpoint

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrNotRepo is returned when Take is asked to snapshot a directory that is
// not a git worktree (or has no HEAD yet).
var ErrNotRepo = errors.New("not a git repository")

// Snap is the git identity of one checkpoint. The session layer stores the
// rest (prompt, message count, todos).
type Snap struct {
	Head   string // HEAD at snapshot time
	Commit string // cubcoder snapshot commit (full worktree tree)
	Branch string
	Repo   string // git toplevel
}

// Ref names the git ref that keeps a snapshot reachable.
func Ref(sessionID string, n int) string {
	return fmt.Sprintf("refs/cubcoder/cp/%s/%d", sessionID, n)
}

// IsRepo reports whether dir is inside a git worktree with a HEAD commit.
func IsRepo(dir string) bool {
	_, err := Toplevel(dir)
	return err == nil
}

// Toplevel returns the git common worktree root for dir.
func Toplevel(dir string) (string, error) {
	out, err := git(dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", ErrNotRepo
	}
	top := strings.TrimSpace(out)
	if top == "" {
		return "", ErrNotRepo
	}
	if isSensitiveRoot(top) {
		// A git worktree rooted at $HOME or a filesystem root (usually a stray
		// `git init`) would make `git add -A` stage the entire tree — gigabytes
		// of caches and all — which hangs the REPL at checkpoint time. Treat it
		// as not-a-repo so callers fall back to a shadow snapshot scoped to the
		// working directory (with the heavy-tree excludes), or skip it entirely
		// for a bare $HOME.
		return "", ErrNotRepo
	}
	if _, err := git(top, nil, "rev-parse", "--verify", "HEAD"); err != nil {
		return "", ErrNotRepo
	}
	return top, nil
}

// isSensitiveRoot reports whether top is a directory cubcoder must never
// snapshot wholesale: the user's home directory or a filesystem root.
func isSensitiveRoot(top string) bool {
	clean := filepath.Clean(top)
	if clean == filepath.Dir(clean) { // filesystem root ("/", "C:\")
		return true
	}
	if home, err := os.UserHomeDir(); err == nil && clean == filepath.Clean(home) {
		return true
	}
	return false
}

// CanCheckpoint reports whether dir can be snapshotted — either it is a git
// worktree, or it is a plain existing directory we can shadow (F13).
func CanCheckpoint(dir string) bool {
	if IsRepo(dir) {
		return true
	}
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

// repoContext resolves how to run git for dir: for a real worktree it returns
// the toplevel and no extra env; for a plain directory it returns a private
// shadow repo (GIT_DIR under ~/.cubcoder/checkpoints, work-tree = dir) so /undo
// works outside git too (F13). baseEnv must be passed to every git call.
func repoContext(dir string) (top string, baseEnv []string, err error) {
	if t, err := Toplevel(dir); err == nil {
		return t, nil, nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, err
	}
	gitDir, err := ensureShadow(abs)
	if err != nil {
		return "", nil, err
	}
	return abs, []string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + abs}, nil
}

// shadowHeavyExcludes keeps a shadow snapshot sane in a plain directory that has
// no .gitignore: heavy build/cache/vendor trees are skipped.
const shadowHeavyExcludes = `node_modules/
.venv/
venv/
__pycache__/
target/
build/
dist/
.cache/
.next/
.gradle/
vendor/
*.log
`

// shadowMaxFileSize is the per-file size cap for a shadow snapshot. A plain
// directory can hold huge files (ISOs, videos, datasets) that have nothing to
// do with editing; hashing them into a snapshot each turn stalls the REPL.
// Files larger than this are excluded. Overridable with
// CUBCODER_CHECKPOINT_MAXFILE (whole megabytes); 0 disables the cap.
func shadowMaxFileSize() int64 {
	if v := os.Getenv("CUBCODER_CHECKPOINT_MAXFILE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return int64(n) << 20
		}
	}
	return 50 << 20 // 50 MB
}

// isHeavyDir matches the directory names in shadowHeavyExcludes so the size
// scan can prune them instead of descending into gigabytes of cache.
func isHeavyDir(name string) bool {
	switch name {
	case "node_modules", ".venv", "venv", "__pycache__", "target",
		"build", "dist", ".cache", ".next", ".gradle", "vendor":
		return true
	}
	return false
}

// escapeExclude turns a worktree-relative path into an anchored gitignore
// pattern, escaping the glob metacharacters so an odd filename stays literal.
// The leading "/" also keeps a name beginning with '#' or '!' from being read
// as a comment or negation.
func escapeExclude(rel string) string {
	r := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)
	return "/" + r.Replace(filepath.ToSlash(rel))
}

// writeShadowExclude writes the shadow repo's info/exclude: the heavy-tree
// defaults plus an entry for every file over the size cap, so `git add -A`
// never tries to hash a giant file. It is refreshed on every snapshot because
// a large file can appear at any time. Scan errors are swallowed — a missing
// exclude only means a slower snapshot, never a broken one.
func writeShadowExclude(gitDir, workTree string) {
	var b strings.Builder
	b.WriteString(shadowHeavyExcludes)
	if cap := shadowMaxFileSize(); cap > 0 {
		_ = filepath.WalkDir(workTree, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if d != nil && d.IsDir() {
					return filepath.SkipDir // unreadable dir: skip, don't abort
				}
				return nil
			}
			if d.IsDir() {
				if path == workTree {
					return nil
				}
				if n := d.Name(); n == ".git" || isHeavyDir(n) {
					return filepath.SkipDir
				}
				return nil
			}
			if info, err := d.Info(); err == nil && info.Mode().IsRegular() && info.Size() > cap {
				if rel, err := filepath.Rel(workTree, path); err == nil {
					b.WriteString(escapeExclude(rel))
					b.WriteByte('\n')
				}
			}
			return nil
		})
	}
	infoDir := filepath.Join(gitDir, "info")
	_ = os.MkdirAll(infoDir, 0o755)
	_ = os.WriteFile(filepath.Join(infoDir, "exclude"), []byte(b.String()), 0o644)
}

// ensureShadow returns (creating if needed) the shadow GIT_DIR for abs, with a
// baseline empty commit so HEAD exists and a default exclude for heavy trees.
func ensureShadow(abs string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	gitDir := filepath.Join(home, ".cubcoder", "checkpoints", hashPath(abs))
	env := []string{"GIT_DIR=" + gitDir, "GIT_WORK_TREE=" + abs}
	if _, err := git(abs, env, "rev-parse", "--verify", "HEAD"); err == nil {
		writeShadowExclude(gitDir, abs) // refresh: a big file may have appeared since
		return gitDir, nil              // already initialized
	}
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		return "", err
	}
	if _, err := git(abs, env, "init", "-q"); err != nil {
		return "", fmt.Errorf("shadow init: %w", err)
	}
	writeShadowExclude(gitDir, abs)
	// A root commit of the empty index gives HEAD a baseline to parent on.
	if _, err := git(abs, env, "commit", "--allow-empty", "-m", "cubcoder baseline"); err != nil {
		return "", fmt.Errorf("shadow baseline: %w", err)
	}
	return gitDir, nil
}

func hashPath(abs string) string {
	sum := sha256.Sum256([]byte(abs))
	return hex.EncodeToString(sum[:8])
}

// Take writes a snapshot of dir's worktree (tracked + untracked, gitignored
// files skipped) and stores it at ref. The user's index and worktree are left
// as they were. Outside a git repo it snapshots into a shadow repo (F13).
func Take(dir, ref, message string) (Snap, error) {
	top, baseEnv, err := repoContext(dir)
	if err != nil {
		return Snap{}, err
	}
	head, err := git(top, baseEnv, "rev-parse", "HEAD")
	if err != nil {
		return Snap{}, ErrNotRepo
	}
	head = strings.TrimSpace(head)
	branch, _ := git(top, baseEnv, "rev-parse", "--abbrev-ref", "HEAD")
	branch = strings.TrimSpace(branch)

	tmp, err := os.CreateTemp("", "cubcoder-idx-")
	if err != nil {
		return Snap{}, err
	}
	idx := tmp.Name()
	tmp.Close()
	os.Remove(idx) // git writes a real index; an empty file is not one
	defer os.Remove(idx)

	idxEnv := append(append([]string{}, baseEnv...), "GIT_INDEX_FILE="+idx)
	if _, err := git(top, idxEnv, "read-tree", "HEAD"); err != nil {
		return Snap{}, fmt.Errorf("read-tree: %w", err)
	}
	if _, err := git(top, idxEnv, "add", "-A"); err != nil {
		return Snap{}, fmt.Errorf("git add: %w", err)
	}
	tree, err := git(top, idxEnv, "write-tree")
	if err != nil {
		return Snap{}, fmt.Errorf("write-tree: %w", err)
	}
	tree = strings.TrimSpace(tree)
	if message == "" {
		message = "cubcoder checkpoint"
	}
	commit, err := git(top, idxEnv, "commit-tree", tree, "-p", head, "-m", message)
	if err != nil {
		return Snap{}, fmt.Errorf("commit-tree: %w", err)
	}
	commit = strings.TrimSpace(commit)
	if _, err := git(top, baseEnv, "update-ref", ref, commit); err != nil {
		return Snap{}, fmt.Errorf("update-ref: %w", err)
	}
	return Snap{Head: head, Commit: commit, Branch: branch, Repo: top}, nil
}

// Restore resets dir to the snapshot: HEAD moves back to head, the worktree
// matches commit (including files that were untracked at snapshot time), and
// files created after the snapshot are removed. Gitignored files are left
// alone. Refuses if a merge is in progress.
func Restore(dir, head, commit string) error {
	top, baseEnv, err := repoContext(dir)
	if err != nil {
		return err
	}
	if _, err := git(top, baseEnv, "rev-parse", "-q", "--verify", "MERGE_HEAD"); err == nil {
		return fmt.Errorf("a merge is in progress; finish or abort it before restoring")
	}
	if _, err := git(top, baseEnv, "cat-file", "-e", head+"^{commit}"); err != nil {
		return fmt.Errorf("checkpoint HEAD %s is missing from git", short(head))
	}
	if _, err := git(top, baseEnv, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return fmt.Errorf("checkpoint snapshot %s is missing from git (gc?)", short(commit))
	}

	if _, err := git(top, baseEnv, "reset", "--hard", "-q", head); err != nil {
		return fmt.Errorf("git reset --hard: %w", err)
	}
	// read-tree --reset -u matches the worktree to the snapshot, including
	// deletions and an empty tree (checkout <commit> -- . fails on those).
	if _, err := git(top, baseEnv, "read-tree", "--reset", "-u", commit); err != nil {
		return fmt.Errorf("git read-tree snapshot: %w", err)
	}
	if _, err := git(top, baseEnv, "reset", "-q", head); err != nil {
		return fmt.Errorf("git reset: %w", err)
	}

	keepList, err := listed(top, baseEnv, "ls-tree", "-r", "--name-only", commit)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, f := range keepList {
		keep[f] = true
	}
	untracked, err := listed(top, baseEnv, "ls-files", "-o", "--exclude-standard")
	if err != nil {
		return err
	}
	for _, f := range untracked {
		if !keep[f] {
			os.RemoveAll(filepath.Join(top, f))
		}
	}
	return nil
}

// ListRefs returns every checkpoint ref in the repo, newest commit first.
func ListRefs(dir string) []string {
	top, baseEnv, err := repoContext(dir)
	if err != nil {
		return nil
	}
	out, err := git(top, baseEnv, "for-each-ref", "--sort=-committerdate", "--format=%(refname)", "refs/cubcoder/cp")
	if err != nil {
		return nil
	}
	var refs []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			refs = append(refs, line)
		}
	}
	return refs
}

// PruneRefs deletes checkpoint refs whose last commit is older than maxAge and
// returns the refs removed. Housekeeping: errors are swallowed and the repo is
// left as-is. A non-positive maxAge prunes nothing.
func PruneRefs(dir string, maxAge time.Duration) []string {
	if maxAge <= 0 {
		return nil
	}
	top, err := Toplevel(dir)
	if err != nil {
		return nil
	}
	out, err := git(top, nil, "for-each-ref", "--format=%(refname) %(committerdate:unix)", "refs/cubcoder/cp")
	if err != nil {
		return nil
	}
	cutoff := time.Now().Add(-maxAge).Unix()
	var removed []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		ts, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		if ts < cutoff {
			if _, err := git(top, nil, "update-ref", "-d", fields[0]); err == nil {
				removed = append(removed, fields[0])
			}
		}
	}
	return removed
}

// DeleteRef drops a checkpoint ref. Missing refs are ignored. It uses the same
// context Take did, so it also prunes refs in a shadow repo (F13).
func DeleteRef(dir, ref string) {
	top, baseEnv, err := repoContext(dir)
	if err != nil {
		return
	}
	_, _ = git(top, baseEnv, "update-ref", "-d", ref)
}

func listed(dir string, env []string, args ...string) ([]string, error) {
	out, err := git(dir, env, args...)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			names = append(names, line)
		}
	}
	return names, nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// gitTimeout bounds every checkpoint git call so a pathological repo (for
// example a stray worktree rooted at $HOME with gigabytes of untracked cache)
// can never hang the REPL. Overridable with CUBCODER_CHECKPOINT_TIMEOUT
// (whole seconds); 0 or unset uses the default.
func gitTimeout() time.Duration {
	if v := os.Getenv("CUBCODER_CHECKPOINT_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return 20 * time.Second
}

func git(dir string, extra []string, args ...string) (string, error) {
	timeout := gitTimeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv(extra)
	cmd.WaitDelay = 2 * time.Second // force-kill if git ignores the cancel
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := stdout.String()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return out, fmt.Errorf("git %s timed out after %s", strings.Join(args, " "), timeout)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(out)
		}
		if msg == "" {
			msg = err.Error()
		}
		return out, errors.New(msg)
	}
	return out, nil
}

func gitEnv(extra []string) []string {
	override := map[string]string{
		"PAGER":               "cat",
		"GIT_PAGER":           "cat",
		"GIT_AUTHOR_NAME":     "cubcoder",
		"GIT_AUTHOR_EMAIL":    "cubcoder@local",
		"GIT_COMMITTER_NAME":  "cubcoder",
		"GIT_COMMITTER_EMAIL": "cubcoder@local",
		"GIT_CONFIG_COUNT":    "1",
		"GIT_CONFIG_KEY_0":    "commit.gpgsign",
		"GIT_CONFIG_VALUE_0":  "false",
	}
	for _, e := range extra {
		k, v, _ := strings.Cut(e, "=")
		override[k] = v
	}
	env := os.Environ()
	out := make([]string, 0, len(env)+len(override))
	for _, e := range env {
		key, _, ok := strings.Cut(e, "=")
		if !ok {
			out = append(out, e)
			continue
		}
		if _, skip := override[key]; skip {
			continue
		}
		out = append(out, e)
	}
	for k, v := range override {
		out = append(out, k+"="+v)
	}
	return out
}
