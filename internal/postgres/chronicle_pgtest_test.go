//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func chronicleTestSync(t *testing.T, local *db.DB, url string) *Sync {
	t.Helper()
	ctx := t.Context()
	s, err := New(ctx, url, pgPushTestSchema, local, "fixture", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.EnsureSchema(ctx))
	generation, err := local.GetDatabaseID(ctx)
	require.NoError(t, err)
	cfg, err := json.Marshal(chronicleConfig{Mode: "active", Target: s.targetFingerprint, DatabaseID: generation})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(local.Path()+".chronicle.json", cfg, 0600))
	return s
}

func chronicleSave(t *testing.T, d *db.DB, id string, messages ...string) {
	t.Helper()
	row := db.Session{ID: id, Agent: "codex", Project: "fixture", Machine: "local", CreatedAt: "2026-11-01T00:00:00Z", MessageCount: len(messages), UserMessageCount: len(messages)}
	batch := db.SessionBatchWrite{Session: row, ReplaceMessages: true, DataVersion: db.CurrentDataVersion()}
	for i, m := range messages {
		batch.Messages = append(batch.Messages, db.Message{SessionID: id, Ordinal: i, Role: "user", Content: m, ContentLength: len(m), SourceUUID: fmt.Sprintf("u%d", i)})
	}
	_, err := d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{batch})
	require.NoError(t, err)
	snap, err := d.LoadSessionMirrorSnapshot(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, snap.Messages, len(messages))
	for i := range messages {
		require.Equal(t, messages[i], snap.Messages[i].Content)
	}
}

func chronicleRead(t *testing.T, pg *sql.DB, id string) string {
	t.Helper()
	var content string
	require.NoError(t, pg.QueryRowContext(t.Context(), `SELECT coalesce(string_agg(m.content,',' ORDER BY m.ordinal),'')
        FROM sessions s JOIN messages m ON m.session_id=s.id WHERE s.id=$1 AND s.deleted_at IS NULL`, id).Scan(&content))
	return content
}

func TestChronicleLiveBacklog(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local := testDB(t)
	syncer := chronicleTestSync(t, local, testPGSchemaURL(t, pgPushTestSchema))
	const size = 256
	for index := range size {
		chronicleSave(t, local, fmt.Sprintf("session-%03d", index), "archive")
	}
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET sync_marker='2020-01-01T00:00:00.000Z'`)
		return err
	}))
	started := time.Now()
	var commits, fresh, edited int
	var arrival, visible time.Time
	syncer.afterChronicleCommit = func() error {
		commits++
		if commits == 1 {
			chronicleSave(t, local, "fresh", "new")
			chronicleSave(t, local, "session-127", "updated")
			arrival = time.Now()
			return nil
		}
		for _, entry := range syncer.chronicleBatch.entries {
			switch entry.ID {
			case "fresh":
				fresh, visible = commits, time.Now()
			case "session-127":
				edited = commits
			}
		}
		return nil
	}
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	t.Logf("replay %d, elapsed %v, commits %d, fresh %d (%v), edited %d, rewritten %d",
		size, time.Since(started), commits, fresh, visible.Sub(arrival), edited, result.SessionsPushed)
	require.Equal(t, "new", chronicleRead(t, syncer.pg, "fresh"))
	require.Equal(t, "updated", chronicleRead(t, syncer.pg, "session-127"))
	state, err := local.ChronicleState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2*size+1, state.Cursor)
	var cursor int64
	require.NoError(t, syncer.pg.QueryRowContext(ctx, `SELECT cursor_seq FROM chronicle_writers`).Scan(&cursor))
	require.Equal(t, state.Cursor, cursor)
	require.Positive(t, fresh)
	require.Positive(t, edited)
	require.LessOrEqual(t, fresh, 3)
	require.LessOrEqual(t, edited, 3)
	require.Less(t, commits, size/8)
}

func TestChronicleLostAckAndRevocation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	url := testPGSchemaURL(t, pgPushTestSchema)
	d := testDB(t)
	s := chronicleTestSync(t, d, url)
	chronicleSave(t, d, "conversation", "甲")
	ackLost := errors.New("lost response")
	s.afterChronicleCommit = func() error { return ackLost }
	_, err := s.Push(ctx, false, nil)
	require.ErrorIs(t, err, ackLost)
	require.Equal(t, "甲", chronicleRead(t, s.pg, "conversation"))
	// Simulate a restart AND a new message before the retry.
	s = chronicleTestSync(t, d, url)
	chronicleSave(t, d, "conversation", "甲", "乙")
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE chronicle_outbox SET retry_at=0")
		return err
	}))
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, "甲,乙", chronicleRead(t, s.pg, "conversation"))
	var n int
	require.NoError(t, s.pg.QueryRowContext(ctx, "select count(*) from chronicle_receipts").Scan(&n))
	require.Equal(t, 2, n)
	_, err = s.pg.ExecContext(ctx, "UPDATE sessions SET message_count=0 WHERE id='conversation'")
	require.Error(t, err, "a retired writer cannot roll back a claimed session")
	require.NoError(t, d.SoftDeleteSession(ctx, "conversation"))
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Empty(t, chronicleRead(t, s.pg, "conversation"))
	_, err = d.RestoreSession(ctx, "conversation")
	require.NoError(t, err)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, "甲,乙", chronicleRead(t, s.pg, "conversation"))
	chronicleSave(t, d, "conversation", "甲", "改")
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, "甲,改", chronicleRead(t, s.pg, "conversation"))
	state, err := d.ChronicleState(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(5), state.Cursor)
	require.NoError(t, s.pg.QueryRowContext(ctx, "SELECT cursor_seq FROM chronicle_writers").Scan(&n))
	require.Equal(t, 5, n)
	_, err = s.Push(ctx, true, nil)
	require.Error(t, err)
	require.NoError(t, os.Remove(d.Path()+".chronicle.json"))
	_, err = s.Push(ctx, false, nil)
	require.ErrorIs(t, err, db.ErrChronicleIdentity)
}

func TestChroniclePriorityAndCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	s := chronicleTestSync(t, d, testPGSchemaURL(t, pgPushTestSchema))
	for i := 0; i < 23; i++ {
		chronicleSave(t, d, fmt.Sprintf("old-%02d", i), "archive")
	}
	state, err := d.StartChronicle(ctx, s.targetFingerprint)
	require.NoError(t, err)
	chronicleSave(t, d, "recent", "active")
	var checked bool
	s.afterChronicleCommit = func() error {
		if !checked {
			checked = true
			require.Equal(t, "active", chronicleRead(t, s.pg, "recent"))
			require.Empty(t, chronicleRead(t, s.pg, "old-00"))
			var cursor int
			require.NoError(t, s.pg.QueryRowContext(ctx, "SELECT cursor_seq FROM chronicle_writers").Scan(&cursor))
			require.Zero(t, cursor)
			chronicleSave(t, d, "recent", "active", "new")
		}
		return nil
	}
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.True(t, checked)
	require.Equal(t, "active,new", chronicleRead(t, s.pg, "recent"))
	rest, err := d.ChronicleCount(ctx)
	require.NoError(t, err)
	require.Zero(t, rest)
	state, err = d.ChronicleState(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(25), state.Cursor)
	_, err = s.pg.ExecContext(ctx, "UPDATE chronicle_writers SET active=false")
	require.NoError(t, err)
	chronicleSave(t, d, "recent", "wrong")
	_, err = s.Push(ctx, false, nil)
	require.ErrorIs(t, err, db.ErrChronicleIdentity)
	require.Equal(t, "active,new", chronicleRead(t, s.pg, "recent"))
}

func TestChroniclePageReservesBoundedCatchup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local := testDB(t)
	chronicleSave(t, local, "old", "archive")
	s := chronicleTestSync(t, local, testPGSchemaURL(t, pgPushTestSchema))
	_, err := local.StartChronicle(ctx, s.targetFingerprint)
	require.NoError(t, err)
	chronicleSave(t, local, "recent", "live")
	page, err := s.chroniclePage(ctx, 4, 0)
	require.NoError(t, err)
	require.NotEmpty(t, page)
	require.Equal(t, "recent", page[0].ID)
	page, err = s.chroniclePage(ctx, 7, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "old", page[0].ID)
	page, err = s.chroniclePage(ctx, 8, 0)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, "recent", page[0].ID)
	_, err = s.PushWithOptions(ctx, storage.PushOptions{SkipMaintenance: true}, nil)
	require.NoError(t, err)
	state, err := local.ChronicleState(ctx)
	require.NoError(t, err)
	key := "chronicle_maintenance_v1:" + state.Generation
	stamp, err := s.effectiveSyncState().GetSyncState(ctx, key)
	require.NoError(t, err)
	require.Empty(t, stamp)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	stamp, err = s.effectiveSyncState().GetSyncState(ctx, key)
	require.NoError(t, err)
	require.NotEmpty(t, stamp)
}

func TestChronicleSparseCorrection(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local := testDB(t)
	s := chronicleTestSync(t, local, testPGSchemaURL(t, pgPushTestSchema))
	text := make([]string, 150)
	for i := range text {
		text[i] = fmt.Sprintf("msg;%d|", i)
	}
	write := func() int {
		chronicleSave(t, local, "long", text...)
		r, err := s.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Equal(t, strings.Join(text, ","), chronicleRead(t, s.pg, "long"))
		return r.MessagesPushed
	}
	version := func() string {
		var v string
		require.NoError(t, s.pg.QueryRowContext(ctx, "SELECT xmin::text FROM messages WHERE session_id='long' AND ordinal=100").Scan(&v))
		return v
	}
	require.Equal(t, 150, write())
	before := version()
	text[2] = "early edit"
	text = append(text, "extra")
	require.Equal(t, 2, write())
	require.Equal(t, before, version())
	text = text[:130]
	text[1] = "first"
	require.Equal(t, 129, write())
	_, err := (&Store{pg: s.pg}).PinMessage(ctx, "long", 100, new("retained"))
	require.NoError(t, err)
	text[0] = "before pin"
	require.Equal(t, 130, write())
	var count int
	require.NoError(t, s.pg.QueryRowContext(ctx, "SELECT count(*) FROM pinned_messages WHERE session_id='long' AND message_id=100").Scan(&count))
	require.Equal(t, 1, count)
}

func TestChronicleRefusesAmbiguousReplay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	s := chronicleTestSync(t, d, testPGSchemaURL(t, pgPushTestSchema))
	chronicleSave(t, d, "same", "content")
	s.afterChronicleCommit = func() error { return errors.New("dropped") }
	_, err := s.Push(ctx, false, nil)
	require.Error(t, err)
	state, err := d.ChronicleState(ctx)
	require.NoError(t, err)
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "update chronicle_outbox set retry_at=0,digest='bad'")
		return err
	}))
	rows, err := d.ChroniclePending(ctx, "baseline", 1)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	ok, err := s.recoverReceipt(ctx, *state, rows[0])
	require.ErrorIs(t, err, errChronicleConflict)
	require.False(t, ok)
	require.Equal(t, "content", chronicleRead(t, s.pg, "same"))
	other := chronicleTestSync(t, testDB(t), testPGURL(t))
	chronicleSave(t, other.local, "same", "different owner")
	_, err = other.Push(ctx, false, nil)
	require.ErrorIs(t, err, errChronicleConflict)
	require.Equal(t, "content", chronicleRead(t, s.pg, "same"))
	interrupted, cancel := context.WithTimeout(ctx, time.Nanosecond)
	cancel()
	_, err = s.Push(interrupted, false, nil)
	require.Error(t, err)
}

func TestChronicleRestoredEpochAndReconciledHandoff(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	s := chronicleTestSync(t, d, testPGSchemaURL(t, pgPushTestSchema))
	chronicleSave(t, d, "original", "before")
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	state, err := d.ChronicleState(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, state.RemoteEpoch)
	require.ErrorIs(t, d.BindChronicleEpoch(ctx, *state, "another"), db.ErrChronicleIdentity)
	_, err = s.pg.ExecContext(ctx, "UPDATE chronicle_clock SET epoch='restored'")
	require.NoError(t, err)
	chronicleSave(t, d, "original", "after")
	_, err = s.Push(ctx, false, nil)
	require.ErrorIs(t, err, db.ErrChronicleIdentity)
	require.Equal(t, "before", chronicleRead(t, s.pg, "original"))
	_, err = s.pg.ExecContext(ctx, "UPDATE chronicle_clock SET epoch=$1", state.RemoteEpoch)
	require.NoError(t, err)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, "after", chronicleRead(t, s.pg, "original"))
	cfg, err := json.Marshal(chronicleConfig{Mode: "legacy", Target: s.targetFingerprint, DatabaseID: state.DatabaseID})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(d.Path()+".chronicle.json", cfg, 0600))
	_, err = s.Push(ctx, false, nil)
	require.ErrorIs(t, err, db.ErrChronicleIdentity)
	_, err = s.pg.ExecContext(ctx, "UPDATE chronicle_writers SET active=false")
	require.NoError(t, err)
	chronicleSave(t, d, "later", "after handoff")
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, "after", chronicleRead(t, s.pg, "original"))
	require.Equal(t, "after handoff", chronicleRead(t, s.pg, "later"))
	queued, err := d.ChronicleCount(ctx)
	require.NoError(t, err)
	require.NotZero(t, queued)
}
