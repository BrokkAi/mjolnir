package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The migration raises the text watermark from stored user text, Decision Card
// responses and queued prompts, and never replaces an agent watermark with the
// later time of a stream close.
func TestMessageWatermarkMigrationBackfillsUserTextWithoutMovingAgentWatermarks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	conn := schemaTestWriter(t, path)
	text := func(s string) []json.RawMessage {
		encoded, _ := json.Marshal(map[string]string{"type": "text", "text": s})
		return []json.RawMessage{encoded}
	}
	chunk := json.RawMessage(`{"content":{"type":"text","text":"answer"}}`)
	body := func(b core.TranscriptBody) string {
		encoded, err := json.Marshal(b)
		schemaTestMust(t, err)
		return string(encoded)
	}
	decision := core.TranscriptBodyMessage{Event: &core.MailboxEvent{Key: "decision-response:card", Source: "decision",
		Body: core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderUser}, Text: "Approved"}}}
	type item struct {
		stableID, kind string
		changedAtMs    int64
		body           core.TranscriptBody
	}
	type testCase struct {
		id        string
		watermark int64
		items     []item
		queuedAt  int64
		want      int64
	}
	cases := []testCase{
		{id: "newer-user", watermark: 100, items: []item{{"user:prompt-1", "user", 200, core.TranscriptBodyUser{Content: text("hi")}}}, want: 200},
		{id: "stream-closed", watermark: 300, items: []item{
			{"user:prompt-1", "user", 200, core.TranscriptBodyUser{Content: text("hi")}},
			{"agent:m", "agent", 400, core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}}}}, want: 300},
		{id: "generated", watermark: 100, items: []item{{"user:auto-continue-1-1", "user", 500, core.TranscriptBodyUser{Content: text("Continue.")}}}, want: 100},
		{id: "decision", watermark: 100, items: []item{{core.MessageItemID("decision-response:card"), "message", 250, decision}}, want: 250},
		{id: "queued", watermark: 100, queuedAt: 275, want: 275},
		{id: "legacy", items: []item{{"agent:m", "agent", 150, core.TranscriptBodyAgent{Chunks: []json.RawMessage{chunk}}}}, want: 150},
	}
	for _, tc := range cases {
		record := session(tc.id, "project")
		schemaTestMust(t, SaveSessionTo(path, &record))
		schemaTestExec(t, conn, "INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES (?1)", tc.id)
		if tc.watermark != 0 {
			schemaTestExec(t, conn, "UPDATE materialized_sessions SET last_agent_text_at_ms=?2 WHERE session_id=?1", tc.id, tc.watermark)
		}
		for i, it := range tc.items {
			schemaTestExec(t, conn, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,item_kind)
                VALUES (?1,?2,?3,1,?4,?5,?6)`, tc.id, it.stableID, i+1, it.changedAtMs, body(it.body), it.kind)
		}
		if tc.queuedAt != 0 {
			schemaTestExec(t, conn, `INSERT INTO materialized_queued_prompts(session_id,ordinal,command_id,kind_json,content_json,queued_at_ms)
                VALUES (?1,0,'queued-1','"prompt"',?2,?3)`, tc.id, `[{"type":"text","text":"later"}]`, tc.queuedAt)
		}
	}
	schemaTestExec(t, conn, fmt.Sprintf(`DELETE FROM schema_migrations WHERE version>%[1]d; PRAGMA user_version=%[1]d`, activityDismissedRepliesRevision))
	schemaTestMust(t, migrateSchema(conn, nil))
	for _, tc := range cases {
		if got := schemaTestInt(t, conn, "SELECT last_agent_text_at_ms FROM materialized_sessions WHERE session_id=?1", tc.id); got != tc.want {
			t.Errorf("%s: watermark = %d, want %d", tc.id, got, tc.want)
		}
	}
	if got := schemaTestInt(t, conn, "PRAGMA user_version"); got != messageWatermarkRevision {
		t.Fatalf("user_version = %d, want %d", got, messageWatermarkRevision)
	}
}
