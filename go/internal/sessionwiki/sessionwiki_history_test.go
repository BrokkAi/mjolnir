// Port of the tests of mj-sessionwiki/src/sessionwiki/history.rs, with its
// test-only items (query_in, query_in_with).
//
// Rust compares serde_json Values; the tests below build the same values
// from the answer's JSON text (jsonvalue.Parse, which holds what
// serde_json::Value holds) and index them as `value[a][b]` does: a string
// names an object member and an int an array element, and anything else is
// null.

package sessionwiki

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// historyQueryIn is Rust's test-only `query_in`: one request against an open
// index with no ownership.
func historyQueryIn(conn store.Queryer, request *core.HistoryRequest) (any, error) {
	return historyQueryInWith(conn, request, &topLevelSnapshot{}, mjimport.NewNativeScanCache())
}

// historyQueryInWith is Rust's `query_in_with`: one request against an open
// index.
func historyQueryInWith(conn store.Queryer, request *core.HistoryRequest, ownership *topLevelSnapshot, cache *mjimport.NativeScanCache) (any, error) {
	return historyQueryInFor(conn, request, ownership, cache, nil)
}

// The Rust tests build ownership views with Snapshot::for_test_top_level,
// for_test_child and for_test_native.

func testSnapshotTopLevel(sessionID string) topLevelSnapshot {
	return topLevelSnapshot{topLevelSessionIDs: map[string]struct{}{sessionID: {}}}
}

func testSnapshotChild(child, parent string) topLevelSnapshot {
	return topLevelSnapshot{
		childSessionIDs: map[string]struct{}{child: {}},
		childPointers:   map[string]childPointer{child: {childSessionID: child, parentSessionID: parent}},
	}
}

func testSnapshotNative(sessionID, nativeID string) topLevelSnapshot {
	return topLevelSnapshot{
		topLevelSessionIDs: map[string]struct{}{sessionID: {}},
		nativeToSession:    map[core.NativeIdentity]string{core.NativeIdentityKey(core.HarnessKindCodex, nativeID): sessionID},
	}
}

// testJSONAt is serde_json's `value[a][b]...`.
func testJSONAt(value any, path ...any) any {
	for _, step := range path {
		switch step := step.(type) {
		case string:
			object, ok := value.(jsonvalue.Object)
			if !ok {
				return nil
			}
			value, _ = object.Get(step)
		case int:
			array, ok := value.([]any)
			if !ok || step >= len(array) {
				return nil
			}
			value = array[step]
		default:
			panic("a JSON path steps by string or int")
		}
	}
	return value
}

// testJSONHas is serde_json's `value.get(key).is_some()`.
func testJSONHas(value any, key string) bool {
	object, ok := value.(jsonvalue.Object)
	if !ok {
		return false
	}
	_, found := object.Get(key)
	return found
}

func testJSONParse(t testing.TB, text string) any {
	t.Helper()
	value, err := jsonvalue.Parse([]byte(text))
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return value
}

// testJSONOf is an answer as its JSON text holds it.
func testJSONOf(t testing.TB, value any) any {
	t.Helper()
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		t.Fatalf("encode the answer: %v", err)
	}
	return testJSONParse(t, string(encoded))
}

func testJSONString(t testing.TB, value any) string {
	t.Helper()
	text, ok := value.(string)
	if !ok {
		t.Fatalf("%v is not a string", value)
	}
	return text
}

func testJSONArray(t testing.TB, value any) []any {
	t.Helper()
	array, ok := value.([]any)
	if !ok {
		t.Fatalf("%v is not an array", value)
	}
	return array
}

// testJSONExpect is `assert_eq!(value, expected)` where expected is JSON text.
func testJSONExpect(t testing.TB, what string, value any, expected string) {
	t.Helper()
	if want := testJSONParse(t, expected); !jsonvalue.Equal(value, want) {
		got, _ := jsonvalue.Marshal(value)
		t.Errorf("%s = %s, want %s", what, got, expected)
	}
}

// historyExec runs one statement of a test's setup, as Rust's
// `connection.execute(..).unwrap()`.
func historyExec(t testing.TB, conn store.Queryer, query string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func historyTestRequest(query core.HistoryQuery) *core.HistoryRequest {
	return &core.HistoryRequest{RequestID: "test", Query: query}
}

// historyAnswer is query_in(..).unwrap(), as JSON.
func historyAnswer(t testing.TB, conn store.Queryer, request *core.HistoryRequest) any {
	t.Helper()
	value, err := historyQueryIn(conn, request)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	return testJSONOf(t, value)
}

func historyAddMessages(t testing.TB, conn store.Queryer, id string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		historyExec(t, conn, "INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', ?2)", id, text)
	}
}

func historyReadRequest(id string) *core.HistoryRequest {
	return historyTestRequest(core.HistoryQueryReadSession{SessionID: id, Limit: 20, MaxChars: 1000})
}

func historyAddRoled(t testing.TB, conn store.Queryer, id string, messages ...[2]string) {
	t.Helper()
	for _, message := range messages {
		historyExec(t, conn, "INSERT INTO messages(session_id, role, text) VALUES (?1, ?2, ?3)", id, message[0], message[1])
	}
}

// historyRead is Rust's test helper `read`.
func historyRead(t testing.TB, conn store.Queryer, id string, role *string, tail bool, before *uint64, start, offset, maxChars uint64, maxMessageChars *uint64, limit uint64) any {
	t.Helper()
	return historyAnswer(t, conn, historyTestRequest(core.HistoryQueryReadSession{
		SessionID:       id,
		Start:           start,
		Offset:          offset,
		Role:            role,
		Limit:           limit,
		MaxChars:        maxChars,
		Tail:            tail,
		Before:          before,
		MaxMessageChars: maxMessageChars,
	}))
}

func testPtr[T any](value T) *T { return &value }

// historyIndices is Rust's test helper `indices`.
func historyIndices(t testing.TB, page any) []int64 {
	t.Helper()
	indices := []int64{}
	for _, message := range testJSONArray(t, testJSONAt(page, "messages")) {
		index, ok := testJSONAt(message, "i").(int64)
		if !ok {
			t.Fatalf("message index %v is not an integer", testJSONAt(message, "i"))
		}
		indices = append(indices, index)
	}
	return indices
}

func TestIndexedHistorySupportsSearchDrilldownArchivesAndResolution(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	for _, id := range []string{"session-one", "session-two"} {
		TagsTestingIndexRow(t, connection, id, "mjolnir")
	}
	historyExec(t, connection, "UPDATE files SET archived_at = '2026-09-19', started = '2026-09-19T00:00:00Z', ended = '2026-09-19T01:00:00Z' WHERE session_id = 'session-one'")
	historyExec(t, connection,
		"INSERT INTO messages(session_id, role, text) VALUES ('session-one', 'user', ?1)",
		"We chose zebraprotocol for reliable delivery. "+strings.Repeat("é🙂", 40_000))
	historyExec(t, connection, "INSERT INTO msgs(msgs) VALUES ('rebuild')")
	hits := historyAnswer(t, connection, historyTestRequest(core.HistoryQuerySearchSessions{Query: "zebraprotocol", Limit: 20}))
	testJSONExpect(t, `hits["sessions"][0]["id"]`, testJSONAt(hits, "sessions", 0, "id"), `"session-one"`)
	page := historyAnswer(t, connection, historyTestRequest(core.HistoryQueryReadSession{
		SessionID: "session-one", Start: 0, Offset: 0, Role: nil, Limit: 20, MaxChars: 64_000,
	}))
	if got := len([]rune(testJSONString(t, testJSONAt(page, "messages", 0, "text")))); got != 64_000 {
		t.Errorf("the first page holds %d characters, want 64000", got)
	}
	testJSONExpect(t, `page["next"]["offset"]`, testJSONAt(page, "next", "offset"), `64000`)
	hits = historyAnswer(t, connection, historyTestRequest(core.HistoryQuerySearchSession{
		SessionID: "session-one", Query: "zebraprotocol", Start: 0, Context: 0, Limit: 20, MaxChars: 16000,
	}))
	testJSONExpect(t, `hits["hits"][0]["i"]`, testJSONAt(hits, "hits", 0, "i"), `0`)
	cache := mjimport.NewNativeScanCache()
	ownership := topLevelSnapshot{}
	visibility := newQueryVisibility(&ownership, cache)
	if _, err := historyResolve(connection, "session-", visibility); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf(`resolving "session-": %v, want an ambiguous error`, err)
	}
	if _, err := historyResolve(connection, "absent", visibility); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf(`resolving "absent": %v, want a not found error`, err)
	}
	known := testSnapshotTopLevel("fresh")
	_, err := historyResolve(connection, "fresh", newQueryVisibility(&known, cache))
	if err == nil || err.Error() != `session "fresh" exists but is not in the index` {
		t.Errorf(`resolving "fresh": %v`, err)
	}
}

func TestTranscriptPagesPreserveUnicodeIndicesAndContinueInsideLargeMessages(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	TagsTestingIndexRow(t, connection, "unicode", "mjolnir")
	historyAddMessages(t, connection, "unicode", "é🙂abcdef")
	first := historyRead(t, connection, "unicode", nil, false, nil, 0, 0, 3, nil, 20)
	testJSONExpect(t, `first["messages"][0]["text"]`, testJSONAt(first, "messages", 0, "text"), `"é🙂a"`)
	testJSONExpect(t, `first["messages"][0]["text_chars"]`, testJSONAt(first, "messages", 0, "text_chars"), `8`)
	testJSONExpect(t, `first["messages"][0]["next_offset"]`, testJSONAt(first, "messages", 0, "next_offset"), `3`)
	testJSONExpect(t, `first["next"]`, testJSONAt(first, "next"), `{"start":0,"offset":3}`)
	second := historyRead(t, connection, "unicode", testPtr("user"), false, nil, 0, 3, 20, nil, 20)
	testJSONExpect(t, `second["messages"][0]["text"]`, testJSONAt(second, "messages", 0, "text"), `"bcdef"`)
	testJSONExpect(t, `second["next"]`, testJSONAt(second, "next"), `null`)
	if testJSONHas(testJSONAt(second, "messages", 0), "next_offset") {
		t.Errorf(`second["messages"][0] has a next_offset`)
	}
}

func TestReadSessionWalksBackwardThroughDialogueWithEarlierCursorsToTheStart(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	TagsTestingIndexRow(t, connection, "walk", "mjolnir")
	// 0 user, 1 tool, 2 assistant, 3 tool, 4 user, 5 tool, 6 assistant
	historyAddRoled(t, connection, "walk",
		[2]string{"user", "u0"},
		[2]string{"tool", "t1"},
		[2]string{"assistant", "a2"},
		[2]string{"tool", "t3"},
		[2]string{"user", "u4"},
		[2]string{"tool", "t5"},
		[2]string{"assistant", "a6"},
	)
	dialogue := testPtr("dialogue")
	page := historyRead(t, connection, "walk", dialogue, true, nil, 0, 0, 1000, nil, 2)
	if got := historyIndices(t, page); !slices.Equal(got, []int64{4, 6}) {
		t.Errorf("indices = %v, want [4 6]", got)
	}
	testJSONExpect(t, `page["earlier"]`, testJSONAt(page, "earlier"), `{"before":4}`)
	testJSONExpect(t, `page["next"]`, testJSONAt(page, "next"), `null`)
	page = historyRead(t, connection, "walk", dialogue, false, testPtr(uint64(4)), 0, 0, 1000, nil, 2)
	if got := historyIndices(t, page); !slices.Equal(got, []int64{0, 2}) {
		t.Errorf("indices = %v, want [0 2]", got)
	}
	// index 0 is the start
	testJSONExpect(t, `page["earlier"]`, testJSONAt(page, "earlier"), `null`)
	// Without a role filter, `before` still counts every message.
	page = historyRead(t, connection, "walk", nil, false, testPtr(uint64(2)), 0, 0, 1000, nil, 20)
	if got := historyIndices(t, page); !slices.Equal(got, []int64{0, 1}) {
		t.Errorf("indices = %v, want [0 1]", got)
	}
	testJSONExpect(t, `page["total_messages"]`, testJSONAt(page, "total_messages"), `7`)
	// Nothing precedes the first message.
	page = historyRead(t, connection, "walk", dialogue, false, testPtr(uint64(0)), 0, 0, 1000, nil, 20)
	if got := testJSONArray(t, testJSONAt(page, "messages")); len(got) != 0 {
		t.Errorf("messages = %v, want none", got)
	}
	testJSONExpect(t, `page["earlier"]`, testJSONAt(page, "earlier"), `null`)
	testJSONExpect(t, `page["next"]`, testJSONAt(page, "next"), `null`)
	// A page budget that cannot fit the earlier message stops before it.
	page = historyRead(t, connection, "walk", dialogue, true, nil, 0, 0, 3, nil, 20)
	if got := historyIndices(t, page); !slices.Equal(got, []int64{6}) {
		t.Errorf("indices = %v, want [6]", got)
	}
	testJSONExpect(t, `page["earlier"]`, testJSONAt(page, "earlier"), `{"before":6}`)
}

func TestAnOversizedFinalMessageIsCutWithAForwardCursorAndAnEarlierCursor(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	TagsTestingIndexRow(t, connection, "big", "mjolnir")
	long := strings.Repeat("é🙂", 50)
	historyAddRoled(t, connection, "big",
		[2]string{"user", "ask"},
		[2]string{"assistant", long},
		[2]string{"user", "later"},
	)
	// Oversized message selected by `before` emits `limit: 1` so continuing
	// it finishes message 1 without revisiting message 2.
	page := historyRead(t, connection, "big", nil, false, testPtr(uint64(2)), 0, 0, 10, nil, 20)
	if got := historyIndices(t, page); !slices.Equal(got, []int64{1}) {
		t.Errorf("indices = %v, want [1]", got)
	}
	testJSONExpect(t, `page["messages"][0]["text_chars"]`, testJSONAt(page, "messages", 0, "text_chars"), `100`)
	testJSONExpect(t, `page["next"]`, testJSONAt(page, "next"), `{"start":1,"offset":10,"limit":1}`)
	testJSONExpect(t, `page["earlier"]`, testJSONAt(page, "earlier"), `{"before":1}`)
	more := historyRead(t, connection, "big", nil, false, nil, 1, 10, 1000, nil, 1)
	if got := historyIndices(t, more); !slices.Equal(got, []int64{1}) {
		t.Errorf("indices = %v, want [1]", got)
	}
	testJSONExpect(t, `more["messages"][0]["offset"]`, testJSONAt(more, "messages", 0, "offset"), `10`)
	testJSONExpect(t, `more["messages"][0]["truncated"]`, testJSONAt(more, "messages", 0, "truncated"), `false`)
	if got, want := testJSONAt(more, "messages", 0, "text"), string([]rune(long)[10:]); got != want {
		t.Errorf(`more["messages"][0]["text"] = %v, want %q`, got, want)
	}
}

func TestSkimmingPagesOnWholeMessagesAndTreatsZeroAsUncapped(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	TagsTestingIndexRow(t, connection, "skim", "mjolnir")
	long := strings.Repeat("x", 500)
	historyAddRoled(t, connection, "skim",
		[2]string{"user", long},
		[2]string{"assistant", long},
		[2]string{"user", "short"},
		[2]string{"assistant", long},
	)
	// 120-char cap: the first message is shown cut, and its continuation is
	// advertised.
	page := historyRead(t, connection, "skim", nil, false, nil, 0, 0, 1000, testPtr(uint64(120)), 20)
	if got := historyIndices(t, page); !slices.Equal(got, []int64{0, 1, 2, 3}) {
		t.Errorf("indices = %v, want [0 1 2 3]", got)
	}
	if got := len(testJSONString(t, testJSONAt(page, "messages", 0, "text"))); got != 120 {
		t.Errorf("the first message is %d bytes, want 120", got)
	}
	testJSONExpect(t, `page["messages"][0]["text_chars"]`, testJSONAt(page, "messages", 0, "text_chars"), `500`)
	testJSONExpect(t, `page["messages"][0]["next_offset"]`, testJSONAt(page, "messages", 0, "next_offset"), `120`)
	testJSONExpect(t, `page["messages"][2]["text"]`, testJSONAt(page, "messages", 2, "text"), `"short"`)
	testJSONExpect(t, `page["next"]`, testJSONAt(page, "next"), `null`)
	// A budget of 241 fits two capped messages; the 5-char third no longer
	// fits and starts a whole next page.
	page = historyRead(t, connection, "skim", nil, false, nil, 0, 0, 241, testPtr(uint64(120)), 20)
	if got := historyIndices(t, page); !slices.Equal(got, []int64{0, 1}) {
		t.Errorf("indices = %v, want [0 1]", got)
	}
	testJSONExpect(t, `page["next"]`, testJSONAt(page, "next"), `{"start":2,"offset":0}`)
	// A cap above the page budget is clamped, so the first message still fits.
	page = historyRead(t, connection, "skim", nil, false, nil, 0, 0, 100, testPtr(uint64(5000)), 20)
	if got := historyIndices(t, page); !slices.Equal(got, []int64{0}) {
		t.Errorf("indices = %v, want [0]", got)
	}
	if got := len(testJSONString(t, testJSONAt(page, "messages", 0, "text"))); got != 100 {
		t.Errorf("the first message is %d bytes, want 100", got)
	}
	testJSONExpect(t, `page["next"]`, testJSONAt(page, "next"), `{"start":1,"offset":0}`)
	// Zero is "no cap", exactly like omitting it.
	zero := historyRead(t, connection, "skim", nil, false, nil, 0, 0, 600, testPtr(uint64(0)), 20)
	none := historyRead(t, connection, "skim", nil, false, nil, 0, 0, 600, nil, 20)
	if !jsonvalue.Equal(zero, none) {
		t.Errorf("a zero cap answered %v, an absent one %v", zero, none)
	}
	testJSONExpect(t, `zero["next"]`, testJSONAt(zero, "next"), `{"start":1,"offset":100}`)
	// Backward skim stops before a message that no longer fits.
	page = historyRead(t, connection, "skim", nil, true, nil, 0, 0, 200, testPtr(uint64(120)), 20)
	if got := historyIndices(t, page); !slices.Equal(got, []int64{2, 3}) {
		t.Errorf("indices = %v, want [2 3]", got)
	}
	testJSONExpect(t, `page["earlier"]`, testJSONAt(page, "earlier"), `{"before":2}`)
}

func TestReadSessionHeaderIsRedactedResolvesSelfAndOmitsConstantProse(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	TagsTestingIndexRow(t, connection, "caller1", "mjolnir")
	historyExec(t, connection, `UPDATE files SET title = 'deploy AKIAIOSFODNN7EXAMPLE', project = '',
                 started = '2026-11-01T00:00:00Z', ended = '2026-11-01T01:00:00Z'
                 WHERE session_id = 'caller1'`)
	historyAddRoled(t, connection, "caller1", [2]string{"user", "hello"}, [2]string{"assistant", "hi"})
	ownership := topLevelSnapshot{}
	cache := mjimport.NewNativeScanCache()
	selfRequest := func(tail bool) *core.HistoryRequest {
		return historyTestRequest(core.HistoryQueryReadSession{SessionID: "self", Limit: 20, MaxChars: 1000, Tail: tail})
	}
	value, err := historyRunQuery(connection, selfRequest(true), newQueryVisibility(&ownership, cache), testPtr("caller1"))
	if err != nil {
		t.Fatalf("read self: %v", err)
	}
	page := testJSONOf(t, value)
	testJSONExpect(t, `page["session_id"]`, testJSONAt(page, "session_id"), `"caller1"`)
	testJSONExpect(t, `page["tool"]`, testJSONAt(page, "tool"), `"mjolnir"`)
	if title := testJSONString(t, testJSONAt(page, "title")); !strings.Contains(title, "[redacted") {
		t.Errorf("title = %q, want it redacted", title)
	}
	if testJSONHas(page, "project") {
		t.Errorf("an empty project is omitted: %v", testJSONAt(page, "project"))
	}
	testJSONExpect(t, `page["started"]`, testJSONAt(page, "started"), `"2026-11-01T00:00:00Z"`)
	testJSONExpect(t, `page["ended"]`, testJSONAt(page, "ended"), `"2026-11-01T01:00:00Z"`)
	testJSONExpect(t, `page["total_messages"]`, testJSONAt(page, "total_messages"), `2`)
	if testJSONHas(testJSONAt(page, "messages", 0), "ts") {
		t.Errorf(`page["messages"][0] has a ts`)
	}
	// "self" with no calling session is an error, not a lookup for the word.
	_, err = historyRunQuery(connection, selfRequest(false), newQueryVisibility(&ownership, cache), nil)
	if err == nil || !strings.Contains(err.Error(), "calling session") {
		t.Errorf(`"self" without a caller: %v, want a calling session error`, err)
	}
	// A sub-agent reading "self" is pointed at its parent.
	child := testSnapshotChild("caller9", "caller1")
	_, err = historyRunQuery(connection, selfRequest(false), newQueryVisibility(&child, cache), testPtr("caller9"))
	if err == nil || !strings.Contains(err.Error(), "sub-agent caller9") || !strings.Contains(err.Error(), "parent session caller1") {
		t.Errorf(`a sub-agent reading "self": %v`, err)
	}
	// An unknown id explains why child and reviewer transcripts are missing.
	_, err = historyRunQuery(connection, historyReadRequest("absent"), newQueryVisibility(&ownership, cache), nil)
	if err == nil || !strings.Contains(err.Error(), "never indexed") || !strings.Contains(err.Error(), "report directory") {
		t.Errorf("an unknown id: %v", err)
	}
}

func TestTheRetiredSessionBriefStillExecutesForOlderWorkers(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	TagsTestingIndexRow(t, connection, "old1", "mjolnir")
	historyAddRoled(t, connection, "old1", [2]string{"user", "hello brief"})
	brief := historyAnswer(t, connection, historyTestRequest(core.HistoryQueryGetSessionBrief{SessionID: "old1", MaxChars: 4000}))
	testJSONExpect(t, `brief["session_id"]`, testJSONAt(brief, "session_id"), `"old1"`)
	if text := testJSONString(t, testJSONAt(brief, "text")); !strings.Contains(text, "hello brief") {
		t.Errorf("brief text = %q, want it to hold the message", text)
	}
}

// Hard-won: live-audit: a native UUID matched only through files.path was discarded for not prefixing the Mjolnir id.
func TestNativeUuidInTheIndexedPathResolvesItsSession(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	native := "019a0000-0000-7000-8000-00000000abcd"
	TagsTestingIndexRow(t, connection, "ffff0001", "codex")
	historyExec(t, connection, "UPDATE files SET path = ?1", "/home/user/.codex/sessions/rollout-"+native+".jsonl")
	historyAddMessages(t, connection, "ffff0001", "hello native")
	for _, input := range []string{native, native[:13]} {
		page := historyAnswer(t, connection, historyReadRequest(input))
		testJSONExpect(t, input+` page["session_id"]`, testJSONAt(page, "session_id"), `"ffff0001"`)
		testJSONExpect(t, input+` page["messages"][0]["text"]`, testJSONAt(page, "messages", 0, "text"), `"hello native"`)
	}
	// Literal IDs need not look like UUIDs or appear in the indexed path.
	for i, nativeID := range []string{"sample", "0123456789abcdef"} {
		sessionID := fmt.Sprintf("dsh-%d", i)
		TagsTestingIndexRow(t, connection, sessionID, "dsh")
		historyExec(t, connection, "UPDATE files SET native_id=?1 WHERE session_id=?2", nativeID, sessionID)
		historyAddMessages(t, connection, sessionID, "literalfilterword")
		historyExec(t, connection, "INSERT INTO msgs(msgs) VALUES ('rebuild')")
		answer := historyAnswer(t, connection, historyTestRequest(core.HistoryQuerySearchHistory{Query: "literalfilterword", SessionIDs: &[]string{nativeID}, Limit: 20}))
		testJSONExpect(t, nativeID+` result["sessions"][0]["session_id"]`, testJSONAt(answer, "sessions", 0, "session_id"), fmt.Sprintf("%q", sessionID))
	}

	for _, item := range []struct{ row, tool, id string }{{"open-upper", "opencode", "ses_AbCd1234"}, {"open-lower", "opencode", "ses_abcd1234"}, {"dsh-upper", "dsh", "Case:ID"}, {"dsh-lower", "dsh", "case:ID"}, {"project", "dsh", "ProjectAlpha"}} {
		TagsTestingIndexRow(t, connection, item.row, item.tool)
		historyExec(t, connection, "UPDATE files SET native_id=?1 WHERE session_id=?2", item.id, item.row)
		historyAddMessages(t, connection, item.row, "identity row")
	}
	for query, want := range map[string]string{"ses_AbCd1234": "open-upper", "ses_abcd1234": "open-lower", "Case:ID": "dsh-upper", "case:ID": "dsh-lower"} {
		page := historyAnswer(t, connection, historyReadRequest(query))
		testJSONExpect(t, query, testJSONAt(page, "session_id"), fmt.Sprintf("%q", want))
	}
	if _, err := historyQueryIn(connection, historyReadRequest("projecta")); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("projecta should not match ProjectAlpha: %v", err)
	}

	pathID := "ses_short:with+punctuation"
	TagsTestingIndexRow(t, connection, "opencode-path-id", "opencode")
	historyExec(t, connection, "UPDATE files SET path=?1 WHERE session_id='opencode-path-id'", "/source/opencode.db\x1f"+pathID)
	historyAddMessages(t, connection, "opencode-path-id", "pathfilterword")
	historyExec(t, connection, "INSERT INTO msgs(msgs) VALUES ('rebuild')")
	answer := historyAnswer(t, connection, historyTestRequest(core.HistoryQuerySearchHistory{Query: "pathfilterword", SessionIDs: &[]string{pathID}, Limit: 20}))
	testJSONExpect(t, "path native session filter", testJSONAt(answer, "sessions", 0, "session_id"), `"opencode-path-id"`)
	rows, err := queryRowsFrom(t.Context(), connection, pathID, 10, sessionMembership(nil), false, false, newQueryVisibility(&topLevelSnapshot{}, mjimport.NewNativeScanCache()))
	if err != nil || len(rows) != 1 || rows[0].ID != "opencode-path-id" {
		t.Fatalf("untabbed path ID: %+v %v", rows, err)
	}

}

func TestNativePrefixCombinesOwnedAndIndependentlyIndexedSessions(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	ownership := testSnapshotNative("owned", "019a1111-0000-7000-8000-00000000aaaa")
	cache := mjimport.NewNativeScanCache()
	for _, id := range []string{"owned", "independent"} {
		TagsTestingIndexRow(t, connection, id, "mjolnir")
	}
	historyExec(t, connection, "UPDATE files SET path='/native/019a1111-0000-7000-8000-00000000bbbb.jsonl' WHERE session_id='independent'")
	lookup := func() sessionLookup {
		t.Helper()
		found, err := historyResolveLookup(connection, "019a1111-0000", newQueryVisibility(&ownership, cache))
		if err != nil {
			t.Fatalf("resolve the native prefix: %v", err)
		}
		return found
	}
	switch found := lookup().(type) {
	case sessionLookupAmbiguous:
		if len(found.candidates) != 2 {
			t.Errorf("%d candidates, want 2", len(found.candidates))
		}
	default:
		t.Fatalf("expected both candidates, got %T", found)
	}
	historyExec(t, connection, "DELETE FROM files WHERE session_id='owned'")
	switch found := lookup().(type) {
	case sessionLookupResolved:
		if found.row.SessionID != "independent" {
			t.Errorf("resolved %q, want independent", found.row.SessionID)
		}
	default:
		t.Fatalf("expected readable independent session, got %T", found)
	}
}

func TestLookupsPointChildrenToParentsAndNameEveryAmbiguousCandidate(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	cache := mjimport.NewNativeScanCache()
	native := "019a1111-0000-7000-8000-00000000beef"
	for _, id := range []string{"aaaa0001", "aaaa0002"} {
		TagsTestingIndexRow(t, connection, id, "mjolnir")
	}
	historyAddMessages(t, connection, "aaaa0001", "mjolnir native")
	failure := func(ownership *topLevelSnapshot, id string) string {
		t.Helper()
		_, err := historyQueryInWith(connection, historyReadRequest(id), ownership, cache)
		if err == nil {
			return ""
		}
		return err.Error()
	}
	// A Mjolnir session answers to its native UUID, which its path never
	// holds.
	nativeOwner := testSnapshotNative("aaaa0001", native)
	value, err := historyQueryInWith(connection, historyReadRequest(native), &nativeOwner, cache)
	if err != nil {
		t.Fatalf("read the native id: %v", err)
	}
	testJSONExpect(t, `page["session_id"]`, testJSONAt(testJSONOf(t, value), "session_id"), `"aaaa0001"`)
	// A child names its parent instead of "not found", and a child id never
	// hides a visible top-level session that shares the prefix.
	child := testSnapshotChild("aaaa0009", "aaaa0001")
	message := failure(&child, "aaaa0009")
	if !strings.Contains(message, "sub-agent aaaa0009") || !strings.Contains(message, "parent session aaaa0001") {
		t.Errorf("%s", message)
	}
	message = failure(&child, "aaaa000")
	if !strings.Contains(message, "ambiguous") {
		t.Errorf("%s", message)
	}
	if !strings.Contains(message, "aaaa0001") || !strings.Contains(message, "aaaa0002") {
		t.Errorf("%s", message)
	}
	if !strings.Contains(message, "an indexed session") {
		t.Errorf("%s", message)
	}
	unindexed := testSnapshotTopLevel("bbbb0001")
	if message := failure(&unindexed, "bbbb"); !strings.Contains(message, "not in the index") {
		t.Errorf("%s", message)
	}
	// A Claude child's native ID cannot mask a visible Codex conversation.
	TagsTestingIndexRow(t, connection, "codex-shared", "codex")
	historyExec(t, connection, "UPDATE files SET native_id=?1 WHERE session_id='codex-shared'", native)
	historyAddMessages(t, connection, "codex-shared", "visible conversation")
	shared := testSnapshotChild("claude-child", "aaaa0001")
	shared.nativeChildPointers = map[core.NativeIdentity]childPointer{core.NativeIdentityKey(core.HarnessKindClaude, native): {childSessionID: "claude-child", parentSessionID: "aaaa0001"}}
	shared.childNativeIDs = map[core.NativeIdentity]struct{}{core.NativeIdentityKey(core.HarnessKindClaude, native): {}}
	value, err = historyQueryInWith(connection, historyReadRequest(native), &shared, cache)
	if err != nil {
		t.Fatalf("visible Codex with child UUID: %v", err)
	}
	testJSONExpect(t, `shared["session_id"]`, testJSONAt(testJSONOf(t, value), "session_id"), `"codex-shared"`)
	if message := failure(&shared, "claude-child"); !strings.Contains(message, "sub-agent claude-child") {
		t.Errorf("child Mjolnir ID: %s", message)
	}

	// Copies of the same native conversation prefer the managed row.
	value, err = historyQueryInWith(connection, historyReadRequest(native), &nativeOwner, cache)
	if err != nil {
		t.Fatalf("same conversation copies: %v", err)
	}
	testJSONExpect(t, "same conversation", testJSONAt(testJSONOf(t, value), "session_id"), `"aaaa0001"`)
	// An identical ID from another harness is a different conversation.
	TagsTestingIndexRow(t, connection, "dsh-shared", "dsh")
	historyExec(t, connection, "UPDATE files SET native_id=?1 WHERE session_id='dsh-shared'", native)
	if message := failure(&nativeOwner, native); !strings.Contains(message, "ambiguous") {
		t.Fatalf("cross-harness match should be ambiguous: %s", message)
	}

	// A hidden child's literal ID must not hide a visible SessionWiki prefix.
	TagsTestingIndexRow(t, connection, "hidden-native", "dsh")
	historyExec(t, connection, "UPDATE files SET native_id='abcd1234' WHERE session_id='hidden-native'")
	TagsTestingIndexRow(t, connection, "abcd1234-visible", "mjolnir")
	historyAddMessages(t, connection, "abcd1234-visible", "visible prefix")
	prefixOwner := testSnapshotChild("child-prefix", "aaaa0001")
	prefixOwner.childNativeIDs = map[core.NativeIdentity]struct{}{core.NativeIdentityKey(core.HarnessKindDsh, "abcd1234"): {}}
	value, err = historyQueryInWith(connection, historyReadRequest("abcd1234"), &prefixOwner, cache)
	if err != nil {
		t.Fatalf("visible session prefix: %v", err)
	}
	testJSONExpect(t, "visible session prefix", testJSONAt(testJSONOf(t, value), "session_id"), `"abcd1234-visible"`)

	// The same visibility-first rule applies to a visible native-ID prefix.
	TagsTestingIndexRow(t, connection, "hidden-native-prefix", "dsh")
	historyExec(t, connection, "UPDATE files SET native_id='abcd5678' WHERE session_id='hidden-native-prefix'")
	TagsTestingIndexRow(t, connection, "visible-native-prefix", "codex")
	historyExec(t, connection, "UPDATE files SET native_id='abcd5678-0000-4000-8000-000000000001' WHERE session_id='visible-native-prefix'")
	historyAddMessages(t, connection, "visible-native-prefix", "visible native prefix")
	prefixOwner.childNativeIDs[core.NativeIdentityKey(core.HarnessKindDsh, "abcd5678")] = struct{}{}
	value, err = historyQueryInWith(connection, historyReadRequest("abcd5678"), &prefixOwner, cache)
	if err != nil {
		t.Fatalf("visible native prefix: %v", err)
	}
	testJSONExpect(t, "visible native prefix", testJSONAt(testJSONOf(t, value), "session_id"), `"visible-native-prefix"`)

	// An exact SessionWiki ID wins over another row's literal native ID.
	TagsTestingIndexRow(t, connection, "literal-native-owner", "dsh")
	historyExec(t, connection, "UPDATE files SET native_id='exact-session-id' WHERE session_id='literal-native-owner'")
	TagsTestingIndexRow(t, connection, "exact-session-id", "mjolnir")
	historyAddMessages(t, connection, "exact-session-id", "exact session")
	value, err = historyQueryInWith(connection, historyReadRequest("exact-session-id"), &topLevelSnapshot{}, cache)
	if err != nil {
		t.Fatalf("exact session ID: %v", err)
	}
	testJSONExpect(t, "exact session ID", testJSONAt(testJSONOf(t, value), "session_id"), `"exact-session-id"`)

}

// Hard-won: live-audit: leading context rows used up `limit` before any matching message was returned.
func TestSearchSessionLimitCountsMatchingMessagesNotContext(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	TagsTestingIndexRow(t, connection, "session-ctx", "mjolnir")
	historyAddMessages(t, connection, "session-ctx",
		"filler 0",
		"filler 1",
		"filler 2",
		"filler 3",
		"filler 4",
		"filler 5",
		"filler 6",
		"needle seven",
		"needle eight",
		"needle nine",
	)
	hits := historyAnswer(t, connection, historyTestRequest(core.HistoryQuerySearchSession{
		SessionID: "session-ctx", Query: "needle", Start: 0, Context: 5, Limit: 2, MaxChars: 16_000,
	}))
	var anchors []int64
	for _, hit := range testJSONArray(t, testJSONAt(hits, "hits")) {
		if len(testJSONArray(t, testJSONAt(hit, "matches"))) != 0 {
			anchors = append(anchors, testJSONAt(hit, "i").(int64))
		}
	}
	if !slices.Equal(anchors, []int64{7, 8}) {
		t.Errorf("anchors = %v, want [7 8]", anchors)
	}
	testJSONExpect(t, `hits["next_start"]`, testJSONAt(hits, "next_start"), `9`)
	// context before the first anchor stays
	testJSONExpect(t, `hits["hits"][0]["i"]`, testJSONAt(hits, "hits", 0, "i"), `2`)
}

func TestAnUnclassifiableSessionIsSkippedWithOneNoticeInsteadOfFailingTheQuery(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	home := t.TempDir()
	broken := filepath.Join(home, "rollout-019a0000-0000-7000-8000-00000000dead.jsonl")
	if err := os.WriteFile(broken, []byte("this is not JSON\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"good", "broken"} {
		TagsTestingIndexRow(t, connection, id, "mjolnir")
		historyExec(t, connection, "INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', 'shared needle')", id)
	}
	historyExec(t, connection, "INSERT INTO msgs(msgs) VALUES ('rebuild')")
	historyExec(t, connection, "UPDATE files SET tool = 'codex', path = ?1 WHERE session_id = 'broken'", broken)
	value := historyAnswer(t, connection, historyTestRequest(core.HistoryQuerySearchHistory{
		Query: "needle", Limit: 20, MaxChars: 16_000,
	}))
	sessions := testJSONArray(t, testJSONAt(value, "sessions"))
	if len(sessions) != 1 {
		t.Fatalf("%d sessions, want 1", len(sessions))
	}
	testJSONExpect(t, `sessions[0]["session_id"]`, testJSONAt(sessions[0], "session_id"), `"good"`)
	notices := testJSONArray(t, testJSONAt(value, "notices"))
	if len(notices) != 1 {
		t.Fatalf("%d notices, want 1", len(notices))
	}
	if !strings.Contains(testJSONString(t, notices[0]), "broken") {
		t.Errorf("notice %v does not name the session", notices[0])
	}
}

const historyEndlessQuery = "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT count(*) FROM c"

// historyEndless is Rust's test helper `endless`: a statement that never
// finishes on its own, run on the budget.
func historyEndless(budget historyQueryBudget) (int64, error) {
	connection, err := store.OpenConnection(":memory:")
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	queryer, release, err := budget.install(connection)
	if err != nil {
		return 0, err
	}
	defer release()
	var count int64
	if err := queryer.QueryRow(historyEndlessQuery).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// Hard-won: live-audit: a timed-out query kept spinning in SQLite and held its permit, starving later queries.
func TestASpentDeadlineOrDroppedCallerStopsSqliteAndFreesThePermit(t *testing.T) {
	permits := make(chan struct{}, 4)
	started := time.Now()
	outcomes := make(chan error, 4)
	for range 4 {
		go func() {
			_, err := historyRunBounded(context.Background(), permits, 100*time.Millisecond, historyEndless)
			outcomes <- err
		}()
	}
	for range 4 {
		if err := <-outcomes; err == nil || err.Error() != historyTimedOut {
			t.Errorf("a spent deadline answered %v, want %q", err, historyTimedOut)
		}
	}
	// SQLite stopped itself: the five-second backstop never had to.
	if elapsed := time.Since(started); elapsed >= 4*time.Second {
		t.Errorf("the queries took %v, SQLite did not stop itself", elapsed)
	}
	if taken := len(permits); taken != 0 {
		t.Errorf("%d permits still taken, want 0", taken)
	}

	caller, abandon := context.WithCancel(context.Background())
	abandoned := make(chan error, 1)
	go func() {
		_, err := historyRunBounded(caller, permits, 600*time.Second, historyEndless)
		abandoned <- err
	}()
	time.Sleep(100 * time.Millisecond)
	if taken := len(permits); taken != 1 {
		t.Errorf("%d permits taken while the query runs, want 1", taken)
	}
	abandon()
	deadline := time.After(3 * time.Second)
	for range cap(permits) {
		select {
		case permits <- struct{}{}:
		case <-deadline:
			t.Fatal("the dropped query did not release its permit")
		}
	}
	<-abandoned //nolint:errcheck // the abandoned query ends with its cancellation
}

// historyTestWork is Rust's test helper `test_work`.
func historyTestWork(request *core.HistoryRequest, _ *historyQueryBudget, callerSessionID *string) (any, error) {
	connection, err := readableIndex()
	if err != nil {
		return nil, err
	}
	if connection == nil {
		return nil, errors.New("index is unreadable")
	}
	defer connection.Close()
	return historyQueryInFor(connection, request, &topLevelSnapshot{}, mjimport.NewNativeScanCache(), callerSessionID)
}

func TestFullTextSearchesWaitForTheMigrationWithoutHoldingHistoryPermits(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	TagsTestingIndexRow(t, connection, "aaaa0001", mjolnirTool)
	historyExec(t, connection, "INSERT INTO messages(session_id, role, text) VALUES ('aaaa0001', 'user', 'hello')")
	historyExec(t, connection, "INSERT INTO msgs(msgs) VALUES ('rebuild')")
	if _, err := brokksessionwiki.SetTokenizerSpec(connection, "trigram"); err != nil {
		t.Fatal(err)
	}
	permits := make(chan struct{}, 4)
	search := func(id string) core.HistoryRequest {
		return core.HistoryRequest{RequestID: id, Query: core.HistoryQuerySearchHistory{
			Query: "hello", Limit: 20, MaxChars: 16_000,
		}}
	}
	// More waiting searches than permits.
	results := make(chan core.HistoryResult, 5)
	for n := range 5 {
		request := search("search-" + string(rune('0'+n)))
		go func() {
			results <- historyExecuteWith(context.Background(), permits, request, nil, historyTestWork)
		}()
	}
	time.Sleep(400 * time.Millisecond)
	if len(results) != 0 {
		t.Errorf("%d waiting searches finished before the migration", len(results))
	}
	if taken := len(permits); taken != 0 {
		t.Errorf("%d permits taken by waiting searches, want 0", taken)
	}
	// A tool that does not read the FTS table runs at once on the same index.
	readDone := make(chan core.HistoryResult, 1)
	go func() {
		readDone <- historyExecuteWith(context.Background(), permits, *historyReadRequest("aaaa0001"), nil, historyTestWork)
	}()
	var read core.HistoryResult
	select {
	case read = <-readDone:
	case <-time.After(3 * time.Second):
		t.Fatal("a read_session call must not wait for the migration")
	}
	if read.IsError {
		t.Errorf("read_session failed: %s", read.Value)
	}
	testJSONExpect(t, `read.value["messages"][0]["text"]`, testJSONAt(testJSONParse(t, string(read.Value)), "messages", 0, "text"), `"hello"`)
	if err := migrateTokenizer(connection); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		select {
		case result := <-results:
			if result.IsError {
				t.Errorf("a waiting search failed: %s", result.Value)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a waiting search finishes after the migration")
		}
	}
	if taken := len(permits); taken != 0 {
		t.Errorf("%d permits taken at the end, want 0", taken)
	}
}

// The read_session and search_history headers carry indexed_at (when the
// row knows it) and active (only for Mjolnir sessions this daemon holds:
// a running session has a live worker, a stopped one does not). Other
// tools, and Mjolnir rows this daemon does not hold, omit active.
func TestHistoryHeadersCarryIndexedAtAndActive(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)

	runningID, stoppedID := "running-session", "stopped-session"
	otherID, ghostID := "other-session", "ghost-session"
	var state core.StateState
	state.Sessions.Insert(runningID, core.SessionRecord{ID: runningID, State: core.SessionStateRunning})
	state.Sessions.Insert(stoppedID, core.SessionRecord{ID: stoppedID, State: core.SessionStateStopped})
	snapshot := topLevelSnapshotFromState(&state, store.NativeConversations{})

	for _, row := range []struct{ id, tool string }{
		{runningID, "mjolnir"}, {stoppedID, "mjolnir"}, {otherID, "claude-code"}, {ghostID, "mjolnir"},
	} {
		TagsTestingIndexRow(t, connection, row.id, row.tool)
		historyExec(t, connection,
			"UPDATE files SET started = '2026-12-03T01:18:16+00:00', ended = '2026-12-09T00:00:00+00:00', indexed_at = '2026-12-09T01:00:00+00:00' WHERE session_id = ?1",
			row.id)
		historyAddMessages(t, connection, row.id, "zebraword prompt")
	}
	historyExec(t, connection, "INSERT INTO msgs(msgs) VALUES ('rebuild')")

	read := func(id string) any {
		t.Helper()
		value, err := historyQueryInWith(connection, historyReadRequest(id), &snapshot, mjimport.NewNativeScanCache())
		if err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		return testJSONOf(t, value)
	}

	page := read(runningID)
	testJSONExpect(t, `running["ended"]`, testJSONAt(page, "ended"), `"2026-12-09T00:00:00+00:00"`)
	testJSONExpect(t, `running["indexed_at"]`, testJSONAt(page, "indexed_at"), `"2026-12-09T01:00:00+00:00"`)
	testJSONExpect(t, `running["active"]`, testJSONAt(page, "active"), `true`)

	page = read(stoppedID)
	testJSONExpect(t, `stopped["active"]`, testJSONAt(page, "active"), `false`)
	testJSONExpect(t, `stopped["indexed_at"]`, testJSONAt(page, "indexed_at"), `"2026-12-09T01:00:00+00:00"`)

	page = read(otherID)
	if testJSONHas(page, "active") {
		t.Errorf("an other-tool page carries active")
	}
	testJSONExpect(t, `other["indexed_at"]`, testJSONAt(page, "indexed_at"), `"2026-12-09T01:00:00+00:00"`)

	page = read(ghostID)
	if testJSONHas(page, "active") {
		t.Errorf("a session this daemon does not hold carries active")
	}

	value, err := historyQueryInWith(connection, historyTestRequest(core.HistoryQuerySearchHistory{
		Query: "zebraword", Limit: 20, MaxChars: 16000,
	}), &snapshot, mjimport.NewNativeScanCache())
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	found := testJSONOf(t, value)
	byID := map[string]any{}
	for _, entry := range testJSONArray(t, testJSONAt(found, "sessions")) {
		id, _ := testJSONAt(entry, "session_id").(string)
		byID[id] = entry
	}
	running, ok := byID[runningID]
	if !ok {
		t.Fatalf("search sessions %v lack the running session", byID)
	}
	testJSONExpect(t, `search running["active"]`, testJSONAt(running, "active"), `true`)
	testJSONExpect(t, `search running["indexed_at"]`, testJSONAt(running, "indexed_at"), `"2026-12-09T01:00:00+00:00"`)
	stopped, ok := byID[stoppedID]
	if !ok {
		t.Fatalf("search sessions %v lack the stopped session", byID)
	}
	testJSONExpect(t, `search stopped["active"]`, testJSONAt(stopped, "active"), `false`)
	other, ok := byID[otherID]
	if !ok {
		t.Fatalf("search sessions %v lack the other-tool session", byID)
	}
	if testJSONHas(other, "active") {
		t.Errorf("an other-tool search session carries active")
	}
}
