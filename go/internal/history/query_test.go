package history

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport/nativeparser"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func isolatedHistory(t *testing.T) *store.Connection {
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
	q, err := core.DecodeHistoryQuery([]byte(fmt.Sprintf(`{"tool":%q,"arguments":%s}`, tool, args)))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Query(t.Context(), core.DefaultHistoryReadSlice(q), nil, store.UsagePricingContext{})
	if err != nil {
		t.Fatal(err)
	}
	var result object
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	return result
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
		exec("INSERT INTO history_sessions(session_id,source,tool,title,ended_at_ms,archived_at_ms) VALUES(?,'mjolnir','mjolnir','sample',?,10)", id, n)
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
	exec(`INSERT INTO history_actions(action_key,session_id,message_id,tool_name,status,is_error,duration_ms,started_at_ms,params_json)
 SELECT 'opaque',session_id,id,'spawn_worker','failed',1,10,1,'{"instructions":"deep needle"}' FROM history_messages WHERE session_id='first-session' AND item_key='3'`)
	read := func(args string) object {
		return queryHistory(t, "read_session", `{"session_id":"first-session"`+args+"}")
	}
	if got := len(read("")["messages"].([]any)); got != 20 {
		t.Fatalf("default read returned %d", got)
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
	summary := read(`,"aggregate":true,"slice_begin":3,"slice_end":4`)
	if summary["failed_actions"] != float64(1) || summary["usage"] != nil || summary["messages"] != nil {
		t.Fatalf("summary %v", summary)
	}
	if read(`,"aggregate":true`)["failed_actions"] != float64(1) {
		t.Fatal("whole-session summary")
	}
	search := func(extra string) object {
		return queryHistory(t, "search_history", `{"query":"retry inventory","limit":1`+extra+"}")
	}
	first := search("")
	if len(first["sessions"].([]any)[0].(object)["hits"].([]any)) != 2 {
		t.Fatalf("first page %v", first)
	}
	next := search(fmt.Sprintf(`,"cursor":%q`, first["next_cursor"]))
	if next["sessions"].([]any)[0].(object)["session_id"] != "first-session" {
		t.Fatalf("continuation %v", next)
	}
	scoped := search(`,"session_ids":["first-session"]`)
	if scoped["next_cursor"] == nil {
		t.Fatalf("scoped %v", scoped)
	}
	list := queryHistory(t, "query_actions", `{"command":"deep needle"}`)
	a := list["actions"].([]any)[0].(object)
	if a["input"] != nil || a["action_id"] != "opaque" {
		t.Fatalf("list %v", list)
	}
	detail := queryHistory(t, "query_actions", `{"action_id":"opaque","include_input":true}`)
	if detail["input"].(object)["instructions"] != "deep needle" {
		t.Fatalf("detail %v", detail)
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
	transcript := `[[ "user","hello" ]` + strings.Repeat(`,["assistant","quokka"]`, 501) + `]`
	for _, id := range []string{"root", "child", "foreign"} {
		dir, kind := root, "main"
		if id == "child" {
			kind = "subagent"
		}
		if id == "foreign" {
			dir = t.TempDir()
		}
		_, err = old.Exec(`INSERT INTO archive VALUES(?,?,'mjolnir','project','title',NULL,NULL,'2020-01-01T00:00:00Z',?,?)`, id, filepath.Join(dir, id), transcript, kind)
		if err != nil {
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
	if err := db.QueryRow("SELECT count(*),profile FROM history_sessions JOIN history_messages USING(session_id)").Scan(&count, &profile); err != nil {
		t.Fatal(err)
	}
	if count != 502 || profile != "fixture" {
		t.Fatalf("count=%d profile=%s", count, profile)
	}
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
{"timestamp":"2026-05-06T12:01:00Z","type":"response_item","payload":{"type":"function_call","name":"spawn_agent","call_id":"call-spawn","arguments":"{\"instructions\":\"the entire brief\",\"token\":\"never-save\"}"}}
`)...)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	adapter := nativeparser.CodexInHome(home)
	run := func() {
		t.Helper()
		if err := pollAdapter(t.Context(), adapter, nil); err != nil {
			t.Fatal(err)
		}
	}
	run()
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
	if _, err := db.Exec("INSERT INTO history_native_ownership SELECT harness,native_id,'child' FROM history_sessions"); err != nil {
		t.Fatal(err)
	}
	run()
	if err := db.QueryRow("SELECT count(*) FROM history_actions").Scan(&count); err != nil || count != 0 {
		t.Fatalf("owned child action count %d: %v", count, err)
	}
}
