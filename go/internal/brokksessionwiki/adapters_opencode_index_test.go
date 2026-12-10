// Port of brokk-sessionwiki 0.34.30 tests/opencode_bounded.rs,
// tests/opencode_next_db.rs and tests/opencode_sqlite.rs.
//
// The Rust tests of the last two run the standalone `sessionwiki sync --tool
// opencode` binary and read its stderr. This package has no such binary, so
// they call what `sync` calls: `Open` and `SyncWith` over `Named("opencode")`.
// The `[opencode] indexed N/N` line `sync` prints is not reproducible here
// (`SyncWith` does not print), so they assert the indexed rows it counts.
// `index::note_for` and `index::set_note` are not part of the Go package;
// the test calls their SQL.
//
// Rust serializes these tests with a mutex because they set process-wide
// environment variables; here `t.Setenv` does, and it forbids parallel tests.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// ocIndexSync is `sessionwiki sync --tool opencode` (or the bounded variant
// when since is set) against the index named by SESSIONWIKI_DATA.
func ocIndexSync(t testing.TB, conn *store.Connection, since *int64) {
	t.Helper()
	if err := SyncWith(conn, Named("opencode"), since); err != nil {
		t.Fatal(err)
	}
}

func ocIndexOpen(t testing.TB) *store.Connection {
	t.Helper()
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// ocRFC3339 is chrono's `DateTime::to_rfc3339` for a whole-second UTC time.
// ocMkdirParent is `create_dir_all(path.parent())`.
func ocMkdirParent(t testing.TB, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
}

func ocRFC3339(millis int64) string {
	return ocTestMillis(millis).Format("2006-01-02T15:04:05-07:00")
}

func TestBoundedSyncUsesActivityDatesInsteadOfSchemaTaggedTokens(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	db := filepath.Join(data, "opencode/opencode.db")
	ocMkdirParent(t, db) // std::fs::create_dir_all(db.parent())
	source := ocTestOpen(t, db)
	ocTestExec(t, source, ocTestV2(t))
	ocTestExec(t, source, "INSERT INTO session_v2 VALUES('recent',NULL,'p','/work','Recent',1800000060000,1800000060000)")
	t.Setenv("XDG_DATA_HOME", data)
	t.Setenv("OPENCODE_DB", db)
	t.Setenv("SESSIONWIKI_DATA", filepath.Join(dir, "index"))
	conn := ocIndexOpen(t)
	since := int64(1800000000)
	ocIndexSync(t, conn, &since)
	titles := ocTestStrings(t, conn, "SELECT title FROM files WHERE tool='opencode'")
	if want := []string{"Recent"}; !reflect.DeepEqual(titles, want) {
		t.Fatalf("got %v, want %v", titles, want)
	}
}

func ocTestStrings(t testing.TB, conn *store.Connection, query string) []string {
	t.Helper()
	rows, err := conn.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFullAndBoundedSyncRefreshShellCompletionFromTheMessageWatermark(t *testing.T) {
	const started int64 = 1_718_630_510_000
	const completed int64 = 1_718_630_520_000
	for _, since := range []*int64{nil, ocInt64(completed / 1000)} {
		dir := t.TempDir()
		data := filepath.Join(dir, "data")
		db := filepath.Join(data, "opencode/opencode.db")
		ocMkdirParent(t, db) // std::fs::create_dir_all(db.parent())
		source := ocTestOpen(t, db)
		ocTestExec(t, source, ocTestV2(t))
		ocTestExec(t, source,
			`INSERT INTO session_message
             VALUES('shell-row','ses_v2_sanitized_001','shell',5,?1,?1,?2)`,
			started, `{"shellID":"shell1","command":"make verify","status":"running"}`)
		t.Setenv("XDG_DATA_HOME", data)
		t.Setenv("OPENCODE_DB", db)
		t.Setenv("SESSIONWIKI_DATA", filepath.Join(dir, "index"))
		indexed := ocIndexOpen(t)
		if _, err := SetToolOutputMode(indexed, ToolOutputModeFull); err != nil {
			t.Fatal(err)
		}
		ocIndexSync(t, indexed, nil)

		var key string
		if err := indexed.QueryRow("SELECT path FROM files").Scan(&key); err != nil {
			t.Fatal(err)
		}
		readIndexedShell := func() (ended, text string, fullText *string) {
			t.Helper()
			err := indexed.QueryRow(
				`SELECT f.ended, m.text, m.full_text FROM files AS f
                 JOIN messages AS m ON m.session_id = f.session_id
                 WHERE m.role='tool' AND m.text LIKE '%make verify%'`).Scan(&ended, &text, &fullText)
			if err != nil {
				t.Fatal(err)
			}
			return ended, text, fullText
		}
		ended, shell, output := readIndexedShell()
		if ended != ocRFC3339(started) {
			t.Fatalf("got %q, want %q", ended, ocRFC3339(started))
		}
		if !strings.HasSuffix(shell, "⇒ pending") {
			t.Fatalf("got %q", shell)
		}
		if output != nil {
			t.Fatalf("got %q", *output)
		}

		completedShell := museJSON(t, map[string]any{
			"shellID": "shell1", "command": "make verify", "status": "exited", "exit": 0,
			"output": map[string]any{"output": "verification complete"},
		})
		ocTestExec(t, source, "UPDATE session_message SET time_updated=?1, data=?2 WHERE id='shell-row'", completed, completedShell)

		adapter := ByName("opencode")
		if adapter == nil {
			t.Fatal("the opencode adapter is registered")
		}
		if got, ok := adapter.ModifiedAt(key); !ok || !got.Equal(ocTestMillis(completed)) {
			t.Fatalf("got %v, %v", got, ok)
		}
		parsed, err := adapter.ParseKey(key)
		if err != nil {
			t.Fatal(err)
		}
		if parsed.Ended == nil || !parsed.Ended.Equal(ocTestMillis(completed)) {
			t.Fatalf("got %v", parsed.Ended)
		}
		ocIndexSync(t, indexed, since)

		ended, shell, output = readIndexedShell()
		if ended != ocRFC3339(completed) {
			t.Fatalf("got %q, want %q", ended, ocRFC3339(completed))
		}
		if !strings.HasSuffix(shell, "⇒ ok · 1 line") {
			t.Fatalf("got %q", shell)
		}
		if output == nil || *output != "verification complete" {
			t.Fatalf("got %v", output)
		}
	}
}

func ocInt64(value int64) *int64 { return &value }

// ocNextV1Schema is V1_SCHEMA of opencode_next_db.rs.
const ocNextV1Schema = `
    CREATE TABLE project(id TEXT PRIMARY KEY, worktree TEXT);
    CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT, project_id TEXT,
        directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
    CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, data TEXT);
    CREATE TABLE part(id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT,
        time_created INTEGER, data TEXT);`

func ocNextV1DB(t testing.TB, path, session, text string) {
	t.Helper()
	conn := ocTestOpen(t, path)
	ocTestExec(t, conn, ocNextV1Schema)
	ocTestExec(t, conn,
		`INSERT INTO session VALUES (?1, NULL, 'p1', '/home/dev/app', 'Add retry',
             1718630400000, 1718630500000)`, session)
	ocTestExec(t, conn, `INSERT INTO message VALUES ('m1', ?1, 1718630400000, '{"role":"user"}')`, session)
	ocTestExec(t, conn, "INSERT INTO part VALUES ('pa', 'm1', ?1, 1718630400000, ?2)",
		session, museJSON(t, map[string]any{"type": "text", "text": text}))
}

// ocNextDB is the layout OpenCode's migration recognises as a v2 pre-release
// database: `project`, `session` and `session_message`, and no v1 `message`
// table.
func ocNextDB(t testing.TB, path string) {
	t.Helper()
	conn := ocTestOpen(t, path)
	ocTestExec(t, conn,
		`CREATE TABLE project(id TEXT PRIMARY KEY, worktree TEXT);
         CREATE TABLE session(id TEXT PRIMARY KEY, project_id TEXT, directory TEXT,
             title TEXT, time_created INTEGER, time_updated INTEGER);
         CREATE TABLE session_message(id TEXT PRIMARY KEY, session_id TEXT, type TEXT,
             time_created INTEGER, time_updated INTEGER, data TEXT);
         INSERT INTO project VALUES ('p1', '/home/dev/app');
         INSERT INTO session VALUES ('ses_next', 'p1', '/home/dev/app', 'Imported',
             1718630400000, 1718630500000);
         INSERT INTO session_message VALUES ('sm1', 'ses_next', 'user',
             1718630400000, 1718630400000, '{}');`)
}

// ocNextSync is the test's `sync(home, data)`: the sync command under a
// cleared environment of HOME, XDG_DATA_HOME and SESSIONWIKI_DATA only, then
// the number of opencode rows it indexed. The sync reads every tool's store,
// so the home is USERPROFILE too: Windows takes the home from there, and the
// sync must not read the account's real stores.
func ocNextSync(t testing.TB, home, data string) int64 {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "share"))
	t.Setenv("SESSIONWIKI_DATA", data)
	ocUnsetenv(t, "OPENCODE_DB")
	conn := ocIndexOpen(t)
	ocIndexSync(t, conn, nil)
	return ocTestCount(t, conn, "SELECT count(*) FROM files WHERE tool='opencode'")
}

func TestTheV2PrereleaseDatabaseIsNotReadAsAV1Channel(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	dir := filepath.Join(home, "share", "opencode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ocNextV1DB(t, filepath.Join(dir, "opencode.db"), "ses_main", "add retry to the client")
	// OpenCode 2.1.1 adds the v2 tables to `opencode.db` next to the v1 ones,
	// so the layout alone does not tell the two files apart.
	ocTestExec(t, ocTestOpen(t, filepath.Join(dir, "opencode.db")),
		`CREATE TABLE session_message(id TEXT PRIMARY KEY, session_id TEXT, type TEXT,
             time_created INTEGER, time_updated INTEGER, data TEXT);`)
	ocNextDB(t, filepath.Join(dir, "opencode-next.db"))

	// `[opencode] indexed 1/1`: one session indexed, none failed to parse.
	if got := ocNextSync(t, home, filepath.Join(root, "data")); got != 1 {
		t.Fatalf("indexed %d sessions, want 1", got)
	}
}

// Only a file with the pre-release layout is skipped, as OpenCode itself only
// imports one with that layout. A v1 database under the same name is read.
func TestAV1DatabaseNamedOpencodeNextIsStillRead(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	dir := filepath.Join(home, "share", "opencode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ocNextV1DB(t, filepath.Join(dir, "opencode.db"), "ses_main", "add retry to the client")
	ocNextV1DB(t, filepath.Join(dir, "opencode-next.db"), "ses_channel", "rename the flag")

	// `[opencode] indexed 2/2`.
	if got := ocNextSync(t, home, filepath.Join(root, "data")); got != 2 {
		t.Fatalf("indexed %d sessions, want 2", got)
	}
}

// Real CLI sync must preserve cached sessions after partial SQL discovery.

// ocCLISync is `sync(home, db, cache)` of opencode_sqlite.rs.
func ocCLISync(t testing.TB, home, db, cache string) {
	t.Helper()
	t.Setenv("OPENCODE_DB", db)
	t.Setenv("XDG_DATA_HOME", home)
	t.Setenv("SESSIONWIKI_DATA", cache)
	ocUnsetenv(t, "SESSIONWIKI_NO_ARCHIVE")
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ocIndexSync(t, conn, nil)
}

// ocUnsetenv is `env_remove`: the variable is absent, not empty, for the rest
// of the test.
func ocUnsetenv(t testing.TB, key string) {
	t.Helper()
	t.Setenv(key, "") // registers the restore of the original value
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

type ocCachedRow struct {
	title    string
	archived bool
}

func ocCachedRows(t testing.TB, cache string) []ocCachedRow {
	t.Helper()
	conn, err := store.OpenConnection(filepath.Join(cache, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rows, err := conn.Query("SELECT title, archived_at IS NOT NULL FROM files WHERE tool='opencode' ORDER BY title")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []ocCachedRow{}
	for rows.Next() {
		var row ocCachedRow
		if err := rows.Scan(&row.title, &row.archived); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPartialSQLDiscoveryPreservesLiveSessionsAndCleanDeletionStillArchives(t *testing.T) {
	for _, fault := range []string{"row", "sql"} {
		dir := t.TempDir()
		home := filepath.Join(dir, "data")
		db := filepath.Join(home, "opencode/opencode.db")
		cache := filepath.Join(dir, "cache")
		ocMkdirParent(t, db) // std::fs::create_dir_all(db.parent())
		conn := ocTestOpen(t, db)
		ocTestExec(t, conn, ocTestV2(t))
		ocTestExec(t, conn, ocTestV1(t))
		ocCLISync(t, home, db, cache)
		initial := ocCachedRows(t, cache)
		if len(initial) != 2 {
			t.Fatalf("%s: got %v", fault, initial)
		}
		for _, row := range initial {
			if row.archived {
				t.Fatalf("%s: %v is archived", fault, row)
			}
		}
		// One source disappears while the remaining schema cannot be scanned.
		ocTestExec(t, conn, "DELETE FROM session_v2")
		breakSQL, repairSQL := "ALTER TABLE session RENAME COLUMN time_updated TO broken", "ALTER TABLE session RENAME COLUMN broken TO time_updated"
		if fault == "row" {
			breakSQL, repairSQL = "UPDATE session SET time_updated='bad timestamp'", "UPDATE session SET time_updated=2000"
		}
		ocTestExec(t, conn, breakSQL)
		ocCLISync(t, home, db, cache)
		if got := ocCachedRows(t, cache); !reflect.DeepEqual(got, initial) {
			t.Fatalf("%s: partial inventory must preserve both cached sessions: got %v, want %v", fault, got, initial)
		}
		ocTestExec(t, conn, repairSQL)
		ocCLISync(t, home, db, cache)
		want := []ocCachedRow{{"Legacy title", false}, {"Migrate authentication to JWT", true}}
		if got := ocCachedRows(t, cache); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: real deletion is archived after a clean scan: got %v, want %v", fault, got, want)
		}
	}
}

// ocSetNote is `index::set_note`.
func ocSetNote(t testing.TB, conn *store.Connection, sessionID, note string) {
	t.Helper()
	ocTestExec(t, conn,
		`INSERT OR REPLACE INTO notes(session_id, note, updated)
         VALUES (?1, ?2, datetime('now'))`, sessionID, note)
}

// ocNoteFor is `index::note_for`.
func ocNoteFor(conn *store.Connection, sessionID string) *string {
	var note string
	if err := conn.QueryRow("SELECT note FROM notes WHERE session_id = ?1", sessionID).Scan(&note); err != nil {
		return nil
	}
	return &note
}

func ocSearchCount(t testing.TB, conn *store.Connection, query string) int {
	t.Helper()
	hits, err := SearchWithRoles(conn, query, 10, musePtr("opencode"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return len(hits)
}

func TestSwitchingSchemaWithIdenticalTimestampsRefreshesContentAndPreservesIdentity(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "data")
	db := filepath.Join(home, "opencode/opencode.db")
	cache := filepath.Join(dir, "cache")
	ocMkdirParent(t, db) // std::fs::create_dir_all(db.parent())
	conn := ocTestOpen(t, db)
	ocTestExec(t, conn, ocTestV1(t))
	ocCLISync(t, home, db, cache)
	indexed, err := store.OpenConnection(filepath.Join(cache, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer indexed.Close()
	var original string
	if err := indexed.QueryRow("SELECT session_id FROM files WHERE tool='opencode'").Scan(&original); err != nil {
		t.Fatal(err)
	}
	ocSetNote(t, indexed, original, "keep across migration")
	ocTestExec(t, conn, ocTestV2(t))
	ocTestExec(t, conn, "INSERT INTO session_v2 SELECT id,parent_id,project_id,directory,'Migrated title',time_created,time_updated FROM session;")
	ocTestExec(t, conn, "INSERT INTO session_message VALUES('migrated','ses_v1','user',1,1000,NULL,?1)", `{"text":"New schema transcript"}`)
	ocCLISync(t, home, db, cache)
	var migratedID, migratedTitle string
	if err := indexed.QueryRow("SELECT session_id,title FROM files WHERE session_id=?1", original).Scan(&migratedID, &migratedTitle); err != nil {
		t.Fatal(err)
	}
	if migratedID != original || migratedTitle != "Migrated title" {
		t.Fatalf("got %q, %q", migratedID, migratedTitle)
	}
	if got := ocSearchCount(t, indexed, "New schema transcript"); got != 1 {
		t.Fatalf("got %d hits", got)
	}
	ocTestExec(t, conn, "DELETE FROM session_v2 WHERE id='ses_v1'")
	ocCLISync(t, home, db, cache)
	var title string
	if err := indexed.QueryRow("SELECT title FROM files WHERE session_id=?1", original).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if title != "Legacy title" {
		t.Fatalf("got %q", title)
	}
	if note := ocNoteFor(indexed, original); note == nil || *note != "keep across migration" {
		t.Fatalf("got %v", note)
	}
	if got := ocSearchCount(t, indexed, "New schema transcript"); got != 0 {
		t.Fatalf("got %d hits", got)
	}
}

func TestNativeMigrationStateAllowsArchivalOfDeletedV2Sessions(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "data")
	db := filepath.Join(home, "opencode/opencode.db")
	cache := filepath.Join(dir, "cache")
	ocMkdirParent(t, db) // std::fs::create_dir_all(db.parent())
	conn := ocTestOpen(t, db)
	ocTestExec(t, conn, ocTestV1(t))
	ocTestExec(t, conn, ocTestV2(t))
	ocTestExec(t, conn, `INSERT INTO session_v2 SELECT id,parent_id,project_id,directory,'Migrated title',time_created,time_updated FROM session;
        CREATE TABLE kv(key TEXT PRIMARY KEY,value TEXT NOT NULL);
        INSERT INTO kv VALUES('migration.v1-v2','{"phase":"completed"}');`)
	ocTestExec(t, conn, "INSERT INTO session_message VALUES('migrated','ses_v1','user',1,1000,NULL,?1)", `{"text":"preserve migrated transcript"}`)
	ocCLISync(t, home, db, cache)
	found := false
	for _, row := range ocCachedRows(t, cache) {
		if row == (ocCachedRow{"Migrated title", false}) {
			found = true
		}
	}
	if !found {
		t.Fatalf("got %v", ocCachedRows(t, cache))
	}
	ocTestExec(t, conn, "DELETE FROM session_v2 WHERE id='ses_v1'")
	ocCLISync(t, home, db, cache)
	want := []ocCachedRow{{"Migrate authentication to JWT", false}, {"Migrated title", true}}
	if got := ocCachedRows(t, cache); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	indexed, err := store.OpenConnection(filepath.Join(cache, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer indexed.Close()
	hits, err := SearchWithRoles(indexed, "preserve migrated transcript", 10, musePtr("opencode"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("got %d hits", len(hits))
	}
	if !hits[0].Row.Archived {
		t.Fatal("the hit must be archived")
	}
}
