import SwiftUI
import AppKit

// FleetView.swift — the main window with a tab bar across the top, the selected
// agent's terminal + operator bar below, and an inspector column on the right.
// Tabs are live: every agent keeps its own TerminalPaneController so switching
// tabs just re-parents the existing terminal, never kills it.

struct FleetView: View {
    @Environment(AppModel.self) private var model

    var body: some View {
        VStack(spacing: 0) {
            tabBar
            Divider()
            AgentDetailPane()
        }
        .sheet(isPresented: Binding(get: { model.isPresentingNewAgent },
                                    set: { model.isPresentingNewAgent = $0 })) {
            NewAgentSheet()
        }
        .alert("Error", isPresented: Binding(get: { model.lastError != nil },
                                             set: { if !$0 { model.lastError = nil } })) {
            Button("OK") { model.lastError = nil }
        } message: {
            Text(model.lastError ?? "")
        }
    }

    // MARK: - Tab bar

    private var tabBar: some View {
        @Bindable var model = model
        return HStack(spacing: 0) {
            CoordinatorStatusView().padding(.horizontal, 12).frame(width: 160, alignment: .leading)
            Divider().frame(height: 28)

            ScrollView(.horizontal, showsIndicators: false) {
                ScrollViewReader { proxy in
                    HStack(spacing: 0) {
                        ForEach(model.tabOrder, id: \.self) { id in
                            if let agent = model.agents.first(where: { $0.id == id }) {
                                AgentTab(agent: agent,
                                         isSelected: model.selectedAgentID == agent.id,
                                         onSelect: { model.selectedAgentID = agent.id },
                                         onClose: { model.kill(agent.id) })
                                .id("tab-\(agent.id)")
                            }
                        }
                    }
                    .onChange(of: model.selectedAgentID) { _, new in
                        if let new { withAnimation { proxy.scrollTo("tab-\(new)", anchor: .center) } }
                    }
                }
            }

            Divider().frame(height: 28)
            Button { model.isPresentingNewAgent = true } label: {
                Label("New Agent", systemImage: "plus")
            }
            .buttonStyle(.borderless)
            .padding(.horizontal, 12)
            .help("New Agent (⌘N)")
        }
        .frame(height: 40)
        .background(.thinMaterial)
    }
}

// MARK: - One tab

struct AgentTab: View {
    let agent: Agent
    let isSelected: Bool
    let onSelect: () -> Void
    let onClose: () -> Void

    var body: some View {
        HStack(spacing: 2) {
            Button(action: onSelect) {
                HStack(spacing: 6) {
                    statusDot
                    VStack(alignment: .leading, spacing: 1) {
                        HStack(spacing: 4) {
                            Text(shortID(agent.id)).font(.system(.body, design: .monospaced)).fontWeight(.semibold)
                            StageBadge(stage: agent.stage)
                        }
                        Text(agent.task_title.isEmpty ? "(no task)" : agent.task_title)
                            .font(.caption2).foregroundStyle(.secondary)
                            .lineLimit(1).truncationMode(.tail)
                    }
                    .frame(maxWidth: 160, alignment: .leading)
                }
                .padding(.horizontal, 10).padding(.vertical, 6)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)

            Button(action: onClose) {
                Image(systemName: "xmark")
                    .font(.system(size: 9, weight: .bold))
                    .frame(width: 18, height: 18)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.borderless)
            .foregroundStyle(.secondary)
            .padding(.trailing, 6)
            .help("Kill agent")
        }
        .background(isSelected ? Color.white.opacity(0.12) : Color.clear)
        .clipShape(RoundedRectangle(cornerRadius: 6, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: 6, style: .continuous)
                .stroke(isSelected ? Color.white.opacity(0.25) : Color.clear, lineWidth: 1)
        )
        .contextMenu {
            Button("Kill Agent", role: .destructive) { onClose() }
        }
    }

    @ViewBuilder private var statusDot: some View {
        let color: Color = {
            if !agent.alive { return .gray }
            if agent.paused || agent.merge_paused == true || agent.conflict_paused_on != nil { return .yellow }
            return .green
        }()
        Circle().fill(color).frame(width: 7, height: 7)
    }
}

struct StageBadge: View {
    let stage: String
    var body: some View {
        Text(stage)
            .font(.caption2.weight(.medium))
            .padding(.horizontal, 6).padding(.vertical, 1)
            .background(stageColor(stage).opacity(0.2))
            .foregroundStyle(stageColor(stage))
            .clipShape(Capsule())
    }
}

/// Coordinator reachability indicator. HONEST about FAIL-OPEN: red means
/// "unreachable — writes fail OPEN", never "paused/closed".
struct CoordinatorStatusView: View {
    @Environment(AppModel.self) private var model
    var body: some View {
        HStack(spacing: 8) {
            Circle().fill(model.coordinatorReachable ? .green : .red).frame(width: 8, height: 8)
            VStack(alignment: .leading, spacing: 1) {
                Text(model.coordinatorReachable ? "Coordinator online" : "Coordinator unreachable")
                    .font(.caption.weight(.semibold))
                Text(model.coordinatorReachable ? model.coordinatorAddr : "writes fail OPEN — not closed")
                    .font(.caption2).foregroundStyle(model.coordinatorReachable ? Color.secondary : Color.orange)
            }
        }
    }
}
