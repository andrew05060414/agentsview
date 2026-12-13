package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChronicleQueue(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	save := func(id string, n int) {
		_, err := d.WriteSessionBatchAtomic(ctx, []SessionBatchWrite{messageCountWrite(id, n)})
		require.NoError(t, err)
	}
	save("a", 1)
	state, err := d.StartChronicle(ctx, "test")
	require.NoError(t, err)
	again, err := d.StartChronicle(ctx, "test")
	require.NoError(t, err)
	require.Equal(t, state, again)
	_, err = d.StartChronicle(ctx, "wrong")
	require.ErrorIs(t, err, ErrChronicleIdentity)
	pending := func(lane string) []ChronicleEntry {
		q, err := d.ChroniclePending(ctx, lane, 10)
		require.NoError(t, err)
		return q
	}
	require.Len(t, pending("baseline"), 1)
	save("a", 2)
	require.Empty(t, pending("baseline"))
	q := pending("live")
	require.Len(t, q, 1)
	require.Equal(t, int64(1), q[0].Seq)
	save("a", 3)
	q[0].Digest = "stale"
	require.ErrorIs(t, d.SealChronicle(ctx, *state, q), ErrChronicleChanged)
	q = pending("live")
	q[0].Digest = "first"
	require.NoError(t, d.SealChronicle(ctx, *state, q))
	save("b", 1)
	save("a", 4)
	ready := pending("live")
	require.Len(t, ready, 2)
	require.True(t, ready[0].Later)
	require.Equal(t, "first", ready[0].Digest)
	b := ready[1]
	b.Digest = "second"
	require.NoError(t, d.SealChronicle(ctx, *state, []ChronicleEntry{b}))
	b.Commit = 1
	require.NoError(t, d.AckChronicle(ctx, *state, []ChronicleEntry{b}))
	state, err = d.ChronicleState(ctx)
	require.NoError(t, err)
	require.Zero(t, state.Cursor)
	q[0].Commit = 2
	require.NoError(t, d.AckChronicle(ctx, *state, q))
	state, err = d.ChronicleState(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(2), state.Cursor)
	require.Equal(t, int64(3), pending("live")[0].Seq)
	require.Equal(t, int64(1), pending("live")[0].Parent)
	require.ErrorIs(t, d.AckChronicle(ctx, *state, q), ErrChronicleChanged)
	require.NoError(t, d.DelayChronicle(ctx, *state, pending("live")[0], "remote"))
	require.Empty(t, pending("live"))
	save("a", 5)
	require.Len(t, pending("live"), 1)
}

func TestChronicleAtomicCapture(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	state, err := d.StartChronicle(ctx, "test")
	require.NoError(t, err)
	sentinel := errors.New("rollback")
	err = d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,project) VALUES('rollback','app')`)
		require.NoError(t, err)
		n := 0
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM chronicle_outbox`).Scan(&n))
		require.Equal(t, 1, n)
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	n, err := d.ChronicleCount(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	q := func() ChronicleEntry {
		entries, err := d.ChroniclePending(ctx, "live", 2)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		return entries[0]
	}
	_, err = d.WriteSessionBatchAtomic(ctx, []SessionBatchWrite{messageCountWrite("sample", 1)})
	require.NoError(t, err)
	require.NoError(t, d.SoftDeleteSession(ctx, "sample"))
	_, err = d.RestoreSession(ctx, "sample")
	require.NoError(t, err)
	for i, op := range []string{"upsert", "delete", "restore"} {
		e := q()
		require.Equal(t, op, e.Op)
		require.Equal(t, int64(i+1), e.Seq)
		e.Digest = op
		e.Commit = e.Seq
		require.NoError(t, d.SealChronicle(ctx, *state, []ChronicleEntry{e}))
		require.NoError(t, d.AckChronicle(ctx, *state, []ChronicleEntry{e}))
	}
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id='sample'`)
		return err
	}))
	require.Equal(t, "absent", q().Op)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = d.ChroniclePending(cancelled, "live", 1)
	require.ErrorIs(t, err, context.Canceled)
}
