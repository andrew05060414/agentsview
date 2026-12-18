-- Run in the replica schema. A transactional counter, not a sequence, makes
-- the commit watermark safe to use as a downstream checkpoint.
CREATE TABLE IF NOT EXISTS chronicle_clock(
    id smallint PRIMARY KEY CHECK(id=1),
    commit_seq bigint NOT NULL DEFAULT 0,
    searchable_commit_seq bigint GENERATED ALWAYS AS (commit_seq) STORED,
    epoch text NOT NULL DEFAULT gen_random_uuid()::text
);
INSERT INTO chronicle_clock(id) VALUES(1) ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS chronicle_writers(
    archive_id text PRIMARY KEY,
    generation text NOT NULL UNIQUE,
    database_id text NOT NULL,
    owner_marker text NOT NULL UNIQUE,
    active boolean NOT NULL DEFAULT true,
    last_commit bigint NOT NULL DEFAULT 0,
    high_seq bigint NOT NULL DEFAULT 0,
    cursor_seq bigint NOT NULL DEFAULT 0,
    last_seen timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE IF NOT EXISTS chronicle_receipts(
    generation text NOT NULL,
    source_seq bigint NOT NULL CHECK(source_seq>0),
    session_id text NOT NULL,
    digest text NOT NULL,
    revision text NOT NULL,
    op text NOT NULL,
    skipped boolean NOT NULL,
    revoked boolean NOT NULL,
    commit_seq bigint NOT NULL,
    position int NOT NULL,
    received_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY(generation,source_seq), UNIQUE(commit_seq,position)
);
CREATE TABLE IF NOT EXISTS chronicle_versions(
    session_id text PRIMARY KEY,
    generation text NOT NULL,
    source_seq bigint NOT NULL,
    revision text NOT NULL,
    digest text NOT NULL,
    op text NOT NULL,
    commit_seq bigint NOT NULL,
    declared_count integer NOT NULL,
    stored_count integer NOT NULL,
    coverage text NOT NULL,
    CHECK(op IN ('upsert','restore','delete'))
);
CREATE INDEX IF NOT EXISTS chronicle_latest_commit ON chronicle_versions(commit_seq,session_id);
-- Old binaries still execute the sessions upsert before touching a transcript.
-- Keep the guard scoped to registered archives; unrelated producers keep working.
CREATE OR REPLACE FUNCTION chronicle_fence_session() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $guard$
DECLARE
    previous text;
    incoming text;
    writer text := coalesce(current_setting('chronicle.writer',true),'');
BEGIN
    IF TG_OP <> 'INSERT' THEN previous := OLD.source_archive_id; END IF;
    IF TG_OP <> 'DELETE' THEN incoming := NEW.source_archive_id; END IF;
    IF EXISTS (SELECT 1 FROM chronicle_writers
        WHERE active AND archive_id IN (previous,incoming) AND generation<>writer)
    THEN RAISE EXCEPTION 'chronicle: retired writer for this archive' USING ERRCODE='55000'; END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END
$guard$;
DO $install$
BEGIN
    IF NOT EXISTS(SELECT 1 FROM pg_trigger WHERE tgrelid='sessions'::regclass AND tgname='chronicle_fence_v1') THEN
        CREATE TRIGGER chronicle_fence_v1 BEFORE INSERT OR DELETE OR UPDATE OF
            source_archive_id,owner_marker,source_database_generation,transcript_revision,
            message_count,source_deleted_at,account,agent
        ON sessions FOR EACH ROW EXECUTE FUNCTION chronicle_fence_session();
    END IF;
END
$install$;
