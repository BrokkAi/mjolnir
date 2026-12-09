// Port of the tests in brokk-sessionwiki 0.34.30 tests/reader_fix_reparse.rs
// and tests/reader_fix_old_writer.rs.
//
// A reader fix reaches sessions already indexed only if their rows are parsed
// again, and a session that never changes is never parsed again. 0.34.9 read
// Codex history calls declined at approval as failures and applied Gemini
// `/rewind` records; the first open after upgrading marks exactly the rows
// those readers produce - Codex history threads and Gemini chats - until this
// version has parsed them.
//
// A `sessionwiki mcp` started before an upgrade keeps parsing with its old
// reader, so a row it rewrites after the upgrade's re-parse mark is wrong
// again; the mark follows each row's reader, not a once-only flag.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func readerFixMtime(t *testing.T, conn store.Queryer, path string) int64 {
	t.Helper()
	return syncTestInt(t, conn, "SELECT mtime FROM files WHERE path = ?1", path)
}

func readerFixOpen(t *testing.T) *store.Connection {
	t.Helper()
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func readerFixClose(t *testing.T, conn *store.Connection) {
	t.Helper()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRowsOfAFixedReaderAreReparsedOnceAfterUpgrading(t *testing.T) {
	// SESSIONWIKI_DATA is process-global; t.Setenv holds it for this test.
	t.Setenv("SESSIONWIKI_DATA", filepath.Join(t.TempDir(), "sessionwiki-test-reader-fix-reparse"))
	if err := os.MkdirAll(os.Getenv("SESSIONWIKI_DATA"), 0o755); err != nil {
		t.Fatal(err)
	}

	conn := readerFixOpen(t)
	history := "/h/thread_history_1.sqlite\u001f019a0000"
	for _, row := range []struct {
		path, tool string
		archived   bool
	}{
		{history, "codex", false},
		{"/s/rollout.jsonl", "codex", false},
		{"/g/chats/session-a.jsonl", "gemini", false},
		{"/g/chats/session-gone.json", "gemini", true},
		{"/c/claude.jsonl", "claude-code", false},
	} {
		var archivedAt any
		if row.archived {
			archivedAt = "2026-10-02T00:00:00+00:00"
		}
		mustExec(t, conn,
			`INSERT INTO files(path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind, archived_at)
             VALUES (?1, 5, 5, ?1, ?2, '/p', 't', '2026-10-01T00:00:00+00:00', NULL, 1, 'main', ?3)`,
			row.path, row.tool, archivedAt)
	}
	// An archived session keeps its messages; one without any is dropped on
	// open.
	mustExec(t, conn,
		"INSERT INTO messages(session_id, role, text) VALUES ('/g/chats/session-gone.json', 'user', 'hi')")
	conn.Close()

	conn = readerFixOpen(t)
	if got := readerFixMtime(t, conn, history); got != -1 {
		t.Fatalf("a Codex history thread is re-read: %d", got)
	}
	if got := readerFixMtime(t, conn, "/g/chats/session-a.jsonl"); got != -1 {
		t.Fatalf("a Gemini chat is re-read: %d", got)
	}
	if got := readerFixMtime(t, conn, "/s/rollout.jsonl"); got != -1 {
		t.Fatalf("a rollout is re-read for its patches that did not apply: %d", got)
	}
	if got := readerFixMtime(t, conn, "/g/chats/session-gone.json"); got != 5 {
		t.Fatalf("archived rows stay: %d", got)
	}
	if got := readerFixMtime(t, conn, "/c/claude.jsonl"); got != -1 {
		t.Fatalf("a Claude session is re-read for its unapplied edits: %d", got)
	}

	mustExec(t, conn,
		`UPDATE files SET mtime = 7, reader = ?2
         WHERE path IN (?1, '/g/chats/session-a.jsonl', '/c/claude.jsonl', '/s/rollout.jsonl')`,
		history, Reader)
	conn.Close()
	conn = readerFixOpen(t)
	defer conn.Close()
	for _, path := range []string{history, "/g/chats/session-a.jsonl", "/c/claude.jsonl", "/s/rollout.jsonl"} {
		if got := readerFixMtime(t, conn, path); got != 7 {
			t.Fatalf("only once (%s): %d", path, got)
		}
	}
}

// Each fix names its own rows: a row already parsed by reader 1 is re-read
// only if fix 2 or 3 covers it, and one parsed by reader 2 only if fix 3 does.
func TestEachReaderFixMarksOnlyItsRows(t *testing.T) {
	t.Setenv("SESSIONWIKI_DATA", filepath.Join(t.TempDir(), "sessionwiki-test-reader-fix-scope"))
	if err := os.MkdirAll(os.Getenv("SESSIONWIKI_DATA"), 0o755); err != nil {
		t.Fatal(err)
	}

	conn := readerFixOpen(t)
	history := "/h/thread_history_1.sqlite\u001f019a0001"
	for _, row := range []struct {
		path, tool string
		reader     int
	}{
		{"/c/one.jsonl", "claude-code", 1},
		{"/g/chats/one.jsonl", "gemini", 1},
		{"/s/rollout-one.jsonl", "codex", 1},
		{"/c/two.jsonl", "claude-code", 2},
		{history, "codex", 2},
		{"/s/rollout-two.jsonl", "codex", 2},
		{"/o/three.db", "opencode", 3},
		{"/k/three.json", "continue", 3},
		{"/j/three.jsonl", "gajae-code", 3},
		{"/s/rollout-three.jsonl", "codex", 3},
	} {
		mustExec(t, conn,
			`INSERT INTO files(path, mtime, size, session_id, tool, project, title, msg_count, kind, reader)
             VALUES (?1, 5, 5, ?1, ?2, '/p', 't', 1, 'main', ?3)`, row.path, row.tool, row.reader)
	}
	conn.Close()
	conn = readerFixOpen(t)
	defer conn.Close()
	for _, want := range []struct {
		path   string
		mtime  int64
		reason string
	}{
		{"/c/one.jsonl", -1, "fix 2 covers Claude"},
		{"/g/chats/one.jsonl", 5, "Gemini had fix 1 already"},
		{"/s/rollout-one.jsonl", -1, "fix 3 covers rollouts"},
		{"/c/two.jsonl", 5, "Claude had fix 2 already"},
		{history, 5, "history threads are not in fix 3"},
		{"/s/rollout-two.jsonl", -1, "fix 3 covers rollouts"},
		{"/o/three.db", -1, "fix 4 covers /o/three.db"},
		{"/k/three.json", -1, "fix 4 covers /k/three.json"},
		{"/j/three.jsonl", -1, "fix 4 covers /j/three.jsonl"},
		{"/s/rollout-three.jsonl", 5, "rollouts had fix 3 already"},
	} {
		if got := readerFixMtime(t, conn, want.path); got != want.mtime {
			t.Fatalf("%s: mtime %d, want %d (%s)", want.path, got, want.mtime, want.reason)
		}
	}
}

func TestARowAnOlderRunningBinaryRewritesIsMarkedAgain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessionwiki-test-reader-fix-old-writer")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SESSIONWIKI_DATA", dir)

	chat := "/g/chats/session-b.jsonl"
	conn := readerFixOpen(t)
	// A `sessionwiki mcp` started before the upgrade re-parses the marked row
	// with its old reader; it knows nothing of the reader column.
	mustExec(t, conn,
		`INSERT OR REPLACE INTO files(path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind)
         VALUES (?1, 9, 9, ?1, 'gemini', '/p', 't', NULL, NULL, 1, 'main')`, chat)
	conn.Close()
	conn = readerFixOpen(t)
	if got := readerFixMtime(t, conn, chat); got != -1 {
		t.Fatalf("the old reader's result is re-read: %d", got)
	}

	// This version's own parse is final.
	mustExec(t, conn, "UPDATE files SET mtime = 9, reader = ?2 WHERE path = ?1", chat, Reader)
	conn.Close()
	conn = readerFixOpen(t)
	defer conn.Close()
	if got := readerFixMtime(t, conn, chat); got != 9 {
		t.Fatalf("mtime = %d", got)
	}
}

// oneChat is a Gemini-named adapter listing one file.
type oneChat struct {
	AdapterDefaults
	path string
}

func (o oneChat) Name() string { return "gemini" }

func (o oneChat) Root() (string, bool) { return filepath.Dir(o.path), true }

func (o oneChat) Discover() Discovered { return Discovered{Files: []string{o.path}} }

func (o oneChat) Parse(path string) (*Session, error) {
	return syncTestSession("gemini-chat", "gemini", path, "/p", "chat",
		Message{Role: RoleUser, Text: "hello"}), nil
}

func TestARowThisVersionParsedIsNotMarkedAgain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessionwiki-test-reader-fix-own-parse")
	if err := os.MkdirAll(filepath.Join(dir, "chats"), 0o755); err != nil {
		t.Fatal(err)
	}
	chat := filepath.Join(dir, "chats", "session-c.jsonl")
	if err := os.WriteFile(chat, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SESSIONWIKI_DATA", filepath.Join(dir, "data"))
	conn := readerFixOpen(t)
	if err := SyncWith(conn, []Adapter{oneChat{path: chat}}, nil); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	conn = readerFixOpen(t)
	defer conn.Close()
	if got := readerFixMtime(t, conn, chat); got == -1 {
		t.Fatalf("mtime = %d", got)
	}
}

// The one-shot envelope fix-up: only live rows storing a compact
// error line whose snippet is a bare "{" or "[" re-parse, so the
// unwrapped envelope message becomes searchable; other error lines
// render as before, and the mark is never repeated.
func TestErrorSnippetReparseFixupMarksOnlyBraceRowsOnce(t *testing.T) {
	t.Setenv("SESSIONWIKI_DATA", filepath.Join(t.TempDir(), "sessionwiki-test-error-snippet-fixup"))
	if err := os.MkdirAll(os.Getenv("SESSIONWIKI_DATA"), 0o755); err != nil {
		t.Fatal(err)
	}

	conn := readerFixOpen(t)
	brace := "/a/brace.jsonl"
	array := "/a/array.jsonl"
	boom := "/a/boom.jsonl"
	gone := "/a/gone.jsonl"
	for _, row := range []struct {
		path, tool, text string
		archived         bool
	}{
		{brace, "antigravity", "→ other(Run mcp_mj-agents_fetch) ⇒ error · 6 lines — {", false},
		{array, "antigravity", "→ other(x) ⇒ error · 2 lines — [", false},
		{boom, "antigravity", "→ other(x) ⇒ error · 1 line — boom", false},
		{gone, "antigravity", "→ other(x) ⇒ error · 6 lines — {", true},
	} {
		var archivedAt any
		if row.archived {
			archivedAt = "2026-10-02T00:00:00+00:00"
		}
		mustExec(t, conn,
			`INSERT INTO files(path, mtime, size, session_id, tool, project, title, started, ended, msg_count, kind, archived_at)
             VALUES (?1, 5, 5, ?1, ?2, '/p', 't', '2026-10-01T00:00:00+00:00', NULL, 1, 'main', ?3)`,
			row.path, row.tool, archivedAt)
		mustExec(t, conn,
			"INSERT INTO messages(session_id, role, text) VALUES (?1, 'tool', ?2)", row.path, row.text)
	}
	// Simulate an index written before the fix-up existed: the first
	// open above already recorded it against the then-empty index.
	mustExec(t, conn, "DELETE FROM meta WHERE key = 'error_snippet_reparsed'")
	readerFixClose(t, conn)

	conn = readerFixOpen(t)
	for _, want := range []struct {
		path   string
		mtime  int64
		reason string
	}{
		{brace, -1, "a bare { error snippet re-reads"},
		{array, -1, "a bare [ error snippet re-reads"},
		{boom, 5, "an unwrapped error line is unchanged"},
		{gone, 5, "archived rows stay"},
	} {
		if got := readerFixMtime(t, conn, want.path); got != want.mtime {
			t.Fatalf("%s: mtime %d, want %d (%s)", want.path, got, want.mtime, want.reason)
		}
	}

	mustExec(t, conn,
		"UPDATE files SET mtime = 7 WHERE path IN (?1, ?2)", brace, array)
	readerFixClose(t, conn)
	conn = readerFixOpen(t)
	defer readerFixClose(t, conn)
	for _, path := range []string{brace, array} {
		if got := readerFixMtime(t, conn, path); got != 7 {
			t.Fatalf("only once (%s): %d", path, got)
		}
	}
}
