package coordinator

import (
	"sync"
	"time"
)

// GateDecision is the outcome of a pre-write gate check.
type GateDecision string

const (
	GateAllow GateDecision = "allow" // write may proceed
	GateDeny  GateDecision = "deny"  // write blocked; held by another agent
)

// Lease is an exclusive claim on a repository path by one agent.
// While held, any other agent's pre-write gate for the same path is denied.
type Lease struct {
	Path      string    `json:"path"`
	AgentID   string    `json:"agent_id"`
	ClaimedAt time.Time `json:"claimed_at"`
	ExpiresAt time.Time `json:"expires_at"` // zero = no TTL expiry
	LastWrite time.Time `json:"last_write"`
}

// leaseTable is the in-memory, concurrency-safe claim registry.
// This is the hottest path in the system: AcquireOrDeny must stay <200ms,
// so it only touches this map under a single RWMutex write lock — no I/O,
// no LLM. The coordinator persists mutations AFTER this returns (off the
// lock), so the gate's read/check path never waits on SQLite.
type leaseTable struct {
	mu      sync.RWMutex
	byPath  map[string]*Lease
	byAgent map[string]map[string]struct{} // agentID -> set of held paths
	waiters map[string]map[string]struct{} // path -> set of agents blocked on it (pause-on-conflict)
}

func newLeaseTable() *leaseTable {
	return &leaseTable{
		byPath:  make(map[string]*Lease),
		byAgent: make(map[string]map[string]struct{}),
		waiters: make(map[string]map[string]struct{}),
	}
}

// AcquireOrDeny is the atomic gate operation invoked by /gate/pre-write.
//
// Semantics (isolation model C enforcement layer):
//   - path free or expired -> claim for caller, return Allow + new Lease, isNew=true
//   - path held by the SAME agent -> refresh TTL + LastWrite, return Allow + Lease, isNew=false
//   - path held by a DIFFERENT, live agent -> record caller as a waiter,
//     return Deny + holder id, nil Lease
//
// The returned *Lease is what the coordinator writes through to SQLite + the
// bus (CLAIM when isNew, REFRESH otherwise). nil means no persistence needed.
//
// This is what makes the "agent A deletes code while agent B adds it back"
// class of bug impossible: the second agent's write is blocked before disk.
func (t *leaseTable) AcquireOrDeny(path, agentID string, ttl time.Duration) (GateDecision, string, *Lease, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	if cur, ok := t.byPath[path]; ok {
		if !isExpired(cur, now) {
			if cur.AgentID == agentID {
				cur.LastWrite = now
				if ttl > 0 {
					cur.ExpiresAt = now.Add(ttl)
				}
				t.clearWaiterLocked(path, agentID)
				snap := *cur // value copy: persist reads this off-lock without racing
				return GateAllow, "", &snap, false
			}
			t.addWaiterLocked(path, agentID)
			return GateDeny, cur.AgentID, nil, false
		}
		// expired lease — reclaim
		t.removeLocked(path)
	}
	exp := time.Time{}
	if ttl > 0 {
		exp = now.Add(ttl)
	}
	l := &Lease{
		Path:      path,
		AgentID:   agentID,
		ClaimedAt: now,
		ExpiresAt: exp,
		LastWrite: now,
	}
	t.byPath[path] = l
	t.addAgentPathLocked(agentID, path)
	t.clearWaiterLocked(path, agentID)
	snap := *l
	return GateAllow, "", &snap, true
}

// Restore loads a persisted lease into the table without emitting events.
// Used at startup to reconstruct in-memory state from SQLite.
func (t *leaseTable) Restore(l Lease) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.byPath[l.Path] = &l
	t.addAgentPathLocked(l.AgentID, l.Path)
}

// Waiters returns a copy of the blocked-agent set per path (for /leases + TUI).
func (t *leaseTable) Waiters() map[string][]string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string][]string, len(t.waiters))
	for path, set := range t.waiters {
		agents := make([]string, 0, len(set))
		for a := range set {
			agents = append(agents, a)
		}
		out[path] = agents
	}
	return out
}

// Refresh extends a lease's TTL on a post-write heartbeat. Returns a snapshot
// of the updated lease so the coordinator can persist it off-lock without
// racing a concurrent refresh, or nil if not held by agentID.
func (t *leaseTable) Refresh(path, agentID string, ttl time.Duration) *Lease {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur, ok := t.byPath[path]
	if !ok || cur.AgentID != agentID {
		return nil
	}
	now := time.Now()
	cur.LastWrite = now
	if ttl > 0 {
		cur.ExpiresAt = now.Add(ttl)
	}
	snap := *cur
	return &snap
}

// Release frees a path if held by agentID. Returns true if a lease was dropped.
// An empty agentID is rejected (no wildcard force-release) — only the holder
// may release; forced release goes through ReleaseAgent from session/end.
func (t *leaseTable) Release(path, agentID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur, ok := t.byPath[path]
	if !ok {
		return false
	}
	if agentID == "" || cur.AgentID != agentID {
		return false
	}
	t.removeLocked(path)
	return true
}

// ReleaseAgent frees every path held by an agent (session end / crash).
// Returns the number of leases released.
func (t *leaseTable) ReleaseAgent(agentID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	paths, ok := t.byAgent[agentID]
	if !ok {
		return 0
	}
	n := len(paths)
	for p := range paths {
		delete(t.byPath, p)
	}
	delete(t.byAgent, agentID)
	return n
}

// HolderOf returns the agent ID currently holding a live lease on path, or "" if
// the path is free. Used by the M7 fsnotify advisory layer to decide whether a
// worktree touch should emit an EvWarn: a write to a path held by a DIFFERENT
// agent is the ungated-write signal (the gate would have denied it). Read-only,
// off the gate's hot path.
func (t *leaseTable) HolderOf(path string) string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if l, ok := t.byPath[path]; ok && !isExpired(l, time.Now()) {
		return l.AgentID
	}
	return ""
}

// PathsByAgent returns a snapshot of the paths an agent currently holds. Used
// by EndAgent to know which paths to auto-resume conflict-paused waiters for
// (#7): every path a dying agent gives up may have another agent paused on it.
func (t *leaseTable) PathsByAgent(agentID string) []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	paths, ok := t.byAgent[agentID]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(paths))
	for p := range paths {
		out = append(out, p)
	}
	return out
}

// Snapshot returns a copy of all non-expired leases for /leases and the TUI.
// Expired-but-not-yet-swept entries are filtered so the API never displays a
// stale lock; the sweeper reclaims them from memory + the DB shortly after.
func (t *leaseTable) Snapshot() []Lease {
	t.mu.RLock()
	defer t.mu.RUnlock()
	now := time.Now()
	out := make([]Lease, 0, len(t.byPath))
	for _, l := range t.byPath {
		if isExpired(l, now) {
			continue
		}
		out = append(out, *l)
	}
	return out
}

// Expire removes leases past their (non-zero) ExpiresAt and returns their
// paths so the coordinator can delete the corresponding DB rows. Called by a
// background goroutine so crashed/idle agents don't hold paths forever.
func (t *leaseTable) Expire(now time.Time) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var paths []string
	for p, l := range t.byPath {
		if isExpired(l, now) {
			t.removeLocked(p)
			paths = append(paths, p)
		}
	}
	return paths
}

// Sweep is retained for tests; it returns the count of expired leases removed.
func (t *leaseTable) Sweep(now time.Time) int {
	return len(t.Expire(now))
}

func (t *leaseTable) addAgentPathLocked(agentID, path string) {
	s, ok := t.byAgent[agentID]
	if !ok {
		s = make(map[string]struct{})
		t.byAgent[agentID] = s
	}
	s[path] = struct{}{}
}

func (t *leaseTable) addWaiterLocked(path, agentID string) {
	if t.waiters[path] == nil {
		t.waiters[path] = make(map[string]struct{})
	}
	t.waiters[path][agentID] = struct{}{}
}

func (t *leaseTable) clearWaiterLocked(path, agentID string) {
	if set, ok := t.waiters[path]; ok {
		delete(set, agentID)
		if len(set) == 0 {
			delete(t.waiters, path)
		}
	}
}

func (t *leaseTable) removeLocked(path string) {
	if l, ok := t.byPath[path]; ok {
		if s, ok := t.byAgent[l.AgentID]; ok {
			delete(s, path)
			if len(s) == 0 {
				delete(t.byAgent, l.AgentID)
			}
		}
	}
	delete(t.byPath, path)
	// Path is freed — no one is blocked on it anymore.
	delete(t.waiters, path)
}

func isExpired(l *Lease, now time.Time) bool {
	return !l.ExpiresAt.IsZero() && now.After(l.ExpiresAt)
}
