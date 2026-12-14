package server

import (
	"maps"
	"sync"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/storage"
)

type journalTarget struct {
	local   *db.DB
	target  storage.ReplicaTarget
	scope   string
	migrate bool
	aliases map[string]string
}

// Lease one warm connection pool between change notifications. Never share
// an in-flight writer, keep a failed pusher or cross target boundaries.
type journalPusherSlot struct {
	mu      sync.Mutex
	key     journalTarget
	idle    storage.Pusher
	expires time.Time
	closed  bool
}

func (s *journalPusherSlot) take(key journalTarget) storage.Pusher {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.idle
	s.idle = nil
	if p == nil {
		return nil
	}
	k := s.key
	s.key = journalTarget{}
	if time.Now().Before(s.expires) && k.local == key.local && k.target == key.target &&
		k.scope == key.scope && k.migrate == key.migrate && maps.Equal(k.aliases, key.aliases) {
		return p
	}
	_ = p.Close()
	return nil
}

func (s *journalPusherSlot) put(key journalTarget, p storage.Pusher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.idle != nil {
		_ = p.Close()
		return
	}
	key.aliases = maps.Clone(key.aliases)
	s.key, s.idle = key, p
	s.expires = time.Now().Add(90 * time.Second)
}

func (s *journalPusherSlot) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.idle != nil {
		_ = s.idle.Close()
		s.idle = nil
	}
	s.key = journalTarget{}
}
