package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/buildwright/agentic-terminal/internal/coordinator"
	"github.com/buildwright/agentic-terminal/internal/store"
)

// newCoordinator builds a coordinator backed by a temp SQLite store + bus, the
// same wiring cmd/coordinator/main.go uses, so the test exercises the real
// persistence path (claims round-trip through SQLite too).
func newCoordinator(t *testing.T) (*coordinator.Coordinator, func()) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "coord.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	bus, err := coordinator.OpenBus(filepath.Join(dir, "bus.jsonl"))
	if err != nil {
		t.Fatalf("open bus: %v", err)
	}
	c := coordinator.New(store.New(db), bus, coordinator.Config{LeaseTTL: 5 * time.Minute})
	return c, func() {
		c.Close()
		_ = db.Close()
	}
}

// mcpClient connects a fresh streamable-HTTP MCP client to the test server's
// /mcp endpoint and completes the initialize handshake.
func mcpClient(t *testing.T, baseURL string) *client.Client {
	t.Helper()
	cl, err := client.NewStreamableHttpClient(baseURL + "/mcp")
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cl.Start(ctx); err != nil {
		t.Fatalf("client start: %v", err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "mcpserver-test", Version: "0.1.0"}
	if _, err := cl.Initialize(ctx, initReq); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return cl
}

// callTool invokes a named tool and returns (text, isError).
func callTool(t *testing.T, cl *client.Client, name string, args map[string]any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := cl.CallTool(ctx, req)
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	if len(res.Content) == 0 {
		return "", res.IsError
	}
	tc, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("CallTool(%s): unexpected content type %T", name, res.Content[0])
	}
	return tc.Text, res.IsError
}

// TestMCP_ClaimFile_VisibleInListAgents is the M3 done-when: an MCP client can
// call claim_file and then see the held path reflected in list_agents — over
// the real streamable-HTTP transport.
func TestMCP_ClaimFile_VisibleInListAgents(t *testing.T) {
	c, cleanup := newCoordinator(t)
	defer cleanup()

	// A fleet agent must exist first (adapters register via /session/start;
	// here we use the exported op directly).
	a, err := c.RegisterAgent("claude", "s-1", "build auth")
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	srv := httptest.NewServer(c.Routes(New(c)))
	defer srv.Close()

	cl := mcpClient(t, srv.URL)
	defer cl.Close()

	// 1. list_agents sees the registered agent.
	if txt, isErr := callTool(t, cl, "list_agents", nil); isErr {
		t.Fatalf("list_agents errored: %s", txt)
	} else if !strings.Contains(txt, a.ID) {
		t.Fatalf("list_agents did not contain agent %q: %s", a.ID, txt)
	}

	// 2. claim_file succeeds for a fresh path.
	if txt, isErr := callTool(t, cl, "claim_file", map[string]any{
		"agent_id":  a.ID,
		"file_path": "src/auth/login.ts",
	}); isErr {
		t.Fatalf("claim_file should succeed on a free path, got error: %s", txt)
	}

	// 3. list_agents now shows the path under held_paths.
	txt, _ := callTool(t, cl, "list_agents", nil)
	var parsed struct {
		Agents []struct {
			ID        string   `json:"id"`
			HeldPaths []string `json:"held_paths"`
			Stage     string   `json:"stage"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(txt), &parsed); err != nil {
		t.Fatalf("parse list_agents: %v\nraw: %s", err, txt)
	}
	var found bool
	for _, ag := range parsed.Agents {
		if ag.ID == a.ID {
			found = true
			if !contains(ag.HeldPaths, "src/auth/login.ts") {
				t.Fatalf("held_paths missing claim: %v", ag.HeldPaths)
			}
		}
	}
	if !found {
		t.Fatalf("agent %q not in list_agents: %s", a.ID, txt)
	}

	// 4. A second agent claiming the same path is DENIED — the gate holds over MCP.
	b, err := c.RegisterAgent("opencode", "s-2", "competing edit")
	if err != nil {
		t.Fatalf("register second: %v", err)
	}
	if _, isErr := callTool(t, cl, "claim_file", map[string]any{
		"agent_id":  b.ID,
		"file_path": "src/auth/login.ts",
	}); !isErr {
		t.Fatal("second agent's claim_file should be denied, but it succeeded")
	}

	// 5. release_file by the holder frees it; the second agent can now claim.
	if _, isErr := callTool(t, cl, "release_file", map[string]any{
		"agent_id":  a.ID,
		"file_path": "src/auth/login.ts",
	}); isErr {
		t.Fatal("release_file by holder should succeed")
	}
	if _, isErr := callTool(t, cl, "claim_file", map[string]any{
		"agent_id":  b.ID,
		"file_path": "src/auth/login.ts",
	}); isErr {
		t.Fatal("after release, second agent should be able to claim")
	}
}

// TestMCP_HTTPAndMCPShareGate proves the single-source-of-truth invariant: a
// lease acquired via the REST /gate/pre-write endpoint blocks an MCP claim on
// the same path (and vice-versa would hold too). They share one coordinator.
func TestMCP_HTTPAndMCPShareGate(t *testing.T) {
	c, cleanup := newCoordinator(t)
	defer cleanup()

	a, _ := c.RegisterAgent("codex", "s-3", "rest claim")
	srv := httptest.NewServer(c.Routes(New(c)))
	defer srv.Close()

	// Acquire via REST.
	resp, err := http.Post(srv.URL+"/gate/pre-write", "application/json",
		strings.NewReader(`{"agent_id":"`+a.ID+`","file_path":"src/bill/invoice.ts"}`))
	if err != nil {
		t.Fatalf("REST pre-write: %v", err)
	}
	defer resp.Body.Close()
	var pr struct {
		Decision coordinator.GateDecision `json:"decision"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		t.Fatalf("decode pre-write: %v", err)
	}
	if pr.Decision != coordinator.GateAllow {
		t.Fatalf("REST claim should be allowed, got %q", pr.Decision)
	}

	// An MCP claim by a different agent on the same path must be denied.
	cl := mcpClient(t, srv.URL)
	defer cl.Close()
	b, _ := c.RegisterAgent("gemini", "s-4", "mcp claim")
	if _, isErr := callTool(t, cl, "claim_file", map[string]any{
		"agent_id":  b.ID,
		"file_path": "src/bill/invoice.ts",
	}); !isErr {
		t.Fatal("MCP claim on a REST-held path should be denied; gate is not shared")
	}
}

func contains(s []string, want string) bool {
	for _, v := range s {
		if v == want {
			return true
		}
	}
	return false
}
