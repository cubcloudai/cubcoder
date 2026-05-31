// Package config resolves cubcoder settings. Precedence: flags > env >
// config file (~/.cubcoder/config.json or $CUBCODER_CONFIG) > defaults.
// MVP targets the local model via the LiteLLM gateway. Claude is added later.
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
)

type Config struct {
	BaseURL     string // LiteLLM/OpenAI-compatible base, ending in /v1
	APIKey      string // engagement virtual key
	Model       string
	AutoApprove bool // skip permission prompts for writes/commands
}

const (
	DefaultBaseURL = "http://10.10.20.20:8080/v1"
	DefaultModel   = "Qwen3.6-35B-A3B-FP8"
)

type fileConfig struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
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
func Load(baseURL, apiKey, model string, autoApprove bool) Config {
	fc := loadFile()
	return Config{
		BaseURL:     firstNonEmpty(baseURL, os.Getenv("CUBCODER_API_URL"), fc.BaseURL, DefaultBaseURL),
		APIKey:      firstNonEmpty(apiKey, os.Getenv("CUBCODER_API_KEY"), fc.APIKey),
		Model:       firstNonEmpty(model, os.Getenv("CUBCODER_MODEL"), fc.Model, DefaultModel),
		AutoApprove: autoApprove,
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
