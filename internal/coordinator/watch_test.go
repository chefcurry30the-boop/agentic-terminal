package coordinator

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/buildwright/agentic-terminal/internal/watch"
)

// watch_test.go covers the coordinator's advisory WARN decision logic
// (handleWatchEvent) without exercising fsnotify — the watch package's own tests
// cover the fsnotify mechanics. Here we assert the lease-holder check: an ungated
// write to a path held by ANOTHER agent emits EvWarn; the holder's own write and
// a write to an unclaimed path do not.

// TestHandleWatchEvent_EmitsWarnWhenHeldByOther: agent A holds src/foo.ts; an
// ungated write by agent B to the same path → exactly one EvWarn naming B as the
// writer and A as the holder.
func TestHandleWatchEvent_EmitsWarnWhenHeldByOther(t *testing.T) {
	c, busPath, cleanup := newStageCoord(t)
	defer cleanup()
	a := c.agents.Register("claude", "s-a", "build auth")
	b := c.agents.Register("claude", "s-b", "build auth")

	if decision, _, err := c.Claim(a.ID, "src/foo.ts"); err != nil || decision != GateAllow {
		t.Fatalf("claim for A: decision=%v err=%v", decision, err)
	}
	before := countBusEvents(t, busPath, EvWarn)
	c.handleWatchEvent(watch.Event{OwnerAgentID: b.ID, RelPath: "src/foo.ts"})
	after := countBusEvents(t, busPath, EvWarn)
	if after-before != 1 {
		t.Fatalf("EvWarn: before=%d after=%d (want +1)", before, after)
	}
	evs := readBusEvents(t, busPath)
	var warn *busEventView
	for i := range evs {
		if evs[i].Type == EvWarn {
			warn = &evs[i]
		}
	}
	if warn == nil {
		t.Fatal("no EvWarn found in bus")
	}
	if warn.AgentID != b.ID {
		t.Errorf("EvWarn agent_id: got %q want %q (the writer)", warn.AgentID, b.ID)
	}
	if warn.Holder != a.ID {
		t.Errorf("EvWarn holder: got %q want %q", warn.Holder, a.ID)
	}
	if warn.Path != "src/foo.ts" {
		t.Errorf("EvWarn path: got %q want src/foo.ts", warn.Path)
	}
}

// TestHandleWatchEvent_NoWarnForOwner: A holds src/foo.ts and touches its own
// held path (a normal gated write) → no EvWarn.
func TestHandleWatchEvent_NoWarnForOwner(t *testing.T) {
	c, busPath, cleanup := newStageCoord(t)
	defer cleanup()
	a := c.agents.Register("claude", "s-a", "build auth")
	if _, _, err := c.Claim(a.ID, "src/foo.ts"); err != nil {
		t.Fatal(err)
	}
	before := countBusEvents(t, busPath, EvWarn)
	c.handleWatchEvent(watch.Event{OwnerAgentID: a.ID, RelPath: "src/foo.ts"})
	if countBusEvents(t, busPath, EvWarn)-before != 0 {
		t.Fatal("owner touching its own held path emitted EvWarn")
	}
}

// TestHandleWatchEvent_NoWarnForUnclaimed: a write to a path nobody holds → no
// EvWarn (nothing to conflict with).
func TestHandleWatchEvent_NoWarnForUnclaimed(t *testing.T) {
	c, busPath, cleanup := newStageCoord(t)
	defer cleanup()
	a := c.agents.Register("claude", "s-a", "build auth")
	before := countBusEvents(t, busPath, EvWarn)
	c.handleWatchEvent(watch.Event{OwnerAgentID: a.ID, RelPath: "src/free.ts"})
	if countBusEvents(t, busPath, EvWarn)-before != 0 {
		t.Fatal("write to unclaimed path emitted EvWarn")
	}
}

// --- bus inspection helper -------------------------------------------------

type busEventView struct {
	Type    string `json:"type"`
	AgentID string `json:"agent_id,omitempty"`
	Path    string `json:"path,omitempty"`
	Holder  string `json:"holder,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// readBusEvents decodes every line of bus.jsonl into a busEventView.
func readBusEvents(t *testing.T, busPath string) []busEventView {
	t.Helper()
	data, err := os.ReadFile(busPath)
	if err != nil {
		t.Fatalf("read bus: %v", err)
	}
	var out []busEventView
	for _, line := range splitLines(string(data)) {
		if line == "" {
			continue
		}
		var ev busEventView
		if json.Unmarshal([]byte(line), &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}
