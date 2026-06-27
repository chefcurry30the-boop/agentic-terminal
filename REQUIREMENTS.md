# Agentic Terminal — Requirements (v0.1 draft)

## 1. Vision
A terminal multiplexer + coordination layer that hosts multiple agentic CLIs
(`gemini`, `codex`, `claude code`, `opencode`) as concurrent sessions on the
**same project**, and lets those sessions **talk to each other** so they don't
stomp on each other's work.

The thing we are explicitly solving: *session A deletes a block of code while
session B is adding code back into the same file* — silent, concurrent edits that
corrupt the project and neither agent notices.

## 2. Goals / Non-goals
**Goals**
- Run N agentic CLI sessions (mixed vendors) on one project at once.
- Each tab has an identity: vendor + session id + task title + current stage.
- Tabs can exchange messages (intent, warnings, "I'm editing X").
- Detect and prevent file-level conflicts between sessions in real time.
- Recover gracefully when a conflict or clobber still happens.
- One-glance overview of "who is doing what, at what stage."

**Non-goals (v1)**
- Not a new LLM/agent runtime. We host existing CLIs, we don't replace them.
- Not a full Git merge tool (we use Git's merge, just orchestrate it).
- Not cross-machine / multi-user (single machine, single user, v1).

## 3. Key scenarios
1. **Parallel feature work:** A builds auth, B builds billing, same repo. Should
   not conflict. If they both touch `package.json`, that's flagged, not silent.
2. **Refactor + feature race:** A refactors a module (moves/deletes code) while B
   edits that module. B's edits land on stale paths → lost or reverted.
3. **Cleanup + build race:** A deletes "dead" code that B is actually using.
4. **Same-file concurrent edit:** A and B both rewrite `utils.ts`. Last-writer
   wins is unacceptable; we need a defined resolution.
5. **Divergent branches:** two sessions drift; reconcile without manual pain.

## 4. Functional requirements

### FR1 — Multi-CLI hosting
- Spawn and manage sessions for: `claude code`, `codex`, `gemini`, `opencode`.
- Each session runs in its own pane/tab (tmux-backed).
- Per-session config: vendor, model, working dir, initial prompt, task title.
- Lifecycle: start, pause, resume, kill, restart-with-context.

### FR2 — Session identity & telemetry
Every session emits a heartbeat containing:
- `session_id`, `vendor`, `task_title` (human label for the tab)
- `stage` (e.g. exploring / planning / editing / testing / blocked / done)
- `current_file` (what it's reading/editing right now)
- `last_tool` + `last_intent` ("about to write foo.ts")
- `branch` / `worktree` it lives in
- timestamp + liveness (alive/stuck/dead)

### FR3 — Inter-tab communication (message bus)
- Pub/sub named channels. Sessions post intents and receive warnings.
- Message types:
  - `INTENT` — "I'm about to edit `src/auth/*`" (advisory, pre-write)
  - `WARN` — "you're about to edit a file I just changed"
  - `CLAIM` / `RELEASE` — "I own `src/auth` for this task"
  - `BLOCKED` — "I'm waiting on you to finish X"
  - `DONE` — "task complete, here's what I touched"
- A session can query bus state ("who has claimed what?").
- Messages are durable (log) so a late-joining session sees history.

### FR4 — Conflict detection & prevention (the core)
- Real-time watch of file events per session (fsnotify/kqueue).
- Two layers:
  1. **Advisory:** if session B is about to write a file session A recently
     wrote, B gets a `WARN` before it commits the write.
  2. **Enforcement (configurable):** file/subtree **leases**. A claims a path;
     B's write to a claimed path is either blocked, queued, or requires A's ack.
- Detect delete-vs-edit and edit-vs-edit specifically (the scenarios above).
- Never let a write silently clobber an in-flight agent's edit.

### FR5 — Git as coordination backbone
- Every session lives on its own **branch** (and optionally its own **worktree**).
- Auto **checkpoint commits** per session at safe intervals so nothing is ever
  truly lost — a clobber is always recoverable from a checkpoint.
- Reconciliation = Git merge/rebase orchestrated by the coordinator, with a
  conflict surface shown to the user (not silent).
- Detect divergence between session branches and warn early.

### FR6 — Coordination / arbitration
- A **coordinator** (lightweight daemon, or a headless Claude session) owns:
  - the message bus
  - the lease table
  - file-event correlation
  - reconciliation triggers
- Optional **task board**: assign files/areas to sessions; claim/release.
- When a conflict is unavoidable, the coordinator picks a policy
  (queue / merge / ask-human) per configuration.

### FR7 — Observability & overview
- Per-tab **title** = task title; per-tab **statusline** = stage + current file.
- A **fleet view** (TUI or web) listing all sessions: vendor, task, stage,
  branch, files touched, conflicts open, last activity.
- "What stage are we in" is visible without reading transcripts.

### FR8 — Safety & guardrails
- Protected paths: `.git/`, lockfiles, env/secrets — deny or require approval.
- Kill switch: pause/halt all sessions instantly.
- Dry-run mode: agents propose writes, nothing lands until approved.
- Destructive ops (delete, force-push, drop commit) require cross-session ack
  or human approval.
- Audit log of every write/delete/merge per session.

### FR9 — Conflict recovery
- On clobber/detected corruption: show diff, restore from last checkpoint,
  offer to replay the losing session's edits on top.
- Never lose a session's work silently — even the "loser" keeps a checkpoint
  branch you can cherry-pick from.

### FR10 — Adapter layer (cross-vendor instrumentation) — RESOLVED
Research done 2026-06-26. **All four CLIs support a pre-write intercept that can
block a write before disk** → enforcement is feasible fleet-wide. None expose
themselves as an MCP server; all are MCP clients, so our coordinator is a shared
MCP server + HTTP service. Full per-CLI detail in `ADAPTERS.md`.

| CLI | Pre-write gate | Event stream | MCP client | Slash cmds | Statusline |
|-----|----------------|--------------|------------|------------|------------|
| claude code | PreToolUse `Write\|Edit\|MultiEdit` → deny; HTTP hook | `claude -p --output-format stream-json` / transcript JSONL | yes (`.mcp.json`) | yes (skills) | yes |
| codex | PreToolUse `^apply_patch$`+`^Bash$` → deny; PermissionRequest 2nd gate | `codex exec --json` (`file_change`, post-write) | yes (config.toml) | no registry | TUI-only |
| gemini cli | `BeforeTool` `write_file\|replace` → exit 2/deny | `-p --output-format stream-json` (`tool_use`) | yes (settings) | yes (`.toml`) | no feed |
| opencode | `tool.execute.before` plugin throw **or** HTTP permission-gate (`edit:ask`→SSE→POST) | `opencode serve` SSE `/event` | yes (opencode.json) | yes | via SSE |

**Unified adapter pattern (per session):** (1) pre-write gate → coordinator
lease check, (2) event stream → dashboard, (3) MCP client config → our
coordinator server, (4) `/claim` `/stage` `/release` slash commands, (5)
statusline showing agent + stage + locked files.

**Latency budget:** PreToolUse/BeforeTool run on the agent's critical path —
coordinator gate must answer <200ms or it stalls the agent. Keep lease lookup
in-memory; no LLM calls on the gate path.

**Known gaps to design around (from ADAPTERS.md):** codex `unified_exec` misses
some shell writes (add approval-gate 2nd layer or disable it); gemini MCP OAuth
fails headless (use API-key auth); opencode + gemini `--format json` field
schemas unpublished (spike with one captured session each).

## 5. Non-functional
- Platform: macOS first (darwin, kqueue), Linux second.
- Language: likely Go or Rust (single static daemon + tmux glue). TBD.
- Latency: intent→warn must be < human-perceptible (~200ms) to be useful.
- Zero-dependency-on-cloud: fully local; no vendor APIs required for coord.

## 6. Locked decisions (2026-06-26)
- **A1 Isolation model = C (Hybrid).** Worktree-per-session by default + shared
  scratchpad + coordinator auto-merges safe changes and surfaces real conflicts.
- **A2 Enforcement strength = Hybrid.** Advisory intents (bus) + hard leases
  (pre-write gate blocks on conflict) + pause-on-conflict.
- **A3 Coordinator = MCP server + HTTP service** (local), with an optional
  headless LLM arbiter for merge-conflict resolution only. Not a dumb daemon.
- **A4 UI = TUI + web dashboard** (TUI primary in-terminal, web for history/
  time-travel view).
- **All 10 proposed additions IN.** (See §8 — all accepted.)
- **Research verdict:** all four target CLIs support a pre-write intercept that
  can block a write before disk → the whole enforcement model is feasible.
  See `ADAPTERS.md` for per-CLI detail.

## 7. The big fork — isolation model (decide first)
**Option A: Shared working tree + leases + locking**
All sessions edit the same files. We prevent conflicts with leases and the
message bus. Pro: agents see each other's changes instantly, no merge step.
Con: races are always one bug away; "delete vs add-back" still possible if a
lease is missed. Heavy reliance on FR4 being correct.

**Option B: Git worktree per session + merge reconciliation**
Each session gets its own worktree+branch; true physical isolation. No live
races possible. Pro: the "delete/add-back" class of bug is *impossible*. Con:
agents don't see each other's live edits; you must merge periodically; merge
conflicts become the new pain (but Git handles them visibly).

**Option C (recommended): Hybrid** — worktree-per-session by default for true
isolation; a shared "scratch" area + bus for coordination; coordinator auto-
merges safe changes and surfaces real conflicts to a human. Best safety, some
merge overhead.

## 8. Accepted additions — all 10 in (your call, 2026-06-26)
1. **Shared scratchpad / intent doc** — common `AGENTS.md`-style file all
   sessions read on start and update with "I'm working on X, stay out of Y."
2. **Auto-checkpointing to orphan refs** — every N writes → commit to
   `refs/agent-checkpoints/<session>` so ANY clobber is recoverable even if a
   branch got rewritten.
3. **Conflict replay** — when B loses to A, auto-rebase B's lost edits onto A's
   result and offer "apply B's edits on top?" instead of dropping them.
4. **Identity-aware statusline per vendor** — color/icon by vendor so claude vs
   codex vs gemini vs opencode tabs are distinguishable at a glance.
5. **Stage inference adapter** — infer stage from file events + state machine
   (reading=explore, writing=edit, running tests=test, idle=blocked) for CLIs
   that don't expose stage natively.
6. **Cost/token meter per session** — fleet view shows who's burning budget.
7. **Pause-on-conflict policy** — auto-pause the losing session until the holder
   releases, so it doesn't burn tokens fighting a lock.
8. **Protected-path policy engine** — files/regexes no agent may touch without
   human approval (lockfiles, secrets, generated dirs).
9. **Replay/time-travel** — timeline of every file change across all sessions;
   scrub "what did the fleet do to this file in the last 10 min."
10. **Crash recovery** — daemon dies → sessions resume with leases + bus state
    intact (durable state on disk).