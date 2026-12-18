package server

import (
	"encoding/json/v2"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

const sseWriteTimeout = 3 * time.Second

// SSE treats CR, LF and CRLF all as line ends; fold them to LF before the
// per-line "data:" framing so a bare CR cannot end a field early.
var sseLineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// SSEStream manages a Server-Sent Events connection.
type SSEStream struct {
	w http.ResponseWriter
	f http.Flusher
}

// Send writes an SSE event with the given name and string data.
// It returns false when the write fails.
func (s *SSEStream) Send(event, data string) bool {
	return s.send(event, data, nil)
}

// SendWithID writes an SSE event with an explicit last-event ID.
func (s *SSEStream) SendWithID(id, event, data string) bool {
	return s.send(event, data, &id)
}

func (s *SSEStream) send(event, data string, id *string) bool {
	// Apply a bounded write deadline when supported so a stalled
	// client cannot block handlers forever.
	rc := http.NewResponseController(s.w)
	_ = rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout))
	defer func() { _ = rc.SetWriteDeadline(time.Time{}) }()

	var frame strings.Builder
	if id != nil {
		frame.WriteString("id: ")
		frame.WriteString(*id)
		frame.WriteByte('\n')
	}
	frame.WriteString("event: ")
	frame.WriteString(event)
	frame.WriteByte('\n')
	if strings.ContainsRune(data, '\r') {
		data = sseLineBreaks.Replace(data)
	}
	for _, line := range strings.Split(data, "\n") {
		frame.WriteString("data: ")
		frame.WriteString(line)
		frame.WriteByte('\n')
	}
	frame.WriteByte('\n')
	if _, err := io.WriteString(s.w, frame.String()); err != nil {
		log.Printf("SSE write error for %q: %v", event, err)
		return false
	}
	s.f.Flush()
	return true
}

// SendJSON writes an SSE event with JSON-serialized data.
// Logs and skips the event if marshaling fails.
func (s *SSEStream) SendJSON(event string, v any) bool {
	data, err := json.Marshal(v)
	if err != nil {
		log.Printf("SSE marshal error for %q: %v", event, err)
		return false
	}
	return s.Send(event, string(data))
}

// ForceWriteDeadlineNow asks the underlying writer (when
// supported) to expire write deadlines immediately. This is used
// during shutdown to unblock stalled writes.
func (s *SSEStream) ForceWriteDeadlineNow() {
	rc := http.NewResponseController(s.w)
	_ = rc.SetWriteDeadline(time.Now())
}
