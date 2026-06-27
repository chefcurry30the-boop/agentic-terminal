// Package watch is the M7 fsnotify advisory layer (FR4 layer 1). It watches each
// agent's worktree for filesystem writes and reports a touched path back to the
// coordinator, which emits an EvWarn bus event when that path is held by a
// DIFFERENT agent.
//
// It is ADVISORY ONLY — the lease gate is the enforcement. fsnotify fires AFTER
// the write has landed on disk, so it cannot block anything; it surfaces the
// ungated-write case after the fact. The load-bearing scenario: claude's HTTP
// hooks fail OPEN when the coordinator is unreachable (no setting flips this), so
// an isolated write can still touch a path another agent has claimed. The watcher
// catches that and logs a WARN so the operator notices — isolation model C still
// confines the write to the agent's OWN worktree, so it cannot live-clobber the
// holder, but the merge (M9) will later surface the conflict.
//
// One fsnotify.Watcher + one event-loop goroutine per coordinator, regardless of
// how many worktree roots are registered. Events are debounced per
// (owner, relpath) so one logical write yields at most one callback per window.
package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Event is one debounced worktree touch delivered to the coordinator. OwnerAgentID
// is the agent whose worktree was touched; RelPath is repo-relative (forward
// slashes) — the same key the lease table uses, so the coordinator can look up the
// holder directly.
type Event struct {
	OwnerAgentID string
	RelPath      string
}

// Watcher watches a set of worktree roots and emits a debounced Event per logical
// write. The zero value is not usable; construct with New.
type Watcher struct {
	fsw      *fsnotify.Watcher
	onEvent  func(Event)
	debounce time.Duration

	mu      sync.Mutex
	roots   map[string]string              // absWorktree -> ownerAgentID (for prefix lookup)
	watched map[string]map[string]struct{} // absWorktree -> set of watched dir paths (for cleanup)
	pending map[string]*time.Timer         // "owner|relpath" -> coalescing timer

	stopCh chan struct{} // closed by Close to break the event loop
}

// New creates a Watcher that delivers debounced Events to onEvent. debounce is the
// coalescing window per (owner, relpath); <=0 falls back to 150ms. Returns an
// error if the platform fsnotify watcher cannot be created.
func New(onEvent func(Event), debounce time.Duration) (*Watcher, error) {
	if onEvent == nil {
		return nil, fmt.Errorf("watch: onEvent callback is required")
	}
	if debounce <= 0 {
		debounce = 150 * time.Millisecond
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("watch: create fsnotify watcher: %w", err)
	}
	return &Watcher{
		fsw:      fsw,
		onEvent:  onEvent,
		debounce: debounce,
		roots:    make(map[string]string),
		watched:  make(map[string]map[string]struct{}),
		pending:  make(map[string]*time.Timer),
		stopCh:   make(chan struct{}),
	}, nil
}

// AddWorktree registers a worktree root (absolute path) owned by ownerAgentID and
// adds fsnotify watches on it + every existing subdirectory (skip .git). New
// subdirectories created later are added on the fly from Create events. Calling
// AddWorktree with the same root twice is a no-op (the owner is updated).
func (w *Watcher) AddWorktree(absPath, ownerAgentID string) error {
	abs, err := filepath.Abs(filepath.Clean(absPath))
	if err != nil {
		return fmt.Errorf("watch: resolve %q: %w", absPath, err)
	}
	w.mu.Lock()
	if _, ok := w.roots[abs]; ok {
		// Already watched — just refresh the owner in case it changed.
		w.roots[abs] = ownerAgentID
		w.mu.Unlock()
		return nil
	}
	w.roots[abs] = ownerAgentID
	w.watched[abs] = make(map[string]struct{})
	w.mu.Unlock()
	return w.addWatchTree(abs, abs, ownerAgentID)
}

// addWatchTree walks dir recursively and adds an fsnotify watch on every
// directory except .git. root is the worktree root (for the watched set); owner is
// recorded so events on these dirs resolve to the right agent via prefix lookup.
func (w *Watcher) addWatchTree(dir, root, owner string) error {
	return filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			// A vanished dir mid-walk is non-fatal — skip it.
			return nil
		}
		if !info.IsDir() {
			return nil
		}
		base := info.Name()
		// Skip the worktree's own .git and anything under it — git internals
		// churn constantly and would flood the watcher.
		if path != dir && base == ".git" {
			return filepath.SkipDir
		}
		if err := w.fsw.Add(path); err != nil {
			// A single dir we can't watch shouldn't kill the whole tree.
			return nil
		}
		// S3: re-check the root still exists before recording — RemoveWorktree
		// may have run between the unlocked fsw.Add above and this lock. If it
		// has, undo the watch so it doesn't leak (events on it would fail
		// lookupRoot anyway, but the kernel watch would accumulate).
		w.mu.Lock()
		if _, ok := w.roots[root]; !ok {
			w.mu.Unlock()
			_ = w.fsw.Remove(path)
			return nil
		}
		if set, ok := w.watched[root]; ok {
			set[path] = struct{}{}
		}
		w.mu.Unlock()
		return nil
	})
}

// RemoveWorktree unregisters a worktree root, drops its fsnotify watches, and
// cancels any pending debounced events for its owner. Subsequent events on its
// (now-gone) paths are ignored: prefix lookup no longer matches the root.
func (w *Watcher) RemoveWorktree(absPath string) {
	abs, err := filepath.Abs(filepath.Clean(absPath))
	if err != nil {
		return
	}
	w.mu.Lock()
	dirs := w.watched[abs]
	owner, hadRoot := w.roots[abs]
	delete(w.roots, abs)
	delete(w.watched, abs)
	// Cancel pending debounced events for the owner of this root (one owner owns
	// exactly one worktree, so its pending timers all belong here).
	if hadRoot {
		for key, t := range w.pending {
			if strings.HasPrefix(key, owner+"|") {
				t.Stop()
				delete(w.pending, key)
			}
		}
	}
	w.mu.Unlock()
	for d := range dirs {
		_ = w.fsw.Remove(d)
	}
}

// Run is the event loop. It drains fsnotify events until ctx is cancelled or
// Close is called. It returns when the loop has fully stopped. Safe to run in its
// own goroutine: `go w.Run(ctx)`.
// Close stops the event loop, cancels pending debounced timers, and releases the
// fsnotify watcher. It is idempotent and safe to call whether or not Run was ever
// started (it does not block on the loop goroutine, which may already have exited
// on ctx cancellation). Closing the fsnotify watcher closes its Events channel,
// which is what breaks a running loop; stopCh covers the ctx-less case. Pending
// timers are cancelled so no onEvent callback fires after Close.
func (w *Watcher) Close() {
	w.Stop() // cancel pending debounced timers (no post-close callbacks)
	select {
	case <-w.stopCh:
	default:
		close(w.stopCh)
	}
	_ = w.fsw.Close()
}

// Run is the event loop. It drains fsnotify events until ctx is cancelled or
// Close is called. It returns when the loop has fully stopped. Safe to run in its
// own goroutine: `go w.Run(ctx)`.
func (w *Watcher) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stopCh:
			return
		case ev, ok := <-w.fsw.Events:
			if !ok {
				return
			}
			w.process(ev)
		case err, ok := <-w.fsw.Errors:
			if !ok {
				return
			}
			// fsnotify errors are non-fatal; log nothing here (no logger) and
			// keep draining. A persistently broken watcher will just go quiet.
			_ = err
		}
	}
}

// process handles one fsnotify event: maps it to a worktree root + repo-relative
// path, adds watches for new dirs, and schedules a debounced callback for writes.
func (w *Watcher) process(ev fsnotify.Event) {
	// Only file-mutation events are interesting. Chmod/Rename/Remove aren't writes
	// that could conflict with a held lease.
	if ev.Op&(fsnotify.Create|fsnotify.Write) == 0 {
		return
	}
	w.mu.Lock()
	root, owner := w.lookupRoot(ev.Name)
	w.mu.Unlock()
	if root == "" {
		return // event outside any registered worktree (e.g. a just-removed root)
	}
	rel, err := filepath.Rel(root, ev.Name)
	if err != nil {
		return
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		return
	}
	// Skip .git entirely (file or subtree).
	if rel == ".git" || strings.HasPrefix(rel, ".git/") {
		return
	}
	// A new directory: add watches on it so writes inside are caught. A dir create
	// is not itself a conflicting write, so don't emit.
	if ev.Op&fsnotify.Create != 0 {
		if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
			_ = w.addWatchTree(ev.Name, root, owner)
			return
		}
	}
	// Schedule a debounced callback. If one is already pending for this
	// (owner, relpath) within the window, drop the duplicate — one logical write
	// yields at most one Event per debounce window.
	key := owner + "|" + rel
	w.mu.Lock()
	if _, ok := w.pending[key]; ok {
		w.mu.Unlock()
		return
	}
	// S2: re-check the root still exists — RemoveWorktree may have run between
	// the unlocked lookupRoot above and this lock acquisition. Without this, a
	// timer for a just-removed root would fire and deliver a spurious event.
	if _, ok := w.roots[root]; !ok {
		w.mu.Unlock()
		return
	}
	t := time.AfterFunc(w.debounce, func() {
		w.mu.Lock()
		delete(w.pending, key)
		w.mu.Unlock()
		w.onEvent(Event{OwnerAgentID: owner, RelPath: rel})
	})
	w.pending[key] = t
	w.mu.Unlock()
}

// lookupRoot returns the worktree root + owner for an absolute event path, under
// the lock. Returns ("", "") if the path is not under any registered root.
func (w *Watcher) lookupRoot(absPath string) (root, owner string) {
	clean := filepath.Clean(absPath)
	for r, o := range w.roots {
		if clean == r || strings.HasPrefix(clean, r+string(filepath.Separator)) {
			return r, o
		}
	}
	return "", ""
}

// Stop cancels any pending debounced timers. Used in tests to flush the debounce
// queue deterministically; production callers rely on Close.
func (w *Watcher) Stop() {
	w.mu.Lock()
	for _, t := range w.pending {
		t.Stop()
	}
	w.pending = make(map[string]*time.Timer)
	w.mu.Unlock()
}
