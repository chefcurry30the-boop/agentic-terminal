package coordinator

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// Agent is a fleet-level identity wrapping one native CLI session.
// Each CLI has its own session-id space, so the coordinator mints a stable
// fleet agent_id and maps (vendor, native_session_id) -> agent_id at register.
type Agent struct {
	ID            string    `json:"id"`             // fleet agent_id
	Vendor        string    `json:"vendor"`         // claude | opencode | codex | gemini
	NativeSession string    `json:"native_session"` // vendor's own session id
	TaskTitle     string    `json:"task_title"`
	Stage         string    `json:"stage"`    // explore | plan | edit | test | blocked | done
	Worktree      string    `json:"worktree"` // M4
	Branch        string    `json:"branch"`   // M4
	StartedAt     time.Time `json:"started_at"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
	Alive         bool      `json:"alive"`
	// Paused is the MG operator-pause flag (kill-switch or per-agent pause).
	// Persisted; cleared only by an explicit Resume. While true, the pre-write
	// gate denies every write for this agent ("agent paused by operator").
	Paused bool `json:"paused"`
	// ConflictPausedOn is the repo-relative path an agent is auto-paused waiting
	// on (pause-on-conflict, #7). NOT persisted — it is transient in-memory state
	// that auto-clears when the blocking path is released. Empty when the agent is
	// not conflict-paused. Exposed so the TUI can show *why* an agent is stalled.
	ConflictPausedOn string `json:"conflict_paused_on,omitempty"`
	// MergePaused is the M9 merge-conflict pause flag: the agent's branch is
	// mid-merge with unresolved conflicts. Transient, in-memory, NOT persisted;
	// cleared only by MergeContinue/MergeAbort. Exposed so the TUI can show why.
	MergePaused bool `json:"merge_paused,omitempty"`
	// CostUSD is the live running cost of this agent's session, from the most
	// recent claude statusline hook (cost.total_cost_usd). In-memory only; the
	// durable per-snapshot history lives in the cost_ledger table (MG #6, FR2).
	CostUSD float64 `json:"cost_usd,omitempty"`
}

// agentReg is the in-memory agent registry (M1). Persisted to SQLite in M2.
type agentReg struct {
	mu sync.RWMutex
	m  map[string]*Agent

	// conflictPaused maps agentID -> the path it is auto-paused waiting on
	// (pause-on-conflict, #7). Distinct from Agent.Paused (operator pause):
	// conflict-pause is transient and auto-resumes when the path frees; an
	// operator pause is durable and clears only via Resume. Guarded by mu.
	conflictPaused map[string]string

	// mergePaused marks agents paused because their branch is mid-merge with
	// unresolved conflicts (M9 #3). Transient, in-memory, NOT persisted — cleared
	// by MergeContinue/MergeAbort. Distinct from operator + conflict pause so a
	// manual Resume can't accidentally release a merge-paused agent mid-merge.
	// Guarded by mu.
	mergePaused map[string]bool

	// cost holds the last reported running cost (USD) per agent, fed from the
	// claude statusline hook (MG #6, FR2). In-memory; merged into Get/List
	// snapshots. The durable history is written to cost_ledger on each change.
	cost map[string]float64
}

func newAgentReg() *agentReg {
	return &agentReg{
		m:              make(map[string]*Agent),
		conflictPaused: make(map[string]string),
		mergePaused:    make(map[string]bool),
		cost:           make(map[string]float64),
	}
}

// Register creates a new fleet agent and returns its identity.
func (r *agentReg) Register(vendor, nativeSession, taskTitle string) *Agent {
	a := &Agent{
		ID:            "agent_" + uuid.NewString()[:12],
		Vendor:        vendor,
		NativeSession: nativeSession,
		TaskTitle:     taskTitle,
		Stage:         "explore",
		StartedAt:     time.Now(),
		LastHeartbeat: time.Now(),
		Alive:         true,
	}
	r.mu.Lock()
	r.m[a.ID] = a
	r.mu.Unlock()
	return a
}

// Get returns a value snapshot of an agent (not the live pointer), so callers
// cannot race fields that are mutated under the write lock (Stage, Alive,
// LastHeartbeat, Paused). Vendor is write-once and safe to read, but returning a
// copy makes the snapshot contract unbreakable for any future caller. The
// transient ConflictPausedOn is merged in under the same lock so the snapshot
// reflects a consistent pause state.
func (r *agentReg) Get(id string) (Agent, bool) {
	r.mu.RLock()
	a, ok := r.m[id]
	if !ok {
		r.mu.RUnlock()
		return Agent{}, false
	}
	snap := *a
	if path, cp := r.conflictPaused[id]; cp {
		snap.ConflictPausedOn = path
	}
	snap.MergePaused = r.mergePaused[id]
	snap.CostUSD = r.cost[id]
	r.mu.RUnlock()
	return snap, true
}

// Restore loads a persisted agent into the registry without minting a new id.
// Used at startup to reconstruct in-memory state from SQLite.
func (r *agentReg) Restore(a Agent) {
	r.mu.Lock()
	r.m[a.ID] = &a
	r.mu.Unlock()
}

// Heartbeat marks an agent live and stamps the time. Returns false if unknown.
func (r *agentReg) Heartbeat(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.m[id]
	if !ok {
		return false
	}
	a.LastHeartbeat = time.Now()
	a.Alive = true
	return true
}

func (r *agentReg) SetStage(id, stage string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.m[id]
	if !ok {
		return false
	}
	a.Stage = stage
	return true
}

// SetWorktree records the worktree + branch an agent is isolated in. Called
// once at session start after `git worktree add` succeeds; persisted to SQLite
// so a crash-reload rebinds the agent to the same physical worktree.
func (r *agentReg) SetWorktree(id, worktree, branch string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.m[id]
	if !ok {
		return false
	}
	a.Worktree = worktree
	a.Branch = branch
	return true
}

func (r *agentReg) List() []Agent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Agent, 0, len(r.m))
	for _, a := range r.m {
		snap := *a
		if path, cp := r.conflictPaused[a.ID]; cp {
			snap.ConflictPausedOn = path
		}
		snap.MergePaused = r.mergePaused[a.ID]
		snap.CostUSD = r.cost[a.ID]
		out = append(out, snap)
	}
	return out
}

// MarkDead flags an agent no longer alive (session end / crash). The record is
// retained for history/TUI but won't appear as an active agent. Returns false
// if the agent is unknown. A dead agent is also un-conflict-paused (it can no
// longer write, so the pause is moot and the entry would otherwise leak).
func (r *agentReg) MarkDead(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.m[id]
	if !ok {
		return false
	}
	a.Alive = false
	delete(r.conflictPaused, id)
	delete(r.mergePaused, id)
	return true
}

// MarkDeadIfStale atomically checks that the agent's heartbeat is older than
// maxAge and, only if so, flips it dead — all under the write lock. This makes
// reaping safe against a heartbeat landing between the reaper's List() snapshot
// and its MarkDead call. Returns true if the agent was reaped.
func (r *agentReg) MarkDeadIfStale(id string, maxAge time.Duration, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.m[id]
	if !ok || !a.Alive {
		return false
	}
	if now.Sub(a.LastHeartbeat) <= maxAge {
		return false
	}
	a.Alive = false
	delete(r.conflictPaused, id) // dead agents can't be conflict-paused
	delete(r.mergePaused, id)    // dead agents can't be merge-paused
	return true
}

// --- MG: pause / resume / kill-switch -------------------------------------

// Pause sets the operator-pause flag for one agent (durable, persists across
// restart, cleared only by Resume). Returns false if the agent is unknown.
func (r *agentReg) Pause(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.m[id]
	if !ok {
		return false
	}
	a.Paused = true
	return true
}

// Resume clears the operator-pause flag for one agent AND any conflict-pause,
// returning (exists, changed). A manual resume unsticks an agent that was
// auto-paused on conflict even before the holder releases. exists is false only
// when the agent is unknown; changed is false when the agent was already running
// cleanly (a no-op resume on a live agent is a success, NOT a 404). Splitting
// these two states from one bool prevents the server from 404-ing a known
// running agent on an idempotent resume.
func (r *agentReg) Resume(id string) (exists, changed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.m[id]
	if !ok {
		return false, false
	}
	changed = a.Paused
	a.Paused = false
	if _, cp := r.conflictPaused[id]; cp {
		delete(r.conflictPaused, id)
		changed = true
	}
	return true, changed
}

// PauseAll sets the operator-pause flag on every alive agent (kill-switch,
// FR8). Returns the count of agents paused. Already-paused agents are counted.
func (r *agentReg) PauseAll() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, a := range r.m {
		if a.Alive {
			a.Paused = true
			n++
		}
	}
	return n
}

// ResumeAll clears the operator-pause flag AND conflict-pause on every agent.
// Returns the count of agents whose state changed. (kill-switch release, FR8.)
func (r *agentReg) ResumeAll() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, a := range r.m {
		changed := a.Paused
		a.Paused = false
		if _, cp := r.conflictPaused[a.ID]; cp {
			delete(r.conflictPaused, a.ID)
			changed = true
		}
		if changed {
			n++
		}
	}
	return n
}

// --- MG: pause-on-conflict (#7) -------------------------------------------

// ConflictPause records that agentID is auto-paused waiting on path (the path
// it was denied because another agent holds it). The agent's pre-write gate will
// deny all writes with "paused on conflict" until the path is released (which
// auto-resumes via ConflictResumeByPath) or a manual Resume clears it. This is
// transient in-memory state; it is never persisted, so a coordinator restart
// re-evaluates on the agent's next write (re-claim succeeds if the path freed,
// re-blocks if still held).
func (r *agentReg) ConflictPause(id, path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.m[id]; !ok {
		return
	}
	r.conflictPaused[id] = path
}

// ConflictResumeByPath clears the conflict-pause for every agent blocked on
// path (called when the holder releases/expires that path). Returns the agent
// IDs that were auto-resumed.
func (r *agentReg) ConflictResumeByPath(path string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var resumed []string
	for id, p := range r.conflictPaused {
		if p == path {
			delete(r.conflictPaused, id)
			resumed = append(resumed, id)
		}
	}
	return resumed
}

// pausedState reports whether an agent is paused (operator OR conflict) and a
// human-readable reason for the deny. ok=false means the agent is free to write.
// Used by both front doors (hook + REST) so pause enforcement is centralized.
func (r *agentReg) pausedState(id string) (paused bool, reason string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.m[id]
	if !ok {
		return false, ""
	}
	if a.Paused {
		return true, "agent paused by operator; resume it to continue"
	}
	if path, cp := r.conflictPaused[id]; cp {
		return true, "paused on conflict: waiting on " + path + " (resumes when released)"
	}
	if r.mergePaused[id] {
		return true, "paused during merge conflict; resolve or abort the merge (agentic merge --continue/--abort)"
	}
	return false, ""
}

// --- M9: merge-conflict pause (#3, FR9) ------------------------------------

// MergePause marks an agent paused because its branch is mid-merge with
// unresolved conflicts. Transient, in-memory, NOT persisted. Returns false if
// the agent is unknown. Cleared by MergeResume (called from MergeContinue /
// MergeAbort). Distinct from operator + conflict pause so a manual Resume can't
// release a merge-paused agent mid-merge.
func (r *agentReg) MergePause(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.m[id]; !ok {
		return false
	}
	r.mergePaused[id] = true
	return true
}

// MergeResume clears the merge-conflict pause for an agent. Returns whether it
// was paused (so the caller can skip a redundant bus emit).
func (r *agentReg) MergeResume(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	was := r.mergePaused[id]
	delete(r.mergePaused, id)
	return was
}

// --- MG: cost / token meter (#6, FR2) -------------------------------------

// SetCost records an agent's latest running cost (USD) from the claude statusline
// hook and returns whether the value changed (so the caller can skip a redundant
// cost_ledger write when the statusline refreshes with the same cost). Unknown
// agents are ignored.
func (r *agentReg) SetCost(id string, usd float64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.m[id]; !ok {
		return false
	}
	if cur, ok := r.cost[id]; ok && cur == usd {
		return false
	}
	r.cost[id] = usd
	return true
}
