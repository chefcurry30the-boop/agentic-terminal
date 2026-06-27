package coordinator

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buildwright/agentic-terminal/internal/git"
	"github.com/buildwright/agentic-terminal/internal/store"
)

// makeTempRepo creates a git repo on `main` with one commit and returns its
// (symlink-resolved) path. Mirrors the helper in internal/git but kept local so
// this white-box coordinator test stays self-contained.
func makeTempRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	dir := t.TempDir()
	env := []string{
		"GIT_AUTHOR_NAME=agentic", "GIT_AUTHOR_EMAIL=agentic@local",
		"GIT_COMMITTER_NAME=agentic", "GIT_COMMITTER_EMAIL=agentic@local",
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("-c", "init.defaultBranch=main", "init")
	run("config", "user.name", "agentic")
	run("config", "user.email", "agentic@local")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# repo\n"), 0o644); err != nil {
		t.Fatalf("write readme: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return dir
}

// newCoordWithRepo builds a coordinator backed by a temp SQLite + bus and a git
// manager over a fresh temp repo, with a fast checkpoint runner for testing.
func newCoordWithRepo(t *testing.T) (*Coordinator, *git.Manager, func()) {
	t.Helper()
	repo := makeTempRepo(t)
	mgr, err := git.Open(repo, "")
	if err != nil {
		t.Fatalf("git.Open: %v", err)
	}
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "coord.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	bus, err := OpenBus(filepath.Join(dir, "bus.jsonl"))
	if err != nil {
		t.Fatalf("OpenBus: %v", err)
	}
	cfg := Config{
		LeaseTTL: 5 * time.Minute,
		Git:      mgr,
		// Tight thresholds so the test resolves in well under a second.
		CheckpointEvery: 5,
		CheckpointIdle:  20 * time.Second, // never the trigger here; N drives it
		CheckpointTick:  50 * time.Millisecond,
	}
	c := New(store.New(db), bus, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	c.StartCheckpointRunner(ctx)
	return c, mgr, func() {
		cancel()
		c.Close()
		_ = db.Close()
	}
}

// pollCheckpoint waits until git show-ref reports the agent's orphan ref, or
// fails the test after timeout.
func pollCheckpoint(t *testing.T, mgr *git.Manager, agentID string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sha, ok, _ := mgr.HasCheckpoint(agentID); ok {
			return sha
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("orphan ref for %s never appeared", agentID)
	return ""
}

// TestStartSession_TwoIsolatedWorktrees is the M4 done-when (part 1): two
// sessions started via the coordinator get physically separate worktrees on
// their own branches, and the shared SCRATCHPAD records both.
func TestStartSession_TwoIsolatedWorktrees(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()

	a, err := c.StartSession("claude", "s-a", "build auth")
	if err != nil {
		t.Fatalf("StartSession A: %v", err)
	}
	b, err := c.StartSession("opencode", "s-b", "build billing")
	if err != nil {
		t.Fatalf("StartSession B: %v", err)
	}

	if a.Worktree == "" || b.Worktree == "" {
		t.Fatalf("worktrees should be set: A=%q B=%q", a.Worktree, b.Worktree)
	}
	if a.Worktree == b.Worktree {
		t.Fatal("two agents must get distinct worktrees")
	}
	if a.Branch != "agent/"+a.ID || b.Branch != "agent/"+b.ID {
		t.Fatalf("branches: A=%q B=%q", a.Branch, b.Branch)
	}
	// Both worktrees exist on disk and are registered with git.
	for _, wt := range []string{a.Worktree, b.Worktree} {
		if fi, err := os.Stat(wt); err != nil || !fi.IsDir() {
			t.Fatalf("worktree %q missing: %v", wt, err)
		}
	}
	out, err := exec.Command("git", "-C", mgr.Root(), "worktree", "list").Output()
	if err != nil {
		t.Fatalf("worktree list: %v", err)
	}
	if !strings.Contains(string(out), a.Worktree) || !strings.Contains(string(out), b.Worktree) {
		t.Fatalf("worktree list missing an entry:\n%s", out)
	}
	// SCRATCHPAD records both sessions.
	body, err := os.ReadFile(mgr.ScratchpadPath())
	if err != nil {
		t.Fatalf("read scratchpad: %v", err)
	}
	if !strings.Contains(string(body), "build auth") || !strings.Contains(string(body), "build billing") {
		t.Fatalf("scratchpad missing entries:\n%s", body)
	}
}

// TestCheckpointRunner_FiveWritesCreatesOrphanRef is the M4 done-when (part 2):
// after 5 post-writes per agent, the checkpoint runner creates an orphan ref for
// each (visible via git show-ref) containing the agent's edits.
func TestCheckpointRunner_FiveWritesCreatesOrphanRef(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()

	a, _ := c.StartSession("claude", "s-a", "build auth")
	b, _ := c.StartSession("opencode", "s-b", "build billing")

	// Simulate the adapter flow per write: claim the path, write the file into
	// the worktree, then post-write (which bumps the checkpoint counter).
	doWrites := func(agentID, worktree, prefix string, n int) {
		for i := 1; i <= n; i++ {
			rel := prefix + "/" + "file" + itoa(i) + ".go"
			full := filepath.Join(worktree, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(full, []byte("package x // "+prefix+"\n"), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, _, err := c.Claim(agentID, rel); err != nil {
				t.Fatalf("claim %s: %v", rel, err)
			}
			if err := c.PostWrite(agentID, rel); err != nil {
				t.Fatalf("post-write %s: %v", rel, err)
			}
		}
	}
	doWrites(a.ID, a.Worktree, "src/auth", 5)
	doWrites(b.ID, b.Worktree, "src/bill", 5)

	shaA := pollCheckpoint(t, mgr, a.ID)
	shaB := pollCheckpoint(t, mgr, b.ID)
	if shaA == shaB {
		t.Fatal("two agents' checkpoint refs must differ")
	}

	// Each orphan ref snapshot must contain that agent's 5 files (and not the
	// other agent's — the worktrees are isolated).
	for i := 1; i <= 5; i++ {
		f := "src/auth/file" + itoa(i) + ".go"
		if _, err := exec.Command("git", "-C", mgr.Root(), "show", shaA+":"+f).Output(); err != nil {
			t.Fatalf("A's snapshot missing %s: %v", f, err)
		}
		if _, err := exec.Command("git", "-C", mgr.Root(), "show", shaB+":"+f).Output(); err == nil {
			t.Fatalf("B's snapshot should NOT contain A's file %s", f)
		}
	}
	for i := 1; i <= 5; i++ {
		f := "src/bill/file" + itoa(i) + ".go"
		if _, err := exec.Command("git", "-C", mgr.Root(), "show", shaB+":"+f).Output(); err != nil {
			t.Fatalf("B's snapshot missing %s: %v", f, err)
		}
	}
}

// TestCheckpointNow_ManualSnapshot confirms the explicit checkpoint path
// (CheckpointNow / MCP checkpoint tool) snapshots immediately, before the
// every-N threshold is reached.
func TestCheckpointNow_ManualSnapshot(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()

	a, _ := c.StartSession("claude", "s-a", "build auth")
	// One write only — well under the every-5 threshold.
	if err := os.MkdirAll(filepath.Join(a.Worktree, "src"), 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	if err := os.WriteFile(filepath.Join(a.Worktree, "src/once.go"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	c.Claim(a.ID, "src/once.go")
	c.PostWrite(a.ID, "src/once.go")

	ref, err := c.CheckpointNow(a.ID)
	if err != nil {
		t.Fatalf("CheckpointNow: %v", err)
	}
	if ref != "refs/agent-checkpoints/"+a.ID {
		t.Fatalf("ref = %q", ref)
	}
	sha, ok, _ := mgr.HasCheckpoint(a.ID)
	if !ok {
		t.Fatal("manual checkpoint should produce a ref immediately")
	}
	if _, err := exec.Command("git", "-C", mgr.Root(), "show", sha+":src/once.go").Output(); err != nil {
		t.Fatalf("manual snapshot missing src/once.go: %v", err)
	}
}

// TestStartSession_NoGitIsolation_RollsBack verifies that when git isolation is
// disabled (nil Git), StartSession behaves as the legacy RegisterAgent: no
// worktree, agent still usable for leases.
func TestStartSession_NoGitIsolation(t *testing.T) {
	dir := t.TempDir()
	db, _ := store.Open(filepath.Join(dir, "coord.db"))
	bus, _ := OpenBus(filepath.Join(dir, "bus.jsonl"))
	c := New(store.New(db), bus, Config{LeaseTTL: 5 * time.Minute}) // Git == nil
	defer func() { c.Close(); _ = db.Close() }()

	a, err := c.StartSession("claude", "s", "legacy")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if a.Worktree != "" || a.Branch != "" {
		t.Fatalf("no-isolation agent should have empty worktree/branch: %+v", a)
	}
	// Still usable for gating.
	if d, _, err := c.Claim(a.ID, "src/x.go"); err != nil || d != GateAllow {
		t.Fatalf("legacy claim: d=%q err=%v", d, err)
	}
}

// itoa local strconv-style helper (kept here to avoid pulling strconv just for
// these integration tests).
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}
