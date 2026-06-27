import SwiftUI
import AppKit

// App.swift — the @main entry point. Reads --addr/--bin from the launcher,
// bootstraps polling, and presents the Fleet window with a menu bar (New Agent,
// Pause/Resume/Merge/Kill, Stop Coordinator, Quit). The AppModel is owned here
// and injected into the view hierarchy via .environment.

@main
struct AgenticApp: App {
    @State private var model: AppModel
    @State private var didBootstrap = false
    @NSApplicationDelegateAdaptor(AppDelegate.self) private var appDelegate

    init() {
        let args = LaunchArgs.parse(CommandLine.arguments)
        _model = State(initialValue: AppModel(addr: args.addr, bin: args.bin))
    }

    var body: some Scene {
        WindowGroup("Agentic") {
            FleetView()
                .environment(model)
                .task {
                    guard !didBootstrap else { return }
                    didBootstrap = true
                    model.bootstrap()
                }
                .onAppear {
                    // Best-effort cleanup on quit: terminate every PTY + end
                    // every session so claude children aren't orphaned and the
                    // coordinator isn't left with stale live agents.
                    appDelegate.onTerminate = { [model] in model.shutdown() }
                }
                .frame(minWidth: 900, minHeight: 600)
        }
        .commands { appCommands }

        // A second window for the Bus inspector (live event tail), opened from
        // the menu. Kept minimal: shares the same AppModel.
        WindowGroup("Bus", id: "bus") {
            BusWindowView().environment(model)
        }
    }

    @CommandsBuilder
    private var appCommands: some Commands {
        // File > New Agent (Cmd-N).
        CommandGroup(replacing: .newItem) {
            Button("New Agent…") { model.isPresentingNewAgent = true }
                .keyboardShortcut("n", modifiers: .command)
        }
        // Agent > operator controls (Cmd-Shift P/R/M, Cmd-Delete for Kill).
        CommandGroup(after: .toolbar) {
            Button("Pause") { if let id = model.selectedAgentID { model.pause(id) } }
                .keyboardShortcut("p", modifiers: [.command, .shift])
            Button("Resume") { if let id = model.selectedAgentID { model.resume(id) } }
                .keyboardShortcut("r", modifiers: [.command, .shift])
            Button("Merge into Trunk") { if let id = model.selectedAgentID { model.merge(id) } }
                .keyboardShortcut("m", modifiers: [.command, .shift])
            Button("Pause All") { model.pauseAll() }
            Button("Resume All") { model.resumeAll() }
            Divider()
            Button("Kill Agent…") { if let id = model.selectedAgentID { model.kill(id) } }
                .keyboardShortcut(.delete, modifiers: .command)
        }
        // File > Stop Coordinator (shells `agentic stop` via the bundled/known bin).
        CommandGroup(replacing: .windowSize) {
            Button("Stop Coordinator") { stopCoordinator() }
        }
    }

    private func stopCoordinator() {
        guard let bin = model.binPath ?? BundleLocator.bundledBinary() else { return }
        let p = Process()
        p.executableURL = URL(fileURLWithPath: bin)
        p.arguments = ["stop", "--addr", model.coordinatorAddr]
        try? p.run()
    }
}

/// Bridges SwiftUI to NSApplication lifecycle. The sole purpose is to call
/// `AppModel.shutdown()` on `applicationWillTerminate` so PTY children are
/// SIGHUP'd and sessions ended on quit instead of being orphaned.
final class AppDelegate: NSObject, NSApplicationDelegate {
    var onTerminate: (() -> Void)?
    func applicationWillTerminate(_ notification: Notification) {
        onTerminate?()
    }
}