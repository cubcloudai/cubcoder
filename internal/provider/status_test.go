package provider

import (
	"strings"
	"testing"
)

// TestStatusError checks that an auth failure never echoes the key (CC-21): a
// 401/403 drops the body entirely, and any other status keeps the body but
// scrubs the key from it.
func TestStatusError(t *testing.T) {
	key := "sk-supersecret-abcdef123456"

	for _, status := range []int{401, 403} {
		body := []byte(`{"error":"authentication failed for key sk-...56 (hash 9f8e)"}`)
		err := statusError("model", status, body, key)
		msg := err.Error()
		if !strings.Contains(msg, "invalid or missing API key") {
			t.Errorf("status %d: want clean message, got %q", status, msg)
		}
		if strings.Contains(msg, "hash") || strings.Contains(msg, "sk-") {
			t.Errorf("status %d: body leaked into error: %q", status, msg)
		}
	}

	// A non-auth status keeps the detail but redacts the key if it appears.
	err := statusError("model", 500, []byte("upstream error near "+key+" end"), key)
	msg := err.Error()
	if strings.Contains(msg, key) {
		t.Errorf("500 error leaked the key: %q", msg)
	}
	if !strings.Contains(msg, "[REDACTED]") || !strings.Contains(msg, "upstream error") {
		t.Errorf("500 error should keep detail and redact the key: %q", msg)
	}
}
