package db

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

//go:embed chronicle.sql
var chronicleSchema string

var ErrChronicleChanged = errors.New("chronicle source changed before sealing")
var ErrChronicleIdentity = errors.New("chronicle archive or target changed; reconcile before resuming")

type ChronicleConfig struct {
	Mode             string `json:"mode"`
	Target           string `json:"target"`
	DatabaseID       string `json:"database_id"`
	WatchDebounceMS  int    `json:"watch_debounce_ms,omitempty"`
	WatchIntervalSec int    `json:"watch_interval_sec,omitempty"`
}

func (d *DB) ChronicleConfig() (ChronicleConfig, error) {
	return ReadChronicleConfig(d.Path())
}

func ReadChronicleConfig(path string) (ChronicleConfig, error) {
	var cfg ChronicleConfig
	data, err := os.ReadFile(path + ".chronicle.json")
	if err != nil {
		return cfg, err
	}
	err = json.Unmarshal(data, &cfg)
	return cfg, err
}

// ChroniclePublishing is only a scheduling hint. The pusher independently
// checks the target, local generation and remote writer before any write.
func (d *DB) ChroniclePublishing(ctx context.Context) bool {
	cfg, err := d.ChronicleConfig()
	if err != nil || cfg.Mode != "active" || cfg.Target == "" || cfg.DatabaseID == "" {
		return false
	}
	id, err := d.GetDatabaseID(ctx)
	return err == nil && cfg.DatabaseID == id
}

type ChronicleState struct {
	Target, ArchiveID, DatabaseID, Generation string
	RemoteEpoch                               string
	Cursor, LastCommit                        int64
}

// ChronicleEntry contains no transcript. A nonce changes on every unsealed
// edit; a sealed edit always generates a new entry behind this one.
type ChronicleEntry struct {
	Seq, Nonce, Parent, Commit               int64
	ID, Revision, Op, Lane, Digest           string
	Later, Excluded, Skipped, Revoked, Pages bool
}

func (d *DB) ChronicleState(ctx context.Context) (*ChronicleState, error) {
	var found bool
	if err := d.getReader().QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='chronicle_state')`).Scan(&found); err != nil || !found {
		return nil, err
	}
	var state ChronicleState
	err := d.getReader().QueryRow(ctx, `SELECT target,archive_id,database_id,generation,cursor_seq,last_commit,remote_epoch FROM chronicle_state WHERE id=1`).
		Scan(&state.Target, &state.ArchiveID, &state.DatabaseID, &state.Generation, &state.Cursor, &state.LastCommit, &state.RemoteEpoch)
	if err != nil {
		return nil, err
	}
	return &state, nil
}

// BindChronicleEpoch pins this journal to one lifetime of the NAS replica.
// A restore with a new epoch requires an explicit reconciliation, even when
// an unrelated producer has already advanced the global counter.
func (d *DB) BindChronicleEpoch(ctx context.Context, state ChronicleState, epoch string) error {
	if epoch == "" {
		return ErrChronicleIdentity
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		if err := checkChronicleTx(ctx, tx, state.Target, state.Generation); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE chronicle_state SET remote_epoch=?
			WHERE id=1 AND (remote_epoch=? OR (remote_epoch='' AND last_commit=0))`, epoch, epoch)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrChronicleIdentity
		}
		return nil
	})
}

// StartChronicle installs capture and queues pre-existing IDs in the same
// short transaction. It never reads message bodies or touches old cursors.
func (d *DB) StartChronicle(ctx context.Context, target string) (*ChronicleState, error) {
	if target == "" {
		return nil, ErrChronicleIdentity
	}
	err := d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, chronicleSchema); err != nil {
			return fmt.Errorf("installing chronicle journal: %w", err)
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO chronicle_state(id,target,archive_id,database_id)
            VALUES(1,?,(SELECT value FROM archive_metadata WHERE key='archive_id'),
                     (SELECT value FROM archive_metadata WHERE key='database_id')) ON CONFLICT(id) DO NOTHING`, target)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return checkChronicleTx(ctx, tx, target, "")
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO chronicle_outbox(session_id,revision,op,lane)
			SELECT id,'0','delete','baseline' FROM excluded_sessions WHERE id NOT IN (SELECT id FROM sessions)`); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO chronicle_outbox(session_id,revision,op,lane)
            SELECT id,transcript_revision,CASE WHEN deleted_at IS NULL THEN 'upsert' ELSE 'delete' END,'baseline'
            FROM sessions ORDER BY sync_marker DESC`)
		return err
	})
	if err != nil {
		return nil, err
	}
	return d.ChronicleState(ctx)
}

func checkChronicleTx(ctx context.Context, tx *sql.Tx, target, generation string) error {
	var ok bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chronicle_state
      WHERE id=1 AND target=? AND (?='' OR generation=?)
      AND archive_id=(SELECT value FROM archive_metadata WHERE key='archive_id')
      AND database_id=(SELECT value FROM archive_metadata WHERE key='database_id'))`, target, generation, generation).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrChronicleIdentity
	}
	return nil
}

// ChroniclePending reads a bounded window. A blocked session cannot hold
// back newer, independent conversations. Work for one ID stays in order.
func (d *DB) ChroniclePending(ctx context.Context, lane string, limit int) ([]ChronicleEntry, error) {
	return d.chroniclePending(ctx, lane, limit, false)
}

func (d *DB) ChronicleLivePage(ctx context.Context, limit int, prioritize bool) ([]ChronicleEntry, error) {
	oldest, err := d.ChroniclePending(ctx, "live", limit)
	if err != nil || !prioritize || len(oldest) <= 4 {
		return oldest, err
	}
	recent, err := d.chroniclePending(ctx, "live", 8, true)
	if err != nil {
		return nil, err
	}
	slices.Reverse(recent)
	seen := make(map[string]bool, len(recent))
	for _, entry := range recent {
		seen[entry.ID] = true
	}
	for _, entry := range oldest {
		if !seen[entry.ID] {
			recent = append(recent, entry)
		}
	}
	return recent[:min(limit, len(recent))], nil
}

func (d *DB) chroniclePending(ctx context.Context, lane string, limit int, recent bool) ([]ChronicleEntry, error) {
	if (lane != "live" && lane != "baseline") || limit < 1 || limit > 128 {
		return nil, errors.New("invalid chronicle page")
	}
	filter := ""
	if recent {
		filter = ` AND o.source_seq IN (
			SELECT source_seq FROM (SELECT source_seq FROM chronicle_outbox WHERE lane='live' ORDER BY source_seq DESC LIMIT 4)
			UNION
			SELECT (SELECT min(source_seq) FROM chronicle_outbox WHERE session_id=hot.id)
			FROM (SELECT id FROM sessions ORDER BY sync_marker DESC LIMIT 4) hot
		)`
	}
	excluded := strings.ReplaceAll(sessionExcludedQuery, "?1", "o.session_id")
	rows, err := d.getReader().Query(ctx, `SELECT o.source_seq,o.session_id,o.revision,o.op,o.lane,o.nonce,o.digest,
        COALESCE(v.source_seq,0),
        EXISTS(SELECT 1 FROM chronicle_outbox n WHERE n.session_id=o.session_id AND n.source_seq>o.source_seq),
        (`+excluded+`),
        EXISTS(SELECT 1 FROM excluded_sessions e WHERE e.id=o.session_id AND e.include_codex_pages)
        FROM chronicle_outbox o LEFT JOIN chronicle_versions v ON v.session_id=o.session_id
        WHERE o.lane=? AND o.retry_at<=unixepoch()`+filter+`
          AND NOT EXISTS(SELECT 1 FROM chronicle_outbox b WHERE b.session_id=o.session_id AND b.source_seq<o.source_seq)
        ORDER BY o.source_seq LIMIT ?`, lane, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChronicleEntry
	for rows.Next() {
		var q ChronicleEntry
		if err := rows.Scan(&q.Seq, &q.ID, &q.Revision, &q.Op, &q.Lane, &q.Nonce, &q.Digest, &q.Parent, &q.Later, &q.Excluded, &q.Pages); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

func (d *DB) ChronicleCount(ctx context.Context) (int, error) {
	var n int
	err := d.getReader().QueryRow(ctx, `SELECT count(*) FROM chronicle_outbox`).Scan(&n)
	return n, err
}

// SealChronicle is a compare-and-swap. A producer that raced snapshot
// preparation wins, and the stale package never leaves this machine.
func (d *DB) SealChronicle(ctx context.Context, state ChronicleState, entries []ChronicleEntry) error {
	return d.Update(ctx, func(tx *sql.Tx) error {
		if err := checkChronicleTx(ctx, tx, state.Target, state.Generation); err != nil {
			return err
		}
		for _, q := range entries {
			if q.Digest == "" {
				return ErrChronicleChanged
			}
			res, err := tx.ExecContext(ctx, `UPDATE chronicle_outbox SET digest=?
                WHERE source_seq=? AND nonce=? AND session_id=? AND revision=? AND op=? AND (digest='' OR digest=?)
                AND EXISTS(SELECT 1 FROM chronicle_outbox WHERE session_id=? AND source_seq>?)=?`,
				q.Digest, q.Seq, q.Nonce, q.ID, q.Revision, q.Op, q.Digest, q.ID, q.Seq, q.Later)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return ErrChronicleChanged
			}
		}
		return nil
	})
}

// AckChronicle moves only the exact receipt into the visible set. If seq 3
// finishes before seq 2, the continuous cursor stays at 1 until 2 is resolved.
func (d *DB) AckChronicle(ctx context.Context, state ChronicleState, entries []ChronicleEntry) error {
	if len(entries) == 0 {
		return nil
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		if err := checkChronicleTx(ctx, tx, state.Target, state.Generation); err != nil {
			return err
		}
		var latest int64
		for _, q := range entries {
			if q.Commit <= 0 || q.Digest == "" {
				return ErrChronicleChanged
			}
			res, err := tx.ExecContext(ctx, `DELETE FROM chronicle_outbox WHERE source_seq=? AND session_id=? AND nonce=? AND digest=? AND op=? AND revision=?`, q.Seq, q.ID, q.Nonce, q.Digest, q.Op, q.Revision)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return ErrChronicleChanged
			}
			if q.Skipped && q.Op == "restore" {
				// The restore was sealed but lost its body to a newer edit
				// before reaching the server. Preserve that explicit intent.
				if _, err = tx.ExecContext(ctx, `UPDATE chronicle_outbox SET op='restore',nonce=nonce+1
					WHERE source_seq=(SELECT min(source_seq) FROM chronicle_outbox WHERE session_id=?)
					AND op='upsert' AND digest=''`, q.ID); err != nil {
					return err
				}
			}
			if !q.Skipped {
				op := q.Op
				if q.Revoked {
					op = "delete"
				}
				res, err = tx.ExecContext(ctx, `INSERT INTO chronicle_versions(session_id,source_seq,revision,op,commit_seq,digest)
                    VALUES(?,?,?,?,?,?) ON CONFLICT(session_id) DO UPDATE SET source_seq=excluded.source_seq,revision=excluded.revision,
                    op=excluded.op,commit_seq=excluded.commit_seq,digest=excluded.digest
                    WHERE chronicle_versions.source_seq<excluded.source_seq AND chronicle_versions.commit_seq<excluded.commit_seq`,
					q.ID, q.Seq, q.Revision, op, q.Commit, q.Digest)
				if err != nil {
					return err
				}
				if n, err := res.RowsAffected(); err != nil || n != 1 {
					return ErrChronicleIdentity
				}
			}
			latest = max(latest, q.Commit)
		}
		_, err := tx.ExecContext(ctx, `UPDATE chronicle_state SET last_ack=strftime('%Y-%m-%dT%H:%M:%fZ','now'),
            last_commit=max(last_commit,?),cursor_seq=coalesce((SELECT min(source_seq)-1 FROM chronicle_outbox),
            (SELECT seq FROM sqlite_sequence WHERE name='chronicle_outbox'),0) WHERE id=1`, latest)
		return err
	})
}

// DelayChronicle persists only bounded error classes, never SQL, credentials
// or transcript data. A new edit can release an unsealed job immediately.
func (d *DB) DelayChronicle(ctx context.Context, state ChronicleState, q ChronicleEntry, reason string) error {
	switch reason {
	case "remote", "conflict", "invalid", "identity":
	default:
		return errors.New("invalid chronicle error class")
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		if err := checkChronicleTx(ctx, tx, state.Target, state.Generation); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE chronicle_outbox SET attempts=attempts+1,failure=?,
            retry_at=unixepoch()+min(600,(1 << min(attempts,10))) WHERE source_seq=? AND nonce=?`, reason, q.Seq, q.Nonce)
		return err
	})
}
