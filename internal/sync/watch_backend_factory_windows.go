package sync

import (
	"math/bits"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fsnotify/fsnotify"
	"go.kenn.io/agentsview/internal/parser"
)

// fsnotify reports Windows overflows without a directory. Separate completion
// ports preserve their origin. Bound the number of native readers even if a
// configuration contains thousands of unrelated roots.
const maxWindowsStreams = 16

type windowsBackend struct{ *fsnotifyBackend }

func newWatchBackend(excludes []string) (watchBackend, error) {
	b, err := newFSNotifyBackend(excludes)
	if err != nil {
		return nil, err
	}
	return &windowsBackend{b}, nil
}

type windowsWatchOps struct {
	inputs []bufferedFSNotifyWatchOps
	roots  map[string]uint64
}

func (w *windowsWatchOps) stream(path string) uint64 {
	return max(1, w.lookup(strings.ToLower(filepath.Clean(path))))
}

func (w *windowsWatchOps) lookup(path string) uint64 {
	for {
		if id := w.roots[path]; id != 0 {
			return id
		}
		parent := filepath.Dir(path)
		if parent == path {
			return 0
		}
		path = parent
	}
}

func (w *windowsWatchOps) Add(path string) error {
	return w.inputs[bits.TrailingZeros64(w.stream(path))].Add(path)
}

func (w *windowsWatchOps) Remove(path string) error {
	return w.inputs[bits.TrailingZeros64(w.stream(path))].Remove(path)
}

func (b *windowsBackend) setWatchRootPlan(roots []WatchRoot) {
	b.fsnotifyBackend.setWatchRootPlan(roots)
	// Never move a live watch to another native reader.
	if b.pumpStarted.Load() || b.streamFor != nil {
		return
	}
	var paths []string
	for _, root := range roots {
		if root.Exists {
			paths = append(paths, strings.ToLower(filepath.Clean(root.Path)))
		}
	}
	// Parents sort before children. Nested roots must share their parent's
	// stream, even when registration visits the child first.
	slices.Sort(paths)
	ops := &windowsWatchOps{
		inputs: []bufferedFSNotifyWatchOps{{Watcher: b.watcher}},
		roots:  make(map[string]uint64),
	}
	limit := maxWindowsStreams
	for _, path := range paths {
		if ops.lookup(path) != 0 {
			continue
		}
		n := len(ops.roots)
		if n > 0 && len(ops.inputs) < limit {
			watcher, err := fsnotify.NewWatcher()
			if err != nil {
				// Continue with shared readers under handle pressure.
				limit = len(ops.inputs)
			} else {
				b.extraWatchers = append(b.extraWatchers, watcher)
				ops.inputs = append(ops.inputs, bufferedFSNotifyWatchOps{Watcher: watcher})
			}
		}
		ops.roots[path] = 1 << (n % len(ops.inputs))
	}
	b.streamFor = ops.stream
	b.skipWrite = antigravityIndexWriteFilter(roots)
	b.watchOps = ops
}

func antigravityIndexWriteFilter(roots []WatchRoot) func(string) bool {
	dirs := make(map[string]bool)
	for index, root := range roots {
		if !root.Exists || root.Recursive || len(root.Scopes) != 1 {
			continue
		}
		scope := root.Scopes[0]
		if scope.Agent != string(parser.AgentAntigravity) && scope.Agent != string(parser.AgentAntigravityCLI) {
			continue
		}
		dir := filepath.Clean(root.Path)
		if scope.SyncDir == "" || !strings.EqualFold(dir, filepath.Join(scope.SyncDir, "conversations")) {
			continue
		}
		shared := false
		for other, candidate := range roots {
			if other != index && (strings.EqualFold(dir, filepath.Clean(candidate.Path)) ||
				candidate.Recursive && pathWithinRoot(dir, candidate.Path)) {
				shared = true
				break
			}
		}
		if !shared {
			dirs[strings.ToLower(dir)] = true
		}
	}
	if len(dirs) == 0 {
		return nil
	}
	return func(path string) bool {
		if !strings.HasSuffix(path, ".db-shm") {
			return false
		}
		return dirs[strings.ToLower(filepath.Dir(path))] &&
			parser.IsValidSessionID(strings.TrimSuffix(filepath.Base(path), ".db-shm"))
	}
}
