package coordinator

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildwright/agentic-terminal/internal/git"
)

// This file is the shared business-logic surface of the coordinator. Both the
// HTTP handlers (server.go) and the MCP server (internal/mcpserver) call these
// methods, so the gate, persistence, and bus-event behavior stay identical
// regardless of which front door a request comes in through. Keeping the logic
// here also keeps the make-or-break invariant in one place: a Claim persists
// and emits AFTER the atomic AcquireOrDeny returns, off the lock.

var (
	ErrInvalidArgs  = errors.New("agent_id and file_path are required")
	ErrNoLease      = errors.New("no active lease for this agent; re-run claim_file")
	errNoGitManager = errors.New("git isolation is not configured on this coordinator")
	errNoWorktree   = errors.New("agent has no worktree (isolation disabled or pre-session-start)")
	errInvalidPath  = errors.New("invalid path") // empty or repo-escaping path (file-history, M9 #9)
)

// StartSession registers an agent and, when git isolation is configured, creates
// its dedicated worktree + branch, records it in the shared SCRATCHPAD, and
// primes the checkpoint counters. It is the M4 session-start entry point used
// by /session/start. When cfg.Git is nil it degrades to the lightweight
// RegisterAgent path (no worktree), preserving M1–M3 behavior.
func (c *Coordinator) StartSession(vendor, nativeSession, taskTitle string) (*Agent, error) {
	a, err := c.RegisterAgent(vendor, nativeSession, taskTitle)
	if err != nil {
		return nil, err
	}
	if c.cfg.Git == nil {
		return a, nil
	}
	wt, branch, err := c.cfg.Git.AddWorktree(a.ID, "")
	if err != nil {
		// Roll back: best-effort remove any partial worktree/branch git may
		// have created before the failure, then undo the registration so no
		// dangling half-initialized agent is left.
		_ = c.cfg.Git.RemoveWorktree(a.ID)
		_ = c.EndAgent(a.ID)
		return nil, fmt.Errorf("create worktree: %w", err)
	}
	c.agents.SetWorktree(a.ID, wt, branch)
	// Re-fetch the (now worktree-enabled) snapshot and persist it so a crash
	// rebinds the agent to the same physical worktree.
	if a2, ok := c.agents.Get(a.ID); ok {
		c.persistAgent(&a2)
	}
	// M7: watch the new worktree for advisory ungated-write WARNs. Failure is
	// non-fatal — the lease gate is the enforcement; the watcher is advisory.
	if c.watcher != nil {
		if err := c.watcher.AddWorktree(wt, a.ID); err != nil {
			log.Printf("watch: add worktree %s for %s: %v", wt, a.ID, err)
		}
	}
	if err := c.cfg.Git.AppendScratchpad(a.ID, vendor, taskTitle, branch, wt); err != nil {
		log.Printf("scratchpad append for %s: %v", a.ID, err) // non-fatal
	}
	c.ckpt.init(a.ID, a.StartedAt)
	log.Printf("session/start vendor=%s agent=%s worktree=%s branch=%s", vendor, a.ID, wt, branch)
	return a, nil
}

// ScratchpadPath returns the shared intent-doc path, or "" when git isolation
// is disabled.
func (c *Coordinator) ScratchpadPath() string {
	if c.cfg.Git == nil {
		return ""
	}
	return c.cfg.Git.ScratchpadPath()
}

// MCPEndpoint returns the configured MCP URL (empty when unset).
func (c *Coordinator) MCPEndpoint() string { return c.cfg.McpEndpoint }

// HasGitIsolation reports whether this coordinator creates worktrees per agent.
func (c *Coordinator) HasGitIsolation() bool { return c.cfg.Git != nil }

// RegisterAgent mints a fleet agent for a native CLI session, persists it, and
// emits a SESSION_START event. Returns an error if the vendor is missing.
func (c *Coordinator) RegisterAgent(vendor, nativeSession, taskTitle string) (*Agent, error) {
	if vendor == "" {
		return nil, errors.New("vendor required")
	}
	a := c.agents.Register(vendor, nativeSession, taskTitle)
	c.persistAgent(a)
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvSessionStart,
		AgentID: a.ID,
		Vendor:  a.Vendor,
		Detail:  taskTitle,
	})
	return a, nil
}

// Heartbeat marks an agent live and optionally updates its stage. Returns false
// if the agent is unknown (so callers can 404 rather than silently lying ok).
func (c *Coordinator) Heartbeat(agentID, stage string) bool {
	if !c.agents.Heartbeat(agentID) {
		return false
	}
	now := time.Now()
	if c.store != nil {
		_ = c.store.TouchHeartbeat(agentID, now.UnixNano())
	}
	if stage != "" {
		c.agents.SetStage(agentID, stage)
		if c.store != nil {
			_ = c.store.SetStage(agentID, stage)
		}
	}
	return true
}

// EndAgent ends a session: releases every lease the agent held, marks it dead,
// persists both, and emits a SESSION_END event. Returns the lease count freed.
// Any agent auto-paused waiting on a path this agent held is resumed (#7).
func (c *Coordinator) EndAgent(agentID string) int {
	// M7: stop watching the agent's worktree before we release anything else.
	// Capture the worktree from the live snapshot; a dead/unknown agent has none.
	if a, ok := c.agents.Get(agentID); ok && a.Worktree != "" && c.watcher != nil {
		c.watcher.RemoveWorktree(a.Worktree)
	}
	held := c.leases.PathsByAgent(agentID) // capture before release for #7 resume
	n := c.leases.ReleaseAgent(agentID)
	c.agents.MarkDead(agentID)
	if c.store != nil {
		_, _ = c.store.DeleteLeasesByAgent(agentID)
		_ = c.store.MarkAgentDead(agentID)
	}
	c.bus.emit(BusEvent{
		TS:       time.Now().UnixNano(),
		Type:     EvSessionEnd,
		AgentID:  agentID,
		Released: n,
	})
	for _, p := range held {
		c.resumeConflictOnPath(p)
	}
	return n
}

// Claim acquires (or, for the holder, refreshes) a write lease on path. It is
// the single entry point for the pre-write gate: canonicalizes the path, runs
// the atomic AcquireOrDeny, then persists + emits off the result. On Deny the
// returned holder is the agent currently locking the path.
func (c *Coordinator) Claim(agentID, path string) (GateDecision, string, error) {
	clean, ok := cleanFilePath(path)
	if !ok || agentID == "" {
		return "", "", ErrInvalidArgs
	}
	now := time.Now()
	decision, holder, l, isNew := c.leases.AcquireOrDeny(clean, agentID, c.cfg.LeaseTTL)
	if l != nil {
		c.persistLease(l)
		evt := BusEvent{
			TS:      now.UnixNano(),
			AgentID: agentID,
			Vendor:  c.vendorOf(agentID),
			Path:    clean,
		}
		if isNew {
			evt.Type = EvClaim
		} else {
			evt.Type = EvRefresh
		}
		c.bus.emit(evt)
	}
	if decision == GateDeny {
		c.bus.emit(BusEvent{
			TS:      now.UnixNano(),
			Type:    EvBlocked,
			AgentID: agentID,
			Vendor:  c.vendorOf(agentID),
			Path:    clean,
			Holder:  holder,
		})
	}
	return decision, holder, nil
}

// PostWrite refreshes a lease after a write so an active writer keeps its claim
// warm. Returns ErrNoLease if the agent has no active lease on the path — the
// caller must re-claim rather than letting the claim silently lapse.
//
// The checkpoint write-counter is bumped on EVERY valid post-write, including
// the ErrNoLease path: the post-write hook fires only after a write SUCCEEDED,
// so there is fresh work to snapshot whether or not the lease was still live
// when we got here. Without this, a write that landed in the gap between a
// lapsed lease and the next pre-write re-claim would never be checkpointed.
func (c *Coordinator) PostWrite(agentID, path string) error {
	clean, ok := cleanFilePath(path)
	if !ok || agentID == "" {
		return ErrInvalidArgs
	}
	// Bump first so it always fires for a valid write, regardless of lease state.
	c.ckpt.incWrites(agentID)
	l := c.leases.Refresh(clean, agentID, c.cfg.LeaseTTL)
	if l == nil {
		return ErrNoLease
	}
	c.persistLease(l)
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvRefresh,
		AgentID: agentID,
		Path:    clean,
	})
	return nil
}

// ReleaseLease drops a lease if (and only if) it is held by agentID. Returns
// false if the agent does not own the path (no wildcard force-release).
func (c *Coordinator) ReleaseLease(agentID, path string) bool {
	clean, ok := cleanFilePath(path)
	if !ok || agentID == "" {
		return false
	}
	if !c.leases.Release(clean, agentID) {
		return false
	}
	c.persistLeaseDelete(clean)
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvRelease,
		AgentID: agentID,
		Path:    clean,
	})
	// #7: any agent auto-paused waiting on this path is unstuck now that it's free.
	c.resumeConflictOnPath(clean)
	return true
}

// SetStage updates an agent's current stage (explore | plan | edit | test |
// blocked | done) and persists it. Returns false if the agent is unknown.
func (c *Coordinator) SetStage(agentID, stage string) bool {
	if !c.agents.SetStage(agentID, stage) {
		return false
	}
	if c.store != nil {
		_ = c.store.SetStage(agentID, stage)
	}
	return true
}

// --- MG: pause / resume / kill-switch (#7, FR1, FR8) ---------------------

// Pause sets the operator-pause flag on one agent (durable). While paused, the
// pre-write gate denies every write for this agent. Returns false if unknown.
func (c *Coordinator) Pause(agentID string) bool {
	if !c.agents.Pause(agentID) {
		return false
	}
	if c.store != nil {
		_ = c.store.SetPaused(agentID, true)
	}
	c.bus.emit(BusEvent{TS: time.Now().UnixNano(), Type: EvPaused, AgentID: agentID, Vendor: c.vendorOf(agentID), Detail: "operator"})
	return true
}

// Resume clears the operator-pause flag AND any conflict-pause on an agent.
// Returns false only if the agent is unknown. An idempotent resume on an agent
// that is already running cleanly is a success (returns true) — it must NOT 404.
// Emits RESUMED only if something actually changed (avoids bus spam on no-op).
func (c *Coordinator) Resume(agentID string) bool {
	exists, changed := c.agents.Resume(agentID)
	if !exists {
		return false
	}
	if c.store != nil {
		_ = c.store.SetPaused(agentID, false)
	}
	if changed {
		c.bus.emit(BusEvent{TS: time.Now().UnixNano(), Type: EvResumed, AgentID: agentID, Vendor: c.vendorOf(agentID), Detail: "manual"})
	}
	return true
}

// PauseAll is the kill-switch (FR8): pauses every alive agent. Returns the count.
func (c *Coordinator) PauseAll() int {
	n := c.agents.PauseAll()
	if c.store != nil {
		_, _ = c.store.SetPausedAll(true)
	}
	c.bus.emit(BusEvent{TS: time.Now().UnixNano(), Type: EvPaused, Detail: "kill-switch", Released: n})
	return n
}

// ResumeAll releases the kill-switch (FR8): resumes every agent. Returns count.
func (c *Coordinator) ResumeAll() int {
	n := c.agents.ResumeAll()
	if c.store != nil {
		_, _ = c.store.SetPausedAll(false)
	}
	c.bus.emit(BusEvent{TS: time.Now().UnixNano(), Type: EvResumed, Detail: "kill-switch", Released: n})
	return n
}

// resumeConflictOnPath clears the conflict-pause for every agent blocked on
// path (the holder just released/expired it) and emits RESUMED for each. Called
// from ReleaseLease, EndAgent, and the lease sweeper — every path a holder gives
// up. This is the auto-resume half of pause-on-conflict (#7): the losing agent
// is un-paused the moment the lock it was waiting on frees, so it stops burning
// tokens and resumes on its next write.
func (c *Coordinator) resumeConflictOnPath(path string) {
	for _, id := range c.agents.ConflictResumeByPath(path) {
		c.bus.emit(BusEvent{TS: time.Now().UnixNano(), Type: EvResumed, AgentID: id, Vendor: c.vendorOf(id), Path: path, Detail: "conflict path released"})
	}
}

// ListAgents returns a snapshot of every known agent (alive or dead).
func (c *Coordinator) ListAgents() []Agent { return c.agents.List() }

// --- M9: merge surface (#3, FR9, FR5) --------------------------------------

// Merge integrates an agent's branch into trunk via a staging worktree. On
// conflict it pauses the merging agent (so it doesn't add commits to its branch
// mid-merge) and emits EvMergeConflict; on a clean merge it emits EvMerge.
// Requires git isolation. Returns the MergeResult and a sentinel error
// (ErrMergeInProgress / errNoGitManager) the REST layer maps to a status code.
func (c *Coordinator) Merge(agentID string) (*git.MergeResult, error) {
	if !c.HasGitIsolation() {
		return nil, errNoGitManager
	}
	res, err := c.cfg.Git.Merge(agentID)
	if err != nil {
		return res, err
	}
	if res.Conflict {
		c.agents.MergePause(agentID)
		c.bus.emit(BusEvent{
			TS:      time.Now().UnixNano(),
			Type:    EvMergeConflict,
			AgentID: agentID,
			Vendor:  c.vendorOf(agentID),
			Path:    strings.Join(res.Conflicts, ", "),
			Detail:  "merge conflicts: resolve in staging worktree then continue, or abort",
		})
		return res, nil
	}
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvMerge,
		AgentID: agentID,
		Vendor:  c.vendorOf(agentID),
		Detail:  "merged",
		Path:    res.MergeCommit,
	})
	return res, nil
}

// MergeContinue completes a resolved merge: commits the resolution, advances
// trunk, tears down staging, resumes the agent, emits EvMerge. Returns
// ErrConflictsUnresolved (with the remaining paths in the result) if the operator
// hasn't resolved everything yet, or ErrNoMergeInProgress if no merge is live.
func (c *Coordinator) MergeContinue(agentID string) (*git.MergeResult, error) {
	if !c.HasGitIsolation() {
		return nil, errNoGitManager
	}
	res, err := c.cfg.Git.MergeContinue(agentID)
	if errors.Is(err, git.ErrConflictsUnresolved) {
		// Still paused; re-emit so a late-joining TUI sees the conflict state.
		c.bus.emit(BusEvent{
			TS:      time.Now().UnixNano(),
			Type:    EvMergeConflict,
			AgentID: agentID,
			Vendor:  c.vendorOf(agentID),
			Path:    strings.Join(res.Conflicts, ", "),
			Detail:  "merge conflicts remain unresolved",
		})
		return res, err
	}
	if err != nil {
		return res, err
	}
	c.agents.MergeResume(agentID)
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvMerge,
		AgentID: agentID,
		Vendor:  c.vendorOf(agentID),
		Path:    res.MergeCommit,
		Detail:  "continued",
	})
	return res, nil
}

// MergeAbort cancels an in-progress merge: tears down the staging worktree
// without moving trunk, resumes the agent, emits EvMerge (detail "aborted").
// Idempotent — aborting with no merge in progress resumes the agent (a no-op if
// it wasn't merge-paused) and emits nothing, so the bus log isn't polluted with
// MERGE events for speculative no-op aborts.
func (c *Coordinator) MergeAbort(agentID string) error {
	if !c.HasGitIsolation() {
		return errNoGitManager
	}
	err := c.cfg.Git.MergeAbort(agentID)
	// Only emit + report a state change when the agent was actually merge-paused,
	// so a speculative "abort just in case" doesn't fabricate an audit event.
	if was := c.agents.MergeResume(agentID); was {
		c.bus.emit(BusEvent{
			TS:      time.Now().UnixNano(),
			Type:    EvMerge,
			AgentID: agentID,
			Vendor:  c.vendorOf(agentID),
			Detail:  "aborted",
		})
	}
	return err
}

// MergeStatus re-derives the current merge state for an agent from the filesystem
// (durable across a coordinator restart). Returns ErrNoMergeInProgress when no
// merge is live. Requires git isolation.
func (c *Coordinator) MergeStatus(agentID string) (*git.MergeResult, error) {
	if !c.HasGitIsolation() {
		return nil, errNoGitManager
	}
	return c.cfg.Git.MergeStatus(agentID)
}

// --- M9: time-travel / file-history (#9) -----------------------------------

// FileHistory is the per-file timeline answering "what did the fleet do to this
// file?" (M9 #9). Snapshots are read-only per-agent views of the path from each
// checkpoint orphan ref (refs/agent-checkpoints/<id>) — including agents no
// longer in the registry, whose refs persist after their session ends. Events
// are the bus log entries whose Path matches, in chronological (append) order.
// Both are read-only; this never mutates a ref or the bus log.
type FileHistory struct {
	Path      string             `json:"path"`
	Snapshots []git.FileSnapshot `json:"snapshots"`
	Events    []BusEvent         `json:"events"`
}

// FileHistory assembles the per-file timeline for relPath. Requires git
// isolation (checkpoints only exist when worktrees do). relPath may be absolute
// (under the repo root) or repo-relative; it is canonicalized to the same
// repo-relative form the bus Path field + git ls-tree use so snapshots and
// events line up. Returns errNoGitManager (mapped to 400) when git isolation is
// off, or an error wrapping the underlying git/bus failure otherwise.
func (c *Coordinator) FileHistory(relPath string) (*FileHistory, error) {
	if !c.HasGitIsolation() {
		return nil, errNoGitManager
	}
	clean, ok := canonicalizeRepoPath(relPath, c.cfg.Git.Root())
	if !ok || clean == "" {
		return nil, fmt.Errorf("%w: %q", errInvalidPath, relPath)
	}
	cps, err := c.cfg.Git.ListCheckpoints()
	if err != nil {
		return nil, fmt.Errorf("list checkpoints: %w", err)
	}
	snaps, err := c.cfg.Git.FileSnapshots(cps, clean)
	if err != nil {
		return nil, fmt.Errorf("file snapshots: %w", err)
	}
	all, err := c.bus.Scan()
	if err != nil {
		return nil, fmt.Errorf("scan bus: %w", err)
	}
	var events []BusEvent
	for _, ev := range all {
		if ev.Path == clean {
			events = append(events, ev)
		}
	}
	return &FileHistory{Path: clean, Snapshots: snaps, Events: events}, nil
}

// canonicalizeRepoPath converts an operator-supplied path (absolute under the
// repo root, absolute inside an agent worktree, or already repo-relative) into
// the worktree-relative form used by the bus Path field and `git ls-tree -- <path>`.
// Rejects empty paths and paths that resolve outside the repo root (a ".."
// escape). Mirrors canonicalizeHookPath's worktree-relative lease key so a
// file-history query for a path the gate recorded matches the same bus events.
//
// An operator pasting a path from an agent's tmux pane sees the WORKTREE-absolute
// form (<repo>/.agentic/worktrees/<id>/src/foo.go); the bus + checkpoint trees
// key the same file as src/foo.go (worktree-relative), so the
// .agentic/worktrees/<id>/ prefix is stripped. The repo-relative prefix is the
// same regardless of repo root, so this works for absolute inputs too.
func canonicalizeRepoPath(raw, repoRoot string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if filepath.IsAbs(raw) {
		rel, err := filepath.Rel(repoRoot, raw)
		if err != nil {
			return "", false
		}
		raw = rel
	}
	c := filepath.Clean(raw)
	if c == "." {
		return "", false // the repo root itself is not a file
	}
	if c == ".." || strings.HasPrefix(c, ".."+string(filepath.Separator)) {
		return "", false // escapes the repo root
	}
	if filepath.IsAbs(c) {
		return "", false // absolute and not reducible under the root
	}
	// Reduce a worktree-absolute path to worktree-relative. Compare in slash form
	// so this is correct regardless of OS separator (the project is unix-only, but
	// be defensive). "<id>/" with no remainder is the worktree root, not a file.
	const wtPrefix = ".agentic/worktrees/"
	cSlash := filepath.ToSlash(c)
	if rest := strings.TrimPrefix(cSlash, wtPrefix); rest != cSlash {
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			c = rest[i+1:]
		} else {
			return "", false // the worktree root itself
		}
		if c == "" {
			return "", false
		}
	}
	return c, true
}

// ListLeases returns the live leases plus the per-path waiter map (agents
// currently blocked on a held path).
func (c *Coordinator) ListLeases() ([]Lease, map[string][]string) {
	return c.leases.Snapshot(), c.leases.Waiters()
}

// PostIntent records an advisory intent — what an agent is *about* to do —
// without acquiring a lease. Other sessions see it on the bus and can steer
// around it (e.g. pick a different file) before a hard claim is needed.
func (c *Coordinator) PostIntent(agentID, path, intent string) {
	clean, _ := cleanFilePath(path)
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvIntent,
		AgentID: agentID,
		Vendor:  c.vendorOf(agentID),
		Path:    clean,
		Detail:  intent,
	})
}
