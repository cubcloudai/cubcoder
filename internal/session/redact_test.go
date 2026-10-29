package session

import (
	"bytes"
	"testing"
)

// TestRedactSecrets confirms a live key is scrubbed from a serialized session
// while short or empty values leave unrelated text intact (CC-11 backstop).
func TestRedactSecrets(t *testing.T) {
	old := SecretsFunc
	defer func() { SecretsFunc = old }()
	SecretsFunc = func() []string { return []string{"sk-longlived-key-123456", "", "tiny"} }

	in := []byte(`{"msg":"the key sk-longlived-key-123456 leaked; tiny stays"}`)
	out := redactSecrets(in)

	if bytes.Contains(out, []byte("sk-longlived-key-123456")) {
		t.Fatalf("key was not redacted: %s", out)
	}
	if !bytes.Contains(out, []byte("[REDACTED]")) {
		t.Fatalf("placeholder missing: %s", out)
	}
	// "tiny" is shorter than the 8-byte floor, so it must not be used to blank
	// out matching substrings elsewhere.
	if !bytes.Contains(out, []byte("tiny stays")) {
		t.Fatalf("short value wrongly redacted: %s", out)
	}
}

// TestRedactSecretsNoFunc is a no-op when no source is registered.
func TestRedactSecretsNoFunc(t *testing.T) {
	old := SecretsFunc
	defer func() { SecretsFunc = old }()
	SecretsFunc = nil
	in := []byte("untouched")
	if out := redactSecrets(in); !bytes.Equal(out, in) {
		t.Fatalf("redactSecrets changed data with no source: %s", out)
	}
}
