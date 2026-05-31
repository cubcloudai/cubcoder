// cubcoder — a local coding agent that drives the CubCloud local model (via
// the LiteLLM gateway) with a Claude-Code-style tool loop. Single static
// binary; ships on client VMs. MVP: local model only.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"cubcoder/internal/agent"
	"cubcoder/internal/config"
	"cubcoder/internal/provider"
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
		frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		i := 0
		for {
			select {
			case <-s.stop:
				fmt.Print("\r\033[K") // clear the line
				close(s.done)
				return
			case <-t.C:
				fmt.Printf("\r%s%c %s…%s", dim, frames[i%len(frames)], label, reset)
				i++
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
	var (
		url         = flag.String("url", "", "LiteLLM/OpenAI-compatible base URL (env CUBCODER_API_URL)")
		key         = flag.String("key", "", "API key (env CUBCODER_API_KEY)")
		model       = flag.String("model", "", "model name (env CUBCODER_MODEL); a claude-* name uses the Claude backend")
		anthKey     = flag.String("anthropic-key", "", "Anthropic API key (env CUBCODER_ANTHROPIC_KEY)")
		maxTokens   = flag.Int("max-tokens", 0, "output token cap per turn (env CUBCODER_MAX_TOKENS; default 32768)")
		ctxLimit    = flag.Int("context-limit", 0, "total context window; caps output to fit (env CUBCODER_CONTEXT_LIMIT; default per backend)")
		yes         = flag.Bool("yes", false, "auto-approve file writes and commands (no prompts)")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println("cubcoder", version)
		return
	}

	cfg := config.Load(*url, *key, *model, *anthKey, *maxTokens, *ctxLimit, *yes)

	p, err := buildProvider(cfg, cfg.Model)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%serror: %v%s\n", red, err, reset)
		os.Exit(1)
	}
	ag := agent.New(p, tools.New())
	ag.Spinner = &spinner{enabled: isTerminal(os.Stdout)}
	stdin := bufio.NewReader(os.Stdin)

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
		fmt.Print(preview(name, args))
		fmt.Printf("%sallow %s? [y/N, a=always] %s", green, name, reset)
		line, _ := stdin.ReadString('\n')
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

	fmt.Printf("%scubcoder %s%s  %s%s (%s)%s\n", cyan, version, reset, dim, p.Name(), cfg.BaseURL, reset)

	// One-shot mode: prompt passed as args.
	if args := flag.Args(); len(args) > 0 {
		run(ag, strings.Join(args, " "))
		return
	}

	// Interactive REPL.
	fmt.Println(dim + "interactive — type a request; /reset to clear, /help, Ctrl-D to exit" + reset)
	for {
		fmt.Print(cyan + "› " + reset)
		line, err := stdin.ReadString('\n')
		if err != nil { // EOF
			fmt.Println()
			return
		}
		line = strings.TrimSpace(line)
		switch {
		case line == "":
			continue
		case line == "exit" || line == "quit":
			return
		case line == "/reset":
			ag.Reset()
			fmt.Println(dim + "(conversation reset)" + reset)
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
		case line == "/help":
			fmt.Println(dim + "  /reset        clear the conversation\n  /model [name] show or switch model\n  /auto [on|off] toggle confirmation prompts\n  /help         this help\n  exit          quit" + reset)
			continue
		}
		run(ag, line)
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
	if cfg.APIKey == "" {
		fmt.Fprintln(os.Stderr, dim+"warning: no LiteLLM key set (use -key or CUBCODER_API_KEY)"+reset)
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

func run(ag *agent.Agent, input string) {
	if err := ag.Run(context.Background(), input); err != nil {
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
