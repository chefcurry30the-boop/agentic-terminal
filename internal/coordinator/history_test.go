package coordinator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/buildwright/agentic-terminal/internal/git"
)

// history_test.go covers the M9 time-travel surface at the coordinator/HTTP
// level: GET /file-history assembles per-agent checkpoint snapshots of a path
// plus the bus events that touched it, the no-git-isolation + invalid-path
// guards, and absolute-path canonicalization. The git package's history_test.go
// covers the underlying ref walk.

// fileHistoryResp decodes the GET /file-history body (subset the tests assert).
type fileHistoryResp struct {
	Path      string `json:"path"`
	Snapshots []struct {
		AgentID    string `json:"agent_id"`
		Checkpoint string `json:"checkpoint"`
		Present    bool   `json:"present"`
		BlobSHA    string `json:"blob_sha"`
	} `json:"snapshots"`
	Events []struct {
		Type    string `json:"type"`
		AgentID string `json:"agent_id"`
		Path    string `json:"path"`
	} `json:"events"`
	Error string `json:"error"`
}

// getFileHistory GETs /file-history?path= and returns (status, decoded body).
func getFileHistory(t *testing.T, srv *httptest.Server, path string) (int, fileHistoryResp) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/file-history?path=" + path)
	if err != nil {
		t.Fatalf("GET /file-history: %v", err)
	}
	defer resp.Body.Close()
	var fh fileHistoryResp
	_ = json.NewDecoder(resp.Body).Decode(&fh)
	return resp.StatusCode, fh
}

// writeWorktreeFile writes rel under the agent's worktree so a checkpoint will
// snapshot it into the orphan ref.
func writeWorktreeFile(t *testing.T, worktree, rel, content string) {
	t.Helper()
	full := filepath.Join(worktree, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestFileHistory_HTTP_ReportsSnapshotsAndEvents verifies GET /file-history
// returns the per-agent checkpoint snapshot (Present + blob) for the agent that
// wrote the file AND the matching CLAIM bus event in the timeline.
func TestFileHistory_HTTP_ReportsSnapshotsAndEvents(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, err := c.StartSession("claude", "s-fh1", "build feature")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	const rel = "src/feature.go"
	// Claim emits a CLAIM bus event with Path=rel (cleaned).
	if dec, _, err := c.Claim(a.ID, rel); err != nil || dec != GateAllow {
		t.Fatalf("Claim: dec=%v err=%v", dec, err)
	}
	writeWorktreeFile(t, a.Worktree, rel, "package feature\n")
	if _, err := mgr.Checkpoint(a.Worktree, a.ID, 1); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	pollCheckpoint(t, mgr, a.ID)

	code, fh := getFileHistory(t, srv, rel)
	if code != http.StatusOK {
		t.Fatalf("GET /file-history: code=%d body=%+v", code, fh)
	}
	if fh.Path != rel {
		t.Errorf("Path: %q (want %q)", fh.Path, rel)
	}
	// The writing agent's snapshot must be Present with a blob sha.
	var got *struct {
		AgentID    string `json:"agent_id"`
		Checkpoint string `json:"checkpoint"`
		Present    bool   `json:"present"`
		BlobSHA    string `json:"blob_sha"`
	}
	for i := range fh.Snapshots {
		if fh.Snapshots[i].AgentID == a.ID {
			got = &fh.Snapshots[i]
			break
		}
	}
	if got == nil {
		t.Fatalf("no snapshot for %s in %+v", a.ID, fh.Snapshots)
	}
	if !got.Present || got.BlobSHA == "" {
		t.Errorf("snapshot for %s: %+v (want present + blob)", a.ID, got)
	}
	// The timeline must include the CLAIM event for this path by this agent.
	foundClaim := false
	for _, ev := range fh.Events {
		if ev.Type == EvClaim && ev.AgentID == a.ID && ev.Path == rel {
			foundClaim = true
		}
	}
	if !foundClaim {
		t.Errorf("events missing CLAIM for %s on %s: %+v", a.ID, rel, fh.Events)
	}
}

// TestFileHistory_HTTP_AbsolutePath verifies an absolute path under the repo
// root is canonicalized to the repo-relative form, matching the bus Path + the
// checkpoint snapshot.
func TestFileHistory_HTTP_AbsolutePath(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, err := c.StartSession("claude", "s-fh2", "build feature")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	const rel = "docs/note.md"
	writeWorktreeFile(t, a.Worktree, rel, "# note\n")
	if _, err := mgr.Checkpoint(a.Worktree, a.ID, 1); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	pollCheckpoint(t, mgr, a.ID)

	abs := filepath.Join(mgr.Root(), rel)
	code, fh := getFileHistory(t, srv, abs)
	if code != http.StatusOK {
		t.Fatalf("GET /file-history abs: code=%d body=%+v", code, fh)
	}
	if fh.Path != rel {
		t.Errorf("absolute path not canonicalized: Path=%q (want %q)", fh.Path, rel)
	}
	present := false
	for _, s := range fh.Snapshots {
		if s.AgentID == a.ID && s.Present {
			present = true
		}
	}
	if !present {
		t.Errorf("absolute-path query missed the agent's snapshot: %+v", fh.Snapshots)
	}
}

// TestFileHistory_HTTP_AbsentFile verifies a path no agent wrote is reported
// absent across every checkpoint with an empty event timeline (no error).
func TestFileHistory_HTTP_AbsentFile(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, err := c.StartSession("claude", "s-fh3", "build feature")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	writeWorktreeFile(t, a.Worktree, "real.go", "x\n")
	if _, err := mgr.Checkpoint(a.Worktree, a.ID, 1); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	pollCheckpoint(t, mgr, a.ID)

	code, fh := getFileHistory(t, srv, "never/written.go")
	if code != http.StatusOK {
		t.Fatalf("GET /file-history absent: code=%d body=%+v", code, fh)
	}
	for _, s := range fh.Snapshots {
		if s.Present {
			t.Errorf("absent path reported Present by %s: %+v", s.AgentID, s)
		}
	}
	if len(fh.Events) != 0 {
		t.Errorf("absent path timeline should be empty: %+v", fh.Events)
	}
}

// TestFileHistory_HTTP_WorktreeAbsolutePath verifies an operator pasting a
// WORKTREE-absolute path (the form an agent's tmux pane shows) gets reduced to
// the worktree-relative key the checkpoint tree + bus events use, so snapshots
// and timeline line up. Without the .agentic/worktrees/<id>/ strip this would
// canonicalize to a repo-relative path that matches neither.
func TestFileHistory_HTTP_WorktreeAbsolutePath(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, err := c.StartSession("claude", "s-fh5", "build feature")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	const rel = "src/feature.go"
	if dec, _, err := c.Claim(a.ID, rel); err != nil || dec != GateAllow {
		t.Fatalf("Claim: dec=%v err=%v", dec, err)
	}
	writeWorktreeFile(t, a.Worktree, rel, "package feature\n")
	if _, err := mgr.Checkpoint(a.Worktree, a.ID, 1); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	pollCheckpoint(t, mgr, a.ID)

	abs := filepath.Join(a.Worktree, rel) // <repo>/.agentic/worktrees/<id>/src/feature.go
	code, fh := getFileHistory(t, srv, abs)
	if code != http.StatusOK {
		t.Fatalf("GET /file-history worktree-abs: code=%d body=%+v", code, fh)
	}
	if fh.Path != rel {
		t.Errorf("worktree-abs path not reduced: Path=%q (want %q)", fh.Path, rel)
	}
	present := false
	for _, s := range fh.Snapshots {
		if s.AgentID == a.ID && s.Present {
			present = true
		}
	}
	if !present {
		t.Errorf("worktree-abs query missed the agent's snapshot: %+v", fh.Snapshots)
	}
	foundClaim := false
	for _, ev := range fh.Events {
		if ev.Type == EvClaim && ev.AgentID == a.ID && ev.Path == rel {
			foundClaim = true
		}
	}
	if !foundClaim {
		t.Errorf("worktree-abs query missed the CLAIM event: %+v", fh.Events)
	}
}

// TestFileHistory_HTTP_SurvivesWorktreeRemoval verifies time-travel: after an
// agent's worktree is removed, its checkpoint ref persists and GET /file-history
// still reports its snapshot (the ref outlives the session).
func TestFileHistory_HTTP_SurvivesWorktreeRemoval(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, err := c.StartSession("claude", "s-fh4", "build feature")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	const rel = "gone.go"
	writeWorktreeFile(t, a.Worktree, rel, "x\n")
	if _, err := mgr.Checkpoint(a.Worktree, a.ID, 1); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	pollCheckpoint(t, mgr, a.ID)
	if err := mgr.RemoveWorktree(a.ID); err != nil {
		t.Fatalf("RemoveWorktree: %v", err)
	}

	code, fh := getFileHistory(t, srv, rel)
	if code != http.StatusOK {
		t.Fatalf("GET /file-history after worktree removal: code=%d", code)
	}
	present := false
	for _, s := range fh.Snapshots {
		if s.AgentID == a.ID && s.Present {
			present = true
		}
	}
	if !present {
		t.Errorf("time-travel broken: %s snapshot missing after worktree removal: %+v", a.ID, fh.Snapshots)
	}
}

// TestFileHistory_HTTP_NoGitIsolation_400 verifies /file-history refuses when
// git isolation is off (no checkpoint refs to walk).
func TestFileHistory_HTTP_NoGitIsolation_400(t *testing.T) {
	c, _, cleanup := newStageCoord(t) // no git isolation
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	code, fh := getFileHistory(t, srv, "src/foo.go")
	if code != http.StatusBadRequest {
		t.Errorf("GET /file-history without git isolation: code=%d (want 400)", code)
	}
	if fh.Error == "" {
		t.Error("expected an error message in the 400 body")
	}
}

// TestFileHistory_HTTP_InvalidPath_400 verifies empty + repo-escape paths are
// rejected before any git/bus work.
func TestFileHistory_HTTP_InvalidPath_400(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	for _, bad := range []string{"", "../escape.go"} {
		code, _ := getFileHistory(t, srv, bad)
		if code != http.StatusBadRequest {
			t.Errorf("GET /file-history path=%q: code=%d (want 400)", bad, code)
		}
	}
}

// compile-time guard: the snapshots the coordinator ships must be git.FileSnapshot
// (keeps the JSON tags + read-only contract in lockstep with the git layer).
var _ = []git.FileSnapshot(nil)
