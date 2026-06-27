// Package mcpserver exposes the fleet coordinator to agentic CLIs (claude
// code, opencode, codex, gemini) over the Model Context Protocol.
//
// All four target CLIs are MCP *clients*; this package is the single shared
// MCP *server* they connect to. It wraps the same *coordinator.Coordinator
// the REST surface uses, so a claim made via MCP and a claim made via HTTP
// hit the identical atomic gate — there is one source of truth for who may
// write which file.
//
// The server speaks the streamable-HTTP transport and is mounted at /mcp on
// the coordinator's existing loopback listener (see cmd/coordinator/main.go).
// A CLI joins the fleet with:
//
//	claude mcp add agentic --transport http http://127.0.0.1:7777/mcp
//
// Tool surface (mirrors the REST endpoints):
//
//	claim_file    acquire/refresh an exclusive write lease on a path
//	release_file  drop a lease held by this agent
//	get_stage     read an agent's current stage
//	set_stage     update an agent's stage
//	list_agents   enumerate the fleet
//	heartbeat     mark an agent live (and optionally set its stage)
//	post_intent   post an advisory intent (no lease)
package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/buildwright/agentic-terminal/internal/coordinator"
)

// stageEnum is the closed set of fleet stages, shared by set_stage + heartbeat.
var stageEnum = mcp.Enum("explore", "plan", "edit", "test", "blocked", "done")

// New builds the MCP streamable-HTTP handler backed by the given coordinator.
// The returned http.Handler is meant to be mounted at /mcp.
func New(c *coordinator.Coordinator) http.Handler {
	s := server.NewMCPServer(
		"agentic-coordinator",
		"0.1.0",
		server.WithToolCapabilities(true),
		server.WithInstructions(
			"Agentic Terminal fleet coordinator. Call session_start (via the REST "+
				"surface or your adapter) to get an agent_id, then call claim_file "+
				"before editing any repository path so a concurrent session cannot "+
				"clobber your work. A denied claim means another agent holds the "+
				"path — retry or pick another file. Call heartbeat periodically "+
				"and release_file when you are done with a path.",
		),
	)

	addClaim(s, c)
	addRelease(s, c)
	addGetStage(s, c)
	addSetStage(s, c)
	addListAgents(s, c)
	addHeartbeat(s, c)
	addPostIntent(s, c)
	addCheckpoint(s, c)

	// NewStreamableHTTPServer serves at /mcp by default; WithEndpointPath is
	// only effective with Start(), not when used as an http.Handler, so we rely
	// on the mount path in coordinator.Routes to be /mcp.
	return server.NewStreamableHTTPServer(s)
}

// claim_file: acquire or refresh an exclusive write lease.
func addClaim(s *server.MCPServer, c *coordinator.Coordinator) {
	s.AddTool(
		mcp.NewTool("claim_file",
			mcp.WithDescription(
				"Acquire an exclusive write lease on a repository path before editing "+
					"it. Refreshes (re-claims) the lease if this agent already holds the "+
					"path. Returns an error if another agent currently holds it.",
			),
			mcp.WithString("agent_id", mcp.Required(),
				mcp.Description("Your fleet agent_id (from /session/start).")),
			mcp.WithString("file_path", mcp.Required(),
				mcp.Description("Repo-relative path to claim, e.g. src/auth/login.ts.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			agentID, _ := req.RequireString("agent_id")
			path, _ := req.RequireString("file_path")
			decision, holder, err := c.Claim(agentID, path)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if decision == coordinator.GateDeny {
				return mcp.NewToolResultError(
					fmt.Sprintf("denied: %s is locked by agent %s; retry or pick another file", path, holder),
				), nil
			}
			return mcp.NewToolResultText(fmt.Sprintf("claimed: %s", path)), nil
		},
	)
}

// release_file: drop a lease this agent holds.
func addRelease(s *server.MCPServer, c *coordinator.Coordinator) {
	s.AddTool(
		mcp.NewTool("release_file",
			mcp.WithDescription(
				"Release a write lease on a path. Only the holder may release it; "+
					"call this when you are done editing a file so other agents can claim it.",
			),
			mcp.WithString("agent_id", mcp.Required(),
				mcp.Description("Your fleet agent_id.")),
			mcp.WithString("file_path", mcp.Required(),
				mcp.Description("Repo-relative path to release.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			agentID, _ := req.RequireString("agent_id")
			path, _ := req.RequireString("file_path")
			if !c.ReleaseLease(agentID, path) {
				return mcp.NewToolResultError(
					fmt.Sprintf("not released: %s is not held by this agent (or invalid args)", path),
				), nil
			}
			return mcp.NewToolResultText(fmt.Sprintf("released: %s", path)), nil
		},
	)
}

// get_stage: read an agent's current stage.
func addGetStage(s *server.MCPServer, c *coordinator.Coordinator) {
	s.AddTool(
		mcp.NewTool("get_stage",
			mcp.WithDescription("Read an agent's current stage (explore|plan|edit|test|blocked|done)."),
			mcp.WithString("agent_id", mcp.Required(),
				mcp.Description("Fleet agent_id to inspect.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			agentID, _ := req.RequireString("agent_id")
			for _, a := range c.ListAgents() {
				if a.ID == agentID {
					return mcp.NewToolResultText(a.Stage), nil
				}
			}
			return mcp.NewToolResultError(fmt.Sprintf("unknown agent: %s", agentID)), nil
		},
	)
}

// set_stage: update an agent's stage.
func addSetStage(s *server.MCPServer, c *coordinator.Coordinator) {
	s.AddTool(
		mcp.NewTool("set_stage",
			mcp.WithDescription(
				"Update your agent's current stage so the fleet + dashboard can show "+
					"what phase each session is in.",
			),
			mcp.WithString("agent_id", mcp.Required(),
				mcp.Description("Your fleet agent_id.")),
			mcp.WithString("stage", mcp.Required(), stageEnum,
				mcp.Description("New stage.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			agentID, _ := req.RequireString("agent_id")
			stage, _ := req.RequireString("stage")
			if !c.SetStage(agentID, stage) {
				return mcp.NewToolResultError(fmt.Sprintf("unknown agent: %s", agentID)), nil
			}
			return mcp.NewToolResultText(fmt.Sprintf("stage=%s", stage)), nil
		},
	)
}

// list_agents: enumerate the fleet (the M3 done-when observable).
func addListAgents(s *server.MCPServer, c *coordinator.Coordinator) {
	s.AddTool(
		mcp.NewTool("list_agents",
			mcp.WithDescription(
				"List every agent in the fleet with its vendor, task, stage, liveness, "+
					"and held leases. Use this to see who else is working and on what.",
			),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			// Take each snapshot once and reuse it: two ListAgents() calls would
			// be independent snapshots and could disagree if an agent is
			// registered/reaped between them.
			agents := c.ListAgents()
			leases, _ := c.ListLeases()
			held := make(map[string][]string)
			for _, l := range leases {
				held[l.AgentID] = append(held[l.AgentID], l.Path)
			}
			out := make([]map[string]any, 0, len(agents))
			for _, a := range agents {
				paths := held[a.ID]
				if paths == nil {
					paths = []string{} // emit [], not null, for clients that distinguish them
				}
				row := map[string]any{
					"id":             a.ID,
					"vendor":         a.Vendor,
					"task_title":     a.TaskTitle,
					"stage":          a.Stage,
					"alive":          a.Alive,
					"held_paths":     paths,
					"worktree":       a.Worktree,
					"branch":         a.Branch,
					"started_at":     a.StartedAt,
					"last_heartbeat": a.LastHeartbeat,
				}
				out = append(out, row)
			}
			b, _ := json.MarshalIndent(map[string]any{"agents": out}, "", "  ")
			return mcp.NewToolResultText(string(b)), nil
		},
	)
}

// heartbeat: mark an agent live (and optionally set its stage).
func addHeartbeat(s *server.MCPServer, c *coordinator.Coordinator) {
	s.AddTool(
		mcp.NewTool("heartbeat",
			mcp.WithDescription(
				"Mark your agent live so the liveness reaper does not reclaim your "+
					"leases. Call periodically (well under the configured liveness "+
					"window). Optionally updates your stage in one round trip.",
			),
			mcp.WithString("agent_id", mcp.Required(),
				mcp.Description("Your fleet agent_id.")),
			mcp.WithString("stage", stageEnum,
				mcp.Description("Optional new stage to set at the same time.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			agentID, _ := req.RequireString("agent_id")
			stage, _ := req.RequireString("stage")
			if !c.Heartbeat(agentID, stage) {
				return mcp.NewToolResultError(fmt.Sprintf("unknown agent: %s", agentID)), nil
			}
			return mcp.NewToolResultText("ok"), nil
		},
	)
}

// post_intent: record an advisory intent (no lease acquired).
func addPostIntent(s *server.MCPServer, c *coordinator.Coordinator) {
	s.AddTool(
		mcp.NewTool("post_intent",
			mcp.WithDescription(
				"Post an advisory intent (what you are about to do) without acquiring a "+
					"lease. Other sessions see it on the event bus and can steer around it "+
					"before a hard claim is needed.",
			),
			mcp.WithString("agent_id", mcp.Required(),
				mcp.Description("Your fleet agent_id.")),
			mcp.WithString("file_path",
				mcp.Description("Optional path the intent concerns.")),
			mcp.WithString("intent", mcp.Required(),
				mcp.Description("Short description of the intended action, e.g. 'refactor login flow'.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			agentID, _ := req.RequireString("agent_id")
			path, _ := req.RequireString("file_path")
			intent, _ := req.RequireString("intent")
			c.PostIntent(agentID, path, intent)
			return mcp.NewToolResultText("intent posted"), nil
		},
	)
}

// checkpoint: force an immediate snapshot of an agent's worktree to its orphan
// ref, bypassing the every-N / idle thresholds. Handy before a risky op.
func addCheckpoint(s *server.MCPServer, c *coordinator.Coordinator) {
	s.AddTool(
		mcp.NewTool("checkpoint",
			mcp.WithDescription(
				"Force an immediate snapshot of your worktree to its orphan ref "+
					"refs/agent-checkpoints/<agent_id> (the recovery substrate). Use before a "+
					"risky operation so your work survives even if a later merge drops it. "+
					"No-op with an error if git isolation is not configured.",
			),
			mcp.WithString("agent_id", mcp.Required(),
				mcp.Description("Your fleet agent_id.")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			agentID, _ := req.RequireString("agent_id")
			ref, err := c.CheckpointNow(agentID)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(fmt.Sprintf("checkpoint: %s", ref)), nil
		},
	)
}
