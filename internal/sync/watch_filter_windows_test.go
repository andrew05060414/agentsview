package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestWindowsMonitorScopeAndCompanions(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "sessions")
	tree := WatchRoot{Path: child, Exists: true, Recursive: true, Scopes: []WatchScope{{Agent: "codex", SyncDir: child}}}
	home := WatchRoot{Path: root, Exists: true, Scopes: []WatchScope{{Agent: "codex", SyncDir: child}, {Agent: "codex", SyncDir: filepath.Join(root, "archived_sessions")}}}
	filter := windowsWriteFilter([]WatchRoot{home, tree})
	require.NotNil(t, filter)
	for _, path := range []string{filepath.Join(root, parser.CodexSessionIndexFilename), filepath.Join(child, "rollout.jsonl.zst"), filepath.Join(child, "events.jsonl"), filepath.Join(root, "state.sqlite-wal"), filepath.Join(child, "log.db-shm"), filepath.Join(root, "unknown", "file.tmp")} {
		assert.False(t, filter(path), path)
	}
	assert.True(t, filter(filepath.Join(root, "debug.log")))
	assert.True(t, filter(filepath.Join(child, "file.tmp")))
	tree.Scopes[0].Agent = "claude"
	filter = windowsWriteFilter([]WatchRoot{tree})
	for _, path := range []string{"x.jsonl", "agent-a.meta.json", filepath.Join("project", "x", "tool-results", "blob.tmp")} {
		assert.False(t, filter(filepath.Join(child, path)))
	}
	other := WatchRoot{Path: filepath.Join(child, "nested"), Exists: true, Scopes: []WatchScope{{Agent: "other"}}}
	assert.Nil(t, windowsWriteFilter([]WatchRoot{tree, other}))
	other.Path = root
	other.Recursive = true
	assert.Nil(t, windowsWriteFilter([]WatchRoot{tree, other}))
	tree.Scopes = append(tree.Scopes, WatchScope{Agent: "other"})
	assert.Nil(t, windowsWriteFilter([]WatchRoot{tree}))
}

func monitorEvents(tb testing.TB, root string) []fsnotify.Event {
	tb.Helper()
	events := make([]fsnotify.Event, 1805)
	for i := range events {
		events[i] = fsnotify.Event{Name: filepath.Join(root, "project", fmt.Sprintf("temp-%04d.tmp", i)), Op: fsnotify.Write}
	}
	events[17].Name = filepath.Join(root, "project", "first.jsonl")
	events[1700].Name = filepath.Join(root, "project", "second.jsonl")
	return events
}

func monitorPlan(root string) []WatchRoot {
	return []WatchRoot{{Path: root, Exists: true, Recursive: true, Scopes: []WatchScope{{Agent: "claude", SyncDir: root}}}}
}

func monitorQueue(events []fsnotify.Event, filter func(string) bool, limit int) *nativeEventQueue {
	backend := &fsnotifyBackend{queue: newNativeEventQueue(limit), skipWrite: filter}
	input := make(chan fsnotify.Event, len(events))
	for _, event := range events {
		input <- event
	}
	close(input)
	backend.readStream(input, nil, 1)
	return backend.queue
}

func TestWindowsMonitor1805PathsUpdateTwoSources(t *testing.T) {
	root := t.TempDir()
	events := monitorEvents(t, root)
	for _, event := range events {
		require.NoError(t, os.MkdirAll(filepath.Dir(event.Name), 0700))
		require.NoError(t, os.WriteFile(event.Name, nil, 0600))
	}
	writeGroupedClaudeFixture(t, root, "first")
	writeGroupedClaudeFixture(t, root, "second")
	filter := windowsWriteFilter(monitorPlan(root))
	q := monitorQueue(events, filter, 2)
	require.False(t, q.overflow)
	require.Len(t, q.items, 2)
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	stats, err := engine.SyncWatchBatchThenRun(t.Context(), WatchBatch{Paths: []string{q.items[0].event.Name, q.items[1].event.Name}}, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 2, stats.Synced)
	for _, id := range []string{"first", "second"} {
		messages, err := archive.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, "grouped fixture", messages[0].Content)
	}
	for _, op := range []fsnotify.Op{fsnotify.Rename, fsnotify.Remove, fsnotify.Create, fsnotify.Create | fsnotify.Write} {
		events[0].Op = op
		require.Len(t, monitorQueue(events[:1], filter, 1).items, 1)
	}
}

func BenchmarkWindowsMonitor1805(b *testing.B) {
	routeBenchLogs(b)
	root := b.TempDir()
	events := monitorEvents(b, root)
	require.NoError(b, os.MkdirAll(filepath.Join(root, "project"), 0700))
	for _, event := range events {
		require.NoError(b, os.WriteFile(event.Name, nil, 0600))
	}
	engine, _ := openBenchEngine(b, root)
	for _, mode := range []string{"Deployed", "Filtered"} {
		b.Run(mode, func(b *testing.B) {
			filter := antigravityIndexWriteFilter(monitorPlan(root))
			want := 1805
			if mode == "Filtered" {
				filter = windowsWriteFilter(monitorPlan(root))
				want = 2
			}
			b.ReportAllocs()
			for b.Loop() {
				q := monitorQueue(events, filter, 2048)
				require.Len(b, q.items, want)
				paths := make([]string, len(q.items))
				for i, item := range q.items {
					paths[i] = item.event.Name
				}
				plan := engine.prepareChangedPathSync(b.Context(), paths)
				require.NoError(b, plan.classificationErr)
				require.Len(b, plan.files, 2)
			}
		})
	}
}
