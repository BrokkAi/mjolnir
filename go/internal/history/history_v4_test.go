package history

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestSnapshotCoordinatesAcrossProtocols(t *testing.T) {
	db := isolatedHistory(t)
	_, err := db.Exec(`INSERT INTO history_sessions(session_id,source,tool) VALUES('s','native','agy');
 INSERT INTO history_messages(session_id,item_key,sort_pos,role,text) VALUES
 ('s','0',0,'tool','retry event'),('s','1',1,'assistant','retry one'),('s','2',2,'tool','retry call'),('s','3',3,'assistant','retry two');
 INSERT INTO history_actions(action_key,session_id,message_id,tool_name,status,params_json)
 SELECT 'a',session_id,id,'spawn_worker','completed','{"name":"🙂"}' FROM history_messages WHERE item_key='2'`)
	if err != nil {
		t.Fatal(err)
	}
	reindex(t, db)
	q, err := core.DecodeHistoryQuery([]byte(`{"tool":"read_session","arguments":{"session_id":"s","role":"assistant","slice_begin":1,"slice_end":2}}`))
	if err != nil {
		t.Fatal(err)
	}
	for version, want := range map[uint32]float64{124: 3, 125: 3, 126: 1} {
		reply := Execute(t.Context(), core.HistoryRequest{Query: q}, nil, version)
		var result object
		if err := json.Unmarshal(reply.Value, &result); err != nil {
			t.Fatal(err)
		}
		if got := result["data"].(object)["messages"].([]any)[0].(object)["i"]; got != want {
			t.Fatalf("protocol %d index %v", version, got)
		}
	}
	for _, raw := range []string{
		`{"tool":"read_session","arguments":{"session_id":"s","role":"event"}}`,
		`{"tool":"search_history","arguments":{"query":"retry","role":"event"}}`,
	} {
		query, err := core.DecodeHistoryQuery([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		req := core.HistoryRequest{Query: query}
		if !Execute(t.Context(), req, nil, 125).IsError || Execute(t.Context(), req, nil, 126).IsError {
			t.Fatalf("unexpected protocol acceptance for %s", raw)
		}
	}
	for _, raw := range []string{
		`{"tool":"search_history","arguments":{"query":"retry","session_ids":[]}}`,
		`{"tool":"search_history","arguments":{}}`,
		`{"tool":"search_history","arguments":{"query":"retry","limit":0}}`,
		`{"tool":"read_session","arguments":{"session_id":""}}`,
		`{"tool":"read_session","arguments":{"session_id":"  "}}`,
		`{"tool":"read_session","arguments":{"session_id":"s","max_chars":18446744073709551615}}`,
	} {
		q, err := core.DecodeHistoryQuery([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if err := core.ValidateHistoryRequest(q, 125); err != nil {
			t.Fatalf("v3 validation changed for %s: %v", raw, err)
		}
		_, err = queryJSON(t.Context(), q, nil, store.UsagePricingContext{}, false, core.RelayHistoryV4Protocol)
		if _, ok := core.RefusalOf(err); !ok {
			t.Fatalf("expected invalid request for %s, got %v", raw, err)
		}
	}
	for _, q := range []core.HistoryQuery{
		core.HistoryQuerySearchHistory{Project: new(" "), Query: "retry", Limit: 1, MaxChars: 1},
		core.HistoryQueryListSessions{Project: new(" "), Limit: 1},
		core.HistoryQueryListActions{Project: new(" "), Limit: 1, MaxChars: 1},
		core.HistoryQuerySummarizeActions{Project: new(" "), Limit: 1},
	} {
		if err := core.ValidateHistoryRequest(q, 126); err == nil || !strings.Contains(err.Error(), "project") {
			t.Fatalf("blank project for %T: %v", q, err)
		}
	}
	missing, err := core.DecodeHistoryQuery([]byte(`{"tool":"read_session","arguments":{"session_id":"unknown"}}`))
	if err != nil {
		t.Fatal(err)
	}
	reply := Execute(t.Context(), core.HistoryRequest{Query: missing}, nil, 126)
	var failure object
	if !reply.IsError || json.Unmarshal(reply.Value, &failure) != nil || failure["unresolved_session"].(object)["status"] != "not_found" {
		t.Fatalf("missing session was not a structured refusal: %s", reply.Value)
	}
	// A v3 worker keeps using its role-relative continuation across daemon handoff.
	for _, paging := range []string{`"limit":20`, `"start":0`, `"before":null`} {
		wire := `{"tool":"read_session","arguments":{"session_id":"s","role":"assistant","slice_begin":1,"slice_end":2,` + paging + `}}`
		mixed, err := core.DecodeHistoryQuery([]byte(wire))
		if err != nil {
			t.Fatal(err)
		}
		if mixed.Validate() == nil {
			t.Fatalf("worker accepted mixed paging: %s", wire)
		}
		req := core.HistoryRequest{Query: mixed}
		if Execute(t.Context(), req, nil, 124).IsError || !Execute(t.Context(), req, nil, 126).IsError {
			t.Fatalf("unexpected protocol acceptance for %s", wire)
		}
	}
	const args = `{"session_id":"s","role":"assistant","slice_begin":0,"slice_end":2,"max_chars":1}`
	legacy := queryAt(t, "read_session", args, 124)
	after := legacy["following"].(object)
	page2 := queryAt(t, "read_session", fmt.Sprintf(`{"session_id":"s","role":"assistant","slice_begin":%v,"slice_end":%v}`, after["slice_begin"], after["slice_end"]), 124)
	if got := page2["messages"].([]any)[0].(object)["i"]; got != float64(3) {
		t.Fatalf("v3 continuation landed at %v", got)
	}
	modern := queryV4(t, "read_session", args)
	if modern["following"] != nil || modern["total_messages"] != float64(4) {
		t.Fatalf("modern slice %v", modern)
	}
	// Page boundaries and the unread remainder of an individual message
	// are independent. The sole matching row has no following page.
	first := modern["messages"].([]any)[0].(object)
	if modern["next"] != nil || first["next_offset"] != float64(1) {
		t.Fatal(modern)
	}
	remainder := queryV4(t, "read_session", `{"session_id":"s","slice_begin":1,"slice_end":2,"offset":1}`)
	if first["text"].(string)+remainder["messages"].([]any)[0].(object)["text"].(string) != "retry one" {
		t.Fatal(remainder)
	}
	page := queryV4(t, "list_sessions", `{"include_usage":true}`)
	counts := page["sessions"].([]any)[0].(object)["message_counts"].(object)
	if counts["event"] != float64(1) || counts["tool"] != float64(1) {
		t.Fatal(page)
	}
	// An action must override even an inconsistent stored role for hits and counts.
	if _, err := db.Exec("UPDATE history_messages SET role='assistant' WHERE item_key='2'"); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"assistant", "dialogue"} {
		args := fmt.Sprintf(`{"query":"retry","role":%q,"session_ids":["s"]}`, role)
		page := queryV4(t, "search_history", args)
		matches := page["sessions"].([]any)[0].(object)["hits"].([]any)
		if len(matches) != 2 || matches[0].(object)["hits_in_session"] != float64(2) {
			t.Fatalf("%s matched an action: %v", role, page)
		}
	}
	hits := queryV4(t, "search_history", `{"query":"retry","role":"tool","context_messages":2}`)
	hit := hits["sessions"].([]any)[0].(object)["hits"].([]any)[0].(object)
	if hit["action_id"] != "a" || hit["i"] != float64(2) || hit["context"].([]any)[0].(object)["role"] != "event" {
		t.Fatal(hit)
	}
	read := queryV4(t, "read_session", `{"session_id":"s","role":"tool","slice_begin":2,"slice_end":3,"tail":true,"max_chars":1}`)
	if read["messages"].([]any)[0].(object)["action_id"] != "a" || read["next"].(object)["tail"] != false {
		t.Fatal(read)
	}
	group := queryV4(t, "summarize_actions", `{"samples":1}`)["groups"].([]any)[0].(object)
	if group["total_duration_ms"] != nil || group["samples"].([]any)[0].(object)["i"] != float64(2) {
		t.Fatal(group)
	}
	var input strings.Builder
	for offset := 0; ; {
		item := queryV4(t, "list_actions", fmt.Sprintf(`{"action_ids":["a"],"include_input":true,"offset":%d,"max_chars":2}`, offset))["actions"].([]any)[0].(object)
		input.WriteString(item["input_excerpt"].(string))
		if item["input_next_offset"] == nil {
			break
		}
		next := int(item["input_next_offset"].(float64))
		if next <= offset {
			t.Fatal(item)
		}
		offset = next
	}
	if input.String() != `{"name":"🙂"}` {
		t.Fatal(input.String())
	}
}

func BenchmarkHistoryV4Queries(b *testing.B) {
	db := isolatedHistory(b)
	_, err := db.Exec(`WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i<1000)
 INSERT INTO history_sessions(session_id,source,tool,sort_at_ms) SELECT 's'||i,'native','agy',i FROM ids;
 WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i<50000)
 INSERT INTO history_messages(session_id,item_key,sort_pos,role,text) SELECT 's'||CASE WHEN i<=25000 THEN 1 ELSE i%1000+1 END,'k'||i,i,'tool','example' FROM ids;
 INSERT INTO history_actions(action_key,session_id,message_id,tool_name,status,is_error,started_at_ms,duration_ms,command_preview,error_snippet)
 SELECT item_key,session_id,id,CASE WHEN id%997=0 THEN 'read' ELSE 'run_command' END,CASE WHEN id%5=0 THEN 'failed' ELSE 'completed' END,(id%5=0)::int,nullif(id%7,0),nullif(id%13,0),'git status',CASE WHEN id%5=0 THEN item_key ELSE '' END FROM history_messages`)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := db.Exec("ANALYZE"); err != nil {
		b.Fatal(err)
	}
	checkPlan := func(query, index string, args ...any) {
		b.Helper()
		rows, err := questionMarks{db}.Query("EXPLAIN "+query, args...)
		if err != nil {
			b.Fatal(err)
		}
		defer rows.Close()
		var plan string
		for rows.Next() {
			var detail string
			if err := rows.Scan(&detail); err != nil {
				b.Fatal(err)
			}
			plan += detail + "\n"
		}
		if err := rows.Err(); err != nil {
			b.Fatal(err)
		}
		b.Log(plan)
		if strings.Contains(plan, "Sort Key") || !strings.Contains(plan, index) {
			b.Fatal(plan)
		}
	}
	checkPlan("SELECT "+sessionColumns+",s.sort_at_ms"+sessionTables+" WHERE "+sessionExists+" ORDER BY s.sort_at_ms DESC,s.session_id DESC LIMIT 21", "idx_history_sessions_sort")
	for _, pos := range []actionPosition{{}, {Started: new(int64(3)), Key: "k"}} {
		var f filter
		order := actionOrder(&f, nil, pos)
		checkPlan("SELECT "+actionFields+actionTables+f.sql+order+" LIMIT 51", "idx_history_actions_started", f.args...)
	}
	for _, tc := range []struct{ name, tool, args string }{
		{"sessions", "list_sessions", "{}"},
		{"sparse", "list_actions", `{"tool":"Read"}`},
		{"unique_previews", "summarize_actions", `{"group_by":"command","limit":1}`},
		{"command", "summarize_actions", `{"group_by":"command","samples":2}`},
		{"tool", "summarize_actions", `{"group_by":"tool","samples":2}`},
		{"error", "summarize_actions", `{"group_by":"error","samples":1}`},
		{"long", "read_session", `{"session_id":"s1","role":"dialogue"}`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			if tc.name == "unique_previews" {
				if _, err := db.Exec("UPDATE history_actions SET command_preview = 'git show ' || action_key"); err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() {
					if _, err := db.Exec("UPDATE history_actions SET command_preview = 'git status'"); err != nil {
						b.Fatal(err)
					}
				})
			}
			q, err := core.DecodeHistoryQuery([]byte(fmt.Sprintf(`{"tool":%q,"arguments":%s}`, tc.tool, tc.args)))
			if err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				if _, err := queryJSON(b.Context(), q, nil, store.UsagePricingContext{}, false, core.RelayHistoryV4Protocol); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestHistoryV4CursorTiesAndMissingTimes(t *testing.T) {
	db := isolatedHistory(t)
	_, err := db.Exec(`INSERT INTO history_sessions(session_id,source,tool) VALUES('s','native','agy');
 INSERT INTO history_messages(session_id,item_key,sort_pos,role,text) VALUES
 ('s','a',1,'tool','a'),('s','b',2,'tool','b'),('s','c',3,'tool','c'),('s','d',4,'tool','d');
 INSERT INTO history_actions(action_key,session_id,message_id,tool_name,status,started_at_ms,duration_ms)
 SELECT item_key,session_id,id,'run_command','completed',CASE WHEN item_key!='c' THEN 0 END,CASE WHEN item_key!='b' THEN 0 END FROM history_messages`)
	if err != nil {
		t.Fatal(err)
	}
	for order, want := range map[string]string{"oldest": "abdc", "newest": "dbac", "slowest": "dacb"} {
		var cursor, got string
		for range len(want) {
			page := queryV4(t, "list_actions", fmt.Sprintf(`{"limit":1,"sort":%q%s}`, order, cursor))
			got += page["actions"].([]any)[0].(object)["action_id"].(string)
			if page["next_cursor"] == nil {
				cursor = ""
				break
			}
			cursor = fmt.Sprintf(`,"cursor":%q`, page["next_cursor"])
		}
		if got != want || cursor != "" {
			t.Fatalf("%s: got %s, want %s, continuation %s", order, got, want, cursor)
		}
	}
}

func TestCommandGroupsKeepToolFallbackSeparate(t *testing.T) {
	db := isolatedHistory(t)
	_, err := db.Exec(`INSERT INTO history_sessions(session_id,source,tool) VALUES('s','native','codex');
 INSERT INTO history_messages(session_id,item_key,sort_pos,role,text) VALUES
 ('s','a',1,'tool','git status'),('s','b',2,'tool','git commit'),('s','c',3,'tool','git tool'),('s','d',4,'tool','dynamic'),('s','e',5,'tool','Run command');
 INSERT INTO history_actions(action_key,session_id,message_id,tool_name,status,command_preview)
 SELECT item_key,session_id,id,
 CASE item_key WHEN 'a' THEN 'exec_command' WHEN 'b' THEN 'Bash' WHEN 'c' THEN 'git' WHEN 'e' THEN 'command' ELSE 'run_command' END,
 'completed',
 CASE item_key WHEN 'a' THEN 'git -C "my repo" status' WHEN 'b' THEN 'git commit' WHEN 'c' THEN '/tmp/file' WHEN 'e' THEN 'cargo test' ELSE '$runner test' END
 FROM history_messages`)
	if err != nil {
		t.Fatal(err)
	}
	page := queryV4(t, "summarize_actions", `{"group_by":"command","samples":2}`)
	groups := page["groups"].([]any)
	if len(groups) != 4 {
		t.Fatal(page)
	}
	want := map[string]int{"command:cargo": 1, "command:git": 2, "tool:git": 1, "tool:run_command": 1}
	for _, raw := range groups {
		group := raw.(object)
		key := group["kind"].(string) + ":" + group["key"].(string)
		if group["count"] != float64(want[key]) || len(group["samples"].([]any)) != want[key] {
			t.Fatal(page)
		}
		delete(want, key)
	}
}
