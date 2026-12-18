package sync

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const expectedWindowsBufferBytes = 16 << 10

func TestWindowsAntigravityIndexWritesBeforeQueue(t *testing.T) {
	for _, agent := range []string{"antigravity", "antigravity-cli"} {
		t.Run(agent, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "conversations")
			backend, err := newWatchBackend(nil)
			require.NoError(t, err)
			windows := backend.(*windowsBackend)
			t.Cleanup(windows.Stop)
			windows.setWatchRootPlan([]WatchRoot{{
				Path: dir, Exists: true, Scopes: []WatchScope{{Agent: agent, SyncDir: root}},
			}})
			index := filepath.Join(dir, "session-1.db-shm")
			keep := []fsnotify.Event{
				{Name: filepath.Join(dir, "session-1.db-wal"), Op: fsnotify.Write},
				{Name: filepath.Join(dir, "session-1.db"), Op: fsnotify.Write},
				{Name: filepath.Join(dir, "bad.id.db-shm"), Op: fsnotify.Write},
				{Name: filepath.Join(dir, "sub", "session-1.db-shm"), Op: fsnotify.Write},
				{Name: filepath.Join(root, "other", "session-1.db-shm"), Op: fsnotify.Write},
				{Name: index, Op: fsnotify.Remove},
				{Name: index, Op: fsnotify.Rename},
				{Name: index, Op: fsnotify.Create},
				{Name: index, Op: fsnotify.Create | fsnotify.Write},
				{Name: index, Op: fsnotify.Chmod | fsnotify.Write},
			}
			windows.queue = newNativeEventQueue(len(keep))
			input := make(chan fsnotify.Event, 100+len(keep))
			for number := range 100 {
				input <- fsnotify.Event{Name: filepath.Join(dir, fmt.Sprintf("s%d.db-shm", number)), Op: fsnotify.Write}
			}
			for _, event := range keep {
				input <- event
			}
			close(input)
			windows.readStream(input, nil, 1)
			require.False(t, windows.queue.overflow)
			require.Len(t, windows.queue.items, len(keep))
			for pos, event := range keep {
				assert.Equal(t, event, windows.queue.items[pos].event)
			}
		})
	}
}

func TestWindowsSharedIndexWritesRemainVisible(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "conversations")
	for _, plan := range [][]WatchRoot{
		{{Path: dir, Exists: true}},
		{{Path: dir, Exists: true, Scopes: []WatchScope{{Agent: "other", SyncDir: root}}}},
		{{Path: dir, Exists: true, Scopes: []WatchScope{{Agent: "antigravity", SyncDir: root}, {Agent: "other", SyncDir: root}}}},
		{
			{Path: dir, Exists: true, Scopes: []WatchScope{{Agent: "antigravity", SyncDir: root}}},
			{Path: root, Exists: true, Recursive: true, Scopes: []WatchScope{{Agent: "other", SyncDir: root}}},
		},
	} {
		backend, err := newWatchBackend(nil)
		require.NoError(t, err)
		windows := backend.(*windowsBackend)
		t.Cleanup(windows.Stop)
		windows.setWatchRootPlan(plan)
		input := make(chan fsnotify.Event, 1)
		event := fsnotify.Event{Name: filepath.Join(dir, "session-1.db-shm"), Op: fsnotify.Write}
		input <- event
		close(input)
		windows.readStream(input, nil, 1)
		require.Len(t, windows.queue.items, 1)
		assert.Equal(t, event, windows.queue.items[0].event)
	}
}

func TestWindowsScopedOverflow(t *testing.T) {
	base := t.TempDir()
	child := filepath.Join(base, "child")
	require.NoError(t, os.Mkdir(child, 0o755))
	other := t.TempDir()
	configured := filepath.Join(base, "configured")
	backend, err := newWatchBackend(nil)
	require.NoError(t, err)
	b := backend.(*windowsBackend)
	t.Cleanup(b.Stop)
	added, _ := bindRuntimePollingRecorder(t, b.fsnotifyBackend)
	b.setWatchRootPlan([]WatchRoot{
		{Path: child, Exists: true, Recursive: true, Scopes: []WatchScope{{SyncDir: child}}},
		{Path: base, Exists: true, Recursive: true, Scopes: []WatchScope{{SyncDir: configured}, {SyncDir: child}}},
		{Path: other, Exists: true, Recursive: true, Scopes: []WatchScope{{SyncDir: other}}},
	})
	require.Equal(t, b.streamFor(base), b.streamFor(child))
	require.NotEqual(t, b.streamFor(base), b.streamFor(other))
	require.Equal(t, 1, b.AddRecursive(child, 3).Allocated)
	require.Equal(t, 1, b.AddRecursive(base, 2).Allocated)
	require.Equal(t, 1, b.AddRecursive(other, 1).Allocated)
	require.Zero(t, b.runtimeBudget)
	require.NoError(t, b.Start())
	b.queue.push(nativeItem{streams: b.streamFor(base), err: fsnotify.ErrEventOverflow})
	pending := newPendingWatchBatch(32, 4096)
	for range 2 {
		select {
		case event := <-b.Events():
			require.Equal(t, backendOpReconcileRootChange, event.Op)
			require.True(t, pending.AddBackendEvent(event))
		case <-t.Context().Done():
			t.Fatal("missing scoped recovery")
		}
	}
	merged := newPendingWatchBatch(32, 4096)
	merged.merge(pending)
	batch, ok := merged.Take()
	require.True(t, ok)
	require.False(t, batch.FullSync)
	require.True(t, batch.LostEvents)
	require.Equal(t, watchReasonBackendEventLoss, batch.Reasons)
	require.ElementsMatch(t, []string{configured, child}, batch.ReconcileRoots)
	require.Len(t, *added, 2)
	for _, obligation := range *added {
		require.NotEqual(t, other, obligation.Probe)
	}
	// A real write on the unaffected reader still reaches the shared loop.
	path := filepath.Join(other, "probe.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
	require.Equal(t, path, (<-b.Events()).Path)
	b.Stop()
	for _, watcher := range b.extraWatchers {
		require.ErrorIs(t, watcher.Add(base), fsnotify.ErrClosed)
	}
}

func TestWindowsStreamLimitAndStopBeforeStart(t *testing.T) {
	backend, err := newWatchBackend(nil)
	require.NoError(t, err)
	b := backend.(*windowsBackend)
	t.Cleanup(b.Stop)
	var roots []WatchRoot
	for i := range maxWindowsStreams + 5 {
		roots = append(roots, WatchRoot{Path: fmt.Sprintf("root-%02d", i), Exists: true})
	}
	b.setWatchRootPlan(roots)
	require.Len(t, b.extraWatchers, maxWindowsStreams-1)
	require.Equal(t, b.streamFor(roots[0].Path), b.streamFor(roots[maxWindowsStreams].Path))
	b.Stop()
	for _, watcher := range b.extraWatchers {
		require.ErrorIs(t, watcher.Add("."), fsnotify.ErrClosed)
	}
}

func TestWindowsQueueRetainsLostStreams(t *testing.T) {
	q := newNativeEventQueue(2)
	write := nativeItem{event: fsnotify.Event{Name: "a", Op: fsnotify.Write}, streams: 1}
	for range 100 {
		q.push(write)
	}
	require.Len(t, q.items, 1)
	q.push(nativeItem{event: fsnotify.Event{Name: "a", Op: fsnotify.Remove}, streams: 1})
	q.push(nativeItem{event: fsnotify.Event{Name: "b", Op: fsnotify.Write}, streams: 2})
	item, ok := q.next(nil)
	require.True(t, ok)
	require.ErrorIs(t, item.err, fsnotify.ErrEventOverflow)
	require.Equal(t, uint64(3), item.streams)
}

func TestWindowsUnknownOverflowScopeFallsBackToFullSync(t *testing.T) {
	root := t.TempDir()
	backend, err := newWatchBackend(nil)
	require.NoError(t, err)
	b := backend.(*windowsBackend)
	t.Cleanup(b.Stop)
	bindRuntimePollingRecorder(t, b.fsnotifyBackend)
	b.setWatchRootPlan([]WatchRoot{{Path: root, Exists: true}})
	require.NoError(t, b.AddShallow(root))
	require.True(t, b.recoverStreams(b.streamFor(root)))
	event := <-b.Events()
	require.Equal(t, backendOpFullSync, event.Op)
	require.Equal(t, watchReasonBackendEventLoss, event.Reasons)
}

func fsnotifyBufferAllocations(t *testing.T) (bytes, objects int64, found bool) {
	t.Helper()
	// Two collections publish completed allocations to the memory profile.
	runtime.GC()
	runtime.GC()
	n, _ := runtime.MemProfile(nil, true)
	var records []runtime.MemProfileRecord
	for {
		records = make([]runtime.MemProfileRecord, n)
		var ok bool
		n, ok = runtime.MemProfile(records, true)
		if ok {
			break
		}
	}
	for _, record := range records[:n] {
		frames := runtime.CallersFrames(record.Stack())
		for {
			frame, more := frames.Next()
			if frame.Function == "github.com/fsnotify/fsnotify.(*readDirChangesW).addWatch" &&
				record.AllocObjects > 0 && record.AllocBytes/record.AllocObjects >= expectedWindowsBufferBytes {
				bytes += record.AllocBytes
				objects += record.AllocObjects
				found = true
				break
			}
			if !more {
				break
			}
		}
	}
	return bytes, objects, found
}

func TestFSNotifyBackendWindowsBufferAllocation(t *testing.T) {
	oldRate := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	t.Cleanup(func() { runtime.MemProfileRate = oldRate })
	for _, route := range []string{"recursive", "shallow", "runtime", "reinstalled"} {
		t.Run(route, func(t *testing.T) {
			backend := testFSNotifyBackend(t)
			root := t.TempDir()
			path := root
			switch route {
			case "runtime":
				require.NoError(t, backend.AddRecursive(root, math.MaxInt).Err)
				path = filepath.Join(root, "child")
				require.NoError(t, os.Mkdir(path, 0o755))
			case "reinstalled":
				require.NoError(t, backend.AddShallow(root))
				require.NoError(t, backend.watchOps.Remove(root))
			}
			beforeBytes, beforeObjects, _ := fsnotifyBufferAllocations(t)
			switch route {
			case "recursive":
				require.NoError(t, backend.AddRecursive(root, math.MaxInt).Err)
			case "shallow":
				require.NoError(t, backend.AddShallow(root))
			case "runtime":
				itemType, excluded := backend.watchCreatedPath(path)
				require.Equal(t, backendItemDirectory, itemType)
				require.False(t, excluded)
			case "reinstalled":
				backend.reinstallShallowWatches()
			}
			afterBytes, afterObjects, found := fsnotifyBufferAllocations(t)
			runtime.KeepAlive(backend)
			require.True(t, found, "missing pinned fsnotify buffer allocation record")
			assert.Equal(t, int64(1), afterObjects-beforeObjects, "native buffer allocations")
			assert.Equal(t, int64(expectedWindowsBufferBytes), afterBytes-beforeBytes, "native buffer bytes")
			t.Logf("buffer allocation: %d objects, %d bytes", afterObjects-beforeObjects, afterBytes-beforeBytes)
		})
	}
}
