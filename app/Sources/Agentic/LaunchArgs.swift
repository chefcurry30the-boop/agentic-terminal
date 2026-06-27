import Foundation

// LaunchArgs.swift — parses the --addr / --bin tokens `agentic` forwards to the
// app via `open -a Agentic.app --args --addr <addr> --bin <self>`. Mirrors the
// Go extractAddrFlag pattern: flags may appear in any position. Defaults to
// 127.0.0.1:7777 and a bundled-binary fallback when launched without a launcher
// (e.g. from Finder).

struct LaunchArgs {
    var addr: String
    var bin: String?

    static let defaultAddr = "127.0.0.1:7777"

    static func parse(_ args: [String]) -> LaunchArgs {
        var addr = defaultAddr
        var bin: String? = nil
        var i = 0
        while i < args.count {
            let a = args[i]
            if a == "--addr", i + 1 < args.count {
                addr = args[i + 1]; i += 2; continue
            }
            if a.hasPrefix("--addr=") {
                addr = String(a.dropFirst("--addr=".count)); i += 1; continue
            }
            if a == "--bin", i + 1 < args.count {
                bin = args[i + 1]; i += 2; continue
            }
            if a.hasPrefix("--bin=") {
                bin = String(a.dropFirst("--bin=".count)); i += 1; continue
            }
            i += 1
        }
        return LaunchArgs(addr: addr, bin: bin)
    }
}