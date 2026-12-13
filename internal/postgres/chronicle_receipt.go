package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"go.kenn.io/agentsview/internal/db"
)

func (s *Sync) recoverReceipt(ctx context.Context, state db.ChronicleState, q db.ChronicleEntry) (bool, error) {
	var id, digest, op, revision string
	err := s.pg.QueryRowContext(ctx, `SELECT r.session_id,r.digest,r.op,r.revision,r.commit_seq,r.skipped,r.revoked
        FROM chronicle_receipts r JOIN chronicle_writers w USING(generation)
        WHERE r.generation=$1 AND r.source_seq=$2 AND w.active AND w.archive_id=$3 AND w.database_id=$4
        AND w.last_commit>=$5`, state.Generation, q.Seq, state.ArchiveID, state.DatabaseID, state.LastCommit).
		Scan(&id, &digest, &op, &revision, &q.Commit, &q.Skipped, &q.Revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if id != q.ID || digest != q.Digest || op != q.Op || revision != q.Revision {
		return false, errChronicleConflict
	}
	return true, s.local.AckChronicle(ctx, state, []db.ChronicleEntry{q})
}

func (b *chronicleBatch) begin(ctx context.Context, tx *sql.Tx) error {
	st := b.state
	var writer string
	err := tx.QueryRowContext(ctx, `SELECT set_config('chronicle.writer',generation,true)
        FROM chronicle_writers WHERE generation=$1 AND archive_id=$2 AND database_id=$3 AND owner_marker=$4
            AND active AND last_commit>=$5 AND EXISTS (SELECT 1 FROM chronicle_clock WHERE id=1 AND epoch=$6)
            FOR UPDATE`, st.Generation, st.ArchiveID, st.DatabaseID, b.marker, st.LastCommit, st.RemoteEpoch).Scan(&writer)
	if errors.Is(err, sql.ErrNoRows) {
		return db.ErrChronicleIdentity
	}
	if err != nil {
		return err
	}
	if writer != st.Generation {
		return db.ErrChronicleIdentity
	}
	ids := make([]string, 0, len(b.entries))
	byID := make(map[string]db.ChronicleEntry, len(b.entries))
	for _, q := range b.entries {
		ids = append(ids, q.ID)
		byID[q.ID] = q
	}
	// Row ownership, account and parent revision must agree BEFORE any
	// write. The same raw ID from two independent accounts is a conflict.
	rows, err := tx.QueryContext(ctx, `SELECT k.id,coalesce(v.generation,''),coalesce(v.source_seq,0),coalesce(v.op,''),
        coalesce(s.owner_marker,''),coalesce(s.source_archive_id,''),coalesce(s.agent,''),coalesce(s.account,''),
        coalesce(s.transcript_revision,''),coalesce(v.digest,''),s.source_deleted_at IS NOT NULL,
        coalesce(s.source_database_generation,''),coalesce(s.message_count,0)
        FROM unnest($1::text[]) k(id) LEFT JOIN chronicle_versions v ON v.session_id=k.id LEFT JOIN sessions s ON s.id=k.id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, gen, priorOp, owner, archive, agent, account, rev, priorDigest, database string
		var oldSeq int64
		var sourceDeleted bool
		var count int
		if err = rows.Scan(&id, &gen, &oldSeq, &priorOp, &owner, &archive, &agent, &account, &rev, &priorDigest, &sourceDeleted, &database, &count); err != nil {
			return err
		}
		q := byID[id]
		if q.Skipped {
			continue
		}
		if oldSeq != q.Parent || oldSeq >= q.Seq || (gen != "" && gen != st.Generation) ||
			(owner != "" && owner != b.marker) || (archive != "" && archive != st.ArchiveID) {
			return fmt.Errorf("%w: parent or owner", errChronicleConflict)
		}
		if q.Op == "delete" {
			continue
		}
		if (priorOp == "delete" || sourceDeleted) && q.Op != "restore" {
			b.barriers[id] = true
		}
		snap := b.snapshots[id]
		if snap == nil {
			return errChronicleInvalid
		}
		sess := snap.Session
		if (agent != "" && agent != sess.Agent) || (account != "" && account != sess.Account) {
			return fmt.Errorf("%w: source identity", errChronicleConflict)
		}
		if old, err := strconv.ParseInt(rev, 10, 64); err == nil && database == st.DatabaseID {
			if next, err := strconv.ParseInt(q.Revision, 10, 64); err == nil && old > next {
				return fmt.Errorf("%w: revision regression", errChronicleConflict)
			}
		}
		// Only skip work when the previous V3 receipt attests the complete
		// payload, including delegated fields. Header similarity isn't proof.
		b.unchanged[id] = priorDigest == q.Digest && priorOp == q.Op && rev == q.Revision &&
			database == st.DatabaseID && owner == b.marker && count == sess.MessageCount
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, q := range b.entries {
		if q.Op != "delete" || q.Skipped {
			continue
		}
		// A hard deletion is retained as a tombstone, never inferred from
		// a missing file. Keep any stricter NAS-local curation in place.
		if _, err = tx.ExecContext(ctx, `UPDATE sessions SET deleted_at=coalesce(deleted_at,now()),
             source_deleted_at=coalesce(source_deleted_at,now()),updated_at=now()
             WHERE id=$1 AND source_archive_id=$2 AND owner_marker=$3 AND source_deleted_at IS NULL`, q.ID, st.ArchiveID, b.marker); err != nil {
			return err
		}
	}
	return nil
}

func (b *chronicleBatch) visible(ctx context.Context, tx *sql.Tx, rows []db.Session, machine string, legacy []string) ([]db.Session, error) {
	excluded, err := readPGExcludedSessionIDs(ctx, tx, slices.Values(rows), b.marker, machine, legacy)
	if err != nil {
		return nil, err
	}
	kept := make([]db.Session, 0, len(rows))
	for _, row := range rows {
		if hasPGExcludedSessionID(pgSessionTombstoneIDs(row), excluded) {
			for i := range b.entries {
				if b.entries[i].ID == row.ID {
					b.entries[i].Revoked = true
				}
			}
			continue
		}
		if b.barriers[row.ID] {
			return nil, fmt.Errorf("%w: deletion barrier", errChronicleConflict)
		}
		if !b.unchanged[row.ID] {
			kept = append(kept, row)
		}
	}
	for _, q := range b.entries {
		if q.Excluded && q.Op == "delete" && q.Pages {
			// The persisted, explicit thread exclusion also governs future
			// pages. Never update an unrelated archive's matching page ID.
			if _, err = tx.ExecContext(ctx, `INSERT INTO excluded_sessions(id,include_codex_pages,owner_marker,machine,agent)
                VALUES($1,true,$2,$3,'codex') ON CONFLICT(id) DO UPDATE SET include_codex_pages=true
                WHERE excluded_sessions.owner_marker=$2 AND excluded_sessions.agent='codex'`, q.ID, b.marker, machine); err != nil {
				return nil, err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE sessions SET deleted_at=coalesce(deleted_at,now()),
                source_deleted_at=coalesce(source_deleted_at,now()),updated_at=now()
                WHERE owner_marker=$2 AND source_archive_id=$3 AND agent='codex'
                AND left(id,-37)=$1 AND left(right(id,37),1)='_' AND source_deleted_at IS NULL`, q.ID, b.marker, b.state.ArchiveID); err != nil {
				return nil, err
			}
		}
	}
	return kept, nil
}

type chronicleReceipt struct {
	ID       string `json:"id"`
	Seq      int64  `json:"seq"`
	Digest   string `json:"digest"`
	Op       string `json:"op"`
	Revision string `json:"rev"`
	Revoked  bool   `json:"revoked"`
	Skip     bool   `json:"skip"`
	Position int    `json:"pos"`
	Declared int    `json:"declared"`
	Stored   int    `json:"stored"`
	Coverage string `json:"coverage"`
}

// Keep producer-declared counts intact. Grok's summary export has no body.
// DeepSeek v4 counts tool result carriers before PairAndFilterContext folds
// them into their calls. No other mismatch is silently accepted.
func chronicleCoverage(snap *db.SessionMirrorSnapshot) (string, bool) {
	row, n := snap.Session, len(snap.Messages)
	if row.Agent == "grok" && row.TranscriptFidelity == "summary" && row.SourceVersion == "grok-summary-v1" && n == 0 {
		return "summary", true
	}
	if row.MessageCount == n {
		return "complete", true
	}
	if row.Agent == "deepseek-harness" && row.SourceVersion == "4" && row.MessageCount > n {
		calls := 0
		for _, m := range snap.Messages {
			calls += len(m.ToolCalls)
		}
		if row.MessageCount-n <= calls {
			return "paired_tools", true
		}
	}
	return "invalid", false
}

func (b *chronicleBatch) finish(ctx context.Context, tx *sql.Tx) error {
	records := make([]chronicleReceipt, len(b.entries))
	for i, q := range b.entries {
		rec := chronicleReceipt{ID: q.ID, Seq: q.Seq, Digest: q.Digest, Op: q.Op, Revision: q.Revision, Skip: q.Skipped, Revoked: q.Revoked, Position: i, Coverage: "withdrawn"}
		if q.Revoked {
			rec.Coverage = "excluded"
		} else if snap := b.snapshots[q.ID]; snap != nil {
			rec.Declared, rec.Stored = snap.Session.MessageCount, len(snap.Messages)
			rec.Coverage, _ = chronicleCoverage(snap)
		}
		records[i] = rec
	}
	raw, err := json.Marshal(records)
	if err != nil {
		return err
	}
	// Verify the actual post-image, not the number of attempted inserts.
	var invalid bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(
        SELECT 1 FROM jsonb_to_recordset($1::jsonb) x(id text,op text,rev text,skip boolean,revoked boolean,declared int,stored int)
        LEFT JOIN sessions s ON s.id=x.id
        WHERE NOT x.skip AND CASE WHEN x.op='delete' OR x.revoked THEN s.id IS NOT NULL AND s.deleted_at IS NULL
        ELSE s.id IS NULL OR s.owner_marker<>$2 OR s.source_archive_id<>$3 OR s.transcript_revision<>x.rev
          OR s.source_database_generation<>$4 OR s.message_count<>x.declared
          OR x.stored<>(SELECT count(*) FROM messages m WHERE m.session_id=x.id)
        END)`, string(raw), b.marker, b.state.ArchiveID, b.state.DatabaseID).Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return fmt.Errorf("%w: post-image", errChronicleInvalid)
	}
	// Serialise only the last short write. A rollback rolls the shared
	// counter back too. Every position in the commit is visible atomically.
	var commit int64
	var n int
	err = tx.QueryRowContext(ctx, `WITH c AS (
        UPDATE chronicle_clock SET commit_seq=commit_seq+1 WHERE id=1 RETURNING commit_seq
    ), r AS (
        INSERT INTO chronicle_receipts(generation,source_seq,session_id,digest,op,revision,skipped,revoked,commit_seq,position)
        SELECT $1,x.seq,x.id,x.digest,x.op,x.rev,x.skip,x.revoked,c.commit_seq,x.pos FROM c,
            jsonb_to_recordset($2::jsonb) x(id text,seq bigint,digest text,op text,rev text,skip boolean,revoked boolean,pos int)
        RETURNING *
    ), v AS (
        INSERT INTO chronicle_versions(session_id,generation,source_seq,revision,digest,op,commit_seq,declared_count,stored_count,coverage)
        SELECT session_id,generation,source_seq,revision,digest,CASE WHEN revoked THEN 'delete' ELSE op END,commit_seq,x.declared,x.stored,x.coverage FROM r
          JOIN jsonb_to_recordset($2::jsonb) x(seq bigint,declared int,stored int,coverage text) ON x.seq=r.source_seq WHERE NOT skipped
        ON CONFLICT(session_id) DO UPDATE SET generation=excluded.generation,source_seq=excluded.source_seq,
             revision=excluded.revision,digest=excluded.digest,op=excluded.op,commit_seq=excluded.commit_seq,
             declared_count=excluded.declared_count,stored_count=excluded.stored_count,coverage=excluded.coverage
        WHERE chronicle_versions.generation=excluded.generation AND chronicle_versions.source_seq<excluded.source_seq
        RETURNING session_id
    ) UPDATE chronicle_writers w SET last_commit=c.commit_seq,last_seen=clock_timestamp(),
        high_seq=greatest(high_seq,(SELECT max(source_seq) FROM r))
        FROM c WHERE w.generation=$1 AND w.active RETURNING c.commit_seq,(SELECT count(*) FROM r WHERE skipped)+(SELECT count(*) FROM v)`,
		b.state.Generation, string(raw)).Scan(&commit, &n)
	if err != nil {
		return fmt.Errorf("writing chronicle receipts: %w", err)
	}
	if n != len(records) {
		return errChronicleConflict
	}
	// Stop on the first missing receipt. When an old gap closes, chase
	// as many pages as necessary, including the last page of a drained queue.
	for {
		var prev, next, high int64
		err = tx.QueryRowContext(ctx, `WITH prior AS MATERIALIZED (
            SELECT cursor_seq,high_seq FROM chronicle_writers WHERE generation=$1
        ) UPDATE chronicle_writers w SET cursor_seq=coalesce((
            SELECT candidate-1 FROM generate_series(w.cursor_seq+1,least(w.high_seq,w.cursor_seq+4096)) candidate
            WHERE NOT EXISTS(SELECT 1 FROM chronicle_receipts r WHERE r.generation=w.generation AND r.source_seq=candidate)
            ORDER BY candidate LIMIT 1
        ),least(w.high_seq,w.cursor_seq+4096)) FROM prior WHERE w.generation=$1
        RETURNING prior.cursor_seq,w.cursor_seq,w.high_seq`, b.state.Generation).Scan(&prev, &next, &high)
		if err != nil {
			return err
		}
		if next == high || next-prev < 4096 {
			break
		}
	}
	for i := range b.entries {
		b.entries[i].Commit = commit
	}
	return nil
}
