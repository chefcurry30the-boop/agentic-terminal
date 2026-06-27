package main

import (
	"testing"

	"github.com/buildwright/agentic-terminal/internal/coordinator"
)

// TestIsLoopback guards the loopback-only bind: the coordinator must refuse
// all-interfaces binds (empty host) and non-loopback hosts. The logic lives in
// the coordinator package (injected into Run); this test pins the public name.
func TestIsLoopback(t *testing.T) {
	good := []string{"127.0.0.1:7777", "localhost:7777", "[::1]:7777"}
	for _, a := range good {
		if !coordinator.IsLoopback(a) {
			t.Errorf("IsLoopback(%q) = false, want true", a)
		}
	}
	bad := []string{":7777", "0.0.0.0:7777", "192.168.1.5:7777"}
	for _, a := range bad {
		if coordinator.IsLoopback(a) {
			t.Errorf("IsLoopback(%q) = true, want false", a)
		}
	}
}
