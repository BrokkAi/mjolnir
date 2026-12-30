package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func isolatedHistory(t testing.TB) *store.Connection {
	t.Helper()
	root := t.TempDir()
	t.Setenv("MJ_DATA_DIR", root)
	t.Setenv(core.SessionIndexEnv, t.TempDir())
	if !core.PathEqual(filepath.Dir(store.DatabasePath()), root) {
		t.Fatal("expected an isolated store")
	}
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	db, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}
func queryHistory(t *testing.T, tool, args string) object {
	t.Helper()
	return queryAt(t, tool, args, core.RelayProtocolVersion)
}
func queryV4(t *testing.T, tool, args string) object {
	t.Helper()
	return queryAt(t, tool, args, core.RelayHistoryV4Protocol)
}
func queryAt(t *testing.T, tool, args string, protocol uint32) object {
	t.Helper()
	q, err := core.DecodeHistoryQuery([]byte(fmt.Sprintf(`{"tool":%q,"arguments":%s}`, tool, args)))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := queryJSON(t.Context(), q, nil, store.UsagePricingContext{}, false, protocol)
	if err != nil {
		t.Fatal(err)
	}
	var result object
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestHistoryBackfillReachesLiveActionAfterUnreadableSession(t *testing.T) {
	db := isolatedHistory(t)
	for _, id := range []string{"broken", "live"} {
		rec := store.TestSession(id, "demo")
		if err := store.SaveSessionTo(store.DatabasePath(), &rec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,settled,body_json)
 VALUES ('broken','terminal:t1',2,1,1,1,'{}'),
 ('broken','readable-call',41,1,1,1,'{"kind":"tool","call":{"toolCallId":"c1","title":"shell","status":"completed","rawInput":{"command":"pwd"}},"terminal_refs":["t1"]}'),
 ('live','call',1,1,1,1,'{"kind":"tool","call":{"toolCallId":"call","title":"shell","status":"completed","rawInput":{"command":"pwd"}}}')`); err != nil {
		t.Fatal(err)
	}
	// Keep the readable rows on both sides of the damage and in later batches.
	if _, err := db.Exec(`WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n<40)
 INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,settled,body_json)
 SELECT 'broken','good-'||n,n,1,1,1,'{"kind":"user","content":[{"type":"text","text":"readable"}]}' FROM seq WHERE n<>2`); err != nil {
		t.Fatal(err)
	}
	for {
		done, err := store.BackfillHistoryBatch(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM history_messages_fts WHERE history_messages_fts MATCH 'readable'").Scan(&count); err != nil || count != 39 {
		t.Fatalf("indexed %d readable messages: %v", count, err)
	}
	var key string
	if err := db.QueryRow("SELECT action_key FROM history_actions WHERE session_id='broken' AND stable_id='readable-call'").Scan(&key); err != nil {
		t.Fatal(err)
	}
	broken := queryHistory(t, "query_actions", fmt.Sprintf(`{"action_id":%q}`, key))
	if broken["detail_available"] != false || broken["command_preview"] != "pwd" {
		t.Fatalf("unreadable terminal lookup %v", broken)
	}
	for _, probe := range []bool{false, true} {
		page := queryV4(t, "list_actions", fmt.Sprintf(`{"include_input":%t,"include_output":%t}`, probe, probe))
		actions := page["actions"].([]any)
		if len(actions) != 2 {
			t.Fatal(page)
		}
		for _, raw := range actions {
			a := raw.(object)
			available, present := a["detail_available"]
			if !present || !probe && available != nil {
				t.Fatalf("unprobed warm detail %v", a)
			}
			if probe && a["session_id"] == "live" && (available != true || a["input"].(object)["command"] != "pwd") {
				t.Fatalf("live sibling %v", a)
			}
			if probe && a["session_id"] == "broken" && (available != false || a["output_unavailable"] == nil) {
				t.Fatalf("damaged detail %v", a)
			}
		}
	}
	var state string
	if err := db.QueryRow("SELECT backfill_state FROM history_sessions WHERE session_id='broken'").Scan(&state); err != nil || state != "unreadable" {
		t.Fatalf("damaged session state %q: %v", state, err)
	}
	if err := db.QueryRow("SELECT action_key FROM history_actions WHERE session_id='live'").Scan(&key); err != nil {
		t.Fatal(err)
	}
	meta := queryHistory(t, "query_actions", fmt.Sprintf(`{"action_id":%q}`, key))
	if meta["detail_available"] != true || meta["input"] != nil || meta["output"] != nil {
		t.Fatalf("metadata lookup %v", meta)
	}
}

func TestHistorySlicesSearchAndActionDetail(t *testing.T) {
	db := isolatedHistory(t)
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := db.Exec(stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	for n, id := range []string{"first-session", "second-session"} {
		exec("INSERT INTO history_sessions(session_id,source,tool,title,sort_at_ms,started_at_ms,ended_at_ms,archived_at_ms) VALUES(?,'mjolnir','mjolnir','sample',?2,?2,?2,10)", id, n)
		for i := range 26 {
			role, text := "user", fmt.Sprintf("item %d", i)
			if i == 2 || i == 25 {
				role, text = "assistant", "🙂🙂 retry inventories"
			}
			if i == 3 {
				role, text = "tool", "spawn_worker"
			}
			exec("INSERT INTO history_messages(session_id,item_key,sort_pos,role,text) VALUES(?,?,?,?,?)", id, fmt.Sprint(i), i+1, role, text)
		}
	}
	exec("INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('first-session','demo','2026-01-01'),('child','demo','2026-01-01')")
	exec("INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('child','first-session','build')")
	exec(`INSERT INTO history_actions(action_key,session_id,message_id,tool_name,status,is_error,duration_ms,started_at_ms,params_json)
 SELECT 'opaque',session_id,id,'spawn_worker','failed',1,10,1,'{"instructions":"deep needle"}' FROM history_messages WHERE session_id='first-session' AND item_key='3'`)
	read := func(args string) object {
		return queryHistory(t, "read_session", `{"session_id":"first-session"`+args+"}")
	}
	lastPage := read(`,"tail":true`)
	if messages := lastPage["messages"].([]any); len(messages) != 20 || messages[0].(object)["i"] != float64(6) || lastPage["earlier"].(object)["slice_end"] != float64(6) {
		t.Fatalf("default tail page %v", lastPage)
	}
	pageOne := read("")
	if pageOne["next"].(object)["slice_begin"] != float64(20) || pageOne["next"].(object)["slice_end"] != float64(26) {
		t.Fatalf("default continuation %v", pageOne)
	}
	if explicit := read(`,"slice_end":20`); explicit["next"] != nil {
		t.Fatalf("explicit end continued beyond slice: %v", explicit)
	}
	if got := len(pageOne["messages"].([]any)); got != 20 {
		t.Fatalf("default read returned %d", got)
	}
	if got := len(read(`,"slice_begin":0`)["messages"].([]any)); got != 26 {
		t.Fatalf("open-ended read returned %d", got)
	}
	tail := read(`,"slice_begin":-4,"tail":true,"max_chars":20`)
	last := tail["messages"].([]any)[0].(object)
	if last["i"] != float64(25) || tail["earlier"].(object)["slice_end"] != float64(25) {
		t.Fatalf("tail %v", tail)
	}
	filtered := read(`,"slice_begin":-1,"role":"assistant","max_chars":1`)
	if m := filtered["messages"].([]any)[0].(object); m["i"] != float64(25) || m["text"] != "🙂" {
		t.Fatalf("filtered %v", filtered)
	}
	// Legacy cursors are absolute even when a role skips intervening messages.
	old := read(`,"role":"assistant","start":1,"max_chars":1`)
	c := old["next"].(object)
	if old["total_messages"] != float64(26) || len(c) != 2 || c["start"] != float64(2) || c["offset"] != float64(1) {
		t.Fatalf("old cursor %v", old)
	}
	follow := read(`,"role":"assistant","start":2,"offset":1,"limit":1`)
	if follow["messages"].([]any)[0].(object)["text"] != "🙂 retry inventories" || follow["next"].(object)["start"] != float64(25) {
		t.Fatalf("old forward %v", follow)
	}
	back := read(`,"role":"assistant","before":25,"max_chars":1`)
	if back["messages"].([]any)[0].(object)["i"] != float64(2) || back["earlier"] != nil || back["next"].(object)["limit"] != float64(1) {
		t.Fatalf("old backward %v", back)
	}
	skim := read(`,"role":"assistant","limit":2,"max_message_chars":1`)
	if len(skim["messages"].([]any)) != 2 || skim["next"] != nil || skim["messages"].([]any)[1].(object)["next_offset"] != float64(1) {
		t.Fatalf("old skim %v", skim)
	}
	for _, tail := range []bool{false, true} {
		skim := read(fmt.Sprintf(`,"slice_begin":0,"slice_end":6,"max_message_chars":2,"tail":%t`, tail))
		if ms := skim["messages"].([]any); len(ms) != 6 || ms[2].(object)["text"] != "🙂🙂" || ms[2].(object)["next_offset"] != float64(2) || skim["next"] != nil || skim["earlier"] != nil {
			t.Fatalf("skim %v", skim)
		}
	}
	summary := read(`,"aggregate":true,"slice_begin":3,"slice_end":4`)
	if summary["failed_actions"] != float64(1) || summary["session_total_usage"] != nil || summary["messages"] != nil {
		t.Fatalf("summary %v", summary)
	}
	whole := read(`,"aggregate":true`)
	usage := whole["session_total_usage"].(object)
	if whole["failed_actions"] != float64(1) || usage["root_usage"] == nil || usage["tree_usage"] == nil || usage["subagent_count"] != float64(1) {
		t.Fatalf("whole-session summary %v", whole)
	}
	search := func(extra string) object {
		return queryHistory(t, "search_history", `{"query":"retry inventory","limit":1`+extra+"}")
	}
	first := search("")
	// Older workers sent zero to request the default search budget.
	defaults := queryAt(t, "search_history", `{"query":"retry inventory","limit":1,"max_chars":0}`, core.RelayHistoryV3Protocol)
	if hit := defaults["sessions"].([]any)[0].(object)["hits"].([]any)[0].(object); hit["text"] != "🙂🙂 retry inventories" {
		t.Fatalf("default excerpt %v", hit)
	}
	if hits := first["sessions"].([]any)[0].(object)["hits"].([]any); len(hits) != 1 || hits[0].(object)["hits_in_session"] != float64(2) {
		t.Fatalf("first page %v", first)
	}
	// A new matching session ahead of the boundary cannot repeat the last result.
	exec("INSERT INTO history_sessions(session_id,source,tool,ended_at_ms,sort_at_ms) VALUES('newest','native','codex',10,10)")
	exec("INSERT INTO history_messages(session_id,item_key,sort_pos,role,text) VALUES('newest','1',1,'user','retry inventory')")
	// Activity on the pending session and a timestamp correction on the
	// returned one must neither skip nor repeat an original result.
	exec("UPDATE history_sessions SET ended_at_ms=5 WHERE session_id='first-session'")
	exec("UPDATE history_sessions SET ended_at_ms=-1 WHERE session_id='second-session'")
	next := search(fmt.Sprintf(`,"cursor":%q`, first["next_cursor"]))
	if rows := next["sessions"].([]any); len(rows) != 1 || rows[0].(object)["session_id"] != "first-session" || next["next_cursor"] != nil {
		t.Fatalf("continuation %v", next)
	}
	exec("DELETE FROM history_sessions WHERE session_id='newest'")
	if oldest := search(`,"order":"oldest"`); oldest["sessions"].([]any)[0].(object)["session_id"] != "first-session" {
		t.Fatalf("oldest session %v", oldest)
	}
	scoped := search(`,"session_ids":["first-session"]`)
	if scoped["next_cursor"] == nil {
		t.Fatalf("scoped %v", scoped)
	}
	const both = `,"session_ids":["first-session","second-session"]`
	before := search(both)
	exec("UPDATE history_sessions SET ended_at_ms=12 WHERE session_id='first-session'")
	exec("INSERT INTO history_messages(session_id,item_key,sort_pos,role,text) VALUES('second-session','new',27,'user','retry inventory')")
	after := search(fmt.Sprintf(both+`,"cursor":%q`, before["next_cursor"]))
	if row := after["sessions"].([]any)[0].(object); row["session_id"] != "second-session" || row["hits"].([]any)[0].(object)["i"] != float64(2) {
		t.Fatalf("scoped continuation after appends %v", after)
	}
	exec("UPDATE history_sessions SET native_id='shared-id'")
	mixed := search(`,"session_ids":["first-session","gone","shared-id","child"]`)
	missing := mixed["unresolved_sessions"].([]any)
	if len(mixed["sessions"].([]any)) != 1 || len(missing) != 3 || missing[0].(object)["status"] != "not_found" ||
		missing[1].(object)["status"] != "ambiguous" || missing[2].(object)["status"] != "child_not_indexed" ||
		missing[2].(object)["child_session_id"] != "child" || missing[2].(object)["parent_session_id"] != "first-session" {
		t.Fatalf("mixed search %v", mixed)
	}
	// Resumed workers still use flat hits and absolute message indices.
	reply := Execute(t.Context(), core.HistoryRequest{Query: core.HistoryQuerySearchSession{
		SessionID: "first-session", Query: "retry", Limit: 1,
	}}, nil, core.RelayProtocolVersion)
	var envelope object
	if err := json.Unmarshal(reply.Value, &envelope); err != nil || envelope["index_state"] != "backfilling" || envelope["data"] == nil {
		t.Fatalf("worker response %s: %v", reply.Value, err)
	}
	legacy := func(start int) object {
		return queryHistory(t, "search_session", fmt.Sprintf(`{"session_id":"first-session","query":"RETR","context":1,"limit":1,"start":%d}`, start))
	}
	page := legacy(0)
	hits := page["hits"].([]any)
	if len(hits) != 3 || page["next_start"] != float64(24) || page["total_messages"] != float64(26) || hits[0].(object)["i"] != float64(1) || hits[1].(object)["matches"].([]any)[0].([]any)[0] != float64(9) {
		t.Fatalf("legacy matches %v", page)
	}
	page = legacy(24)
	if page["next_start"] != nil || page["hits"].([]any)[1].(object)["i"] != float64(25) {
		t.Fatalf("legacy continuation %v", page)
	}
	sessions := queryHistory(t, "search_sessions", `{"query":"retry","limit":1}`)
	if sessions["limit"] != float64(1) || sessions["sessions"].([]any)[0].(object)["id"] == nil {
		t.Fatalf("legacy sessions %v", sessions)
	}
	brief := queryHistory(t, "get_session_brief", `{"session_id":"first-session"}`)
	if !strings.Contains(brief["text"].(string), "item 0") {
		t.Fatalf("legacy brief %v", brief)
	}
	list := queryHistory(t, "query_actions", `{"command":"deep needle"}`)
	a := list["actions"].([]any)[0].(object)
	if a["input"] != nil || a["has_retained_params"] != true || a["action_id"] != "opaque" {
		t.Fatalf("list %v", list)
	}
	detail := queryHistory(t, "query_actions", `{"action_id":"opaque","include_input":true,"output_limit":1}`)
	if detail["detail_available"] != true || detail["input"].(object)["instructions"] != "deep needle" {
		t.Fatalf("detail %v", detail)
	}
	add := func(key string, i, at int) {
		exec(`INSERT INTO history_actions(action_key,session_id,message_id,tool_name,status,started_at_ms)
 SELECT ?,session_id,id,'shell','completed',? FROM history_messages WHERE session_id='first-session' AND item_key=?`, key, at, fmt.Sprint(i))
	}
	add("b", 4, 5)
	add("c", 5, 5)
	pageActions := func(key string, cursor any) any {
		args := `{"limit":1}`
		if cursor != nil {
			args = fmt.Sprintf(`{"limit":1,"cursor":%q}`, cursor)
		}
		page := queryHistory(t, "query_actions", args)
		if page["actions"].([]any)[0].(object)["action_id"] != key {
			t.Fatalf("expected %s, got %v", key, page)
		}
		return page["next_cursor"]
	}
	cursor := pageActions("c", nil)
	add("new", 6, 10)
	cursor = pageActions("b", cursor)
	exec("DELETE FROM history_actions WHERE action_key IN ('c','b','new')")
	add("epoch", 7, 0)
	exec(`INSERT INTO history_actions(action_key,session_id,message_id,tool_name,status)
 SELECT item_key,session_id,id,'shell','completed' FROM history_messages WHERE session_id='first-session' AND item_key IN ('8','9')`)
	cursor = pageActions("opaque", cursor)
	cursor = pageActions("epoch", cursor)
	cursor = pageActions("9", cursor)
	pageActions("8", cursor)
	exec("DELETE FROM history_actions WHERE action_key IN ('epoch','8','9')")
	// A checkout path can be shared by unrelated bundles.
	exec("UPDATE history_sessions SET project='/workspace/same'")
	exec("INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES('second-session','other','2026-01-01')")
	scoped = search(`,"session_ids":["first-session"],"project":"/workspace/same"`)
	if rows := scoped["sessions"].([]any); len(rows) != 1 || rows[0].(object)["session_id"] != "first-session" {
		t.Fatalf("scope %v", scoped)
	}
	scoped = queryHistory(t, "query_actions", `{"session_id":"first-session","project":"/workspace/same"}`)
	if len(scoped["actions"].([]any)) != 1 {
		t.Fatalf("scope %v", scoped)
	}
}

func TestHistoryManagedCheckpointRetainsProjectAndTerminalExit(t *testing.T) {
	db := isolatedHistory(t)
	rec := store.TestSession("managed", "demo")
	repo := t.TempDir()
	root := filepath.Join(repo, ".mj", "clones", rec.ID)
	rec.ManagedWorktree = &core.ManagedWorktree{
		Kind: core.ManagedCheckoutKindClone, SourceProjectDirectory: repo, SourceRepository: repo,
		WorktreeRoot: root, Branch: "feature", Target: core.ManagedWorktreeTargetLocal{},
	}
	if err := store.SaveSessionTo(store.DatabasePath(), &rec); err != nil {
		t.Fatal(err)
	}
	code := uint32(7)
	err := store.SeedHistoryFromCheckpoint(rec.ID, rec.Checkpoint.Sha256, func() (*core.CanonicalSessionSnapshot, error) {
		return &core.CanonicalSessionSnapshot{Transcript: []core.CanonicalTranscriptItem{
			{StableID: "call", Position: 1, Body: core.CanonicalTranscriptBodyTool{
				Call: json.RawMessage(`{"toolCallId":"call","title":"shell","status":"completed"}`), TerminalRefs: []string{"term"},
			}},
			{StableID: "terminal:term", Position: 2, Body: core.CanonicalTranscriptBodyTerminalOutput{
				Record: core.CanonicalTerminalOutput{TerminalID: "term", ExitCode: &code},
			}},
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var project string
	var failed bool
	var exit int
	if err := db.QueryRow("SELECT project,is_error,exit_code FROM history_sessions JOIN history_actions USING(session_id)").Scan(&project, &failed, &exit); err != nil {
		t.Fatal(err)
	}
	if !core.PathEqual(project, root) || !failed || exit != 7 {
		t.Fatalf("checkpoint project=%q failed=%v exit=%v", project, failed, exit)
	}
}

func TestHistoryLegacyArchiveImport(t *testing.T) {
	db := isolatedHistory(t)
	path, err := core.SessionIndexDBPath()
	if err != nil {
		t.Fatal(err)
	}
	old, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`CREATE TABLE archive(session_id,path,tool,project,title,started,ended,archived_at,transcript,kind);CREATE TABLE tags(session_id,tag);INSERT INTO tags VALUES('root','mj-profile:fixture')`)
	if err != nil {
		t.Fatal(err)
	}
	root := core.CurrentDataLayout().SessionsDir()
	transcript := `[["user","hello"],["tool","→ mj-memory.search_history(privatequery) ⇒ error — privateerror","privateraw"],["tool","→ mcp__mj-util__web_fetch(privateurl) ⇒ ok"],["tool","→ search_history(privatebare) ⇒ ok"],["tool","→ web_fetch(privateurl) ⇒ error — privatefailure"],["tool","→ send_message(privateagent) ⇒ ok"],["tool","→ request_review(privatereview) ⇒ ok"],["tool","→ other(Run mcp_mj-agents_fetch) ⇒ error · 6 lines — privatefetch"],["tool","→ shell(publiccmd) ⇒ ok"],["tool","→ other(mcp  mj-memory  read session privateid) ⇒ error — privateerror"],["tool","→ other(mcp mj-util web fetch privateurl) ⇒ ok"]` + strings.Repeat(`,["assistant","quokka"]`, 491) + `]`
	if _, err := db.Exec("INSERT INTO session_contexts(session_id,bundle_id,created_at) VALUES ('moved','demo','2026-01-01')"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"root", "child", "foreign", "moved"} {
		dir, kind := root, "main"
		if id == "child" {
			kind = "subagent"
		}
		if id == "foreign" || id == "moved" {
			dir = t.TempDir()
		}
		_, err = old.Exec(`INSERT INTO archive VALUES(?,?,'mjolnir','project','title',NULL,NULL,datetime('now'),?,?)`, id, filepath.Join(dir, id), transcript, kind)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []struct{ id, at, raw string }{
		{"bad-date", "not-a-time", transcript},
		{"bad-tail", "2020-01-01T00:00:00Z", strings.TrimSuffix(transcript, "]") + `,["user"]]`},
	} {
		if _, err := old.Exec(`INSERT INTO archive VALUES(?,?,'mjolnir','project','title',NULL,NULL,?,?,'main')`, bad.id, filepath.Join(root, bad.id), bad.at, bad.raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := store.ImportLegacyHistory(t.Context(), nativeparser.ResolveWikiNative); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	var profile string
	if err := db.QueryRow("SELECT count(*),max(profile) FROM history_sessions JOIN history_messages USING(session_id)").Scan(&count, &profile); err != nil {
		t.Fatal(err)
	}
	if count != 1004 || profile != "fixture" {
		t.Fatalf("count=%d profile=%s", count, profile)
	}
	if err := db.QueryRow("SELECT count(*) FROM history_messages_fts WHERE history_messages_fts MATCH 'private*'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("protected legacy payloads indexed = %d: %v", count, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM history_messages_fts WHERE history_messages_fts MATCH 'publiccmd'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("ordinary legacy summaries indexed = %d: %v", count, err)
	}
	var moved int
	if err := db.QueryRow("SELECT count(*) FROM history_messages WHERE session_id='moved'").Scan(&moved); err != nil || moved != 502 {
		t.Fatalf("moved archive %d: %v", moved, err)
	}

}

type unreadableRoot struct{ nativeparser.Adapter }

func (unreadableRoot) Discover() nativeparser.Discovered {
	return nativeparser.Discovered{HadError: true}
}

func TestHistoryNativePollKeepsCompactActionsAndHonorsOwnership(t *testing.T) {
	db := isolatedHistory(t)
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "05", "06")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "mjimport", "nativeparser", "testdata", "codex", "rollout-2026-05-06T12-00-00-text-results.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-05-06T12-00-00-019eb9b2-1466-7e93-8b85-5b596295e96b.jsonl")
	raw = append(raw, []byte(`
{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent","call_id":"call-spawn","arguments":"{\"instructions\":\"the entire brief\",\"token\":\"never-save\"}"}}
`)...)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	// The definitive header ID differs from the rollout filename. Codex
	// also has a shorter copy and a database-only thread.
	other, err := store.OpenConnection(filepath.Join(home, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Exec(`CREATE TABLE thread_items(thread_id, rollout_ordinal, created_at_ms, completed_at_ms, item_json);
 INSERT INTO thread_items VALUES ('synthetic-text-results',0,1,1,'{"type":"agentMessage","text":"obsolete"}'),
 ('database-only',0,1,1,'{"type":"agentMessage","text":"fallback"}')`); err != nil {
		t.Fatal(err)
	}
	adapters := []nativeparser.Adapter{nativeparser.CodexInHome(home), nativeparser.CodexArchivedIn(home), nativeparser.CodexHistoryInHome(home)}
	incomplete := func(source string) {
		t.Helper()
		if err := pollAdapters(t.Context(), adapters); err == nil || !strings.Contains(err.Error(), source) {
			t.Fatalf("expected refresh failure for %q, got %v", source, err)
		}
	}
	run := func() {
		t.Helper()
		if err := pollAdapters(t.Context(), adapters); err != nil {
			t.Fatal(err)
		}
	}
	run()
	var fallback string
	if err := db.QueryRow("SELECT text FROM history_messages WHERE text IN ('fallback','obsolete') ORDER BY text DESC").Scan(&fallback); err != nil || fallback != "fallback" {
		t.Fatalf("SQLite source %q: %v", fallback, err)
	}
	// The rollout dates the session but omits the tool timestamp.
	page := queryHistory(t, "query_actions", `{"tool":"spawn_agent","since":"2026-05-06"}`)
	if rows := page["actions"].([]any); len(rows) != 1 || rows[0].(object)["started_at_ms"] != nil {
		t.Fatalf("undated native action %v", page)
	}
	var id, key, params string
	if err := db.QueryRow("SELECT session_id,action_key,params_json FROM history_actions WHERE tool_name='spawn_agent'").Scan(&id, &key, &params); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(id, ":") || strings.Contains(params, "never-save") || !strings.Contains(params, "entire brief") {
		t.Fatalf("id %q params %s", id, params)
	}
	run()
	var count int
	if err := db.QueryRow("SELECT count(*) FROM history_actions WHERE action_key=? OR command_preview LIKE '%cargo test%'", key).Scan(&count); err != nil || count != 2 {
		t.Fatalf("native search count %d: %v", count, err)
	}
	// A partial last line is a failed refresh, not evidence that the
	// previous action vanished. Losing the root is not a successful scan.
	if err := os.WriteFile(path, raw[:len(raw)-4], 0600); err != nil {
		t.Fatal(err)
	}
	incomplete(path)
	root := filepath.Join(home, "sessions")
	if err := os.Rename(root, root+"-offline"); err != nil {
		t.Fatal(err)
	}
	incomplete(root)
	if err := db.QueryRow("SELECT count(*) FROM history_sessions JOIN history_actions USING(session_id) WHERE action_key=? AND archived_at_ms IS NULL", key).Scan(&count); err != nil || count != 1 {
		t.Fatalf("lost last complete action %d: %v", count, err)
	}
	if err := os.Rename(root+"-offline", root); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(home, "archived_sessions")
	if err := os.MkdirAll(archive, 0700); err != nil {
		t.Fatal(err)
	}
	path2 := filepath.Join(archive, filepath.Base(path))
	if err := os.Rename(path, path2); err != nil {
		t.Fatal(err)
	}
	adapters[1] = unreadableRoot{adapters[1]}
	incomplete(archive)
	if err := db.QueryRow("SELECT count(*) FROM history_sessions JOIN history_actions USING(session_id) WHERE action_key=? AND archived_at_ms IS NULL", key).Scan(&count); err != nil || count != 1 {
		t.Fatalf("lost action on incomplete archive scan: %d %v", count, err)
	}
	adapters[1] = nativeparser.CodexArchivedIn(home)
	incomplete(path2)
	if err := db.QueryRow("SELECT count(*) FROM history_sessions JOIN history_actions USING(session_id) WHERE action_key=? AND archived_at_ms IS NULL", key).Scan(&count); err != nil || count != 1 {
		t.Fatalf("lost action during interrupted move: %d %v", count, err)
	}
	// A torn header loses even the ID. Neither the filename suffix
	// nor the older SQLite thread can replace the known rollout.
	for _, damaged := range [][]byte{raw[:12], nil} {
		if err := os.WriteFile(path2, damaged, 0600); err != nil {
			t.Fatal(err)
		}
		incomplete(path2)
		if err := db.QueryRow("SELECT count(*) FROM history_sessions JOIN history_actions USING(session_id) WHERE action_key=? AND archived_at_ms IS NULL", key).Scan(&count); err != nil || count != 1 {
			t.Fatalf("lost live action on unreadable move: %d %v", count, err)
		}
	}
	// Another call now occupies the same position in the complete file.
	updated := strings.NewReplacer("call-spawn", "call-replacement", "the entire brief", "replacement brief").Replace(string(raw))
	if err := os.WriteFile(path2, []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	run()
	if err := db.QueryRow("SELECT count(*) FROM history_actions WHERE action_key=?", key).Scan(&count); err != nil || count != 0 {
		t.Fatalf("reused action ID after replacement: %d %v", count, err)
	}
	if err := db.QueryRow("SELECT params_json FROM history_sessions JOIN history_actions USING(session_id) WHERE tool_name='spawn_agent' AND source_key=? AND archived_at_ms IS NULL", path2).Scan(&params); err != nil || !strings.Contains(params, "replacement brief") {
		t.Fatalf("lost action after completed move: %s %v", params, err)
	}
	// An individual disappearance in a complete inventory releases the
	// thread to SQLite. A returning rollout classified as a child must
	// also hide the copy previously read from the other source.
	if err := os.Rename(path2, filepath.Join(home, "moved")); err != nil {
		t.Fatal(err)
	}
	run()
	if err := db.QueryRow("SELECT count(*) FROM history_messages WHERE text='obsolete'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("missing fallback: %d %v", count, err)
	}
	// A definitive child header excludes the thread even while Codex is
	// appending a partial record. Parsing that tail would fail the scan.
	header, _, _ := strings.Cut(string(raw), "\n")
	for _, marker := range []string{`"source":{"subagent":{}}`, `"thread_source":"subagent"`} {
		child := strings.Replace(header, `"payload": {`, `"payload": {`+marker+",", 1)
		if err := os.WriteFile(path, []byte(child+"\n"+`{"type":`), 0600); err != nil {
			t.Fatal(err)
		}
		run()
		if err := db.QueryRow("SELECT count(*) FROM history_sessions WHERE native_id='synthetic-text-results'").Scan(&count); err != nil || count != 0 {
			t.Fatalf("reclassified child count %d: %v", count, err)
		}
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	run()
	// Reuse the filename for a different thread without a fallback.
	if _, err := other.Exec("DELETE FROM thread_items WHERE thread_id='synthetic-text-results'"); err != nil {
		t.Fatal(err)
	}
	replaced := strings.Replace(string(raw), "synthetic-text-results", "new-native-id", 1)
	if err := os.WriteFile(path, []byte(replaced), 0600); err != nil {
		t.Fatal(err)
	}
	run()
	run()
	if err := db.QueryRow("SELECT count(*) FROM history_sessions WHERE source_key=? AND archived_at_ms IS NULL", path).Scan(&count); err != nil || count != 1 {
		t.Fatalf("reused path live rows %d: %v", count, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM history_sessions WHERE native_id='new-native-id' AND archived_at_ms IS NULL").Scan(&count); err != nil || count != 1 {
		t.Fatalf("new header count %d: %v", count, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM history_sessions WHERE native_id='synthetic-text-results' AND archived_at_ms IS NOT NULL").Scan(&count); err != nil || count != 1 {
		t.Fatalf("old thread still live: %d %v", count, err)
	}
	if _, err := db.Exec("INSERT INTO history_native_ownership SELECT harness,native_id,'child' FROM history_sessions"); err != nil {
		t.Fatal(err)
	}
	run()
	if err := db.QueryRow("SELECT count(*) FROM history_actions JOIN history_sessions USING(session_id) WHERE archived_at_ms IS NULL").Scan(&count); err != nil || count != 0 {
		t.Fatalf("owned child action count %d: %v", count, err)
	}
}

func TestHistoryResumeOrderAndNativeID(t *testing.T) {
	isolatedHistory(t)
	texts := []string{"needle needle needle", "needle in a large haystack"}
	for i, text := range texts {
		end := int64(i + 1)
		id := fmt.Sprintf("row-%d", i)
		row := store.HistorySource{ID: id, Harness: "codex", Native: fmt.Sprintf("Custom-Thread-%d", i), Tool: "codex", End: &end, Messages: []store.HistoryMessage{{Key: "a", Position: 1, Role: "user", Text: text}}}
		if i == 0 {
			row.ID += "-older"
			row.Native += "-older"
		}
		row.Messages = append(row.Messages, store.HistoryMessage{Key: "b", Position: 2, Role: "assistant", Text: "a weaker match for needle at the end of the transcript"})
		if i == 1 {
			row.Title, row.Project = "quoted", "elsewhere"
			row.Messages = append(row.Messages, store.HistoryMessage{Key: "c", Position: 3, Role: "user", Text: "see row-0-older and Custom-Thread-0-older"})
		}
		if err := store.UpsertPolledNativeSession(t.Context(), &row); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		query            string
		userOnly, recent bool
		want, snippet    string
	}{
		{"needle", false, false, "row-0-older", texts[0]},
		{"needle", false, true, "row-1", texts[1]},
		{"row-0", false, false, "row-0-older", ""},
		{"row-0", false, true, "row-0-older", ""},
		{"CUSTOM-thread-0", false, false, "row-0-older", ""},
		{"CUSTOM-thread-0", false, true, "row-0-older", ""},
		{"row-0-older", false, false, "row-0-older", ""},
		{"row-0-older", false, true, "row-0-older", ""},
		{"custom-thread-0-older", false, false, "row-0-older", ""},
		{"custom-thread-0-older", false, true, "row-0-older", ""},
		{"row-0-older", true, false, "row-1", "see row-0-older and Custom-Thread-0-older"},
		{"custom-thread-0-older", true, true, "row-1", "see row-0-older and Custom-Thread-0-older"},
		{"quoted", true, false, "", ""},
		{"elsewhere", true, true, "", ""},
		{"row-1", true, false, "", ""},
		{"weaker", true, true, "", ""},
	} {
		rows, err := QueryRows(t.Context(), c.query, 1, nil, nil, nil, false, c.userOnly, c.recent, "", NativeScope{})
		if err == nil && c.want == "" && len(rows) == 0 {
			continue
		}
		if err != nil || len(rows) != 1 || rows[0].ID != c.want {
			t.Fatalf("%+v: rows=%+v error=%v", c, rows, err)
		}
		var got string
		if rows[0].Snippet != nil {
			got = *rows[0].Snippet
		}
		if got != c.snippet {
			t.Fatalf("snippet for %s = %q, want %q", c.want, got, c.snippet)
		}
	}
}

// A shared store supersedes its legacy files. Tests use a real history
// database so a single failing write cannot mask the other source.
type historySharedReader struct {
	nativeparser.AdapterDefaults
	root, name, key string
	parsed          int
}

func (r *historySharedReader) Name() string         { return r.name }
func (r *historySharedReader) Root() (string, bool) { return r.root, true }
func (r *historySharedReader) Store() *nativeparser.Store {
	return &nativeparser.Store{Keys: []nativeparser.StoreKey{{Key: r.key, Token: 1}}}
}
func (r *historySharedReader) NativeID(key string) (string, bool) { return key, true }
func (r *historySharedReader) Discover() nativeparser.Discovered {
	panic("legacy files consulted despite shared store")
}
func (r *historySharedReader) Parse(string) (*nativeparser.Session, error) {
	panic("legacy file parsed despite shared store")
}
func (r *historySharedReader) ParseKey(key string) (*nativeparser.Session, error) {
	r.parsed++
	return &nativeparser.Session{Messages: []nativeparser.Message{{Role: nativeparser.RoleUser, Text: key}}}, nil
}

func TestHistoryPollSkipsOwnedSourcesAndIsolatesWriteFailures(t *testing.T) {
	db := isolatedHistory(t)
	_, err := db.Exec(`INSERT INTO history_native_ownership VALUES('muse','managed','parent');
        CREATE TRIGGER bad_source BEFORE INSERT ON history_sessions WHEN new.native_id='broken'
        BEGIN SELECT RAISE(FAIL,'failed source'); END;`)
	if err != nil {
		t.Fatal(err)
	}
	owned := &historySharedReader{root: t.TempDir(), name: "muse", key: "managed"}
	broken := &historySharedReader{root: t.TempDir(), name: "dsh", key: "broken"}
	good := &historySharedReader{root: t.TempDir(), name: "opencode", key: "external"}
	err = pollAdapters(t.Context(), []nativeparser.Adapter{owned, broken, good})
	if err == nil || !strings.Contains(err.Error(), "failed source") || owned.parsed != 0 || broken.parsed != 1 || good.parsed != 1 {
		t.Fatalf("parses = %d,%d,%d, errors = %v", owned.parsed, broken.parsed, good.parsed, err)
	}
	var text string
	if err := db.QueryRow("SELECT text FROM history_messages").Scan(&text); err != nil || text != "external" {
		t.Fatalf("history = %q: %v", text, err)
	}
}

func TestHistoryDetailLimitsRedactedJSON(t *testing.T) {
	raw := json.RawMessage(`{"password":"test-credential","script":"🙂` + strings.Repeat("z", 1<<20) + `"}`)
	prefix := `{"password":"[redacted:credential]","script":"`
	action := object{}
	if err := addInput(action, raw, uint64(len(prefix)+2)); err != nil {
		t.Fatal(err)
	}
	if action["input_truncated"] != true || action["input"] != prefix {
		t.Fatal("expected redacted preview ending before split rune")
	}
	action = object{}
	if err := addInput(action, json.RawMessage(`{"n":9007199254740993}`), 100); err != nil {
		t.Fatal(err)
	}
	if string(action["input"].(json.RawMessage)) != `{"n":9007199254740993}` || action["input_truncated"] != nil {
		t.Fatal("lost JSON precision")
	}
}

func TestHistoryBridgeIdentitySurvivesPartialWrite(t *testing.T) {
	db := isolatedHistory(t)
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "bridge.json")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	poll := func() error { return pollAdapters(t.Context(), []nativeparser.Adapter{nativeparser.DshInHome(home)}) }
	write(file, `{"messages":[{"role":"user","content":"preserve this"}],"id":"embedded"}`)
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	write(file, `{"messages":[{`)
	write(filepath.Join(root, "other.json"), `{"id":"healthy","messages":[{"role":"user","content":"new message"}]}`)
	damaged, err := nativeparser.CanonicalizeAsRecorded(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := poll(); err == nil || !strings.Contains(err.Error(), damaged) {
		t.Fatalf("damaged file: %v", err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM history_sessions WHERE archived_at_ms IS NULL AND native_id IN ('embedded','healthy')").Scan(&n); err != nil || n != 2 {
		t.Fatalf("live sessions: %d %v", n, err)
	}
	write(file, `{"messages":[{"role":"user","content":"repaired"}],"id":"embedded"}`)
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM history_messages WHERE text='repaired'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("recovered: %d %v", n, err)
	}
}

// Replace the file after the cheap ownership check but before the parser
// opens it, as a harness can do when exporting another thread to that path.
type replacingBridge struct {
	*nativeparser.Dsh
	replace func()
}

func (a *replacingBridge) NativeIDDefinitive(path string) (string, bool, bool) {
	id, ok, definitive := a.Dsh.NativeIDDefinitive(path)
	a.replace()
	return id, ok, definitive
}

func TestHistoryDoesNotWriteReplacementUnderDiscoveredIdentity(t *testing.T) {
	db := isolatedHistory(t)
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "fixed.json")
	write := func(id string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}],"id":%q}`, id, id)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("main")
	if _, err := db.Exec("INSERT INTO history_native_ownership VALUES('dsh','owned-child','parent')"); err != nil {
		t.Fatal(err)
	}
	a := &replacingBridge{nativeparser.DshInHome(home), func() { write("owned-child") }}
	if err := pollAdapters(t.Context(), []nativeparser.Adapter{a}); err == nil {
		t.Fatal("accepted changed identity")
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM history_messages").Scan(&count); err != nil || count != 0 {
		t.Fatalf("stored %d messages: %v", count, err)
	}
}

func TestNativeHistoryAppendAndInterruptedReplacement(t *testing.T) {
	db := isolatedHistory(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	s := store.HistorySource{ID: store.NativeHistoryID("codex", "append"), Native: "append", Tool: "codex", Harness: "codex", Token: "first"}
	for i := 0; i < 65; i++ {
		s.Messages = append(s.Messages, store.HistoryMessage{Key: fmt.Sprint(i), Position: uint64(i + 1), Role: "tool", Text: "tool", Action: &store.HistoryAction{Name: "spawn_agent", Status: "completed", Params: json.RawMessage(`{"instructions":"do the work"}`)}})
	}
	// SQLite must preserve JSON scalars and distinguish absent parameters
	// from explicit null when the action reader consumes the stored value.
	s.Messages[0].Action.Params = json.RawMessage(`"brief"`)
	s.Messages[1].Action.Params = json.RawMessage(`true`)
	s.Messages[2].Action.Params = nil
	s.Messages[3].Action.Params = json.RawMessage(`null`)
	refresh := func() error { return store.UpsertPolledNativeSession(t.Context(), &s) }
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	for i, want := range []any{"brief", true, nil, nil} {
		var key string
		if err := db.QueryRow("SELECT action_key FROM history_actions a JOIN history_messages m ON m.id=a.message_id WHERE m.sort_pos=?", i+1).Scan(&key); err != nil {
			t.Fatal(err)
		}
		detail := queryHistory(t, "query_actions", fmt.Sprintf(`{"action_id":%q,"include_input":true}`, key))
		if got, ok := detail["input"]; ok != (i != 2) || got != want {
			t.Fatalf("position %d: %v", i+1, detail)
		}
	}
	exec(`CREATE TRIGGER keep_messages BEFORE UPDATE ON history_messages BEGIN SELECT RAISE(ABORT,'rewrote message'); END;
 CREATE TRIGGER keep_actions BEFORE DELETE ON history_actions BEGIN SELECT RAISE(ABORT,'deleted action'); END`)
	s.Messages = append(s.Messages, store.HistoryMessage{Key: "65", Position: 66, Role: "user", Text: "continue"})
	s.Token = "second"
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	exec(`DROP TRIGGER keep_messages; DROP TRIGGER keep_actions;
 CREATE TRIGGER interrupt BEFORE INSERT ON history_actions WHEN new.is_error=1
 BEGIN SELECT RAISE(ABORT,'interrupted replacement'); END`)
	s.Messages = s.Messages[:65]
	for i := range s.Messages {
		s.Messages[i].Action.Status = "failed"
	}
	s.Token = "replacement"
	if err := refresh(); err == nil || !strings.Contains(err.Error(), "interrupted replacement") {
		t.Fatalf("replacement: %v", err)
	}
	if err := store.ReconcileNativeSources(t.Context(), []string{s.ID}, nil); err != nil {
		t.Fatal(err)
	}
	var count int
	var token string
	if err := db.QueryRow("SELECT change_token,(SELECT count(*) FROM history_messages) FROM history_sessions WHERE archived_at_ms IS NOT NULL").Scan(&token, &count); err != nil || token != "second" || count != 66 {
		t.Fatalf("archived token %q, messages %d: %v", token, count, err)
	}
	if result := queryHistory(t, "query_actions", `{"summary_only":true}`); result["total"] != float64(65) || result["failed"] != float64(0) {
		t.Fatalf("mixed snapshots: %v", result)
	}
	exec("DROP TRIGGER interrupt")
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	if result := queryHistory(t, "query_actions", `{"summary_only":true}`); result["failed"] != float64(65) {
		t.Fatalf("replacement lost: %v", result)
	}
	if err := db.QueryRow("SELECT count(*) FROM history_messages").Scan(&count); err != nil || count != 65 {
		t.Fatalf("replacement retained tail: %d %v", count, err)
	}
}

func TestNativePollingSanitizesEscapesBeforeRedactingAndBounding(t *testing.T) {
	db := isolatedHistory(t)
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "07", "01")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	secret := "ghp_1234567890abcdef1234567890abcdef"
	splitSecret := secret[:10] + "\x1b[31m" + secret[10:] + "\x1b[0m"
	line := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	writeRollout := func(id, prompt string, extra []any) {
		t.Helper()
		var buf strings.Builder
		buf.WriteString(line(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": "/work"}}))
		buf.WriteString(line(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": prompt}}))
		for _, ev := range extra {
			buf.WriteString(line(ev))
		}
		path := filepath.Join(dir, "rollout-2026-07-01T00-00-00-"+id+".jsonl")
		if err := os.WriteFile(path, []byte(buf.String()), 0600); err != nil {
			t.Fatal(err)
		}
	}

	writeRollout("11111111-2222-3333-4444-555555555555", "fix "+splitSecret+"\x1b]0;hiddentitle\x07", nil)
	cmdArgs, err := json.Marshal(map[string]any{"cmd": "echo " + strings.Repeat("x", 240) + " " + splitSecret})
	if err != nil {
		t.Fatal(err)
	}
	pathArgs, err := json.Marshal(map[string]any{"path": "/tmp/" + strings.Repeat("y", 240) + "/" + splitSecret})
	if err != nil {
		t.Fatal(err)
	}
	writeRollout("11111111-2222-3333-4444-666666666666", strings.Repeat("T", 65)+" "+splitSecret+"\x1b]0;hiddentitle\x07", []any{
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "exec_command", "call_id": "c-cmd", "arguments": string(cmdArgs)}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call_output", "call_id": "c-cmd", "output": "ok"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call", "name": "read_file", "call_id": "c-path", "arguments": string(pathArgs)}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "function_call_output", "call_id": "c-path", "output": "ok"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call", "name": "exec", "call_id": "c-err", "input": "throw 1"}},
		map[string]any{"type": "response_item", "payload": map[string]any{"type": "custom_tool_call_output", "call_id": "c-err", "output": []any{
			map[string]any{"text": "Script failed\nOutput:\n"},
			map[string]any{"text": "Script error:\n" + strings.Repeat("z", 105) + " " + splitSecret + "\x1b]0;hiddentool\x07"},
		}}},
	})
	if err := pollAdapters(t.Context(), []nativeparser.Adapter{nativeparser.CodexInHome(home)}); err != nil {
		t.Fatal(err)
	}

	assertClean := func(label, got string) {
		t.Helper()
		for _, forbidden := range []string{secret[:10], "[31m", "hiddentitle", "hiddentool", "\x1b"} {
			if strings.Contains(got, forbidden) {
				t.Errorf("%s leaked %q in %q", label, forbidden, got)
			}
		}
	}
	rows, err := db.Query("SELECT session_id, title FROM history_sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	titles := 0
	for rows.Next() {
		var id, title string
		if err := rows.Scan(&id, &title); err != nil {
			t.Fatal(err)
		}
		titles++
		assertClean("title:"+id, title)
	}
	if titles != 2 {
		t.Fatalf("indexed %d sessions, want 2", titles)
	}

	mrows, err := db.Query("SELECT item_key, text FROM history_messages")
	if err != nil {
		t.Fatal(err)
	}
	defer mrows.Close()
	for mrows.Next() {
		var key, text string
		if err := mrows.Scan(&key, &text); err != nil {
			t.Fatal(err)
		}
		assertClean("message:"+key, text)
	}

	arows, err := db.Query("SELECT tool_name, command_preview, error_snippet FROM history_actions")
	if err != nil {
		t.Fatal(err)
	}
	defer arows.Close()
	actions := 0
	for arows.Next() {
		var name, preview, snippet string
		if err := arows.Scan(&name, &preview, &snippet); err != nil {
			t.Fatal(err)
		}
		actions++
		assertClean("preview:"+name, preview)
		assertClean("snippet:"+name, snippet)
		if name == "exec_command" && preview != "echo [redacted:credential]" {
			t.Errorf("exec_command preview = %q, want %q", preview, "echo [redacted:credential]")
		}
		if name == "exec" && snippet == "" {
			t.Errorf("exec error_snippet unexpectedly empty")
		}
	}
	if actions != 3 {
		t.Fatalf("indexed %d actions, want 3", actions)
	}
}

func waitForHistory(ctx context.Context, w WikiIndexer, native bool) error {
	s := w.RequestSync(native).WikiSyncStatus
	target := *s.Target
	for s.Finished < target {
		var err error
		s, err = w.WatchAfter(ctx, s.Epoch, s.Version, func(time.Duration) {})
		if err != nil {
			return err
		}
	}
	if failed, ok := s.Outcome.(client.WikiSyncOutcomeFailed); ok {
		return errors.New(failed.Reason)
	}
	if s.Successful != s.Finished {
		return fmt.Errorf("missing history result: %+v", s)
	}
	return nil
}

// A web request can start and finish a second pass before a CLI caller
// receives the first result. Both callers on the first pass need its error.
func TestNativeScanWaitersKeepTheirOwnOutcome(t *testing.T) {
	w := SpawnWikiIndexer()
	first, joined := w.RequestSync(true), w.RequestSync(true)
	runHistoryPass(t.Context(), w.native, "native", func(context.Context) error { return errors.New("damaged") })
	next := w.RequestSync(true)
	runHistoryPass(t.Context(), w.native, "native", func(context.Context) error { return nil })
	for _, request := range []SyncRequest{first, joined} {
		got, err := request.WaitNative(t.Context())
		if err != nil || got.Finished != *first.Target || got.Outcome != (client.WikiSyncOutcomeFailed{Reason: "damaged"}) {
			t.Fatalf("lost original result: %+v, %v", got, err)
		}
	}
	if got, err := next.WaitNative(t.Context()); err != nil || got.Successful != *next.Target || got.Successful <= *first.Target {
		t.Fatalf("retry: %+v, %v", got, err)
	}
}

func TestNativeScanOnlyOpensSharedOpenCodeStoreForEnabledProfiles(t *testing.T) {
	isolatedHistory(t)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("OPENCODE_DB", "")
	dir := filepath.Join(data, "opencode")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "opencode.db"), []byte("broken store"), 0600); err != nil {
		t.Fatal(err)
	}
	config := core.DefaultConfig()
	if err := pollAdapters(t.Context(), nativeAdapters(&config)); err != nil {
		t.Fatalf("unconfigured store was scanned: %v", err)
	}
	for _, name := range []string{"one", "two"} {
		config.Profiles[name] = core.NewHarnessProfile(core.HarnessKindOpenCode, t.TempDir())
	}
	if err := pollAdapters(t.Context(), nativeAdapters(&config)); err == nil || strings.Count(err.Error(), "opencode:") != 1 {
		t.Fatalf("expected one failed inventory of the shared store, got %v", err)
	}
}

func TestNativeHistoryRequiresExplicitSync(t *testing.T) {
	db := isolatedHistory(t)
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("OPENCODE_DB", "")
	home := t.TempDir()
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "sessions", "2026", "05", "06")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "mjimport", "nativeparser", "testdata", "codex", "rollout-2026-05-06T12-00-00-text-results.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-05-06T12-00-00-019eb9b2-1466-7e93-8b85-5b596295e96b.jsonl")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	w := SpawnWikiIndexer()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.RunWarm(ctx) }()
	defer func() { cancel(); <-done }()
	if err := waitForHistory(ctx, w, false); err != nil {
		t.Fatal(err)
	}
	check := func(want int) {
		t.Helper()
		var n int
		if err := db.QueryRow("SELECT count(*) FROM history_sessions WHERE source='native'").Scan(&n); err != nil || n != want {
			t.Fatalf("indexed %d native sessions, want %d: %v", n, want, err)
		}
	}
	check(0)
	if err := waitForHistory(ctx, w, false); err != nil {
		t.Fatal(err)
	}
	check(0)
	if err := waitForHistory(ctx, w, true); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := os.WriteFile(path, []byte("incomplete"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := waitForHistory(ctx, w, false); err != nil {
		t.Fatalf("ordinary sync reread native files: %v", err)
	}
	if err := waitForHistory(ctx, w, true); err == nil {
		t.Fatal("explicit sync missed damaged transcript")
	}
	failed := w.native.Borrow()
	if err := waitForHistory(ctx, w, false); err != nil {
		t.Fatal(err)
	}
	if after := w.native.Borrow(); after.Version != failed.Version || after.Successful >= failed.Finished {
		t.Fatalf("ordinary search masked failed scan: %+v -> %+v", failed, after)
	}
	// A failed startup can recover on explicit retry, independently of
	// the still unreadable native transcript.
	cancel()
	<-done
	if _, err := db.Exec("DELETE FROM history_meta WHERE key='legacy_complete'"); err != nil {
		t.Fatal(err)
	}
	archive, err := core.SessionIndexDBPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("broken archive"), 0600); err != nil {
		t.Fatal(err)
	}
	retry := SpawnWikiIndexer()
	retryCtx, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { defer close(stopped); retry.RunWarm(retryCtx) }()
	defer func() { stop(); <-stopped }()
	archiveErr := waitForHistory(retryCtx, retry, false)
	if archiveErr == nil {
		t.Fatal("missed unreadable archive")
	}
	checkArchiveFailure := func() {
		t.Helper()
		if status := retry.Status(); status.State != client.WikiIndexStateIndexing || status.Error != archiveErr.Error() {
			t.Fatalf("search lost archive failure: %+v, want %v", status, archiveErr)
		}
		if err := waitForHistory(retryCtx, retry, false); err == nil || err.Error() != archiveErr.Error() {
			t.Fatalf("archive watch returned %v, want %v", err, archiveErr)
		}
	}
	checkArchiveFailure()
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := waitForHistory(retryCtx, retry, true); err != nil {
		t.Fatalf("archive failure masked native success: %v", err)
	}
	checkArchiveFailure()
	if err := os.WriteFile(path, []byte("incomplete"), 0600); err != nil {
		t.Fatal(err)
	}
	nativeErr := waitForHistory(retryCtx, retry, true)
	if nativeErr == nil || strings.Contains(nativeErr.Error(), archiveErr.Error()) {
		t.Fatalf("expected only the native error, got %v", nativeErr)
	}
	checkArchiveFailure()
	if err := os.Rename(archive, archive+".old"); err != nil {
		t.Fatal(err)
	}
	if err := waitForHistory(retryCtx, retry, true); err == nil || err.Error() != nativeErr.Error() {
		t.Fatalf("native error changed after archive recovery: %v, want %v", err, nativeErr)
	}
	if err := waitForHistory(retryCtx, retry, false); err != nil {
		t.Fatalf("native failure masked archive recovery: %v", err)
	}
	if status := retry.Status(); status.State != client.WikiIndexStateReady || status.Error != "" {
		t.Fatalf("stale failure after recovery: %+v", status)
	}
}
