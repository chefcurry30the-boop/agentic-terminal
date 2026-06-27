# Adapter Matrix — per-CLI extension/introspection points

Research done 2026-06-26 via official docs + source. Source links at the end of each section.

## Headline verdict
**All four CLIs support a real pre-write intercept that can block a write before it commits to disk.** Conflict prevention is feasible across the whole fleet. None of the four expose themselves as an MCP *server* — all are MCP *clients* — so our coordinator is a shared **MCP server + HTTP service** that every session connects to as a client.

## Unified adapter pattern (what we build per CLI)
Every session gets:
1. **Pre-write gate** (the enforcement layer) — vendor-specific, below.
2. **Event stream** for observation/dashboard — vendor-specific, below.
3. **MCP client config** pointing at our coordinator server (claim/release/stage/list tools).
4. **Slash commands** `/claim` `/stage` `/release` that hit the coordinator.
5. **Statusline** showing session id + task + stage + locked files (where supported).

| CLI | Pre-write gate | Event stream | MCP client | Custom cmds | Statusline |
|-----|----------------|--------------|------------|-------------|------------|
| claude code | PreToolUse hook (Write\|Edit\|MultiEdit) → `permissionDecision:"deny"` or exit 2; HTTP hook supported | `claude -p --output-format stream-json` or tail transcript JSONL | yes (`.mcp.json`) | yes (skills) | yes (statusLine) |
| codex | PreToolUse hook on `^apply_patch$` (and `^Bash$`) → deny; 2nd gate: `approval_policy=untrusted` + PermissionRequest hook | `codex exec --json` (JSONL events: `file_change`, `command_execution`, `turn.*`) | yes (config.toml `[mcp_servers]`); server via SDK only | no slash-cmd registry | TUI-only (`tui.status_line`) — not headless-usable |
| gemini cli | `BeforeTool` hook on `write_file\|replace` → exit 2 / `decision:"deny"`; can rewrite args | `-p --output-format stream-json` (`tool_use` carries args) | yes (settings `mcpServers`); client only | yes (`.toml` in `commands/`) | not a structured feed |
| opencode | `tool.execute.before` plugin hook (throw to block) **or** HTTP permission-gate: `edit:"ask"` → SSE `EventPermissionAsked` → `POST /session/:id/permissions/:id` | `opencode serve` SSE `/event` + `opencode run --format json` | yes (opencode.json `mcp`); client only | yes (opencode.json `command` or `commands/*.md`) | via SSE session status |

---

## Claude Code  (strongest surface)
- **Gate:** `PreToolUse` matcher `Write|Edit|MultiEdit`. Receives `{session_id, tool_name, tool_input:{file_path,...}, transcript_path, cwd}` on stdin. Return `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"..."}}` to block, or `updatedInput` to redirect the write to a staging path. Also `PostToolUse` to release locks after write; `SessionStart`/`SessionEnd` to register/unregister.
- **HTTP hooks:** `"type":"http"` POSTs to our coordinator — cleanest for a central service. Set short `timeout` (5s), fail closed.
- **Stream:** `claude -p --output-format stream-json --verbose` → NDJSON events with `session_id`; or tail `~/.claude/projects/<project>/<session-id>.jsonl`.
- **MCP:** client via `.mcp.json` / `claude mcp add`. **No `claude mcp serve`.** Our coordinator is a custom MCP server (Node/Python) exposing `claim_file`/`release_file`/`get_stage`/`set_stage`/`list_agents`.
- **Commands:** `.claude/skills/<name>/SKILL.md` (+ `scripts/`) → `/claim`, `/stage`.
- **Statusline:** `statusLine` in settings; stdin JSON has `session_id`, `model.display_name`, `cost.total_cost_usd`, `context_window.*`, `workspace.git_worktree`. Read our shared state file for stage/locked.
- **Settings precedence:** managed > CLI args > `.claude/settings.local.json` > `.claude/settings.json` (project) > `~/.claude/settings.json` (user). Schema: `https://json.schemastore.org/claude-code-settings.json`.
- Docs: https://code.claude.com/docs/en/hooks.md , /statusline.md , /mcp.md , /headless.md , /skills.md , /sessions.md , /settings.md

## Codex
- **Gate:** `PreToolUse` matcher `^apply_patch$` (file writes) and `^Bash$` (shell-out writes). Receives `{session_id, tool_name, tool_input:{command}, transcript_path, cwd}`. Return deny JSON (or legacy `{"decision":"block","reason"}`) or exit 2. Config: `~/.codex/config.toml` `[[hooks.PreToolUse]]` or `~/.codex/hooks.json`.
- **2nd gate:** `approval_policy = "untrusted"` + `[[hooks.PermissionRequest]]` hook deciding allow/deny — catches escalations PreToolUse misses.
- **Known gap:** `unified_exec` PTY tool "doesn't intercept all shell calls yet" — set `[features] unified_exec = false` if full Bash interception matters; otherwise treat hooks as "a guardrail, not a complete enforcement boundary."
- **Stream:** `codex exec --json` → JSONL: `thread.started`, `turn.*`, `item.completed` with `type:"file_change"` and `changes:[{path, kind:add|delete|update}]`. Note: file_change is **post-write** and carries **no patch text** — use it for audit/lock-release, not as the gate.
- **Identity:** `thread_id` (= session_id), UUIDv7. Rollout at `~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl`.
- **MCP:** client via `[mcp_servers.<id>]` (stdio + streamable HTTP; no SSE). Server exposure only via Agents SDK, not a CLI flag.
- **No slash-command registry** in the CLI config — commands go through hooks/MCP/plugins. Statusline is TUI-only (`tui.status_line`), not a programmatic feed.
- Docs: https://developers.openai.com/codex/hooks , /config-reference , /noninteractive , /mcp , /cli/reference

## Gemini CLI
- **Gate:** `BeforeTool` hook matcher `write_file|replace` (regex ok). Receives `{session_id, tool_name, tool_input:{file_path,...}}` on stdin; return `decision:"deny"` or exit 2 to block; `hookSpecificOutput.tool_input` can rewrite args. Config: `~/.gemini/settings.json` `hooks` / `hooksConfig`. Also `AfterTool`, `BeforeToolSelection`.
- **Extensions:** `~/.gemini/extensions/<name>/gemini-extension.json` can bundle **hooks + MCP server + custom commands + skills + policies** in one package — this is our cleanest distribution unit for Gemini. (`gemini extensions install/link`.)
- **Stream:** `-p --output-format stream-json` → JSONL events `init` (has session id + model), `message`, `tool_use` (carries args incl `file_path`), `tool_result`, `result`. Field-level schema not fully published — capture one session to lock field names.
- **Approval fallback:** `tools.confirmationRequired: ["write_file","replace"]` forces a human dialog per write (use only as fallback; the hook is better).
- **MCP:** client via `mcpServers` (stdio/SSE/streamable-HTTP). OAuth needs a browser → **won't work headless**; use API-key auth for fleet sessions. Client only, no self-expose-as-server.
- **Commands:** `.gemini/commands/*.toml` (filename = command name); supports `!{shell}` injection so `/claim` can `curl` our coordinator.
- **Identity:** `session_id` in every hook stdin + stream-json `init`. `transcript_path` exposed to hooks.
- Docs: https://geminicli.com/docs/hooks/reference/ , /extensions/reference/ , /cli/headless , /cli/custom-commands ; https://github.com/google-gemini/gemini-cli/blob/main/docs/reference/configuration.md

## OpenCode  (cleanest external intercept)
- **Gate (pick one):**
  - **HTTP permission-gate (recommended, external):** in `opencode.json` set `"permission":{"edit":"ask"}` (covers edit/write/patch/multiedit). Coordinator subscribes to `GET /event` (SSE), receives `EventPermissionAsked` for each write, runs conflict check, POSTs `POST /session/:id/permissions/:permissionID {response:"allow"|"deny"}`. No plugin deploy needed.
  - **Plugin hook (in-process, belt-and-suspenders):** `tool.execute.before` on `write|edit|patch|multiedit` — `throw` blocks before disk. Sub-ms, in-process.
  - **YAML hook:** `~/.config/opencode/hook/hooks.yaml`, `event: tool.before.write`, bash exit 2 blocks.
  - **Custom tool override:** a plugin can register a tool named `write` and it takes precedence over the built-in.
- **Stream:** `opencode serve` (default port 4096, basic auth) → SSE `/event` with session/message/tool/permission events; `opencode run --attach http://... --format json`. Event types named (session.created/updated/idle/diff, message.*, tool.*, permission) but `--format json` field schema not published — capture empirically.
- **MCP:** client via `opencode.json` `mcp`/`mcpServers` (stdio + SSE/HTTP). Client only — no documented self-as-MCP-server.
- **Commands:** `opencode.json` `command` block or `~/.config/opencode/commands/*.md` → `/claim`, `/stage`. Templates support `!{shell}` and `$ARGUMENTS`.
- **Identity/status:** session ids via `GET /session`, `GET /session/status`, `opencode session list --format json`. On-disk transcript path not published — use the HTTP API.
- Docs: https://github.com/sst/opencode `packages/web/src/content/docs/` (plugins.mdx, tools.mdx, server.mdx, cli.mdx, commands.mdx) ; https://opencode.ai/config.json (schema)

## Cross-cutting gotchas to design around
- **Codex `unified_exec`** misses some shell writes — needs the approval-gate as a second layer, or disable the feature.
- **Gemini OAuth MCP** fails headless — fleet sessions must use API-key MCP auth.
- **OpenCode + Gemini `--format json` field schemas** are not fully published — spike both with one captured session before writing parsers.
- **None expose as MCP server** → our coordinator *is* the MCP server all four connect to; plus an HTTP endpoint for hooks/permission-gates that can't speak MCP natively (or prefer HTTP for latency).
- **HTTP hook latency budget:** Claude Code & Codex PreToolUse run synchronously on the agent's critical path — coordinator must answer in <200ms or it stalls the agent. Keep the gate logic local/in-memory; only the lease lookup, not LLM calls.
- **Session id correlation:** each CLI has its own id space. Our coordinator mints a fleet-level `agent_id` and maps `(vendor, native_session_id) → agent_id` at SessionStart/register.