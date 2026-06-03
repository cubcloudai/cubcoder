// Package config resolves cubcoder settings. Precedence: flags > env >
// config file (~/.cubcoder/config.json or $CUBCODER_CONFIG) > defaults.
// MVP targets the local model via the LiteLLM gateway. Claude is added later.
package config

import (
	"encoding/json"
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

	// Claude (Anthropic) backend — used when the model name starts with "claude".
	AnthropicKey     string
	AnthropicBaseURL string
}

const (
	DefaultBaseURL          = "http://10.10.20.20:8080/v1"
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

type fileConfig struct {
	BaseURL          string `json:"base_url"`
	APIKey           string `json:"api_key"`
	Model            string `json:"model"`
	MaxTokens        int    `json:"max_tokens"`
	ContextLimit     int    `json:"context_limit"`
	MaxIters         int    `json:"max_iters"`
	AnthropicKey     string `json:"anthropic_api_key"`
	AnthropicBaseURL string `json:"anthropic_base_url"`
}

func loadFile() fileConfig {
	path := os.Getenv("CUBCODER_CONFIG")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return fileConfig{}
		}
		path = filepath.Join(home, ".cubcoder", "config.json")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fileConfig{}
	}
	var fc fileConfig
	_ = json.Unmarshal(data, &fc)
	return fc
}

// Load resolves config: explicit args > CUBCODER_* env > config file > defaults.
func Load(baseURL, apiKey, model, anthropicKey string, maxTokens, contextLimit, maxIters int, autoApprove bool) Config {
	fc := loadFile()
	return Config{
		BaseURL:          firstNonEmpty(baseURL, os.Getenv("CUBCODER_API_URL"), fc.BaseURL, DefaultBaseURL),
		APIKey:           firstNonEmpty(apiKey, os.Getenv("CUBCODER_API_KEY"), fc.APIKey),
		Model:            firstNonEmpty(model, os.Getenv("CUBCODER_MODEL"), fc.Model, DefaultModel),
		MaxTokens:        firstPositive(maxTokens, atoi(os.Getenv("CUBCODER_MAX_TOKENS")), fc.MaxTokens, DefaultMaxTokens),
		ContextLimit:     firstPositive(contextLimit, atoi(os.Getenv("CUBCODER_CONTEXT_LIMIT")), fc.ContextLimit), // 0 ⇒ backend default
		MaxIters:         firstPositive(maxIters, atoi(os.Getenv("CUBCODER_MAX_ITERS")), fc.MaxIters, DefaultMaxIters),
		AutoApprove:      autoApprove,
		AnthropicKey:     firstNonEmpty(anthropicKey, os.Getenv("CUBCODER_ANTHROPIC_KEY"), fc.AnthropicKey),
		AnthropicBaseURL: firstNonEmpty(os.Getenv("CUBCODER_ANTHROPIC_URL"), fc.AnthropicBaseURL, DefaultAnthropicBaseURL),
	}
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
