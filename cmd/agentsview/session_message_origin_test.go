package main

import (
	"encoding/json/v2"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
)

func TestSessionMessageOrigin(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  db.Message
		want string
	}{
		{"legacy", db.Message{Role: "user"}, "unknown"},
		{"sdk", db.Message{Role: "user", SourceType: "user", PromptSource: "sdk"}, "unknown"},
		{"typed", db.Message{Role: "user", SourceType: "user", PromptSource: "typed", Content: "Hook name: quoted"}, "human"},
		{"sidechain", db.Message{Role: "user", SourceType: "user", PromptSource: "typed", IsSidechain: true}, "unknown"},
		{"assistant", db.Message{Role: "assistant"}, "agent"},
		{"relay", db.Message{Role: "user", SourceSubtype: "peer_message", IsSystem: true}, "agent"},
		{"injection", db.Message{Role: "user", IsSystem: true, PromptSource: "typed"}, "system"},
		{"hook", db.Message{Role: "user", SourceSubtype: "hook_additional_context"}, "system"},
		{"harness", db.Message{Role: "user", SourceSubtype: "harness_message"}, "system"},
		{"tool", db.Message{Role: "user", SourceSubtype: "tool_result"}, "tool"},
		{"material", db.Message{Role: "user", Content: "<pasted_content>text</pasted_content>"}, "material"},
		{"truncated", db.Message{Role: "user", SourceType: "user", PromptSource: "typed", Content: "ask<pasted_content>lost"}, "unknown"},
		{"nested", db.Message{Role: "user", SourceType: "user", PromptSource: "typed", Content: "<pasted_content><ide_selection>x</ide_selection></pasted_content>"}, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := classifyMessageOrigin(tc.msg)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestSessionMessageOriginJSON(t *testing.T) {
	const quote = "<pasted_content id=\"x\">外部😀</pasted_content>"
	msg := db.Message{Role: "user", SourceType: "user", PromptSource: "typed", SourceUUID: "row", Ordinal: 7, Content: "看😀" + quote + "再说"}
	list := service.MessageList{Messages: []db.Message{msg, {Role: "user", IsSystem: true}}, Count: 2, TranscriptRevision: "rev"}
	raw, err := json.Marshal(list, json.WithMarshalers(messageOriginMarshaler))
	require.NoError(t, err)
	var result struct {
		Messages []struct {
			Origin string       `json:"origin"`
			Spans  []originSpan `json:"origin_spans"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(raw, &result))
	require.Len(t, result.Messages, 2)
	assert.Equal(t, "unknown", result.Messages[0].Origin)
	end := 2 + utf8.RuneCountInString(quote)
	assert.Equal(t, []originSpan{{0, 2, "human"}, {2, end, "material"}, {end, end + 2, "human"}}, result.Messages[0].Spans)
	assert.Equal(t, "system", result.Messages[1].Origin)
	var restored service.MessageList
	require.NoError(t, json.Unmarshal(raw, &restored))
	assert.Equal(t, list.TranscriptRevision, restored.TranscriptRevision)
	require.Len(t, restored.Messages, 2)
	assert.Equal(t, msg.Content, restored.Messages[0].Content)
	assert.Equal(t, msg.SourceUUID, restored.Messages[0].SourceUUID)
	assert.Equal(t, msg.Ordinal, restored.Messages[0].Ordinal)
	assert.Equal(t, "user", restored.Messages[1].Role)
}
