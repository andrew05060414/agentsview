package parser

import (
	"database/sql"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const almaTestSchema = `
CREATE TABLE workspaces (
	id TEXT PRIMARY KEY,
	path TEXT NOT NULL,
	name TEXT NOT NULL,
	is_temporary INTEGER NOT NULL DEFAULT 0,
	show_in_list INTEGER NOT NULL DEFAULT 1,
	is_session INTEGER NOT NULL DEFAULT 0,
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

func newAlmaTestDB(t *testing.T) (string, string, *sql.DB) {
	t.Helper()
	return newAlmaTestDBWithSchema(t, almaTestSchema)
}

func newAlmaTestDBWithSchema(t *testing.T, schema string) (string, string, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, AlmaDBName)
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open alma test db")
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err, "create alma schema")
	return dir, dbPath, db
}

func seedAlmaWorkspace(t *testing.T, db *sql.DB, id, wsPath, name string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO workspaces (id, path, name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		id, wsPath, name, "2026-12-08T00:00:00Z", "2026-12-08T00:00:00Z",
	)
	require.NoError(t, err)
}

func seedAlmaThread(
	t *testing.T, db *sql.DB,
	id, title, model, workspaceID, parentID string, incognito int,
	metadata, createdAt, updatedAt string,
) {
	t.Helper()
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO chat_threads
			(id, title, model, metadata, created_at, updated_at, is_incognito, workspace_id, parent_thread_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, title, nullable(model), nullable(metadata),
		createdAt, updatedAt, incognito, nullable(workspaceID), nullable(parentID),
	)
	require.NoError(t, err)
}

func seedAlmaMessage(
	t *testing.T, db *sql.DB,
	id, threadID string, depth int, messageJSON, timestamp, metadataJSON, parentToolCallID string,
) {
	t.Helper()
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO chat_messages
			(id, thread_id, depth, message, timestamp, metadata, created_at, updated_at, parent_tool_call_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, threadID, depth, messageJSON, timestamp, nullable(metadataJSON),
		timestamp, timestamp, nullable(parentToolCallID),
	)
	require.NoError(t, err)
}

func TestParseAlmaThreadMessagesToolsUsageAndExclusions(t *testing.T) {
	_, dbPath, db := newAlmaTestDB(t)
	seedAlmaWorkspace(t, db, "ws1", "/home/u/dev/myapp", "myapp")

	metaMain := `{"activePath":["tMAIN--u1","tMAIN--a1","tMAIN--u2","tMAIN--a2"]}`
	seedAlmaThread(t, db,
		"tMAIN", "Fix taskbar grouping", "magpie:auto/gemini-4-neon",
		"ws1", "", 0, metaMain, "2026-12-08T00:43:07Z", "2026-12-08T01:04:44Z",
	)

	// Incognito thread must never be ingested.
	seedAlmaThread(t, db,
		"tSECRET", "Secret incognito chat", "magpie:gpt-5",
		"ws1", "", 1, `{"activePath":["tSECRET--u1"]}`, "2026-12-08T00:50:00Z", "2026-12-08T00:51:00Z",
	)
	seedAlmaMessage(t, db, "tSECRET--u1", "tSECRET", 0,
		`{"id":"tSECRET--u1","role":"user","parts":[{"type":"text","text":"private prompt"}]}`,
		"2026-12-08T00:50:00Z", "", "",
	)

	// Child forked thread should link ParentSessionID.
	seedAlmaThread(t, db,
		"tCHILD", "Branch of Fix taskbar", "anthropic:claude-sonnet-4-6",
		"ws1", "tMAIN", 0, "", "2026-12-08T01:10:00Z", "2026-12-08T01:12:00Z",
	)
	seedAlmaMessage(t, db, "tCHILD--u1", "tCHILD", 0,
		`{"id":"tCHILD--u1","role":"user","parts":[{"type":"text","text":"Try approach B"}]}`,
		"2026-12-08T01:10:00Z", "", "",
	)

	// User turn with attached image file data URL (must never inline base64).
	seedAlmaMessage(t, db, "tMAIN--u1", "tMAIN", 0,
		`{"id":"tMAIN--u1","role":"user","parts":[{"type":"text","text":"Check this screenshot"},{"type":"file","filename":"screen.png","mediaType":"image/png","url":"data:image/png;base64,AAAA"}]}`,
		"2026-12-08T00:43:07Z", "", "",
	)
	// Abandoned branch message not in activePath should be skipped.
	seedAlmaMessage(t, db, "tMAIN--abandoned", "tMAIN", 1,
		`{"id":"tMAIN--abandoned","role":"assistant","parts":[{"type":"text","text":"OLD ABANDONED REPLY"}]}`,
		"2026-12-08T00:43:15Z", "", "",
	)
	// Subagent worker row should be excluded from main transcript.
	seedAlmaMessage(t, db, "tMAIN--subagent-worker-1", "tMAIN", 0,
		`{"id":"tMAIN--subagent-worker-1","role":"assistant","parts":[{"type":"text","text":"SUBAGENT WORKER INTERNAL"}]}`,
		"2026-12-08T00:43:20Z", `{"subagentTaskId":"worker-1","subagentParentMessageId":"tMAIN--a1"}`, "call_task_1",
	)
	// Assistant turn with thinking, tool-Read, tool-Skill, and token usage.
	seedAlmaMessage(t, db, "tMAIN--a1", "tMAIN", 1,
		`{"id":"tMAIN--a1","role":"assistant","parts":[{"type":"step-start"},{"type":"reasoning","text":"Inspecting config file"},{"type":"text","text":"Let me read the file."},{"type":"tool-Read","toolCallId":"call_read_1","state":"output-available","input":{"file_path":"/home/u/dev/myapp/main.go"},"output":"package main"},{"type":"tool-Skill","toolCallId":"call_skill_1","state":"output-available","input":{"skill":"history"},"output":"loaded"}]}`,
		"2026-12-08T00:43:26Z",
		`{"usage":{"inputTokens":78998,"outputTokens":2162,"totalTokens":81160,"reasoningTokens":1465,"cachedInputTokens":70046}}`,
		"",
	)
	// Compaction boundary message.
	seedAlmaMessage(t, db, "tMAIN--u2", "tMAIN", 2,
		`{"id":"tMAIN--u2","role":"user","parts":[{"type":"text","text":"Continue with tests"}]}`,
		"2026-12-08T00:55:00Z", "", "",
	)
	seedAlmaMessage(t, db, "tMAIN--a2", "tMAIN", 3,
		`{"id":"tMAIN--a2","role":"assistant","parts":[{"type":"text","text":"Compacted earlier context."}]}`,
		"2026-12-08T01:04:44Z", `{"isCompactionIndicator":true,"usage":{"inputTokens":0,"outputTokens":0,"totalTokens":0,"cachedInputTokens":0}}`, "",
	)

	require.NoError(t, db.Close())

	results, err := ParseAlmaDatabase(t.Context(), dbPath, "TestMachine")
	require.NoError(t, err)
	require.Len(t, results, 2)

	byID := make(map[string]ParseResult, len(results))
	for _, r := range results {
		byID[r.Session.ID] = r
	}
	require.Contains(t, byID, "alma:tMAIN")
	require.Contains(t, byID, "alma:tCHILD")
	require.NotContains(t, byID, "alma:tSECRET")

	main := byID["alma:tMAIN"]
	assert.Equal(t, AgentAlma, main.Session.Agent)
	assert.Equal(t, "TestMachine", main.Session.Machine)
	assert.Equal(t, "Fix taskbar grouping", main.Session.SessionName)
	assert.True(t, main.Session.SessionNamePresent)
	assert.Equal(t, "/home/u/dev/myapp", main.Session.Cwd)
	assert.Equal(t, "myapp", main.Session.Project)
	assert.Equal(t, 4, main.Session.MessageCount)
	assert.Equal(t, 2, main.Session.UserMessageCount)
	assert.Equal(t, 2162, main.Session.TotalOutputTokens)
	assert.Equal(t, 78998, main.Session.PeakContextTokens)
	assert.True(t, main.Session.HasTotalOutputTokens)
	assert.True(t, main.Session.HasPeakContextTokens)

	// Verify file placeholder and no base64 leakage.
	assert.Contains(t, main.Messages[0].Content, "Check this screenshot")
	assert.Contains(t, main.Messages[0].Content, "[file: screen.png]")
	assert.NotContains(t, main.Messages[0].Content, "data:image/png;base64")

	// Verify thinking, tools, usage split, and model split on assistant turn.
	a1 := main.Messages[1]
	assert.Equal(t, RoleAssistant, a1.Role)
	assert.Equal(t, "magpie", a1.ProviderID)
	assert.Equal(t, "auto/gemini-4-neon", a1.Model)
	assert.True(t, a1.HasThinking)
	assert.Equal(t, "Inspecting config file", a1.ThinkingText)
	assert.Equal(t, "Let me read the file.", a1.Content)
	require.Len(t, a1.ToolCalls, 2)
	assert.Equal(t, "Read", a1.ToolCalls[0].ToolName)
	assert.Equal(t, "/home/u/dev/myapp/main.go", a1.ToolCalls[0].FilePath)
	assert.Equal(t, "Skill", a1.ToolCalls[1].ToolName)
	assert.Equal(t, "history", a1.ToolCalls[1].SkillName)
	require.Len(t, a1.ToolResults, 2)
	assert.Equal(t, "package main", a1.ToolResults[0].DecodedContent())

	var usageMap map[string]int
	require.NoError(t, json.Unmarshal(a1.TokenUsage, &usageMap))
	assert.Equal(t, 78998-70046, usageMap["input_tokens"])
	assert.Equal(t, 70046, usageMap["cache_read_input_tokens"])
	assert.Equal(t, 2162, usageMap["output_tokens"])
	assert.Equal(t, 78998, a1.ContextTokens)
	assert.Equal(t, 2162, a1.OutputTokens)

	// Verify abandoned branch and subagent row stayed out, and compaction marked.
	for _, m := range main.Messages {
		assert.NotContains(t, m.Content, "OLD ABANDONED REPLY")
		assert.NotContains(t, m.Content, "SUBAGENT WORKER INTERNAL")
	}
	assert.True(t, main.Messages[3].IsCompactBoundary)
	assert.False(t, main.Messages[3].HasOutputTokens)
	assert.False(t, main.Messages[3].HasContextTokens)

	// Verify child thread fork link.
	child := byID["alma:tCHILD"]
	assert.Equal(t, "alma:tMAIN", child.Session.ParentSessionID)
	assert.Equal(t, RelFork, child.Session.RelationshipType)
}

func TestAlmaFallbackNeverMergesSiblingBranches(t *testing.T) {
	rows := []almaMessageRow{
		{id: "root", createdAt: "01"},
		{id: "old", parentID: "root", createdAt: "02"},
		{id: "new", parentID: "root", createdAt: "04"},
		{id: "old-deep", parentID: "old", createdAt: "03"},
	}
	byID := map[string]almaMessageRow{}
	for _, row := range rows {
		byID[row.id] = row
	}
	for _, path := range [][]string{nil, {"expired"}, {"root", "expired"}} {
		got := selectAlmaActiveRows(rows, byID, path)
		assert.Equal(t, []almaMessageRow{rows[0], rows[2]}, got)
	}
	assert.Equal(t, rows[:2], selectAlmaActiveRows(rows, byID, []string{"root", "old"}))
}

func TestAlmaBatchDigestsExcludeIncognito(t *testing.T) {
	_, _, conn := newAlmaTestDB(t)
	for i, name := range []string{"visible", "private"} {
		seedAlmaThread(t, conn, name, "Sample", "", "", "", i, "", "2026-12-01T00:00:00Z", "2026-12-01T00:00:01Z")
		seedAlmaMessage(t, conn, name+"--u", name, 0,
			`{"role":"user","parts":[{"type":"text","text":"Example"}]}`, "2026-12-01T00:00:00Z", "", "")
	}
	schema, err := detectAlmaSchema(t.Context(), conn)
	require.NoError(t, err)
	digests, err := almaMessageDigests(t.Context(), conn, schema, "")
	require.NoError(t, err)
	assert.Contains(t, digests, "visible")
	assert.NotContains(t, digests, "private")
}

func TestAlmaToolInputImageIsNotArchived(t *testing.T) {
	tc, _, _ := buildAlmaToolPart(almaPartRaw{
		Type: "tool-image",
		Input: []byte(`{"path":"sample.png","data":"data:image/png;base64,AAAA"}`),
	})
	assert.JSONEq(t, `{"path":"sample.png","data":"[image]"}`, tc.InputJSON)
	assert.Equal(t, "sample.png", tc.FilePath)
}

func TestAlmaSchemaDegradationAndUnsupportedError(t *testing.T) {
	// Minimal schema omitting optional columns (is_incognito, parent_thread_id, workspaces, depth).
	minimalSchema := `
	CREATE TABLE chat_threads (
		id TEXT PRIMARY KEY,
		title TEXT,
		model TEXT,
		metadata TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE TABLE chat_messages (
		id TEXT PRIMARY KEY,
		thread_id TEXT NOT NULL,
		message TEXT NOT NULL,
		created_at TEXT NOT NULL
	);`
	_, dbPath, db := newAlmaTestDBWithSchema(t, minimalSchema)
	_, err := db.ExecContext(t.Context(),
		`INSERT INTO chat_threads (id, title, model, created_at, updated_at) VALUES ('tMIN', 'Minimal', 'openai:gpt-5', '2026-12-08T00:00:00Z', '2026-12-08T00:01:00Z')`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(),
		`INSERT INTO chat_messages (id, thread_id, message, created_at) VALUES ('m1', 'tMIN', '{"role":"user","parts":[{"type":"text","text":"hello minimal"}]}', '2026-12-08T00:00:00Z')`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	results, err := ParseAlmaDatabase(t.Context(), dbPath, "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "unknown", results[0].Session.Project)
	assert.Equal(t, "hello minimal", results[0].Messages[0].Content)

	// Unrelated SQLite file returns AlmaUnsupportedSchemaError.
	badDir := t.TempDir()
	badDB := filepath.Join(badDir, AlmaDBName)
	conn, err := sql.Open("sqlite3", badDB)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE unrelated (x TEXT)`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	_, err = ParseAlmaDatabase(t.Context(), badDB, "local")
	var unsupported AlmaUnsupportedSchemaError
	assert.ErrorAs(t, err, &unsupported)
}

func TestAlmaProviderWatchClassifiesWALAndRejectsSHM(t *testing.T) {
	root, dbPath, db := newAlmaTestDB(t)
	_, err := db.ExecContext(t.Context(), `PRAGMA journal_mode=WAL`)
	require.NoError(t, err)
	seedAlmaThread(t, db, "t1", "Hello", "openai:gpt-5", "", "", 0, "", "2026-12-08T00:00:00Z", "2026-12-08T00:01:00Z")
	seedAlmaMessage(t, db, "t1--u1", "t1", 0, `{"role":"user","parts":[{"type":"text","text":"hi"}]}`, "2026-12-08T00:00:00Z", "", "")
	// Write a second turn in WAL without checkpointing so chat_threads.db-wal holds frames (> 32B).
	seedAlmaMessage(t, db, "t1--u2", "t1", 1, `{"role":"user","parts":[{"type":"text","text":"wal update"}]}`, "2026-12-08T00:02:00Z", "", "")
	require.NoError(t, db.Close())
	require.NoError(t, os.WriteFile(dbPath+"-shm", []byte("shm"), 0o644))
	// Ensure -wal with frame bytes (>32B) even if SQLite auto-checkpointed on Close.
	if info, statErr := os.Stat(dbPath + "-wal"); statErr != nil || info.Size() <= sqliteWALHeaderSize {
		require.NoError(t, os.WriteFile(dbPath+"-wal", make([]byte, sqliteWALHeaderSize+64), 0o644))
	}

	provider, ok := NewProvider(AgentAlma, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	walSources, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path: dbPath + "-wal", WatchRoot: root,
	})
	require.NoError(t, err)
	require.Len(t, walSources, 1)
	assert.Equal(t, dbPath, walSources[0].Key)

	shmSources, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path: dbPath + "-shm", WatchRoot: root,
	})
	require.NoError(t, err)
	assert.Empty(t, shmSources, "-shm writes from readers must never schedule scans")

	ref, ok, err := provider.FindSource(t.Context(), FindSourceRequest{RawSessionID: "t1"})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, AlmaVirtualPath(dbPath, "t1"), ref.DisplayPath)

	assert.True(t, RemoteSyncExcludedAgent(AgentAlma))
}

func TestAlmaEdgeCasesToolSanitizeBrokenPathCompactionUsageAndTokenOrder(t *testing.T) {
	_, dbPath, db := newAlmaTestDB(t)
	// Seed tZ newer than tA to verify ascending ID order in ForEachAlmaThreadMeta.
	seedAlmaThread(t, db, "tZ", "Newer Thread", "openai:gpt-5", "", "", 0, `{"activePath":["tZ--u1","tZ--missing"]}`, "2026-12-08T01:00:00Z", "2026-12-08T01:05:00Z")
	seedAlmaThread(t, db, "tA", "Older Thread", "openai:gpt-5", "", "", 0, `{"activePath":["tA--u1","tA--a1","tA--c1"]}`, "2026-12-08T00:00:00Z", "2026-12-08T00:05:00Z")

	// tZ has a partially stale activePath ["tZ--u1","tZ--missing"] while parent_id links u1 -> a1_alt -> u2_alt.
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO chat_messages (id, thread_id, parent_id, depth, message, timestamp, metadata, created_at, updated_at, parent_tool_call_id)
		VALUES
		('tZ--u1', 'tZ', '', 0, '{"role":"user","parts":[{"type":"text","text":"start"}]}', '2026-12-08T01:00:00Z', '', '2026-12-08T01:00:00Z', '2026-12-08T01:00:00Z', ''),
		('tZ--a1-alt', 'tZ', 'tZ--u1', 1, '{"role":"assistant","parts":[{"type":"text","text":"recovered reply"}]}', '2026-12-08T01:01:00Z', '', '2026-12-08T01:01:00Z', '2026-12-08T01:01:00Z', ''),
		('tZ--u2-alt', 'tZ', 'tZ--a1-alt', 2, '{"role":"user","parts":[{"type":"text","text":"follow up"}]}', '2026-12-08T01:02:00Z', '', '2026-12-08T01:02:00Z', '2026-12-08T01:02:00Z', '')
	`)
	require.NoError(t, err)

	// tA tests: tool output base64 image stripping, empty output-denied tool result, and compaction usage preservation.
	seedAlmaMessage(t, db, "tA--u1", "tA", 0, `{"role":"user","parts":[{"type":"text","text":"run tools"}]}`, "2026-12-08T00:00:00Z", "", "")
	seedAlmaMessage(t, db, "tA--a1", "tA", 1, `{
		"role":"assistant",
		"parts":[
			{"type":"tool-screenshot","toolCallId":"tc-img","state":"output-available","input":{"target":"win"},"output":{"type":"image","mediaType":"image/png","url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="}},
			{"type":"tool-exec","toolCallId":"tc-deny","state":"output-denied","input":{"cmd":"rm -rf"}}
		]
	}`, "2026-12-08T00:01:00Z", `{"usage":{"inputTokens":100,"outputTokens":20}}`, "")
	seedAlmaMessage(t, db, "tA--c1", "tA", 2, `{"role":"assistant","parts":[]}`, "2026-12-08T00:02:00Z", `{"isCompactionIndicator":true,"usage":{"inputTokens":50,"outputTokens":30}}`, "")
	require.NoError(t, db.Close())

	results, err := ParseAlmaDatabase(t.Context(), dbPath, "local")
	require.NoError(t, err)
	require.Len(t, results, 2)
	// Ascending thread ID order: tA then tZ.
	assert.Equal(t, "alma:tA", results[0].Session.ID)
	assert.Equal(t, "alma:tZ", results[1].Session.ID)

	// Verify tZ recovered all 3 messages via parent_id chain.
	require.Len(t, results[1].Messages, 3)
	assert.Equal(t, "recovered reply", results[1].Messages[1].Content)
	assert.Equal(t, "follow up", results[1].Messages[2].Content)

	// Verify tA tool results: base64 stripped & output-denied preserved.
	require.GreaterOrEqual(t, len(results[0].Messages), 2)
	a1 := results[0].Messages[1]
	require.Len(t, a1.ToolResults, 2)
	assert.NotContains(t, a1.ToolResults[0].ContentRaw, "base64")
	assert.Contains(t, a1.ToolResults[0].ContentRaw, "[image]")
	assert.Equal(t, "tc-deny", a1.ToolResults[1].ToolUseID)
	assert.Equal(t, "output-denied", a1.ToolResults[1].Status)
	// Verify compaction usage (30 output tokens) is included in session totals (20 + 30 = 50).
	assert.Equal(t, 50, results[0].Session.TotalOutputTokens)

	// Verify ForEachAlmaThreadMeta yields ascending IDs and detects usage-only + equal-length edits.
	conn, err := OpenAlmaDB(dbPath)
	require.NoError(t, err)
	var ids []string
	tokensBefore := map[string]string{}
	require.NoError(t, ForEachAlmaThreadMeta(t.Context(), conn, dbPath, 0, func(m AlmaThreadMeta) error {
		ids = append(ids, m.RawID)
		tokensBefore[m.RawID] = m.Token
		return nil
	}))
	require.NoError(t, conn.Close())
	assert.Equal(t, []string{"tA", "tZ"}, ids)

	// Mutate ONLY usage metadata on tA and equal-length text ("start" -> "begin") on tZ with same timestamps.
	wconn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = wconn.ExecContext(t.Context(), `UPDATE chat_messages SET metadata='{"usage":{"inputTokens":101,"outputTokens":20}}' WHERE id='tA--a1'`)
	require.NoError(t, err)
	_, err = wconn.ExecContext(t.Context(), `UPDATE chat_messages SET message='{"role":"user","parts":[{"type":"text","text":"begin"}]}' WHERE id='tZ--u1'`)
	require.NoError(t, err)
	require.NoError(t, wconn.Close())

	conn2, err := OpenAlmaDB(dbPath)
	require.NoError(t, err)
	defer conn2.Close()
	tokensAfter := map[string]string{}
	require.NoError(t, ForEachAlmaThreadMeta(t.Context(), conn2, dbPath, 0, func(m AlmaThreadMeta) error {
		tokensAfter[m.RawID] = m.Token
		return nil
	}))
	assert.NotEqual(t, tokensBefore["tA"], tokensAfter["tA"], "usage-only metadata change must change token")
	assert.NotEqual(t, tokensBefore["tZ"], tokensAfter["tZ"], "equal-length content change must change token")
}
