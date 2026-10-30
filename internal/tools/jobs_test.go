package tools

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestJobManagerLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh sleep")
	}
	m := newJobManager(t.TempDir())

	j, err := m.Start("sleep 1")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Returns immediately: while it runs there is no exit note and it shows as
	// running.
	if notes := m.Drain(); len(notes) != 0 {
		t.Fatalf("no exit note should fire while running, got %v", notes)
	}
	if m.RunningNote() == "" {
		t.Fatal("RunningNote should list the running job")
	}

	<-j.done // let it finish

	notes := m.Drain()
	if len(notes) != 1 || !strings.Contains(notes[0], "exited 0") {
		t.Fatalf("expected one exit note with exit 0, got %v", notes)
	}
	if n := m.Drain(); len(n) != 0 {
		t.Fatalf("the exit note must fire exactly once, got %v again", n)
	}
	if m.RunningNote() != "" {
		t.Fatalf("no jobs should be running now, got %q", m.RunningNote())
	}
}

func TestJobManagerKillAll(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sh sleep")
	}
	m := newJobManager(t.TempDir())
	j, err := m.Start("sleep 30")
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	m.KillAll()
	select {
	case <-j.done: // killed, so Wait returned
	case <-time.After(5 * time.Second):
		t.Fatal("KillAll did not stop the job")
	}
}

func TestJobManagerNilSafe(t *testing.T) {
	var m *JobManager
	if _, err := m.Start("x"); err == nil {
		t.Error("nil manager Start should error")
	}
	if m.Drain() != nil || m.RunningNote() != "" {
		t.Error("nil manager should be inert")
	}
	m.KillAll() // must not panic
}
