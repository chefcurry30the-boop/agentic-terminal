// Command agentic is the operator CLI for the Agentic Terminal. It launches
// agentic CLI sessions inside coordinator-managed worktrees.
//
// Subcommands:
//
//	agentic add <vendor> <task title...>
//	    Health-check the coordinator, register a session (which mints an agent_id
//	    and creates a per-agent worktree), generate the vendor's adapter config
//	    into the worktree, then launch the vendor CLI there with the agent_id
//	    baked into every hook URL.
//
//	agentic health
//	    Check that the coordinator is reachable.
//
//	agentic rm <agent_id>
//	    End a session (release leases, mark dead) and best-effort remove its
//	    worktree.
//
// The coordinator address comes from --addr or $AGENTIC_ADDR (default
// 127.0.0.1:7777). The repo root is derived from the current directory.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/buildwright/agentic-terminal/internal/adapters"
	"github.com/google/uuid"
)

const defaultAddr = "127.0.0.1:7777"

func main() {
	addr := func() string {
		if a := os.Getenv("AGENTIC_ADDR"); a != "" {
			return a
		}
		return defaultAddr
	}
	// No subcommand: launch the app (ensure coord + tmux + session, attach).
	if len(os.Args) < 2 {
		appCmd(addr(), nil)
		return
	}
	// A leading flag (e.g. `agentic --addr 127.0.0.1:7788`) means the bare app with
	// flags — not an "unknown subcommand". Route it to appCmd so --addr works for
	// the app entry point the same way it does for the subcommands.
	if strings.HasPrefix(os.Args[1], "-") && os.Args[1] != "-h" && os.Args[1] != "--help" {
		appCmd(addr(), os.Args[1:])
		return
	}
	switch os.Args[1] {
	case "add":
		addCmd(addr(), os.Args[2:])
	case "health":
		healthCmd(addr(), os.Args[2:])
	case "rm":
		rmCmd(addr(), os.Args[2:])
	case "merge":
		mergeCmd(addr(), os.Args[2:])
	case "replay":
		replayCmd(os.Args[2:])
	case "file-history":
		fileHistoryCmd(addr(), os.Args[2:])
	case "cockpit":
		cockpitCmd(addr(), os.Args[2:])
	case "coord":
		coordCmd(os.Args[2:])
	case "wire-adapter":
		wireAdapterCmd(os.Args[2:])
	case "stop":
		stopCmd(addr(), os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `agentic — the terminal app for claude code fleets

Usage:
  agentic                          launch the app (ensure coordinator + tmux + session, attach)
  agentic cockpit                  run the fleet TUI in the foreground (window 0)
  agentic coord [--repo <repo>]    run the coordinator daemon in the foreground
  agentic stop                     stop the coordinator named by .agentic/coordinator.pid
  agentic add <vendor> <task...>   register a session + launch the CLI in its worktree
  agentic health                   check the coordinator is reachable
  agentic rm <agent_id>            end a session and remove its worktree
  agentic merge <agent_id>         integrate an agent's branch into trunk (--continue/--abort/--status)
  agentic replay <agent_id>        recover a losing agent's checkpoint onto trunk (--onto/--continue/--abort)
  agentic file-history <path>      per-file timeline: per-agent checkpoint snapshots + bus events (time-travel)
  agentic wire-adapter <id> <worktree> <branch> <addr>
      bake an agent's .claude hooks + .mcp.json + skills into a worktree (used by the native app before spawning claude)

Flags:
  --addr <host:port>   coordinator address (default 127.0.0.1:7777, or $AGENTIC_ADDR)

Inside the cockpit: press i to type, then "add claude <task>". Tab switches to the
agent's tmux window (Ctrl-b 0 returns). Vendors: claude (others later).
`)
}

func addCmd(addr string, args []string) {
	// Pull --addr out of the args BEFORE flag parsing. Go's flag package stops at
	// the first non-flag positional, so `agentic add claude "do thing" --addr X`
	// would otherwise swallow "--addr X" into the task title. We want --addr to
	// work in any position (S4 fix).
	addr, args = extractAddrFlag(addr, args)

	fs := flag.NewFlagSet("add", flag.ExitOnError)
	addrFlag := fs.String("addr", addr, "coordinator address (host:port)")
	fs.Parse(args)
	rest := fs.Args()
	if len(rest) < 2 {
		fmt.Fprintln(os.Stderr, "usage: agentic add <vendor> <task title...>")
		os.Exit(2)
	}
	vendor := rest[0]
	taskTitle := strings.Join(rest[1:], " ")
	addr = *addrFlag

	if err := healthCheck(addr); err != nil {
		fmt.Fprintf(os.Stderr, "coordinator unreachable at %s: %v\n", addr, err)
		fmt.Fprintf(os.Stderr, "start it first:  agentic-coord -repo <repo> -addr %s\n", addr)
		os.Exit(1)
	}

	// Register the session. The coordinator mints the agent_id and creates the
	// per-agent worktree; we get both back and bake the id into the adapter.
	body, _ := json.Marshal(map[string]string{
		"vendor":            vendor,
		"native_session_id": uuid.NewString(),
		"task_title":        taskTitle,
	})
	resp, err := http.Post("http://"+addr+"/session/start", "application/json", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(os.Stderr, "session/start: %v\n", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errOut, _ := io.ReadAll(resp.Body)
		fmt.Fprintf(os.Stderr, "session/start failed (%d): %s\n", resp.StatusCode, errOut)
		os.Exit(1)
	}
	var sr sessionStartResp
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		fmt.Fprintf(os.Stderr, "decode session/start response: %v\n", err)
		os.Exit(1)
	}
	if sr.Worktree == "" {
		fmt.Fprintf(os.Stderr, "session/start returned no worktree — is the coordinator running with --repo?\n")
		os.Exit(1)
	}

	// Generate the vendor adapter into the worktree (agent_id baked in).
	switch vendor {
	case "claude":
		if err := adapters.Generate(sr.Worktree, sr.AgentID, sr.Branch, addr); err != nil {
			fmt.Fprintf(os.Stderr, "generate adapter: %v\n", err)
			// Full cleanup so a half-baked session + worktree isn't left behind:
			// end the session (releases leases, marks dead) AND remove the
			// worktree/branch the coordinator already created for it.
			cleanupFailedSession(addr, sr.AgentID)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "vendor %q not supported yet (M5 supports claude)\n", vendor)
		os.Exit(2)
	}

	fmt.Printf("launched %s session %s\n  worktree: %s\n  branch:  %s\n  mcp:     http://%s/mcp\n",
		vendor, sr.AgentID, sr.Worktree, sr.Branch, addr)

	// Launch the vendor CLI in the worktree, interactive. The adapter's hooks
	// fire against the coordinator; the agent_id is baked into every hook URL.
	if err := launchVendor(vendor, addr, sr); err != nil {
		fmt.Fprintf(os.Stderr, "launch %s: %v\n", vendor, err)
		os.Exit(1)
	}

	// Safety net: ensure the session is ended even if claude's SessionEnd hook
	// didn't fire (crash). Idempotent — a duplicate end is harmless.
	_, _ = http.Post("http://"+addr+"/session/end", "application/json",
		bytes.NewReader([]byte(`{"agent_id":"`+sr.AgentID+`"}`)))
}

// launchVendor execs the vendor CLI in the worktree with stdin/stdout/stderr
// passed through and agentic env injected. The child replaces this process's
// interaction; when it exits, control returns here.
func launchVendor(vendor, addr string, sr sessionStartResp) error {
	var name string
	switch vendor {
	case "claude":
		name = "claude"
	default:
		return fmt.Errorf("vendor %q not supported", vendor)
	}
	cmd := exec.Command(name)
	cmd.Dir = sr.Worktree
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(),
		"AGENTIC_COORDINATOR=http://"+addr,
		"AGENTIC_AGENT_ID="+sr.AgentID,
		"AGENTIC_VENDOR="+vendor,
		"AGENTIC_WORKTREE="+sr.Worktree,
		"AGENTIC_BRANCH="+sr.Branch,
	)
	return cmd.Run()
}

func healthCmd(addr string, args []string) {
	addr, args = extractAddrFlag(addr, args)
	fs := flag.NewFlagSet("health", flag.ExitOnError)
	addrFlag := fs.String("addr", addr, "coordinator address (host:port)")
	fs.Parse(args)
	addr = *addrFlag
	if err := healthCheck(addr); err != nil {
		fmt.Fprintf(os.Stderr, "coordinator unreachable at %s: %v\n", addr, err)
		os.Exit(1)
	}
	fmt.Printf("coordinator reachable at %s\n", addr)
}

func rmCmd(addr string, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "usage: agentic rm <agent_id>")
		os.Exit(2)
	}
	agentID := args[0]
	body, _ := json.Marshal(map[string]string{"agent_id": agentID})
	resp, err := http.Post("http://"+addr+"/session/end", "application/json", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(os.Stderr, "session/end: %v\n", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		errOut, _ := io.ReadAll(resp.Body)
		fmt.Fprintf(os.Stderr, "session/end failed (%d): %s\n", resp.StatusCode, errOut)
		os.Exit(1)
	}
	fmt.Printf("ended session %s\n", agentID)

	// Best-effort worktree removal. The worktree path is derived from the repo
	// root + the agent_id; if git worktree remove fails (already gone, busy),
	// we report but don't fail — the session is already ended.
	repo, err := gitTopLevel()
	if err == nil {
		removeWorktreeBestEffort(repo, agentID)
	}
}

// cleanupFailedSession is the rollback path for a failed `agentic add`: end the
// session (releases any leases, marks the agent dead) and remove the worktree
// + branch the coordinator already created. Without this, every failed Generate
// would leak a worktree dir and an agent/<id> branch (M1 fix).
func cleanupFailedSession(addr, agentID string) {
	body, _ := json.Marshal(map[string]string{"agent_id": agentID})
	_, _ = http.Post("http://"+addr+"/session/end", "application/json", bytes.NewReader(body))
	if repo, err := gitTopLevel(); err == nil {
		removeWorktreeBestEffort(repo, agentID)
	}
}

// removeWorktreeBestEffort removes the per-agent worktree dir AND its
// agent/<id> branch, mirroring coordinator.Manager.RemoveWorktree. The worktree
// path is derived from the repo root + agent_id. Failures (already gone, busy)
// are reported but not fatal — the caller has already ended the session, which
// is the part that matters for correctness. Without the branch delete, a
// failed `agentic add` would leak an agent/<id> branch every time (M1 fix).
func removeWorktreeBestEffort(repo, agentID string) {
	wt := filepath.Join(repo, ".agentic", "worktrees", agentID)
	if _, err := os.Stat(wt); err == nil {
		rem := exec.Command("git", "-C", repo, "worktree", "remove", "--force", wt)
		if err := rem.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "note: worktree remove %s: %v (session ended regardless)\n", wt, err)
		} else {
			fmt.Printf("removed worktree %s\n", wt)
		}
	}
	// Force-delete the agent/<id> branch. -D handles unmerged branches; the
	// checkpoint orphan ref is independent and intentionally left untouched.
	branch := "agent/" + agentID
	del := exec.Command("git", "-C", repo, "branch", "-D", branch)
	if out, err := del.CombinedOutput(); err != nil {
		// "branch not found" when already gone — not worth reporting.
		if !strings.Contains(strings.ToLower(string(out)), "not found") {
			fmt.Fprintf(os.Stderr, "note: branch -D %s: %v\n%s", branch, err, out)
		}
	}
}

// --- helpers ---------------------------------------------------------------

type sessionStartResp struct {
	AgentID        string `json:"agent_id"`
	Worktree       string `json:"worktree"`
	Branch         string `json:"branch"`
	MCPEndpoint    string `json:"mcp_endpoint"`
	ScratchpadPath string `json:"scratchpad_path"`
}

func healthCheck(addr string) error {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz status %d", resp.StatusCode)
	}
	return nil
}

func gitTopLevel() (string, error) {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-toplevel: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// extractAddrFlag scans args for `--addr <val>` or `--addr=<val>` in any position
// and returns the resolved address (falling back to the incoming default) plus
// the args with the flag pair removed. This lets `agentic add <vendor> <task...>
// --addr X` work even though Go's flag package stops parsing at the first
// positional (S4 fix).
func extractAddrFlag(def string, args []string) (string, []string) {
	out := make([]string, 0, len(args))
	resolved := def
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--addr":
			if i+1 < len(args) {
				resolved = args[i+1]
				i++ // skip the value
			}
		case strings.HasPrefix(a, "--addr="):
			resolved = strings.TrimPrefix(a, "--addr=")
		default:
			out = append(out, a)
		}
	}
	return resolved, out
}
