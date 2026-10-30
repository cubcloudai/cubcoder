package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Job is one background command started by run_command with background:true (F6).
type Job struct {
	ID      int
	Command string
	Started time.Time
	LogPath string

	done chan struct{}
	kill func()

	mu       sync.Mutex
	finished bool
	exitCode int
	duration time.Duration
	reported bool // its exit note has been delivered to the model
}

// JobManager tracks background commands so the model can keep working while they
// run, learns of their exit without polling, and so cubcoder can kill them all on
// exit (F6). A nil *JobManager means background jobs are unavailable.
type JobManager struct {
	root string
	dir  string
	mu   sync.Mutex
	jobs []*Job
	seq  int
}

func newJobManager(root string) *JobManager {
	return &JobManager{root: root, dir: filepath.Join(os.TempDir(), "cubcoder-jobs")}
}

// Start launches command in the background, detached from the turn so it
// outlives the tool call, with output to a per-job log file. It returns at once.
func (m *JobManager) Start(command string) (*Job, error) {
	if m == nil {
		return nil, fmt.Errorf("background jobs are not available here")
	}
	m.mu.Lock()
	m.seq++
	id := m.seq
	m.mu.Unlock()

	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return nil, err
	}
	logPath := filepath.Join(m.dir, fmt.Sprintf("%d.log", id))
	logFile, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}

	// context.Background, not the turn context: the job must survive the tool call
	// and the turn. shellCmd still puts it in its own process group / job object,
	// which startJob uses so cubcoder can kill the whole tree on exit.
	cmd := shellCmd(context.Background(), command)
	cmd.Dir = m.root
	cmd.Env = commandEnv()
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	kill, err := startJob(cmd)
	if err != nil {
		logFile.Close()
		return nil, err
	}

	j := &Job{ID: id, Command: command, Started: time.Now(), LogPath: logPath, done: make(chan struct{}), kill: kill}
	go func() {
		_ = cmd.Wait()
		logFile.Close()
		code := 0
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		j.mu.Lock()
		j.finished = true
		j.exitCode = code
		j.duration = time.Since(j.Started)
		j.mu.Unlock()
		close(j.done)
	}()

	m.mu.Lock()
	m.jobs = append(m.jobs, j)
	m.mu.Unlock()
	return j, nil
}

// Drain returns an exit note for each job that finished since the last Drain,
// marking them reported so the note fires exactly once (F6).
func (m *JobManager) Drain() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	jobs := append([]*Job(nil), m.jobs...)
	m.mu.Unlock()

	var notes []string
	for _, j := range jobs {
		j.mu.Lock()
		report := j.finished && !j.reported
		if report {
			j.reported = true
		}
		code, dur := j.exitCode, j.duration
		j.mu.Unlock()
		if !report {
			continue
		}
		note := fmt.Sprintf("job %d (%s) exited %d after %s", j.ID, truncateCmd(j.Command, 60), code, dur.Round(time.Second))
		if tail := lastLines(j.LogPath, 20); tail != "" {
			note += "\nlast output:\n" + tail
		}
		notes = append(notes, note)
	}
	return notes
}

// RunningNote describes still-running jobs, for an end-of-turn reminder, or "".
func (m *JobManager) RunningNote() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for _, j := range m.jobs {
		j.mu.Lock()
		if !j.finished {
			names = append(names, fmt.Sprintf("job %d (%s)", j.ID, truncateCmd(j.Command, 40)))
		}
		j.mu.Unlock()
	}
	if len(names) == 0 {
		return ""
	}
	return strings.Join(names, ", ")
}

// KillAll terminates every still-running job's process tree. Called on exit (F6).
func (m *JobManager) KillAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	jobs := append([]*Job(nil), m.jobs...)
	m.mu.Unlock()
	for _, j := range jobs {
		j.mu.Lock()
		running := !j.finished
		j.mu.Unlock()
		if running && j.kill != nil {
			j.kill()
		}
	}
}

func truncateCmd(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// lastLines returns up to the last n non-empty-trimmed lines of a file.
func lastLines(path string, n int) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
