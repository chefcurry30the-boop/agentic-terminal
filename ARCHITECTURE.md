
---

# ARCHITECTURE.md — Agentic Terminal

> Source of truth: `REQUIREMENTS.md` (v0.1) and `ADAPTERS.md` (2026-06-26). This document is the design realization of the locked decisions: isolation model C (hybrid), hybrid enforcement (advisory + hard leases + pause-on-conflict), coordinator = local MCP server + HTTP service, TUI + web UI, headless LLM arbiter for merge conflicts only.

## 1. Component layout

### 1.1 Block diagram

```
┌──────────────────────────────────────────────────────────────────────┐
│                         Fleet TUI (tmux-backed)                      │
│                                                                      │
│  ┌───────────┐ ┌───────────┐ ┌───────────┐ ┌────────────────────┐   │
│  │ pane A    │ │ pane B    │ │ pane C    │ │ overview pane      │   │
│  │ claude    │ │ opencode  │ │ codex     │ │ (bubbletea)        │   │
│  │ > login.ts│ │ > bill.ts │ │ > test    │ │ leases/stages/cost │   │
│  └─────┬─────┘ └─────┬─────┘ └─────┬─────┘ └─────────┬──────────┘   │
└────────┼─────────────┼─────────────┼────────────────┼───────────────┘
         │ tmux pane    │ tmux pane   │ tmux pane       │ SSE /cui
         │ (CLI runs    │             │                 │
         │  inside)     │             │                 │
         ▼              ▼             ▼                 ▼
┌──────────────────────────────────────────────────────────────────────┐
│            COORDINATOR  (single Go static binary, daemon)           │
│                                                                      │
│  ┌───────────────┐  ┌─────────────────┐  ┌──────────────────────┐   │
│  │ MCP server    │  │ HTTP service    │  │ TUI/cui driver       │   │
│  │ stdio +       │  │ 127.0.0.1:7777  │  │ (bubbletea overview, │   │
│  │ streamable    │  │ /gate /session  │  │  tmux pane mgr,      │   │
│  │ HTTP + SSE    │  │ /event(SSE)     │  │  conflict view)      │   │
│  │ /mcp          │  │ /permissions    │  │                      │   │
│  └───────┬───────┘  └────────┬────────┘  └───────────┬──────────┘   │
│          └──────┬────────────┘                       │              │
│                 ▼                                    │              │
│  ┌──────────────────────────────────────────────────┘              │
│  │                      Core engine                                │
│  │                                                                  │
│  │  ┌────────────┐ ┌──────────┐ ┌──────────┐ ┌────────────┐        │
│  │  │ LeaseTable │ │ EventBus │ │AgentReg  │ │ CostLedger │        │
│  │  │ sync.RWMux │ │ chan fan │ │(v,nid)-> │ │ per-agent  │        │
│  │  │ <10ms read │ │ out+JSONL│ │ agent_id │ │ + fleet    │        │
│  │  └────────────┘ └──────────┘ └──────────┘ └────────────┘        │
│  │  ┌────────────┐ ┌──────────┐ ┌──────────┐ ┌────────────┐        │
│  │  │ StageFSM   │ │ProtectPath│ │Git/Wtree │ │ Merge/     │        │
│  │  │ per-agent  │ │ Engine   │ │ Manager  │ │ Arbiter    │        │
│  │  │            │ │ deny/appr│ │ ckpt/merge│ │ (LLM,off-  │        │
│  │  │            │ │          │ │          │ │  gate)     │        │
│  │  └────────────┘ └──────────┘ └──────────┘ └────────────┘        │
│  └──────────────────────────────────────────────────────────────────┘│
│        │                    │                    │                  │
│        ▼                    ▼                    ▼                  │
│  ┌───────────┐       ┌────────────┐       ┌──────────────┐          │
│  │ SQLite WAL│       │ fsnotify   │       │ git CLI      │          │
│  │ state.db  │       │ (kqueue/   │       │ (worktrees,  │          │
│  │ + JSONL   │       │  inotify)  │       │  orphan refs)│          │
│  │ bus/audit │       │ watcher    │       │              │          │
│  └───────────┘       └────────────┘       └──────────────┘          │
└──────────┬───────────────────────────────────────────────────────────┘
           │  HTTP hooks / MCP / SSE  (127.0.0.1 only)
           ▼
┌──────────────────────────────────────────────────────────────────────┐
│                  Per-CLI Adapters  (thin, declarative)              │
│                                                                      │
│  ┌────────────┐  ┌────────────┐  ┌────────────┐  ┌────────────┐    │
│  │ claude code│  │ opencode   │  │ codex      │  │ gemini cli │    │
│  │ .claude/   │  │ opencode.  │  │ config.toml│  │ settings + │    │
│  │ settings + │  │ json:      │  │ [[hooks]] +│  │ extension/ │    │
│  │ hooks http │  │ edit:"ask" │  │ approval   │  │ BeforeTool │    │
│  │ → /gate    │  │ +SSE /event│  │ _policy    │  │ → /gate    │    │
│  │ +.mcp.json │  │ →/permissi │  │ → /gate    │  │ +mcpServers│    │
│  │ +skills    │  │  ons       │  │ +[mcp_serv]│  │ +commands  │    │
│  │ +statusLine│  │ +commands  │  │            │  │            │    │
│  └─────┬──────┘  └─────┬──────┘  └─────┬──────┘  └─────┬──────┘    │
└────────┼──────────────┼──────────────┼──────────────┼──────────────┘
         │ each session writes inside its own git worktree             │
         ▼                                                              │
┌──────────────────────────────────────────────────────────────────────┐
│  Project repo (trunk: main)                                          │
│  .agentic/worktrees/<agent_id>/  ← git worktrees on branches         │
│    branches: agent/<agent_id>                                        │
│  refs/agent-checkpoints/<agent_id>  ← orphan refs, every N writes    │
│  .agentic/SCRATCHPAD.md  ← shared intent doc (addition #1)          │
│  .agentic/config.toml    ← project-level policy                      │
└──────────────────────────────────────────────────────────────────────┘
```

### 1.2 Component responsibilities

| Component | Responsibility | Lives in |
|---|---|---|
| **Coordinator** | Owns lease table, bus, agent registry, stage FSM, gate decisions, merge orchestration. Single daemon. | `bin/agentic-coord` (Go static binary) |
| **MCP server** | Exposes `claim_file`, `release_file`, `get_stage`, `set_stage`, `list_agents`, `heartbeat`, `post_intent`, `request_merge` to every CLI (all are MCP clients). | inside coordinator (stdio + streamable HTTP) |
| **HTTP service** | Gate endpoint (`/gate/pre-write`, `<200ms`), session lifecycle, post-write, opencode permission-gate, SSE bus feed, admin. | inside coordinator, `127.0.0.1:7777` |
| **Per-CLI adapter** | Declarative config + thin hook scripts that translate vendor events → coordinator HTTP/MCP calls. No compiled code per vendor. | per-project `.agentic/adapters/<vendor>/` |
| **Fleet TUI** | tmux pane-per-session orchestration + bubbletea overview pane + conflict view. | inside coordinator (`agentic tui`) |
| **Web dashboard** | Time-travel timeline, cost meter, conflict history. Static assets + SSE. | served by coordinator HTTP `/dashboard` |
| **Git/worktree manager** | Creates worktree+branch per session, auto-checkpoints to orphan refs, detects divergence, runs auto-merge + conflict-replay. | inside coordinator (`git` subprocess) |
| **Event bus** | In-memory pub/sub + durable JSONL append log; fans out to SSE subscribers and TUI. | inside coordinator |
| **Durable state store** | SQLite (WAL) for leases/registry/cost/audit + JSONL for bus log + git orphan refs for checkpoints. | `~/.agentic-terminal/state.db`, `.agentic/bus.jsonl`, `.agentic/audit.jsonl` |

### 1.3 Connection topology

- Every CLI session is launched **by the coordinator** inside a tmux pane, with its worktree as `cwd` and env vars `AGENTIC_COORDINATOR=http://127.0.0.1:7777`, `AGENTIC_AGENT_ID`, `AGENTIC_VENDOR` injected.
- Each CLI's adapter config points its MCP client at `http://127.0.0.1:7777/mcp` (streamable HTTP) and its pre-write hook at `http://127.0.0.1:7777/gate/pre-write`.
- The TUI overview pane subscribes to `GET /event` (SSE) for live fleet state.
- The web dashboard subscribes to the same SSE and reads history from `/dashboard/api/timeline`.
- All network is loopback only. No cloud.

---

## 2. Coordinator internals

### 2.1 Process model and threading

Single process, multi-goroutine. The gate path never blocks on I/O or LLM.

```
coordinator process
├── httpListener goroutine      (net/http, 127.0.0.1:7777)
│   ├── gateHandler             (RLock leaseTable → map lookup → respond)
│   ├── sessionHandler          (register/heartbeat/end)
│   ├── sseHandler              (fan-out from bus)
│   ├── permissionHandler       (opencode POST /permissions)
│   └── adminHandler            (kill-switch, pause, merge trigger)
├── mcpServer goroutine         (mcp-go, stdio + /mcp HTTP)
├── fsnotifyWatcher goroutine   (kqueue/inotify → stageFSM + audit)
├── busWriter goroutine         (single writer, appends bus.jsonl)
├── sqliteWriter goroutine      (single writer, WAL, serialized tx)
├── leaseSweeper goroutine      (every 1s: expire leases past TTL)
├── checkpointRunner goroutine  (every N writes/agent: git commit orphan ref)
├── mergeRunner goroutine       (periodic + on-demand: auto-merge, arbiter)
└── tuiDriver goroutine         (bubbletea program + tmux pane mgmt)
```

**Concurrency primitives:**
- `leaseTable` — `map[string]*Lease` guarded by `sync.RWMutex`. Gate path takes `RLock` (readers concurrent), claim/release take `Lock`. Lookup is a map get + prefix scan over a sorted slice of subtree leases. Target p50 < 5ms, p99 < 50ms.
- `eventBus` — bounded channel per subscriber; one `busWriter` goroutine drains the inbound channel and appends to `bus.jsonl` + fans to subscriber channels. Drop policy on full subscriber: drop oldest, emit `BUS_DROP` metric.
- `agentReg` — `map[[vendor,nativeSid]agent_id` + `map[agent_id]*Agent`, `sync.RWMutex`.
- `sqliteWriter` — single goroutine owning one `*sql.DB` (WAL, `journal_mode=WAL`, `synchronous=NORMAL`). All writes serialized via a channel of `func()` closures. Reads (dashboard history) use a separate read-only connection.
- `mergeRunner` and `checkpointRunner` shell out to `git` subprocesses; never touch the gate path.

### 2.2 agent_id mapping

At `POST /session/start` (or MCP `register`), the coordinator mints:

```
agent_id = "a_" + ULID()          // e.g. a_01H8X9F7T5QK...
```

and records the bidirectional map:

```
agentReg[(vendor, native_session_id)] = agent_id
agentReg[agent_id] = Agent{
    AgentID, Vendor, NativeSessionID, TaskTitle, Model,
    Branch:    "agent/" + agent_id,
    Worktree:  "<repo>/.agentic/worktrees/" + agent_id,
    Stage:     "explore",
    Liveness:  "alive",
    LastHeartbeat: now,
    Cost:      0,
    LeaseIDs:  [],
    WriteCount: 0,
}
```

All subsequent calls carry `agent_id` in a header `X-Agent-ID` (HTTP) or as the first tool arg (MCP). Calls that arrive with only `(vendor, native_session_id)` — e.g. a PreToolUse hook that only knows the native id — are resolved via the registry map in the gate path (one RLock + map get, still <10ms).

### 2.3 The gate endpoint (the hot path)

`POST /gate/pre-write` — must answer **<200ms**. Strictly in-memory. No LLM, no I/O, no git.

Request (sent by the vendor's pre-write hook):

```json
{
  "vendor": "claude",
  "native_session_id": "01H8X9...",
  "agent_id": "a_01H8X9...",          // present if hook has it (we inject via env)
  "tool": "Write",
  "file_path": "src/auth/login.ts",
  "cwd": "/repo/.agentic/worktrees/a_01H8X9...",
  "intent": "write"                    // "write" | "edit" | "delete" | "bash-write"
}
```

Gate logic (pseudocode):

```
1. resolve agent_id (RLock agentReg; <1ms)
2. resolve abspath = cwd + "/" + file_path; normalize
3. ProtectPath.check(abspath, intent):
     if deny-listed → DENY(reason="protected path")
     if approval-required → DENY(reason="needs approval", needs_ack=true)
4. leaseTable.RLock:
     holder = findHolder(abspath)   // exact file, then subtree prefix, then glob
   RUnlock
5. if holder == nil or holder == agent_id:
     → ALLOW  (if holder==nil, implicit per-write claim is recorded for audit)
6. else:  // conflict
     policy = lease[holder].onConflict   // "block" | "queue" | "pause"
     switch policy:
       "block":  → DENY(reason="held by <holder>", conflict={holder,path})
       "queue":  enqueue request; mark agent liveness="blocked";
                 → DENY(reason="queued behind <holder>", queued=true)
                 emit BLOCKED event
       "pause":  pauseAgent(agent_id);   // SIGSTOP-ish via tmux + adapter
                 → DENY(reason="paused; holder <holder> owns path", paused=true)
                 emit BLOCKED + PAUSED events
```

Response:

```json
{
  "decision": "allow" | "deny" | "queue",
  "reason": "string",
  "agent_id": "a_01H8X9...",
  "lease_id": "L_01H8...",             // present when allow
  "conflict": {                        // present when deny/queue
    "holder": "a_01H8Y2...",
    "holder_vendor": "opencode",
    "holder_task": "billing",
    "path": "src/auth/login.ts",
    "mode": "file" | "subtree" | "glob"
  },
  "needs_ack": false,                  // true for approval-required protected paths
  "paused": false
}
```

The adapter translates `decision:"deny"` into the vendor-specific block signal (claude `permissionDecision:"deny"`, opencode `POST /permissions {response:"deny"}`, codex deny JSON, gemini `decision:"deny"`/exit 2).

### 2.4 MCP tool surface (exact shapes)

All tools are exposed via the coordinator's MCP server at `http://127.0.0.1:7777/mcp` (streamable HTTP) and stdio for an embedded driver. Every tool takes `agent_id` (resolved from the MCP session where possible).

```jsonc
// claim_file — acquire a lease on a path
claim_file({
  path: string,                       // repo-relative; abspath resolved via agent worktree
  mode?: "file" | "subtree" | "glob", // default "file"
  glob?: string,                      // when mode="glob", e.g. "src/auth/**/*.ts"
  ttl_sec?: int,                      // default 300; renewed by heartbeat
  on_conflict?: "block" | "queue" | "pause",  // default from config
  note?: string                       // human reason, shown in TUI
}) → {
  lease_id: "L_01H8...",              // ULID
  status: "claimed" | "queued",
  conflict?: { holder, holder_vendor, holder_task, path },
  expires_at: 1734900300
}

// release_file — release a lease
release_file({
  path?: string,                      // either path
  lease_id?: string,                  // or lease_id
  all?: bool                          // release all leases held by agent
}) → { ok: bool, released: [lease_id] }

// get_stage — query stage(s)
get_stage({
  agent_id?: string                   // omit → all agents
}) → [{ agent_id, vendor, task_title, stage, current_file, last_tool, branch, cost, liveness }]

// set_stage — override inferred stage + current file
set_stage({
  stage: "explore" | "plan" | "edit" | "test" | "blocked" | "done",
  current_file?: string,
  task_title?: string
}) → { ok: bool }

// list_agents — fleet roster
list_agents({}) → [{
  agent_id, vendor, native_session_id, task_title, stage,
  current_file, last_tool, branch, worktree, cost, liveness,
  leases: [{ path, mode, expires_at }],
  last_heartbeat: 1734900000
}]

// heartbeat — renew leases + liveness; also reports cost
heartbeat({
  cost_usd?: float,
  tokens_in?: int, tokens_out?: int,
  stage?: string,                     // optional, overrides FSM
  current_file?: string
}) → {
  ok: bool,
  leases_renewed: [lease_id],
  liveness: "alive",
  pending_warnings: [WARN events since last heartbeat]
}

// post_intent — advisory, pre-write, does not block
post_intent({
  path: string,
  action: "write" | "edit" | "delete",
  note?: string
}) → {
  warnings: [{ agent_id, vendor, path, reason }]  // WARN if another agent recently touched path
}

// get_bus — query durable bus history (late-joiners)
get_bus({
  since?: int,                        // ts
  types?: ["INTENT","WARN","CLAIM","RELEASE","BLOCKED","DONE"],
  agent_id?: string,
  limit?: int                         // default 200
}) → [Event]                          // canonical event schema §5

// request_merge — trigger reconciliation for this agent's branch → trunk
request_merge({
  agent_id?: string,                  // omit → merge all ready branches
  force?: bool                        // bypass "safe only" check
}) → {
  status: "merged" | "conflicts" | "nothing-to-merge",
  conflicts?: [{ path, our_lines, their_lines }],
  arbiter_invoked?: bool
}

// request_ack — broadcast a destructive-op ack request (addition #8)
request_ack({
  op: "delete" | "force-push" | "drop-commit",
  path?: string,
  commit?: string
}) → { ack_id, required_from: [agent_id] | "human" }
```

### 2.5 HTTP hook endpoints (complete)

| Method + path | Body | Returns | Latency budget |
|---|---|---|---|
| `POST /gate/pre-write` | `{vendor, native_session_id, agent_id?, tool, file_path, cwd, intent}` | `{decision, reason, lease_id?, conflict?, needs_ack?, paused?}` | **<200ms** |
| `POST /gate/post-write` | `{agent_id, file_path, kind:"write"\|"delete", bytes?}` | `{ok, checkpoint?: {ref, n}}` | <1s |
| `POST /session/start` | `{vendor, native_session_id, task_title, cwd, model?}` | `{agent_id, worktree, branch, mcp_endpoint, scratchpad_path}` | <500ms (creates worktree) |
| `POST /session/end` | `{agent_id, reason?}` | `{ok, merged?, conflicts?}` | <2s (triggers final merge) |
| `POST /session/heartbeat` | `{agent_id, cost_usd?, stage?, current_file?, tokens?}` | `{ok, leases_renewed, pending_warnings}` | <50ms |
| `GET /event` (SSE) | — | stream of canonical events (bus) + opencode `EventPermissionAsked` | persistent |
| `POST /session/:id/permissions/:pid` | `{response:"allow"\|"deny", reason?}` | `{ok}` | <200ms (opencode gate) |
| `POST /intent` | `{agent_id, path, action, note?}` | `{warnings:[]}` | <50ms |
| `POST /admin/kill-switch` | `{}` | `{paused: [agent_id]}` | <100ms |
| `POST /admin/pause` | `{agent_id?}` | `{paused:[]}` | <100ms |
| `POST /admin/resume` | `{agent_id?}` | `{resumed:[]}` | <100ms |
| `POST /admin/merge` | `{agent_id?, force?}` | same as `request_merge` | seconds |
| `GET /dashboard/api/timeline` | `?path=&since=&until=` | `[{ts, agent_id, vendor, path, action, diff_ref}]` | <500ms |
| `GET /dashboard/api/fleet` | — | snapshot of `list_agents` + lease table | <50ms |
| `GET /dashboard/*` | — | static assets | — |

---

## 3. Lease / claim protocol

### 3.1 States

```
                 claim (free)               release / expire / end
   ┌────────┐ ───────────────▶ ┌──────────┐ ───────────────────▶ ┌────────┐
   │  free  │                  │ claimed  │                      │  free  │
   └────────┘ ◀─────────────── └──────────┘                       └────────┘
                                  │  another agent attempts write
                                  │  policy=queue / pause
                                  ▼
                              ┌──────────┐    holder releases    ┌────────┐
                              │ queued / │ ────────────────────▶│claimed │
                              │ paused   │   (waiter promoted)  │(by B)  │
                              └──────────┘                       └────────┘
                                  │
                                  │  waiter heartbeat dies OR human kill
                                  ▼
                              ┌────────┐
                              │  free  │
                              └────────┘
```

Lease record (in-memory, mirrored to SQLite):

```json
{
  "lease_id": "L_01H8X9...",
  "agent_id": "a_01H8X9...",
  "path": "src/auth",                  // repo-relative
  "mode": "subtree",                   // "file" | "subtree" | "glob"
  "glob": null,                        // when mode=glob
  "on_conflict": "pause",              // per-lease override of config default
  "state": "claimed",                  // "claimed" (we store holder's view)
                                       // waiters stored separately:
  "waiters": [                         // queue of blocked agents
    { "agent_id": "a_01H8Y2...", "requested_at": 1734900000, "policy": "pause" }
  ],
  "acquired_at": 1734899700,
  "expires_at": 1734900200,            // acquired_at + ttl, renewed by heartbeat
  "last_heartbeat": 1734899998,
  "note": "auth flow rewrite"
}
```

### 3.2 Semantics

| Operation | Behavior |
|---|---|
| **acquire** | If path is free → record lease, state=claimed, emit CLAIM. If held by same agent → idempotent ok (refresh TTL). If held by other → conflict, apply `on_conflict` policy. |
| **release** | Explicit `release_file` or `session/end`. Removes lease, promotes first waiter (FIFO) to claimed, emits RELEASE + CLAIM (to waiter). If no waiters → free. |
| **expire** | `leaseSweeper` runs every 1s. If `now > expires_at` and `last_heartbeat + ttl < now` → treat as release. Holder's liveness becomes `stuck` then `dead` after grace. Promotes waiters. |
| **upgrade** | `claim_file(path, mode:"subtree")` when agent already holds a file in that subtree and **no other agent** holds any file under that subtree → upgrade to subtree lease. Emit CLAIM (upgrade). |
| **downgrade** | `release_file(all:false)` on a subtree lease while keeping a file lease: split into file lease + free the rest. (v2) |
| **granularity** | `file` = exact match. `subtree` = path prefix match (normalized, trailing `/`). `glob` = doublestar match against repo-relative paths. Lookup order at gate: exact file → longest subtree prefix → glob (first match wins). |
| **heartbeat renewal** | Every `heartbeat` MCP/HTTP call refreshes `last_heartbeat` and pushes `expires_at = now + ttl` for all of the agent's leases. Default `ttl_sec=300`. |
| **crash safety** | Every lease transition (claim/release/expire/waiter-add) is written to SQLite `leases` table inside the `sqliteWriter` goroutine **before** the in-memory map is mutated (write-then-update). On daemon restart, `leases` table is loaded and reconstructed into the in-memory map; `waiters` reloaded. |

### 3.3 Conflict policies (per-lease, default from config)

| Policy | Gate decision | Agent effect | Bus events |
|---|---|---|---|
| `block` | `deny` | Write rejected; agent sees reason and must self-redirect. | `BLOCKED` |
| `queue` | `deny` + `queued=true` | Write rejected; agent added to waiters FIFO; liveness→`blocked`. Promoted automatically when holder releases. | `BLOCKED` (then `CLAIM` on promotion) |
| `pause` (default, addition #7) | `deny` + `paused=true` | Write rejected; **session paused** (tmux pane frozen via adapter-specific pause signal; opencode: `POST /pause`; claude: SIGSTOP child / `Stop` hook; codex/gemini: SIGSTOP). Coordinator auto-resumes when holder releases. Saves tokens. | `BLOCKED` + `PAUSED` (then `RESUMED` + `CLAIM`) |

### 3.4 Bus message types and JSON shapes

All events share the canonical envelope (§5); the `type` field distinguishes them. Every event is appended to `.agentic/bus.jsonl` (durable) and fanned to SSE subscribers.

```jsonc
// INTENT — advisory, pre-write, never blocks
{
  "type": "INTENT",
  "ts": 1734900000,
  "agent_id": "a_01H8X9...",
  "vendor": "claude",
  "path": "src/auth/login.ts",
  "action": "write",
  "note": "adding JWT verify"
}

// WARN — coordinator emits when an INTENT or gate request targets a path
// another agent recently wrote (within warn_window_sec, default 60s)
{
  "type": "WARN",
  "ts": 1734900001,
  "agent_id": "a_01H8Y2...",           // the agent being warned
  "from": "a_01H8X9...",               // the recent writer
  "path": "src/auth/login.ts",
  "reason": "a_01H8X9... wrote this 12s ago",
  "recent_write_ts": 1734899989
}

// CLAIM
{
  "type": "CLAIM",
  "ts": 1734900002,
  "agent_id": "a_01H8X9...",
  "vendor": "claude",
  "path": "src/auth",
  "mode": "subtree",
  "lease_id": "L_01H8...",
  "on_conflict": "pause",
  "note": "auth flow rewrite"
}

// RELEASE
{
  "type": "RELEASE",
  "ts": 1734900300,
  "agent_id": "a_01H8X9...",
  "lease_id": "L_01H8...",
  "path": "src/auth",
  "mode": "subtree",
  "promoted_to": "a_01H8Y2..."        // present if a waiter was promoted
}

// BLOCKED
{
  "type": "BLOCKED",
  "ts": 1734900003,
  "agent_id": "a_01H8Y2...",           // the blocked agent
  "holder": "a_01H8X9...",
  "path": "src/auth/login.ts",
  "policy": "pause",
  "lease_id": "L_01H8..."
}

// DONE
{
  "type": "DONE",
  "ts": 1734900600,
  "agent_id": "a_01H8X9...",
  "task_title": "Build auth flow",
  "files_touched": ["src/auth/login.ts", "src/auth/jwt.ts"],
  "branch": "agent/a_01H8X9...",
  "merged_to": "main",                 // present if auto-merged
  "conflicts": [],                     // present if not merged
  "cost_usd": 0.42
}
```

Additional coordinator-emitted event types (not in the FR3 list, but derived): `PAUSED`, `RESUMED`, `CHECKPOINT` (every N writes), `MERGE_OK`, `MERGE_CONFLICT`, `ACK_REQUESTED`, `ACK_GRANTED`, `PROTECTED_PATH_DENIED`.

---

## 4. Hybrid worktree + merge flow (isolation model C)

### 4.1 Session start: worktree + branch assignment

On `POST /session/start`:

```
1. Mint agent_id (ULID).
2. git worktree add .agentic/worktrees/<agent_id> -b agent/<agent_id>
      (base = current trunk HEAD, or trunk + stash-apply if requested)
3. Write SCRATCHPAD.md entry: "## a_01H8X9... — claude — 'Build auth flow'
   Working in src/auth. Stay out."  (addition #1)
4. Inject env into the CLI process launched in the tmux pane:
     AGENTIC_COORDINATOR=http://127.0.0.1:7777
     AGENTIC_AGENT_ID=a_01H8X9...
     AGENTIC_VENDOR=claude
     AGENTIC_WORKTREE=<abs path>
     AGENTIC_BRANCH=agent/a_01H8X9...
   cwd = the worktree.
5. Return {agent_id, worktree, branch, mcp_endpoint, scratchpad_path}.
```

Because each session edits a **physically separate worktree**, the "delete vs add-back" live race is **impossible at the filesystem layer** — A's delete in worktree A cannot touch B's working tree. Conflicts only arise at merge time, where Git surfaces them visibly.

### 4.2 Auto-checkpointing to orphan refs (addition #2)

`checkpointRunner` per agent:

```
- Count post-write events per agent (writeCount).
- Every N writes (default N=5) OR every 60s of inactivity:
    cd <worktree>
    git add -A
    git commit -m "checkpoint: <agent_id> @ write #<n>" --no-verify
    # move an orphan ref (no branch history pollution):
    git update-ref refs/agent-checkpoints/<agent_id> HEAD
    git reset --soft HEAD~1   (keep worktree dirty for the agent; ref points at the snapshot)
- Emit CHECKPOINT event { agent_id, ref, write_count, ts }.
```

The orphan ref `refs/agent-checkpoints/<agent_id>` always points at the latest snapshot. **Even if a branch is rewritten or a bad merge drops edits, the checkpoint ref still has them** — this is the recovery substrate.

### 4.3 Divergence detection

`mergeRunner` periodically (default every 30s, and on `request_merge`):

```
for each active agent branch agent/<id>:
  compute git merge-base trunk agent/<id>
  behind = count commits on trunk since merge-base
  ahead  = count commits on agent/<id> since merge-base
  if behind > 0 and ahead > 0:
      emit WARN(divergent) — "agent <id> is <behind> behind, <ahead> ahead of trunk"
      mark divergent in agent record (shown in TUI)
```

### 4.4 Auto-merge of non-conflicting changes

```
merge(agent_id):
  trunk = "main"
  branch = "agent/<id>"
  # try a clean fast-forward-ish merge of branch into trunk
  git checkout trunk (in the main worktree, not the agent's)
  git merge --no-ff branch --no-commit --no-verify
  if exit 0 and no conflict markers:
      git commit -m "merge: agent/<id> → trunk (auto)"
      emit MERGE_OK { agent_id, trunk_commit }
      # catch the agent's branch up:
      git branch -f branch trunk   (or rebase agent branch onto trunk)
      return {status:"merged"}
  else:
      git merge --abort
      # fall through to conflict handling §4.5
```

Only **non-conflicting** changes auto-merge. If `git merge` reports conflicts, nothing is committed to trunk — the agent branch is untouched and the conflict is surfaced.

### 4.5 Conflict handling and the LLM arbiter (off the gate path)

```
on merge conflict:
  1. git merge --abort  (trunk stays clean)
  2. Attempt git rebase branch onto trunk in a scratch worktree:
       git worktree add .agentic/merge-staging/<id> branch
       git -C <staging> rebase trunk
  3. If rebase has no conflicts: fast-forward trunk to staging HEAD; done.
  4. If rebase has conflicts:
       collect conflicted files + both sides' intent (from CLAIM notes +
         recent INTENT/WARN bus events for those paths).
       Invoke headless LLM arbiter:
         prompt = <conflict diff> + <A intent> + <B intent> + <project SCRATCHPAD>
         arbiter proposes a resolution per file (or "needs human").
       If arbiter returns a clean resolution:
         apply it, continue rebase, merge to trunk.
         emit MERGE_OK { arbiter:true }.
       If arbiter says "needs human" or resolution fails to apply:
         freeze both agents on the conflicted path (pause),
         emit MERGE_CONFLICT { paths, agent_ids },
         surface in TUI conflict view + web dashboard,
         leave conflict-replay option available (§4.6).
```

**The arbiter is invoked only on merge conflicts, never on the gate path.** The gate path is pure in-memory lease lookup. The arbiter runs in `mergeRunner`, a background goroutine with no deadline coupling to agent writes.

### 4.6 Conflict-replay (addition #3)

When a session "loses" a merge (its edits were dropped or it was rebased out):

```
replay(loser_agent_id, onto=trunk):
  1. loser_cp = refs/agent-checkpoints/<loser_agent_id>   # has the lost edits
  2. Identify the set of commits unique to the loser between merge-base and loser_cp:
       git log --cherry-pick --right-only --no-merges trunk...loser_cp
  3. In a scratch worktree checked out at <onto>:
       for each commit: git cherry-pick <commit>
         on conflict: try arbiter resolution (same §4.5); if fail, stop.
  4. If all cherry-picks apply: offer to user (TUI/web) "apply B's <n> lost
     edits onto trunk?" → on confirm, fast-forward trunk.
  5. Emit DONE { agent_id:loser, replayed:true, onto:trunk }.
```

### 4.7 Step-by-step: "A deletes code B is adding back"

Setup: A (claude, `a_A`) is refactoring `src/utils.ts` and deletes a block. B (opencode, `a_B`) is simultaneously adding code back into that same block in `src/utils.ts`.

**Prevention path (how it's prevented):**

1. **Isolation:** A and B are in separate worktrees on `agent/a_A` and `agent/a_B`. A's delete happens in A's worktree only. B's add happens in B's worktree only. **No live clobber is possible.**
2. **Lease:** When A starts the refactor it calls `claim_file("src/utils.ts", on_conflict:"pause")` (or the adapter infers a subtree claim from A's first write). When B's pre-write hook fires `POST /gate/pre-write` for `src/utils.ts`:
   - Gate: `findHolder("src/utils.ts")` → `a_A`. Conflict.
   - Policy `pause`: coordinator pauses B (opencode `POST /session/a_B/pause`), returns `deny` to B's permission-gate. B's write never reaches disk. B does not burn tokens fighting.
   - Emits `BLOCKED {agent_id:a_B, holder:a_A, path:src/utils.ts, policy:pause}` + `PAUSED`.
3. **Checkpoint:** A's deletes are checkpointed to `refs/agent-checkpoints/a_A` every 5 writes. B's prior adds are checkpointed to `refs/agent-checkpoints/a_B`. Neither's work is ever lost.
4. **Resolution:** When A's task ends (or A releases the lease), B is auto-resumed, promoted to `claimed`, and can now write — **but onto trunk that already includes A's delete** (after A's auto-merge). The coordinator emits `WARN` to B: "A recently deleted lines in this region." B's adapter shows the warning; B re-reads the file and adds its code on top of A's refactored version, not a stale one.
5. **Merge:** A's branch auto-merges to `main` (no conflict — B hasn't written yet). B's branch later merges; if B's add hits the region A deleted, Git reports a conflict → arbiter or human resolves. **Never silent.**

**Recovery path (if it slips through — e.g., A never claimed the lease, both wrote, and a bad merge dropped B's adds):**

1. B's checkpoint ref `refs/agent-checkpoints/a_B` still contains B's added block.
2. Coordinator (or user via TUI) runs `replay(a_B, onto=main)`:
   - `git log --cherry-pick --right-only --no-merges main...refs/agent-checkpoints/a_B` → B's add commits.
   - Cherry-pick onto `main`. If the region A deleted conflicts with B's add → arbiter resolves (sees both intents: A "removing dead code", B "adding back X for feature Y"). If arbiter proposes keeping B's add → apply, fast-forward `main`.
3. User sees in conflict view: "B's lost edit restored onto trunk. Apply?" → confirm.
4. Emits `DONE { agent_id:a_B, replayed:true }`.

**At no point is B's work silently lost.** The checkpoint ref is the irreversible safety net.

---

## 5. Event model & stage inference

### 5.1 Canonical event schema

The coordinator emits one canonical shape for all telemetry and bus events. This is what the TUI, web dashboard, and late-joining agents consume.

```json
{
  "type": "INTENT" | "WARN" | "CLAIM" | "RELEASE" | "BLOCKED" | "DONE"
        | "PAUSED" | "RESUMED" | "CHECKPOINT" | "MERGE_OK" | "MERGE_CONFLICT"
        | "ACK_REQUESTED" | "ACK_GRANTED" | "PROTECTED_PATH_DENIED",
  "ts": 1734900000,
  "agent_id": "a_01H8X9...",
  "vendor": "claude" | "opencode" | "codex" | "gemini",
  "native_session_id": "01H8X9...",
  "task_title": "Build auth flow",
  "stage": "explore" | "plan" | "edit" | "test" | "blocked" | "done",
  "current_file": "src/auth/login.ts",
  "last_tool": "Write",
  "last_intent": "about to write src/auth/login.ts",
  "branch": "agent/a_01H8X9...",
  "worktree": "/repo/.agentic/worktrees/a_01H8X9...",
  "cost_usd": 0.42,
  "tokens_in": 12000,
  "tokens_out": 3400,
  "liveness": "alive" | "stuck" | "dead",
  "path": "src/auth/login.ts",          // when event is path-scoped
  "payload": { /* type-specific, see §3.4 for bus types */ }
}
```

### 5.2 Stage inference FSM

Per-agent finite state machine driven by file events + tool signals. Explicit `set_stage` calls (from the agent's slash command) override inference.

```
                  ┌─────────┐  first write/edit event   ┌──────┐
   session start  │ explore │ ─────────────────────────▶ │ edit │
        ┌────────▶│         │                             │      │
        │         └────┬────┘                             └──┬───┘
        │              │ no file events for N sec           │
        │              ▼ (or explicit /plan)                │ test cmd detected
        │         ┌─────────┐                               │ (Bash npm test,
        │         │  plan   │                               │  file write to
        │         └────┬────┘                               │  *_test.*)
        │              │ write event                        │
        │              ▼                                    ▼
        │         ┌──────┐  ◀──── test passes/fails ────┌──────┐
        │         │ edit │                              │ test │
        │         └──┬───┘                              └──┬───┘
        │            │ lease denied                        │
        │            ▼                                     │
        │       ┌─────────┐                                │
        │       │ blocked │ ◀── any state, on BLOCKED ─────┤
        │       └────┬────┘                                │
        │            │ lease released                       │
        │            ▼                                      │
        │       (resume to prior state)                     │
        │                                                   │
        │            session end / explicit /done           │
        │            ▼                                      │
        │       ┌──────┐                                    │
        └───────│ done │ ◀──────────────────────────────────┘
                └──────┘
```

| Signal | Source | Transition |
|---|---|---|
| file read (no writes yet) | fsnotify OPEN / vendor stream | → explore |
| idle (no events for `idle_sec`, default 20) | timer | → plan (from explore) |
| first write/edit | post-write hook / vendor stream | → edit |
| test command | vendor `Bash`/`command_execution` tool matching test regex | → test |
| lease deny / BLOCKED | gate | → blocked (save prior state) |
| lease release / RESUMED | gate | restore prior state |
| session end | `/session/end` | → done |
| idle for `dead_sec` (default 300) | timer | liveness: stuck → dead |

### 5.3 Per-vendor normalizer table

| Vendor | Native event | → canonical fields |
|---|---|---|
| **claude code** | `claude -p --output-format stream-json` `tool_use` with `name:"Write"\|"Edit"\|"MultiEdit"` | `last_tool`=name, `current_file`=tool_input.file_path, `stage`=edit, `last_intent`="write "+path |
| claude code | stream-json `tool_use` `name:"Bash"` with `command` matching `(^|\|)\s*(npm\|yarn\|pnpm\|cargo\|go)\s+(test\|t)` | `stage`=test |
| claude code | stream-json `assistant` text containing "I'll plan"/"let me explore" (heuristic) or `/plan` command | `stage`=plan |
| claude code | `PostToolUse` hook stdin `{tool_name, tool_input}` | `last_tool`, `current_file` (post-write, releases lock) |
| claude code | transcript JSONL `~/.claude/projects/<proj>/<sid>.jsonl` (fallback when stream-json unavailable) | same as stream-json, parsed from assistant/tool rows |
| **opencode** | SSE `/event` `tool.before` `{tool:"write"\|"edit"\|"patch"\|"multiedit", path}` | `last_tool`, `current_file`, `stage`=edit (pre-write) |
| opencode | SSE `tool.after` | post-write, releases lock, audit |
| opencode | SSE `session.updated`/`session.idle` | liveness update, `stage` from idle FSM |
| opencode | SSE `message.part` containing test command | `stage`=test |
| **codex** | `codex exec --json` `item.completed` `type:"file_change"` `changes:[{path,kind}]` | `current_file`=path, `last_tool`="apply_patch", **post-write** (audit + lock release only — NOT a gate) |
| codex | `codex exec --json` `command_execution` `{command}` matching test regex | `stage`=test |
| codex | `thread.started` | session identity (native_session_id=thread_id) |
| **gemini cli** | `-p --output-format stream-json` `tool_use` with `name:"write_file"\|"replace"` | `last_tool`=name, `current_file`=args.file_path, `stage`=edit |
| gemini cli | `tool_result` | post-write release |
| gemini cli | `result` event | `stage`→done |
| **all** | `heartbeat` with explicit `stage` | overrides FSM |

**Known schema gaps** (from ADAPTERS.md): opencode and gemini `--format json` field-level schemas are unpublished. The normalizers for those two are written against a captured sample session during the MVP spike; a `vendor_normalizer_<vendor>.go` file holds the field-path config so it can be patched without recompiling the FSM.

---

## 6. Durable state & crash recovery

### 6.1 On-disk layout

```
~/.agentic-terminal/                       # user-global (daemon)
├── config.toml                            # global policy defaults
├── state.db                               # SQLite WAL
└── state.db-wal

<repo>/.agentic/                           # per-project
├── config.toml                            # project policy (protected paths, N, ttl)
├── SCRATCHPAD.md                          # shared intent doc (addition #1)
├── bus.jsonl                              # append-only event log (durable bus)
├── audit.jsonl                            # every write/delete/merge, per session
├── state.db                               # project-scoped SQLite (leases, agents, cost, acks)
├── state.db-wal
├── worktrees/
│   └── <agent_id>/                        # git worktree on branch agent/<agent_id>
├── merge-staging/
│   └── <agent_id>/                        # ephemeral worktree for rebases
└── adapters/
    ├── claude/   (.claude/settings.json, hooks, .mcp.json, skills)
    ├── opencode/ (opencode.json, commands/)
    ├── codex/    (config.toml overlay)
    └── gemini/   (settings.json, extension/)
```

### 6.2 Storage formats and schemas

**SQLite (`state.db`)** — WAL mode, `synchronous=NORMAL`, single writer goroutine.

```sql
CREATE TABLE agents (
  agent_id          TEXT PRIMARY KEY,
  vendor            TEXT NOT NULL,
  native_session_id TEXT NOT NULL,
  task_title        TEXT,
  model             TEXT,
  branch            TEXT NOT NULL,
  worktree          TEXT NOT NULL,
  stage             TEXT NOT NULL,
  liveness          TEXT NOT NULL,
  cost_usd          REAL DEFAULT 0,
  tokens_in         INTEGER DEFAULT 0,
  tokens_out        INTEGER DEFAULT 0,
  write_count       INTEGER DEFAULT 0,
  last_heartbeat    INTEGER NOT NULL,
  created_at        INTEGER NOT NULL,
  UNIQUE(vendor, native_session_id)
);

CREATE TABLE leases (
  lease_id    TEXT PRIMARY KEY,
  agent_id    TEXT NOT NULL REFERENCES agents(agent_id),
  path        TEXT NOT NULL,
  mode        TEXT NOT NULL,           -- file|subtree|glob
  glob        TEXT,
  on_conflict TEXT NOT NULL,
  acquired_at INTEGER NOT NULL,
  expires_at  INTEGER NOT NULL,
  last_heartbeat INTEGER NOT NULL,
  note        TEXT
);

CREATE TABLE lease_waiters (
  seq          INTEGER PRIMARY KEY AUTOINCREMENT,
  lease_id     TEXT NOT NULL REFERENCES leases(lease_id),
  agent_id     TEXT NOT NULL REFERENCES agents(agent_id),
  requested_at INTEGER NOT NULL,
  policy       TEXT NOT NULL
);

CREATE TABLE cost_ledger (
  ts        INTEGER NOT NULL,
  agent_id  TEXT NOT NULL,
  vendor    TEXT NOT NULL,
  cost_usd  REAL NOT NULL,
  tokens_in INTEGER, tokens_out INTEGER,
  PRIMARY KEY(ts, agent_id)
);

CREATE TABLE acks (
  ack_id      TEXT PRIMARY KEY,
  op          TEXT NOT NULL,           -- delete|force-push|drop-commit
  path        TEXT, commit TEXT,
  requested_by TEXT NOT NULL,
  required_from TEXT NOT NULL,         -- agent_id or "human"
  granted_at  INTEGER,
  granted_by  TEXT
);

CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT);  -- bus_seq, etc.
```

**JSONL (`bus.jsonl`, `audit.jsonl`)** — append-only, one canonical event per line. `bus.jsonl` is the durable bus history (addition #9 time-travel substrate). `audit.jsonl` records every write/delete/merge with `agent_id, path, action, diff_ref, ts`.

**git orphan refs** — `refs/agent-checkpoints/<agent_id>` (addition #2). Not under `refs/heads`; not garbage-collected as long as the agent record exists (we set `gc.reflogExpire=never` for these refs via `git config`).

### 6.3 Crash recovery sequence

Coordinator startup (`agentic-coord serve --recover`):

```
1. Open state.db (WAL); if -wal exists, SQLite auto-replays on open.
2. Load agents table → in-memory agentReg.
   For each agent: mark liveness="stuck" (will become "alive" on first
   heartbeat within grace_sec, else "dead" after dead_sec).
3. Load leases + lease_waiters → in-memory leaseTable.
   Leases whose expires_at < now are expired immediately; waiters promoted.
4. Re-open bus.jsonl (tail), read last seq from meta; resume busWriter.
5. Verify worktrees exist:
     for each agent in reg:
       git -C <worktree> rev-parse HEAD  → if fails, worktree gone;
       mark agent dead, emit WARN(worktree-missing).
6. Re-arm fsnotify watchers on all active worktrees.
7. Start HTTP listener + MCP server + SSE.
8. Adapters reconnect: each CLI's hook fires /session/heartbeat (or
   SessionStart if the CLI was restarted); coordinator re-binds
   native_session_id → agent_id. tmux panes that survived keep running;
   panes that died are detected (tmux pane-dead event) and the agent
   marked dead after grace.
9. Emit RESUMED events for re-bound agents; emit lease RELEASE for any
   agent that fails to heartbeat within grace_sec.
```

**Guarantee:** no lease is silently lost; no bus event is silently dropped; no checkpoint is lost (git refs survive daemon crashes). The worst case is a brief stall on agents whose gate calls fail while the daemon is down — adapters fail-closed (deny the write) per the latency contract, so no unsafe write lands.

---

## 7. Fleet TUI

### 7.1 tmux-backed layout

The TUI is launched by `agentic tui` (the coordinator's TUI driver). It creates a tmux session `agentic-fleet` with this layout:

```
┌──────────────────────────────────────────────────────────────────────┐
│ AGENTIC FLEET  | 4 agents  | $1.23 spent  | ● no conflicts           │  ← overview top bar
├──────────────────────────────┬──────────────────────────────┬────────┤
│  [A] claude  Build auth      │  [B] opencode  Billing       │        │
│  edit  src/auth/login.ts     │  test  src/bill/invoice.go   │        │
│  🔒 src/auth   $0.42  12k tok │  🔒 src/bill   $0.31  8k tok  │        │
│  ─────────────────────────── │  ─────────────────────────── │ OVER-  │
│  > agent is typing...        │  > running go test ./...      │ VIEW   │
│  (live CLI transcript)       │  (live CLI transcript)        │ pane   │
│                              │                              │ (bub-  │
├──────────────────────────────┼──────────────────────────────┤ bletea)│
│  [C] codex  Refactor utils   │  [D] gemini  Cleanup dead     │        │
│  edit  src/utils.ts          │  explore  src/legacy/         │        │
│  ⏸ paused (held by A)        │  free  $0.11  3k tok          │        │
│  ─────────────────────────── │  ─────────────────────────── │        │
│  > (paused)                  │  > reading files...           │        │
└──────────────────────────────┴──────────────────────────────┴────────┘
```

- **One tmux pane per session** running the actual CLI (so the user can interact directly).
- **Overview pane** (right): a bubbletea app rendering the fleet table, lease matrix, cost meter, and conflict list. Subscribes to `GET /event` SSE for live updates.
- **Top bar**: aggregate status — agent count, total cost, conflict indicator, kill-switch state.

### 7.2 Per-pane statusline

Each session pane's tmux `pane-border-status` (top line) shows:

```
[<id-short>] <vendor-icon> <vendor>  <task_title>   <stage>  <current_file>   🔒<locked_paths>  $<cost>  <tokens>k  <liveness>
```

Vendor icon/color (addition #4):

| Vendor | Icon | Color (tmux) |
|---|---|---|
| claude code | `✦` | bright magenta |
| opencode | `◉` | bright cyan |
| codex | `◆` | bright green |
| gemini cli | `✧` | bright blue |

Liveness: `●`=alive, `◔`=stuck, `○`=dead, `⏸`=paused.

### 7.3 Overview pane tabs (bubbletea)

| Tab | Content |
|---|---|
| Fleet | table of all agents (vendor, task, stage, file, branch, cost, liveness, leases) |
| Leases | path → holder map; waiters per lease; expiry countdown |
| Bus | live event stream (filter by type/agent) |
| Conflicts | open merge conflicts; divergent branches; ACK requests |
| Cost | per-agent + fleet-total cost meter (addition #6) |

### 7.4 Controls (keyboard, from overview pane)

| Key | Action |
|---|---|
| `p` | pause selected agent (or all with `P`) |
| `r` | resume selected agent (or all with `R`) |
| `k` | kill selected agent (ends session, releases leases, offers merge) |
| `f` | force-release the selected agent's lease on a chosen path |
| `m` | trigger merge for selected agent (or all with `M`) |
| `c` | open conflict view (diff of conflicted paths, arbiter proposal) |
| `K` | kill-switch (pause all, deny all gates) |
| `d` | toggle dry-run mode (addition #8) |
| `t` | open time-travel timeline for a path |
| `?` | help |

### 7.5 Web dashboard (additional scope)

Served at `http://127.0.0.1:7777/dashboard`. Static SPA (single HTML + JS bundle, no build step — vanilla or preact) consuming the SSE feed and REST API. Additional scope beyond the TUI:

| View | Content |
|---|---|
| **Time-travel timeline** (addition #9) | per-path scrubber: "what did the fleet do to `src/utils.ts` in the last 10 min" — every write/delete/merge event with diff refs; click to `git show` the diff |
| **Cost meter** | stacked area chart per agent over time; fleet total; burn rate |
| **Conflict history** | all past MERGE_CONFLICT events with resolution (auto/arbiter/human), replay actions |
| **Audit log** | searchable `audit.jsonl` content |
| **Replay** | button to trigger `replay(agent_id, onto=trunk)` for a lost session |

### 7.6 Native macOS app frontend (shipped default UI)

The bubbletea/tmux TUI above (§7.1–7.4) is **legacy / opt-in** (`agentic cockpit`, for headless/SSH contexts). The default UI is now a **native macOS app** built with SwiftUI + SwiftTerm, living in `app/`. No Xcode is required to build it — only Command Line Tools + `swift` (SwiftPM produces the binary, `app/bundle.sh` wraps it into `Agentic.app`).

```
./agentic  ──ensureCoordinator (loopback 127.0.0.1:7777, Setsid-detached)──▶  Go coordinator (unchanged)
   │
   └─ open -a Agentic.app --args --addr <addr> --bin <self-path>
                      │
                      ▼
            Agentic.app (SwiftUI + SwiftTerm)
                │  URLSession → 127.0.0.1:7777 (GET /agents, /leases, /bus, /file-history; POST /session/start, /pause|resume, /merge*, /session/end)
                │  Process → `<bin> wire-adapter <id> <worktree> <branch> <addr>` (bakes .claude/settings.json + .mcp.json + skills into the worktree BEFORE claude spawns)
                │  SwiftTerm LocalProcessTerminalView → PTY running `claude` (cwd=worktree, 5 AGENTIC_* env, identical to the CLI's launchVendor)
                ▼
            per-agent claude sessions (gated + checkpointed identically to the TUI path — the agent_id is baked into the hook URL by adapters.Generate)
```

Key properties:

- **Coordinator-agnostic.** The app is a thin loopback HTTP client + a PTY spawner; the coordinator is 100% tmux-agnostic (`grep tmux internal/coordinator/*.go` hits comments only). A Swift-spawned claude is gated/checkpointed identically to a tmux-spawned one because the hooks fire from claude's own `settings.json`.
- **`agentic wire-adapter` subcommand** (`cmd/agentic/wire_adapter.go`) runs `adapters.Generate` in-process so the app can bake hooks into a worktree before spawning claude without reimplementing the Go logic. Exit 0 → "ok"; exit 1 → Generate failure; exit 2 → usage error (distinguished via `errors.Is(err, errWireAdapterUsage)`).
- **`GET /bus` route** (`internal/coordinator/server.go`) wraps `bus.Scan()` and returns `{"events":[]}` (not null) when empty; 405 on non-GET. Powers the Bus inspector.
- **PTY lifetime.** Each agent owns one `TerminalPaneController` (a `LocalProcessTerminalView` wrapped in `NSViewRepresentable`) stored in `AppModel.terminals[id]` so switching the sidebar selection re-parents the view without killing the PTY. `startProcess(claude, env=5 AGENTIC_*, cwd=worktree)` is gated on a one-shot KVO observer on `view.bounds` (the 0×0-PTY gotcha). On `applicationWillTerminate`, `AppDelegate` calls `AppModel.shutdown()` which terminates every PTY + ends every session (best-effort — claude children are SIGHUP'd rather than orphaned).
- **`@MainActor`-isolated `AppModel`.** All `@Observable` state is mutated on the main actor; URLSession work runs off-actor and resumes to main for assignment (no background-thread publishing warnings). The PTY-exit callback hops to main before touching the model.
- **Honest FAIL-OPEN indicator.** When `coordinatorReachable == false`, the status dot is red with the label "Coordinator unreachable — writes fail OPEN — not closed" and the operator buttons disable; the terminal stays interactive. The UI never claims the gate is closed/paused during downtime (the hooks fail OPEN; isolation model C confines any ungated write to the agent's own worktree).
- **Sandbox OFF, unsigned, v1.** PTY spawn of a PATH-resolved `claude` + loopback sockets need it. Notarization + a sandbox-on path is a follow-up (see `app/bundle.sh` header).

Build/run: `make build` (Go CLI + Swift app + bundle into `app/build/Agentic.app`), `make run` (build + `./agentic`), `make test` (`go test -race ./...`). The Go CLI's `appCmd` resolves the bundle relative to `os.Executable()` (NOT `repo.TopLevel()` — agentic-terminal may be an untracked subtree of a parent git repo whose toplevel is a different dir), overridable with `--app`.

Caveat: `open -a Agentic.app --args …` delivers `--args` only at first launch; if the app is already running a second `./agentic --addr X` activates it without re-delivering args. Fine for v1 (single coordinator on the default loopback addr).

---

## 8. Safety guardrails

### 8.1 Protected-path policy engine (addition #8)

Configured in `.agentic/config.toml`:

```toml
[protected]
# Hard deny — never writable by any agent
deny = [
  '^\.git/',
  '^\.env(\..*)?$',
  '^\.aws/',
  '^\.ssh/',
  'secrets\.json$',
  '\.pem$',
]
# Approval required — write blocked until a human (or cross-session ACK) grants
approval_required = [
  '^package-lock\.json$',
  '^yarn\.lock$',
  '^pnpm-lock\.yaml$',
  '^Cargo\.lock$',
  '^go\.(sum|mod)$',
  '^(dist|build|out|node_modules|__generated__)/',
]
```

Engine (`ProtectPath` in the gate path):

```
for regex in deny:
  if regex.Match(abspath): → DENY(reason="protected:hard-deny"); emit PROTECTED_PATH_DENIED
for regex in approval_required:
  if regex.Match(abspath):
    → create ACK request (op="write", path)
    → DENY(reason="protected:needs-approval", needs_ack=true)
    → broadcast ACK_REQUESTED; block until ACK_GRANTED or human approval via TUI/web
```

The engine runs **before** the lease check in the gate path (still in-memory, still <200ms — regex match is microseconds).

### 8.2 Kill-switch

`POST /admin/kill-switch` (or `K` in TUI):

- Sets global `killSwitch = true` (atomic bool).
- Gate path: if `killSwitch` → `DENY(reason="kill-switch active")` for **all** writes, regardless of leases.
- Pauses every agent (tmux panes frozen).
- Emits `PAUSED` for all agents + a `KILL_SWITCH` bus event.
- Resumed by `POST /admin/resume` (all) or per-agent.

### 8.3 Dry-run mode (addition #8)

`POST /admin/dry-run` (or `d` in TUI) toggles `dryRun = true`:

- Gate path returns `ALLOW` but the **adapter redirects the write to a staging path** instead of the real file:
  - claude code: return `updatedInput.file_path = "<worktree>/.agentic-staging/<path>"` in PreToolUse (supported per ADAPTERS.md).
  - opencode: plugin rewrites the tool path before execute.
  - codex/gemini: hook returns rewritten `tool_input` (gemini supports `hookSpecificOutput.tool_input`; codex apply_patch args rewrite).
- Post-write audit records the staged path.
- Nothing lands in the real worktree until the user approves via TUI/web (`APPLY` action promotes staging → real path in one batch).

### 8.4 Audit log

Every write/delete/merge appends to `.agentic/audit.jsonl`:

```json
{"ts":1734900000,"agent_id":"a_01H8X9...","vendor":"claude","action":"write","path":"src/auth/login.ts","bytes":412,"diff_ref":"refs/agent-checkpoints/a_01H8X9...","lease_id":"L_01H8...","dry_run":false}
```

Used by the web dashboard's audit view and as evidence for post-incident review.

### 8.5 Destructive-op cross-session ack (addition #8)

When an agent attempts an operation classified as destructive (delete of a non-empty path, force-push, commit-drop), the gate or the merge runner:

1. Calls `request_ack({op, path|commit})`.
2. Coordinator determines `required_from`: any agent holding a lease overlapping the path, or `"human"` if no relevant holder.
3. Broadcasts `ACK_REQUESTED`. The required agent's next heartbeat receives the pending ACK; its adapter surfaces a prompt (or auto-denies if `auto_deny_destructive=true` in config).
4. On `ACK_GRANTED` (or human approval via TUI), the op proceeds. On deny or timeout (default 120s), the op is blocked and the agent paused.

---

## 9. Tech stack recommendation

### 9.1 Coordinator language: **Go**

| Criterion | Go | Rust | Node | Python |
|---|---|---|---|---|
| Single static binary | yes (native) | yes (native) | no (needs runtime/node) | no (needs interp) | 
| <200ms gate (concurrent map + RWMutex) | yes, trivial | yes, but more code | yes (single-threaded ok for map) | risky (GIL; asyncio ok but SQLite/regex fine) |
| Cross-platform MCP server | mcp-go v0.31 (already cached) | rmcp crate | @modelcontextprotocol/sdk | mcp python sdk |
| HTTP + SSE server | net/http (stdlib) | axum/hyper | std http / express | aiohttp / fastapi |
| fsnotify (kqueue + inotify) | fsnotify/fsnotify | notify crate | chokidar | watchdog |
| tmux glue (subprocess) | os/exec (trivial) | std::process | child_process | subprocess |
| SQLite (pure, no CGO) | modernc.org/sqlite (pure Go) | rusqlite (needs SQLite lib) | better-sqlite (native) | std sqlite3 |
| Distribution | one binary + tmux | one binary + tmux | needs node + deps | needs python + venv |

**Recommendation: Go.** Rationale: single static binary is a stated goal; the gate is a concurrent read-heavy workload where Go's `sync.RWMutex` + goroutine model is the lowest-friction correct option; mcp-go is already available; `net/http` SSE is stdlib; `modernc.org/sqlite` gives pure-Go SQLite (no CGO, keeps static binary); tmux orchestration is just `os/exec`. Rust is equally fast on the gate but costs more to write/maintain for a daemon of this shape and offers no marginal benefit at the <200ms budget. Node/Python lose on the single-binary + distribution criterion.

### 9.2 TUI: **bubbletea + tmux**

The fleet TUI is **tmux-backed** (requirement): one pane per CLI session (the CLI runs interactively inside) + a bubbletea overview pane. bubbletea is Go-native, pairs with the static binary, and renders the overview table/lease matrix/conflict view without leaving the terminal. ratatui (Rust) would force a second language; textual (Python) would force a runtime. tmux is a runtime dependency, installed via `brew install tmux` (macOS) / `apt install tmux` (Linux); the coordinator checks for it on startup and prints install guidance if missing.

### 9.3 State store

- **SQLite** (`modernc.org/sqlite`, pure Go, WAL) for structured state (leases, agents, cost, acks).
- **JSONL** (append-only) for the bus log and audit log (trivial append, easy tail/grep, time-travel substrate).
- **git orphan refs** for checkpoints (free, durable, content-addressed).

### 9.4 Build & distribution

```
bin/agentic-coord      # the daemon + TUI + MCP server + HTTP + web dashboard
bin/agentic            # thin user-facing CLI wrapper:
                       #   agentic tui      → starts coordinator + tmux fleet
                       #   agentic add <vendor> <prompt>  → new session
                       #   agentic status   → fleet snapshot
                       #   agentic merge <agent>  → trigger merge
```

- `go build -o bin/agentic-coord ./cmd/coordinator` → single static binary (CGO disabled, `modernc.org/sqlite` is pure Go).
- Web dashboard assets embedded via `go:embed` (no external files).
- Per-CLI adapter configs are **generated** by `agentic add` into the project's `.agentic/adapters/<vendor>/` and symlinked into the vendor's expected location (`.claude/`, `opencode.json`, etc.) — no per-vendor compiled code.
- macOS first (kqueue via fsnotify); Linux second (inotify). Both supported by the same Go code path.

### 9.5 Project structure

```
agentic-terminal/
├── cmd/
│   ├── coordinator/         # main.go — daemon entry
│   └── agentic/             # thin CLI wrapper
├── internal/
│   ├── coordinator/         # core engine
│   │   ├── gate.go          # /gate/pre-write handler
│   │   ├── lease.go         # leaseTable + RWMutex
│   │   ├── bus.go           # eventBus + JSONL writer
│   │   ├── agents.go        # agentReg + session lifecycle
│   │   ├── stage.go         # stage FSM
│   │   ├── protect.go       # protected-path engine
│   │   ├── merge.go         # merge runner + arbiter dispatch
│   │   ├── checkpoint.go    # orphan-ref checkpoint runner
│   │   └── replay.go        # conflict-replay
│   ├── mcpserver/           # MCP tool handlers (mcp-go)
│   ├── httpsrv/             # HTTP + SSE handlers
│   ├── adapters/            # per-vendor config generators + normalizers
│   │   ├── claude.go
│   │   ├── opencode.go
│   │   ├── codex.go
│   │   ├── gemini.go
│   │   └── normalize.go     # canonical event mapping table
│   ├── git/                 # worktree + checkpoint + merge git ops
│   ├── store/               # SQLite + JSONL persistence
│   ├── tui/                 # bubbletea overview + tmux pane mgr
│   └── dashboard/           # embedded web assets + API
├── web/                     # dashboard static source (preact/vanilla)
├── adapters/                # template configs written into .agentic/
├── go.mod
├── REQUIREMENTS.md
├── ADAPTERS.md
└── ARCHITECTURE.md
```

---

## 10. MVP cut

### 10.1 Scope

**Two CLIs: claude code + opencode.** Rationale (from ADAPTERS.md): these are the two strongest surfaces — claude code has PreToolUse HTTP hooks, stream-json, `.mcp.json`, skills, and a structured statusline; opencode has the cleanest external intercept (HTTP permission-gate via SSE, no plugin deploy needed). Together they exercise both gate styles (HTTP hook vs SSE permission-gate) and prove the cross-vendor model. Codex (post-write-only stream + TUI statusline) and gemini (OAuth headless gap, unpublished JSON schema) are deferred to v2.

### 10.2 In / Out

**In (MVP):**
- Coordinator: HTTP gate + session lifecycle + MCP server (claim/release/get_stage/set_stage/list_agents/heartbeat/post_intent) + event bus (JSONL) + SQLite state.
- Adapters: claude code (PreToolUse HTTP hook → `/gate`, `.mcp.json` → `/mcp`, skills for `/claim` `/release` `/stage`, statusLine) and opencode (`edit:"ask"` → SSE permission-gate → `/permissions`, `opencode.json` mcp + commands).
- Isolation model C: worktree-per-session + branch + auto-checkpoint to orphan refs (every N writes).
- Enforcement: hard leases (file + subtree granularity), pause-on-conflict, advisory INTENT/WARN.
- Stage inference FSM (file events + tool signals).
- Fleet TUI: tmux pane-per-session + bubbletea overview (Fleet + Leases + Bus tabs).
- Crash recovery: SQLite + JSONL reload, lease re-bind on heartbeat.
- Protected-path engine (deny + approval-required).
- Cost meter per agent (from claude statusline cost / opencode SSE).
- Kill-switch + pause/resume.

**Out (deferred to v2):**
- codex and gemini adapters.
- Headless LLM arbiter (v2; MVP surfaces conflicts to human via TUI).
- Auto-merge to trunk (MVP: manual `agentic merge` trigger; checkpoints + branches still prevent loss).
- Conflict-replay cherry-pick flow (MVP: user manually cherry-picks from checkpoint refs; the refs are there).
- Web dashboard (MVP: TUI only).
- Time-travel timeline (addition #9) (MVP: bus.jsonl is being written; viewer is v2).
- Dry-run mode (addition #8) (v2).
- Destructive-op cross-session ack (addition #8) (v2).
- Glob-lease granularity (MVP: file + subtree only).
- Lease downgrade.

### 10.3 Milestones to a working demo

| # | Milestone | Done when |
|---|---|---|
| M1 | **Coordinator skeleton** — Go module, HTTP server on :7777, SQLite WAL open, `/session/start` + `/session/heartbeat` + `/gate/pre-write` (in-memory lease map, no persistence yet). | `curl /session/start` returns `agent_id`; a second `/gate/pre-write` on a claimed path returns `deny`. |
| M2 | **Lease protocol** — claim/release/expire, `leaseSweeper`, pause-on-conflict, bus events + `bus.jsonl` append, SQLite persistence + crash reload. | Kill coordinator, restart → leases restored; an expired lease auto-releases. |
| M3 ✅ | **MCP server** — mcp-go wiring, `claim_file`/`release_file`/`get_stage`/`set_stage`/`list_agents`/`heartbeat`/`post_intent` at `/mcp`. HTTP + MCP share one coordinator (one gate). | `claude mcp add` connects; a claude session can call `claim_file` and see it in `list_agents`. ✅ Verified live: streamable-HTTP `initialize` + `tools/list` (7 tools) + `claim_file` → `list_agents` shows `held_paths`. `TestMCP_ClaimFile_VisibleInListAgents`, `TestMCP_HTTPAndMCPShareGate`. |
| M4 ✅ | **Git/worktree manager** — `git worktree add` on session start, auto-checkpoint to `refs/agent-checkpoints/<id>` every N writes, SCRATCHPAD.md write. | Two sessions get separate worktrees; after 5 writes each has an orphan ref (`git show-ref refs/agent-checkpoints/<id>`). ✅ Verified: `TestAddWorktree_TwoSessions_Isolated`, `TestCheckpoint_AfterFiveWrites_CreatesOrphanRef` (+ index-clean assertion locking the `reset --mixed` fix), `TestCheckpointRunner_FiveWritesCreatesOrphanRef`, `TestCheckpointNow_ManualSnapshot`, `TestStartSession_NoGitIsolation_RollsBack`. Live smoke (`bash /tmp/m4smoke.sh`): two isolated worktrees, distinct orphan refs, cross-isolation holds, SCRATCHPAD populated, post-checkpoint index CLEAN (nothing staged) + branch tip == trunk. `go test -race ./...` green. |
| M5 ✅ | **claude code adapter** — generated `.claude/settings.json` (PreToolUse/PostToolUse/SessionStart/SessionEnd `type:"http"` hooks → `/hook/{agent_id}/*`, agent_id baked into URL), `.mcp.json`, `/claim` `/release` `/stage` skills (agent_id baked), statusLine via `curl /hook/{id}/statusline`. `agentic add claude "task"`: healthz → /session/start → Generate → exec claude in worktree. Coordinator `/hook/*` handlers wrap the shared Claim/PostWrite/Heartbeat/EndAgent ops (one gate); `canonicalizeHookPath` strips the worktree prefix from claude's absolute file_path → repo-relative (fixes abs-vs-rel lease key); unknown agent / outside-worktree → deny. | Launch a claude session via `agentic add claude "task"`; it runs in a worktree, writes are gated, statusline shows stage + locked files. ✅ Verified: `TestGenerate_*` (settings/mcp/skills/exclude/sidecar), `TestHookPreWrite_AllowThenDeny`/`_UnknownAgentFailsClosed`/`_PathOutsideWorktreeDenied`/`_AbsolutePathCanonicalized`, `TestHookPostWrite_RefreshesLeaseAndBumpsCheckpoint`, `TestHookSessionEnd_Releases`, `TestHookStatusLine_ReturnsStage`. Live smoke (`/tmp/m5smoke.sh`): `agentic add` (stub claude) generates all adapter files; curl gate gives 200-allow / deny-JSON / unknown-agent-deny; statusline returns stage+model+$cost; bus CLAIM+REFRESH+BLOCKED. Real `claude -p` headless in a worktree wrote `foo.txt` → bus CLAIM+REFRESH for foo.txt. `go test -race ./...` green. FAIL-OPEN caveat documented (claude HTTP hooks fail open when coordinator unreachable; isolation model C confines ungated writes to the agent's own worktree). |
| M6 | **opencode adapter** — generated `opencode.json` (`edit:"ask"`), coordinator subscribes to opencode SSE `/event`, handles `EventPermissionAsked` → `/gate` → `POST /permissions`. | Launch an opencode session; its writes go through the same gate; a conflict with the claude session pauses the opencode session. |
| M7 | **Stage inference + normalizers** — claude stream-json + opencode SSE → canonical events → stage FSM; fsnotify watcher on worktrees. | TUI overview shows live stage transitions (explore→edit→test) for both sessions without any explicit `set_stage`. |
| M8 | **Fleet TUI** — `agentic tui` creates tmux session, pane-per-session, bubbletea overview (Fleet/Leases/Bus tabs), vendor-colored statusline, pause/resume/kill/merge controls. | Operator sees both sessions live, pauses one, triggers a merge, kills a session — all from the overview. |
| M9 | **Conflict surface (manual merge)** — `agentic merge <agent>` runs `git merge branch` into trunk in a staging worktree; on conflict, freezes both agents, shows diff in TUI conflict view; user resolves manually. Checkpoint refs available for recovery. | Two sessions editing the same file → merge surfaces a conflict (not silent); operator resolves; both checkpoint refs intact. |
| M10 | **Crash recovery demo** — kill -9 coordinator mid-session; restart; both sessions re-bind via heartbeat, leases intact, bus replayed. | No lease lost; no write lands during downtime (adapters fail-closed); TUI re-attaches. |
| M11 | **Protected paths + kill-switch** — config.toml deny/approval lists enforced at gate; `K` kills all. | A claude session writing `.env` is denied; kill-switch pauses both sessions instantly. |

**Demo scenario (end of M11):** `agentic tui` → add claude "build auth" + add opencode "build billing" → both run in separate worktrees → claude claims `src/auth`, opencode claims `src/bill` → no conflicts → both write freely, gates allow → force opencode to write `src/auth/login.ts` → gate pauses opencode (pause-on-conflict) → claude finishes, releases → opencode resumes → merge both → trunk has both features. Then: kill -9 coordinator → restart → everything resumes. Then: claude writes `.env` → denied. This proves race-safety end-to-end.

### 10.4 Implementation status (build log)

The locked build scope is **claude-only** (the opencode/codex/gemini adapters from M6 are deferred — claude code is good enough; others added later). The milestones above were reordered into a claude-only sequence: **M8 (fleet TUI) → MG (operator guardrails) → M7 (stage + fsnotify) → M9 (merge + replay)**. Each milestone is shipped `impl → tests → race → smoke → code-reviewer → apply MUST-FIX` before the next.

| Milestone | Status | Evidence |
|---|---|---|
| M8 — Fleet TUI | ✅ shipped | `agentic` single command self-daemonizes the coordinator (detached, survives parent), ensures tmux (brew on darwin), creates the `agentic` tmux session with the bubbletea cockpit in window 0, and attaches. Native claude runs in real PTYs in windows 1..n (`tmux new-window -e AGENTIC_*… claude`); Tab cycles, Ctrl-b 0 returns. Fleet/Leases/Bus tabs, insert+normal modes, compose bar (`add/kill/attach/tab`). `go test -race ./...` green (8 pkgs). |
| MG — Operator guardrails + safety | ✅ shipped | **Pause/resume (#7, FR1)**: durable `Agent.Paused` (store column `paused`, migration-guarded) + `Pause`/`Resume` ops + `POST /agent/{id}/pause` `/resume` `/pause-all` `/resume-all` (kill-switch, FR8); pre-write hook denies `"agent paused by operator; resume it to continue"` when paused. **Pause-on-conflict (#7)**: transient in-memory `conflictPaused map[agentID]path` (NOT persisted, auto-resumes when path frees via `resumeConflictOnPath` wired into ReleaseLease/EndAgent/sweepOnce/reapStale) vs durable `Agent.Paused` (operator, persisted, manual Resume only); gate denies if EITHER; new `EvPaused`/`EvResumed` bus events. **Protected-path policy (#8, FR8)**: `Config.ProtectedPatterns` regex deny-list matched against repo-relative lease path BEFORE the gate; defaults `^\.git(/|$)`, `(^|/)\.env$`, `\.lock$` (replaceable via repeatable `--protected`; bad regexes dropped + logged at startup, not fatal). **Cost meter (#6, FR2)**: claude statusline hook `cost.total_cost_usd` → live `Agent.CostUSD` (in-memory) + `cost_ledger` table (durable, written on change). **TUI**: `p`/`r` pause/resume selected, `P`/`R` pause-all/resume-all, `$cost` column, `⏸`/`⚠`/`●`/`○` STAT glyphs, protected-path display line, cursor clamped on fleet shrink. Reviewer MUST-FIX applied: `Resume` no longer 404s a known running agent (exists-vs-changed split); REST pre-write ordering matches hook (protected before paused); dropped `--protected` regexes logged. Tests: `guardrails_test.go` (8: pause/resume loop, M1 idempotent-resume regression guard, kill-switch, conflict-pause+auto-resume, manual-resume-unsticks-conflict, protected engine, cost recording, pause routes) + `cockpit_test.go` MG tests (7). Live-verified: default+custom protected denials, pause deny/re-allow, kill-switch, cost recording, conflict-pause+auto-resume, crash-reload restores agent (fixed a latent 10-vs-11 placeholder bug in `UpsertAgent` that had silently broken ALL agent persistence). **FAIL-OPEN caveat unchanged**: claude HTTP hooks fail OPEN when coordinator unreachable; isolation model C confines ungated writes to the agent's own worktree. Documented, not claimed otherwise. |
| M7 — Stage inference | ✅ shipped (stage FSM) | **Stage FSM** `internal/coordinator/stage.go`: `inferStage(current, toolName, command)` maps claude `tool_name` → stage (Read/Grep/Glob/LS/List→explore, TodoWrite/Task→plan, Write/Edit/MultiEdit/NotebookEdit→edit, Bash→test when the command invokes a test runner). `feedStage` applies the inferred stage and emits `EvStage` **only on an actual transition** (atomic CAS under `agentReg.mu`; no per-write bus spam). Both front doors feed the same FSM: the HTTP hook path (`handleHookPreWrite`) was restructured so **non-gating tools** (Bash, TodoWrite) are allowed (200 empty) WITHOUT running the lease gate but still feed stage (Bash→test, TodoWrite→plan), while gating tools (Write/Edit/MultiEdit/NotebookEdit) run the gate and feed "edit" on `GateAllow`; the REST gate (`handlePreWrite`) feeds "edit" on `GateAllow`. `isTestCommand` is conservative — a regexp matching runner shapes (`go test`, `pytest`, `jest`, …) at **command position** (start or after `&&`/`||`/`;`/`|`), so a runner word buried in a path argument (`cat jest.config.js`, `ls pytest_results.txt`, `grep mocha README`) does NOT count; `go vet` excluded (static analysis, not a test run). `isGatingTool` + `toolCommand` helpers extracted. Adapter `preWriteMatcher` widened to `Write|Edit|MultiEdit|Bash|TodoWrite` (PostToolUse stays `Write|Edit|MultiEdit`). New bus constants `EvStage` + `EvWarn` (WARN reserved for the fsnotify layer). Reviewer: no MUST-FIX; SHOULD-FIX applied (command-position bounding for bare runner tokens + `go vet` dropped). Tests: `stage_test.go` (5: `TestInferStage` table incl. command-position + path-argument negatives, `TestFeedStageEmitsOnTransition`, `TestFeedStageUnknownAgentNoOp`, `TestFeedStageUnknownToolNoOp`, `TestHookPreWrite_NonGatingFeedsStage`) + `claude_test.go` matcher assertions. `go test -race ./...` green (8 pkgs). Live-verified: TodoWrite→plan, Bash `go test`→test, Read→explore each emit exactly one `STAGE` bus line; final stage=`explore`. **fsnotify advisory WARN layer is the remaining M7 work** (#32). |
| M7 — fsnotify advisory WARN | ✅ shipped | **`internal/watch/watch.go`** (fsnotify v1.8.0, FR4 layer 1, ADVISORY ONLY): one `Watcher` + one event-loop goroutine per coordinator, regardless of root count. `AddWorktree(abs,owner)` walks the tree adding dir watches (skip `.git`); new subdirs watched on the fly from `Create` events; `RemoveWorktree` drops watches + cancels pending debounced timers; `Close` cancels timers + closes fsnotify (idempotent, safe whether or not `Run` started). Events debounced per `(owner,relpath)` (150ms) so one logical write yields at most one callback per window; `process` maps the abs event path to a root via prefix lookup + computes a repo-relative forward-slashed `RelPath` (the same key the lease table uses). Wired from the coordinator: created in `New()` only when `cfg.Git != nil` (nil-guarded everywhere — `StartWatcher`/`StartSession`/`EndAgent`/`reapStale`/`loadPersisted`/`Close`); `StartWatcher(runCtx)` launched from `daemon.Run` alongside the sweeper/liveness/checkpoint runners; `StartSession` adds the worktree, `EndAgent` + `reapStale` remove it, `loadPersisted` re-adds restored alive agents' worktrees after a restart. `handleWatchEvent` (runs on the watcher goroutine) does only `leases.HolderOf` (new read-only lease-table lookup) + `vendorOf` + `bus.emit` — no SQLite I/O, no lock the gate holds while waiting — and emits `EvWarn` ONLY when the touched path is held by a DIFFERENT agent (holder != "" && holder != owner): the owner's own gated write to its own held path and any write to an unclaimed path are silent. This surfaces the fail-open ungated write (claude HTTP hooks fail OPEN when the coordinator is unreachable → an isolated write can still touch a path another agent claimed); isolation model C still confines it to the agent's own worktree, so it can't live-clobber the holder — M9 surfaces the merge conflict. **Reviewer**: no MUST-FIX; SHOULD-FIX applied — S1 `Close` now cancels pending timers (matches its doc); S2 `process` re-checks the root under the lock before scheduling a timer (kills the TOCTOU that could deliver an event for a just-removed root); S3 `addWatchTree` re-checks the root before recording a watched dir + undoes the `fsw.Add` if the root vanished mid-walk (no watch leak); N1 `handleWatchEvent` doc corrected to name the agents read lock too. Tests: `internal/watch/watch_test.go` (6: write emits, debounce coalesces, `.git` skipped, new subdir watched, RemoveWorktree stops events, nil-callback rejected) + `internal/coordinator/watch_test.go` (3: emits-Warn-when-held-by-other with holder/writer/path assertions, no-warn-for-owner, no-warn-for-unclaimed). `go test -race ./...` green (9 pkgs), vet clean. Live-verified: agent A claimed `src/shared.ts`, an ungated direct write to that path in agent B's worktree → exactly one `EvWarn` (writer=B, holder=A, path=src/shared.ts). |
| M9 — Merge surface | ✅ shipped | **`internal/git/merge.go`** (M9 #3, FR9, FR5): operator-initiated merge of `agent/<id>` into trunk via a STAGING worktree at `<root>/.agentic/merge-<id>` on branch `merge-staging-<id>` off trunk (never the operator's main tree). `Merge` runs `git merge --no-ff --no-edit`; on conflict leaves staging in place (`Conflict=true`, `Conflicts` via `git diff --name-only --diff-filter=U`) for `MergeContinue`/`MergeAbort`; on clean merge `advanceTrunk` fast-forwards `refs/heads/<trunk>` then tears down staging. `advanceTrunk` is guarded by `isAncestor` (`git merge-base --is-ancestor`) → `ErrTrunkNotAncestor` if trunk moved forward concurrently (never rewinds). `MergeContinue` refuses with `ErrConflictsUnresolved` (re-lists unmerged paths) until the operator resolves + stages; then commits `--no-edit --no-verify`, advances trunk, tears down. `MergeAbort` is idempotent (`git merge --abort` best-effort + teardown, no-op when no staging). `MergeStatus` re-derives purely from filesystem (staging dir existence + unmerged paths) → durable across restart. State marker = staging-worktree existence (no in-memory state to lose). Staging worktree `add -B` (force-reset) so a stale branch from a partial teardown can't wedge the next merge. Teardown-after-success is non-fatal (logged, `Done=true` returned) so a locked-file cleanup failure can't hide a successful merge behind a 500. **Coordinator wiring**: `Coordinator.Merge`/`MergeContinue`/`MergeAbort`/`MergeStatus` ops (require git isolation → `errNoGitManager`); on conflict `MergePause` (transient in-memory `mergePaused map`, NOT persisted, cleared only by `MergeContinue`/`MergeAbort` — a manual operator `Resume` does NOT release it, the load-bearing three-pause-kind invariant) + `EvMergeConflict`; on success/continue/abort `EvMerge` (abort emits only when the agent was actually merge-paused, no bus pollution from speculative no-op aborts). New bus constants `EvMerge`/`EvMergeConflict`. New `Bus.Path()` (mutex-guarded, races-safe vs `Close`). REST: `POST /merge`, `POST /merge/continue`, `POST /merge/abort`, `GET /merge?agent_id=`; `mergeErrorStatus` maps `errNoGitManager`→400, `ErrMergeInProgress`→409, `ErrNoMergeInProgress`→404, `ErrConflictsUnresolved`→409, `ErrTrunkNotAncestor`→500; conflict is a STATE so `POST /merge` returns 200 + `Conflict=true` (not an error), while `/merge/continue` returns 409 while unresolved. **Reviewer**: APPROVE, no MUST-FIX; SHOULD-FIX applied — S1 teardown-after-success non-fatal; S3 `add -b`→`-B` (stale-branch wedge); S4 `MergeStatus` propagates `unmergedPaths` error (no false "clean"); S5 `Bus.Path()`+`Close()` take the mutex (data race); S6 `MergeAbort` emits only when `MergeResume` reports `was`; S7 `errors.Is(err, ErrConflictsUnresolved)` not `==`; test gaps closed — `TestMerge_ResumeDoesNotReleaseMergePause` (manual Resume keeps merge-pause + gate denies), `TestMerge_ContinueRefusesWhenTrunkAdvanced` (trunk-advanced guard refuses + trunk not rewound). Deferred SHOULD-FIX: S2 (continue-retry after trunk moved during a committed merge — rare concurrent-trunk-advance; documented, not blocking). Tests: `internal/git/merge_test.go` (9: clean advances trunk, conflict leaves staging, continue resolves, continue refuses unresolved, abort tears down, abort idempotent, in-progress guard, status reflects state, invalid id rejected) + `internal/coordinator/merge_test.go` (9: HTTP clean/conflict-pauses-agent+gate-denies/continue/continue-refuses-unresolved/abort/status/no-git-400 + 2 invariant tests). `go test -race ./...` green (9 pkgs), vet clean. Live-verified: two sessions diverge README → `POST /merge` → `conflict:true, conflicts:["README.md"]`, agent `merge_paused=true`; resolve in staging + `/merge/continue` → `done:true, merge_commit=…`, trunk README = "# resolved", `merge_paused` cleared; fresh conflict + `/merge/abort` → `aborted:true`, trunk unchanged, staging gone; bus shows `MERGE_CONFLICT` + `MERGE`. |
| M9 — Merge + replay CLI | ✅ shipped | **`agentic merge <id>`** drives the coordinator merge surface over HTTP: `--continue`/`--abort`/`--status` (hand-scanned so they work after the positional; Go's flag.Parse stops at the first positional); a conflict is a STATE → exit 0 with the conflicting paths + the staging-worktree path + the `--continue`/`--abort` hint; `--status` 404 = "no merge in progress" exit 0; the 409 continue-unresolved path surfaces the remaining paths; the abort response (`{"ok":true,"aborted":true}`) is short-circuited to "aborted" (not mis-read as a MergeResult). **`agentic replay <id>`** is the conflict-recovery mechanic (#3, FR9): a LOCAL git operation (no coordinator — works with the coordinator down) that cherry-picks the LOSING agent's checkpoint orphan ref (`refs/agent-checkpoints/<id>`, read-only) onto trunk or `--onto <branch>` in a throwaway worktree on branch `replay-<id>`; trunk is never moved (the replay branch holds the result; `git merge replay-<id>` brings it in); on conflict the worktree is left for resolution (`--continue`/`--abort`); the checkpoint ref is never mutated. **`internal/git/replay.go`**: `Replay`/`ReplayContinue`/`ReplayAbort` + `ReplayResult` + `ErrNoCheckpoint`; `worktree add -B replay-<id>` (force-reset, no stale-branch wedge); teardown on every terminal path (clean, continue, abort, non-conflict cherry-pick failure); conflict is the only worktree-retaining path. `gitEnv` now sets `GIT_EDITOR=true` + `GIT_SEQUENCE_EDITOR=true` (non-interactive service — `cherry-pick --continue` has no `--no-edit` flag). **Reviewer**: CHANGES-REQUIRED → APPROVED after MUST-FIX M1 (abort shape) + SHOULD-FIX S1 (409 unresolved paths surfaced), S2 (ReplayContinue re-conflict surfaces paths), S5 (unknown `--foo` flags rejected, not silently positional), S6 (`replay --addr` rejected — replay is coordinator-free), N1 (`--onto=` empty rejected), N4 (dead `--addr` hand-scan case removed); test gaps S3 (checkpoint ref immutability asserted) + S4 (non-conflict cherry-pick failure → worktree torn down) closed. Tests: `internal/git/replay_test.go` (11: clean cherry-pick onto trunk, conflict leaves worktree, continue resolves, continue refuses unresolved, no-checkpoint error, onto custom branch, invalid id, idempotent abort, no-worktree continue error, checkpoint-ref immutability, non-conflict-failure teardown). `go test -race ./...` green (9 pkgs), vet clean. Live-verified: `agentic merge <id>` → CONFLICT + paths + hint (exit 0); `--continue` → done + commit; `--status` → "no merge in progress"; `--abort` → "aborted"; `--continue` before resolve → 409 + unresolved paths; unknown flag → exit 2. `agentic replay <id>` clean → done + `git merge replay-<id>` recovers the file; conflict → CONFLICT + resolve path; `--continue` → done; `--abort` → worktree gone. |
| M9 — Time-travel / file-history | ✅ shipped | **`GET /file-history?path=`** (#9): a READ-ONLY per-file timeline answering "what did the fleet do to this file?" = per-agent checkpoint snapshots (from the `refs/agent-checkpoints/<id>` orphan refs) + the bus events whose `Path` matches, in append order. Git layer `internal/git/history.go`: `ListCheckpoints()` (`git for-each-ref` over the namespace — includes agents no longer in the registry, whose refs persist after their session ends = the basis of time-travel) + `FileSnapshots(cps, relPath)` (`git ls-tree -r <sha> -- <path>` per checkpoint → `FileSnapshot{AgentID, Checkpoint, Present, BlobSHA}`; the `--` form keeps colon/dash paths unambiguous; a directory path marks Present with no single blob). Both are READ-ONLY (no ref mutation — `TestFileSnapshots_CheckpointImmutability` pins it; replay + file-history read the refs, only the checkpoint runner advances them) and run OFF the gate path (inspection, never a per-write check). Coordinator `internal/coordinator/ops.go`: `FileHistory(relPath)` op + `FileHistory` struct + `canonicalizeRepoPath(raw, repoRoot)` (reduces repo-relative, repo-root-absolute, AND worktree-absolute paths to the worktree-relative key the bus + checkpoint trees use — strips the `.agentic/worktrees/<id>/` prefix so an operator pasting a path from an agent's tmux pane matches; rejects empty/`.`/`..`/absolute-not-under-root) + `errInvalidPath` sentinel. `Bus.Scan()` (bus.go) reads the whole JSONL log under the mutex-then-ReadFile-off-lock pattern (deliberately consistent with `Bus.Path()`; skips a malformed/partial trailing line). REST `handleFileHistory`: 200 with the timeline; 400 for `errNoGitManager`/`errInvalidPath`; 500 otherwise. **CLI** `agentic file-history <path>` (cmd/agentic/file_history.go): GETs the endpoint, prints the snapshot table (✓/✗ per agent + checkpoint + blob) + the chronological event timeline; absent path → "no bus events" exit 0; empty/escape path → 400 exit 1; unknown flag → exit 2 (hand-scanned, consistent with merge/replay). **TUI Files tab** (internal/cockpit): `file <path>`/`files <path>` compose command + `4` tab key (tabFiles=3); `runFileHistoryCmd` fetches off the bubbletea loop, `fileHistoryMsg` stores the timeline + switches to the tab (error path sets status without blanking a prior timeline); `filesView()` renders the snapshot table + timeline (✓/✗ markers). **Reviewer**: APPROVE, no MUST-FIX; SHOULD-FIX applied — S1 `FileSnapshots` skips an unreadable checkpoint (object pruned/GC'd mid-query — a real race with the checkpoint runner) as `Present:false` + continues instead of aborting the whole timeline (inspection endpoints favor partial results); S3 `Bus.Scan` documents the deliberate `Path()` consistency. S2 (CLI `--`-separator for literal `--`-named paths) deferred for consistency with the merge/replay CLI family. Tests: `internal/git/history_test.go` (8: empty repo, enumerate refs incl. after worktree removal, presence+blob, absent path, checkpoint immutability, empty-path rejected, colon path, skip-unreadable-checkpoint) + `internal/coordinator/history_test.go` (7: snapshots+events, repo-root-absolute, absent, worktree-absolute, survives worktree removal, no-git-400, invalid-path-400) + `internal/cockpit/cockpit_test.go` (5: dispatch routing, tab key 4, client endpoint, fileHistoryMsg model update, filesView render). `go test -race ./...` green (9 pkgs), vet clean. Live-verified: real coord + session + checkpoint + CLAIM → `agentic file-history src/feature.go` shows the agent's ✓ snapshot + blob + CLAIM; worktree-absolute AND repo-root-absolute paths both reduce to `src/feature.go`; absent path → ✗ + "no bus events"; empty + `../escape.go` → 400 exit 1. |

**M9 complete** — conflict surface (#3, FR9, FR5), conflict-recovery replay (#3), and time-travel file-history (#9) all shipped. The full REQUIREMENTS.md vision is now delivered claude-only (M1–M9 + MG + M7 + M8). |

---

### Critical Files for Implementation

- /Users/buildwright/agentic-terminal/internal/coordinator/gate.go — the <200ms gate endpoint; lease lookup, protected-path check, conflict policy dispatch; the hottest path in the system.
- /Users/buildwright/agentic-terminal/internal/coordinator/lease.go — lease table (RWMutex), claim/release/expire/upgrade/waiter-promotion semantics; the core of FR4.
- /Users/buildwright/agentic-terminal/internal/adapters/normalize.go — the per-vendor normalizer table mapping native events to the canonical event schema (§5.3); extended per adapter (claude.go, opencode.go first).
- /Users/buildwright/agentic-terminal/internal/git/worktree.go — worktree+branch assignment, auto-checkpoint to orphan refs, divergence detection, merge/replay orchestration; the realization of isolation model C and conflict recovery.
- /Users/buildwright/agentic-terminal/internal/mcpserver/tools.go — the MCP tool surface (claim_file, release_file, get_stage, set_stage, list_agents, heartbeat, post_intent, request_merge) that every CLI connects to as a client.
