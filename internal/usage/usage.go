// Package usage appends one line per model request to a JSONL log, so token use
// can be tracked across sessions even when the conversation itself is not saved
// (F5). Each line is self-contained: time, session, model, and token counts.
package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Record is one model request's token usage.
type Record struct {
	Time    string `json:"time"`
	Session string `json:"session"`
	Model   string `json:"model"`
	Input   int    `json:"input"`
	Output  int    `json:"output"`
	Cached  int    `json:"cached,omitempty"`
}

// DefaultPath is $CUBCODER_USAGE, else ~/.cubcoder/usage.jsonl.
func DefaultPath() (string, error) {
	if p := os.Getenv("CUBCODER_USAGE"); p != "" {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cubcoder", "usage.jsonl"), nil
}

// Append writes one record to path as a JSON line, creating the directory and
// file (0600 — it records activity, not secrets, but stays private) as needed.
func Append(path string, r Record) error {
	if r.Time == "" {
		r.Time = time.Now().UTC().Format(time.RFC3339)
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(data, '\n'))
	return err
}
