// Command coordinator is the Agentic Terminal coordinator daemon.
//
// It exposes an HTTP service on 127.0.0.1:<port> that CLI adapters
// (claude code, opencode, ...) call before writing to disk so concurrent
// sessions on the same project cannot silently clobber each other's work.
//
// Surface: /session/start, /session/heartbeat, /session/end,
// /gate/pre-write, /gate/post-write, /lease/release, /agents, /leases, /healthz,
// plus claude HTTP hooks at /hook/{agentID}/*. State persists to SQLite and
// reloads on restart; bus events append to bus.jsonl.
//
// The actual daemon logic lives in internal/coordinator.Run so the same binary
// family (the `agentic coord` subcommand) can self-daemonize without a separate
// binary. This file is just the flag parser + entry point.
package main

import (
	"context"
	"flag"
	"log"
	"strings"
	"time"

	"github.com/buildwright/agentic-terminal/internal/coordinator"
	"github.com/buildwright/agentic-terminal/internal/mcpserver"
)

// stringSlice is a repeatable flag value: `--protected a --protected b` collects
// into [a, b]. Used for the protected-path policy patterns (MG #8).
type stringSlice []string

func (s *stringSlice) String() string     { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error { *s = append(*s, v); return nil }

func main() {
	opts := coordinator.Options{
		Addr:             "127.0.0.1:7777",
		DataDir:          ".agentic",
		LeaseTTL:         5 * time.Minute,
		Liveness:         90 * time.Second,
		SweepInterval:    30 * time.Second,
		LivenessInterval: 15 * time.Second,
		CheckpointEvery:  5,
		CheckpointIdle:   60 * time.Second,
		CheckpointTick:   5 * time.Second,
	}
	var protected stringSlice
	flag.StringVar(&opts.Addr, "addr", opts.Addr, "listen address (loopback only)")
	flag.StringVar(&opts.DataDir, "data", opts.DataDir, "coordinator data directory (sqlite + bus log)")
	flag.DurationVar(&opts.LeaseTTL, "lease-ttl", opts.LeaseTTL, "write-lease TTL")
	flag.DurationVar(&opts.Liveness, "liveness", opts.Liveness, "agent heartbeat staleness before reaping")
	flag.DurationVar(&opts.SweepInterval, "sweep-interval", opts.SweepInterval, "lease expiry sweep interval")
	flag.DurationVar(&opts.LivenessInterval, "liveness-interval", opts.LivenessInterval, "agent liveness check interval")
	flag.StringVar(&opts.Repo, "repo", "", "repository root for per-agent worktrees (empty disables git isolation)")
	flag.StringVar(&opts.Trunk, "trunk", "", "integration-base branch (auto-detected: origin HEAD, then main, then master)")
	flag.IntVar(&opts.CheckpointEvery, "checkpoint-every", opts.CheckpointEvery, "snapshot each worktree after this many writes")
	flag.DurationVar(&opts.CheckpointIdle, "checkpoint-idle", opts.CheckpointIdle, "snapshot a worktree after this much write inactivity")
	flag.DurationVar(&opts.CheckpointTick, "checkpoint-tick", opts.CheckpointTick, "checkpoint runner tick interval")
	flag.Var(&protected, "protected", "protected-path regex (deny writes to matching repo-relative paths; repeatable; empty uses safe defaults)")
	flag.Parse()
	opts.ProtectedPaths = protected
	opts.MCPFactory = mcpserver.New

	if err := coordinator.Run(context.Background(), opts); err != nil {
		log.Fatalf("%v", err)
	}
}
