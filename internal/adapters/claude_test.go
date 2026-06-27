package adapters

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// makeRepoWorktree creates a git repo on main with one commit, then a worktree
// on branch agent/test at <repo>/.agentic/worktrees/test, and returns the
// worktree path. The generator writes adapter files into this worktree.
func makeRepoWorktree(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("git not on PATH: %v", err)
	}
	dir := t.TempDir()
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=agentic", "GIT_AUTHOR_EMAIL=agentic@local",
		"GIT_COMMITTER_NAME=agentic", "GIT_COMMITTER_EMAIL=agentic@local",
	)
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("-c", "init.defaultBranch=main", "init")
	run("config", "user.name", "agentic")
	run("config", "user.email", "agentic@local")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# repo\n"), 0o644); err != nil {
		t.Fatalf("write readme: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "initial")
	// Resolve symlinks so worktree paths match git's reported toplevel.
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	wt := filepath.Join(dir, ".agentic", "worktrees", "test")
	run("worktree", "add", wt, "-b", "agent/test", "main")
	return wt
}

// TestGenerate_SettingsJSON verifies the generated settings.json wires every
// claude hook at the coordinator /hook/<agentID>/* URL with the agent_id baked
// in, a 5s timeout, the write-hook matcher, a statusLine command, and the MCP
// permission allow.
func TestGenerate_SettingsJSON(t *testing.T) {
	wt := makeRepoWorktree(t)
	const agentID = "agent_aaaaaaaaaa"
	if err := Generate(wt, agentID, "agent/test", "127.0.0.1:7777"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(wt, ".claude", "settings.json"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var s map[string]any
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatalf("settings.json not valid JSON: %v\n%s", err, data)
	}
	body := string(data)
	for _, want := range []string{
		"http://127.0.0.1:7777/hook/" + agentID + "/pre-write",
		"http://127.0.0.1:7777/hook/" + agentID + "/post-write",
		"http://127.0.0.1:7777/hook/" + agentID + "/session-start",
		"http://127.0.0.1:7777/hook/" + agentID + "/session-end",
		"http://127.0.0.1:7777/hook/" + agentID + "/statusline",
		`"timeout": 5`,
		// PostToolUse stays write-only (lease refresh after real writes).
		`"matcher": "Write|Edit|MultiEdit"`,
		// PreToolUse widened for M7 stage inference (Bash=test, TodoWrite=plan).
		`"matcher": "Write|Edit|MultiEdit|Bash|TodoWrite"`,
		`"mcp__agentic__*"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("settings.json missing %q\n%s", want, body)
		}
	}
	// statusLine command must contain the agentID-scoped statusline URL.
	sl, _ := s["statusLine"].(map[string]any)
	cmd, _ := sl["command"].(string)
	if !strings.Contains(cmd, "/hook/"+agentID+"/statusline") {
		t.Fatalf("statusLine command = %q", cmd)
	}
}

// TestGenerate_MCPJSON verifies .mcp.json points the agentic client at the
// coordinator's streamable-HTTP /mcp endpoint.
func TestGenerate_MCPJSON(t *testing.T) {
	wt := makeRepoWorktree(t)
	const agentID = "agent_bbbbbbbbbb"
	if err := Generate(wt, agentID, "agent/test", "127.0.0.1:7777"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(wt, ".mcp.json"))
	if err != nil {
		t.Fatalf("read .mcp.json: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf(".mcp.json not valid JSON: %v", err)
	}
	if !strings.Contains(string(data), `"url": "http://127.0.0.1:7777/mcp"`) {
		t.Fatalf(".mcp.json missing /mcp url\n%s", data)
	}
}

// TestGenerate_Skills verifies three skills exist with the agent_id baked in.
func TestGenerate_Skills(t *testing.T) {
	wt := makeRepoWorktree(t)
	const agentID = "agent_cccccccccc"
	if err := Generate(wt, agentID, "agent/test", "127.0.0.1:7777"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	for _, name := range []string{"claim", "release", "stage"} {
		p := filepath.Join(wt, ".claude", "skills", name, "SKILL.md")
		body, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("skill %s missing: %v", name, err)
		}
		if !strings.Contains(string(body), agentID) {
			t.Fatalf("skill %s does not contain agent_id %q\n%s", name, agentID, body)
		}
	}
}

// TestGenerate_GitExclude verifies the shared info/exclude gets the entries and
// that a second Generate does not duplicate them (idempotent).
func TestGenerate_GitExclude(t *testing.T) {
	wt := makeRepoWorktree(t)
	const agentID = "agent_dddddddddd"
	if err := Generate(wt, agentID, "agent/test", "127.0.0.1:7777"); err != nil {
		t.Fatalf("Generate #1: %v", err)
	}
	exclude, err := exec.Command("git", "-C", wt, "rev-parse", "--git-path", "info/exclude").Output()
	if err != nil {
		t.Fatalf("resolve info/exclude: %v", err)
	}
	path := strings.TrimSpace(string(exclude))
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read exclude: %v", err)
	}
	for _, want := range []string{".claude/", ".mcp.json", ".agentic-agent-id"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("info/exclude missing %q\n%s", want, body)
		}
	}
	// Second run must NOT add duplicate lines.
	if err := Generate(wt, agentID, "agent/test", "127.0.0.1:7777"); err != nil {
		t.Fatalf("Generate #2: %v", err)
	}
	body2, _ := os.ReadFile(path)
	if c1 := strings.Count(string(body), ".claude/"); c1 != 1 {
		t.Fatalf("info/exclude has %d .claude/ lines after 2nd Generate, want 1\n%s", c1, body2)
	}
}

// TestGenerate_AgentIDSidecar verifies the .agentic-agent-id sidecar is written.
func TestGenerate_AgentIDSidecar(t *testing.T) {
	wt := makeRepoWorktree(t)
	const agentID = "agent_eeeeeeeeee"
	if err := Generate(wt, agentID, "agent/test", "127.0.0.1:7777"); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(wt, ".agentic-agent-id"))
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if strings.TrimSpace(string(body)) != agentID {
		t.Fatalf("sidecar = %q, want %q", body, agentID)
	}
}
