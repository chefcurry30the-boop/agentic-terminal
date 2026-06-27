import SwiftUI

// Inspectors.swift — the three trailing-column inspector views driven by the
// coordinator's read-only endpoints: Leases (GET /leases), Bus (GET /bus), and
// Files (GET /file-history — the per-file time-travel timeline). All render
// from the AppModel's polled state.

struct LeasesInspector: View {
    @Environment(AppModel.self) private var model
    var body: some View {
        Table(model.leases) {
            TableColumn("Path") { Text($0.path).font(.system(.body, design: .monospaced)).lineLimit(1).truncationMode(.middle) }
            TableColumn("Holder") { Text(shortID($0.agent_id)).font(.system(.body, design: .monospaced)) }
            TableColumn("Last write") { Text(isZero($0.last_write) ? "—" : Self.fmt($0.last_write!)).foregroundStyle(.secondary) }
        }
        .overlay {
            if model.leases.isEmpty {
                ContentUnavailableView("No active leases", systemImage: "lock")
            }
        }
    }
    static func fmt(_ d: Date) -> String {
        let f = DateFormatter(); f.dateStyle = .none; f.timeStyle = .medium; return f.string(from: d)
    }
}

struct BusInspector: View {
    @Environment(AppModel.self) private var model
    var body: some View {
        List(model.busEvents.reversed()) { ev in
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Text(busTypeLabel(ev.type))
                    .font(.caption.weight(.semibold))
                    .padding(.horizontal, 6).padding(.vertical, 1)
                    .background(busTypeColor(ev.type).opacity(0.2))
                    .foregroundStyle(busTypeColor(ev.type))
                    .clipShape(Capsule())
                if let a = ev.agent_id { Text(shortID(a)).font(.caption2.monospaced()).foregroundStyle(.secondary) }
                if let p = ev.path { Text(p).font(.caption2.monospaced()).lineLimit(1).truncationMode(.middle) }
                if let h = ev.holder { Text("held by \(shortID(h))").font(.caption2).foregroundStyle(.secondary) }
                if let d = ev.detail { Text(d).font(.caption2).foregroundStyle(.secondary).lineLimit(1) }
                Spacer()
                Text(Self.fmt(ev.ts)).font(.caption2).foregroundStyle(.tertiary)
            }
        }
        .overlay {
            if model.busEvents.isEmpty {
                ContentUnavailableView("No bus events", systemImage: "antenna.radiowaves.left.and.right")
            }
        }
    }
    static func fmt(_ ts: Int64) -> String {
        let d = Date(timeIntervalSince1970: TimeInterval(ts) / 1_000_000_000)
        let f = DateFormatter(); f.dateStyle = .none; f.timeStyle = .medium; return f.string(from: d)
    }
}

/// A standalone Bus window (opened from Window → Bus). Shares the AppModel.
struct BusWindowView: View {
    @Environment(AppModel.self) private var model
    var body: some View {
        BusInspector().frame(minWidth: 520, minHeight: 320)
    }
}

struct FileHistoryInspector: View {
    @Environment(AppModel.self) private var model
    var body: some View {
        @Bindable var model = model
        VStack(alignment: .leading, spacing: 0) {
            HStack {
                TextField("path (repo-relative)", text: $model.fileHistoryPath)
                    .textFieldStyle(.roundedBorder).onSubmit { model.loadFileHistory() }
                Button("Load") { model.loadFileHistory() }
            }
            .padding(12)
            Divider()
            if let fh = model.fileHistory {
                List {
                    Section("Snapshots — per agent checkpoint") {
                        if fh.snapshots.isEmpty {
                            Text("no checkpoints").foregroundStyle(.secondary)
                        }
                        ForEach(fh.snapshots) { s in
                            HStack {
                                Image(systemName: s.present ? "checkmark.circle.fill" : "xmark.circle")
                                    .foregroundStyle(s.present ? .green : .red)
                                Text(shortID(s.agent_id)).font(.caption.monospaced())
                                if s.present, let b = s.blob_sha {
                                    Text(shortSHA(b)).font(.caption2.monospaced()).foregroundStyle(.secondary)
                                }
                                Spacer()
                                Text(shortSHA(s.checkpoint)).font(.caption2.monospaced()).foregroundStyle(.tertiary)
                            }
                        }
                    }
                    Section("Timeline — bus events on this path") {
                        if fh.events.isEmpty {
                            Text("no events").foregroundStyle(.secondary)
                        }
                        ForEach(fh.events) { ev in
                            HStack {
                                Text(ev.type).font(.caption.weight(.semibold))
                                if let a = ev.agent_id { Text(shortID(a)).font(.caption2.monospaced()).foregroundStyle(.secondary) }
                                if let h = ev.holder { Text("held by \(shortID(h))").font(.caption2).foregroundStyle(.secondary) }
                                if let d = ev.detail { Text(d).font(.caption2).foregroundStyle(.secondary) }
                            }
                        }
                    }
                }
            } else {
                ContentUnavailableView("No file timeline", systemImage: "clock.arrow.circlepath",
                    description: Text("Enter a repo-relative path and Load to see per-agent checkpoint snapshots + bus events."))
            }
        }
    }
}

// MARK: - bus event styling

func busTypeColor(_ t: String) -> Color {
    switch t {
    case "CLAIM", "REFRESH": return .blue
    case "RELEASE":          return .gray
    case "BLOCKED":          return .orange
    case "WARN":             return .yellow
    case "MERGE":            return .green
    case "MERGE_CONFLICT":   return .red
    case "PAUSED":           return .orange
    case "RESUMED":          return .teal
    case "STAGE":            return .indigo
    case "CHECKPOINT":       return .purple
    case "REAPED", "SESSION_END": return .red
    case "SESSION_START":    return .green
    default:                 return .secondary
    }
}

func busTypeLabel(_ t: String) -> String {
    switch t {
    case "MERGE_CONFLICT": return "CONFLICT"
    case "SESSION_START":  return "START"
    case "SESSION_END":    return "END"
    default:               return t
    }
}