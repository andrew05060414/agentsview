package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/agentsview/internal/db"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

type harborMessage struct {
	ID        string `json:"id"`
	Role      string `json:"role" enum:"user,assistant"`
	Content   string `json:"content"`
	Timestamp string `json:"timestamp"`
	// Chronicle sends this on every message and keeps it in its own receipt store.
	// Without the field the strict decoder rejects the whole request.
	Metadata map[string]any `json:"metadata,omitempty"`
}
type harborTranscript struct {
	Source       string          `json:"source"`
	Account      string          `json:"account"`
	Conversation string          `json:"conversation_id"`
	Messages     []harborMessage `json:"messages" minItems:"1" maxItems:"1000"`
}
type harborInput struct {
	Token string `header:"X-Harbor-Import"`
	Body  harborTranscript
}
type harborOutput struct {
	Body struct {
		ID     string `json:"session_id"`
		Count  int    `json:"message_count"`
		Status string `json:"status"`
	}
}

var harborName = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,63}$")
var harborID = regexp.MustCompile("^[A-Za-z0-9._:-]{1,180}$")
var harborIngestKeyPath = "D:/Data/secrets/harbor-seven/ingest.key"
var errHarborConflict = errors.New("transcript conflict")

func (t harborTranscript) parse() (db.Session, []db.Message, error) {
	var s db.Session
	bad := errors.New("invalid transcript")
	if !harborName.MatchString(t.Source) || !harborName.MatchString(t.Account) || !harborID.MatchString(t.Conversation) || len(t.Messages) < 1 || len(t.Messages) > 1000 {
		return s, nil, bad
	}
	s.ID = fmt.Sprintf("harbor:%s-%x", t.Source, sha256.Sum256([]byte(t.Account+"\x00"+t.Conversation)))
	s.Project = "Harbor"
	s.Agent = "harbor"
	s.AgentLabel = t.Source
	label := "Harbor · " + t.Source + " · " + t.Conversation
	s.SessionName = &label
	seen := map[string]bool{}
	var last time.Time
	rows := make([]db.Message, len(t.Messages))
	for i, m := range t.Messages {
		stamp, e := time.Parse(time.RFC3339Nano, m.Timestamp)
		if e != nil || stamp.Before(last) || stamp.Year() < 2000 || stamp.After(time.Now().Add(10*time.Minute)) || seen[m.ID] || !harborID.MatchString(m.ID) || (m.Role != "user" && m.Role != "assistant") || len(m.Content) > 65536 || !utf8.ValidString(m.Content) || strings.TrimSpace(m.Content) == "" || strings.ContainsRune(m.Content, 0) {
			return s, nil, bad
		}
		seen[m.ID] = true
		last = stamp
		if m.Role == "user" {
			s.UserMessageCount++
		}
		rows[i] = db.Message{SessionID: s.ID, Ordinal: i, Role: m.Role, Content: m.Content, Timestamp: stamp.UTC().Format(time.RFC3339Nano), ContentLength: len(m.Content), DialogueText: &t.Messages[i].Content, SourceUUID: m.ID}
	}
	s.MessageCount = len(rows)
	s.StartedAt = &rows[0].Timestamp
	s.EndedAt = &rows[len(rows)-1].Timestamp
	s.FirstMessage = &rows[0].Content
	return s, rows, nil
}

// Only the authenticated local Chronicle writer submits normalized turns.
// Previously stored history must be an exact prefix of the submitted transcript.
func storeHarbor(ctx context.Context, local *db.DB, s db.Session, rows []db.Message) (string, error) {
	old, e := local.GetSession(ctx, s.ID)
	if e != nil {
		return "", e
	}
	status := "created"
	if old == nil {
		if _, exists := local.GetSessionMessageCount(ctx, s.ID); exists {
			return "", errHarborConflict
		}
	} else {
		if old.Agent != "harbor" || old.Project != "Harbor" || old.MessageCount > len(rows) {
			return "", errHarborConflict
		}
		prev, e := local.GetMessages(ctx, s.ID, 0, 1000, true)
		if e != nil {
			return "", e
		}
		if len(prev) != old.MessageCount {
			return "", errHarborConflict
		}
		for i, m := range prev {
			n := rows[i]
			if m.SourceUUID != n.SourceUUID || m.Role != n.Role || m.Content != n.Content || m.Timestamp != n.Timestamp {
				return "", errHarborConflict
			}
		}
		if len(prev) == len(rows) {
			return "unchanged", nil
		}
		status = "appended"
	}
	return status, local.UpsertSessionWithMessages(ctx, s, rows)
}

func harborBusyError() error {
	headers := http.Header{}
	headers.Add("Retry-After", writerClosedRetryAfterSeconds)
	return huma.ErrorWithHeaders(&apiResponseError{
		Status:  http.StatusServiceUnavailable,
		Code:    "archive_busy",
		Message: "archive is busy; retry shortly",
	}, headers)
}

func (s *Server) importHarbor(ctx context.Context, in *harborInput) (*harborOutput, error) {
	key, e := os.ReadFile(harborIngestKeyPath)
	if e != nil || len(key) != 64 || subtle.ConstantTimeCompare(key, []byte(in.Token)) != 1 {
		return nil, apiError(403, "local importer required")
	}
	local, ok := s.db.(*db.DB)
	if !ok || local.ReadOnly() || local.ArchiveContent().UsageOnly() {
		return nil, apiError(403, "transcript import unavailable")
	}
	if e := s.requireSourceSync(ctx); e != nil {
		return nil, e
	}
	if e := s.rejectWriterClosedWrite(); e != nil {
		return nil, e
	}
	sess, rows, e := in.Body.parse()
	if e != nil {
		return nil, apiError(400, "invalid transcript")
	}
	s.mu.RLock()
	sess.Machine = s.cfg.InstallationID
	s.mu.RUnlock()
	out := new(harborOutput)
	// Harbor is a foreground ingest request. Fail fast when the live archive
	// writer is busy so the caller can retry instead of waiting behind a full
	// reconciliation pass.
	e = s.tryArchiveWrite(ctx, func() error {
		var err error
		out.Body.Status, err = storeHarbor(ctx, local, sess, rows)
		return err
	})
	if errors.Is(e, errHarborConflict) {
		return nil, apiError(409, "transcript conflict")
	}
	if errors.Is(e, syncpkg.ErrSyncInProgress) {
		return nil, harborBusyError()
	}
	if errors.Is(e, db.ErrWriterClosed) {
		return nil, writerClosedError(s.archiveStale())
	}
	if e != nil {
		return nil, apiError(503, "archive unavailable")
	}
	if out.Body.Status != "unchanged" && s.broadcaster != nil {
		s.broadcaster.Emit("sessions")
	}
	out.Body.ID = sess.ID
	out.Body.Count = len(rows)
	return out, nil
}
