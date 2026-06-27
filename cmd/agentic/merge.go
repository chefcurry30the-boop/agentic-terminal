package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/buildwright/agentic-terminal/internal/git"
)

// merge.go wires the M9 merge + replay surfaces into the `agentic` CLI.
//
//	agentic merge <id>              integrate an agent's branch into trunk (POST /merge)
//	agentic merge <id> --continue   complete a resolved merge (POST /merge/continue)
//	agentic merge <id> --abort      cancel an in-progress merge (POST /merge/abort)
//	agentic merge <id> --status     show the current merge state (GET /merge)
//	agentic replay <id>             cherry-pick an agent's checkpoint onto trunk (recovery)
//	agentic replay <id> --onto <b>  ...onto a chosen branch instead of trunk
//	agentic replay <id> --continue  complete a resolved replay cherry-pick
//	agentic replay <id> --abort     cancel an in-progress replay
//
// merge talks to the coordinator over HTTP (the coordinator owns the merge
// lifecycle + agent merge-pause); replay is a LOCAL git operation (the checkpoint
// orphan ref lives in the repo, no coordinator needed) so an operator can recover
// a losing agent's work even with the coordinator down.

// mergeRespJSON mirrors coordinator/git MergeResult (subset the CLI prints),
// plus the `{"ok":..,"aborted":..}` shape the /merge/abort handler returns.
type mergeRespJSON struct {
	AgentID         string         `json:"agent_id"`
	Branch          string         `json:"branch"`
	Trunk           string         `json:"trunk"`
	StagingWorktree string         `json:"staging_worktree"`
	StagingBranch   string         `json:"staging_branch"`
	MergeCommit     string         `json:"merge_commit"`
	Conflict        bool           `json:"conflict"`
	Conflicts       []string       `json:"conflicts"`
	Done            bool           `json:"done"`
	Ok              bool           `json:"ok"`
	Aborted         bool           `json:"aborted"`
	Error           string         `json:"error"`
	Result          *mergeRespJSON `json:"result"`
}

// effective flattens the nested "result" an error response wraps.
func (m mergeRespJSON) effective() mergeRespJSON {
	if m.Result != nil {
		return *m.Result
	}
	return m
}

func mergeCmd(addr string, args []string) {
	addr, args = extractAddrFlag(addr, args)
	// Hand-scan the action flags so they work in ANY position (Go's flag.Parse
	// stops at the first positional, so `agentic merge <id> --continue` would
	// otherwise drop --continue and silently re-run POST /merge — same class of
	// bug as the S4 --addr fix). Exactly one action flag is allowed.
	var continueFlag, abortFlag, statusFlag bool
	var pos []string
	for _, a := range args {
		switch a {
		case "--continue":
			continueFlag = true
		case "--abort":
			abortFlag = true
		case "--status":
			statusFlag = true
		case "-h", "--help":
			fmt.Fprintln(os.Stderr, "usage: agentic merge <agent_id> [--continue|--abort|--status] [--addr <host:port>]")
			os.Exit(0)
		default:
			// extractAddrFlag already consumed --addr; any other long flag is a
			// typo (e.g. --contnue) that would otherwise become the agent_id.
			if strings.HasPrefix(a, "--") {
				fmt.Fprintf(os.Stderr, "merge: unknown flag %q\n", a)
				os.Exit(2)
			}
			pos = append(pos, a)
		}
	}
	if len(pos) < 1 {
		fmt.Fprintln(os.Stderr, "usage: agentic merge <agent_id> [--continue|--abort|--status]")
		os.Exit(2)
	}
	agentID := pos[0]

	// Mutually-exclusive action flags.
	nAction := 0
	for _, b := range []bool{continueFlag, abortFlag, statusFlag} {
		if b {
			nAction++
		}
	}
	if nAction > 1 {
		fmt.Fprintln(os.Stderr, "merge: --continue, --abort, and --status are mutually exclusive")
		os.Exit(2)
	}

	if err := healthCheck(addr); err != nil {
		fmt.Fprintf(os.Stderr, "coordinator unreachable at %s: %v\n", addr, err)
		os.Exit(1)
	}

	switch {
	case statusFlag:
		getMergeStatus(addr, agentID)
	case continueFlag:
		postMerge(addr, "/merge/continue", agentID, "merge continue")
	case abortFlag:
		postMerge(addr, "/merge/abort", agentID, "merge abort")
	default:
		postMerge(addr, "/merge", agentID, "merge")
	}
}

// postMerge POSTs {"agent_id": id} to path and prints the result. A conflict is
// a STATE (200), not a failure — it prints the conflicts + resolution hints and
// exits 0 so a script can detect conflict via stdout. A non-2xx is an error.
func postMerge(addr, path, agentID, label string) {
	body, _ := json.Marshal(map[string]string{"agent_id": agentID})
	resp, err := http.Post("http://"+addr+path, "application/json", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", label, err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var mr mergeRespJSON
	_ = json.Unmarshal(raw, &mr)
	if resp.StatusCode >= 300 {
		// A 409 from /merge/continue wraps the remaining conflicts under "result".
		// Surface them so the operator sees WHICH paths are still unresolved, not
		// just the generic "merge conflicts remain unresolved" message.
		if res := mr.effective(); res.Conflict && len(res.Conflicts) > 0 {
			fmt.Fprintf(os.Stderr, "%s failed (%d): %s\n", label, resp.StatusCode, mergeErrString(mr, raw))
			fmt.Fprintf(os.Stderr, "  unresolved paths:\n")
			for _, p := range res.Conflicts {
				fmt.Fprintf(os.Stderr, "    - %s\n", p)
			}
		} else {
			fmt.Fprintf(os.Stderr, "%s failed (%d): %s\n", label, resp.StatusCode, mergeErrString(mr, raw))
		}
		os.Exit(1)
	}
	printMergeResult(label, mr.effective())
}

// getMergeStatus GETs /merge?agent_id= and prints the state. 404 means no merge
// is live (exit 0, print "no merge in progress"); other non-2xx is an error.
func getMergeStatus(addr, agentID string) {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + "/merge?agent_id=" + agentID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "merge status: %v\n", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		fmt.Printf("no merge in progress for %s\n", agentID)
		return
	}
	if resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "merge status failed (%d): %s\n", resp.StatusCode, string(raw))
		os.Exit(1)
	}
	var mr mergeRespJSON
	_ = json.Unmarshal(raw, &mr)
	printMergeResult("merge status", mr)
}

// printMergeResult renders a MergeResult for the operator, including the
// resolution hint when a conflict leaves the staging worktree in place.
func printMergeResult(label string, r mergeRespJSON) {
	// /merge/abort returns `{"ok":true,"aborted":true}` — not a MergeResult, so
	// it has no Done/Conflict/branch fields. Short-circuit before the "in
	// progress" fallback would print garbage for a successful abort.
	if r.Aborted {
		fmt.Printf("%s: aborted\n", label)
		return
	}
	if r.Done {
		fmt.Printf("%s: done — %s merged into %s", label, r.Branch, r.Trunk)
		if r.MergeCommit != "" {
			fmt.Printf(" (commit %s)", shortSHA(r.MergeCommit))
		}
		fmt.Println()
		return
	}
	if r.Conflict {
		fmt.Printf("%s: CONFLICT merging %s into %s\n", label, r.Branch, r.Trunk)
		fmt.Printf("  conflicting paths:\n")
		for _, p := range r.Conflicts {
			fmt.Printf("    - %s\n", p)
		}
		if r.StagingWorktree != "" {
			fmt.Printf("  resolve in: %s\n", r.StagingWorktree)
			fmt.Printf("  then: agentic merge %s --continue   (or --abort to roll back)\n", r.AgentID)
		}
		return
	}
	// In-progress but not conflicting (e.g. status of a clean mid-merge).
	fmt.Printf("%s: in progress — %s → %s", label, r.Branch, r.Trunk)
	if r.StagingWorktree != "" {
		fmt.Printf(" (staging %s)", r.StagingWorktree)
	}
	fmt.Println()
}

func mergeErrString(mr mergeRespJSON, raw []byte) string {
	if mr.Error != "" {
		return mr.Error
	}
	return string(raw)
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// --- replay (local git, no coordinator) ------------------------------------

func replayCmd(args []string) {
	// Hand-scan flags so they work in any position (Go's flag.Parse stops at the
	// first positional, so `agentic replay <id> --onto X` would otherwise drop
	// --onto). --onto takes a value (either `--onto X` or `--onto=X`).
	var onto string
	var ontoSeen bool
	var continueFlag, abortFlag bool
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--continue":
			continueFlag = true
		case a == "--abort":
			abortFlag = true
		case a == "--onto":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "replay: --onto requires a branch name")
				os.Exit(2)
			}
			onto = args[i+1]
			ontoSeen = true
			i++
		case strings.HasPrefix(a, "--onto="):
			onto = strings.TrimPrefix(a, "--onto=")
			ontoSeen = true
		case a == "--addr", strings.HasPrefix(a, "--addr="):
			// Replay is a LOCAL git operation (no coordinator); --addr is unused.
			// Reject it explicitly so a reflexive `--addr X` isn't mis-read as the
			// agent_id.
			fmt.Fprintln(os.Stderr, "replay: --addr is not used (replay is a local git operation, no coordinator needed)")
			os.Exit(2)
		case a == "-h", a == "--help":
			fmt.Fprintln(os.Stderr, "usage: agentic replay <agent_id> [--onto <branch>|--continue|--abort]")
			os.Exit(0)
		default:
			if strings.HasPrefix(a, "--") {
				fmt.Fprintf(os.Stderr, "replay: unknown flag %q\n", a)
				os.Exit(2)
			}
			pos = append(pos, a)
		}
	}
	if ontoSeen && onto == "" {
		// `--onto=` with an empty value is almost certainly a mistake; defaulting
		// silently to trunk would hide it.
		fmt.Fprintln(os.Stderr, "replay: --onto requires a non-empty branch name")
		os.Exit(2)
	}
	if len(pos) < 1 {
		fmt.Fprintln(os.Stderr, "usage: agentic replay <agent_id> [--onto <branch>|--continue|--abort]")
		os.Exit(2)
	}
	agentID := pos[0]
	if continueFlag && abortFlag {
		fmt.Fprintln(os.Stderr, "replay: --continue and --abort are mutually exclusive")
		os.Exit(2)
	}

	repo, err := gitTopLevel()
	if err != nil {
		fmt.Fprintf(os.Stderr, "replay must run inside a git repo: %v\n", err)
		os.Exit(1)
	}
	m, err := git.Open(repo, "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "open repo: %v\n", err)
		os.Exit(1)
	}

	switch {
	case abortFlag:
		if err := m.ReplayAbort(agentID); err != nil {
			fmt.Fprintf(os.Stderr, "replay abort: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("replay %s aborted\n", agentID)
	case continueFlag:
		res, err := m.ReplayContinue(agentID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "replay continue: %v\n", err)
			if res != nil && res.Conflict {
				printReplayConflicts(res)
			}
			os.Exit(1)
		}
		printReplayResult("replay continue", res)
	default:
		res, err := m.Replay(agentID, onto)
		if err != nil {
			fmt.Fprintf(os.Stderr, "replay: %v\n", err)
			os.Exit(1)
		}
		printReplayResult("replay", res)
	}
}

func printReplayResult(label string, r *git.ReplayResult) {
	if r.Done {
		if r.Checkpoint != "" {
			fmt.Printf("%s: done — checkpoint %s cherry-picked onto %s as branch %s",
				label, shortSHA(r.Checkpoint), r.Onto, r.ReplayBranch)
		} else {
			// ReplayContinue path: checkpoint/onto aren't repopulated, the branch
			// + tip are what matter.
			fmt.Printf("%s: done — cherry-pick landed on branch %s", label, r.ReplayBranch)
		}
		if r.Tip != "" {
			fmt.Printf(" (tip %s)", shortSHA(r.Tip))
		}
		fmt.Println()
		fmt.Printf("  merge it from trunk: git merge %s\n", r.ReplayBranch)
		return
	}
	if r.Conflict {
		fmt.Printf("%s: CONFLICT cherry-picking checkpoint %s onto %s\n",
			label, shortSHA(r.Checkpoint), r.Onto)
		printReplayConflicts(r)
		if r.ReplayWorktree != "" {
			fmt.Printf("  resolve in: %s\n", r.ReplayWorktree)
			fmt.Printf("  then: agentic replay %s --continue   (or --abort to cancel)\n", r.AgentID)
		}
		return
	}
	fmt.Printf("%s: in progress on branch %s\n", label, r.ReplayBranch)
}

func printReplayConflicts(r *git.ReplayResult) {
	fmt.Printf("  conflicting paths:\n")
	for _, p := range r.Conflicts {
		fmt.Printf("    - %s\n", p)
	}
}
