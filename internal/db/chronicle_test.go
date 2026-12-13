package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChronicleLivePageRetainsDeletionOrder(t *testing.T) {
	for _, backlog := range []int{32, 13870} {
		t.Run(fmt.Sprint(backlog), func(t *testing.T) {
			ctx := t.Context()
			local := testDB(t)
			state, err := local.StartChronicle(ctx, "fixture")
			require.NoError(t, err)
			require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `WITH RECURSIVE ids(n) AS (
					VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n<?)
					INSERT INTO chronicle_outbox(session_id,revision,op)
					SELECT 'old-'||n,'1','upsert' FROM ids`, backlog)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO chronicle_outbox(session_id,revision,op,retry_at)
					VALUES('held','1','delete',unixepoch()+600),('held','2','restore',0),
					      ('ordered','1','delete',0),('ordered','2','restore',0),('new','1','upsert',0)`)
				return err
			}))
			oldest, err := local.ChronicleLivePage(ctx, 32, false)
			require.NoError(t, err)
			require.Len(t, oldest, 32)
			require.Equal(t, "old-1", oldest[0].ID)
			priority, err := local.ChronicleLivePage(ctx, 32, true)
			require.NoError(t, err)
			require.Len(t, priority, 32)
			require.Equal(t, "new", priority[0].ID)
			require.Equal(t, "ordered", priority[1].ID)
			require.Equal(t, "delete", priority[1].Op)
			require.True(t, priority[1].Later)
			require.Equal(t, "old-1", priority[2].ID)
			for index := range priority {
				require.NotEqual(t, "held", priority[index].ID)
				priority[index].Digest = "fixture"
				priority[index].Commit = 1
			}
			require.NoError(t, local.SealChronicle(ctx, *state, priority))
			require.NoError(t, local.AckChronicle(ctx, *state, priority))
			state, err = local.ChronicleState(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 30, state.Cursor)
			next, err := local.ChronicleLivePage(ctx, 32, true)
			require.NoError(t, err)
			var restored bool
			for _, entry := range next {
				if entry.ID == "ordered" {
					restored = true
					require.Equal(t, "restore", entry.Op)
					require.Equal(t, priority[1].Seq, entry.Parent)
				}
			}
			require.True(t, restored)
		})
	}
}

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
