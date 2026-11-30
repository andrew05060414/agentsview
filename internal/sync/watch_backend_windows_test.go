//go:build windows

package sync

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWindowsWatchBackendSingleRootRecursiveAndFiltering(t *testing.T) {
	root := t.TempDir()
	keptDir := filepath.Join(root, "proj-a", "agent-transcripts", "sess-1")
	ignoredDir := filepath.Join(root, "proj-a", "mcps", "srv-1")
	require.NoError(t, os.MkdirAll(keptDir, 0o755))
	require.NoError(t, os.MkdirAll(ignoredDir, 0o755))

	b, err := newWindowsWatchBackend([]string{"*.db-shm", ".git"})
	require.NoError(t, err)
	defer b.Stop()

	b.setWatchRootPlan([]WatchRoot{{
		Path:      root,
		Recursive: true,
		MaxDepth:  1,
		ExtraDirectories: []string{
			"*/agent-transcripts",
			"*/agent-transcripts/*",
			"*/agent-transcripts/*/subagents",
		},
		Exists: true,
	}})

	res := b.AddRecursive(root, 10)
	require.NoError(t, res.Err)
	assert.Equal(t, 1, res.Watched)
	assert.Equal(t, 1, res.Allocated)

	require.NoError(t, b.Start())

	// Ignored paths: excluded suffix and excluded depth subtree.
	require.NoError(t, os.WriteFile(filepath.Join(keptDir, "ignored.db-shm"), []byte("x"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ignoredDir, "noise.json"), []byte("{}"), 0o644))

	// Expected path inside ExtraDirectories.
	wantFile := filepath.Join(keptDir, "sess-1.jsonl")
	require.NoError(t, os.WriteFile(wantFile, []byte("{\"hello\":1}\n"), 0o644))

	deadline := time.After(3 * time.Second)
	foundWant := false
	for !foundWant {
		select {
		case ev := <-b.Events():
			assert.NotEqual(t, filepath.Clean(filepath.Join(keptDir, "ignored.db-shm")), ev.Path)
			assert.NotEqual(t, filepath.Clean(filepath.Join(ignoredDir, "noise.json")), ev.Path)
			if filepath.Clean(ev.Path) == filepath.Clean(wantFile) {
				foundWant = true
			}
		case err := <-b.Errors():
			t.Fatalf("unexpected backend error: %v", err)
		case <-deadline:
			t.Fatalf("timed out waiting for event on %s", wantFile)
		}
	}
}

func TestWindowsWatchBackendShallowAndCleanStop(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "child")
	require.NoError(t, os.MkdirAll(nested, 0o755))

	b, err := newWindowsWatchBackend(nil)
	require.NoError(t, err)

	require.NoError(t, b.AddShallow(root))
	require.NoError(t, b.Start())

	nestedFile := filepath.Join(nested, "deep.txt")
	require.NoError(t, os.WriteFile(nestedFile, []byte("deep"), 0o644))
	directFile := filepath.Join(root, "top.txt")
	require.NoError(t, os.WriteFile(directFile, []byte("top"), 0o644))

	deadline := time.After(3 * time.Second)
	foundDirect := false
	for !foundDirect {
		select {
		case ev := <-b.Events():
			assert.NotEqual(t, filepath.Clean(nestedFile), ev.Path, "shallow watch must not emit nested file")
			if filepath.Clean(ev.Path) == filepath.Clean(directFile) {
				foundDirect = true
			}
		case err := <-b.Errors():
			t.Fatalf("unexpected backend error: %v", err)
		case <-deadline:
			t.Fatalf("timed out waiting for event on %s", directFile)
		}
	}

	stopDone := make(chan struct{})
	go func() {
		b.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop() timed out")
	}
}
