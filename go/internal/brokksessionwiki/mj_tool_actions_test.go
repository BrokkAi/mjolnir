package brokksessionwiki

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func actionTestSession(id, key string) *Session {
	started := time.UnixMilli(1000).UTC()
	exit := int64(1)
	duration := int64(25)
	isError := true
	lines := 2
	snippet := "failed"
	output := "first\nsecond"
	return &Session{
		ID: id, Tool: "mjolnir", Path: key, Started: &started,
		Messages: []Message{
			{Role: RoleUser, Text: "run it", Ts: &started},
			{Role: RoleTool, Text: "→ execute(cargo test) ⇒ error · 2 lines — failed", Ts: &started, Tool: &ToolEventSummary{Summary: ToolSummary{
				Name: "execute", ActionToolName: "cargo", StableID: "tool:one", ToolKind: "execute", CommandPreview: "cargo test",
				IsError: &isError, Lines: &lines, Output: &output, ErrorSnippet: &snippet, ExitCode: &exit, StartedAtMs: int64PointerForAction(1000), DurationMs: &duration,
			}}},
		},
	}
}

func int64PointerForAction(value int64) *int64 { return &value }

func indexActionTestSession(t *testing.T, conn *store.Connection, session *Session, key string, mode ToolOutputMode) {
	t.Helper()
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := indexOne(tx, session, key, 10, 20, mode, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func actionCount(t *testing.T, conn store.Queryer, sessionID string) int {
	t.Helper()
	var count int
	if err := conn.QueryRow("SELECT count(*) FROM mj_tool_actions WHERE session_id = ?1", sessionID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestNativeActionIndexesRedactedCommandAndFailure(t *testing.T) {
	t.Setenv(core.SessionIndexEnv, t.TempDir())
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	key := filepath.Join(t.TempDir(), "session.jsonl")
	id := "call"
	args := summaryJSON(t, `{"cmd":["tool","--password","first second","--verbose"]}`)
	session := &Session{ID: "native", Tool: "codex", Path: key, Messages: []Message{
		NewToolCallMessage(nil, ToolCall{ID: &id, Name: "shell", Args: args}),
		NewToolResultMessage(nil, ToolResult{CallID: &id, Text: "failed TOKEN=private\ntrace", IsError: true}),
	}}
	FoldToolParts(session)
	indexActionTestSession(t, conn, session, key, ToolOutputModeSummary)
	var preview, snippet string
	if err := conn.QueryRow("SELECT preview,error_snippet FROM mj_tool_actions WHERE session_id=?1", session.ID).Scan(&preview, &snippet); err != nil {
		t.Fatal(err)
	}
	if preview != "tool --password [redacted:secret] --verbose" || snippet != "failed TOKEN=[redacted:secret]" {
		t.Fatalf("indexed preview %q, snippet %q", preview, snippet)
	}
}

func TestMjToolActionsSurviveStandaloneArchiveAndCacheRebuild(t *testing.T) {
	t.Setenv(core.SessionIndexEnv, t.TempDir())
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	key := filepath.Join(t.TempDir(), "session.jsonl")
	session := actionTestSession("session-one", key)
	indexActionTestSession(t, conn, session, key, ToolOutputModeFull)
	if actionCount(t, conn, session.ID) != 1 {
		t.Fatal("action was not indexed")
	}
	if err := archiveSession(conn, key, session.ID); err != nil {
		t.Fatal(err)
	}
	var archived int
	if err := conn.QueryRow("SELECT archived FROM mj_tool_actions_sessions WHERE session_id = ?1", session.ID).Scan(&archived); err != nil || archived != 1 {
		t.Fatalf("archived witness = %d, %v", archived, err)
	}
	var transcript string
	if err := conn.QueryRow("SELECT transcript FROM archive WHERE session_id = ?1", session.ID).Scan(&transcript); err != nil {
		t.Fatal(err)
	}
	var tuples [][]json.RawMessage
	if err := json.Unmarshal([]byte(transcript), &tuples); err != nil {
		t.Fatal(err)
	}
	if len(tuples) != 2 || len(tuples[0]) != 2 || len(tuples[1]) != 3 {
		t.Fatalf("archive tuples = %v", tuples)
	}

	mustExec(t, conn, "DROP TABLE msgs; DROP TABLE messages; DROP TABLE files")
	if err := createCacheSchema(conn); err != nil {
		t.Fatal(err)
	}
	if err := rehydrateArchive(conn); err != nil {
		t.Fatal(err)
	}
	var after string
	if err := conn.QueryRow("SELECT transcript FROM archive WHERE session_id = ?1", session.ID).Scan(&after); err != nil || after != transcript {
		t.Fatalf("archive transcript changed: %v", err)
	}
	if actionCount(t, conn, session.ID) != 1 {
		t.Fatal("cache rebuild dropped archived actions")
	}
	var version int64
	if err := conn.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 10 {
		t.Fatalf("user_version = %d, %v", version, err)
	}
	var durable string
	if err := conn.QueryRow("SELECT value FROM meta WHERE key = 'durable_version'").Scan(&durable); err != nil || durable != "2" {
		t.Fatalf("durable_version = %q, %v", durable, err)
	}
	observed, err := readKnownKey(conn, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreUnchanged(conn, []existingKey{observed}); err != nil {
		t.Fatal(err)
	}
	if actionCount(t, conn, session.ID) != 1 {
		t.Fatal("restore dropped actions")
	}
	if err := Forget(conn, session.ID); err != nil {
		t.Fatal(err)
	}
	if actionCount(t, conn, session.ID) != 0 {
		t.Fatal("Forget retained actions")
	}
	var witnesses int
	if err := conn.QueryRow("SELECT count(*) FROM mj_tool_actions_sessions WHERE session_id = ?1", session.ID).Scan(&witnesses); err != nil || witnesses != 0 {
		t.Fatalf("Forget retained witness: %d, %v", witnesses, err)
	}
}

func TestMjToolActionsAreCleanedOnPruneAndMovedCopy(t *testing.T) {
	conn := openMemory(t)
	if err := createCacheSchema(conn); err != nil {
		t.Fatal(err)
	}
	t.Run("permanent prune", func(t *testing.T) {
		session := actionTestSession("pruned", "/gone/pruned.jsonl")
		indexActionTestSession(t, conn, session, session.Path, ToolOutputModeSummary)
		t.Setenv("SESSIONWIKI_NO_ARCHIVE", "1")
		if _, err := archiveOrPrune(conn, session.Tool, nil, true, nil); err != nil {
			t.Fatal(err)
		}
		if actionCount(t, conn, session.ID) != 0 {
			t.Fatal("prune retained actions")
		}
	})
	t.Run("empty archive cleanup", func(t *testing.T) {
		session := actionTestSession("empty", "/gone/empty.jsonl")
		indexActionTestSession(t, conn, session, session.Path, ToolOutputModeSummary)
		if err := archiveSession(conn, session.Path, session.ID); err != nil {
			t.Fatal(err)
		}
		if err := deleteSessionMsgs(conn, session.ID); err != nil {
			t.Fatal(err)
		}
		var top int64
		if err := conn.QueryRow("SELECT max(rowid) FROM files").Scan(&top); err != nil {
			t.Fatal(err)
		}
		if err := dropStillEmpty(conn, "test-empty", top, []string{session.ID}); err != nil {
			t.Fatal(err)
		}
		if actionCount(t, conn, session.ID) != 0 {
			t.Fatal("empty archive retained actions")
		}
	})
	t.Run("fold moved copy", func(t *testing.T) {
		uuid := "ab000000-0000-4000-8000-0000000000ff"
		oldKey := filepath.Join(t.TempDir(), "old", "rollout-"+uuid+".jsonl")
		newKey := filepath.Join(t.TempDir(), "new", "rollout-"+uuid+".jsonl")
		old := actionTestSession("old-copy", oldKey)
		old.Tool = "codex"
		indexActionTestSession(t, conn, old, oldKey, ToolOutputModeSummary)
		if err := archiveSession(conn, oldKey, old.ID); err != nil {
			t.Fatal(err)
		}
		current := actionTestSession("new-copy", newKey)
		current.Tool = "codex"
		indexActionTestSession(t, conn, current, newKey, ToolOutputModeSummary)
		if actionCount(t, conn, old.ID) != 0 || actionCount(t, conn, current.ID) != 1 {
			t.Fatalf("old=%d new=%d", actionCount(t, conn, old.ID), actionCount(t, conn, current.ID))
		}
	})
}

func TestHasMjToolActionsIsReadOnlyAndWriterOpenRepairs(t *testing.T) {
	t.Setenv(core.SessionIndexEnv, t.TempDir())
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, "DROP TABLE mj_tool_actions; DROP TABLE mj_tool_actions_sessions")
	path, err := DBPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	readonly, err := store.OpenConnectionReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	present, err := HasMjToolActions(readonly)
	if err != nil || present {
		t.Fatalf("present=%t err=%v", present, err)
	}
	if err := readonly.Close(); err != nil {
		t.Fatal(err)
	}
	probe, err := store.OpenConnectionReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	var tables int
	if err := probe.QueryRow("SELECT count(*) FROM sqlite_master WHERE name LIKE 'mj_tool_actions%'").Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("read-only probe ran DDL: %d, %v", tables, err)
	}
	writer, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	present, err = HasMjToolActions(writer)
	if err != nil || !present {
		t.Fatalf("writer did not repair schema: %t, %v", present, err)
	}
}

func TestMjToolActionRefreshStatusUpgradeAndArchive(t *testing.T) {
	t.Setenv(core.SessionIndexEnv, t.TempDir())
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	session := actionTestSession("refresh", filepath.Join(t.TempDir(), "session.jsonl"))
	indexActionTestSession(t, conn, session, session.Path, ToolOutputModeFull)
	if err := archiveSession(conn, session.Path, session.ID); err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, `ALTER TABLE mj_tool_actions_sessions DROP COLUMN refresh_failed`)
	mustExec(t, conn, `ALTER TABLE mj_tool_actions_sessions DROP COLUMN actions_partial`)
	path, err := DBPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	readonly, err := store.OpenConnectionReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	available, err := HasMjToolActions(readonly)
	if err != nil || !available {
		t.Fatalf("old action tables: available=%t err=%v", available, err)
	}
	if columns, err := MjToolActionStatus(readonly); err != nil || columns.ActionsPartial || columns.RefreshFailed {
		t.Fatalf("old status columns: %+v, %v", columns, err)
	}
	if err := readonly.Close(); err != nil {
		t.Fatal(err)
	}
	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if columns, err := MjToolActionStatus(conn); err != nil || !columns.RefreshFailed || !columns.ActionsPartial {
		t.Fatalf("upgraded schema: columns=%+v err=%v", columns, err)
	}
	var failed int
	if err := conn.QueryRow(`SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1`, session.ID).Scan(&failed); err != nil || failed != 0 {
		t.Fatalf("upgrade default: failed=%d err=%v", failed, err)
	}
	session.ActionsPartial = true
	indexActionTestSession(t, conn, session, session.Path, ToolOutputModeFull)
	if err := archiveSession(conn, session.Path, session.ID); err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, `UPDATE mj_tool_actions_sessions SET refresh_failed=1`)
	mustExec(t, conn, `DROP TABLE msgs; DROP TABLE messages; DROP TABLE files`)
	if err := createCacheSchema(conn); err != nil {
		t.Fatal(err)
	}
	if err := rehydrateArchive(conn); err != nil {
		t.Fatal(err)
	}
	valid, err := queryBool(conn, `SELECT EXISTS (SELECT 1 FROM files f JOIN mj_tool_actions_sessions w ON w.session_id=f.session_id WHERE f.session_id=?1 AND `+MjToolActionsValidConditionSQL("f", "w")+`)`, session.ID)
	if err != nil || !valid || actionCount(t, conn, session.ID) != 1 {
		t.Fatalf("archived evidence: valid=%t err=%v", valid, err)
	}
	if err := conn.QueryRow(`SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1`, session.ID).Scan(&failed); err != nil || failed != 1 {
		t.Fatalf("rebuild status: failed=%d err=%v", failed, err)
	}
	var partial int
	if err := conn.QueryRow(`SELECT actions_partial FROM mj_tool_actions_sessions WHERE session_id=?1`, session.ID).Scan(&partial); err != nil || partial != 1 {
		t.Fatalf("rebuild partial: %d, %v", partial, err)
	}
	observed, err := readKnownKey(conn, session.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreUnchanged(conn, []existingKey{observed}); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(`SELECT actions_partial FROM mj_tool_actions_sessions WHERE session_id=?1`, session.ID).Scan(&partial); err != nil || partial != 1 {
		t.Fatalf("restored partial: %d, %v", partial, err)
	}
	session.ActionsPartial = false
	indexActionTestSession(t, conn, session, session.Path, ToolOutputModeFull)
	if err := conn.QueryRow(`SELECT refresh_failed FROM mj_tool_actions_sessions WHERE session_id=?1`, session.ID).Scan(&failed); err != nil || failed != 0 {
		t.Fatalf("successful refresh: failed=%d err=%v", failed, err)
	}
	if err := conn.QueryRow(`SELECT actions_partial FROM mj_tool_actions_sessions WHERE session_id=?1`, session.ID).Scan(&partial); err != nil || partial != 0 {
		t.Fatalf("full refresh partial: %d, %v", partial, err)
	}
}

func TestSubagentSyncDeletesStaleActions(t *testing.T) {
	conn := openMemory(t)
	if err := createCacheSchema(conn); err != nil {
		t.Fatal(err)
	}
	session := actionTestSession("child", "/child")
	indexActionTestSession(t, conn, session, session.Path, ToolOutputModeSummary)
	session.Subagent = true
	indexActionTestSession(t, conn, session, session.Path, ToolOutputModeSummary)
	if actionCount(t, conn, session.ID) != 0 {
		t.Fatal("subagent actions were retained")
	}
	if err := conn.QueryRow("SELECT 1 FROM mj_tool_actions_sessions WHERE session_id = ?1", session.ID).Scan(new(int)); err != sql.ErrNoRows {
		t.Fatalf("subagent witness remains: %v", err)
	}
}

func standaloneArchiveForActionTest(t *testing.T, conn store.Queryer, key, sessionID string) {
	t.Helper()
	transcript := `[["user","run it"],["tool","foreign tool text"]]`
	if _, err := conn.Exec(`INSERT OR REPLACE INTO archive (
		session_id, path, mtime, size, tool, project, title, started, ended,
		msg_count, kind, transcript, touched, archived_at
	) SELECT session_id, path, mtime, size, tool, project, title, started, ended,
		msg_count, kind, ?2, '[]', datetime('now') FROM files WHERE path = ?1`, key, transcript); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("UPDATE files SET archived_at = datetime('now') WHERE path = ?1", key); err != nil {
		t.Fatal(err)
	}
}

func TestMjToolActionsRejectForeignArchiveWitnesses(t *testing.T) {
	t.Run("foreign rewrite archive and rehydrate", func(t *testing.T) {
		conn := openMemory(t)
		if err := createCacheSchema(conn); err != nil {
			t.Fatal(err)
		}
		session := actionTestSession("foreign-rehydrate", "/foreign/rehydrate")
		indexActionTestSession(t, conn, session, session.Path, ToolOutputModeSummary)
		mustExec(t, conn, "UPDATE files SET mtime = 99, size = 99, msg_count = 99 WHERE session_id = ?1", session.ID)
		standaloneArchiveForActionTest(t, conn, session.Path, session.ID)
		mustExec(t, conn, "DROP TABLE msgs; DROP TABLE messages; DROP TABLE files")
		if err := createCacheSchema(conn); err != nil {
			t.Fatal(err)
		}
		if err := rehydrateArchive(conn); err != nil {
			t.Fatal(err)
		}
		if actionCount(t, conn, session.ID) != 0 {
			t.Fatal("foreign rehydrate promoted stale actions")
		}
	})
	t.Run("foreign rewrite then Go archive", func(t *testing.T) {
		conn := openMemory(t)
		if err := createCacheSchema(conn); err != nil {
			t.Fatal(err)
		}
		session := actionTestSession("foreign-archive", "/foreign/archive")
		indexActionTestSession(t, conn, session, session.Path, ToolOutputModeSummary)
		mustExec(t, conn, "UPDATE files SET mtime = 99, size = 99, msg_count = 99 WHERE session_id = ?1", session.ID)
		if err := archiveSession(conn, session.Path, session.ID); err != nil {
			t.Fatal(err)
		}
		if actionCount(t, conn, session.ID) != 0 {
			t.Fatal("Go archive promoted stale actions")
		}
	})
	t.Run("unchanged standalone archive remains SQL valid", func(t *testing.T) {
		conn := openMemory(t)
		if err := createCacheSchema(conn); err != nil {
			t.Fatal(err)
		}
		session := actionTestSession("foreign-unchanged", "/foreign/unchanged")
		indexActionTestSession(t, conn, session, session.Path, ToolOutputModeSummary)
		standaloneArchiveForActionTest(t, conn, session.Path, session.ID)
		condition := MjToolActionsValidConditionSQL("f", "w")
		valid, err := queryBool(conn, `SELECT EXISTS(
			SELECT 1 FROM files f JOIN mj_tool_actions_sessions w ON w.session_id = f.session_id
			WHERE f.session_id = ?1 AND `+condition+`)`, session.ID)
		if err != nil || !valid {
			t.Fatalf("unchanged archived witness is invalid: %t, %v", valid, err)
		}
		restorable, err := archivedMjToolActionsWitnessCurrent(conn, session.Path)
		if err != nil || !restorable {
			t.Fatalf("unchanged archived witness cannot restore: %t, %v", restorable, err)
		}
		mustExec(t, conn, "UPDATE files SET msg_count = 99 WHERE session_id = ?1", session.ID)
		restorable, err = archivedMjToolActionsWitnessCurrent(conn, session.Path)
		if err != nil || restorable {
			t.Fatalf("mismatched archived witness can restore: %t, %v", restorable, err)
		}
	})
}

func TestStandaloneArchiveWitnessPromotion(t *testing.T) {
	for _, tc := range []struct {
		name           string
		rebuild, stale bool
	}{{"rehydrate", false, false}, {"rebuild", true, false}, {"rewritten", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(core.SessionIndexEnv, t.TempDir())
			conn, err := Open()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			session := actionTestSession("standalone", filepath.Join(t.TempDir(), "session"))
			indexActionTestSession(t, conn, session, session.Path, ToolOutputModeFull)
			if err := archiveSession(conn, session.Path, session.ID); err != nil {
				t.Fatal(err)
			}
			mustExec(t, conn, "UPDATE mj_tool_actions_sessions SET archived = 0")
			if tc.stale {
				mustExec(t, conn, "UPDATE files SET mtime = mtime + 1")
			}
			if tc.rebuild {
				mustExec(t, conn, "PRAGMA user_version = 8")
				if err := prepareIndex(conn, filepath.Join(t.TempDir(), "index.db")); err != nil {
					t.Fatal(err)
				}
			} else if err := rehydrateArchive(conn); err != nil {
				t.Fatal(err)
			}
			want := 1
			if tc.stale {
				want = 0
			}
			if got := actionCount(t, conn, session.ID); got != want {
				t.Fatalf("actions = %d, want %d", got, want)
			}
			if !tc.stale {
				var archived int
				if err := conn.QueryRow("SELECT archived FROM mj_tool_actions_sessions WHERE session_id=?1", session.ID).Scan(&archived); err != nil || archived != 1 {
					t.Fatalf("witness: %d %v", archived, err)
				}
			}
		})
	}
}

func TestArchivedWitnessRejectsStandaloneReplacement(t *testing.T) {
	for _, changed := range []string{"path", "mtime", "size"} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/rebuild=%t", changed, rebuild), func(t *testing.T) {
				t.Setenv(core.SessionIndexEnv, t.TempDir())
				conn, err := Open()
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				session := actionTestSession("replacement", "/original")
				indexActionTestSession(t, conn, session, session.Path, ToolOutputModeFull)
				if err := archiveSession(conn, session.Path, session.ID); err != nil {
					t.Fatal(err)
				}
				// A standalone writer restores, rewrites the same number of
				// messages, and archives without updating Mjolnir's witness.
				mustExec(t, conn, `DELETE FROM archive WHERE session_id=?1`, session.ID)
				mustExec(t, conn, `UPDATE files SET archived_at=NULL WHERE session_id=?1`, session.ID)
				key := session.Path
				switch changed {
				case "path":
					key = "/replacement"
					mustExec(t, conn, `UPDATE files SET path=?2 WHERE session_id=?1`, session.ID, key)
				case "mtime":
					mustExec(t, conn, `UPDATE files SET mtime=mtime+1 WHERE session_id=?1`, session.ID)
				case "size":
					mustExec(t, conn, `UPDATE files SET size=size+1 WHERE session_id=?1`, session.ID)
				}
				standaloneArchiveForActionTest(t, conn, key, session.ID)
				valid, err := queryBool(conn, `SELECT EXISTS (SELECT 1 FROM files f JOIN mj_tool_actions_sessions w ON w.session_id=f.session_id WHERE f.session_id=?1 AND `+MjToolActionsValidConditionSQL("f", "w")+`)`, session.ID)
				if err != nil || valid {
					t.Fatalf("replacement witness valid=%v err=%v", valid, err)
				}
				if rebuild {
					mustExec(t, conn, `PRAGMA user_version = 8`)
					if err := prepareIndex(conn, filepath.Join(t.TempDir(), "index.db")); err != nil {
						t.Fatal(err)
					}
				} else if err := rehydrateArchive(conn); err != nil {
					t.Fatal(err)
				}
				if got := actionCount(t, conn, session.ID); got != 0 {
					t.Fatalf("stale actions retained: %d", got)
				}
			})
		}
	}
}

func TestArchivedWitnessRehydratedCacheMetadata(t *testing.T) {
	for _, stale := range []bool{false, true} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("stale=%t/rebuild=%t", stale, rebuild), func(t *testing.T) {
				t.Setenv(core.SessionIndexEnv, t.TempDir())
				conn, err := Open()
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				session := actionTestSession("cache", "/cache")
				indexActionTestSession(t, conn, session, session.Path, ToolOutputModeFull)
				if err := archiveSession(conn, session.Path, session.ID); err != nil {
					t.Fatal(err)
				}
				if stale {
					mustExec(t, conn, `UPDATE files SET mtime=mtime+1 WHERE session_id=?1`, session.ID)
				}
				if rebuild {
					mustExec(t, conn, `PRAGMA user_version = 8`)
					if err := prepareIndex(conn, filepath.Join(t.TempDir(), "index.db")); err != nil {
						t.Fatal(err)
					}
				} else if err := rehydrateArchive(conn); err != nil {
					t.Fatal(err)
				}
				if err := rehydrateArchive(conn); err != nil {
					t.Fatal(err)
				}
				want := 1
				if stale {
					want = 0
				}
				if got := actionCount(t, conn, session.ID); got != want {
					t.Fatalf("actions=%d want %d", got, want)
				}
				if !stale {
					valid, err := queryBool(conn, `SELECT EXISTS (SELECT 1 FROM files f JOIN mj_tool_actions_sessions w ON w.session_id=f.session_id WHERE f.session_id=?1 AND `+MjToolActionsValidConditionSQL("f", "w")+`)`, session.ID)
					if err != nil || !valid {
						t.Fatalf("zeroed cache witness valid=%v err=%v", valid, err)
					}
					fast, err := archivedMjToolActionsWitnessCurrent(conn, session.Path)
					if err != nil || fast {
						t.Fatalf("zeroed cache fast restore=%v err=%v", fast, err)
					}
				}
			})
		}
	}
}

func TestSubagentWitnessIsCurrentWithoutActions(t *testing.T) {
	conn := openMemory(t)
	if err := createCacheSchema(conn); err != nil {
		t.Fatal(err)
	}
	session := actionTestSession("sub", "/sub")
	session.Subagent = true
	indexActionTestSession(t, conn, session, session.Path, ToolOutputModeFull)
	previous := &existingKey{key: session.Path, state: rowState{mtime: 10, size: 0}}
	cutoff := int64(100)
	parse, err := needsParse(conn, nil, session.Path, 10, previous, &cutoff)
	if err != nil || parse {
		t.Fatalf("unchanged subagent needs parse = %v, %v", parse, err)
	}
	current, err := liveMjToolActionsWitnessCurrent(conn, session.Path)
	if err != nil || !current {
		t.Fatalf("live = %v, %v", current, err)
	}
	mustExec(t, conn, "UPDATE files SET archived_at = 'now'")
	current, err = archivedMjToolActionsWitnessCurrent(conn, session.Path)
	if err != nil || !current {
		t.Fatalf("archive = %v, %v", current, err)
	}
}
