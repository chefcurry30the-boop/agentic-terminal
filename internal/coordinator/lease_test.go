package coordinator

import (
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buildwright/agentic-terminal/internal/store"
)

func TestAcquireOrDeny(t *testing.T) {
	tab := newLeaseTable()
	ttl := 5 * time.Minute

	// Free path -> claim + allow, isNew=true.
	d, holder, _, isNew := tab.AcquireOrDeny("src/auth/login.ts", "agentA", ttl)
	if d != GateAllow || holder != "" || !isNew {
		t.Fatalf("free path: got %q holder=%q isNew=%v, want allow/new", d, holder, isNew)
	}

	// Same agent, same path -> allow, isNew=false (refresh).
	d, holder, _, isNew = tab.AcquireOrDeny("src/auth/login.ts", "agentA", ttl)
	if d != GateAllow || holder != "" || isNew {
		t.Fatalf("same agent: got %q holder=%q isNew=%v, want allow/refresh", d, holder, isNew)
	}

	// Different agent, same path -> deny, holder is agentA.
	d, holder, _, _ = tab.AcquireOrDeny("src/auth/login.ts", "agentB", ttl)
	if d != GateDeny || holder != "agentA" {
		t.Fatalf("conflicting agent: got %q holder=%q, want deny/agentA", d, holder)
	}

	// Different path -> allow (independent claim).
	d, _, _, _ = tab.AcquireOrDeny("src/bill/invoice.ts", "agentB", ttl)
	if d != GateAllow {
		t.Fatalf("independent path: got %q, want allow", d)
	}

	// Release by the wrong agent does not drop the lease.
	if tab.Release("src/auth/login.ts", "agentB") {
		t.Fatal("release by non-holder should fail")
	}
	// Release by the holder drops it; next agent may claim.
	if !tab.Release("src/auth/login.ts", "agentA") {
		t.Fatal("release by holder should succeed")
	}
	d, _, _, _ = tab.AcquireOrDeny("src/auth/login.ts", "agentB", ttl)
	if d != GateAllow {
		t.Fatalf("after release: got %q, want allow", d)
	}
}

func TestReleaseAgentDropsAllLeases(t *testing.T) {
	tab := newLeaseTable()
	tab.AcquireOrDeny("a.go", "agentA", 5*time.Minute)
	tab.AcquireOrDeny("b.go", "agentA", 5*time.Minute)
	tab.AcquireOrDeny("c.go", "agentB", 5*time.Minute)

	if n := tab.ReleaseAgent("agentA"); n != 2 {
		t.Fatalf("ReleaseAgent(agentA) = %d, want 2", n)
	}
	// agentB's lease untouched.
	d, _, _, _ := tab.AcquireOrDeny("c.go", "agentA", 5*time.Minute)
	if d != GateDeny {
		t.Fatalf("agentB lease should still block agentA, got %q", d)
	}
}

func TestExpiredLeaseReclaimed(t *testing.T) {
	tab := newLeaseTable()
	tab.AcquireOrDeny("x.go", "agentA", 1*time.Millisecond)
	time.Sleep(5 * time.Millisecond)

	// Sweep should remove the expired lease.
	if n := tab.Sweep(time.Now()); n != 1 {
		t.Fatalf("Sweep = %d, want 1", n)
	}
	// Now a different agent can claim it.
	d, _, _, _ := tab.AcquireOrDeny("x.go", "agentB", 5*time.Minute)
	if d != GateAllow {
		t.Fatalf("expired lease should be reclaimable, got %q", d)
	}
}

func TestRefreshReturnsLease(t *testing.T) {
	tab := newLeaseTable()
	tab.AcquireOrDeny("y.go", "agentA", 1*time.Millisecond)

	l := tab.Refresh("y.go", "agentA", 5*time.Minute)
	if l == nil {
		t.Fatal("Refresh by holder should return the lease")
	}
	// Wrong owner -> nil.
	if tab.Refresh("y.go", "agentB", 5*time.Minute) != nil {
		t.Fatal("Refresh by non-holder should return nil")
	}
	// The returned lease is the in-memory one, now warm.
	time.Sleep(5 * time.Millisecond)
	if n := tab.Sweep(time.Now()); n != 0 {
		t.Fatalf("refreshed lease should not be swept, got %d", n)
	}
}

// TestWaitersRecordedOnDeny checks the pause-on-conflict observability: a denied
// agent appears in the path's waiter set, and clears when the path is freed.
func TestWaitersRecordedOnDeny(t *testing.T) {
	tab := newLeaseTable()
	tab.AcquireOrDeny("w.go", "agentA", 5*time.Minute)

	tab.AcquireOrDeny("w.go", "agentB", 5*time.Minute) // deny
	tab.AcquireOrDeny("w.go", "agentC", 5*time.Minute) // deny

	w := tab.Waiters()
	if got := len(w["w.go"]); got != 2 {
		t.Fatalf("want 2 waiters on w.go, got %d (%v)", got, w)
	}

	// Holder releases -> waiters cleared (path no longer blocked).
	tab.Release("w.go", "agentA")
	if _, still := tab.Waiters()["w.go"]; still {
		t.Fatalf("waiters should clear when path is freed, got %v", tab.Waiters())
	}
}

// TestAcquireOrDenyConcurrentSamePath is the core race-safety check: N agents
// race to claim the same path. Exactly one must win (Allow) and every other
// caller must be denied with the same holder id. Run with `go test -race`.
func TestAcquireOrDenyConcurrentSamePath(t *testing.T) {
	tab := newLeaseTable()
	const N = 100
	var wg sync.WaitGroup
	var mu sync.Mutex
	holders := map[string]int{}
	var allows int64

	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			agent := fmt.Sprintf("g%d", i)
			d, h, _, _ := tab.AcquireOrDeny("same.go", agent, 5*time.Minute)
			if d == GateAllow {
				atomic.AddInt64(&allows, 1)
			} else if d == GateDeny {
				mu.Lock()
				holders[h]++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	if allows != 1 {
		t.Fatalf("allows=%d, want exactly 1 winner", allows)
	}
	if got := len(holders); got != 1 {
		t.Fatalf("expected a single holder across all denies, got %d distinct: %v", got, holders)
	}
	for h, n := range holders {
		if n != N-1 {
			t.Fatalf("holder %s deny count=%d, want %d", h, n, N-1)
		}
	}
}

func TestReleaseRejectsEmptyAndWrongOwner(t *testing.T) {
	tab := newLeaseTable()
	tab.AcquireOrDeny("z.go", "agentA", 5*time.Minute)

	// Empty agent id must NOT force-release another agent's lock.
	if tab.Release("z.go", "") {
		t.Fatal("empty agent_id should not force-release")
	}
	// Wrong owner must not release.
	if tab.Release("z.go", "agentB") {
		t.Fatal("wrong owner should not release")
	}
	// Holder still blocks a third agent.
	if d, _, _, _ := tab.AcquireOrDeny("z.go", "agentC", 5*time.Minute); d != GateDeny {
		t.Fatalf("lease should still be held by agentA, got %q", d)
	}
	// Holder releases successfully.
	if !tab.Release("z.go", "agentA") {
		t.Fatal("holder release should succeed")
	}
}

// TestPersistSnapshotNoRace exercises the H1 fix: concurrent same-agent
// AcquireOrDeny + Refresh return snapshots that are read off-lock by
// leaseToRow (the persist path). With the snapshot-copy fix this is race-free;
// returning a live *Lease pointer here would trip the -race detector.
func TestPersistSnapshotNoRace(t *testing.T) {
	tab := newLeaseTable()
	tab.AcquireOrDeny("race.go", "agentA", 5*time.Minute)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 300; j++ {
				_, _, l, _ := tab.AcquireOrDeny("race.go", "agentA", 5*time.Minute)
				if l != nil {
					_ = leaseToRow(l) // reads LastWrite/ExpiresAt off-lock
				}
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 300; j++ {
				if l := tab.Refresh("race.go", "agentA", 5*time.Minute); l != nil {
					_ = leaseToRow(l)
				}
			}
		}()
	}
	wg.Wait()
}

// "crash" (close db+bus), reopen, and confirm the lease + agent are restored
// and the restored lease still blocks a different agent.
func TestCrashReloadRestoresLeases(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "coord.db")
	busPath := filepath.Join(dir, "bus.jsonl")

	// First lifecycle: register + claim + persist.
	db1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	bus1, err := OpenBus(busPath)
	if err != nil {
		t.Fatalf("open bus1: %v", err)
	}
	c1 := New(store.New(db1), bus1, Config{LeaseTTL: 5 * time.Minute})
	a := c1.agents.Register("claude", "s-a", "build auth")
	c1.persistAgent(a)
	_, _, l, isNew := c1.leases.AcquireOrDeny("src/auth/login.ts", a.ID, 5*time.Minute)
	if !isNew {
		t.Fatal("want new claim")
	}
	c1.persistLease(l)
	bus1.Close()
	db1.Close()

	// Second lifecycle: reopen -> state must reload from SQLite.
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db2: %v", err)
	}
	bus2, err := OpenBus(busPath)
	if err != nil {
		t.Fatalf("open bus2: %v", err)
	}
	c2 := New(store.New(db2), bus2, Config{LeaseTTL: 5 * time.Minute})

	leases := c2.leases.Snapshot()
	if len(leases) != 1 {
		t.Fatalf("want 1 restored lease, got %d", len(leases))
	}
	if leases[0].AgentID != a.ID || leases[0].Path != "src/auth/login.ts" {
		t.Fatalf("restored lease mismatch: %+v", leases[0])
	}
	agents := c2.agents.List()
	if len(agents) != 1 || agents[0].ID != a.ID {
		t.Fatalf("want 1 restored agent %s, got %+v", a.ID, agents)
	}
	// Restored lease must still enforce: a different agent is denied.
	d, holder, _, _ := c2.leases.AcquireOrDeny("src/auth/login.ts", "agent_other", 5*time.Minute)
	if d != GateDeny || holder != a.ID {
		t.Fatalf("restored lease should block new agent, got %q holder=%q", d, holder)
	}
	bus2.Close()
	db2.Close()
}

// TestReloadDropsAlreadyExpiredLease: a lease that expired while the
// coordinator was down is dropped from the DB on reload, not restored.
func TestReloadDropsAlreadyExpiredLease(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "coord.db")
	busPath := filepath.Join(dir, "bus.jsonl")

	db1, _ := store.Open(dbPath)
	bus1, _ := OpenBus(busPath)
	c1 := New(store.New(db1), bus1, Config{LeaseTTL: 5 * time.Minute})
	a := c1.agents.Register("opencode", "s-b", "bill")
	c1.persistAgent(a)
	_, _, l, _ := c1.leases.AcquireOrDeny("src/bill/invoice.ts", a.ID, 5*time.Millisecond)
	c1.persistLease(l)
	bus1.Close()
	db1.Close()

	time.Sleep(20 * time.Millisecond) // let it expire while "down"

	db2, _ := store.Open(dbPath)
	bus2, _ := OpenBus(busPath)
	c2 := New(store.New(db2), bus2, Config{LeaseTTL: 5 * time.Minute})
	if got := len(c2.leases.Snapshot()); got != 0 {
		t.Fatalf("expired-while-down lease should not be restored, got %d", got)
	}
	bus2.Close()
	db2.Close()
}
