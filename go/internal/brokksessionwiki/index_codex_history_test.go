// Port of the tests in brokk-sessionwiki 0.34.30 src/index/codex_history_tests.rs.
//
// Codex now keeps most of its history in `thread_history_1.sqlite`, and the
// rollout files it migrated from disappear. On one reporter's machine 2,987
// threads had history but only 128 were indexed, all from the rollouts left
// in `sessions/`; 47 more rollouts sat in `archived_sessions/`, never scanned.

package brokksessionwiki

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const (
	codexGone = "019a0000-0000-7000-8000-000000000001"
	codexLive = "019a0000-0000-7000-8000-000000000002"
	codexNew  = "019a0000-0000-7000-8000-000000000003"
)

func codexHistoryAdapters(home string) []Adapter {
	return []Adapter{CodexInHome(home), CodexArchivedIn(home), CodexHistoryInHome(home)}
}

func codexRollout(t testing.TB, home, dir, id, text string) string {
	t.Helper()
	path := filepath.Join(home, dir, "2026/10/01", fmt.Sprintf("rollout-2026-10-01T10-00-00-%s.jsonl", id))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"timestamp":"2026-10-01T10:00:00Z","type":"session_meta","payload":{"id":"%s","cwd":"/repo"}}`+"\n"+
		`{"timestamp":"2026-10-01T10:00:01Z","type":"event_msg","payload":{"type":"user_message","message":"%s"}}`+"\n", id, text)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

type codexHistoryThread struct {
	id     string
	source string
	items  []codexObj
}

// codexHistory writes a Codex history db and its thread registry with one row
// per thread.
func codexHistory(t testing.TB, home string, threads ...codexHistoryThread) {
	t.Helper()
	db, err := store.OpenConnection(filepath.Join(home, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE thread_items(thread_id TEXT NOT NULL, turn_id TEXT NOT NULL,
            item_id TEXT NOT NULL, rollout_ordinal INTEGER NOT NULL,
            created_at_ms INTEGER NOT NULL, item_json TEXT NOT NULL,
            item_type TEXT NOT NULL DEFAULT '', updated_at_ordinal INTEGER NOT NULL DEFAULT 0,
            started_at_ms INTEGER, completed_at_ms INTEGER,
            PRIMARY KEY (thread_id, turn_id, item_id));`); err != nil {
		t.Fatal(err)
	}
	state, err := store.OpenConnection(filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if _, err := state.Exec(`CREATE TABLE threads(id TEXT PRIMARY KEY, rollout_path TEXT NOT NULL,
                cwd TEXT NOT NULL, title TEXT NOT NULL, source TEXT NOT NULL,
                thread_source TEXT, history_mode TEXT NOT NULL DEFAULT 'paginated');`); err != nil {
		t.Fatal(err)
	}
	for _, thread := range threads {
		source := "cli"
		if thread.source == "subagent" {
			source = `{"subagent":{"thread_spawn":{"depth":1}}}`
		}
		if _, err := state.Exec(`INSERT INTO threads(id, rollout_path, cwd, title, source, thread_source)
                 VALUES (?1, ?2, '/repo', 'registry title', ?3, ?4)`,
			thread.id, filepath.Join(home, fmt.Sprintf("sessions/gone-%s.jsonl", thread.id)), source, thread.source); err != nil {
			t.Fatal(err)
		}
		for n, item := range thread.items {
			if _, err := db.Exec(`INSERT INTO thread_items(thread_id, turn_id, item_id, rollout_ordinal,
                    created_at_ms, item_json, item_type)
                 VALUES (?1, 't1', ?2, ?3, ?4, ?5, ?6)`,
				thread.id, fmt.Sprintf("i%d", n), int64(n), int64(1_790_000_000_000)+int64(n)*1000,
				codexJSON(t, item), item["type"].(string)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func codexHistoryUser(text string) codexObj {
	return codexObj{"type": "userMessage", "id": "u", "content": []any{codexObj{"type": "text", "text": text}}}
}

func codexHistoryAgent(text string) codexObj {
	return codexObj{"type": "agentMessage", "id": "a", "text": text}
}

// codexHistoryIndex is the `index()` helper: an index with the cache schema.
// Rust makes it with `create_cache_schema` on an in-memory connection; this
// opens a fresh index file, whose open creates the same schema.
func codexHistoryIndex(t testing.TB) *store.Connection {
	t.Helper()
	t.Setenv("SESSIONWIKI_DATA", t.TempDir())
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// codexAddTag is `index::add_tag`: the tag trimmed, lowercased and NFC
// normalized, kept once per session.
func codexAddTag(t testing.TB, conn *store.Connection, sessionID, tag string) {
	t.Helper()
	tag = NFC(strings.ToLower(strings.TrimSpace(tag)))
	if tag == "" || strings.Contains(tag, ",") {
		t.Fatal("a tag must be non-empty and contain no commas")
	}
	if _, err := conn.Exec("INSERT OR IGNORE INTO tags(session_id, tag) VALUES (?1, ?2)", sessionID, tag); err != nil {
		t.Fatal(err)
	}
}

// codexSetSummary is `index::set_summary`: the synopsis, redacted, stored
// for the session.
func codexSetSummary(t testing.TB, conn *store.Connection, sessionID, summary string) {
	t.Helper()
	if _, err := conn.Exec(`INSERT OR REPLACE INTO summaries(session_id, summary, created)
         VALUES (?1, ?2, datetime('now'))`, sessionID, Redact(summary)); err != nil {
		t.Fatal(err)
	}
}

type codexRow struct {
	path     string
	archived bool
}

// codexRows is (path, archived) of every Codex row, in path order.
func codexRows(t testing.TB, c *store.Connection) []codexRow {
	t.Helper()
	rows, err := c.Query("SELECT path, archived_at IS NOT NULL FROM files WHERE tool = 'codex' ORDER BY path")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []codexRow
	for rows.Next() {
		var row codexRow
		if err := rows.Scan(&row.path, &row.archived); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func codexMessagesMatching(t testing.TB, c *store.Connection, text string) int64 {
	t.Helper()
	var count int64
	if err := c.QueryRow("SELECT count(*) FROM messages WHERE text = ?1", text).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func codexSync(t testing.TB, c *store.Connection, home string) {
	t.Helper()
	if err := SyncWith(c, codexHistoryAdapters(home), nil); err != nil {
		t.Fatal(err)
	}
}

func TestAThreadWhoseRolloutIsGoneIsIndexedFromThreadHistory(t *testing.T) {
	home := t.TempDir()
	codexRollout(t, home, "sessions", codexLive, "kept in a rollout")
	codexHistory(t, home,
		codexHistoryThread{codexGone, "user", []codexObj{
			codexHistoryUser("prune restic snapshots"),
			codexHistoryAgent("pruned three snapshots"),
		}},
		codexHistoryThread{codexLive, "user", []codexObj{codexHistoryUser("kept in a rollout")}},
	)
	c := codexHistoryIndex(t)
	codexSync(t, c, home)

	rows := codexRows(t, c)
	if len(rows) != 2 {
		t.Fatalf("one row per thread: %v", rows)
	}
	var gone *codexRow
	for i := range rows {
		if id, ok := NativeIDOf(rows[i].path); ok && id == codexGone {
			gone = &rows[i]
		}
	}
	if gone == nil {
		t.Fatal("the thread without a rollout is indexed")
	}
	if gone.archived {
		t.Fatal("it is live, not archived")
	}
	if n := codexMessagesMatching(t, c, "prune restic snapshots"); n != 1 {
		t.Fatalf("got %d", n)
	}
	if n := codexMessagesMatching(t, c, "pruned three snapshots"); n != 1 {
		t.Fatalf("got %d", n)
	}
	if n := codexMessagesMatching(t, c, "kept in a rollout"); n != 1 {
		t.Fatalf("a thread that still has its rollout is read from the rollout alone: got %d", n)
	}
	var project string
	if err := c.QueryRow("SELECT project FROM files WHERE path = ?1", gone.path).Scan(&project); err != nil {
		t.Fatal(err)
	}
	if project != ProjectKey("/repo") {
		t.Fatalf("project %q", project)
	}
}

func TestASubagentThreadFromHistoryIsASubagent(t *testing.T) {
	home := t.TempDir()
	codexHistory(t, home, codexHistoryThread{codexGone, "subagent", []codexObj{codexHistoryAgent("worker output")}})
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	var kind string
	if err := c.QueryRow("SELECT kind FROM files WHERE tool = 'codex'").Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "sub" {
		t.Fatalf("kind %q", kind)
	}
}

func TestHistoryToolCallsKeepTheirOutcomeAndEditedFiles(t *testing.T) {
	home := t.TempDir()
	codexHistory(t, home, codexHistoryThread{codexGone, "user", []codexObj{
		{"type": "commandExecution", "id": "c1", "command": "cargo test",
			"cwd": "/repo", "status": "failed", "aggregatedOutput": "1 failed", "exitCode": 101},
		{"type": "fileChange", "id": "f1", "status": "completed",
			"changes": []any{codexObj{"path": "/repo/src/lib.rs", "kind": codexObj{"type": "update", "move_path": nil}, "diff": "@@ -1 +1 @@\n-a\n+b\n"}}},
		{"type": "mcpToolCall", "id": "m1", "server": "playwright",
			"tool": "browser_click", "status": "failed", "arguments": codexObj{"ref": "e1"},
			"result": nil, "error": codexObj{"message": "element not found"}},
		{"type": "mcpToolCall", "id": "m2", "server": "playwright",
			"tool": "browser_tabs", "status": "completed", "arguments": codexObj{},
			"result": codexObj{"content": []any{codexObj{"type": "text", "text": "0: about:blank"}}}, "error": nil},
		// Refused at approval: it never ran, so it is not a success.
		{"type": "commandExecution", "id": "c2", "command": "rm -rf build",
			"cwd": "/repo", "status": "declined", "aggregatedOutput": nil, "exitCode": nil},
	}})
	adapter := CodexHistoryInHome(home)
	shared := adapter.Store()
	if shared == nil {
		t.Fatal("the history db is a store")
	}
	if len(shared.Keys) != 1 {
		t.Fatalf("got %d keys", len(shared.Keys))
	}
	session, err := adapter.ParseKey(shared.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		text    string
		isError bool
	}
	var results []result
	var calls []string
	for _, m := range session.Messages {
		part, ok := m.Tool.(*ToolEventPart)
		if !ok {
			continue
		}
		switch p := part.Part.(type) {
		case ToolPartResult:
			results = append(results, result{p.Result.Text, p.Result.IsError})
		case ToolPartCall:
			calls = append(calls, p.Call.Name)
		}
	}
	wantResults := []result{
		{"1 failed", true},
		{"", false},
		{"element not found", true},
		{"0: about:blank", false},
		{"", true},
	}
	if !reflect.DeepEqual(results, wantResults) {
		t.Fatalf("got %v want %v", results, wantResults)
	}
	wantCalls := []string{"exec_command", "apply_patch", "browser_click", "browser_tabs", "exec_command"}
	if !reflect.DeepEqual(calls, wantCalls) {
		t.Fatalf("got %v want %v", calls, wantCalls)
	}
}

// A patch refused at approval, or one that failed to apply, stays in the
// transcript like any other attempt.
func TestADeclinedOrFailedFileChangeStaysInTheTranscript(t *testing.T) {
	home := t.TempDir()
	change := func(id, status, path string) codexObj {
		return codexObj{"type": "fileChange", "id": id, "status": status,
			"changes": []any{codexObj{"path": path, "kind": codexObj{"type": "update", "move_path": nil}, "diff": "@@ -1 +1 @@\n-a\n+b\n"}}}
	}
	codexHistory(t, home, codexHistoryThread{codexGone, "user", []codexObj{
		change("f1", "completed", "/repo/src/applied.rs"),
		change("f2", "declined", "/repo/src/declined.rs"),
		change("f3", "failed", "/repo/src/failed.rs"),
	}})
	adapter := CodexHistoryInHome(home)
	shared := adapter.Store()
	if shared == nil {
		t.Fatal("the history db is a store")
	}
	session, err := adapter.ParseKey(shared.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	patches := 0
	for _, m := range session.Messages {
		if part, ok := m.Tool.(*ToolEventPart); ok {
			if call, ok := part.Part.(ToolPartCall); ok && call.Call.Name == "apply_patch" {
				patches++
			}
		}
	}
	if patches != 3 {
		t.Fatalf("every attempt stays in the transcript: %d", patches)
	}
}

func TestArchivedSessionsRolloutsAreIndexed(t *testing.T) {
	home := t.TempDir()
	codexRollout(t, home, "archived_sessions", codexGone, "an archived thread")
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	if n := codexMessagesMatching(t, c, "an archived thread"); n != 1 {
		t.Fatalf("got %d", n)
	}
	if rows := codexRows(t, c); len(rows) != 1 {
		t.Fatalf("%v", rows)
	}
}

// codexCount runs a count query with one argument.
func codexCount(t testing.TB, c *store.Connection, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := c.QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// Codex archives a thread by moving its rollout into `archived_sessions/`.
// The old path is gone, so its row is kept as archived; the new path must not
// add a second listing of the same conversation beside it.
func TestARolloutMovedToArchivedSessionsIsListedOnceAndKeepsItsCuration(t *testing.T) {
	home := t.TempDir()
	before := codexRollout(t, home, "sessions", codexGone, "moved later")
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	var oldSid string
	if err := c.QueryRow("SELECT session_id FROM files WHERE tool = 'codex'").Scan(&oldSid); err != nil {
		t.Fatal(err)
	}
	codexAddTag(t, c, oldSid, "release")
	codexSetSummary(t, c, oldSid, "a synopsis the user paid for")

	after := filepath.Join(home, "archived_sessions", filepath.Base(before))
	if err := os.MkdirAll(filepath.Dir(after), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(before, after); err != nil {
		t.Fatal(err)
	}
	codexSync(t, c, home)

	if got, want := codexRows(t, c), []codexRow{{after, false}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if n := codexMessagesMatching(t, c, "moved later"); n != 1 {
		t.Fatalf("got %d", n)
	}
	tagged := codexCount(t, c, `SELECT count(*) FROM tags t JOIN files f ON f.session_id = t.session_id
             WHERE t.tag = 'release' AND f.path = ?1`, after)
	if tagged != 1 {
		t.Fatalf("the tag follows the session to its new path: %d", tagged)
	}
	summarized := codexCount(t, c, `SELECT count(*) FROM summaries s JOIN files f ON f.session_id = s.session_id
             WHERE f.path = ?1`, after)
	if summarized != 1 {
		t.Fatalf("the summary follows the session too: %d", summarized)
	}
	if n := codexCount(t, c, "SELECT count(*) FROM archive"); n != 0 {
		t.Fatalf("archive rows: %d", n)
	}
}

// After the migration Codex can drop a rollout whose thread lives on in the
// history db. The conversation moves from the rollout row to the history row.
func TestARolloutDeletedAfterMigrationContinuesAsItsHistoryRow(t *testing.T) {
	home := t.TempDir()
	file := codexRollout(t, home, "sessions", codexGone, "migrated thread")
	codexHistory(t, home, codexHistoryThread{codexGone, "user", []codexObj{codexHistoryUser("migrated thread")}})
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	if got, want := codexRows(t, c), []codexRow{{file, false}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("while the rollout exists it is the only source: got %v want %v", got, want)
	}

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	codexSync(t, c, home)
	rows := codexRows(t, c)
	if len(rows) != 1 {
		t.Fatalf("%v", rows)
	}
	if rows[0].archived {
		t.Fatal("archived")
	}
	if id, ok := NativeIDOf(rows[0].path); !ok || id != codexGone {
		t.Fatalf("native id %q %v", id, ok)
	}
	if n := codexMessagesMatching(t, c, "migrated thread"); n != 1 {
		t.Fatalf("got %d", n)
	}
}

// A rollout that held more than the history row (a partial projection) must
// not be replaced by it: the archived copy stays.
func TestAShorterHistoryRowDoesNotReplaceAKeptRollout(t *testing.T) {
	home := t.TempDir()
	file := codexRollout(t, home, "sessions", codexGone, "first prompt")
	handle, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.WriteString("{\"timestamp\":\"2026-10-01T10:00:02Z\",\"type\":\"event_msg\",\"payload\":{\"type\":\"user_message\",\"message\":\"second prompt\"}}\n"); err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	codexHistory(t, home, codexHistoryThread{codexGone, "user", []codexObj{codexHistoryUser("first prompt")}})
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	codexSync(t, c, home)
	if n := codexMessagesMatching(t, c, "second prompt"); n != 1 {
		t.Fatalf("got %d", n)
	}
	if rows := codexRows(t, c); len(rows) != 2 {
		t.Fatalf("%v", rows)
	}
}

func TestEveryCodexStoreSyncsUnderTheCodexToolName(t *testing.T) {
	names := []string{}
	for _, adapter := range Named("codex") {
		names = append(names, adapter.Name())
	}
	if want := []string{"codex", "codex", "codex"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("got %v", names)
	}
}

func codexCompress(t testing.TB, path string) string {
	t.Helper()
	zst := strings.TrimSuffix(path, ".jsonl") + ".jsonl.zst"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(zst, encoder.EncodeAll(raw, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	return zst
}

// Codex compresses older rollouts in place. On one machine 678 of 684
// rollouts were `.jsonl.zst`; none were indexed, and the 667 already indexed
// were kept as deleted sessions once their `.jsonl` disappeared.
func TestARolloutCompressedInPlaceIsReadAndListedOnce(t *testing.T) {
	home := t.TempDir()
	plain := codexRollout(t, home, "sessions", codexGone, "compressed later")
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	var oldSid string
	if err := c.QueryRow("SELECT session_id FROM files WHERE tool = 'codex'").Scan(&oldSid); err != nil {
		t.Fatal(err)
	}
	codexAddTag(t, c, oldSid, "keep")

	zst := codexCompress(t, plain)
	codexSync(t, c, home)
	if got, want := codexRows(t, c), []codexRow{{zst, false}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if n := codexMessagesMatching(t, c, "compressed later"); n != 1 {
		t.Fatalf("got %d", n)
	}
	tagged := codexCount(t, c, `SELECT count(*) FROM tags t JOIN files f ON f.session_id = t.session_id
             WHERE t.tag = 'keep' AND f.path = ?1`, zst)
	if tagged != 1 {
		t.Fatalf("got %d", tagged)
	}
}

func TestAThreadWithACompressedRolloutIsNotReadFromHistory(t *testing.T) {
	home := t.TempDir()
	codexCompress(t, codexRollout(t, home, "sessions", codexGone, "only once"))
	codexHistory(t, home, codexHistoryThread{codexGone, "user", []codexObj{codexHistoryUser("only once")}})
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	if rows := codexRows(t, c); len(rows) != 1 {
		t.Fatalf("%v", rows)
	}
	if n := codexMessagesMatching(t, c, "only once"); n != 1 {
		t.Fatalf("got %d", n)
	}
}

// The other direction: a rollout taken back out of `archived_sessions`. The
// fold looked only at rows already archived, and the old row was still live
// when the new one was indexed, so both stayed listed and the tag stayed
// behind on the archived one.
func TestARolloutMovedBackFromArchivedSessionsIsListedOnceAndKeepsItsTags(t *testing.T) {
	home := t.TempDir()
	before := codexRollout(t, home, "archived_sessions", codexGone, "came back")
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	var oldSid string
	if err := c.QueryRow("SELECT session_id FROM files WHERE tool = 'codex'").Scan(&oldSid); err != nil {
		t.Fatal(err)
	}
	codexAddTag(t, c, oldSid, "keep")

	after := filepath.Join(home, "sessions/2026/10/01", filepath.Base(before))
	if err := os.MkdirAll(filepath.Dir(after), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(before, after); err != nil {
		t.Fatal(err)
	}
	codexSync(t, c, home)

	if got, want := codexRows(t, c), []codexRow{{after, false}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	tagged := codexCount(t, c, `SELECT count(*) FROM tags t JOIN files f ON f.session_id = t.session_id
             WHERE t.tag = 'keep' AND f.path = ?1`, after)
	if tagged != 1 {
		t.Fatalf("the tag follows the session to its new path: %d", tagged)
	}
}

// Two rollout files of one thread that both exist are two files, not a move:
// neither is folded into the other.
func TestTwoLiveCopiesOfARolloutAreNotFolded(t *testing.T) {
	home := t.TempDir()
	first := codexRollout(t, home, "sessions", codexGone, "kept twice")
	second := filepath.Join(home, "archived_sessions/2026/10/01", filepath.Base(first))
	if err := os.MkdirAll(filepath.Dir(second), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, data, 0o644); err != nil {
		t.Fatal(err)
	}
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	codexSync(t, c, home)
	if rows := codexRows(t, c); len(rows) != 2 {
		t.Fatalf("%v", rows)
	}
}

// codexAddThread registers thread id and writes its one user message through
// db.
func codexAddThread(t testing.TB, home string, db *store.Connection, id, text string) {
	t.Helper()
	state, err := store.OpenConnection(filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if _, err := state.Exec(`INSERT INTO threads(id, rollout_path, cwd, title, source)
             VALUES (?1, '', '/repo', 'registry title', 'cli')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO thread_items(thread_id, turn_id, item_id, rollout_ordinal,
            created_at_ms, item_json, item_type)
         VALUES (?1, 't1', 'i0', 0, 1790000100000, ?2, 'userMessage')`, id, codexJSON(t, codexHistoryUser(text))); err != nil {
		t.Fatal(err)
	}
}

// codexSettle dates the history db and its WAL file back a minute, as if
// Codex last wrote them then. A scan of files written moments ago is not
// kept.
func codexSettle(t testing.TB, home string) {
	t.Helper()
	minuteAgo := time.Now().Add(-60 * time.Second)
	for _, name := range []string{"thread_history_1.sqlite", "thread_history_1.sqlite-wal"} {
		path := filepath.Join(home, name)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if err := os.Chtimes(path, minuteAgo, minuteAgo); err != nil {
			t.Fatal(err)
		}
	}
}

// codexScanCounter reads codexThreadScans relative to its value now: Rust's
// THREAD_SCANS is a thread-local, so a test sees only its own scans.
func codexScanCounter() func() int64 {
	base := codexThreadScans.Load()
	return func() int64 { return codexThreadScans.Load() - base }
}

// Listing the threads reads every row of `thread_items`, and the db can hold
// gigabytes. A sync while the db is unchanged reuses the last list.
func TestAnUnchangedHistoryDbIsNotReadAgain(t *testing.T) {
	home := t.TempDir()
	codexHistory(t, home, codexHistoryThread{codexGone, "user", []codexObj{codexHistoryUser("prune restic snapshots")}})
	codexSettle(t, home)
	threadScans := codexScanCounter()
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	scans := threadScans()
	if scans <= 0 {
		t.Fatal("no scan")
	}

	codexSync(t, c, home)
	if got := threadScans(); got != scans {
		t.Fatalf("the unchanged db is not read: %d, then %d", scans, got)
	}
	rows := codexRows(t, c)
	if len(rows) != 1 {
		t.Fatalf("%v", rows)
	}
	if rows[0].archived {
		t.Fatal("the reused thread list keeps the thread live")
	}

	db, err := store.OpenConnection(filepath.Join(home, "thread_history_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	codexAddThread(t, home, db, codexNew, "rotate the backup key")
	db.Close()
	codexSync(t, c, home)
	if threadScans() <= scans {
		t.Fatal("a changed db is read again")
	}
	if n := codexMessagesMatching(t, c, "rotate the backup key"); n != 1 {
		t.Fatalf("got %d", n)
	}
}

// Codex writes through the WAL, so a new thread can leave the main db file
// exactly as it was.
func TestAThreadWrittenOnlyToTheWalIsFound(t *testing.T) {
	home := t.TempDir()
	codexHistory(t, home, codexHistoryThread{codexGone, "user", []codexObj{codexHistoryUser("prune restic snapshots")}})
	path := filepath.Join(home, "thread_history_1.sqlite")
	writer, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	var mode string
	if err := writer.QueryRow("PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("mode %q", mode)
	}
	if _, err := writer.Exec("PRAGMA wal_autocheckpoint = 0"); err != nil {
		t.Fatal(err)
	}
	codexSettle(t, home)
	threadScans := codexScanCounter()
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	scans := threadScans()
	type stamp struct {
		size     int64
		modified time.Time
	}
	mainFile := func(path string) stamp {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return stamp{info.Size(), info.ModTime()}
	}
	before := mainFile(path)

	codexAddThread(t, home, writer, codexNew, "rotate the backup key")
	if after := mainFile(path); after != before {
		t.Fatalf("the new thread is only in the WAL: %v then %v", before, after)
	}
	codexSync(t, c, home)
	if threadScans() <= scans {
		t.Fatal("a changed WAL is read again")
	}
	if n := codexMessagesMatching(t, c, "rotate the backup key"); n != 1 {
		t.Fatalf("got %d", n)
	}
}

// A scan right after a write can miss a commit SQLite has written but not yet
// published, so it is not kept until the files have been unchanged a while.
func TestAHistoryDbWrittenMomentsAgoIsReadOnEverySync(t *testing.T) {
	home := t.TempDir()
	codexHistory(t, home, codexHistoryThread{codexGone, "user", []codexObj{codexHistoryUser("prune restic snapshots")}})
	threadScans := codexScanCounter()
	c := codexHistoryIndex(t)
	codexSync(t, c, home)
	scans := threadScans()
	codexSync(t, c, home)
	if threadScans() <= scans {
		t.Fatal("not read again")
	}
}
