// swift-tools-version:5.9
//
// Agentic — native macOS frontend for the agentic-terminal coordinator.
//
// This is a Swift Package Manager executable (no Xcode required, only Command
// Line Tools). `swift build -c release` produces the Agentic binary; the
// bundle.sh script wraps it into Agentic.app with an Info.plist + the bundled
// `agentic` CLI so `open -a Agentic.app` launches a real desktop app.
//
// Min macOS 14: NavigationSplitView + the @Observable macro are stable here.
// App Sandbox is OFF for v1 (a PTY-spawned, PATH-resolved claude + loopback
// sockets aren't feasible sandboxed) — see bundle.sh / README.

import PackageDescription

let package = Package(
    name: "Agentic",
    platforms: [.macOS(.v14)],
    dependencies: [
        // SwiftTerm: native AppKit terminal emulator with a built-in local PTY
        // (LocalProcessTerminalView). Wrapped in SwiftUI via NSViewRepresentable.
        .package(url: "https://github.com/migueldeicaza/SwiftTerm.git", from: "1.13.0"),
    ],
    targets: [
        .executableTarget(
            name: "Agentic",
            dependencies: [
                .product(name: "SwiftTerm", package: "SwiftTerm"),
            ],
            path: "Sources/Agentic"
        ),
    ]
)