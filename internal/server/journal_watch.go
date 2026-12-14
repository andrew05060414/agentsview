package server

import (
	"context"
	"time"

	"go.kenn.io/agentsview/internal/db"
)

// Per subscription. Probe only the indexed tail. A long scan can delay its
// broadcast, while repeated events for a sealed row need no new push.
type journalWake struct {
	seq, nonce int64
	sent       time.Time
}

func (w *journalWake) due(ctx context.Context, local *db.DB, now time.Time) bool {
	var seq, nonce int64
	err := local.Reader().QueryRow(ctx, `SELECT source_seq,nonce FROM chronicle_outbox o
    WHERE lane='live' AND retry_at<=unixepoch() AND digest=''
    AND NOT EXISTS(SELECT 1 FROM chronicle_outbox p WHERE p.session_id=o.session_id AND p.source_seq<o.source_seq)
	ORDER BY source_seq DESC LIMIT 1`).Scan(&seq, &nonce)
	if err != nil {
		return false
	}
	if seq == w.seq && nonce == w.nonce && now.Sub(w.sent) < 5*time.Second {
		return false
	}
	*w = journalWake{seq, nonce, now}
	return true
}
