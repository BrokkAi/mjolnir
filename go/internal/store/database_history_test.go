package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// checkHistoryWords compares the word index with the messages it indexes.
func checkHistoryWords(t testing.TB, db *Connection) {
	t.Helper()
	rows, err := db.Query("SELECT id,text FROM history_messages ORDER BY id")
	usageMust(t, err)
	defer rows.Close()
	want := map[int64][]string{}
	total := 0
	for rows.Next() {
		var id int64
		var text string
		usageMust(t, rows.Scan(&id, &text))
		want[id] = historyWordVectors(HistoryWords(text))
		total += len(want[id])
	}
	usageMust(t, rows.Err())
	for id, vectors := range want {
		for chunk, words := range vectors {
			var current bool
			usageMust(t, db.QueryRow("SELECT EXISTS(SELECT 1 FROM history_message_words WHERE message_id=$1 AND chunk=$2 AND words=$3::tsvector)", id, chunk, words).Scan(&current))
			if !current {
				t.Fatalf("message %d is not indexed by its words", id)
			}
		}
	}
	var indexed int
	usageMust(t, db.QueryRow("SELECT count(*) FROM history_message_words").Scan(&indexed))
	if indexed != total {
		t.Fatalf("%d index rows, not %d", indexed, total)
	}
}

func TestHistoryRetainsOnlyRootSpawnAfterClearAndDestroy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	for _, id := range []string{"root", "child"} {
		rec := TestSession(id, "proj")
		usageMust(t, SaveSessionTo(path, &rec))
	}
	db, err := openWritable(path)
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
	usageMust(t, db.QueryRow("SELECT count(*) OVER (),action_key,session_id,params_json FROM history_actions").Scan(&count, &key, &id, &params))
	if count != 1 || id != "root" || key != action || !strings.Contains(params, "basic setup") || strings.Contains(params, "unsafe") {
		t.Fatalf("actions %d %s %s %s", count, key, id, params)
	}
	usageMust(t, db.QueryRow("SELECT count(*) FROM history_message_words WHERE words @@ 'spawn'").Scan(&count))
	if count != 1 {
		t.Fatalf("search hits %d", count)
	}
	checkHistoryWords(t, db)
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
	db, err := openWritable(path)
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
	usageMust(t, db.QueryRow("SELECT count(*) OVER (),stable_id FROM history_actions").Scan(&count, &key))
	if count != 1 || key != "earlier" {
		t.Fatalf("count=%d key=%s", count, key)
	}
	checkHistoryWords(t, db)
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
	db, err := openWritable(path)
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
	db, err := openWritable(path)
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
	usageMust(t, db.QueryRow(`SELECT string_agg(session_id||' '||harness||' '||backfill_state||' '||(archived_at_ms IS NOT NULL)::int||' '||
 (SELECT count(*) FROM history_actions a WHERE a.session_id=h.session_id),', ') FROM (SELECT * FROM history_sessions ORDER BY session_id) h`).Scan(&kept))
	if kept != "a-retired zcode complete 1 1, b-supported codex complete 0 1" {
		t.Fatalf("history after the backfill and the destroy: %s", kept)
	}
}
