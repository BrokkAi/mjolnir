package history

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const grokPollID = "11111111-2222-3333-4444-555555555555"

// grokPollLegacy writes a 1.0 session: `sessions/<cwd>/<uuid>`.
func grokPollLegacy(t *testing.T, home, prompt string) {
	t.Helper()
	dir := filepath.Join(home, "sessions", "%2Frepo", grokPollID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	history := fmt.Sprintf("{\"type\":\"user\",\"content\":%q}\n{\"type\":\"assistant\",\"content\":\"legacy answer\"}\n", prompt)
	for name, body := range map[string]string{"chat_history.jsonl": history, "summary.json": `{"info":{"cwd":"/repo"}}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// grokPollHost is a 2.0 session: `agent-host/sessions/<uuid>` with a
// `meta.json` and a write-ahead-log `session.sqlite`.
type grokPollHost struct {
	dir string
	db  *sql.DB
}

func newGrokPollHost(t *testing.T, home string, turns ...string) *grokPollHost {
	t.Helper()
	dir := filepath.Join(home, "agent-host", "sessions", grokPollID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", core.SQLiteFileURI(filepath.Join(dir, "session.sqlite"), "_pragma=journal_mode(wal)&_pragma=wal_autocheckpoint(0)"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	for _, statement := range []string{
		"CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)",
		"CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)",
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	host := &grokPollHost{dir: dir, db: db}
	root := host.setTurns(t, turns...)
	meta := fmt.Sprintf(`{"schemaVersion":1,"sessionId":%q,"createdAtMs":1798818870671,"updatedAtMs":1798818873672,"title":"Migrated","workspacePaths":["/repo"],"latestRootBlobIdHex":%q}`, grokPollID, root)
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	return host
}

// setTurns commits a conversation of one prompt and one answer per turn.
func (h *grokPollHost) setTurns(t *testing.T, turns ...string) string {
	t.Helper()
	var root []byte
	put := func(key string, value []byte) {
		if _, err := h.db.Exec("INSERT INTO cursorDiskKV(key, value) VALUES (?1, ?2)", "agentKv:blob:"+key, value); err != nil {
			t.Fatal(err)
		}
	}
	for _, turn := range turns {
		for _, message := range []map[string]any{
			{"role": "user", "content": []any{map[string]any{"type": "text", "text": "<user_query>\n" + turn + "\n</user_query>"}}},
			{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "answer " + turn}}},
		} {
			value, err := json.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(value)
			put(hex.EncodeToString(sum[:]), value)
			root = append(append(root, 0x0a, 0x20), sum[:]...)
		}
	}
	sum := sha256.Sum256(root)
	id := hex.EncodeToString(sum[:])
	put(id, root)
	manifest := fmt.Sprintf(`{"manifestVersion":1,"sessionId":%q,"latestRootBlobIdHex":%q}`, grokPollID, id)
	if _, err := h.db.Exec("INSERT INTO ItemTable(key, value) VALUES ('agentHost:sessionManifest', ?1)", []byte(manifest)); err != nil {
		t.Fatal(err)
	}
	return id
}

type grokPollRow struct {
	root, token string
	archived    bool
	texts       string
}

// grokPollIndexed is the one indexed row for the test session, or nil.
func grokPollIndexed(t *testing.T, db *store.Connection) *grokPollRow {
	t.Helper()
	id := store.NativeHistoryID(core.HarnessKindGrok.ID(), grokPollID)
	var n int
	if err := db.QueryRow("SELECT count(*) FROM history_sessions WHERE native_id = ?1", grokPollID).Scan(&n); err != nil || n > 1 {
		t.Fatalf("rows for one native session: %d, %v", n, err)
	}
	if n == 0 {
		return nil
	}
	var row grokPollRow
	var archived *int64
	if err := db.QueryRow("SELECT root_key, change_token, archived_at_ms FROM history_sessions WHERE session_id = ?1", id).Scan(&row.root, &row.token, &archived); err != nil {
		t.Fatal(err)
	}
	row.archived = archived != nil
	var texts *string
	if err := db.QueryRow("SELECT group_concat(text, '|') FROM (SELECT text FROM history_messages WHERE session_id = ?1 ORDER BY sort_pos)", id).Scan(&texts); err != nil {
		t.Fatal(err)
	}
	if texts != nil {
		row.texts = *texts
	}
	return &row
}

func grokPollConfig(home string) *core.Config {
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"grok": core.NewHarnessProfile(core.HarnessKindGrok, home)}
	return &config
}

func TestGrokPollFollowsMigrationFromLegacyToAgentHost(t *testing.T) {
	db := isolatedHistory(t)
	home := t.TempDir()
	config := grokPollConfig(home)
	poll := func() error { return pollAdapters(t.Context(), nativeAdapters(config)) }
	mustPoll := func() {
		t.Helper()
		if err := poll(); err != nil {
			t.Fatal(err)
		}
	}

	// A 1.0 session is indexed from the legacy store.
	grokPollLegacy(t, home, "legacy prompt")
	mustPoll()
	row := grokPollIndexed(t, db)
	if row == nil || !strings.HasPrefix(row.root, "*nativeparser.GrokBuild/") || row.texts != "legacy prompt|legacy answer" {
		t.Fatalf("legacy row: %+v", row)
	}

	// Grok 2.0 migrates it and leaves the 1.0 copy behind. The 2.0 store
	// takes the session over without a second row.
	host := newGrokPollHost(t, home, "T1")
	mustPoll()
	row = grokPollIndexed(t, db)
	if row == nil || !strings.HasPrefix(row.root, "*nativeparser.GrokBuildAgentHost/") || row.texts != "T1|answer T1" {
		t.Fatalf("migrated row: %+v", row)
	}

	// Nothing changed: the row stays as it is, and the surviving 1.0 copy does
	// not take it back.
	settled := *row
	mustPoll()
	if row = grokPollIndexed(t, db); row == nil || *row != settled {
		t.Fatalf("unchanged poll rewrote the row: %+v -> %v", settled, row)
	}

	// A turn committed to the write-ahead log only.
	host.setTurns(t, "T1", "T2")
	if info, err := os.Stat(filepath.Join(host.dir, "session.sqlite-wal")); err != nil || info.Size() == 0 {
		t.Fatalf("the turn did not go through the write-ahead log: %v", err)
	}
	mustPoll()
	row = grokPollIndexed(t, db)
	if row == nil || row.token == settled.token || row.texts != "T1|answer T1|T2|answer T2" {
		t.Fatalf("appended row: %+v", row)
	}

	// Removing the whole 1.0 store is not a missing inventory.
	if err := os.RemoveAll(filepath.Join(home, "sessions")); err != nil {
		t.Fatal(err)
	}
	mustPoll()
	if row = grokPollIndexed(t, db); row == nil || row.archived || row.texts != "T1|answer T1|T2|answer T2" {
		t.Fatalf("row after the 1.0 store left: %+v", row)
	}

	// A damaged database fails the poll and keeps the last good row.
	good := *row
	host.db.Close()
	for _, suffix := range []string{"-wal", "-shm"} {
		os.Remove(filepath.Join(host.dir, "session.sqlite"+suffix))
	}
	if err := os.WriteFile(filepath.Join(host.dir, "session.sqlite"), []byte(strings.Repeat("not a database ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := poll(); err == nil || !strings.Contains(err.Error(), grokPollID) {
		t.Fatalf("damaged database: %v", err)
	}
	if row = grokPollIndexed(t, db); row == nil || row.archived || row.texts != good.texts {
		t.Fatalf("row after the damage: %+v", row)
	}

	// Deleting the session from the 2.0 store archives it.
	if err := os.RemoveAll(host.dir); err != nil {
		t.Fatal(err)
	}
	mustPoll()
	if row = grokPollIndexed(t, db); row == nil || !row.archived {
		t.Fatalf("row after the session was deleted: %+v", row)
	}
}

// Losing one or both backing files from an indexed 2.0 session directory must
// keep the 2.0 row intact (neither archived nor replaced by a stale legacy
// shadow) and report the poll failure.
func TestGrokPollPreservesIndexedHistoryWhenAgentHostFilesDisappear(t *testing.T) {
	for _, tc := range []struct {
		name         string
		removeFiles  []string
		removeLegacy bool
	}{
		{"missing meta.json beside legacy shadow", []string{"meta.json"}, false},
		{"missing session.sqlite without shadow", []string{"session.sqlite"}, true},
		{"empty directory beside legacy shadow", []string{"meta.json", "session.sqlite"}, false},
		{"empty directory without shadow", []string{"meta.json", "session.sqlite"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := isolatedHistory(t)
			home := t.TempDir()
			config := grokPollConfig(home)
			grokPollLegacy(t, home, "legacy prompt")
			host := newGrokPollHost(t, home, "T1")
			if tc.removeLegacy {
				if err := os.RemoveAll(filepath.Join(home, "sessions")); err != nil {
					t.Fatal(err)
				}
			}
			if err := pollAdapters(t.Context(), nativeAdapters(config)); err != nil {
				t.Fatal(err)
			}
			before := grokPollIndexed(t, db)
			if before == nil || before.texts != "T1|answer T1" {
				t.Fatalf("initial 2.0 row: %+v", before)
			}
			host.db.Close()
			for _, file := range tc.removeFiles {
				if file == "session.sqlite" {
					for _, suffix := range []string{"-wal", "-shm"} {
						os.Remove(filepath.Join(host.dir, "session.sqlite"+suffix))
					}
				}
				if err := os.Remove(filepath.Join(host.dir, file)); err != nil {
					t.Fatal(err)
				}
			}
			if err := pollAdapters(t.Context(), nativeAdapters(config)); err == nil || !strings.Contains(err.Error(), grokPollID) {
				t.Fatalf("missing %v should fail poll, got: %v", tc.removeFiles, err)
			}
			after := grokPollIndexed(t, db)
			if after == nil || after.archived || after.texts != before.texts || !strings.HasPrefix(after.root, "*nativeparser.GrokBuildAgentHost/") {
				t.Fatalf("indexed 2.0 row was lost or overwritten: before=%+v after=%+v", before, after)
			}
		})
	}
}

// Once a session has been indexed from Grok 2.0, its surviving legacy 1.0
// shadow must never overwrite it during a root outage or after the 2.0
// session is deleted and archived, while restoring the 2.0 files reactivates it.
func TestGrokPollKeepsAgentHostProvenanceAcrossRootOutageDeletionAndReactivation(t *testing.T) {
	db := isolatedHistory(t)
	home := t.TempDir()
	config := grokPollConfig(home)
	poll := func() error { return pollAdapters(t.Context(), nativeAdapters(config)) }

	grokPollLegacy(t, home, "legacy prompt")
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	host := newGrokPollHost(t, home, "T1")
	host.setTurns(t, "T1", "T2")
	host.db.Close()
	if err := poll(); err != nil {
		t.Fatal(err)
	}
	active := grokPollIndexed(t, db)
	if active == nil || active.archived || active.texts != "T1|answer T1|T2|answer T2" || !strings.HasPrefix(active.root, "*nativeparser.GrokBuildAgentHost/") {
		t.Fatalf("migrated row: %+v", active)
	}

	// Whole 2.0 root vanishes temporarily while legacy survives: poll errors
	// and keeps the active 2.0 row unchanged.
	agentHostRoot := filepath.Join(home, "agent-host", "sessions")
	offlineRoot := agentHostRoot + "-offline"
	if err := os.Rename(agentHostRoot, offlineRoot); err != nil {
		t.Fatal(err)
	}
	if err := poll(); err == nil || !strings.Contains(err.Error(), "incomplete native inventory") {
		t.Fatalf("whole root outage: %v", err)
	}
	if row := grokPollIndexed(t, db); row == nil || *row != *active {
		t.Fatalf("row changed during whole root outage: want %+v, got %+v", active, row)
	}

	// Restore root, then remove just the 2.0 session directory while keeping
	// the legacy copy on disk. Two consecutive polls must archive and keep the
	// 2.0 transcript without reverting to legacy.
	if err := os.Rename(offlineRoot, agentHostRoot); err != nil {
		t.Fatal(err)
	}
	backupSession := filepath.Join(t.TempDir(), grokPollID)
	if err := os.Rename(host.dir, backupSession); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 2; pass++ {
		if err := poll(); err != nil {
			t.Fatalf("post-delete poll %d: %v", pass, err)
		}
		row := grokPollIndexed(t, db)
		if row == nil || !row.archived || row.texts != active.texts || row.root != active.root {
			t.Fatalf("post-delete poll %d reverted or lost 2.0 row: %+v", pass, row)
		}
	}

	// Restoring the exact same 2.0 files (same token) unarchives the row.
	if err := os.Rename(backupSession, host.dir); err != nil {
		t.Fatal(err)
	}
	if err := poll(); err != nil {
		t.Fatalf("reactivation poll: %v", err)
	}
	if row := grokPollIndexed(t, db); row == nil || row.archived || row.texts != active.texts || row.root != active.root {
		t.Fatalf("reactivated row: %+v", row)
	}
}

// Across multiple configured Grok homes, every 2.0 store must run before any
// 1.0 store so an earlier profile's legacy shadow cannot beat a later
// profile's 2.0 copy while a distinct legacy-only session still indexes.
func TestGrokPollOrdersAllAgentHostHomesBeforeLegacyHomes(t *testing.T) {
	db := isolatedHistory(t)
	homeA := t.TempDir()
	homeB := t.TempDir()
	grokPollLegacy(t, homeA, "stale legacy duplicate")
	const legacyOnlyID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	legacyOnlyDir := filepath.Join(homeA, "sessions", "%2Frepo", legacyOnlyID)
	if err := os.MkdirAll(legacyOnlyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"chat_history.jsonl": "{\"type\":\"user\",\"content\":\"only legacy\"}\n{\"type\":\"assistant\",\"content\":\"legacy reply\"}\n",
		"summary.json":       `{"info":{"cwd":"/repo"}}`,
	} {
		if err := os.WriteFile(filepath.Join(legacyOnlyDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	newGrokPollHost(t, homeB, "home B v2 turn")

	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{
		"grok-a": core.NewHarnessProfile(core.HarnessKindGrok, homeA),
		"grok-b": core.NewHarnessProfile(core.HarnessKindGrok, homeB),
	}
	if err := pollAdapters(t.Context(), nativeAdapters(&config)); err != nil {
		t.Fatal(err)
	}
	shared := grokPollIndexed(t, db)
	if shared == nil || shared.archived || shared.texts != "home B v2 turn|answer home B v2 turn" || !strings.HasPrefix(shared.root, "*nativeparser.GrokBuildAgentHost/") {
		t.Fatalf("shared session should come from homeB 2.0 store: %+v", shared)
	}
	legacyOnlyRowID := store.NativeHistoryID(core.HarnessKindGrok.ID(), legacyOnlyID)
	var texts string
	if err := db.QueryRow("SELECT group_concat(text, '|') FROM (SELECT text FROM history_messages WHERE session_id = ?1 ORDER BY sort_pos)", legacyOnlyRowID).Scan(&texts); err != nil || texts != "only legacy|legacy reply" {
		t.Fatalf("distinct legacy-only session: texts=%q err=%v", texts, err)
	}
}

// The 1.0 store can disappear in the same interval in which Grok migrated all
// of its sessions. The 2.0 poll has taken them over by then.
func TestGrokPollAcceptsLegacyStoreRemovedAfterMigrationBetweenPolls(t *testing.T) {
	db := isolatedHistory(t)
	home := t.TempDir()
	config := grokPollConfig(home)
	grokPollLegacy(t, home, "legacy prompt")
	if err := pollAdapters(t.Context(), nativeAdapters(config)); err != nil {
		t.Fatal(err)
	}
	newGrokPollHost(t, home, "T1")
	if err := os.RemoveAll(filepath.Join(home, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := pollAdapters(t.Context(), nativeAdapters(config)); err != nil {
		t.Fatalf("migrated store reported as incomplete: %v", err)
	}
	if row := grokPollIndexed(t, db); row == nil || row.archived || row.texts != "T1|answer T1" {
		t.Fatalf("row: %+v", row)
	}
}

// With neither store present, for example an unmounted disk, nothing has
// claimed the indexed session and the gap must still be reported.
func TestGrokPollReportsStoreThatVanishedWithoutAMigration(t *testing.T) {
	db := isolatedHistory(t)
	home := t.TempDir()
	config := grokPollConfig(home)
	grokPollLegacy(t, home, "legacy prompt")
	if err := pollAdapters(t.Context(), nativeAdapters(config)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(home, "sessions")); err != nil {
		t.Fatal(err)
	}
	if err := pollAdapters(t.Context(), nativeAdapters(config)); err == nil || !strings.Contains(err.Error(), "incomplete native inventory") {
		t.Fatalf("vanished store: %v", err)
	}
	if row := grokPollIndexed(t, db); row == nil || row.archived {
		t.Fatalf("row after the store vanished: %+v", row)
	}
}
