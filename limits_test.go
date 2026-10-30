package main

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestLimiterTokenTrip(t *testing.T) {
	var cancels int32
	l := newLimiter(runLimits{maxTokens: 100}, func() { atomic.AddInt32(&cancels, 1) })

	l.addTokens(50)
	if l.tripped() != "" {
		t.Fatal("should not trip under budget")
	}
	l.addTokens(60) // 110 > 100
	if l.tripped() == "" {
		t.Fatal("should trip over budget")
	}
	l.addTokens(10) // already tripped
	if got := atomic.LoadInt32(&cancels); got != 1 {
		t.Fatalf("cancel should fire exactly once, got %d", got)
	}
}

func TestLimiterTimeTrip(t *testing.T) {
	var cancels int32
	l := newLimiter(runLimits{maxTime: 20 * time.Millisecond}, func() { atomic.AddInt32(&cancels, 1) })
	l.tick = 5 * time.Millisecond
	go l.watch()
	waitTrip(t, l)
	if atomic.LoadInt32(&cancels) == 0 {
		t.Fatal("time trip should cancel")
	}
}

func TestLimiterIdleTrip(t *testing.T) {
	l := newLimiter(runLimits{maxIdle: 20 * time.Millisecond}, func() {})
	l.tick = 5 * time.Millisecond
	go l.watch()
	waitTrip(t, l)
}

func TestLimiterInFlightNotIdle(t *testing.T) {
	l := newLimiter(runLimits{maxIdle: 20 * time.Millisecond}, func() {})
	l.tick = 5 * time.Millisecond
	l.activity(true) // a tool is running
	go l.watch()
	time.Sleep(120 * time.Millisecond)
	if l.tripped() != "" {
		t.Fatal("a tool in flight must not count as idle")
	}
	l.activity(false) // tool finished; now it can go idle
	waitTrip(t, l)
}

func waitTrip(t *testing.T, l *limiter) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if l.tripped() != "" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("limit did not trip in time")
}
