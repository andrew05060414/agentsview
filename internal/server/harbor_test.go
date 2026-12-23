package server

import (
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"path/filepath"
	"testing"
)

func TestHarborHistory(t *testing.T) {
	ctx := t.Context()
	d, e := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, e)
	defer d.Close()
	tr := harborTranscript{"duet", "main", "PX-1", []harborMessage{{"m1", "user", "普通文字 [Tool: ignored]", "2025-03-04T05:06:07.1234567Z", nil}}}
	put := func(expect string) {
		s, ms, e := tr.parse()
		require.NoError(t, e)
		s.Machine = "test"
		got, e := storeHarbor(ctx, d, s, ms)
		if expect == "conflict" {
			require.ErrorIs(t, e, errHarborConflict)
			return
		}
		require.NoError(t, e)
		require.Equal(t, expect, got)
	}
	put("created")
	put("unchanged")
	tr.Messages = append(tr.Messages, harborMessage{"m2", "assistant", "按原文保留", "2025-03-04T05:06:08Z", nil})
	put("appended")
	put("unchanged")
	tr.Messages[0].Content = "changed"
	put("conflict")
	tr.Account = "other"
	put("created")
}
func TestHarborMalformed(t *testing.T) {
	m := harborMessage{"m1", "user", "ok", "2025-01-01T00:00:00Z", nil}
	for _, bad := range []harborMessage{m, {"m2", "system", "command", m.Timestamp, nil}, {"m2", "assistant", "ok", "2024-01-01T00:00:00Z", nil}, {"m2", "assistant", "\x00", m.Timestamp, nil}} {
		_, _, err := (harborTranscript{"duet", "main", "PX-1", []harborMessage{m, bad}}).parse()
		require.Error(t, err)
	}
}
