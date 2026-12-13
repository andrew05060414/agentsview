//go:build pgtest

package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

func TestPushSnapshotAfterEnumeration(t *testing.T) {
	for _, mode := range []string{"new", "existing", "deleted"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			const id = "claude:snapshot"
			local := testDB(t)
			save := func(n int) {
				msgs := []db.Message{
					{SessionID: id, Ordinal: 0, Role: "user", Content: "first", ContentLength: 5},
					{SessionID: id, Ordinal: 1, Role: "assistant", Content: "reply", ContentLength: 5, HasToolUse: true, ToolCalls: []db.ToolCall{{ToolName: "Read", ToolUseID: "one", ResultEvents: []db.ToolResultEvent{{ToolUseID: "one", Source: "tool_result", Status: "completed", Content: "ok", ContentLength: 2}}}}},
				}
				_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
					Session:  db.Session{ID: id, Agent: "claude", Project: "example", Machine: "machine", MessageCount: n, CreatedAt: "2026-09-25T12:00:00Z"},
					Messages: msgs[:n], UsageEvents: []db.UsageEvent{{SessionID: id, Source: "session", InputTokens: n}},
				}})
				require.NoError(t, err)
			}
			if mode == "existing" {
				save(0)
			} else {
				save(1)
			}
			s, err := New(ctx, testPGSchemaURL(t, pgPushTestSchema), pgPushTestSchema, local, "machine", true, storage.PusherOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, s.Close()) })
			if mode == "existing" {
				_, err = s.Push(ctx, true, nil)
				require.NoError(t, err)
				save(1)
			}
			changed := false
			result, err := s.Push(ctx, mode != "existing", func(p storage.PushProgress) {
				if !changed && p.Phase == "preparing" && p.SessionsTotal > 0 && p.SessionsDone == p.SessionsTotal {
					changed = true
					save(2)
					if mode == "deleted" {
						require.NoError(t, local.SoftDeleteSession(ctx, id))
					}
				}
			})
			require.NoError(t, err)
			require.True(t, changed)
			require.Zero(t, result.Errors)
			var summary, body, calls, events, usage int
			var deleted bool
			require.NoError(t, s.pg.QueryRowContext(ctx, `SELECT message_count,deleted_at IS NOT NULL,
                (SELECT count(*) FROM messages WHERE session_id=$1),
                (SELECT count(*) FROM tool_calls WHERE session_id=$1),
                (SELECT count(*) FROM tool_result_events WHERE session_id=$1),
                (SELECT input_tokens FROM usage_events WHERE session_id=$1)
                FROM sessions WHERE id=$1`, id).Scan(&summary, &deleted, &body, &calls, &events, &usage))
			assert.Equal(t, 2, summary)
			assert.Equal(t, summary, body)
			assert.Equal(t, 1, calls)
			assert.Equal(t, 1, events)
			assert.Equal(t, 2, usage)
			assert.Equal(t, mode == "deleted", deleted)
			store := &Store{pg: s.pg}
			summaryRow, err := store.GetSession(ctx, id)
			require.NoError(t, err)
			if mode == "deleted" {
				assert.Nil(t, summaryRow)
			} else {
				require.NotNil(t, summaryRow)
				assert.Equal(t, body, summaryRow.MessageCount)
				messages, err := store.GetMessages(ctx, id, 0, 10, true)
				require.NoError(t, err)
				require.Len(t, messages, 2)
				assert.Equal(t, "reply", messages[1].Content)
			}
			next, err := s.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.Zero(t, next.SessionsPushed, "checkpoint must name the exact committed version")
		})
	}
}
