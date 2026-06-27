import SwiftUI
import AppKit

// AgentDetailPane.swift — the detail column: operator button bar on top, the
// selected agent's terminal filling the rest, and an inspector (Leases / Bus /
// Files) in a trailing column. The terminal is hosted by TerminalHostView which
// re-uses the controller kept alive in AppModel.terminals.

struct AgentDetailPane: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        @Bindable var model = model
        NavigationSplitView {
            terminalColumn
                .navigationSplitViewColumnWidth(min: 480, ideal: 640)
        } detail: {
            inspector
        }
    }

    @ViewBuilder private var terminalColumn: some View {
        if let id = model.selectedAgentID, let ctrl = model.terminalController(for: id) {
            VStack(spacing: 0) {
                OperatorBar(agentID: id)
                TerminalHostView(controller: ctrl, agentID: id)
            }
            // Each agent must get its own AppKit NSView. Without this id,
            // SwiftUI reuses the same TerminalPaneView representable when the
            // selection changes and only calls updateNSView — so the old
            // claude session stays on screen while the label updates.
            .id("terminal-host-\(id)")
        } else {
            ContentUnavailableView("No agent selected", systemImage: "terminal",
                description: Text("Press ⌘N or click New Agent to start a claude session."))
        }
    }

    @ViewBuilder private var inspector: some View {
        switch model.inspectorTab {
        case .leases: LeasesInspector()
        case .bus:    BusInspector()
        case .files:  FileHistoryInspector()
        }
    }
}

/// Operator controls for the selected agent. Disabled (with a tooltip) when the
/// coordinator is unreachable — they're no-ops server-side then, and the
/// FAIL-OPEN caveat means writes aren't actually gated while it's down.
struct OperatorBar: View {
    @Environment(AppModel.self) private var model
    let agentID: String

    var body: some View {
        @Bindable var model = model
        let agent = model.agents.first { $0.id == agentID }
        let paused = agent?.paused ?? false
        let mergePaused = agent?.merge_paused ?? false
        let conflict = agent?.conflict_paused_on
        HStack(spacing: 8) {
            Text(shortID(agentID)).font(.system(.body, design: .monospaced)).fontWeight(.semibold)
            if let t = agent?.task_title, !t.isEmpty {
                Text(t).foregroundStyle(.secondary).lineLimit(1).truncationMode(.tail)
            }
            Spacer()
            Picker("", selection: $model.inspectorTab) {
                ForEach(AppModel.InspectorTab.allCases) { tab in
                    Text(tab.label).tag(tab)
                }
            }
            .pickerStyle(.segmented)
            .labelsHidden()
            .frame(width: 180)
            toggleButton(paused ? "Resume" : "Pause", systemImage: paused ? "play" : "pause") {
                if paused { model.resume(agentID) } else { model.pause(agentID) }
            }
            if mergePaused || conflict != nil {
                Button("Continue") { model.mergeContinue(agentID) }
                Button("Abort", role: .destructive) { model.mergeAbort(agentID) }
            } else {
                Button("Merge") { model.merge(agentID) }
            }
            Button("Kill", role: .destructive) { model.kill(agentID) }
        }
        .padding(.horizontal, 12).padding(.vertical, 8)
        .background(.thinMaterial)
        .disabled(!model.coordinatorReachable)
        .help(model.coordinatorReachable ? "" : "Coordinator unreachable — controls disabled (writes fail OPEN)")
    }

    private func toggleButton(_ label: String, systemImage: String, action: @escaping () -> Void) -> some View {
        Button(action: action) { Label(label, systemImage: systemImage) }
    }
}

/// Hosts the SwiftTerm terminal for one agent. The controller is retained by
/// AppModel, so this view is just a container that re-attaches the same NSView.
struct TerminalHostView: View {
    @Environment(AppModel.self) private var model
    let controller: TerminalPaneController
    let agentID: String

    var body: some View {
        ZStack(alignment: .topLeading) {
            TerminalPaneView(controller: controller)
                .background(Color(nsColor: NSColor(srgbRed: 0.06, green: 0.07, blue: 0.09, alpha: 1)))
            if let err = model.terminalErrors[agentID], !err.isEmpty {
                exitOverlay(err)
            }
        }
    }

    @ViewBuilder private func exitOverlay(_ err: String) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(alignment: .firstTextBaseline, spacing: 6) {
                Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(.orange)
                Text(err).font(.caption).foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                Spacer()
                Button("Dismiss") { model.terminalErrors[agentID] = nil }
                    .controlSize(.small)
            }
            HStack(spacing: 8) {
                Button("Restart claude") { controller.restart() }
                    .controlSize(.small)
                Button(controller.autoRestart ? "Disable auto-restart" : "Enable auto-restart") {
                    controller.autoRestart.toggle()
                }
                .controlSize(.small)
                Button("Kill tab", role: .destructive) { model.kill(agentID) }
                    .controlSize(.small)
            }
        }
        .padding(8)
        .background(.thinMaterial)
        .cornerRadius(6)
        .padding(12)
    }
}