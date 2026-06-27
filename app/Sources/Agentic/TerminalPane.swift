import SwiftUI
import AppKit
import SwiftTerm

// TerminalPane.swift — the native terminal that hosts a claude session. Each
// agent gets one TerminalPaneController that owns a long-lived
// LocalProcessTerminalView (AppKit NSView + a Unix PTY). The controller is kept
// in AppModel.terminals[id] so switching the sidebar selection re-parents the
// view without killing the PTY. The SwiftUI NSViewRepresentable is a thin
// container that returns the controller's view — it never creates a new
// terminal on re-render.
//
// startProcess is gated behind a real (non-zero) frame: SwiftTerm sizes the PTY
// from the view's cell dimensions, so launching before layout yields a 0×0
// winsize and claude renders nothing. A one-shot KVO observer on bounds fires
// startIfReady once the view is laid out in the window.
//
// Auto-restart: if claude exits unexpectedly mid-task, the controller restarts
// it in the same worktree (with backoff) so the tab stays alive and work can
// continue. A UI overlay shows the last exit code and lets the user disable
// auto-restart or restart manually.

/// Owns the PTY lifecycle for one agent. Created once per session; outlives
/// SwiftUI view recycling.
final class TerminalPaneController: NSObject, LocalProcessTerminalViewDelegate {
    let agentID: String
    private let worktree: String
    private let env: [String]            // ["KEY=VALUE", ...] for SwiftTerm
    private let bypassPermissions: Bool
    private let onExit: (Int32, String) -> Void
    let view: LocalProcessTerminalView
    private(set) var hasStarted = false
    var autoRestart = true

    /// Last exit diagnostics surfaced in the UI overlay.
    private(set) var lastExitCode: Int32?
    private(set) var lastExitHint: String = ""

    /// Backoff state for auto-restart so a crash-loop doesn't spin forever.
    private var restartAttempts = 0
    private var lastRestartAttempt: Date?
    private var restartTimer: Timer?

    init(agentID: String, worktree: String, env: [String], bypassPermissions: Bool = false, onExit: @escaping (Int32, String) -> Void) {
        self.agentID = agentID
        self.worktree = worktree
        self.env = env
        self.bypassPermissions = bypassPermissions
        self.onExit = onExit
        self.view = LocalProcessTerminalView(frame: .zero)
        super.init()
        view.processDelegate = self
        // A dark, high-contrast terminal surface. TerminalView exposes
        // nativeBackgroundColor/nativeForegroundColor (NSColor); setting them
        // reflects into the underlying terminal's colors.
        let bg = NSColor(srgbRed: 0.06, green: 0.07, blue: 0.09, alpha: 1)
        view.nativeBackgroundColor = bg
        view.nativeForegroundColor = NSColor(srgbRed: 0.93, green: 0.93, blue: 0.93, alpha: 1)
    }

    /// Launch claude in the PTY once the view has a real frame. Idempotent.
    /// Spawns via the user's login shell (`/bin/zsh -il -c 'exec claude'`)
    /// instead of a bare `claude` executable — an app launched with `open` does
    /// NOT inherit the user's shell PATH, so `claude` installed in
    /// ~/.local/bin or via a shell shim would otherwise fail to resolve.
    func startIfReady() {
        guard !hasStarted,
              view.frame.width > 0, view.frame.height > 0,
              view.bounds.width > 0, view.bounds.height > 0 else { return }
        hasStarted = true
        // Spawn claude through the user's login shell to inherit PATH, and add
        // a parent-death watchdog. The background subshell monitors the Agentic
        // app (its PPID). If the app crashes/quits, the watchdog sends SIGTERM to
        // the shell's PID, which after `exec claude` is claude's PID, so orphaned
        // claudes don't keep burning tokens in the background.
        var claudeArgs = ["claude"]
        if bypassPermissions { claudeArgs.append("--dangerously-skip-permissions") }
        let execLine = claudeArgs.joined(separator: " ")
        let script = """
            (P=$PPID; while kill -0 $P 2>/dev/null; do sleep 1; done; kill -TERM $$ 2>/dev/null) & disown
            exec \(execLine)
            """
        view.startProcess(
            executable: "/bin/zsh",
            args: ["-il", "-c", script],
            environment: env,            // carries PATH/HOME/TERM + AGENTIC_*
            execName: "claude",          // argv[0] for the PTY
            currentDirectory: worktree
        )
    }

    /// Manually restart claude in the same worktree (e.g. after the user
    /// stopped auto-restart). Resets backoff.
    func restart() {
        autoRestart = true
        restartAttempts = 0
        lastExitCode = nil
        lastExitHint = ""
        hasStarted = false
        startIfReady()
    }

    /// Kill the PTY child (operator Kill or app shutdown).
    func terminate() {
        restartTimer?.invalidate()
        restartTimer = nil
        view.terminate()
    }

    private func scheduleRestart(hint: String) {
        guard autoRestart else { return }
        // Crash-loop guard: count attempts within a 60-second window. After 3
        // fast crashes, give up and let the user investigate.
        let now = Date()
        if let last = lastRestartAttempt, now.timeIntervalSince(last) < 60 {
            restartAttempts += 1
        } else {
            restartAttempts = 1
        }
        lastRestartAttempt = now
        guard restartAttempts <= 3 else {
            lastExitHint = hint + " — auto-restart stopped after 3 fast crashes"
            onExit(lastExitCode ?? -1, lastExitHint)
            return
        }
        let delay = min(2.0 * Double(restartAttempts), 5.0)
        restartTimer = Timer.scheduledTimer(withTimeInterval: delay, repeats: false) { [weak self] _ in
            self?.hasStarted = false
            self?.startIfReady()
        }
    }

    // MARK: LocalProcessTerminalViewDelegate

    func sizeChanged(source: LocalProcessTerminalView, newCols: Int, newRows: Int) {
        // SwiftTerm already forwards the new winsize to the PTY child here.
    }
    func setTerminalTitle(source: LocalProcessTerminalView, title: String) {}
    func hostCurrentDirectoryUpdate(source: TerminalView, directory: String?) {}
    func processTerminated(source: TerminalView, exitCode: Int32?) {
        // SwiftTerm may fire this from its PTY read loop (off the main thread).
        // Hop to main so callbacks touch AppModel (MainActor-isolated) safely.
        let code = exitCode ?? -1
        lastExitCode = code
        let hint: String
        if code == 127 {
            hint = "claude not found in PATH (agentic-terminal spawns via zsh -il to inherit your shell PATH; check `which claude` from a login shell)"
        } else if code != 0 {
            hint = "claude exited with code \(code)"
        } else {
            hint = "claude finished"
        }
        lastExitHint = hint
        DispatchQueue.main.async { self.onExit(code, hint) }
        // Notify once, then auto-restart so work isn't lost on a crash.
        scheduleRestart(hint: hint)
    }
}

/// SwiftUI wrapper around the controller's LocalProcessTerminalView. Returns
/// the controller's existing view (re-parented), so selection swaps don't
/// recreate terminals.
struct TerminalPaneView: NSViewRepresentable {
    let controller: TerminalPaneController

    func makeNSView(context: Context) -> LocalProcessTerminalView {
        let v = controller.view
        // Fire startProcess once the AppKit view actually has a frame. We use
        // both KVO and a short timer fallback because SwiftUI re-parenting can
        // set bounds without our KVO firing (e.g. view already had non-zero
        // bounds from a previous parent). The timer runs on the main thread
        // and is invalidated once the PTY starts.
        context.coordinator.startObserving(view: v, controller: controller)
        return v
    }

    func updateNSView(_ nsView: LocalProcessTerminalView, context: Context) {
        controller.startIfReady() // idempotent; covers re-parent after layout
    }

    func makeCoordinator() -> Coordinator { Coordinator() }

    final class Coordinator {
        private var boundsObserver: NSKeyValueObservation?
        private var frameObserver: NSKeyValueObservation?
        private var timer: Timer?

        func startObserving(view: NSView, controller: TerminalPaneController) {
            let tryStart = { [weak controller] in
                DispatchQueue.main.async { controller?.startIfReady() }
            }
            boundsObserver = view.observe(\.bounds, options: [.new]) { v, _ in
                guard v.bounds.width > 0, v.bounds.height > 0 else { return }
                tryStart()
                self.clearObservers()
            }
            frameObserver = view.observe(\.frame, options: [.new]) { v, _ in
                guard v.frame.width > 0, v.frame.height > 0 else { return }
                tryStart()
                self.clearObservers()
            }
            // Fallback: keep trying for up to 2 seconds (20 × 100 ms). This
            // catches the case where the view already had non-zero bounds before
            // we started observing, or where KVO is coalesced weirdly.
            timer = Timer.scheduledTimer(withTimeInterval: 0.1, repeats: true) { [weak controller, weak self] _ in
                guard let controller else { self?.invalidate(); return }
                guard !controller.hasStarted else { self?.invalidate(); return }
                if controller.view.frame.width > 0 {
                    tryStart()
                }
            }
            // Bound the fallback lifetime so it doesn't spin forever.
            Timer.scheduledTimer(withTimeInterval: 2.0, repeats: false) { [weak self] _ in
                self?.invalidate()
            }
        }

        func clearObservers() {
            boundsObserver?.invalidate(); boundsObserver = nil
            frameObserver?.invalidate(); frameObserver = nil
        }
        func invalidate() {
            clearObservers()
            timer?.invalidate(); timer = nil
        }
    }
}