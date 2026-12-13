//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestChronicleConcurrentEditRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local := testDB(t)
	s := chronicleTestSync(t, local, testPGSchemaURL(t, pgPushTestSchema))
	chronicleSave(t, local, "changing", "before")
	st, err := local.StartChronicle(ctx, s.targetFingerprint)
	require.NoError(t, err)
	pending, err := local.ChroniclePending(ctx, "baseline", 1)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	q := pending[0]
	stale, err := s.chronicleSuperseded(ctx, q)
	require.NoError(t, err)
	require.False(t, stale)
	chronicleSave(t, local, "changing", "after", "edit")
	_, _, err = s.chronicleDeliver(ctx, *st, pending, "", nil)
	require.ErrorIs(t, err, db.ErrChronicleChanged)
	stale, err = s.chronicleSuperseded(ctx, q)
	require.NoError(t, err)
	require.True(t, stale)
	var races chronicleRaces
	for range 4 {
		require.True(t, races.retry(q.Seq))
	}
	require.False(t, races.retry(q.Seq))
	require.True(t, races.retry(q.Seq+1))
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, "after,edit", chronicleRead(t, s.pg, "changing"))
	var n int
	require.NoError(t, s.pg.QueryRowContext(ctx, "SELECT count(*) FROM chronicle_receipts").Scan(&n))
	require.Equal(t, 1, n)
}

func TestChronicleInvalidGapPreservesProgress(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local := testDB(t)
	s := chronicleTestSync(t, local, testPGSchemaURL(t, pgPushTestSchema))
	_, err := local.StartChronicle(ctx, s.targetFingerprint)
	require.NoError(t, err)
	chronicleSave(t, local, "bad", "original")
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET message_count=2 WHERE id='bad'")
		return err
	}))
	chronicleSave(t, local, "good", "independent")
	res, err := s.Push(ctx, false, nil)
	require.ErrorIs(t, err, errChronicleInvalid)
	var advanced interface{ ChronicleAcknowledged() bool }
	require.ErrorAs(t, err, &advanced)
	require.True(t, advanced.ChronicleAcknowledged())
	require.EqualValues(t, 1, res.SessionsPushed)
	require.Equal(t, "independent", chronicleRead(t, s.pg, "good"))
	state, err := local.ChronicleState(ctx)
	require.NoError(t, err)
	require.Zero(t, state.Cursor)
	var n int
	require.NoError(t, local.Reader().QueryRow(ctx, "SELECT count(*) FROM chronicle_outbox WHERE failure='invalid' AND attempts>0").Scan(&n))
	require.Equal(t, 1, n)
	_, err = s.Push(ctx, false, nil)
	require.Error(t, err)
	require.False(t, errors.As(err, &advanced))
	chronicleSave(t, local, "bad", "corrected", "second")
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	state, err = local.ChronicleState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, state.Cursor)
}

func TestChronicleHonorsExistingExclusions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local := testDB(t)
	s := chronicleTestSync(t, local, testPGSchemaURL(t, pgPushTestSchema))
	require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO excluded_sessions(id) VALUES('already-forgotten')")
		return err
	}))
	chronicleSave(t, local, "withheld", "must not upload")
	chronicleSave(t, local, "ordinary", "approved conversation")
	_, err := s.pg.ExecContext(ctx, "INSERT INTO excluded_sessions(id) VALUES('withheld')")
	require.NoError(t, err)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Empty(t, chronicleRead(t, s.pg, "withheld"))
	require.Equal(t, "approved conversation", chronicleRead(t, s.pg, "ordinary"))
	var count int
	require.NoError(t, s.pg.QueryRowContext(ctx, "SELECT count(*) FROM chronicle_versions WHERE op='delete'").Scan(&count))
	require.Equal(t, 2, count)
	require.NoError(t, local.Reader().QueryRow(ctx, "SELECT count(*) FROM chronicle_versions WHERE op='delete'").Scan(&count))
	require.Equal(t, 2, count)
	chronicleSave(t, local, "withheld", "another revision")
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Empty(t, chronicleRead(t, s.pg, "withheld"))
	require.NoError(t, s.pg.QueryRowContext(ctx, "SELECT count(*) FROM chronicle_receipts WHERE revoked").Scan(&count))
	require.Equal(t, 2, count)
}

func TestChronicleRestoreSupersededBeforeCommit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local := testDB(t)
	s := chronicleTestSync(t, local, testPGSchemaURL(t, pgPushTestSchema))
	chronicleSave(t, local, "restore", "initial")
	_, err := s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.NoError(t, local.SoftDeleteSession(ctx, "restore"))
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	_, err = local.RestoreSession(ctx, "restore")
	require.NoError(t, err)
	e, err := local.ChroniclePending(ctx, "live", 1)
	require.NoError(t, err)
	require.Len(t, e, 1)
	e[0].Digest = "sealed-but-unsent"
	st, err := local.ChronicleState(ctx)
	require.NoError(t, err)
	require.NoError(t, local.SealChronicle(ctx, *st, e))
	chronicleSave(t, local, "restore", "corrected")
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Equal(t, "corrected", chronicleRead(t, s.pg, "restore"))
	var op string
	require.NoError(t, s.pg.QueryRowContext(ctx, "SELECT op FROM chronicle_versions WHERE session_id='restore'").Scan(&op))
	require.Equal(t, "restore", op)
}

func TestChronicleDrainsLongGapAndRejectsRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local := testDB(t)
	s := chronicleTestSync(t, local, testPGSchemaURL(t, pgPushTestSchema))
	chronicleSave(t, local, "first", "new version")
	st, err := local.StartChronicle(ctx, s.targetFingerprint)
	require.NoError(t, err)
	marker, err := s.pushMarkerID(ctx)
	require.NoError(t, err)
	require.NoError(t, s.initChronicle(ctx, *st, marker))
	_, err = s.pg.ExecContext(ctx, `INSERT INTO chronicle_receipts
        SELECT $1,n,'held','hash','absent','0',true,false,1,n,now()
        FROM generate_series(2,9000)n`, st.Generation)
	require.NoError(t, err)
	_, err = s.pg.ExecContext(ctx, "UPDATE chronicle_clock SET commit_seq=1;UPDATE chronicle_writers SET high_seq=9000,last_commit=1")
	require.NoError(t, err)
	_, err = s.Push(ctx, false, nil)
	require.NoError(t, err)
	var cursor int
	require.NoError(t, s.pg.QueryRowContext(ctx, "SELECT cursor_seq FROM chronicle_writers").Scan(&cursor))
	require.Equal(t, 9000, cursor)
	_, err = s.pg.ExecContext(ctx, "UPDATE chronicle_writers SET last_commit=0")
	require.NoError(t, err)
	_, err = s.Push(ctx, false, nil)
	require.ErrorIs(t, err, db.ErrChronicleIdentity)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.Push(stopped, false, nil)
	require.True(t, errors.Is(err, context.Canceled))
}
