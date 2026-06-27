package coordinator

import (
	"context"
	"log"
	"regexp"
	"time"

	"github.com/buildwright/agentic-terminal/internal/git"
	"github.com/buildwright/agentic-terminal/internal/store"
	"github.com/buildwright/agentic-terminal/internal/watch"
)

// Config tunes coordinator behavior. Zero values fall back to defaults.
type Config struct {
	LeaseTTL      time.Duration // write-lease TTL (default 5m)
	AgentLiveness time.Duration // heartbeat staleness before reaping (default 90s)

	// Git, when non-nil, enables isolation model C: each session gets its own
	// worktree on a branch agent/<id>, and a checkpointRunner snapshots it to
	// an orphan ref. Nil keeps the M1–M3 behavior (no worktree isolation).
	Git             *git.Manager
	CheckpointEvery int           // snapshot every N writes per agent (default 5)
	CheckpointIdle  time.Duration // snapshot after this much write inactivity (default 60s)
	CheckpointTick  time.Duration // runner tick interval (default 5s)
	McpEndpoint     string        // URL returned by /session/start, e.g. http://127.0.0.1:7777/mcp

	// MG (#8, FR8): protected-path deny-list regexes matched against the
	// repo-relative lease path before the gate. Empty → safe defaults
	// (see defaultProtectedPatterns). Passing any pattern replaces the defaults.
	ProtectedPatterns []string
}

func (c Config) withDefaults() Config {
	if c.LeaseTTL == 0 {
		c.LeaseTTL = 5 * time.Minute
	}
	if c.AgentLiveness == 0 {
		c.AgentLiveness = 90 * time.Second
	}
	if c.CheckpointEvery == 0 {
		c.CheckpointEvery = 5
	}
	if c.CheckpointIdle == 0 {
		c.CheckpointIdle = 60 * time.Second
	}
	if c.CheckpointTick == 0 {
		c.CheckpointTick = 5 * time.Second
	}
	return c
}

// Coordinator holds all coordinator state: in-memory agent + lease tables (the
// hot path), plus a durable store and a JSONL bus for persistence/observability.
type Coordinator struct {
	agents *agentReg
	leases *leaseTable
	store  *store.Store
	bus    *Bus
	cfg    Config
	ckpt   *ckCounters // per-agent write counters (only used when cfg.Git != nil)

	// MG (#8): compiled protected-path regexes + the raw patterns they came from
	// (kept in parallel for the deny reason + TUI display). Empty → defaults.
	protected         []*regexp.Regexp
	protectedPatterns []string

	// M7 (FR4 layer 1): advisory fsnotify watcher over agent worktrees. Nil when
	// git isolation is off (no worktrees to watch). Emits EvWarn when an ungated
	// write touches a path held by a different agent; the lease gate is still the
	// enforcement — this only surfaces the fail-open case after the fact.
	watcher *watch.Watcher
}

// New constructs a Coordinator and loads any persisted state from SQLite so a
// restart (crash or otherwise) restores every active agent + claim.
func New(st *store.Store, bus *Bus, cfg Config) *Coordinator {
	cfg = cfg.withDefaults()
	protected, used, dropped := compileProtected(cfg.ProtectedPatterns)
	// S2: surface dropped --protected regexes at startup so the operator learns a
	// typo'd rule was ignored rather than silently believing a path is protected.
	for _, p := range dropped {
		log.Printf("protected: dropped invalid regex %q", p)
	}
	c := &Coordinator{
		agents:            newAgentReg(),
		leases:            newLeaseTable(),
		store:             st,
		bus:               bus,
		cfg:               cfg,
		ckpt:              newCkCounters(),
		protected:         protected,
		protectedPatterns: used,
	}
	// M7: enable the advisory worktree watcher only under git isolation — without
	// worktrees there is nothing to watch. The callback runs on the watcher's
	// event-loop goroutine, so it must not acquire any lock the gate holds while
	// waiting on I/O; handleWatchEvent only does a lease read-lock + a bus emit.
	if cfg.Git != nil {
		w, err := watch.New(c.handleWatchEvent, 150*time.Millisecond)
		if err != nil {
			log.Printf("watch: disabled (%v) — advisory WARN layer inactive", err)
		} else {
			c.watcher = w
		}
	}
	c.loadPersisted()
	return c
}

// Close releases bus + watcher resources.
func (c *Coordinator) Close() {
	if c.watcher != nil {
		c.watcher.Close()
	}
	c.bus.Close()
}

// loadPersisted reconstructs in-memory lease + agent state from SQLite. Leases
// that already expired while the coordinator was down are dropped from the DB
// rather than restored.
func (c *Coordinator) loadPersisted() {
	if c.store == nil {
		return
	}
	now := time.Now()

	if rows, err := c.store.LoadAgents(); err != nil {
		log.Printf("load agents: %v", err)
	} else {
		for _, r := range rows {
			a := agentFromRow(r)
			c.agents.Restore(a)
			// For isolated agents (worktree persisted), prime the checkpoint
			// counters so the idle clock resumes from registration on restart,
			// matching agents that were never reaped.
			if a.Worktree != "" {
				c.ckpt.init(a.ID, a.StartedAt)
				// Re-watch the worktree so the advisory WARN layer covers agents
				// that survived a coordinator restart.
				if c.watcher != nil && a.Alive {
					if err := c.watcher.AddWorktree(a.Worktree, a.ID); err != nil {
						log.Printf("watch: re-add worktree %s for %s: %v", a.Worktree, a.ID, err)
					}
				}
			}
		}
	}

	if rows, err := c.store.LoadLeases(); err != nil {
		log.Printf("load leases: %v", err)
	} else {
		for _, r := range rows {
			l := leaseFromRow(r)
			if !l.ExpiresAt.IsZero() && now.After(l.ExpiresAt) {
				_ = c.store.DeleteLease(l.Path)
				continue
			}
			c.leases.Restore(l)
		}
	}
	log.Printf("reloaded state from store: %d agents, %d live leases", len(c.agents.List()), len(c.leases.Snapshot()))
}

// --- persistence helpers (write-through, off the gate's read path) ---------

func (c *Coordinator) persistLease(l *Lease) {
	if c.store == nil {
		return
	}
	_ = c.store.UpsertLease(leaseToRow(l))
}

func (c *Coordinator) persistLeaseDelete(path string) {
	if c.store == nil {
		return
	}
	_ = c.store.DeleteLease(path)
}

func (c *Coordinator) persistAgent(a *Agent) {
	if c.store == nil {
		return
	}
	_ = c.store.UpsertAgent(agentToRow(a))
}

// StartWatcher runs the advisory fsnotify event loop until ctx is cancelled. No
// op when git isolation is off (no watcher was created). Called from Run like the
// sweeper/liveness/checkpoint runners.
func (c *Coordinator) StartWatcher(ctx context.Context) {
	if c.watcher == nil {
		return
	}
	go c.watcher.Run(ctx)
}

// handleWatchEvent is the advisory WARN callback (M7, FR4 layer 1). The watcher
// reports a debounced worktree touch; if the touched repo-relative path is held
// by a DIFFERENT agent, this was an ungated write to a claimed path — emit EvWarn
// so the operator notices. The owner's own write to its own held path is normal
// (holder == owner → no warn); a write to an unclaimed path is harmless (no
// holder → no warn). Runs on the watcher goroutine: it takes only the lease table
// read lock (HolderOf) + the agents registry read lock (vendorOf) + the bus mutex
// — all in-memory, no SQLite I/O, and none of them are locks the gate holds while
// waiting on I/O, so it cannot deadlock or block a write.
func (c *Coordinator) handleWatchEvent(e watch.Event) {
	holder := c.leases.HolderOf(e.RelPath)
	if holder == "" || holder == e.OwnerAgentID {
		return
	}
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvWarn,
		AgentID: e.OwnerAgentID,
		Vendor:  c.vendorOf(e.OwnerAgentID),
		Path:    e.RelPath,
		Holder:  holder,
		Detail:  "ungated write touched a path held by another agent",
	})
	log.Printf("warn: agent=%s touched %s held by %s (advisory)", e.OwnerAgentID, e.RelPath, holder)
}

// --- background goroutines -------------------------------------------------

// StartSweeper expires stale leases in memory and in the DB at a fixed interval.
// It stops when ctx is cancelled so shutdown drains cleanly.
func (c *Coordinator) StartSweeper(ctx context.Context, interval time.Duration) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.sweepOnce(time.Now())
			}
		}
	}()
}

func (c *Coordinator) sweepOnce(now time.Time) {
	for _, path := range c.leases.Expire(now) {
		c.persistLeaseDelete(path)
		c.bus.emit(BusEvent{TS: now.UnixNano(), Type: EvRelease, Path: path, Detail: "expired"})
		// #7: a path freed by TTL expiry may have an agent paused-on-conflict on it.
		c.resumeConflictOnPath(path)
	}
}

// StartLiveness reaps agents whose heartbeat is stale (CLI died without calling
// /session/end) and releases their leases — the agent-side complement to the
// lease TTL sweeper. Stops when ctx is cancelled.
func (c *Coordinator) StartLiveness(ctx context.Context, interval time.Duration) {
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.reapStale(time.Now())
			}
		}
	}()
}

func (c *Coordinator) reapStale(now time.Time) {
	for _, a := range c.agents.List() {
		if !a.Alive {
			continue
		}
		// Atomic check-and-reap: a heartbeat landing after our List() snapshot
		// but before this call is honored (MarkDeadIfStale re-checks under the
		// lock), so a healthy agent is never killed mid-work.
		if !c.agents.MarkDeadIfStale(a.ID, c.cfg.AgentLiveness, now) {
			continue
		}
		// M7: a reaped agent's worktree is no longer being written to; stop
		// watching it so the advisory layer doesn't track a dead session.
		if a.Worktree != "" && c.watcher != nil {
			c.watcher.RemoveWorktree(a.Worktree)
		}
		held := c.leases.PathsByAgent(a.ID) // capture before release for #7 resume
		n := c.leases.ReleaseAgent(a.ID)
		if c.store != nil {
			_ = c.store.MarkAgentDead(a.ID)
			if _, err := c.store.DeleteLeasesByAgent(a.ID); err != nil {
				log.Printf("delete leases for reaped agent %s: %v", a.ID, err)
			}
		}
		c.bus.emit(BusEvent{TS: now.UnixNano(), Type: EvReaped, AgentID: a.ID, Vendor: a.Vendor, Released: n, Detail: "heartbeat stale"})
		log.Printf("reaped stale agent=%s vendor=%s released=%d", a.ID, a.Vendor, n)
		// #7: a reaped agent's freed paths may have conflict-paused waiters.
		for _, p := range held {
			c.resumeConflictOnPath(p)
		}
	}
}

// --- row conversion (coordinator types <-> store rows, int64 timestamps) ---

func leaseToRow(l *Lease) store.LeaseRow {
	r := store.LeaseRow{Path: l.Path, AgentID: l.AgentID}
	if !l.ClaimedAt.IsZero() {
		r.ClaimedAt = l.ClaimedAt.UnixNano()
	}
	if !l.LastWrite.IsZero() {
		r.LastWrite = l.LastWrite.UnixNano()
	}
	if !l.ExpiresAt.IsZero() {
		r.ExpiresAt = l.ExpiresAt.UnixNano()
	}
	return r
}

func leaseFromRow(r store.LeaseRow) Lease {
	l := Lease{
		Path:      r.Path,
		AgentID:   r.AgentID,
		LastWrite: time.Unix(0, r.LastWrite),
	}
	if r.ClaimedAt != 0 {
		l.ClaimedAt = time.Unix(0, r.ClaimedAt)
	}
	if r.ExpiresAt != 0 {
		l.ExpiresAt = time.Unix(0, r.ExpiresAt)
	}
	return l
}

func agentToRow(a *Agent) store.AgentRow {
	r := store.AgentRow{
		ID:            a.ID,
		Vendor:        a.Vendor,
		NativeSession: a.NativeSession,
		TaskTitle:     a.TaskTitle,
		Stage:         a.Stage,
		Worktree:      a.Worktree,
		Branch:        a.Branch,
		Alive:         a.Alive,
		Paused:        a.Paused,
	}
	if !a.StartedAt.IsZero() {
		r.StartedAt = a.StartedAt.UnixNano()
	}
	if !a.LastHeartbeat.IsZero() {
		r.LastHeartbeat = a.LastHeartbeat.UnixNano()
	}
	return r
}

func agentFromRow(r store.AgentRow) Agent {
	a := Agent{
		ID:            r.ID,
		Vendor:        r.Vendor,
		NativeSession: r.NativeSession,
		TaskTitle:     r.TaskTitle,
		Stage:         r.Stage,
		Worktree:      r.Worktree,
		Branch:        r.Branch,
		Alive:         r.Alive,
		Paused:        r.Paused,
	}
	if r.StartedAt != 0 {
		a.StartedAt = time.Unix(0, r.StartedAt)
	}
	if r.LastHeartbeat != 0 {
		a.LastHeartbeat = time.Unix(0, r.LastHeartbeat)
	}
	return a
}
