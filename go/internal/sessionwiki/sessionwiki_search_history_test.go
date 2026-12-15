// Port of the tests of mj-sessionwiki/src/sessionwiki/search_history.rs.

package sessionwiki

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// searchTestAdd is Rust's test helper `add`: a session of user messages in
// the FTS index.
func searchTestAdd(t testing.TB, db store.Queryer, sessionID string, texts ...string) {
	t.Helper()
	TagsTestingIndexRow(t, db, sessionID, mjolnirTool)
	for _, text := range texts {
		historyExec(t, db, "INSERT INTO messages(session_id,role,text) VALUES (?1,'user',?2)", sessionID, text)
	}
	historyExec(t, db, "INSERT INTO msgs(msgs) VALUES ('rebuild')")
}

// searchTestExecute is `execute(db, p, caller, visibility over no ownership)`.
func searchTestExecute(db store.Queryer, p *searchHistoryParams, caller *string) (any, error) {
	ownership := topLevelSnapshot{}
	return searchHistoryExecute(context.Background(), db, p, caller, newQueryVisibility(&ownership, mjimport.NewNativeScanCache()))
}

// searchTestRun is Rust's test helper `run`.
func searchTestRun(t testing.TB, db store.Queryer, p *searchHistoryParams, caller *string) any {
	t.Helper()
	value, err := searchTestExecute(db, p, caller)
	if err != nil {
		t.Fatalf("search_history: %v", err)
	}
	return testJSONOf(t, value)
}

// searchTestSize is Rust's test helper `size`: the characters of every
// excerpt of an answer, hits and context alike.
func searchTestSize(t testing.TB, v any) int {
	t.Helper()
	total := 0
	for _, session := range testJSONArray(t, testJSONAt(v, "sessions")) {
		for _, hit := range testJSONArray(t, testJSONAt(session, "hits")) {
			total += utf8.RuneCountInString(testJSONString(t, testJSONAt(hit, "excerpt")))
			for _, key := range []string{"context_before", "context_after"} {
				if context, ok := testJSONAt(hit, key).([]any); ok {
					for _, c := range context {
						total += utf8.RuneCountInString(testJSONString(t, testJSONAt(c, "excerpt")))
					}
				}
			}
		}
	}
	return total
}

func searchTestStamp(t testing.TB, db store.Queryer, sessionID, started, ended string) {
	t.Helper()
	historyExec(t, db, "UPDATE files SET started = ?2, ended = ?3 WHERE session_id = ?1", sessionID, started, ended)
}

func searchTestSessionIDs(t testing.TB, page any) []string {
	t.Helper()
	ids := []string{}
	for _, session := range testJSONArray(t, testJSONAt(page, "sessions")) {
		ids = append(ids, testJSONString(t, testJSONAt(session, "session_id")))
	}
	return ids
}

func searchTestParams(query string) searchHistoryParams {
	p := defaultSearchHistoryParams()
	p.query = query
	return p
}

func searchTestRepeat(text string, count int) []string {
	texts := make([]string, count)
	for i := range texts {
		texts[i] = text
	}
	return texts
}

func TestSearchHistoryListingCursorUsesStarted(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	for _, id := range []string{"a-missing", "b-invalid", "c-tie", "d-tie", "e-new"} {
		searchTestAdd(t, db, id, "message")
	}
	historyExec(t, db, `UPDATE files SET started=NULL, ended='2026-03-01' WHERE session_id='a-missing'`)
	searchTestStamp(t, db, "b-invalid", "invalid", "2026-02-01")
	searchTestStamp(t, db, "c-tie", "2026-01-01T00:00:00Z", "2026-01-02")
	searchTestStamp(t, db, "d-tie", "2026-01-01T01:00:00+01:00", "2026-01-03")
	searchTestStamp(t, db, "e-new", "2026-02-01", "2026-02-02")
	for _, tc := range []struct {
		order string
		want  []string
	}{
		{"newest", []string{"e-new", "d-tie", "c-tie", "b-invalid", "a-missing"}},
		{"oldest", []string{"a-missing", "b-invalid", "c-tie", "d-tie", "e-new"}},
	} {
		t.Run(tc.order, func(t *testing.T) {
			p := searchTestParams("")
			p.order = &tc.order
			p.limit = 1
			for i, want := range tc.want {
				page := searchTestRun(t, db, &p, nil)
				if got := searchTestSessionIDs(t, page); !slices.Equal(got, []string{want}) {
					t.Fatalf("page %d: got %v, want %s", i, got, want)
				}
				if i > 0 && testJSONAt(page, "sessions", 0, "ended") != "2030-01-01" {
					t.Fatalf("updated activity not displayed: %#v", page)
				}
				if i == len(tc.want)-1 {
					if testJSONAt(page, "next_cursor") != nil {
						t.Fatalf("last page has cursor: %#v", page)
					}
					break
				}
				p.cursor = testPtr(testJSONString(t, testJSONAt(page, "next_cursor")))
				// Update both returned and unseen sessions between requests.
				historyExec(t, db, `UPDATE files SET ended='2030-01-01'`)
			}
		})
	}
}

func TestSearchHistoryGlobalBreadthAndScopedCursors(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	for i := range 15 {
		searchTestAdd(t, db, fmt.Sprintf("session-%02d", i), searchTestRepeat("quokka passage", 5)...)
	}
	p := searchTestParams("quokka")
	p.limit = 10
	first := searchTestRun(t, db, &p, nil)
	firstSessions := testJSONArray(t, testJSONAt(first, "sessions"))
	if len(firstSessions) != 10 {
		t.Fatalf("%d sessions, want 10", len(firstSessions))
	}
	for _, session := range firstSessions {
		if got := len(testJSONArray(t, testJSONAt(session, "hits"))); got != 1 {
			t.Errorf("%d hits in a session, want 1", got)
		}
	}
	p.cursor = testPtr(testJSONString(t, testJSONAt(first, "next_cursor")))
	second := searchTestRun(t, db, &p, nil)
	secondSessions := testJSONArray(t, testJSONAt(second, "sessions"))
	if len(secondSessions) != 5 {
		t.Fatalf("%d sessions, want 5", len(secondSessions))
	}
	if testJSONHas(second, "next_cursor") {
		t.Errorf("the last page has a next_cursor")
	}
	for _, session := range secondSessions {
		for _, earlier := range firstSessions {
			if testJSONAt(earlier, "session_id") == testJSONAt(session, "session_id") {
				t.Errorf("session %v is on both pages", testJSONAt(session, "session_id"))
			}
		}
	}
	p.cursor = nil
	p.sessionIDs = []string{"session-01"}
	p.limit = 2
	first = searchTestRun(t, db, &p, nil)
	testJSONExpect(t, `first["sessions"][0]["hits_in_session"]`, testJSONAt(first, "sessions", 0, "hits_in_session"), `5`)
	testJSONExpect(t, `first["sessions"][0]["hits"][0]["i"]`, testJSONAt(first, "sessions", 0, "hits", 0, "i"), `4`)
	p.cursor = testPtr(testJSONString(t, testJSONAt(first, "next_cursor")))
	second = searchTestRun(t, db, &p, nil)
	testJSONExpect(t, `second["sessions"][0]["hits"][0]["i"]`, testJSONAt(second, "sessions", 0, "hits", 0, "i"), `2`)
	for change := range 4 {
		q := defaultSearchHistoryParams()
		q.query = p.query
		q.sessionIDs = p.sessionIDs
		q.cursor = p.cursor
		switch change {
		case 0:
			q.query = "passage"
		case 1:
			q.role = testPtr("user")
		case 2:
			q.sessionIDs = []string{"session-02"}
		}
		var caller *string
		if change == 3 {
			caller = testPtr("caller")
		}
		if _, err := searchTestExecute(db, &q, caller); err == nil {
			t.Errorf("change %d: the cursor was accepted for a changed query", change)
		}
	}
	historyExec(t, db, "DELETE FROM messages WHERE session_id='session-01' AND id NOT IN (SELECT MIN(id) FROM messages WHERE session_id='session-01')")
	historyExec(t, db, "INSERT INTO msgs(msgs) VALUES ('rebuild')")
	shrunk := searchTestRun(t, db, &p, nil)
	testJSONExpect(t, `shrunk["sessions"][0]["hits"][0]["i"]`, testJSONAt(shrunk, "sessions", 0, "hits", 0, "i"), `0`)
}

func TestScopedCursorKeepsItsFrozenSessionOrderWhenTheBoundarySessionAdvances(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "newer", searchTestRepeat("quokka passage", 3)...)
	searchTestAdd(t, db, "older", searchTestRepeat("quokka passage", 3)...)
	searchTestStamp(t, db, "newer", "2026-02-01", "2026-02-02")
	searchTestStamp(t, db, "older", "2026-01-01", "2026-01-02")
	p := searchTestParams("quokka")
	p.sessionIDs = []string{"newer", "older"}
	p.limit = 2
	first := searchTestRun(t, db, &p, nil)
	if got := searchTestSessionIDs(t, first); !slices.Equal(got, []string{"newer"}) {
		t.Errorf("sessions = %v, want [newer]", got)
	}
	if got := len(testJSONArray(t, testJSONAt(first, "sessions", 0, "hits"))); got != 2 {
		t.Errorf("%d hits, want 2", got)
	}
	// A live append moves the boundary session's `ended` forward.
	searchTestStamp(t, db, "newer", "2026-02-01", "2026-11-24")
	p.cursor = testPtr(testJSONString(t, testJSONAt(first, "next_cursor")))
	p.limit = 10
	second := searchTestRun(t, db, &p, nil)
	if got := searchTestSessionIDs(t, second); !slices.Equal(got, []string{"newer", "older"}) {
		t.Errorf("sessions = %v, want [newer older]", got)
	}
	if got := len(testJSONArray(t, testJSONAt(second, "sessions", 0, "hits"))); got != 1 {
		t.Errorf("%d hits in the boundary session, want 1", got)
	}
	testJSONExpect(t, `second["sessions"][0]["hits"][0]["i"]`, testJSONAt(second, "sessions", 0, "hits", 0, "i"), `0`)
	if got := len(testJSONArray(t, testJSONAt(second, "sessions", 1, "hits"))); got != 3 {
		t.Errorf("%d hits in the older session, want 3", got)
	}
	if testJSONHas(second, "next_cursor") {
		t.Errorf("the last page has a next_cursor")
	}
}

func TestGlobalOldestFirstCursorIgnoresLiveEndedUpdatesToReturnedSessions(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	for _, session := range [][2]string{{"x", "01"}, {"y", "02"}, {"z", "03"}} {
		searchTestAdd(t, db, session[0], "quokka passage")
		searchTestStamp(t, db, session[0], "2026-"+session[1]+"-01", "2026-"+session[1]+"-02")
	}
	p := searchTestParams("quokka")
	p.order = testPtr("oldest")
	p.limit = 1
	first := searchTestRun(t, db, &p, nil)
	if got := searchTestSessionIDs(t, first); !slices.Equal(got, []string{"x"}) {
		t.Errorf("sessions = %v, want [x]", got)
	}
	searchTestStamp(t, db, "x", "2026-01-01", "2026-11-24")
	p.cursor = testPtr(testJSONString(t, testJSONAt(first, "next_cursor")))
	second := searchTestRun(t, db, &p, nil)
	if got := searchTestSessionIDs(t, second); !slices.Equal(got, []string{"y"}) {
		t.Errorf("sessions = %v, want [y]", got)
	}
	p.cursor = testPtr(testJSONString(t, testJSONAt(second, "next_cursor")))
	third := searchTestRun(t, db, &p, nil)
	if got := searchTestSessionIDs(t, third); !slices.Equal(got, []string{"z"}) {
		t.Errorf("sessions = %v, want [z]", got)
	}
}

func TestSearchHistoryCoordinatesBudgetContextAndCaller(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	long := strings.Repeat("é🙂 ", 2000) + " quokka " + strings.Repeat("tail ", 1000)
	for _, sessionID := range []string{"a", "b", "c", "caller"} {
		searchTestAdd(t, db, sessionID,
			strings.Repeat("large neighbor ", 2000),
			long,
			"neighbor",
			long,
			long,
		)
	}
	p := searchTestParams("quokka")
	p.limit = 10
	p.maxChars = 250
	caller := testPtr("caller")
	v := searchTestRun(t, db, &p, caller)
	testJSONExpect(t, `v["self_hits_omitted"]`, testJSONAt(v, "self_hits_omitted"), `3`)
	if got := len(testJSONArray(t, testJSONAt(v, "sessions"))); got != 1 {
		t.Errorf("%d sessions, want 1", got)
	}
	if _, ok := testJSONAt(v, "next_cursor").(string); !ok {
		t.Errorf("next_cursor = %v, want a string", testJSONAt(v, "next_cursor"))
	}
	if got := searchTestSize(t, v); got > 250 {
		t.Errorf("answer size %d exceeds 250", got)
	}
	hit := testJSONAt(v, "sessions", 0, "hits", 0)
	messages, err := indexedMessagesLoad(db, testJSONString(t, testJSONAt(v, "sessions", 0, "session_id")))
	if err != nil {
		t.Fatal(err)
	}
	hitIndex := testJSONAt(hit, "i").(int64)
	hitOffset := testJSONAt(hit, "excerpt_offset").(int64)
	expected := indexedMessagesExcerpt(messages[hitIndex].text, int(hitOffset), 250)
	if got := testJSONAt(hit, "excerpt"); got != expected.text {
		t.Errorf("excerpt = %v, want %q", got, expected.text)
	}
	if testJSONHas(hit, "truncated") {
		t.Errorf("a hit has a truncated member")
	}
	if hitOffset <= 0 {
		t.Errorf("excerpt_offset = %d, want it past 0", hitOffset)
	}
	p.maxChars = 16000
	v = searchTestRun(t, db, &p, caller)
	sessions := testJSONArray(t, testJSONAt(v, "sessions"))
	if len(sessions) != 3 {
		t.Errorf("%d sessions, want 3", len(sessions))
	}
	for _, session := range sessions {
		if got := len(testJSONArray(t, testJSONAt(session, "hits"))); got != 3 {
			t.Errorf("%d hits in a session, want 3", got)
		}
	}
	p.limit = 2
	p.contextMessages = 200
	p.sessionIDs = []string{"a"}
	v = searchTestRun(t, db, &p, nil)
	if got := len(testJSONArray(t, testJSONAt(v, "sessions", 0, "hits"))); got != 2 {
		t.Errorf("%d hits, want 2", got)
	}
	if notice := testJSONString(t, testJSONAt(v, "notices", 0)); !strings.Contains(notice, "clamped from 200 to 5") {
		t.Errorf("notice = %q", notice)
	}
	if got := searchTestSize(t, v); got > 16000 {
		t.Errorf("answer size %d exceeds 16000", got)
	}
	if _, ok := testJSONAt(v, "sessions", 0, "hits", 0, "context_before").([]any); !ok {
		t.Errorf("the first hit has no context_before")
	}
	anyContext := func(value any) bool {
		context, _ := value.([]any)
		return slices.ContainsFunc(context, func(c any) bool { return testJSONString(t, testJSONAt(c, "excerpt")) != "" })
	}
	if !anyContext(testJSONAt(v, "sessions", 0, "hits", 1, "context_before")) {
		t.Errorf("the second hit has no non-empty context_before")
	}
	searchTestAdd(t, db, "short",
		strings.Repeat("neighbor ", 3000),
		"quokka",
		"quokka",
		strings.Repeat("neighbor ", 3000),
	)
	p.sessionIDs = []string{"short"}
	v = searchTestRun(t, db, &p, nil)
	if got := searchTestSize(t, v); got > p.maxChars {
		t.Errorf("answer size %d exceeds %d", got, p.maxChars)
	}
	// Both short anchors leave most of the hit pool available to context.
	if got := searchTestSize(t, v); got <= p.maxChars*30/100+12 {
		t.Errorf("answer size %d leaves the context pool unused", got)
	}
	if !anyContext(testJSONAt(v, "sessions", 0, "hits", 1, "context_after")) {
		t.Errorf("the second hit has no non-empty context_after")
	}
}

func TestSearchHistoryDiagnosticsExcludeCallerAndCapPrefixProbes(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "caller", "privateword")
	searchTestAdd(t, db, "other", searchTestRepeat("common a25b06ab12345678", 1002)...)
	p := searchTestParams("privateword common")
	v := searchTestRun(t, db, &p, testPtr("caller"))
	testJSONExpect(t, `v["term_counts"][0]["hits"]`, testJSONAt(v, "term_counts", 0, "hits"), `0`)
	testJSONExpect(t, `v["term_counts"][1]["hits"]`, testJSONAt(v, "term_counts", 1, "hits"), `1000`)
	testJSONExpect(t, `v["term_counts"][1]["capped"]`, testJSONAt(v, "term_counts", 1, "capped"), `true`)
	p = searchTestParams("a25b06ab")
	v = searchTestRun(t, db, &p, nil)
	testJSONExpect(t, `v["term_counts"][0]["hits"]`, testJSONAt(v, "term_counts", 0, "hits"), `0`)
	testJSONExpect(t, `v["term_counts"][0]["prefix_hits"]`, testJSONAt(v, "term_counts", 0, "prefix_hits"), `1000`)
	testJSONExpect(t, `v["term_counts"][0]["prefix_capped"]`, testJSONAt(v, "term_counts", 0, "prefix_capped"), `true`)
	p = searchTestParams(`missing missing "quoted phrase" star* foo OR bar*`)
	v = searchTestRun(t, db, &p, nil)
	labels := []string{}
	for _, count := range testJSONArray(t, testJSONAt(v, "term_counts")) {
		labels = append(labels, testJSONString(t, testJSONAt(count, "term")))
	}
	if want := []string{"missing", `"quoted phrase"`, "star*", "foo OR bar*"}; !slices.Equal(labels, want) {
		t.Errorf("labels = %q, want %q", labels, want)
	}
}

func TestSearchHistoryReadSessionRoundtripAndRedactionFallback(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	token := "ghp_" + strings.Repeat("a", 36)
	searchTestAdd(t, db, "roundtrip",
		strings.Repeat("é🙂 ", 2000)+" quokka "+token+" tail "+strings.Repeat("suffix ", 1000))
	// Highlighting part of a secret changes redaction's token boundary;
	// alignment must fall back to the beginning of the read_session text.
	p := searchTestParams("ghp*")
	p.maxChars = 250
	v := searchTestRun(t, db, &p, nil)
	testJSONExpect(t, `v["sessions"][0]["hits"][0]["excerpt_offset"]`, testJSONAt(v, "sessions", 0, "hits", 0, "excerpt_offset"), `0`)
	if encoded, err := jsonvalue.Marshal(v); err != nil || strings.Contains(string(encoded), token) {
		t.Errorf("the answer holds the secret: %s (%v)", encoded, err)
	}
	p = searchTestParams("quokka")
	p.maxChars = 250
	v = searchTestRun(t, db, &p, nil)
	hit := testJSONAt(v, "sessions", 0, "hits", 0)
	ownership := topLevelSnapshot{}
	cache := mjimport.NewNativeScanCache()
	excerptOffset := testJSONAt(hit, "excerpt_offset").(int64)
	for _, offset := range []int64{excerptOffset, testJSONAt(hit, "next_offset").(int64)} {
		request := &core.HistoryRequest{RequestID: "roundtrip", Query: core.HistoryQueryReadSession{
			SessionID: "roundtrip", Start: 0, Offset: uint64(offset), Role: nil, Limit: 1, MaxChars: 250,
		}}
		read, err := historyQueryInWith(db, request, &ownership, cache)
		if err != nil {
			t.Fatal(err)
		}
		read = testJSONOf(t, read)
		messages, err := indexedMessagesLoad(db, "roundtrip")
		if err != nil {
			t.Fatal(err)
		}
		expected := indexedMessagesExcerpt(messages[0].text, int(offset), 250)
		if got := testJSONAt(read, "messages", 0, "text"); got != expected.text {
			t.Errorf("offset %d: read_session text = %v, want %q", offset, got, expected.text)
		}
		if offset == excerptOffset {
			if got, want := testJSONAt(read, "messages", 0, "text"), testJSONAt(hit, "excerpt"); got != want {
				t.Errorf("offset %d: read_session text %v differs from the hit's excerpt %v", offset, got, want)
			}
		}
	}
	var global, scoped []int64
	if err := searchHistoryMatching(db, "quokka", nil, nil, func(id int64, sessionID string) bool {
		if sessionID == "roundtrip" {
			global = append(global, id)
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := searchHistoryMatching(db, "quokka", []string{"roundtrip"}, nil, func(id int64, _ string) bool {
		scoped = append(scoped, id)
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(global, scoped) {
		t.Errorf("global matches %v differ from scoped matches %v", global, scoped)
	}
}

func TestSearchHistoryMixedScopeAndToolRoles(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "parent", "quokka")
	searchTestAdd(t, db, "caller", "quokka")
	historyExec(t, db, "UPDATE messages SET role='custom' WHERE session_id='caller'")
	ownership := testSnapshotChild("child", "parent")
	cache := mjimport.NewNativeScanCache()
	p := searchTestParams("quokka")
	p.sessionIDs = []string{"child", "parent", "self"}
	caller := testPtr("caller")
	value, err := searchHistoryExecute(context.Background(), db, &p, caller, newQueryVisibility(&ownership, cache))
	if err != nil {
		t.Fatal(err)
	}
	v := testJSONOf(t, value)
	if got := len(testJSONArray(t, testJSONAt(v, "sessions"))); got != 2 {
		t.Errorf("%d sessions, want 2", got)
	}
	testJSONExpect(t, `v["unresolved_sessions"][0]["status"]`, testJSONAt(v, "unresolved_sessions", 0, "status"), `"child_not_indexed"`)
	testJSONExpect(t, `v["unresolved_sessions"][0]["parent_session_id"]`, testJSONAt(v, "unresolved_sessions", 0, "parent_session_id"), `"parent"`)
	p.role = testPtr("tool")
	value, err = searchHistoryExecute(context.Background(), db, &p, caller, newQueryVisibility(&ownership, cache))
	if err != nil {
		t.Fatal(err)
	}
	v = testJSONOf(t, value)
	if got := len(testJSONArray(t, testJSONAt(v, "sessions"))); got != 1 {
		t.Errorf("%d sessions, want 1", got)
	}
	testJSONExpect(t, `v["sessions"][0]["hits"][0]["role"]`, testJSONAt(v, "sessions", 0, "hits", 0, "role"), `"tool"`)
}

func TestSearchHistoryDialogueRoleMatchesUserAndAssistantButNotTools(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "talk", "quokka user")
	for _, message := range [][2]string{{"assistant", "quokka assistant"}, {"tool", "quokka tool"}} {
		historyExec(t, db, "INSERT INTO messages(session_id,role,text) VALUES ('talk',?1,?2)", message[0], message[1])
	}
	historyExec(t, db, "INSERT INTO msgs(msgs) VALUES ('rebuild')")
	p := searchTestParams("quokka")
	p.sessionIDs = []string{"talk"}
	p.order = testPtr("oldest")
	p.role = testPtr("dialogue")
	found := searchTestRun(t, db, &p, nil)
	roles := []string{}
	for _, hit := range testJSONArray(t, testJSONAt(found, "sessions", 0, "hits")) {
		roles = append(roles, testJSONString(t, testJSONAt(hit, "role")))
	}
	if !slices.Equal(roles, []string{"user", "assistant"}) {
		t.Errorf("roles = %v, want [user assistant]", roles)
	}
	// The global (unscoped) path applies the same filter.
	p.sessionIDs = nil
	found = searchTestRun(t, db, &p, nil)
	if got := len(testJSONArray(t, testJSONAt(found, "sessions", 0, "hits"))); got != 2 {
		t.Errorf("%d hits on the global path, want 2", got)
	}
}

func TestSearchHistoryListingRedactsProjectAfterMatching(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "session", "hello")
	secret := "sk-abcdef012345678901234567890123"
	project := "/work/" + secret + "/repo"
	historyExec(t, db, "UPDATE files SET project=?1 WHERE session_id='session'", project)
	p := searchTestParams("")
	p.project = &project
	result := searchTestRun(t, db, &p, nil)
	if ids := searchTestSessionIDs(t, result); !slices.Equal(ids, []string{"session"}) {
		t.Fatalf("matching original project: %v", ids)
	}
	shown := testJSONString(t, testJSONAt(result, "sessions", 0, "project"))
	if strings.Contains(shown, secret) || !strings.Contains(shown, "[redacted:openai]") {
		t.Fatalf("project output %q", shown)
	}
}
