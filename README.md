# Agentic Terminal

A native macOS frontend + Go coordinator for running multiple `claude` (and eventually opencode/codex/gemini) agents on the same project without them clobbering each other's work.

## What it solves

The core race: you spin up two agents, one deletes code while the other rewrites it. Agentic Terminal gates every write through an in-memory lease table, isolates each agent in its own git worktree, auto-checkpoints changes, and gives you a tabbed UI to manage them.

## Architecture

- **Coordinator** (Go, loopback-only HTTP on `127.0.0.1:7777`): lease gate, agent registry, event bus, MCP server, git worktree manager, auto-checkpoint, merge/replay/file-history surfaces.
- **Native macOS app** (SwiftUI + SwiftTerm): tab bar, per-agent real PTY, live Leases/Bus/Files inspectors, operator controls (Pause/Resume/Merge/Kill).
- **Adapter wiring**: before claude spawns, the app runs `agentic wire-adapter <id> <worktree> <branch> <addr>` to bake `.claude/settings.json` hooks into the worktree so claude's writes are gated and checkpointed.

## Build

Requires macOS 14+, Command Line Tools, Go 1.26+, and `swift`.

```bash
cd /Users/buildwright/agentic-terminal   # or wherever you cloned
make run   # builds Go CLI + Swift app, ensures coordinator, launches Agentic.app
```

Other targets:

- `make build` — build everything into `app/build/Agentic.app`
- `make test` — `go test -race ./...`
- `make clean`

## Usage

1. `make run` launches the app and a loopback coordinator.
2. Press `⌘N` (or File → New Agent) to start a claude session. Toggle **"Bypass Claude permissions"** to add `--dangerously-skip-permissions`.
3. Each agent gets its own tab and terminal. Switch tabs without killing sessions.
4. Use the operator bar (Pause, Resume, Merge, Kill) and the Leases/Bus/Files inspectors.

## Design docs

- `REQUIREMENTS.md` — original vision
- `ARCHITECTURE.md` — design realization and milestone log
- `ADAPTERS.md` — per-CLI hook research

## Status

- ✅ Go coordinator: gate, leases, worktrees, checkpoints, MCP, HTTP, merge/replay/file-history
- ✅ Native macOS app: tabs, terminal, inspectors, operator controls
- ✅ Claude-only in v1; opencode/codex/gemini adapters deferred
- ⚠️ Bypass-permissions option available per agent
