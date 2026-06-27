import Foundation

// WireAdapter.swift — shells `<bin> wire-adapter <agentID> <worktree> <branch>
// <addr>` via Process. This bakes the agent's .claude/settings.json (hook URLs
// with the agent_id baked in), .mcp.json, and skills into the worktree BEFORE
// claude is spawned in the PTY — without it, writes would be ungated and
// uncheckpointed. Mirrors what `agentic add` does in-process (cmd/agentic/
// main.go) but the native app owns the claude process, so it shells out.

enum WireAdapter {
    enum Failure: Error, LocalizedError {
        case missingBinary
        case exit(Int32, String)
        var errorDescription: String? {
            switch self {
            case .missingBinary:
                return "agentic binary not found — launch via `./agentic` so the app knows where it is, or build with `make build` to bundle it."
            case .exit(let code, let stderr):
                let trimmed = stderr.trimmingCharacters(in: .whitespacesAndNewlines)
                return "agentic wire-adapter exited \(code)\(trimmed.isEmpty ? "" : ": " + trimmed)"
            }
        }
    }

    static func run(bin: String?, agentID: String, worktree: String, branch: String, addr: String) async throws {
        // Resolve the agentic binary: explicit --bin, else the bundled copy.
        let binPath = bin ?? BundleLocator.bundledBinary()
        guard let binPath, FileManager.default.isExecutableFile(atPath: binPath) else {
            throw Failure.missingBinary
        }
        let p = Process()
        p.executableURL = URL(fileURLWithPath: binPath)
        p.arguments = ["wire-adapter", agentID, worktree, branch, addr]
        let out = Pipe(); let err = Pipe()
        p.standardOutput = out
        p.standardError = err
        try p.run()
        p.waitUntilExit()
        if p.terminationStatus != 0 {
            let data = err.fileHandleForReading.readDataToEndOfFile()
            let stderr = String(data: data, encoding: .utf8) ?? ""
            throw Failure.exit(p.terminationStatus, stderr)
        }
    }
}