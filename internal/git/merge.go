package git

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Merge-layer sentinel errors.
var (
	ErrMergeInProgress     = errors.New("a merge is already in progress for this agent")
	ErrNoMergeInProgress   = errors.New("no merge in progress for this agent")
	ErrConflictsUnresolved = errors.New("merge conflicts remain unresolved")
	ErrTrunkNotAncestor    = errors.New("merge result is not a descendant of trunk; refusing to rewind trunk")
)

// merge.go is the M9 conflict-surface mechanic (#3, FR9, FR5). It merges an
// agent's branch (agent/<id>) into the trunk in a STAGING worktree — never the
// operator's main working tree — so a merge never disturbs whatever the operator
// has checked out. On conflict it leaves the staging worktree in place for manual
// resolution (MergeContinue) or rollback (MergeAbort); on success it fast-forwards
// the trunk ref to the merge result and tears down the staging worktree.
//
// State is durable and crash-tolerant: a merge is "in progress" iff the staging
// worktree exists on disk at <root>/.agentic/merge-<id>. There is no in-memory
// state to lose — a coordinator restart re-derives status from the filesystem, so
// an interrupted merge is still resolvable (or abortable) after recovery. The
// agent's checkpoint orphan ref (refs/agent-checkpoints/<id>) is independent of
// the branch and is never touched by a merge — it is the replay/recovery handle.
//
// All git operations run OFF the gate path (the gate consults only the in-memory
// lease table); merge is an operator-initiated integration step, not a per-write
// check.

// MergeResult describes the outcome of a Merge / MergeContinue / MergeStatus call.
type MergeResult struct {
	AgentID         string   `json:"agent_id"`                   // the agent being merged
	Branch          string   `json:"branch"`                     // agent/<id>
	Trunk           string   `json:"trunk"`                      // integration base
	StagingWorktree string   `json:"staging_worktree,omitempty"` // abs path when a merge is live
	StagingBranch   string   `json:"staging_branch,omitempty"`   // merge-staging-<id>
	MergeCommit     string   `json:"merge_commit,omitempty"`     // sha on success / continue
	Conflict        bool     `json:"conflict"`                   // true while conflicts are unresolved
	Conflicts       []string `json:"conflicts,omitempty"`        // repo-relative conflicting paths
	Done            bool     `json:"done"`                       // true once trunk advanced + staging torn down
}

const (
	mergeWorktreePrefix = "merge-"         // staging worktree dir under <root>/.agentic
	mergeBranchPrefix   = "merge-staging-" // staging branch off trunk
)

// stagingPath returns the absolute staging worktree path for an agent.
func (m *Manager) stagingPath(agentID string) string {
	return filepath.Join(m.agDir, mergeWorktreePrefix+agentID)
}

// stagingBranch returns the staging branch name for an agent.
func (m *Manager) stagingBranch(agentID string) string {
	return mergeBranchPrefix + agentID
}

// mergeInProgress reports whether a staging worktree for agentID exists on disk.
// This is the durable marker that a merge is live (possibly conflicted).
func (m *Manager) mergeInProgress(agentID string) bool {
	return pathExists(m.stagingPath(agentID))
}

// Merge integrates agent/<id> into trunk via a fresh staging worktree. If the
// merge succeeds cleanly, trunk is fast-forwarded to the merge commit and the
// staging worktree is removed. If it conflicts, the staging worktree is left in
// place (Conflict=true, Conflicts listed) for MergeContinue/MergeAbort. Returns
// ErrMergeInProgress if a staging worktree for this agent already exists.
func (m *Manager) Merge(agentID string) (*MergeResult, error) {
	if !refNamePattern.MatchString(agentID) {
		return nil, fmt.Errorf("invalid agent id %q", agentID)
	}
	branch := agentBranchPrefix + agentID
	if !branchExists(m.root, branch) {
		return nil, fmt.Errorf("agent branch %q does not exist", branch)
	}
	if m.mergeInProgress(agentID) {
		return nil, ErrMergeInProgress
	}

	staging := m.stagingPath(agentID)
	stagingBranch := m.stagingBranch(agentID)
	// Check out a fresh branch off trunk into the staging worktree — never check
	// out trunk itself (the operator's main tree may already have it). -B (force)
	// resets a stale staging branch left behind by a partial teardown so a prior
	// crash can't wedge the next merge on "branch already exists".
	if _, err := gitOut(m.root, "worktree", "add", staging, "-B", stagingBranch, m.trunk); err != nil {
		return nil, fmt.Errorf("staging worktree add: %w", err)
	}

	res := &MergeResult{
		AgentID:         agentID,
		Branch:          branch,
		Trunk:           m.trunk,
		StagingWorktree: staging,
		StagingBranch:   stagingBranch,
	}

	// Merge the agent's branch into the staging branch. --no-ff keeps a merge
	// commit even when a fast-forward would be possible, so the integration is
	// always an auditable merge point on trunk.
	if _, err := gitOut(staging, "merge", "--no-ff", "--no-edit", branch); err != nil {
		// A non-zero exit is expected on conflict. Distinguish "conflict" (there
		// are unmerged paths) from a real failure (no unmerged paths).
		conflicts, _ := unmergedPaths(staging)
		if len(conflicts) == 0 {
			// Not a conflict — a genuine merge error. Tear down the staging tree
			// so it doesn't linger as a half-merge.
			_ = m.teardownStaging(agentID)
			return nil, fmt.Errorf("merge %s: %w", branch, err)
		}
		res.Conflict = true
		res.Conflicts = conflicts
		return res, nil
	}

	// Clean merge: advance trunk to the merge result and tear down staging.
	head, err := gitOut(staging, "rev-parse", "HEAD")
	if err != nil {
		_ = m.teardownStaging(agentID)
		return nil, fmt.Errorf("rev-parse merge head: %w", err)
	}
	if err := m.advanceTrunk(strings.TrimSpace(head)); err != nil {
		_ = m.teardownStaging(agentID)
		return nil, err
	}
	// Trunk has advanced to the merge commit — the merge itself succeeded. A
	// teardown failure here is a non-fatal cleanup issue (e.g. a locked file on
	// macOS/Windows), so log it rather than returning a 500 that hides the
	// successful merge from the operator. A lingering staging dir is cleared by a
	// subsequent MergeAbort (a no-op on merge state that just tears down the tree).
	if err := m.teardownStaging(agentID); err != nil {
		log.Printf("merge %s: trunk advanced to %s but staging teardown failed (non-fatal): %v", branch, strings.TrimSpace(head), err)
	}
	res.MergeCommit = strings.TrimSpace(head)
	res.Done = true
	return res, nil
}

// MergeContinue completes a conflicted merge after the operator has resolved the
// conflicts in the staging worktree. It stages all resolutions, commits the merge,
// fast-forwards trunk, and tears down staging. Returns ErrNoMergeInProgress if no
// staging worktree exists, or an error listing still-unresolved paths.
func (m *Manager) MergeContinue(agentID string) (*MergeResult, error) {
	if !refNamePattern.MatchString(agentID) {
		return nil, fmt.Errorf("invalid agent id %q", agentID)
	}
	staging := m.stagingPath(agentID)
	if !m.mergeInProgress(agentID) {
		return nil, ErrNoMergeInProgress
	}
	// Refuse to commit while paths are still unmerged — the operator must resolve
	// every conflict first. Surface what's left so the TUI can show it.
	if left, _ := unmergedPaths(staging); len(left) > 0 {
		return &MergeResult{
			AgentID:         agentID,
			Branch:          agentBranchPrefix + agentID,
			Trunk:           m.trunk,
			StagingWorktree: staging,
			StagingBranch:   m.stagingBranch(agentID),
			Conflict:        true,
			Conflicts:       left,
		}, ErrConflictsUnresolved
	}
	if _, err := gitOut(staging, "add", "-A"); err != nil {
		return nil, fmt.Errorf("merge continue add: %w", err)
	}
	// Completes the in-progress merge commit (--no-edit keeps git's default msg).
	if _, err := gitOut(staging, "commit", "--no-edit", "--no-verify"); err != nil {
		return nil, fmt.Errorf("merge continue commit: %w", err)
	}
	head, err := gitOut(staging, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("rev-parse merge head: %w", err)
	}
	if err := m.advanceTrunk(strings.TrimSpace(head)); err != nil {
		return nil, err
	}
	// As in Merge: trunk has advanced, so a teardown failure is non-fatal. Log it
	// and report the merge as done; the staging dir can be cleared by MergeAbort.
	if err := m.teardownStaging(agentID); err != nil {
		log.Printf("merge continue %s: trunk advanced to %s but staging teardown failed (non-fatal): %v", agentID, strings.TrimSpace(head), err)
	}
	return &MergeResult{
		AgentID:     agentID,
		Branch:      agentBranchPrefix + agentID,
		Trunk:       m.trunk,
		MergeCommit: strings.TrimSpace(head),
		Done:        true,
	}, nil
}

// MergeAbort cancels an in-progress merge: aborts the merge state in the staging
// worktree (if any), tears down the staging worktree + branch. Trunk is NOT
// moved. Idempotent — a missing staging worktree is not an error.
func (m *Manager) MergeAbort(agentID string) error {
	if !refNamePattern.MatchString(agentID) {
		return fmt.Errorf("invalid agent id %q", agentID)
	}
	if !m.mergeInProgress(agentID) {
		return nil // nothing to abort
	}
	staging := m.stagingPath(agentID)
	// Best-effort: drop the in-progress merge state before removing the worktree.
	_, _ = gitOut(staging, "merge", "--abort")
	return m.teardownStaging(agentID)
}

// MergeStatus re-derives the current merge state for an agent from the filesystem
// + the staging worktree's index. Returns (nil, ErrNoMergeInProgress) when no
// merge is live. Used by GET /merge and the TUI so a restart doesn't lose state.
func (m *Manager) MergeStatus(agentID string) (*MergeResult, error) {
	if !refNamePattern.MatchString(agentID) {
		return nil, fmt.Errorf("invalid agent id %q", agentID)
	}
	if !m.mergeInProgress(agentID) {
		return nil, ErrNoMergeInProgress
	}
	staging := m.stagingPath(agentID)
	conflicts, err := unmergedPaths(staging)
	if err != nil {
		// Propagate rather than silently report a conflicted merge as clean — a
		// false "no conflicts" here would let an operator continue a broken merge.
		return nil, fmt.Errorf("merge status: %w", err)
	}
	res := &MergeResult{
		AgentID:         agentID,
		Branch:          agentBranchPrefix + agentID,
		Trunk:           m.trunk,
		StagingWorktree: staging,
		StagingBranch:   m.stagingBranch(agentID),
		Conflict:        len(conflicts) > 0,
		Conflicts:       conflicts,
	}
	return res, nil
}

// advanceTrunk fast-forwards the trunk ref to sha. The staging branch is always a
// descendant of the current trunk tip (it branched from trunk and only advanced),
// so this is a fast-forward — but we refuse to move trunk backward if something
// unexpected has happened to trunk concurrently (isAncestor guard).
func (m *Manager) advanceTrunk(sha string) error {
	ok, err := isAncestor(m.root, m.trunk, sha)
	if err != nil {
		return fmt.Errorf("verify trunk ancestry: %w", err)
	}
	if !ok {
		return ErrTrunkNotAncestor
	}
	if _, err := gitOut(m.root, "update-ref", "refs/heads/"+m.trunk, sha); err != nil {
		return fmt.Errorf("advance trunk: %w", err)
	}
	return nil
}

// isAncestor reports whether `a` is an ancestor of `b` (git merge-base
// --is-ancestor). exit 0 = yes, exit 1 = no, anything else = error. Uses a raw
// exec so the exit code is inspectable (gitCmd folds stderr into a string error).
func isAncestor(root, a, b string) (bool, error) {
	cmd := exec.Command("git", "-C", root, "merge-base", "--is-ancestor", a, b)
	cmd.Env = gitEnv()
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor %s %s: %w", a, b, err)
}

// teardownStaging removes the staging worktree and its branch. Best-effort on the
// branch delete (a missing branch after a clean teardown is fine).
func (m *Manager) teardownStaging(agentID string) error {
	staging := m.stagingPath(agentID)
	branch := m.stagingBranch(agentID)
	if _, err := gitOut(m.root, "worktree", "remove", "--force", staging); err != nil {
		if !isWorktreeMissing(err) {
			return fmt.Errorf("remove staging worktree: %w", err)
		}
	}
	if _, err := gitOut(m.root, "branch", "-D", branch); err != nil {
		if !strings.Contains(strings.ToLower(stderrOf(err)), "not found") {
			return fmt.Errorf("delete staging branch %s: %w", branch, err)
		}
	}
	return nil
}

// unmergedPaths returns the repo-relative paths with unresolved merge conflicts
// in dir (git diff --name-only --diff-filter=U). Empty when the merge is clean.
func unmergedPaths(dir string) ([]string, error) {
	out, err := gitOut(dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil {
		return nil, err
	}
	out = strings.TrimSpace(out)
	if out == "" {
		return nil, nil
	}
	return splitNonEmpty(out, "\n"), nil
}

func splitNonEmpty(s, sep string) []string {
	parts := strings.Split(s, sep)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// pathExists reports whether a filesystem path exists (file or directory).
func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
