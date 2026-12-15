package sessionwiki

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestResolvePythonSlice(t *testing.T) {
	for _, tc := range []struct {
		begin, end int64
		lo, hi     int
	}{{math.MinInt64, math.MaxInt64, 0, 5}, {-2, -1, 3, 4}, {9, -9, 5, 0}} {
		lo, hi := resolvePythonSlice(5, &tc.begin, &tc.end)
		if lo != tc.lo || hi != tc.hi {
			t.Fatalf("bounds %d,%d: got %d,%d", tc.begin, tc.end, lo, hi)
		}
	}
}

func TestHistorySliceTailOverflow(t *testing.T) {
	begin := int64(-2)
	messages := []indexedMessage{{i: 0, role: "user", text: "older"}, {i: 1, role: "assistant", text: "😀abcd"}}
	result, err := historyReadSlice(nil, &brokksessionwiki.SessionRow{SessionID: "s"}, messages, &core.HistoryQueryReadSession{SliceBegin: &begin, MaxChars: 2})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := jsonvalue.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var value struct {
		Messages []struct {
			Text string `json:"text"`
		} `json:"messages"`
		Next    *core.HistoryQueryReadSession `json:"next"`
		Earlier *core.HistoryQueryReadSession `json:"earlier"`
	}
	if err = json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	if len(value.Messages) != 1 || value.Messages[0].Text != "😀a" || value.Next == nil || value.Next.Offset != 2 || value.Next.SliceBegin == nil || *value.Next.SliceBegin != 1 || value.Next.Tail || value.Earlier == nil || value.Earlier.SliceEnd == nil || *value.Earlier.SliceEnd != 1 || !value.Earlier.Tail {
		t.Fatalf("unexpected response %s", encoded)
	}
	nextQuery := *value.Next
	nextQuery.MaxChars = 10
	nextPage, err := historyReadSlice(nil, &brokksessionwiki.SessionRow{}, messages, &nextQuery)
	if err != nil {
		t.Fatal(err)
	}
	var nextValue struct {
		Messages []struct {
			Text string `json:"text"`
		} `json:"messages"`
	}
	nextEncoded, err := jsonvalue.Marshal(nextPage)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(nextEncoded, &nextValue); err != nil {
		t.Fatal(err)
	}
	if len(nextValue.Messages) != 1 || nextValue.Messages[0].Text != "bcd" {
		t.Fatalf("unexpected split continuation %s", nextEncoded)
	}
	_, err = historyReadSlice(nil, &brokksessionwiki.SessionRow{}, messages, &core.HistoryQueryReadSession{SliceBegin: &begin, MaxChars: 2, Offset: 1})
	if err == nil {
		t.Fatal("expected multi-message offset rejection")
	}
}

func TestHistorySliceByteBudgetContinuation(t *testing.T) {
	const count = 100000
	messages := make([]indexedMessage, count)
	for i := range messages {
		role, text := "user", ""
		if i%2 != 0 {
			role = "tool"
		} else if i%4 == 0 {
			text = "\x00"
		}
		messages[i] = indexedMessage{i: i, role: role, text: text}
	}
	role := "dialogue"
	for _, tail := range []bool{false, true} {
		name := "default-forward"
		if tail {
			name = "right-packed"
		}
		t.Run(name, func(t *testing.T) {
			begin := int64(0)
			if tail {
				begin = -count / 2
			}
			query := core.HistoryQueryReadSession{Role: &role, MaxChars: 64000, SliceBegin: &begin}
			seen := make([]bool, count/2)
			pages := 0
			lastBefore := count
			for {
				result, err := historyReadSlice(nil, &brokksessionwiki.SessionRow{SessionID: "large"}, messages, &query)
				if err != nil {
					t.Fatal(err)
				}
				encoded, err := jsonvalue.Marshal(jsonvalue.Object{{Key: "data", Value: result}, {Key: "index_state", Value: "ready"}})
				if err != nil || len(encoded) > core.MaxResponseBytes {
					t.Fatalf("response bytes %d: %v", len(encoded), err)
				}
				type bounds struct {
					Begin int64 `json:"slice_begin"`
					End   int64 `json:"slice_end"`
					Tail  bool  `json:"tail"`
				}
				var response struct {
					Data struct {
						Messages      []struct{ I int }
						Next, Earlier *bounds
					}
				}
				if err := json.Unmarshal(encoded, &response); err != nil {
					t.Fatal(err)
				}
				page := response.Data
				if len(page.Messages) == 0 {
					t.Fatal("empty page")
				}
				if tail && page.Messages[len(page.Messages)-1].I != lastBefore-2 {
					t.Fatal("tail did not return the immediately preceding messages")
				}
				lastBefore = page.Messages[0].I
				for _, message := range page.Messages {
					if message.I%2 != 0 || message.I < 0 || message.I >= count || seen[message.I/2] {
						t.Fatalf("duplicate or unexpected index %d", message.I)
					}
					seen[message.I/2] = true
				}
				pages++
				cursor := page.Next
				if tail && page.Earlier != nil {
					cursor = page.Earlier
				}
				if cursor == nil {
					break
				}
				query.SliceBegin, query.SliceEnd = &cursor.Begin, &cursor.End
				query.Tail = cursor.Tail
			}
			if pages < 3 {
				t.Fatal("fixture did not exercise byte pagination")
			}
			for i, found := range seen {
				if !found {
					t.Fatalf("missing index %d", i*2)
				}
			}
		})
	}
}

func TestHistorySliceEarlierCursorCharacterBudget(t *testing.T) {
	messages := make([]indexedMessage, 40)
	for i := range messages {
		role := "tool"
		if i%2 == 0 {
			role = "user"
		}
		messages[i] = indexedMessage{i: i, role: role, text: "a"}
	}
	begin := int64(-17)
	role := "dialogue"
	query := core.HistoryQueryReadSession{SliceBegin: &begin, Role: &role, MaxChars: 1}
	wantLast, pages := 38, 0
	for {
		result, err := historyReadSlice(nil, &brokksessionwiki.SessionRow{}, messages, &query)
		if err != nil {
			t.Fatal(err)
		}
		var response struct {
			Messages []struct{ I int }             `json:"messages"`
			Earlier  *core.HistoryQueryReadSession `json:"earlier"`
		}
		encoded, err := jsonvalue.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(encoded, &response); err != nil {
			t.Fatal(err)
		}
		if len(response.Messages) == 0 {
			t.Fatal("empty page")
		}
		for i := len(response.Messages) - 1; i >= 0; i-- {
			if response.Messages[i].I != wantLast {
				t.Fatalf("got index %d, want %d", response.Messages[i].I, wantLast)
			}
			wantLast -= 2
		}
		pages++
		if response.Earlier == nil {
			break
		}
		cursor := response.Earlier
		if cursor.SliceBegin == nil || *cursor.SliceBegin != 3 || cursor.SliceEnd == nil || *cursor.SliceEnd < 0 || !cursor.Tail {
			t.Fatalf("unexpected earlier cursor: %+v", cursor)
		}
		messages = append(messages, indexedMessage{i: len(messages), role: "user", text: "a"})
		query.SliceBegin, query.SliceEnd, query.Tail = cursor.SliceBegin, cursor.SliceEnd, cursor.Tail
	}
	if pages != 17 || wantLast != 4 {
		t.Fatalf("pages %d, next expected index %d", pages, wantLast)
	}
}

func TestHistoryV3SearchListAndFilters(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "one", "hello alpha")
	searchTestAdd(t, db, "two", "hello beta")
	searchTestStamp(t, db, "one", "2026-01-01T10:00:00+02:00", "2026-01-01T10:00:00+02:00")
	searchTestStamp(t, db, "two", "2026-01-01T09:00:00Z", "2026-01-01T09:00:00Z")
	historyExec(t, db, "UPDATE files SET project = ?2 WHERE session_id = ?1", "one", `C:\work\demo\.mj\clones\abc`)
	p := searchTestParams("")
	p.limit = 1
	first := searchTestRun(t, db, &p, nil)
	if got := searchTestSessionIDs(t, first); len(got) != 1 || got[0] != "two" {
		t.Fatalf("first %v", got)
	}
	cursor := testJSONString(t, testJSONAt(first, "next_cursor"))
	p.cursor = &cursor
	second := searchTestRun(t, db, &p, nil)
	if got := searchTestSessionIDs(t, second); len(got) != 1 || got[0] != "one" {
		t.Fatalf("second %v", got)
	}
	project := "demo"
	p.cursor = nil
	p.project = &project
	matched := searchTestRun(t, db, &p, nil)
	if got := searchTestSessionIDs(t, matched); len(got) != 1 || got[0] != "one" {
		t.Fatalf("project %v", got)
	}
	for _, tc := range []struct {
		project string
		want    bool
	}{
		{`c:\work\demo\.mj\clones\abc`, true},
		{`C:\work\demo\.mj\clones\other`, false},
		{`C:\work\demo`, true},
	} {
		p.project = &tc.project
		got := searchTestSessionIDs(t, searchTestRun(t, db, &p, nil))
		if (len(got) == 1 && got[0] == "one") != tc.want {
			t.Errorf("project %q: %v", tc.project, got)
		}
	}
	since := "2026-01-01T08:30:00Z"
	p.project = nil
	p.since = &since
	matched = searchTestRun(t, db, &p, nil)
	if got := searchTestSessionIDs(t, matched); len(got) != 1 || got[0] != "two" {
		t.Fatalf("since %v", got)
	}
	if historyReadsFullText(historyTestRequest(core.HistoryQuerySearchHistory{})) {
		t.Fatal("listing waits for tokenizer")
	}
}

func TestHistoryProjectMatcherBuiltOnce(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "one", "hello")
	searchTestAdd(t, db, "two", "hello")
	p := searchTestParams("")
	project := "test"
	p.project = &project
	calls, matches := 0, 0
	visibility := newQueryVisibility(&topLevelSnapshot{}, mjimport.NewNativeScanCache())
	visibility.historyDeps = &HistoryDeps{ProjectMatcher: func(_ context.Context, query string) (HistoryProjectMatcher, error) {
		calls++
		if query != project {
			t.Fatalf("project %q", query)
		}
		return func(_, _ string) (string, bool) { matches++; return "", true }, nil
	}}
	_, err := searchHistoryExecute(context.Background(), db, &p, nil, visibility)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || matches != 2 {
		t.Fatalf("builder calls %d, matches %d", calls, matches)
	}
}

func TestHistoryProjectMatcherReceivesQueryCancellation(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "one", "hello")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	visibility := newQueryVisibility(&topLevelSnapshot{}, mjimport.NewNativeScanCache())
	visibility.historyDeps = &HistoryDeps{ProjectMatcher: func(got context.Context, _ string) (HistoryProjectMatcher, error) {
		cancel()
		return nil, got.Err()
	}}
	project := "project"
	request := core.HistoryRequest{Query: core.HistoryQuerySearchHistory{Project: &project, Limit: 20, MaxChars: 100}}
	_, err := historyRunQueryContext(ctx, db, &request, visibility, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("project lookup cancellation: %v", err)
	}
}

func TestHistoryV3AggregateIndexIntersection(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "agg", "hello")
	historyExec(t, db, "INSERT INTO messages(session_id,role,text) VALUES ('agg','tool','output')")
	historyExec(t, db, "INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='agg'")
	historyExec(t, db, "INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,is_error,duration_ms) VALUES ('agg',1,'tool:1','bash','command',1,6000)")
	role := "dialogue"
	result, err := historyQueryIn(db, historyTestRequest(core.HistoryQueryReadSession{SessionID: "agg", Role: &role, Aggregate: true}))
	if err != nil {
		t.Fatal(err)
	}
	value := testJSONOf(t, result)
	if got := testJSONAt(value, "actions_coverage"); got != "complete" {
		t.Fatalf("coverage %v", got)
	}
	if got := testJSONAt(testJSONAt(value, "actions"), "total"); got != int64(0) {
		t.Fatalf("actions %v", got)
	}
}

func TestHistoryV3AggregateMalformedActionCoverage(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "malformed", "hello")
	historyExec(t, db, `INSERT INTO messages(session_id,role,text) VALUES ('malformed','tool','good'),('malformed','tool','bad')`)
	historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='malformed'`)
	historyExec(t, db, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,exit_code) VALUES ('malformed',1,'good','bash','good',0),('malformed',2,'bad','bash','bad','invalid')`)
	list, err := historyQueryIn(db, historyTestRequest(core.HistoryQueryQueryActions{SessionID: actionPtr("malformed"), Limit: 10}))
	if err != nil {
		t.Fatal(err)
	}
	value := testJSONOf(t, list)
	if testJSONAt(value, "actions_coverage") != "partial" || testJSONAt(value, "total_matched") != int64(1) {
		t.Fatalf("list: %#v", value)
	}
	for _, tc := range []struct {
		begin, end int64
		coverage   string
		total      int64
	}{{1, 3, "partial", 1}, {1, 2, "complete", 1}, {2, 3, "unavailable", 0}} {
		result, err := historyQueryIn(db, historyTestRequest(core.HistoryQueryReadSession{SessionID: "malformed", Aggregate: true, SliceBegin: &tc.begin, SliceEnd: &tc.end}))
		if err != nil {
			t.Fatal(err)
		}
		value := testJSONOf(t, result)
		if testJSONAt(value, "actions_coverage") != tc.coverage || testJSONAt(testJSONAt(value, "actions"), "total") != tc.total {
			t.Fatalf("slice [%d:%d]: %#v", tc.begin, tc.end, value)
		}
	}
}

func TestHistoryV3AggregateForeignRewrite(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "rewritten", "hello")
	historyExec(t, db, "INSERT INTO messages(session_id,role,text) VALUES ('rewritten','tool','output')")
	historyExec(t, db, "INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='rewritten'")
	historyExec(t, db, "INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,is_error) VALUES ('rewritten',1,'tool:1','bash','secret',1)")
	historyExec(t, db, "UPDATE files SET path=path || '.foreign' WHERE session_id='rewritten'")
	result, err := historyQueryIn(db, historyTestRequest(core.HistoryQueryReadSession{SessionID: "rewritten", Aggregate: true}))
	if err != nil {
		t.Fatal(err)
	}
	value := testJSONOf(t, result)
	if got := testJSONAt(value, "actions_coverage"); got != "unavailable" {
		t.Fatalf("coverage %v", got)
	}
	if got := testJSONAt(testJSONAt(value, "actions"), "total"); got != int64(0) {
		t.Fatalf("stale actions %v", got)
	}
}

func TestHistoryV3SliceDialogueAndEmpty(t *testing.T) {
	messages := []indexedMessage{{i: 0, role: "assistant", text: "answer"}}
	for i := 1; i <= 20; i++ {
		messages = append(messages, indexedMessage{i: i, role: "tool", text: "tool"})
	}
	begin := int64(-1)
	role := "dialogue"
	result, err := historyReadSlice(nil, &brokksessionwiki.SessionRow{}, messages, &core.HistoryQueryReadSession{SliceBegin: &begin, Role: &role, MaxChars: 100})
	if err != nil {
		t.Fatal(err)
	}
	value := testJSONOf(t, result)
	list := testJSONArray(t, testJSONAt(value, "messages"))
	if len(list) != 1 || testJSONAt(list[0], "i") != int64(0) {
		t.Fatalf("dialogue: %#v", value)
	}
	start, end := int64(5), int64(2)
	result, err = historyReadSlice(nil, &brokksessionwiki.SessionRow{}, messages, &core.HistoryQueryReadSession{SliceBegin: &start, SliceEnd: &end, MaxChars: 100})
	if err != nil {
		t.Fatal(err)
	}
	value = testJSONOf(t, result)
	slice := testJSONAt(value, "slice")
	if testJSONAt(slice, "begin") != int64(5) || testJSONAt(slice, "end") != int64(5) || len(testJSONArray(t, testJSONAt(value, "messages"))) != 0 {
		t.Fatalf("inverted: %#v", value)
	}
}

func TestHistoryV3ActionID(t *testing.T) {
	index := 42
	for _, id := range []historyActionID{{Kind: "m", Session: "session", ID: "call"}, {Kind: "n", Owner: "owner", Child: "child", ID: "call"}, {Kind: "w", Session: "session", Index: &index, Hash: historyActionHash("bash", "echo")}} {
		encoded, err := encodeHistoryActionID(id)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeHistoryActionID(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if decoded.Kind != id.Kind || decoded.Version != 1 {
			t.Fatalf("decoded %+v", decoded)
		}
	}
}

func TestHistoryV3FiltersApplyToTermCounts(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "old", "common missing")
	searchTestAdd(t, db, "new", "common other")
	searchTestStamp(t, db, "old", "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z")
	searchTestStamp(t, db, "new", "2026-02-01T00:00:00Z", "2026-02-01T00:00:00Z")
	p := searchTestParams("common missing absent")
	since := "2026-01-15"
	p.since = &since
	result := searchTestRun(t, db, &p, nil)
	if testJSONAt(result, "time_filter_scope") != "session_overlap" {
		t.Fatalf("scope %#v", result)
	}
	terms := testJSONArray(t, testJSONAt(result, "term_counts"))
	if len(terms) != 3 || testJSONAt(terms[0], "hits") != int64(1) || testJSONAt(terms[1], "hits") != int64(0) {
		t.Fatalf("term counts %#v", terms)
	}
	p = searchTestParams("***")
	if _, err := searchTestExecute(db, &p, nil); err == nil {
		t.Fatal("invalid query accepted")
	}
}

func TestHistoryV3AggregateCoverageAndSamples(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "samples", "initial")
	for i := 1; i <= 7; i++ {
		historyExec(t, db, "INSERT INTO messages(session_id,role,text) VALUES ('samples','tool','output')")
		historyExec(t, db, "INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,is_error,duration_ms) VALUES ('samples',?1,?2,'bash','command',1,6000)", i, fmt.Sprintf("tool:%d", i))
	}
	run := func() any {
		t.Helper()
		v, err := historyQueryIn(db, historyTestRequest(core.HistoryQueryReadSession{SessionID: "samples", Aggregate: true}))
		if err != nil {
			t.Fatal(err)
		}
		return testJSONOf(t, v)
	}
	value := run()
	if testJSONAt(value, "actions_coverage") != "unavailable" {
		t.Fatalf("unavailable: %#v", value)
	}
	if observations := testJSONArray(t, testJSONAt(value, "observations")); len(observations) != 0 {
		t.Fatalf("partial witness returned observations: %#v", observations)
	}
	historyExec(t, db, "INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='samples'")
	value = run()
	observations := testJSONArray(t, testJSONAt(value, "observations"))
	if len(observations) != 2 {
		t.Fatalf("observations: %#v", observations)
	}
	for _, observation := range observations {
		samples := testJSONArray(t, testJSONAt(observation, "samples"))
		if len(samples) != 5 {
			t.Fatalf("samples %d", len(samples))
		}
		for _, sample := range samples {
			id := testJSONString(t, testJSONAt(sample, "action_id"))
			if _, err := decodeHistoryActionID(id); err != nil {
				t.Fatal(err)
			}
		}
	}
	historyExec(t, db, "DROP TABLE mj_tool_actions_sessions")
	value = run()
	if testJSONAt(value, "actions_coverage") != "unavailable" {
		t.Fatalf("unavailable: %#v", value)
	}
}

func TestHistoryV3AggregateRootAndTreeUsage(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	root := store.TestSession("z-root", "project")
	child := store.TestSession("a-child", "project")
	if err := store.SaveSession(&root); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSession(&child); err != nil {
		t.Fatal(err)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Exec("INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('a-child','z-root','task')"); err != nil {
		t.Fatal(err)
	}
	if err = conn.Close(); err != nil {
		t.Fatal(err)
	}
	TagsTestingIndexRow(t, db, "z-root", mjolnirTool)
	historyExec(t, db, "UPDATE files SET path=?2 WHERE session_id=?1", "z-root", filepath.Join(core.CurrentDataLayout().Root(), "sessions", "z-root"))
	historyExec(t, db, "INSERT INTO messages(session_id,role,text) VALUES ('z-root','user','hello')")
	v, err := historyQueryIn(db, historyTestRequest(core.HistoryQueryReadSession{SessionID: "z-root", Aggregate: true}))
	if err != nil {
		t.Fatal(err)
	}
	value := testJSONOf(t, v)
	usage := testJSONAt(value, "session_usage")
	if testJSONAt(usage, "root_usage", "scope") != "session_total" || testJSONAt(usage, "tree_usage", "scope") != "tree_total" || testJSONAt(usage, "tree_usage", "subagent_count") != int64(1) {
		t.Fatalf("usage %#v", usage)
	}
}

func TestHistoryAggregateForeignMjolnirObservationDrilldown(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	TagsTestingIndexRow(t, db, "foreign-observation", mjolnirTool)
	historyExec(t, db, `INSERT INTO messages(session_id,role,text) VALUES ('foreign-observation','tool','output')`)
	historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='foreign-observation'`)
	historyExec(t, db, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,is_error) VALUES ('foreign-observation',0,'tool:one','shell','command',1)`)
	result, err := historyQueryIn(db, historyTestRequest(core.HistoryQueryReadSession{SessionID: "foreign-observation", Aggregate: true}))
	if err != nil {
		t.Fatal(err)
	}
	observations := testJSONArray(t, testJSONAt(testJSONOf(t, result), "observations"))
	if len(observations) == 0 {
		t.Fatal("no observations")
	}
	samples := testJSONArray(t, testJSONAt(observations[0], "samples"))
	encoded := testJSONString(t, testJSONAt(samples[0], "action_id"))
	id, err := decodeHistoryActionID(encoded)
	if err != nil || id.Kind != "w" {
		t.Fatalf("id %#v: %v", id, err)
	}
	_, err = historyQueryIn(db, historyTestRequest(core.HistoryQueryQueryActions{ActionID: &encoded}))
	if err != nil {
		t.Fatal(err)
	}
}

func TestHistoryProjectAmbiguityBeforePagination(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "first", "hello")
	searchTestAdd(t, db, "second", "hello")
	project := "/workspace/repo"
	deps := &HistoryDeps{ProjectMatcher: func(_ context.Context, project string) (HistoryProjectMatcher, error) {
		return func(id, _ string) (string, bool) { return id, true }, nil
	}}
	for _, query := range []core.HistoryQuery{
		core.HistoryQuerySearchHistory{Query: "hello", Project: &project, Limit: 1, MaxChars: core.TextDefault()},
		core.HistoryQuerySearchHistory{Project: &project, Limit: 1, MaxChars: core.TextDefault()},
		core.HistoryQueryQueryActions{Project: &project, Limit: 1},
	} {
		_, err := historyQueryInForDeps(db, historyTestRequest(query), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, deps)
		if !errors.Is(err, store.ErrAmbiguousProjectPath) {
			t.Fatalf("%T: %v", query, err)
		}
	}
	// A scoped request must not let an out-of-scope session cause ambiguity.
	ids := []string{"first"}
	for _, query := range []core.HistoryQuery{
		core.HistoryQuerySearchHistory{Query: "hello", Project: &project, SessionIDs: &ids, Limit: 1, MaxChars: core.TextDefault()},
		core.HistoryQueryQueryActions{Project: &project, SessionIDs: &ids, Limit: 1},
	} {
		_, err := historyQueryInForDeps(db, historyTestRequest(query), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, deps)
		if err != nil {
			t.Fatalf("scoped %T: %v", query, err)
		}
	}
}

func TestHistoryProjectCallerOmission(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "caller", "needle")
	searchTestAdd(t, db, "other", "needle")
	project := "/workspace/repo"
	caller := "caller"
	for _, matchCaller := range []bool{false, true} {
		deps := &HistoryDeps{ProjectMatcher: func(context.Context, string) (HistoryProjectMatcher, error) {
			return func(id, _ string) (string, bool) { return id, id != caller || matchCaller }, nil
		}}
		for _, query := range []string{"", "needle"} {
			result, err := historyQueryInForDeps(db, historyTestRequest(core.HistoryQuerySearchHistory{Query: query, Project: &project, Limit: 1, MaxChars: core.TextDefault()}), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), &caller, deps)
			if err != nil {
				t.Fatalf("caller matches=%v query=%q: %v", matchCaller, query, err)
			}
			value := testJSONOf(t, result)
			key := "self_omitted"
			if query != "" {
				key = "self_hits_omitted"
			}
			if matchCaller {
				testJSONExpect(t, key, testJSONAt(value, key), `1`)
			} else if query == "" {
				testJSONExpect(t, key, testJSONAt(value, key), `0`)
			} else if testJSONHas(value, key) {
				t.Fatalf("unexpected %s: %#v", key, value)
			}
		}
	}
}
