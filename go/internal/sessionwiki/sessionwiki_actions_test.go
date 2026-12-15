package sessionwiki

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func actionPtr[T any](v T) *T { return &v }

func TestHistoryActionMatches(t *testing.T) {
	at := int64(1000)
	a := historyAction{tool: "Shell", toolKind: "execute", preview: "Écho 100%_done", errorSnippet: actionPtr("Broken"), isError: actionPtr(true), exitCode: actionPtr(int64(3)), durationMs: actionPtr(int64(10)), startedAtMs: &at}
	since, until := time.UnixMilli(at), time.UnixMilli(at)
	tests := []struct {
		name         string
		q            core.HistoryQueryQueryActions
		a            historyAction
		since, until *time.Time
		want         bool
	}{
		{"empty", core.HistoryQueryQueryActions{}, a, nil, nil, true},
		{"tool name", core.HistoryQueryQueryActions{Tool: actionPtr("sHeLl")}, a, nil, nil, true},
		{"tool kind", core.HistoryQueryQueryActions{Tool: actionPtr("EXECUTE")}, a, nil, nil, true},
		{"tool missing", core.HistoryQueryQueryActions{Tool: actionPtr("other")}, a, nil, nil, false},
		{"literal unicode", core.HistoryQueryQueryActions{Command: actionPtr("éCHO 100%_")}, a, nil, nil, true},
		{"sigma preview", core.HistoryQueryQueryActions{Command: actionPtr("ΟΣ")}, historyAction{preview: "ος"}, nil, nil, true},
		{"sharp s command", core.HistoryQueryQueryActions{Command: actionPtr("STRASSE"), Search: actionPtr("STRASSE")}, historyAction{preview: "Straße 100%_"}, nil, nil, true},
		{"sharp s tool", core.HistoryQueryQueryActions{Tool: actionPtr("STRASSE")}, historyAction{tool: "Straße"}, nil, nil, true},
		{"sharp s kind", core.HistoryQueryQueryActions{Tool: actionPtr("STRASSE")}, historyAction{toolKind: "Straße"}, nil, nil, true},
		{"sigma snippet", core.HistoryQueryQueryActions{Search: actionPtr("ΟΣ")}, historyAction{errorSnippet: actionPtr("ος")}, nil, nil, true},
		{"literal wildcard", core.HistoryQueryQueryActions{Command: actionPtr("%missing_")}, a, nil, nil, false},
		{"snippet", core.HistoryQueryQueryActions{Search: actionPtr("BROKEN")}, a, nil, nil, true},
		{"search absent", core.HistoryQueryQueryActions{Search: actionPtr("absent")}, a, nil, nil, false},
		{"error exit duration", core.HistoryQueryQueryActions{FailedOnly: true, ExitCode: actionPtr(int64(3)), MinDurationMs: actionPtr(int64(10))}, a, &since, &until, true},
		{"exit absent", core.HistoryQueryQueryActions{ExitCode: actionPtr(int64(0))}, historyAction{}, nil, nil, false},
		{"duration absent", core.HistoryQueryQueryActions{MinDurationMs: actionPtr(int64(0))}, historyAction{}, nil, nil, false},
		{"error absent", core.HistoryQueryQueryActions{FailedOnly: true}, historyAction{}, nil, nil, false},
		{"time absent", core.HistoryQueryQueryActions{}, historyAction{}, &since, nil, false},
		{"before", core.HistoryQueryQueryActions{}, a, actionPtr(since.Add(time.Nanosecond)), nil, false},
		{"after", core.HistoryQueryQueryActions{}, a, nil, actionPtr(until.Add(-time.Nanosecond)), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := historyActionMatcher(&tt.q, tt.since, tt.until)(tt.a); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHistoryActionOrderAndSummary(t *testing.T) {
	actions := []historyAction{
		{source: "wiki", sessionID: "z", tool: "z"},
		{source: "wiki", sessionID: "b", tool: "z", startedAtMs: actionPtr(int64(2)), durationMs: actionPtr(int64(8)), exitCode: actionPtr(int64(1)), isError: actionPtr(true)},
		{source: "wiki", sessionID: "a", tool: "a", startedAtMs: actionPtr(int64(2)), durationMs: actionPtr(int64(4))},
		{source: "native", sessionID: "a", tool: "a", startedAtMs: actionPtr(int64(3))},
	}
	slices.SortFunc(actions, historyActionCompare)
	if actions[0].source != "native" || actions[1].sessionID != "a" || actions[2].sessionID != "b" || actions[3].startedAtMs != nil {
		t.Fatalf("unexpected order: %+v", actions)
	}
	got := historySummarizeActions(actions)
	if got.Total != 4 || got.Errors != 1 || got.WithExitCode != 1 || got.NonZeroExit != 1 || got.TotalDurationMs != 12 || got.UnknownDuration != 2 {
		t.Fatalf("unexpected summary: %+v", got)
	}
	if len(got.ByTool) != 2 || got.ByTool[0].Tool != "a" || got.ByTool[1].Tool != "z" || got.ByTool[1].MaxDurationMs != 8 {
		t.Fatalf("unexpected tool summary: %+v", got.ByTool)
	}
}

func TestHistoryActionsDoNotReadFullText(t *testing.T) {
	if historyReadsFullText(&core.HistoryRequest{Query: core.HistoryQueryQueryActions{}}) {
		t.Fatal("action queries must not wait for tokenizer migration")
	}
}

func TestHistoryActionsWikiListAndCursor(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	for _, id := range []string{"one", "two", "stale"} {
		searchTestAdd(t, db, id, "hello")
		historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id=?1`, id)
	}
	historyExec(t, db, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,started_at_ms,duration_ms,is_error) VALUES ('one',1,'a','bash','echo 100%_done',1000,12,1),('one',2,'b','bash','echo other',1000,NULL,0),('two',1,'c','bash','echo third',NULL,3,0),('stale',1,'d','bash','stale',2000,5,0)`)
	historyExec(t, db, `UPDATE files SET path=path || '.rewritten' WHERE session_id='stale'`)
	run := func(q core.HistoryQueryQueryActions, caller *string) (any, error) {
		return historyQueryInForDeps(db, historyTestRequest(q), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), caller, nil)
	}
	q := core.HistoryQueryQueryActions{Limit: 1}
	v, err := run(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	value := testJSONOf(t, v)
	if testJSONAt(value, "actions_coverage") != "partial" || testJSONAt(value, "total_matched") != int64(3) {
		t.Fatalf("coverage and total: %#v", value)
	}
	actions := testJSONArray(t, testJSONAt(value, "actions"))
	if len(actions) != 1 || testJSONAt(actions[0], "stable_id") != "a" {
		t.Fatalf("page: %#v", actions)
	}
	cursor := testJSONString(t, testJSONAt(value, "next_cursor"))
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		t.Fatal(err)
	}
	var tampered historyActionsCursor
	if err := json.Unmarshal(decoded, &tampered); err != nil {
		t.Fatal(err)
	}
	tampered.Key.Index++
	changed, err := json.Marshal(tampered)
	if err != nil {
		t.Fatal(err)
	}
	forged := base64.RawURLEncoding.EncodeToString(changed)
	q.Cursor = &forged
	if _, err = run(q, nil); err == nil {
		t.Fatal("accepted tampered cursor")
	}
	q.Cursor = &cursor
	scopedIDs := []string{"one", "new-session"}
	scoped := core.HistoryQueryQueryActions{Limit: 1, SessionIDs: &scopedIDs}
	scopedPage, err := run(scoped, nil)
	if err != nil {
		t.Fatal(err)
	}
	scopedCursor := testJSONString(t, testJSONAt(testJSONOf(t, scopedPage), "next_cursor"))
	// A global cursor remains valid as unrelated sessions enter the index.
	searchTestAdd(t, db, "new-session", "unrelated")
	scoped.Cursor = &scopedCursor
	if _, err = run(scoped, nil); err == nil {
		t.Fatal("scoped cursor accepted a changed resolved scope")
	}
	v, err = run(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	actions = testJSONArray(t, testJSONAt(testJSONOf(t, v), "actions"))
	if len(actions) != 1 || testJSONAt(actions[0], "stable_id") != "b" {
		t.Fatalf("second: %#v", actions)
	}
	if _, err = run(q, actionPtr("different-caller")); err == nil {
		t.Fatal("cursor accepted different caller")
	}
	q.Tool = actionPtr("different")
	if _, err = run(q, nil); err == nil {
		t.Fatal("cursor accepted different filter")
	}
	bad := "not-base64!"
	q.Cursor = &bad
	if _, err = run(q, nil); err == nil {
		t.Fatal("accepted malformed cursor")
	}
	q = core.HistoryQueryQueryActions{Limit: 20, Command: actionPtr("%_")}
	v, err = run(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	if testJSONAt(testJSONOf(t, v), "total_matched") != int64(1) {
		t.Fatal("literal wildcard mismatch")
	}
	q = core.HistoryQueryQueryActions{Limit: 20, SummaryOnly: true}
	v, err = run(q, actionPtr("one"))
	if err != nil {
		t.Fatal(err)
	}
	value = testJSONOf(t, v)
	if testJSONAt(value, "total_matched") != int64(1) {
		t.Fatalf("self exclusion: %#v", value)
	}
	// Continue at the key's position even after that action disappears.
	historyExec(t, db, `DELETE FROM mj_tool_actions WHERE session_id='one' AND stable_id='a'`)
	q = core.HistoryQueryQueryActions{Limit: 1, Cursor: &cursor}
	v, err = run(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	value = testJSONOf(t, v)
	actions = testJSONArray(t, testJSONAt(value, "actions"))
	if len(actions) != 1 || testJSONAt(actions[0], "stable_id") != "b" {
		t.Fatalf("continuation after removal: %#v", actions)
	}
	cursor = testJSONString(t, testJSONAt(value, "next_cursor"))
	q.Cursor = &cursor
	// Add another missing-time action to exercise its tie-break order.
	historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='new-session'`)
	historyExec(t, db, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview) VALUES ('new-session',1,'z','bash','later')`)
	// new-session sorts before two when timestamps are absent; the next page
	// is z, followed by c.
	v, err = run(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	value = testJSONOf(t, v)
	actions = testJSONArray(t, testJSONAt(value, "actions"))
	if len(actions) != 1 || testJSONAt(actions[0], "stable_id") != "z" {
		t.Fatalf("nil timestamp order: %#v", actions)
	}
	cursor = testJSONString(t, testJSONAt(value, "next_cursor"))
	q.Cursor = &cursor
	historyExec(t, db, `DELETE FROM mj_tool_actions WHERE stable_id='z'`)
	v, err = run(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	value = testJSONOf(t, v)
	actions = testJSONArray(t, testJSONAt(value, "actions"))
	if len(actions) != 1 || testJSONAt(actions[0], "stable_id") != "c" {
		t.Fatalf("nil timestamp continuation: %#v", actions)
	}
	historyExec(t, db, `DELETE FROM mj_tool_actions WHERE stable_id='c'`)
	v, err = run(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	value = testJSONOf(t, v)
	if actions = testJSONArray(t, testJSONAt(value, "actions")); len(actions) != 0 || testJSONAt(value, "next_cursor") != nil {
		t.Fatalf("expected empty suffix: %#v", value)
	}
}

func TestHistoryActionsStoreQueryCancellation(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	path := store.DatabasePath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	historyExec(t, db, `CREATE TABLE fixture(id INTEGER); INSERT INTO fixture VALUES (1)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	query, release, err := historyActionOpenQuery(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	rows, err := query.Query(`WITH RECURSIVE seq(n) AS (SELECT id FROM fixture UNION ALL SELECT n+1 FROM seq WHERE n<1000000) SELECT n FROM seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("first row: %v", rows.Err())
	}
	cancel()
	for rows.Next() {
	}
	if !errors.Is(rows.Err(), context.Canceled) {
		t.Fatalf("query was not canceled: %v", rows.Err())
	}
}

func TestHistoryActionsUnreadableDescendantStore(t *testing.T) {
	TagsTestingLock(t)
	wiki := TagsTestingIsolatedIndex(t)
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	root := "owned"
	TagsTestingIndexRow(t, wiki, root, mjolnirTool)
	historyExec(t, wiki, `UPDATE files SET path=?2 WHERE session_id=?1`, root, filepath.Join(core.CurrentDataLayout().Root(), "sessions", root))
	historyExec(t, wiki, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id=?1`, root)
	historyExec(t, wiki, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview) VALUES (?1,0,'kept','shell','visible')`, root)
	// SQLite cannot open a directory as the operational database, regardless
	// of the test user's permissions.
	if err := os.MkdirAll(store.DatabasePath(), 0700); err != nil {
		t.Fatal(err)
	}
	q := core.HistoryQueryQueryActions{SessionID: &root, IncludeSubagents: true, Limit: 10}
	run := func(ctx context.Context) (any, error) {
		return historyQueryInForDepsContext(ctx, wiki, historyTestRequest(q), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	}
	result, err := run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	value := testJSONOf(t, result)
	actions := testJSONArray(t, testJSONAt(value, "actions"))
	if testJSONAt(value, "actions_coverage") != "partial" || len(actions) != 1 || testJSONAt(actions[0], "stable_id") != "kept" {
		t.Fatalf("unreadable descendant store: %#v", value)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request: %v", err)
	}
	if _, _, err := historyActionOpenQuery(context.Background()); err == nil {
		t.Fatal("detail-path store open suppressed the error")
	}
	historyExec(t, wiki, `DROP TABLE mj_tool_actions; DROP TABLE mj_tool_actions_sessions`)
	result, err = run(context.Background())
	if err != nil || testJSONAt(testJSONOf(t, result), "actions_coverage") != "unavailable" {
		t.Fatalf("both sources unavailable: %#v %v", result, err)
	}
}

func TestHistoryActionsSubagentsPublishedAndPurged(t *testing.T) {
	TagsTestingLock(t)
	wiki := TagsTestingIsolatedIndex(t)
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	root := "root"
	TagsTestingIndexRow(t, wiki, root, mjolnirTool)
	historyExec(t, wiki, `UPDATE files SET path=?2, ended='2020-01-01T00:00:00Z' WHERE session_id=?1`, root, filepath.Join(core.CurrentDataLayout().Root(), "sessions", root))
	historyExec(t, wiki, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='root'`)
	historyExec(t, wiki, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,started_at_ms) VALUES ('root',1,'wiki-call','shell','cmd',1000)`)
	basic, err := historyQueryInForDeps(wiki, historyTestRequest(core.HistoryQueryQueryActions{SessionID: &root, Limit: 10}), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	listed := testJSONArray(t, testJSONAt(testJSONOf(t, basic), "actions"))
	if len(listed) != 1 {
		t.Fatalf("root actions: %#v", listed)
	}
	encoded := testJSONString(t, testJSONAt(listed[0], "action_id"))
	id, err := decodeHistoryActionID(encoded)
	if err != nil || id.Kind != "m" || id.Session != root {
		t.Fatalf("owned identity: %#v %v", id, err)
	}
	missingStore, err := historyQueryInForDeps(wiki, historyTestRequest(core.HistoryQueryQueryActions{SessionID: &root, IncludeSubagents: true, Limit: 10}), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	if err != nil || testJSONAt(testJSONOf(t, missingStore), "actions_coverage") != "partial" {
		t.Fatalf("missing descendant store: %#v %v", missingStore, err)
	}
	path := store.DatabasePath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	historyExec(t, db, `CREATE TABLE sessions(session_id TEXT PRIMARY KEY); CREATE TABLE subagent_accounting(child_session_id TEXT, parent_session_id TEXT, task_name TEXT); CREATE TABLE materialized_transcript_items(session_id TEXT, stable_id TEXT, created_at_ms INTEGER, body_json TEXT, item_kind TEXT, position INTEGER); CREATE TABLE native_agent_transcript(owner TEXT,child TEXT,staging INTEGER,stable_id TEXT,position INTEGER,body TEXT);`)
	historyExec(t, db, `INSERT INTO sessions VALUES ('child'); INSERT INTO subagent_accounting VALUES ('child','root','child task'),('purged','root','gone TOKEN=synthetic-secret');`)
	body := `{"kind":"tool","call":{"toolCallId":"x","title":"run","name":"shell","kind":"execute","status":"completed","rawInput":{"command":"echo child"}}}`
	historyExec(t, db, `INSERT INTO materialized_transcript_items VALUES ('child','managed',1700000000000,?1,'tool',1)`, body)
	item := `{"stable_id":"native","position":1,"latest_content_event_ordinal":null,"created_at_ms":1700000000000,"last_changed_at_ms":1700000000000,"body":` + body + `}`
	historyExec(t, db, `INSERT INTO native_agent_transcript VALUES ('root','same',0,'native',1,?1),('child','same',0,'native',1,?1),('root','hidden',1,'native',1,?1)`, item)
	since := "2023-01-01T00:00:00Z"
	q := core.HistoryQueryQueryActions{SessionID: &root, IncludeSubagents: true, Since: &since, Limit: 20}
	v, err := historyQueryInForDeps(wiki, historyTestRequest(q), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	value := testJSONOf(t, v)
	if testJSONAt(value, "actions_coverage") != "partial" {
		t.Fatalf("purged descendant coverage: %#v", value)
	}
	if testJSONAt(value, "total_matched") != int64(3) {
		t.Fatalf("actions: %#v", value)
	}
	actions := testJSONArray(t, testJSONAt(value, "actions"))
	seen := map[string]bool{}
	for _, a := range actions {
		source := testJSONString(t, testJSONAt(a, "source"))
		owner := testJSONString(t, testJSONAt(a, "owner_session_id"))
		seen[source+":"+owner] = true
	}
	if !seen["managed_subagent:root"] || !seen["native_subagent:root"] || !seen["native_subagent:child"] {
		t.Fatalf("sources: %#v", actions)
	}
	omitted := testJSONArray(t, testJSONAt(value, "omitted_purged_children"))
	if len(omitted) != 1 || testJSONAt(omitted[0], "session_id") != "purged" || testJSONAt(omitted[0], "task_name") != "gone TOKEN=[redacted:secret]" {
		t.Fatalf("omitted: %#v", omitted)
	}
	historyExec(t, db, `DELETE FROM subagent_accounting WHERE child_session_id='purged'`)
	v, err = historyQueryInForDeps(wiki, historyTestRequest(q), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	if err != nil || testJSONAt(testJSONOf(t, v), "actions_coverage") != "complete" {
		t.Fatalf("complete descendant scan: %#v %v", v, err)
	}
	// A successfully consulted child source makes root-index absence partial,
	// even if a later action filter removes every result.
	historyExec(t, wiki, `DROP TABLE mj_tool_actions; DROP TABLE mj_tool_actions_sessions`)
	q.Tool = actionPtr("not-a-tool")
	v, err = historyQueryInForDeps(wiki, historyTestRequest(q), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	value = testJSONOf(t, v)
	if testJSONAt(value, "actions_coverage") != "partial" || testJSONAt(value, "total_matched") != int64(0) {
		t.Fatalf("filtered child-only source: %#v", value)
	}
	historyExec(t, db, `DELETE FROM materialized_transcript_items; DELETE FROM native_agent_transcript`)
	v, err = historyQueryInForDeps(wiki, historyTestRequest(q), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	if err != nil || testJSONAt(testJSONOf(t, v), "actions_coverage") != "partial" {
		t.Fatalf("empty successful descendant scan: %#v %v", v, err)
	}
}

func TestHistoryActionsWholeScopeCoverage(t *testing.T) {
	TagsTestingLock(t)
	wiki := TagsTestingIsolatedIndex(t)
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	for _, id := range []string{"owned", "foreign", "native", "stale"} {
		tool := mjolnirTool
		if id == "native" || id == "stale" {
			tool = "codex"
		}
		TagsTestingIndexRow(t, wiki, id, tool)
		historyExec(t, wiki, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id=?1`, id)
	}
	historyExec(t, wiki, `UPDATE files SET path=?2 WHERE session_id='owned'`, "owned", filepath.Join(core.CurrentDataLayout().Root(), "sessions", "owned"))
	historyExec(t, wiki, `UPDATE mj_tool_actions_sessions SET path=(SELECT path FROM files WHERE session_id='owned') WHERE session_id='owned'`)
	historyExec(t, wiki, `UPDATE files SET path=path || '.changed' WHERE session_id='stale'`)
	run := func(q core.HistoryQueryQueryActions) any {
		t.Helper()
		value, err := historyQueryInForDeps(wiki, historyTestRequest(q), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return testJSONOf(t, value)
	}
	for _, tc := range []struct {
		name       string
		ids        []string
		include    bool
		coverage   string
		unresolved int
	}{
		{"mixed unresolved", []string{"native", "missing", "missing"}, false, "partial", 1},
		{"all unresolved", []string{"missing"}, false, "unavailable", 1},
		{"all stale", []string{"stale"}, false, "unavailable", 0},
		{"mixed stale", []string{"native", "stale"}, false, "partial", 0},
		{"foreign descendant", []string{"foreign"}, true, "partial", 0},
		{"native root intentional", []string{"native"}, true, "complete", 0},
		{"missing descendant store", []string{"owned"}, true, "partial", 0},
		{"empty intentional", []string{"native"}, false, "complete", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := run(core.HistoryQueryQueryActions{SessionIDs: &tc.ids, IncludeSubagents: tc.include, Limit: 10})
			if testJSONAt(value, "actions_coverage") != tc.coverage {
				t.Fatalf("coverage: %#v", value)
			}
			if tc.unresolved > 0 && len(testJSONArray(t, testJSONAt(value, "unresolved_sessions"))) != tc.unresolved {
				t.Fatalf("unresolved selectors: %#v", value)
			}
		})
	}
	project := "no-such-project"
	value := run(core.HistoryQueryQueryActions{Project: &project, Limit: 10})
	if testJSONAt(value, "actions_coverage") != "complete" {
		t.Fatalf("intentionally empty project scope: %#v", value)
	}
	historyExec(t, wiki, `DROP TABLE mj_tool_actions; DROP TABLE mj_tool_actions_sessions`)
	ids := []string{"owned"}
	value = run(core.HistoryQueryQueryActions{SessionIDs: &ids, IncludeSubagents: true, Limit: 10})
	if testJSONAt(value, "actions_coverage") != "unavailable" {
		t.Fatalf("no source consulted: %#v", value)
	}
}

func TestHistoryActionsResponseBudget(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "large", "hello")
	historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='large'`)
	text := strings.Repeat("\"", 300000)
	for i := 0; i < 3; i++ {
		historyExec(t, db, `INSERT INTO mj_tool_actions(session_id,msg_index,tool_name,preview) VALUES ('large',?1,'shell',?2)`, i, text)
	}
	v, err := historyQueryInForDeps(db, historyTestRequest(core.HistoryQueryQueryActions{Limit: 3}), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := jsonvalue.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) >= core.MaxResponseBytes {
		t.Fatalf("response %d bytes", len(encoded))
	}
	value := testJSONOf(t, v)
	if len(testJSONArray(t, testJSONAt(value, "actions"))) != 1 || testJSONAt(value, "next_cursor") == nil {
		t.Fatalf("response did not shrink: %d bytes", len(encoded))
	}
}

func TestHistoryActionsProtectedPreview(t *testing.T) {
	for _, server := range []string{"mj-agents", "mj-review", "mj-memory", "mj-util"} {
		t.Run(server, func(t *testing.T) {
			raw := fmt.Sprintf(`{"kind":"tool","call":{"toolCallId":"x","title":"unqualified","rawInput":{"server":%q,"tool":"search","query":"highly confidential input"}}}`, server)
			body, err := core.DecodeTranscriptBody([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			a, err := historyActionFromTool("managed_subagent", "root", "child", "", "id", 1, body.(core.TranscriptBodyTool))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(a.preview, "highly confidential") || !strings.HasPrefix(a.tool, server+".") {
				t.Fatalf("protected call leaked or misidentified: %+v", a)
			}
		})
	}
}

func TestHistoryActionsProjectAndUnavailable(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "first", "hi")
	searchTestAdd(t, db, "second", "hi")
	historyExec(t, db, `UPDATE files SET project='/work/demo/.mj/clones/abc' WHERE session_id='first'`)
	project := "demo"
	calls := 0
	deps := &HistoryDeps{ProjectMatcher: func(_ context.Context, p string) (HistoryProjectMatcher, error) {
		calls++
		return func(_ string, stored string) (string, bool) { return "", core.ProjectPathMatches(stored, p) }, nil
	}}
	v, err := historyQueryInForDeps(db, historyTestRequest(core.HistoryQueryQueryActions{Project: &project, Limit: 5}), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, deps)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("matcher built %d times", calls)
	}
	if testJSONAt(testJSONOf(t, v), "actions_coverage") != "unavailable" {
		t.Fatalf("coverage: %#v", v)
	}
	historyExec(t, db, `DROP TABLE mj_tool_actions; DROP TABLE mj_tool_actions_sessions`)
	v, err = historyQueryInForDeps(db, historyTestRequest(core.HistoryQueryQueryActions{Project: &project, Limit: 5}), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if testJSONAt(testJSONOf(t, v), "actions_coverage") != "unavailable" {
		t.Fatalf("coverage: %#v", v)
	}
}

type actionDetailFixture struct {
	wiki *store.Connection
	db   *store.Connection
	root string
}

func newActionDetailFixture(t *testing.T) actionDetailFixture {
	t.Helper()
	TagsTestingLock(t)
	wiki := TagsTestingIsolatedIndex(t)
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	root := "owned"
	record := store.TestSession(root, "project")
	if err := store.SaveSessionTo(store.DatabasePath(), &record); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	TagsTestingIndexRow(t, wiki, root, mjolnirTool)
	historyExec(t, wiki, `UPDATE files SET path=?2 WHERE session_id=?1`, root, filepath.Join(core.CurrentDataLayout().Root(), "sessions", root))
	historyExec(t, wiki, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='owned'`)
	historyExec(t, wiki, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview) VALUES ('owned',1,'tool:one','shell','safe preview')`)
	return actionDetailFixture{wiki: wiki, db: db, root: root}
}
func (f actionDetailFixture) run(t *testing.T, id historyActionID, q core.HistoryQueryQueryActions, deps *HistoryDeps) (any, error) {
	t.Helper()
	encoded, err := encodeHistoryActionID(id)
	if err != nil {
		t.Fatal(err)
	}
	q.ActionID = &encoded
	return historyQueryInForDeps(f.wiki, historyTestRequest(q), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, deps)
}
func detailTestBody(t *testing.T, title string, input any, output string) core.TranscriptBodyTool {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"toolCallId": "x", "title": title, "status": "completed", "rawInput": input, "rawOutput": output})
	if err != nil {
		t.Fatal(err)
	}
	return core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(raw), TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "out", Output: core.NewPackedText(output)}}}
}
func detailLoader(body core.TranscriptBodyTool) *HistoryDeps {
	return &HistoryDeps{ToolDetailLoader: func(context.Context, string, string) (core.ToolCallDetailResult, error) {
		return core.ToolCallDetailResultFull{Body: body}, nil
	}}
}

func TestHistoryActionDetailAuthorization(t *testing.T) {
	f := newActionDetailFixture(t)
	index := 1
	bad := "bad!"
	if _, err := historyQueryInForDeps(f.wiki, historyTestRequest(core.HistoryQueryQueryActions{ActionID: &bad}), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil); err == nil {
		t.Fatal("malformed action accepted")
	}
	stale := historyActionID{Kind: "w", Session: f.root, Index: &index, Hash: historyActionHash("shell", "old")}
	if _, err := f.run(t, stale, core.HistoryQueryQueryActions{}, nil); err == nil || !strings.Contains(err.Error(), "no longer matches") {
		t.Fatalf("stale hash: %v", err)
	}
	good := historyActionID{Kind: "w", Session: f.root, Index: &index, Hash: historyActionHash("shell", "safe preview")}
	v, err := f.run(t, good, core.HistoryQueryQueryActions{IncludeInput: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if testJSONAt(testJSONOf(t, v), "detail_unavailable_reason") != "archived_or_external_session" {
		t.Fatalf("wiki detail: %#v", v)
	}
	TagsTestingIndexRow(t, f.wiki, "foreign", mjolnirTool)
	historyExec(t, f.wiki, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='foreign'`)
	historyExec(t, f.wiki, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name) VALUES ('foreign',1,'secret','shell')`)
	if _, err = f.run(t, historyActionID{Kind: "m", Session: "foreign", ID: "secret"}, core.HistoryQueryQueryActions{}, nil); err == nil {
		t.Fatal("foreign instance accepted")
	}
	historyExec(t, f.db, `INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES ('owned')`)
	historyExec(t, f.db, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,item_kind) VALUES ('owned','user:one',1,1,1,'{"kind":"user","chunks":[]}','user')`)
	if _, err = f.run(t, historyActionID{Kind: "m", Session: f.root, ID: "user:one"}, core.HistoryQueryQueryActions{}, nil); err == nil {
		t.Fatal("non-tool accepted")
	}
	historyExec(t, f.db, `INSERT INTO native_agents(owner,child,staging,body) VALUES ('owned','child',1,'{}')`)
	historyExec(t, f.db, `INSERT INTO native_agent_transcript(owner,child,staging,stable_id,position,body) VALUES ('owned','child',1,'staged',1,'{}')`)
	if _, err = f.run(t, historyActionID{Kind: "n", Owner: f.root, Child: "child", ID: "staged"}, core.HistoryQueryQueryActions{}, nil); err == nil {
		t.Fatal("staged native call accepted")
	}
	historyExec(t, f.wiki, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,error_snippet) VALUES ('owned',2,'protected','mcp__mj_agents__send_message PRIVATE TITLE','PRIVATE PREVIEW','PRIVATE ERROR')`)
	protectedIndex := 2
	protectedID := historyActionID{Kind: "w", Session: f.root, Index: &protectedIndex, Hash: historyActionHash("mcp__mj_agents__send_message PRIVATE TITLE", "PRIVATE PREVIEW")}
	protectedResult, err := f.run(t, protectedID, core.HistoryQueryQueryActions{IncludeOutput: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	protectedJSON, err := jsonvalue.Marshal(protectedResult)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(protectedJSON), "PRIVATE") || !strings.Contains(string(protectedJSON), "protected_mjolnir_mcp") {
		t.Fatalf("protected wiki action: %s", protectedJSON)
	}
	historyExec(t, f.wiki, `INSERT INTO archive(session_id,path,mtime,size,tool,project,title,started,ended,msg_count,kind,transcript,touched,archived_at)
		SELECT session_id,path,mtime,size,tool,project,title,started,ended,msg_count,kind,'[]','[]','2025-01-01' FROM files WHERE session_id='owned'`)
	historyExec(t, f.wiki, `UPDATE mj_tool_actions_sessions SET archived=1 WHERE session_id='owned'`)
	historyExec(t, f.wiki, `UPDATE files SET archived_at='2025-01-01' WHERE session_id='owned'`)
	v, err = f.run(t, good, core.HistoryQueryQueryActions{IncludeOutput: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if testJSONAt(testJSONOf(t, v), "detail_hint") != "archived" {
		t.Fatalf("archived hint: %#v", v)
	}
	historyExec(t, f.wiki, `UPDATE files SET archived_at=NULL WHERE session_id='owned'`)
	historyExec(t, f.wiki, `UPDATE mj_tool_actions_sessions SET archived=0 WHERE session_id='owned'`)
	historyExec(t, f.wiki, `UPDATE files SET path=path || '.rewritten' WHERE session_id='owned'`)
	if _, err = f.run(t, good, core.HistoryQueryQueryActions{}, nil); err == nil {
		t.Fatal("stale witness accepted")
	}
}

func TestHistoryActionDetailProtectedAndRedacted(t *testing.T) {
	f := newActionDetailFixture(t)
	id := historyActionID{Kind: "m", Session: f.root, ID: "tool:one"}
	for _, server := range []string{"mj-agents", "mj-review", "mj-memory", "mj-util"} {
		t.Run(server, func(t *testing.T) {
			body := detailTestBody(t, "generic", map[string]any{"server": server, "tool": "send_message", "arguments": map[string]any{"session_id": "session-1", "message": "PRIVATE MESSAGE", "query": "PRIVATE QUERY", "url": "PRIVATE URL"}}, "PRIVATE OUTPUT")
			v, err := f.run(t, id, core.HistoryQueryQueryActions{IncludeInput: true, IncludeOutput: true}, detailLoader(body))
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := jsonvalue.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(encoded), "protected_mjolnir_mcp") || strings.Contains(string(encoded), "PRIVATE") || strings.Contains(string(encoded), `"input":`) || strings.Contains(string(encoded), `"output":`) {
				t.Fatalf("protected disclosure: %s", encoded)
			}
			if server == "mj-agents" && (!strings.Contains(string(encoded), `"input_summary"`) || !strings.Contains(string(encoded), `"session_id":"session-1"`)) {
				t.Fatalf("missing safe summary: %s", encoded)
			}
		})
	}
	titleBody := detailTestBody(t, "mcp__mj_agents__send_message PRIVATE TITLE", map[string]any{"session_id": "session-1", "message": "PRIVATE MESSAGE"}, "PRIVATE OUTPUT")
	titleResult, err := f.run(t, id, core.HistoryQueryQueryActions{IncludeInput: true, IncludeOutput: true}, detailLoader(titleBody))
	if err != nil {
		t.Fatal(err)
	}
	titleJSON, err := jsonvalue.Marshal(titleResult)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(titleJSON), "PRIVATE") || !strings.Contains(string(titleJSON), "protected_mjolnir_mcp") {
		t.Fatalf("protected title: %s", titleJSON)
	}
	body := detailTestBody(t, "shell", map[string]any{"AWS_SECRET_ACCESS_KEY=keysecret": "AWS_SECRET_ACCESS_KEY=valuesecret"}, "AWS_SECRET_ACCESS_KEY=outputsecret "+strings.Repeat("😊", 20))
	limit := uint64(45)
	v, err := f.run(t, id, core.HistoryQueryQueryActions{IncludeInput: true, IncludeOutput: true, OutputLimit: &limit}, detailLoader(body))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := jsonvalue.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "keysecret") || strings.Contains(string(encoded), "valuesecret") || strings.Contains(string(encoded), "outputsecret") {
		t.Fatalf("secret leaked: %s", encoded)
	}
	value := testJSONOf(t, v)
	output := testJSONString(t, testJSONAt(value, "output"))
	if !utf8.ValidString(output) || len(output) > int(limit) || testJSONAt(value, "output_truncated") != true {
		t.Fatalf("output: %#v", value)
	}
	decodedCall, err := body.Call.Decode()
	if err != nil {
		t.Fatal(err)
	}
	redacted := core.RedactSecrets(transcript.ToolOutput(&decodedCall, body.TerminalOutputs))
	if testJSONAt(value, "output_total_bytes") != int64(len(redacted)) || !strings.HasPrefix(redacted, output) {
		t.Fatalf("output byte count or prefix: %#v", value)
	}
}

func TestHistoryActionDetailNativeAndDescendant(t *testing.T) {
	f := newActionDetailFixture(t)
	child := store.TestSession("managed", "project")
	if err := store.SaveSessionTo(store.DatabasePath(), &child); err != nil {
		t.Fatal(err)
	}
	historyExec(t, f.db, `INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('managed','owned','task')`)
	body := detailTestBody(t, "shell", map[string]any{"command": "ls"}, "native output")
	item := core.TranscriptItem{StableID: "tool:n", Position: 1, CreatedAtMs: 100, LastChangedAtMs: 100, Body: body}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	historyExec(t, f.db, `INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES ('managed')`)
	rawBody, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	historyExec(t, f.db, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,item_kind) VALUES ('managed','tool:managed',1,100,100,?1,'tool')`, string(rawBody))
	managedID := historyActionID{Kind: "m", Session: "managed", ID: "tool:managed"}
	managed, err := f.run(t, managedID, core.HistoryQueryQueryActions{IncludeOutput: true}, detailLoader(body))
	if err != nil {
		t.Fatal(err)
	}
	if testJSONAt(testJSONOf(t, managed), "owner_session_id") != "owned" {
		t.Fatalf("managed owner: %#v", managed)
	}
	historyExec(t, f.db, `INSERT INTO native_agents(owner,child,staging,body) VALUES ('managed','native',0,'{}')`)
	historyExec(t, f.db, `INSERT INTO native_agent_transcript(owner,child,staging,stable_id,position,body) VALUES ('managed','native',0,'tool:n',1,?1)`, string(raw))
	id := historyActionID{Kind: "n", Owner: "managed", Child: "native", ID: "tool:n"}
	v, err := f.run(t, id, core.HistoryQueryQueryActions{IncludeInput: true, IncludeOutput: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	value := testJSONOf(t, v)
	if testJSONAt(value, "detail_source") != "native_store" || !strings.Contains(testJSONString(t, testJSONAt(value, "output")), "native output") {
		t.Fatalf("native detail: %#v", value)
	}
	historyExec(t, f.db, `DELETE FROM subagent_accounting WHERE child_session_id='managed'`)
	if _, err = f.run(t, id, core.HistoryQueryQueryActions{}, nil); err == nil {
		t.Fatal("orphaned descendant accepted")
	}
	if _, err = f.run(t, managedID, core.HistoryQueryQueryActions{}, nil); err == nil {
		t.Fatal("orphaned managed call accepted")
	}
}

func TestHistoryActionDetailBudgetAndUnavailable(t *testing.T) {
	f := newActionDetailFixture(t)
	id := historyActionID{Kind: "m", Session: f.root, ID: "tool:one"}
	body := detailTestBody(t, "shell", map[string]any{"input": strings.Repeat("\\\"", 400000)}, strings.Repeat("\\\"", 130000))
	limit := uint64(262144)
	v, err := f.run(t, id, core.HistoryQueryQueryActions{IncludeInput: true, IncludeOutput: true, OutputLimit: &limit}, detailLoader(body))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := jsonvalue.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) >= core.MaxResponseBytes {
		t.Fatalf("oversize: %d", len(encoded))
	}
	value := testJSONOf(t, v)
	if testJSONAt(value, "input_omitted_reason") != "exceeds_response_budget" || testJSONAt(value, "output_truncated") != true {
		t.Fatalf("budget fields: %#v", value)
	}
	deps := &HistoryDeps{ToolDetailLoader: func(context.Context, string, string) (core.ToolCallDetailResult, error) {
		return core.ToolCallDetailResultUnavailable{Reason: "/host/private/secret"}, nil
	}}
	v, err = f.run(t, id, core.HistoryQueryQueryActions{IncludeOutput: true}, deps)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = jsonvalue.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "/host/private") || testJSONAt(testJSONOf(t, v), "detail_unavailable_reason") != "detail_unavailable" {
		t.Fatalf("unsafe error %s", encoded)
	}
}

func TestHistoryActionDetailCheckpointFallback(t *testing.T) {
	f := newActionDetailFixture(t)
	sessionID := f.root
	stableID := "tool:one"
	dbPath := store.DatabasePath()
	sessionsDir := core.CurrentDataLayout().SessionsDir()
	if err := os.MkdirAll(sessionsDir, 0700); err != nil {
		t.Fatal(err)
	}
	full := detailTestBody(t, "shell", map[string]any{"command": "from checkpoint"}, "checkpoint output")
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 4
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	projection.LastActivityAtMs = actionPtr(int64(100))
	full.TerminalRefs = []string{"out", "extra"}
	full.TerminalOutputs[0].Output = core.NewPackedText("stale embedded output")
	projection.Transcript = append(projection.Transcript,
		&core.TranscriptItem{StableID: stableID, Position: 1, CreatedAtMs: 100, LastChangedAtMs: 100, Body: full},
		&core.TranscriptItem{StableID: "terminal:out", Position: 2, CreatedAtMs: 100, LastChangedAtMs: 100, Body: core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{TerminalID: "out", Output: core.NewPackedText("authoritative terminal")})},
		&core.TranscriptItem{StableID: "terminal:extra", Position: 3, CreatedAtMs: 100, LastChangedAtMs: 100, Body: core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{TerminalID: "extra", Output: core.NewPackedText("referenced terminal")})},
	)
	canonical, err := transcript.CanonicalSessionFromMaterialized(&projection)
	if err != nil {
		t.Fatal(err)
	}
	input := checkpoint.ArchiveInput{Session: core.SessionManifest{ID: sessionID, Title: "session", HarnessKind: core.HarnessKindCodex, ProfileID: "codex", NativeSessionID: "native", CreatedAt: "2026-08-09T10:00:00Z", CheckpointedAt: "2026-08-09T10:05:00Z", HelVersion: "0.1.0", RelayVersion: "0.1.0", AdapterVersion: "0.1.0"}, Target: core.TargetManifest{TemplateID: "local", TargetKind: "local_bare", Details: map[string]string{}}, Bundle: core.BundleManifest{ID: "project", PrimaryRepository: "project"}, CanonicalSession: canonical, NativeArtifacts: []core.NativeArtifact{}, Repositories: []checkpoint.RepositorySnapshot{}}
	path := filepath.Join(sessionsDir, sessionID+".hel.zip")
	if _, err = checkpoint.WriteArchiveAtomic(path, &input); err != nil {
		t.Fatal(err)
	}
	trimmed := detailTestBody(t, "shell", nil, "")
	presentation := core.DefaultToolCallPresentation()
	presentation.DetailTrimmed = true
	trimmed.Presentation = &presentation
	projection.Transcript[0].Body = trimmed
	if err = store.SaveMaterializedSessionTo(dbPath, &projection); err != nil {
		t.Fatal(err)
	}
	deps := &HistoryDeps{ToolDetailLoader: func(ctx context.Context, session, stable string) (core.ToolCallDetailResult, error) {
		return sessionruntime.LoadToolCallDetailWithCheckpointFallbackFrom(ctx, dbPath, sessionsDir, session, stable)
	}}
	id := historyActionID{Kind: "m", Session: sessionID, ID: stableID}
	v, err := f.run(t, id, core.HistoryQueryQueryActions{IncludeInput: true, IncludeOutput: true}, deps)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := jsonvalue.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "from checkpoint") || !strings.Contains(string(encoded), "authoritative terminal") || !strings.Contains(string(encoded), "referenced terminal") || strings.Contains(string(encoded), "stale embedded output") {
		t.Fatalf("checkpoint detail: %s", encoded)
	}
	assertUnavailable := func(label string) {
		t.Helper()
		result, err := f.run(t, id, core.HistoryQueryQueryActions{IncludeOutput: true}, deps)
		if err != nil {
			t.Fatal(err)
		}
		if got := testJSONAt(testJSONOf(t, result), "detail_unavailable_reason"); got != "detail_unavailable" {
			t.Fatalf("%s: %#v", label, result)
		}
	}
	// A stable ID alone cannot identify a later revision of the tool or terminal.
	historyExec(t, f.db, `UPDATE materialized_transcript_items SET last_changed_at_ms=101 WHERE session_id='owned' AND stable_id='tool:one'`)
	assertUnavailable("newer tool revision")
	historyExec(t, f.db, `UPDATE materialized_transcript_items SET last_changed_at_ms=100 WHERE session_id='owned' AND stable_id='tool:one'`)
	historyExec(t, f.db, `UPDATE materialized_transcript_items SET last_changed_at_ms=101 WHERE session_id='owned' AND stable_id='terminal:out'`)
	assertUnavailable("newer terminal revision")
	historyExec(t, f.db, `UPDATE materialized_transcript_items SET last_changed_at_ms=100 WHERE session_id='owned' AND stable_id='terminal:out'`)
	historyExec(t, f.db, `UPDATE materialized_transcript_items SET stable_id='terminal:hidden' WHERE session_id='owned' AND stable_id='terminal:out'`)
	assertUnavailable("checkpoint terminal missing locally")
	historyExec(t, f.db, `UPDATE materialized_transcript_items SET stable_id='terminal:out' WHERE session_id='owned' AND stable_id='terminal:hidden'`)
	// The selected checkpoint cannot omit a referenced terminal that exists now.
	allItems := input.CanonicalSession.Transcript
	input.CanonicalSession.Transcript = allItems[:2]
	missing := filepath.Join(sessionsDir, fmt.Sprintf("%s-4-archive-%s.hel.zip", sessionID, strings.Repeat("2", 32)))
	if _, err = checkpoint.WriteArchiveAtomic(missing, &input); err != nil {
		t.Fatal(err)
	}
	assertUnavailable("current terminal missing from checkpoint")
	if err = os.Remove(missing); err != nil {
		t.Fatal(err)
	}
	input.CanonicalSession.Transcript = allItems
	// A newer transcript with a trimmed referenced terminal is authoritative.
	terminal := input.CanonicalSession.Transcript[1].Body.(core.CanonicalTranscriptBodyTerminalOutput)
	terminal.DetailTrimmed = true
	input.CanonicalSession.Transcript[1].Body = terminal
	newer := filepath.Join(sessionsDir, fmt.Sprintf("%s-4-archive-%s.hel.zip", sessionID, strings.Repeat("1", 32)))
	if _, err = checkpoint.WriteArchiveAtomic(newer, &input); err != nil {
		t.Fatal(err)
	}
	v, err = f.run(t, id, core.HistoryQueryQueryActions{IncludeOutput: true}, deps)
	if err != nil {
		t.Fatal(err)
	}
	if got := testJSONAt(testJSONOf(t, v), "detail_unavailable_reason"); got != "detail_unavailable" {
		t.Fatalf("trimmed referenced terminal: %#v", v)
	}
	if err = os.Remove(newer); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	v, err = f.run(t, id, core.HistoryQueryQueryActions{IncludeInput: true}, deps)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = jsonvalue.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if testJSONAt(testJSONOf(t, v), "detail_unavailable_reason") != "detail_unavailable" || strings.Contains(string(encoded), dbPath) {
		t.Fatalf("trimmed detail: %s", encoded)
	}
}

func TestHistoryActionDetailRedactsCredentialFields(t *testing.T) {
	f := newActionDetailFixture(t)
	body := detailTestBody(t, "shell", map[string]any{"password": "hunter2", "nested": map[string]any{"api_key": "opaque-secret-value"}}, `stdout {"token":"private\"value(with)quotes"}`)
	v, err := f.run(t, historyActionID{Kind: "m", Session: f.root, ID: "tool:one"}, core.HistoryQueryQueryActions{IncludeInput: true, IncludeOutput: true}, detailLoader(body))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := jsonvalue.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "hunter2") || strings.Contains(string(encoded), "opaque-secret-value") || !strings.Contains(string(encoded), "[redacted:secret]") {
		t.Fatalf("detail: %s", encoded)
	}
}

func TestHistoryActionValueRedactsAndWithholdsProtectedDetails(t *testing.T) {
	secret := "sk-abcdef012345678901234567890123"
	for _, tool := range []string{"shell", "mcp__mj_agents__send_message PRIVATE TITLE"} {
		snippet := "error " + secret
		a := historyAction{tool: tool, preview: "echo " + secret, errorSnippet: &snippet}
		encoded, err := jsonvalue.Marshal(historyActionValue(historyProjectAction(a)))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), secret) || strings.Contains(string(encoded), "PRIVATE TITLE") {
			t.Fatalf("unsafe action: %s", encoded)
		}
		if strings.HasPrefix(tool, "mcp__") && (strings.Contains(string(encoded), "error_snippet") || strings.Contains(string(encoded), "echo")) {
			t.Fatalf("protected action: %s", encoded)
		}
	}
}

func TestCompactedRawServerIdentityWithholdsActionDetail(t *testing.T) {
	f := newActionDetailFixture(t)
	raw := json.RawMessage(`{"toolCallId":"one","title":"web_fetch","status":"failed","rawInput":{"server":"mcp__mj_util","tool":"web_fetch","url":"PRIVATE INPUT"},"content":[{"type":"content","content":{"type":"text","text":"PRIVATE ERROR"}}]}`)
	original := core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(raw)}
	var compact core.TranscriptBody = original
	if !transcript.CompactToolCallForRetention(&compact) {
		t.Fatal("compaction changed nothing")
	}
	a, err := historyActionFromTool("managed_subagent", f.root, "child", "", "tool:one", 1, compact.(core.TranscriptBodyTool))
	if err != nil || a.errorSnippet != nil {
		t.Fatalf("compacted action = %+v, %v", a, err)
	}
	historyExec(t, f.wiki, `UPDATE mj_tool_actions SET tool_name=?1, preview='', error_snippet=NULL WHERE session_id='owned' AND stable_id='tool:one'`, a.tool)
	result, err := f.run(t, historyActionID{Kind: "m", Session: f.root, ID: "tool:one"}, core.HistoryQueryQueryActions{IncludeInput: true, IncludeOutput: true}, detailLoader(original))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := jsonvalue.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "PRIVATE") || !strings.Contains(string(encoded), "protected_mjolnir_mcp") {
		t.Fatalf("detail leaked: %s", encoded)
	}
}

func TestHistoryActionsProtectedTitlesBeforeFiltersAndSummaries(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "protected", "first", "second")
	historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='protected'`)
	historyExec(t, db, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,is_error,duration_ms,error_snippet) VALUES
		('protected',0,'a','mcp__mj_agents__send_message PRIVATE ONE','PRIVATE PREVIEW',1,6000,'PRIVATE ERROR'),
		('protected',1,'b','mcp__mj_agents__send_message PRIVATE TWO','PRIVATE PREVIEW',1,7000,'PRIVATE ERROR')`)
	run := func(q core.HistoryQuery) any {
		t.Helper()
		v, err := historyQueryIn(db, historyTestRequest(q))
		if err != nil {
			t.Fatal(err)
		}
		return testJSONOf(t, v)
	}
	list := run(core.HistoryQueryQueryActions{Limit: 10})
	encoded, err := jsonvalue.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "PRIVATE") {
		t.Fatalf("action list leaks: %s", encoded)
	}
	summary := testJSONAt(list, "summary", "by_tool")
	if groups := testJSONArray(t, summary); len(groups) != 1 || testJSONAt(groups[0], "calls") != int64(2) {
		t.Fatalf("summary %#v", summary)
	}
	for _, field := range []string{"command", "search", "tool"} {
		secret := "PRIVATE"
		q := core.HistoryQueryQueryActions{Limit: 10}
		switch field {
		case "command":
			q.Command = &secret
		case "search":
			q.Search = &secret
		case "tool":
			q.Tool = &secret
		}
		if got := testJSONAt(run(q), "total_matched"); got != int64(0) {
			t.Errorf("%s filter matched protected text: %v", field, got)
		}
	}
	agg := run(core.HistoryQueryReadSession{SessionID: "protected", Aggregate: true})
	encoded, err = jsonvalue.Marshal(agg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "PRIVATE") {
		t.Fatalf("aggregate leaks: %s", encoded)
	}
	if groups := testJSONArray(t, testJSONAt(agg, "actions", "by_tool")); len(groups) != 1 || testJSONAt(groups[0], "calls") != int64(2) {
		t.Fatalf("aggregate groups %#v", groups)
	}
	// Wiki action IDs hash the original indexed values, so drilldown still works.
	action := testJSONArray(t, testJSONAt(list, "actions"))[0]
	actionID := testJSONString(t, testJSONAt(action, "action_id"))
	if v := run(core.HistoryQueryQueryActions{ActionID: &actionID, IncludeOutput: true}); testJSONAt(v, "detail_withheld_reason") != "protected_mjolnir_mcp" {
		t.Fatalf("drilldown %#v", v)
	}
}

func TestHistoryActionIndexOnlyProtectionNeverUsesGenericPreview(t *testing.T) {
	f := newActionDetailFixture(t)
	historyExec(t, f.wiki, `UPDATE mj_tool_actions SET tool_name='mcp__mj_agents__send_message PRIVATE TITLE' WHERE session_id='owned' AND stable_id='tool:one'`)
	body := detailTestBody(t, "generic", map[string]any{"command": "PRIVATE COMMAND"}, "PRIVATE OUTPUT")
	v, err := f.run(t, historyActionID{Kind: "m", Session: f.root, ID: "tool:one"}, core.HistoryQueryQueryActions{IncludeInput: true, IncludeOutput: true}, detailLoader(body))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := jsonvalue.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "PRIVATE") || testJSONAt(testJSONOf(t, v), "detail_withheld_reason") != "protected_mjolnir_mcp" {
		t.Fatalf("protected detail %s", encoded)
	}
}

func TestHistoryIndexedActionsUseSelectedFileWitness(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "duplicate", "hello")
	historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='duplicate'`)
	historyExec(t, db, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name) VALUES ('duplicate',0,'tool:one','shell')`)
	historyExec(t, db, `INSERT INTO files(path,mtime,size,session_id,tool,project,title,started,ended,msg_count,kind) SELECT path || '.other',mtime,size,session_id,tool,project,title,started,ended,msg_count,kind FROM files WHERE session_id='duplicate'`)
	var selected, other string
	if err := db.QueryRow(`SELECT path FROM mj_tool_actions_sessions WHERE session_id='duplicate'`).Scan(&selected); err != nil {
		t.Fatal(err)
	}
	other = selected + ".other"
	row := &brokksessionwiki.SessionRow{SessionID: "duplicate", Path: other}
	collection := historyActionCollection{partialSQL: "0"}
	if err := collection.collectIndexed(context.Background(), db, row, nil); err != nil || collection.consulted || !collection.incomplete {
		t.Fatalf("wrong file witness: %+v err=%v", collection, err)
	}
	index := 0
	if action, err := historyActionIndexed(db, row, historyActionID{Kind: "w", Index: &index}); err != nil || action != nil {
		t.Fatalf("wrong file drilldown: %+v %v", action, err)
	}
	row.Path = selected
	collection = historyActionCollection{partialSQL: "0"}
	if err := collection.collectIndexed(context.Background(), db, row, nil); err != nil || !collection.consulted || collection.incomplete || len(collection.actions) != 1 {
		t.Fatalf("selected file: %+v err=%v", collection, err)
	}
}

func TestHistoryActionsDescendantFailuresKeepSiblings(t *testing.T) {
	TagsTestingLock(t)
	wiki := TagsTestingIsolatedIndex(t)
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	root := "root"
	TagsTestingIndexRow(t, wiki, root, mjolnirTool)
	historyExec(t, wiki, `UPDATE files SET path=?2 WHERE session_id=?1`, root, filepath.Join(core.CurrentDataLayout().Root(), "sessions", root))
	historyExec(t, wiki, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id=?1`, root)
	historyExec(t, wiki, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview) VALUES (?1,0,'root-action','shell','root')`, root)
	path := store.DatabasePath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	historyExec(t, db, `CREATE TABLE sessions(session_id TEXT PRIMARY KEY); CREATE TABLE subagent_accounting(child_session_id TEXT, parent_session_id TEXT, task_name TEXT); CREATE TABLE materialized_transcript_items(session_id TEXT, stable_id TEXT, created_at_ms INTEGER, body_json TEXT, item_kind TEXT, position INTEGER); CREATE TABLE native_agent_transcript(owner TEXT,child TEXT,staging INTEGER,stable_id TEXT,position INTEGER,body TEXT);`)
	historyExec(t, db, `INSERT INTO sessions VALUES ('child-a'),('child-b'); INSERT INTO subagent_accounting VALUES ('child-a','root','a'),('child-b','root','b')`)
	body := `{"kind":"tool","call":{"toolCallId":"x","title":"run","name":"shell","kind":"execute","status":"completed","rawInput":{"command":"echo ok"}}}`
	historyExec(t, db, `INSERT INTO materialized_transcript_items VALUES ('child-a','a-good',1000,?1,'tool',1),('child-a','a-bad',1000,'not json','tool',2),('child-a','a-after',1000,?1,'tool',3),('child-b','b-good',1000,?1,'tool',1),('child-b','b-nontool',1000,'{"kind":"user","content":[]}','tool',2)`, body)
	item := `{"stable_id":"n","position":1,"latest_content_event_ordinal":null,"created_at_ms":1000,"last_changed_at_ms":1000,"body":` + body + `}`
	historyExec(t, db, `INSERT INTO native_agent_transcript VALUES ('root','n',0,'n-good',1,?1),('root','n',0,'n-bad',2,'not json'),('root','n',0,'n-after',3,?1),('child-b','n',0,'b-native',1,?1),('root','hidden',1,'staged',1,?1)`, item)
	query := core.HistoryQueryQueryActions{SessionID: &root, IncludeSubagents: true, Limit: 100}
	run := func(ctx context.Context) (any, error) {
		return historyQueryInForDepsContext(ctx, wiki, historyTestRequest(query), &topLevelSnapshot{}, mjimport.NewNativeScanCache(), nil, nil)
	}
	value, err := run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	response := testJSONOf(t, value)
	if testJSONAt(response, "actions_coverage") != "partial" {
		t.Fatalf("coverage: %#v", response)
	}
	seen := map[string]bool{}
	for _, action := range testJSONArray(t, testJSONAt(response, "actions")) {
		seen[testJSONString(t, testJSONAt(action, "stable_id"))] = true
	}
	for _, id := range []string{"root-action", "a-good", "a-after", "b-good", "n-good", "n-after", "b-native"} {
		if !seen[id] {
			t.Fatalf("missing %s: %#v", id, response)
		}
	}
	if len(seen) != 7 {
		t.Fatalf("unexpected actions: %#v", seen)
	}
	// A broken managed lookup must not discard the root's native actions.
	historyExec(t, db, `DROP TABLE materialized_transcript_items`)
	value, err = run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	response = testJSONOf(t, value)
	if testJSONAt(response, "actions_coverage") != "partial" || testJSONAt(response, "total_matched") != int64(3) {
		t.Fatalf("managed SQL failure: %#v", response)
	}
	// A failed ownership-tree query cannot justify scanning children, but the
	// already authorized root's published native actions remain available.
	historyExec(t, db, `DROP TABLE subagent_accounting`)
	value, err = run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	response = testJSONOf(t, value)
	if testJSONAt(response, "actions_coverage") != "partial" || testJSONAt(response, "total_matched") != int64(3) {
		t.Fatalf("tree SQL failure: %#v", response)
	}
	// No indexed capability and no readable action scan means unavailable.
	historyExec(t, wiki, `DROP TABLE mj_tool_actions; DROP TABLE mj_tool_actions_sessions`)
	historyExec(t, db, `DROP TABLE native_agent_transcript`)
	value, err = run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	response = testJSONOf(t, value)
	if testJSONAt(response, "actions_coverage") != "unavailable" {
		t.Fatalf("failed sources: %#v", response)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation: %v", err)
	}
}

func TestHistoryActionNegativeIndexIsNotSelected(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	searchTestAdd(t, db, "negative", "message")
	historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id='negative'`)
	historyExec(t, db, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name) VALUES ('negative',-1,'bad','shell'),('negative',0,'good','shell')`)
	for _, query := range []core.HistoryQuery{
		core.HistoryQueryQueryActions{SessionID: actionPtr("negative"), Limit: 10},
		core.HistoryQueryReadSession{SessionID: "negative", Aggregate: true},
	} {
		result, err := historyQueryIn(db, historyTestRequest(query))
		if err != nil {
			t.Fatal(err)
		}
		value := testJSONOf(t, result)
		if testJSONAt(value, "actions_coverage") != "partial" {
			t.Fatalf("%T coverage: %#v", query, value)
		}
		if _, list := query.(core.HistoryQueryQueryActions); list {
			actions := testJSONArray(t, testJSONAt(value, "actions"))
			if len(actions) != 1 || testJSONAt(actions[0], "stable_id") != "good" {
				t.Fatalf("list: %#v", value)
			}
		} else if testJSONAt(value, "actions", "total") != int64(1) {
			t.Fatalf("aggregate: %#v", value)
		}
	}
}

func TestHistoryActionsKeepVerifiedRowsAfterRefreshFailure(t *testing.T) {
	TagsTestingLock(t)
	db := TagsTestingIsolatedIndex(t)
	for _, id := range []string{"failed", "healthy", "windowed"} {
		TagsTestingIndexRow(t, db, id, "codex")
		historyExec(t, db, `INSERT INTO messages(session_id,role,text) VALUES (?1,'user','hello'),(?1,'tool','output')`, id)
		historyExec(t, db, `INSERT INTO mj_tool_actions_sessions(session_id,path,mtime,size,msg_count,archived) SELECT session_id,path,mtime,size,msg_count,0 FROM files WHERE session_id=?1`, id)
		historyExec(t, db, `INSERT INTO mj_tool_actions(session_id,msg_index,stable_id,tool_name,preview,is_error) VALUES (?1,1,'call','shell','verified',1)`, id)
	}
	historyExec(t, db, `UPDATE mj_tool_actions_sessions SET refresh_failed=1 WHERE session_id='failed'`)
	historyExec(t, db, `UPDATE mj_tool_actions_sessions SET actions_partial=1 WHERE session_id='windowed'`)
	run := func(conn store.Queryer, query core.HistoryQuery) any {
		t.Helper()
		result, err := historyQueryIn(conn, historyTestRequest(query))
		if err != nil {
			t.Fatal(err)
		}
		return testJSONOf(t, result)
	}
	list := run(db, core.HistoryQueryQueryActions{SessionID: actionPtr("failed"), Limit: 10})
	if testJSONAt(list, "actions_coverage") != "partial" || testJSONAt(list, "total_matched") != int64(1) || testJSONAt(testJSONAt(list, "summary"), "total") != int64(1) {
		t.Fatalf("failed source list: %#v", list)
	}
	rows := testJSONArray(t, testJSONAt(list, "actions"))
	id := testJSONString(t, testJSONAt(rows[0], "action_id"))
	detail := run(db, core.HistoryQueryQueryActions{ActionID: &id})
	if testJSONAt(detail, "preview") != "verified" {
		t.Fatalf("retained detail: %#v", detail)
	}
	for _, tc := range []struct{ id, coverage string }{{"healthy", "complete"}, {"failed", "partial"}, {"windowed", "partial"}} {
		aggregate := run(db, core.HistoryQueryReadSession{SessionID: tc.id, Aggregate: true})
		if testJSONAt(aggregate, "actions_coverage") != tc.coverage || testJSONAt(testJSONAt(aggregate, "actions"), "total") != int64(1) {
			t.Fatalf("aggregate %s: %#v", tc.id, aggregate)
		}
	}
	windowed := run(db, core.HistoryQueryQueryActions{SessionID: actionPtr("windowed"), Limit: 10})
	if testJSONAt(windowed, "actions_coverage") != "partial" || testJSONAt(windowed, "total_matched") != int64(1) {
		t.Fatalf("windowed source: %#v", windowed)
	}
	healthy := run(db, core.HistoryQueryQueryActions{SessionID: actionPtr("healthy"), Limit: 10})
	if testJSONAt(healthy, "actions_coverage") != "complete" || testJSONAt(healthy, "total_matched") != int64(1) {
		t.Fatalf("failed source outside scope: %#v", healthy)
	}
	historyExec(t, db, `UPDATE files SET path=path || '.changed' WHERE session_id='failed'`)
	invalid := run(db, core.HistoryQueryQueryActions{SessionID: actionPtr("failed"), Limit: 10})
	if testJSONAt(invalid, "actions_coverage") != "unavailable" || testJSONAt(invalid, "total_matched") != int64(0) {
		t.Fatalf("invalid witness: %#v", invalid)
	}
	// Old read-only indexes have no failure column and require no DDL.
	historyExec(t, db, `ALTER TABLE mj_tool_actions_sessions DROP COLUMN refresh_failed`)
	legacyWindowed := run(db, core.HistoryQueryQueryActions{SessionID: actionPtr("windowed"), Limit: 10})
	if testJSONAt(legacyWindowed, "actions_coverage") != "partial" {
		t.Fatalf("partial flag without refresh column: %#v", legacyWindowed)
	}
	historyExec(t, db, `ALTER TABLE mj_tool_actions_sessions DROP COLUMN actions_partial`)
	path, err := brokksessionwiki.DBPath()
	if err != nil {
		t.Fatal(err)
	}
	readonly, err := store.OpenConnectionReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer readonly.Close()
	legacy := run(readonly, core.HistoryQueryQueryActions{SessionID: actionPtr("healthy"), Limit: 10})
	if testJSONAt(legacy, "actions_coverage") != "complete" || testJSONAt(legacy, "total_matched") != int64(1) {
		t.Fatalf("old read-only index: %#v", legacy)
	}
	legacyAggregate := run(readonly, core.HistoryQueryReadSession{SessionID: "healthy", Aggregate: true})
	if testJSONAt(legacyAggregate, "actions_coverage") != "complete" || testJSONAt(testJSONAt(legacyAggregate, "actions"), "total") != int64(1) {
		t.Fatalf("old read-only aggregate: %#v", legacyAggregate)
	}
}
