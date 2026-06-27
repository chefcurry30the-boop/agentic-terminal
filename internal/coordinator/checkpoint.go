package coordinator

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

// ckCounters tracks per-agent write activity so the checkpoint runner can decide
// when to snapshot each worktree. It is the ONLY state touched by the post-write
// path on top of the gate/lease code, and it is a plain mutex-guarded map —
// incrementing a counter is nanoseconds, so /gate/post-write latency stays flat.
type ckCounters struct {
	mu     sync.Mutex
	writes map[string]int       // agentID -> cumulative write count since start
	last   map[string]int       // agentID -> write count at last checkpoint
	lastAt map[string]time.Time // agentID -> time of last checkpoint (zero = never)
	busy   sync.Map             // agentID -> struct{} checkpoint-in-progress flag
}

func newCkCounters() *ckCounters {
	return &ckCounters{
		writes: make(map[string]int),
		last:   make(map[string]int),
		lastAt: make(map[string]time.Time),
	}
}

// init seeds an agent's counters at session start so the idle clock begins
// ticking from registration, not from epoch zero.
func (c *ckCounters) init(id string, startedAt time.Time) {
	c.mu.Lock()
	if _, ok := c.lastAt[id]; !ok {
		c.lastAt[id] = startedAt
	}
	c.mu.Unlock()
}

// incWrites bumps the write counter and returns the new value.
func (c *ckCounters) incWrites(id string) int {
	c.mu.Lock()
	c.writes[id]++
	n := c.writes[id]
	c.mu.Unlock()
	return n
}

// peekWrites returns the current write count without mutating it. Used by the
// manual checkpoint path so a forced snapshot is NOT counted as a "write".
func (c *ckCounters) peekWrites(id string) int {
	c.mu.Lock()
	n := c.writes[id]
	c.mu.Unlock()
	return n
}

// snapshot returns the per-agent counts needed by the runner's due check, plus
// whether the agent is known at all (started). The runner reads these then runs
// the (slow) git checkpoint OUTSIDE this lock.
func (c *ckCounters) snapshot(id string) (writes, last int, lastAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes[id], c.last[id], c.lastAt[id]
}

// ErrCheckpointBusy is returned when a manual checkpoint is requested for an
// agent whose worktree is already being snapshotted (by the runner or another
// manual call). The caller should retry shortly.
var ErrCheckpointBusy = errors.New("checkpoint already in progress for this agent")

// mark records that a checkpoint at the agent's current write count just
// succeeded; re-reads writes under the lock so a write that landed during the
// checkpoint is accounted for (last == writes, not the stale pre-snapshot count).
func (c *ckCounters) mark(id string, now time.Time) {
	c.mu.Lock()
	c.last[id] = c.writes[id]
	c.lastAt[id] = now
	c.mu.Unlock()
}

// StartCheckpointRunner periodically snapshots each isolated agent's worktree to
// its orphan ref. A snapshot is due when the agent has written at least once
// since the last checkpoint AND either accumulated CheckpointEvery writes OR
// been idle for CheckpointIdle. Stops when ctx is cancelled.
func (c *Coordinator) StartCheckpointRunner(ctx context.Context) {
	if c.cfg.Git == nil {
		return // no isolation configured
	}
	go func() {
		t := time.NewTicker(c.cfg.CheckpointTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.checkpointOnce(time.Now())
			}
		}
	}()
}

func (c *Coordinator) checkpointOnce(now time.Time) {
	every := c.cfg.CheckpointEvery
	idle := c.cfg.CheckpointIdle
	for _, a := range c.agents.List() {
		if a.Worktree == "" {
			continue // not isolated (legacy path or pre-worktree agent)
		}
		w, last, lastAt := c.ckpt.snapshot(a.ID)
		if w <= last {
			continue // nothing written since the last snapshot
		}
		// Idle clock starts at session start if we have never checkpointed.
		since := lastAt
		if since.IsZero() {
			since = a.StartedAt
		}
		due := (w-last) >= every || now.Sub(since) >= idle
		if !due {
			continue
		}
		// Serialize against concurrent CheckpointNow / other ticks for THIS
		// agent: two `git -C <worktree>` processes would race on index.lock.
		if _, loaded := c.ckpt.busy.LoadOrStore(a.ID, struct{}{}); loaded {
			continue // a checkpoint for this agent is already in flight; retry next tick
		}
		ref, err := c.cfg.Git.Checkpoint(a.Worktree, a.ID, w)
		c.ckpt.busy.Delete(a.ID)
		if err != nil {
			log.Printf("checkpoint agent=%s: %v", a.ID, err)
			continue
		}
		c.ckpt.mark(a.ID, now)
		c.bus.emit(BusEvent{
			TS:      now.UnixNano(),
			Type:    EvCheckpoint,
			AgentID: a.ID,
			Vendor:  a.Vendor,
			Path:    ref,
			Detail:  "snapshot",
		})
	}
}

// CheckpointNow forces an immediate snapshot of an agent's worktree, ignoring
// the write-count and idle thresholds. Returns the orphan ref name, or
// ErrCheckpointBusy if a snapshot is already in progress for that agent.
func (c *Coordinator) CheckpointNow(agentID string) (string, error) {
	if c.cfg.Git == nil {
		return "", errNoGitManager
	}
	a, ok := c.agents.Get(agentID)
	if !ok || a.Worktree == "" {
		return "", errNoWorktree
	}
	if _, loaded := c.ckpt.busy.LoadOrStore(agentID, struct{}{}); loaded {
		return "", ErrCheckpointBusy
	}
	defer c.ckpt.busy.Delete(agentID)
	// Use peekWrites (not incWrites) so a forced snapshot is not miscounted as
	// a write — that would nudge the runner into an extra snapshot next tick.
	ref, err := c.cfg.Git.Checkpoint(a.Worktree, agentID, c.ckpt.peekWrites(agentID))
	if err != nil {
		return "", err
	}
	c.ckpt.mark(agentID, time.Now())
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvCheckpoint,
		AgentID: agentID,
		Vendor:  a.Vendor,
		Path:    ref,
		Detail:  "manual",
	})
	return ref, nil
}
