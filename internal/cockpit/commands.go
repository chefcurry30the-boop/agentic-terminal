package cockpit

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/buildwright/agentic-terminal/internal/adapters"
	"github.com/buildwright/agentic-terminal/internal/repo"
)

// sessionName is the tmux session the app owns. The cockpit lives in window 0;
// agents occupy windows 1..n.
const sessionName = "agentic"

// shortID trims an "agent_xxxxxxxxxxxx" id to its last 8 chars for tmux window
// names (tmux window-name has a length limit and short names read better).
func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[len(id)-8:]
}

// tmuxNewWindowArgs builds the argv that creates a new tmux window running the
// vendor CLI in the agent's worktree with AGENTIC_* env baked in (so the
// claude adapter hooks fire against the coordinator). -P -F #{window_index}
// prints the new window's index on stdout so the caller can record it. The
// pure builder is exported so tests can assert the exact argv.
func tmuxNewWindowArgs(addr, vendor string, sr SessionStart) []string {
	short := shortID(sr.AgentID)
	return []string{
		"new-window", "-P", "-F", "#{window_index}",
		"-t", sessionName,
		"-n", short,
		"-c", sr.Worktree,
		"-e", "AGENTIC_AGENT_ID=" + sr.AgentID,
		"-e", "AGENTIC_COORDINATOR=http://" + addr,
		"-e", "AGENTIC_VENDOR=" + vendor,
		"-e", "AGENTIC_WORKTREE=" + sr.Worktree,
		"-e", "AGENTIC_BRANCH=" + sr.Branch,
		"claude",
	}
}

// tmuxKillWindowArgs builds the argv that closes an agent's tmux window.
func tmuxKillWindowArgs(window int) []string {
	return []string{"kill-window", "-t", fmt.Sprintf("%s:%d", sessionName, window)}
}

// tmuxSelectWindowArgs builds the argv that focuses an agent's tmux window
// (the user is now in claude's native TUI; Ctrl-b 0 returns to the cockpit).
func tmuxSelectWindowArgs(window int) []string {
	return []string{"select-window", "-t", fmt.Sprintf("%s:%d", sessionName, window)}
}

// tmuxNextWindowArgs builds the argv that cycles to the next tmux window.
func tmuxNextWindowArgs() []string {
	return []string{"select-window", "-t", sessionName, "-n"}
}

// runTmux executes `tmux <args...>` and returns its stdout. A missing tmux or a
// non-zero exit surfaces as an error; the caller decides whether it is fatal.
func runTmux(args []string) (string, error) {
	out, err := exec.Command("tmux", args...).Output()
	if err != nil {
		return "", fmt.Errorf("tmux %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// newWindow runs tmuxNewWindowArgs and parses the printed window index.
func newWindow(addr, vendor string, sr SessionStart) (int, error) {
	out, err := runTmux(tmuxNewWindowArgs(addr, vendor, sr))
	if err != nil {
		return 0, err
	}
	idx, err := strconv.Atoi(out)
	if err != nil {
		return 0, fmt.Errorf("parse window index %q: %w", out, err)
	}
	return idx, nil
}

// cleanupFailedSession is the rollback for a failed add: end the session and
// remove the worktree+branch the coordinator already created, so no half-baked
// agent is left behind (mirrors the agentic CLI's failed-add path). Returns the
// worktree/branch cleanup notes (if any) so the caller can surface them in the
// failure status instead of silently dropping them.
func cleanupFailedSession(client *Client, repoRoot, agentID string) []string {
	_ = client.EndSession(agentID)
	return repo.RemoveWorktreeBestEffort(repoRoot, agentID)
}

// addResultMsg carries the outcome of a compose-bar `add` command back to the
// bubbletea main goroutine, so the panes map is mutated on the model thread
// (not inside the command goroutine, which would race the model).
type addResultMsg struct {
	agentID string
	window  int
	status  string
	ok      bool
}

// runAddCmd is the tea.Cmd that registers a session, generates the adapter, and
// opens a tmux window running claude. It must not mutate the model; it returns
// an addResultMsg so Update can update panes + status safely.
func runAddCmd(client *Client, addr, repoRoot, vendor, task string) tea.Cmd {
	return func() tea.Msg {
		sr, err := client.StartSession(vendor, task)
		if err != nil {
			return addResultMsg{status: "add failed: " + err.Error()}
		}
		if err := adapters.Generate(sr.Worktree, sr.AgentID, sr.Branch, addr); err != nil {
			notes := cleanupFailedSession(client, repoRoot, sr.AgentID)
			status := "generate adapter: " + err.Error()
			if len(notes) > 0 {
				status += "; cleanup: " + strings.Join(notes, "; ")
			}
			return addResultMsg{status: status}
		}
		win, err := newWindow(addr, vendor, *sr)
		if err != nil {
			notes := cleanupFailedSession(client, repoRoot, sr.AgentID)
			status := "tmux: " + err.Error()
			if len(notes) > 0 {
				status += "; cleanup: " + strings.Join(notes, "; ")
			}
			return addResultMsg{status: status}
		}
		return addResultMsg{
			agentID: sr.AgentID,
			window:  win,
			status:  "started " + sr.AgentID + " (" + vendor + ") in window " + strconv.Itoa(win),
			ok:      true,
		}
	}
}

// killResultMsg carries the outcome of a `kill` command.
type killResultMsg struct {
	agentID string
	window  int
	status  string
}

// runKillCmd ends the session, removes the worktree, and closes the tmux window.
func runKillCmd(client *Client, repoRoot, agentID string, window int) tea.Cmd {
	return func() tea.Msg {
		_ = client.EndSession(agentID)
		_ = repo.RemoveWorktreeBestEffort(repoRoot, agentID)
		if window >= 0 {
			_, _ = runTmux(tmuxKillWindowArgs(window))
		}
		return killResultMsg{agentID: agentID, window: window, status: "killed " + agentID}
	}
}

// attachResultMsg carries the outcome of an `attach` / Tab.
type attachResultMsg struct {
	agentID string
	window  int
	status  string
}

// runAttachCmd focuses the agent's tmux window.
func runAttachCmd(agentID string, window int) tea.Cmd {
	return func() tea.Msg {
		if _, err := runTmux(tmuxSelectWindowArgs(window)); err != nil {
			return attachResultMsg{agentID: agentID, status: "attach: " + err.Error()}
		}
		return attachResultMsg{agentID: agentID, window: window, status: "attached " + agentID + " (Ctrl-b 0 to return)"}
	}
}
