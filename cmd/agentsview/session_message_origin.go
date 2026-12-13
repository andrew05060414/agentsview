// ABOUTME: Add source annotations to CLI message reads without changing the
// archived transcript, its revision, or the daemon's wire format.
package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"regexp"
	"strings"
	"unicode/utf8"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

type originSpan struct {
	StartChar int    `json:"start_char"`
	EndChar   int    `json:"end_char"`
	Origin    string `json:"origin"`
}

var messageOriginMarshaler = json.MarshalToFunc(func(enc *jsontext.Encoder, m db.Message) error {
	type RawMessage db.Message
	origin, spans := classifyMessageOrigin(m)
	return json.MarshalEncode(enc, struct {
		RawMessage `json:",inline"`
		Origin     string       `json:"origin"`
		Spans      []originSpan `json:"origin_spans,omitempty"`
	}{RawMessage(m), origin, spans})
})

// A user role is a delivery channel. Only an explicit typing signal can
// promote its unquoted text to human input.
func classifyMessageOrigin(m db.Message) (string, []originSpan) {
	switch {
	case m.SourceSubtype == "peer_message":
		return "agent", nil
	case m.SourceSubtype == parser.SourceSubtypeToolResult || m.Role == "tool" || m.PromptSource == "tool":
		return "tool", nil
	case m.IsSystem || m.Role == "system" || m.SourceType == "system" || m.PromptSource == "system" ||
		m.IsCompactBoundary || parser.IsClaudeHookSubtype(m.SourceSubtype) ||
		m.SourceSubtype == parser.SourceSubtypeHarnessMessage || db.IsSystemPrefixed(m.Content, m.Role):
		return "system", nil
	case m.Role == "assistant":
		return "agent", nil
	case m.Role != "user":
		return "unknown", nil
	}
	base := "unknown"
	if m.PromptSource == "typed" && m.SourceType == "user" && m.SourceSubtype == "" &&
		!m.IsSidechain && !m.HasToolUse && !m.HasThinking {
		base = "human"
	}
	return splitOriginSpans(m.Content, base)
}

var originTag = regexp.MustCompile(`</?(pasted_content|system-reminder|ide_selection|ide_opened_file|teammate-message|cross-session-message)\b[^>]*>`)

func splitOriginSpans(text, base string) (string, []originSpan) {
	if !strings.Contains(text, "<") {
		return base, nil
	}
	// Include the delimiters in each non-human span. Unbalanced or nested
	// wrappers are ambiguous and must not promote any text to a user quote.
	var spans []originSpan
	last, offset := 0, 0
	appendThrough := func(end int, origin string) {
		if end == last {
			return
		}
		next := offset + utf8.RuneCountInString(text[last:end])
		spans = append(spans, originSpan{offset, next, origin})
		last, offset = end, next
	}
	open := ""
	for _, match := range originTag.FindAllStringSubmatchIndex(text, -1) {
		name := text[match[2]:match[3]]
		if text[match[0]+1] != '/' {
			if open != "" {
				return "unknown", nil
			}
			appendThrough(match[0], base)
			open = name
			continue
		}
		if name != open {
			return "unknown", nil
		}
		origin := "material"
		switch name {
		case "system-reminder":
			origin = "system"
		case "teammate-message", "cross-session-message":
			origin = "agent"
		}
		appendThrough(match[1], origin)
		open = ""
	}
	if open != "" {
		return "unknown", nil
	}
	if len(spans) == 0 {
		return base, nil
	}
	appendThrough(len(text), base)
	if len(spans) == 1 {
		return spans[0].Origin, spans
	}
	return "unknown", spans
}
