package coordinator

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hookURL builds the coordinator URL for a claude hook event.
func hookURL(base, agentID, event string) string {
	return base + "/hook/" + agentID + "/" + event
}

// postHook posts a claude-style hook payload and returns the response status,
// body, and the decoded deny JSON (when present).
func postHook(t *testing.T, base, agentID, event, file string) (int, string, map[string]any) {
	t.Helper()
	payload := map[string]any{
		"session_id": "s-test",
		"tool_name":  "Write",
		"tool_input": map[string]any{"file_path": file},
		"cwd":        "/ignored",
	}
	body, _ := json.Marshal(payload)
	resp, err := http.Post(hookURL(base, agentID, event), "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", event, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	var d map[string]any
	if len(out) > 0 {
		_ = json.Unmarshal(out, &d)
	}
	return resp.StatusCode, string(out), d
}

// denyDecision extracts the permissionDecision from a decoded hook deny JSON.
func denyDecision(d map[string]any) string {
	if d == nil {
		return ""
	}
	hs, _ := d["hookSpecificOutput"].(map[string]any)
	dec, _ := hs["permissionDecision"].(string)
	return dec
}

// TestHookPreWrite_AllowThenDeny is the M5 gate done-when via the hook surface:
// agent A's pre-write is allowed (200 empty); agent B's pre-write on the same
// path is denied with the claude deny JSON shape.
func TestHookPreWrite_AllowThenDeny(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "build auth")
	b, _ := c.StartSession("opencode", "s-b", "build billing")
	// Each agent writes within its OWN worktree, at the same repo-relative path.
	// The gate keys on the repo-relative path, so B's write conflicts with A's.
	rel := "src/auth/login.ts"
	aFile := filepath.Join(a.Worktree, rel)
	bFile := filepath.Join(b.Worktree, rel)

	code, body, d := postHook(t, srv.URL, a.ID, "pre-write", aFile)
	if code != http.StatusOK || denyDecision(d) == "deny" {
		t.Fatalf("A's first pre-write: code=%d body=%q decision=%q (want 200 allow)", code, body, denyDecision(d))
	}

	code, body, d = postHook(t, srv.URL, b.ID, "pre-write", bFile)
	if code != http.StatusOK || denyDecision(d) != "deny" {
		t.Fatalf("B's pre-write on same repo-relative path: code=%d body=%q decision=%q (want deny)", code, body, denyDecision(d))
	}
	// The deny reason must name the holder.
	hs, _ := d["hookSpecificOutput"].(map[string]any)
	reason, _ := hs["permissionDecisionReason"].(string)
	if !strings.Contains(reason, a.ID) {
		t.Fatalf("deny reason %q does not name holder %s", reason, a.ID)
	}
}

// TestHookPreWrite_UnknownAgentFailsClosed confirms an unregistered agent_id is
// denied (coordinator-reachable fail-closed).
func TestHookPreWrite_UnknownAgentFailsClosed(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	_, _, d := postHook(t, srv.URL, "agent_nope00000", "pre-write", "/tmp/x.go")
	if denyDecision(d) != "deny" {
		t.Fatalf("unknown agent: decision=%q want deny", denyDecision(d))
	}
}

// TestHookPreWrite_PathOutsideWorktreeDenied confirms a file_path that does not
// resolve under the agent's worktree is denied (no outside-isolation writes).
func TestHookPreWrite_PathOutsideWorktreeDenied(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "t")
	outside := filepath.Join(os.TempDir(), "elsewhere.go")
	_, _, d := postHook(t, srv.URL, a.ID, "pre-write", outside)
	if denyDecision(d) != "deny" {
		t.Fatalf("outside-worktree path: decision=%q want deny", denyDecision(d))
	}
}

// TestHookPreWrite_AbsolutePathCanonicalized confirms an absolute file_path
// under the worktree and the same path expressed repo-relative key to the SAME
// lease (the load-bearing abs-vs-rel fix): the second agent is denied either way.
func TestHookPreWrite_AbsolutePathCanonicalized(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "t")
	b, _ := c.StartSession("opencode", "s-b", "t")
	absFile := filepath.Join(a.Worktree, "src/x.ts")
	relFile := "src/x.ts"

	// A claims via the absolute form.
	_, _, da := postHook(t, srv.URL, a.ID, "pre-write", absFile)
	if denyDecision(da) == "deny" {
		t.Fatalf("A abs claim denied: %+v", da)
	}
	// B must be denied via the RELATIVE form (same key) — the abs-vs-rel fix.
	_, _, db := postHook(t, srv.URL, b.ID, "pre-write", relFile)
	if denyDecision(db) != "deny" {
		t.Fatalf("B rel-path claim: decision=%q want deny (abs-vs-rel key divergence!)", denyDecision(db))
	}
}

// TestHookPostWrite_RefreshesLeaseAndBumpsCheckpoint confirms the post-write
// hook refreshes the lease and bumps the M4 checkpoint counter enough that the
// runner produces an orphan ref containing the writes.
func TestHookPostWrite_RefreshesLeaseAndBumpsCheckpoint(t *testing.T) {
	c, mgr, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "build auth")
	for i := 1; i <= 5; i++ {
		rel := "src/auth/f" + itoa(i) + ".go"
		full := filepath.Join(a.Worktree, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte("package auth // "+rel+"\n"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if _, _, d := postHook(t, srv.URL, a.ID, "pre-write", full); denyDecision(d) == "deny" {
			t.Fatalf("pre-write %d denied", i)
		}
		if code, _, _ := postHook(t, srv.URL, a.ID, "post-write", full); code != http.StatusOK {
			t.Fatalf("post-write %d: code=%d", i, code)
		}
	}
	sha := pollCheckpoint(t, mgr, a.ID)
	// The snapshot must contain one of the written files.
	if _, err := runGit(mgr.Root(), "show", sha+":src/auth/f5.go"); err != nil {
		t.Fatalf("snapshot missing f5.go: %v", err)
	}
}

// TestHookSessionEnd_Releases confirms the session-end hook marks the agent
// dead and releases its leases.
func TestHookSessionEnd_Releases(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "t")
	file := filepath.Join(a.Worktree, "src/x.ts")
	postHook(t, srv.URL, a.ID, "pre-write", file) // claim

	// Agent holds a lease before end.
	held := c.heldPaths(a.ID)
	if len(held) == 0 {
		t.Fatal("expected A to hold a lease after pre-write")
	}
	code, _, _ := postHook(t, srv.URL, a.ID, "session-end", "")
	if code != http.StatusOK {
		t.Fatalf("session-end: code=%d", code)
	}
	agent, ok := c.agents.Get(a.ID)
	if !ok || agent.Alive {
		t.Fatalf("agent should be dead after session-end: %+v", agent)
	}
	if len(c.heldPaths(a.ID)) != 0 {
		t.Fatalf("leases should be released after session-end: %v", c.heldPaths(a.ID))
	}
}

// TestPostWrite_BumpsCounterOnErrNoLease is the S5 regression: the checkpoint
// write-counter must bump on EVERY valid post-write, including the ErrNoLease
// path (a write that landed in the gap between a lapsed lease and the next
// pre-write re-claim). The post-write hook fires only after a write succeeded,
// so there is fresh work to snapshot regardless of lease state. Without the
// reorder, this test would fail (counter stays 0 on ErrNoLease) and a gap-write
// would never be checkpointed.
func TestPostWrite_BumpsCounterOnErrNoLease(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()

	a, _ := c.StartSession("claude", "s-a", "t")
	if got := c.ckpt.peekWrites(a.ID); got != 0 {
		t.Fatalf("peekWrites before any post-write = %d, want 0", got)
	}
	// PostWrite on a path with NO active lease -> ErrNoLease, but the counter
	// must still bump (the write happened).
	err := c.PostWrite(a.ID, "src/gap.ts")
	if err != ErrNoLease {
		t.Fatalf("PostWrite with no lease: err=%v, want ErrNoLease", err)
	}
	if got := c.ckpt.peekWrites(a.ID); got != 1 {
		t.Fatalf("peekWrites after ErrNoLease post-write = %d, want 1 (counter must bump on the gap-write path)", got)
	}
}

// TestHookStatusLine_ReturnsStage confirms the statusline hook returns a plain
// text line containing the stage.
func TestHookStatusLine_ReturnsStage(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "t")
	c.SetStage(a.ID, "edit")

	payload := map[string]any{
		"model": map[string]any{"display_name": "Opus"},
		"cost":  map[string]any{"total_cost_usd": 0.42},
	}
	body, _ := json.Marshal(payload)
	resp, err := http.Post(hookURL(srv.URL, a.ID, "statusline"), "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("statusline POST: %v", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	s := string(out)
	if !strings.Contains(s, "edit") {
		t.Fatalf("statusline %q missing stage 'edit'", s)
	}
	if !strings.Contains(s, "Opus") {
		t.Fatalf("statusline %q missing model 'Opus'", s)
	}
	if !strings.Contains(s, "$0.42") {
		t.Fatalf("statusline %q missing cost $0.42", s)
	}
}

// runGit is a tiny helper for git invocations in tests.
func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	return string(out), err
}

// TestCanonicalizeHookPath_PathTraversal is the M2/M3 ship-blocker regression:
// an absolute path that escapes the worktree via ".." (e.g.
// /abs/worktree/../evil.go) must return ok=false, NOT a "../evil.go" key that
// would pass the gate. The old code EvalSymlinks'd the (non-existent) file,
// fell back to the literal path, and TrimPrefix yielded "../evil.go" which
// filepath.Clean does NOT collapse — so an out-of-worktree write was allowed.
func TestCanonicalizeHookPath_PathTraversal(t *testing.T) {
	wt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval tempdir: %v", err)
	}
	// Escaping absolute path: <wt>/../evil.go -> must be rejected.
	escape := filepath.Join(wt, "..", "evil.go")
	rel, ok := canonicalizeHookPath(escape, wt)
	if ok {
		t.Fatalf("escape path %q was accepted as %q — want rejected", escape, rel)
	}
	// Escaping relative path must also be rejected.
	if _, ok := canonicalizeHookPath("../evil.go", wt); ok {
		t.Fatal("relative ../evil.go was accepted — want rejected")
	}
	// Sanity: a legit in-worktree abs path is still accepted.
	legit := filepath.Join(wt, "src", "auth", "login.ts")
	rel, ok = canonicalizeHookPath(legit, wt)
	if !ok || rel != filepath.FromSlash("src/auth/login.ts") {
		t.Fatalf("legit abs path: ok=%v rel=%q (want src/auth/login.ts)", ok, rel)
	}
	// Sanity: a legit repo-relative path is still accepted.
	if rel, ok := canonicalizeHookPath("src/x.go", wt); !ok || rel != "src/x.go" {
		t.Fatalf("legit rel path: ok=%v rel=%q", ok, rel)
	}
}

// TestCanonicalizeHookPath_NewFileUnderWorktree confirms a NEW file (not yet on
// disk) inside the worktree is accepted and canonicalized to repo-relative —
// the case that broke the old EvalSymlinks-the-file approach (it failed and fell
// back to the literal path). The parent dir exists, so the fix resolves it.
func TestCanonicalizeHookPath_NewFileUnderWorktree(t *testing.T) {
	wt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval tempdir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wt, "src", "auth"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// File does NOT exist yet — but its parent dir does.
	newFile := filepath.Join(wt, "src", "auth", "new.ts")
	rel, ok := canonicalizeHookPath(newFile, wt)
	if !ok || rel != filepath.FromSlash("src/auth/new.ts") {
		t.Fatalf("new file under worktree: ok=%v rel=%q (want src/auth/new.ts)", ok, rel)
	}
}

// TestCanonicalizeHookPath_SymlinkedDirAbsAndRelMatch confirms a symlinked
// DIRECTORY inside the worktree (e.g. wt/src -> wt/packages, a monorepo layout)
// keys IDENTICALLY whether the input is the absolute form (claude) or the
// repo-relative form (other tools) — no abs-vs-rel lease divergence that would
// let two agents bypass the gate on the same physical file.
func TestCanonicalizeHookPath_SymlinkedDirAbsAndRelMatch(t *testing.T) {
	wt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval tempdir: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wt, "packages"), 0o755); err != nil {
		t.Fatalf("mkdir packages: %v", err)
	}
	// wt/src -> wt/packages (a symlinked dir, like a monorepo alias).
	if err := os.Symlink(filepath.Join(wt, "packages"), filepath.Join(wt, "src")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	absRel, absOK := canonicalizeHookPath(filepath.Join(wt, "src", "foo.ts"), wt)
	relRel, relOK := canonicalizeHookPath("src/foo.ts", wt)
	if !absOK || !relOK {
		t.Fatalf("symlinked dir: abs ok=%v rel ok=%v (both should be accepted)", absOK, relOK)
	}
	if absRel != relRel {
		t.Fatalf("symlinked dir key divergence: abs=%q rel=%q (must match or two agents bypass the gate)", absRel, relRel)
	}
	// Both should resolve through the symlink to packages/foo.ts.
	if absRel != filepath.FromSlash("packages/foo.ts") {
		t.Fatalf("symlinked dir: got %q, want packages/foo.ts", absRel)
	}
}

// TestCanonicalizeHookPath_SymlinkedLeafOutsideDenied confirms a symlinked FILE
// leaf that points OUTSIDE the worktree (e.g. wt/link -> /etc/passwd) is rejected
// — the write would otherwise follow the symlink out of isolation. The old code
// (EvalSymlinks the file) caught this; the parent-resolution rewrite must not
// regress it.
func TestCanonicalizeHookPath_SymlinkedLeafOutsideDenied(t *testing.T) {
	wt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval tempdir: %v", err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval outside tempdir: %v", err)
	}
	// Create the target so the symlink is non-dangling (the realistic case:
	// a repo that already contains a symlink to an outside file).
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write outside target: %v", err)
	}
	// wt/escape -> <outside>/secret (points outside the worktree).
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(wt, "escape")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, ok := canonicalizeHookPath(filepath.Join(wt, "escape"), wt); ok {
		t.Fatal("symlinked leaf pointing outside the worktree was accepted — want denied")
	}
	// Also cover the dangling-symlink case (target not on disk): a write would
	// still create the outside target, so it must be denied too.
	dangling := filepath.Join(wt, "dangling")
	if err := os.Symlink(filepath.Join(outside, "nope-not-created"), dangling); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, ok := canonicalizeHookPath(dangling, wt); ok {
		t.Fatal("dangling symlink pointing outside the worktree was accepted — want denied")
	}
	// Sanity: a symlinked leaf pointing INSIDE the worktree is allowed.
	if err := os.WriteFile(filepath.Join(wt, "real"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write real: %v", err)
	}
	if err := os.Symlink("real", filepath.Join(wt, "alias")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	rel, ok := canonicalizeHookPath(filepath.Join(wt, "alias"), wt)
	if !ok || rel != "alias" {
		t.Fatalf("symlinked leaf inside worktree: ok=%v rel=%q (want accepted as 'alias')", ok, rel)
	}
}

// TestHookPreWrite_PathTraversalDenied confirms the M2/M3 fix holds end-to-end:
// a pre-write hook with an escaping absolute path is denied as
// "outside this agent's worktree", not allowed.
func TestHookPreWrite_PathTraversalDenied(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "t")
	escape := filepath.Join(a.Worktree, "..", "evil.go")
	_, _, d := postHook(t, srv.URL, a.ID, "pre-write", escape)
	if denyDecision(d) != "deny" {
		t.Fatalf("escaping path: decision=%q want deny", denyDecision(d))
	}
}

// TestHookPreWrite_BodyCap_AllowsLargeWrite_DeniesHugeBody confirms the hook
// body cap (hookBodyLimit) is large enough for real claude writes — whose
// PreToolUse payload includes the FULL tool_input (Write's `content`,
// Edit's old/new strings, MultiEdit's edits array) — while still bounding a
// pathologically oversized body. A ~4 MiB legit write is ALLOWED (the old 64 KiB
// cap would have blocked it, breaking large writes on day one); a >8 MiB body
// is denied at decode.
func TestHookPreWrite_BodyCap_AllowsLargeWrite_DeniesHugeBody(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, _ := c.StartSession("claude", "s-a", "t")
	file := filepath.Join(a.Worktree, "src", "big.ts")

	// 4 MiB of legit file content — must be ALLOWED (real large write).
	largeContent := strings.Repeat("x", 4*1024*1024)
	payload := map[string]any{
		"tool_name":  "Write",
		"tool_input": map[string]any{"file_path": file, "content": largeContent},
	}
	body, _ := json.Marshal(payload)
	resp, err := http.Post(hookURL(srv.URL, a.ID, "pre-write"), "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("POST large: %v", err)
	}
	out, _ := io.ReadAll(resp.Body)
	var d map[string]any
	_ = json.Unmarshal(out, &d)
	if resp.StatusCode != http.StatusOK || denyDecision(d) == "deny" {
		t.Fatalf("4 MiB legit write: code=%d body=%q — want 200 allow (body cap too small for real writes?)", resp.StatusCode, out)
	}
	resp.Body.Close()

	// >8 MiB body — must be DENIED at decode (pathological / DoS).
	hugeContent := strings.Repeat("y", int(hookBodyLimit)+1024)
	hugePayload := map[string]any{
		"tool_name":  "Write",
		"tool_input": map[string]any{"file_path": file, "content": hugeContent},
	}
	hugeBody, _ := json.Marshal(hugePayload)
	resp2, err := http.Post(hookURL(srv.URL, a.ID, "pre-write"), "application/json", bytes.NewReader(hugeBody))
	if err != nil {
		t.Fatalf("POST huge: %v", err)
	}
	defer resp2.Body.Close()
	out2, _ := io.ReadAll(resp2.Body)
	var d2 map[string]any
	_ = json.Unmarshal(out2, &d2)
	if denyDecision(d2) != "deny" {
		t.Fatalf(">8 MiB body: decision=%q want deny (body cap not enforced?)", denyDecision(d2))
	}
}
