package postgres

import (
	"context"
	"database/sql"
	"sort"

	"go.kenn.io/agentsview/internal/db"
)

// Compare all seven projections using the row boundaries recorded at
// decode time. Missing remote ordinals require normal reconciliation.
func (c *pushMessageComparison) journalDelta(snapshot *db.SessionMirrorSnapshot, boundary int) ([]db.Message, bool) {
	id := snapshot.Session.ID
	offsets := c.offsets[id]
	rows := snapshot.Messages
	if len(offsets) == 0 || len(offsets) > len(rows) {
		return nil, false
	}
	first := sort.Search(len(rows), func(i int) bool { return rows[i].Ordinal >= boundary })
	if len(rows)-first < 16 || rows[first].Ordinal != boundary {
		return nil, false
	}
	streams := comparisonStreams(c.messageFields(id))
	matched := 0
	var changed []db.Message
	for i, m := range rows {
		if i > 0 && m.Ordinal <= rows[i-1].Ordinal {
			return nil, false
		}
		r := offsets[m.Ordinal]
		if r != nil {
			matched++
			if i < first {
				continue
			}
			equal := true
			for field, local := range comparisonStreams(db.MessageComparisonRow(m, pgPushTimestampFingerprintText)) {
				span := r[field]
				if streams[field][span[0]:span[1]] != local {
					equal = false
					break
				}
			}
			if equal {
				continue
			}
		}
		changed = append(changed, m)
		if len(changed) > 64 || len(changed)*2 > len(rows)-first {
			return nil, false
		}
	}
	if matched != len(offsets) || len(changed) == 0 || changed[0].Ordinal != boundary {
		return nil, false
	}
	return changed, true
}

// The caller holds the session lock and checked pins. Replace the complete
// dependent set for each edited ordinal in the same transaction as the
// receipt. Leave unmodified rows and their search indexes untouched.
func writeJournalDelta(ctx context.Context, tx *sql.Tx, id string, delta []db.Message) (int, error) {
	ordinals := make([]int64, len(delta))
	for i, m := range delta {
		ordinals[i] = int64(m.Ordinal)
	}
	for _, query := range []string{
		"DELETE FROM tool_result_events WHERE session_id=$1 AND tool_call_message_ordinal=ANY($2)",
		"DELETE FROM tool_calls WHERE session_id=$1 AND message_ordinal=ANY($2)",
		"DELETE FROM messages WHERE session_id=$1 AND ordinal=ANY($2)",
	} {
		if _, err := tx.ExecContext(ctx, query, id, ordinals); err != nil {
			return 0, err
		}
	}
	if err := bulkInsertMessages(ctx, tx, id, delta); err != nil {
		return 0, err
	}
	if err := bulkInsertToolCalls(ctx, tx, id, delta); err != nil {
		return 0, err
	}
	if err := bulkInsertToolResultEvents(ctx, tx, id, delta); err != nil {
		return 0, err
	}
	return len(delta), nil
}
