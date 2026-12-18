package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Use the same benchmark on the parent revision. Time only the warm
// reconciliation or the missing-file check, never fixture creation.
func BenchmarkMonitorClaude(b *testing.B) {
	routeBenchLogs(b)
	for _, n := range []int{8, 4414} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			root := b.TempDir()
			writeBenchClaudeArchive(b, root, n, 2)
			engine, archive := openBenchEngine(b, root)
			ctx := b.Context()
			batch := WatchBatch{ReconcileRoots: []string{root}}
			stats, err := engine.SyncWatchBatchThenRun(ctx, batch, nil, nil)
			require.NoError(b, err)
			require.Equal(b, n, stats.Synced)
			b.Run("WarmSweep", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					stats, err := engine.SyncWatchBatchThenRun(ctx, batch, nil, nil)
					require.NoError(b, err)
					require.Equal(b, n, stats.Skipped)
					require.Zero(b, stats.Synced)
				}
			})
			// Move one file without delivering the destination event. Each check
			// must preserve its old ownership even on a cold index miss.
			old := filepath.Join(root, "bench-project", "bench-0000.jsonl")
			dest := filepath.Join(root, "new-project", "bench-0000.jsonl")
			require.NoError(b, os.Mkdir(filepath.Dir(dest), 0700))
			require.NoError(b, os.Rename(old, dest))
			b.Run("Missing", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					deleted, err := tombstoneMissingWatchSourcesUnderSyncLock(ctx, engine, []string{old})
					require.NoError(b, err)
					require.Zero(b, deleted)
				}
			})
			saved, err := archive.GetSessionFull(ctx, "bench-0000")
			require.NoError(b, err)
			require.NotNil(b, saved)
			require.Nil(b, saved.SourceMissingAt)
		})
	}
}
