-- Opt-in. The single writer installs this inside the capture transaction.
-- No foreign key to sessions: a tombstone and a receipt must survive removal.
CREATE TABLE IF NOT EXISTS chronicle_state (
    id INTEGER PRIMARY KEY CHECK(id=1),
    target TEXT NOT NULL,
    archive_id TEXT NOT NULL,
    database_id TEXT NOT NULL,
    generation TEXT NOT NULL DEFAULT (lower(hex(randomblob(16)))),
    remote_epoch TEXT NOT NULL DEFAULT '',
    cursor_seq INTEGER NOT NULL DEFAULT 0,
    last_commit INTEGER NOT NULL DEFAULT 0,
    last_ack TEXT,
    started_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE IF NOT EXISTS chronicle_outbox (
    source_seq INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL,
    revision TEXT NOT NULL,
    op TEXT NOT NULL CHECK(op IN ('upsert','delete','restore','absent')),
    lane TEXT NOT NULL DEFAULT 'live' CHECK(lane IN ('live','baseline')),
    queued_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    nonce INTEGER NOT NULL DEFAULT 1,
    digest TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0,
    retry_at INTEGER NOT NULL DEFAULT 0,
    failure TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS chronicle_by_session ON chronicle_outbox(session_id,source_seq);
CREATE INDEX IF NOT EXISTS chronicle_by_lane ON chronicle_outbox(lane,source_seq);
-- The daemon's one-second journal wake probe filters ready live rows before
-- checking per-session ordering. Keep that probe bounded during backfill.
CREATE INDEX IF NOT EXISTS chronicle_live_wake ON chronicle_outbox(lane,retry_at,source_seq,session_id);
CREATE TABLE IF NOT EXISTS chronicle_versions (
    session_id TEXT PRIMARY KEY,
    source_seq INTEGER NOT NULL,
    revision TEXT NOT NULL,
    op TEXT NOT NULL,
    commit_seq INTEGER NOT NULL,
    digest TEXT NOT NULL
) WITHOUT ROWID;
-- This view is an internal enqueue operation. Updating a row in place avoids
-- consuming AUTOINCREMENT numbers on conflict. Never mutate a sealed entry.
CREATE VIEW IF NOT EXISTS chronicle_enqueue AS SELECT session_id, revision, op FROM chronicle_outbox;
CREATE TRIGGER IF NOT EXISTS chronicle_enqueue_v1 INSTEAD OF INSERT ON chronicle_enqueue
BEGIN
    UPDATE chronicle_outbox SET revision=NEW.revision, nonce=nonce+1,
           lane='live',retry_at=0,attempts=0,failure='',
           queued_at=CASE WHEN lane='baseline' THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') ELSE queued_at END
    WHERE source_seq=(SELECT max(source_seq) FROM chronicle_outbox WHERE session_id=NEW.session_id)
      AND digest='' AND (op=NEW.op OR (op='restore' AND NEW.op='upsert'));
    INSERT INTO chronicle_outbox(session_id,revision,op)
    SELECT NEW.session_id,NEW.revision,NEW.op WHERE changes()=0;
END;
CREATE TRIGGER IF NOT EXISTS chronicle_insert_v1 AFTER INSERT ON sessions
BEGIN
    INSERT INTO chronicle_enqueue VALUES(NEW.id,NEW.transcript_revision,
      CASE WHEN NEW.deleted_at IS NOT NULL THEN 'delete' ELSE 'upsert' END);
END;
CREATE TRIGGER IF NOT EXISTS chronicle_update_v1 AFTER UPDATE ON sessions
WHEN OLD.transcript_revision IS NOT NEW.transcript_revision
  OR OLD.local_modified_at IS NOT NEW.local_modified_at
  OR OLD.deleted_at IS NOT NEW.deleted_at OR OLD.account IS NOT NEW.account
  OR OLD.project IS NOT NEW.project OR OLD.cwd IS NOT NEW.cwd
  OR OLD.parent_session_id IS NOT NEW.parent_session_id OR OLD.relationship_type IS NOT NEW.relationship_type
  OR OLD.source_version IS NOT NEW.source_version OR OLD.source_session_id IS NOT NEW.source_session_id
  OR OLD.forked_from_session_id IS NOT NEW.forked_from_session_id
  OR OLD.message_count IS NOT NEW.message_count OR OLD.user_message_count IS NOT NEW.user_message_count
  OR OLD.started_at IS NOT NEW.started_at OR OLD.ended_at IS NOT NEW.ended_at
  OR OLD.first_message IS NOT NEW.first_message OR OLD.display_name IS NOT NEW.display_name
  OR OLD.session_name IS NOT NEW.session_name OR OLD.is_automated IS NOT NEW.is_automated
  OR OLD.data_version IS NOT NEW.data_version OR OLD.machine IS NOT NEW.machine
  OR OLD.entrypoint IS NOT NEW.entrypoint OR OLD.agent IS NOT NEW.agent OR OLD.agent_label IS NOT NEW.agent_label
  OR OLD.session_kind IS NOT NEW.session_kind OR OLD.group_key IS NOT NEW.group_key
  OR OLD.git_branch IS NOT NEW.git_branch OR OLD.file_hash IS NOT NEW.file_hash
  OR OLD.total_output_tokens IS NOT NEW.total_output_tokens OR OLD.peak_context_tokens IS NOT NEW.peak_context_tokens
  OR OLD.structured_pr_links IS NOT NEW.structured_pr_links OR OLD.usage_generation IS NOT NEW.usage_generation
  OR OLD.sync_marker IS NOT NEW.sync_marker OR OLD.health_score IS NOT NEW.health_score
  OR OLD.friction_hash IS NOT NEW.friction_hash OR OLD.secret_leak_count IS NOT NEW.secret_leak_count
BEGIN
    INSERT INTO chronicle_enqueue VALUES(NEW.id,NEW.transcript_revision,CASE
      WHEN NEW.deleted_at IS NOT NULL THEN 'delete'
      WHEN OLD.deleted_at IS NOT NULL THEN 'restore' ELSE 'upsert' END);
END;
-- A disappearing file, reparse or cache eviction is never a request to
-- erase the NAS copy. A separate explicit exclusion is authoritative.
CREATE TRIGGER IF NOT EXISTS chronicle_absent_v1 AFTER DELETE ON sessions
BEGIN
    INSERT INTO chronicle_enqueue VALUES(OLD.id,OLD.transcript_revision,CASE
      WHEN OLD.deleted_at IS NOT NULL OR EXISTS(SELECT 1 FROM excluded_sessions WHERE id=OLD.id)
      THEN 'delete' ELSE 'absent' END);
END;
CREATE TRIGGER IF NOT EXISTS chronicle_exclude_v1 AFTER INSERT ON excluded_sessions
BEGIN
    INSERT INTO chronicle_enqueue VALUES(NEW.id,
      COALESCE((SELECT transcript_revision FROM sessions WHERE id=NEW.id),'0'),'delete');
END;
