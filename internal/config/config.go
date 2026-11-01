// Package config resolves cubcoder settings. Precedence: flags > env >
// config file (~/.cubcoder/config.json or $CUBCODER_CONFIG) > defaults.
// MVP targets the local model via the LiteLLM gateway. Claude is added later.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

type Config struct {
	BaseURL      string // LiteLLM/OpenAI-compatible base, ending in /v1
	APIKey       string // engagement virtual key
	Model        string
	MaxTokens    int  // output token cap per turn
	ContextLimit int  // total context window; 0 = use the backend's own default
	MaxIters     int  // max tool-loop iterations per request
	AutoApprove  bool // skip permission prompts for writes/commands
	NoThinking   bool // disable the model's reasoning/thinking (faster, fewer tokens)

	// CommandTimeout is the default run_command timeout in seconds; 0 keeps the
	// tools package's built-in default (120s). The model can raise it per call
	// with the tool's timeout argument, up to the tools package's cap.
	CommandTimeout int

	// Claude (Anthropic) backend — used when the model name starts with "claude".
	AnthropicKey     string
	AnthropicBaseURL string

	// SearchURL is the self-hosted SearXNG base the web_search tool queries.
	SearchURL string

	// WorkerCommitAuthor is the git author for worker commits (CC-10). A "%s" is
	// replaced with the worker name. Empty uses the orchestrator default; the
	// literal "user" keeps the user's own identity. Committer stays the user.
	WorkerCommitAuthor string

	// PreserveThinking keeps the model's reasoning within a request's tool loop
	// (CC-25). It grows the context, so it is off by default.
	PreserveThinking bool

	// Sampling overrides (CC-26). Nil leaves the per-mode model-card default.
	Temperature       *float64
	TopP              *float64
	TopK              *int
	PresencePenalty   *float64
	RepetitionPenalty *float64

	// Notify configures built-in desktop notifications (F3).
	Notify NotifyConfig
}

// NotifyConfig controls built-in desktop notifications (F3). Via is off, bell,
// osc (OSC 777), osc9 (OSC 9), or command (run Command with the title and text
// as arguments). AfterSeconds is the minimum turn length that notifies on end.
type NotifyConfig struct {
	Via          string `json:"via,omitempty"`
	AfterSeconds int    `json:"after_seconds,omitempty"`
	Command      string `json:"notify_command,omitempty"`
}

const (
	DefaultBaseURL          = "https://ma.cubcloud.ai/v1"
	DefaultModel            = "Qwen3.6-35B-A3B-FP8"
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	// DefaultMaxTokens overrides LiteLLM's 4096 fallback output cap, which
	// truncates file writes mid-call. The local Qwen model has a 262k context
	// with output guidance in the 32k–81k range; 32k keeps writes from
	// truncating while leaving the bulk of the window for input.
	DefaultMaxTokens = 32768
	// DefaultMaxIters bounds the tool loop per request. A single request can fan
	// out a lot — an orchestration turn spends iterations on delegate/wait calls
	// and then on hands-on edits — and a local model takes more, smaller steps
	// than a frontier one, so the cap is generous. It exists only as a
	// runaway-loop backstop, not a normal stopping point.
	DefaultMaxIters = 150
)

// FileConfig is the on-disk config (~/.cubcoder/config.json). Exported so the
// `login` and `config set` CLI commands can read, edit, and rewrite it without
// disturbing fields they don't touch.
type FileConfig struct {
	BaseURL          string `json:"base_url,omitempty"`
	APIKey           string `json:"api_key,omitempty"`
	Model            string `json:"model,omitempty"`
	MaxTokens        int    `json:"max_tokens,omitempty"`
	ContextLimit     int    `json:"context_limit,omitempty"`
	MaxIters         int    `json:"max_iters,omitempty"`
	CommandTimeout   int    `json:"command_timeout,omitempty"`
	NoThinking       bool   `json:"no_thinking,omitempty"`
	AnthropicKey     string `json:"anthropic_api_key,omitempty"`
	AnthropicBaseURL string `json:"anthropic_base_url,omitempty"`
	SearchURL        string `json:"search_url,omitempty"`

	// ProtectedPaths are glob patterns the write tools refuse to modify (locked
	// tests, generated files). A slashless pattern matches a basename anywhere.
	ProtectedPaths []string `json:"protected_paths,omitempty"`

	// WorkerCommitAuthor overrides the git author for worker commits (CC-10).
	WorkerCommitAuthor string `json:"worker_commit_author,omitempty"`

	// PreserveThinking keeps reasoning within a request's tool loop (CC-25).
	PreserveThinking bool `json:"preserve_thinking,omitempty"`

	// Sampling overrides (CC-26); nil uses the per-mode model-card default.
	Temperature       *float64 `json:"temperature,omitempty"`
	TopP              *float64 `json:"top_p,omitempty"`
	TopK              *int     `json:"top_k,omitempty"`
	PresencePenalty   *float64 `json:"presence_penalty,omitempty"`
	RepetitionPenalty *float64 `json:"repetition_penalty,omitempty"`

	// Hooks maps a lifecycle event name (pre_tool, post_tool, turn_end, …) to the
	// commands fired on it (F1). Round-tripped here so `config set` never drops
	// it; the hooks package consumes it.
	Hooks map[string][]HookEntry `json:"hooks,omitempty"`

	// Notify configures built-in desktop notifications (F3).
	Notify *NotifyConfig `json:"notify,omitempty"`

	// MCPServers are stdio MCP servers to spawn; their tools join the tool list
	// (F14). Keyed by a short name used to namespace the tools.
	MCPServers map[string]MCPServer `json:"mcp_servers,omitempty"`

	// Profiles are named backend presets the user switches between without
	// re-entering each value (/profile in the REPL, -profile at launch).
	Profiles map[string]Profile `json:"profiles,omitempty"`

	// LastProfile is the profile last switched to or saved in the REPL. On the
	// next launch, when no -profile flag is given, cubcoder restores it so the
	// session reopens on the backend the user last chose instead of the defaults.
	LastProfile string `json:"last_profile,omitempty"`
}

// HookEntry is one command fired on a lifecycle event (F1). Match, for tool
// events (pre_tool/post_tool), is a regexp tested against the tool name; empty
// matches every tool. Timeout is in seconds (0 uses a default). Fail "closed"
// makes a pre_tool hook that errors or times out refuse the call instead of
// allowing it.
type HookEntry struct {
	Match   string `json:"match,omitempty"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
	Fail    string `json:"fail,omitempty"`
}

// MCPServer is one stdio MCP server cubcoder spawns (F14): the command to run,
// its arguments, and extra environment variables.
type MCPServer struct {
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// Profile is a saved backend: the endpoint, model, and key(s) that together
// point cubcoder at one model. Switching profiles swaps all of them at once, so
// moving between, say, Qwen on one gateway and another model on a different box
// is one command instead of three config edits. A blank field inherits the
// live value, so a model-only profile can ride the current endpoint.
type Profile struct {
	BaseURL      string `json:"base_url,omitempty"`
	Model        string `json:"model,omitempty"`
	APIKey       string `json:"api_key,omitempty"`
	AnthropicKey string `json:"anthropic_api_key,omitempty"`
}

// HasProfile reports whether the config file defines a profile by this name.
func HasProfile(name string) bool {
	fc, _ := LoadFile()
	_, ok := fc.Profiles[name]
	return ok
}

// Path is the config file location: $CUBCODER_CONFIG if set, else
// ~/.cubcoder/config.json.
func Path() (string, error) {
	if p := os.Getenv("CUBCODER_CONFIG"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cubcoder", "config.json"), nil
}

// LoadFile reads the config file for editing. A missing file is not an error:
// it returns a zero FileConfig so callers can populate and Save it. A malformed
// file is an error so `config set` never silently clobbers it.
func LoadFile() (FileConfig, error) {
	path, err := Path()
	if err != nil {
		return FileConfig{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return FileConfig{}, nil
		}
		return FileConfig{}, err
	}
	var fc FileConfig
	if err := json.Unmarshal(data, &fc); err != nil {
		return FileConfig{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return fc, nil
}

// Save writes fc to the config file as indented JSON, creating ~/.cubcoder
// (0700) and the file (0600) since it holds API keys. Returns the path written.
func (fc FileConfig) Save() (string, error) {
	path, err := Path()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(fc, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// SetField sets one field by its JSON name (e.g. "api_key", "model",
// "max_tokens"). Int fields parse their value; an unknown field is an error.
func (fc *FileConfig) SetField(name, value string) error {
	switch name {
	case "base_url":
		fc.BaseURL = value
	case "api_key":
		fc.APIKey = value
	case "model":
		fc.Model = value
	case "anthropic_api_key":
		fc.AnthropicKey = value
	case "anthropic_base_url":
		fc.AnthropicBaseURL = value
	case "search_url":
		fc.SearchURL = value
	case "worker_commit_author":
		fc.WorkerCommitAuthor = value
	case "no_thinking":
		b, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("no_thinking must be a boolean (true/false): %w", err)
		}
		fc.NoThinking = b
	case "preserve_thinking":
		b, err := strconv.ParseBool(value)
		if err != nil {
			return fmt.Errorf("preserve_thinking must be a boolean (true/false): %w", err)
		}
		fc.PreserveThinking = b
	case "temperature", "top_p", "presence_penalty", "repetition_penalty":
		f, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return fmt.Errorf("%s must be a number: %w", name, err)
		}
		switch name {
		case "temperature":
			fc.Temperature = &f
		case "top_p":
			fc.TopP = &f
		case "presence_penalty":
			fc.PresencePenalty = &f
		case "repetition_penalty":
			fc.RepetitionPenalty = &f
		}
	case "top_k":
		n, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("top_k must be an integer: %w", err)
		}
		fc.TopK = &n
	case "max_tokens", "context_limit", "max_iters", "command_timeout":
		n, err := strconv.Atoi(value)
		if err != nil {
			return fmt.Errorf("%s must be an integer: %w", name, err)
		}
		switch name {
		case "max_tokens":
			fc.MaxTokens = n
		case "context_limit":
			fc.ContextLimit = n
		case "max_iters":
			fc.MaxIters = n
		case "command_timeout":
			fc.CommandTimeout = n
		}
	default:
		return fmt.Errorf("unknown field %q (api_key, model, base_url, anthropic_api_key, anthropic_base_url, search_url, worker_commit_author, no_thinking, preserve_thinking, temperature, top_p, top_k, presence_penalty, repetition_penalty, max_tokens, context_limit, max_iters, command_timeout)", name)
	}
	return nil
}

func loadFile() FileConfig {
	fc, _ := LoadFile()
	return fc
}

// Load resolves config. Precedence: explicit args > CUBCODER_* env > the named
// profile (when set) > config file > defaults. A profile named but not defined
// contributes nothing (its fields are empty), so resolution falls through to
// the file and defaults as usual.
func Load(baseURL, apiKey, model, anthropicKey, profile string, maxTokens, contextLimit, maxIters, commandTimeout int, autoApprove, noThinking bool) Config {
	fc := loadFile()
	pr := fc.Profiles[profile] // zero Profile when profile is "" or unknown
	return Config{
		BaseURL:        firstNonEmpty(baseURL, os.Getenv("CUBCODER_API_URL"), pr.BaseURL, fc.BaseURL, DefaultBaseURL),
		APIKey:         firstNonEmpty(apiKey, os.Getenv("CUBCODER_API_KEY"), pr.APIKey, fc.APIKey),
		Model:          firstNonEmpty(model, os.Getenv("CUBCODER_MODEL"), pr.Model, fc.Model, DefaultModel),
		MaxTokens:      firstPositive(maxTokens, atoi(os.Getenv("CUBCODER_MAX_TOKENS")), fc.MaxTokens, DefaultMaxTokens),
		ContextLimit:   firstPositive(contextLimit, atoi(os.Getenv("CUBCODER_CONTEXT_LIMIT")), fc.ContextLimit), // 0 ⇒ backend default
		MaxIters:       firstPositive(maxIters, atoi(os.Getenv("CUBCODER_MAX_ITERS")), fc.MaxIters, DefaultMaxIters),
		CommandTimeout: firstPositive(commandTimeout, atoi(os.Getenv("CUBCODER_COMMAND_TIMEOUT")), fc.CommandTimeout), // 0 ⇒ tools default
		AutoApprove:    autoApprove,
		// A bool can't distinguish "unset" from "false", so any source asking to
		// disable thinking wins (re-enable at runtime with /think on).
		NoThinking:       noThinking || envBool("CUBCODER_NO_THINKING") || fc.NoThinking,
		AnthropicKey:     firstNonEmpty(anthropicKey, os.Getenv("CUBCODER_ANTHROPIC_KEY"), pr.AnthropicKey, fc.AnthropicKey),
		AnthropicBaseURL: firstNonEmpty(os.Getenv("CUBCODER_ANTHROPIC_URL"), fc.AnthropicBaseURL, DefaultAnthropicBaseURL),
		// Empty leaves the tools package on its built-in DefaultSearchURL; main
		// injects this via tools.SetSearchURL, which ignores a blank value.
		SearchURL:          firstNonEmpty(os.Getenv("CUBCODER_SEARCH_URL"), fc.SearchURL),
		WorkerCommitAuthor: firstNonEmpty(os.Getenv("CUBCODER_WORKER_AUTHOR"), fc.WorkerCommitAuthor),
		PreserveThinking:   fc.PreserveThinking || envBool("CUBCODER_PRESERVE_THINKING"),
		Temperature:        firstFloatPtr(envFloatPtr("CUBCODER_TEMPERATURE"), fc.Temperature),
		TopP:               firstFloatPtr(envFloatPtr("CUBCODER_TOP_P"), fc.TopP),
		TopK:               firstIntPtr(envIntPtr("CUBCODER_TOP_K"), fc.TopK),
		PresencePenalty:    firstFloatPtr(envFloatPtr("CUBCODER_PRESENCE_PENALTY"), fc.PresencePenalty),
		RepetitionPenalty:  firstFloatPtr(envFloatPtr("CUBCODER_REPETITION_PENALTY"), fc.RepetitionPenalty),
		Notify:             notifyFrom(fc.Notify),
	}
}

// notifyFrom resolves the notify config, letting CUBCODER_NOTIFY override the
// delivery method (handy for a quick one-off).
func notifyFrom(fc *NotifyConfig) NotifyConfig {
	var n NotifyConfig
	if fc != nil {
		n = *fc
	}
	if v := os.Getenv("CUBCODER_NOTIFY"); v != "" {
		n.Via = v
	}
	return n
}

func envFloatPtr(name string) *float64 {
	v := os.Getenv(name)
	if v == "" {
		return nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return nil
	}
	return &f
}

func envIntPtr(name string) *int {
	v := os.Getenv(name)
	if v == "" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil
	}
	return &n
}

func firstFloatPtr(a, b *float64) *float64 {
	if a != nil {
		return a
	}
	return b
}

func firstIntPtr(a, b *int) *int {
	if a != nil {
		return a
	}
	return b
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

// atoi parses an int, returning 0 on empty/invalid input.
func atoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}

// envBool reads a boolean env var, treating an empty or invalid value as false.
func envBool(name string) bool {
	b, err := strconv.ParseBool(os.Getenv(name))
	return err == nil && b
}
