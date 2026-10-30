package notify

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"cubcoder/internal/config"
)

func TestOSCNotification(t *testing.T) {
	var buf bytes.Buffer
	n := New(config.NotifyConfig{Via: "osc"}, &buf, true, true)
	n.Notify("Done: 3 tools")
	out := buf.String()
	if !strings.HasPrefix(out, "\033]777;notify;cubcoder;") || !strings.HasSuffix(out, "\a") {
		t.Fatalf("OSC 777 escape wrong: %q", out)
	}
	if !strings.Contains(out, "Done: 3 tools") {
		t.Fatalf("text missing: %q", out)
	}
}

func TestBellOnlyToTerminal(t *testing.T) {
	var buf bytes.Buffer
	// Not a terminal: bell/osc must be suppressed so piped output isn't corrupted.
	n := New(config.NotifyConfig{Via: "bell"}, &buf, true, false)
	n.Notify("x")
	if buf.Len() != 0 {
		t.Fatalf("bell should be suppressed off a terminal, got %q", buf.String())
	}
	// A terminal: bell fires.
	buf.Reset()
	n = New(config.NotifyConfig{Via: "bell"}, &buf, true, true)
	n.Notify("x")
	if buf.String() != "\a" {
		t.Fatalf("bell should fire on a terminal, got %q", buf.String())
	}
}

func TestOffAndDisabled(t *testing.T) {
	var buf bytes.Buffer
	for _, via := range []string{"", "off"} {
		n := New(config.NotifyConfig{Via: via}, &buf, true, true)
		n.Notify("x")
	}
	// Master switch off (one-shot): even via=osc stays silent.
	n := New(config.NotifyConfig{Via: "osc"}, &buf, false, true)
	n.Notify("x")
	if buf.Len() != 0 {
		t.Fatalf("off/disabled should emit nothing, got %q", buf.String())
	}
}

func TestTurnEndedDurationGate(t *testing.T) {
	var buf bytes.Buffer
	n := New(config.NotifyConfig{Via: "osc", AfterSeconds: 20}, &buf, true, true)
	n.TurnEnded(2*time.Second, "short") // under the threshold: nothing
	if buf.Len() != 0 {
		t.Fatalf("short turn should not notify, got %q", buf.String())
	}
	n.TurnEnded(30*time.Second, "long") // over: notifies
	if !strings.Contains(buf.String(), "long") {
		t.Fatalf("long turn should notify, got %q", buf.String())
	}
}

func TestDefaultAfterSeconds(t *testing.T) {
	n := New(config.NotifyConfig{Via: "osc"}, &bytes.Buffer{}, true, true)
	if n.After() != DefaultAfterSeconds*time.Second {
		t.Fatalf("default After = %v, want %ds", n.After(), DefaultAfterSeconds)
	}
}

// A nil notifier is a no-op.
func TestNilNotifier(t *testing.T) {
	var n *Notifier
	n.Notify("x")
	n.TurnEnded(time.Hour, "x")
	if n.After() != 0 {
		t.Fatal("nil After should be 0")
	}
}
