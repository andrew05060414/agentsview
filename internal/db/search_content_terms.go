package db

import (
	"cmp"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// termsSnippetSeparator joins the per-term windows of a terms snippet when
// the matched terms sit too far apart to share one window.
const termsSnippetSeparator = " ... "

// ParseContentSearchTerms returns de-duplicated whitespace-separated literal
// terms while preserving first-seen spelling and order.
func ParseContentSearchTerms(pattern string) []string {
	fields := strings.Fields(pattern)
	seen := make(map[string]struct{}, len(fields))
	terms := make([]string, 0, len(fields))
	for _, field := range fields {
		key := strings.ToLower(field)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		terms = append(terms, field)
	}
	return terms
}

// ValidateTermsFilter validates the message-only, scope-aware terms mode.
func ValidateTermsFilter(f ContentSearchFilter) error {
	for _, source := range f.Sources {
		if source != "messages" {
			return searchInputErrorf(
				"search: terms searches messages only (got source %q)", source)
		}
	}
	return ValidateContentSearchScope(f.Scope)
}

// termsSQLFragments holds the SQL that differs between the backends that
// implement terms mode. Everything else in the query is shared so the
// exchange definition cannot drift between them.
type termsSQLFragments struct {
	systemPrefix               func(contentCol, roleCol string) string
	messageText, prefilterText string
	// bodyAgg concatenates an exchange's message content in ordinal order.
	bodyAgg string
	// timestamp and sessionSort select the match timestamp and the session
	// recency key; orderBySort orders by that key, newest first.
	timestamp, sessionSort, orderBySort string
}

var termsSQLByDialect = map[string]termsSQLFragments{
	"sqlite": {
		systemPrefix:  SystemPrefixSQL,
		messageText:   "COALESCE(m.dialogue_text, m.content)",
		prefilterText: "COALESCE(dialogue_text, content)",
		bodyAgg:       "GROUP_CONCAT(content, char(10) ORDER BY ordinal)",
		timestamp:     "COALESCE(m.timestamp,'')",
		sessionSort:   "COALESCE(s.ended_at, s.started_at, s.created_at)",
		orderBySort:   "julianday(sort_ts) DESC",
	},
	"postgres": {
		systemPrefix:  PostgresSystemPrefixSQL,
		messageText:   "COALESCE(m.dialogue_text, m.content)",
		prefilterText: "COALESCE(dialogue_text, content)",
		bodyAgg:       `STRING_AGG(content, E'\n' ORDER BY ordinal)`,
		timestamp:     "m.timestamp",
		sessionSort:   "COALESCE(s.ended_at, s.started_at, s.created_at)",
		orderBySort:   "sort_ts DESC NULLS LAST",
	},
}

// BuildTermsSearchSQL renders the terms-mode query for a dialect. It groups
// embeddable user/assistant rows into a transient exchange: one user message
// and the following assistant run on the same sidechain branch. Every term
// must occur literally somewhere in that exchange. Tool and system content
// never participates.
//
// Session scope follows the semantic modes: Scope governs subordinate
// visibility, so the sidebar-child exclusion is omitted and child sessions
// are exempt from the one-shot gate. Only sessions where each term occurs in
// some message are grouped, which keeps the aggregation off the rest of the
// archive; a term holds no whitespace, so it cannot span the newline that
// joins two messages and the prefilter never drops a real match. For the
// same reason, an exchange contains a term only when one of its messages
// does, so bodies are built only for exchanges where each term has a hit.
// Assistant rows before a session's first user message anchor no exchange,
// so those groups are dropped and assistant-only sessions never match.
//
// Columns: session_id, project, agent, transcript_revision, location, role,
// start_ordinal, timestamp, body, end_ordinal, relationship_type,
// parent_session_id, is_sidechain, subordinate, machine, display_name.
// ScanTermsMatches reads them.
func BuildTermsSearchSQL(
	f ContentSearchFilter, terms []string, dialect QueryDialect,
) (string, []any, error) {
	return buildTermsSearchSQL(f, terms, dialect, nil, false)
}

// BuildPostgresTermsSearchSQL renders the terms-mode query for PostgreSQL.
// The caller orders terms from most selective to least selective (lowest cost
// first) so anchor_sessions resolves the rarest term via GIN indexes, and
// top_turns / sub_turns lazily expand turns via LATERAL joins up to the
// requested cursor window before STRING_AGG.
func BuildPostgresTermsSearchSQL(
	f ContentSearchFilter, terms []string, dialect QueryDialect,
) (string, []any, error) {
	frag, ok := termsSQLByDialect[dialect.name]
	if !ok {
		return "", nil, searchInputErrorf(
			"search: terms mode is not supported on the %s backend", dialect.name)
	}
	return buildPostgresTermsAnchorSQL(f, terms, frag, dialect)
}

func buildPostgresTermsAnchorSQL(
	f ContentSearchFilter, terms []string, frag termsSQLFragments, dialect QueryDialect,
) (string, []any, error) {
	where, scopeArgs := termsScopeSQL(f, dialect)
	b := NewQueryBuilder(dialect, len(scopeArgs))

	anchor := terms[0]
	checkTerms := terms[1:]
	need := max(0, f.Cursor) + max(0, f.Limit) + 1

	text := func(alias string) string {
		return "COALESCE(" + alias + ".dialogue_text, " + alias + ".content)"
	}
	// Concatenating an empty string on per-session filters stops PostgreSQL from
	// picking global GIN BitmapAnd plans over cheap idx_messages_session_ordinal.
	textUnindexed := func(alias string) string {
		return "(" + text(alias) + " || '')"
	}
	notSys := func(alias string) string {
		if dialect.name == "postgres" {
			return "NOT " + alias + ".is_system"
		}
		return alias + ".is_system = " + dialect.falseLiteral
	}
	member := func(alias string) string {
		return alias + ".role IN ('user','assistant') AND " + notSys(alias) + " AND " +
			frag.systemPrefix(alias+".content", alias+".role")
	}
	turn := func(alias string) string {
		return alias + ".role = 'user' AND " + notSys(alias) + " AND " +
			frag.systemPrefix(alias+".content", alias+".role")
	}
	within := func(alias, exchange string) string {
		return alias + ".session_id = " + exchange + ".session_id" +
			" AND " + alias + ".ordinal >= " + exchange + ".start_ordinal" +
			" AND (" + exchange + ".next_start IS NULL OR " + alias + ".ordinal < " + exchange + ".next_start)" +
			" AND " + alias + ".is_sidechain = " + exchange + ".is_sidechain"
	}

	var ctes strings.Builder
	fmt.Fprintf(&ctes, `raw_scoped AS (
			SELECT s.id, s.project, s.agent, s.machine,
				COALESCE(s.display_name, s.session_name) AS display_name,
				s.transcript_revision AS transcript_revision,
				s.relationship_type AS relationship_type,
				COALESCE(s.parent_session_id,'') AS parent_session_id,
				%s AS sort_ts,
				(%s) AS sess_sub
			FROM (SELECT * FROM sessions WHERE %s) s
		), anchor_sessions AS MATERIALIZED (
			SELECT DISTINCT m.session_id AS id
			FROM messages m
			WHERE m.role IN ('user','assistant') AND %s
			  AND %s
		)`,
		frag.sessionSort, SubordinateSessionSQL("s"), where,
		notSys("m"), b.ContainsPredicate(text("m"), anchor))

	buildBranchCTE := func(name, scWhere, sidechainCond, subordinateLit string) {
		var lateralTurnExists strings.Builder
		for _, term := range checkTerms {
			fmt.Fprintf(&lateralTurnExists, `
				  AND EXISTS (
					SELECT 1 FROM messages x
					WHERE x.session_id = sc.id
					  AND x.ordinal >= st.start_ordinal
					  AND (nx.next_start IS NULL OR x.ordinal < nx.next_start)
					  AND x.is_sidechain = st.is_sidechain
					  AND %s
					  AND %s
				  )`, member("x"), b.ContainsPredicate(textUnindexed("x"), term))
		}
		anchorPred := b.ContainsPredicate(textUnindexed("h"), anchor)

		lateralLimit := ""
		if f.UniqueSessions {
			lateralLimit = "\n\t\t\t\tLIMIT 1"
		}

		fmt.Fprintf(&ctes, `, %s AS MATERIALIZED (
			SELECT sc.id AS session_id, sc.project, sc.agent, sc.machine,
				sc.display_name, sc.transcript_revision, sc.relationship_type,
				sc.parent_session_id, sc.sort_ts, %s AS subordinate,
				t.start_ordinal, t.next_start, t.is_sidechain
			FROM (
				SELECT sc.*
				FROM anchor_sessions a
				JOIN raw_scoped sc ON sc.id = a.id
				WHERE %s
				ORDER BY %s, sc.id ASC
				OFFSET 0
			) sc
			CROSS JOIN LATERAL (
				SELECT st.start_ordinal, nx.next_start, st.is_sidechain
				FROM (
					SELECT DISTINCT h.is_sidechain, (
						SELECT u.ordinal FROM messages u
						WHERE u.session_id = sc.id AND u.ordinal <= h.ordinal
						  AND u.is_sidechain = h.is_sidechain AND %s
						ORDER BY u.ordinal DESC LIMIT 1
					) AS start_ordinal
					FROM messages h
					WHERE h.session_id = sc.id AND %s AND %s
					  AND %s
					ORDER BY start_ordinal ASC, h.is_sidechain ASC
					OFFSET 0
				) st
				CROSS JOIN LATERAL (
					SELECT (
						SELECT u.ordinal FROM messages u
						WHERE u.session_id = sc.id AND u.ordinal > st.start_ordinal
						  AND u.is_sidechain = st.is_sidechain AND %s
						ORDER BY u.ordinal ASC LIMIT 1
					) AS next_start
					OFFSET 0
				) nx
				WHERE st.start_ordinal IS NOT NULL%s
				ORDER BY st.start_ordinal ASC, st.is_sidechain ASC%s
			) t
			LIMIT %s
		)`,
			name, subordinateLit,
			scWhere, strings.ReplaceAll(frag.orderBySort, "sort_ts", "sc.sort_ts"),
			turn("u"), sidechainCond, member("h"), anchorPred,
			turn("u"), lateralTurnExists.String(), lateralLimit,
			b.Add(need))
	}

	includeTop := f.Scope != "subordinate"
	includeSub := f.Scope != "top"
	if includeTop {
		buildBranchCTE("top_turns", "NOT sc.sess_sub", "NOT h.is_sidechain", dialect.falseLiteral)
	}
	if includeSub {
		subWhere := dialect.trueLiteral
		if includeTop {
			subWhere = "(SELECT count(*) FROM top_turns) < " + b.Add(need)
			if f.UniqueSessions {
				subWhere += " AND NOT EXISTS (SELECT 1 FROM top_turns tt WHERE tt.session_id = sc.id)"
			}
		}
		buildBranchCTE("sub_turns", subWhere, "(sc.sess_sub OR h.is_sidechain)", dialect.trueLiteral)
	}

	var pageSource string
	switch {
	case includeTop && includeSub:
		pageSource = "(SELECT * FROM top_turns UNION ALL SELECT * FROM sub_turns) all_turns"
	case includeTop:
		pageSource = "top_turns"
	default:
		pageSource = "sub_turns"
	}

	order := "subordinate ASC, " + frag.orderBySort + ", session_id ASC, start_ordinal ASC"
	pageCTE := `page AS (
			SELECT * FROM ` + pageSource + `
			ORDER BY ` + order + `
			LIMIT ` + b.Add(f.Limit+1) + ` OFFSET ` + b.Add(f.Cursor) + `
		)`

	query := `
		WITH ` + ctes.String() + `, ` + pageCTE + `
		SELECT p.session_id, p.project, p.agent, p.transcript_revision, 'message', 'user',
			p.start_ordinal, MIN(` + frag.timestamp + `),
			STRING_AGG(` + text("m") + `, E'\n' ORDER BY m.ordinal), MAX(m.ordinal),
			p.relationship_type, p.parent_session_id, p.is_sidechain, p.subordinate,
			p.machine, p.display_name
		FROM page p
		JOIN messages m ON ` + within("m", "p") + ` AND ` + member("m") + `
		GROUP BY p.session_id, p.project, p.agent, p.transcript_revision,
			p.start_ordinal, p.relationship_type, p.parent_session_id,
			p.is_sidechain, p.subordinate, p.machine, p.display_name, p.sort_ts
		ORDER BY p.subordinate ASC, ` + frag.orderBySort + `, p.session_id ASC, p.start_ordinal ASC`
	return query, append(scopeArgs, b.Args()...), nil
}

// termsScopeSQL renders the sessions WHERE clause that scopes a terms search,
// with its bind arguments.
func termsScopeSQL(f ContentSearchFilter, dialect QueryDialect) (string, []any) {
	sf := ContentSessionFilter(f)
	sf.ChildExemptOneShot = true
	where, scopeArgs := BuildSessionBaseFilterSQL(sf, dialect)
	b := NewQueryBuilder(dialect, len(scopeArgs))
	if ids := NormalizeExcludeSessionIDs(f.ExcludeSessionIDs); len(ids) > 0 {
		phs := make([]string, len(ids))
		for i, id := range ids {
			phs[i] = b.Add(id)
		}
		where += " AND id NOT IN (" + strings.Join(phs, ",") + ")"
	}
	return where, append(scopeArgs, b.Args()...)
}

// buildTermsSearchSQL renders the terms query. indexed holds the SQLite
// substring index query for each term the index should prefilter; the
// session prefilter then reads only the messages the index lists.
func buildTermsSearchSQL(
	f ContentSearchFilter, terms []string, dialect QueryDialect,
	indexed map[string]string, pgMaterialized bool,
) (string, []any, error) {
	frag, ok := termsSQLByDialect[dialect.name]
	if !ok {
		return "", nil, searchInputErrorf(
			"search: terms mode is not supported on the %s backend", dialect.name)
	}
	where, scopeArgs := termsScopeSQL(f, dialect)
	b := NewQueryBuilder(dialect, len(scopeArgs))

	scopedCTEs := fmt.Sprintf("scoped AS (\n\t\t\tSELECT id FROM sessions WHERE %s\n\t\t)", where)
	_ = pgMaterialized

	// SQLite binds ? placeholders by position, so the hit flags in the
	// eligible select list take their arguments before the prefilter.
	hitFlags := make([]string, len(terms))
	exchangeHits := make([]string, len(terms))
	hitTests := make([]string, len(terms))
	for i, term := range terms {
		hitFlags[i] = fmt.Sprintf(",\n\t\t\t\tCASE WHEN %s THEN 1 ELSE 0 END AS hit_%d",
			b.ContainsPredicate(frag.messageText, term), i)
		exchangeHits[i] = fmt.Sprintf(",\n\t\t\t\tMAX(hit_%d) OVER exchange AS exchange_hit_%d", i, i)
		hitTests[i] = fmt.Sprintf("h.exchange_hit_%d = 1", i)
	}
	var prefilter strings.Builder
	if !pgMaterialized {
		for _, term := range terms {
			listed := ""
			if query, ok := indexed[term]; ok {
				listed = "id IN (SELECT rowid FROM message_trigram_fts WHERE message_trigram_fts MATCH " +
					b.Add(query) + ")\n\t\t\t\t  AND "
			}
			prefilter.WriteString(`
			  AND m.session_id IN (
				SELECT session_id FROM messages
				WHERE ` + listed + `session_id IN (SELECT id FROM scoped)
				  AND ` + b.ContainsPredicate(frag.prefilterText, term) + ")")
		}
	}
	predicates := make([]string, 0, len(terms)+1)
	for _, term := range terms {
		predicates = append(predicates, b.ContainsPredicate("body", term))
	}
	switch f.Scope {
	case "top":
		predicates = append(predicates, "subordinate = "+dialect.falseLiteral)
	case "subordinate":
		predicates = append(predicates, "subordinate = "+dialect.trueLiteral)
	}

	fromExchanges := "FROM exchanges"
	if f.UniqueSessions {
		fromExchanges = `FROM (
			SELECT *, ROW_NUMBER() OVER (
				PARTITION BY session_id
				ORDER BY subordinate ASC, ` + frag.orderBySort + `, start_ordinal ASC
			) AS session_rn
			FROM exchanges
			WHERE ` + strings.Join(predicates, " AND ") + `
		) dedup WHERE session_rn = 1`
	} else {
		fromExchanges += "\n\t\tWHERE " + strings.Join(predicates, " AND ")
	}

	query := fmt.Sprintf(`
		WITH %s, eligible AS (
			SELECT m.session_id, m.ordinal, m.is_sidechain,
				CASE WHEN m.role = 'user' THEN 1 ELSE 0 END AS user_start%s
			FROM messages m
			JOIN scoped sc ON sc.id = m.session_id
			WHERE m.role IN ('user','assistant')
			  AND m.is_system = %s AND %s%s
		), tagged AS (
			SELECT *, SUM(user_start) OVER (
				PARTITION BY session_id, is_sidechain
				ORDER BY ordinal ROWS UNBOUNDED PRECEDING
			) AS exchange_no
			FROM eligible
		), hits AS (
			SELECT session_id, ordinal, is_sidechain, exchange_no%s
			FROM tagged
			WHERE exchange_no > 0
			WINDOW exchange AS (PARTITION BY session_id, is_sidechain, exchange_no)
		), members AS (
			SELECT h.session_id, s.project, s.agent, s.machine,
				COALESCE(s.display_name, s.session_name) AS display_name,
				s.transcript_revision AS transcript_revision,
				s.relationship_type AS relationship_type,
				COALESCE(s.parent_session_id,'') AS parent_session_id,
				m.role, h.ordinal, %s AS ts, %s AS content, h.is_sidechain,
				%s AS sort_ts,
				CASE WHEN h.is_sidechain = %s OR %s
					THEN %s ELSE %s END AS subordinate,
				h.exchange_no
			FROM hits h
			JOIN messages m ON m.session_id = h.session_id AND m.ordinal = h.ordinal
			JOIN sessions s ON s.id = h.session_id
			WHERE %s
		), exchanges AS (
			SELECT session_id, project, agent, machine, display_name, transcript_revision, relationship_type,
				parent_session_id, is_sidechain, subordinate, exchange_no,
				MIN(ordinal) AS start_ordinal, MAX(ordinal) AS end_ordinal,
				CASE WHEN exchange_no > 0 THEN 'user' ELSE 'assistant' END AS role,
				MIN(ts) AS ts,
				%s AS body,
				MAX(sort_ts) AS sort_ts
			FROM members
			WHERE exchange_no > 0
			GROUP BY session_id, project, agent, machine, display_name, transcript_revision, relationship_type,
				parent_session_id, is_sidechain, subordinate, exchange_no
		)
		SELECT session_id, project, agent, transcript_revision, 'message', role, start_ordinal,
			ts, body, end_ordinal, relationship_type, parent_session_id,
			is_sidechain, subordinate, machine, display_name
		%s
		ORDER BY subordinate ASC, %s, session_id ASC, start_ordinal ASC
		LIMIT %s OFFSET %s`,
		scopedCTEs, strings.Join(hitFlags, ""),
		dialect.falseLiteral, frag.systemPrefix("m.content", "m.role"),
		prefilter.String(), strings.Join(exchangeHits, ""),
		frag.timestamp, frag.messageText, frag.sessionSort,
		dialect.trueLiteral, SubordinateSessionSQL("s"),
		dialect.trueLiteral, dialect.falseLiteral,
		strings.Join(hitTests, " AND "), frag.bodyAgg,
		fromExchanges, frag.orderBySort,
		b.Add(f.Limit+1), b.Add(f.Cursor))
	return query, append(scopeArgs, b.Args()...), nil
}

// ScanTermsMatches reads BuildTermsSearchSQL rows into a page. The timestamp
// column's Go type differs per backend, so the caller supplies its scan
// destination and a formatter that reads the value scanned for the current
// row.
func ScanTermsMatches(
	rows *sql.Rows, f ContentSearchFilter, terms []string,
	timestampDest any, timestamp func() string,
) (ContentSearchPage, error) {
	matches := make([]ContentMatch, 0, f.Limit+1)
	for rows.Next() {
		var match ContentMatch
		var body string
		var endOrdinal int
		if err := rows.Scan(
			&match.SessionID, &match.Project, &match.Agent,
			&match.TranscriptRevision, &match.Location,
			&match.Role, &match.Ordinal, timestampDest, &body, &endOrdinal,
			&match.Relationship, &match.ParentSessionID, &match.Sidechain,
			&match.Subordinate, &match.Machine, &match.DisplayName,
		); err != nil {
			return ContentSearchPage{}, fmt.Errorf("scan terms match: %w", err)
		}
		match.Timestamp = timestamp()
		match.OrdinalRange = [2]int{match.Ordinal, endOrdinal}
		match.MatchedWords = countMatchedTerms(body, terms)
		match.Snippet = f.TermsSnippet(body, terms)
		matches = append(matches, match)
	}
	if err := rows.Err(); err != nil {
		return ContentSearchPage{}, fmt.Errorf("iterate terms matches: %w", err)
	}
	return f.Page(matches), nil
}

func countMatchedTerms(body string, terms []string) int {
	matched := 0
	for _, term := range terms {
		if _, _, ok := CaseInsensitiveSpan(body, term); ok {
			matched++
		}
	}
	return matched
}

// TermsSnippet returns redacted context around the first occurrence of every
// term in an exchange body. Terms close enough to share context produce one
// window; distant terms produce separate windows joined by
// termsSnippetSeparator, so the snippet grows with the number of terms and
// never with the length of the exchange.
func (f ContentSearchFilter) TermsSnippet(body string, terms []string) string {
	type window struct{ lo, hi int }
	windows := make([]window, 0, len(terms))
	for _, term := range terms {
		start, end, ok := CaseInsensitiveSpan(body, term)
		if !ok {
			continue
		}
		lo, hi := SnippetBounds(body, start, end, ContentSnippetRadius)
		windows = append(windows, window{lo, hi})
	}
	if len(windows) == 0 {
		return f.BuildSnippet(body, 0, 0)
	}
	slices.SortFunc(windows, func(a, b window) int { return cmp.Compare(a.lo, b.lo) })
	merged := windows[:1]
	for _, w := range windows[1:] {
		last := &merged[len(merged)-1]
		if w.lo <= last.hi {
			last.hi = max(last.hi, w.hi)
			continue
		}
		merged = append(merged, w)
	}
	parts := make([]string, len(merged))
	for i, w := range merged {
		parts[i] = f.redactedWindow(body, w.lo, w.hi)
	}
	return strings.Join(parts, termsSnippetSeparator)
}
