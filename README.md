# wen

[English](README.md) | [中文](README.zh-cn.md)

A lightweight, ultra-fast terminal agent: turn one line of natural language into an "executed and verified" result in 1–5 seconds.
Single binary, no session server, no sandbox, no project-doc dependency, **zero approval**. A one-shot agent for the dozens of tiny tasks you do every day.

Philosophy: **trust the model by default**. Only three catastrophic red lines are blocked; everything else runs immediately.
Safety comes from recoverability (trash / original blobs / undo) + full audit, not from asking beforehand.

```
wen how many files are here
wen who is using 8080
wen move storage up into backup
wen never mind, move it back    # uses the previous session summary
wen yes                         # short replies answer the previous session's closing question
cat err.log | wen what is this error
wen check the error in this screenshot @err.png
wen                             # bare interactive mode
```

## Install

One command after clone (build + install to `~/.local/bin` + init):

```
git clone <repo> && cd wen
./install.sh
```

The script checks for Go, builds the binary, installs to `~/.local/bin`, checks PATH, and runs `wen init`
(writes model credentials + installs zsh/bash wrappers). Optional:

```
PREFIX=/usr/local ./install.sh   # custom install prefix
./install.sh --no-init           # build & install only, skip init
```

Manual install:

```
go build -o wen ./cmd/wen
install -m 755 wen ~/.local/bin/wen   # ensure ~/.local/bin is on PATH
wen init                              # write credentials + install zsh/bash wrappers
wen doctor                            # live request to verify model connectivity
```

Credential priority: `WEN_API_KEY` env var > `~/.wen/credentials`.
Config: `~/.wen/config.toml`.

Recommended: Fireworks DeepSeek V4.1 Flash ultrafast mode, or the official DeepSeek V4.1 API.

## Explicit non-goals

- No sub-agent / planner-executor layers
- No MCP, plugins, LSP, code index / embedding
- Does not read AGENTS.md / CLAUDE.md / .cursorrules
- No heavy sandbox, containers, seccomp, chroot
- No risk tiers, command allowlists, per-command approval, or persistent approval config
- No extra runtime mechanisms (no checkpoints / snapshots / pre-backup / background jobs)
- No long sessions (default: one-shot task, at most 12 steps)
- No full-screen interactive TUI (one status line + final output only)
- Not aiming to "rewrite a whole repo"; over budget, it bails and suggests a heavier agent

## Safety boundaries

1. Three catastrophic red lines are hard-coded and cannot be disabled (`-y` will not bypass them):
   - Recursive `rm`/delete targeting `/`, `/*`, `$HOME` itself, the cwd itself, or `.git`;
   - `sudo`/`su` (any form);
   - `chmod`/`chown` 777.
   Hits are rejected and fed back to the model for an alternative; two consecutive hits abort.
   **Every other command runs immediately** — including unknown binaries, arbitrary scripts,
   `curl|sh`, `pip install`, `git push --force`, and out-of-tree reads/writes.
2. Deletes go to trash by default (`~/.wen/trash/`); originals are kept before overwrite; moves record inverse ops → `wen undo`.
3. Full event audit (redacted before write): `wen log <id>` shows every step. Zero approval ≠ zero record.
4. Commands that fail to parse are **still executed** (marked in the audit).

## Interaction

- **No approval keys.** Red-line rejects are fed back for the model to try another approach; two consecutive rejects end the run.
- Progress is one status line (spinner + short intent + tool + step N + elapsed time).
- Final output ≤10 lines, with a gray footer: elapsed · tool count · tokens · cost · audit id; when there were changes, a `wen undo` hint is appended.
- `-n` dry-run: write/edit/delete are disabled; shell is a soft (prompt-level) constraint, not enforced.

## Subcommands

```
wen init / doctor / version
wen sessions            recent sessions
wen log [id]            audit timeline (--raw for jsonl, --replay to replay requests)
wen undo [id]           undo via inverse-op list (preflight state check + one-line y/N, -y to skip)
wen memo ls|search|edit|rm
wen config [edit]
wen audit purge
```

## Exit codes

`0` success · `1` failure · `2` usage error · `4` budget exhausted · `5` network/auth · `130` interrupted

## Storage layout

```
~/.wen/
  config.toml  credentials(0600)  index.jsonl  pricing.toml(optional)
  sessions/<date>/<id>/{meta.json, events.jsonl, messages.json, blobs/}
  trash/<id>/…  memory/*.md  cache/  logs/
```

GC: keep 30 days / 500 sessions / 200MB (any trigger), trash kept 7 days.
`--no-audit` drops events and content, but still writes a minimal index row (so "last 10 sessions" stays intact).

## Development

```
go build ./...
go test ./...        # a few critical unit tests; mainly validated against real scenarios
```

Platforms: macOS / Linux (use WSL on Windows).
