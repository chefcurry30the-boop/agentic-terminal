package coordinator

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/buildwright/agentic-terminal/internal/git"
	"github.com/buildwright/agentic-terminal/internal/store"
)

// Options configures a coordinator daemon run. Zero durations fall back to the
// same defaults as the Config (see Config.withDefaults); flags in cmd/coordinator
// and `agentic coord` map onto this struct.
type Options struct {
	Addr             string
	DataDir          string
	LeaseTTL         time.Duration
	Liveness         time.Duration
	SweepInterval    time.Duration
	LivenessInterval time.Duration
	Repo             string
	Trunk            string
	CheckpointEvery  int
	CheckpointIdle   time.Duration
	CheckpointTick   time.Duration
	ProtectedPaths   []string // MG (#8): protected-path regexes (empty → safe defaults)

	// MCPFactory builds the streamable-HTTP MCP handler mounted at /mcp. It is
	// injected by the caller (cmd/coordinator or `agentic coord`) to avoid an
	// import cycle: internal/mcpserver imports this package, so this package
	// cannot import it back. Nil disables the /mcp endpoint.
	MCPFactory func(*Coordinator) http.Handler
}

// Run starts a coordinator daemon and blocks until ctx is cancelled by a
// SIGINT/SIGTERM. It is the shared entry point for the standalone `agentic-coord`
// binary and the `agentic coord` subcommand, so a single binary can self-daemonize
// (the app spawns `agentic coord` as a detached child). Behavior is identical to
// the historical cmd/coordinator/main.go; this just makes it callable.
//
// It writes <dataDir>/coordinator.pid at start and removes it on shutdown so
// `agentic stop` can find + signal the daemon without a new endpoint.
func Run(ctx context.Context, opts Options) error {
	if !IsLoopback(opts.Addr) {
		return fmt.Errorf("refusing to bind non-loopback address %q; coordinator is single-host only", opts.Addr)
	}
	if opts.DataDir == "" {
		opts.DataDir = ".agentic"
	}
	if err := os.MkdirAll(opts.DataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	dbPath := filepath.Join(opts.DataDir, "coordinator.db")
	busPath := filepath.Join(opts.DataDir, "bus.jsonl")

	db, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer db.Close()
	log.Printf("store opened (WAL): %s", dbPath)

	bus, err := OpenBus(busPath)
	if err != nil {
		return fmt.Errorf("open bus: %w", err)
	}
	defer bus.Close()

	cfg := Config{
		LeaseTTL:          opts.LeaseTTL,
		AgentLiveness:     opts.Liveness,
		McpEndpoint:       "http://" + opts.Addr + "/mcp",
		ProtectedPatterns: opts.ProtectedPaths,
	}
	if opts.Repo != "" {
		mgr, err := git.Open(opts.Repo, opts.Trunk)
		if err != nil {
			return fmt.Errorf("open repo %q: %w (is it a git repo with at least one commit?)", opts.Repo, err)
		}
		log.Printf("git isolation ON: root=%s trunk=%s", mgr.Root(), mgr.Trunk())
		cfg.Git = mgr
		cfg.CheckpointEvery = opts.CheckpointEvery
		cfg.CheckpointIdle = opts.CheckpointIdle
		cfg.CheckpointTick = opts.CheckpointTick
	}

	c := New(store.New(db), bus, cfg)

	runCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	c.StartSweeper(runCtx, opts.SweepInterval)
	c.StartLiveness(runCtx, opts.LivenessInterval)
	c.StartCheckpointRunner(runCtx)
	c.StartWatcher(runCtx) // M7: advisory fsnotify WARN layer (no-op w/o git isolation)

	var mcpHandler http.Handler
	if opts.MCPFactory != nil {
		mcpHandler = opts.MCPFactory(c)
	}

	srv := &http.Server{
		Addr:              opts.Addr,
		Handler:           c.Routes(mcpHandler),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
	}

	// Write a pid file so `agentic stop` can signal the daemon cleanly without
	// needing a /shutdown endpoint. Removed on shutdown; a stale pid file is
	// tolerated (the process it names may already be gone).
	pidPath := filepath.Join(opts.DataDir, "coordinator.pid")
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil {
		log.Printf("write pid file: %v", err)
	} else {
		defer os.Remove(pidPath)
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("agentic coordinator listening on http://%s (REST + MCP at /mcp)", opts.Addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-runCtx.Done():
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("server: %w", err)
		}
	}

	log.Printf("shutting down...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	c.Close()
	return nil
}

// IsLoopback returns true if the host in addr resolves to a loopback address.
// An empty host (e.g. ":7777") means bind-all-interfaces and is rejected — the
// coordinator is single-host only and must never listen on a public interface.
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "" {
		return false
	}
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		return true
	}
	ips, err := net.LookupHost(host)
	if err != nil {
		return false
	}
	for _, ip := range ips {
		parsed := net.ParseIP(ip)
		if parsed != nil && !parsed.IsLoopback() {
			return false
		}
	}
	return len(ips) > 0
}
