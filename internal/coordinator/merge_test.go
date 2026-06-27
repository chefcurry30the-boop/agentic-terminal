package coordinator

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// merge_test.go covers the M9 merge surface at the coordinator/HTTP level: the
// /merge, /merge/continue, /merge/abort, /merge (status) routes, the
// merge-conflict pause + bus events, and the no-git-isolation guard. The git
// package's merge_test.go covers the underlying git mechanics.

// gitEnv matches the synthetic identity the git.Manager uses, so raw exec'd git
// in these tests commits with the same author/committer.
func mergeGitEnv() []string {
	const name, email = "agentic", "agentic@local"
	out := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_AUTHOR_") || strings.HasPrefix(kv, "GIT_COMMITTER_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		"GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email,
		"GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+email,
	)
}

// mgRun runs git -C dir args... and fails the test on a non-zero exit.
func mgRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = mergeGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git -C %s %v: %v\n%s", dir, args, err, out)
	}
}

// mgWrite writes a file under dir + commits it on the current branch.
func mgWriteCommit(t *testing.T, dir, rel, content, msg string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mgRun(t, dir, "add", "-A")
	mgRun(t, dir, "commit", "-m", msg, "--no-verify")
}

// mergeResp decodes the JSON body of a /merge* response. Success responses are
// the MergeResult at the top level; error responses wrap it under "result", so
// effective() flattens the two shapes into one.
type mergeResp struct {
	Done            bool       `json:"done"`
	Conflict        bool       `json:"conflict"`
	Conflicts       []string   `json:"conflicts"`
	MergeCommit     string     `json:"merge_commit"`
	StagingWorktree string     `json:"staging_worktree"`
	Error           string     `json:"error"`
	Result          *mergeResp `json:"result"`
}

// effective returns the nested result when present (error responses), else self.
func (m mergeResp) effective() mergeResp {
	if m.Result != nil {
		return *m.Result
	}
	return m
}

// postMerge POSTs {"agent_id": id} to path and returns (status, decoded body).
func postMerge(t *testing.T, srv *httptest.Server, path, agentID string) (int, mergeResp) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"agent_id": agentID})
	resp, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	var mr mergeResp
	_ = json.NewDecoder(resp.Body).Decode(&mr)
	return resp.StatusCode, mr
}

// agentMergePaused reports the agent's MergePaused flag via GET /agents.
func agentMergePaused(t *testing.T, srv *httptest.Server, id string) bool {
	t.Helper()
	resp, err := http.Get(srv.URL + "/agents")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Agents []Agent `json:"agents"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	for _, a := range out.Agents {
		if a.ID == id {
			return a.MergePaused
		}
	}
	return false
}

// trunkRef returns the sha of the repo's trunk branch (resolved from the manager).
func trunkRef(t *testing.T, m interface {
	Root() string
	Trunk() string
}) string {
	t.Helper()
	out, err := exec.Command("git", "-C", m.Root(), "rev-parse", m.Trunk()).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// TestMerge_HTTP_Clean verifies a clean merge through POST /merge advances trunk,
// tears down staging, and emits a MERGE bus event.
func TestMerge_HTTP_Clean(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build feature")
	// Put a real commit on the agent branch (no trunk divergence → clean merge).
	mgWriteCommit(t, a.Worktree, "src/feature.ts", "export const f = 1;\n", "agent feature")

	before := trunkRef(t, mgr)
	code, mr := postMerge(t, srv, "/merge", a.ID)
	if code != http.StatusOK {
		t.Fatalf("POST /merge: code=%d body=%+v (want 200)", code, mr)
	}
	if !mr.Done || mr.Conflict {
		t.Fatalf("clean merge result: %+v (want done, no conflict)", mr)
	}
	after := trunkRef(t, mgr)
	if after == before {
		t.Error("trunk did not advance after clean /merge")
	}
	if countBusEvents(t, c.bus.Path(), EvMerge) < 1 {
		t.Error("no EvMerge emitted for clean merge")
	}
}

// TestMerge_HTTP_Conflict_PausesAgent verifies a conflicted merge returns 200
// with Conflict=true, pauses the merging agent (MergePaused), and emits
// EvMergeConflict — without advancing trunk.
func TestMerge_HTTP_Conflict_PausesAgent(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build feature")
	// Diverge trunk and agent on the same file.
	mgWriteCommit(t, mgr.Root(), "README.md", "# trunk\n", "trunk edits README")
	mgWriteCommit(t, a.Worktree, "README.md", "# agent\n", "agent edits README")

	before := trunkRef(t, mgr)
	code, mr := postMerge(t, srv, "/merge", a.ID)
	if code != http.StatusOK {
		t.Fatalf("POST /merge on conflict: code=%d (want 200; conflict is a state)", code)
	}
	if !mr.Conflict || len(mr.Conflicts) == 0 || mr.Conflicts[0] != "README.md" {
		t.Fatalf("conflict result: %+v (want README.md conflict)", mr)
	}
	if trunkRef(t, mgr) != before {
		t.Error("trunk advanced during a conflicted merge")
	}
	if !agentMergePaused(t, srv, a.ID) {
		t.Error("agent not MergePaused after conflicted merge")
	}
	if countBusEvents(t, c.bus.Path(), EvMergeConflict) < 1 {
		t.Error("no EvMergeConflict emitted")
	}
	// A merge-paused agent must be denied at the gate (it shouldn't keep writing
	// while its branch is mid-merge).
	code2, _, d := postHook(t, srv.URL, a.ID, "pre-write", a.Worktree+"/src/x.ts")
	if code2 != http.StatusOK || denyDecision(d) != "deny" {
		t.Errorf("merge-paused agent gate: code=%d decision=%q (want deny)", code2, denyDecision(d))
	}
	if r := denyReason(d); !contains(r, "merge conflict") {
		t.Errorf("merge-paused deny reason=%q (want 'merge conflict')", r)
	}
	// Abort to clean up the staging worktree.
	if _, ok := postMergeRaw(t, srv, "/merge/abort", a.ID); !ok {
		t.Fatal("abort failed")
	}
}

// TestMergeContinue_HTTP verifies the operator can resolve + continue a conflicted
// merge through /merge/continue: trunk advances with the resolved content and the
// agent is unpaused.
func TestMergeContinue_HTTP(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build feature")
	mgWriteCommit(t, mgr.Root(), "README.md", "# trunk\n", "trunk edits README")
	mgWriteCommit(t, a.Worktree, "README.md", "# agent\n", "agent edits README")
	if _, mr := postMerge(t, srv, "/merge", a.ID); !mr.Conflict {
		t.Fatal("setup: expected conflict")
	}

	// Resolve in the staging worktree + STAGE (the continue handler commits).
	staging := stagingWorktreeForAgent(t, mgr.Root(), a.ID)
	if err := os.WriteFile(filepath.Join(staging, "README.md"), []byte("# resolved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgRun(t, staging, "add", "README.md")

	code, mr := postMerge(t, srv, "/merge/continue", a.ID)
	if code != http.StatusOK {
		t.Fatalf("POST /merge/continue: code=%d body=%+v (want 200)", code, mr)
	}
	if !mr.Done {
		t.Fatalf("continue result: %+v (want done)", mr)
	}
	if agentMergePaused(t, srv, a.ID) {
		t.Error("agent still MergePaused after successful continue")
	}
	cat, err := exec.Command("git", "-C", mgr.Root(), "show", mgr.Trunk()+":README.md").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(cat)) != "# resolved" {
		t.Errorf("trunk README after continue: %q (want resolved)", strings.TrimSpace(string(cat)))
	}
}

// TestMergeContinue_HTTP_RefusesUnresolved verifies /merge/continue returns 409
// with the remaining conflicts when the operator hasn't resolved them yet.
func TestMergeContinue_HTTP_RefusesUnresolved(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build feature")
	mgWriteCommit(t, mgr.Root(), "README.md", "# trunk\n", "trunk")
	mgWriteCommit(t, a.Worktree, "README.md", "# agent\n", "agent")
	if _, mr := postMerge(t, srv, "/merge", a.ID); !mr.Conflict {
		t.Fatal("setup: expected conflict")
	}
	code, mr := postMerge(t, srv, "/merge/continue", a.ID)
	if code != http.StatusConflict {
		t.Fatalf("continue before resolve: code=%d (want 409)", code)
	}
	e := mr.effective()
	if !e.Conflict || len(e.Conflicts) == 0 {
		t.Errorf("continue-before-resolve body: %+v (want conflict + list)", mr)
	}
	if _, ok := postMergeRaw(t, srv, "/merge/abort", a.ID); !ok {
		t.Fatal("abort failed")
	}
}

// TestMergeAbort_HTTP verifies /merge/abort tears down staging + unpauses the
// agent without moving trunk.
func TestMergeAbort_HTTP(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build feature")
	mgWriteCommit(t, mgr.Root(), "README.md", "# trunk\n", "trunk edits README")
	mgWriteCommit(t, a.Worktree, "README.md", "# agent\n", "agent edits README")
	if _, mr := postMerge(t, srv, "/merge", a.ID); !mr.Conflict {
		t.Fatal("setup: expected conflict")
	}
	before := trunkRef(t, mgr)
	_, ok := postMergeRaw(t, srv, "/merge/abort", a.ID)
	if !ok {
		t.Fatal("POST /merge/abort failed")
	}
	if agentMergePaused(t, srv, a.ID) {
		t.Error("agent still MergePaused after abort")
	}
	if trunkRef(t, mgr) != before {
		t.Error("trunk moved during abort")
	}
	if stagingExists(t, mgr.Root(), a.ID) {
		t.Error("staging worktree left after abort")
	}
}

// TestMergeStatus_HTTP verifies GET /merge?agent_id= reports the conflict state
// (200) during a merge and 404 when none is live.
func TestMergeStatus_HTTP(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build feature")
	mgWriteCommit(t, mgr.Root(), "README.md", "# trunk\n", "trunk")
	mgWriteCommit(t, a.Worktree, "README.md", "# agent\n", "agent")
	if _, mr := postMerge(t, srv, "/merge", a.ID); !mr.Conflict {
		t.Fatal("setup: expected conflict")
	}
	resp, err := http.Get(srv.URL + "/merge?agent_id=" + a.ID)
	if err != nil {
		t.Fatal(err)
	}
	var st mergeResp
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /merge status: code=%d (want 200)", resp.StatusCode)
	}
	if !st.Conflict || len(st.Conflicts) == 0 {
		t.Errorf("status body: %+v (want conflict + list)", st)
	}
	if _, ok := postMergeRaw(t, srv, "/merge/abort", a.ID); !ok {
		t.Fatal("abort failed")
	}
	resp2, err := http.Get(srv.URL + "/merge?agent_id=" + a.ID)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Errorf("GET /merge after abort: code=%d (want 404)", resp2.StatusCode)
	}
}

// TestMerge_NoGitIsolation_400 verifies /merge refuses when isolation is off.
func TestMerge_NoGitIsolation_400(t *testing.T) {
	c, _, cleanup := newStageCoord(t) // no git isolation
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a := c.agents.Register("claude", "s-a", "build feature")
	code, _ := postMerge(t, srv, "/merge", a.ID)
	if code != http.StatusBadRequest {
		t.Errorf("POST /merge without git isolation: code=%d (want 400)", code)
	}
}

// TestMerge_ResumeDoesNotReleaseMergePause is the load-bearing invariant of the
// three-pause-kind design: a manual operator Resume must NOT clear a merge-pause.
// A merge-paused agent is mid-merge; releasing it would let it keep committing to
// its branch while the merge is unresolved. Only MergeContinue/MergeAbort clear it.
func TestMerge_ResumeDoesNotReleaseMergePause(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build feature")
	mgWriteCommit(t, mgr.Root(), "README.md", "# trunk\n", "trunk edits README")
	mgWriteCommit(t, a.Worktree, "README.md", "# agent\n", "agent edits README")
	if _, mr := postMerge(t, srv, "/merge", a.ID); !mr.Conflict {
		t.Fatal("setup: expected conflict")
	}
	if !agentMergePaused(t, srv, a.ID) {
		t.Fatal("setup: agent not merge-paused after conflict")
	}
	// Operator tries a manual resume — must NOT release the merge-pause.
	resp, err := http.Post(srv.URL+"/agent/"+a.ID+"/resume", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manual resume status=%d (want 200; resume is still a success)", resp.StatusCode)
	}
	if !agentMergePaused(t, srv, a.ID) {
		t.Error("manual Resume cleared MergePaused — merge-pause must be released only by MergeContinue/MergeAbort")
	}
	// The gate must still deny with the merge-conflict reason, not allow.
	code, _, d := postHook(t, srv.URL, a.ID, "pre-write", a.Worktree+"/src/x.ts")
	if code != http.StatusOK || denyDecision(d) != "deny" {
		t.Errorf("post-resume gate: code=%d decision=%q (want deny)", code, denyDecision(d))
	}
	if r := denyReason(d); !contains(r, "merge conflict") {
		t.Errorf("post-resume deny reason=%q (want 'merge conflict')", r)
	}
	if _, ok := postMergeRaw(t, srv, "/merge/abort", a.ID); !ok {
		t.Fatal("abort failed")
	}
}

// TestMerge_ContinueRefusesWhenTrunkAdvanced exercises the advanceTrunk is-ancestor
// guard (invariant: trunk is never rewound). While a merge sits conflicted, trunk
// advances from outside; a subsequent /merge/continue must refuse (the staging
// merge commit is no longer a descendant of the new trunk tip) and trunk must NOT
// move backward to the staging commit.
func TestMerge_ContinueRefusesWhenTrunkAdvanced(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build feature")
	mgWriteCommit(t, mgr.Root(), "README.md", "# trunk\n", "trunk edits README")
	mgWriteCommit(t, a.Worktree, "README.md", "# agent\n", "agent edits README")
	if _, mr := postMerge(t, srv, "/merge", a.ID); !mr.Conflict {
		t.Fatal("setup: expected conflict")
	}

	// Trunk advances independently while the merge sits conflicted.
	mgWriteCommit(t, mgr.Root(), "OTHER.txt", "unrelated\n", "trunk advances independently")
	movedTrunk := trunkRef(t, mgr)

	// Resolve in staging + stage (continue owns the commit).
	staging := stagingWorktreeForAgent(t, mgr.Root(), a.ID)
	if err := os.WriteFile(filepath.Join(staging, "README.md"), []byte("# resolved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgRun(t, staging, "add", "README.md")

	code, mr := postMerge(t, srv, "/merge/continue", a.ID)
	if code != http.StatusInternalServerError {
		t.Fatalf("continue after trunk advanced: code=%d (want 500 ErrTrunkNotAncestor)", code)
	}
	if mr.effective().Done {
		t.Error("continue reported Done despite trunk-advanced guard")
	}
	// Trunk must remain at the externally-advanced tip — never rewound.
	if got := trunkRef(t, mgr); got != movedTrunk {
		t.Errorf("trunk rewound during guarded continue: got=%s want=%s", got, movedTrunk)
	}
	// Agent is still merge-paused (continue failed); abort to clean up.
	if _, ok := postMergeRaw(t, srv, "/merge/abort", a.ID); !ok {
		t.Fatal("abort failed")
	}
}

// --- merge-test helpers (not real tests) -----------------------------------

// postMergeRaw POSTs and returns (statusCode, ok=status<300).
func postMergeRaw(t *testing.T, srv *httptest.Server, path, agentID string) (int, bool) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"agent_id": agentID})
	resp, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, resp.StatusCode < 300
}

// stagingWorktreeForAgent returns the staging worktree path for an agent under root.
func stagingWorktreeForAgent(t *testing.T, root, agentID string) string {
	t.Helper()
	// <root>/.agentic/merge-<id>
	return filepath.Join(root, ".agentic", "merge-"+agentID)
}

// stagingExists reports whether the staging worktree dir exists.
func stagingExists(t *testing.T, root, agentID string) bool {
	t.Helper()
	_, err := os.Stat(stagingWorktreeForAgent(t, root, agentID))
	return err == nil
}

// busPath returns the coordinator's bus.jsonl path under a repo root.
// newCoordWithRepo opens the bus under the temp repo's .agentic dir.
func busPath(root string) string {
	return filepath.Join(root, ".agentic", "bus.jsonl")
}

// countBusEvents is defined in stage_test.go (signature: (t, busPath, want) int).
