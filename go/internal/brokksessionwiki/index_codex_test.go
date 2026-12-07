// Port of brokk-sessionwiki 0.34.30 tests/codex_subagent.rs and
// tests/codex_mcp_reparse.rs.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Codex sub-agent rollouts indexed before the adapter read their marker were
// stored as main sessions. The first open after upgrading reclassifies them
// from each file's session_meta line, without re-parsing every session.

func codexMustOpen(t testing.TB) *store.Connection {
	t.Helper()
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func codexMustExec(t testing.TB, conn *store.Connection, query string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// codexProjectSessions is `index::projects` for one project: how many main
// sessions it has (Rust: ProjectRow.sessions). The query is the one in
// index.rs `projects`.
func codexProjectSessions(t testing.TB, conn *store.Connection, project string) (int64, bool) {
	t.Helper()
	rows, err := conn.Query(`SELECT project, count(*), coalesce(sum(msg_count), 0), min(started),
                max(COALESCE(ended, started))
         FROM files WHERE kind = 'main' AND project != ''
         GROUP BY project ORDER BY count(*) DESC, max(COALESCE(ended, started)) DESC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var sessions, messages int64
		var oldest, newest *string
		if err := rows.Scan(&name, &sessions, &messages, &oldest, &newest); err != nil {
			t.Fatal(err)
		}
		if name == project {
			return sessions, true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return 0, false
}

// codexReader is `index::READER`, the reader revision stamped on every
// `files` row this version parses (index.rs).
const codexReader = 4

func TestOpeningAnIndexReclassifiesCodexSubagentRows(t *testing.T) {
	files := t.TempDir()
	rollout := func(name, meta string) string {
		path := filepath.Join(files, name)
		if err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":`+meta+"}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	sub := rollout("sub.jsonl", `{"cwd":"/proj","thread_source":"subagent","agent_path":"/root/worker"}`)
	main := rollout("main.jsonl", `{"cwd":"/proj","source":"cli"}`)

	t.Setenv("SESSIONWIKI_DATA", t.TempDir())
	conn := codexMustOpen(t)
	for _, row := range [][2]string{{"sub-1", sub}, {"main-1", main}} {
		codexMustExec(t, conn, `INSERT INTO files(path, mtime, size, session_id, tool, project, title, started, msg_count, kind)
             VALUES (?1, 0, 0, ?2, 'codex', '/proj', '(no user prompt)', '2026-10-07T00:00:00+00:00', 1, 'main')`, row[1], row[0])
	}
	// As an index written by an older version: never reclassified.
	codexMustExec(t, conn, "DELETE FROM meta WHERE key = 'codex_subagent_upto'")
	conn.Close()

	conn = codexMustOpen(t)
	defer conn.Close()
	kind := func(id string) string {
		var kind string
		if err := conn.QueryRow("SELECT kind FROM files WHERE session_id = ?1", id).Scan(&kind); err != nil {
			t.Fatal(err)
		}
		return kind
	}
	if got := kind("sub-1"); got != "sub" {
		t.Fatalf("sub-1 is %q", got)
	}
	if got := kind("main-1"); got != "main" {
		t.Fatalf("main-1 is %q", got)
	}
	sessions, found := codexProjectSessions(t, conn, "/proj")
	if !found {
		t.Fatal("no /proj project")
	}
	if sessions != 1 {
		t.Fatalf("a sub-agent thread counted as a project session: %d", sessions)
	}
}

// A `sessionwiki mcp` started before the upgrade keeps running the old
// adapter for weeks, writing new sub-agent rollouts as main AFTER the one-off
// pass. A once-only flag never looked at those rows again.
func TestARowWrittenAfterThePassByAnOlderBinaryIsReclassified(t *testing.T) {
	files := t.TempDir()
	sub := filepath.Join(files, "late-sub.jsonl")
	if err := os.WriteFile(sub, []byte("{\"type\":\"session_meta\",\"payload\":{\"cwd\":\"/proj\",\"thread_source\":\"subagent\"}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SESSIONWIKI_DATA", t.TempDir())
	// The upgrade's first open: the pass runs and records how far it checked.
	conn := codexMustOpen(t)
	codexMustExec(t, conn, `INSERT INTO files(path, mtime, size, session_id, tool, project, title, msg_count, kind)
         VALUES ('/store/earlier.jsonl', 0, 0, 'earlier', 'claude-code', '/proj', 't', 1, 'main')`)
	conn.Close()
	codexMustOpen(t).Close()

	// An old binary still running indexes a new sub-agent rollout as main.
	conn = codexMustOpen(t)
	codexMustExec(t, conn, `INSERT OR REPLACE INTO files(path, mtime, size, session_id, tool, project, title, started, msg_count, kind)
         VALUES (?1, 0, 0, 'late-1', 'codex', '/proj', '(no user prompt)', '2026-10-07T00:00:00+00:00', 1, 'main')`, sub)
	conn.Close()

	conn = codexMustOpen(t)
	defer conn.Close()
	var kind string
	if err := conn.QueryRow("SELECT kind FROM files WHERE session_id = 'late-1'").Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "sub" {
		t.Fatalf("a late write from an older binary was never revisited: %q", kind)
	}
}

// A schema bump rebuilds `files`, and rowids start over at 1. A mark left from
// before the rebuild would sit above every new row and skip them.
func TestACacheRebuildRestartsTheCheck(t *testing.T) {
	files := t.TempDir()
	sub := filepath.Join(files, "after-rebuild.jsonl")
	if err := os.WriteFile(sub, []byte("{\"type\":\"session_meta\",\"payload\":{\"cwd\":\"/proj\",\"thread_source\":\"subagent\"}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SESSIONWIKI_DATA", t.TempDir())
	conn := codexMustOpen(t)
	for n := 0; n < 5; n++ {
		filler := "/store/filler-" + string(rune('0'+n)) + ".jsonl"
		codexMustExec(t, conn, `INSERT INTO files(path, mtime, size, session_id, tool, project, title, msg_count, kind)
             VALUES (?1, 0, 0, ?1, 'claude-code', '/proj', 't', 1, 'main')`, filler)
	}
	conn.Close()
	// The pass marks rowid 5 as checked; then a schema bump drops the cache.
	codexMustOpen(t).Close()
	conn = codexMustOpen(t)
	codexMustExec(t, conn, "PRAGMA user_version = 0")
	conn.Close()
	conn = codexMustOpen(t)
	codexMustExec(t, conn, `INSERT INTO files(path, mtime, size, session_id, tool, project, title, msg_count, kind)
         VALUES (?1, 0, 0, 'rebuilt-1', 'codex', '/proj', '(no user prompt)', 1, 'main')`, sub)
	conn.Close()

	conn = codexMustOpen(t)
	defer conn.Close()
	var kind string
	if err := conn.QueryRow("SELECT kind FROM files WHERE session_id = 'rebuilt-1'").Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "sub" {
		t.Fatalf("a row written after a rebuild was skipped: %q", kind)
	}
}

// Codex sessions indexed before MCP failures were read show every failed MCP
// call as ok, and a rollout that never changes is never parsed again. The
// first open after upgrading marks the live Codex rows for one re-parse.

func codexMtime(t testing.TB, conn *store.Connection, path string) int64 {
	t.Helper()
	var mtime int64
	if err := conn.QueryRow("SELECT mtime FROM files WHERE path = ?1", path).Scan(&mtime); err != nil {
		t.Fatal(err)
	}
	return mtime
}

func TestLiveCodexRowsAreReparsedOnceAfterUpgrading(t *testing.T) {
	t.Setenv("SESSIONWIKI_DATA", t.TempDir())

	// An index from before the fix: rows present, the one-time step not done.
	conn := codexMustOpen(t)
	codexMustExec(t, conn, "DELETE FROM meta WHERE key = 'codex_mcp_reparsed'")
	for _, row := range []struct {
		path, tool string
		archived   bool
	}{
		{"/s/codex-live.jsonl", "codex", false},
		{"/s/codex-gone.jsonl", "codex", true},
		{"/s/claude.jsonl", "claude-code", false},
	} {
		var archivedAt any
		if row.archived {
			archivedAt = "2026-10-02T00:00:00+00:00"
		}
		// Parsed by this reader, so only the fix under test marks them.
		codexMustExec(t, conn, `INSERT INTO files(path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind, archived_at, reader)
             VALUES (?1, 5, 5, ?1, ?2, '/p', 't', '2026-10-01T00:00:00+00:00', NULL, 1, 'main', ?3, ?4)`,
			row.path, row.tool, archivedAt, codexReader)
	}
	// An archived session keeps its messages; one without any is dropped on open.
	codexMustExec(t, conn, "INSERT INTO messages(session_id, role, text) VALUES ('/s/codex-gone.jsonl', 'user', 'hi')")
	conn.Close()

	conn = codexMustOpen(t)
	if got := codexMtime(t, conn, "/s/codex-live.jsonl"); got != -1 {
		t.Fatalf("the live Codex row is not marked for re-parse: %d", got)
	}
	if got := codexMtime(t, conn, "/s/codex-gone.jsonl"); got != 5 {
		t.Fatalf("an archived row has no file to re-parse: %d", got)
	}
	if got := codexMtime(t, conn, "/s/claude.jsonl"); got != 5 {
		t.Fatalf("other tools are untouched: %d", got)
	}

	// Once: a re-parsed row is not marked again.
	codexMustExec(t, conn, "UPDATE files SET mtime = 7 WHERE path = '/s/codex-live.jsonl'")
	conn.Close()
	conn = codexMustOpen(t)
	if got := codexMtime(t, conn, "/s/codex-live.jsonl"); got != 7 {
		t.Fatalf("the re-parse was requested again: %d", got)
	}

	// An index re-parsed for an earlier Codex parser change (0.34.3 stored 1)
	// is re-parsed once more for the next one.
	codexMustExec(t, conn, "UPDATE meta SET value = '1' WHERE key = 'codex_mcp_reparsed'")
	conn.Close()
	conn = codexMustOpen(t)
	defer conn.Close()
	if got := codexMtime(t, conn, "/s/codex-live.jsonl"); got != -1 {
		t.Fatalf("an older re-parse did not trigger the new one: %d", got)
	}
}
