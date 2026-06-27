package coordinator

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// hooks.go exposes claude code's native HTTP hook surface. claude's settings.json
// registers `"type":"http"` hooks that POST each hook event to a URL; we serve
// those URLs here. The agent_id is baked into the URL path
// (/hook/{agentID}/pre-write) by the adapter generator, which runs AFTER
// /session/start returns the agent_id — so the coordinator never has to resolve
// agent identity from cwd or worktree name (fragile: symlinks, --add-dir, the
// git_worktree *name* vs path distinction). Unknown agent_id → deny.
//
// Every handler delegates to the SAME shared ops (Claim/PostWrite/Heartbeat/
// EndAgent) that the REST + MCP front doors use, so HTTP hooks hit one gate.
//
// FAIL-OPEN CAVEAT: claude HTTP hooks fail OPEN — a non-2xx, a connection
// failure, or a timeout lets the write proceed. There is no setting to flip
// this. So fail-closed holds ONLY when the coordinator is reachable and returns
// a deny body. When the coordinator is down, claude will allow the write; the
// safety net is isolation model C — the ungated write lands in the agent's OWN
// worktree, so it cannot live-clobber another agent, and M9 surfaces any merge
// conflict with checkpoint-ref recovery. `agentic add` health-checks /healthz
// before launching claude, covering the "coordinator not started" case.

// claudeHookPayload is the POST body claude sends to PreToolUse/PostToolUse and
// Session* hooks. Only the fields we consume are named; the rest are ignored.
type claudeHookPayload struct {
	SessionID     string         `json:"session_id"`
	HookEventName string         `json:"hook_event_name"`
	ToolName      string         `json:"tool_name"`
	ToolInput     map[string]any `json:"tool_input"`
	Cwd           string         `json:"cwd"`
}

// claudeStatuslinePayload is the stdin JSON claude pipes to the statusLine
// command. We pull model + cost; the rest is ignored.
type claudeStatuslinePayload struct {
	SessionID string `json:"session_id"`
	Model     struct {
		DisplayName string `json:"display_name"`
	} `json:"model"`
	Cost struct {
		TotalCostUSD float64 `json:"total_cost_usd"`
	} `json:"cost"`
	Workspace struct {
		GitWorktree string `json:"git_worktree"`
	} `json:"workspace"`
}

// hookDenyJSON is the response shape claude requires to block a PreToolUse.
type hookDenyJSON struct {
	HookSpecificOutput struct {
		HookEventName            string `json:"hookEventName"`
		PermissionDecision       string `json:"permissionDecision"`
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

func newDeny(reason string) hookDenyJSON {
	d := hookDenyJSON{}
	d.HookSpecificOutput.HookEventName = "PreToolUse"
	d.HookSpecificOutput.PermissionDecision = "deny"
	d.HookSpecificOutput.PermissionDecisionReason = reason
	return d
}

// toolFilePath extracts the file_path from a hook payload's tool_input. It is
// robust to the value being a string (the normal case) or absent.
func toolFilePath(p claudeHookPayload) string {
	v, ok := p.ToolInput["file_path"]
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// isGatingTool reports whether a tool_name mutates a project file and so must
// run the lease gate. Write/Edit/MultiEdit/NotebookEdit gate; Bash/TodoWrite and
// everything else bypass the gate (they carry no file_path to lease) but still
// feed the M7 stage FSM.
func isGatingTool(toolName string) bool {
	switch toolName {
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		return true
	}
	return false
}

// toolCommand extracts the Bash command string from a hook payload's tool_input
// (claude's Bash tool sends {"command": "..."}). Returns "" when absent or not a
// string; the stage FSM only consults it for Bash.
func toolCommand(p claudeHookPayload) string {
	v, ok := p.ToolInput["command"]
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

// hookBodyLimit caps the size of a claude hook POST body. Unlike the REST
// readJSON path (whose payloads the adapter constructs as tiny
// {agent_id, file_path, tool}), claude's PreToolUse hook receives the FULL
// tool_input — Write's `content`, Edit's `old_string`/`new_string`, MultiEdit's
// `edits` array — so a large file write pushes the body well past a few KiB.
// 8 MiB is comfortably above any realistic single Write/Edit payload (claude's
// own output-token limits cap a single tool input well under this) while still
// bounding memory against a malicious producer. The coordinator is loopback-
// only, so this is defense-in-depth, not a primary threat boundary.
const hookBodyLimit int64 = 8 << 20

// decodeHookBody decodes a hook payload with a bounded body. An unbounded
// decoder is a cheap DoS vector if a hook URL were ever pointed at a malicious
// producer; the cap bounds memory without blocking any real claude write.
func decodeHookBody(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, hookBodyLimit))
	return dec.Decode(dst)
}

// writeDeny emits the claude deny JSON and returns. Used for every block path.
func writeDeny(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(newDeny(reason))
}

// holderLabel returns a human-readable label for the agent holding a path, for
// the deny reason shown to the blocked agent. Falls back to the bare id.
func (c *Coordinator) holderLabel(holderID string) string {
	if h, ok := c.agents.Get(holderID); ok {
		if h.TaskTitle != "" {
			return holderID + " (" + h.Vendor + "/" + h.TaskTitle + ")"
		}
		return holderID + " (" + h.Vendor + ")"
	}
	return holderID
}

// handleHookPreWrite is the make-or-break hook. claude POSTs here before every
// Write/Edit/MultiEdit (the gate) and, since M7, before every Bash/TodoWrite
// (stage inference only). ALLOW = 200 empty body; DENY = 200 + claude deny JSON.
//
// MG: an agent that is operator-paused (kill-switch / per-agent pause) or
// auto-paused-on-conflict (#7) is denied here BEFORE the lease gate runs, so a
// paused agent can't write anywhere and doesn't burn tokens fighting a lock. A
// fresh conflict (path held by another agent) auto-pauses the loser until the
// holder releases that path.
//
// M7: gating tools (Write/Edit/MultiEdit/NotebookEdit) run the lease gate and
// feed the "edit" stage on a successful claim. Non-gating tools (Bash, TodoWrite)
// carry no file_path to lease, so they bypass the gate, feed the stage FSM
// (Bash→test, TodoWrite→plan), and are allowed. Pause is enforced only at the
// write gate — a non-gating tool from a paused agent is allowed, matching the
// MG pause semantics (pause denies file writes, not arbitrary tool calls).
func (c *Coordinator) handleHookPreWrite(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	a, ok := c.agents.Get(agentID)
	if !ok {
		writeDeny(w, "unknown agent "+agentID)
		return
	}
	var p claudeHookPayload
	if err := decodeHookBody(r, &p); err != nil {
		writeDeny(w, "invalid hook payload: "+err.Error())
		return
	}
	// Non-gating tools: feed stage FSM, allow. No file_path to lease.
	if !isGatingTool(p.ToolName) {
		c.feedStage(agentID, p.ToolName, toolCommand(p))
		w.WriteHeader(http.StatusOK)
		return
	}
	rel, ok := canonicalizeHookPath(toolFilePath(p), a.Worktree)
	if !ok {
		writeDeny(w, "path is outside this agent's worktree; write denied")
		return
	}
	// MG (#8): protected-path policy — deny before the gate, regardless of lease.
	if blocked, pat := c.isProtected(rel); blocked {
		writeDeny(w, "path "+rel+" is protected by policy ("+pat+"); writes to this path are denied")
		return
	}
	// Operator-pause or already conflict-paused: deny without touching the gate.
	if paused, reason := c.agents.pausedState(agentID); paused {
		writeDeny(w, reason)
		return
	}
	decision, holder, err := c.Claim(agentID, rel)
	if err != nil {
		writeDeny(w, "gate error: "+err.Error())
		return
	}
	if decision == GateAllow {
		// The write will land — infer the (edit) stage now that it actually happened.
		c.feedStage(agentID, p.ToolName, toolCommand(p))
		w.WriteHeader(http.StatusOK)
		return
	}
	// GateDeny: pause-on-conflict (#7). Auto-pause the losing agent on this path
	// so it stops fighting the lock; it resumes the moment the path is released.
	c.agents.ConflictPause(agentID, rel)
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvPaused,
		AgentID: agentID,
		Vendor:  c.vendorOf(agentID),
		Path:    rel,
		Holder:  holder,
		Detail:  "conflict",
	})
	writeDeny(w, "held by "+c.holderLabel(holder)+"; paused on conflict — resumes when "+rel+" is released")
}

// handleHookPostWrite fires after a successful write. It refreshes the lease
// (keeping the claim warm) and bumps the M4 checkpoint write-counter. An
// ErrNoLease (lease lapsed in the gap between pre- and post-write) is harmless —
// the next pre-write re-claims; we do not block the post-write.
func (c *Coordinator) handleHookPostWrite(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	a, ok := c.agents.Get(agentID)
	if !ok {
		w.WriteHeader(http.StatusOK)
		return
	}
	var p claudeHookPayload
	if err := decodeHookBody(r, &p); err != nil {
		w.WriteHeader(http.StatusOK) // do not block the write on a malformed hook body
		return
	}
	rel, ok := canonicalizeHookPath(toolFilePath(p), a.Worktree)
	if !ok {
		w.WriteHeader(http.StatusOK)
		return
	}
	_ = c.PostWrite(agentID, rel) // ignores ErrNoLease; next pre-write re-claims
	w.WriteHeader(http.StatusOK)
}

// handleHookSessionStart heartbeats the agent at claude startup. Registration +
// worktree were already done by `agentic add` via /session/start before claude
// was launched, so this just confirms liveness.
func (c *Coordinator) handleHookSessionStart(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	_ = c.Heartbeat(agentID, "")
	w.WriteHeader(http.StatusOK)
}

// handleHookSessionEnd ends the session: releases all leases, marks the agent
// dead, persists, emits SESSION_END. Idempotent — a duplicate end is harmless.
func (c *Coordinator) handleHookSessionEnd(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	_ = c.EndAgent(agentID)
	w.WriteHeader(http.StatusOK)
}

// handleHookStatusLine returns the plain-text one-line status claude renders.
// Format: <short id> | <stage> | locked: <paths> | <model> | $<cost>
//
// MG (#6, FR2): the statusline payload carries cost.total_cost_usd; we record it
// as the agent's live running cost (in-memory) and, when it changes, append a
// row to the cost_ledger so the TUI / dashboard can show spend over time.
func (c *Coordinator) handleHookStatusLine(w http.ResponseWriter, r *http.Request) {
	agentID := r.PathValue("agentID")
	var p claudeStatuslinePayload
	_ = decodeHookBody(r, &p) // body is optional/ignored on failure
	a, ok := c.agents.Get(agentID)
	if !ok {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(agentID + " | unknown | -\n"))
		return
	}
	// Record live cost; persist to cost_ledger only on change (avoids a DB row
	// per statusline refresh when the cost hasn't moved).
	if c.agents.SetCost(agentID, p.Cost.TotalCostUSD) && c.store != nil {
		_ = c.store.RecordCost(agentID, time.Now().UnixNano(), p.Cost.TotalCostUSD)
	}
	held := c.heldPaths(agentID)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	var b strings.Builder
	b.WriteString(shortID(agentID))
	b.WriteString(" | ")
	b.WriteString(a.Stage)
	b.WriteString(" | locked: ")
	if len(held) == 0 {
		b.WriteString("-")
	} else {
		b.WriteString(strings.Join(held, ", "))
	}
	b.WriteString(" | ")
	if p.Model.DisplayName != "" {
		b.WriteString(p.Model.DisplayName)
	} else {
		b.WriteString("-")
	}
	b.WriteString(" | $")
	b.WriteString(strconv.FormatFloat(p.Cost.TotalCostUSD, 'f', 2, 64))
	b.WriteByte('\n')
	_, _ = w.Write([]byte(b.String()))
}

// heldPaths returns the repo-relative paths an agent currently holds leases on.
func (c *Coordinator) heldPaths(agentID string) []string {
	return c.leases.PathsByAgent(agentID)
}

// shortID trims an "agent_xxxxxxxxxxxx" id to its 8-char tail for the statusline.
func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[len(id)-8:]
}
