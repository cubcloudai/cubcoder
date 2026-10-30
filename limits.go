package main

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// runLimits bounds a whole run (F9): total wall time, total tokens, and a
// no-progress idle timeout. A zero value disables that limit. Workers share the
// same process, so their tokens and activity count too.
type runLimits struct {
	maxTime   time.Duration
	maxTokens int
	maxIdle   time.Duration
}

// enabled reports whether any limit is set.
func (l runLimits) enabled() bool {
	return l.maxTime > 0 || l.maxTokens > 0 || l.maxIdle > 0
}

// limiter enforces runLimits. It cancels the active turn (via cancel) when a
// limit trips and records the reason once.
type limiter struct {
	lim    runLimits
	start  time.Time
	cancel func() // cancels the turn currently in flight

	lastActivity atomic.Int64 // unix nanos of the last tool start/stop
	inFlight     atomic.Int32 // tools currently running (a long one isn't idle)
	tokens       atomic.Int64 // cumulative input+output tokens

	tick time.Duration // watchdog poll interval (small in tests)

	mu     sync.Mutex
	reason string // non-empty once a limit has tripped
}

func newLimiter(lim runLimits, cancel func()) *limiter {
	l := &limiter{lim: lim, start: time.Now(), cancel: cancel, tick: 2 * time.Second}
	l.lastActivity.Store(time.Now().UnixNano())
	return l
}

// activity records a tool starting (running=true) or finishing (false).
func (l *limiter) activity(running bool) {
	if running {
		l.inFlight.Add(1)
	} else {
		l.inFlight.Add(-1)
	}
	l.lastActivity.Store(time.Now().UnixNano())
}

// addTokens adds a request's tokens and trips the token limit if exceeded.
func (l *limiter) addTokens(n int) {
	total := l.tokens.Add(int64(n))
	if l.lim.maxTokens > 0 && total >= int64(l.lim.maxTokens) {
		l.trip(fmt.Sprintf("token budget reached (%d of %d)", total, l.lim.maxTokens))
	}
}

// trip records the first limit breach and cancels the active turn.
func (l *limiter) trip(reason string) {
	l.mu.Lock()
	first := l.reason == ""
	if first {
		l.reason = reason
	}
	l.mu.Unlock()
	if first && l.cancel != nil {
		l.cancel()
	}
}

// tripped returns the trip reason, or "".
func (l *limiter) tripped() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reason
}

// watch runs until the process ends, tripping the time and idle limits. The
// token limit is checked inline in addTokens.
func (l *limiter) watch() {
	if l.lim.maxTime <= 0 && l.lim.maxIdle <= 0 {
		return
	}
	if l.tick <= 0 {
		l.tick = 2 * time.Second
	}
	t := time.NewTicker(l.tick)
	defer t.Stop()
	for range t.C {
		if l.tripped() != "" {
			return
		}
		if l.lim.maxTime > 0 && time.Since(l.start) > l.lim.maxTime {
			l.trip(fmt.Sprintf("time limit reached (%s)", l.lim.maxTime))
			return
		}
		if l.lim.maxIdle > 0 && l.inFlight.Load() == 0 {
			idle := time.Since(time.Unix(0, l.lastActivity.Load()))
			if idle > l.lim.maxIdle {
				l.trip(fmt.Sprintf("no progress for %s", l.lim.maxIdle))
				return
			}
		}
	}
}

// limitError ends a run that hit a configured limit (F9). remaining summarizes
// what was left so a script or the user can resume.
type limitError struct {
	reason    string
	remaining string
}

func (e *limitError) Error() string {
	msg := "run limit: " + e.reason
	if e.remaining != "" {
		msg += "\n" + e.remaining
	}
	return msg
}

// remainingSummary describes open plan items and running jobs at a limit stop.
func remainingSummary(todos []string, jobs string) string {
	var parts []string
	if len(todos) > 0 {
		parts = append(parts, "remaining plan items:\n  - "+strings.Join(todos, "\n  - "))
	}
	if jobs != "" {
		parts = append(parts, "background jobs still running: "+jobs)
	}
	return strings.Join(parts, "\n")
}
