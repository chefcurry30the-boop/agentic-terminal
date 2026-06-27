import Foundation

// CoordinatorClient.swift — async HTTP client for the loopback coordinator. All
// routes the native app needs (health, session/start, agents, leases, bus,
// file-history, pause/resume, merge*, session/end). URLSession.shared is
// thread-safe; the only mutable state is the immutable base URL, so a plain
// final class suffices (no actor isolation needed). Timeouts are short — this
// is a loopback control channel.

final class CoordinatorClient {
    let baseURL: String // "http://127.0.0.1:7777"
    private let session: URLSession

    init(addr: String) {
        self.baseURL = "http://" + addr
        let cfg = URLSessionConfiguration.ephemeral
        cfg.timeoutIntervalForRequest = 4
        cfg.timeoutIntervalForResource = 8
        cfg.waitsForConnectivity = false
        self.session = URLSession(configuration: cfg)
    }

    // MARK: - GETs

    /// `GET /healthz` → true iff 200 {"ok":true}. Used for reachability + the
    /// FAIL-OPEN honesty indicator.
    func health() async -> Bool {
        guard let url = URL(string: baseURL + "/healthz") else { return false }
        do {
            let (_, resp) = try await session.data(from: url)
            return (resp as? HTTPURLResponse)?.statusCode == 200
        } catch {
            return false
        }
    }

    func listAgents() async throws -> AgentsResponse {
        try await get("/agents")
    }

    func listLeases() async throws -> LeasesResponse {
        try await get("/leases")
    }

    func listBus() async throws -> BusResponse {
        try await get("/bus")
    }

    func fileHistory(path: String) async throws -> FileHistoryResponse {
        let q = path.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) ?? path
        return try await get("/file-history?path=\(q)")
    }

    func mergeStatus(agentID: String) async throws -> MergeResult {
        try await get("/merge?agent_id=\(agentID)")
    }

    // MARK: - session

    func startSession(vendor: String, nativeSessionID: String, taskTitle: String) async throws -> SessionStartResponse {
        let body: [String: String] = [
            "vendor": vendor,
            "native_session_id": nativeSessionID,
            "task_title": taskTitle,
        ]
        return try await postJSON("/session/start", body: body)
    }

    func endSession(agentID: String) async {
        let body = ["agent_id": agentID]
        _ = try? await postJSONRaw("/session/end", body: body)
    }

    // MARK: - operator controls

    func pause(_ id: String) async throws { _ = try await postEmpty("/agent/\(id)/pause") }
    func resume(_ id: String) async throws { _ = try await postEmpty("/agent/\(id)/resume") }
    func pauseAll() async throws { _ = try await postEmpty("/pause-all") }
    func resumeAll() async throws { _ = try await postEmpty("/resume-all") }

    func merge(_ id: String) async throws -> MergeResult {
        try await postJSON("/merge", body: ["agent_id": id])
    }
    func mergeContinue(_ id: String) async throws -> MergeResult {
        try await postJSON("/merge/continue", body: ["agent_id": id])
    }
    func mergeAbort(_ id: String) async throws {
        _ = try await postJSONRaw("/merge/abort", body: ["agent_id": id])
    }

    // MARK: - plumbing

    private func get<T: Decodable>(_ path: String) async throws -> T {
        guard let url = URL(string: baseURL + path) else { throw URLError(.badURL) }
        let (data, resp) = try await session.data(from: url)
        try checkStatus(resp, data: data)
        return try JSON.decoder.decode(T.self, from: data)
    }

    @discardableResult
    private func postEmpty(_ path: String) async throws -> Data {
        guard let url = URL(string: baseURL + path) else { throw URLError(.badURL) }
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        let (data, resp) = try await session.data(for: req)
        try checkStatus(resp, data: data)
        return data
    }

    private func postJSON<T: Decodable>(_ path: String, body: [String: String]) async throws -> T {
        let data = try await postJSONRaw(path, body: body)
        return try JSON.decoder.decode(T.self, from: data)
    }

    private func postJSONRaw(_ path: String, body: [String: String]) async throws -> Data {
        guard let url = URL(string: baseURL + path) else { throw URLError(.badURL) }
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSON.encoder.encode(body)
        let (data, resp) = try await session.data(for: req)
        try checkStatus(resp, data: data)
        return data
    }

    private func checkStatus(_ resp: URLResponse, data: Data) throws {
        guard let http = resp as? HTTPURLResponse else {
            throw URLError(.badServerResponse)
        }
        if !(200..<300).contains(http.statusCode) {
            let message = (try? JSON.decoder.decode(CoordinatorError.self, from: data))?.error
            throw CoordinatorError(message: message ?? "HTTP \(http.statusCode)")
        }
    }
}