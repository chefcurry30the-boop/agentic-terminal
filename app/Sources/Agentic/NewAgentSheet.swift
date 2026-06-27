import SwiftUI

// NewAgentSheet.swift — the ⌘N sheet: pick a vendor (claude only for v1) and
// enter a task title. Start kicks off AppModel.startAgent, which registers the
// session, wires the adapter, and creates the terminal controller. The sheet
// dismisses on success and surfaces an error on failure.

struct NewAgentSheet: View {
    @Environment(AppModel.self) private var model
    @Environment(\.dismiss) private var dismiss
    @State private var vendor = "claude"
    @State private var task = ""
    @State private var bypassPermissions = false
    @State private var starting = false
    @State private var localError: String?

    private let vendors = ["claude"] // other adapters deferred (M6)

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text("New Agent").font(.title2.bold())
            VStack(alignment: .leading, spacing: 8) {
                LabeledContent("Vendor") {
                    Picker("", selection: $vendor) {
                        ForEach(vendors, id: \.self) { Text($0).tag($0) }
                    }
                    .labelsHidden().frame(width: 160)
                }
                VStack(alignment: .leading, spacing: 4) {
                    Text("Task").font(.caption).foregroundStyle(.secondary)
                    TextField("build a hello-world Go HTTP server", text: $task, axis: .vertical)
                        .lineLimit(2...4)
                        .textFieldStyle(.roundedBorder)
                        .onSubmit { start() }
                }
                Toggle(isOn: $bypassPermissions) {
                    Text("Bypass Claude permissions (\"dangerously-skip-permissions\")")
                        .font(.caption)
                }
            }
            if let localError {
                Text(localError).foregroundStyle(.red).font(.caption)
            }
            HStack {
                Spacer()
                Button("Cancel") { dismiss() }.keyboardShortcut(.cancelAction)
                Button(starting ? "Starting…" : "Start") { start() }
                    .keyboardShortcut(.defaultAction)
                    .disabled(task.trimmingCharacters(in: .whitespaces).isEmpty || starting)
            }
        }
        .padding(20)
        .frame(width: 480)
    }

    private func start() {
        let v = vendor; let t = task.trimmingCharacters(in: .whitespaces)
        guard !t.isEmpty else { return }
        let bp = bypassPermissions
        starting = true; localError = nil
        Task {
            do {
                try await model.startAgent(vendor: v, task: t, bypassPermissions: bp)
                dismiss()
            } catch {
                localError = error.localizedDescription
            }
            starting = false
        }
    }
}