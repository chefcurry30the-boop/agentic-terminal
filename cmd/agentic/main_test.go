package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// makeRepoWithWorktree creates a git repo on main + a worktree at
// <repo>/.agentic/worktrees/<agentID> on branch agent/<agentID>, returns the
// repo toplevel. Used to exercise removeWorktreeBestEffort without a live
// coordinator.
func makeRepoWithWorktree(t *testing.T, agentID string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	dir := t.TempDir()
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=agentic", "GIT_AUTHOR_EMAIL=agentic@local",
		"GIT_COMMITTER_NAME=agentic", "GIT_COMMITTER_EMAIL=agentic@local",
	)
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = env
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
	wt := filepath.Join(dir, ".agentic", "worktrees", agentID)
	run("worktree", "add", wt, "-b", "agent/"+agentID, "main")
	return dir
}

// TestRemoveWorktreeBestEffort_RemovesWorktree is the M1 regression: the helper
// that cleanupFailedSession calls must actually remove the worktree dir + its
// branch. Without this, a failed `agentic add` would leak a worktree + branch
// every time.
func TestRemoveWorktreeBestEffort_RemovesWorktree(t *testing.T) {
	const agentID = "agent_leak0001"
	repo := makeRepoWithWorktree(t, agentID)
	wt := filepath.Join(repo, ".agentic", "worktrees", agentID)
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree not present before removal: %v", err)
	}

	removeWorktreeBestEffort(repo, agentID)

	if _, err := os.Stat(wt); err == nil {
		t.Fatalf("worktree dir still present after removal: %s", wt)
	}
	// The agent/<id> branch must also be gone.
	out, err := exec.Command("git", "-C", repo, "branch", "--list", "agent/"+agentID).Output()
	if err != nil {
		t.Fatalf("git branch --list: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("branch agent/%s still exists:\n%s", agentID, out)
	}
}

// TestRemoveWorktreeBestEffort_IdempotentOnMissing confirms the helper does not
// error when the worktree is already gone (the rmCmd + cleanupFailedSession
// paths may call it on an already-removed agent).
func TestRemoveWorktreeBestEffort_IdempotentOnMissing(t *testing.T) {
	const agentID = "agent_leak0002"
	repo := makeRepoWithWorktree(t, agentID)
	wt := filepath.Join(repo, ".agentic", "worktrees", agentID)
	removeWorktreeBestEffort(repo, agentID) // first removal
	if _, err := os.Stat(wt); err == nil {
		t.Fatalf("worktree still present: %s", wt)
	}
	// Second call must be a no-op, not a failure.
	removeWorktreeBestEffort(repo, agentID)
}

// TestExtractAddrFlag_AfterPositionals is the S4 regression: --addr must work in
// any position, including after the task title, because Go's flag package stops
// at the first positional and would otherwise swallow --addr into the title.
func TestExtractAddrFlag_AfterPositionals(t *testing.T) {
	def := "127.0.0.1:7777"
	got, rest := extractAddrFlag(def, []string{"claude", "do a thing", "--addr", "127.0.0.1:9999"})
	if got != "127.0.0.1:9999" {
		t.Fatalf("addr = %q, want 127.0.0.1:9999", got)
	}
	if len(rest) != 2 || rest[0] != "claude" || rest[1] != "do a thing" {
		t.Fatalf("rest = %v, want [claude \"do a thing\"]", rest)
	}

	// --addr=value form anywhere in the list.
	got, rest = extractAddrFlag(def, []string{"claude", "--addr=127.0.0.1:5555", "task"})
	if got != "127.0.0.1:5555" {
		t.Fatalf("addr = %q, want 127.0.0.1:5555", got)
	}
	if len(rest) != 2 || rest[0] != "claude" || rest[1] != "task" {
		t.Fatalf("rest = %v, want [claude task]", rest)
	}

	// No --addr present -> default preserved, args unchanged.
	got, rest = extractAddrFlag(def, []string{"claude", "task title here"})
	if got != def {
		t.Fatalf("addr = %q, want default %q", got, def)
	}
	if len(rest) != 2 {
		t.Fatalf("rest = %v, want unchanged", rest)
	}
}

// TestRunWireAdapter_UsageErrors verifies the wire-adapter core rejects bad arg
// counts and empty fields with errWireAdapterUsage (so the command exits 2, not
// 1) — and never reaches adapters.Generate.
func TestRunWireAdapter_UsageErrors(t *testing.T) {
	cases := [][]string{
		{},                                      // no args
		{"agent_x"},                             // one arg
		{"agent_x", "/wt", "agent/agent_x"},     // three args
		{"agent_x", "/wt", "agent/agent_x", ""}, // empty addr
		{"", "/wt", "agent/agent_x", "127.0.0.1:7"}, // empty agentID
	}
	for i, args := range cases {
		err := runWireAdapter(args)
		if !errors.Is(err, errWireAdapterUsage) {
			t.Errorf("case %d args=%v: err = %v, want errWireAdapterUsage", i, args, err)
		}
	}
}

// TestRunWireAdapter_GeneratesAdapter verifies the success path: given a real
// worktree on branch agent/<id>, runWireAdapter bakes .claude/settings.json +
// .mcp.json into it (the native app's pre-spawn step). This is the contract the
// Swift WireAdapter shells out for.
func TestRunWireAdapter_GeneratesAdapter(t *testing.T) {
	const agentID = "agent_wire0001"
	repo := makeRepoWithWorktree(t, agentID)
	wt := filepath.Join(repo, ".agentic", "worktrees", agentID)

	if err := runWireAdapter([]string{agentID, wt, "agent/" + agentID, "127.0.0.1:7777"}); err != nil {
		t.Fatalf("runWireAdapter: %v", err)
	}
	// adapters.Generate must have written the claude settings + mcp config into
	// the worktree, with the agent_id baked into the hook URLs.
	if _, err := os.Stat(filepath.Join(wt, ".claude", "settings.json")); err != nil {
		t.Errorf(".claude/settings.json not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, ".mcp.json")); err != nil {
		t.Errorf(".mcp.json not written: %v", err)
	}
	settings, err := os.ReadFile(filepath.Join(wt, ".claude", "settings.json"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if !strings.Contains(string(settings), "/hook/"+agentID+"/") {
		t.Errorf("settings.json does not bake agent_id into hook URLs:\n%s", settings)
	}
}
