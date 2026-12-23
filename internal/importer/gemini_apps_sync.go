package importer

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// The Gemini allowlist names the two read-only batchexecute RPCs. The
// extension's gemini_fetch.js turns each named parameter into the RPC's
// f.req argument and adds the page's request token, so the shapes are not
// literal URLs.
var geminiAppsRequests = browserRequests(parser.AgentGeminiApps)
var geminiAccountFingerprint = regexp.MustCompile(`^[0-9a-f]{12}$`)

const (
	geminiListRequest = iota
	geminiDetailRequest
	geminiAccountRequest
)

const (
	geminiListRPC   = "MaZiqc"
	geminiDetailRPC = "hNvQHb"
)

// errGeminiRejected marks one conversation that Gemini refused to return.
var errGeminiRejected = errors.New("request rejected by Gemini")

// geminiDetailGap delays each conversation page request by 3 s with jitter,
// the same pacing as ChatGPT. Tests set it to zero to disable pacing.
var geminiDetailGap = 3 * time.Second

func geminiRequest(shape int, chat, cursor string) string {
	return browserRequest(geminiAppsRequests, shape, "{chat}", url.QueryEscape(chat), "{cursor}", url.QueryEscape(cursor))
}

func geminiAppsPlatform() BrowserPlatform {
	return BrowserPlatform{
		Agent: parser.AgentGeminiApps, Label: "Gemini", StopOnRateLimit: true,
		AuthRequired: func(status int, _ []byte) bool { return status == 401 },
		Sync:         syncGeminiApps,
	}
}

func geminiAccountPath(path string, index int) string {
	return "/u/" + strconv.Itoa(index) + path
}

// geminiRPCPayload unwraps one batchexecute response: an anti-JSON prefix,
// length lines, and chunks whose "wrb.fr" entry for rpc carries the payload
// as a JSON string.
func geminiRPCPayload(platform BrowserPlatform, body []byte, rpc string) (jsontext.Value, error) {
	text := strings.TrimPrefix(strings.TrimSpace(string(body)), ")]}'")
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[") {
			continue
		}
		var entries []jsontext.Value
		if json.Unmarshal([]byte(line), &entries) != nil {
			continue
		}
		for _, entry := range entries {
			var fields []jsontext.Value
			if json.Unmarshal(entry, &fields) != nil || len(fields) < 3 {
				continue
			}
			var kind, id, payload string
			if json.Unmarshal(fields[0], &kind) != nil || kind != "wrb.fr" ||
				json.Unmarshal(fields[1], &id) != nil || id != rpc {
				continue
			}
			if json.Unmarshal(fields[2], &payload) != nil || payload == "" {
				// A null payload is Gemini refusing the call.
				return nil, errGeminiRejected
			}
			value := jsontext.Value(payload)
			if !value.IsValid() {
				return nil, platform.wrap(ErrBrowserFormat)
			}
			return value, nil
		}
	}
	return nil, platform.wrap(ErrBrowserFormat)
}

// geminiPage reads the cursor at index 1 and the array at index items.
func geminiPage(platform BrowserPlatform, payload jsontext.Value, items int) (jsontext.Value, string, error) {
	var page []jsontext.Value
	if json.Unmarshal(payload, &page) != nil {
		return nil, "", platform.wrap(ErrBrowserFormat)
	}
	var cursor string
	if len(page) > 1 {
		_ = json.Unmarshal(page[1], &cursor)
	}
	if len(page) <= items || string(page[items]) == "null" {
		return jsontext.Value("[]"), cursor, nil
	}
	if page[items].Kind() != '[' {
		return nil, "", platform.wrap(ErrBrowserFormat)
	}
	return page[items], cursor, nil
}

type geminiChat struct {
	id, title string
	updated   jsontext.Value
	updatedAt time.Time
}

// Positions inside one Gemini Apps list entry.
const (
	geminiChatID      = 0
	geminiChatTitle   = 1
	geminiChatUpdated = 5
)

func geminiListEntry(raw jsontext.Value) (geminiChat, bool) {
	var fields []jsontext.Value
	if json.Unmarshal(raw, &fields) != nil || len(fields) <= geminiChatUpdated {
		return geminiChat{}, false
	}
	var chat geminiChat
	if json.Unmarshal(fields[geminiChatID], &chat.id) != nil || !parser.ValidGeminiAppsChatID(chat.id) {
		return geminiChat{}, false
	}
	_ = json.Unmarshal(fields[geminiChatTitle], &chat.title)
	// An unreadable update time leaves updatedAt zero instead of dropping the
	// chat: freshness then cannot see list changes, and the pending rule
	// treats the chat as recently updated.
	if updatedAt, ok := parser.GeminiAppsTime(fields[geminiChatUpdated]); ok {
		chat.updated, chat.updatedAt = fields[geminiChatUpdated], updatedAt
	}
	return chat, true
}

// syncGeminiApps imports changed conversations from exactly one configured
// account slot. It verifies the fingerprint before reading that account's chats.
func syncGeminiApps(ctx context.Context, store BrowserSyncStore, fetch BrowserFetch, opts BrowserSyncOptions, cb *ImportCallbacks) (stats ImportStats, retErr error) {
	platform := geminiAppsPlatform()
	if opts.GeminiAccount == "" {
		return stats, errors.New("Gemini Sync requires one selected account fingerprint and slot")
	}
	if !geminiAccountFingerprint.MatchString(opts.GeminiAccount) {
		return stats, errors.New("Gemini account must be a 12-character lowercase SHA-256 fingerprint")
	}
	if opts.GeminiAccountSlot < 0 || opts.GeminiAccountSlot > 9 {
		return stats, errors.New("Gemini account slot must be between 0 and 9")
	}
	accountFetch := func(ctx context.Context, path string) (BrowserResponse, error) {
		return fetch(ctx, geminiAccountPath(path, opts.GeminiAccountSlot))
	}
	path := geminiRequest(geminiAccountRequest, "", "")
	account, available := browserAccount(ctx, accountFetch, path)
	if !available || account != opts.GeminiAccount {
		return stats, errors.New("Gemini selected account verification failed; Sync stopped")
	}
	runner := newBrowserSync(store, platform, &stats, opts, cb)
	runner.refused = errGeminiRejected
	var ids []string
	err := syncGeminiAccount(ctx, platform, runner, accountFetch, opts, &ids)
	if err != nil {
		return stats, err
	}
	return stats, errors.Join(runner.confirmAccount(ctx, accountFetch, path, account, ids), ctx.Err())
}

func (c geminiChat) sessionID() string { return "gemini-apps:" + c.id }

func (c geminiChat) freshness(session *db.Session) uint64 {
	marker := ""
	if !c.updatedAt.IsZero() {
		marker = strconv.FormatInt(c.updatedAt.UnixNano(), 10)
	}
	return browserFreshness(marker, session)
}

// syncGeminiAccount syncs one Google account slot's chat list into stats.
func syncGeminiAccount(ctx context.Context, platform BrowserPlatform, runner *browserSync, fetch BrowserFetch, opts BrowserSyncOptions, ids *[]string) error {
	chats, err := listGeminiChats(ctx, platform, runner, fetch)
	if err != nil {
		return err
	}
	// Oldest first: when a run ends early, the chats it did not reach are the
	// newest ones, so they are still above the first unchanged list page.
	for _, chat := range slices.Backward(chats) {
		*ids = append(*ids, chat.sessionID())
		err := runner.conversation(ctx, chat.sessionID(), browserConversation{
			freshness: chat.freshness,
			fetch: func(ctx context.Context) ([]byte, error) {
				return fetchGeminiConversation(ctx, platform, fetch, chat)
			},
			parse: func(detail []byte) (parser.ParseResult, error) {
				result, err := parser.ParseGeminiAppsWebConversation(detail)
				if errors.Is(err, parser.ErrGeminiAppsWebFormat) {
					err = platform.wrap(ErrBrowserFormat)
				}
				return result, err
			},
			write: func(ctx context.Context, store db.Store, result parser.ParseResult) (importStatus, error) {
				return syncKeepingHistory(ctx, store, result, nil)
			},
			// A reply that never completes stops being refetched once the
			// chat has been quiet for a day.
			pending: func(detail []byte) bool {
				return parser.GeminiAppsWebPending(detail) && recentlyUpdated(chat.updatedAt, opts.now())
			},
		})
		if err != nil {
			return err
		}
	}
	return runner.formatErr
}

// listGeminiChats reads the chat list, newest first, up to and including the
// first page on which every chat is already stored and unchanged. Reading the
// whole list on every Sync makes Google answer with a verification page.
func listGeminiChats(ctx context.Context, platform BrowserPlatform, runner *browserSync, fetch BrowserFetch) ([]geminiChat, error) {
	var chats []geminiChat
	seen := make(map[string]struct{})
	// A page with no chats or a cursor seen before would loop forever. Paging
	// has no count limit, so a long list still finishes.
	cursor, cursors := "", map[string]struct{}{"": {}}
	for {
		raw, err := fetchBrowser(ctx, platform, fetch, geminiRequest(geminiListRequest, "", cursor))
		if err != nil {
			return nil, err
		}
		payload, err := geminiRPCPayload(platform, raw, geminiListRPC)
		if err != nil {
			return nil, err
		}
		items, next, err := geminiPage(platform, payload, 2)
		if err != nil {
			return nil, err
		}
		var entries []jsontext.Value
		if err := json.Unmarshal(items, &entries); err != nil {
			return nil, platform.wrap(ErrBrowserFormat)
		}
		unchanged := 0
		for _, item := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			chat, ok := geminiListEntry(item)
			if !ok {
				runner.stats.Errors++
				runner.cb.progress(*runner.stats)
				continue
			}
			if _, ok := seen[chat.id]; ok {
				continue
			}
			seen[chat.id] = struct{}{}
			chats = append(chats, chat)
			current, err := runner.current(ctx, chat.sessionID(), browserConversation{freshness: chat.freshness})
			if err != nil {
				return nil, err
			}
			if current {
				unchanged++
			}
		}
		if next == "" || unchanged == len(entries) {
			break
		}
		if _, ok := cursors[next]; ok {
			return nil, errors.New("the Gemini chat list repeated a page")
		}
		cursor, cursors[next] = next, struct{}{}
	}
	return chats, nil
}

// fetchGeminiConversation follows the turn cursor and assembles the pages
// for parser.ParseGeminiAppsWebConversation. The assembled conversation has
// the same limit as a single response, which also bounds its page count.
func fetchGeminiConversation(ctx context.Context, platform BrowserPlatform, fetch BrowserFetch, chat geminiChat) ([]byte, error) {
	conv := parser.GeminiAppsWebConversation{ID: chat.id, Title: chat.title, UpdatedAt: chat.updated}
	size, cursor, cursors := 0, "", map[string]struct{}{"": {}}
	for {
		if err := waitBrowserGap(ctx, geminiDetailGap); err != nil {
			return nil, err
		}
		raw, err := fetchBrowser(ctx, platform, fetch, geminiRequest(geminiDetailRequest, chat.id, cursor))
		if err != nil {
			return nil, err
		}
		payload, err := geminiRPCPayload(platform, raw, geminiDetailRPC)
		if err != nil {
			return nil, err
		}
		turns, next, err := geminiPage(platform, payload, 0)
		if err != nil {
			return nil, err
		}
		if size += len(turns); size > BrowserResponseLimit {
			return nil, platform.wrap(ErrBrowserResponseTooLarge)
		}
		conv.Turns = append(conv.Turns, turns)
		// A page with no turns ends the conversation even when it names a
		// cursor; following it could request empty pages without end.
		if next == "" || emptyJSONArray(turns) {
			break
		}
		if _, ok := cursors[next]; ok {
			return nil, fmt.Errorf("the Gemini conversation %s repeated a page", chat.id)
		}
		cursor, cursors[next] = next, struct{}{}
	}
	return json.Marshal(conv)
}

// emptyJSONArray reports whether value is an array with no elements.
func emptyJSONArray(value jsontext.Value) bool {
	var items []jsontext.Value
	return json.Unmarshal(value, &items) == nil && len(items) == 0
}
