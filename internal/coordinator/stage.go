package coordinator

import (
	"regexp"
	"strings"
	"time"
)

// stage.go implements the M7 stage-inference FSM (#5, FR2): a claude code session
// moves through explore → plan → edit → test as it works, and the coordinator
// infers the current stage from the tool_name each pre-write hook carries — no
// explicit set_stage call needed. Both front doors (HTTP hook + REST gate) feed
// the same FSM so the TUI Fleet tab's STAGE column reflects live progress.
//
// The FSM is intentionally simple and re-entrant: an agent can drop back to
// explore (re-reads) after editing. It only emits a STAGE bus event on an actual
// transition, so the bus isn't spammed with one event per write.

// Stage values. blocked + done are set explicitly (pause-on-conflict / session
// end); explore/plan/edit/test are inferred from tool_name.
const (
	StageExplore = "explore"
	StagePlan    = "plan"
	StageEdit    = "edit"
	StageTest    = "test"
	StageBlocked = "blocked"
	StageDone    = "done"
)

// testRunnerRe matches a Bash command that invokes a test runner at COMMAND
// POSITION — the start of the command or immediately after a shell separator
// (&&, ||, ;, |). Bounding to command position keeps inference conservative: a
// bare runner word appearing inside a path argument (e.g. "cat jest.config.js",
// "ls pytest_results.txt", "grep mocha README") does NOT count as a test run,
// because the runner isn't the command being invoked. `go vet` is intentionally
// excluded — it's static analysis, not a test run.
var testRunnerRe = regexp.MustCompile(
	`(?:^|&&|\|\||;|\|)\s*(?:` +
		`go test|` +
		`npm test|npm run test|npm run-test|` +
		`yarn test|pnpm test|npx jest|npx vitest|npx mocha|` +
		`pytest|python -m pytest|python -m unittest|` +
		`cargo test|rspec|make test|make check|` +
		`jest|vitest|mocha|gradle test|mvn test` +
		`)\b`,
)

// inferStage maps a claude tool_name (+ the Bash command, when relevant) to the
// agent stage it implies, given the current stage. It returns "" when the tool
// carries no stage signal (e.g. WebFetch, Task, ExitTools) so the caller leaves
// the current stage alone.
//
// Mapping (claude code tool surface):
//   - Read / Grep / Glob / LS        → explore (gathering context)
//   - TodoWrite / Task               → plan   (organizing work)
//   - Write / Edit / MultiEdit / NotebookEdit → edit (mutating files)
//   - Bash                           → test if the command runs a test runner,
//     else explore (a build/lint/git command is
//     not a stage transition on its own)
//
// "think"/"Think" are NOT tool calls in claude code (thinking is internal), so
// they are not handled here.
func inferStage(current, toolName, command string) string {
	switch toolName {
	case "Read", "Grep", "Glob", "LS", "List":
		return StageExplore
	case "TodoWrite", "Task":
		return StagePlan
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		return StageEdit
	case "Bash":
		if isTestCommand(command) {
			return StageTest
		}
		// A non-test Bash during/after editing likely runs the suite or a build
		// step the operator counts as "test" — but a Bash during explore is just
		// poking around. Keep explore unless we've already started editing.
		if current == StageEdit || current == StageTest || current == StagePlan {
			return StageTest
		}
		return StageExplore
	}
	return "" // no signal — caller leaves the stage unchanged
}

// isTestCommand reports whether a Bash command string invokes a test runner.
// Matched case-insensitively at command position (start or after a shell
// separator) so a runner word buried in a path argument — "cat my_test.go",
// "cat jest.config.js", "ls pytest_results.txt" — does NOT count. The token
// table requires a recognizable runner shape (the binary + "test" subcommand,
// or a known runner binary), never a bare "test" word.
func isTestCommand(command string) bool {
	if command == "" {
		return false
	}
	return testRunnerRe.MatchString(strings.ToLower(command))
}

// feedStage infers the next stage from a tool signal and applies it to the
// agent, emitting a STAGE bus event ONLY when the stage actually changes. It is
// called from both the HTTP hook path (handleHookPreWrite, which has the real
// claude tool_name) and the REST pre-write path. Returns the stage now in
// effect (unchanged when the tool carried no signal or the agent is unknown).
//
// command is the Bash command string when toolName == "Bash" (extracted from the
// hook payload's tool_input.command); "" otherwise.
func (c *Coordinator) feedStage(agentID, toolName, command string) string {
	cur := c.stageOf(agentID)
	if cur == "" {
		if _, ok := c.agents.Get(agentID); !ok {
			return "" // unknown agent — no stage to set, no event
		}
	}
	next := inferStage(cur, toolName, command)
	if next == "" {
		return cur // no signal, nothing to do
	}
	if !c.agents.setStageIfChanged(agentID, next) {
		return next // unchanged (same stage) — no event
	}
	if c.store != nil {
		_ = c.store.SetStage(agentID, next)
	}
	c.bus.emit(BusEvent{
		TS:      time.Now().UnixNano(),
		Type:    EvStage,
		AgentID: agentID,
		Vendor:  c.vendorOf(agentID),
		Detail:  next,
	})
	return next
}

// stageOf returns the agent's current stage ("" if unknown), under a read lock.
func (c *Coordinator) stageOf(agentID string) string {
	a, ok := c.agents.Get(agentID)
	if !ok {
		return ""
	}
	return a.Stage
}

// setStageIfChanged sets the agent's stage only if it differs from the current
// one. Returns true if the stage was changed (or the agent was unknown → false).
// Distinct from agentReg.SetStage (which sets unconditionally and returns
// existence) so feedStage can skip the bus emit + DB write on a no-op.
func (r *agentReg) setStageIfChanged(id, stage string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.m[id]
	if !ok {
		return false
	}
	if a.Stage == stage {
		return false
	}
	a.Stage = stage
	return true
}
