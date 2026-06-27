package coordinator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
)

// Bus event types. These are the inter-session coordination signals written to
// bus.jsonl; a late-joining session can replay the log to reconstruct history,
// and the TUI/dashboard tails it for live activity + time-travel (M8/v2).
const (
	EvClaim         = "CLAIM"          // agent claimed a path (new lease)
	EvRefresh       = "REFRESH"        // existing lease refreshed (post-write)
	EvRelease       = "RELEASE"        // lease released
	EvBlocked       = "BLOCKED"        // agent denied because path held by another
	EvSessionStart  = "SESSION_START"  // agent registered
	EvSessionEnd    = "SESSION_END"    // agent ended (explicit or reaped)
	EvReaped        = "REAPED"         // agent killed by liveness checker
	EvIntent        = "INTENT"         // advisory intent posted by an agent (no lease)
	EvCheckpoint    = "CHECKPOINT"     // worktree snapshot written to an orphan ref
	EvPaused        = "PAUSED"         // agent paused (operator pause, kill-switch, or pause-on-conflict #7)
	EvResumed       = "RESUMED"        // agent resumed (manual, kill-switch release, or conflict path freed)
	EvStage         = "STAGE"          // agent's inferred stage changed (explore→plan→edit→test, M7 #5)
	EvWarn          = "WARN"           // advisory fsnotify warning: a worktree path another agent held was touched (FR4 layer 1)
	EvMerge         = "MERGE"          // agent branch merged into trunk (M9 #3, FR9): success, continue, or abort
	EvMergeConflict = "MERGE_CONFLICT" // merge halted on conflicts; agent paused pending resolution (M9 #3)
)

// BusEvent is one line in bus.jsonl.
type BusEvent struct {
	TS       int64  `json:"ts"` // unix-nano
	Type     string `json:"type"`
	AgentID  string `json:"agent_id,omitempty"`
	Vendor   string `json:"vendor,omitempty"`
	Path     string `json:"path,omitempty"`
	Holder   string `json:"holder,omitempty"`
	Released int    `json:"released,omitempty"` // count for SESSION_END
	Detail   string `json:"detail,omitempty"`
}

// Bus appends JSONL events to a file under a mutex. Each Encode call
// writes exactly one newline-delimited object.
type Bus struct {
	mu  sync.Mutex
	f   *os.File
	enc *json.Encoder
}

// OpenBus opens (or creates) the bus log for append.
func OpenBus(path string) (*Bus, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open bus log: %w", err)
	}
	return &Bus{f: f, enc: json.NewEncoder(f)}, nil
}

func (b *Bus) emit(ev BusEvent) {
	if b == nil {
		return
	}
	b.mu.Lock()
	_ = b.enc.Encode(ev) // append-only log; a failed write is non-fatal
	b.mu.Unlock()
}

// Close releases the bus log file. Idempotent. Takes the mutex so a concurrent
// Path() caller can't observe a half-nilled file handle.
func (b *Bus) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.f == nil {
		return
	}
	_ = b.f.Close()
	b.f = nil
}

// Scan reads the whole bus log and returns every decoded event in append order
// (oldest first). The log is append-only JSONL; a late-joining session replays
// it to reconstruct history, and GET /file-history filters it for a path's
// timeline. Malformed trailing lines are skipped rather than failing the whole
// scan — a partial write must not erase the rest of the audit log. Returns an
// empty slice (not nil-err) when the bus is nil/closed/empty.
func (b *Bus) Scan() ([]BusEvent, error) {
	if b == nil {
		return nil, nil
	}
	// Mirror Path()'s mutex-then-read-outside-lock pattern (deliberately
	// consistent): we only need the filename under the lock, then ReadFile off
	// it. A concurrent Close() could nil b.f + remove the file in the TOCTOU
	// window — that degrades to a 500 from the caller, not corruption, and the
	// bus file is not rotated during normal operation. A concurrent emit()
	// appends to the same file; ReadFile returns a consistent append-order
	// snapshot and the decoder skips a malformed/partial trailing line below.
	b.mu.Lock()
	path := ""
	if b.f != nil {
		path = b.f.Name()
	}
	b.mu.Unlock()
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read bus log: %w", err)
	}
	var events []BusEvent
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var ev BusEvent
		if err := dec.Decode(&ev); err != nil {
			if err == io.EOF {
				break
			}
			// A malformed/partial line: stop, but keep everything decoded so far.
			break
		}
		events = append(events, ev)
	}
	return events, nil
}

// Path returns the bus log file path, or "" when the bus is nil/closed. Used by
// tests and the status endpoint to locate the JSONL log for replay/tail. Takes
// the mutex so it can't race with Close() niling the handle.
func (b *Bus) Path() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.f == nil {
		return ""
	}
	return b.f.Name()
}
