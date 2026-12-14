package postgres

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

//go:embed chronicle.sql
var chronicleDDL string

var errChronicleConflict = errors.New("chronicle delivery conflict")
var errChronicleInvalid = errors.New("chronicle snapshot does not match queued metadata")

// Preserve the failure and its cause. Only durable local acknowledgements
// break a watcher's streak of failures without progress.
type chronicleProgressError struct{ cause error }

func (e chronicleProgressError) Error() string               { return e.cause.Error() }
func (e chronicleProgressError) Unwrap() error               { return e.cause }
func (e chronicleProgressError) ChronicleAcknowledged() bool { return true }

type chronicleConfig = db.ChronicleConfig

type chronicleBatch struct {
	state     db.ChronicleState
	entries   []db.ChronicleEntry
	snapshots map[string]*db.SessionMirrorSnapshot
	external  map[string]string
	marker    string
	unchanged map[string]bool
	barriers  map[string]bool
}

// A single local archive opts in explicitly, for exactly one target, without
// changing any other producer. Losing the configuration never resumes a
// legacy uploader against a registered archive. Capture is reversible before
// activation and continues through a connection outage.
func (s *Sync) chronicleRoute(ctx context.Context, opts storage.PushOptions, progress func(storage.PushProgress)) (storage.PushResult, bool, error) {
	var empty storage.PushResult
	if s.local == nil || s.local.Path() == "" {
		return empty, false, nil
	}
	cfg, err := s.local.ChronicleConfig()
	if errors.Is(err, os.ErrNotExist) {
		state, e := s.local.ChronicleState(ctx)
		if e != nil {
			return empty, true, e
		}
		if state != nil {
			return empty, true, db.ErrChronicleIdentity
		}
		return empty, false, nil
	}
	if err != nil {
		return empty, true, err
	}
	if cfg.Target == "" || cfg.Target != s.targetFingerprint || s.isFiltered() || s.local.ArchiveContent().UsageOnly() {
		return empty, true, db.ErrChronicleIdentity
	}
	generation, err := s.local.GetDatabaseID(ctx)
	if err != nil {
		return empty, true, err
	}
	if cfg.DatabaseID == "" || cfg.DatabaseID != generation {
		return empty, true, db.ErrChronicleIdentity
	}
	if cfg.Mode == "pause" {
		return empty, true, errors.New("chronicle publication paused")
	}
	if cfg.Mode != "active" && cfg.Mode != "capture" && cfg.Mode != "legacy" {
		return empty, true, db.ErrChronicleIdentity
	}
	state, err := s.local.ChronicleState(ctx)
	if err != nil {
		return empty, true, err
	}
	if state == nil {
		if cfg.Mode == "legacy" {
			return empty, false, nil
		}
		state, err = s.local.StartChronicle(ctx, cfg.Target)
		if err != nil {
			return empty, true, err
		}
	}
	if state.DatabaseID != generation || state.Target != cfg.Target {
		return empty, true, db.ErrChronicleIdentity
	}
	if cfg.Mode == "capture" || cfg.Mode == "legacy" {
		if state.LastCommit != 0 && cfg.Mode != "legacy" {
			return empty, true, db.ErrChronicleIdentity
		}
		if cfg.Mode == "legacy" {
			var ok bool
			err = s.pg.QueryRowContext(ctx, `SELECT NOT active AND last_commit=$2 FROM chronicle_writers WHERE generation=$1`, state.Generation, state.LastCommit).Scan(&ok)
			if err != nil || !ok {
				return empty, true, db.ErrChronicleIdentity
			}
		}
		return empty, false, nil
	}
	if opts.Full || opts.FullVectors || len(opts.FullVectorSessions) > 0 || s.vectorSource != nil {
		return empty, true, errors.New("chronicle owns this archive; full or vector push requires reconciliation")
	}
	r, err := s.pushChronicle(ctx, *state, progress, opts.SkipMaintenance)
	if err != nil && r.SessionsPushed+r.SkippedUnchanged > 0 {
		err = chronicleProgressError{err}
	}
	return r, true, err
}

func (s *Sync) initChronicle(ctx context.Context, state db.ChronicleState, marker string) error {
	if err := CheckDataVersionCompat(ctx, s.pg); err != nil {
		return err
	}
	// The daemon may create a new Sync for every notification. Never run
	// DDL on that hot path, or silently reinitialize a restored replica.
	if state.LastCommit > 0 || state.RemoteEpoch != "" {
		var valid bool
		err := s.pg.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chronicle_writers w,chronicle_clock c
			WHERE w.archive_id=$1 AND w.database_id=$2 AND w.generation=$3 AND w.owner_marker=$4 AND w.active
			  AND w.last_commit>=$5 AND c.commit_seq>=w.last_commit AND c.searchable_commit_seq=c.commit_seq AND c.epoch=$6
			  AND EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='chronicle_fence_v1'
			    AND tgrelid='sessions'::regclass AND tgenabled IN ('O','A')))`,
			state.ArchiveID, state.DatabaseID, state.Generation, marker, state.LastCommit, state.RemoteEpoch).Scan(&valid)
		if err != nil {
			return err
		}
		if !valid {
			return db.ErrChronicleIdentity
		}
		return nil
	}
	tx, err := s.pg.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SET LOCAL lock_timeout='3s'`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('chronicle-v3-schema:'||current_schema(),0))`); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, chronicleDDL); err != nil {
		return err
	}
	if state.LastCommit == 0 {
		if _, err = tx.ExecContext(ctx, `INSERT INTO chronicle_writers(archive_id,database_id,generation,owner_marker)
            VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, state.ArchiveID, state.DatabaseID, state.Generation, marker); err != nil {
			return err
		}
	}
	var valid bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chronicle_writers w,chronicle_clock c
        WHERE w.archive_id=$1 AND w.database_id=$2 AND w.generation=$3 AND w.owner_marker=$4 AND w.active
          AND w.last_commit>=$5 AND c.commit_seq>=w.last_commit)`, state.ArchiveID, state.DatabaseID, state.Generation, marker, state.LastCommit).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return db.ErrChronicleIdentity
	}
	var epoch string
	if err = tx.QueryRowContext(ctx, "SELECT epoch FROM chronicle_clock WHERE id=1").Scan(&epoch); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return s.local.BindChronicleEpoch(ctx, state, epoch)
}

func (s *Sync) pushChronicle(ctx context.Context, state db.ChronicleState, progress func(storage.PushProgress), skipMaintenance bool) (storage.PushResult, error) {
	var r storage.PushResult
	if progress != nil {
		progress(storage.PushProgress{Phase: "preparing"})
	}
	archiveID, err := s.local.GetArchiveID(ctx)
	if err != nil {
		return r, err
	}
	if archiveID != state.ArchiveID {
		return r, db.ErrChronicleIdentity
	}
	s.archiveID, s.databaseGeneration = state.ArchiveID, state.DatabaseID
	marker, err := s.pushMarkerID(ctx)
	if err != nil {
		return r, err
	}
	if err = s.initChronicle(ctx, state, marker); err != nil {
		return r, fmt.Errorf("chronicle registration: %w", err)
	}
	if state.RemoteEpoch == "" {
		bound, err := s.local.ChronicleState(ctx)
		if err != nil {
			return r, err
		}
		if bound == nil || bound.Generation != state.Generation || bound.RemoteEpoch == "" {
			return r, db.ErrChronicleIdentity
		}
		state = *bound
	}
	previous, aliases, _, err := s.pgPushMarkerMachineState(ctx, marker)
	if err != nil {
		return r, err
	}
	legacy := pushMarkerLegacyMachines(previous, aliases)
	total, err := s.local.ChronicleCount(ctx)
	if err != nil {
		return r, err
	}
	done := 0
	var previousHigh int64
	var firstErr error
	var races chronicleRaces
	for turn := 0; ; turn++ {
		if err = ctx.Err(); err != nil {
			return r, err
		}
		entries, e := s.chroniclePage(ctx, turn, previousHigh)
		for _, q := range entries {
			previousHigh = max(previousHigh, q.Seq)
		}
		if e != nil {
			return r, e
		}
		if len(entries) == 0 {
			break
		}
		// Split a failing page down to one so an independent conversation
		// can still become visible. Never advance a checkpoint on failure.
		var result batchResult
		var processed int
		for {
			result, processed, e = s.chronicleDeliver(ctx, state, entries, marker, legacy)
			if e == nil || len(entries) == 1 || errors.Is(e, db.ErrChronicleIdentity) || ctx.Err() != nil {
				break
			}
			entries = entries[:len(entries)/2]
		}
		if e != nil {
			if errors.Is(e, db.ErrChronicleIdentity) || ctx.Err() != nil {
				return r, e
			}
			q := entries[0]
			if errors.Is(e, db.ErrChronicleChanged) || errors.Is(e, errChronicleInvalid) {
				// An unsealed source may have changed between enumeration
				// and validation. Never delay or acknowledge its replacement.
				stale, checkErr := s.chronicleSuperseded(ctx, q)
				if checkErr != nil {
					return r, checkErr
				}
				if stale {
					if !races.retry(q.Seq) {
						return r, db.ErrChronicleChanged
					}
					continue
				}
			}
			races = chronicleRaces{}
			reason := "remote"
			if errors.Is(e, errChronicleConflict) {
				reason = "conflict"
			}
			if errors.Is(e, errChronicleInvalid) || errors.Is(e, db.ErrChronicleChanged) {
				reason = "invalid"
			}
			if err := s.local.DelayChronicle(ctx, state, entries[0], reason); err != nil {
				return r, err
			}
			if firstErr == nil {
				firstErr = e
			}
			r.Errors++
			if reason == "remote" || r.Errors >= 8 {
				return r, e
			}
		} else {
			races = chronicleRaces{}
			done += processed
			r.SessionsPushed += result.sessions
			r.MessagesPushed += result.messages
			r.SkippedUnchanged += processed - result.sessions
		}
		if progress != nil {
			progress(storage.PushProgress{SessionsDone: done, SessionsTotal: max(done, total), MessagesDone: r.MessagesPushed, Errors: r.Errors})
		}
	}
	if firstErr != nil {
		return r, firstErr
	}
	if n, e := s.local.ChronicleCount(ctx); e != nil {
		return r, e
	} else if n != 0 {
		return r, errors.New("chronicle has outstanding receipts")
	}
	if skipMaintenance {
		return r, nil
	}
	return r, s.chronicleMaintenance(ctx, state, marker)
}

// Only one writer seals a session. Re-evaluate priority after every
// transaction, including during initial backfill and catch-up.
func (s *Sync) chroniclePage(ctx context.Context, turn int, previousHigh int64) ([]db.ChronicleEntry, error) {
	live, err := s.local.ChronicleLivePage(ctx, 16, true)
	if err != nil {
		return nil, err
	}
	if len(live) == 0 {
		return s.local.ChroniclePending(ctx, "baseline", 4)
	}
	// Reserve a single standalone transaction. An item appended to a
	// live page may never fit its preparation time or byte budget.
	if turn%8 == 7 {
		old, err := s.local.ChroniclePending(ctx, "baseline", 1)
		if err != nil || len(old) != 0 {
			return old, err
		}
	}
	// Keep first visibility independent of the cost of replaying a large
	// backlog. Serve older work too when live changes arrive continuously.
	if len(live) > 2 && (turn == 0 || live[0].Seq > previousHigh && turn%2 == 1) {
		live = live[:2]
	}
	return live, nil
}

type chronicleRaces struct {
	seq   int64
	count int
}

func (r *chronicleRaces) retry(seq int64) bool {
	if r.seq != seq {
		*r = chronicleRaces{seq: seq}
	}
	r.count++
	return r.count <= 4
}

func (s *Sync) chronicleSuperseded(ctx context.Context, q db.ChronicleEntry) (bool, error) {
	var stale bool
	err := s.local.Reader().QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM chronicle_outbox o WHERE o.source_seq=? AND o.session_id=?
		AND (o.nonce<>? OR EXISTS(SELECT 1 FROM chronicle_outbox n
			WHERE n.session_id=o.session_id AND n.source_seq>o.source_seq)<>?))`,
		q.Seq, q.ID, q.Nonce, q.Later).Scan(&stale)
	return stale, err
}

// Keep the non-transcript side of replica sync (usage accounting, pricing,
// project mappings and diagnostics) without running a second transcript
// writer or advancing any legacy transcript cursor. Run it only after all
// visible changes have been acknowledged, at most once every ten minutes.
func (s *Sync) chronicleMaintenance(ctx context.Context, state db.ChronicleState, marker string) error {
	key := "chronicle_maintenance_v1:" + state.Generation
	store := s.effectiveSyncState()
	raw, err := store.GetSyncState(ctx, key)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	if last, e := strconv.ParseInt(raw, 10, 64); e == nil && now >= last && now-last < 600 {
		return nil
	}
	if err := s.syncMachineMetadata(ctx); err != nil {
		return err
	}
	if err := s.syncModelPricingWithForce(ctx, false); err != nil {
		return err
	}
	if err := s.syncCursorUsageEvents(ctx, false); err != nil {
		return err
	}
	if err := s.syncDiagnosticEvents(ctx, false, marker); err != nil {
		return err
	}
	if err := s.syncProjectIdentityObservations(ctx, false, nil); err != nil {
		return err
	}
	if err := s.syncWorktreeMappings(ctx, false); err != nil {
		return err
	}
	if err := s.replaceRetainedCommitLinks(ctx); err != nil {
		return err
	}
	return store.SetSyncState(ctx, key, strconv.FormatInt(now, 10))
}

func chroniclePayloadBytes(snapshot *db.SessionMirrorSnapshot) int64 {
	var size int64
	for _, message := range snapshot.Messages {
		size += int64(len(message.Content) + len(message.ThinkingText) + len(message.TokenUsage))
		if message.DialogueText != nil {
			size += int64(len(*message.DialogueText))
		}
		for _, call := range message.ToolCalls {
			size += int64(len(call.InputJSON) + len(call.ResultContent))
			for _, event := range call.ResultEvents {
				size += int64(len(event.Content))
			}
		}
	}
	for _, image := range snapshot.ImageText {
		size += int64(len(image.Text))
	}
	return size
}

func (s *Sync) chronicleDeliver(ctx context.Context, state db.ChronicleState, entries []db.ChronicleEntry, marker string, legacy []string) (batchResult, int, error) {
	var r batchResult
	// A lost acknowledgement is resolved before touching current source
	// contents. A later edit can never change the digest of a sealed ID.
	for _, q := range entries {
		if q.Digest == "" {
			continue
		}
		found, err := s.recoverReceipt(ctx, state, q)
		if err != nil {
			return r, 0, err
		}
		if found {
			return r, 1, nil
		}
	}
	b := &chronicleBatch{state: state, marker: marker, snapshots: map[string]*db.SessionMirrorSnapshot{}, external: map[string]string{}, unchanged: map[string]bool{}}
	b.barriers = map[string]bool{}
	var batch []db.Session
	var bytes int64
	started := time.Now()
prepare:
	for _, q := range entries {
		if len(b.entries) > 0 && (bytes >= newSessionBatchFlushBytes || time.Since(started) > 200*time.Millisecond) {
			break
		}
		var fingerprint string
		switch {
		case q.Op == "delete":
			// Even when a restore is waiting, publish the revocation
			// separately. No deleted body is needed to enact a tombstone.
			fingerprint = "tombstone"
		case q.Op == "absent" || q.Later || q.Excluded:
			// No proof of user deletion, or the next operation has already
			// replaced the body. Record cancellation, never publish stale data.
			q.Skipped = true
			fingerprint = "superseded"
		default:
			snapshot, err := s.loadPushSnapshot(ctx, q.ID)
			if err != nil {
				return r, 0, err
			}
			row := snapshot.Session
			if row.DeletedAt != nil || db.TranscriptRevisionValue(row.TranscriptRevision) != q.Revision {
				return r, 0, db.ErrChronicleChanged
			}
			if _, ok := chronicleCoverage(snapshot); !ok {
				return r, 0, errChronicleInvalid
			}
			bytes += chroniclePayloadBytes(snapshot)
			if len(b.entries) > 0 && bytes > newSessionBatchFlushBytes {
				break prepare
			}
			total, parent := snapshot.Total, snapshot.ExternalParent
			fingerprint, err = s.snapshotFingerprint(snapshot, total, snapshotUsageFingerprint(snapshot.Usage), marker, parent)
			if err != nil {
				return r, 0, err
			}
			b.snapshots[row.ID] = snapshot
			b.external[row.ID] = parent
			batch = append(batch, row)
		}
		h := sha256.New()
		fmt.Fprintf(h, "%s/%s/%s/%t/%t/%d:%s/%s", state.Generation, q.Op, q.Revision, q.Pages, q.Excluded, len(q.ID), q.ID, fingerprint)
		digest := hex.EncodeToString(h.Sum(nil))
		if q.Digest != "" && q.Digest != digest && !q.Skipped {
			return r, 0, errChronicleConflict
		}
		if q.Digest == "" {
			q.Digest = digest
		}
		b.entries = append(b.entries, q)
	}
	prepared := time.Now()
	if err := s.local.SealChronicle(ctx, state, b.entries); err != nil {
		return r, 0, err
	}
	sealed := time.Now()
	s.chronicleBatch = b
	defer func() { s.chronicleBatch = nil }()
	var pushed []db.Session
	r, err := s.pushBatch(ctx, batch, false, marker, legacy, nil, b.external, &pushed)
	if err != nil {
		return r, 0, err
	}
	if !r.ok {
		return r, 0, errors.New("chronicle publication rolled back")
	}
	if s.afterChronicleCommit != nil {
		if err := s.afterChronicleCommit(); err != nil {
			return r, 0, err
		}
	}
	committed := time.Now()
	if err := s.local.AckChronicle(ctx, state, b.entries); err != nil {
		return r, 0, err
	}
	log.Printf("chronicle delivery lane=%s sessions=%d messages=%d prepare_ms=%d seal_ms=%d remote_ms=%d ack_ms=%d", b.entries[0].Lane, len(b.entries), r.messages, prepared.Sub(started).Milliseconds(), sealed.Sub(prepared).Milliseconds(), committed.Sub(sealed).Milliseconds(), time.Since(committed).Milliseconds())
	return r, len(b.entries), nil
}
