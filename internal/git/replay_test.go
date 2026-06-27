package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// replay_test.go covers the M9 conflict-recovery mechanic: cherry-picking an
// agent's checkpoint orphan ref onto the merged result (trunk or a chosen
// branch), the conflict + continue + abort paths, and the missing-checkpoint /
// invalid-id guards.

// setCheckpoint points refs/agent-checkpoints/<id> at sha, simulating what the
// checkpoint runner would have written for the agent's last worktree snapshot.
func setCheckpoint(t *testing.T, m *Manager, agentID, sha string) {
	t.Helper()
	if _, err := gitOut(m.root, "update-ref", checkpointRefPrefix+agentID, sha); err != nil {
		t.Fatalf("update-ref checkpoint: %v", err)
	}
}

// revParse resolves a ref to its sha in dir.
func revParse(t *testing.T, dir, ref string) string {
	t.Helper()
	out, err := gitOut(dir, "rev-parse", ref)
	if err != nil {
		t.Fatalf("rev-parse %s in %s: %v", ref, dir, err)
	}
	return strings.TrimSpace(out)
}

// branchHasFile reports whether path is present in the tree of branch.
func branchHasFile(t *testing.T, m *Manager, branch, rel string) bool {
	t.Helper()
	_, err := gitOut(m.root, "show", branch+":"+rel)
	return err == nil
}

// TestReplay_CleanCherryPickOntoTrunk verifies a non-conflicting checkpoint
// cherry-picks onto trunk, lands on a replay-<id> branch, and tears down the
// throwaway worktree — without moving trunk.
func TestReplay_CleanCherryPickOntoTrunk(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_replay01"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	// The agent's checkpointed work: a new file on the agent branch.
	writeFile(t, filepath.Join(wt, "feature.ts"), "export const f = 1;\n")
	commitAll(t, wt, "agent adds feature.ts")
	cpSha := revParse(t, wt, "HEAD")
	setCheckpoint(t, m, id, cpSha)

	// Trunk advances independently (simulates the merged result the operator kept).
	writeFile(t, filepath.Join(m.root, "other.txt"), "unrelated\n")
	commitAll(t, m.root, "trunk advances independently")
	trunkBefore := trunkTip(t, m)

	res, err := m.Replay(id, "")
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if !res.Done || res.Conflict {
		t.Fatalf("Replay result: %+v (want done, no conflict)", res)
	}
	if res.Tip == "" || res.ReplayBranch != replayBranchPrefix+id {
		t.Errorf("Replay result: %+v (want tip + replay-<id>)", res)
	}
	// Trunk must NOT move — replay lands on the replay branch, not trunk.
	if trunkTip(t, m) != trunkBefore {
		t.Error("trunk moved during replay (replay must land on the replay branch only)")
	}
	// The replay branch carries the cherry-picked file; trunk does not.
	if !branchHasFile(t, m, res.ReplayBranch, "feature.ts") {
		t.Error("replay branch missing cherry-picked feature.ts")
	}
	if branchHasFile(t, m, m.trunk, "feature.ts") {
		t.Error("trunk gained feature.ts from replay (should require an explicit merge)")
	}
	// Throwaway worktree torn down on success.
	if pathExists(filepath.Join(m.agDir, "replay-"+id)) {
		t.Error("replay worktree left behind after clean cherry-pick")
	}
	// The checkpoint orphan ref is READ-ONLY — a replay must never mutate it.
	if got := revParse(t, m.root, checkpointRefPrefix+id); got != cpSha {
		t.Errorf("checkpoint ref mutated by replay: was %s now %s", cpSha, got)
	}
}

// TestReplay_ConflictLeavesWorktree verifies a conflicting cherry-pick reports
// Conflict=true, lists the paths, and leaves the replay worktree in place for
// resolution — without moving trunk or the replay branch tip.
func TestReplay_ConflictLeavesWorktree(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_replay02"
	// Base content both sides edit.
	writeFile(t, filepath.Join(m.root, "README.md"), "# base\n")
	commitAll(t, m.root, "base README")
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "README.md"), "# agent\n")
	commitAll(t, wt, "agent edits README")
	setCheckpoint(t, m, id, revParse(t, wt, "HEAD"))

	// Trunk edits the same file → cherry-pick will conflict.
	writeFile(t, filepath.Join(m.root, "README.md"), "# trunk\n")
	commitAll(t, m.root, "trunk edits README")
	trunkBefore := trunkTip(t, m)

	res, err := m.Replay(id, "")
	if err != nil {
		t.Fatalf("Replay on conflict: %v (want nil; conflict is a state)", err)
	}
	if !res.Conflict || len(res.Conflicts) == 0 || res.Conflicts[0] != "README.md" {
		t.Fatalf("conflict result: %+v (want README.md conflict)", res)
	}
	if res.Done {
		t.Error("conflicted replay reported Done")
	}
	if trunkTip(t, m) != trunkBefore {
		t.Error("trunk moved during a conflicted replay")
	}
	rwt := filepath.Join(m.agDir, "replay-"+id)
	if !pathExists(rwt) {
		t.Fatal("replay worktree torn down during conflict (must be left for resolution)")
	}
	// Abort cleans up the worktree.
	if err := m.ReplayAbort(id); err != nil {
		t.Fatalf("ReplayAbort: %v", err)
	}
	if pathExists(rwt) {
		t.Error("replay worktree left after ReplayAbort")
	}
}

// TestReplayContinue_ResolvesConflict verifies the operator can resolve a
// conflicted replay in the worktree and complete it via ReplayContinue.
func TestReplayContinue_ResolvesConflict(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_replay03"
	writeFile(t, filepath.Join(m.root, "README.md"), "# base\n")
	commitAll(t, m.root, "base README")
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "README.md"), "# agent\n")
	commitAll(t, wt, "agent edits README")
	setCheckpoint(t, m, id, revParse(t, wt, "HEAD"))
	writeFile(t, filepath.Join(m.root, "README.md"), "# trunk\n")
	commitAll(t, m.root, "trunk edits README")

	if res, err := m.Replay(id, ""); err != nil || !res.Conflict {
		t.Fatalf("setup: expected conflict, got %+v err=%v", res, err)
	}
	// Resolve in the replay worktree + STAGE (ReplayContinue owns the commit).
	rwt := filepath.Join(m.agDir, "replay-"+id)
	if err := os.WriteFile(filepath.Join(rwt, "README.md"), []byte("# resolved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOut(rwt, "add", "README.md"); err != nil {
		t.Fatal(err)
	}

	res, err := m.ReplayContinue(id)
	if err != nil {
		t.Fatalf("ReplayContinue: %v", err)
	}
	if !res.Done {
		t.Fatalf("ReplayContinue result: %+v (want done)", res)
	}
	// The replay branch carries the resolved content.
	cat, err := gitOut(m.root, "show", res.ReplayBranch+":README.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(cat) != "# resolved" {
		t.Errorf("replay branch README after continue: %q (want resolved)", strings.TrimSpace(cat))
	}
	if pathExists(rwt) {
		t.Error("replay worktree left after successful ReplayContinue")
	}
}

// TestReplayContinue_RefusesUnresolved verifies ReplayContinue returns
// ErrConflictsUnresolved (with the remaining paths) when nothing is resolved yet.
func TestReplayContinue_RefusesUnresolved(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_replay04"
	writeFile(t, filepath.Join(m.root, "README.md"), "# base\n")
	commitAll(t, m.root, "base README")
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "README.md"), "# agent\n")
	commitAll(t, wt, "agent edits README")
	setCheckpoint(t, m, id, revParse(t, wt, "HEAD"))
	writeFile(t, filepath.Join(m.root, "README.md"), "# trunk\n")
	commitAll(t, m.root, "trunk edits README")
	if _, err := m.Replay(id, ""); err != nil {
		t.Fatalf("setup Replay: %v", err)
	}

	res, err := m.ReplayContinue(id)
	if err != ErrConflictsUnresolved {
		t.Fatalf("ReplayContinue before resolve: err=%v (want ErrConflictsUnresolved)", err)
	}
	if !res.Conflict || len(res.Conflicts) == 0 {
		t.Errorf("unresolved result: %+v (want conflict + list)", res)
	}
	_ = m.ReplayAbort(id)
}

// TestReplay_NoCheckpointErrors verifies Replay fails cleanly when the agent has
// no checkpoint orphan ref (nothing to replay).
func TestReplay_NoCheckpointErrors(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_nocp01"
	_, err = m.Replay(id, "")
	if err != ErrNoCheckpoint {
		t.Fatalf("Replay with no checkpoint: err=%v (want ErrNoCheckpoint)", err)
	}
}

// TestReplay_NonConflictFailureTearsDownWorktree verifies that when a cherry-pick
// fails for a NON-conflict reason (here: the checkpoint is already an ancestor of
// onto, so the cherry-pick becomes empty and git exits non-zero with no unmerged
// paths), Replay tears down the throwaway worktree rather than leaking it.
func TestReplay_NonConflictFailureTearsDownWorktree(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_empty01"
	// Checkpoint points at the trunk tip itself → cherry-picking it onto trunk
	// produces an empty change (non-conflict failure).
	setCheckpoint(t, m, id, trunkTip(t, m))

	_, err = m.Replay(id, "")
	if err == nil {
		t.Fatal("Replay of an empty cherry-pick succeeded (want non-conflict failure)")
	}
	// The replay worktree must NOT leak on a non-conflict failure.
	if pathExists(filepath.Join(m.agDir, "replay-"+id)) {
		t.Error("replay worktree leaked after a non-conflict cherry-pick failure")
	}
}

// TestReplay_OntoCustomBranch verifies --onto targets a branch other than trunk.
func TestReplay_OntoCustomBranch(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_replay05"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "feature.ts"), "export const f = 1;\n")
	commitAll(t, wt, "agent adds feature.ts")
	setCheckpoint(t, m, id, revParse(t, wt, "HEAD"))

	// Create a custom integration branch off trunk.
	if _, err := gitOut(m.root, "branch", "release", m.trunk); err != nil {
		t.Fatal(err)
	}
	// Diverge release so the cherry-pick is observable (not just == trunk).
	writeFile(t, filepath.Join(m.root, "rel.txt"), "rel\n")
	commitAll(t, m.root, "on trunk")
	// Put release ahead too so it's a distinct target.
	rwt := filepath.Join(m.agDir, "rel-wt")
	if _, err := gitOut(m.root, "worktree", "add", rwt, "release"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(rwt, "release-note.txt"), "v1\n")
	commitAll(t, rwt, "release note")
	_, _ = gitOut(m.root, "worktree", "remove", "--force", rwt)

	res, err := m.Replay(id, "release")
	if err != nil {
		t.Fatalf("Replay onto release: %v", err)
	}
	if !res.Done {
		t.Fatalf("Replay result: %+v (want done)", res)
	}
	if !branchHasFile(t, m, res.ReplayBranch, "feature.ts") {
		t.Error("replay branch missing cherry-picked feature.ts")
	}
	// The replay branch must be a descendant of release, not trunk.
	if !branchHasFile(t, m, res.ReplayBranch, "release-note.txt") {
		t.Error("replay branch not based on release (missing release-note.txt)")
	}
}

// TestReplay_InvalidAgentIDRejected verifies a malformed agent id is rejected
// before any git operation (defense-in-depth on ref/path names).
func TestReplay_InvalidAgentIDRejected(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Replay("bad/id", ""); err == nil {
		t.Fatal("Replay with invalid id succeeded (want rejection)")
	}
	if err := m.ReplayAbort("bad/id"); err == nil {
		t.Error("ReplayAbort with invalid id succeeded (want rejection)")
	}
}

// TestReplayAbort_NoWorktreeIsIdempotent verifies aborting with no replay in
// progress is a no-op success.
func TestReplayAbort_NoWorktreeIsIdempotent(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ReplayAbort("agent_none01"); err != nil {
		t.Errorf("ReplayAbort with no worktree: err=%v (want nil)", err)
	}
}

// TestReplayContinue_NoWorktreeErrors verifies ReplayContinue surfaces
// ErrNoMergeInProgress when no replay worktree exists.
func TestReplayContinue_NoWorktreeErrors(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReplayContinue("agent_none02"); err != ErrNoMergeInProgress {
		t.Errorf("ReplayContinue with no worktree: err=%v (want ErrNoMergeInProgress)", err)
	}
}
