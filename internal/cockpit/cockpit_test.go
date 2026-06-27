package cockpit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func TestShortID(t *testing.T) {
	// "agent_abcdef0123456789" is 22 chars; last 8 = "23456789".
	if got := shortID("agent_abcdef0123456789"); got != "23456789" {
		t.Fatalf("shortID = %q, want %q", got, "23456789")
	}
	if got := shortID("short"); got != "short" {
		t.Fatalf("shortID(short) = %q, want it unchanged", got)
	}
}

func TestTmuxNewWindowArgs(t *testing.T) {
	sr := SessionStart{AgentID: "agent_abcdef0123456789", Worktree: "/wt", Branch: "agent/agent_abcdef0123456789"}
	got := tmuxNewWindowArgs("127.0.0.1:7777", "claude", sr)
	want := []string{
		"new-window", "-P", "-F", "#{window_index}",
		"-t", "agentic",
		"-n", "23456789",
		"-c", "/wt",
		"-e", "AGENTIC_AGENT_ID=agent_abcdef0123456789",
		"-e", "AGENTIC_COORDINATOR=http://127.0.0.1:7777",
		"-e", "AGENTIC_VENDOR=claude",
		"-e", "AGENTIC_WORKTREE=/wt",
		"-e", "AGENTIC_BRANCH=agent/agent_abcdef0123456789",
		"claude",
	}
	if len(got) != len(want) {
		t.Fatalf("argv length = %d, want %d\n got=%v\nwant=%v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("argv[%d] = %q, want %q\n got=%v\nwant=%v", i, got[i], want[i], got, want)
		}
	}
}

func TestTmuxKillSelectNextArgs(t *testing.T) {
	if got := tmuxKillWindowArgs(3); len(got) != 3 || got[0] != "kill-window" || got[2] != "agentic:3" {
		t.Fatalf("tmuxKillWindowArgs(3) = %v", got)
	}
	if got := tmuxSelectWindowArgs(7); len(got) != 3 || got[0] != "select-window" || got[2] != "agentic:7" {
		t.Fatalf("tmuxSelectWindowArgs(7) = %v", got)
	}
	if got := tmuxNextWindowArgs(); len(got) != 4 || got[0] != "select-window" || got[3] != "-n" || got[2] != "agentic" {
		t.Fatalf("tmuxNextWindowArgs() = %v", got)
	}
}

func TestIndexByte(t *testing.T) {
	if i := indexByte([]byte("abc\ndef"), '\n'); i != 3 {
		t.Fatalf("indexByte = %d, want 3", i)
	}
	if i := indexByte([]byte("abcdef"), '\n'); i != -1 {
		t.Fatalf("indexByte = %d, want -1", i)
	}
}

func TestTailBusHistoryAndAppend(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bus.jsonl")
	// Pre-write two complete lines + a partial one (no trailing newline).
	if err := os.WriteFile(path, []byte("{\"type\":\"CLAIM\"}\n{\"type\":\"RELEASE\"}\npartial"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan string, 16)
	go tailBus(ctx, path, func(line string) { got <- line })

	// Expect the two complete history lines quickly.
	received := []string{}
	timeout := time.After(2 * time.Second)
	for len(received) < 2 {
		select {
		case line := <-got:
			received = append(received, line)
		case <-timeout:
			t.Fatalf("timed out waiting for history; got %v", received)
		}
	}
	sort.Strings(received)
	if received[0] != "{\"type\":\"CLAIM\"}" || received[1] != "{\"type\":\"RELEASE\"}" {
		t.Fatalf("history = %v", received)
	}

	// Append the rest of the partial line + a new complete one. The carry buffer
	// must join "partial" with "line\nc\n" → "partialline" then "c".
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("line\nc\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	want := []string{"partialline", "c"}
	for _, w := range want {
		select {
		case line := <-got:
			if line != w {
				t.Fatalf("appended line = %q, want %q", line, w)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %q (got so far: %v)", w, received)
		}
	}
}

func TestPaneMapRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "panes.json")
	pm := loadPanes(path) // missing file → empty map, no error
	if len(pm) != 0 {
		t.Fatalf("loadPanes missing file = %v, want empty", pm)
	}
	pm["agent_aaaa"] = 1
	pm["agent_bbbb"] = 2
	if err := pm.save(path); err != nil {
		t.Fatal(err)
	}
	got := loadPanes(path)
	if got["agent_aaaa"] != 1 || got["agent_bbbb"] != 2 {
		t.Fatalf("round trip = %v", got)
	}
}

// a minimal model for dispatchCommand tests: no live coordinator is contacted
// for the non-network branches (tabs, help, q, unknown, empty add).
func blankModel() Model {
	return Model{client: NewClient("127.0.0.1:9"), panes: paneMap{}}
}

func TestDispatchCommandTabsAndHelp(t *testing.T) {
	m := blankModel()
	for _, c := range []struct {
		line string
		tab  int
	}{
		{"1", tabFleet}, {"2", tabLeases}, {"3", tabBus},
	} {
		mm, cmd := m.dispatchCommand(c.line)
		if cmd != nil {
			t.Fatalf("%q: expected nil cmd, got %v", c.line, cmd)
		}
		if mm.(Model).tab != c.tab {
			t.Fatalf("%q: tab = %d, want %d", c.line, mm.(Model).tab, c.tab)
		}
	}

	// help sets status to the usage string, nil cmd.
	mm, cmd := m.dispatchCommand("help")
	if cmd != nil || mm.(Model).status != usage {
		t.Fatalf("help: status=%q cmd=%v", mm.(Model).status, cmd)
	}
}

func TestDispatchCommandUnknownAndEmptyAdd(t *testing.T) {
	m := blankModel()
	mm, cmd := m.dispatchCommand("frobnicate")
	if cmd != nil {
		t.Fatalf("unknown: expected nil cmd, got %v", cmd)
	}
	if !strings.Contains(mm.(Model).status, "unknown command") {
		t.Fatalf("unknown: status=%q", mm.(Model).status)
	}

	mm, cmd = m.dispatchCommand("add")
	if cmd != nil {
		t.Fatalf("empty add: expected nil cmd, got %v", cmd)
	}
	if !strings.Contains(mm.(Model).status, "usage: add") {
		t.Fatalf("empty add: status=%q", mm.(Model).status)
	}
}

func TestDispatchCommandQuit(t *testing.T) {
	m := blankModel()
	_, cmd := m.dispatchCommand("q")
	if cmd == nil {
		t.Fatalf("q: expected a command (tea.Quit), got nil")
	}
	// Executing the cmd should yield a tea.QuitMsg-ish message; tea.Quit returns a
	// cmd whose msg is a quitMsg. We only assert it is non-nil here (comparing
	// funcs is not possible), which is enough to confirm the quit path was taken.
	msg := cmd()
	if msg == nil {
		t.Fatalf("q: cmd() returned nil msg")
	}
	_ = tea.Quit // silence unused import if the linter ever complains
}

// --- MG guardrail controls --------------------------------------------------

// TestDispatchGuardrailRouting verifies the compose-bar parser routes the MG
// guardrail verbs to a non-nil command (i.e. the client call is dispatched) and
// that the bare-verb form with no agent selected sets a status hint instead of
// firing a request into the void.
func TestDispatchGuardrailRouting(t *testing.T) {
	m := blankModel()
	// With an explicit id, pause/resume dispatch a command.
	for _, line := range []string{"pause agent_12345678", "resume agent_12345678"} {
		_, cmd := m.dispatchCommand(line)
		if cmd == nil {
			t.Fatalf("%q: expected a non-nil cmd, got nil", line)
		}
	}
	// pause-all / resume-all always dispatch a command.
	for _, line := range []string{"pause-all", "resume-all", "pauseall", "resumeall"} {
		_, cmd := m.dispatchCommand(line)
		if cmd == nil {
			t.Fatalf("%q: expected a non-nil cmd, got nil", line)
		}
	}
	// Bare pause/resume with no agents in the fleet: no selection possible, so
	// the handler sets a status hint and returns a nil cmd (no request fired).
	for _, line := range []string{"pause", "resume", "p", "r"} {
		mm, cmd := m.dispatchCommand(line)
		if cmd != nil {
			t.Fatalf("%q: expected nil cmd (no selection), got %v", line, cmd)
		}
		if !strings.Contains(mm.(Model).status, "no agent selected") {
			t.Fatalf("%q: status=%q, want 'no agent selected'", line, mm.(Model).status)
		}
	}
}

// TestDispatchGuardrailSelectedRoutesWithFleet verifies the bare-verb form
// dispatches against the cursor-selected agent when the fleet is non-empty.
func TestDispatchGuardrailSelectedRoutesWithFleet(t *testing.T) {
	m := blankModel()
	m.agents = []Agent{{ID: "agent_abcdef0123456789", Vendor: "claude", Alive: true}}
	m.selected = 0
	for _, line := range []string{"pause", "resume"} {
		_, cmd := m.dispatchCommand(line)
		if cmd == nil {
			t.Fatalf("%q with selected agent: expected non-nil cmd, got nil", line)
		}
	}
}

// TestNormalModeGuardrailKeys verifies the normal-mode single-key shortcuts
// (p/r/P/R) route to the guardrail command factories, and that p/r with an
// empty fleet set the "no agent selected" status instead of dispatching.
func TestNormalModeGuardrailKeys(t *testing.T) {
	// Empty fleet: p and r set status, nil cmd.
	m := blankModel()
	for _, k := range []string{"p", "r"} {
		mm, cmd := m.handleNormal(keyMsg(k))
		if cmd != nil {
			t.Fatalf("key %q empty fleet: expected nil cmd, got %v", k, cmd)
		}
		if !strings.Contains(mm.(Model).status, "no agent selected") {
			t.Fatalf("key %q: status=%q", k, mm.(Model).status)
		}
	}
	// P and R (kill-switch) always dispatch even with an empty fleet.
	for _, k := range []string{"P", "R"} {
		_, cmd := m.handleNormal(keyMsg(k))
		if cmd == nil {
			t.Fatalf("key %q: expected non-nil cmd (kill-switch), got nil", k)
		}
	}
	// With a selected agent, p and r dispatch.
	m.agents = []Agent{{ID: "agent_abcdef0123456789", Vendor: "claude", Alive: true}}
	m.selected = 0
	for _, k := range []string{"p", "r"} {
		_, cmd := m.handleNormal(keyMsg(k))
		if cmd == nil {
			t.Fatalf("key %q with selection: expected non-nil cmd, got nil", k)
		}
	}
}

// TestGuardrailClientEndpoints stands up a fake coordinator and verifies the
// MG client methods hit the exact paths the real coordinator serves, with the
// agent_id baked into the URL. This catches path-shape regressions (e.g. a
// typo that would 404 against the real coordinator).
func TestGuardrailClientEndpoints(t *testing.T) {
	mux := http.NewServeMux()
	var got []string
	mux.HandleFunc("POST /agent/{agentID}/pause", func(w http.ResponseWriter, r *http.Request) {
		got = append(got, "pause:"+r.PathValue("agentID"))
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /agent/{agentID}/resume", func(w http.ResponseWriter, r *http.Request) {
		got = append(got, "resume:"+r.PathValue("agentID"))
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /pause-all", func(w http.ResponseWriter, r *http.Request) {
		got = append(got, "pause-all")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /resume-all", func(w http.ResponseWriter, r *http.Request) {
		got = append(got, "resume-all")
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Override the client base to the test server (NewClient prefixes http://).
	c := &Client{Base: srv.URL, HTTP: srv.Client()}
	if err := c.Pause("agent_abc"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if err := c.Resume("agent_abc"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if err := c.PauseAll(); err != nil {
		t.Fatalf("pause-all: %v", err)
	}
	if err := c.ResumeAll(); err != nil {
		t.Fatalf("resume-all: %v", err)
	}
	want := []string{"pause:agent_abc", "resume:agent_abc", "pause-all", "resume-all"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("endpoint order: got %v, want %v", got, want)
	}
}

// TestAgentsReturnsProtected verifies the Agents() client method surfaces the
// protected-path policy patterns the coordinator now returns alongside the
// fleet, so the TUI can render them.
func TestAgentsReturnsProtected(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agents", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"agents":[{"id":"agent_x","vendor":"claude","task_title":"t","stage":"edit","alive":true,"paused":true,"conflict_paused_on":"","cost_usd":1.25}],"protected":["^\\.git/","(^|/)\\.env$"]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &Client{Base: srv.URL, HTTP: srv.Client()}
	agents, prot, err := c.Agents()
	if err != nil {
		t.Fatalf("agents: %v", err)
	}
	if len(agents) != 1 || !agents[0].Paused || agents[0].CostUSD != 1.25 {
		t.Fatalf("agents parsed wrong: %+v", agents)
	}
	if len(prot) != 2 {
		t.Fatalf("protected: %v", prot)
	}
}

// TestStatusMarkAndCostStr covers the MG view helpers that render the fleet's
// STAT and $COST columns. Precedence: dead > operator-paused > conflict-paused
// > alive; cost is "-" for zero/unknown.
func TestStatusMarkAndCostStr(t *testing.T) {
	cases := []struct {
		a    Agent
		want string
	}{
		{Agent{Alive: false}, "○"},
		{Agent{Alive: true, Paused: true}, "⏸"},
		{Agent{Alive: true, ConflictPausedOn: "src/x"}, "⚠"},
		{Agent{Alive: true}, "●"},
		// paused takes precedence over conflict-paused (operator action wins).
		{Agent{Alive: true, Paused: true, ConflictPausedOn: "src/x"}, "⏸"},
	}
	for i, c := range cases {
		if got := statusMark(c.a); got != c.want {
			t.Fatalf("case %d: statusMark = %q, want %q", i, got, c.want)
		}
	}
	if got := costStr(0); got != "-" {
		t.Fatalf("costStr(0) = %q, want %q", got, "-")
	}
	if got := costStr(1.25); got != "$1.25" {
		t.Fatalf("costStr(1.25) = %q, want $1.25", got)
	}
}

// TestFleetViewRendersProtectedAndPause verifies the fleet view surfaces the
// protected-path policy line and that paused/conflict rows render without the
// view blowing up — a smoke test on the string formatting path.
func TestFleetViewRendersProtectedAndPause(t *testing.T) {
	m := blankModel()
	m.agents = []Agent{
		{ID: "agent_abcdef0123456789", Vendor: "claude", TaskTitle: "build auth", Stage: "edit", Alive: true},
		{ID: "agent_1111111111111111", Vendor: "claude", TaskTitle: "bill pay", Stage: "edit", Alive: true, Paused: true},
		{ID: "agent_2222222222222222", Vendor: "claude", TaskTitle: "refactor", Stage: "edit", Alive: true, ConflictPausedOn: "src/x"},
		{ID: "agent_3333333333333333", Vendor: "claude", TaskTitle: "done", Stage: "edit", Alive: false},
	}
	m.protected = []string{"^\\.git/", "(^|/)\\.env$"}
	out := m.fleetView()
	for _, want := range []string{"protected:", "⏸", "⚠", "○", "build auth"} {
		if !strings.Contains(out, want) {
			t.Fatalf("fleetView missing %q in:\n%s", want, out)
		}
	}
	// No agent in this fixture sets CostUSD, so the $COST column renders "-"
	// (costStr's zero/unknown marker) rather than a literal "$0.00".
	if !strings.Contains(out, "-") {
		t.Fatalf("fleetView should render '-' for zero cost:\n%s", out)
	}
}

// keyMsg builds a tea.KeyMsg for a literal key string, for normal-mode tests.
func keyMsg(s string) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

// --- M9 #9: Files tab / file-history ----------------------------------------

// TestDispatchFileHistoryRouting verifies `file <path>` / `files <path>` dispatch
// a non-nil command (the client call is fired), and that a bare `file` sets a
// usage status with a nil command instead of dispatching into the void.
func TestDispatchFileHistoryRouting(t *testing.T) {
	m := blankModel()
	for _, line := range []string{"file src/foo.go", "files src/foo.go", "file docs/note.md"} {
		mm, cmd := m.dispatchCommand(line)
		if cmd == nil {
			t.Fatalf("%q: expected non-nil cmd, got nil", line)
		}
		if !strings.Contains(mm.(Model).status, "loading") {
			t.Fatalf("%q: status=%q, want 'loading'", line, mm.(Model).status)
		}
	}
	// Bare `file` with no path: usage hint, no request fired.
	mm, cmd := m.dispatchCommand("file")
	if cmd != nil {
		t.Fatalf("bare file: expected nil cmd, got %v", cmd)
	}
	if !strings.Contains(mm.(Model).status, "usage: file") {
		t.Fatalf("bare file: status=%q, want 'usage: file'", mm.(Model).status)
	}
}

// TestNormalModeTabKey4 verifies the `4` normal-mode key + the `4` dispatch
// command both switch to the Files tab.
func TestNormalModeTabKey4(t *testing.T) {
	m := blankModel()
	mm, _ := m.handleNormal(keyMsg("4"))
	if mm.(Model).tab != tabFiles {
		t.Fatalf("normal `4`: tab=%d, want %d", mm.(Model).tab, tabFiles)
	}
	mm, _ = m.dispatchCommand("4")
	if mm.(Model).tab != tabFiles {
		t.Fatalf("dispatch `4`: tab=%d, want %d", mm.(Model).tab, tabFiles)
	}
}

// TestFileHistoryClientEndpoint stands up a fake coordinator serving
// GET /file-history and verifies the client hits it with the path query and
// parses the payload (snapshots + events) — catches path-shape regressions.
func TestFileHistoryClientEndpoint(t *testing.T) {
	mux := http.NewServeMux()
	var gotPath string
	mux.HandleFunc("GET /file-history", func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Query().Get("path")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"path":"src/foo.go","snapshots":[{"agent_id":"agent_abc","checkpoint":"deadbeef","present":true,"blob_sha":"cafebabe"}],"events":[{"type":"CLAIM","agent_id":"agent_abc","path":"src/foo.go"}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &Client{Base: srv.URL, HTTP: srv.Client()}
	fh, err := c.FileHistory("src/foo.go")
	if err != nil {
		t.Fatalf("FileHistory: %v", err)
	}
	if gotPath != "src/foo.go" {
		t.Fatalf("query path: %q, want src/foo.go", gotPath)
	}
	if fh.Path != "src/foo.go" || len(fh.Snapshots) != 1 || !fh.Snapshots[0].Present || fh.Snapshots[0].BlobSHA != "cafebabe" {
		t.Fatalf("parsed snapshots wrong: %+v", fh)
	}
	if len(fh.Events) != 1 || fh.Events[0].Type != "CLAIM" {
		t.Fatalf("parsed events wrong: %+v", fh.Events)
	}
}

// TestFileHistoryMsgUpdatesModel verifies Update on a fileHistoryMsg stores the
// timeline, switches to the Files tab, and sets the status; an error msg sets a
// status without blanking a prior timeline.
func TestFileHistoryMsgUpdatesModel(t *testing.T) {
	m := blankModel()
	fh := &FileHistory{Path: "src/x.go", Snapshots: []FileSnapshot{{AgentID: "agent_abc", Present: true, BlobSHA: "deadbeef"}}, Events: []BusEventLine{{Type: "CLAIM", AgentID: "agent_abc", Path: "src/x.go"}}}
	mm, _ := m.Update(fileHistoryMsg{fh: fh})
	mm2 := mm.(Model)
	if mm2.fileHist != fh || mm2.tab != tabFiles || !strings.Contains(mm2.status, "src/x.go") {
		t.Fatalf("success update: tab=%d status=%q fileHist=%v", mm2.tab, mm2.status, mm2.fileHist)
	}

	// Error path: status set, prior timeline retained. Start from a model that
	// already has a timeline loaded (m is a value type — Update returns a copy,
	// the receiver is not mutated — so set fileHist on m before the error Update).
	m.fileHist = fh
	mm, _ = m.Update(fileHistoryMsg{err: errors.New("boom")})
	mm2 = mm.(Model)
	if !strings.Contains(mm2.status, "file:") {
		t.Fatalf("error update: status=%q, want 'file:'", mm2.status)
	}
	if mm2.fileHist != fh {
		t.Fatalf("error update blanked a prior timeline")
	}
}

// TestFilesViewRenders verifies the Files tab renders the snapshot table +
// timeline when a file history is loaded, and the hint when none is loaded.
func TestFilesViewRenders(t *testing.T) {
	m := blankModel()
	// No timeline yet → hint.
	if out := m.filesView(); !strings.Contains(out, "no file timeline yet") {
		t.Fatalf("empty filesView:\n%s", out)
	}
	// Loaded → path, a Present snapshot row, and a CLAIM timeline entry.
	m.fileHist = &FileHistory{
		Path:      "src/foo.go",
		Snapshots: []FileSnapshot{{AgentID: "agent_abcdef0123456789", Checkpoint: "deadbeefcafef00d", Present: true, BlobSHA: "cafebabe12345678"}},
		Events:    []BusEventLine{{Type: "CLAIM", AgentID: "agent_abcdef0123456789", Path: "src/foo.go", Detail: "new lease"}},
	}
	out := m.filesView()
	for _, want := range []string{"file timeline", "src/foo.go", "✓", "CLAIM", "new lease"} {
		if !strings.Contains(out, want) {
			t.Fatalf("filesView missing %q in:\n%s", want, out)
		}
	}
	// An absent agent snapshot renders the ✗ marker.
	m.fileHist.Snapshots = append(m.fileHist.Snapshots, FileSnapshot{AgentID: "agent_1111111111111111", Checkpoint: "abc123", Present: false})
	if out := m.filesView(); !strings.Contains(out, "✗") {
		t.Fatalf("filesView missing absent-marker ✗:\n%s", out)
	}
}
