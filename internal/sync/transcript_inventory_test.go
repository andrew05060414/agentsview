package sync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestTranscriptInventoryPersistsLosingCopiesAndRejectsStalePaths(t *testing.T) {
	ctx := t.Context()
	first, second := t.TempDir(), t.TempDir()
	for _, root := range []string{first, second} {
		writeGroupedClaudeFixture(t, root, "shared")
	}
	a, b := filepath.Join(first, "project", "shared.jsonl"), filepath.Join(second, "project", "shared.jsonl")
	archive := openTestDB(t)
	engine := NewEngine(ctx, archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {first, second}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.ReconcileWatchRoots(ctx, []string{first, second}, false))
	require.NoError(t, archive.Reopen())
	copies, err := archive.TranscriptCopies(ctx, "claude", "shared")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{a, b}, copies)
	if archive.GetSessionFilePath(ctx, "shared") == b {
		a, b = b, a
		first, second = second, first
	}
	require.NoError(t, os.Remove(a))
	// An index hit must not open the discovery spool.
	engine.reconciliationSpoolFactory = func(context.Context, string) (reconciliationSpoolStore, error) {
		return nil, os.ErrPermission
	}
	deleted, err := tombstoneMissingWatchSourcesUnderSyncLock(ctx, engine, []string{a})
	require.NoError(t, err)
	require.Zero(t, deleted)
	// A stale hint outside the new configuration cannot withhold a deletion.
	engine.ReconfigureSources(SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {first}}})
	deleted, err = tombstoneMissingWatchSourcesUnderSyncLock(ctx, engine, []string{a})
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	saved, err := archive.GetSessionFull(ctx, "shared")
	require.NoError(t, err)
	require.NotNil(t, saved)
	assert.NotNil(t, saved.SourceMissingAt)
	require.FileExists(t, b)
}

func TestTranscriptInventoryCodexCrossRootAndVanishedDuplicate(t *testing.T) {
	ctx := t.Context()
	root, flat := t.TempDir(), t.TempDir()
	id := "f7a8b9ca-7890-1234-ef01-456789012345"
	leaf := "rollout-2026-05-04T02-10-04-" + id + ".jsonl"
	a, b := filepath.Join(root, "2026", "05", "04", leaf), filepath.Join(flat, leaf)
	require.NoError(t, os.MkdirAll(filepath.Dir(a), 0700))
	for _, path := range []string{a, b} {
		require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0600))
	}
	archive := openTestDB(t)
	engine := NewEngine(ctx, archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root, flat}}, Machine: "local"})
	t.Cleanup(engine.Close)
	key := parser.CodexSourceKey(parser.AgentCodex, id)
	require.NoError(t, archive.RememberTranscriptFiles(ctx, []db.TranscriptFile{{Agent: "codex", Identity: key, Path: b}}))
	require.NoError(t, os.Remove(a))
	found, handled, err := engine.transcriptReplacement(ctx, nil, parser.AgentCodex, key, a)
	require.NoError(t, err)
	require.True(t, found && handled)
	require.NoError(t, os.Remove(b))
	found, handled, err = engine.transcriptReplacement(ctx, nil, parser.AgentCodex, key, a)
	require.NoError(t, err)
	assert.False(t, found)
	assert.False(t, handled, "a miss needs live verification before marking the source missing")
	copies, err := archive.TranscriptCopies(ctx, "codex", key)
	require.NoError(t, err)
	assert.Empty(t, copies)
}

func TestRecoveryCachePreservesUnrelatedProvider(t *testing.T) {
	ctx := t.Context()
	archive := openTestDB(t)
	root, other, sibling := t.TempDir(), t.TempDir(), t.TempDir()
	engine := NewEngine(ctx, archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root, sibling}, parser.AgentCodex: {other}}, Machine: "local"})
	t.Cleanup(engine.Close)
	a, b := filepath.Join(root, "first.jsonl"), filepath.Join(other, "second.jsonl")
	claude, codex := providerAgentSkipCacheKey(a, parser.AgentClaude), providerAgentSkipCacheKey(b, parser.AgentCodex)
	unrelated := providerAgentSkipCacheKey(filepath.Join(sibling, "other.jsonl"), parser.AgentClaude)
	engine.InjectSkipCache(map[string]int64{claude: 1, codex: 2, a: 3, unrelated: 4})
	engine.failures.Record(claude, db.SourceFailure{Size: 12})
	engine.failures.Record(codex, db.SourceFailure{Size: 15})
	sig := verifiedSourceSignatureForTest(1)
	before, _ := engine.captureVerifiedSource(parser.AgentClaude, a, sig)
	otherCapture, _ := engine.captureVerifiedSource(parser.AgentCodex, b, sig)
	engine.promoteVerifiedSource(before)
	engine.promoteVerifiedSource(otherCapture)
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(ctx, []string{root}, false))
	engine.promoteVerifiedSource(before)
	_, fresh := engine.captureVerifiedSource(parser.AgentClaude, a, sig)
	assert.False(t, fresh)
	_, fresh = engine.captureVerifiedSource(parser.AgentCodex, b, sig)
	assert.True(t, fresh)
	assert.Equal(t, map[string]int64{codex: 2, unrelated: 4}, engine.SnapshotSkipCache())
	failures, err := archive.LoadSourceFailures(ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]db.SourceFailure{codex: {Size: 15}}, failures)
	require.NoError(t, engine.ReconcileWatchRootsAfterLostEvents(ctx, nil, true))
	assert.Empty(t, engine.SnapshotSkipCache())
	_, fresh = engine.captureVerifiedSource(parser.AgentCodex, b, sig)
	assert.False(t, fresh)
}
