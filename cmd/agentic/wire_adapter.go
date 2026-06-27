package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/buildwright/agentic-terminal/internal/adapters"
)

// wire_adapter.go implements `agentic wire-adapter <agentID> <worktree> <branch>
// <addr>`. It runs adapters.Generate in-process so an external launcher — the
// native macOS app — can bake the agent's .claude/settings.json (hook URLs with
// the agent_id baked into the path), .mcp.json, and skills into a worktree
// BEFORE spawning claude in its own PTY. Without this step the spawned claude
// would not fire hooks and its writes would be ungated/uncheckpointed.
//
// This mirrors exactly what `agentic add` does in cmd/agentic/main.go (the
// adapters.Generate call after /session/start) but without execing the vendor
// CLI — the launcher owns the process. It is additive: no existing path calls
// it. Exit 0 prints "ok"; exit 1 on a Generate error; exit 2 on bad args.
func wireAdapterCmd(args []string) {
	if err := runWireAdapter(args); err != nil {
		fmt.Fprintf(os.Stderr, "wire-adapter: %v\n", err)
		// Usage errors (bad count / empty field) exit 2 so a launcher can
		// distinguish "I called it wrong" from "Generate failed"; generate
		// failures exit 1.
		if errors.Is(err, errWireAdapterUsage) {
			os.Exit(2)
		}
		os.Exit(1)
	}
	fmt.Println("ok")
}

// errWireAdapterUsage is returned for bad argument counts/empties so the command
// can exit 2 (usage) rather than 1 (generate failure). The caller distinguishes
// via errors.Is.
var errWireAdapterUsage = fmt.Errorf("usage: agentic wire-adapter <agentID> <worktree> <branch> <addr>")

// runWireAdapter is the testable core of `agentic wire-adapter`. It parses the
// four positionals, validates them, and calls adapters.Generate. A usage error
// (wrong count / empty field) wraps errWireAdapterUsage; a Generate failure is
// returned verbatim.
func runWireAdapter(args []string) error {
	fs := flag.NewFlagSet("wire-adapter", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, errWireAdapterUsage) }
	fs.Parse(args)
	rest := fs.Args()
	if len(rest) != 4 {
		return errWireAdapterUsage
	}
	agentID, worktree, branch, addr := rest[0], rest[1], rest[2], rest[3]
	if agentID == "" || worktree == "" || branch == "" || addr == "" {
		return errWireAdapterUsage
	}
	return adapters.Generate(worktree, agentID, branch, addr)
}
