package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"log"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/server"
)

// drainedIdleTracker returns an IdleTracker that has already entered its
// draining state, so BeginWork reports false. A 1ns timeout makes nextWait
// drain on the first tick, and Run returns once that happens.
func drainedIdleTracker(t *testing.T) *server.IdleTracker {
	t.Helper()
	//nolint:kennlint // deadlinetest: the drained state under test is the idle deadline expiring; a 1ns budget forces drain on the first tick.
	tracker := server.NewIdleTracker(time.Nanosecond, func() {})
	tracker.Run(t.Context())
	done, ok := tracker.BeginWork()
	require.False(t, ok, "tracker did not drain")
	done()
	return tracker
}

// TestConversationPruneJobSkipsWhileDraining: when the daemon is suspending,
// the job must not touch the archive at all. A closed database proves the
// skip — any prune attempt would surface a real error instead of nil.
func TestConversationPruneJobSkipsWhileDraining(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.Close())

	job := conversationPruneJob(database, drainedIdleTracker(t))
	assert.NoError(t, job.Run(t.Context()))
}

// TestConversationPruneJobSwallowsWriterClosed: while a maintenance pass
// owns the writer, pruning defers to the next tick instead of surfacing
// ErrWriterClosed as a job failure.
func TestConversationPruneJobSwallowsWriterClosed(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	ctx := t.Context()
	// The prune path only runs while conversation export is active.
	_, err := database.EnsureConversationExportInitialized(ctx)
	require.NoError(t, err)
	require.NoError(t, database.CloseWriter())
	t.Cleanup(func() {
		if err := database.ReopenWriter(); err != nil {
			t.Logf("reopen writer: %v", err)
		}
	})

	job := conversationPruneJob(database, nil)
	require.NoError(t, job.Run(ctx))
	assert.True(t, database.WriterClosed(),
		"the job must not clear the maintenance barrier it found")
}

// TestConversationPruneJobReturnsRealErrors: only ErrWriterClosed is
// retried silently; other database failures still fail the job run.
func TestConversationPruneJobReturnsRealErrors(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.Close())

	job := conversationPruneJob(database, nil)
	err := job.Run(t.Context())
	require.Error(t, err)
	assert.NotErrorIs(t, err, db.ErrWriterClosed)
}

func TestConversationPruneJobClosedWriter(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	_, err := d.ExportConversationChanges(t.Context(), db.ConversationExportOptions{})
	require.NoError(t, err)
	require.NoError(t, d.CloseWriter())
	t.Cleanup(func() { require.NoError(t, d.ReopenWriter()) })

	require.NoError(t, conversationPruneJob(d, nil).Run(t.Context()))
}

func TestConversationPruneJobLogsExpiredBeforeChurnError(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "codex"}))
	messages := []db.Message{{SessionID: "chat", Ordinal: 0, Role: "user", Content: "First"}}
	require.NoError(t, d.InsertMessages(ctx, messages))
	_, err := d.ExportConversationChanges(ctx, db.ConversationExportOptions{})
	require.NoError(t, err)
	messages[0].Content = "Second"
	require.NoError(t, d.ReplaceSessionMessages(ctx, "chat", messages))
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		var head int64
		if err := tx.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM archive_metadata WHERE key='conversation_publication_revision'`).Scan(&head); err != nil {
			return err
		}
		mark := fmt.Sprintf("%d %d", head, time.Now().Add(-2*db.ConversationTombstoneRetention).Unix())
		_, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES('conversation_prune_mark',?),('conversation_churn_scan','{"version":2,"head":1}')`, mark)
		return err
	}))

	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	err = conversationPruneJob(d, nil).Run(ctx)
	require.ErrorContains(t, err, "unsupported conversation churn scan version")
	require.Contains(t, output.String(), "pruned 1 expired and 0 churned tombstones")
}
