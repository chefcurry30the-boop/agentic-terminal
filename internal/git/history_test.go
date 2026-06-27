package git

import (
	"path/filepath"
	"strings"
	"testing"
)

// history_test.go covers the M9 time-travel surface: ListCheckpoints enumerates
// every checkpoint orphan ref (including agents no longer registered), and
// FileSnapshots walks those refs for a path reporting per-agent presence +
// blob sha — read-only, never mutating the refs.

// TestListCheckports_EmptyRepo verifies a fresh repo with no checkpoint refs
// returns an empty slice (not an error).
func TestListCheckpoints_EmptyRepo(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	cps, err := m.ListCheckpoints()
	if err != nil {
		t.Fatalf("ListCheckpoints on empty repo: %v", err)
	}
	if len(cps) != 0 {
		t.Errorf("expected 0 checkpoints, got %d: %+v", len(cps), cps)
	}
}

// TestListCheckpoints_EnumeratesAllRefs verifies ListCheckpoints returns every
// checkpoint ref, including one for an agent whose worktree was removed (the ref
// persists — the basis of time-travel after a session ends).
func TestListCheckpoints_EnumeratesAllRefs(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	// Two agents checkpoint real work.
	for _, id := range []string{"agent_hist01", "agent_hist02"} {
		wt, _, err := m.AddWorktree(id, "")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(wt, "feature.go"), "package main\n")
		commitAll(t, wt, id+" adds feature.go")
		if _, err := m.Checkpoint(wt, id, 1); err != nil {
			t.Fatalf("Checkpoint %s: %v", id, err)
		}
	}
	// Remove one agent's worktree — its checkpoint ref must still be listed.
	if err := m.RemoveWorktree("agent_hist02"); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}

	cps, err := m.ListCheckpoints()
	if err != nil {
		t.Fatalf("ListCheckpoints: %v", err)
	}
	if len(cps) != 2 {
		t.Fatalf("expected 2 checkpoints (refs persist after worktree removal), got %d: %+v", len(cps), cps)
	}
	byID := map[string]string{}
	for _, cp := range cps {
		byID[cp.AgentID] = cp.SHA
	}
	for _, id := range []string{"agent_hist01", "agent_hist02"} {
		if byID[id] == "" {
			t.Errorf("ListCheckpoints missing %s", id)
		}
	}
}

// TestFileSnapshots_ReportsPresenceAndBlob verifies FileSnapshots marks the
// agent that wrote the file Present with its blob sha, the agent that didn't as
// absent, and that a never-checkpointed agent is simply not in the result.
func TestFileSnapshots_ReportsPresenceAndBlob(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const owner = "agent_fs01"
	const other = "agent_fs02"
	wt, _, err := m.AddWorktree(owner, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "feature.go"), "package main\n")
	commitAll(t, wt, owner+" adds feature.go")
	if _, err := m.Checkpoint(wt, owner, 1); err != nil {
		t.Fatal(err)
	}
	// other agent checkpoints a DIFFERENT file.
	wt2, _, err := m.AddWorktree(other, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt2, "other.go"), "package main\n")
	commitAll(t, wt2, other+" adds other.go")
	if _, err := m.Checkpoint(wt2, other, 1); err != nil {
		t.Fatal(err)
	}

	cps, err := m.ListCheckpoints()
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := m.FileSnapshots(cps, "feature.go")
	if err != nil {
		t.Fatalf("FileSnapshots: %v", err)
	}
	byAgent := map[string]FileSnapshot{}
	for _, s := range snaps {
		byAgent[s.AgentID] = s
	}
	if s := byAgent[owner]; !s.Present || s.BlobSHA == "" {
		t.Errorf("owner snapshot: %+v (want present + blob sha)", s)
	}
	if s := byAgent[other]; s.Present {
		t.Errorf("other snapshot: %+v (want absent — other.go, not feature.go)", s)
	}
}

// TestFileSnapshots_AbsentPathAllAgents verifies a path no agent wrote is
// reported absent across every checkpoint (no spurious Present, no error).
func TestFileSnapshots_AbsentPathAllAgents(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"agent_fs03", "agent_fs04"} {
		wt, _, err := m.AddWorktree(id, "")
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(wt, "a.go"), "x\n")
		commitAll(t, wt, id)
		if _, err := m.Checkpoint(wt, id, 1); err != nil {
			t.Fatal(err)
		}
	}
	cps, err := m.ListCheckpoints()
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := m.FileSnapshots(cps, "does/not/exist.go")
	if err != nil {
		t.Fatalf("FileSnapshots absent path: %v", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected 2 snapshots, got %d", len(snaps))
	}
	for _, s := range snaps {
		if s.Present {
			t.Errorf("snapshot %+v reported Present for an absent path", s)
		}
		if s.BlobSHA != "" {
			t.Errorf("snapshot %+v had a blob sha for an absent path", s)
		}
	}
}

// TestFileSnapshots_CheckpointImmutability verifies FileSnapshots does NOT move
// the checkpoint refs (time-travel is read-only — a later replay relies on the
// ref being exactly where the checkpoint runner left it).
func TestFileSnapshots_CheckpointImmutability(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_fs05"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "feature.go"), "package main\n")
	commitAll(t, wt, id)
	if _, err := m.Checkpoint(wt, id, 1); err != nil {
		t.Fatal(err)
	}
	before := revParse(t, m.root, checkpointRefPrefix+id)

	cps, err := m.ListCheckpoints()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.FileSnapshots(cps, "feature.go"); err != nil {
		t.Fatalf("FileSnapshots: %v", err)
	}
	if got := revParse(t, m.root, checkpointRefPrefix+id); got != before {
		t.Errorf("checkpoint ref mutated by FileSnapshots: was %s now %s", before, got)
	}
}

// TestFileSnapshots_SkipsUnreadableCheckpoint verifies a checkpoint whose commit
// object is gone (ref existed at list time but was pruned / GC'd before ls-tree —
// a real race with the checkpoint runner) is recorded as absent + skipped, NOT
// fatal, so the timeline still returns every OTHER agent's view of the file
// (inspection endpoints favor partial results over all-or-nothing).
func TestFileSnapshots_SkipsUnreadableCheckpoint(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	// One valid checkpoint that owns the file.
	const owner = "agent_fs07"
	wt, _, err := m.AddWorktree(owner, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "feature.go"), "package main\n")
	commitAll(t, wt, owner)
	if _, err := m.Checkpoint(wt, owner, 1); err != nil {
		t.Fatal(err)
	}
	validSHA, _, err := m.HasCheckpoint(owner)
	if err != nil {
		t.Fatal(err)
	}
	// Craft the checkpoint list directly: one valid ref + one whose sha is a
	// 40-hex string that is not a real object in this repo (simulates the object
	// being pruned between ListCheckpoints and FileSnapshots).
	cps := []AgentCheckpoint{
		{AgentID: owner, SHA: validSHA},
		{AgentID: "agent_fs08", SHA: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"},
	}
	snaps, err := m.FileSnapshots(cps, "feature.go")
	if err != nil {
		t.Fatalf("FileSnapshots with one bad checkpoint: %v (want partial result, not fatal)", err)
	}
	if len(snaps) != 2 {
		t.Fatalf("expected 2 snapshots (one valid, one skipped), got %d: %+v", len(snaps), snaps)
	}
	byAgent := map[string]FileSnapshot{}
	for _, s := range snaps {
		byAgent[s.AgentID] = s
	}
	if s := byAgent[owner]; !s.Present || s.BlobSHA == "" {
		t.Errorf("owner snapshot lost behind a bad checkpoint: %+v (want present + blob)", s)
	}
	if s := byAgent["agent_fs08"]; s.Present {
		t.Errorf("unreadable checkpoint reported Present: %+v (want absent + skipped)", s)
	}
}

// TestFileSnapshots_EmptyPathRejected verifies an empty path is rejected before
// any git operation (defense-in-depth — an empty path would match every tree
// entry under ls-tree -r and produce a misleading result).
func TestFileSnapshots_EmptyPathRejected(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.FileSnapshots(nil, ""); err == nil {
		t.Fatal("FileSnapshots with empty path succeeded (want rejection)")
	}
}

// TestFileSnapshots_PathWithColon verifies a path containing a colon (which
// would be ambiguous in the <sha>:<path> rev syntax) resolves correctly via the
// `ls-tree -- <path>` form.
func TestFileSnapshots_PathWithColon(t *testing.T) {
	gitBin(t)
	m, err := Open(makeRepo(t), "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "agent_fs06"
	const rel = "weird:name.txt"
	wt, _, err := m.AddWorktree(id, "")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, rel), "colon content\n")
	commitAll(t, wt, id)
	if _, err := m.Checkpoint(wt, id, 1); err != nil {
		t.Fatal(err)
	}
	cps, err := m.ListCheckpoints()
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := m.FileSnapshots(cps, rel)
	if err != nil {
		t.Fatalf("FileSnapshots colon path: %v", err)
	}
	if len(snaps) != 1 || !snaps[0].Present || snaps[0].BlobSHA == "" {
		t.Fatalf("colon path snapshot: %+v (want present + blob)", snaps)
	}
	// Cross-check the blob sha against a direct cat-file to be sure it's right.
	want, err := gitOut(m.root, "rev-parse", snaps[0].Checkpoint+":"+rel)
	if err != nil {
		t.Fatal(err)
	}
	if snaps[0].BlobSHA != strings.TrimSpace(want) {
		t.Errorf("blob sha %q != rev-parse %q", snaps[0].BlobSHA, strings.TrimSpace(want))
	}
}
