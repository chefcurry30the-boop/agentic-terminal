package git

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
)

// replay.go is the M9 conflict-recovery mechanic (#3, FR9): after a merge
// surfaces a conflict and the operator resolves it in favor of one side, the
// LOSING agent's work that didn't merge cleanly is not lost — its checkpoint
// orphan ref (refs/agent-checkpoints/<id>) still holds a snapshot of its
// worktree at the last checkpoint. Replay cherry-picks that snapshot onto the
// merged result (trunk, or a chosen branch) in a throwaway worktree, so the
// operator can recover the loser's changes as a reviewable, mergeable commit
// without re-running the agent or touching the operator's main working tree.
//
// Like merge.go, all git operations run OFF the gate path — replay is an
// operator-initiated recovery step, not a per-write check. The checkpoint ref is
// independent of the agent branch and is never mutated by a merge or a replay
// (replay reads it, then cherry-picks its tip onto a fresh replay branch).

// ErrNoCheckpoint is returned by Replay when the agent has no checkpoint orphan
// ref to cherry-pick (the agent never checkpointed, or the ref was pruned).
var ErrNoCheckpoint = errors.New("no checkpoint orphan ref for this agent; nothing to replay")

// replayBranchPrefix is the branch a replay lands its cherry-pick on.
const replayBranchPrefix = "replay-"

// ReplayResult describes the outcome of a Replay call.
type ReplayResult struct {
	AgentID        string   `json:"agent_id"`
	Checkpoint     string   `json:"checkpoint"`                // sha that was cherry-picked
	Onto           string   `json:"onto"`                      // integration base branch
	ReplayBranch   string   `json:"replay_branch"`             // replay-<id>
	ReplayWorktree string   `json:"replay_worktree,omitempty"` // abs path, set when left for resolution
	Tip            string   `json:"tip,omitempty"`             // replay branch tip on success
	Conflict       bool     `json:"conflict"`                  // true while cherry-pick conflicts unresolved
	Conflicts      []string `json:"conflicts,omitempty"`       // repo-relative conflicting paths
	Done           bool     `json:"done"`                      // true once the cherry-pick landed + worktree torn down
}

// Replay cherry-picks the agent's last checkpoint onto onto (default: trunk) in a
// throwaway worktree on branch replay-<id>. On a clean cherry-pick the worktree
// is torn down and the replay branch retains the result (merge it from trunk with
// `git merge replay-<id>`). On conflict the worktree is left in place for manual
// resolution (`git -C <worktree> cherry-pick --continue` / `--abort`). onto must
// name an existing branch; "" means the manager's trunk. Returns ErrNoCheckpoint
// if the agent has no checkpoint ref.
func (m *Manager) Replay(agentID, onto string) (*ReplayResult, error) {
	if !refNamePattern.MatchString(agentID) {
		return nil, fmt.Errorf("invalid agent id %q", agentID)
	}
	cpSha, ok, err := m.HasCheckpoint(agentID)
	if err != nil {
		return nil, fmt.Errorf("lookup checkpoint: %w", err)
	}
	if !ok {
		return nil, ErrNoCheckpoint
	}
	if onto == "" {
		onto = m.trunk
	}
	if !branchExists(m.root, onto) {
		return nil, fmt.Errorf("onto branch %q does not exist", onto)
	}

	branch := replayBranchPrefix + agentID
	wt := filepath.Join(m.agDir, "replay-"+agentID)
	// -B (force) resets a stale replay branch from a prior partial run so a
	// leftover branch can't wedge the next replay on "branch already exists".
	if _, err := gitOut(m.root, "worktree", "add", wt, "-B", branch, onto); err != nil {
		return nil, fmt.Errorf("replay worktree add: %w", err)
	}

	res := &ReplayResult{
		AgentID:        agentID,
		Checkpoint:     cpSha,
		Onto:           onto,
		ReplayBranch:   branch,
		ReplayWorktree: wt,
	}

	// Cherry-pick the checkpoint tip. It applies the diff between the checkpoint
	// commit and its parent — the agent's last batch of work — onto `onto`.
	if _, err := gitOut(wt, "cherry-pick", cpSha); err != nil {
		conflicts, _ := unmergedPaths(wt)
		if len(conflicts) == 0 {
			// Not a conflict — a genuine cherry-pick failure (e.g. empty commit).
			// Tear down the replay tree so it doesn't linger.
			_ = m.teardownReplay(agentID)
			return nil, fmt.Errorf("cherry-pick %s: %w", cpSha, err)
		}
		res.Conflict = true
		res.Conflicts = conflicts
		return res, nil // conflict is a state, not an error — worktree left for resolution
	}

	tip, err := gitOut(wt, "rev-parse", "HEAD")
	if err != nil {
		_ = m.teardownReplay(agentID)
		return nil, fmt.Errorf("rev-parse replay head: %w", err)
	}
	// The cherry-pick landed on the replay branch. Tear down the throwaway
	// worktree (non-fatal on failure — the branch holds the result); report Done.
	if err := m.teardownReplay(agentID); err != nil {
		log.Printf("replay %s: cherry-pick landed on %s but worktree teardown failed (non-fatal): %v", agentID, strings.TrimSpace(tip), err)
	}
	res.Tip = strings.TrimSpace(tip)
	res.ReplayWorktree = "" // torn down
	res.Done = true
	return res, nil
}

// ReplayAbort cancels an in-progress conflicted replay: aborts the cherry-pick
// state in the replay worktree (best-effort) and tears it down. The replay
// branch is NOT deleted (it may hold a partial result worth inspecting); use
// `git branch -D replay-<id>` to remove it. Idempotent — a missing worktree is
// not an error.
func (m *Manager) ReplayAbort(agentID string) error {
	if !refNamePattern.MatchString(agentID) {
		return fmt.Errorf("invalid agent id %q", agentID)
	}
	wt := filepath.Join(m.agDir, "replay-"+agentID)
	if !pathExists(wt) {
		return nil // nothing to abort
	}
	_, _ = gitOut(wt, "cherry-pick", "--abort") // best-effort
	return m.teardownReplay(agentID)
}

// ReplayContinue completes a conflicted replay after the operator has resolved
// in the replay worktree: stages resolutions, continues the cherry-pick, records
// the tip, tears down the worktree. Returns ErrConflictsUnresolved (with the
// remaining paths) if not everything is resolved yet, or ErrNoMergeInProgress
// (reused — no replay worktree exists) when no replay is live.
func (m *Manager) ReplayContinue(agentID string) (*ReplayResult, error) {
	if !refNamePattern.MatchString(agentID) {
		return nil, fmt.Errorf("invalid agent id %q", agentID)
	}
	wt := filepath.Join(m.agDir, "replay-"+agentID)
	if !pathExists(wt) {
		return nil, ErrNoMergeInProgress
	}
	if left, _ := unmergedPaths(wt); len(left) > 0 {
		return &ReplayResult{
			AgentID:        agentID,
			ReplayBranch:   replayBranchPrefix + agentID,
			ReplayWorktree: wt,
			Conflict:       true,
			Conflicts:      left,
		}, ErrConflictsUnresolved
	}
	if _, err := gitOut(wt, "add", "-A"); err != nil {
		return nil, fmt.Errorf("replay continue add: %w", err)
	}
	// `cherry-pick --continue` takes no --no-edit/--no-verify flags (its usage
	// form rejects them); GIT_EDITOR=true (set in gitEnv) keeps it non-interactive
	// so the prepared cherry-pick message is accepted as-is.
	if _, err := gitOut(wt, "cherry-pick", "--continue"); err != nil {
		// A continue can re-conflict (e.g. a staged partial resolution). Surface
		// the remaining paths so the operator sees what's still unresolved rather
		// than a raw git error — mirrors Replay's cherry-pick failure handling.
		if left, _ := unmergedPaths(wt); len(left) > 0 {
			return &ReplayResult{
				AgentID:        agentID,
				ReplayBranch:   replayBranchPrefix + agentID,
				ReplayWorktree: wt,
				Conflict:       true,
				Conflicts:      left,
			}, ErrConflictsUnresolved
		}
		return nil, fmt.Errorf("replay continue: %w", err)
	}
	tip, err := gitOut(wt, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("rev-parse replay head: %w", err)
	}
	if err := m.teardownReplay(agentID); err != nil {
		log.Printf("replay continue %s: landed on %s but worktree teardown failed (non-fatal): %v", agentID, strings.TrimSpace(tip), err)
	}
	return &ReplayResult{
		AgentID:      agentID,
		ReplayBranch: replayBranchPrefix + agentID,
		Tip:          strings.TrimSpace(tip),
		Done:         true,
	}, nil
}

// teardownReplay removes the replay worktree. The replay branch is intentionally
// retained (it holds the cherry-picked result for inspection/merge); the operator
// deletes it explicitly when done with it. Best-effort on a missing worktree.
func (m *Manager) teardownReplay(agentID string) error {
	wt := filepath.Join(m.agDir, "replay-"+agentID)
	if _, err := gitOut(m.root, "worktree", "remove", "--force", wt); err != nil {
		if !isWorktreeMissing(err) {
			return fmt.Errorf("remove replay worktree: %w", err)
		}
	}
	return nil
}
