import Foundation
import AppKit
import SwiftUI

// Util.swift — small helpers: short agent ids, stage colors, and resolving the
// bundled `agentic` binary (copied into the .app by bundle.sh so the app can
// shell out for adapter wiring even when launched from Finder without --bin).

/// First 8 chars of an agent id ("agent_xxxx…") for compact display.
func shortID(_ id: String) -> String {
    String(id.prefix(8))
}

/// Terminal SHA prefix (12 chars) for snapshots / merge commits.
func shortSHA(_ s: String) -> String {
    String(s.prefix(12))
}

/// Stage → color for badges + dots.
func stageColor(_ s: String) -> Color {
    switch Stage.from(s) {
    case .explore: return .blue
    case .plan:    return .indigo
    case .edit:    return .teal
    case .test:    return .orange
    case .blocked: return .red
    case .done:    return .green
    }
}

enum BundleLocator {
    /// Path to the `agentic` CLI copied into the app bundle's Resources/bin by
    /// bundle.sh, or nil if absent (the app was launched without a launcher and
    /// the binary wasn't bundled).
    static func bundledBinary() -> String? {
        Bundle.main.url(forResource: "agentic", withExtension: nil, subdirectory: "bin")?.path
    }
}