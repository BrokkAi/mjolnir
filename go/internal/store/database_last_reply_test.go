package store

import (
	"path/filepath"
	"testing"
)

func TestMaterializedLastTextReplyBounds(t *testing.T) {
	conn := schemaTestWriter(t, filepath.Join(t.TempDir(), "db.sqlite"))
	defer conn.Close()
	schemaTestExec(t, conn, `PRAGMA foreign_keys=OFF`)
	schemaTestExec(t, conn, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,turn_start_position,body) VALUES ('s','a',20,2,'{}'),('s','b',30,12,'{}')`)
	add := func(id string, pos, ord int, body string) {
		schemaTestExec(t, conn, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,latest_content_event_ordinal,created_at_ms,last_changed_at_ms,body_json,item_kind) VALUES ('s',?,?,?,0,0,?,'agent')`, id, pos, ord, body)
	}
	text := `{"chunks":[{"content":{"type":"text","text":"answer"}}]}`
	add("agent:before", 1, 1, text)
	add("agent:named", 3, 3, text)
	add("agent:image", 4, 4, `{"chunks":[{"content":{"type":"image"}}]}`)
	add("agent:blank", 5, 5, `{"chunks":[{"content":{"type":"text","text":" \t\n"}}]}`)
	add("agent:unnamed", 6, 21, text)
	check := func(ord uint64, want string) {
		t.Helper()
		got, err := lastMaterializedTextAgentReplyID(conn, "s", ord)
		if err != nil || got != want {
			t.Fatalf("through %d: %q, %v; want %q", ord, got, err, want)
		}
	}
	check(20, "agent:named")
	// Interleaved named messages A (pos 3, resumed at ord 9) vs B (pos 8, ord 8)
	// must pick A by latest_content_event_ordinal, matching the worker.
	add("agent:interleaved-b", 8, 8, text)
	schemaTestExec(t, conn, `UPDATE materialized_transcript_items SET latest_content_event_ordinal=9 WHERE session_id='s' AND stable_id='agent:named'`)
	check(20, "agent:named")
	schemaTestExec(t, conn, `INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,turn_start_position,body) VALUES ('s','c',22,2,'{}')`)
	check(22, "agent:unnamed")
	check(30, "")
	add("context-cleared:10", 10, 10, `{}`)
	check(22, "")
}
