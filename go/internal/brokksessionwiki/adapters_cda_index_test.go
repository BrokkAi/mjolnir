// Port of tests/antigravity_index.rs, tests/antigravity_metadata.rs and
// tests/workflow_journal.rs of brokk-sessionwiki 0.34.30: the Claude Code and
// Antigravity adapters under the real index.
//
// Two deliberate differences from the Rust files, both for what Go does not
// have: the standalone `sessionwiki show` command, which
// antigravity_index.rs runs as a subprocess, is replaced by reading the same
// session back from the index (Resolve and SessionFromIndex, which `show`
// uses for a session its source no longer has); and Rust's set_note and
// note_for, which this port does not carry, are the SQL they run.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func agyWriteSample(t testing.TB, home, variant, id string) string {
	t.Helper()
	p := filepath.Join(home, variant, "brain", id, ".system_generated/logs/transcript.jsonl")
	cdaWriteFile(t, p, agyLive(t))
	return p
}

func agyOpenIndex(t testing.TB, dir string) *store.Connection {
	t.Helper()
	t.Setenv("SESSIONWIKI_DATA", dir)
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func agySync(t testing.TB, conn *store.Connection, adapters []Adapter, since *int64) {
	t.Helper()
	if err := SyncWith(conn, adapters, since); err != nil {
		t.Fatal(err)
	}
}

func agySearch(t testing.TB, conn *store.Connection, query string, limit int, tool string) []Hit {
	t.Helper()
	hits, err := SearchWithRoles(conn, query, limit, &tool, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

func agyShow(t testing.TB, conn *store.Connection, sid string) *Session {
	t.Helper()
	rows, err := ResolveOrdered(conn, sid)
	if err != nil || len(rows) != 1 {
		t.Fatalf("resolve %s: %v, %v", sid, rows, err)
	}
	session, err := SessionFromIndex(conn, &rows[0])
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func TestRealIndexScopesStoresPreservesNotesAndKeepsLiveDataOnReadErrors(t *testing.T) {
	dir := onDiskTempDir(t)
	home := filepath.Join(dir, "gemini")
	cli := agyWriteSample(t, home, "antigravity-cli", "same-id")
	agyWriteSample(t, home, "antigravity", "same-id")
	conn := agyOpenIndex(t, filepath.Join(dir, "cache"))
	adapters := []Adapter{AntigravityCLIInHome(home), AntigravityInHome(home)}
	agySync(t, conn, adapters, nil)
	if got := len(agySearch(t, conn, "Inspect the example", 10, "antigravity")); got != 2 {
		t.Fatalf("hits = %d", got)
	}
	parsed, err := AntigravityCLIInHome(home).Parse(cli)
	if err != nil {
		t.Fatal(err)
	}
	sid := parsed.ID
	if _, err := conn.Exec("INSERT OR REPLACE INTO notes(session_id, note, updated) VALUES (?1, ?2, datetime('now'))", sid, "keep note"); err != nil {
		t.Fatal(err)
	}
	if got := agyShow(t, conn, sid); !strings.Contains(got.Title, "Inspect the example project") {
		t.Fatalf("title = %q", got.Title)
	}

	// A broken symlink makes a previously readable source unavailable, not a
	// clean deletion. The adapter must retain the inventory error guard.
	if runtime.GOOS != "windows" {
		outside := filepath.Join(dir, "outside")
		cdaWriteFile(t, outside, "private")
		if err := os.Remove(cli); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, cli); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(outside); err != nil {
			t.Fatal(err)
		}
		agySync(t, conn, adapters[:1], nil)
		var archived bool
		if err := conn.QueryRow("SELECT archived_at IS NOT NULL FROM files WHERE session_id=?1", sid).Scan(&archived); err != nil {
			t.Fatal(err)
		}
		if archived {
			t.Fatal("a source that cannot be read was archived")
		}
		if err := os.Remove(cli); err != nil {
			t.Fatal(err)
		}
		cdaWriteFile(t, cli, agyLive(t))
	}
	if err := os.Remove(cli); err != nil {
		t.Fatal(err)
	}
	agySync(t, conn, adapters[:1], nil)
	hits := agySearch(t, conn, "Inspect the example", 10, "antigravity")
	if len(hits) != 2 {
		t.Fatalf("hits = %d", len(hits))
	}
	archived := 0
	for _, hit := range hits {
		if hit.Row.Archived {
			archived++
		}
	}
	if archived != 1 {
		t.Fatalf("archived hits = %d", archived)
	}
	if got := agyShow(t, conn, sid); !strings.Contains(got.Title, "Inspect the example project") {
		t.Fatalf("title = %q", got.Title)
	}
	var note string
	if err := conn.QueryRow("SELECT note FROM notes WHERE session_id = ?1", sid).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if note != "keep note" {
		t.Fatalf("note = %q", note)
	}
}

func TestBoundedSyncIndexesNewSummaryMetadataOnAnOldTranscript(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "gemini")
	p := filepath.Join(home, "antigravity-cli/brain/s/.system_generated/logs/transcript.jsonl")
	cdaWriteFile(t, p, agyLive(t))
	cdaSetMtime(t, p, time.Unix(1600000000, 0))
	native, err := store.OpenConnection(filepath.Join(home, "antigravity-cli/conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()
	if _, err := native.Exec("CREATE TABLE conversation_summaries(conversation_id TEXT,title TEXT,workspace_uris TEXT,parent_conversation_id TEXT,last_modified_time TEXT); INSERT INTO conversation_summaries VALUES('s','Old title','[]','','2020-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	if _, err := native.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	conn := agyOpenIndex(t, filepath.Join(dir, "index"))
	adapters := []Adapter{AntigravityCLIInHome(home)}
	agySync(t, conn, adapters, nil)
	if _, err := native.Exec("UPDATE conversation_summaries SET title='Updated summary title',last_modified_time='2027-02-01 00:00:00+00:00'"); err != nil {
		t.Fatal(err)
	}
	since := int64(1700000000)
	agySync(t, conn, adapters, &since)
	title := func() string {
		t.Helper()
		var title string
		if err := conn.QueryRow("SELECT title FROM files WHERE tool='antigravity'").Scan(&title); err != nil {
			t.Fatal(err)
		}
		return title
	}
	if got := title(); got != "Updated summary title" {
		t.Fatalf("title = %q", got)
	}
	if _, err := native.Exec("ALTER TABLE conversation_summaries DROP COLUMN last_modified_time; UPDATE conversation_summaries SET title='Legacy summary schema update'"); err != nil {
		t.Fatal(err)
	}
	agySync(t, conn, adapters, &since)
	if got := title(); got != "Legacy summary schema update" {
		t.Fatalf("title = %q", got)
	}
	// A temporarily unreadable optional database must not erase the last
	// known metadata or archive its sessions. A later healthy scan retries
	// normally.
	if _, err := native.Exec("ALTER TABLE conversation_summaries RENAME TO unavailable_summaries"); err != nil {
		t.Fatal(err)
	}
	failed := adapters[0].Store()
	if !failed.HadError {
		t.Fatal("an unreadable summary database is a listing error")
	}
	if len(failed.Keys) != 0 {
		t.Fatalf("keys = %v", failed.Keys)
	}
	agySync(t, conn, adapters, nil)
	var archived bool
	var current string
	if err := conn.QueryRow("SELECT title,archived_at IS NOT NULL FROM files WHERE tool='antigravity'").Scan(&current, &archived); err != nil {
		t.Fatal(err)
	}
	if current != "Legacy summary schema update" {
		t.Fatalf("title = %q", current)
	}
	if archived {
		t.Fatal("an unreadable summary database archived its sessions")
	}
	if _, err := native.Exec("ALTER TABLE unavailable_summaries RENAME TO conversation_summaries; UPDATE conversation_summaries SET title='Recovered native summary'"); err != nil {
		t.Fatal(err)
	}
	agySync(t, conn, adapters, nil)
	if got := title(); got != "Recovered native summary" {
		t.Fatalf("title = %q", got)
	}
	if _, err := native.Exec("UPDATE conversation_summaries SET title=x'0102'"); err != nil {
		t.Fatal(err)
	}
	if !adapters[0].Store().HadError {
		t.Fatal("a blob title is a listing error")
	}
	agySync(t, conn, adapters, nil)
	if got := title(); got != "Recovered native summary" {
		t.Fatalf("title = %q", got)
	}
	if _, err := native.Exec("ALTER TABLE conversation_summaries ADD COLUMN last_modified_time TEXT; UPDATE conversation_summaries SET title='Changed with stale row timestamp', last_modified_time='2020-01-01T00:00:00Z'"); err != nil {
		t.Fatal(err)
	}
	agySync(t, conn, adapters, &since)
	if got := title(); got != "Changed with stale row timestamp" {
		t.Fatalf("title = %q", got)
	}
	if _, err := native.Exec("DELETE FROM conversation_summaries"); err != nil {
		t.Fatal(err)
	}
	agySync(t, conn, adapters, &since)
	if got := title(); got != "Inspect the example project" {
		t.Fatalf("title = %q", got)
	}
}

func workflowRows(t testing.TB, conn *store.Connection, like string) []bool {
	t.Helper()
	rows, err := conn.Query("SELECT archived_at IS NOT NULL FROM files WHERE path LIKE ?1", "%"+like+"%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var archived []bool
	for rows.Next() {
		var value bool
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		archived = append(archived, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return archived
}

// Claude Code keeps a workflow's bookkeeping beside its agents' transcripts,
// at `<session>/subagents/workflows/wf_*/journal.jsonl`: one `started` and one
// `result` record per agent, no conversation. Every `.jsonl` under the store
// was indexed as a session, so each journal became an empty subagent session
// whose project was the `wf_*` folder name - 257 of them on one machine - and
// when one was deleted it was archived, although archiving is documented as
// skipping a session with nothing indexed.
func TestAWorkflowJournalIsNotASessionAndAnEmptyOneIsNotArchived(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, ".claude/projects/proj-a")
	fixture, err := filepath.Abs("testdata/claude-code/proj-a/0a000000-0000-4000-8000-000000000001.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(proj, "0a000000-0000-4000-8000-000000000001/subagents/workflows/wf_1")
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	cdaWriteFile(t, filepath.Join(proj, "0a000000-0000-4000-8000-000000000001.jsonl"), string(data))
	cdaWriteFile(t, filepath.Join(workflow, "agent-a1.jsonl"), string(data))
	cdaWriteFile(t, filepath.Join(workflow, "journal.jsonl"),
		"{\"type\":\"started\",\"key\":\"k\",\"agentId\":\"a1\"}\n"+
			"{\"type\":\"result\",\"key\":\"k\",\"agentId\":\"a1\",\"result\":\"done\"}\n")
	// A transcript with nothing in it to index.
	empty := filepath.Join(proj, "0b000000-0000-4000-8000-000000000002.jsonl")
	cdaWriteFile(t, empty, "{\"type\":\"file-history-snapshot\"}\n")

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	conn := agyOpenIndex(t, filepath.Join(home, "data"))
	agySync(t, conn, Named("claude-code"), nil)

	if got := workflowRows(t, conn, "agent-a1"); !slices.Equal(got, []bool{false}) {
		t.Fatalf("the agent transcript is indexed: %v", got)
	}
	if got := workflowRows(t, conn, "journal.jsonl"); len(got) != 0 {
		t.Fatalf("the workflow journal was indexed as a session: %v", got)
	}
	if got := workflowRows(t, conn, "0b000000"); !slices.Equal(got, []bool{false}) {
		t.Fatalf("rows = %v", got)
	}

	if err := os.Remove(empty); err != nil {
		t.Fatal(err)
	}
	agySync(t, conn, Named("claude-code"), nil)
	if got := workflowRows(t, conn, "0b000000"); len(got) != 0 {
		t.Fatalf("a gone session with nothing indexed was kept as archived: %v", got)
	}
}

// An older version archived every gone session, the empty journals included,
// and #58 only stopped new ones: those already archived stayed, each listed
// with its `wf_*` folder as a project - 81 on one machine. Opening the index
// drops an archived session with no transcript, unless the user tagged, noted
// or summarized it.
func TestAnEmptySessionAnOlderVersionArchivedIsDroppedOnOpen(t *testing.T) {
	data := t.TempDir()
	t.Setenv("SESSIONWIKI_DATA", data)
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range [][2]string{
		{"journal", "[]"},
		{"kept", `[["user","hi"]]`},
		{"noted", "[]"},
		{"summarized", "[]"},
		{"tagged", "[]"},
	} {
		sid, transcript := entry[0], entry[1]
		if _, err := conn.Exec(`INSERT INTO files(path, mtime, size, session_id, tool, project, title, started,
                               msg_count, kind, archived_at)
             VALUES (?1, 0, 0, ?1, 'claude-code', 'wf_1', 't', '2026-10-01T10:00:00+00:00',
                     0, 'sub', '2026-10-02 10:00:00')`, sid); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(`INSERT INTO archive(session_id, path, mtime, size, tool, project, title, started,
                                 msg_count, kind, transcript, touched, archived_at)
             VALUES (?1, ?1, 0, 0, 'claude-code', 'wf_1', 't', '2026-10-01T10:00:00+00:00',
                     0, 'sub', ?2, '[]', '2026-10-02 10:00:00')`, sid, transcript); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Exec("INSERT INTO messages(session_id, role, text) VALUES ('kept', 'user', 'hi')"); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"INSERT INTO tags(session_id, tag) VALUES ('tagged', 'keep')",
		"INSERT INTO notes(session_id, note, updated) VALUES ('noted', 'n', '2026-10-03')",
		"INSERT INTO summaries(session_id, summary, created) VALUES ('summarized', 's', '2026-10-03')",
	} {
		if _, err := conn.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	left := func(table string) []string {
		t.Helper()
		rows, err := conn.Query("SELECT session_id FROM " + table + " ORDER BY session_id")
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
	want := []string{"kept", "noted", "summarized", "tagged"}
	if files := left("files"); !slices.Equal(files, want) {
		t.Fatalf("files = %v, want %v", files, want)
	}
	if archive := left("archive"); !slices.Equal(archive, want) {
		t.Fatalf("archive = %v, want %v", archive, want)
	}
}
