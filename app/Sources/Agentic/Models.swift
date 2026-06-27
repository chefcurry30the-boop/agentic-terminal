import Foundation

// Models.swift — Codable mirrors of the Go coordinator's HTTP API. JSON keys
// match the Go struct tags exactly (see internal/coordinator/agents.go,
// lease.go, ops.go, git/history.go, bus.go). Decoding uses a shared decoder
// with .iso8601 dates (Go emits RFC3339).

/// `GET /agents` → {agents, protected}
struct AgentsResponse: Codable {
    var agents: [Agent]
    var protected: [String]
}

/// One fleet agent. The Go `Agent` struct (agents.go:13). Optional fields use
/// nullable decoding so a degraded coordinator response still parses.
struct Agent: Codable, Identifiable, Hashable {
    var id: String
    var vendor: String
    var task_title: String
    var stage: String
    var worktree: String?
    var branch: String?
    var started_at: Date?
    var last_heartbeat: Date?
    var alive: Bool
    var paused: Bool
    var conflict_paused_on: String?
    var merge_paused: Bool?
    var cost_usd: Double?
}

/// Stage values emitted by the coordinator's stage FSM (explore/plan/edit/test/
/// blocked/done). Kept as a raw String so unknown future stages decode without
/// failing the whole fleet list.
enum Stage: String, CaseIterable, Codable {
    case explore, plan, edit, test, blocked, done
    static func from(_ s: String) -> Stage { Stage(rawValue: s) ?? .explore }
}

/// `GET /leases` → {leases, waiters}
struct LeasesResponse: Codable {
    var leases: [Lease]
    /// path → agent ids waiting on it
    var waiters: [String: [String]]
}

struct Lease: Codable, Identifiable, Hashable {
    var path: String
    var agent_id: String
    var claimed_at: Date?
    var expires_at: Date?
    var last_write: Date?
    var id: String { path }
}

/// `POST /session/start` response (sessionStartResp in cmd/agentic/main.go:307).
struct SessionStartResponse: Codable {
    var agent_id: String
    var worktree: String
    var branch: String
    var mcp_endpoint: String
    var scratchpad_path: String
}

/// `POST /merge` / `GET /merge` → git.MergeResult (git/merge.go:40).
struct MergeResult: Codable {
    var agent_id: String
    var branch: String?
    var trunk: String?
    var staging_worktree: String?
    var staging_branch: String?
    var merge_commit: String?
    var conflict: Bool
    var conflicts: [String]?
    var done: Bool
}

/// `GET /file-history` → FileHistory (ops.go:439).
struct FileHistoryResponse: Codable {
    var path: String
    var snapshots: [FileSnapshot]
    var events: [BusEvent]
}

struct FileSnapshot: Codable, Identifiable, Hashable {
    var agent_id: String
    var checkpoint: String
    var present: Bool
    var blob_sha: String?
    var id: String { agent_id + ":" + checkpoint }
}

/// `GET /bus` → {events}. BusEvent is bus.go:34.
struct BusResponse: Codable {
    var events: [BusEvent]
}

struct BusEvent: Codable, Identifiable, Hashable {
    var ts: Int64
    var type: String
    var agent_id: String?
    var vendor: String?
    var path: String?
    var holder: String?
    var released: Int?
    var detail: String?
    /// Stable id for SwiftUI lists (ts + type + agent + path).
    var id: String { "\(ts)-\(type)-\(agent_id ?? "")-\(path ?? "")" }
}

/// Generic coordinator error envelope: {"error": "..."}. Also thrown directly
/// by the client for non-JSON HTTP failures, so callers get a readable message.
/// The Codable init is synthesized from `error` (decodes {"error":"..."}); the
/// `init(message:)` convenience is for direct construction.
struct CoordinatorError: Codable, LocalizedError {
    var error: String
    init(message: String) { self.error = message }
    var errorDescription: String? { error }
}

/// Shared decoder. Go emits `time.Time` as RFC3339Nano via `time.Now()` (e.g.
/// "2026-06-27T12:21:03.284132+05:30") — with fractional seconds — and the zero
/// time as "0001-01-01T00:00:00Z" (no fraction). The default `.iso8601`
/// strategy uses `.withInternetDateTime` only and REJECTS fractional seconds,
/// which would silently fail every `/agents`+`/leases` decode (they're wrapped
/// in `try?`, so the failure surfaces as an empty fleet + a false "unreachable"
/// dot). The custom strategy below accepts both forms. isZero() lets callers
/// treat the Go zero time as "no value" (see Inspectors.swift).
enum JSON {
    static let decoder: JSONDecoder = {
        let d = JSONDecoder()
        d.dateDecodingStrategy = .custom { decoder in
            let c = try decoder.singleValueContainer()
            let s = try c.decode(String.self)
            let frac = ISO8601DateFormatter()
            frac.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
            if let date = frac.date(from: s) { return date }
            let plain = ISO8601DateFormatter() // .withInternetDateTime only
            if let date = plain.date(from: s) { return date }
            throw DecodingError.dataCorruptedError(in: c, debugDescription: "bad date \(s)")
        }
        return d
    }()
    static let encoder: JSONEncoder = {
        let e = JSONEncoder()
        e.dateEncodingStrategy = .iso8601
        return e
    }()
}

/// True for the Go zero `time.Time` (0001-01-01) so callers render "—" instead
/// of a year-1 timestamp. Apply to optional Date fields that may be unset.
func isZero(_ d: Date?) -> Bool {
    d.map { $0 < Date(timeIntervalSince1970: 0) } ?? true
}