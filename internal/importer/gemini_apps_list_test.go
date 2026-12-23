package importer

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// geminiListFake serves chats as list pages of two, newest first, and logs
// what Sync requests.
type geminiListFake struct {
	t         *testing.T
	chats     []string
	updated   map[string]int64
	failList  string         // cursor of the list page that cannot be read
	failChats map[string]int // HTTP status by chat
	cursors   []string
	details   []string
}

func (f *geminiListFake) fetch(_ context.Context, path string) (BrowserResponse, error) {
	query, err := url.ParseQuery(path[strings.IndexByte(path, '?')+1:])
	require.NoError(f.t, err)
	if id := query.Get("chat"); id != "" {
		f.details = append(f.details, id)
		if status := f.failChats[id]; status != 0 {
			return BrowserResponse{Status: status}, nil
		}
		turn := geminiSyncTurn("1", "Question", fmt.Sprint("Answer ", f.updated[id]), 1_790_000_000)
		turn[0] = []any{id, "r_1"}
		return BrowserResponse{Status: 200, Body: geminiRPCBody(f.t, geminiDetailRPC, []any{[]any{turn}, nil, nil, []any{}})}, nil
	}
	cursor := query.Get("cursor")
	f.cursors = append(f.cursors, cursor)
	if cursor != "" && cursor == f.failList {
		return BrowserResponse{}, errors.New("cannot access contents of the page")
	}
	start := 0
	if cursor != "" {
		start, err = strconv.Atoi(cursor)
		require.NoError(f.t, err)
	}
	end := min(start+2, len(f.chats))
	var entries []any
	for _, id := range f.chats[start:end] {
		entries = append(entries, []any{id, "Chat", nil, nil, nil, []any{f.updated[id], 0}})
	}
	var next any
	if end < len(f.chats) {
		next = strconv.Itoa(end)
	}
	return BrowserResponse{Status: 200, Body: geminiRPCBody(f.t, geminiListRPC, []any{nil, next, entries})}, nil
}

// touch gives a chat a new turn, which moves it to the top of the list.
func (f *geminiListFake) touch(id string) {
	f.chats = slices.DeleteFunc(f.chats, func(chat string) bool { return chat == id })
	f.chats = slices.Insert(f.chats, 0, id)
	f.updated[id]++
}

func newGeminiListFake(t *testing.T, count int) *geminiListFake {
	t.Helper()
	f := &geminiListFake{t: t, updated: map[string]int64{}, failChats: map[string]int{}}
	for i := range count {
		id := fmt.Sprintf("c_%016x", i+1)
		f.chats = slices.Insert(f.chats, 0, id)
		f.updated[id] = 1_790_000_000
	}
	return f
}

// TestSyncGeminiListReadsPastChangedChats checks that a new turn in an old
// chat is fetched, and that the list is read on until a page has no change.
func TestSyncGeminiListReadsPastChangedChats(t *testing.T) {
	d := testDB(t)
	fake := newGeminiListFake(t, 8)
	oldest, second, third := fake.chats[7], fake.chats[6], fake.chats[5]
	_, err := syncGeminiTest(t.Context(), d, fake.fetch, geminiTestOptions, nil)
	require.NoError(t, err)

	for _, id := range []string{oldest, second, third} {
		fake.touch(id)
	}
	fake.cursors, fake.details = nil, nil
	stats, err := syncGeminiTest(t.Context(), d, fake.fetch, geminiTestOptions, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"", "2", "4"}, fake.cursors)
	assert.Equal(t, []string{oldest, second, third}, fake.details, "changed chats go from oldest to newest")
	assert.Equal(t, 3, stats.Updated)
}

// TestSyncGeminiListFailureImportsNothing checks that a list cut short
// imports nothing. Importing its newest pages would hide the unread chats
// below them from every later Sync.
func TestSyncGeminiListFailureImportsNothing(t *testing.T) {
	d := testDB(t)
	fake := newGeminiListFake(t, 8)
	fake.failList = "4"
	stats, err := syncGeminiTest(t.Context(), d, fake.fetch, geminiTestOptions, nil)
	require.ErrorContains(t, err, "cannot access contents")
	assert.Equal(t, []string{"", "2", "4"}, fake.cursors, "the failed page is not requested again")
	assert.Empty(t, fake.details)
	assert.Zero(t, stats.Imported)

	fake.failList = ""
	stats, err = syncGeminiTest(t.Context(), d, fake.fetch, geminiTestOptions, nil)
	require.NoError(t, err)
	assert.Equal(t, 8, stats.Imported)
}

// TestSyncGeminiListRetriesFailedNewChat checks that one new chat that could
// not be fetched keeps its list page from counting as unchanged.
func TestSyncGeminiListRetriesFailedNewChat(t *testing.T) {
	d := testDB(t)
	fake := newGeminiListFake(t, 6)
	failed := fake.chats[1]
	fake.failChats[failed] = 400
	stats, err := syncGeminiTest(t.Context(), d, fake.fetch, geminiTestOptions, nil)
	require.NoError(t, err)
	assert.Equal(t, 5, stats.Imported)

	delete(fake.failChats, failed)
	fake.cursors, fake.details = nil, nil
	stats, err = syncGeminiTest(t.Context(), d, fake.fetch, geminiTestOptions, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{failed}, fake.details)
	assert.Equal(t, []string{"", "2"}, fake.cursors)
	assert.Equal(t, 1, stats.Imported)
}
