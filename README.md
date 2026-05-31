# cubcoder

A local coding agent — Claude Code-style — that drives the CubCloud local model
through the LiteLLM gateway. Single static Go binary, so it ships to client VMs
with no Python runtime, container, or registry. The agent loop and tools run
**locally** (on the dev's files); the model only provides reasoning.

## Status (MVP)

Local model only (LiteLLM). Working: model-driven tool loop, local file
read/search/write/edit, shell command execution, permission prompts, one-shot
and interactive modes. Claude provider, streaming output, and richer UX are
next.

## Build

```bash
go build -o cubcoder .
```

## Use

```bash
export CUBCODER_API_URL=http://10.10.20.20:8080/v1   # LiteLLM gateway
export CUBCODER_API_KEY=sk-...                        # engagement virtual key
export CUBCODER_MODEL=Qwen3.6-35B-A3B-FP8

cubcoder "add a /health endpoint and a test for it"   # one-shot
cubcoder                                               # interactive REPL
cubcoder -yes "..."                                    # auto-approve writes/commands
```

Flags `-url`, `-key`, `-model` override the env vars.

### REPL commands

| Command          | Effect                                              |
|------------------|-----------------------------------------------------|
| `/reset`         | clear the conversation                              |
| `/model [name]`  | show or switch the model mid-session                |
| `/auto [on\|off]`| toggle confirmation prompts for writes/commands     |
| `/help`, `exit`  | help / quit                                         |

At any confirmation prompt: `y` allow once, `N` deny (default), `a` allow and
stop asking for the rest of the session (same as `/auto on`).

## Tools

`read_file`, `list_dir`, `search_code` (ripgrep), `write_file`, `edit_file`
(unique search/replace), `run_command` (sh -c, 120s). Writes and commands
prompt for confirmation unless `-yes`.

## Layout

| Path                       | Purpose                                   |
|----------------------------|-------------------------------------------|
| `main.go`                  | CLI, REPL, permission prompts, output     |
| `internal/agent`           | the model-driven tool loop                |
| `internal/provider`        | model backends (OpenAI-compatible; Claude next) |
| `internal/tools`           | local coding tools                        |
| `internal/config`          | flag/env config resolution                |

## Design notes

- Talks to **LiteLLM**, not cubgraph: a local coding tool must edit the dev's
  local files, which cubgraph's server-side workspace tools can't do.
- Provider is an interface (`internal/provider`); the Anthropic/Claude client
  drops in behind it as a fallback or preference without touching the loop.
- No external Go dependencies — stdlib only — for a clean static build.
