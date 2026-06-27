// Package cockpit is the agentic-terminal fleet TUI: a bubbletea program that
// runs as tmux window 0 in the "agentic" session, showing live fleet/lease/bus
// state from the coordinator and letting the operator spawn, attach to, and
// kill claude sessions (each running in its own tmux window with a real PTY).
//
// It is a thin front-end over the existing coordinator HTTP surface — the gate,
// adapters, and worktree/checkpoint machinery are reused unchanged.
package cockpit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Agent mirrors the coordinator's agent JSON shape (GET /agents).
type Agent struct {
	ID            string    `json:"id"`
	Vendor        string    `json:"vendor"`
	TaskTitle     string    `json:"task_title"`
	Stage         string    `json:"stage"`
	Worktree      string    `json:"worktree"`
	Branch        string    `json:"branch"`
	StartedAt     time.Time `json:"started_at"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
	Alive         bool      `json:"alive"`
	// MG: operator-pause flag + conflict-pause path + live running cost.
	Paused           bool    `json:"paused"`
	ConflictPausedOn string  `json:"conflict_paused_on"`
	CostUSD          float64 `json:"cost_usd"`
}

// Lease mirrors the coordinator's lease JSON shape (GET /leases).
type Lease struct {
	Path      string    `json:"path"`
	AgentID   string    `json:"agent_id"`
	ClaimedAt time.Time `json:"claimed_at"`
	ExpiresAt time.Time `json:"expires_at"`
	LastWrite time.Time `json:"last_write"`
}

type agentsResp struct {
	Agents    []Agent  `json:"agents"`
	Protected []string `json:"protected"` // MG #8: protected-path policy patterns
}

type leasesResp struct {
	Leases  []Lease             `json:"leases"`
	Waiters map[string][]string `json:"waiters"`
}

// SessionStart mirrors the coordinator's /session/start response.
type SessionStart struct {
	AgentID        string `json:"agent_id"`
	Worktree       string `json:"worktree"`
	Branch         string `json:"branch"`
	MCPEndpoint    string `json:"mcp_endpoint"`
	ScratchpadPath string `json:"scratchpad_path"`
}

// Client talks to the coordinator over loopback HTTP.
type Client struct {
	Base string
	HTTP *http.Client
}

// NewClient builds a coordinator client for http://addr.
func NewClient(addr string) *Client {
	return &Client{
		Base: "http://" + addr,
		HTTP: &http.Client{Timeout: 3 * time.Second},
	}
}

// Agents fetches the current fleet snapshot + the protected-path policy.
func (c *Client) Agents() ([]Agent, []string, error) {
	resp, err := c.HTTP.Get(c.Base + "/agents")
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("/agents: %s", resp.Status)
	}
	var r agentsResp
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, nil, err
	}
	return r.Agents, r.Protected, nil
}

// Pause / Resume / PauseAll / ResumeAll drive the MG operator-guardrail endpoints.
func (c *Client) Pause(agentID string) error {
	resp, err := c.HTTP.Post(c.Base+"/agent/"+agentID+"/pause", "application/json", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/pause: %s", resp.Status)
	}
	return nil
}

func (c *Client) Resume(agentID string) error {
	resp, err := c.HTTP.Post(c.Base+"/agent/"+agentID+"/resume", "application/json", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/resume: %s", resp.Status)
	}
	return nil
}

func (c *Client) PauseAll() error {
	resp, err := c.HTTP.Post(c.Base+"/pause-all", "application/json", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/pause-all: %s", resp.Status)
	}
	return nil
}

func (c *Client) ResumeAll() error {
	resp, err := c.HTTP.Post(c.Base+"/resume-all", "application/json", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/resume-all: %s", resp.Status)
	}
	return nil
}

// FileSnapshot mirrors the coordinator/git per-agent checkpoint snapshot for a
// path (M9 #9 time-travel). Present is true when the path exists in that agent's
// last checkpoint tree; BlobSHA is set when the path is a single file.
type FileSnapshot struct {
	AgentID    string `json:"agent_id"`
	Checkpoint string `json:"checkpoint"`
	Present    bool   `json:"present"`
	BlobSHA    string `json:"blob_sha,omitempty"`
}

// BusEventLine mirrors coordinator.BusEvent (subset the Files tab renders).
type BusEventLine struct {
	TS      int64  `json:"ts"`
	Type    string `json:"type"`
	AgentID string `json:"agent_id,omitempty"`
	Vendor  string `json:"vendor,omitempty"`
	Path    string `json:"path,omitempty"`
	Holder  string `json:"holder,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// FileHistory mirrors the coordinator's GET /file-history payload: a per-file
// timeline = per-agent checkpoint snapshots + the bus events that touched the
// path, in chronological order.
type FileHistory struct {
	Path      string         `json:"path"`
	Snapshots []FileSnapshot `json:"snapshots"`
	Events    []BusEventLine `json:"events"`
}

// FileHistory fetches the per-file timeline for a repo-relative (or repo-root
// absolute) path. Read-only.
func (c *Client) FileHistory(path string) (*FileHistory, error) {
	resp, err := c.HTTP.Get(c.Base + "/file-history?path=" + url.QueryEscape(path))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("/file-history: %s", resp.Status)
	}
	var fh FileHistory
	if err := json.NewDecoder(resp.Body).Decode(&fh); err != nil {
		return nil, err
	}
	return &fh, nil
}
func (c *Client) Leases() ([]Lease, map[string][]string, error) {
	resp, err := c.HTTP.Get(c.Base + "/leases")
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("/leases: %s", resp.Status)
	}
	var r leasesResp
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, nil, err
	}
	return r.Leases, r.Waiters, nil
}

// StartSession registers a new agent + worktree via the coordinator.
func (c *Client) StartSession(vendor, taskTitle string) (*SessionStart, error) {
	body, _ := json.Marshal(map[string]string{
		"vendor":            vendor,
		"native_session_id": uuid.NewString(),
		"task_title":        taskTitle,
	})
	resp, err := c.HTTP.Post(c.Base+"/session/start", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("/session/start: %s", resp.Status)
	}
	var sr SessionStart
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		return nil, err
	}
	if sr.AgentID == "" || sr.Worktree == "" {
		return nil, fmt.Errorf("/session/start returned no agent_id/worktree (coordinator running with --repo?)")
	}
	return &sr, nil
}

// EndSession ends an agent session (releases leases, marks dead).
func (c *Client) EndSession(agentID string) error {
	body, _ := json.Marshal(map[string]string{"agent_id": agentID})
	resp, err := c.HTTP.Post(c.Base+"/session/end", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/session/end: %s", resp.Status)
	}
	return nil
}

// tailBus streams JSONL lines from the bus log to send. It reads existing history
// first (so a late-joining cockpit sees context), then polls for appended lines.
// It returns when ctx is cancelled. Partial lines across reads are buffered until
// a newline arrives, so an event is never split. A missing file surfaces a single
// synthetic note line and then polls (the coordinator creates it on first event).
func tailBus(ctx context.Context, path string, send func(string)) {
	f, err := os.Open(path)
	if err != nil {
		send("(!) bus log not available yet: " + err.Error())
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(500 * time.Millisecond):
			}
			f, err = os.Open(path)
			if err == nil {
				break
			}
		}
	}
	defer f.Close()

	buf := make([]byte, 4096)
	var carry []byte
	var pos int64
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			pos += int64(n)
			carry = append(carry, buf[:n]...)
			for {
				i := indexByte(carry, '\n')
				if i < 0 {
					break
				}
				send(string(carry[:i]))
				carry = carry[i+1:]
			}
		}
		if rerr == io.EOF {
			// Truncation guard: if the bus file shrank beneath our read offset
			// (rotation/recreate by an external actor), reopen at the start so
			// the Bus tab doesn't silently freeze on a stale inode.
			if fi, serr := os.Stat(path); serr == nil && fi.Size() < pos {
				if _, serr := f.Seek(0, io.SeekStart); serr == nil {
					pos = 0
					carry = carry[:0]
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(150 * time.Millisecond):
			}
			continue
		}
		if rerr != nil {
			send("(!) bus read error: " + rerr.Error())
			return
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// paneMap maps agent_id -> tmux window index, persisted to panes.json so a
// cockpit restart rebinds agents to their tmux windows (the coordinator itself
// survives restart via SQLite reload; this just remembers the tmux layout).
type paneMap map[string]int

var paneMu sync.Mutex

// loadPanes reads panes.json; a missing file is an empty map (not an error).
func loadPanes(path string) paneMap {
	paneMu.Lock()
	defer paneMu.Unlock()
	out := paneMap{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(data, &out)
	return out
}

// save writes panes.json atomically (temp + rename) under a lock so concurrent
// save calls from different message handlers don't interleave.
func (p paneMap) save(path string) error {
	paneMu.Lock()
	defer paneMu.Unlock()
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
