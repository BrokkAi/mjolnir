package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestHistoryRetainsOnlyRootSpawnAfterClearAndDestroy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	for _, id := range []string{"root", "child"} {
		rec := TestSession(id, "proj")
		usageMust(t, SaveSessionTo(path, &rec))
	}
	db, err := open(path)
	usageMust(t, err)
	defer db.Close()
	_, err = db.Exec("INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('child','root','task')")
	usageMust(t, err)
	for _, id := range []string{"root", "child"} {
		p := core.MaterializedSessionEmpty(id)
		p.AppliedEventOrdinal = 3
		p.AppliedEventDigest = strings.Repeat("a", 64)
		for i, key := range []string{"first", "context-cleared:2", "last"} {
			b := core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"` + key + `","title":"mcp__mj_agents__spawn_worker","status":"completed","rawInput":{"instructions":"basic setup","token":"unsafe"},"rawOutput":"unretained"}`))}
			p.Transcript = append(p.Transcript, &core.TranscriptItem{StableID: key, Position: uint64(i + 1), CreatedAtMs: 100, LastChangedAtMs: 103, Body: b})
		}
		usageMust(t, SaveMaterializedSessionTo(path, &p))
	}
	var action string
	usageMust(t, db.QueryRow("SELECT action_key FROM history_actions WHERE stable_id='last'").Scan(&action))
	// Restore the same checkpoint after a newer tool call was projected.
	cut, err := LoadMaterializedSessionFrom(path, "root")
	usageMust(t, err)
	newer := *cut
	newer.AppliedEventOrdinal++
	later := *cut.Transcript[len(cut.Transcript)-1]
	later.StableID, later.Position = "later", 4
	newer.Transcript = append(newer.Transcript, &later)
	usageMust(t, SaveMaterializedSessionTo(path, &newer))
	usageMust(t, SaveMaterializedSessionTo(path, cut))
	for _, id := range []string{"child", "root"} {
		usageMust(t, deleteSessionFrom(path, id))
	}
	var count int
	var key, id, params string
	usageMust(t, db.QueryRow("SELECT count(*),action_key,session_id,params_json FROM history_actions").Scan(&count, &key, &id, &params))
	if count != 1 || id != "root" || key != action || !strings.Contains(params, "basic setup") || strings.Contains(params, "unsafe") {
		t.Fatalf("actions %d %s %s %s", count, key, id, params)
	}
	usageMust(t, db.QueryRow("SELECT count(*) FROM history_messages_fts WHERE history_messages_fts MATCH 'spawn'").Scan(&count))
	if count != 1 {
		t.Fatalf("search hits %d", count)
	}
	_, err = db.Exec("INSERT INTO history_messages_fts(history_messages_fts,rank) VALUES('integrity-check',1)")
	usageMust(t, err)
}

// The transcript keeps an agent's and a user's exact text, but the history
// index is a redacted search copy of what a reader sees. It must take the
// drawn text:
// redaction runs on it, so a colour code in front of a credential cannot hide
// the credential from the redactor and leave it whole in the index once the
// wiki strips the code, and full-text search must find the coloured word. A
// message that draws nothing is not indexed.
func TestHistoryIndexesTheDrawnTextSoRedactionAndSearchSeeWhatAReaderSees(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	rec := TestSession("session", "project")
	usageMust(t, SaveSessionTo(path, &rec))
	secret := "ghp_" + strings.Repeat("A1b2", 9)
	chunk := func(text string) json.RawMessage {
		encoded, err := json.Marshal(map[string]any{"content": map[string]string{"type": "text", "text": text}})
		usageMust(t, err)
		return encoded
	}
	// The escape sequence is split across the two chunks.
	first, second := "token \x1b[3", "1m"+secret+"\x1b[0m needle\x1b]0;hiddentitle\x07"
	p := core.MaterializedSessionEmpty(rec.ID)
	p.AppliedEventOrdinal = 2
	p.AppliedEventDigest = strings.Repeat("a", 64)
	for i, chunks := range [][]json.RawMessage{{chunk(first), chunk(second)}, {chunk("\x1b[0m\u202c")}} {
		ordinal := uint64(i + 1)
		p.Transcript = append(p.Transcript, &core.TranscriptItem{
			StableID: fmt.Sprintf("agent:%d", ordinal), Position: ordinal, LatestContentEventOrdinal: &ordinal,
			Body: core.TranscriptBodyAgent{Chunks: chunks},
		})
	}
	// A child's report in the parent's transcript carries the same text.
	report := core.MailboxEvent{Key: "report", Source: "session_message", Body: core.MailboxEventBodySessionMessage{
		From: core.Sender{Type: core.SenderSession, ID: "child", Title: "Child"}, Text: first + second,
	}}
	p.AppliedEventOrdinal = 3
	p.Transcript = append(p.Transcript, &core.TranscriptItem{
		StableID: core.MessageItemID(report.Key), Position: 3, Body: core.TranscriptBodyMessage{Event: &report},
	})
	// A prompt the user pasted carries the same text.
	pasted, err := json.Marshal(map[string]string{"type": "text", "text": first + second})
	usageMust(t, err)
	p.AppliedEventOrdinal = 4
	p.Transcript = append(p.Transcript, &core.TranscriptItem{
		StableID: "user:prompt-4", Position: 4, Body: core.TranscriptBodyUser{Content: []json.RawMessage{pasted}},
	})
	// So do the agent's thoughts.
	p.AppliedEventOrdinal = 5
	p.Transcript = append(p.Transcript, &core.TranscriptItem{
		StableID: "thought:5", Position: 5, Body: core.TranscriptBodyThought{Chunks: []json.RawMessage{chunk(first), chunk(second)}},
	})
	usageMust(t, SaveMaterializedSessionTo(path, &p))
	stored, err := LoadMaterializedSessionFrom(path, rec.ID)
	usageMust(t, err)
	if got := core.MaterializedChunksText(stored.Transcript[0].Body.(core.TranscriptBodyAgent).Chunks); got != first+second {
		t.Fatalf("transcript text = %q, want the agent's exact text", got)
	}
	if got := core.MaterializedContentText(stored.Transcript[3].Body.(core.TranscriptBodyUser).Content); got != first+second {
		t.Fatalf("prompt text = %q, want the user's exact text", got)
	}
	db, err := open(path)
	usageMust(t, err)
	defer db.Close()
	rows, err := db.Query("SELECT text FROM history_messages WHERE session_id = ? ORDER BY text", rec.ID)
	usageMust(t, err)
	var texts []string
	for rows.Next() {
		var text string
		usageMust(t, rows.Scan(&text))
		texts = append(texts, text)
	}
	usageMust(t, rows.Err())
	if len(texts) != 4 || !strings.Contains(texts[0], "\n  > token [redacted:github] needle\n") || texts[1] != "token [redacted:github] needle" || texts[2] != texts[1] || texts[3] != texts[1] {
		t.Fatalf("indexed messages %q", texts)
	}
	var count int
	for query, want := range map[string]int{"needle": 4, "hiddentitle": 0, "31m": 0} {
		usageMust(t, db.QueryRow("SELECT count(*) FROM history_messages_fts WHERE history_messages_fts MATCH ?", query).Scan(&count))
		if count != want {
			t.Fatalf("search for %q found %d messages, want %d", query, count, want)
		}
	}
}

// Hard-won: #2979: native history rows skipped terminal sanitization before secret redaction.
func TestNativeHistorySanitizesTerminalEscapesBeforeRedactionAndIndexing(t *testing.T) {
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	writer := InstallIsolatedTestWriter()
	t.Cleanup(func() { dtOK(t, writer.Shutdown()) })
	path := DatabasePath()

	secret := "ghp_" + strings.Repeat("C3d4", 9)
	splitSecret := "\x1b[31m" + secret[:10] + "\x1b[0m" + secret[10:]
	toolCall := core.TranscriptBodyTool{
		Call: core.OpaqueToolCallFromValue(json.RawMessage(fmt.Sprintf(`{"toolCallId":"call-1","title":"shell","status":"failed","rawInput":{"command":"echo %s"}}`, strings.ReplaceAll(splitSecret, "\x1b", `\u001b`)))),
		Presentation: &core.ToolCallPresentation{
			DetailTrimmed:  true,
			CommandPreview: new("echo " + splitSecret + " needle"),
			ErrorSnippet:   new("err " + splitSecret + "\x1b]0;hiddentool\x07"),
		},
	}
	toolRow, err := HistoryItem(&core.TranscriptItem{Body: toolCall})
	usageMust(t, err)
	toolRow.Key, toolRow.Position = "2", 3

	source := HistorySource{
		ID:      NativeHistoryID("codex", "native-escape-test"),
		Native:  "native-escape-test",
		Harness: "codex",
		Tool:    "codex",
		Title:   "title " + splitSecret + "\x1b]0;hiddentitle\x07",
		Project: "/tmp/project",
		Token:   "tok-1",
		Messages: []HistoryMessage{
			{Key: "0", Position: 1, Role: "assistant", Text: "token " + splitSecret + " needle\x1b]0;hiddentitle\x07"},
			{Key: "1", Position: 2, Role: "assistant", Text: "\x1b[0m\u202c"},
			toolRow,
		},
	}
	usageMust(t, UpsertPolledNativeSession(t.Context(), &source))

	db, err := open(path)
	usageMust(t, err)
	defer db.Close()

	var title string
	usageMust(t, db.QueryRow("SELECT title FROM history_sessions WHERE session_id = ?", source.ID).Scan(&title))
	if title != "title [redacted:github]" {
		t.Fatalf("native title = %q, want %q", title, "title [redacted:github]")
	}

	rows, err := db.Query("SELECT item_key, text FROM history_messages WHERE session_id = ? ORDER BY sort_pos", source.ID)
	usageMust(t, err)
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var key, text string
		usageMust(t, rows.Scan(&key, &text))
		got[key] = text
	}
	usageMust(t, rows.Err())
	if len(got) != 2 {
		t.Fatalf("indexed rows = %q, want 2 (blank escape-only row omitted)", got)
	}
	if got["0"] != "token [redacted:github] needle" {
		t.Fatalf("native message = %q, want %q", got["0"], "token [redacted:github] needle")
	}
	if strings.Contains(got["2"], secret[:10]) || strings.Contains(got["2"], "31m") || !strings.Contains(got["2"], "[redacted:github]") {
		t.Fatalf("native tool text = %q, want sanitized and redacted summary", got["2"])
	}

	var preview, snippet string
	usageMust(t, db.QueryRow("SELECT command_preview, error_snippet FROM history_actions WHERE session_id = ?", source.ID).Scan(&preview, &snippet))
	if preview != "echo [redacted:github] needle" || snippet != "err [redacted:github]" {
		t.Fatalf("native action preview=%q snippet=%q", preview, snippet)
	}

	var count int
	for query, want := range map[string]int{"needle": 2, "hiddentitle": 0, "hiddentool": 0, "31m": 0} {
		usageMust(t, db.QueryRow("SELECT count(*) FROM history_messages_fts WHERE history_messages_fts MATCH ?", query).Scan(&count))
		if count != want {
			t.Fatalf("search for %q found %d messages, want %d", query, count, want)
		}
	}

	// Polling an unchanged native session (including its escape-only blank row) must emit no diff.
	changes, err := nativeChanges(t.Context(), &source)
	usageMust(t, err)
	if changes != "" {
		t.Fatalf("unchanged native poll emitted diff: %s", changes)
	}
}

func TestHistoryBackfillDoesNotUndoConcurrentRemovalOrSettlement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	rec := TestSession("session", "project")
	usageMust(t, SaveSessionTo(path, &rec))
	p := core.MaterializedSessionEmpty(rec.ID)
	p.AppliedEventOrdinal = 11
	p.AppliedEventDigest = strings.Repeat("a", 64)
	item := func(key string, pos uint64, status string) core.TranscriptItem {
		return core.TranscriptItem{StableID: key, Position: pos, CreatedAtMs: 11, LastChangedAtMs: 12, Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"` + key + `","title":"shell","status":"` + status + `","rawInput":{"command":"echo ` + key + `"}}`))}}
	}
	early, later := item("earlier", 10, "pending"), item("later", 11, "completed")
	p.Transcript = []*core.TranscriptItem{&early, &later}
	usageMust(t, SaveMaterializedSessionTo(path, &p))
	db, err := open(path)
	usageMust(t, err)
	defer db.Close()
	_, err = db.Exec("DELETE FROM history_sessions")
	usageMust(t, err)
	batch, err := prepareHistoryBatch(t.Context(), path)
	usageMust(t, err)
	_, err = applyProjectionPageWithTest(db, rec.ID, func(p *ProjectionPage) (struct{}, error) {
		p.dirty = true
		p.pendingTranscript["later"] = &pendingTranscriptMutation{finalMutation: core.TranscriptMutationRemove{StableID: "later"}}
		p.pendingTranscript["earlier"] = &pendingTranscriptMutation{finalMutation: core.TranscriptMutationUpsert{Item: item("earlier", 10, "completed")}}
		return struct{}{}, nil
	})
	usageMust(t, err)
	_, err = batch.commit(t.Context(), db)
	usageMust(t, err)
	var key string
	var count int
	usageMust(t, db.QueryRow("SELECT count(*),stable_id FROM history_actions").Scan(&count, &key))
	if count != 1 || key != "earlier" {
		t.Fatalf("count=%d key=%s", count, key)
	}
	_, err = db.Exec("INSERT INTO history_messages_fts(history_messages_fts,rank) VALUES('integrity-check',1)")
	usageMust(t, err)
}

func TestHistoryBackfillHonorsLastClearBeforeFirstCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	rec := TestSession("session", "project")
	usageMust(t, SaveSessionTo(path, &rec))
	p := core.MaterializedSessionEmpty(rec.ID)
	p.AppliedEventOrdinal = 100
	p.AppliedEventDigest = strings.Repeat("a", 64)
	lastClear := historyBatchSize + 3
	for i := 1; i <= lastClear+historyBatchSize+1; i++ {
		key := fmt.Sprintf("tool-%d", i)
		if i == 2 || i == lastClear {
			key = core.ContextBoundaryPrefix + key
		}
		body := core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"` + key + `","title":"shell","status":"completed"}`))}
		p.Transcript = append(p.Transcript, &core.TranscriptItem{StableID: key, Position: uint64(i), Body: body})
	}
	usageMust(t, SaveMaterializedSessionTo(path, &p))
	db, err := open(path)
	usageMust(t, err)
	defer db.Close()
	_, err = db.Exec("DELETE FROM history_sessions")
	usageMust(t, err)
	batch, err := prepareHistoryBatch(t.Context(), path)
	usageMust(t, err)
	_, err = batch.commit(t.Context(), db)
	usageMust(t, err)
	var first, count int
	usageMust(t, db.QueryRow("SELECT min(sort_pos),count(*) FROM history_messages").Scan(&first, &count))
	if first != lastClear+1 || count != historyBatchSize {
		t.Fatalf("first batch started at %d, count %d", first, count)
	}
	var clear int
	usageMust(t, db.QueryRow("SELECT clear_pos FROM history_sessions").Scan(&clear))
	if clear != lastClear {
		t.Fatalf("clear position %d", clear)
	}
}

// Hard-won: #2170: a session of a removed harness failed every backfill
// batch, so no later session was ever indexed.
func TestHistoryBackfillPassesARemovedHarnessAndKeepsItsHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	for _, id := range []string{"a-retired", "b-supported"} {
		rec := TestSession(id, "project")
		native := "native-" + id
		rec.NativeSessionID = &native
		usageMust(t, SaveSessionTo(path, &rec))
		p := core.MaterializedSessionEmpty(id)
		p.AppliedEventOrdinal = 1
		p.AppliedEventDigest = strings.Repeat("a", 64)
		p.Transcript = []*core.TranscriptItem{{StableID: "call", Position: 1, CreatedAtMs: 1, LastChangedAtMs: 1, Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"call","title":"shell","status":"completed","rawInput":{"command":"pwd"}}`))}}}
		usageMust(t, SaveMaterializedSessionTo(path, &p))
	}
	db, err := open(path)
	usageMust(t, err)
	defer db.Close()
	// A store that an earlier release wrote, before history was indexed.
	for _, change := range []string{
		"UPDATE sessions SET harness_kind='zcode' WHERE session_id='a-retired'",
		"UPDATE session_native_conversations SET harness_kind='zcode' WHERE session_id='a-retired'",
		"DELETE FROM history_sessions",
		"DELETE FROM history_native_ownership",
	} {
		_, err = db.Exec(change)
		usageMust(t, err)
	}
	for done := false; !done; {
		batch, err := prepareHistoryBatch(t.Context(), path)
		usageMust(t, err)
		done, err = batch.commit(t.Context(), db)
		usageMust(t, err)
	}
	usageMust(t, deleteSessionFrom(path, "a-retired"))
	var kept string
	usageMust(t, db.QueryRow(`SELECT group_concat(session_id||' '||harness||' '||backfill_state||' '||(archived_at_ms IS NOT NULL)||' '||
 (SELECT count(*) FROM history_actions a WHERE a.session_id=h.session_id),', ') FROM (SELECT * FROM history_sessions ORDER BY session_id) h`).Scan(&kept))
	if kept != "a-retired zcode complete 1 1, b-supported codex complete 0 1" {
		t.Fatalf("history after the backfill and the destroy: %s", kept)
	}
}

// FTS5 removes each merged segment with a range delete on its data table.
// Check the equivalent read on the actual writer: a separate connection
// would miss estimates that SQLite still caches on this handle.
func TestHistorySegmentLookupAfterWriterStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	owner := dtMust(startDatabaseWriterAt(path, false))
	t.Cleanup(func() { dtOK(t, owner.Shutdown()) })
	var plan string
	dtOK(t, dtWrite(owner.writer, "check history segment lookup", func(c *Connection) error {
		var id, parent, unused int
		return c.QueryRow(`EXPLAIN QUERY PLAN SELECT block FROM history_messages_fts_data WHERE id>=? AND id<=?`, 1, 2).Scan(&id, &parent, &unused, &plan)
	}))
	if !strings.Contains(plan, "SEARCH history_messages_fts_data USING INTEGER PRIMARY KEY") {
		t.Fatalf("history segment lookup will scan the full index as it grows: %s", plan)
	}
}
