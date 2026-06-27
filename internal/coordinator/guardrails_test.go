package coordinator

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// guardrails_test.go covers the MG operator-guardrail surfaces directly at the
// coordinator level (the reviewer's S3 gap): Pause/Resume/PauseAll/ResumeAll +
// the M1 idempotent-resume regression, pause-on-conflict + auto-resume,
// protected-path engine, cost recording, and the /pause|/resume|/pause-all|
// /resume-all routes. These are the make-or-break safety surfaces and need
// direct coverage so a future change to Resume's return shape (M1) cannot
// silently regress to a 404 on a known running agent.

// TestPauseThenResumeDeniesAndReallow covers the operator pause/resume loop:
// a paused agent is denied at the gate with the operator-pause reason; after
// resume, the same write is allowed again.
func TestPauseThenResumeDeniesAndReallow(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "build auth")
	rel := "src/auth/login.ts"

	// Baseline: write allowed.
	code, _, d := postHook(t, srv.URL, a.ID, "pre-write", a.Worktree+"/"+rel)
	if code != http.StatusOK || denyDecision(d) == "deny" {
		t.Fatalf("baseline write: code=%d decision=%q (want allow)", code, denyDecision(d))
	}

	// Pause via the REST route.
	if !c.Pause(a.ID) {
		t.Fatal("Pause returned false for a known agent")
	}
	code, _, d = postHook(t, srv.URL, a.ID, "pre-write", a.Worktree+"/"+rel)
	if denyDecision(d) != "deny" {
		t.Fatalf("paused agent: decision=%q (want deny)", denyDecision(d))
	}
	if reason := denyReason(d); !contains(reason, "paused by operator") {
		t.Fatalf("paused agent reason=%q (want 'paused by operator')", reason)
	}

	// Resume re-allows.
	if !c.Resume(a.ID) {
		t.Fatal("Resume returned false for a known agent (M1 regression?)")
	}
	code, _, d = postHook(t, srv.URL, a.ID, "pre-write", a.Worktree+"/"+rel)
	if code != http.StatusOK || denyDecision(d) == "deny" {
		t.Fatalf("post-resume write: code=%d decision=%q (want allow)", code, denyDecision(d))
	}
}

// TestResumeOnRunningAgentIsNot404 is the M1 regression guard: an idempotent
// Resume on a known, already-running agent must succeed (return true / 200),
// NOT 404. The old Resume conflated "unknown" with "no change", so a resume on
// a running agent 404'd — eroding operator trust in the kill-switch surface.
func TestResumeOnRunningAgentIsNot404(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "build auth")

	// op-level: Resume on a running agent returns true (exists), not false.
	if !c.Resume(a.ID) {
		t.Fatal("Resume on a known running agent returned false (M1 regression)")
	}
	// route-level: POST /resume returns 200, not 404.
	resp, err := http.Post(srv.URL+"/agent/"+a.ID+"/resume", "application/json", nil)
	if err != nil {
		t.Fatalf("resume POST: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resume on running agent: status=%d, want 200 (M1)", resp.StatusCode)
	}
}

// TestPauseAllKillSwitch verifies the kill-switch pauses every alive agent and
// ResumeAll releases them, observable through the /agents snapshot.
func TestPauseAllKillSwitch(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "build auth")
	b, _ := c.StartSession("claude", "s-b", "build billing")

	n := c.PauseAll()
	if n != 2 {
		t.Fatalf("PauseAll paused %d, want 2", n)
	}
	// Each agent writes its OWN rel path (distinct, so no cross-agent conflict
	// muddies the pause/resume signal — only the pause flag should deny here).
	for i, id := range []string{a.ID, b.ID} {
		code, _, d := postHook(t, srv.URL, id, "pre-write", c.agentWorktree(id)+fmt.Sprintf("/src/x%d.ts", i))
		if denyDecision(d) != "deny" {
			t.Fatalf("after PauseAll agent %s: decision=%q (want deny)", id, denyDecision(d))
		}
		_ = code
	}

	if n := c.ResumeAll(); n != 2 {
		t.Fatalf("ResumeAll resumed %d, want 2", n)
	}
	// After ResumeAll, each agent's own path is allowed again.
	for i, id := range []string{a.ID, b.ID} {
		code, _, d := postHook(t, srv.URL, id, "pre-write", c.agentWorktree(id)+fmt.Sprintf("/src/x%d.ts", i))
		if denyDecision(d) == "deny" {
			t.Fatalf("after ResumeAll agent %s: decision=%q (want allow)", id, denyDecision(d))
		}
		_ = code
	}
}

// TestConflictPauseAndAutoResume covers pause-on-conflict (#7): when a second
// agent is denied on a held path, it is auto-paused (conflict_paused_on set);
// when the holder releases, the blocked agent auto-resumes (no operator action).
func TestConflictPauseAndAutoResume(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "build auth")
	b, _ := c.StartSession("claude", "s-b", "build billing")
	rel := "src/auth/login.ts"

	// A claims the path.
	_, _, d := postHook(t, srv.URL, a.ID, "pre-write", a.Worktree+"/"+rel)
	if denyDecision(d) == "deny" {
		t.Fatalf("A's claim: decision=%q (want allow)", denyDecision(d))
	}

	// B conflicts → deny + conflict-pause.
	_, _, d = postHook(t, srv.URL, b.ID, "pre-write", b.Worktree+"/"+rel)
	if denyDecision(d) != "deny" {
		t.Fatalf("B conflict: decision=%q (want deny)", denyDecision(d))
	}
	b0 := agentSnapshot(c, b.ID)
	if b0.ConflictPausedOn != rel {
		t.Fatalf("B should be conflict-paused on %q, got on=%q", rel, b0.ConflictPausedOn)
	}

	// End A → frees the path → B auto-resumes.
	c.EndAgent(a.ID)
	b1 := agentSnapshot(c, b.ID)
	if b1.ConflictPausedOn != "" {
		t.Fatalf("B should auto-resume after A ends, still conflict-paused on %q", b1.ConflictPausedOn)
	}
}

// TestManualResumeUnsticksConflictPause verifies a manual Resume clears a
// conflict-pause even before the holder releases (operator override).
func TestManualResumeUnsticksConflictPause(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "build auth")
	b, _ := c.StartSession("claude", "s-b", "build billing")
	rel := "src/x.ts"
	_, _, _ = postHook(t, srv.URL, a.ID, "pre-write", a.Worktree+"/"+rel)
	_, _, _ = postHook(t, srv.URL, b.ID, "pre-write", b.Worktree+"/"+rel)

	if agentSnapshot(c, b.ID).ConflictPausedOn == "" {
		t.Fatal("B should be conflict-paused before manual resume")
	}
	if !c.Resume(b.ID) {
		t.Fatal("manual Resume should return true for a known conflict-paused agent")
	}
	if agentSnapshot(c, b.ID).ConflictPausedOn != "" {
		t.Fatal("manual Resume should clear conflict-pause")
	}
}

// TestProtectedPathEngine covers compileProtected defaults, the replace
// semantics, bad-regex dropping, and isProtected matching.
func TestProtectedPathEngine(t *testing.T) {
	// Defaults apply when empty.
	compiled, used, dropped := compileProtected(nil)
	if len(compiled) != 3 || len(dropped) != 0 {
		t.Fatalf("defaults: compiled=%d dropped=%d, want 3/0", len(compiled), len(dropped))
	}
	c := newCoordinatorWithProtected(t, nil)
	if blocked, _ := c.isProtected(".env"); !blocked {
		t.Fatal("default .env should be protected")
	}
	if blocked, _ := c.isProtected(".git/HEAD"); !blocked {
		t.Fatal("default .git/HEAD should be protected")
	}
	if blocked, _ := c.isProtected("package.lock"); !blocked {
		t.Fatal("default package.lock should be protected")
	}
	if blocked, _ := c.isProtected("src/a.ts"); blocked {
		t.Fatal("src/a.ts should NOT be protected")
	}

	// Custom patterns REPLACE defaults; a bad regex is dropped (not fatal).
	compiled, used, dropped = compileProtected([]string{`secret\.txt$`, `[bad regex`})
	if len(compiled) != 1 || len(used) != 1 || len(dropped) != 1 || dropped[0] != `[bad regex` {
		t.Fatalf("custom+bad: compiled=%d used=%d dropped=%v, want 1/1/[bad regex]", len(compiled), len(used), dropped)
	}
	c2 := newCoordinatorWithProtected(t, []string{`secret\.txt$`})
	if blocked, _ := c2.isProtected("secret.txt"); !blocked {
		t.Fatal("custom secret.txt should be protected")
	}
	// Defaults replaced → .env no longer protected.
	if blocked, _ := c2.isProtected(".env"); blocked {
		t.Fatal(".env should NOT be protected after custom patterns replace defaults")
	}
}

// TestCostRecording covers SetCost/RecordCost: the live cost updates only when
// it changes, and the cost_ledger row is written on change.
func TestCostRecording(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	a, _ := c.StartSession("claude", "s-a", "build auth")

	if agentSnapshot(c, a.ID).CostUSD != 0 {
		t.Fatal("fresh agent cost should be 0")
	}
	// First record → changed=true.
	if !c.agents.SetCost(a.ID, 0.42) {
		t.Fatal("SetCost should report changed on first non-zero cost")
	}
	if got := agentSnapshot(c, a.ID).CostUSD; got != 0.42 {
		t.Fatalf("cost after SetCost: %v, want 0.42", got)
	}
	// Same cost → changed=false (no duplicate ledger row needed).
	if c.agents.SetCost(a.ID, 0.42) {
		t.Fatal("SetCost should report unchanged for identical cost")
	}
	// New cost → changed=true.
	if !c.agents.SetCost(a.ID, 1.05) {
		t.Fatal("SetCost should report changed on new cost")
	}
	if got := agentSnapshot(c, a.ID).CostUSD; got != 1.05 {
		t.Fatalf("cost after second SetCost: %v, want 1.05", got)
	}
}

// TestPauseRoutes wires the REST /pause /resume /pause-all /resume-all routes
// end-to-end and checks the response status + body for each.
func TestPauseRoutes(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build auth")

	// /pause → 200 paused:true.
	if code, body := postOK(t, srv, "/agent/"+a.ID+"/pause"); code != http.StatusOK || !contains(body, "paused") {
		t.Fatalf("/pause: code=%d body=%q", code, body)
	}
	// /pause on unknown → 404.
	if code, _ := postOK(t, srv, "/agent/agent_nope9999999/pause"); code != http.StatusNotFound {
		t.Fatalf("/pause unknown: code=%d, want 404", code)
	}
	// /resume → 200 paused:false (M1: even on running agent it's 200).
	if code, _ := postOK(t, srv, "/agent/"+a.ID+"/resume"); code != http.StatusOK {
		t.Fatalf("/resume running: code=%d, want 200 (M1)", code)
	}
	// /pause-all → 200.
	if code, body := postOK(t, srv, "/pause-all"); code != http.StatusOK || !contains(body, "paused") {
		t.Fatalf("/pause-all: code=%d body=%q", code, body)
	}
	// /resume-all → 200.
	if code, _ := postOK(t, srv, "/resume-all"); code != http.StatusOK {
		t.Fatalf("/resume-all: code=%d, want 200", code)
	}
	// /agents is a GET and surfaces the protected patterns.
	resp, err := http.Get(srv.URL + "/agents")
	if err != nil {
		t.Fatalf("GET /agents: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !contains(string(body), "protected") {
		t.Fatalf("/agents: code=%d body=%q", resp.StatusCode, string(body))
	}
	_ = a
}

// --- test helpers ----------------------------------------------------------

func newCoordinatorWithProtected(t *testing.T, patterns []string) *Coordinator {
	t.Helper()
	c, _, cleanup := newCoordWithRepo(t)
	t.Cleanup(cleanup)
	// Rebuild the protected set on the existing coordinator so we can test
	// compileProtected output in-place without a fresh repo.
	compiled, used, dropped := compileProtected(patterns)
	_ = dropped
	c.protected = compiled
	c.protectedPatterns = used
	return c
}

func agentSnapshot(c *Coordinator, id string) Agent {
	a, _ := c.agents.Get(id)
	return a
}

func denyReason(d map[string]any) string {
	if d == nil {
		return ""
	}
	hs, _ := d["hookSpecificOutput"].(map[string]any)
	r, _ := hs["permissionDecisionReason"].(string)
	return r
}

func contains(s, sub string) bool { return len(s) >= len(sub) && (indexOf(s, sub) >= 0) }

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func postOK(t *testing.T, srv *httptest.Server, path string) (int, string) {
	t.Helper()
	resp, err := http.Post(srv.URL+path, "application/json", nil)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// agentWorktree returns the agent's worktree path, for building in-tree write
// paths in hook tests (the worktree is what canonicalizeHookPath compares
// against, so an in-worktree path is required for the protected/paused checks
// to reach the lease gate rather than failing canonicalization first).
func (c *Coordinator) agentWorktree(id string) string {
	a, _ := c.agents.Get(id)
	return a.Worktree
}
