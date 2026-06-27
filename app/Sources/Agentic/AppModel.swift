import Foundation
import SwiftUI
import Observation

// AppModel.swift — the single @Observable root: fleet state (agents/leases/bus),
// coordinator reachability, the selected agent, and the live terminal
// controllers. Owns the CoordinatorClient. Polling refreshes /agents + /leases +
// /bus every second; reachability flips the FAIL-OPEN indicator honestly (it
// never claims the gate is closed when the coordinator is down).
//
// The New-Agent orchestration (startAgent) lives here rather than in a separate
// service: POST /session/start → shell `agentic wire-adapter` → create a
// TerminalPaneController → the SwiftTerm view spawns claude on layout. On PTY
// exit, POST /session/end (idempotent safety net, mirrors cmd/agentic/main.go).

@MainActor
@Observable
final class AppModel {
    // Coordinator connection.
    let client: CoordinatorClient
    var coordinatorAddr: String
    var binPath: String?
    var coordinatorReachable: Bool = false

    // Fleet state.
    var agents: [Agent] = []
    var protectedPaths: [String] = []
    var leases: [Lease] = []
    var waiters: [String: [String]] = [:]
    var busEvents: [BusEvent] = []

    // UI state.
    var selectedAgentID: String?
    var isPresentingNewAgent: Bool = false
    var lastError: String?
    var inspectorTab: InspectorTab = .leases
    var fileHistoryPath: String = ""
    var fileHistory: FileHistoryResponse?

    // Live terminals, kept alive across selection switches.
    var terminals: [String: TerminalPaneController] = [:]
    /// Per-agent terminal exit diagnostics surfaced in the UI.
    var terminalErrors: [String: String] = [:]
    /// Stable tab order (creation order). Updated on every poll: existing IDs
    /// stay in order, new IDs append at the end. This prevents the tabs from
    /// jumping around as the coordinator reorders its internal agent list.
    var tabOrder: [String] = []

    private var pollTask: Task<Void, Never>?

    enum InspectorTab: String, CaseIterable, Identifiable {
        case leases, bus, files
        var id: String { rawValue }
        var label: String {
            switch self {
            case .leases: "Leases"
            case .bus:    "Bus"
            case .files:  "Files"
            }
        }
    }

    init(addr: String, bin: String?) {
        self.coordinatorAddr = addr
        self.binPath = bin
        self.client = CoordinatorClient(addr: addr)
    }

    // MARK: - lifecycle

    func bootstrap() {
        pollTask = Task { [weak self] in
            await self?.pollOnce() // immediate first refresh
            while !Task.isCancelled {
                try? await Task.sleep(for: .seconds(1))
                await self?.pollOnce()
            }
        }
    }

    func shutdown() {
        pollTask?.cancel()
        // Best-effort: end every live session + kill every PTY on quit.
        let ids = terminals.keys
        for ctrl in terminals.values { ctrl.terminate() }
        terminals.removeAll()
        for id in ids { Task { [client] in await client.endSession(agentID: id) } }
    }

    private func pollOnce() async {
        async let agentsResp = try? client.listAgents()
        async let leasesResp = try? client.listLeases()
        async let busResp = try? client.listBus()
        let (a, l, b) = await (agentsResp, leasesResp, busResp)
        if let a {
            agents = a.agents
            protectedPaths = a.protected
            coordinatorReachable = true
            // Keep tab order stable. A tab should survive as long as we have a
            // live TerminalPaneController for it — the coordinator may mark an
            // agent "dead" because its heartbeat hook hasn't fired recently,
            // but claude can still be running and burning tokens. We only drop
            // tabs for agents that are both coordinator-dead AND have no local
            // controller. New alive agents append at the end.
            let coordinatorAliveIDs = Set(a.agents.filter(\.alive).map(\.id))
            let localIDs = Set(terminals.keys)
            let keepIDs = coordinatorAliveIDs.union(localIDs)
            tabOrder.removeAll { !keepIDs.contains($0) }
            let existing = Set(tabOrder)
            for id in coordinatorAliveIDs where !existing.contains(id) {
                tabOrder.append(id)
            }
            // If the selected agent is gone (no local controller and not alive in
            // coordinator), fall back to the first remaining tab.
            if let sel = selectedAgentID, !keepIDs.contains(sel) {
                selectedAgentID = tabOrder.first
            }
        } else {
            coordinatorReachable = false
        }
        if let l { leases = l.leases; waiters = l.waiters }
        if let b { busEvents = b.events }
    }

    // MARK: - New Agent orchestration

    /// Start a claude agent: register the session, wire the adapter into the
    /// worktree, create the terminal controller (claude spawns on layout), and
    /// select it. Throws on any step so the sheet can show the error.
    func startAgent(vendor: String, task: String, bypassPermissions: Bool = false) async throws {
        let native = UUID().uuidString
        let sr = try await client.startSession(vendor: vendor, nativeSessionID: native, taskTitle: task)
        guard !sr.worktree.isEmpty else {
            // No worktree → nothing to roll back (no session worth keeping).
            throw WireAdapter.Failure.exit(-1, "coordinator returned no worktree — is it running with --repo?")
        }
        // If adapter wiring fails, the session was started (agent registered +
        // worktree + branch created) but claude will never spawn, so its writes
        // would be ungated. Roll the session back so we don't leak a live agent
        // record + worktree (mirrors cleanupFailedSession in cmd/agentic/main.go).
        do {
            try await WireAdapter.run(bin: binPath, agentID: sr.agent_id, worktree: sr.worktree, branch: sr.branch, addr: coordinatorAddr)
        } catch {
            await client.endSession(agentID: sr.agent_id)
            throw error
        }
        let env = agenticEnv(agentID: sr.agent_id, worktree: sr.worktree, branch: sr.branch, vendor: vendor)
        let ctrl = TerminalPaneController(agentID: sr.agent_id, worktree: sr.worktree, env: env, bypassPermissions: bypassPermissions) { [weak self] code, hint in
            // onExit is dispatched to main by TerminalPaneController, so this
            // closure already runs on the main actor when invoked.
            self?.agentExited(sr.agent_id, code: code, hint: hint)
        }
        terminals[sr.agent_id] = ctrl
        // Add the new agent to tab order immediately so the tab appears without
        // waiting for the next poll, and select it.
        if !tabOrder.contains(sr.agent_id) { tabOrder.append(sr.agent_id) }
        selectedAgentID = sr.agent_id
        await pollOnce() // refresh fleet/leases/bus with the new agent
    }

    /// The five AGENTIC_* env vars (mirrors cmd/agentic/main.go launchVendor) on
    /// top of the current process environment, as SwiftTerm's ["KEY=VALUE"] form.
    private func agenticEnv(agentID: String, worktree: String, branch: String, vendor: String) -> [String] {
        var env = ProcessInfo.processInfo.environment
        env["AGENTIC_COORDINATOR"] = "http://" + coordinatorAddr
        env["AGENTIC_AGENT_ID"] = agentID
        env["AGENTIC_VENDOR"] = vendor
        env["AGENTIC_WORKTREE"] = worktree
        env["AGENTIC_BRANCH"] = branch
        return env.map { "\($0.key)=\($0.value)" }
    }

    private func agentExited(_ id: String, code: Int32, hint: String) {
        if !hint.isEmpty {
            terminalErrors[id] = "Exited \(code): \(hint)"
        }
        // If auto-restart is disabled, the PTY is truly dead — clean up the tab
        // so it doesn't sit around forever. Otherwise the controller will restart
        // claude and we keep the tab.
        guard let ctrl = terminals[id], !ctrl.autoRestart else { return }
        ctrl.terminate()
        terminals[id] = nil
        terminalErrors[id] = nil
        tabOrder.removeAll { $0 == id }
        if selectedAgentID == id { selectedAgentID = tabOrder.first }
        Task { [client] in await client.endSession(agentID: id) }
    }

    // MARK: - operator controls

    func pause(_ id: String) { Task { do { try await client.pause(id); await pollOnce() } catch { lastError = error.localizedDescription } } }
    func resume(_ id: String) { Task { do { try await client.resume(id); await pollOnce() } catch { lastError = error.localizedDescription } } }
    func pauseAll() { Task { do { try await client.pauseAll(); await pollOnce() } catch { lastError = error.localizedDescription } } }
    func resumeAll() { Task { do { try await client.resumeAll(); await pollOnce() } catch { lastError = error.localizedDescription } } }

    func merge(_ id: String) { Task { do { _ = try await client.merge(id); await pollOnce() } catch { lastError = error.localizedDescription } } }
    func mergeContinue(_ id: String) { Task { do { _ = try await client.mergeContinue(id); await pollOnce() } catch { lastError = error.localizedDescription } } }
    func mergeAbort(_ id: String) { Task { do { try await client.mergeAbort(id); await pollOnce() } catch { lastError = error.localizedDescription } } }

    /// Kill an agent: terminate its PTY, end the session, drop the controller.
    func kill(_ id: String) {
        terminals[id]?.terminate()
        terminals[id] = nil
        terminalErrors[id] = nil
        tabOrder.removeAll { $0 == id }
        if selectedAgentID == id { selectedAgentID = tabOrder.first ?? terminals.keys.first }
        Task { [client] in await client.endSession(agentID: id); await pollOnce() }
    }

    // MARK: - inspectors

    func loadFileHistory() {
        guard !fileHistoryPath.isEmpty else { return }
        let path = fileHistoryPath
        Task { do { fileHistory = try await client.fileHistory(path: path) } catch { lastError = error.localizedDescription } }
    }

    // MARK: - helpers for views

    func selectedAgent() -> Agent? {
        agents.first { $0.id == selectedAgentID }
    }
    func terminalController(for id: String) -> TerminalPaneController? {
        terminals[id]
    }
    /// Leases held by a given agent.
    func leasesHeld(by agentID: String) -> [Lease] {
        leases.filter { $0.agent_id == agentID }
    }
}