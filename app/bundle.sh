#!/bin/sh
# bundle.sh — wrap the SwiftPM-built Agentic binary into a real .app bundle so
# `open -a Agentic.app --args …` launches it as a desktop app (menubar, dock,
# proper activation). No Xcode required — just Command Line Tools + swift build.
#
# Layout produced:
#   app/build/Agentic.app/
#     Contents/
#       Info.plist                 (from app/Info.plist)
#       MacOS/Agentic              (swift build -c release output)
#       Resources/bin/agentic      (the Go CLI, for in-app `wire-adapter`/`stop`)
#
# App Sandbox is OFF for v1: the app spawns a PATH-resolved `claude` in a PTY and
# talks to a loopback coordinator — both infeasible under a hardened sandbox
# without entitlement engineering. Ship unsigned/developer-local; notarization
# + a sandbox-on path is a follow-up (see README).
#
# Usage: ./app/bundle.sh [repo-root]   (defaults to the parent of app/)
set -eu

APP_DIR="$(cd "$(dirname "$0")" && pwd)"
ROOT="${1:-$(cd "$APP_DIR/.." && pwd)}"
BUNDLE="$APP_DIR/build/Agentic.app"
BIN="$APP_DIR/.build/release/Agentic"
GO_BIN="$ROOT/agentic"

if [ ! -x "$BIN" ]; then
    echo "bundle.sh: $BIN not found — run 'swift build -c release' in app/ first" >&2
    exit 1
fi
if [ ! -x "$GO_BIN" ]; then
    echo "bundle.sh: $GO_BIN not found — run 'make build-go' first (needed for in-app wire-adapter/stop)" >&2
    exit 1
fi

rm -rf "$BUNDLE"
mkdir -p "$BUNDLE/Contents/MacOS" "$BUNDLE/Contents/Resources/bin"
cp "$BIN"  "$BUNDLE/Contents/MacOS/Agentic"
cp "$GO_BIN" "$BUNDLE/Contents/Resources/bin/agentic"
chmod +x "$BUNDLE/Contents/MacOS/Agentic" "$BUNDLE/Contents/Resources/bin/agentic"
cp "$APP_DIR/Info.plist" "$BUNDLE/Contents/Info.plist"

echo "bundled: $BUNDLE"