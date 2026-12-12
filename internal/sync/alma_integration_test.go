package sync_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

const almaIntegrationSchema = `
CREATE TABLE workspaces (
	id TEXT PRIMARY KEY,
	path TEXT NOT NULL,
	name TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE chat_threads (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL,
	model TEXT,
	metadata TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	is_incognito INTEGER NOT NULL DEFAULT 0,
	workspace_id TEXT,
	parent_thread_id TEXT
);
CREATE TABLE chat_messages (
	id TEXT PRIMARY KEY,
	thread_id TEXT NOT NULL,
	parent_id TEXT,
	slot_id TEXT,
	depth INTEGER NOT NULL DEFAULT 0,
	message TEXT NOT NULL,
	timestamp TEXT NOT NULL,
	metadata TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	parent_tool_call_id TEXT
);
`

func openAlmaIntegrationDB(t *testing.T, dir string) (string, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(dir, parser.AlmaDBName)
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), almaIntegrationSchema)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `PRAGMA journal_mode=WAL`)
	require.NoError(t, err)
	return dbPath, conn
}

func newAlmaSyncEngine(t *testing.T, almaDir string) (*sync.Engine, *db.DB) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentAlma: {almaDir},
		},
		Machine: "ArknightsTest",
	})
	return engine, database
}

func TestSyncAlmaIncognitoWhileWatcherOffline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	_, conn := openAlmaIntegrationDB(t, dir)
	_, err := conn.ExecContext(t.Context(), `
		INSERT INTO chat_threads VALUES ('sample', 'Sample', '', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:01Z', 0, NULL, NULL);
		INSERT INTO chat_messages VALUES ('prompt', 'sample', NULL, NULL, 0, '{"role":"user","parts":[{"type":"text","text":"synthetic question"}]}', '2026-12-08T00:00:00Z', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', NULL);
	`)
	require.NoError(t, err)
	engine, database := newAlmaSyncEngine(t, dir)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	_, err = conn.ExecContext(t.Context(), `UPDATE chat_threads SET is_incognito = 1 WHERE id = 'sample'`)
	require.NoError(t, err)
	// No WAL event is delivered when the daemon is stopped. A normal
	// discovery pass must still retract the previously public transcript.
	engine.SyncAll(t.Context(), nil)
	session, err := database.GetSession(t.Context(), "alma:sample")
	require.NoError(t, err)
	assert.Nil(t, session)
}

func TestSyncAlmaFullIncrementalWALAndExclusions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath, almaConn := openAlmaIntegrationDB(t, dir)

	_, err := almaConn.ExecContext(t.Context(),
		`INSERT INTO workspaces VALUES ('ws1', '/tmp/alma/proj', 'proj', '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z')`)
	require.NoError(t, err)
	_, err = almaConn.ExecContext(t.Context(),
		`INSERT INTO chat_threads VALUES ('t1', 'First Alma Chat', 'anthropic:claude-sonnet-4-6', '{"activePath":["t1--u1","t1--a1"]}', '2026-12-08T00:00:00Z', '2026-12-08T00:01:00Z', 0, 'ws1', NULL)`)
	require.NoError(t, err)
	_, err = almaConn.ExecContext(t.Context(),
		`INSERT INTO chat_threads VALUES ('t2', 'Second Alma Chat', 'openai:gpt-5', '{"activePath":["t2--u1"]}', '2026-12-08T00:00:00Z', '2026-12-08T00:01:00Z', 0, 'ws1', NULL)`)
	require.NoError(t, err)
	_, err = almaConn.ExecContext(t.Context(),
		`INSERT INTO chat_threads VALUES ('tINC', 'Incognito Chat', 'openai:gpt-5', '{"activePath":["tINC--u1"]}', '2026-12-08T00:00:00Z', '2026-12-08T00:01:00Z', 1, 'ws1', NULL)`)
	require.NoError(t, err)
	_, err = almaConn.ExecContext(t.Context(),
		`INSERT INTO chat_messages VALUES
		 ('t1--u1', 't1', NULL, 't1--u1', 0, '{"role":"user","parts":[{"type":"text","text":"First prompt"}]}', '2026-12-08T00:00:00Z', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', NULL),
		 ('t1--a1', 't1', 't1--u1', 't1--a1', 1, '{"role":"assistant","parts":[{"type":"text","text":"First reply"}]}', '2026-12-08T00:01:00Z', '{"usage":{"inputTokens":100,"outputTokens":20}}', '2026-12-08T00:01:00Z', '2026-12-08T00:01:00Z', NULL),
		 ('t2--u1', 't2', NULL, 't2--u1', 0, '{"role":"user","parts":[{"type":"text","text":"Second prompt"}]}', '2026-12-08T00:00:00Z', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', NULL),
		 ('tINC--u1', 'tINC', NULL, 'tINC--u1', 0, '{"role":"user","parts":[{"type":"text","text":"Secret prompt"}]}', '2026-12-08T00:00:00Z', NULL, '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', NULL)`)
	require.NoError(t, err)

	engine, database := newAlmaSyncEngine(t, dir)
	assert.Equal(t, dbPath+"#t1", engine.FindSourceFile(t.Context(), "alma:t1"))
	assert.Positive(t, engine.SourceMtime(t.Context(), "alma:t1"))

	stats := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 2, stats.Synced)

	s1, err := database.GetSession(t.Context(), "alma:t1")
	require.NoError(t, err)
	require.NotNil(t, s1)
	require.NotNil(t, s1.DisplayName)
	assert.Equal(t, "First Alma Chat", *s1.DisplayName)
	assert.Equal(t, 2, s1.MessageCount)
	assert.Equal(t, "proj", s1.Project)

	sInc, err := database.GetSession(t.Context(), "alma:tINC")
	require.NoError(t, err)
	assert.Nil(t, sInc, "incognito threads must never enter the archive")

	// Append one turn to t1 in WAL without touching t2, and sync changed WAL path.
	_, err = almaConn.ExecContext(t.Context(),
		`INSERT INTO chat_messages VALUES ('t1--u2', 't1', 't1--a1', 't1--u2', 2, '{"role":"user","parts":[{"type":"text","text":"Follow up"}]}', '2026-12-08T00:02:00Z', NULL, '2026-12-08T00:02:00Z', '2026-12-08T00:02:00Z', NULL)`)
	require.NoError(t, err)
	_, err = almaConn.ExecContext(t.Context(),
		`UPDATE chat_threads SET metadata='{"activePath":["t1--u1","t1--a1","t1--u2"]}', updated_at='2026-12-08T00:02:00Z' WHERE id='t1'`)
	require.NoError(t, err)

	engine.SyncPaths([]string{dbPath + "-wal"})

	s1After, err := database.GetSession(t.Context(), "alma:t1")
	require.NoError(t, err)
	require.NotNil(t, s1After)
	assert.Equal(t, 3, s1After.MessageCount)

	// Re-syncing unchanged container skips rewriting t1 and preserves t2 even if deleted later.
	_, err = almaConn.ExecContext(t.Context(), `DELETE FROM chat_threads WHERE id='t2'`)
	require.NoError(t, err)
	resyncStats := engine.ResyncAll(t.Context(), nil)
	assert.False(t, resyncStats.Aborted)

	s2After, err := database.GetSession(t.Context(), "alma:t2")
	require.NoError(t, err)
	require.NotNil(t, s2After, "already-archived threads survive source DB pruning")

	// SyncSingleSession refreshes active threads cleanly.
	require.NoError(t, engine.SyncSingleSession("alma:t1"))
	s1Single, err := database.GetSession(t.Context(), "alma:t1")
	require.NoError(t, err)
	require.NotNil(t, s1Single)
	assert.Equal(t, 3, s1Single.MessageCount)

	// Flipping an already-archived thread to incognito removes it from the archive.
	_, err = almaConn.ExecContext(t.Context(), `UPDATE chat_threads SET is_incognito = 1 WHERE id = 't1'`)
	require.NoError(t, err)
	engine.SyncPaths([]string{dbPath + "-wal"})

	s1Inc, err := database.GetSession(t.Context(), "alma:t1")
	require.NoError(t, err)
	assert.Nil(t, s1Inc, "thread toggled to incognito must be deleted from archive")
}
