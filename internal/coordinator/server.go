package coordinator

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildwright/agentic-terminal/internal/git"
)

// Routes returns the HTTP mux exposing the coordinator's surface. If mcp is
// non-nil it is mounted at /mcp so a single port serves both the REST surface
// and the MCP streamable-HTTP endpoint used by the CLI adapters.
func (c *Coordinator) Routes(mcp http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/session/start", c.handleSessionStart)
	mux.HandleFunc("/session/heartbeat", c.handleHeartbeat)
	mux.HandleFunc("/session/end", c.handleSessionEnd)
	mux.HandleFunc("/gate/pre-write", c.handlePreWrite)
	mux.HandleFunc("/gate/post-write", c.handlePostWrite)
	mux.HandleFunc("/lease/release", c.handleLeaseRelease)
	mux.HandleFunc("/agents", c.handleListAgents)
	mux.HandleFunc("/leases", c.handleListLeases)
	// MG operator guardrails: per-agent pause/resume + kill-switch pause-all/resume-all.
	mux.HandleFunc("POST /agent/{agentID}/pause", c.handlePause)
	mux.HandleFunc("POST /agent/{agentID}/resume", c.handleResume)
	mux.HandleFunc("POST /pause-all", c.handlePauseAll)
	mux.HandleFunc("POST /resume-all", c.handleResumeAll)
	// M9 merge surface: merge an agent's branch into trunk + continue/abort/status.
	mux.HandleFunc("POST /merge", c.handleMerge)
	mux.HandleFunc("POST /merge/continue", c.handleMergeContinue)
	mux.HandleFunc("POST /merge/abort", c.handleMergeAbort)
	mux.HandleFunc("GET /merge", c.handleMergeStatus)
	// M9 time-travel (#9): per-file timeline from checkpoint orphan refs + bus.
	mux.HandleFunc("GET /file-history", c.handleFileHistory)
	// Fleet event bus tail: the full append-order event log (CLAIM/RELEASE/WARN/
	// MERGE/STAGE/…), for the native app's Bus inspector. Read-only, wraps Bus.Scan.
	mux.HandleFunc("GET /bus", c.handleBus)
	// claude code HTTP hooks (agent_id baked into the path by the adapter).
	mux.HandleFunc("POST /hook/{agentID}/pre-write", c.handleHookPreWrite)
	mux.HandleFunc("POST /hook/{agentID}/post-write", c.handleHookPostWrite)
	mux.HandleFunc("POST /hook/{agentID}/session-start", c.handleHookSessionStart)
	mux.HandleFunc("POST /hook/{agentID}/session-end", c.handleHookSessionEnd)
	mux.HandleFunc("POST /hook/{agentID}/statusline", c.handleHookStatusLine)
	if mcp != nil {
		mux.Handle("/mcp", mcp)
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	return mux
}

// --- request / response shapes --------------------------------------------

type sessionStartReq struct {
	Vendor        string `json:"vendor"`
	NativeSession string `json:"native_session_id"`
	TaskTitle     string `json:"task_title"`
}

type sessionStartResp struct {
	AgentID        string `json:"agent_id"`
	Worktree       string `json:"worktree,omitempty"`        // absolute path when isolation enabled
	Branch         string `json:"branch,omitempty"`          // agent/<id>
	MCPEndpoint    string `json:"mcp_endpoint,omitempty"`    // http://127.0.0.1:7777/mcp
	ScratchpadPath string `json:"scratchpad_path,omitempty"` // shared intent doc
}

type heartbeatReq struct {
	AgentID string `json:"agent_id"`
	Stage   string `json:"stage,omitempty"`
}

type sessionEndReq struct {
	AgentID string `json:"agent_id"`
}

type preWriteReq struct {
	AgentID  string `json:"agent_id"`
	Tool     string `json:"tool"`
	FilePath string `json:"file_path"`
}

type preWriteResp struct {
	Decision GateDecision `json:"decision"`
	Holder   string       `json:"holder,omitempty"`
	Reason   string       `json:"reason,omitempty"`
}

type postWriteReq struct {
	AgentID  string `json:"agent_id"`
	FilePath string `json:"file_path"`
}

type leaseReleaseReq struct {
	AgentID  string `json:"agent_id"`
	FilePath string `json:"file_path"`
}

// --- handlers --------------------------------------------------------------

func (c *Coordinator) handleSessionStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req sessionStartReq
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	a, err := c.StartSession(req.Vendor, req.NativeSession, req.TaskTitle)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	resp := sessionStartResp{AgentID: a.ID, Worktree: a.Worktree, Branch: a.Branch}
	if ep := c.MCPEndpoint(); ep != "" {
		resp.MCPEndpoint = ep
	}
	if sp := c.ScratchpadPath(); sp != "" {
		resp.ScratchpadPath = sp
	}
	if resp.Worktree == "" {
		// Legacy path (no isolation) — keep the original log line.
		log.Printf("session/start vendor=%s agent=%s task=%q", req.Vendor, a.ID, req.TaskTitle)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (c *Coordinator) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req heartbeatReq
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if !c.Heartbeat(req.AgentID, req.Stage) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown agent"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (c *Coordinator) handleSessionEnd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req sessionEndReq
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	n := c.EndAgent(req.AgentID)
	log.Printf("session/end agent=%s released=%d", req.AgentID, n)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "released": n})
}

// handlePreWrite is the make-or-break endpoint. It must answer <200ms.
// Adapters POST here before letting a CLI write to disk; on deny the adapter
// blocks the write and feeds `reason` back to the agent.
//
// MG: an operator-paused or conflict-paused agent is denied before the lease
// gate runs; a fresh conflict auto-pauses the loser (#7).
func (c *Coordinator) handlePreWrite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req preWriteReq
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	clean, _ := cleanFilePath(req.FilePath)
	// MG (#8): protected-path policy — deny before the gate AND before the pause
	// check, regardless of lease or pause state. The protected policy is the
	// absolute guard (no agent may ever write here), so it wins over the
	// operator-pause reason text too — matching the hook path ordering in
	// handleHookPreWrite so both front doors deny in the same order.
	if blocked, pat := c.isProtected(clean); blocked {
		writeJSON(w, http.StatusOK, preWriteResp{Decision: GateDeny, Reason: "path " + clean + " is protected by policy (" + pat + ")"})
		return
	}
	if paused, reason := c.agents.pausedState(req.AgentID); paused {
		writeJSON(w, http.StatusOK, preWriteResp{Decision: GateDeny, Reason: reason})
		return
	}
	decision, holder, err := c.Claim(req.AgentID, req.FilePath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	resp := preWriteResp{Decision: decision}
	if decision == GateDeny {
		resp.Holder = holder
		resp.Reason = "file is locked by another agent; retry or claim a different path"
		// pause-on-conflict (#7): auto-pause the loser on this path.
		c.agents.ConflictPause(req.AgentID, clean)
		c.bus.emit(BusEvent{
			TS:      time.Now().UnixNano(),
			Type:    EvPaused,
			AgentID: req.AgentID,
			Vendor:  c.vendorOf(req.AgentID),
			Path:    clean,
			Holder:  holder,
			Detail:  "conflict",
		})
	}
	// M7: a successful claim means the write lands — infer the (edit) stage. The
	// REST gate only sees file writes, so this always feeds "edit"; the richer
	// explore/plan/test transitions come through the hook path's wider matcher.
	if decision == GateAllow {
		c.feedStage(req.AgentID, req.Tool, "")
	}
	writeJSON(w, http.StatusOK, resp)
}

// handlePostWrite refreshes a lease so an actively-writing agent keeps its
// claim warm. If there is no active lease for this agent, we tell the adapter
// to re-run /gate/pre-write — never silently let the claim lapse.
func (c *Coordinator) handlePostWrite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req postWriteReq
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := c.PostWrite(req.AgentID, req.FilePath); err != nil {
		if err == ErrNoLease {
			writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (c *Coordinator) handleLeaseRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req leaseReleaseReq
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	clean, ok := cleanFilePath(req.FilePath)
	if !ok || req.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agent_id and file_path required"})
		return
	}
	// Valid args but not the holder -> {ok:false}, not an error. Only the holder
	// may release; a forced release comes through /session/end (ReleaseAgent).
	if !c.ReleaseLease(req.AgentID, clean) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (c *Coordinator) handleListAgents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Include the protected-path policy so the TUI can display it (MG #8). Extra
	// top-level fields are ignored by clients that only decode `agents`.
	writeJSON(w, http.StatusOK, map[string]any{
		"agents":    c.ListAgents(),
		"protected": c.ProtectedPatterns(),
	})
}

func (c *Coordinator) handleListLeases(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	leases, waiters := c.ListLeases()
	writeJSON(w, http.StatusOK, map[string]any{
		"leases":  leases,
		"waiters": waiters,
	})
}

// handleBus returns the full append-order bus event log for the native app's
// Bus inspector. Read-only — it wraps Bus.Scan, which decodes the JSONL log
// off-disk and skips any malformed trailing line. Returns {"events": [...]}
// (oldest first); an empty/nil bus yields an empty array, not an error.
func (c *Coordinator) handleBus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	events, err := c.bus.Scan()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if events == nil {
		events = []BusEvent{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

// --- MG: pause / resume / kill-switch handlers ----------------------------

func (c *Coordinator) handlePause(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.PathValue("agentID")
	if !c.Pause(id) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown agent"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": id, "paused": true})
}

func (c *Coordinator) handleResume(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.PathValue("agentID")
	if !c.Resume(id) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown agent"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": id, "paused": false})
}

func (c *Coordinator) handlePauseAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := c.PauseAll()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paused": n})
}

func (c *Coordinator) handleResumeAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := c.ResumeAll()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "resumed": n})
}

// --- M9: merge handlers (#3, FR9) ------------------------------------------

// mergeReq carries the agent_id for /merge, /merge/continue, /merge/abort.
type mergeReq struct {
	AgentID string `json:"agent_id"`
}

// handleMerge starts a merge of the agent's branch into trunk. A clean merge and
// a conflict are BOTH 200 (a conflict is a merge state, not an error); only
// pre-conditions (no git isolation, merge already in progress, git failure) are
// non-200. The response body is the MergeResult.
func (c *Coordinator) handleMerge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mergeReq
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if req.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agent_id required"})
		return
	}
	res, err := c.Merge(req.AgentID)
	if err != nil {
		writeJSON(w, mergeErrorStatus(err), map[string]any{"error": err.Error(), "result": res})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMergeContinue completes a resolved merge. 200 on success; 409 with the
// remaining conflicts if unresolved; 404 if no merge is live.
func (c *Coordinator) handleMergeContinue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mergeReq
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if req.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agent_id required"})
		return
	}
	res, err := c.MergeContinue(req.AgentID)
	if err != nil {
		writeJSON(w, mergeErrorStatus(err), map[string]any{"error": err.Error(), "result": res})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleMergeAbort cancels an in-progress merge. Idempotent — 200 whether or not
// a merge was live.
func (c *Coordinator) handleMergeAbort(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req mergeReq
	if err := readJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if req.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agent_id required"})
		return
	}
	if err := c.MergeAbort(req.AgentID); err != nil {
		writeJSON(w, mergeErrorStatus(err), map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": req.AgentID, "aborted": true})
}

// handleMergeStatus reports the current merge state for ?agent_id=. 200 with the
// MergeResult when a merge is live; 404 when none is.
func (c *Coordinator) handleMergeStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := r.URL.Query().Get("agent_id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "agent_id query param required"})
		return
	}
	res, err := c.MergeStatus(id)
	if err != nil {
		writeJSON(w, mergeErrorStatus(err), map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleFileHistory assembles the per-file timeline for ?path=. 200 with the
// FileHistory (snapshots + bus events) on success; 400 when git isolation is off
// or the path is empty/invalid; 500 on an underlying git/bus failure. Read-only.
func (c *Coordinator) handleFileHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "path query param required"})
		return
	}
	fh, err := c.FileHistory(path)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errNoGitManager) || errors.Is(err, errInvalidPath) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, fh)
}
func mergeErrorStatus(err error) int {
	switch {
	case errors.Is(err, errNoGitManager):
		return http.StatusBadRequest
	case errors.Is(err, git.ErrMergeInProgress):
		return http.StatusConflict
	case errors.Is(err, git.ErrNoMergeInProgress):
		return http.StatusNotFound
	case errors.Is(err, git.ErrConflictsUnresolved):
		return http.StatusConflict
	case errors.Is(err, git.ErrTrunkNotAncestor):
		return http.StatusInternalServerError
	default:
		return http.StatusInternalServerError
	}
}

// --- helpers ---------------------------------------------------------------

// vendorOf looks up an agent's vendor for bus events; "" if unknown.
func (c *Coordinator) vendorOf(agentID string) string {
	a, ok := c.agents.Get(agentID)
	if !ok {
		return ""
	}
	return a.Vendor // a is a value snapshot; Vendor is write-once
}

// cleanFilePath canonicalizes a file path so that "src/foo.ts", "./src/foo.ts",
// and "src//foo.ts" all key to the same lease. Without this two agents writing
// the same file via differently-formed paths would bypass the gate — exactly
// the clobber this system exists to prevent. Returns ok=false for empty paths.
//
// Note: this does NOT collapse absolute vs relative forms — all adapters must
// pass repo-relative paths consistently, since filepath.Clean treats
// "src/foo.ts" and "/abs/repo/src/foo.ts" as distinct keys.
func cleanFilePath(raw string) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return "", false
	}
	return filepath.Clean(raw), true
}

// canonicalizeHookPath converts a tool_input.file_path — which claude sends as an
// ABSOLUTE path — into the repo-relative lease key, resolved against the agent's
// worktree. This is the load-bearing fix for the abs-vs-rel divergence noted in
// cleanFilePath above: without it, "src/foo.ts" and "/abs/worktree/src/foo.ts"
// would key to different leases and two agents could bypass the gate.
//
// Rules:
//   - absolute and under the worktree → repo-relative lease key;
//   - absolute and NOT under the worktree → ok=false (write outside isolation: deny);
//   - already relative → joined to the worktree and resolved the same way as the
//     absolute form (so a symlinked dir keys identically either way).
//
// Security: a path containing ".." that resolves OUTSIDE the worktree (e.g.
// "/abs/worktree/../evil.go") must be rejected. EvalSymlinks fails for a NEW file
// (it doesn't exist yet), so we resolve the PARENT dir (which exists) and join
// the base name back, then verify the resolved file is under the worktree via
// filepath.Rel (which returns a ".."-prefixed rel for escapes — caught below).
//
// Both the absolute and relative input forms are resolved against the worktree
// the SAME way (relative is joined to the worktree first), so a symlinked dir
// inside the worktree (e.g. wt/src -> wt/packages) keys identically whether
// claude sends the absolute form or a tool sends the repo-relative form — no
// abs-vs-rel lease divergence. A symlinked FILE leaf that points OUTSIDE the
// worktree (e.g. wt/link -> /etc/passwd, including a DANGLING symlink whose
// target does not yet exist) is caught by resolveLeafSymlink: a write would
// follow the symlink out of isolation, so the destination must be under the
// worktree too.
func canonicalizeHookPath(rawFile, worktree string) (rel string, ok bool) {
	rawFile = strings.TrimSpace(rawFile)
	if rawFile == "" {
		return "", false
	}
	// Unify: resolve relative inputs against the worktree so both forms share
	// one resolution path (no abs-vs-rel symlink divergence). Reject obvious
	// escapes before touching the filesystem.
	if !filepath.IsAbs(rawFile) {
		c := filepath.Clean(rawFile)
		if c == ".." || strings.HasPrefix(c, ".."+string(filepath.Separator)) {
			return "", false
		}
		rawFile = filepath.Join(worktree, rawFile)
	}
	wt, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		wt = worktree // fall back to the literal path if the worktree vanished
	}
	// Resolve the parent dir (exists) + rejoin the base. Works for both new files
	// (EvalSymlinks on the file fails) and existing files / symlinked components
	// inside the worktree (e.g. monorepo src -> packages/).
	parent, perr := filepath.EvalSymlinks(filepath.Dir(rawFile))
	if perr != nil {
		// Parent doesn't exist either — fall back to the literal dir so the
		// Rel check below still runs and rejects escapes.
		parent = filepath.Dir(rawFile)
	}
	file := filepath.Join(parent, filepath.Base(rawFile))
	rel, rerr := filepath.Rel(wt, file)
	if rerr != nil {
		return "", false
	}
	rel = filepath.Clean(rel)
	// filepath.Rel returns a ".."-prefixed path for anything that escapes the
	// worktree, and "." for the worktree root itself. Reject both.
	if rel == "." || rel == "" || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." {
		return "", false
	}
	// Symlinked-leaf defense: if the resolved file is a symlink (or a chain of
	// them) whose final target resolves OUTSIDE the worktree, reject — the write
	// would follow it out of isolation. We use os.Readlink (not EvalSymlinks) so
	// DANGLING symlinks (target not yet on disk) are still resolved: a write to
	// a dangling symlink creates the target file, so the destination must be
	// under the worktree too. A new regular file (not a symlink) keeps the
	// parent-resolved key, already verified under the worktree above.
	if dest, isLink := resolveLeafSymlink(file); isLink && dest != file {
		if drel, derr := filepath.Rel(wt, dest); derr != nil ||
			drel == "." || drel == "" ||
			strings.HasPrefix(drel, ".."+string(filepath.Separator)) || drel == ".." {
			return "", false
		}
	}
	return rel, true
}

// resolveLeafSymlink follows a symlink chain at the file leaf to the path a
// write would actually land on. Returns the resolved destination and whether
// `file` was a symlink at all. Unlike filepath.EvalSymlinks, this resolves
// dangling symlinks (target not on disk) via os.Readlink, because a write to a
// dangling symlink still creates the target file. Bounded chain depth guards
// against symlink loops.
func resolveLeafSymlink(file string) (dest string, isLink bool) {
	cur := file
	for i := 0; i < 40; i++ {
		info, err := os.Lstat(cur)
		if err != nil {
			return cur, isLink // target doesn't exist (dangling) — write lands here
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return cur, isLink // regular file/dir — write lands here
		}
		isLink = true
		target, err := os.Readlink(cur)
		if err != nil {
			return cur, isLink
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(cur), target)
		}
		cur = filepath.Clean(target)
	}
	return cur, isLink // loop bound hit; treat the resolved path as the destination
}

func readJSON(r *http.Request, dst any) error {
	// Cap body size; these payloads are tiny (agent_id + file_path + tool).
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
