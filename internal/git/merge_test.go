package git

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// merge_test.go covers the M9 merge surface: clean merge advances trunk + tears
// down staging; a conflicted merge leaves the staging worktree for resolution;
// MergeContinue completes a resolved merge; MergeAbort rolls back; MergeStatus
// re-derives state from the filesystem; and the in-progress guards fire.

// commitAll stages every change in dir and commits with msg (synthetic identity
// via the package gitEnv). Used to put real commits on the agent branch + trunk.
func commitAll(t *testing.T, dir, msg string) {
	t.Helper()
	if _, err := gitOut(dir, "add", "-A"); err != nil {
		t.Fatalf("add -A in %s: %v", dir, err)
	}
	if _, err := gitOut(dir, "commit", "-m", msg, "--no-verify"); err != nil {
		t.Fatalf("commit in %s: %v", dir, err)
	}
}

// writeFile is a tiny helper for test fixture writes.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// trunkTip returns the current sha of the trunk branch.
func trunkTip(t *testing.T, m *Manager) string {
	t.Helper()
	out, err := gitOut(m.root, "rev-parse", m.trunk)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

// TestMerge_Clean_AdvancesTruncTrunk verifies a clean merge fast-forwards trunk
// to the merge commit and tears down the staging worktree.
func TestMerge_Clean_AdvancesTrunk(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_clean01"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	// One new file on the agent branch (no trunk divergence → clean merge).
	writeFile(t, filepath.Join(wt, "src", "new.ts"), "export const x = 1;\n")
	commitAll(t, wt, "agent adds new.ts")

	before := trunkTip(t, m)
	res, err := m.Merge(id)
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !res.Done || res.Conflict {
		t.Fatalf("Merge result: done=%v conflict=%v (want done, no conflict)", res.Done, res.Conflict)
	}
	if res.MergeCommit == "" {
		t.Fatal("MergeCommit empty on clean merge")
	}
	after := trunkTip(t, m)
	if after != res.MergeCommit {
		t.Errorf("trunk tip after merge: got %s want merge commit %s", after, res.MergeCommit)
	}
	if after == before {
		t.Error("trunk did not advance after a clean merge")
	}
	if m.mergeInProgress(id) {
		t.Error("staging worktree left behind after clean merge")
	}
	// The agent's new file must be visible on trunk now.
	cat, err := gitOut(m.root, "show", m.trunk+":src/new.ts")
	if err != nil {
		t.Errorf("trunk:src/new.ts after merge: %v", err)
	}
	if strings.TrimSpace(cat) != "export const x = 1;" {
		t.Errorf("trunk:src/new.ts content = %q", cat)
	}
}

// TestMerge_Conflict_LeavesStaging verifies that when trunk and the agent branch
// both edit the same file, Merge reports Conflict=true, lists the conflicting
// path, leaves the staging worktree in place, and does NOT advance trunk.
func TestMerge_Conflict_LeavesStaging(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_conf001"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	// Diverge: edit README.md on BOTH trunk (main repo) and the agent branch.
	writeFile(t, filepath.Join(m.root, "README.md"), "# trunk version\n")
	commitAll(t, m.root, "trunk edits README")
	writeFile(t, filepath.Join(wt, "README.md"), "# agent version\n")
	commitAll(t, wt, "agent edits README")

	before := trunkTip(t, m)
	res, err := m.Merge(id)
	if err != nil {
		t.Fatalf("Merge on conflict should not error, got: %v", err)
	}
	if !res.Conflict {
		t.Fatal("expected Conflict=true, got false")
	}
	if len(res.Conflicts) == 0 || res.Conflicts[0] != "README.md" {
		t.Errorf("Conflicts: got %v, want [README.md]", res.Conflicts)
	}
	if !m.mergeInProgress(id) {
		t.Error("staging worktree missing after conflicted merge")
	}
	if trunkTip(t, m) != before {
		t.Error("trunk advanced during a conflicted merge (should be unchanged)")
	}
}

// TestMergeContinue_ResolvesConflict verifies that after the operator resolves
// conflicts in the staging worktree, MergeContinue commits, advances trunk, and
// tears down staging — with the resolved content on trunk.
func TestMergeContinue_ResolvesConflict(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_cont001"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(m.root, "README.md"), "# trunk version\n")
	commitAll(t, m.root, "trunk edits README")
	writeFile(t, filepath.Join(wt, "README.md"), "# agent version\n")
	commitAll(t, wt, "agent edits README")

	if _, err := m.Merge(id); err != nil {
		t.Fatal(err)
	}
	// Resolve the conflict in the staging worktree + STAGE it (do not commit —
	// MergeContinue owns the merge commit).
	staging := m.stagingPath(id)
	writeFile(t, filepath.Join(staging, "README.md"), "# resolved version\n")
	if _, err := gitOut(staging, "add", "README.md"); err != nil {
		t.Fatalf("stage resolution: %v", err)
	}

	res, err := m.MergeContinue(id)
	if err != nil {
		t.Fatalf("MergeContinue: %v", err)
	}
	if !res.Done {
		t.Fatalf("MergeContinue not done: %+v", res)
	}
	if m.mergeInProgress(id) {
		t.Error("staging worktree left after MergeContinue")
	}
	cat, err := gitOut(m.root, "show", m.trunk+":README.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(cat) != "# resolved version" {
		t.Errorf("trunk README after continue: %q (want resolved)", cat)
	}
}

// TestMergeContinue_RefusesUnresolved verifies MergeContinue will not commit while
// paths are still unmerged, surfacing the remaining conflicts.
func TestMergeContinue_RefusesUnresolved(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_unsolv01"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(m.root, "README.md"), "# trunk version\n")
	commitAll(t, m.root, "trunk edits README")
	writeFile(t, filepath.Join(wt, "README.md"), "# agent version\n")
	commitAll(t, wt, "agent edits README")

	if _, err := m.Merge(id); err != nil {
		t.Fatal(err)
	}
	res, err := m.MergeContinue(id)
	if err != ErrConflictsUnresolved {
		t.Fatalf("MergeContinue before resolution: err=%v want ErrConflictsUnresolved", err)
	}
	if res == nil || !res.Conflict || len(res.Conflicts) == 0 {
		t.Errorf("MergeContinue result on unresolved: %+v (want conflict + list)", res)
	}
	if !m.mergeInProgress(id) {
		t.Error("staging torn down despite unresolved conflicts")
	}
	// Clean up so the test doesn't leave a worktree behind.
	if err := m.MergeAbort(id); err != nil {
		t.Logf("abort: %v", err)
	}
}

// TestMergeAbort_TearsDownStaging verifies MergeAbort removes the staging worktree
// without advancing trunk.
func TestMergeAbort_TearsDownStaging(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_abrt001"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(m.root, "README.md"), "# trunk version\n")
	commitAll(t, m.root, "trunk edits README")
	writeFile(t, filepath.Join(wt, "README.md"), "# agent version\n")
	commitAll(t, wt, "agent edits README")

	if _, err := m.Merge(id); err != nil {
		t.Fatal(err)
	}
	before := trunkTip(t, m)
	if err := m.MergeAbort(id); err != nil {
		t.Fatalf("MergeAbort: %v", err)
	}
	if m.mergeInProgress(id) {
		t.Error("staging worktree left after MergeAbort")
	}
	if trunkTip(t, m) != before {
		t.Error("trunk moved during MergeAbort (should be unchanged)")
	}
}

// TestMergeAbort_NoStagingIsIdempotent verifies aborting with no merge in progress
// is a no-op (not an error).
func TestMergeAbort_NoStagingIsIdempotent(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.MergeAbort("agent_none000"); err != nil {
		t.Errorf("MergeAbort with no staging: got %v want nil", err)
	}
}

// TestMerge_InProgressGuard verifies a second Merge while staging exists returns
// ErrMergeInProgress.
func TestMerge_InProgressGuard(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_guard01"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(m.root, "README.md"), "# trunk version\n")
	commitAll(t, m.root, "trunk edits README")
	writeFile(t, filepath.Join(wt, "README.md"), "# agent version\n")
	commitAll(t, wt, "agent edits README")
	if _, err := m.Merge(id); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Merge(id); err != ErrMergeInProgress {
		t.Errorf("second Merge: err=%v want ErrMergeInProgress", err)
	}
	if err := m.MergeAbort(id); err != nil {
		t.Logf("abort: %v", err)
	}
}

// TestMergeStatus_ReflectsState verifies MergeStatus re-derives conflict state
// from the filesystem (so a coordinator restart doesn't lose it), and reports
// ErrNoMergeInProgress once the merge is done.
func TestMergeStatus_ReflectsState(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_stat001"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(m.root, "README.md"), "# trunk version\n")
	commitAll(t, m.root, "trunk edits README")
	writeFile(t, filepath.Join(wt, "README.md"), "# agent version\n")
	commitAll(t, wt, "agent edits README")

	if _, err := m.Merge(id); err != nil {
		t.Fatal(err)
	}
	st, err := m.MergeStatus(id)
	if err != nil {
		t.Fatalf("MergeStatus during conflict: %v", err)
	}
	if !st.Conflict || len(st.Conflicts) == 0 || st.Conflicts[0] != "README.md" {
		t.Errorf("MergeStatus during conflict: %+v", st)
	}
	if err := m.MergeAbort(id); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MergeStatus(id); err != ErrNoMergeInProgress {
		t.Errorf("MergeStatus after abort: err=%v want ErrNoMergeInProgress", err)
	}
}

// TestMerge_InvalidAgentIDRejected verifies the refName guard applies to merge.
func TestMerge_InvalidAgentIDRejected(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Merge("../evil"); err == nil {
		t.Fatal("expected error for invalid agent id")
	}
}
