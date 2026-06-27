package coordinator

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/buildwright/agentic-terminal/internal/store"
)

// stage_test.go covers the M7 stage-inference FSM: the pure inferStage mapping,
// feedStage's transition-only emit semantics, and the hook path's non-gating
// branch (Bash/TodoWrite feed stage + allow without running the gate).

func TestInferStage(t *testing.T) {
	cases := []struct {
		cur, tool, cmd, want string
	}{
		// Read-family → explore.
		{"explore", "Read", "", "explore"},
		{"edit", "Grep", "", "explore"}, // re-read drops back to explore
		{"explore", "Glob", "", "explore"},
		{"explore", "LS", "", "explore"},
		// TodoWrite / Task → plan.
		{"explore", "TodoWrite", "", "plan"},
		{"explore", "Task", "", "plan"},
		// Writes → edit.
		{"explore", "Write", "", "edit"},
		{"plan", "Edit", "", "edit"},
		{"explore", "MultiEdit", "", "edit"},
		{"explore", "NotebookEdit", "", "edit"},
		// Bash with a test runner → test regardless of current stage.
		{"explore", "Bash", "go test ./...", "test"},
		{"explore", "Bash", "npm test", "test"},
		{"explore", "Bash", "pytest -x", "test"},
		{"edit", "Bash", "cargo test", "test"},
		{"explore", "Bash", "jest src/foo.test.ts", "test"},
		{"explore", "Bash", "cd pkg && go test ./...", "test"},
		// Bash non-test: explore stays explore; edit/plan/test → test (build/run).
		{"explore", "Bash", "ls -la", "explore"},
		{"explore", "Bash", "git status", "explore"},
		{"edit", "Bash", "npm run build", "test"},
		{"plan", "Bash", "echo hi", "test"},
		// "go vet" is static analysis, NOT a test run → no test signal.
		{"explore", "Bash", "go vet ./...", "explore"},
		// A runner word buried in a path ARGUMENT must NOT count (command-position
		// bounding): "cat my_test.go", "cat jest.config.js", "ls pytest_results.txt",
		// "grep mocha README" are reads/greps, not test runs.
		{"explore", "Bash", "cat my_test.go", "explore"},
		{"explore", "Bash", "cat jest.config.js", "explore"},
		{"explore", "Bash", "ls pytest_results.txt", "explore"},
		{"explore", "Bash", "grep mocha README.md", "explore"},
		// Unknown / no-signal tools → "" (caller leaves stage alone).
		{"edit", "WebFetch", "", ""},
		{"explore", "ExitTools", "", ""},
		{"edit", "", "", ""},
	}
	for i, c := range cases {
		got := inferStage(c.cur, c.tool, c.cmd)
		if got != c.want {
			t.Fatalf("case %d: inferStage(%q,%q,%q) = %q, want %q", i, c.cur, c.tool, c.cmd, got, c.want)
		}
	}
}

// newStageCoord builds a coordinator backed by a SQLite db + bus at known paths
// (no repo — stage tests don't need worktrees) so we can read bus.jsonl back to
// assert EvStage emission.
func newStageCoord(t *testing.T) (*Coordinator, string, func()) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "coord.db")
	busPath := filepath.Join(dir, "bus.jsonl")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	bus, err := OpenBus(busPath)
	if err != nil {
		t.Fatalf("open bus: %v", err)
	}
	c := New(store.New(db), bus, Config{LeaseTTL: 5 * time.Minute})
	return c, busPath, func() { bus.Close(); db.Close() }
}

// TestFeedStageEmitsOnTransition verifies feedStage advances the stage and writes
// an EvStage bus line ONLY on an actual transition (not on a same-stage feed).
func TestFeedStageEmitsOnTransition(t *testing.T) {
	c, busPath, cleanup := newStageCoord(t)
	defer cleanup()
	a := c.agents.Register("claude", "s-a", "build auth") // default stage = explore

	// explore → plan (TodoWrite).
	if got := c.feedStage(a.ID, "TodoWrite", ""); got != "plan" {
		t.Fatalf("feedStage TodoWrite: got %q, want plan", got)
	}
	if agentSnapshot(c, a.ID).Stage != "plan" {
		t.Fatalf("stage after TodoWrite: %q, want plan", agentSnapshot(c, a.ID).Stage)
	}
	// plan → edit (Write).
	if got := c.feedStage(a.ID, "Write", ""); got != "edit" {
		t.Fatalf("feedStage Write: got %q, want edit", got)
	}
	// edit → test (Bash test runner).
	if got := c.feedStage(a.ID, "Bash", "go test ./..."); got != "test" {
		t.Fatalf("feedStage Bash test: got %q, want test", got)
	}
	// test → test (another Bash test run): NO transition → no new EvStage.
	before := countBusEvents(t, busPath, EvStage)
	if got := c.feedStage(a.ID, "Bash", "pytest"); got != "test" {
		t.Fatalf("feedStage Bash test #2: got %q, want test", got)
	}
	after := countBusEvents(t, busPath, EvStage)
	if after != before {
		t.Fatalf("same-stage feed emitted EvStage: before=%d after=%d (no-op must not emit)", before, after)
	}

	// Three transitions so far (explore→plan, plan→edit, edit→test) → 3 EvStage.
	if got := countBusEvents(t, busPath, EvStage); got != 3 {
		t.Fatalf("EvStage count: got %d, want 3", got)
	}
}

// TestFeedStageUnknownAgentNoOp verifies an unknown agent feeds nothing and emits
// nothing (feedStage must not panic or write a bus line for a missing agent).
func TestFeedStageUnknownAgentNoOp(t *testing.T) {
	c, busPath, cleanup := newStageCoord(t)
	defer cleanup()
	if got := c.feedStage("agent_nope", "Write", ""); got != "" {
		t.Fatalf("feedStage unknown: got %q, want \"\"", got)
	}
	if got := countBusEvents(t, busPath, EvStage); got != 0 {
		t.Fatalf("unknown agent emitted %d EvStage, want 0", got)
	}
}

// TestFeedStageUnknownToolNoOp verifies a no-signal tool leaves the stage alone
// and emits nothing.
func TestFeedStageUnknownToolNoOp(t *testing.T) {
	c, _, cleanup := newStageCoord(t)
	defer cleanup()
	a := c.agents.Register("claude", "s-a", "build auth")
	if got := c.feedStage(a.ID, "WebFetch", ""); got != "explore" {
		t.Fatalf("feedStage WebFetch: got %q, want explore (unchanged)", got)
	}
	if agentSnapshot(c, a.ID).Stage != "explore" {
		t.Fatalf("stage changed on no-signal tool: %q", agentSnapshot(c, a.ID).Stage)
	}
}

// TestHookPreWrite_NonGatingFeedsStage verifies the M7 hook branch: a TodoWrite
// or Bash pre-write hook is ALLOWED (200 empty) WITHOUT running the lease gate
// and feeds the stage FSM. A Bash test command sets stage=test; TodoWrite sets
// stage=plan.
func TestHookPreWrite_NonGatingFeedsStage(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()
	a, _ := c.StartSession("claude", "s-a", "build auth")

	// TodoWrite → plan, allowed (200 empty body), no gate (no file_path).
	todoPayload := map[string]any{
		"session_id": "s-a",
		"tool_name":  "TodoWrite",
		"tool_input": map[string]any{"todos": []any{}},
		"cwd":        a.Worktree,
	}
	todoBytes, _ := json.Marshal(todoPayload)
	resp, err := http.Post(srv.URL+"/hook/"+a.ID+"/pre-write", "application/json", bytes.NewReader(todoBytes))
	if err != nil {
		t.Fatalf("TodoWrite pre-write POST: %v", err)
	}
	out, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(out) != 0 {
		t.Fatalf("TodoWrite pre-write: code=%d body=%q (want 200 empty, no gate)", resp.StatusCode, string(out))
	}
	if agentSnapshot(c, a.ID).Stage != "plan" {
		t.Fatalf("after TodoWrite: stage=%q, want plan", agentSnapshot(c, a.ID).Stage)
	}

	// Bash test runner → test, allowed (no gate). Send the command via tool_input.
	bashPayload := map[string]any{
		"session_id": "s-a",
		"tool_name":  "Bash",
		"tool_input": map[string]any{"command": "go test ./..."},
		"cwd":        a.Worktree,
	}
	bashBytes, _ := json.Marshal(bashPayload)
	resp, err = http.Post(srv.URL+"/hook/"+a.ID+"/pre-write", "application/json", bytes.NewReader(bashBytes))
	if err != nil {
		t.Fatalf("Bash pre-write POST: %v", err)
	}
	out, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || len(out) != 0 {
		t.Fatalf("Bash pre-write: code=%d body=%q (want 200 empty, no gate)", resp.StatusCode, string(out))
	}
	if agentSnapshot(c, a.ID).Stage != "test" {
		t.Fatalf("after Bash test: stage=%q, want test", agentSnapshot(c, a.ID).Stage)
	}
}

// --- bus helpers -------------------------------------------------------------

// countBusEvents counts bus.jsonl lines whose "type" equals want.
func countBusEvents(t *testing.T, busPath, want string) int {
	t.Helper()
	data, err := os.ReadFile(busPath)
	if err != nil {
		t.Fatalf("read bus: %v", err)
	}
	n := 0
	for _, line := range splitLines(string(data)) {
		if line == "" {
			continue
		}
		var ev struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == want {
			n++
		}
	}
	return n
}

func splitLines(s string) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == '\n' {
			out = append(out, cur)
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
