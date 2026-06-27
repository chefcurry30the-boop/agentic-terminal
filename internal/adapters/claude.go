// Package adapters generates per-vendor adapter configuration into a session's
// worktree. The generator runs after /session/start has minted the agent_id and
// created the worktree, so it can bake the agent_id into every hook URL — the
// coordinator then resolves the agent from the URL path, never from cwd.
package adapters

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// PreToolUse hook matcher. The write gate only needs to fire for file-mutating
// tools (Write/Edit/MultiEdit), but M7 stage inference ALSO feeds the explore→
// plan→edit→test FSM from tool_name, so we add Bash (test stage) and TodoWrite
// (plan stage) to the matcher. Read/Grep/Glob/LS are deliberately excluded:
// they are far too frequent (every file read) to justify a loopback hook
// round-trip each, and "explore" is already the registration-default stage so
// no signal is needed for it. PostToolUse stays Write|Edit|MultiEdit — lease
// refresh only matters after a real file write.
const (
	preWriteMatcher  = "Write|Edit|MultiEdit|Bash|TodoWrite"
	postWriteMatcher = "Write|Edit|MultiEdit"
)

// Generate writes the claude code adapter into the per-session worktree. Every
// file is generated in place (no symlink): isolation model C gives each session
// its own worktree, and each worktree needs its own config with its agent_id
// baked in. coordAddr is the "host:port" of the coordinator (loopback only).
//
// All files are written so claude — launched with cwd=worktree — picks them up:
// .claude/settings.json (hooks + statusLine + permissions), .mcp.json (MCP
// client pointing at the coordinator /mcp), .claude/skills/<name>/SKILL.md
// (/claim /release /stage), and .agentic-agent-id (sidecar for future tooling).
// Git's shared info/exclude is appended idempotently so the generated files do
// not pollute the agent's commits or orphan-ref checkpoints.
func Generate(worktree, agentID, branch, coordAddr string) error {
	base := "http://" + coordAddr
	hook := func(suffix string) string { return base + "/hook/" + agentID + "/" + suffix }

	// 1. .claude/settings.json — written via temp + rename so claude never reads
	// a half-written file.
	settings := map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []map[string]any{{
				"matcher": preWriteMatcher,
				"hooks":   []map[string]any{{"type": "http", "url": hook("pre-write"), "timeout": 5}},
			}},
			"PostToolUse": []map[string]any{{
				"matcher": postWriteMatcher,
				"hooks":   []map[string]any{{"type": "http", "url": hook("post-write"), "timeout": 5}},
			}},
			"SessionStart": []map[string]any{{
				"hooks": []map[string]any{{"type": "http", "url": hook("session-start"), "timeout": 5}},
			}},
			"SessionEnd": []map[string]any{{
				"hooks": []map[string]any{{"type": "http", "url": hook("session-end"), "timeout": 5}},
			}},
		},
		"statusLine": map[string]any{
			"type":    "command",
			"command": fmt.Sprintf("curl -s -X POST %s -d @-", hook("statusline")),
		},
		"permissions": map[string]any{
			"allow": []string{"mcp__agentic__*"},
		},
	}
	if err := writeJSONFileAtomic(filepath.Join(worktree, ".claude", "settings.json"), settings); err != nil {
		return fmt.Errorf("settings.json: %w", err)
	}

	// 2. .mcp.json — claude's MCP client pointing at the coordinator.
	mcp := map[string]any{
		"mcpServers": map[string]any{
			"agentic": map[string]any{"type": "http", "url": base + "/mcp"},
		},
	}
	if err := writeJSONFileAtomic(filepath.Join(worktree, ".mcp.json"), mcp); err != nil {
		return fmt.Errorf(".mcp.json: %w", err)
	}

	// 3. skills — advisory UX that tells the LLM which agent_id to pass to the
	// MCP tools. The PreToolUse gate enforces writes regardless of these.
	skills := map[string]string{
		"claim":   claimSkill,
		"release": releaseSkill,
		"stage":   stageSkill,
	}
	for name, body := range skills {
		p := filepath.Join(worktree, ".claude", "skills", name, "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return fmt.Errorf("mkdir skill %s: %w", name, err)
		}
		if err := os.WriteFile(p, []byte(strings.ReplaceAll(body, "__AGENT_ID__", agentID)), 0o644); err != nil {
			return fmt.Errorf("write skill %s: %w", name, err)
		}
	}

	// 4. .agentic-agent-id sidecar (belt-and-suspenders for future tooling).
	if err := os.WriteFile(filepath.Join(worktree, ".agentic-agent-id"), []byte(agentID+"\n"), 0o644); err != nil {
		return fmt.Errorf("agent-id sidecar: %w", err)
	}

	// 5. Git's shared info/exclude — idempotent append so generated files never
	// show up in the agent's commits or checkpoints.
	if err := appendGitExclude(worktree, []string{".claude/", ".mcp.json", ".agentic-agent-id"}); err != nil {
		return fmt.Errorf("git exclude: %w", err)
	}
	return nil
}

// writeJSONFileAtomic marshals v to JSON and writes it via a temp file + rename,
// so a reader can never observe a partially-written file.
func writeJSONFileAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		// Don't leave the temp file lying around on rename failure (S3 fix).
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// appendGitExclude resolves the repo-shared info/exclude (the same physical file
// for every worktree in a repo) and appends each missing entry. Idempotent.
func appendGitExclude(worktree string, entries []string) error {
	out, err := exec.Command("git", "-C", worktree, "rev-parse", "--git-path", "info/exclude").Output()
	if err != nil {
		return err
	}
	path := strings.TrimSpace(string(out))
	if path == "" {
		return nil
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	cur, _ := os.ReadFile(path)
	var add []string
	for _, e := range entries {
		if !strings.Contains(string(cur), "\n"+e+"\n") && !strings.HasPrefix(string(cur), e+"\n") && !strings.HasSuffix(string(cur), "\n"+e) && string(cur) != e {
			add = append(add, e)
		}
	}
	if len(add) == 0 {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, e := range add {
		if _, err := fmt.Fprintln(f, e); err != nil {
			return err
		}
	}
	return nil
}

// --- skill bodies ---------------------------------------------------------
//
// __AGENT_ID__ is replaced with the session's agent_id by Generate. The skills
// are advisory — they instruct the LLM which agent_id to pass to the MCP tool.
// The PreToolUse gate enforces every write regardless of whether the LLM calls
// any of these.

const claimSkill = `---
name: claim
description: Acquire an exclusive write lease on a file or path before editing it, so other agents don't clobber your work. Pass the path as the argument.
---

# /claim

Claim an exclusive write lease on a path so no other agent can write to it while you work.

Call the **agentic** MCP tool ` + "`claim_file`" + ` with:
- ` + "`agent_id`" + `: "__AGENT_ID__"
- ` + "`path`" + `: "$ARGUMENTS"  (repo-relative, e.g. ` + "`src/auth/login.ts`" + `)

The lease auto-renews while you keep writing. When you are done, call ` + "`/release`" + `.
`

const releaseSkill = `---
name: release
description: Release a write lease on a path you previously claimed, so another agent waiting on it can proceed. Pass the path as the argument.
---

# /release

Release the write lease you hold on a path.

Call the **agentic** MCP tool ` + "`release_file`" + ` with:
- ` + "`agent_id`" + `: "__AGENT_ID__"
- ` + "`path`" + `: "$ARGUMENTS"

Use this when you are finished with a file and another agent may be waiting.
`

const stageSkill = `---
name: stage
description: Set your current working stage so the fleet statusline and dashboard reflect what you are doing (explore | plan | edit | test | blocked | done). Pass the stage as the argument.
---

# /stage

Update your working stage for the fleet overview.

Call the **agentic** MCP tool ` + "`set_stage`" + ` with:
- ` + "`agent_id`" + `: "__AGENT_ID__"
- ` + "`stage`" + `: "$ARGUMENTS"  (one of: explore, plan, edit, test, blocked, done)

This is informational — it drives the statusline and the TUI overview.
`
