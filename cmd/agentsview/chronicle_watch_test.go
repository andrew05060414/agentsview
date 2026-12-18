package main

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestChronicleWatchTimings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	check := func(backend string, fast bool) {
		t.Helper()
		d, i := chronicleWatchTimings(path, backend, 5*time.Minute, 15*time.Minute)
		if fast {
			require.Equal(t, 350*time.Millisecond, d)
			require.Equal(t, 90*time.Second, i)
		} else {
			require.Equal(t, 5*time.Minute, d)
			require.Equal(t, 15*time.Minute, i)
		}
	}
	check("pg", false)
	for _, tt := range []struct {
		raw    string
		active bool
	}{
		{`{"mode":"active","database_id":"d","target":"t","watch_interval_sec":90,"watch_debounce_ms":350}`, true},
		{`{"mode":"capture","database_id":"d","target":"t","watch_interval_sec":90,"watch_debounce_ms":350}`, false},
		{`{"mode":"active","database_id":"d","target":"t","watch_interval_sec":1,"watch_debounce_ms":5}`, false},
		{`{"mode":"active","database_id":"d","target":"t"}`, false},
		{`{}`, false},
	} {
		require.NoError(t, os.WriteFile(path+".chronicle.json", []byte(tt.raw), 0600))
		check("pg", tt.active)
		check("clickhouse", false)
		d, i := chronicleWatchTimings(path, "pg", 500*time.Millisecond, 60*time.Second)
		require.Equal(t, 500*time.Millisecond, d)
		require.Equal(t, 60*time.Second, i)
	}
}
