package parser

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

const (
	// AlmaDBName is the SQLite database filename storing Alma chat threads,
	// messages, workspace bindings, and local application state.
	AlmaDBName = "chat_threads.db"

	almaIDPrefix = "alma:"
)

// almaDefaultDirs returns relative-to-$HOME Alma data roots across Linux,
// macOS, and Windows (mirroring Alma desktop userData resolution).
func almaDefaultDirs() []string {
	return []string{
		".local/share/alma",
		"Library/Application Support/alma",
		"AppData/Roaming/alma",
	}
}

// AlmaUnsupportedSchemaError reports a chat_threads.db database whose schema
// does not contain the core tables required by the Alma parser.
type AlmaUnsupportedSchemaError struct {
	Reason string
}

func (e AlmaUnsupportedSchemaError) Error() string {
	if e.Reason == "" {
		return "unsupported alma schema"
	}
	return "unsupported alma schema: " + e.Reason
}

// AlmaVirtualPath returns the virtual source path for an Alma thread row
// inside a shared chat_threads.db container.
func AlmaVirtualPath(dbPath, threadID string) string {
	return VirtualSourcePath(dbPath, threadID)
}

// AlmaSourceMtime returns the composite database + WAL mtime for either a
// physical chat_threads.db path or one of its virtual thread paths.
func AlmaSourceMtime(ctx context.Context, path string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	dbPath := path
	if p, _, ok := ParseVirtualSourcePathForBase(path, AlmaDBName); ok {
		dbPath = p
	}
	return sqliteDBCompositeMtime(dbPath, sqliteDBJournalSuffixes)
}

// OpenAlmaDB opens an Alma chat_threads.db file read-only with a bounded busy
// timeout so active desktop writes never deadlock sync scans.
func OpenAlmaDB(dbPath string) (*sql.DB, error) {
	conn, err := openSQLiteReadOnly(dbPath, sqliteReadOptions{busyTimeoutMS: 3000})
	if err != nil {
		return nil, fmt.Errorf("opening alma db %s: %w", dbPath, err)
	}
	return conn, nil
}

type almaQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type almaSchema struct {
	hasWorkspaces        bool
	hasTitle             bool
	hasModel             bool
	hasMetadata          bool
	hasWorkspaceID       bool
	hasIncognito         bool
	hasParentThreadID    bool
	hasMsgParentID       bool
	hasMsgTimestamp      bool
	hasMsgMetadata       bool
	hasMsgParentToolCall bool
	hasMsgDepth          bool
	hasMsgUpdatedAt      bool
}

// detectAlmaSchema inspects chat_threads, chat_messages, and workspaces so
// older or newer Alma schemas degrade gracefully while non-Alma SQLite files
// fail closed with AlmaUnsupportedSchemaError.
func detectAlmaSchema(ctx context.Context, conn almaQuerier) (almaSchema, error) {
	if err := ctx.Err(); err != nil {
		return almaSchema{}, err
	}
	for _, table := range []string{"chat_threads", "chat_messages"} {
		ok, err := almaTableExists(ctx, conn, table)
		if err != nil {
			return almaSchema{}, fmt.Errorf("inspect alma table %s: %w", table, err)
		}
		if !ok {
			return almaSchema{}, AlmaUnsupportedSchemaError{
				Reason: "missing required table " + table,
			}
		}
	}

	threadCols, err := almaTableColumns(ctx, conn, "chat_threads")
	if err != nil {
		return almaSchema{}, err
	}
	for _, col := range []string{"id", "created_at", "updated_at"} {
		if !threadCols[col] {
			return almaSchema{}, AlmaUnsupportedSchemaError{
				Reason: "chat_threads missing column " + col,
			}
		}
	}

	msgCols, err := almaTableColumns(ctx, conn, "chat_messages")
	if err != nil {
		return almaSchema{}, err
	}
	for _, col := range []string{"id", "thread_id", "message", "created_at"} {
		if !msgCols[col] {
			return almaSchema{}, AlmaUnsupportedSchemaError{
				Reason: "chat_messages missing column " + col,
			}
		}
	}

	hasWorkspaces, err := almaTableExists(ctx, conn, "workspaces")
	if err != nil {
		return almaSchema{}, fmt.Errorf("inspect alma workspaces table: %w", err)
	}
	if hasWorkspaces {
		wsCols, err := almaTableColumns(ctx, conn, "workspaces")
		if err != nil {
			return almaSchema{}, err
		}
		hasWorkspaces = wsCols["id"] && wsCols["path"]
	}

	return almaSchema{
		hasWorkspaces:        hasWorkspaces,
		hasTitle:             threadCols["title"],
		hasModel:             threadCols["model"],
		hasMetadata:          threadCols["metadata"],
		hasWorkspaceID:       threadCols["workspace_id"],
		hasIncognito:         threadCols["is_incognito"],
		hasParentThreadID:    threadCols["parent_thread_id"],
		hasMsgParentID:       msgCols["parent_id"],
		hasMsgTimestamp:      msgCols["timestamp"],
		hasMsgMetadata:       msgCols["metadata"],
		hasMsgParentToolCall: msgCols["parent_tool_call_id"],
		hasMsgDepth:          msgCols["depth"],
		hasMsgUpdatedAt:      msgCols["updated_at"],
	}, nil
}

func almaTableExists(ctx context.Context, conn almaQuerier, table string) (bool, error) {
	var name string
	err := conn.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type='table' AND name=?`,
		table,
	).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func almaTableColumns(ctx context.Context, conn almaQuerier, table string) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer rows.Close()

	cols := make(map[string]bool)
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return nil, fmt.Errorf("scan %s columns: %w", table, err)
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

type almaThreadRow struct {
	id             string
	title          string
	model          string
	metadata       string
	cwd            string
	parentThreadID string
	createdAt      string
	updatedAt      string
	isIncognito    bool
}

type almaMsgDigest struct {
	count int
	hash  string
}

// AlmaThreadMeta summarizes one non-incognito Alma thread and its change token.
type AlmaThreadMeta struct {
	RawID       string
	VirtualPath string
	UpdatedAt   string
	MTimeNS     int64
	Token       string
}

func almaColExpr(enabled bool, expr, fallback string) string {
	if enabled {
		return expr
	}
	return fallback
}

func almaThreadSelectSQL(schema almaSchema, singleThread, includeIncognito bool) string {
	titleExpr := almaColExpr(schema.hasTitle, "COALESCE(t.title, '')", "''")
	modelExpr := almaColExpr(schema.hasModel, "COALESCE(t.model, '')", "''")
	metaExpr := almaColExpr(schema.hasMetadata, "COALESCE(t.metadata, '')", "''")
	parentExpr := almaColExpr(schema.hasParentThreadID, "COALESCE(t.parent_thread_id, '')", "''")
	incognitoExpr := almaColExpr(schema.hasIncognito, "COALESCE(t.is_incognito, 0)", "0")
	joinWS := ""
	cwdExpr := "''"
	if schema.hasWorkspaces && schema.hasWorkspaceID {
		joinWS = " LEFT JOIN workspaces w ON w.id = t.workspace_id"
		cwdExpr = "COALESCE(w.path, '')"
	}
	whereParts := make([]string, 0, 2)
	if schema.hasIncognito && !includeIncognito {
		whereParts = append(whereParts, "COALESCE(t.is_incognito, 0) = 0")
	}
	if singleThread {
		whereParts = append(whereParts, "t.id = ?")
	}
	whereClause := ""
	if len(whereParts) > 0 {
		whereClause = " WHERE " + strings.Join(whereParts, " AND ")
	}
	return fmt.Sprintf(`
		SELECT t.id, %s, %s, %s, %s, %s, COALESCE(t.created_at, ''), COALESCE(t.updated_at, ''), %s
		FROM chat_threads t%s%s
		ORDER BY t.id ASC
	`, titleExpr, modelExpr, metaExpr, cwdExpr, parentExpr, incognitoExpr, joinWS, whereClause)
}

func scanAlmaThreadRow(
	rows interface{ Scan(...any) error },
) (almaThreadRow, error) {
	var (
		row       almaThreadRow
		incognito int
	)
	if err := rows.Scan(
		&row.id,
		&row.title,
		&row.model,
		&row.metadata,
		&row.cwd,
		&row.parentThreadID,
		&row.createdAt,
		&row.updatedAt,
		&incognito,
	); err != nil {
		return almaThreadRow{}, err
	}
	row.isIncognito = incognito != 0
	return row, nil
}

func almaMessageDigests(
	ctx context.Context, conn almaQuerier, schema almaSchema, singleThreadID string,
) (map[string]almaMsgDigest, error) {
	parentExpr := almaColExpr(schema.hasMsgParentID, "COALESCE(parent_id, '')", "''")
	ptcExpr := almaColExpr(schema.hasMsgParentToolCall, "COALESCE(parent_tool_call_id, '')", "''")
	depthExpr := almaColExpr(schema.hasMsgDepth, "COALESCE(depth, 0)", "0")
	tsExpr := almaColExpr(schema.hasMsgTimestamp, "COALESCE(timestamp, '')", "''")
	metaExpr := almaColExpr(schema.hasMsgMetadata, "COALESCE(metadata, '')", "''")
	updExpr := almaColExpr(schema.hasMsgUpdatedAt, "COALESCE(updated_at, '')", "''")

	var (
		rows *sql.Rows
		err  error
	)
	if singleThreadID != "" {
		q := fmt.Sprintf(`
			SELECT thread_id, id, %s, %s, %s, COALESCE(message, ''), %s, %s, COALESCE(created_at, ''), %s
			FROM chat_messages
			WHERE thread_id = ?
			ORDER BY rowid ASC
		`, parentExpr, ptcExpr, depthExpr, tsExpr, metaExpr, updExpr)
		rows, err = conn.QueryContext(ctx, q, singleThreadID)
	} else {
		// The per-thread callers have already checked visibility in this
		// transaction. Batch discovery must do that before reading bodies too.
		visible := ""
		if schema.hasIncognito {
			visible = " WHERE thread_id IN (SELECT id FROM chat_threads WHERE COALESCE(is_incognito, 0) = 0)"
		}
		q := fmt.Sprintf(`
			SELECT thread_id, id, %s, %s, %s, COALESCE(message, ''), %s, %s, COALESCE(created_at, ''), %s
			FROM chat_messages%s
			ORDER BY thread_id ASC, rowid ASC
		`, parentExpr, ptcExpr, depthExpr, tsExpr, metaExpr, updExpr, visible)
		rows, err = conn.QueryContext(ctx, q)
	}
	if err != nil {
		return nil, fmt.Errorf("query alma message digests: %w", err)
	}
	defer rows.Close()

	digests := make(map[string]almaMsgDigest)
	var (
		curThread string
		curCount  int
		curHash   = sha256.New()
		flush     = func() {
			if curThread != "" {
				digests[curThread] = almaMsgDigest{
					count: curCount,
					hash:  hex.EncodeToString(curHash.Sum(nil)),
				}
			}
		}
		writeField = func(s string) {
			_, _ = curHash.Write([]byte(s))
			_, _ = curHash.Write([]byte{0})
		}
	)

	for i := 0; rows.Next(); i++ {
		if err := contextErrEvery(ctx, i); err != nil {
			return nil, err
		}
		var (
			threadID, id, parentID, ptc, msgJSON, ts, metaJSON, createdAt, updatedAt string
			depth                                                                     int
		)
		if err := rows.Scan(
			&threadID, &id, &parentID, &ptc, &depth,
			&msgJSON, &ts, &metaJSON, &createdAt, &updatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan alma message digest: %w", err)
		}
		if threadID != curThread {
			flush()
			curThread = threadID
			curCount = 0
			curHash.Reset()
		}
		curCount++
		writeField(id)
		writeField(parentID)
		writeField(ptc)
		writeField(strconv.Itoa(depth))
		writeField(msgJSON)
		writeField(ts)
		writeField(metaJSON)
		writeField(createdAt)
		writeField(updatedAt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	flush()
	return digests, nil
}

func almaThreadDigest(row almaThreadRow, msg almaMsgDigest) string {
	h := sha256.New()
	writePart := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writePart(row.id)
	writePart(row.title)
	writePart(row.model)
	writePart(row.cwd)
	writePart(row.parentThreadID)
	writePart(row.createdAt)
	writePart(row.updatedAt)
	writePart(row.metadata)
	writePart(strconv.Itoa(msg.count))
	writePart(msg.hash)
	return hex.EncodeToString(h.Sum(nil))
}

func almaThreadMtimeNS(row almaThreadRow, dbMtimeNS int64) int64 {
	if ts := parseTimestamp(row.updatedAt); !ts.IsZero() {
		return ts.UnixNano()
	}
	if ts := parseTimestamp(row.createdAt); !ts.IsZero() {
		return ts.UnixNano()
	}
	return dbMtimeNS
}

// ForEachAlmaThreadMeta streams non-incognito Alma threads from chat_threads.db
// in ascending thread ID order using a single read-only snapshot transaction.
func ForEachAlmaThreadMeta(
	ctx context.Context, conn *sql.DB, dbPath string, dbMtimeNS int64,
	yield func(AlmaThreadMeta) error,
) error {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin alma meta read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	schema, err := detectAlmaSchema(ctx, tx)
	if err != nil {
		if _, ok := errors.AsType[AlmaUnsupportedSchemaError](err); ok {
			return nil
		}
		return err
	}
	digests, err := almaMessageDigests(ctx, tx, schema, "")
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, almaThreadSelectSQL(schema, false, false))
	if err != nil {
		return fmt.Errorf("query alma threads: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		row, err := scanAlmaThreadRow(rows)
		if err != nil {
			return fmt.Errorf("scan alma thread meta: %w", err)
		}
		md := digests[row.id]
		if !IsValidSessionID(row.id) || md.count == 0 {
			continue
		}
		meta := AlmaThreadMeta{
			RawID:       row.id,
			VirtualPath: AlmaVirtualPath(dbPath, row.id),
			UpdatedAt:   row.updatedAt,
			MTimeNS:     almaThreadMtimeNS(row, dbMtimeNS),
			Token:       almaThreadDigest(row, md),
		}
		if err := yield(meta); err != nil {
			return err
		}
	}
	return rows.Err()
}

func queryAlmaThreadMeta(
	ctx context.Context, conn *sql.DB, dbPath, threadID string, dbMtimeNS int64,
) (AlmaThreadMeta, bool, error) {
	if !IsValidSessionID(threadID) {
		return AlmaThreadMeta{}, false, nil
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return AlmaThreadMeta{}, false, fmt.Errorf("begin alma thread meta tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	schema, err := detectAlmaSchema(ctx, tx)
	if err != nil {
		if _, ok := errors.AsType[AlmaUnsupportedSchemaError](err); ok {
			return AlmaThreadMeta{}, false, nil
		}
		return AlmaThreadMeta{}, false, err
	}
	row, err := scanAlmaThreadRow(
		tx.QueryRowContext(ctx, almaThreadSelectSQL(schema, true, false), threadID),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AlmaThreadMeta{}, false, nil
	}
	if err != nil {
		return AlmaThreadMeta{}, false, fmt.Errorf("query alma thread %s: %w", threadID, err)
	}
	digests, err := almaMessageDigests(ctx, tx, schema, threadID)
	if err != nil {
		return AlmaThreadMeta{}, false, err
	}
	md := digests[row.id]
	if md.count == 0 {
		return AlmaThreadMeta{}, false, nil
	}
	return AlmaThreadMeta{
		RawID:       row.id,
		VirtualPath: AlmaVirtualPath(dbPath, row.id),
		UpdatedAt:   row.updatedAt,
		MTimeNS:     almaThreadMtimeNS(row, dbMtimeNS),
		Token:       almaThreadDigest(row, md),
	}, true, nil
}

func queryAlmaPresentThreadIDs(
	ctx context.Context, conn *sql.DB, threadIDs []string,
) (map[string]bool, error) {
	present := make(map[string]bool, len(threadIDs))
	if len(threadIDs) == 0 {
		return present, nil
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin alma presence tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	schema, err := detectAlmaSchema(ctx, tx)
	if err != nil {
		if _, ok := errors.AsType[AlmaUnsupportedSchemaError](err); ok {
			return present, nil
		}
		return nil, err
	}

	const batchSize = 400
	incognitoFilter := ""
	if schema.hasIncognito {
		incognitoFilter = " AND COALESCE(t.is_incognito, 0) = 0"
	}
	for start := 0; start < len(threadIDs); start += batchSize {
		end := min(start+batchSize, len(threadIDs))
		chunk := threadIDs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		q := fmt.Sprintf(`
			SELECT t.id
			FROM chat_threads t
			WHERE t.id IN (%s)%s
			  AND EXISTS (SELECT 1 FROM chat_messages m WHERE m.thread_id = t.id)
		`, placeholders, incognitoFilter)
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("query alma present threads: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan alma present thread: %w", err)
			}
			present[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return present, nil
}

// ParseAlmaDatabase opens dbPath read-only and parses every non-incognito
// non-empty thread into a ParseResult slice.
func ParseAlmaDatabase(
	ctx context.Context, dbPath, machine string,
) ([]ParseResult, error) {
	results, _, err := parseAlmaDatabaseWithExclusions(ctx, dbPath, machine)
	return results, err
}

func parseAlmaDatabaseWithExclusions(
	ctx context.Context, dbPath, machine string,
) ([]ParseResult, []string, error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("stat %s: %w", dbPath, err)
	}
	conn, err := OpenAlmaDB(dbPath)
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()

	dbMtimeNS := info.ModTime().UnixNano()
	if composite, err := sqliteDBCompositeMtime(dbPath, sqliteDBJournalSuffixes); err == nil {
		dbMtimeNS = composite
	}
	return parseAlmaAllFromDB(ctx, conn, dbPath, machine, info, dbMtimeNS)
}

func parseAlmaAllFromDB(
	ctx context.Context, conn *sql.DB, dbPath, machine string,
	dbInfo os.FileInfo, dbMtimeNS int64,
) ([]ParseResult, []string, error) {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("begin alma parse tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	schema, err := detectAlmaSchema(ctx, tx)
	if err != nil {
		return nil, nil, err
	}
	digests, err := almaMessageDigests(ctx, tx, schema, "")
	if err != nil {
		return nil, nil, err
	}
	rows, err := tx.QueryContext(ctx, almaThreadSelectSQL(schema, false, true))
	if err != nil {
		return nil, nil, fmt.Errorf("query alma threads: %w", err)
	}
	var (
		threads     []almaThreadRow
		excludedIDs []string
	)
	for rows.Next() {
		row, err := scanAlmaThreadRow(rows)
		if err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("scan alma thread: %w", err)
		}
		if !IsValidSessionID(row.id) {
			continue
		}
		if row.isIncognito {
			excludedIDs = append(excludedIDs, almaIDPrefix+row.id)
			continue
		}
		if digests[row.id].count == 0 {
			continue
		}
		threads = append(threads, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, err
	}
	rows.Close()

	slices.Sort(excludedIDs)

	results := make([]ParseResult, 0, len(threads))
	for i, row := range threads {
		if err := contextErrEvery(ctx, i); err != nil {
			return nil, nil, err
		}
		digest := almaThreadDigest(row, digests[row.id])
		res, ok, err := parseAlmaThreadFromRow(
			ctx, tx, schema, dbPath, machine, dbInfo, dbMtimeNS, row, digest,
		)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			results = append(results, res)
		}
	}
	return results, excludedIDs, nil
}

func parseAlmaThreadFromDB(
	ctx context.Context, conn *sql.DB, dbPath, threadID, machine string,
	dbInfo os.FileInfo, dbMtimeNS int64,
) (*ParseResult, bool, error) {
	if !IsValidSessionID(threadID) {
		return nil, false, nil
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, fmt.Errorf("begin alma thread parse tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	schema, err := detectAlmaSchema(ctx, tx)
	if err != nil {
		return nil, false, err
	}
	row, err := scanAlmaThreadRow(
		tx.QueryRowContext(ctx, almaThreadSelectSQL(schema, true, true), threadID),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("query alma thread %s: %w", threadID, err)
	}
	if row.isIncognito {
		return nil, true, nil
	}
	digests, err := almaMessageDigests(ctx, tx, schema, threadID)
	if err != nil {
		return nil, false, err
	}
	md := digests[row.id]
	if md.count == 0 {
		return nil, false, nil
	}
	digest := almaThreadDigest(row, md)
	res, ok, err := parseAlmaThreadFromRow(
		ctx, tx, schema, dbPath, machine, dbInfo, dbMtimeNS, row, digest,
	)
	if err != nil || !ok {
		return nil, false, err
	}
	return &res, false, nil
}

type almaMessageRow struct {
	id               string
	parentID         string
	parentToolCallID string
	depth            int
	messageJSON      string
	timestamp        string
	metadataJSON     string
	createdAt        string
}

type almaThreadMetadata struct {
	ActivePath []string `json:"activePath"`
}

type almaMessagePayload struct {
	ID    string            `json:"id"`
	Role  string            `json:"role"`
	Parts []jsontext.Value  `json:"parts"`
}

type almaPartRaw struct {
	Type      string         `json:"type"`
	Text      string         `json:"text"`
	Filename  string         `json:"filename"`
	MediaType string         `json:"mediaType"`
	URL       string         `json:"url"`
	ToolCallID string        `json:"toolCallId"`
	ToolName  string         `json:"toolName"`
	State     string         `json:"state"`
	Input     jsontext.Value `json:"input"`
	Output    jsontext.Value `json:"output"`
	ErrorText string         `json:"errorText"`
}

type almaMessageMetadata struct {
	Usage                   *almaUsagePayload `json:"usage"`
	SubagentTaskID          string            `json:"subagentTaskId"`
	SubagentParentMessageID string            `json:"subagentParentMessageId"`
	IsCompactionIndicator   bool              `json:"isCompactionIndicator"`
}

type almaUsagePayload struct {
	InputTokens       int `json:"inputTokens"`
	OutputTokens      int `json:"outputTokens"`
	TotalTokens       int `json:"totalTokens"`
	ReasoningTokens   int `json:"reasoningTokens"`
	CachedInputTokens int `json:"cachedInputTokens"`
}

func queryAlmaMessageRows(
	ctx context.Context, conn almaQuerier, schema almaSchema, threadID string,
) ([]almaMessageRow, error) {
	parentExpr := almaColExpr(schema.hasMsgParentID, "COALESCE(parent_id, '')", "''")
	tsExpr := almaColExpr(schema.hasMsgTimestamp, "COALESCE(timestamp, '')", "''")
	metaExpr := almaColExpr(schema.hasMsgMetadata, "COALESCE(metadata, '')", "''")
	ptcExpr := almaColExpr(schema.hasMsgParentToolCall, "COALESCE(parent_tool_call_id, '')", "''")
	depthExpr := almaColExpr(schema.hasMsgDepth, "COALESCE(depth, 0)", "0")
	orderExpr := "ORDER BY created_at ASC, rowid ASC"
	if schema.hasMsgDepth {
		orderExpr = "ORDER BY COALESCE(depth, 0) ASC, created_at ASC, rowid ASC"
	}

	q := fmt.Sprintf(`
		SELECT id, %s, %s, %s, COALESCE(message, ''), %s, %s, COALESCE(created_at, '')
		FROM chat_messages
		WHERE thread_id = ?
		%s
	`, parentExpr, ptcExpr, depthExpr, tsExpr, metaExpr, orderExpr)

	rows, err := conn.QueryContext(ctx, q, threadID)
	if err != nil {
		return nil, fmt.Errorf("query alma messages for %s: %w", threadID, err)
	}
	defer rows.Close()

	var out []almaMessageRow
	for rows.Next() {
		var r almaMessageRow
		if err := rows.Scan(
			&r.id, &r.parentID, &r.parentToolCallID, &r.depth,
			&r.messageJSON, &r.timestamp, &r.metadataJSON, &r.createdAt,
		); err != nil {
			return nil, fmt.Errorf("scan alma message: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func splitAlmaModel(raw string) (providerID, modelID string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if prov, model, ok := strings.Cut(raw, ":"); ok && prov != "" && model != "" {
		return prov, model
	}
	return "", raw
}

func parseAlmaThreadFromRow(
	ctx context.Context,
	conn almaQuerier,
	schema almaSchema,
	dbPath, machine string,
	dbInfo os.FileInfo,
	dbMtimeNS int64,
	thread almaThreadRow,
	threadDigest string,
) (ParseResult, bool, error) {
	rawRows, err := queryAlmaMessageRows(ctx, conn, schema, thread.id)
	if err != nil {
		return ParseResult{}, false, err
	}
	if len(rawRows) == 0 {
		return ParseResult{}, false, nil
	}

	var threadMeta almaThreadMetadata
	if thread.metadata != "" {
		_ = json.Unmarshal([]byte(thread.metadata), &threadMeta)
	}

	parsedMetaByID := make(map[string]almaMessageMetadata, len(rawRows))
	mainByID := make(map[string]almaMessageRow, len(rawRows))
	mainOrdered := make([]almaMessageRow, 0, len(rawRows))

	for _, r := range rawRows {
		var mm almaMessageMetadata
		if r.metadataJSON != "" {
			_ = json.Unmarshal([]byte(r.metadataJSON), &mm)
		}
		parsedMetaByID[r.id] = mm

		if isAlmaSubagentMessageRow(r, mm) {
			continue
		}
		mainByID[r.id] = r
		mainOrdered = append(mainOrdered, r)
	}

	selected := selectAlmaActiveRows(mainOrdered, mainByID, threadMeta.ActivePath)
	providerID, modelID := splitAlmaModel(thread.model)

	messages := make([]ParsedMessage, 0, len(selected))
	hasVisibleContent := false

	for i, r := range selected {
		if err := contextErrEvery(ctx, i); err != nil {
			return ParseResult{}, false, err
		}
		msg, ok := buildAlmaParsedMessage(
			r, parsedMetaByID[r.id], providerID, modelID, len(messages),
		)
		if !ok {
			continue
		}
		if msg.Content != "" || msg.ThinkingText != "" ||
			len(msg.ToolCalls) > 0 || len(msg.ToolResults) > 0 {
			hasVisibleContent = true
		}
		messages = append(messages, msg)
	}

	if len(messages) == 0 || !hasVisibleContent {
		return ParseResult{}, false, nil
	}

	startedAt := parseTimestamp(thread.createdAt)
	endedAt := parseTimestamp(thread.updatedAt)
	if startedAt.IsZero() {
		startedAt = messages[0].Timestamp
	}
	if endedAt.IsZero() {
		endedAt = messages[len(messages)-1].Timestamp
	}
	if startedAt.IsZero() {
		startedAt = endedAt
	}
	if endedAt.IsZero() {
		endedAt = startedAt
	}

	cwd := strings.TrimSpace(thread.cwd)
	project := ExtractProjectFromCwdWithBranchContext(ctx, cwd, "")
	if project == "" {
		project = "unknown"
	}

	var firstMessage string
	var userCount int
	for _, m := range messages {
		if m.IsSystem || m.Role != RoleUser || m.Content == "" {
			continue
		}
		userCount++
		if firstMessage == "" {
			firstMessage = truncate(
				strings.ReplaceAll(m.Content, "\n", " "), 300,
			)
		}
	}

	sessionName := strings.TrimSpace(thread.title)
	if firstMessage == "" {
		firstMessage = truncate(sessionName, 300)
	}

	sess := ParsedSession{
		ID:                 almaIDPrefix + thread.id,
		Project:            project,
		Machine:            machine,
		Agent:              AgentAlma,
		Cwd:                cwd,
		StartCwd:           cwd,
		FirstMessage:       firstMessage,
		SessionName:        sessionName,
		SessionNamePresent: sessionName != "",
		StartedAt:          startedAt,
		EndedAt:            endedAt,
		MessageCount:       len(messages),
		UserMessageCount:   userCount,
		File: FileInfo{
			Path:  AlmaVirtualPath(dbPath, thread.id),
			Size:  dbInfo.Size(),
			Mtime: almaThreadMtimeNS(thread, dbMtimeNS),
			Hash:  threadDigest,
		},
	}

	if parent := strings.TrimSpace(thread.parentThreadID); parent != "" && IsValidSessionID(parent) {
		sess.ParentSessionID = almaIDPrefix + parent
		sess.RelationshipType = RelFork
	}

	if err := accumulateMessageTokenUsageContext(ctx, &sess, messages); err != nil {
		return ParseResult{}, false, err
	}

	return ParseResult{Session: sess, Messages: messages}, true, nil
}

func isAlmaSubagentMessageRow(r almaMessageRow, mm almaMessageMetadata) bool {
	return r.parentToolCallID != "" ||
		mm.SubagentParentMessageID != "" ||
		mm.SubagentTaskID != "" ||
		strings.Contains(r.id, "--subagent-")
}

func selectAlmaActiveRows(
	mainOrdered []almaMessageRow,
	mainByID map[string]almaMessageRow,
	activePath []string,
) []almaMessageRow {
	if len(mainOrdered) == 0 {
		return mainOrdered
	}
	selected := make([]almaMessageRow, 0, len(activePath))
	seen := make(map[string]struct{}, len(activePath))
	missing := false
	for _, id := range activePath {
		if _, dup := seen[id]; dup {
			continue
		}
		row, ok := mainByID[id]
		if !ok {
			missing = true
			continue
		}
		seen[id] = struct{}{}
		selected = append(selected, row)
	}
	if !missing && len(selected) > 0 {
		return selected
	}
	// activePath had stale/missing IDs: recover the surviving parent_id chain
	// anchored at the last valid node, and walk down its latest descendants.
	childrenByParent := make(map[string][]almaMessageRow, len(mainOrdered))
	hasParentLinks := false
	for _, r := range mainOrdered {
		if r.parentID != "" {
			hasParentLinks = true
			childrenByParent[r.parentID] = append(childrenByParent[r.parentID], r)
		}
	}
	if !hasParentLinks {
		return mainOrdered
	}
	var anchor almaMessageRow
	if len(selected) > 0 {
		anchor = selected[len(selected)-1]
	} else {
		// With no usable activePath, walk a single branch from the
		// latest turn. Depth order alone can favor an abandoned branch.
		for _, row := range mainOrdered {
			if row.createdAt >= anchor.createdAt {
				anchor = row
			}
		}
	}
	// Walk upward via parent_id to build ancestors -> anchor.
	var ancestors []almaMessageRow
	visited := make(map[string]struct{}, len(mainOrdered))
	cur := anchor
	for {
		if _, loop := visited[cur.id]; loop {
			break
		}
		visited[cur.id] = struct{}{}
		ancestors = append(ancestors, cur)
		if cur.parentID == "" {
			break
		}
		parent, ok := mainByID[cur.parentID]
		if !ok {
			break
		}
		cur = parent
	}
	slices.Reverse(ancestors)
	// Walk downward from anchor picking the latest child at each step.
	curID := anchor.id
	for {
		kids := childrenByParent[curID]
		if len(kids) == 0 {
			break
		}
		next := kids[len(kids)-1]
		if _, loop := visited[next.id]; loop {
			break
		}
		visited[next.id] = struct{}{}
		ancestors = append(ancestors, next)
		curID = next.id
	}
	if len(ancestors) == 0 {
		return mainOrdered
	}
	return ancestors
}

func buildAlmaParsedMessage(
	r almaMessageRow,
	mm almaMessageMetadata,
	providerID, modelID string,
	ordinal int,
) (ParsedMessage, bool) {
	var payload almaMessagePayload
	if err := json.Unmarshal([]byte(r.messageJSON), &payload); err != nil {
		return ParsedMessage{}, false
	}

	var role RoleType
	switch strings.ToLower(strings.TrimSpace(payload.Role)) {
	case "user":
		role = RoleUser
	case "assistant":
		role = RoleAssistant
	case "system":
		role = RoleSystem
	default:
		return ParsedMessage{}, false
	}

	ts := parseTimestamp(r.timestamp)
	if ts.IsZero() {
		ts = parseTimestamp(r.createdAt)
	}

	var (
		textParts     []string
		thinkingParts []string
		toolCalls     []ParsedToolCall
		toolResults   []ParsedToolResult
	)

	for _, rawPart := range payload.Parts {
		var p almaPartRaw
		if err := json.Unmarshal(rawPart, &p); err != nil {
			continue
		}
		switch {
		case p.Type == "text":
			if strings.TrimSpace(p.Text) != "" {
				textParts = append(textParts, p.Text)
			}
		case p.Type == "reasoning":
			if t := strings.TrimSpace(p.Text); t != "" {
				thinkingParts = append(thinkingParts, t)
			}
		case p.Type == "file":
			textParts = append(textParts, almaFilePlaceholder(p))
		case p.Type == "step-start":
			// Internal step boundary; nothing to emit.
		case p.Type == "dynamic-tool" || strings.HasPrefix(p.Type, "tool-"):
			tc, tr, hasResult := buildAlmaToolPart(p)
			toolCalls = append(toolCalls, tc)
			if hasResult {
				toolResults = append(toolResults, tr)
			}
		}
	}

	content := strings.Join(textParts, "\n\n")
	thinking := strings.Join(thinkingParts, "\n\n")

	msg := ParsedMessage{
		Ordinal:           ordinal,
		Role:              role,
		Content:           content,
		ContentLength:     len(content),
		ThinkingText:      thinking,
		HasThinking:       thinking != "",
		HasToolUse:        len(toolCalls) > 0,
		ToolCalls:         toolCalls,
		ToolResults:       toolResults,
		IsSystem:          role == RoleSystem,
		IsCompactBoundary: mm.IsCompactionIndicator,
		Timestamp:         ts,
		tokenPresenceKnown: true,
	}

	if role == RoleAssistant {
		msg.Model = modelID
		msg.ProviderID = providerID
		applyAlmaUsage(&msg, mm.Usage)
	}

	if msg.Content == "" && msg.ThinkingText == "" &&
		len(msg.ToolCalls) == 0 && len(msg.ToolResults) == 0 {
		if role == RoleAssistant {
			return usageOnlyMessage(msg)
		}
		return ParsedMessage{}, false
	}
	return msg, true
}

func almaFilePlaceholder(p almaPartRaw) string {
	name := strings.TrimSpace(p.Filename)
	if name != "" {
		return "[file: " + name + "]"
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(p.MediaType)), "image/") {
		return "[image]"
	}
	return "[file]"
}

func buildAlmaToolPart(p almaPartRaw) (ParsedToolCall, ParsedToolResult, bool) {
	toolName := strings.TrimSpace(p.ToolName)
	if toolName == "" && strings.HasPrefix(p.Type, "tool-") {
		toolName = strings.TrimPrefix(p.Type, "tool-")
	}
	if toolName == "" {
		toolName = "tool"
	}

	var inputJSON string
	if len(p.Input) > 0 {
		trimmed := strings.TrimSpace(string(p.Input))
		if trimmed != "" && trimmed != "null" {
			inputJSON = sanitizeAlmaDataURIString(trimmed)
		}
	}

	filePath := extractAlmaToolFilePath(inputJSON)
	skillName := ""
	if strings.EqualFold(toolName, "Skill") {
		skillName = extractAlmaSkillName(inputJSON)
	}

	tc := ParsedToolCall{
		ToolUseID: strings.TrimSpace(p.ToolCallID),
		ToolName:  toolName,
		Category:  NormalizeToolCategory(toolName),
		InputJSON: inputJSON,
		FilePath:  filePath,
		SkillName: skillName,
	}

	state := strings.TrimSpace(p.State)
	resultText := almaToolOutputText(p.Output, p.ErrorText)
	if resultText == "" && !isAlmaTerminalToolState(state) {
		return tc, ParsedToolResult{}, false
	}

	var contentRaw string
	if resultText != "" {
		rawQuoted, err := json.Marshal(resultText)
		if err != nil {
			return tc, ParsedToolResult{}, false
		}
		contentRaw = string(rawQuoted)
	}
	tr := ParsedToolResult{
		ToolUseID:     tc.ToolUseID,
		Source:        toolName,
		Status:        state,
		ContentLength: len(resultText),
		ContentRaw:    contentRaw,
	}
	return tc, tr, true
}

func isAlmaTerminalToolState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "output-available", "output-error", "output-denied", "result", "error", "denied":
		return true
	default:
		return false
	}
}

func extractAlmaToolFilePath(inputJSON string) string {
	if inputJSON == "" {
		return ""
	}
	var obj struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
	}
	if err := json.Unmarshal([]byte(inputJSON), &obj); err != nil {
		return ""
	}
	if strings.TrimSpace(obj.FilePath) != "" {
		return strings.TrimSpace(obj.FilePath)
	}
	return strings.TrimSpace(obj.Path)
}

func extractAlmaSkillName(inputJSON string) string {
	if inputJSON == "" {
		return ""
	}
	var obj struct {
		Skill string `json:"skill"`
	}
	if err := json.Unmarshal([]byte(inputJSON), &obj); err != nil {
		return ""
	}
	return strings.TrimSpace(obj.Skill)
}

var almaDataURIBase64Re = regexp.MustCompile(`data:([a-zA-Z0-9.+/-]+);base64,[A-Za-z0-9+/=_-]+`)

func sanitizeAlmaDataURIString(s string) string {
	if !strings.Contains(s, ";base64,") {
		return s
	}
	return almaDataURIBase64Re.ReplaceAllStringFunc(s, func(match string) string {
		if strings.HasPrefix(strings.ToLower(match), "data:image/") {
			return "[image]"
		}
		return "[file]"
	})
}

func sanitizeAlmaJSONValue(v any) any {
	switch x := v.(type) {
	case string:
		return sanitizeAlmaDataURIString(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = sanitizeAlmaJSONValue(item)
		}
		return out
	case map[string]any:
		t, _ := x["type"].(string)
		tl := strings.ToLower(strings.TrimSpace(t))
		if tl == "image" || tl == "input_image" || tl == "image_url" || tl == "file" {
			filename, _ := x["filename"].(string)
			mediaType, _ := x["mediaType"].(string)
			if mediaType == "" {
				mediaType, _ = x["mimeType"].(string)
			}
			for _, key := range []string{"url", "image_url", "data", "uri"} {
				if sv, ok := x[key].(string); ok && (strings.Contains(sv, ";base64,") || (key == "data" && len(sv) > 64)) {
					if strings.TrimSpace(filename) != "" {
						return "[file: " + strings.TrimSpace(filename) + "]"
					}
					if tl != "file" || strings.HasPrefix(strings.ToLower(mediaType), "image/") || strings.HasPrefix(strings.ToLower(sv), "data:image/") {
						return "[image]"
					}
					return "[file]"
				}
			}
		}
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = sanitizeAlmaJSONValue(val)
		}
		return out
	default:
		return v
	}
}

func almaToolOutputText(output jsontext.Value, errorText string) string {
	var out string
	if len(output) > 0 {
		trimmed := strings.TrimSpace(string(output))
		if trimmed != "" && trimmed != "null" {
			var decoded any
			if err := json.Unmarshal(output, &decoded); err == nil {
				sanitized := sanitizeAlmaJSONValue(decoded)
				if asStr, ok := sanitized.(string); ok {
					out = asStr
				} else if encoded, err := json.Marshal(sanitized); err == nil {
					out = string(encoded)
				} else {
					out = sanitizeAlmaDataURIString(trimmed)
				}
			} else {
				out = sanitizeAlmaDataURIString(trimmed)
			}
		}
	}
	errTrimmed := sanitizeAlmaDataURIString(strings.TrimSpace(errorText))
	switch {
	case out != "" && errTrimmed != "":
		return out + "\n" + errTrimmed
	case errTrimmed != "":
		return errTrimmed
	default:
		return out
	}
}

func applyAlmaUsage(msg *ParsedMessage, u *almaUsagePayload) {
	if u == nil {
		return
	}
	// Alma records prompt inputTokens inclusive of cachedInputTokens.
	totalIn := max(0, u.InputTokens)
	cached := max(0, min(u.CachedInputTokens, totalIn))
	uncached := totalIn - cached
	out := max(0, u.OutputTokens)
	if totalIn == 0 && out == 0 {
		return
	}

	payload := struct {
		InputTokens          int `json:"input_tokens"`
		CacheReadInputTokens int `json:"cache_read_input_tokens,omitempty"`
		OutputTokens         int `json:"output_tokens"`
		ReasoningTokens      int `json:"reasoning_tokens,omitempty"`
	}{
		InputTokens:          uncached,
		CacheReadInputTokens: cached,
		OutputTokens:         out,
		ReasoningTokens:      max(0, u.ReasoningTokens),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	msg.TokenUsage = jsontext.Value(encoded)
	msg.ContextTokens = totalIn
	msg.OutputTokens = out
	msg.HasContextTokens = totalIn > 0
	msg.HasOutputTokens = out > 0
}
