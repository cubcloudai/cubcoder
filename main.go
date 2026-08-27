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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"cubcoder/internal/agent"
	"cubcoder/internal/banner"
	"cubcoder/internal/config"
	"cubcoder/internal/orchestrator"
	"cubcoder/internal/provider"
	"cubcoder/internal/session"
	"cubcoder/internal/tools"
)

// spinner is an in-place progress indicator. Start/Stop are called from a
// single goroutine (the agent loop), so they need no locking between them; the
// only concurrency is the ticker goroutine, which Stop joins before returning.
type spinner struct {
	enabled bool
	stop    chan struct{}
	done    chan struct{}
}

func (s *spinner) Start(label string) {
	if !s.enabled {
		return
	}
	s.Stop() // clear any previous
	s.stop = make(chan struct{})
	s.done = make(chan struct{})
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
			fmt.Printf("\r%c %s%s…%s %s", frames[i%len(frames)], dim, label, reset, time.Since(start).Round(time.Second))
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

// version is set at build time via -ldflags "-X main.version=...".
var version = "dev"

const (
	dim    = "\033[2m"
	cyan   = "\033[36m"
	green  = "\033[32m"
	red    = "\033[31m"
	yellow = "\033[33m"
	reset  = "\033[0m"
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
		}
	}

	var (
		url         = flag.String("url", "", "LiteLLM/OpenAI-compatible base URL (env CUBCODER_API_URL)")
		key         = flag.String("key", "", "API key (env CUBCODER_API_KEY)")
		model       = flag.String("model", "", "model name (env CUBCODER_MODEL); a claude-* name uses the Claude backend")
		anthKey     = flag.String("anthropic-key", "", "Anthropic API key (env CUBCODER_ANTHROPIC_KEY)")
		maxTokens   = flag.Int("max-tokens", 0, "output token cap per turn (env CUBCODER_MAX_TOKENS; default 32768)")
		ctxLimit    = flag.Int("context-limit", 0, "total context window; caps output to fit (env CUBCODER_CONTEXT_LIMIT; default per backend)")
		maxIters    = flag.Int("max-iters", 0, "max tool-loop iterations per request (env CUBCODER_MAX_ITERS; default 150)")
		cmdTimeout  = flag.Int("command-timeout", 0, "default run_command timeout in seconds (env CUBCODER_COMMAND_TIMEOUT; default 120)")
		yes         = flag.Bool("yes", false, "auto-approve file writes and commands (no prompts)")
		label       = flag.String("label", "", "label this window: set the terminal title (also /label in the REPL)")
		contFlag    = flag.Bool("continue", false, "resume the most recent session started in this directory")
		resumeID    = flag.String("resume", "", "resume a saved session by id (or unique prefix; see `cubcoder sessions`)")
		noSave      = flag.Bool("no-save", false, "don't save this session to ~/.cubcoder/sessions (env CUBCODER_NO_SAVE=1)")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	var attachPaths stringList
	flag.Var(&attachPaths, "attach", "attach a document (text, PDF, or image) to the first prompt; repeatable (also /attach in the REPL)")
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

	cfg := config.Load(*url, *key, *model, *anthKey, *maxTokens, *ctxLimit, *maxIters, *cmdTimeout, *yes)
	tools.SetSearchURL(cfg.SearchURL) // empty keeps the built-in default
	// Before any registry is built: the run_command description quotes the default.
	tools.SetCommandTimeout(time.Duration(cfg.CommandTimeout) * time.Second)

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
	// An agents.md in the working directory carries repo-specific instructions.
	// It rides the system prompt so it survives /reset and compaction. Workers
	// load it from their own worktree: a tracked agents.md is checked out there.
	agentsName, agentsBlock := agent.ProjectInstructions(cwd)
	makeWorker := func(worktree string) (*agent.Agent, error) {
		wp, err := buildProvider(cfg, cfg.Model)
		if err != nil {
			return nil, err
		}
		_, wBlock := agent.ProjectInstructions(worktree)
		w := agent.NewWithSystem(wp, tools.NewIn(worktree), agent.SystemPrompt+wBlock)
		if cfg.MaxIters > 0 {
			w.MaxIters = cfg.MaxIters
		}
		w.Confirm = func(string, string) bool { return true }
		return w, nil
	}
	coord := orchestrator.New(cwd, makeWorker)
	coord.OnProgress = (&liveStatus{enabled: isTerminal(os.Stdout)}).render

	// The lead runs commands interactively when attached to a terminal, so a
	// command that prompts (sudo, ssh) can read the user's input. Off a tty
	// (piped stdin, output redirected) commands stay captured and
	// non-interactive. Worker agents are never interactive — they run
	// concurrently and must not touch the terminal.
	var leadTools *tools.Registry
	var con *tools.Console // non-nil only for the interactive lead session
	if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		con = &tools.Console{Out: os.Stdout}
		leadTools = tools.NewInteractive("", con)
	} else {
		leadTools = tools.New()
	}
	for _, t := range orchestrator.Tools(coord) {
		leadTools.Register(t)
	}
	ag := agent.NewWithSystem(p, leadTools, orchestrator.LeadSystemPrompt+agentsBlock)
	if cfg.MaxIters > 0 {
		ag.MaxIters = cfg.MaxIters
	}
	ag.Spinner = &spinner{enabled: isTerminal(os.Stdout)}
	stdin := &lineReader{in: bufio.NewReader(os.Stdin)}

	// Let interactive commands ask the user a yes/no question through the
	// REPL's reader — used to offer remembering a typed sudo password for the
	// session (see the sudo watch in internal/tools).
	if con != nil {
		con.Ask = func(q string) bool {
			stdin.inject(activeEsc.Pause()) // the prompt owns the terminal now
			defer activeEsc.Resume()
			line, _ := stdin.ReadLine(fmt.Sprintf("%s%s [y/N] %s", green, q, reset))
			s := strings.ToLower(strings.TrimSpace(line))
			return s == "y" || s == "yes"
		}
		// Interactive commands (sudo, ssh) pump /dev/tty into the child; the
		// Esc watcher must not race them for keystrokes.
		con.SuspendInput = func() func() {
			stdin.inject(activeEsc.Pause())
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
	}

	ag.OnText = func(delta string) { fmt.Print(delta) }
	ag.OnToolCall = func(name, args string) {
		fmt.Printf("%s→ %s%s %s%s%s\n", cyan, name, reset, dim, truncate(oneLine(args), 100), reset)
	}
	ag.OnToolResult = func(name, result string) {
		fmt.Printf("%s  %s%s\n", dim, truncate(oneLine(result), 120), reset)
	}
	ag.Confirm = func(name, args string) bool {
		if cfg.AutoApprove {
			return true
		}
		stdin.inject(activeEsc.Pause()) // the prompt owns the terminal now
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
	if len(flag.Args()) == 0 && isTerminal(os.Stdout) && banner.Supported() {
		fmt.Println(banner.Splash("cubcoder", version))
		fmt.Printf("%s%s (%s)%s\n", dim, p.Name(), cfg.BaseURL, reset)
	} else {
		fmt.Printf("%scubcoder %s%s  %s%s (%s)%s\n", cyan, version, reset, dim, p.Name(), cfg.BaseURL, reset)
	}
	if agentsName != "" {
		fmt.Printf("%sproject instructions loaded from %s%s\n", dim, agentsName, reset)
	}
	preflight(p)

	// Session persistence: every completed turn is written to
	// ~/.cubcoder/sessions/<id>.json so the conversation survives exit and can
	// be picked up with -continue / -resume. Worker agents are not persisted;
	// their work lives on their branches.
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
		sess = loaded
		if loaded.Cwd != cwd {
			fmt.Fprintf(os.Stderr, "%swarning: session %s was recorded in %s; relative paths in it may not match this directory%s\n", yellow, loaded.ID, loaded.Cwd, reset)
		}
		fmt.Printf("%sresumed session %s — %s (%d messages, last active %s)%s\n", dim, loaded.ID, loaded.Title, len(loaded.Messages)-1, ago(loaded.Updated), reset)
	}
	persist := func() {
		if !saving {
			return
		}
		sess.Model = cfg.Model
		sess.Messages = ag.Messages()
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

	// One-shot mode: prompt passed as args.
	if args := flag.Args(); len(args) > 0 {
		run(ag, stdin, strings.Join(args, " "))
		persist()
		reportExit(coord)
		return
	}

	// Interactive REPL. On a tty, switch input to raw mode so we can read a
	// pasted multi-line block as one submission (bracketed paste) and echo
	// keystrokes ourselves, instead of the kernel splitting input at each
	// newline and echoing the paste markers as literal text. A signal handler
	// and a defer both restore the terminal so we never leave it raw.
	fmt.Println(dim + "interactive — type a request; Esc interrupts a running turn, /reset to clear, /help, Ctrl-D to exit" + reset)
	if isTerminal(os.Stdin) {
		if restore, ok := makeRawInput(os.Stdin.Fd()); ok {
			stdin.raw = true
			fmt.Print(pasteOn)
			cleanup := func() { fmt.Print(pasteOff); restore(); title.Clear() }
			defer cleanup()
			sigs := make(chan os.Signal, 1)
			signal.Notify(sigs, os.Interrupt)
			go func() { <-sigs; cleanup(); os.Exit(130) }()
		}
	}
	hot := false // tracks whether we've already warned about a near-full context
	for {
		line, err := stdin.ReadLine(cyan + "› " + reset)
		if errors.Is(err, errEsc) {
			continue // Esc at an empty prompt: nothing to interrupt, just reprompt
		}
		if err != nil { // EOF
			fmt.Println()
			reportExit(coord)
			return
		}
		line = strings.TrimSpace(line)
		switch {
		case line == "":
			continue
		case line == "exit" || line == "quit":
			reportExit(coord)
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
			sess = loaded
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
		case line == "/status":
			printStatus(ag, cfg, coord)
			if saving {
				fmt.Printf("%ssession  %s%s\n", dim, sess.ID, reset)
			} else {
				fmt.Printf("%ssession  not saved (-no-save)%s\n", dim, reset)
			}
			continue
		case line == "/help":
			fmt.Println(dim + "  /reset         clear the conversation\n  /compact       shrink the conversation now (evict stale reads, summarize old turns)\n  /status        model, context usage, session id, and workers\n  /sessions      list saved sessions (this directory marked *)\n  /resume [id]   load a saved session (latest for this directory when no id)\n  /model [name]  show or switch model\n  /login         set API key + model, saved to ~/.cubcoder/config.json\n  /auto [on|off] toggle confirmation prompts\n  /attach <path> attach a document (text, PDF, or image) to your next message\n  /attach        list staged attachments (/attach clear to drop them)\n  /sudo [forget] show or forget the remembered sudo password\n  /label <text>  label this window (sets the terminal title; /label clear to undo)\n  /agents        list worker agents and their status\n  /agent <id>    show one worker's full log\n  /stop <id>     stop a running worker\n  /agents clean  remove all worker worktrees and branches\n  /help          this help\n  exit           quit\n  Esc            interrupt the running turn (conversation kept)\n  Ctrl-C         quit immediately" + reset)
			continue
		}
		run(ag, stdin, line)
		persist()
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

func run(ag *agent.Agent, in *lineReader, input string) {
	ctx := context.Background()
	// Esc-to-interrupt needs the raw-mode REPL: off a tty (one-shot, piped)
	// there is no live keystroke stream to watch, and Ctrl-C already covers
	// aborting a script.
	if in != nil && in.raw {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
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
	if err := ag.Run(ctx, input); err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Println(dim + "(interrupted — conversation kept; send a new message to continue)" + reset)
			return
		}
		fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
	}
}

// preview renders what a mutating tool will do, before the confirm prompt.
func preview(name, args string) string {
	var b strings.Builder
	switch name {
	case "write_file":
		var a struct{ Path, Content string }
		_ = json.Unmarshal([]byte(args), &a)
		fmt.Fprintf(&b, "%swrite %s%s\n", yellow, a.Path, reset)
		for _, ln := range head(a.Content, 14) {
			fmt.Fprintf(&b, "%s+ %s%s\n", green, ln, reset)
		}
	case "edit_file":
		var a struct{ Path, Search, Replace string }
		_ = json.Unmarshal([]byte(args), &a)
		fmt.Fprintf(&b, "%sedit %s%s\n", yellow, a.Path, reset)
		for _, ln := range head(a.Search, 10) {
			fmt.Fprintf(&b, "%s- %s%s\n", red, ln, reset)
		}
		for _, ln := range head(a.Replace, 10) {
			fmt.Fprintf(&b, "%s+ %s%s\n", green, ln, reset)
		}
	case "run_command":
		var a struct{ Command string }
		_ = json.Unmarshal([]byte(args), &a)
		fmt.Fprintf(&b, "%s$ %s%s\n", yellow, a.Command, reset)
	}
	return b.String()
}

func head(s string, n int) []string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = append(lines[:n], fmt.Sprintf("… (%d more lines)", len(lines)-n))
	}
	return lines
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

// lineReader reads one submission at a time. On a tty it runs in raw mode and
// echoes keystrokes itself: a bracketed paste is treated as literal text whose
// internal newlines are kept rather than submitting the line, which is what
// lets multi-line pastes arrive as a single request. Off a tty (pipe / one-shot
// stdin) it falls back to plain line-buffered reads.
type lineReader struct {
	in      *bufio.Reader
	raw     bool
	pending []byte // type-ahead handed back by the Esc watcher; drained first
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
	fmt.Print(prompt)
	if !lr.raw {
		return lr.in.ReadString('\n')
	}
	width := termWidth(os.Stdin.Fd())
	if width <= 0 {
		// Unknown width: input never hard-wraps, so wrap-crossing can't be
		// tracked, but erasing across pasted newlines still works.
		width = 1 << 30
	}
	start := visibleWidth(prompt) % width
	var buf []rune
	paste := false
	row, col := 0, start // cursor, relative to the row input starts on

	// echo prints r and advances the tracked cursor. A rune that fills the
	// last column is followed by an explicit newline so the cursor's position
	// stays deterministic instead of depending on the terminal's pending-wrap
	// behavior; the screen then matches replay() rune for rune.
	echo := func(r rune) {
		if r == '\n' {
			fmt.Print("\n") // ONLCR (OPOST kept on) adds the carriage return
			row, col = row+1, 0
			return
		}
		fmt.Print(string(r))
		col++
		if col >= width {
			fmt.Print("\n")
			row, col = row+1, 0
		}
	}
	// replay recomputes where the cursor lands after buf, using the same
	// advance rules as echo.
	replay := func() (r, c int) {
		r, c = 0, start
		for _, x := range buf {
			if x == '\n' {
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
	// erase moves the cursor back to the end of the (already shortened)
	// buffer — up rows if needed — and clears from there to end of screen.
	erase := func() {
		r, c := replay()
		if n := row - r; n > 0 {
			fmt.Printf("\033[%dA", n)
		}
		fmt.Printf("\033[%dG\033[J", c+1) // CHA is 1-based
		row, col = r, c
	}

	for {
		r, err := lr.readRune()
		if err != nil {
			if len(buf) > 0 {
				return string(buf), nil
			}
			return "", err
		}
		switch {
		case r == 0x1b: // ESC: the Escape key, a paste marker, or another sequence
			// A bare Escape returns errEsc so callers can act on it. Before this,
			// readEscape blocked on the next byte and silently swallowed the
			// user's following keystroke as a phantom "sequence body".
			if lr.bareEsc() {
				fmt.Print("\n")
				return "", errEsc
			}
			switch lr.readEscape() {
			case pasteStart:
				paste = true
			case pasteEnd:
				paste = false
			}
			// other sequences (arrow keys, etc.) are ignored
		case r == '\r' || r == '\n':
			if paste { // a newline inside a paste is content, not submit
				buf = append(buf, '\n')
				echo('\n')
				continue
			}
			fmt.Print("\n")
			return string(buf), nil
		case r == 0x7f || r == '\b': // backspace
			if !paste && len(buf) > 0 {
				buf = buf[:len(buf)-1]
				erase()
			}
		case r == 0x04: // Ctrl-D
			if len(buf) == 0 {
				return "", io.EOF
			}
		case r == 0x15: // Ctrl-U: clear the whole submission
			if !paste {
				buf = buf[:0]
				erase()
			}
		case r < 0x20: // ignore other control bytes
		default:
			buf = append(buf, r)
			echo(r)
		}
	}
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
