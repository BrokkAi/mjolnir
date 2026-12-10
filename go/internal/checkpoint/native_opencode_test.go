// Tests of native_opencode.go (mj-checkpoint/src/native/opencode.rs).

package checkpoint

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Go-only: stands in until SessionWiki is ported. Rust covers the selected
// session snapshot inside mj-import's
// antigravity_dsh_and_opencode_import_verified_native_state, which needs
// SessionWiki to read the transcript first. Go also reaches into the SQLite
// driver to turn triggers off on the copy (sqliteEnableTriggers), so a
// driver upgrade that moves its connection fields must fail here, not at
// run time.
func TestOpencodeImportSnapshotKeepsOneSessionWithTriggersOffOnlyOnTheCopy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	home := t.TempDir()
	database := filepath.Join(home, filepath.FromSlash(OpencodeDatabase))
	if err := os.MkdirAll(filepath.Dir(database), 0o700); err != nil {
		t.Fatal(err)
	}
	source, err := sql.Open("sqlite", core.SQLiteFileURI(database, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	source.SetMaxOpenConns(1)
	exec := func(db *sql.DB, statement string, args ...any) error {
		_, err := db.ExecContext(ctx, statement, args...)
		return err
	}
	const id = "kept"
	for _, statement := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA wal_autocheckpoint=OFF",
		// Created first, so the trim empties it before it deletes the rows
		// whose trigger would refill it.
		"CREATE TABLE audit(message_id TEXT)",
		"CREATE TABLE session_v2(id TEXT PRIMARY KEY, directory TEXT, title TEXT, project_id TEXT)",
		"CREATE TABLE session_message(id TEXT PRIMARY KEY, session_id TEXT, data TEXT)",
		"CREATE TABLE session_part(message_id TEXT, session_id TEXT, data TEXT)",
		"CREATE TABLE migration(id TEXT PRIMARY KEY, time_completed INTEGER)",
		"CREATE TABLE blob_ref(session_id TEXT, hash TEXT)",
		"CREATE TABLE blob(hash TEXT PRIMARY KEY, data BLOB)",
		"CREATE TABLE project(id TEXT PRIMARY KEY)",
		"CREATE TABLE kv(key TEXT PRIMARY KEY, value TEXT)",
		"CREATE TABLE credential(id TEXT PRIMARY KEY, value TEXT)",
		"CREATE TRIGGER sessions_are_permanent BEFORE DELETE ON session_v2 BEGIN SELECT RAISE(ABORT, 'sessions are permanent'); END",
		"CREATE TRIGGER audit_messages AFTER DELETE ON session_message BEGIN INSERT INTO audit VALUES (old.id); END",
		"INSERT INTO session_v2 VALUES ('kept', '/app', 'Kept', 'p1'), ('other', '/app', 'Other', 'p2')",
		"INSERT INTO session_message VALUES ('kept-user', 'kept', '{}'), ('kept-assistant', 'kept', '{}'), ('other-user', 'other', '{}')",
		"INSERT INTO session_part VALUES ('kept-assistant', 'kept', '{}'), ('other-user', 'other', '{}')",
		"INSERT INTO migration VALUES ('20261029002625_session_part', 1)",
		// A NULL hash among the kept session's references must not make
		// `NOT IN` keep every blob.
		"INSERT INTO blob_ref VALUES ('kept', 'h1'), ('kept', NULL), ('other', 'h2')",
		"INSERT INTO blob VALUES ('h1', x'01'), ('h2', x'02')",
		"INSERT INTO project VALUES ('p1'), ('p2')",
		"INSERT INTO kv VALUES ('migration.v1-v2', 'done'), ('login', 'secret')",
		"INSERT INTO credential VALUES ('provider', 'unrelated-provider-secret')",
	} {
		if err := exec(source, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}

	artifacts, err := CollectImportNativeArtifacts(core.HarnessKindOpenCode, home, id, database+"\u001f"+id)
	if err != nil {
		t.Fatal(err)
	}
	if len(artifacts) != 1 || artifacts[0].RelativePath != OpencodeDatabase || artifacts[0].Mode != 0o600 {
		t.Fatalf("artifacts %#v", artifacts)
	}
	data, err := core.NativeArtifactDataBytesOf(artifacts[0].Data)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(t.TempDir(), "opencode.db")
	if err := os.WriteFile(snapshot, data, 0o600); err != nil {
		t.Fatal(err)
	}
	copy, err := sql.Open("sqlite", core.SQLiteFileURI(snapshot, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer copy.Close()
	count := func(db *sql.DB, query string) int64 {
		t.Helper()
		var value int64
		if err := db.QueryRowContext(ctx, query).Scan(&value); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return value
	}
	for _, table := range []struct {
		name     string
		expected int64
	}{
		{"session_v2", 1},
		{"session_message", 2},
		{"session_part", 1},
		{"migration", 1},
		{"blob_ref", 2},
		{"blob", 1},
		{"project", 1},
		{"kv", 1},
		{"credential", 0},
		// The copy's delete triggers did not fire.
		{"audit", 0},
	} {
		if rows := count(copy, "SELECT count(*) FROM "+table.name); rows != table.expected {
			t.Errorf("%s: %d rows, want %d", table.name, rows, table.expected)
		}
	}
	for _, kept := range []struct{ query, want string }{
		{"SELECT id FROM session_v2", "kept"},
		{"SELECT hash FROM blob", "h1"},
		{"SELECT id FROM project", "p1"},
		{"SELECT key FROM kv", "migration.v1-v2"},
	} {
		var value string
		if err := copy.QueryRowContext(ctx, kept.query).Scan(&value); err != nil || value != kept.want {
			t.Errorf("%s = %q (%v), want %q", kept.query, value, err, kept.want)
		}
	}
	// The triggers stay in the schema, and a fresh connection runs them.
	if triggers := count(copy, "SELECT count(*) FROM sqlite_schema WHERE type = 'trigger'"); triggers != 2 {
		t.Fatalf("%d triggers in the copy", triggers)
	}
	if err := exec(copy, "DELETE FROM session_v2"); err == nil || !strings.Contains(err.Error(), "sessions are permanent") {
		t.Fatalf("deleting a session from the copy: %v", err)
	}
	if err := exec(copy, "DELETE FROM session_message WHERE id = 'kept-user'"); err != nil {
		t.Fatal(err)
	}
	if rows := count(copy, "SELECT count(*) FROM audit"); rows != 1 {
		t.Fatalf("audit has %d rows after a delete on a fresh connection", rows)
	}
	// The source keeps every row.
	if rows := count(source, "SELECT count(*) FROM session_v2"); rows != 2 {
		t.Fatalf("the source has %d sessions", rows)
	}
	if rows := count(source, "SELECT count(*) FROM audit"); rows != 0 {
		t.Fatalf("the source audit has %d rows", rows)
	}
}
