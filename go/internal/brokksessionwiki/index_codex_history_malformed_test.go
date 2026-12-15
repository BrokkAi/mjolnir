package brokksessionwiki

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func historyMalformedFixture(t *testing.T, home string) *store.Connection {
	t.Helper()
	codexHistory(t, home, codexHistoryThread{codexGone, "user", []codexObj{
		codexHistoryUser("history first"),
		codexHistoryAgent("history second"),
		{"type": "commandExecution", "id": "call1", "command": "echo original", "aggregatedOutput": "original result"},
		{"type": "reasoning", "id": "reason"},
	}})
	db, err := store.OpenConnection(filepath.Join(home, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestMalformedMovedCodexHistorySQLite(t *testing.T) {
	home, before, _, _ := movedActionFixture(t)
	db := historyMalformedFixture(t, home)
	c := codexHistoryIndex(t)
	mustSync(t, c, codexHistoryAdapters(home), nil)
	id := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", before)
	tool := syncTestString(t, c, "SELECT tool_name FROM mj_tool_actions WHERE session_id=?1", id)
	stable := syncTestString(t, c, "SELECT stable_id FROM mj_tool_actions WHERE session_id=?1", id)
	if tool != "shell" || stable == "" {
		t.Fatalf("original action %q %q", tool, stable)
	}
	mustExec(t, db, "UPDATE thread_items SET item_json='{bad' WHERE item_id='i2'")
	if err := os.Remove(before); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(home, "thread_history_1.sqlite") + codexKeySep + codexGone
	parsed, err := CodexHistoryInHome(home).ParseKey(key)
	if err != nil || !parsed.MalformedRecords || len(parsed.Messages) < 2 {
		t.Fatalf("damaged replacement: %+v, %v", parsed, err)
	}
	mustSync(t, c, codexHistoryAdapters(home), nil)
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path=?1", key); got != 0 {
		t.Fatalf("damaged duplicate=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
		t.Fatalf("failure=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM mj_tool_actions WHERE session_id=?1 AND tool_name=?2 AND stable_id=?3", id, tool, stable); got != 1 {
		t.Fatalf("original action=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM archive WHERE session_id=?1", id); got != 1 {
		t.Fatalf("original archive=%d", got)
	}
	valid := codexJSON(t, codexObj{"type": "commandExecution", "id": "call1", "command": "echo original", "aggregatedOutput": "original result"})
	mustExec(t, db, "UPDATE thread_items SET item_json=?1 WHERE item_id='i2'", valid)
	mustSync(t, c, codexHistoryAdapters(home), int64Ptr(math.MaxInt64))
	newID := syncTestString(t, c, "SELECT session_id FROM files WHERE path=?1", key)
	if got := syncTestInt(t, c, "SELECT count(*) FROM files WHERE path=?1", before); got != 0 {
		t.Fatalf("old copy=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT refresh_failed OR actions_partial FROM mj_tool_actions_sessions WHERE session_id=?1", newID); got != 0 {
		t.Fatalf("repair partial=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM mj_tool_actions WHERE session_id=?1 AND stable_id=?2", newID, stable); got != 1 {
		t.Fatalf("repaired stable action=%d", got)
	}
}

func TestCodexHistoryMalformedFirstImport(t *testing.T) {
	for _, bad := range []any{"{bad", "", []byte("{}")} {
		t.Run(fmt.Sprintf("%T-%v", bad, bad), func(t *testing.T) {
			home := t.TempDir()
			db := historyMalformedFixture(t, home)
			mustExec(t, db, "UPDATE thread_items SET item_json=?1 WHERE item_id='i3'", bad)
			c := codexHistoryIndex(t)
			mustSync(t, c, codexHistoryAdapters(home), nil)
			id := syncTestString(t, c, "SELECT session_id FROM files WHERE tool='codex'")
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 1 {
				t.Fatalf("partial=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT actions_partial FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
				t.Fatalf("window partial=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id=?1", id); got < 2 {
				t.Fatalf("readable messages=%d", got)
			}
			if got := actionCount(t, c, id); got != 1 {
				t.Fatalf("readable actions=%d", got)
			}
			token := syncTestInt(t, c, "SELECT mtime FROM files WHERE session_id=?1", id)
			mustExec(t, db, "UPDATE thread_items SET item_json='42' WHERE item_id='i3'")
			mustSync(t, c, codexHistoryAdapters(home), nil)
			if got := syncTestInt(t, c, "SELECT mtime FROM files WHERE session_id=?1", id); got != token {
				t.Fatalf("repair token=%d want %d", got, token)
			}
			if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
				t.Fatalf("same-token repair failure=%d", got)
			}
			if got := syncTestInt(t, c, "SELECT actions_partial FROM mj_tool_actions_sessions WHERE session_id=?1", id); got != 0 {
				t.Fatalf("valid unknown type partial=%d", got)
			}
		})
	}
}

func TestCodexHistoryMalformedAllAndEmpty(t *testing.T) {
	home := t.TempDir()
	db := historyMalformedFixture(t, home)
	key := filepath.Join(home, "thread_history_1.sqlite") + codexKeySep + codexGone
	adapter := CodexHistoryInHome(home)
	mustExec(t, db, "UPDATE thread_items SET item_json='{bad'")
	if _, err := adapter.ParseKey(key); err == nil {
		t.Fatal("all malformed rows accepted")
	}
	mustExec(t, db, "DELETE FROM thread_items")
	session, err := adapter.ParseKey(key)
	if err != nil || session.MalformedRecords || len(session.Messages) != 0 {
		t.Fatalf("empty: %+v, %v", session, err)
	}
}

func TestCodexHistoryMalformedTimestamp(t *testing.T) {
	home := t.TempDir()
	db := historyMalformedFixture(t, home)
	mustExec(t, db, "UPDATE thread_items SET created_at_ms=?1 WHERE item_id='i2'", []byte("bad"))
	key := filepath.Join(home, "thread_history_1.sqlite") + codexKeySep + codexGone
	session, err := CodexHistoryInHome(home).ParseKey(key)
	if err != nil || !session.MalformedRecords || len(session.Messages) < 2 {
		t.Fatalf("invalid timestamp: %+v, %v", session, err)
	}
}

func TestCodexHistoryWindowCoverage(t *testing.T) {
	home := t.TempDir()
	codexHistory(t, home)
	db, err := store.OpenConnection(filepath.Join(home, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, `WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<200000)
 INSERT INTO thread_items(thread_id,turn_id,item_id,rollout_ordinal,created_at_ms,item_json)
 SELECT ?1,'t',CAST(x AS TEXT),x,x,'{}' FROM n`, codexGone)
	key := filepath.Join(home, "thread_history_1.sqlite") + codexKeySep + codexGone
	adapter := CodexHistoryInHome(home)
	session, err := adapter.ParseKey(key)
	if err != nil || session.ActionsPartial || session.MalformedRecords {
		t.Fatalf("at limit: %+v, %v", session, err)
	}
	mustExec(t, db, "INSERT INTO thread_items(thread_id,turn_id,item_id,rollout_ordinal,created_at_ms,item_json) VALUES(?1,'t','200001',200001,200001,'{}')", codexGone)
	session, err = adapter.ParseKey(key)
	if err != nil || !session.ActionsPartial || session.MalformedRecords {
		t.Fatalf("over limit: %+v, %v", session, err)
	}
	c := memoryIndex(t)
	prior := actionTestSession(session.ID, key)
	prior.Tool = "codex"
	indexActionTestSession(t, c, prior, key, ToolOutputModeSummary)
	known, err := knownRows(c)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := c.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := indexParsed(tx, session, key, 20, 0, ToolOutputModeSummary, nil, known); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := syncTestInt(t, c, "SELECT actions_partial FROM mj_tool_actions_sessions WHERE session_id=?1", session.ID); got != 1 {
		t.Fatalf("window partial=%d", got)
	}
	if got := syncTestInt(t, c, "SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1", session.ID); got != 0 {
		t.Fatalf("window refresh failure=%d", got)
	}
}
