// Port of the open half of the tests in brokk-sessionwiki 0.34.30
// src/index.rs: migration_tests, legacy_migration_tests, empty_archive_tests,
// and tests/newer_index.rs.

package brokksessionwiki

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// openMemory is rusqlite's Connection::open_in_memory.
func openMemory(t *testing.T) *store.Connection {
	t.Helper()
	conn, err := store.OpenConnection(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func mustExec(t *testing.T, conn store.Queryer, query string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func TestRunnerAppliesGatedAndIsIdempotent(t *testing.T) {
	c := openMemory(t)
	mustExec(t, c, `CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
             CREATE TABLE notes(session_id TEXT PRIMARY KEY, note TEXT NOT NULL, updated TEXT NOT NULL);
             INSERT INTO meta VALUES('durable_version','1');
             INSERT INTO notes VALUES('s1','keep me','t');`)
	migrations := []migration{{version: 2, sql: "ALTER TABLE notes ADD COLUMN pinned INTEGER"}}
	if err := runDurableMigrations(c, migrations); err != nil {
		t.Fatal(err)
	}
	rows, err := c.Query("SELECT name FROM pragma_table_info('notes')")
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if !slices.Contains(cols, "pinned") {
		t.Fatal("column added")
	}
	version, err := queryString(c, "SELECT value FROM meta WHERE key='durable_version'")
	if err != nil {
		t.Fatal(err)
	}
	if version != "2" {
		t.Fatalf("version advanced: %q", version)
	}
	note, err := queryString(c, "SELECT note FROM notes WHERE session_id='s1'")
	if err != nil {
		t.Fatal(err)
	}
	if note != "keep me" {
		t.Fatalf("existing durable row preserved: %q", note)
	}
	// re-run is a clean no-op (ADD COLUMN would otherwise error duplicate column)
	if err := runDurableMigrations(c, migrations); err != nil {
		t.Fatal(err)
	}
}

// The migration looked for the old directories under `dirs::data_dir()` no
// matter where the index was actually going, and then RENAMED what it found
// into that destination. With `SESSIONWIKI_DATA` pointed at a temp dir -
// which eight test files do - a machine still holding
// `~/.local/share/sessiondex` would have had its real index moved into that
// temp dir and deleted with it. The comment above says the tags, notes and
// summaries in there are not rebuildable.
func TestALegacyIndexIsOnlyLookedForBesideTheNewOne(t *testing.T) {
	got := legacyCandidates("/home/someone/.local/share/sessionwiki")
	want := []string{"/home/someone/.local/share/sessiondex", "/home/someone/.local/share/session-atlas"}
	// As Rust compares paths: by component, whatever separator joined them.
	if !slices.EqualFunc(got, want, rustPathsEqual) {
		t.Fatalf("the normal case must keep working: %q", got)
	}
	for _, c := range legacyCandidates("/tmp/sessionwiki-test-xyz") {
		if !cdaStartsWith(c, "/tmp") {
			t.Fatalf("a redirected run reached outside its own tree: %s", c)
		}
	}
}

func TestADestinationWithNoParentOffersNothingToMigrate(t *testing.T) {
	if got := legacyCandidates("/"); len(got) != 0 {
		t.Fatalf("got %q", got)
	}
}

// The deletes run under the write lock after the scan; a session a sync
// restored, or the user tagged, in between is kept.
func TestASessionRestoredOrTaggedAfterTheScanIsKept(t *testing.T) {
	c := openMemory(t)
	if err := createMetaSchema(c); err != nil {
		t.Fatal(err)
	}
	if err := createCacheSchema(c); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"empty", "restored", "tagged"} {
		mustExec(t, c, `INSERT INTO files(path, mtime, size, session_id, tool, project, title, msg_count,
                                   kind, archived_at)
                 VALUES (?1, 0, 0, ?1, 'claude-code', 'wf_1', 't', 0, 'sub', '2026-10-02')`, sid)
		mustExec(t, c, `INSERT INTO archive(session_id, path, mtime, size, tool, project, title,
                                     msg_count, kind, transcript, touched, archived_at)
                 VALUES (?1, ?1, 0, 0, 'claude-code', 'wf_1', 't', 0, 'sub', '[]', '[]',
                         '2026-10-02')`, sid)
	}
	sids, err := emptyArchiveCandidates(c, 0, 1<<63-1)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sids, []string{"empty", "restored", "tagged"}) {
		t.Fatalf("got %q", sids)
	}

	mustExec(t, c, `UPDATE files SET archived_at = NULL WHERE session_id = 'restored';
             INSERT INTO messages(session_id, role, text) VALUES ('restored', 'user', 'hi');
             INSERT INTO tags(session_id, tag) VALUES ('tagged', 'keep');`)
	if err := dropStillEmpty(c, "empty_archive_upto", 1<<63-1, sids); err != nil {
		t.Fatal(err)
	}

	left := func(table string) []string {
		rows, err := c.Query("SELECT session_id FROM " + table + " ORDER BY session_id")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got := left("files"); !slices.Equal(got, []string{"restored", "tagged"}) {
		t.Fatalf("files: %q", got)
	}
	if got := left("archive"); !slices.Equal(got, []string{"restored", "tagged"}) {
		t.Fatalf("archive: %q", got)
	}
}

// openIndexIn opens the index in a fresh SESSIONWIKI_DATA directory.
func isolatedIndexDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SESSIONWIKI_DATA", dir)
	return dir
}

// A sessionwiki older than the index must leave it alone.
//
// The cache is rebuilt whenever its schema version differs from the binary's.
// An older binary - typically a `sessionwiki mcp` server started before an
// upgrade and still running - treated a NEWER index the same way: it dropped
// the cache and rebuilt it in its own format, then the upgraded CLI rebuilt it
// back, each time re-parsing every session.
func TestAnIndexWrittenByANewerVersionIsNotRebuilt(t *testing.T) {
	dir := isolatedIndexDir(t)

	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, `INSERT INTO files(path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
         VALUES ('/store/a.jsonl', 0, 0, 'a', 'claude-code', '/p', 'a', '2026-10-01T00:00:00+00:00', NULL, 1, 'main')`)
	newer := SchemaVersion + 1
	mustExec(t, conn, "PRAGMA user_version = "+strconv.FormatInt(newer, 10))
	conn.Close()

	opened, err := Open()
	if err == nil {
		opened.Close()
		t.Fatal("an older binary must not open a newer index for writing")
	}
	if !strings.Contains(err.Error(), "newer") {
		t.Fatalf("the error should say the index is newer: %v", err)
	}

	raw, err := store.OpenConnection(dir + "/index.db")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	version, err := queryInt(raw, "PRAGMA user_version")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := queryInt(raw, "SELECT count(*) FROM files")
	if err != nil {
		t.Fatal(err)
	}
	if version != newer {
		t.Fatalf("the newer schema version was overwritten: %d", version)
	}
	if rows != 1 {
		t.Fatalf("the newer index's rows were dropped: %d", rows)
	}
}
