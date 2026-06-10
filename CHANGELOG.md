# Changelog

All notable changes to cubcoder are recorded here. Versions follow the git
tags; each tagged release ships rebuilt `dist/` binaries with SHA256 checksums.

## [0.1.3] - 2026-06-10

### Added
- Persistent credentials. `cubcoder login` prompts for the API key, model, and
  gateway URL and writes them to `~/.cubcoder/config.json` (mode `0600`), so the
  key survives reboots and new shells instead of living in a session-only
  `export`. `/login` does the same from inside the REPL and applies the new
  credentials to the running session without a restart. Non-interactive
  `cubcoder config set <field> <value>`, `config show` (keys masked), and
  `config path` cover provisioning scripts. Resolution order is unchanged:
  flags > `CUBCODER_*` env > config file > defaults.

## [0.1.2] - 2026-06-05

### Fixed
- Multi-line paste no longer leaves literal `^[[200~` / `^[[201~` markers around
  pasted text. v0.1.1 enabled bracketed paste while stdin stayed in canonical
  mode, so the kernel echoed the markers. Input now runs in a partial raw mode
  (canonical line buffering and echo off; output processing and signal handling
  left on) and the reader consumes the paste markers itself.

### Changed
- The REPL reads input through a small raw-mode line reader that echoes
  keystrokes and supports backspace, Ctrl-U, Ctrl-D, and Enter; arrow keys and
  other escape sequences are ignored. A pasted block keeps its internal newlines
  and arrives as a single submission. Non-tty stdin (pipes, one-shot mode) keeps
  line-buffered reads. Terminal state is restored on exit and on SIGINT. termios
  control is hand-rolled per platform (linux, darwin) with a no-op fallback, so
  the build stays dependency-free.

## [0.1.1] - 2026-06-05

### Added
- Multi-line paste support in the REPL via bracketed paste, so a pasted block
  submits as one request instead of splitting at the first newline. (Superseded
  by the raw-mode reader in 0.1.2, which removes the echoed-marker regression.)

## [0.1.0] - 2026-06-03

First tagged release. Local coding agent driving the CubCloud local model
through the LiteLLM gateway with a Claude-Code-style tool loop. Single static
binary.

### Added
- Multi-agent orchestrator: the lead agent delegates subtasks to background
  worker agents, each in its own git worktree, with `/agents`, `/agent <id>`,
  and `/stop <id>` for visibility and control.
- Startup gateway preflight, `/status`, and tool-call argument validation.
- Configurable tool-loop iteration cap (`--max-iters`, default 150).
- `make release`: cross-build all targets (linux and darwin, amd64 and arm64)
  with SHA256 checksums, embedding a clean tagged version.

### Changed
- Default context window raised to the 262k served window, with provider
  defaults matched to the gateway.
- Tool output is capped and the conversation compacts inside long agentic tasks
  to stay within the context window.

### Fixed
- Retry chat POSTs dropped by stale gateway keep-alive connections.
- Kill the whole process group when a command times out, so no orphans survive.
