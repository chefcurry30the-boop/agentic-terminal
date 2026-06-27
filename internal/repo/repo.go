// Package repo holds shared git-repo helpers used by both the agentic CLI and
// the cockpit TUI: resolving the repo root from cwd and best-effort cleanup of
// a per-agent worktree + branch. Keeping them here lets the cockpit reuse the
// exact cleanup path the CLI uses without duplicating the git invocations.
package repo

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// TopLevel returns the git repository root for the current working directory,
// or an error if cwd is not inside a git worktree.
func TopLevel() (string, error) {
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-toplevel: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// RemoveWorktreeBestEffort removes the per-agent worktree directory AND its
// agent/<id> branch, mirroring coordinator git.Manager.RemoveWorktree. It is
// best-effort: a missing worktree or branch is silent; other failures are
// returned as human-readable notes but do not stop cleanup. The checkpoint
// orphan ref (refs/agent-checkpoints/<id>) is intentionally left untouched so
// recovery remains possible. Returns notes for the caller to surface.
func RemoveWorktreeBestEffort(repo, agentID string) []string {
	var notes []string
	wt := filepath.Join(repo, ".agentic", "worktrees", agentID)
	if _, err := os.Stat(wt); err == nil {
		rem := exec.Command("git", "-C", repo, "worktree", "remove", "--force", wt)
		if err := rem.Run(); err != nil {
			notes = append(notes, fmt.Sprintf("worktree remove %s: %v", wt, err))
		}
	}
	// Force-delete the agent/<id> branch; -D handles unmerged branches. "not found"
	// when the branch was already removed is silent.
	branch := "agent/" + agentID
	del := exec.Command("git", "-C", repo, "branch", "-D", branch)
	if out, err := del.CombinedOutput(); err != nil {
		if !strings.Contains(strings.ToLower(string(out)), "not found") {
			notes = append(notes, strings.TrimSpace(fmt.Sprintf("branch -D %s: %v %s", branch, err, string(out))))
		}
	}
	return notes
}