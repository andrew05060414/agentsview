package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/importer"
	"go.kenn.io/agentsview/internal/parser"
)

var chatGPTConversationIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func validChatGPTConversationID(id string) bool { return chatGPTConversationIDPattern.MatchString(id) }

func chromeWebStatusKey(id string) string {
	digest := sha256.Sum256([]byte(id))
	return hex.EncodeToString(digest[:6])
}

func (s *Server) runChromeChangeLoop(ctx context.Context, events <-chan string) {
	pending := make(map[string]struct{})
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-events:
			pending[id] = struct{}{}
		}
		// The content script already waits for generation to settle.
		timer := time.NewTimer(200 * time.Millisecond)
	collect:
		for {
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case id := <-events:
				pending[id] = struct{}{}
			case <-timer.C:
				break collect
			}
		}
		for id := range pending {
			s.refreshChatGPTFromChrome(ctx, id)
			delete(pending, id)
		}
	}
}

func (s *Server) refreshChatGPTFromChrome(parent context.Context, id string) {
	if !validChatGPTConversationID(id) || !s.chrome.syncMu.TryLock() {
		if validChatGPTConversationID(id) {
			time.AfterFunc(2*time.Second, func() {
				if parent.Err() != nil {
					return
				}
				s.chrome.mu.Lock()
				events := s.chrome.events
				s.chrome.mu.Unlock()
				if events != nil {
					select {
					case events <- id:
					default:
					}
				}
			})
		}
		return
	}
	defer s.chrome.syncMu.Unlock()

	now := time.Now()
	s.chrome.mu.Lock()
	if s.chrome.webStatus == nil {
		s.chrome.webStatus = make(map[string]chromeWebSyncStatus)
	}
	key := chromeWebStatusKey(id)
	status := s.chrome.webStatus[key]
	if status.NextRetry.After(now) {
		s.chrome.mu.Unlock()
		return
	}
	for _, item := range s.chrome.webStatus {
		if item.NextRetry.After(now) && (item.ErrorClass == "verification_required" ||
			item.ErrorClass == "auth_required" || item.ErrorClass == "rate_limited") {
			// Authentication and rate limits apply to the browser identity,
			// not just to the tab which first reported the problem.
			s.chrome.mu.Unlock()
			return
		}
	}
	status.State = "running"
	status.LastAttempt = now
	status.ErrorClass = ""
	s.chrome.webStatus[key] = status
	s.chrome.mu.Unlock()

	ctx, cancel := context.WithTimeout(parent, 4*time.Minute)
	defer cancel()
	local, ok := s.db.(*db.DB)
	var err error
	if !ok || s.db.ReadOnly() {
		err = errors.New("local writable archive unavailable")
	} else if err = s.requireSourceSync(ctx); err != nil {
		// Keep disabled or archive-only collection disabled for extension events too.
	} else if err = s.rejectWriterClosedWrite(); err != nil {
		// A writer maintenance barrier is reported as a source failure and retried later.
	} else {
		s.mu.RLock()
		cfg := s.cfg
		s.mu.RUnlock()
		if cfg.ChatGPT.Err != nil {
			err = fmt.Errorf("ChatGPT scope unavailable: %w", cfg.ChatGPT.Err)
		} else if len(cfg.ChatGPT.SelectedProjects()) == 0 && cfg.ChatGPT.SkipRegular {
			err = errors.New("ChatGPT scope is empty")
		} else if !s.chrome.Connected() {
			err = errors.New("Chrome host disconnected")
		} else {
			options := importer.BrowserSyncOptions{
				Machine:               cfg.InstallationID,
				ChatGPTProjects:       cfg.ChatGPT.SelectedProjects(),
				ChatGPTIncludeRegular: !cfg.ChatGPT.SkipRegular,
				ChatGPTConversationID: id,
			}
			platform, _ := importer.LookupBrowserPlatform(string(parser.AgentChatGPT))
			_, err = platform.Sync(ctx, local, func(ctx context.Context, path string) (importer.BrowserResponse, error) {
				return s.chrome.fetch(ctx, string(parser.AgentChatGPT), path)
			}, options, &importer.ImportCallbacks{SerializeWrite: func(write func() error) error {
				return s.SerializeArchiveWrite(ctx, write)
			}})
			if err == nil {
				if s.broadcaster != nil {
					s.broadcaster.Emit("sessions")
				}
				s.notifySessionMutation()
				s.notifyRecallCorpusMutation()
			}
		}
	}

	s.chrome.mu.Lock()
	status = s.chrome.webStatus[key]
	if err != nil && chromeWebErrorClass(err) == "out_of_scope" {
		// No private conversation identifier is retained for an out-of-scope ID.
		delete(s.chrome.webStatus, key)
		s.chrome.mu.Unlock()
		return
	}
	status.State = "ok"
	status.NextRetry = time.Time{}
	status.ErrorClass = ""
	if err != nil {
		status.State = "failed"
		status.Failures++
		status.ErrorClass = chromeWebErrorClass(err)
		delay := 30 * time.Second * time.Duration(1<<min(status.Failures-1, 5))
		if status.ErrorClass == "verification_required" || status.ErrorClass == "auth_required" {
			delay = 15 * time.Minute
		}
		if delay > 15*time.Minute {
			delay = 15 * time.Minute
		}
		status.NextRetry = time.Now().Add(delay)
	} else {
		status.LastSuccess = time.Now()
		status.Failures = 0
	}
	s.chrome.webStatus[key] = status
	if len(s.chrome.webStatus) > 256 {
		for key, item := range s.chrome.webStatus {
			if key != chromeWebStatusKey(id) && item.State != "running" {
				delete(s.chrome.webStatus, key)
				break
			}
		}
	}
	s.chrome.mu.Unlock()
}

func chromeWebErrorClass(err error) string {
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "sign-in required"), strings.Contains(text, "sign in"):
		return "auth_required"
	case strings.Contains(text, "http 403"), strings.Contains(text, "verification"), strings.Contains(text, "challenge"),
		strings.Contains(text, "account changed"):
		return "verification_required"
	case strings.Contains(text, "http 429"), strings.Contains(text, "rate limit"):
		return "rate_limited"
	case strings.Contains(text, "scope") || strings.Contains(text, "saved"):
		return "out_of_scope"
	case strings.Contains(text, "disconnected") || strings.Contains(text, "timeout"):
		return "source_unavailable"
	default:
		return "import_failed"
	}
}

type chromeWebStatusBody struct {
	State       string     `json:"state"`
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
	LastSuccess *time.Time `json:"last_success,omitempty"`
	NextRetry   *time.Time `json:"next_retry,omitempty"`
	Failures    int        `json:"failures"`
	ErrorClass  string     `json:"error_class,omitempty"`
	Queued      int        `json:"queued"`
}

type chromeWebStatusOutput struct{ Body chromeWebStatusBody }

func (s *Server) humaChromeWebStatus(_ context.Context, _ *struct{}) (*chromeWebStatusOutput, error) {
	s.chrome.mu.Lock()
	defer s.chrome.mu.Unlock()
	out := &chromeWebStatusOutput{Body: chromeWebStatusBody{State: "idle", Queued: len(s.chrome.events)}}
	for _, status := range s.chrome.webStatus {
		if out.Body.LastAttempt == nil || status.LastAttempt.After(*out.Body.LastAttempt) {
			attempt := status.LastAttempt
			out.Body.LastAttempt = &attempt
			out.Body.State = status.State
			out.Body.Failures = status.Failures
			out.Body.ErrorClass = status.ErrorClass
			if !status.NextRetry.IsZero() {
				retry := status.NextRetry
				out.Body.NextRetry = &retry
			}
		}
		if !status.LastSuccess.IsZero() && (out.Body.LastSuccess == nil || status.LastSuccess.After(*out.Body.LastSuccess)) {
			success := status.LastSuccess
			out.Body.LastSuccess = &success
		}
	}
	return out, nil
}
