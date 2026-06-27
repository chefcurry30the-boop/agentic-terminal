// app.go implements the `agentic` app entry point. The bare `agentic` command
// self-daemonizes the loopback coordinator, then launches the native macOS app
// (Agentic.app) which is the real UI — a SwiftUI window with a SwiftTerm terminal
// per agent. The legacy bubbletea cockpit (`agentic cockpit`) remains for
// headless/SSH contexts; the tmux multiplexing path was removed when the app went
// native.
//
// Subcommands wired here:
//
//	agentic            ensure coord + launch Agentic.app (the app)
//	agentic cockpit    run the bubbletea cockpit in the foreground (legacy TUI)
//	agentic coord      run the coordinator in the foreground (self-daemonized by `agentic`)
//	agentic stop       SIGTERM the coordinator named by <repo>/.agentic/coordinator.pid
//
// The pre-existing add/health/rm subcommands live in main.go.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/buildwright/agentic-terminal/internal/cockpit"
	"github.com/buildwright/agentic-terminal/internal/coordinator"
	"github.com/buildwright/agentic-terminal/internal/mcpserver"
	"github.com/buildwright/agentic-terminal/internal/repo"
)

// appCmd is the `agentic` entry point: ensure the coordinator daemon is running,
// then launch the native macOS app (Agentic.app), passing it the coordinator
// address and this binary's path so the app can shell out for adapter wiring.
// The coordinator is Setsid-detached (survives `agentic` exit); the app runs as
// its own process. The legacy bubbletea cockpit remains available via the
// `agentic cockpit` subcommand for headless/SSH contexts.
//
// Subcommands wired here:
//
//	agentic            ensure coord + launch Agentic.app (the app)
//	agentic cockpit    run the bubbletea cockpit in the foreground (legacy TUI)
//	agentic coord      run the coordinator in the foreground (self-daemonized by `agentic`)
//	agentic stop       SIGTERM the coordinator named by <repo>/.agentic/coordinator.pid
//
// The pre-existing add/health/rm subcommands live in main.go.
func appCmd(addr string, args []string) {
	addr, args = extractAddrFlag(addr, args)
	fs := flag.NewFlagSet("agentic", flag.ExitOnError)
	addrFlag := fs.String("addr", addr, "coordinator address (host:port)")
	appFlag := fs.String("app", "", "path to Agentic.app to launch (default: <binary-dir>/app/build/Agentic.app)")
	fs.Parse(args)
	addr = *addrFlag
	appPath := *appFlag

	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve own binary: %v\n", err)
		os.Exit(1)
	}

	root, err := repo.TopLevel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentic must run inside a git repo: %v\n", err)
		os.Exit(1)
	}
	dataDir := filepath.Join(root, ".agentic")

	if err := ensureCoordinator(addr, dataDir, root); err != nil {
		fmt.Fprintf(os.Stderr, "start coordinator: %v\n", err)
		os.Exit(1)
	}

	// Default app bundle location: next to this binary (<binary-dir>/app/build/
	// Agentic.app), mirroring the Makefile's SwiftPM + bundle.sh output. Resolved
	// from os.Executable, NOT repo.TopLevel — agentic-terminal may be an untracked
	// subtree of a parent repo whose toplevel is a different dir, so the git
	// toplevel is the wrong anchor for the app bundle. Overridable with --app.
	if appPath == "" {
		appPath = filepath.Join(filepath.Dir(self), "app", "build", "Agentic.app")
	}
	if _, err := os.Stat(appPath); err != nil {
		fmt.Fprintf(os.Stderr, "Agentic.app not found at %s\n", appPath)
		fmt.Fprintf(os.Stderr, "build it first:  make build\n")
		fmt.Fprintf(os.Stderr, "then re-run:     ./agentic\n")
		fmt.Fprintf(os.Stderr, "or pass a custom bundle:  ./agentic --app /path/to/Agentic.app\n")
		os.Exit(1)
	}
	// `open -a <bundle> --args …` launches the app and forwards the remaining
	// tokens to it as ProcessInfo.arguments. The Swift app parses --addr/--bin.
	// Caveat: if Agentic.app is already running, `open -a` activates it but does
	// NOT re-deliver --args (args are consumed only at first launch). For v1
	// (single coordinator on the default loopback addr) that's fine; a future
	// multi-window/`-n` path would force a new instance instead.
	open := exec.Command("open", "-a", appPath, "--args", "--addr", addr, "--bin", self)
	if out, err := open.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "launch Agentic.app: %v: %s\n", err, strings.TrimSpace(string(out)))
		os.Exit(1)
	}
	// The coordinator is detached; the app is now its own process. `agentic`
	// has done its job (ensure + launch) and can return.
	fmt.Printf("launched Agentic.app (coordinator at %s)\n", addr)
}

// ensureCoordinator guarantees a coordinator is reachable at addr. If a pid file
// names a live process and it answers /healthz, reuse it. Otherwise spawn
// `agentic coord` as a detached child (Setsid, stdio to a log file) and poll
// /healthz until it is up (or we time out). repo is passed through as --repo so
// the coordinator enables git isolation and can mint worktrees — without it,
// /session/start returns no worktree and every `add` would fail.
func ensureCoordinator(addr, dataDir, repo string) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("mkdir data dir: %w", err)
	}
	if healthCheck(addr) == nil {
		return nil // already running (ours or a hand-started one)
	}
	pidPath := filepath.Join(dataDir, "coordinator.pid")
	if pidAlive(pidPath) {
		// Process exists but isn't answering healthz yet — give it a moment.
		if waitForHealthz(addr, 3*time.Second) == nil {
			return nil
		}
	}
	_ = os.Remove(pidPath)

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve own binary: %w", err)
	}
	logPath := filepath.Join(dataDir, "coordinator.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open coord log: %w", err)
	}
	defer logFile.Close()

	args := []string{"coord", "--addr", addr, "--data", dataDir}
	if repo != "" {
		args = append(args, "--repo", repo)
	}
	c := exec.Command(self, args...)
	c.Dir = dataDir
	c.Stdin = nil
	c.Stdout = logFile
	c.Stderr = logFile
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // detach: survives `agentic` exit
	if err := c.Start(); err != nil {
		return fmt.Errorf("spawn coordinator: %w", err)
	}
	// Re-parented by init (Setsid); we don't wait on it. Record a hint pid for
	// `agentic stop`, though the coordinator also writes coordinator.pid itself.
	// If healthz never comes up, remove the stale pid file so a concurrent
	// `agentic stop` doesn't signal the dying (or pid-recycled) child.
	_ = os.WriteFile(pidPath, []byte(strconv.Itoa(c.Process.Pid)+"\n"), 0o644)
	if err := waitForHealthz(addr, 8*time.Second); err != nil {
		_ = os.Remove(pidPath)
		return fmt.Errorf("coordinator did not come up at %s (see %s): %w", addr, logPath, err)
	}
	return nil
}

func waitForHealthz(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if healthCheck(addr) == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out after %s", timeout)
}

// pidAlive returns true if the pid file exists and names a running process.
func pidAlive(pidPath string) bool {
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// Signal 0 probes existence without delivering a signal. On Unix this returns
	// ESRCH if the process is gone.
	return p.Signal(syscall.Signal(0)) == nil
}

// cockpitCmd runs the bubbletea cockpit in the foreground. It is what window 0 of
// the "agentic" session runs; exposing it as a subcommand also lets a developer
// run the TUI directly inside an existing tmux for debugging.
func cockpitCmd(addr string, args []string) {
	addr, args = extractAddrFlag(addr, args)
	fs := flag.NewFlagSet("cockpit", flag.ExitOnError)
	addrFlag := fs.String("addr", addr, "coordinator address (host:port)")
	repoFlag := fs.String("repo", "", "repository root (auto-detected from cwd if empty)")
	fs.Parse(args)
	addr = *addrFlag
	root := *repoFlag
	if root == "" {
		r, err := repo.TopLevel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "cockpit must run inside a git repo (or pass --repo): %v\n", err)
			os.Exit(1)
		}
		root = r
	}
	p := tea.NewProgram(cockpit.NewModel(addr, root), tea.WithAltScreen(), tea.WithMouseCellMotion())
	if _, err := p.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "cockpit: %v\n", err)
		os.Exit(1)
	}
}

// coordCmd runs the coordinator in the foreground (the same flags as the
// `agentic-coord` binary). The bare `agentic` command spawns this detached; a
// developer can also run it directly to see logs inline.
func coordCmd(args []string) {
	opts := coordinator.Options{
		Addr:             defaultAddr,
		DataDir:          ".agentic",
		LeaseTTL:         5 * time.Minute,
		Liveness:         90 * time.Second,
		SweepInterval:    30 * time.Second,
		LivenessInterval: 15 * time.Second,
		CheckpointEvery:  5,
		CheckpointIdle:   60 * time.Second,
		CheckpointTick:   5 * time.Second,
	}
	fs := flag.NewFlagSet("coord", flag.ExitOnError)
	fs.StringVar(&opts.Addr, "addr", opts.Addr, "listen address (loopback only)")
	fs.StringVar(&opts.DataDir, "data", opts.DataDir, "coordinator data directory")
	fs.DurationVar(&opts.LeaseTTL, "lease-ttl", opts.LeaseTTL, "write-lease TTL")
	fs.DurationVar(&opts.Liveness, "liveness", opts.Liveness, "agent heartbeat staleness before reaping")
	fs.DurationVar(&opts.SweepInterval, "sweep-interval", opts.SweepInterval, "lease expiry sweep interval")
	fs.DurationVar(&opts.LivenessInterval, "liveness-interval", opts.LivenessInterval, "agent liveness check interval")
	fs.StringVar(&opts.Repo, "repo", "", "repository root for per-agent worktrees (empty disables git isolation)")
	fs.StringVar(&opts.Trunk, "trunk", "", "integration-base branch (auto-detected)")
	fs.IntVar(&opts.CheckpointEvery, "checkpoint-every", opts.CheckpointEvery, "snapshot each worktree after this many writes")
	fs.DurationVar(&opts.CheckpointIdle, "checkpoint-idle", opts.CheckpointIdle, "snapshot a worktree after this much write inactivity")
	fs.DurationVar(&opts.CheckpointTick, "checkpoint-tick", opts.CheckpointTick, "checkpoint runner tick interval")
	var protected stringSlice
	fs.Var(&protected, "protected", "protected-path regex (deny writes to matching repo-relative paths; repeatable; empty uses safe defaults)")
	fs.Parse(args)
	opts.ProtectedPaths = protected
	opts.MCPFactory = mcpserver.New
	if err := coordinator.Run(context.Background(), opts); err != nil {
		log.Fatalf("%v", err)
	}
}

// stopCmd SIGTERMs the coordinator named by <dataDir>/coordinator.pid (derived
// from the repo root). It refuses to signal a pid that isn't actually a
// coordinator (a recycled pid could otherwise SIGTERM an unrelated process) by
// checking the pid's command line contains "coord". Idempotent: a missing pid
// file or an already-dead coordinator is reported but not fatal.
func stopCmd(addr string, args []string) {
	addr, args = extractAddrFlag(addr, args)
	fs := flag.NewFlagSet("stop", flag.ExitOnError)
	addrFlag := fs.String("addr", addr, "coordinator address (host:port)")
	fs.Parse(args)
	addr = *addrFlag

	root, err := repo.TopLevel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "not in a git repo: %v\n", err)
		os.Exit(1)
	}
	pidPath := filepath.Join(root, ".agentic", "coordinator.pid")
	// If the coordinator isn't answering healthz, it's already down — just clean
	// up a stale pid file rather than risk signalling whatever pid recycled into
	// the pid file's slot.
	if healthCheck(addr) != nil {
		_ = os.Remove(pidPath)
		fmt.Println("coordinator not reachable (already stopped?)")
		return
	}
	data, err := os.ReadFile(pidPath)
	if err != nil {
		fmt.Println("coordinator is running but no pid file found; stop it manually")
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		fmt.Fprintf(os.Stderr, "bad pid file %q\n", strings.TrimSpace(string(data)))
		os.Exit(1)
	}
	// Verify the pid is actually a coordinator (argv contains "coord") before
	// signalling, so a recycled pid never gets us to SIGTERM an innocent process.
	if !isCoordProcess(pid) {
		_ = os.Remove(pidPath)
		fmt.Fprintf(os.Stderr, "pid %d is not a coordinator (stale pid file removed); coordinator still running at %s\n", pid, addr)
		os.Exit(1)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		fmt.Fprintf(os.Stderr, "find process %d: %v\n", pid, err)
		os.Exit(1)
	}
	if err := p.Signal(syscall.SIGTERM); err != nil {
		fmt.Fprintf(os.Stderr, "signal %d: %v\n", pid, err)
		os.Exit(1)
	}
	// Wait briefly for the pid file to vanish (the coordinator removes it on
	// shutdown) so `agentic` immediately following `agentic stop` doesn't reuse
	// the dying daemon.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(pidPath) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Printf("stopped coordinator (pid %d)\n", pid)
}

// isCoordProcess returns true if the process at pid has a command line that
// contains "coord" (i.e. it's an `agentic coord` / `agentic-coord` invocation).
// Uses `ps`, which is available on both darwin and Linux. On any error it
// returns false (fail safe: don't signal an unverified pid).
func isCoordProcess(pid int) bool {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "coord")
}

// stringSlice is a repeatable flag value: `--protected a --protected b` collects
// into [a, b]. Used for the protected-path policy patterns (MG #8).
type stringSlice []string

func (s *stringSlice) String() string     { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error { *s = append(*s, v); return nil }
