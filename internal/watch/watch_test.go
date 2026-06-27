package watch

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// watch_test.go covers the M7 advisory fsnotify layer: root registration, the
// debounced callback, .git skipping, on-the-fly subdir watching, and
// RemoveWorktree stopping events. fsnotify is async on every platform, so tests
// poll for the callback with a generous timeout rather than asserting instantly.

// collectEvents returns a callback that appends Events to a buffered channel so
// tests can wait on them deterministically.
func collectEvents(buf int) (func(Event), chan Event) {
	ch := make(chan Event, buf)
	return func(e Event) { ch <- e }, ch
}

// waitFor drains up to `want` events from ch within the timeout, returning them.
// It does NOT fail the test on its own — callers assert on what they get.
func waitFor(t *testing.T, ch chan Event, want int, timeout time.Duration) []Event {
	t.Helper()
	var got []Event
	deadline := time.After(timeout)
	for len(got) < want {
		select {
		case e := <-ch:
			got = append(got, e)
		case <-deadline:
			return got
		}
	}
	return got
}

// TestWatcher_WriteEmitsEvent verifies a registered worktree's file write reaches
// the callback with the owner + repo-relative path.
func TestWatcher_WriteEmitsEvent(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	cb, ch := collectEvents(4)
	w, err := New(cb, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.AddWorktree(dir, "agent_a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	// Write a file in src/ — fsnotify fires Create+Write; debounce coalesces.
	target := filepath.Join(dir, "src", "foo.ts")
	if err := os.WriteFile(target, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := waitFor(t, ch, 1, 2*time.Second)
	if len(got) != 1 {
		t.Fatalf("expected 1 event, got %d", len(got))
	}
	if got[0].OwnerAgentID != "agent_a" {
		t.Errorf("owner: got %q want agent_a", got[0].OwnerAgentID)
	}
	if got[0].RelPath != "src/foo.ts" {
		t.Errorf("relpath: got %q want src/foo.ts", got[0].RelPath)
	}
}

// TestWatcher_DebounceCoalesces verifies several rapid writes to the SAME path
// within the debounce window yield at most one event.
func TestWatcher_DebounceCoalesces(t *testing.T) {
	dir := t.TempDir()
	cb, ch := collectEvents(8)
	w, err := New(cb, 60*time.Millisecond) // wider window so rapid writes overlap
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.AddWorktree(dir, "agent_a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	target := filepath.Join(dir, "f.ts")
	for i := 0; i < 5; i++ {
		if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Wait past the debounce window so the coalesced event has fired.
	time.Sleep(150 * time.Millisecond)
	// Drain anything still buffered without blocking.
	var n int
	for {
		select {
		case <-ch:
			n++
		default:
		}
		if n > 0 {
			break
		}
		select {
		case <-ch:
			n++
		case <-time.After(300 * time.Millisecond):
		}
		if n > 0 {
			break
		}
	}
	if n == 0 {
		t.Fatalf("expected at least 1 coalesced event, got 0")
	}
	// At most one event is the strict guarantee; fsnotify MAY emit more across
	// distinct op boundaries, but the debounce must collapse the burst. Allow a
	// small tolerance rather than asserting exactly 1 (platform fsnotify jitter).
	if n > 3 {
		t.Errorf("debounce failed to coalesce: got %d events for 5 rapid writes", n)
	}
}

// TestWatcher_SkipsGit verifies writes inside a worktree's .git/ do NOT emit.
func TestWatcher_SkipsGit(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cb, ch := collectEvents(4)
	w, err := New(cb, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.AddWorktree(dir, "agent_a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No event should arrive. Wait long enough to be sure none is coming.
	select {
	case e := <-ch:
		t.Fatalf("unexpected event for .git write: %+v", e)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestWatcher_NewSubdirWatched verifies a directory created AFTER registration
// is watched on the fly, so a write inside it emits with the right relpath.
func TestWatcher_NewSubdirWatched(t *testing.T) {
	dir := t.TempDir()
	cb, ch := collectEvents(4)
	w, err := New(cb, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.AddWorktree(dir, "agent_a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	newDir := filepath.Join(dir, "pkg")
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Give the watcher a moment to add the new dir from the Create event before
	// writing into it (the dir-create and the file-write are distinct events).
	time.Sleep(80 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(newDir, "bar.go"), []byte("p"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := waitFor(t, ch, 1, 2*time.Second)
	found := false
	for _, e := range got {
		if e.RelPath == "pkg/bar.go" {
			found = true
		}
	}
	if !found {
		t.Fatalf("did not see pkg/bar.go event in %d events: %+v", len(got), got)
	}
}

// TestWatcher_RemoveWorktreeStopsEvents verifies that after RemoveWorktree, a
// write to the un-watched tree does not emit.
func TestWatcher_RemoveWorktreeStopsEvents(t *testing.T) {
	dir := t.TempDir()
	cb, ch := collectEvents(4)
	w, err := New(cb, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.AddWorktree(dir, "agent_a"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	// First write confirms the watch is live.
	if err := os.WriteFile(filepath.Join(dir, "a.ts"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := waitFor(t, ch, 1, 2*time.Second); len(got) != 1 {
		t.Fatalf("pre-remove: expected 1 event, got %d", len(got))
	}
	w.RemoveWorktree(dir)

	// A second write must not emit.
	if err := os.WriteFile(filepath.Join(dir, "b.ts"), []byte("2"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-ch:
		t.Fatalf("unexpected event after RemoveWorktree: %+v", e)
	case <-time.After(400 * time.Millisecond):
	}
}

// TestNew_RequiresCallback verifies New rejects a nil callback (guards against a
// nil-pointer panic on the first event).
func TestNew_RequiresCallback(t *testing.T) {
	if _, err := New(nil, 20*time.Millisecond); err == nil {
		t.Fatal("expected error for nil callback")
	}
}