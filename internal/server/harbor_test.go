package server

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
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
func TestHarborImportReturnsRetryableBusy(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "ingest.key")
	key := bytes.Repeat([]byte{'k'}, 64)
	require.NoError(t, os.WriteFile(keyPath, key, 0o600))
	previousKeyPath := harborIngestKeyPath
	harborIngestKeyPath = keyPath
	t.Cleanup(func() { harborIngestKeyPath = previousKeyPath })

	srv := testServer(t, 30*time.Second)
	started := make(chan struct{})
	release := make(chan struct{})
	exclusiveDone := make(chan error, 1)
	go func() {
		exclusiveDone <- srv.SerializeArchiveWrite(t.Context(), func() error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started

	stamp := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	importDone := make(chan error, 1)
	go func() {
		_, err := srv.importHarbor(t.Context(), &harborInput{
			Token: string(key),
			Body: harborTranscript{
				Source: "duet", Account: "main", Conversation: "busy",
				Messages: []harborMessage{{
					ID: "m1", Role: "user", Content: "hello", Timestamp: stamp,
				}},
			},
		})
		importDone <- err
	}()
	var err error
	timedOut := false
	select {
	case err = <-importDone:
	case <-time.After(2 * time.Second): //nolint:kennlint // deadlinetest: detects a lock implementation that waits instead of returning busy.
		timedOut = true
	}
	close(release)
	require.NoError(t, <-exclusiveDone)
	if timedOut {
		require.Fail(t, "Harbor import waited for the archive lock instead of returning retryable busy")
		return
	}

	var status huma.StatusError
	require.ErrorAs(t, err, &status)
	assert.Equal(t, 503, status.GetStatus())
	var headers huma.HeadersError
	require.ErrorAs(t, err, &headers)
	assert.Equal(t, writerClosedRetryAfterSeconds, headers.GetHeaders().Get("Retry-After"))
	var response *apiResponseError
	require.ErrorAs(t, err, &response)
	assert.Equal(t, "archive_busy", response.Code)
}

func TestHarborMalformed(t *testing.T) {
	m := harborMessage{"m1", "user", "ok", "2025-01-01T00:00:00Z", nil}
	for _, bad := range []harborMessage{m, {"m2", "system", "command", m.Timestamp, nil}, {"m2", "assistant", "ok", "2024-01-01T00:00:00Z", nil}, {"m2", "assistant", "\x00", m.Timestamp, nil}} {
		_, _, err := (harborTranscript{"duet", "main", "PX-1", []harborMessage{m, bad}}).parse()
		require.Error(t, err)
	}
}
