// cubcoder — a local coding agent that drives the CubCloud local model (via
// the LiteLLM gateway) with a Claude-Code-style tool loop. Single static
// binary; ships on client VMs. MVP: local model only.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cubcoder/internal/agent"
	"cubcoder/internal/banner"
	"cubcoder/internal/checkpoint"
	"cubcoder/internal/config"
	"cubcoder/internal/hooks"
	"cubcoder/internal/mcp"
	"cubcoder/internal/notify"
	"cubcoder/internal/orchestrator"
	"cubcoder/internal/provider"
	"cubcoder/internal/sandbox"
	"cubcoder/internal/session"
	"cubcoder/internal/tools"
	"cubcoder/internal/usage"
)

// spinner is an in-place progress indicator. Start/Stop are called from a
// single goroutine (the agent loop), so they need no locking between them; the
// only concurrency is the ticker goroutine, which Stop joins before returning.
type spinner struct {
	enabled bool
	stop    chan struct{}
	done    chan struct{}
	// workers, if set, is polled each frame so background agent last-lines
	// ride the thinking/running line instead of being invisible until /agents.
	workers func() []orchestrator.Snapshot
}

func (s *spinner) Start(label string) {
	s.Stop() // clear any previous
	s.stop = make(chan struct{})
	s.done = make(chan struct{})
	if !s.enabled {
		// No terminal to animate: emit a slow heartbeat to stderr so a script or
		// log can tell a long model call from a hang (CC-14).
		go s.heartbeat(label)
		return
	}
	go func() {
		// ASCII frames only: braille spinners render as identical tofu boxes on
		// fonts without U+28xx coverage (e.g. DejaVu Sans Mono, Konsole's
		// default), which reads as a frozen solid block.
		frames := `|/-\`
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		start := time.Now()
		// Elapsed time distinguishes "slow but alive" from "hung" while waiting
		// on the model; it resets per wait, not per turn. Frame and counter stay
		// at normal intensity — dim can be near-invisible on dark schemes, and
		// this line is the only liveness signal.
		draw := func(i int) {
			line := fmt.Sprintf("%c %s%s…%s %s", frames[i%len(frames)], dim, label, reset, time.Since(start).Round(time.Second))
			if s.workers != nil {
				if extra := workerSpinnerSuffix(s.workers(), termWidth(os.Stdout.Fd())); extra != "" {
					line += dim + extra + reset
				}
			}
			fmt.Printf("\r\033[K%s", line)
		}
		draw(0) // show immediately; a blank first 100ms looks like a hang
		for i := 1; ; i++ {
			select {
			case <-s.stop:
				fmt.Print("\r\033[K") // clear the line
				close(s.done)
				return
			case <-t.C:
				draw(i)
			}
		}
	}()
}

func (s *spinner) Stop() {
	if s.stop == nil {
		return
	}
	close(s.stop)
	<-s.done
	s.stop = nil
}

// heartbeat is the non-interactive liveness signal. Every 30s it prints the
// current label and elapsed time to stderr (separate from captured stdout), so
// a piped or CI run can distinguish "waiting on the model" from "hung" (CC-14).
func (s *spinner) heartbeat(label string) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	start := time.Now()
	for {
		select {
		case <-s.stop:
			close(s.done)
			return
		case <-t.C:
			fmt.Fprintf(os.Stderr, "%s… %s (%s)%s\n", dim, label, time.Since(start).Round(time.Second), reset)
		}
	}
}

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

const (
	dim       = "\033[2m"
	cyan      = "\033[36m"
	green     = "\033[32m"
	red       = "\033[31m"
	yellow    = "\033[33m"
	reset     = "\033[0m"
	bold      = "\033[1m"
	italic    = "\033[3m"
	underline = "\033[4m"
)

func main() {
	// Subcommands handled before flag parsing. login and config write the
	// persistent config file (~/.cubcoder/config.json) so the API key survives
	// reboots and new shells, instead of living in a session-only env var that
	// `export` clears on logout.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "login", "--login", "-login":
			if err := runLogin(); err != nil {
				fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
				os.Exit(1)
			}
			return
		case "config":
			if err := runConfig(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
				os.Exit(1)
			}
			return
		case "sessions":
			if err := printSessions(""); err != nil {
				fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
				os.Exit(1)
			}
			return
		case "clean":
			if err := runClean(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
				os.Exit(1)
			}
			return
		case "hooks":
			if err := runHooksCmd(os.Args[2:]); err != nil {
				fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
				os.Exit(1)
			}
			return
		}
	}

	var (
		url         = flag.String("url", "", "LiteLLM/OpenAI-compatible base URL (env CUBCODER_API_URL)")
		key         = flag.String("key", "", "API key (env CUBCODER_API_KEY)")
		model       = flag.String("model", "", "model name (env CUBCODER_MODEL); a claude-* name uses the Claude backend")
		anthKey     = flag.String("anthropic-key", "", "Anthropic API key (env CUBCODER_ANTHROPIC_KEY)")
		profile     = flag.String("profile", "", "start with a saved profile's endpoint/model/key (manage with /profile in the REPL)")
		maxTokens   = flag.Int("max-tokens", 0, "output token cap per turn (env CUBCODER_MAX_TOKENS; default 32768)")
		ctxLimit    = flag.Int("context-limit", 0, "total context window; caps output to fit (env CUBCODER_CONTEXT_LIMIT; default per backend)")
		maxIters    = flag.Int("max-iters", 0, "max tool-loop iterations per request (env CUBCODER_MAX_ITERS; default 150)")
		cmdTimeout  = flag.Int("command-timeout", 0, "default run_command timeout in seconds (env CUBCODER_COMMAND_TIMEOUT; default 120)")
		yes         = flag.Bool("yes", false, "auto-approve file writes and commands (no prompts)")
		noThinking  = flag.Bool("no-thinking", false, "disable model reasoning/thinking — faster, fewer tokens (env CUBCODER_NO_THINKING; toggle in the REPL with /think)")
		shellName   = flag.String("shell", "", "Windows shell for run_command: bash (Git Bash), cmd, or pwsh (env CUBCODER_SHELL; default auto — Git Bash if present, else cmd). No effect on Unix.")
		label       = flag.String("label", "", "label this window: set the terminal title (also /label in the REPL)")
		contFlag    = flag.Bool("continue", false, "resume the most recent session started in this directory")
		resumeID    = flag.String("resume", "", "resume a saved session by id (or unique prefix; see `cubcoder sessions`)")
		noSave      = flag.Bool("no-save", false, "don't save this session to ~/.cubcoder/sessions (env CUBCODER_NO_SAVE=1)")
		eventsFlag  = flag.String("events", "", "stream lifecycle events as NDJSON: \"json\" (to stderr) or a file path (F1)")
		outputFlag  = flag.String("output", "", "one-shot output format: \"json\" prints a single result object to stdout (F5)")
		sandboxFlag = flag.Bool("sandbox", false, "confine writes to the project, worktrees, cubcoder state and build caches (Linux/Landlock); commands can't write elsewhere (env CUBCODER_SANDBOX=1) (F7)")
		maxTime     = flag.Duration("max-time", 0, "stop the whole run after this wall-clock duration (e.g. 10m); 0 = no limit (F9)")
		maxTotTok   = flag.Int("max-total-tokens", 0, "stop the whole run after this many total tokens (input+output, workers included); 0 = no limit (F9)")
		maxIdle     = flag.Duration("max-idle", 0, "stop the run if no tool runs for this long (a stall), e.g. 8m; 0 = no limit (F9)")
		interactive = flag.Bool("i", false, "run the prompt, then stay in the REPL in the same session instead of exiting (F10)")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	var attachPaths stringList
	flag.Var(&attachPaths, "attach", "attach a document (text, PDF, or image) to the first prompt; repeatable (also /attach in the REPL)")
	var allowPaths stringList
	flag.Var(&allowPaths, "allow-path", "extend the workspace: a directory the agent may read/write without prompting; repeatable")
	var protectPaths stringList
	flag.Var(&protectPaths, "protect", "glob the write tools refuse to modify (locked tests, generated files); repeatable. Adds to config protected_paths")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, `cubcoder — local coding agent

usage:
  cubcoder [flags] [prompt]      start a session (or run a one-shot prompt)
  cubcoder login                 set the API key and model, saved across reboots
  cubcoder config set <k> <v>    set one config field
  cubcoder config show           print the saved config (keys masked)
  cubcoder config path           print the config file location
  cubcoder sessions              list saved sessions (resume with -continue or -resume <id>)

flags:
`)
		flag.PrintDefaults()
	}
	flag.Parse()

	if *showVersion {
		fmt.Println("cubcoder", version)
		return
	}

	// -i runs the initial prompt and then stays in the REPL, so it is an
	// interactive session, not a one-shot (F10). -output json implies a one-shot.
	oneShotArgs := len(flag.Args()) > 0 && !*interactive
	outputJSON = oneShotArgs && *outputFlag == "json"

	// When no -profile is given, restore the one last used in the REPL so the
	// session reopens on the backend the user last chose. An explicit -profile
	// always wins; a stale saved name (profile since deleted) is ignored silently.
	fileCfg, _ := config.LoadFile()
	profileName, restoredLast := resolveProfile(*profile, fileCfg)
	cfg := config.Load(*url, *key, *model, *anthKey, profileName, *maxTokens, *ctxLimit, *maxIters, *cmdTimeout, *yes, *noThinking)
	// Track the active profile for /status and /profile; warn (but continue on
	// defaults) if one was named at launch that the config file doesn't define.
	activeProfile := ""
	if profileName != "" {
		if config.HasProfile(profileName) {
			activeProfile = profileName
			if restoredLast {
				fmt.Fprintf(os.Stderr, "%susing profile %q (last used; -profile overrides, /profile switches)%s\n", dim, profileName, reset)
			}
		} else {
			// Only an explicit flag warns; restoredLast is already guarded to exist.
			fmt.Fprintf(os.Stderr, "%swarning: no profile %q — using defaults (/profile save %s to create it)%s\n", red, profileName, profileName, reset)
		}
	}
	tools.SetSearchURL(cfg.SearchURL) // empty keeps the built-in default
	// Before any registry is built: the run_command description quotes the default.
	tools.SetCommandTimeout(time.Duration(cfg.CommandTimeout) * time.Second)
	// Windows shell selection (no effect on Unix): flag, then env, else auto.
	shellChoice := *shellName
	if shellChoice == "" {
		shellChoice = os.Getenv("CUBCODER_SHELL")
	}
	tools.SetShell(shellChoice)
	// Write-protected globs: config protected_paths plus any -protect flags.
	if fc, err := config.LoadFile(); err == nil {
		tools.SetProtectedPaths(append(append([]string{}, fc.ProtectedPaths...), protectPaths...))
	} else {
		tools.SetProtectedPaths(protectPaths)
	}
	// Secret paths the read/write tools refuse outright: cubcoder's own config
	// (API keys) and session transcripts. Independent of the workspace, so
	// launching in $HOME cannot expose them (CC-11). The config and session code
	// reaches these directly, not through the tools, so profiles still work.
	tools.SetSecretPaths(cubcoderSecretPaths())
	// Backstop: scrub the live keys from any session before it is written, in
	// case one reaches the transcript by another route (an env dump, an error
	// body). The closure reads cfg live, so it tracks /login and /profile.
	session.SecretsFunc = func() []string { return []string{cfg.APIKey, cfg.AnthropicKey} }

	// Window label: the terminal title is the highest, most persistent spot we
	// can put text — it survives scrollback and shows in the window manager.
	title := &windowTitle{enabled: isTerminal(os.Stdout)}
	defer title.Clear()
	if *label != "" {
		title.Set(*label)
	}

	p, err := buildProvider(cfg, cfg.Model)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
		os.Exit(1)
	}
	if cfg.APIKey == "" && !strings.HasPrefix(strings.ToLower(cfg.Model), "claude") {
		fmt.Fprintln(os.Stderr, dim+"warning: no LiteLLM key set (use -key or CUBCODER_API_KEY)"+reset)
	}

	// Orchestrator: the lead agent (this process) can delegate subtasks to
	// background worker agents, each in its own git worktree. A worker is a
	// plain agent rooted at its worktree, auto-approving (it can't prompt), with
	// its own provider; the coordinator attaches logging hooks.
	cwd, _ := os.Getwd()
	// A -yes run auto-approves every write and command, so starting it in $HOME
	// or at a filesystem root — where the workspace would swallow the user's
	// whole account — is refused (CC-11). cd into the project, or drop -yes to
	// approve interactively.
	if cfg.AutoApprove {
		if home, err := os.UserHomeDir(); err == nil && sameDir(cwd, home) {
			fmt.Fprintf(os.Stderr, "%serror: -yes refuses to run in your home directory (%s); cd into a project first, or drop -yes%s\n", red, cwd, reset)
			os.Exit(1)
		}
		if filepath.Dir(cwd) == cwd {
			fmt.Fprintf(os.Stderr, "%serror: -yes refuses to run at a filesystem root (%s); cd into a project first, or drop -yes%s\n", red, cwd, reset)
			os.Exit(1)
		}
	}
	// Startup housekeeping: drop checkpoint refs older than the retention window
	// so refs/cubcoder/ can't accumulate across sessions (CC-9). Best-effort and
	// silent; `cubcoder clean` does the fuller worktree/branch sweep.
	if checkpoint.IsRepo(cwd) {
		checkpoint.PruneRefs(cwd, 14*24*time.Hour)
	}

	// AGENTS.md guidance from the user level and the whole repo tree down to cwd
	// rides the system prompt, so it survives /reset and compaction (F11). Workers
	// collect it from their own worktree (a tracked AGENTS.md is checked out there)
	// plus the user-level file.
	agentsSources, agentsBlock := agent.ProjectInstructionsTree(cwd)
	skillsBlock, skillsDir := agent.SkillsBlock() // native skills for the lead (F11)
	makeWorker := func(worktree string, writePaths []string) (*agent.Agent, error) {
		wp, err := buildProvider(cfg, cfg.Model)
		if err != nil {
			return nil, err
		}
		_, wBlock := agent.ProjectInstructionsTree(worktree)
		w := agent.NewWithSystem(wp, tools.NewWorker(worktree, writePaths), agent.SystemPrompt+wBlock+envBlock(worktree))
		if cfg.MaxIters > 0 {
			w.MaxIters = cfg.MaxIters
		}
		w.Confirm = func(string, string) bool { return true }
		return w, nil
	}
	coord := orchestrator.New(cwd, makeWorker)
	coord.CommitAuthor = cfg.WorkerCommitAuthor // CC-10: mark worker commits as AI-written
	coord.OnProgress = (&liveStatus{enabled: isTerminal(os.Stdout)}).render

	// The lead runs commands interactively when attached to a terminal, so a
	// command that prompts (sudo, ssh) can read the user's input. Off a tty
	// (piped stdin, output redirected) commands stay captured and
	// non-interactive. Worker agents are never interactive — they run
	// concurrently and must not touch the terminal.
	// The workspace boundary the lead may touch without asking: the git root
	// (so a run started in a subfolder still covers the whole repo) or the
	// start folder when it isn't a repo, plus any -allow-path directories.
	// Access outside it is gated by the registry's Guard — prompted when
	// interactive, denied with a hint in a one-shot run. This is what keeps a
	// -yes run from writing or deleting outside the project (CC-5).
	workspace := []string{cwd}
	if top, err := checkpoint.Toplevel(cwd); err == nil {
		workspace = append(workspace, top)
	}
	workspace = append(workspace, allowPaths...)

	// The skills dir is read-only reachable so the model can read a SKILL.md it
	// matches, without it being writable (F11).
	var readRoots []string
	if skillsBlock != "" && skillsDir != "" {
		readRoots = []string{skillsDir}
	}
	var leadTools *tools.Registry
	var con *tools.Console // non-nil only for the interactive lead session
	if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		con = &tools.Console{Out: os.Stdout}
		leadTools = tools.NewGuarded(workspace, readRoots, con)
	} else {
		leadTools = tools.NewGuarded(workspace, readRoots, nil)
	}
	for _, t := range orchestrator.Tools(coord) {
		leadTools.Register(t)
	}
	ag := agent.NewWithSystem(p, leadTools, orchestrator.LeadSystemPrompt+agent.GuardrailRules+agentsBlock+skillsBlock+envBlock(cwd))
	if cfg.MaxIters > 0 {
		ag.MaxIters = cfg.MaxIters
	}
	// Background jobs (F6): deliver exit notes before each request, remind at turn
	// end about running ones, and kill survivors on exit (via endSession).
	leadJobs = leadTools.Jobs()
	ag.PendingNotes = leadJobs.Drain
	ag.RunningJobsNote = leadJobs.RunningNote

	// Run limits (F9): a watchdog caps total time and stalls; tokens are checked
	// inline as usage arrives. Cancels the current turn when any limit trips.
	limits = newLimiter(runLimits{maxTime: *maxTime, maxTokens: *maxTotTok, maxIdle: *maxIdle}, cancelCurrentTurn)
	ag.OnActivity = limits.activity
	if limits.lim.enabled() {
		go limits.watch()
	}

	// MCP servers (F14): spawn each configured stdio server and add its tools to
	// the lead's tool list. A server that fails to start is warned and skipped.
	if fc, err := config.LoadFile(); err == nil {
		for name, sc := range fc.MCPServers {
			cl, err := mcp.Start(name, sc)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%swarning: mcp %s: %v%s\n", yellow, name, err, reset)
				continue
			}
			mcpClients = append(mcpClients, cl)
			mtools, err := cl.Tools(context.Background())
			if err != nil {
				fmt.Fprintf(os.Stderr, "%swarning: mcp %s: %v%s\n", yellow, name, err, reset)
				continue
			}
			for _, t := range mtools {
				leadTools.Register(t)
			}
			if !outputJSON {
				fmt.Printf("%smcp %s: %d tool(s)%s\n", dim, name, len(mtools), reset)
			}
		}
	}
	ag.Spinner = &spinner{
		enabled: isTerminal(os.Stdout),
		workers: coord.List,
	}
	stdin := &lineReader{in: bufio.NewReader(os.Stdin), history: loadHistory()}

	// takeTerminal hands the terminal to a prompt reached from inside a running
	// tool. It pauses the Esc watcher (returning the stashed type-ahead to inject)
	// AND stops the live "running …" spinner, whose 100ms \r redraw would
	// otherwise overwrite the prompt line and make it look like a hang. The
	// per-call Confirm prompt does not need this: it runs before the tool's
	// spinner starts. These do (AskAccess, AskChoice, the sudo-password Ask,
	// SuspendInput), because they fire mid-tool.Run with the spinner up.
	takeTerminal := func() []byte {
		if ag.Spinner != nil {
			ag.Spinner.Stop() // restarted by the agent's next spin(); fine to leave off
		}
		return activeEsc.Pause()
	}

	// Let interactive commands ask the user a yes/no question through the
	// REPL's reader — used to offer remembering a typed sudo password for the
	// session (see the sudo watch in internal/tools).
	if con != nil {
		con.Ask = func(q string) bool {
			stdin.inject(takeTerminal()) // the prompt owns the terminal now
			defer activeEsc.Resume()
			line, _ := stdin.ReadLine(fmt.Sprintf("%s%s [y/N] %s", green, q, reset))
			s := strings.ToLower(strings.TrimSpace(line))
			return s == "y" || s == "yes"
		}
		// Interactive commands (sudo, ssh) pump /dev/tty into the child; the
		// Esc watcher must not race them for keystrokes.
		con.SuspendInput = func() func() {
			stdin.inject(takeTerminal())
			return func() { activeEsc.Resume() }
		}
		// While a command owns the terminal the Esc watcher is paused, so the
		// command's input pump detects the bare Esc itself and cancels the turn
		// through here.
		con.Interrupt = func() {
			if activeCancel != nil {
				activeCancel()
			}
		}
		// Workspace-boundary grant. Distinct from the per-call allow prompt: it
		// asks whether the agent may reach a path outside the workspace at all,
		// for read or write, and the answer is cached for the session. Neither
		// -yes nor "a=always" silences it.
		con.AskAccess = func(verb, path string) tools.Grant {
			stdin.inject(takeTerminal()) // the prompt owns the terminal now
			defer activeEsc.Resume()
			fmt.Printf("%scubcoder wants %s access outside the workspace:%s\n  %s\n",
				yellow, strings.ToUpper(verb), reset, path)
			line, err := stdin.ReadLine(fmt.Sprintf("%sgrant %s access? [y=once, d=this dir, N=deny] %s", green, verb, reset))
			if errors.Is(err, errEsc) {
				if activeCancel != nil {
					activeCancel()
				}
				return tools.GrantNone
			}
			switch strings.ToLower(strings.TrimSpace(line)) {
			case "y", "yes", "o", "once":
				return tools.GrantOnce
			case "d", "dir":
				return tools.GrantDir
			default:
				return tools.GrantNone
			}
		}
		// ask_user: a numbered multiple-choice prompt in the interactive REPL
		// (F4). Nil in one-shot (set below), so ask_user there pauses the run.
		con.AskChoice = func(question string, options []string) int {
			events.Emit(hooks.Question, "", map[string]any{"question": question}) // F1
			notifier.Notify("waiting for your answer")                            // F3
			stdin.inject(takeTerminal())
			defer activeEsc.Resume()
			fmt.Printf("\n%s%s%s\n", yellow, question, reset)
			for i, o := range options {
				fmt.Printf("  %d. %s\n", i+1, o)
			}
			line, err := stdin.ReadLine(fmt.Sprintf("%schoose 1-%d: %s", green, len(options), reset))
			if errors.Is(err, errEsc) {
				if activeCancel != nil {
					activeCancel()
				}
				return -1
			}
			s := strings.TrimSpace(line)
			if n, e := strconv.Atoi(s); e == nil && n >= 1 && n <= len(options) {
				return n - 1
			}
			for i, o := range options { // also accept the exact option text
				if strings.EqualFold(s, o) {
					return i
				}
			}
			return -1
		}
	}

	ui := &turnUI{md: newMDRenderer(isTerminal(os.Stdout))}
	ag.OnText = ui.onText
	ag.OnReason = ui.onReason
	ag.OnToolCall = ui.onToolCall
	ag.OnToolResult = ui.onToolResult
	ag.Confirm = func(name, args string) bool {
		if cfg.AutoApprove {
			return true
		}
		events.Emit(hooks.PermissionRequest, "", map[string]any{"tool": name}) // F1
		notifier.Notify("waiting for approval: " + name)                       // F3
		stdin.inject(activeEsc.Pause())                                        // the prompt owns the terminal now
		defer activeEsc.Resume()
		fmt.Print(preview(name, args))
		line, err := stdin.ReadLine(fmt.Sprintf("%sallow %s? [y/N, a=always] %s", green, name, reset))
		// Esc at the approval prompt denies AND interrupts the turn — a plain
		// "n" tells the model no and lets it try something else; Esc means stop.
		if errors.Is(err, errEsc) {
			if activeCancel != nil {
				activeCancel()
			}
			return false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "a", "always":
			cfg.AutoApprove = true // stop asking for the rest of the session
			fmt.Println(dim + "(auto-approve on — /auto off to re-enable prompts)" + reset)
			return true
		case "y", "yes":
			return true
		default:
			return false
		}
	}

	// On an interactive, truecolor-capable terminal, show the CyberBear splash
	// once at startup (it carries the name and version). Off a tty, in one-shot
	// mode, or on a bare console that can't render the art, keep a single plain
	// line so piped/redirected output and limited terminals stay clean.
	if outputJSON {
		// JSON output mode: keep stdout clean for the single result object.
	} else if len(flag.Args()) == 0 && isTerminal(os.Stdout) && banner.Supported() {
		fmt.Println(banner.Splash("cubcoder", version))
		fmt.Printf("%s%s (%s)%s\n", dim, p.Name(), cfg.BaseURL, reset)
	} else {
		fmt.Printf("%scubcoder %s%s  %s%s (%s)%s\n", cyan, version, reset, dim, p.Name(), cfg.BaseURL, reset)
	}
	if len(agentsSources) > 0 && !outputJSON {
		fmt.Printf("%sproject instructions loaded from %s%s\n", dim, strings.Join(agentsSources, ", "), reset)
	}
	if !outputJSON {
		preflight(p)
	}

	// Session persistence: every completed turn is written to
	// ~/.cubcoder/sessions/<id>.json so the conversation survives exit and can
	// be picked up with -continue / -resume. Worker logs, the plan, and git
	// checkpoint metadata ride the session too; worker work lives on its
	// branches, file rewind uses the git refs under refs/cubcoder/cp/.
	saving := !*noSave && os.Getenv("CUBCODER_NO_SAVE") == ""
	sess := session.New(cwd, cfg.Model)
	if *contFlag || *resumeID != "" {
		var loaded *session.Session
		if *resumeID != "" {
			loaded, err = session.Load(*resumeID)
		} else {
			loaded, err = session.Latest(cwd)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
			os.Exit(1)
		}
		ag.Restore(loaded.Messages)
		ag.SetTodos(loaded.Todos)
		sess = loaded
		if n := coord.Restore(loaded.Workers); n > 0 {
			fmt.Printf("%srestored %d worker log(s) — /agents to list, /agent <id> for a log%s\n", dim, n, reset)
		}
		if loaded.Cwd != cwd {
			fmt.Fprintf(os.Stderr, "%swarning: session %s was recorded in %s; relative paths in it may not match this directory%s\n", yellow, loaded.ID, loaded.Cwd, reset)
		}
		fmt.Printf("%sresumed session %s — %s (%d messages, last active %s)%s\n", dim, loaded.ID, loaded.Title, len(loaded.Messages)-1, ago(loaded.Updated), reset)
	}
	// Lifecycle events (F1): fire configured hooks and, with -events, an NDJSON
	// stream. Set up once the session id exists so every event can carry it.
	{
		fcHooks, _ := config.LoadFile()
		var eventsOut io.Writer
		switch *eventsFlag {
		case "":
			// events off
		case "json", "stderr":
			eventsOut = os.Stderr
		default:
			if f, ferr := os.OpenFile(*eventsFlag, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); ferr != nil {
				fmt.Fprintf(os.Stderr, "%swarning: -events %s: %v%s\n", yellow, *eventsFlag, ferr, reset)
			} else {
				eventsOut = f
				defer f.Close()
			}
		}
		if len(fcHooks.Hooks) > 0 || eventsOut != nil {
			sessDir, _ := session.Dir()
			sessPath := filepath.Join(sessDir, sess.ID+".json")
			events = hooks.New(sess.ID, sessPath, cwd, fcHooks.Hooks, eventsOut)
			ag.Hooks = events
			coord.WorkerHooks = events
			events.Emit(hooks.SessionStart, "", nil)
		}
	}

	// Built-in notifications (F3): off in one-shot runs (scripts), which is where
	// a stray bell or OSC escape would be noise.
	notifier = notify.New(cfg.Notify, os.Stdout, !oneShotArgs, isTerminal(os.Stdout))

	// Usage logging (F5): one line per model request, even under -no-save. Also
	// sum totals for a -output json run.
	usagePath, usageErr := usage.DefaultPath()
	ag.OnUsage = func(u provider.Usage) {
		usageIn += u.InputTokens
		usageOut += u.OutputTokens
		usageCached += u.CachedTokens
		limits.addTokens(u.InputTokens + u.OutputTokens) // F9 token cap
		if usageErr == nil {
			_ = usage.Append(usagePath, usage.Record{
				Session: sess.ID, Model: cfg.Model,
				Input: u.InputTokens, Output: u.OutputTokens, Cached: u.CachedTokens,
			})
		}
	}

	// Worker lifecycle: fire F1 events (nil-safe) and an F3 alert on failure.
	// Set unconditionally so a worker failure notifies even without hooks.
	coord.OnWorkerStart = func(name string) { events.Emit(hooks.WorkerStart, name, nil) }
	coord.OnWorkerEnd = func(name, status string) {
		events.Emit(hooks.WorkerEnd, name, map[string]any{"status": status})
		if status == "error" {
			notifier.Notify("worker " + name + " failed")
		}
	}

	persist := func() {
		if !saving {
			return
		}
		sess.Model = cfg.Model
		sess.Messages = ag.Messages()
		sess.Workers = coord.Records()
		sess.Todos = ag.Todos()
		if err := sess.Save(); err != nil {
			fmt.Fprintf(os.Stderr, "%swarning: session not saved: %v%s\n", yellow, err, reset)
		}
	}

	// Documents attached at launch ride the first prompt. A failed attach exits:
	// running the prompt without a document the user explicitly asked for would
	// silently answer from the wrong context, worst in scripted one-shot runs.
	for _, docPath := range attachPaths {
		if err := attachDoc(ag, docPath, nil); err != nil {
			fmt.Fprintf(os.Stderr, "%serror: attach %s: %v%s\n", red, docPath, err, reset)
			os.Exit(1)
		}
	}

	// Sandbox (F7): restrict writes before the first tool runs, so every command
	// (and worker) inherits it. Best-effort — if the kernel lacks Landlock we warn
	// and lean on the workspace guard (which still limits the lead's file tools).
	if sv := os.Getenv("CUBCODER_SANDBOX"); *sandboxFlag || (sv != "" && sv != "0") {
		if err := sandbox.Apply(sandboxWritable(cwd, allowPaths)); err != nil {
			fmt.Fprintf(os.Stderr, "%swarning: -sandbox not enforced (%v); commands are not confined%s\n", yellow, err, reset)
		} else if !outputJSON {
			fmt.Printf("%ssandbox on — writes confined to the project, caches, and temp%s\n", dim, reset)
		}
	}

	// -i: run the prompt as the first turn, then fall into the REPL in the same
	// session (F10). Interactive, so ask_user prompts inline rather than pausing.
	if *interactive && len(flag.Args()) > 0 {
		prompt := strings.Join(flag.Args(), " ")
		snapshotTurn(sess, cwd, prompt, ag)
		turnErr := run(ag, stdin, ui, prompt)
		persist()
		if asLimit(turnErr) != nil { // a run limit ends the session before the REPL
			endSession()
			title.Clear()
			os.Exit(exitCode(turnErr))
		}
		// fall through to the interactive REPL below
	}

	// One-shot mode: prompt passed as args (but not -i, handled above).
	if args := flag.Args(); len(args) > 0 && !*interactive {
		if con != nil {
			con.AskChoice = nil // one-shot: ask_user pauses the run instead of prompting (F4)
		}
		prompt := strings.Join(args, " ")
		var jr *jsonRun
		if outputJSON {
			// Collect for the JSON result and keep stdout clean (F5).
			jr = &jsonRun{}
			ag.OnReason = func(string) {}
			ag.OnText = func(string) {}
			ag.OnToolCall = jr.onToolCall
			ag.OnToolResult = jr.onToolResult
			ui = nil
		}
		snapshotTurn(sess, cwd, prompt, ag)
		err := run(ag, stdin, ui, prompt)
		persist()
		if !outputJSON {
			reportExit(coord)
		}
		endSession() // F1: session_end + drain hooks
		if outputJSON {
			printJSONResult(jr, ag, coord, sess, err)
		} else if qe := asQuestion(err); qe != nil {
			fmt.Printf("%sto answer: cubcoder -resume %s \"<your choice>\"%s\n", dim, sess.ID, reset)
		}
		if code := exitCode(err); code != 0 {
			title.Clear() // os.Exit skips the deferred cleanup
			os.Exit(code)
		}
		return
	}

	// Interactive REPL. On a tty, switch input to raw mode so we can read a
	// pasted multi-line block as one submission (bracketed paste) and echo
	// keystrokes ourselves, instead of the kernel splitting input at each
	// newline and echoing the paste markers as literal text. A signal handler
	// and a defer both restore the terminal so we never leave it raw.
	fmt.Println(dim + "interactive — type a request; ↑↓ history, Tab complete, Ctrl-R search, Ctrl-J newline, Esc interrupts a running turn, /help, Ctrl-D to exit" + reset)
	if isTerminal(os.Stdin) {
		if restore, ok := makeRawInput(os.Stdin.Fd()); ok {
			stdin.raw = true
			fmt.Print(pasteOn + kbdEnhOff)
			cleanup := func() { fmt.Print(pasteOff + kbdEnhRestore); restore(); title.Clear() }
			defer cleanup()
			sigs := make(chan os.Signal, 1)
			signal.Notify(sigs, os.Interrupt)
			go func() { <-sigs; endSession(); cleanup(); os.Exit(130) }()
		}
	}
	hot := false // tracks whether we've already warned about a near-full context
	for {
		used, window := ag.ContextUsage()
		line, err := stdin.ReadLine(replPrompt(used, window, coord.Count()))
		if errors.Is(err, errEsc) {
			continue // Esc at an empty prompt: nothing to interrupt, just reprompt
		}
		if err != nil { // EOF
			fmt.Println()
			reportExit(coord)
			endSession() // F1
			return
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		stdin.addHistory(line)
		switch {
		case line == "exit" || line == "quit":
			reportExit(coord)
			endSession() // F1
			return
		case line == "/reset":
			// The old session stays on disk as it was; a fresh id starts here so
			// -continue picks up whichever was active last.
			ag.Reset()
			sess = session.New(cwd, cfg.Model)
			fmt.Println(dim + "(conversation reset — new session " + sess.ID + ")" + reset)
			continue
		case line == "/sessions":
			if err := printSessions(cwd); err != nil {
				fmt.Printf("%s%v%s\n", red, err, reset)
			}
			continue
		case strings.HasPrefix(line, "/resume"):
			id := strings.TrimSpace(strings.TrimPrefix(line, "/resume"))
			var loaded *session.Session
			var err error
			if id == "" {
				loaded, err = session.Latest(cwd)
			} else {
				loaded, err = session.Load(id)
			}
			if err != nil {
				fmt.Printf("%s%v%s\n", red, err, reset)
				continue
			}
			persist() // don't lose the conversation we're leaving
			ag.Restore(loaded.Messages)
			ag.SetTodos(loaded.Todos)
			sess = loaded
			if n := coord.Restore(loaded.Workers); n > 0 {
				fmt.Printf("%srestored %d worker log(s)%s\n", dim, n, reset)
			}
			fmt.Printf("%sresumed session %s — %s (%d messages, last active %s)%s\n", dim, loaded.ID, loaded.Title, len(loaded.Messages)-1, ago(loaded.Updated), reset)
			continue
		case line == "/compact":
			if ag.MessageCount() <= 1 {
				fmt.Println(dim + "nothing to compact yet" + reset)
				continue
			}
			before, after := ag.Compact(context.Background())
			if after < before {
				fmt.Printf("%scompacted: ~%s → ~%s tokens%s\n", dim, commas(before), commas(after), reset)
				persist()
			} else {
				fmt.Println(dim + "nothing to compact (history is already recent work)" + reset)
			}
			continue
		case line == "/model":
			fmt.Println(dim + "current model: " + cfg.Model + reset)
			continue
		case strings.HasPrefix(line, "/model "):
			want := strings.TrimSpace(strings.TrimPrefix(line, "/model "))
			np, err := buildProvider(cfg, want)
			if err != nil {
				fmt.Printf("%scan't switch: %v%s\n", red, err, reset)
				continue
			}
			cfg.Model = want
			ag.Provider = np
			fmt.Println(dim + "switched → " + np.Name() + reset)
			continue
		case line == "/profile":
			listProfiles(activeProfile)
			continue
		case strings.HasPrefix(line, "/profile "):
			arg := strings.TrimSpace(strings.TrimPrefix(line, "/profile "))
			switch {
			case strings.HasPrefix(arg, "save "):
				name := strings.TrimSpace(strings.TrimPrefix(arg, "save "))
				if name == "" {
					fmt.Printf("%susage: /profile save <name>%s\n", red, reset)
					continue
				}
				if err := saveProfile(name, cfg); err != nil {
					fmt.Printf("%scan't save profile: %v%s\n", red, err, reset)
					continue
				}
				activeProfile = name
				fmt.Printf("%ssaved profile %q → %s (%s)%s\n", dim, name, cfg.Model, cfg.BaseURL, reset)
			case strings.HasPrefix(arg, "rm "), strings.HasPrefix(arg, "forget "):
				name := strings.TrimSpace(arg[strings.IndexByte(arg, ' ')+1:])
				if err := removeProfile(name); err != nil {
					fmt.Printf("%scan't remove profile: %v%s\n", red, err, reset)
					continue
				}
				if activeProfile == name {
					activeProfile = ""
				}
				fmt.Printf("%sremoved profile %q%s\n", dim, name, reset)
			default:
				pr, ok := loadProfile(arg)
				if !ok {
					fmt.Printf("%sno profile %q — /profile lists them, /profile save <name> creates one%s\n", red, arg, reset)
					continue
				}
				// Apply the profile's non-empty fields over the live config; a blank
				// field inherits the current value (so a model-only profile keeps the
				// current endpoint and key).
				if pr.BaseURL != "" {
					cfg.BaseURL = pr.BaseURL
				}
				if pr.APIKey != "" {
					cfg.APIKey = pr.APIKey
				}
				if pr.AnthropicKey != "" {
					cfg.AnthropicKey = pr.AnthropicKey
				}
				want := cfg.Model
				if pr.Model != "" {
					want = pr.Model
				}
				np, err := buildProvider(cfg, want)
				if err != nil {
					fmt.Printf("%scan't switch: %v%s\n", red, err, reset)
					continue
				}
				cfg.Model = want
				ag.Provider = np
				activeProfile = arg
				if err := rememberLastProfile(arg); err != nil {
					fmt.Printf("%snote: couldn't save last-used profile: %v%s\n", dim, err, reset)
				}
				fmt.Printf("%sswitched → %s [%s] %s%s\n", dim, arg, np.Name(), cfg.BaseURL, reset)
			}
			continue
		case line == "/login":
			// Same flow as `cubcoder login`, reading through the REPL's raw-mode
			// reader. The saved key/model/URL are applied to the live session and
			// the provider is rebuilt, so the new credentials take effect now
			// without a restart.
			fc, err := login(stdin.ReadLine)
			if err != nil {
				fmt.Printf("%slogin failed: %v%s\n", red, err, reset)
				continue
			}
			if fc.APIKey != "" {
				cfg.APIKey = fc.APIKey
			}
			if fc.BaseURL != "" {
				cfg.BaseURL = fc.BaseURL
			}
			want := cfg.Model
			if fc.Model != "" {
				want = fc.Model
			}
			np, err := buildProvider(cfg, want)
			if err != nil {
				fmt.Printf("%ssaved, but can't use it yet: %v%s\n", red, err, reset)
				continue
			}
			cfg.Model = want
			ag.Provider = np
			fmt.Println(dim + "credentials updated → " + np.Name() + reset)
			continue
		case line == "/auto":
			fmt.Println(dim + "auto-approve: " + onoff(cfg.AutoApprove) + reset)
			continue
		case line == "/auto on":
			cfg.AutoApprove = true
			fmt.Println(dim + "auto-approve ON — no confirmation prompts" + reset)
			continue
		case line == "/auto off":
			cfg.AutoApprove = false
			fmt.Println(dim + "auto-approve OFF — will confirm writes and commands" + reset)
			continue
		case line == "/think":
			fmt.Println(dim + "thinking: " + onoff(!cfg.NoThinking) + reset)
			continue
		case line == "/think on", line == "/think off":
			on := line == "/think on"
			tt, ok := ag.Provider.(provider.ThinkingToggler)
			if !ok {
				fmt.Println(dim + "this model has no separate thinking mode to toggle" + reset)
				continue
			}
			tt.SetThinking(on)
			cfg.NoThinking = !on
			if on {
				fmt.Println(dim + "thinking ON — the model reasons before answering (shown dimmed)" + reset)
			} else {
				fmt.Println(dim + "thinking OFF — faster, fewer tokens" + reset)
			}
			continue
		case line == "/sudo":
			if con != nil && con.SudoRemembered() {
				fmt.Println(dim + "sudo password: remembered for this session (/sudo forget to clear)" + reset)
			} else {
				fmt.Println(dim + "sudo password: not remembered" + reset)
			}
			continue
		case line == "/sudo forget":
			if con != nil && con.ForgetSudo() {
				fmt.Println(dim + "(sudo password forgotten)" + reset)
			} else {
				fmt.Println(dim + "(no sudo password was remembered)" + reset)
			}
			continue
		case line == "/label":
			if title.label != "" {
				fmt.Println(dim + "window label: " + title.label + reset)
			} else {
				fmt.Println(dim + "no window label (/label <text> to set one)" + reset)
			}
			continue
		case line == "/label clear":
			title.Clear()
			fmt.Println(dim + "(window label cleared)" + reset)
			continue
		case strings.HasPrefix(line, "/label "):
			if !title.enabled {
				fmt.Println(dim + "not a terminal — can't set a window title" + reset)
				continue
			}
			l := strings.TrimSpace(strings.TrimPrefix(line, "/label "))
			title.Set(l)
			fmt.Println(dim + "window labeled " + strconv.Quote(l) + reset)
			continue
		case line == "/attach":
			printAttachments(ag)
			continue
		case line == "/attach clear":
			ag.ClearAttachments()
			fmt.Println(dim + "(staged attachments cleared)" + reset)
			continue
		case strings.HasPrefix(line, "/attach "):
			docPath := strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "/attach ")), `"'`)
			ask := func(prompt string) bool {
				ans, err := stdin.ReadLine(fmt.Sprintf("%s%s [y/N] %s", green, prompt, reset))
				if err != nil {
					return false
				}
				s := strings.ToLower(strings.TrimSpace(ans))
				return s == "y" || s == "yes"
			}
			if err := attachDoc(ag, docPath, ask); err != nil {
				fmt.Printf("%scan't attach: %v%s\n", red, err, reset)
			}
			continue
		case line == "/agents":
			printAgents(coord)
			continue
		case line == "/agents clean":
			for _, m := range coord.Cleanup() {
				fmt.Println(dim + "  " + m + reset)
			}
			continue
		case strings.HasPrefix(line, "/agent "):
			id := strings.TrimSpace(strings.TrimPrefix(line, "/agent "))
			if log, ok := coord.Log(id); ok {
				if s, ok := coord.Get(id); ok {
					fmt.Printf("%s%s %q — %s (%s)%s\n", cyan, s.ID, s.Name, s.Status, s.Branch, reset)
				}
				fmt.Println(strings.TrimRight(log, "\n"))
			} else {
				fmt.Printf("%sno agent %q (try /agents)%s\n", red, id, reset)
			}
			continue
		case strings.HasPrefix(line, "/stop "):
			id := strings.TrimSpace(strings.TrimPrefix(line, "/stop "))
			if err := coord.Stop(id); err != nil {
				fmt.Printf("%s%v%s\n", red, err, reset)
			} else {
				fmt.Println(dim + "stopping " + id + "…" + reset)
			}
			continue
		case line == "/plan":
			fmt.Print(formatPlan(ag.Todos()))
			continue
		case strings.HasPrefix(line, "/plan "):
			task := strings.TrimSpace(strings.TrimPrefix(line, "/plan "))
			if task == "" {
				fmt.Print(formatPlan(ag.Todos()))
				continue
			}
			snapshotTurn(sess, cwd, task, ag)
			runTurn(ag, stdin, ui, func(ctx context.Context) error {
				return ag.RunPlan(ctx, task)
			})
			persist()
			fmt.Println(dim + "plan mode — files unchanged. /go to implement, or send a message." + reset)
			hot = warnHeadroom(ag, hot)
			continue
		case line == "/go":
			if len(ag.Todos()) == 0 {
				fmt.Println(dim + "no plan yet — /plan <task> to write one" + reset)
				continue
			}
			snapshotTurn(sess, cwd, "implement the plan", ag)
			run(ag, stdin, ui, agent.GoPrompt)
			persist()
			hot = warnHeadroom(ag, hot)
			continue
		case line == "/undo":
			if len(sess.Checkpoints) == 0 {
				fmt.Println(dim + "no checkpoints yet — they are taken at the start of each turn in a git repo" + reset)
				continue
			}
			n := sess.Checkpoints[len(sess.Checkpoints)-1].N
			if err := rewindTo(stdin, sess, ag, cwd, n); err != nil {
				fmt.Printf("%s%v%s\n", red, err, reset)
			} else {
				persist()
			}
			continue
		case line == "/rewind":
			fmt.Print(formatCheckpoints(sess.Checkpoints))
			continue
		case strings.HasPrefix(line, "/rewind "):
			arg := strings.TrimSpace(strings.TrimPrefix(line, "/rewind "))
			n, err := strconv.Atoi(arg)
			if err != nil {
				fmt.Printf("%s/rewind needs a checkpoint number (see /rewind)%s\n", red, reset)
				continue
			}
			if err := rewindTo(stdin, sess, ag, cwd, n); err != nil {
				fmt.Printf("%s%v%s\n", red, err, reset)
			} else {
				persist()
			}
			continue
		case line == "/status":
			printStatus(ag, cfg, coord)
			if activeProfile != "" {
				fmt.Printf("%sprofile  %s%s\n", dim, activeProfile, reset)
			}
			if saving {
				fmt.Printf("%ssession  %s%s\n", dim, sess.ID, reset)
			} else {
				fmt.Printf("%ssession  not saved (-no-save)%s\n", dim, reset)
			}
			continue
		case line == "/help":
			fmt.Println(dim + "  /reset         clear the conversation\n  /compact       shrink the conversation now (evict stale reads, summarize old turns)\n  /plan [task]   show the plan, or outline steps without editing files\n  /go            implement the current plan\n  /undo          restore files and conversation to the last checkpoint\n  /rewind [n]    list checkpoints, or restore checkpoint n\n  /status        model, context usage, session id, plan, and workers\n  /sessions      list saved sessions (this directory marked *)\n  /resume [id]   load a saved session (latest for this directory when no id)\n  /model [name]  show or switch model\n  /profile [name|save <name>|rm <name>]  list, switch, save, or delete a backend profile (endpoint+model+key)\n  /login         set API key + model, saved to ~/.cubcoder/config.json\n  /auto [on|off] toggle confirmation prompts\n  /think [on|off] toggle model thinking (off = faster, fewer tokens)\n  /attach <path> attach a document (text, PDF, or image) to your next message\n  /attach        list staged attachments (/attach clear to drop them)\n  /sudo [forget] show or forget the remembered sudo password\n  /label <text>  label this window (sets the terminal title; /label clear to undo)\n  /agents        list worker agents and their status\n  /agent <id>    show one worker's full log\n  /stop <id>     stop a running worker\n  /agents clean  remove all worker worktrees and branches\n  /help          this help\n  exit           quit\n  Esc            interrupt the running turn (conversation kept)\n  Tab            complete /commands and file paths\n  Ctrl-R         search prompt history\n  Ctrl-J         insert a newline (or end a line with \\ and Enter)\n  ↑ / ↓          move between lines; at the top/bottom, previous / next prompt (saved to ~/.cubcoder/history)\n  ← / →          move cursor (Ctrl-A/E start/end, Ctrl-W delete word)\n  Ctrl-C         quit immediately" + reset)
			continue
		}
		snapshotTurn(sess, cwd, line, ag)
		turnErr := run(ag, stdin, ui, line)
		persist()
		if asLimit(turnErr) != nil { // F9: a run limit ends the whole session
			endSession()
			title.Clear()
			os.Exit(exitCode(turnErr))
		}
		hot = warnHeadroom(ag, hot)
	}
}

// printSessions lists saved sessions, newest first. Sessions from cwd (when
// given) are marked so the one -continue would pick is obvious.
func printSessions(cwd string) error {
	metas, err := session.List()
	if err != nil {
		return err
	}
	if len(metas) == 0 {
		fmt.Println(dim + "no saved sessions yet" + reset)
		return nil
	}
	for _, m := range metas {
		mark := "  "
		if cwd != "" && m.Cwd == cwd {
			mark = cyan + "* " + reset
		}
		title := m.Title
		if title == "" {
			title = "(untitled)"
		}
		fmt.Printf("%s%s  %s%-9s %3d msgs  %s%s\n", mark, m.ID, dim, ago(m.Updated), m.Messages, m.Cwd, reset)
		fmt.Printf("    %s\n", title)
	}
	if cwd != "" {
		fmt.Println(dim + "* = this directory; /resume <id> to load one, /resume for the latest here" + reset)
	} else {
		fmt.Println(dim + "resume with: cubcoder -resume <id>   (or -continue for the latest in the current directory)" + reset)
	}
	return nil
}

// ago renders a time as a coarse relative age.
func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// runLogin is the standalone `cubcoder login` subcommand: it reads from stdin
// with a plain line reader (the terminal is not in raw mode here) and writes the
// persistent config file. This is the reboot-safe alternative to
// `export CUBCODER_API_KEY=…`, which only lives for one shell session.
func runLogin() error {
	in := bufio.NewReader(os.Stdin)
	_, err := login(func(prompt string) (string, error) {
		fmt.Print(prompt)
		return in.ReadString('\n')
	})
	return err
}

// login prompts for the API key, model, and gateway URL and writes them to the
// persistent config file. Input lines come from readLine — which prints the
// prompt itself, a plain bufio read for the standalone subcommand or the
// REPL's raw-mode reader for /login — so the same flow works in both. Empty
// input keeps the current value (or the shown default), so pressing Enter
// through the model prompt accepts the built-in default. Returns the saved
// config so a live session can apply it.
func login(readLine func(prompt string) (string, error)) (config.FileConfig, error) {
	fc, err := config.LoadFile()
	if err != nil {
		return fc, err
	}
	// secret masks the shown current value (API keys); non-secret fields like the
	// model and URL display in clear text so the user can see what they'll keep.
	prompt := func(label, cur, def string, secret bool) string {
		shown := cur
		if secret {
			shown = mask(cur)
		}
		var p string
		switch {
		case cur != "":
			p = fmt.Sprintf("%s%s%s %s[%s]%s: ", cyan, label, reset, dim, shown, reset)
		case def != "":
			p = fmt.Sprintf("%s%s%s %s[%s]%s: ", cyan, label, reset, dim, def, reset)
		default:
			p = fmt.Sprintf("%s%s%s: ", cyan, label, reset)
		}
		line, _ := readLine(p)
		return strings.TrimSpace(line)
	}

	if v := prompt("API key", fc.APIKey, "", true); v != "" {
		fc.APIKey = v
	}
	if v := prompt("model", fc.Model, config.DefaultModel, false); v != "" {
		fc.Model = v
	}
	if v := prompt("gateway URL", fc.BaseURL, config.DefaultBaseURL, false); v != "" {
		fc.BaseURL = v
	}

	path, err := fc.Save()
	if err != nil {
		return fc, err
	}
	fmt.Printf("%ssaved → %s%s\n", green, path, reset)
	if fc.APIKey == "" {
		fmt.Fprintln(os.Stderr, yellow+"warning: no API key set — the gateway will return 401"+reset)
	}
	return fc, nil
}

// runConfig handles the non-interactive config subcommand:
//
//	cubcoder config set <field> <value>   write one field
//	cubcoder config show                  print the saved config (keys masked)
//	cubcoder config path                  print the config file location
func runConfig(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cubcoder config <set|show|path> …")
	}
	switch args[0] {
	case "path":
		p, err := config.Path()
		if err != nil {
			return err
		}
		fmt.Println(p)
		return nil
	case "show":
		fc, err := config.LoadFile()
		if err != nil {
			return err
		}
		p, _ := config.Path()
		fmt.Printf("%s# %s%s\n", dim, p, reset)
		fmt.Printf("api_key            %s\n", maskOrUnset(fc.APIKey))
		fmt.Printf("model              %s\n", orDefault(fc.Model, config.DefaultModel+" (default)"))
		fmt.Printf("base_url           %s\n", orDefault(fc.BaseURL, config.DefaultBaseURL+" (default)"))
		fmt.Printf("anthropic_api_key  %s\n", maskOrUnset(fc.AnthropicKey))
		fmt.Printf("search_url         %s\n", orDefault(fc.SearchURL, tools.DefaultSearchURL+" (default)"))
		if len(fc.Profiles) > 0 {
			names := make([]string, 0, len(fc.Profiles))
			for n := range fc.Profiles {
				names = append(names, n)
			}
			sort.Strings(names)
			fmt.Printf("profiles           %s\n", strings.Join(names, ", "))
		}
		return nil
	case "set":
		if len(args) < 3 {
			return fmt.Errorf("usage: cubcoder config set <field> <value>")
		}
		fc, err := config.LoadFile()
		if err != nil {
			return err
		}
		if err := fc.SetField(args[1], args[2]); err != nil {
			return err
		}
		path, err := fc.Save()
		if err != nil {
			return err
		}
		fmt.Printf("%sset %s → %s%s\n", green, args[1], path, reset)
		return nil
	default:
		return fmt.Errorf("unknown config command %q (set|show|path)", args[0])
	}
}

// mask hides all but the last 4 characters of a secret for display.
func mask(s string) string {
	if len(s) <= 4 {
		return strings.Repeat("•", len(s))
	}
	return strings.Repeat("•", len(s)-4) + s[len(s)-4:]
}

// maskOrUnset masks a secret, or shows "(unset)" when empty.
func maskOrUnset(s string) string {
	if s == "" {
		return dim + "(unset)" + reset
	}
	return mask(s)
}

// orDefault returns v, or def when v is empty.
func orDefault(v, def string) string {
	if v == "" {
		return dim + def + reset
	}
	return v
}

// envBlock describes the runtime environment for the system prompt: the date
// and timezone, OS, the shell run_command uses, and the working directory, so
// the model stops guessing the date (and stale years in web searches) and knows
// where it is (CC-16).
func envBlock(cwd string) string {
	now := time.Now()
	zone, _ := now.Zone()
	return fmt.Sprintf("\n\nEnvironment:\n- Date: %s (%s), timezone %s\n- OS: %s\n- Shell for run_command: %s\n- Working directory: %s",
		now.Format("2006-01-02"), now.Format("Monday"), zone, runtime.GOOS, tools.ShellLabel(), cwd)
}

// sandboxWritable is the set of directories writes are allowed under when
// -sandbox is on (F7): the project and its git root, cubcoder's own state, the
// temp dir (worker worktrees and job logs), the build/package caches, and any
// -allow-path dirs. Everything else becomes read-only.
func sandboxWritable(cwd string, allowPaths []string) []string {
	set := []string{cwd}
	if top, err := checkpoint.Toplevel(cwd); err == nil {
		set = append(set, top)
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, d := range []string{".cubcoder", ".cache", ".npm", ".cargo", ".rustup", "go"} {
			set = append(set, filepath.Join(home, d))
		}
	}
	// /dev is writable: /dev/null, /dev/tty, /dev/pts, /dev/urandom etc. are used
	// by nearly every program (git opens /dev/null read-write). These are devices,
	// not user data, so this doesn't weaken the point of the sandbox.
	set = append(set, os.TempDir(), "/tmp", "/dev")
	return append(set, allowPaths...)
}

// cubcoderSecretPaths lists the files and directories holding cubcoder's own
// keys and transcripts, for tools.SetSecretPaths. It covers the config file and
// the sessions directory (which $CUBCODER_CONFIG / $CUBCODER_SESSIONS may put
// outside the default home) and the ~/.cubcoder directory that holds them by
// default, so a relocated config and the default layout are both off-limits.
func cubcoderSecretPaths() []string {
	var paths []string
	if p, err := config.Path(); err == nil {
		paths = append(paths, p)
	}
	if d, err := session.Dir(); err == nil {
		paths = append(paths, d)
	}
	if home, err := os.UserHomeDir(); err == nil {
		paths = append(paths, filepath.Join(home, ".cubcoder"))
	}
	return paths
}

// sameDir reports whether two paths name the same directory, resolving symlinks
// when it can (so /home/x and a /Users/x symlink match) and falling back to a
// lexical compare.
func sameDir(a, b string) bool {
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		a = ra
	}
	if rb, err := filepath.EvalSymlinks(b); err == nil {
		b = rb
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// loadProfile reads one saved profile from the config file.
func loadProfile(name string) (config.Profile, bool) {
	fc, err := config.LoadFile()
	if err != nil {
		return config.Profile{}, false
	}
	pr, ok := fc.Profiles[name]
	return pr, ok
}

// saveProfile stores the live endpoint, model, and key(s) under name, leaving
// every other config field untouched.
func saveProfile(name string, cfg config.Config) error {
	fc, err := config.LoadFile()
	if err != nil {
		return err
	}
	if fc.Profiles == nil {
		fc.Profiles = map[string]config.Profile{}
	}
	fc.Profiles[name] = config.Profile{
		BaseURL:      cfg.BaseURL,
		Model:        cfg.Model,
		APIKey:       cfg.APIKey,
		AnthropicKey: cfg.AnthropicKey,
	}
	fc.LastProfile = name // saving makes it the active profile; remember it too
	_, err = fc.Save()
	return err
}

// resolveProfile picks the profile to launch with. An explicit flag always
// wins. With no flag, it restores fc.LastProfile when that profile still exists,
// reporting restored=true so the caller can note the restore. A blank flag with
// no (or a stale) saved last-profile yields "", restored=false (plain defaults).
func resolveProfile(flagProfile string, fc config.FileConfig) (name string, restored bool) {
	if flagProfile != "" {
		return flagProfile, false
	}
	if fc.LastProfile == "" {
		return "", false
	}
	if _, ok := fc.Profiles[fc.LastProfile]; !ok {
		return "", false
	}
	return fc.LastProfile, true
}

// rememberLastProfile records name as the profile to restore on next launch.
func rememberLastProfile(name string) error {
	fc, err := config.LoadFile()
	if err != nil {
		return err
	}
	fc.LastProfile = name
	_, err = fc.Save()
	return err
}

// removeProfile deletes a saved profile.
func removeProfile(name string) error {
	fc, err := config.LoadFile()
	if err != nil {
		return err
	}
	if _, ok := fc.Profiles[name]; !ok {
		return fmt.Errorf("no profile %q", name)
	}
	delete(fc.Profiles, name)
	if fc.LastProfile == name {
		fc.LastProfile = "" // don't try to restore a profile that no longer exists
	}
	_, err = fc.Save()
	return err
}

// listProfiles prints the saved profiles, marking the active one. Keys are
// never printed; only the endpoint and model that identify each profile.
func listProfiles(active string) {
	fc, err := config.LoadFile()
	if err != nil {
		fmt.Printf("%scan't read config: %v%s\n", red, err, reset)
		return
	}
	if len(fc.Profiles) == 0 {
		fmt.Println(dim + "no saved profiles — /profile save <name> stores the current endpoint, model, and key" + reset)
		return
	}
	names := make([]string, 0, len(fc.Profiles))
	for n := range fc.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		pr := fc.Profiles[n]
		mark := "  "
		if n == active {
			mark = "* "
		}
		model := pr.Model
		if model == "" {
			model = "(current model)"
		}
		fmt.Printf("%s%s%s  %s  %s%s\n", dim, mark, n, model, pr.BaseURL, reset)
	}
}

// buildProvider selects the backend by model name: a "claude*" model uses the
// Anthropic backend (needs an Anthropic key); anything else uses the
// OpenAI-compatible LiteLLM backend.
func buildProvider(cfg config.Config, model string) (provider.Provider, error) {
	if strings.HasPrefix(strings.ToLower(model), "claude") {
		if cfg.AnthropicKey == "" {
			return nil, fmt.Errorf("model %q needs an Anthropic key (set -anthropic-key, CUBCODER_ANTHROPIC_KEY, or anthropic_api_key in config)", model)
		}
		c := provider.NewAnthropic(cfg.AnthropicBaseURL, cfg.AnthropicKey, model)
		if cfg.MaxTokens > 0 {
			c.MaxTokens = cfg.MaxTokens
		}
		if cfg.ContextLimit > 0 {
			c.ContextLimit = cfg.ContextLimit
		}
		return c, nil
	}
	o := provider.NewOpenAI(cfg.BaseURL, cfg.APIKey, model)
	if cfg.MaxTokens > 0 {
		o.MaxTokens = cfg.MaxTokens
	}
	if cfg.ContextLimit > 0 {
		o.ContextLimit = cfg.ContextLimit
	}
	o.DisableThinking = cfg.NoThinking
	o.PreserveThinking = cfg.PreserveThinking // CC-25
	o.Sampling = provider.Sampling{           // CC-26
		Temperature:       cfg.Temperature,
		TopP:              cfg.TopP,
		TopK:              cfg.TopK,
		PresencePenalty:   cfg.PresencePenalty,
		RepetitionPenalty: cfg.RepetitionPenalty,
	}
	return o, nil
}

// preflight runs cheap startup checks and prints actionable warnings to stderr
// without blocking the session: ripgrep missing (search_code will fail), and —
// for backends that support it — an unreachable gateway or an unregistered
// model. Warnings only; the user may still have a working setup the checks
// can't see (e.g. a gateway that rejects /models but serves chat).
func preflight(p provider.Provider) {
	if _, err := exec.LookPath("rg"); err != nil {
		fmt.Fprintln(os.Stderr, yellow+"warning: ripgrep (rg) not on PATH — the search_code tool will fail until it is installed"+reset)
	}
	pinger, ok := p.(provider.Pinger)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pinger.Ping(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "%swarning: %v%s\n", yellow, err, reset)
	}
}

// printStatus shows the model, context usage and headroom, history size, the
// auto-approve state, and a one-line worker summary.
func printStatus(ag *agent.Agent, cfg config.Config, c *orchestrator.Coordinator) {
	used, window := ag.ContextUsage()
	fmt.Printf("%smodel    %s%s\n", dim, ag.Provider.Name(), reset)
	if window > 0 {
		fmt.Printf("%scontext  ~%s / %s tokens (%d%%), %s headroom%s\n",
			dim, commas(used), commas(window), used*100/window, commas(window-used), reset)
	} else {
		fmt.Printf("%scontext  ~%s tokens (window unknown)%s\n", dim, commas(used), reset)
	}
	fmt.Printf("%shistory  %d messages%s\n", dim, ag.MessageCount(), reset)
	if todos := ag.Todos(); len(todos) == 0 {
		fmt.Printf("%splan     none%s\n", dim, reset)
	} else {
		done := 0
		for _, t := range todos {
			if t.Status == agent.TodoCompleted {
				done++
			}
		}
		fmt.Printf("%splan     %d/%d done  (/plan to view)%s\n", dim, done, len(todos), reset)
	}
	if atts := ag.Attachments(); len(atts) > 0 {
		names := make([]string, len(atts))
		for i, at := range atts {
			names[i] = at.Name
		}
		fmt.Printf("%sattached %s (staged for the next message)%s\n", dim, strings.Join(names, ", "), reset)
	}
	fmt.Printf("%sauto     %s%s\n", dim, onoff(cfg.AutoApprove), reset)
	snaps := c.List()
	if len(snaps) == 0 {
		fmt.Printf("%sworkers  none%s\n", dim, reset)
		return
	}
	n := map[orchestrator.Status]int{}
	for _, s := range snaps {
		n[s.Status]++
	}
	fmt.Printf("%sworkers  %d running, %d done, %d failed, %d stopped%s\n", dim,
		n[orchestrator.StatusRunning], n[orchestrator.StatusDone], n[orchestrator.StatusFailed], n[orchestrator.StatusStopped], reset)
}

// Context-headroom warning thresholds. Compaction triggers at 0.75, so a turn
// that ends above warnHot is one compaction couldn't shrink below it (typically
// a single oversized unit) — exactly when the user should know. Edge-triggered
// with hysteresis at warnCool so it warns once per crossing, not every turn.
const (
	warnHot  = 0.85
	warnCool = 0.70
)

// warnHeadroom prints a one-line warning the first time the conversation crosses
// warnHot. prev is the previous "hot" state; the updated state is returned so
// the REPL can thread it across turns.
func warnHeadroom(ag *agent.Agent, prev bool) bool {
	used, window := ag.ContextUsage()
	if window <= 0 {
		return false
	}
	frac := float64(used) / float64(window)
	switch {
	case frac >= warnHot && !prev:
		fmt.Fprintf(os.Stderr, "%scontext ~%d%% full (%s/%s tokens) — /compact to shrink it now, /reset to clear; older history compacts automatically%s\n",
			yellow, int(frac*100), commas(used), commas(window), reset)
		return true
	case frac < warnCool:
		return false
	}
	return prev
}

// stringList is a repeatable string flag (-attach a.pdf -attach b.md).
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ", ") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// attachLimitFraction is the largest share of the context window one document
// may take verbatim: compaction can never shrink a single message below
// itself, so a bigger one would leave the session permanently over budget.
const attachLimitFraction = 0.6

// attachDoc extracts a document and stages it on the agent, to be included
// with the next user message. A document past the verbatim limit is offered
// as a digest instead: the model summarizes it chunk by chunk and the compact
// result rides the message, with line/page pointers back into the file.
// confirm gates that digest (it costs model calls and time); nil means
// proceed with a printed notice — the launch path, where the user already
// asked for the attachment and there is no prompt loop yet. Documents that
// fit but crowd the window get a warning.
func attachDoc(ag *agent.Agent, path string, confirm func(prompt string) bool) error {
	full := expandHome(path)
	name := filepath.Base(full)
	if tools.IsImageFile(full) {
		img, desc, err := tools.LoadImageFile(full)
		if err != nil {
			return err
		}
		ag.AttachImage(name, desc, img)
		fmt.Printf("%sattached image %s (%s) — included with your next message%s\n", dim, name, desc, reset)
		return nil
	}
	text, err := tools.ExtractDocument(full)
	if err != nil {
		return err
	}
	est := provider.EstimateInputTokens([]provider.Message{{Role: "user", Content: text}}, nil)
	window := ag.Provider.ContextWindow()

	if window > 0 && est > int(attachLimitFraction*float64(window)) {
		if confirm != nil {
			if !confirm(fmt.Sprintf("%s is ~%s tokens — too large to attach verbatim. Digest it instead? The model summarizes it section by section, which can take several minutes", name, commas(est))) {
				return fmt.Errorf("not attached — ask about the file by path instead and the model will read it in pages with read_file")
			}
		} else {
			fmt.Fprintf(os.Stderr, "%s%s is ~%s tokens — too large to attach verbatim; digesting it section by section (this can take several minutes)%s\n",
				yellow, name, commas(est), reset)
		}
		digest, err := ag.DigestDocument(context.Background(), name, full, text)
		if err != nil {
			return err
		}
		dEst := provider.EstimateInputTokens([]provider.Message{{Role: "user", Content: digest}}, nil)
		if dEst > int(attachLimitFraction*float64(window)) {
			return fmt.Errorf("the digest of %s still doesn't fit (~%s tokens); ask about the file by path instead", name, commas(dEst))
		}
		ag.Attach(name+" (digest)", digest)
		fmt.Printf("%sattached digest of %s (~%s tokens, down from ~%s) — included with your next message%s\n",
			dim, name, commas(dEst), commas(est), reset)
		return nil
	}

	if window > 0 {
		used, _ := ag.ContextUsage()
		if used+est > int(warnHot*float64(window)) {
			fmt.Fprintf(os.Stderr, "%swarning: with this attachment the context is ~%d%% full — consider /reset before sending%s\n",
				yellow, (used+est)*100/window, reset)
		}
	}
	ag.Attach(name, text)
	fmt.Printf("%sattached %s (~%s tokens) — included with your next message%s\n", dim, name, commas(est), reset)
	return nil
}

// printAttachments lists the staged documents for /attach.
func printAttachments(ag *agent.Agent) {
	atts := ag.Attachments()
	if len(atts) == 0 {
		fmt.Println(dim + "no staged attachments (/attach <path> to add one)" + reset)
		return
	}
	for _, at := range atts {
		est := provider.EstimateInputTokens([]provider.Message{{Role: "user", Content: at.Content}}, nil)
		fmt.Printf("%s  %s (~%s tokens)%s\n", dim, at.Name, commas(est), reset)
	}
	fmt.Println(dim + "included with your next message (/attach clear to drop)" + reset)
}

// expandHome resolves a leading ~ to the user's home directory, so /attach
// accepts shell-style paths even though no shell expands them here.
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// commas formats a non-negative count with thousands separators: 262144 →
// "262,144".
func commas(n int) string {
	s := strconv.Itoa(n)
	pre := len(s) % 3
	if pre == 0 {
		pre = 3
	}
	var b strings.Builder
	b.WriteString(s[:pre])
	for i := pre; i < len(s); i += 3 {
		b.WriteByte(',')
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// printAgents renders the worker roster for /agents.
func printAgents(c *orchestrator.Coordinator) {
	snaps := c.List()
	if len(snaps) == 0 {
		fmt.Println(dim + "no worker agents — the lead spawns them with delegate_task" + reset)
		return
	}
	for _, s := range snaps {
		fmt.Printf("%s%-4s %-12s %-8s%s %s%s%s", statusColor(s.Status), s.ID, s.Name, string(s.Status), reset, dim, s.Elapsed, reset)
		if s.LastLine != "" {
			fmt.Printf(" %s%s%s", dim, truncate(oneLine(s.LastLine), 60), reset)
		}
		fmt.Println()
	}
}

// statusColor maps a worker status to its display color.
func statusColor(s orchestrator.Status) string {
	switch s {
	case orchestrator.StatusRunning:
		return cyan
	case orchestrator.StatusDone:
		return green
	case orchestrator.StatusFailed:
		return red
	case orchestrator.StatusStopped:
		return yellow
	default:
		return dim
	}
}

// liveStatus repaints the worker roster in place while the lead blocks in
// wait_for_agents, so the user watches progress instead of a frozen spinner.
// Its render method is the coordinator's OnProgress callback; the coordinator
// calls it from a single goroutine and joins that goroutine before the wait
// returns, so render owns the terminal for the duration with no interleaving.
type liveStatus struct {
	enabled bool
	lines   int // rows drawn last paint, so the next paint can step back over them
}

func (l *liveStatus) render(snaps []orchestrator.Snapshot) {
	if !l.enabled || len(snaps) == 0 {
		return
	}
	if l.lines > 0 {
		fmt.Printf("\033[%dA", l.lines) // cursor up to the top of the block
	}
	for _, s := range snaps {
		fmt.Print("\033[2K") // clear the whole row before redrawing it
		fmt.Printf("%s%-4s %-12s %-8s%s %s%s%s", statusColor(s.Status), s.ID, s.Name, string(s.Status), reset, dim, s.Elapsed, reset)
		if s.LastLine != "" {
			fmt.Printf(" %s%s%s", dim, truncate(oneLine(s.LastLine), 50), reset)
		}
		fmt.Println()
	}
	// A shorter roster than last time would leave stale rows below; blank them.
	for i := len(snaps); i < l.lines; i++ {
		fmt.Print("\033[2K\n")
	}
	l.lines = len(snaps)
}

// reportExit notes any worktrees left on disk so the user can review or clean.
func reportExit(c *orchestrator.Coordinator) {
	snaps := c.List()
	if len(snaps) == 0 {
		return
	}
	fmt.Println(dim + "worker worktrees still on disk (work preserved on their branches):" + reset)
	for _, s := range snaps {
		fmt.Printf("%s  %s  ·  branch %s  ·  %s%s\n", dim, s.Worktree, s.Branch, string(s.Status), reset)
	}
	fmt.Println(dim + "remove them with /agents clean, or keep them to merge by hand." + reset)
}

// activeEsc is the Esc watcher for the turn currently in flight, nil between
// turns. It is package-level because the tool-approval prompt and interactive
// commands — both of which only ever fire while a turn is running, on the same
// goroutine — must pause it before they read the terminal themselves.
var activeEsc *escWatcher

// activeCancel cancels the turn currently in flight, nil between turns. It
// backs Console.Interrupt: while an interactive command owns the terminal the
// Esc watcher is paused, and the command's input pump reports the bare Esc it
// sees through this instead. Set and cleared in run(); only called from the
// pump goroutine, which the command joins before its tool returns.
var activeCancel context.CancelFunc

// events is the lifecycle-event dispatcher for this session (F1), nil when no
// hooks are configured and -events is off. Methods are nil-safe.
var events *hooks.Dispatcher

// notifier delivers built-in desktop notifications (F3). Methods are nil-safe.
var notifier *notify.Notifier

// outputJSON suppresses normal stdout output so a one-shot -output json run can
// print a single result object (F5).
var outputJSON bool

// Per-run token totals, summed from OnUsage, for the -output json result (F5).
var usageIn, usageOut, usageCached int

// leadJobs is the lead agent's background-job manager (F6); killed on exit.
var leadJobs *tools.JobManager

// mcpClients are the running MCP servers (F14); closed on exit.
var mcpClients []*mcp.Client

// limits enforces whole-run time/token/idle limits (F9), nil when none are set.
var limits *limiter

// turnCancel cancels the turn currently in flight, for the limiter and any other
// out-of-band stop. Registered by runTurn.
var (
	turnCancelMu sync.Mutex
	turnCancelFn func()
)

func setTurnCancel(c func()) { turnCancelMu.Lock(); turnCancelFn = c; turnCancelMu.Unlock() }
func clearTurnCancel()       { turnCancelMu.Lock(); turnCancelFn = nil; turnCancelMu.Unlock() }
func cancelCurrentTurn() {
	turnCancelMu.Lock()
	c := turnCancelFn
	turnCancelMu.Unlock()
	if c != nil {
		c()
	}
}

func run(ag *agent.Agent, in *lineReader, ui *turnUI, input string) error {
	return runTurn(ag, in, ui, func(ctx context.Context) error {
		return ag.Run(ctx, input)
	})
}

// runTurn drives one turn and returns the turn's error (nil on success,
// context.Canceled on interrupt, *agent.MaxItersError at the iteration cap, or
// an API/auth/tool error). Interactive callers ignore it; the one-shot path
// maps it to the process exit code (exitCode).
func runTurn(ag *agent.Agent, in *lineReader, ui *turnUI, fn func(context.Context) error) error {
	// Always cancellable, and registered so the run-limit watchdog (F9) can stop
	// this turn regardless of mode.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setTurnCancel(cancel)
	defer clearTurnCancel()
	// Esc-to-interrupt needs the raw-mode REPL: off a tty (one-shot, piped)
	// there is no live keystroke stream to watch, and Ctrl-C already covers
	// aborting a script.
	if in != nil && in.raw {
		activeCancel = cancel
		defer func() { activeCancel = nil }()
		if w := startEscWatcher(cancel); w != nil {
			activeEsc = w
			defer func() {
				activeEsc = nil
				in.inject(w.Stop()) // hand type-ahead to the next prompt
			}()
		}
	}
	if ui != nil {
		ui.reset()
	}
	ag.Tools.ResetChanges()                  // track only this turn's file changes (CC-13)
	events.Emit(hooks.PromptSubmit, "", nil) // F1
	before, window := ag.ContextUsage()
	start := time.Now()
	err := fn(ctx)
	// A limit tripped mid-turn cancels the context; convert that into a distinct
	// limit error with a summary of what's left (F9).
	if reason := limits.tripped(); reason != "" && errors.Is(err, context.Canceled) {
		err = &limitError{reason: reason, remaining: remainingSummary(ag.OpenTodos(), leadJobs.RunningNote())}
	}
	if err != nil && !outputJSON {
		switch {
		case asLimit(err) != nil:
			fmt.Fprintf(os.Stderr, "%sstopped: %v%s\n", yellow, err, reset)
		case errors.Is(err, context.Canceled):
			fmt.Println(dim + "(interrupted — conversation kept; send a new message to continue)" + reset)
		case asQuestion(err) != nil:
			qe := asQuestion(err)
			fmt.Printf("\n%scubcoder needs a decision:%s %s\n", yellow, reset, qe.Question)
			for i, o := range qe.Options {
				fmt.Printf("  %s%d.%s %s\n", green, i+1, reset, o)
			}
		default:
			fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
		}
	}
	elapsed := time.Since(start)
	after, _ := ag.ContextUsage()
	if ui != nil {
		ui.printFooter(elapsed, before, after, window)
	}
	if !outputJSON {
		reportEditedTests(ag.Tools.Changes())
	}
	emitTurnEnd(ui, err, after) // F1
	notifyTurnEnd(ui, err, elapsed)
	return err
}

// notifyTurnEnd sends a desktop notification when a turn ends (F3): a
// duration-gated "Done …"/"Stopped at max-iters" for a normal finish, or an
// immediate alert on a real error.
func notifyTurnEnd(ui *turnUI, err error, elapsed time.Duration) {
	toolsN := 0
	if ui != nil {
		toolsN = ui.tools
	}
	switch {
	case err == nil || errors.Is(err, context.Canceled):
		notifier.TurnEnded(elapsed, fmt.Sprintf("Done: %d tool%s, %s", toolsN, plural(toolsN, "", "s"), elapsed.Round(time.Second)))
	default:
		var me *agent.MaxItersError
		if errors.As(err, &me) {
			notifier.TurnEnded(elapsed, "Stopped at max-iters")
		} else {
			notifier.Notify("Run ended with an error") // errors alert regardless of length
		}
	}
}

// emitTurnEnd fires the turn_end event (and an error event first on a real
// failure) with the turn's status, tool count, and token usage (F1).
func emitTurnEnd(ui *turnUI, err error, tokens int) {
	status := "done"
	switch {
	case err == nil || errors.Is(err, context.Canceled):
		status = "done"
	default:
		var me *agent.MaxItersError
		if errors.As(err, &me) {
			status = "max_iters"
		} else {
			status = "error"
			events.Emit(hooks.ErrorEvent, "", map[string]any{
				"kind":    "turn",
				"status":  status,
				"message": err.Error(),
			})
		}
	}
	toolsN := 0
	if ui != nil {
		toolsN = ui.tools
	}
	events.Emit(hooks.TurnEnd, "", map[string]any{"status": status, "tools": toolsN, "tokens": tokens})
}

// endSession fires session_end, drains background hooks, and kills any surviving
// background jobs (F6). Safe when nothing is active.
func endSession() {
	events.Emit(hooks.SessionEnd, "", nil)
	events.Close()
	leadJobs.KillAll()
	for _, c := range mcpClients { // F14: stop MCP servers
		c.Close()
	}
}

// reportEditedTests surfaces any test files changed this turn, so a locked test
// quietly edited to make a check pass can't hide in a long run (CC-13). The
// guardrail rules forbid it; this makes it visible even if the model does it
// anyway or forgets to mention it.
func reportEditedTests(changes []tools.FileChange) {
	var tests []string
	for _, c := range changes {
		if c.IsTest() {
			tests = append(tests, c.Path)
		}
	}
	if len(tests) == 0 {
		return
	}
	fmt.Printf("%s⚠ test files changed this turn — confirm these were intended, not edited to pass:%s\n", yellow, reset)
	for _, t := range tests {
		fmt.Printf("%s    %s%s\n", yellow, t, reset)
	}
}

// exitCode maps a one-shot turn's error to a process exit code so scripts and
// CI can tell outcomes apart (CC-4). 0 success; 130 interrupted; 3 the
// iteration cap was hit before finishing; 1 any other error (API, auth,
// gateway, fatal tool). Usage errors exit 2 via the flag package earlier.
func exitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, context.Canceled):
		return 130
	}
	var me *agent.MaxItersError
	if errors.As(err, &me) {
		return 3
	}
	var re *agent.RepeatError
	if errors.As(err, &re) {
		return 3 // same "agent gave up without finishing" family as max-iters
	}
	if asQuestion(err) != nil {
		return 4 // paused on an ask_user question; answer and -resume (F4)
	}
	if asLimit(err) != nil {
		return 5 // hit a configured run limit (F9)
	}
	return 1
}

// asLimit returns the run-limit error an error carries, or nil.
func asLimit(err error) *limitError {
	var le *limitError
	if errors.As(err, &le) {
		return le
	}
	return nil
}

// asQuestion returns the ask_user question an error carries, or nil.
func asQuestion(err error) *tools.AskUserError {
	var qe *tools.AskUserError
	if errors.As(err, &qe) {
		return qe
	}
	return nil
}

func snapshotTurn(sess *session.Session, cwd, prompt string, ag *agent.Agent) {
	if sess == nil || !checkpoint.CanCheckpoint(cwd) {
		return
	}
	// For a non-repo folder, cubcoder shadow-snapshots so /undo still works (F13),
	// but never a bare $HOME or filesystem root — too large and not an edit target.
	if !checkpoint.IsRepo(cwd) {
		if home, err := os.UserHomeDir(); err == nil && sameDir(cwd, home) {
			return
		}
		if filepath.Dir(cwd) == cwd {
			return
		}
	}
	n := sess.NextCheckpointN()
	snap, err := checkpoint.Take(cwd, checkpoint.Ref(sess.ID, n), "cubcoder checkpoint")
	if err != nil {
		if !errors.Is(err, checkpoint.ErrNotRepo) {
			fmt.Fprintf(os.Stderr, "%swarning: checkpoint not saved: %v%s\n", yellow, err, reset)
		}
		return
	}
	sess.Checkpoints = append(sess.Checkpoints, session.Checkpoint{
		N: n, Created: time.Now(),
		Head: snap.Head, Commit: snap.Commit, Branch: snap.Branch, Repo: snap.Repo,
		Prompt:   clipPrompt(prompt),
		Messages: ag.MessageCount(),
		Todos:    ag.Todos(),
	})
	for len(sess.Checkpoints) > session.CheckpointKeep {
		old := sess.Checkpoints[0]
		checkpoint.DeleteRef(cwd, checkpoint.Ref(sess.ID, old.N))
		sess.Checkpoints = sess.Checkpoints[1:]
	}
}

func rewindTo(in *lineReader, sess *session.Session, ag *agent.Agent, cwd string, n int) error {
	var cp *session.Checkpoint
	for i := range sess.Checkpoints {
		if sess.Checkpoints[i].N == n {
			cp = &sess.Checkpoints[i]
			break
		}
	}
	if cp == nil {
		return fmt.Errorf("no checkpoint %d (see /rewind)", n)
	}
	if top, err := checkpoint.Toplevel(cwd); err == nil && cp.Repo != "" && top != cp.Repo {
		return fmt.Errorf("checkpoint was taken in %s, not this directory", cp.Repo)
	}
	head := cp.Head
	if len(head) > 7 {
		head = head[:7]
	}
	prompt := cp.Prompt
	if prompt == "" {
		prompt = "(untitled)"
	}
	q := fmt.Sprintf("restore checkpoint %d (%s)? resets HEAD to %s (%s) and drops later turns",
		cp.N, prompt, head, cp.Branch)
	if !askYes(in, q) {
		fmt.Println(dim + "(rewind cancelled)" + reset)
		return nil
	}
	if err := checkpoint.Restore(cwd, cp.Head, cp.Commit); err != nil {
		return err
	}
	ag.TruncateMessages(cp.Messages)
	ag.SetTodos(cp.Todos)
	var kept []session.Checkpoint
	for _, c := range sess.Checkpoints {
		if c.N > n {
			checkpoint.DeleteRef(cwd, checkpoint.Ref(sess.ID, c.N))
			continue
		}
		kept = append(kept, c)
	}
	sess.Checkpoints = kept
	fmt.Printf("%srestored checkpoint %d — %s%s\n", dim, n, prompt, reset)
	if todos := ag.Todos(); len(todos) > 0 {
		fmt.Print(formatPlan(todos))
	}
	return nil
}

func askYes(in *lineReader, question string) bool {
	if in == nil {
		return false
	}
	line, err := in.ReadLine(fmt.Sprintf("%s%s [y/N] %s", green, question, reset))
	if err != nil {
		return false
	}
	s := strings.ToLower(strings.TrimSpace(line))
	return s == "y" || s == "yes"
}

func clipPrompt(s string) string {
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if r := []rune(s); len(r) > 72 {
		return string(r[:72]) + "…"
	}
	return s
}

// Bracketed-paste control sequences. pasteOn/pasteOff toggle the terminal's
// bracketed-paste mode; when on, the terminal wraps pasted text in
// pasteStart … pasteEnd. In raw mode (no kernel echo) the reader consumes these
// markers itself, so a pasted block's internal newlines never submit the line.
const (
	pasteOn    = "\033[?2004h"
	pasteOff   = "\033[?2004l"
	pasteStart = "[200~" // CSI body, with the leading ESC already consumed
	pasteEnd   = "[201~"
)

// Enhanced-keyboard control sequences. A parent shell or prompt (e.g. starship)
// may leave xterm's modifyOtherKeys and/or the kitty keyboard protocol enabled.
// With those on, the terminal reports editing keys as CSI sequences (Enter as
// "\033[13u" or "\033[27;1;13~") instead of bare bytes, so our byte-oriented
// reader never sees the carriage return and the line never submits. We turn both
// off while we own the terminal so keys arrive as plain bytes, and pop the kitty
// entry we pushed on the way out. (Unknown-to-the-terminal sequences are ignored,
// so this is safe everywhere.)
const (
	kbdEnhOff     = "\033[>4;0m\033[>0u" // modifyOtherKeys off; push kitty "legacy" flags
	kbdEnhRestore = "\033[<u"            // pop the kitty entry pushed by kbdEnhOff
)

// lineReader reads one submission at a time. On a tty it runs in raw mode and
// echoes keystrokes itself: a bracketed paste is treated as literal text whose
// internal newlines are kept rather than submitting the line, which is what
// lets multi-line pastes arrive as a single request. Off a tty (pipe / one-shot
// stdin) it falls back to plain line-buffered reads.
//
// In raw mode the editor supports left/right cursor movement, Ctrl-A/E, Ctrl-W,
// up/down through previous prompts, Tab completion, Ctrl-R history search,
// and Ctrl-J / trailing-\ newlines. History is loaded from
// ~/.cubcoder/history (or $CUBCODER_HISTORY) at startup and rewritten on each
// new entry so it survives a restart.
type lineReader struct {
	in      *bufio.Reader
	raw     bool
	pending []byte // type-ahead handed back by the Esc watcher; drained first
	history []string
}

const historyKeep = 1000

func historyPath() (string, error) {
	if p := os.Getenv("CUBCODER_HISTORY"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cubcoder", "history"), nil
}

func loadHistory() []string {
	p, err := historyPath()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, `"`) {
			var s string
			if json.Unmarshal([]byte(line), &s) == nil {
				out = append(out, s)
				continue
			}
		}
		out = append(out, line)
	}
	return out
}

func saveHistory(entries []string) error {
	p, err := historyPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if len(entries) > historyKeep {
		entries = entries[len(entries)-historyKeep:]
	}
	var b strings.Builder
	for _, e := range entries {
		enc, err := json.Marshal(e)
		if err != nil {
			continue
		}
		b.Write(enc)
		b.WriteByte('\n')
	}
	dir := filepath.Dir(p)
	tmp, err := os.CreateTemp(dir, ".history.*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(b.String()); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, p)
}

// addHistory records a submitted prompt. Empty lines, consecutive duplicates,
// and exit/quit are skipped so the file stays useful. Persistence is
// best-effort: a failed write does not fail the prompt.
func (lr *lineReader) addHistory(s string) {
	s = strings.TrimRight(s, "\n")
	if strings.TrimSpace(s) == "" || s == "exit" || s == "quit" {
		return
	}
	if n := len(lr.history); n > 0 && lr.history[n-1] == s {
		return
	}
	lr.history = append(lr.history, s)
	if len(lr.history) > historyKeep {
		lr.history = append([]string(nil), lr.history[len(lr.history)-historyKeep:]...)
	}
	_ = saveHistory(lr.history)
}

// inject queues bytes to be read before the live terminal — how keystrokes the
// Esc watcher consumed during a run reach the prompt they were meant for.
func (lr *lineReader) inject(b []byte) {
	if len(b) > 0 {
		lr.pending = append(lr.pending, b...)
	}
}

// errEsc reports that the user pressed a bare Escape at a ReadLine prompt.
// Callers decide what it means: the REPL prompt ignores it, the tool-approval
// prompt treats it as deny-and-interrupt, y/N prompts fall through to their
// "no" default via the empty line.
var errEsc = errors.New("escape pressed")

// bareEsc reports whether an ESC byte just read stands alone (the Escape key)
// rather than starting a terminal sequence. A sequence's remaining bytes
// arrive in the same burst as the ESC, so they are almost always already in
// the type-ahead stash or bufio's buffer; when neither has anything, wait the
// watcher's grace period and check once more. os.Stdin carries no read
// deadline (it isn't opened for polling), so this uses Buffered() instead of
// the deadline probe the Esc watcher runs on its own /dev/tty descriptor —
// the rare burst split across two kernel reads can misread as bare, which
// costs one ignored keypress at a prompt, not data.
func (lr *lineReader) bareEsc() bool {
	if len(lr.pending) > 0 || lr.in.Buffered() > 0 {
		return false
	}
	time.Sleep(escSeqWait)
	return lr.in.Buffered() == 0
}

// readRune pops injected type-ahead before touching the live reader.
func (lr *lineReader) readRune() (rune, error) {
	if len(lr.pending) > 0 {
		r, size := utf8.DecodeRune(lr.pending)
		lr.pending = lr.pending[size:]
		return r, nil
	}
	r, _, err := lr.in.ReadRune()
	return r, err
}

// ReadLine prints prompt and reads one submission. The editor prints the
// prompt itself (rather than the caller) because erasing needs the column
// input starts at: backspace repositions the cursor by replaying the buffer's
// layout, which is what lets it cross soft-wrapped rows and pasted newlines
// instead of dying at column 0 like a bare "\b \b". Runes are assumed one
// column wide (no wcwidth), the same assumption the echo path has always made.
func (lr *lineReader) ReadLine(prompt string) (string, error) {
	if !lr.raw {
		fmt.Print(prompt)
		return lr.in.ReadString('\n')
	}
	width := termWidth(os.Stdin.Fd())
	// boxed frames the input between two horizontal rules, like a chat composer.
	// It needs a real terminal width to size the rules and to track wrapping, so
	// an unknown width falls back to the plain, unframed prompt.
	boxed := width > 0
	ruleStr := ""
	if boxed {
		ruleStr = dim + strings.Repeat("─", width) + reset
		fmt.Print(ruleStr + "\n")
	} else {
		// Unknown width: input never hard-wraps, so wrap-crossing can't be
		// tracked, but erasing across pasted newlines still works.
		width = 1 << 30
	}
	fmt.Print(prompt)
	start := visibleWidth(prompt) % width
	var buf []rune
	pos := 0
	paste := false
	sawCR := false       // paste CRLF: swallow the LF after a CR we already turned into \n
	row, col := 0, start // screen cursor, relative to the row input starts on
	histIdx := len(lr.history)
	draft := ""
	// vgoal is the column vertical movement tries to keep across a run of
	// Up/Down presses; justVertical tracks whether the previous key was one, so
	// the goal column resets the moment any other key moves or edits the buffer.
	vgoal := -1
	justVertical := false

	// echo prints r and advances the tracked cursor. A rune that fills the
	// last column is followed by an explicit newline so the cursor's position
	// stays deterministic instead of depending on the terminal's pending-wrap
	// behavior; the screen then matches layout() rune for rune. Each newline is
	// followed by an erase-to-end-of-line so the row it lands on starts clean:
	// without it, content that grows onto a new row (a typed newline, a soft
	// wrap) would land on top of the bottom rule and leave dashes behind it.
	newline := func() {
		fmt.Print("\n") // ONLCR (OPOST kept on) adds the carriage return
		if boxed {
			fmt.Print("\033[K")
		}
		row, col = row+1, 0
	}
	echo := func(r rune) {
		if r == '\n' {
			newline()
			return
		}
		fmt.Print(string(r))
		col++
		if col >= width {
			newline()
		}
	}
	// layout is the screen position of the cursor after n runes of buf,
	// using the same advance rules as echo. n may be len(buf) (the end).
	layout := func(n int) (r, c int) {
		r, c = 0, start
		if n > len(buf) {
			n = len(buf)
		}
		for i := 0; i < n; i++ {
			if buf[i] == '\n' {
				r, c = r+1, 0
				continue
			}
			c++
			if c >= width {
				r, c = r+1, 0
			}
		}
		return r, c
	}
	moveTo := func(nr, nc int) {
		if nr < row {
			fmt.Printf("\033[%dA", row-nr)
		} else if nr > row {
			fmt.Printf("\033[%dB", nr-row)
		}
		fmt.Printf("\033[%dG", nc+1) // CHA is 1-based
		row, col = nr, nc
	}
	// drawBottomRule draws the rule on the first empty row below the input,
	// clears everything from there down (so a shrinking input leaves no stale
	// rows), and leaves the cursor at column 0 of the rule row, which it returns.
	// When the last glyph filled the width exactly, echo's wrap newline already
	// opened an empty row, so the rule lands there instead of after a blank line.
	// The trailing CR defuses any pending wrap from a full-width rule.
	drawBottomRule := func(collapse bool) int {
		er, ec := layout(len(buf))
		moveTo(er, ec)
		// collapse (submit only) reuses the empty wrap row when the last glyph
		// filled the width exactly; while typing, the cursor still lives on that
		// row, so the rule goes one line below it instead.
		if !(collapse && ec == 0 && len(buf) > 0 && buf[len(buf)-1] != '\n') {
			fmt.Print("\n")
			er++
		}
		row, col = er, 0
		fmt.Print("\033[J")
		fmt.Print(ruleStr)
		fmt.Print("\r")
		row, col = er, 0
		return er
	}
	// refreshBottom repaints the bottom rule under the current input and returns
	// the cursor to pos. It is a no-op without a box, and is skipped mid-paste so
	// a large paste repaints the rule once at the end rather than per rune.
	refreshBottom := func() {
		if !boxed || paste {
			return
		}
		drawBottomRule(false)
		moveTo(layout(pos))
	}
	// redrawFrom reprints buf[from:] and clears leftover glyphs from a
	// previously longer line, then parks the cursor at pos.
	redrawFrom := func(from int) {
		if from < 0 {
			from = 0
		}
		moveTo(layout(from))
		for i := from; i < len(buf); i++ {
			echo(buf[i])
		}
		fmt.Print("\033[J")
		moveTo(layout(pos))
		refreshBottom()
	}
	// endInput parks the cursor on a fresh line just below the input, ready for
	// whatever prints next (the model's reply, a completion list). When the last
	// glyph filled the terminal width exactly, echo already emitted the wrapping
	// newline, so the cursor is on that fresh line and a second newline would
	// leave a blank line behind. Skip it in that case.
	endInput := func() {
		if boxed {
			rr := drawBottomRule(true)
			fmt.Print("\n")
			row, col = rr+1, 0
			return
		}
		r, c := layout(len(buf))
		moveTo(r, c)
		if c == 0 && len(buf) > 0 && buf[len(buf)-1] != '\n' {
			return
		}
		fmt.Print("\n")
		row, col = r+1, 0
	}
	setBuf := func(s string) {
		moveTo(0, start)
		buf = []rune(s)
		pos = len(buf)
		row, col = 0, start
		for _, x := range buf {
			echo(x)
		}
		fmt.Print("\033[J")
		refreshBottom()
	}
	insert := func(r rune) {
		if pos == len(buf) {
			buf = append(buf, r)
			pos++
			echo(r)
			refreshBottom()
			return
		}
		buf = append(buf, 0)
		copy(buf[pos+1:], buf[pos:])
		buf[pos] = r
		pos++
		redrawFrom(pos - 1)
	}
	goHistory := func(delta int) {
		if len(lr.history) == 0 {
			return
		}
		if histIdx == len(lr.history) {
			draft = string(buf)
		}
		next := histIdx + delta
		if next < 0 {
			next = 0
		}
		if next > len(lr.history) {
			next = len(lr.history)
		}
		if next == histIdx {
			return
		}
		histIdx = next
		if histIdx == len(lr.history) {
			setBuf(draft)
			return
		}
		setBuf(lr.history[histIdx])
	}
	// moveVertical walks the cursor one screen row up (dir -1) or down (dir +1)
	// within the buffer, landing at the column nearest vgoal. It reports false
	// when there is no row that way (the cursor is already on the first or last
	// row), which is the caller's cue to fall through to history instead. keep
	// says whether this continues a run of vertical moves, so the goal column
	// holds steady across several presses even over short lines.
	moveVertical := func(dir int, keep bool) bool {
		cr, cc := layout(pos)
		if !keep || vgoal < 0 {
			vgoal = cc
		}
		target := cr + dir
		if target < 0 {
			return false
		}
		maxRow, _ := layout(len(buf))
		if target > maxRow {
			return false
		}
		// Pick the index on the target row with the greatest column not past
		// vgoal (clamps to the end of a short line); fall back to the row's first
		// index when vgoal sits left of where the row starts (row 0's prompt).
		best, bestCol := -1, -1
		first := -1
		for i := 0; i <= len(buf); i++ {
			r, c := layout(i)
			if r != target {
				continue
			}
			if first < 0 {
				first = i
			}
			if c <= vgoal && c > bestCol {
				best, bestCol = i, c
			}
		}
		if best < 0 {
			best = first
		}
		if best < 0 {
			return false
		}
		pos = best
		moveTo(layout(pos))
		return true
	}
	backspace := func() {
		if pos > 0 {
			buf = append(buf[:pos-1], buf[pos:]...)
			pos--
			redrawFrom(pos)
		}
	}
	deleteForward := func() {
		if pos < len(buf) {
			buf = append(buf[:pos], buf[pos+1:]...)
			redrawFrom(pos)
		}
	}
	deleteWord := func() {
		if pos == 0 {
			return
		}
		i := pos
		for i > 0 && (buf[i-1] == ' ' || buf[i-1] == '\t') {
			i--
		}
		for i > 0 && buf[i-1] != ' ' && buf[i-1] != '\t' && buf[i-1] != '\n' {
			i--
		}
		buf = append(buf[:i], buf[pos:]...)
		pos = i
		redrawFrom(pos)
	}

	runISearch := func() (accepted string, ok bool) {
		if len(lr.history) == 0 {
			fmt.Print("\a")
			return "", false
		}
		query := ""
		from := len(lr.history)
		saved := string(buf)
		lastMatch := saved
		idx := -1

		find := func(q string, before int) (string, int) {
			if before > len(lr.history) {
				before = len(lr.history)
			}
			q = strings.ToLower(q)
			for i := before - 1; i >= 0; i-- {
				if q == "" || strings.Contains(strings.ToLower(lr.history[i]), q) {
					return lr.history[i], i
				}
			}
			return "", -1
		}
		paint := func(failed bool, match string) {
			moveTo(0, start)
			fmt.Print("\r\033[J")
			label := "reverse-i-search"
			if failed {
				label = "failed i-search"
			}
			fmt.Printf("%s(%s)`%s':%s %s", dim, label, query, reset, match)
		}
		restore := func() {
			fmt.Print("\r\033[J")
			fmt.Print(prompt)
			row, col = 0, start
			buf = []rune(saved)
			pos = len(buf)
			for _, x := range buf {
				echo(x)
			}
			moveTo(layout(pos))
		}

		match, i := find(query, from)
		if match != "" {
			lastMatch, idx = match, i
		}
		paint(false, lastMatch)

		for {
			r, err := lr.readRune()
			if err != nil {
				restore()
				return "", false
			}
			switch {
			case r == 0x1b:
				if lr.bareEsc() {
					restore()
					return "", false
				}
				_ = lr.readEscape()
			case r == '\r':
				// Redraw the draft so the cursor tracking is truthful again; the
				// caller swaps in the accepted command and closes the input.
				restore()
				return lastMatch, true
			case r == 0x07: // Ctrl-G cancel
				restore()
				return "", false
			case r == 0x12: // Ctrl-R: older match
				if idx < 0 {
					fmt.Print("\a")
					continue
				}
				m, j := find(query, idx)
				if m == "" {
					paint(true, lastMatch)
					fmt.Print("\a")
					continue
				}
				lastMatch, idx = m, j
				paint(false, lastMatch)
			case r == 0x7f || r == '\b':
				if query == "" {
					restore()
					return "", false
				}
				qr := []rune(query)
				query = string(qr[:len(qr)-1])
				m, j := find(query, len(lr.history))
				if m == "" {
					paint(true, lastMatch)
				} else {
					lastMatch, idx = m, j
					paint(false, lastMatch)
				}
			case r < 0x20:
			default:
				query += string(r)
				m, j := find(query, len(lr.history))
				if m == "" {
					paint(true, lastMatch)
					fmt.Print("\a")
				} else {
					lastMatch, idx = m, j
					paint(false, lastMatch)
				}
			}
		}
	}

	for {
		r, err := lr.readRune()
		if err != nil {
			if len(buf) > 0 {
				return string(buf), nil
			}
			return "", err
		}
		wasVertical := justVertical
		justVertical = false
		switch {
		case r == 0x1b: // ESC: the Escape key, a paste marker, or another sequence
			// A bare Escape returns errEsc so callers can act on it. Before this,
			// readEscape blocked on the next byte and silently swallowed the
			// user's following keystroke as a phantom "sequence body".
			if lr.bareEsc() {
				endInput()
				return "", errEsc
			}
			seq := lr.readEscape()
			switch seq {
			case pasteStart:
				paste = true
			case pasteEnd:
				paste = false
				refreshBottom() // paste suppressed per-rune repaints; do one now
			default:
				if paste {
					break
				}
				switch seq {
				case "[A", "OA": // up: move up a line, else recall older history
					if moveVertical(-1, wasVertical) {
						justVertical = true
					} else {
						goHistory(-1)
					}
				case "[B", "OB": // down: move down a line, else recall newer history
					if moveVertical(1, wasVertical) {
						justVertical = true
					} else {
						goHistory(1)
					}
				case "[C", "OC": // right
					if pos < len(buf) {
						pos++
						moveTo(layout(pos))
					}
				case "[D", "OD": // left
					if pos > 0 {
						pos--
						moveTo(layout(pos))
					}
				case "[H", "[1~", "[7~": // home
					pos = 0
					moveTo(layout(0))
				case "[F", "[4~", "[8~": // end
					pos = len(buf)
					moveTo(layout(pos))
				case "[3~": // delete
					deleteForward()
				case "[13;2~", "[13;2u", "[27;2;13~": // Shift-Enter (xterm/kitty)
					insert('\n')
				case "[13u", "[13;1u", "[27;1;13~", "[27;13~": // plain Enter reported as CSI
					// A terminal left in modifyOtherKeys / kitty keyboard mode reports
					// Enter as a CSI sequence instead of a bare CR. kbdEnhOff should have
					// turned that off, but handle it directly too so Enter always submits.
					if oddTrailingBackslash(string(buf)) {
						buf = buf[:len(buf)-1]
						pos = len(buf)
						insert('\n')
					} else {
						endInput()
						return string(buf), nil
					}
				default:
					// Terminals with the kitty keyboard protocol or xterm
					// modifyOtherKeys report editing keys as CSI-u / CSI-~ sequences
					// (optionally with a modifier field) instead of a bare byte, so a
					// plain Backspace can arrive as "[127u" and a modified Delete as
					// "[3;5~". Without these the keys did nothing and, on some
					// terminals, leaked their bytes onto the line. Match the family so
					// they still edit.
					switch csiEditKey(seq) {
					case "bs":
						backspace()
					case "del":
						deleteForward()
					}
				}
			}
		case r == '\r' || r == '\n':
			if paste {
				// CRLF in a paste is one newline; a lone LF is a newline too.
				if r == '\n' && sawCR {
					sawCR = false
					continue
				}
				sawCR = r == '\r'
				insert('\n')
				continue
			}
			if r == '\n' { // Ctrl-J: insert a newline without submitting
				insert('\n')
				continue
			}
			if oddTrailingBackslash(string(buf)) {
				buf = buf[:len(buf)-1]
				pos = len(buf)
				insert('\n')
				continue
			}
			endInput()
			return string(buf), nil
		case r == '\t':
			if paste {
				insert('\t')
				continue
			}
			from, repl, matches := completeAt(buf, pos)
			if len(matches) == 0 {
				fmt.Print("\a")
				continue
			}
			token := string(buf[from:pos])
			if repl != token {
				rest := append([]rune(nil), buf[pos:]...)
				buf = append(append([]rune{}, buf[:from]...), []rune(repl)...)
				buf = append(buf, rest...)
				pos = from + len([]rune(repl))
				redrawFrom(from)
				continue
			}
			if len(matches) == 1 {
				fmt.Print("\a")
				continue
			}
			endInput()
			shown := matches
			if len(shown) > 40 {
				shown = shown[:40]
			}
			for _, m := range shown {
				fmt.Println(dim + "  " + m + reset)
			}
			if len(matches) > 40 {
				fmt.Printf("%s  … %d more%s\n", dim, len(matches)-40, reset)
			}
			if boxed {
				fmt.Print(ruleStr + "\n")
			}
			fmt.Print(prompt)
			row, col = 0, start
			for _, x := range buf {
				echo(x)
			}
			moveTo(layout(pos))
			refreshBottom()
		case r == 0x12: // Ctrl-R: reverse history search
			if paste {
				continue
			}
			if s, ok := runISearch(); ok {
				setBuf(s) // render the accepted command on the prompt line
				endInput()
				return s, nil
			}
			refreshBottom() // cancelled: repaint the rule under the restored draft
		case r == 0x7f || r == '\b': // backspace
			if !paste {
				backspace()
			}
		case r == 0x01: // Ctrl-A: start of line
			if !paste {
				pos = 0
				moveTo(layout(0))
			}
		case r == 0x05: // Ctrl-E: end of line
			if !paste {
				pos = len(buf)
				moveTo(layout(pos))
			}
		case r == 0x17: // Ctrl-W: delete previous word
			if !paste {
				deleteWord()
			}
		case r == 0x04: // Ctrl-D
			if len(buf) == 0 {
				return "", io.EOF
			}
		case r == 0x15: // Ctrl-U: clear the whole submission
			if !paste {
				setBuf("")
				draft = ""
				histIdx = len(lr.history)
			}
		case r < 0x20: // ignore other control bytes
		default:
			insert(r)
		}
	}
}

// csiEditKey classifies a CSI sequence body (what readEscape returns, e.g.
// "[127u", "[127;5u", "[27;1;127~", or "[3;5~") as a backspace ("bs"), a forward
// delete ("del"), or neither (""). It covers the kitty keyboard protocol (CSI
// <codepoint> ;mod? u) and xterm modifyOtherKeys (CSI 27;mod;<codepoint> ~) as
// well as the classic modified tilde keys, so terminals that report editing keys
// as escape sequences instead of bare control bytes still edit the line.
func csiEditKey(seq string) string {
	if len(seq) < 2 || seq[0] != '[' {
		return ""
	}
	term := seq[len(seq)-1]
	fields := strings.Split(seq[1:len(seq)-1], ";")
	num := func(s string) int { n, _ := strconv.Atoi(s); return n }
	switch term {
	case 'u': // kitty: the first field is the key's unicode codepoint
		switch num(fields[0]) {
		case 127, 8: // DEL, BS
			return "bs"
		}
	case '~':
		// modifyOtherKeys wraps the codepoint as CSI 27 ; mod ; <cp> ~.
		if len(fields) >= 3 && num(fields[0]) == 27 {
			switch num(fields[len(fields)-1]) {
			case 127, 8:
				return "bs"
			}
			return ""
		}
		// Otherwise the first field is a classic tilde key number (3 = Delete).
		if num(fields[0]) == 3 {
			return "del"
		}
	}
	return ""
}

// visibleWidth counts the columns a prompt occupies: ANSI escape sequences are
// skipped and every remaining rune counts as one column (the editor's usual
// width assumption).
func visibleWidth(s string) int {
	w := 0
	const (
		text = iota
		esc  // just saw ESC
		csi  // inside ESC [ … , runs to its final byte
	)
	state := text
	for _, r := range s {
		switch state {
		case esc:
			if r == '[' {
				state = csi
			} else {
				state = text // two-byte escape (ESC c etc.) — done
			}
		case csi:
			if r >= 0x40 && r <= 0x7e { // final byte
				state = text
			}
		default:
			if r == 0x1b {
				state = esc
			} else {
				w++
			}
		}
	}
	return w
}

// readEscape consumes the rest of an escape sequence after the ESC byte and
// returns its body (e.g. "[200~" for a bracketed-paste start). It reads a CSI
// (ESC [) or SS3 (ESC O) sequence up to its final byte; anything else is
// returned as the single following rune so it can be ignored.
func (lr *lineReader) readEscape() string {
	b, err := lr.readRune()
	if err != nil {
		return ""
	}
	if b != '[' && b != 'O' {
		return string(b)
	}
	var sb strings.Builder
	sb.WriteRune(b)
	for {
		c, err := lr.readRune()
		if err != nil {
			break
		}
		sb.WriteRune(c)
		if c >= 0x40 && c <= 0x7e { // final byte of a CSI/SS3 sequence
			break
		}
	}
	return sb.String()
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func onoff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

func oneLine(s string) string { return strings.ReplaceAll(s, "\n", " ") }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
