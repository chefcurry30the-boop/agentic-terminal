package git

import (
	"errors"
	"fmt"
	"log"
	"strings"
)

// history.go is the M9 time-travel surface (#9): a read-only per-file timeline
// built from the checkpoint orphan refs (refs/agent-checkpoints/<id>). Each
// agent's checkpoint ref holds a snapshot of its worktree at its last
// checkpoint; FileSnapshots walks those refs for a given repo-relative path and
// reports which agents currently hold the file (and at which blob), without
// mutating anything. The coordinator pairs this with the bus log (CLAIM /
// REFRESH / RELEASE / BLOCKED / WARN / MERGE events carrying the same path) to
// answer "what did the fleet do to this file?" — see GET /file-history.
//
// All operations here are READ-ONLY and run off the gate path: time-travel is an
// inspection, never a per-write check. The checkpoint refs are never moved by
// this code (replay reads them too; only the checkpoint runner advances them).

// AgentCheckpoint pairs an agent id with the commit sha its checkpoint orphan
// ref currently points at.
type AgentCheckpoint struct {
	AgentID string
	SHA     string
}

// ListCheckpoints enumerates every checkpoint orphan ref under
// refs/agent-checkpoints/ via `git for-each-ref`. Agents whose checkpoint ref
// still exists but are no longer in the coordinator's registry are included —
// the refs persist after a session ends, which is the whole point of
// time-travel. Returns an empty slice (not nil-err) when no checkpoints exist.
func (m *Manager) ListCheckpoints() ([]AgentCheckpoint, error) {
	// %(refname) is the full ref (refs/agent-checkpoints/<id>); %(objectname) is
	// the commit sha. for-each-ref exits 0 with empty output when the namespace
	// is absent, so no special-casing is needed for a fresh repo.
	out, err := gitOut(m.root, "for-each-ref",
		"--format=%(refname) %(objectname)", checkpointRefPrefix)
	if err != nil {
		return nil, fmt.Errorf("for-each-ref %s: %w", checkpointRefPrefix, err)
	}
	var cps []AgentCheckpoint
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// "refs/agent-checkpoints/<id> <sha>" — split on the last space so an id
		// containing a space (refNamePattern forbids it, but be defensive) still
		// parses. refNamePattern is ^[A-Za-z0-9_-]{1,64}$ so neither field has
		// spaces in practice; last-space split is still the safe choice.
		idx := strings.LastIndex(line, " ")
		if idx < 0 {
			continue
		}
		ref, sha := line[:idx], strings.TrimSpace(line[idx+1:])
		agentID := strings.TrimPrefix(ref, checkpointRefPrefix)
		if agentID == "" || sha == "" {
			continue
		}
		cps = append(cps, AgentCheckpoint{AgentID: agentID, SHA: sha})
	}
	return cps, nil
}

// FileSnapshot is one agent's view of a path at its last checkpoint.
type FileSnapshot struct {
	AgentID    string `json:"agent_id"`
	Checkpoint string `json:"checkpoint"`         // sha of the checkpoint commit
	Present    bool   `json:"present"`            // path exists in this checkpoint's tree
	BlobSHA    string `json:"blob_sha,omitempty"` // blob sha when the path is a single file
}

// FileSnapshots reports, for each checkpoint in cps, whether relPath exists in
// that checkpoint's tree and (if it is a single file) its blob sha. Read-only —
// it never touches the checkpoint refs. cps may include agents no longer in the
// registry (their refs persist), which is the point of time-travel. relPath is
// repo-relative; an empty path is rejected.
func (m *Manager) FileSnapshots(cps []AgentCheckpoint, relPath string) ([]FileSnapshot, error) {
	if relPath == "" {
		return nil, errors.New("path required")
	}
	snaps := make([]FileSnapshot, 0, len(cps))
	for _, cp := range cps {
		// `ls-tree -r <sha> -- <path>` returns one line per matched file
		// ("<mode> <type> <sha>\t<path>"), or empty when the path is absent. Using
		// `--` + the path (rather than <sha>:<path>) keeps paths containing a colon
		// or starting with a dash unambiguous. A directory path returns one line
		// per file under it; we mark Present but record no single blob in that case.
		out, err := gitOut(m.root, "ls-tree", "-r", cp.SHA, "--", relPath)
		if err != nil {
			// A failing ls-tree here means the checkpoint object itself is gone —
			// the ref was pruned or its commit was garbage-collected mid-query (a
			// real race with the checkpoint runner advancing the ref). This is an
			// inspection endpoint, so one unreadable checkpoint must NOT abort the
			// whole timeline: record it as absent + continue, so the operator still
			// sees every other agent's view of the file.
			log.Printf("file-history: skipping unreadable checkpoint %s for %s: %v", cp.SHA, cp.AgentID, err)
			snaps = append(snaps, FileSnapshot{AgentID: cp.AgentID, Checkpoint: cp.SHA, Present: false})
			continue
		}
		s := FileSnapshot{AgentID: cp.AgentID, Checkpoint: cp.SHA}
		lines := nonEmptyLines(out)
		if len(lines) > 0 {
			s.Present = true
			if len(lines) == 1 {
				// "<mode> <type> <sha>\t<path>" → blob sha is the third field of the
				// pre-tab segment, and only meaningful for a blob (not a commit link).
				if tabIdx := strings.Index(lines[0], "\t"); tabIdx >= 0 {
					if f := strings.Fields(lines[0][:tabIdx]); len(f) >= 3 && f[1] == "blob" {
						s.BlobSHA = f[2]
					}
				}
			}
		}
		snaps = append(snaps, s)
	}
	return snaps, nil
}

// nonEmptyLines trims and drops blank lines from a multi-line git output string.
func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}
