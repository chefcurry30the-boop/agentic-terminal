package coordinator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// bus_http_test.go covers GET /bus: the native app's Bus inspector reads the
// full append-order event log here. The underlying Bus.Scan decoder is covered
// in bus_test.go; this pins the HTTP surface (method guard, shape, ordering).

// busResp decodes the GET /bus body (subset the tests assert).
type busResp struct {
	Events []struct {
		Type    string `json:"type"`
		AgentID string `json:"agent_id"`
		Path    string `json:"path"`
	} `json:"events"`
	Error string `json:"error"`
}

func getBus(t *testing.T, srv *httptest.Server) (int, busResp) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/bus")
	if err != nil {
		t.Fatalf("GET /bus: %v", err)
	}
	defer resp.Body.Close()
	var b busResp
	_ = json.NewDecoder(resp.Body).Decode(&b)
	return resp.StatusCode, b
}

// TestBus_HTTP_ReportsEventsInOrder verifies GET /bus returns every emitted
// event in append order. StartSession emits SESSION_START; a Claim emits CLAIM
// (or BLOCKED); both must appear oldest-first.
func TestBus_HTTP_ReportsEventsInOrder(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	a, err := c.StartSession("claude", "s-bus-a", "build auth")
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	// A claim on a path emits CLAIM (or BLOCKED if held). With no prior holder
	// this is a CLAIM carrying the path.
	if _, _, err := c.Claim(a.ID, "src/main.go"); err != nil {
		t.Fatalf("Claim: %v", err)
	}

	code, b := getBus(t, srv)
	if code != http.StatusOK {
		t.Fatalf("GET /bus status = %d, want 200", code)
	}
	if len(b.Events) < 2 {
		t.Fatalf("expected at least 2 events, got %d: %+v", len(b.Events), b.Events)
	}
	// Order: SESSION_START must precede CLAIM (append order).
	var sawStart, sawClaim bool
	for _, ev := range b.Events {
		if ev.Type == "SESSION_START" && ev.AgentID == a.ID {
			sawStart = true
		}
		if ev.Type == "CLAIM" && ev.AgentID == a.ID && ev.Path == "src/main.go" {
			sawClaim = true
		}
	}
	if !sawStart {
		t.Errorf("events missing SESSION_START for %s: %+v", a.ID, b.Events)
	}
	if !sawClaim {
		t.Errorf("events missing CLAIM for src/main.go: %+v", b.Events)
	}
	// SESSION_START must come before CLAIM in the slice.
	startIdx, claimIdx := -1, -1
	for i, ev := range b.Events {
		if ev.Type == "SESSION_START" && ev.AgentID == a.ID {
			startIdx = i
		}
		if ev.Type == "CLAIM" && ev.AgentID == a.ID {
			claimIdx = i
		}
	}
	if startIdx >= 0 && claimIdx >= 0 && startIdx > claimIdx {
		t.Errorf("SESSION_START (%d) after CLAIM (%d) — not append order", startIdx, claimIdx)
	}
}

// TestBus_HTTP_EmptyIsArray verifies a fresh coordinator (no events) returns a
// 200 with an empty events array, not nil/null and not an error.
func TestBus_HTTP_EmptyIsArray(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	code, b := getBus(t, srv)
	if code != http.StatusOK {
		t.Fatalf("GET /bus status = %d, want 200", code)
	}
	if b.Events == nil || len(b.Events) != 0 {
		t.Errorf("expected empty non-nil events array, got %+v", b.Events)
	}
}

// TestBus_HTTP_MethodGuard verifies POST is rejected with 405.
func TestBus_HTTP_MethodGuard(t *testing.T) {
	c, _, cleanup := newCoordWithRepo(t)
	defer cleanup()
	srv := httptest.NewServer(c.Routes(nil))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/bus", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /bus: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST /bus status = %d, want 405", resp.StatusCode)
	}
}
