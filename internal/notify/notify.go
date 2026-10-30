// Package notify sends built-in desktop notifications (F3): a terminal bell, an
// OSC desktop-notification escape (which foot, Ghostty and others turn into a
// real notification, even over SSH), or an external command like notify-send.
package notify

import (
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"cubcoder/internal/config"
)

// Title is the notification title.
const Title = "cubcoder"

// DefaultAfterSeconds is the minimum turn length that notifies on end.
const DefaultAfterSeconds = 20

// Notifier emits notifications per its config. A nil *Notifier is a no-op, so
// callers can hold one unconditionally.
type Notifier struct {
	via        string
	after      time.Duration
	command    string
	out        io.Writer
	on         bool
	toTerminal bool // out is a real terminal: required for bell/osc escapes
}

// New builds a notifier. enabled is the master switch (off in one-shot runs, per
// the spec); out is where bell/osc escapes go and toTerminal says whether that
// is a real terminal (escapes are suppressed otherwise, so piped output is not
// corrupted — a command notifier still fires). A via of "" or "off" disables it.
func New(cfg config.NotifyConfig, out io.Writer, enabled, toTerminal bool) *Notifier {
	after := time.Duration(cfg.AfterSeconds) * time.Second
	if cfg.AfterSeconds <= 0 {
		after = DefaultAfterSeconds * time.Second
	}
	return &Notifier{
		via:        cfg.Via,
		after:      after,
		command:    cfg.Command,
		out:        out,
		on:         enabled && cfg.Via != "" && cfg.Via != "off",
		toTerminal: toTerminal,
	}
}

// After is the minimum turn duration that triggers an end-of-turn notification.
func (n *Notifier) After() time.Duration {
	if n == nil {
		return 0
	}
	return n.after
}

// Notify sends one notification now (no duration gating). Used for a waiting
// permission prompt or question, a failed worker, or a run-ending error.
func (n *Notifier) Notify(text string) {
	if n == nil || !n.on {
		return
	}
	switch n.via {
	case "bell":
		if n.toTerminal {
			n.write("\a")
		}
	case "osc":
		if n.toTerminal {
			n.write(fmt.Sprintf("\033]777;notify;%s;%s\a", Title, clean(text)))
		}
	case "osc9":
		if n.toTerminal {
			n.write(fmt.Sprintf("\033]9;%s: %s\a", Title, clean(text)))
		}
	case "command":
		if n.command != "" {
			_ = exec.Command(n.command, Title, text).Start() // fire and forget, any output
		}
	}
}

// TurnEnded notifies only when the turn ran at least After().
func (n *Notifier) TurnEnded(d time.Duration, text string) {
	if n == nil || !n.on || d < n.after {
		return
	}
	n.Notify(text)
}

func (n *Notifier) write(s string) {
	if n.out != nil {
		io.WriteString(n.out, s)
	}
}

// clean strips control characters that would corrupt an OSC string.
func clean(s string) string {
	r := strings.NewReplacer("\a", " ", "\x1b", " ", "\n", " ", "\r", " ")
	return r.Replace(s)
}
