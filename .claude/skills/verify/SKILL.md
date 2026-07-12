---
name: verify
description: Build and drive cubcoder end-to-end to verify a change at the REPL surface.
---

# Verifying cubcoder changes

Build: `make build` (binary lands at `./cubcoder`; version stamps from git describe).

Drive the REPL by piping stdin — piped input skips raw mode but the REPL works
normally. One line per prompt or slash command, end with `exit`:

```bash
printf 'Reply with only: pong\n/status\nexit\n' | ./cubcoder 2>&1 | sed 's/\x1b\[[0-9;]*m//g'
```

The `sed` strips ANSI colors for readable captures.

Backend: the default gateway is LiteLLM at `http://10.10.20.20:8080/v1`
(config in `~/.cubcoder/config.json`). If it is down (connection refused),
point straight at vLLM on the RTX box with
`-url http://10.10.20.18:30000/v1` — same OpenAI wire format, no key
enforced, model `Qwen3.6-35B-A3B-FP8`. Check with
`curl http://10.10.20.18:30000/v1/models`.

Gotchas:
- The startup preflight pings `/models` with a short timeout; a down gateway
  prints a warning but the REPL still starts.
- Model turns over vLLM take 5–60s depending on prompt size; give piped
  sessions a generous timeout.
- read_file results are capped at ~24k chars, useful for sizing
  context-growth experiments (a full read of main.go ≈ 8k tokens).
- One-shot mode is `./cubcoder "prompt"`; flags must come before the prompt.
