package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// gitBin ensures the test environment actually has git; otherwise the suite is
// meaningless. Skipped (not failed) when absent.
func gitBin(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
}

// makeRepo initializes a temp git repo on `main` with one initial commit and
// returns its path. Commits use a synthetic identity so it works in CI without
// global git config.
func makeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitEnv := []string{
		"GIT_AUTHOR_NAME=agentic", "GIT_AUTHOR_EMAIL=agentic@local",
		"GIT_COMMITTER_NAME=agentic", "GIT_COMMITTER_EMAIL=agentic@local",
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), gitEnv...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	// Avoid touching the user's real ~/.gitconfig (e.g. init.defaultBranch).
	run("-c", "init.defaultBranch=main", "init")
	run("config", "user.name", "agentic")
	run("config", "user.email", "agentic@local")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# repo\n"), 0o644); err != nil {
		t.Fatalf("write readme: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")

	// Resolve symlinks so the path matches `git rev-parse --show-toplevel`
	// (macOS returns /private/var/... for /var/folders/...).
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return dir
}

// TestOpen_DetectsTrunk confirms Open resolves main as the trunk from a plain
// `git init` repo, and rejects a non-repo with ErrNotARepo.
func TestOpen_DetectsTrunk(t *testing.T) {
	gitBin(t)
	dir := makeRepo(t)
	m, err := Open(dir, "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if m.Trunk() != "main" {
		t.Fatalf("trunk = %q, want main", m.Trunk())
	}
	if m.Root() != dir {
		t.Fatalf("root = %q, want %q", m.Root(), dir)
	}

	// Non-repo temp dir -> ErrNotARepo.
	other := t.TempDir()
	if _, err := Open(other, ""); err != ErrNotARepo {
		t.Fatalf("Open(non-repo) err = %v, want ErrNotARepo", err)
	}
}

// TestAddWorktree_TwoSessions_Isolated is the M4 isolation core: two agents get
// physically separate worktrees on their own branches; a write in one cannot
// affect the other's working tree.
func TestAddWorktree_TwoSessions_Isolated(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	wtA, brA, err := m.AddWorktree("agent_aaaaaaaaaa", "")
	if err != nil {
		t.Fatalf("AddWorktree A: %v", err)
	}
	wtB, brB, err := m.AddWorktree("agent_bbbbbbbbbb", "")
	if err != nil {
		t.Fatalf("AddWorktree B: %v", err)
	}
	if wtA == wtB {
		t.Fatal("worktree paths must differ per agent")
	}
	if brA != "agent/agent_aaaaaaaaaa" || brB != "agent/agent_bbbbbbbbbb" {
		t.Fatalf("branches = %q / %q", brA, brB)
	}

	// A writes a file; B must NOT see it (physically separate trees).
	if err := os.WriteFile(filepath.Join(wtA, "only_a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatalf("write in A: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wtB, "only_a.txt")); !os.IsNotExist(err) {
		t.Fatalf("B's worktree saw A's file: %v", err)
	}

	// Both worktrees must be registered with git.
	out, err := exec.Command("git", "-C", m.Root(), "worktree", "list").Output()
	if err != nil {
		t.Fatalf("worktree list: %v", err)
	}
	if !strings.Contains(string(out), wtA) || !strings.Contains(string(out), wtB) {
		t.Fatalf("worktree list missing an entry:\n%s", out)
	}
}

// TestCheckpoint_AfterFiveWrites_CreatesOrphanRef is the M4 done-when: after 5
// writes, an orphan ref refs/agent-checkpoints/<id> exists (visible via
// show-ref) pointing at a snapshot that contains the agent's edits.
func TestCheckpoint_AfterFiveWrites_CreatesOrphanRef(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const id = "agent_cccccccccccc"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}

	// Five "writes" — one new file per write, simulating the adapter's post-write
	// hook firing five times before a checkpoint.
	for i := 1; i <= 5; i++ {
		name := filepath.Join(wt, "write_"+itoa(i)+".txt")
		if err := os.WriteFile(name, []byte("contents "+itoa(i)), 0o644); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	ref, err := m.Checkpoint(wt, id, 5)
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if ref != "refs/agent-checkpoints/"+id {
		t.Fatalf("ref name = %q", ref)
	}

	// The orphan ref is visible via git show-ref.
	sha, ok, err := m.HasCheckpoint(id)
	if err != nil {
		t.Fatalf("HasCheckpoint: %v", err)
	}
	if !ok {
		t.Fatal("orphan ref not found after checkpoint")
	}

	// The snapshot commit must contain all five writes (the ref tree, not the
	// branch tip — branch tip stays at base because of reset --soft).
	for i := 1; i <= 5; i++ {
		f := "write_" + itoa(i) + ".txt"
		out, err := exec.Command("git", "-C", m.Root(), "show", sha+":"+f).Output()
		if err != nil {
			t.Fatalf("git show %s: %v", f, err)
		}
		if strings.TrimSpace(string(out)) != "contents "+itoa(i) {
			t.Fatalf("snapshot %s content = %q", f, out)
		}
	}

	// The branch tip is unchanged from trunk (the snapshot lives only on the
	// orphan ref; the agent keeps working). Verify agent branch == trunk HEAD.
	branchTip, err := exec.Command("git", "-C", m.Root(), "rev-parse", "agent/"+id).Output()
	if err != nil {
		t.Fatalf("rev-parse agent branch: %v", err)
	}
	trunkTip, err := exec.Command("git", "-C", m.Root(), "rev-parse", "main").Output()
	if err != nil {
		t.Fatalf("rev-parse main: %v", err)
	}
	if strings.TrimSpace(string(branchTip)) != strings.TrimSpace(string(trunkTip)) {
		t.Fatalf("branch tip should equal trunk (reset --mixed); got %s vs %s",
			strings.TrimSpace(string(branchTip)), strings.TrimSpace(string(trunkTip)))
	}

	// M1 fix: the index must be clean after a checkpoint (nothing staged),
	// so the agent's observable git state is unchanged — a stray `git commit`
	// must NOT accidentally capture the snapshot.
	if err := exec.Command("git", "-C", wt, "diff", "--cached", "--quiet").Run(); err != nil {
		out, _ := exec.Command("git", "-C", wt, "status", "--porcelain").Output()
		t.Fatalf("index should be clean after checkpoint (nothing staged): %v\n%s", err, out)
	}
}

// TestCheckpoint_CleanTree_PinsHead verifies that checkpointing a worktree
// with no pending changes pins the orphan ref to the current HEAD rather than
// erroring on "nothing to commit".
func TestCheckpoint_CleanTree_PinsHead(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const id = "agent_dddddddddddd"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	// No writes — worktree is clean (matches base).
	if _, err := m.Checkpoint(wt, id, 0); err != nil {
		t.Fatalf("Checkpoint on clean tree: %v", err)
	}
	sha, ok, _ := m.HasCheckpoint(id)
	if !ok {
		t.Fatal("clean-tree checkpoint should pin the ref to HEAD")
	}
	head, err := exec.Command("git", "-C", wt, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	if strings.TrimSpace(string(sha)) != strings.TrimSpace(string(head)) {
		t.Fatalf("clean checkpoint ref = %s, HEAD = %s", strings.TrimSpace(sha), strings.TrimSpace(string(head)))
	}
}

// TestCheckpoint_AdvancesOnMoreWrites confirms successive checkpoints advance
// the orphan ref and that the latest snapshot holds the newest state.
func TestCheckpoint_AdvancesOnMoreWrites(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const id = "agent_eeeeeeeeeeee"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}

	os.WriteFile(filepath.Join(wt, "a.txt"), []byte("1"), 0o644)
	m.Checkpoint(wt, id, 1)
	sha1, _, _ := m.HasCheckpoint(id)

	os.WriteFile(filepath.Join(wt, "b.txt"), []byte("2"), 0o644)
	m.Checkpoint(wt, id, 2)
	sha2, _, _ := m.HasCheckpoint(id)

	if sha1 == sha2 {
		t.Fatal("checkpoint ref must advance when new writes land")
	}
	// Latest snapshot has BOTH files.
	for _, f := range []string{"a.txt", "b.txt"} {
		if _, err := exec.Command("git", "-C", m.Root(), "show", sha2+":"+f).Output(); err != nil {
			t.Fatalf("latest snapshot missing %s: %v", f, err)
		}
	}
}

// TestAppendScratchpad_AppendsSession verifies the shared intent doc records a
// per-session entry and accumulates across sessions.
func TestAppendScratchpad_AppendsSession(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := m.AppendScratchpad("agent_aaaaaaaaaa", "claude", "build auth",
		"agent/agent_aaaaaaaaaa", filepath.Join(m.Root(), ".agentic", "worktrees", "agent_aaaaaaaaaa")); err != nil {
		t.Fatalf("Append #1: %v", err)
	}
	if err := m.AppendScratchpad("agent_bbbbbbbbbb", "opencode", "build billing",
		"agent/agent_bbbbbbbbbb", filepath.Join(m.Root(), ".agentic", "worktrees", "agent_bbbbbbbbbb")); err != nil {
		t.Fatalf("Append #2: %v", err)
	}
	body, err := os.ReadFile(m.ScratchpadPath())
	if err != nil {
		t.Fatalf("read scratchpad: %v", err)
	}
	if !strings.Contains(string(body), "build auth") || !strings.Contains(string(body), "build billing") {
		t.Fatalf("scratchpad missing entries:\n%s", body)
	}
}

// TestRemoveWorktree_CleansUp removes a worktree and its branch; calling again
// is a no-op (not an error) thanks to the not-found tolerance.
func TestRemoveWorktree_CleansUp(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const id = "agent_ffffffffffff"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	if err := m.RemoveWorktree(id); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree dir should be gone: %v", err)
	}
	// Idempotent: removing again must not error.
	if err := m.RemoveWorktree(id); err != nil {
		t.Fatalf("RemoveWorktree (again): %v", err)
	}
}

// TestOpen_InvalidAgentID_Rejected ensures a malformed agent id never reaches
// git as an argument or a filesystem path (defense-in-depth).
func TestOpen_InvalidAgentID_Rejected(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	bad := []string{"", "../etc", "a/b", "a b", "x;y", strings.Repeat("a", 65)}
	for _, id := range bad {
		if _, _, err := m.AddWorktree(id, ""); err == nil {
			t.Errorf("AddWorktree(%q) should reject, got nil", id)
		}
		if _, err := m.Checkpoint("ignored", id, 1); err == nil {
			t.Errorf("Checkpoint(%q) should reject, got nil", id)
		}
		if _, _, err := m.HasCheckpoint(id); err == nil {
			t.Errorf("HasCheckpoint(%q) should reject, got nil", id)
		}
	}
}

// itoa is a tiny strconv.Itoa to keep this test file free of an import that
// would otherwise be used only here.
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
	if b == nil {
		return "0"
	}
	_ = runtime.GOOS
	return string(b)
}
