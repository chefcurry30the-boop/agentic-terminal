// Package git manages per-agent worktrees and orphan-ref checkpoints on behalf
// of the fleet coordinator. It is the realization of isolation model C:
// each session edits a physically separate worktree on its own
// `agent/<agent_id>` branch, and a `checkpointRunner` periodically snapshots
// each worktree into an orphan ref `refs/agent-checkpoints/<agent_id>` so an
// agent's edits survive even a botched merge or rewritten branch.
//
// Everything here shells out to the `git` subprocess (never linked to libgit2)
// and runs entirely OFF the gate path — worktree creation happens at session
// start, checkpoints happen in a background goroutine, neither touches the
// in-memory lease table that /gate/pre-write consults.
package git

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// DefaultTrunk candidates tried, in order, when auto-detecting the trunk
// branch (no explicit --trunk given).
var defaultTrunkCandidates = []string{"main", "master"}

// refNamePattern constrains agent ids used to build branch/ref names and
// worktree paths. The coordinator mints ids like "agent_<12 hexchars>", which
// always match; the check is defense-in-depth against anything weird flowing
// into a git argument or a filesystem path.
var refNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

const (
	checkpointRefPrefix = "refs/agent-checkpoints/" // orphan ref namespace
	agentBranchPrefix   = "agent/"                  // per-agent branch prefix
	worktreeSubdir      = "worktrees"               // under <root>/.agentic
	scratchpadFile      = "SCRATCHPAD.md"           // shared intent doc
)

// ErrNotARepo is returned by Open when the path is not inside a git worktree.
var ErrNotARepo = errors.New("not a git repository (no commits or not a worktree)")

// Manager owns the repo root and trunk reference and performs worktree +
// checkpoint operations. Safe for concurrent use (each method shells out to an
// independent git process; there is no shared mutable state).
type Manager struct {
	root  string // absolute repo root
	trunk string // branch name serving as the integration base ("main")
	wtDir string // <root>/.agentic/<worktreeSubdir>
	agDir string // <root>/.agentic
}

// Open validates that root is a git worktree with at least one commit on the
// chosen trunk and returns a Manager. trunkHint, if non-empty and existing,
// wins; otherwise the origin HEAD symbolic ref is tried, then main, then
// master. Returns ErrNotARepo if root is not a repository or has no commits.
func Open(root, trunkHint string) (*Manager, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve repo root: %w", err)
	}
	top, err := gitOut(abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, ErrNotARepo
	}
	top = strings.TrimSpace(top)
	if top == "" {
		return nil, ErrNotARepo
	}
	// Require at least one commit so worktree add has a HEAD to branch from.
	if _, err := gitOut(top, "rev-parse", "--verify", "HEAD^{commit}"); err != nil {
		return nil, ErrNotARepo
	}

	trunk, err := resolveTrunk(top, trunkHint)
	if err != nil {
		return nil, err
	}

	agDir := filepath.Join(top, ".agentic")
	wtDir := filepath.Join(agDir, worktreeSubdir)
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		return nil, fmt.Errorf("create worktree dir: %w", err)
	}
	return &Manager{root: top, trunk: trunk, wtDir: wtDir, agDir: agDir}, nil
}

// Root returns the absolute repo root.
func (m *Manager) Root() string { return m.root }

// Trunk returns the integration-base branch name.
func (m *Manager) Trunk() string { return m.trunk }

// ScratchpadPath returns the absolute path to the shared intent doc.
func (m *Manager) ScratchpadPath() string { return filepath.Join(m.agDir, scratchpadFile) }

// AddWorktree creates a worktree at <root>/.agentic/worktrees/<agentID> on a
// new branch agent/<agentID> starting from base (trunk HEAD when empty).
// Returns the absolute worktree path and the branch name.
func (m *Manager) AddWorktree(agentID, base string) (worktree, branch string, err error) {
	if !refNamePattern.MatchString(agentID) {
		return "", "", fmt.Errorf("invalid agent id %q", agentID)
	}
	if base == "" {
		base = m.trunk
	}
	wt := filepath.Join(m.wtDir, agentID)
	branch = agentBranchPrefix + agentID
	// `git worktree add <path> -b <branch> <base>` — base resolves to a commit.
	if _, err := gitOut(m.root, "worktree", "add", wt, "-b", branch, base); err != nil {
		return "", "", fmt.Errorf("worktree add %s: %w", agentID, err)
	}
	return wt, branch, nil
}

// RemoveWorktree deletes an agent's worktree and its branch. Best-effort:
// removing the worktree first, then the (now-fully-merged-or-not) branch. Safe
// to call on a missing worktree (reported but non-fatal).
func (m *Manager) RemoveWorktree(agentID string) error {
	if !refNamePattern.MatchString(agentID) {
		return fmt.Errorf("invalid agent id %q", agentID)
	}
	wt := filepath.Join(m.wtDir, agentID)
	branch := agentBranchPrefix + agentID
	if _, err := gitOut(m.root, "worktree", "remove", "--force", wt); err != nil {
		// A missing worktree is fine (already cleaned up); surface anything else.
		if !isWorktreeMissing(err) {
			return fmt.Errorf("worktree remove %s: %w", agentID, err)
		}
	}
	// -D force-deletes even unmerged branches; the checkpoint orphan ref is
	// independent of the branch and is NOT touched here.
	if _, err := gitOut(m.root, "branch", "-D", branch); err != nil {
		// "branch 'agent/X' not found" when already gone — not an error here.
		if !strings.Contains(strings.ToLower(stderrOf(err)), "not found") {
			return fmt.Errorf("delete branch %s: %w", branch, err)
		}
	}
	return nil
}

// Checkpoint snapshots the current state of worktree into the orphan ref
// refs/agent-checkpoints/<agentID>. If the working tree has changes they are
// committed into a throwaway commit (then rewound with a --mixed reset to the
// pre-commit HEAD so the agent's working tree AND index are exactly as they
// were — changes stay unstaged, branch tip unchanged); if it is clean the ref
// simply tracks the current HEAD. Returns the ref name. writeNum is included in
// the commit message for audit.
func (m *Manager) Checkpoint(worktree, agentID string, writeNum int) (string, error) {
	if !refNamePattern.MatchString(agentID) {
		return "", fmt.Errorf("invalid agent id %q", agentID)
	}
	ref := checkpointRefPrefix + agentID

	// Stage everything in the worktree.
	if _, err := gitOut(worktree, "add", "-A"); err != nil {
		return "", fmt.Errorf("checkpoint add -A: %w", err)
	}

	// Nothing staged after add -A => clean tree: just pin the ref to HEAD.
	if clean, err := worktreeClean(worktree); err != nil {
		return "", fmt.Errorf("checkpoint status: %w", err)
	} else if clean {
		head, err := gitOut(worktree, "rev-parse", "HEAD")
		if err != nil {
			return "", fmt.Errorf("checkpoint rev-parse HEAD: %w", err)
		}
		if _, err := gitOut(m.root, "update-ref", ref, strings.TrimSpace(head)); err != nil {
			return "", fmt.Errorf("checkpoint update-ref (clean): %w", err)
		}
		return ref, nil
	}

	// Dirty: capture the current branch tip (pre-commit HEAD), commit the
	// snapshot, move the orphan ref to the new commit, then `reset --mixed` the
	// branch tip back to pre so the index returns to its pre-checkpoint state
	// (nothing staged) while the working tree is left untouched.
	pre, err := gitOut(worktree, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("checkpoint rev-parse HEAD (pre): %w", err)
	}
	msg := fmt.Sprintf("checkpoint: %s @ write #%d", agentID, writeNum)
	if _, err := commit(worktree, msg); err != nil {
		return "", fmt.Errorf("checkpoint commit: %w", err)
	}
	head, err := gitOut(worktree, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("checkpoint rev-parse HEAD (dirty): %w", err)
	}
	if _, err := gitOut(m.root, "update-ref", ref, strings.TrimSpace(head)); err != nil {
		return "", fmt.Errorf("checkpoint update-ref: %w", err)
	}
	// --mixed resets both HEAD and the index back to `pre`; the working tree
	// is untouched, so the agent's edits remain on disk as unstaged changes —
	// exactly the observable state they had before the checkpoint.
	if _, err := gitOut(worktree, "reset", "--mixed", strings.TrimSpace(pre)); err != nil {
		return "", fmt.Errorf("checkpoint reset --mixed: %w", err)
	}
	return ref, nil
}

// HasCheckpoint returns the commit sha the orphan ref points at, or
// ("", false, nil) if no checkpoint ref exists for the agent.
func (m *Manager) HasCheckpoint(agentID string) (string, bool, error) {
	if !refNamePattern.MatchString(agentID) {
		return "", false, fmt.Errorf("invalid agent id %q", agentID)
	}
	out, err := gitOut(m.root, "show-ref", "--hash", checkpointRefPrefix+agentID)
	if err != nil {
		// show-ref exits non-zero when the ref is absent — that's not an error.
		if strings.Contains(stderrOf(err), "not found") || out == "" {
			return "", false, nil
		}
		return "", false, fmt.Errorf("show-ref: %w", err)
	}
	sha := strings.TrimSpace(out)
	if sha == "" {
		return "", false, nil
	}
	return sha, true, nil
}

// AppendScratchpad appends a session-start entry to the shared SCRATCHPAD.md so
// other agents can see who is working where. Created if absent.
func (m *Manager) AppendScratchpad(agentID, vendor, task, branch, worktree string) error {
	entry := fmt.Sprintf("\n## %s — %s — %q\nWorking in `%s`. cwd: `%s`\n",
		agentID, vendor, task, branch, worktree)
	f, err := os.OpenFile(m.ScratchpadPath(),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open scratchpad: %w", err)
	}
	defer f.Close()
	if _, err := f.WriteString(entry); err != nil {
		return fmt.Errorf("write scratchpad: %w", err)
	}
	return nil
}

// --- helpers --------------------------------------------------------------

// resolveTrunk picks the integration-base branch.
func resolveTrunk(root, hint string) (string, error) {
	if hint != "" {
		if branchExists(root, hint) {
			return hint, nil
		}
		return "", fmt.Errorf("trunk hint %q does not exist", hint)
	}
	// Origin HEAD symbolic ref: refs/remotes/origin/HEAD -> refs/remotes/origin/<trunk>.
	if sym, err := gitOut(root, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		sym = strings.TrimSpace(sym)
		sym = strings.TrimPrefix(sym, "origin/")
		if sym != "" && branchExists(root, sym) {
			return sym, nil
		}
	}
	for _, c := range defaultTrunkCandidates {
		if branchExists(root, c) {
			return c, nil
		}
	}
	return "", fmt.Errorf("could not determine trunk branch (tried %v); pass --trunk",
		defaultTrunkCandidates)
}

func branchExists(root, name string) bool {
	_, err := gitOut(root, "rev-parse", "--verify", "refs/heads/"+name)
	return err == nil
}

// worktreeClean reports true when there is nothing staged AND nothing unstaged.
// A genuine git error (corrupt index, bad ref, ...) is returned rather than
// silently classified as "dirty", so a transient failure does not flip the
// checkpoint into the throwaway-commit path.
func worktreeClean(wt string) (bool, error) {
	staged, err := diffQuiet(wt, "diff", "--cached", "--quiet")
	if err != nil {
		return false, fmt.Errorf("staged check: %w", err)
	}
	if staged {
		return false, nil
	}
	unstaged, err := diffQuiet(wt, "diff", "--quiet")
	if err != nil {
		return false, fmt.Errorf("unstaged check: %w", err)
	}
	return !unstaged, nil
}

// diffQuiet wraps `git diff [--cached] --quiet`: exit 0 = no differences,
// exit 1 = differences exist, anything else is a real error propagated up.
func diffQuiet(dir string, args ...string) (changed bool, err error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = gitEnv()
	if err := cmd.Run(); err == nil {
		return false, nil
	} else {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return true, nil
		}
		return false, fmt.Errorf("git %v: %w", args, err)
	}
}

// gitEnv builds the environment for git subprocesses: the current environment
// minus any inherited GIT_AUTHOR_*/GIT_COMMITTER_* (so the operator's own
// identity cannot shadow the synthetic one we set), plus our fixed identity.
func gitEnv() []string {
	const name = "agentic"
	const email = "agentic@local"
	out := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_AUTHOR_") || strings.HasPrefix(kv, "GIT_COMMITTER_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out,
		"GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email,
		"GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+email,
		// The coordinator is a non-interactive service: no git op should ever
		// open an editor (e.g. `cherry-pick --continue`, which has no --no-edit).
		// `true` is a no-op editor that accepts the prepared message as-is.
		"GIT_EDITOR=true", "GIT_SEQUENCE_EDITOR=true",
	)
}

// commit runs `git commit` with a fixed identity so it works in repositories
// (and CI sandboxes) that lack user.name/user.email config.
func commit(wt, msg string) (string, error) {
	out, err := gitCmd(wt, "commit", "-m", msg, "--no-verify")
	if err != nil {
		return out, err
	}
	return out, nil
}

// gitOut runs git in dir with a synthetic committer identity and returns
// trimmed stdout. stderr is folded into the returned error.
func gitOut(dir string, args ...string) (string, error) {
	return gitCmd(dir, args...)
}

// gitCmd executes `git -C dir args...` with author/committer env set, returns
// stdout (trimmed) and an error containing stderr when the command fails.
func gitCmd(dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = gitEnv()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return strings.TrimSpace(string(out)), fmt.Errorf("%s: %s", err.Error(), strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

// stderrOf pulls the stderr fragment our error wrapping stashes after ":".
func stderrOf(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func isWorktreeMissing(err error) bool {
	s := stderrOf(err)
	return strings.Contains(s, "does not exist") || strings.Contains(s, "not a valid") || strings.Contains(s, "not a working tree")
}
