# Makefile — build + run the native macOS app (SwiftUI + SwiftTerm) and the Go
# coordinator/CLI. No Xcode required; only Command Line Tools + `swift` (for the
# app) and `go` (for the coordinator/CLI).
#
#   make build   # build the Go CLI + the Swift app + bundle into Agentic.app
#   make run     # build, then `./agentic` (ensures coordinator + launches the app)
#   make test    # go test -race ./...
#   make clean

GO ?= go
ROOT := $(abspath $(dir $(lastword $(MAKEFILE_LIST))))
APP_DIR := $(ROOT)/app

.PHONY: build-go build-swift bundle build run test clean

build-go:
	cd $(ROOT) && $(GO) build -o agentic ./cmd/agentic

build-swift:
	cd $(APP_DIR) && swift build -c release

# Bundle the Swift binary + the Go CLI into app/build/Agentic.app.
bundle: build-go build-swift
	sh $(APP_DIR)/bundle.sh $(ROOT)

build: bundle

run: build
	cd $(ROOT) && ./agentic

test:
	cd $(ROOT) && $(GO) test -race ./...

clean:
	rm -rf $(APP_DIR)/build $(APP_DIR)/.build $(ROOT)/agentic