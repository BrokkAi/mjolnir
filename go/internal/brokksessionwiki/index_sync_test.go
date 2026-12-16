// Port of the sync half of the tests in brokk-sessionwiki 0.34.30
// src/index.rs: redaction_tests and embedder_hook_tests.

package brokksessionwiki

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func syncTestString(t *testing.T, conn store.Queryer, query string, args ...any) string {
	t.Helper()
	value, err := queryString(conn, query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return value
}

func syncTestInt(t *testing.T, conn store.Queryer, query string, args ...any) int64 {
	t.Helper()
	value, err := queryInt(conn, query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return value
}

func syncTestSession(id, tool, path, project, title string, messages ...Message) *Session {
	return &Session{ID: id, Tool: tool, Path: path, Project: project, Title: title, Messages: messages}
}

func TestIndexRedactsSecretsInMessagesTitlesAndSummaries(t *testing.T) {
	c := openMemory(t)
	if err := createCacheSchema(c); err != nil {
		t.Fatal(err)
	}
	session := syncTestSession("sx", "claude-code", "/s.jsonl", "/p",
		"title with AKIAIOSFODNN7EXAMPLE in it",
		Message{Role: RoleUser, Text: "my key is sk-abcdef012345678901234567890123 ok"})
	tx, err := c.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := indexOne(tx, session, "/s.jsonl", 0, 0, ToolOutputModeFull, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	msg := syncTestString(t, c, "SELECT text FROM messages WHERE session_id='sx'")
	if strings.Contains(msg, "sk-abcdef") {
		t.Fatalf("message secret redacted: %s", msg)
	}
	if !strings.Contains(msg, "[redacted:openai]") {
		t.Fatal(msg)
	}
	// Title is durable (copied into archives) - must be redacted too.
	title := syncTestString(t, c, "SELECT title FROM files WHERE session_id='sx'")
	if strings.Contains(title, "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("title secret redacted: %s", title)
	}
	// LLM synopsis can echo a secret into the durable summaries table.
	if err := SetSummary(c, "sx", "we set sk-abcdef012345678901234567890123 as the key"); err != nil {
		t.Fatal(err)
	}
	sum := syncTestString(t, c, "SELECT summary FROM summaries WHERE session_id='sx'")
	if strings.Contains(sum, "sk-abcdef") {
		t.Fatalf("summary secret redacted: %s", sum)
	}
}

// fakeStore is a shared-store adapter an embedding program could supply: it
// lists only the keys under its own prefix and reconciles only that prefix.
type fakeStore struct {
	AdapterDefaults
	keys  []StoreKey
	scope *string
}

func (f *fakeStore) Name() string { return "mjolnir" }

// Root is any existing directory: the reconciliation guard only asks whether
// the store root is still there.
func (f *fakeStore) Root() (string, bool) {
	dir, err := os.Getwd()
	return dir, err == nil
}

func (f *fakeStore) Discover() Discovered { return Discovered{} }

func (f *fakeStore) Parse(string) (*Session, error) { return nil, errors.New("shared store") }

func (f *fakeStore) Store() *Store {
	return &Store{Keys: slices.Clone(f.keys)}
}

func (f *fakeStore) ParseKey(key string) (*Session, error) {
	id := key[strings.LastIndex(key, "/")+1:]
	return syncTestSession(id, "mjolnir", key, "/proj", "a restored session",
		Message{Role: RoleUser, Text: "make the tests green"}), nil
}

func (f *fakeStore) ReconcileScope() (string, bool) {
	if f.scope == nil {
		return "", false
	}
	return *f.scope, true
}

func strPtr(s string) *string { return &s }

func insertLiveRow(t *testing.T, c store.Queryer, path, sid string) {
	t.Helper()
	mustExec(t, c,
		`INSERT INTO files(path, session_id, tool, mtime, size, project, title, msg_count, kind)
         VALUES(?1, ?2, 'mjolnir', 0, 0, '/proj', 't', 1, 'session')`, path, sid)
	mustExec(t, c, "INSERT INTO messages(session_id, role, text) VALUES(?1,'user','hello')", sid)
}

func archivedAtOf(t *testing.T, c store.Queryer, path string) *string {
	t.Helper()
	var archived *string
	if err := c.QueryRow("SELECT archived_at FROM files WHERE path = ?1", path).Scan(&archived); err != nil {
		t.Fatal(err)
	}
	return archived
}

func memoryIndex(t *testing.T) *store.Connection {
	t.Helper()
	c := openMemory(t)
	if err := createCacheSchema(c); err != nil {
		t.Fatal(err)
	}
	return c
}

func mustSync(t *testing.T, c *store.Connection, adapters []Adapter, since *int64) {
	t.Helper()
	if err := SyncWith(c, adapters, since); err != nil {
		t.Fatal(err)
	}
}

func int64Ptr(v int64) *int64 { return &v }

// Two installations of one tool share a tool name and one index. A sync
// driven by the first must not archive the second's rows just because it
// never lists them.
func TestReconcileScopeLimitsArchivingToTheAdaptersOwnKeys(t *testing.T) {
	c := memoryIndex(t)
	insertLiveRow(t, c, "/data/one/sess-a", "sa")
	insertLiveRow(t, c, "/data/two/sess-b", "sb")

	mustSync(t, c, []Adapter{&fakeStore{scope: strPtr("/data/one/")}}, nil)

	if archivedAtOf(t, c, "/data/one/sess-a") == nil {
		t.Fatal("the in-scope row the adapter no longer lists must be archived")
	}
	if archivedAtOf(t, c, "/data/two/sess-b") != nil {
		t.Fatal("the other installation's row must be left live")
	}
}

// Without a scope the adapter still speaks for every row of its tool.
func TestAnUnscopedAdapterStillArchivesEveryRowOfItsTool(t *testing.T) {
	c := memoryIndex(t)
	insertLiveRow(t, c, "/data/one/sess-a", "sa")
	insertLiveRow(t, c, "/data/two/sess-b", "sb")

	mustSync(t, c, []Adapter{&fakeStore{}}, nil)

	if archivedAtOf(t, c, "/data/one/sess-a") == nil {
		t.Fatal("sess-a must be archived")
	}
	if archivedAtOf(t, c, "/data/two/sess-b") == nil {
		t.Fatal("sess-b must be archived")
	}
}

func TestASharedStoreRestoresAnArchivedRowWithoutAChangedToken(t *testing.T) {
	c := memoryIndex(t)
	key := "/data/one/sess-a"
	adapters := []Adapter{&fakeStore{keys: []StoreKey{{Key: key, Token: 42}}, scope: strPtr("/data/one/")}}
	mustSync(t, c, adapters, nil)
	messageID := syncTestInt(t, c, "SELECT id FROM messages WHERE session_id = 'sess-a'")
	if err := archiveSession(c, key, "sess-a"); err != nil {
		t.Fatal(err)
	}

	mustSync(t, c, adapters, int64Ptr(100))

	if got := archivedAtOf(t, c, key); got != nil {
		t.Fatalf("archived_at = %q", *got)
	}
	if got := syncTestInt(t, c, "SELECT id FROM messages WHERE session_id = 'sess-a'"); got != messageID {
		t.Fatalf("unchanged transcripts need no reparse: %d != %d", got, messageID)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM archive WHERE session_id = 'sess-a'"); got != 0 {
		t.Fatalf("archive rows: %d", got)
	}
}

func TestAFileStoreRestoresAnArchivedRowWithoutChangedFileMetadata(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions/2026/01/01/rollout-2026-01-01T10-00-00-abc.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(
		"{\"type\":\"session_meta\",\"payload\":{\"cwd\":\"/repo\"}}\n{\"type\":\"event_msg\",\"payload\":{\"type\":\"user_message\",\"message\":\"restic\"}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	adapters := []Adapter{CodexInHome(home)}
	c := memoryIndex(t)
	mustSync(t, c, adapters, nil)
	key := path
	sid := syncTestString(t, c, "SELECT session_id FROM files WHERE path = ?1", key)
	messageID := syncTestInt(t, c, "SELECT id FROM messages WHERE session_id = ?1 LIMIT 1", sid)
	if err := archiveSession(c, key, sid); err != nil {
		t.Fatal(err)
	}

	mustSync(t, c, adapters, int64Ptr(math.MaxInt64))

	if got := archivedAtOf(t, c, key); got != nil {
		t.Fatalf("archived_at = %q", *got)
	}
	if got := syncTestInt(t, c, "SELECT id FROM messages WHERE session_id = ?1 LIMIT 1", sid); got != messageID {
		t.Fatalf("unchanged files need no reparse: %d != %d", got, messageID)
	}

	if err := archiveSession(c, key, sid); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("{\"type\":\"event_msg\",\"payload\":{\"type\":\"user_message\",\"message\":\"new content\"}}\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	mustSync(t, c, adapters, int64Ptr(math.MaxInt64))
	if got := archivedAtOf(t, c, key); got != nil {
		t.Fatalf("archived_at = %q", *got)
	}
	if got := syncTestInt(t, c, "SELECT count(*) FROM messages WHERE session_id = ?1 AND text = 'new content'", sid); got != 1 {
		t.Fatalf("changed archived files must be reparsed: %d", got)
	}
}

// writeRollout writes a Codex rollout holding one user message per entry of
// texts.
func writeRollout(t *testing.T, path string, texts []string) {
	t.Helper()
	body := "{\"type\":\"session_meta\",\"payload\":{\"cwd\":\"/repo\"}}\n"
	for _, text := range texts {
		body += fmt.Sprintf("{\"type\":\"event_msg\",\"payload\":{\"type\":\"user_message\",\"message\":\"%s\"}}\n", text)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

type nativeIDFailureAdapter struct {
	Adapter
	fail  bool
	noID  bool
	reads int
}

func (a *nativeIDFailureAdapter) NativeIDDefinitive(key string) (string, bool, bool) {
	a.reads++
	if a.fail {
		return "wrong-fallback", true, false
	}
	if a.noID {
		return "", false, true
	}
	return NativeIDDefinitive(a.Adapter, key)
}

type nativeIDReplacingAdapter struct {
	Adapter
	replace func()
}

func (a *nativeIDReplacingAdapter) NativeIDDefinitive(key string) (string, bool, bool) {
	if a.replace != nil {
		replace := a.replace
		a.replace = nil
		replace()
	}
	return NativeIDDefinitive(a.Adapter, key)
}

func TestSyncRepairsSourceReplacedDuringNativeIDRead(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions/2026/01/01/rollout-2026-01-01T10-00-00-11111111-1111-4111-8111-111111111111.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	old := `{"type":"session_meta","payload":{"id":"old-id","cwd":"/repo"}}` + "\n" + `{"type":"event_msg","payload":{"type":"user_message","message":"old message"}}` + "\n"
	replacement := `{"type":"session_meta","payload":{"id":"replacement-id","cwd":"/repo"}}` + "\n" + `{"type":"event_msg","payload":{"type":"user_message","message":"replacement message"}}` + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	oldMtime, oldSize, err := FileChangeToken(path)
	if err != nil {
		t.Fatal(err)
	}
	adapter := &nativeIDReplacingAdapter{Adapter: CodexInHome(home), replace: func() {
		if err := os.WriteFile(path, []byte(replacement), 0o600); err != nil {
			t.Fatal(err)
		}
	}}
	conn := memoryIndex(t)
	read := func() (int64, int64, string, string) {
		t.Helper()
		var mtime, size int64
		var id, message string
		err := conn.QueryRow(`SELECT f.mtime, f.size, f.native_id, m.text FROM files f JOIN messages m ON m.session_id=f.session_id WHERE f.path=?`, path).Scan(&mtime, &size, &id, &message)
		if err != nil {
			t.Fatal(err)
		}
		return mtime, size, id, message
	}
	mustSync(t, conn, []Adapter{adapter}, nil)
	mtime, size, id, message := read()
	if mtime != oldMtime || size != oldSize || id != "replacement-id" || message != "old message" {
		t.Fatalf("first sync: token=(%d,%d) id=%q message=%q", mtime, size, id, message)
	}
	newMtime, newSize, err := FileChangeToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if newSize == oldSize {
		t.Fatal("replacement must change the indexed token")
	}
	mustSync(t, conn, []Adapter{adapter}, nil)
	mtime, size, id, message = read()
	if mtime != newMtime || size != newSize || id != "replacement-id" || message != "replacement message" {
		t.Fatalf("second sync: token=(%d,%d), want (%d,%d); id=%q message=%q", mtime, size, newMtime, newSize, id, message)
	}
}

func TestStaleMarkersKeepNativeIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark func(*store.Connection) error
	}{
		{"tool output", func(c *store.Connection) error { _, err := SetToolOutputMode(c, ToolOutputModeFull); return err }},
		{"codex MCP", func(c *store.Connection) error { return reparseCodexForMCPErrors(c) }},
		{"error snippet", func(c *store.Connection) error { return reparseEnvelopeErrorSnippets(c) }},
		{"reader fixes", func(c *store.Connection) error { return reparseAfterReaderFixes(c) }},
		{"large sessions", func(c *store.Connection) error { return reparseLargeWindowedSessions(c) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := memoryIndex(t)
			mustExec(t, c, `INSERT INTO files(path, session_id, tool, title, mtime, size, reader, native_id) VALUES ('/native', 'native', 'codex', '[large] transcript', 7, 9, 0, 'Header-ID');
    INSERT INTO messages(session_id, role, text) VALUES ('native', 'tool', '⇒ error · failure — {');`)
			if err := tc.mark(c); err != nil {
				t.Fatal(err)
			}
			var mtime, size int64
			var id *string
			if err := c.QueryRow("SELECT mtime, size, native_id FROM files WHERE session_id='native'").Scan(&mtime, &size, &id); err != nil {
				t.Fatal(err)
			}
			if mtime != -1 || size != -1 || id == nil || *id != "Header-ID" {
				t.Fatalf("stale row: mtime=%d size=%d id=%v", mtime, size, id)
			}
		})
	}
}

func TestSyncFillsNativeIDAndRetriesUnreadableIdentity(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions/2026/01/01")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-01-01T10-00-00-11111111-1111-4111-8111-111111111111.jsonl")
	body := `{"type":"session_meta","payload":{"id":"UPPER-Header-ID","cwd":"/repo"}}` + "\n" + `{"type":"event_msg","payload":{"type":"user_message","message":"fixture"}}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := &nativeIDFailureAdapter{Adapter: CodexInHome(home), fail: true}
	conn := memoryIndex(t)
	mustSync(t, conn, []Adapter{adapter}, nil)
	var id *string
	read := func() {
		t.Helper()
		if err := conn.QueryRow(`SELECT native_id FROM files WHERE path=?`, path).Scan(&id); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if id != nil {
		t.Fatalf("failed identity read cached %q", *id)
	}
	adapter.fail = false
	mustSync(t, conn, []Adapter{adapter}, nil)
	read()
	if id == nil || *id != "UPPER-Header-ID" {
		t.Fatalf("unchanged row identity: %v", id)
	}
	// A row from before native_id_token is read once, even when it has an ID.
	if _, err := conn.Exec("UPDATE files SET native_id_token=NULL WHERE path=?", path); err != nil {
		t.Fatal(err)
	}
	reads := adapter.reads
	mustSync(t, conn, []Adapter{adapter}, nil)
	if adapter.reads != reads+1 {
		t.Fatalf("pre-column row read %d times", adapter.reads-reads)
	}
	mustSync(t, conn, []Adapter{adapter}, nil)
	if adapter.reads != reads+1 {
		t.Fatalf("verified row was read again: %d", adapter.reads-reads)
	}
	if _, err := SetToolOutputMode(conn, ToolOutputModeFull); err != nil {
		t.Fatal(err)
	}
	read()
	if id == nil || *id != "UPPER-Header-ID" {
		t.Fatalf("stale row identity: %v", id)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(body, "UPPER-Header-ID", "Second-Header-ID", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	mustSync(t, conn, []Adapter{adapter}, nil)
	read()
	if id == nil || *id != "Second-Header-ID" {
		t.Fatalf("rewritten row identity: %v", id)
	}
	var previousToken string
	if err := conn.QueryRow("SELECT native_id_token FROM files WHERE path=?", path).Scan(&previousToken); err != nil {
		t.Fatal(err)
	}
	// A successful reparse with a failed identity read retains the old ID.
	adapter.fail = true
	third := strings.Replace(body, "UPPER-Header-ID", "Third-Header-ID", 1)
	third = strings.Replace(third, "fixture", "updated transcript", 1) + "\n"
	if err := os.WriteFile(path, []byte(third), 0o600); err != nil {
		t.Fatal(err)
	}
	mustSync(t, conn, []Adapter{adapter}, nil)
	read()
	if id == nil || *id != "Second-Header-ID" {
		t.Fatalf("nondefinitive reparse identity: %v", id)
	}
	var retainedToken string
	if err := conn.QueryRow("SELECT native_id_token FROM files WHERE path=?", path).Scan(&retainedToken); err != nil || retainedToken != previousToken {
		t.Fatalf("nondefinitive token: got %q want %q: %v", retainedToken, previousToken, err)
	}
	_, expectedSize, err := FileChangeToken(path)
	if err != nil {
		t.Fatal(err)
	}
	var indexedSize int64
	if err := conn.QueryRow("SELECT size FROM files WHERE path=?", path).Scan(&indexedSize); err != nil {
		t.Fatal(err)
	}
	messages := storedRows(t, conn, path)
	if indexedSize != expectedSize || len(messages) != 1 || messages[0].text != "updated transcript" {
		t.Fatalf("reparse did not update revision and messages: size=%d want=%d rows=%+v", indexedSize, expectedSize, messages)
	}
	// Without another source change the stale identity is retried on the next sync.
	adapter.fail = false
	reads = adapter.reads
	mustSync(t, conn, []Adapter{adapter}, nil)
	read()
	if id == nil || *id != "Third-Header-ID" || adapter.reads != reads+1 {
		t.Fatalf("identity retry: id=%v reads=%d", id, adapter.reads-reads)
	}
	var tokenCurrent bool
	if err := conn.QueryRow("SELECT native_id_token = printf('%d:%d', mtime, size) FROM files WHERE path=?", path).Scan(&tokenCurrent); err != nil || !tokenCurrent {
		t.Fatalf("retried token current=%v: %v", tokenCurrent, err)
	}
	mustSync(t, conn, []Adapter{adapter}, nil)
	if adapter.reads != reads+1 {
		t.Fatal("definitive identity was read again")
	}
	adapter.fail, adapter.noID = false, true
	if err := os.WriteFile(path, []byte(third+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustSync(t, conn, []Adapter{adapter}, nil)
	read()
	if id != nil {
		t.Fatalf("definitively absent identity: %v", *id)
	}
	reads = adapter.reads
	mustSync(t, conn, []Adapter{adapter}, nil)
	if adapter.reads != reads {
		t.Fatal("definitively absent identity was read again")
	}
	adapter.noID = false
	if err := os.WriteFile(path, []byte(third+"\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustSync(t, conn, []Adapter{adapter}, nil)
	read()
	if id == nil || *id != "Third-Header-ID" {
		t.Fatalf("definitive reparse identity: %v", id)
	}
	if _, err := SetToolOutputMode(conn, ToolOutputModeSummary); err != nil {
		t.Fatal(err)
	}
	if _, err := SetToolOutputMode(conn, ToolOutputModeFull); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	mustSync(t, conn, []Adapter{adapter}, nil)
	read()
	if id == nil || *id != "Third-Header-ID" || archivedAtOf(t, conn, path) == nil {
		t.Fatalf("vanished stale row: id=%v archived=%v", id, archivedAtOf(t, conn, path))
	}
}

func TestSyncFillsUnchangedSharedNativeID(t *testing.T) {
	home := onDiskTempDir(t)
	dshPath := filepath.Join(home, "sessions", "different-name.json")
	if err := os.MkdirAll(filepath.Dir(dshPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dshPath, []byte(`{"id":"dsh-header-id","cwd":"/repo","messages":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	museRoot := filepath.Join(home, "muse")
	musePath := filepath.Join(museRoot, "2026", "01", "01", "other-directory", "session.jsonl")
	cdaWriteLines(t, musePath, museRecord(1, "runtime.session.metadata", map[string]any{"record": map[string]any{"workspace_root": "/repo"}}))
	adapters := []Adapter{DshInHome(home), MuseInSessionsRoot(museRoot).KeepConfiguredPaths()}
	conn := memoryIndex(t)
	mustSync(t, conn, adapters, nil)
	for _, fixture := range []struct{ path, want string }{{dshPath, "dsh-header-id"}, {musePath, "session-1"}} {
		var id *string
		if err := conn.QueryRow(`SELECT native_id FROM files WHERE path=?`, fixture.path).Scan(&id); err != nil || id == nil || *id != fixture.want {
			t.Fatalf("initial shared ID: %v %v, want %s", id, err, fixture.want)
		}
	}
	if _, err := conn.Exec(`UPDATE files SET native_id=NULL, native_id_token=NULL`); err != nil {
		t.Fatal(err)
	}
	mustSync(t, conn, adapters, nil)
	for _, fixture := range []struct{ path, want string }{{dshPath, "dsh-header-id"}, {musePath, "session-1"}} {
		var id *string
		if err := conn.QueryRow(`SELECT native_id FROM files WHERE path=?`, fixture.path).Scan(&id); err != nil || id == nil || *id != fixture.want {
			t.Fatalf("unchanged shared ID: %v %v, want %s", id, err, fixture.want)
		}
	}
}

type storedRow struct {
	id   int64
	text string
}

// storedRows are the (id, text) rows of the session indexed from path, in
// order.
func storedRows(t *testing.T, conn store.Queryer, path string) []storedRow {
	t.Helper()
	rows, err := conn.Query(
		`SELECT m.id, m.text FROM messages m JOIN files f ON f.session_id = m.session_id
         WHERE f.path = ?1 ORDER BY m.id`, path)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var found []storedRow
	for rows.Next() {
		var row storedRow
		if err := rows.Scan(&row.id, &row.text); err != nil {
			t.Fatal(err)
		}
		found = append(found, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return found
}

func ftsMatches(t *testing.T, conn store.Queryer, phrase string) int64 {
	t.Helper()
	return syncTestInt(t, conn, "SELECT count(*) FROM msgs WHERE msgs MATCH ?1", fmt.Sprintf("\"%s\"", phrase))
}

// indexTwoRolloutsIn indexes a Codex session holding texts, then a second
// session after it, so the first one's rows are not the last in the table:
// reindexing it in full would give it new ids. It returns the first
// session's path, the adapters and the index.
func indexTwoRollouts(t *testing.T, texts []string) (string, []Adapter, *store.Connection) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "sessions/2026/01/01")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-01-01T10-00-00-aaa.jsonl")
	writeRollout(t, path, texts)
	adapters := []Adapter{CodexInHome(home)}
	conn := memoryIndex(t)
	mustSync(t, conn, adapters, nil)
	writeRollout(t, filepath.Join(dir, "rollout-2026-01-01T11-00-00-bbb.jsonl"), []string{"other session"})
	mustSync(t, conn, adapters, nil)
	return path, adapters, conn
}

// A live session grows on almost every sync. Rewriting all its rows made each
// sync cost the whole session in FTS deletes and inserts.
func TestASyncAfterAnAppendWritesOnlyTheNewMessage(t *testing.T) {
	path, adapters, conn := indexTwoRollouts(t, []string{"alpha", "bravo"})
	if _, err := conn.Exec("UPDATE files SET native_id = 'old' WHERE path = ?", path); err != nil {
		t.Fatal(err)
	}
	before := storedRows(t, conn, path)
	// FTS5 writes one `msgs_docsize` row for each document it adds and
	// deletes one for each document it removes.
	mustExec(t, conn,
		`CREATE TEMP TABLE writes(kind TEXT);
         CREATE TEMP TRIGGER message_insert AFTER INSERT ON main.messages
             BEGIN INSERT INTO writes VALUES('message insert'); END;
         CREATE TEMP TRIGGER message_delete AFTER DELETE ON main.messages
             BEGIN INSERT INTO writes VALUES('message delete'); END;
         CREATE TEMP TRIGGER fts_insert AFTER INSERT ON main.msgs_docsize
             BEGIN INSERT INTO writes VALUES('fts insert'); END;
         CREATE TEMP TRIGGER fts_delete AFTER DELETE ON main.msgs_docsize
             BEGIN INSERT INTO writes VALUES('fts delete'); END;`)

	writeRollout(t, path, []string{"alpha", "bravo", "charlie"})
	mustSync(t, conn, adapters, nil)
	var nativeID *string
	if err := conn.QueryRow("SELECT native_id FROM files WHERE path = ?", path).Scan(&nativeID); err != nil {
		t.Fatal(err)
	}
	if nativeID != nil {
		t.Fatalf("rewritten identity = %v; want NULL", nativeID)
	}

	after := storedRows(t, conn, path)
	if len(after) != 3 || !slices.Equal(after[:2], before) {
		t.Fatalf("stored rows keep their ids: %v vs %v", after, before)
	}
	if after[2].text != "charlie" {
		t.Fatalf("got %q", after[2].text)
	}
	if after[2].id <= before[1].id {
		t.Fatalf("new id %d must follow %d", after[2].id, before[1].id)
	}
	rows, err := conn.Query("SELECT kind FROM writes ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	var writes []string
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			t.Fatal(err)
		}
		writes = append(writes, kind)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(writes, []string{"message insert", "fts insert"}) {
		t.Fatalf("writes: %q", writes)
	}
	if got := syncTestInt(t, conn, "SELECT msg_count FROM files WHERE path = ?1", path); got != 3 {
		t.Fatalf("msg_count = %d", got)
	}
	if got := ftsMatches(t, conn, "charlie"); got != 1 {
		t.Fatalf("charlie matches: %d", got)
	}
}

func TestAChangedMessageReplacesTheRowsFromItOn(t *testing.T) {
	path, adapters, conn := indexTwoRollouts(t, []string{"alpha head", "bravo old", "charlie tail"})
	first := storedRows(t, conn, path)[0]

	writeRollout(t, path, []string{"alpha head", "bravo edited", "charlie tail"})
	mustSync(t, conn, adapters, nil)
	rows := storedRows(t, conn, path)
	if rows[0] != first {
		t.Fatalf("rows before the change keep their ids: %v vs %v", rows[0], first)
	}
	var texts []string
	for _, row := range rows {
		texts = append(texts, row.text)
	}
	if !slices.Equal(texts, []string{"alpha head", "bravo edited", "charlie tail"}) {
		t.Fatalf("texts: %q", texts)
	}
	if got := ftsMatches(t, conn, "bravo old"); got != 0 {
		t.Fatalf("bravo old: %d", got)
	}
	if got := ftsMatches(t, conn, "bravo edited"); got != 1 {
		t.Fatalf("bravo edited: %d", got)
	}

	writeRollout(t, path, []string{"alpha head", "bravo edited"})
	mustSync(t, conn, adapters, nil)
	texts = nil
	for _, row := range storedRows(t, conn, path) {
		texts = append(texts, row.text)
	}
	if !slices.Equal(texts, []string{"alpha head", "bravo edited"}) {
		t.Fatalf("texts: %q", texts)
	}
	if got := ftsMatches(t, conn, "charlie tail"); got != 0 {
		t.Fatalf("charlie tail: %d", got)
	}

	// The index now holds what a fresh index of the same files holds.
	fresh := memoryIndex(t)
	mustSync(t, fresh, adapters, nil)
	type transcriptRow struct {
		path, role, text string
		fullText         sql.NullString
	}
	transcripts := func(c store.Queryer) []transcriptRow {
		rows, err := c.Query(
			`SELECT f.path, m.role, m.text, m.full_text
             FROM messages m JOIN files f ON f.session_id = m.session_id
             ORDER BY f.path, m.id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var found []transcriptRow
		for rows.Next() {
			var row transcriptRow
			if err := rows.Scan(&row.path, &row.role, &row.text, &row.fullText); err != nil {
				t.Fatal(err)
			}
			found = append(found, row)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return found
	}
	if !slices.Equal(transcripts(conn), transcripts(fresh)) {
		t.Fatalf("%v != %v", transcripts(conn), transcripts(fresh))
	}
	type hit struct{ id, role, snippet string }
	hits := func(c store.Queryer, query string) []hit {
		found, err := SearchWithRoles(c, query, 10, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out []hit
		for _, h := range found {
			out = append(out, hit{h.Row.SessionID, h.Role, h.Snippet})
		}
		return out
	}
	for _, query := range []string{"alpha", "bravo", "charlie", "session"} {
		if got, want := hits(conn, query), hits(fresh, query); !slices.Equal(got, want) {
			t.Fatalf("%s: %v != %v", query, got, want)
		}
	}
	mustExec(t, conn, "INSERT INTO msgs(msgs, rank) VALUES('integrity-check', 1)")
}

// full_text is not in the FTS index, but a row whose full output changed is
// still not an unchanged row.
func TestAChangeToFullOutputAloneReplacesTheRow(t *testing.T) {
	conn := memoryIndex(t)
	session := func(output string) *Session {
		isError, lines := false, 1
		return syncTestSession("full-change", "codex", "/full-change.jsonl", "/repo", "full output change",
			Message{
				Role: RoleTool,
				Text: "stable tool summary",
				Tool: &ToolEventSummary{Summary: ToolSummary{
					Name:    "Bash",
					Args:    jsonvalue.Object{},
					Output:  &output,
					IsError: &isError,
					Lines:   &lines,
				}},
			})
	}
	for _, output := range []string{"old full output", "new full output"} {
		tx, err := conn.Begin()
		if err != nil {
			t.Fatal(err)
		}
		if err := indexOne(tx, session(output), "/full-change.jsonl", 1, 1, ToolOutputModeFull, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	var fullText *string
	if err := conn.QueryRow("SELECT full_text FROM messages WHERE session_id = 'full-change'").Scan(&fullText); err != nil {
		t.Fatal(err)
	}
	if fullText == nil || *fullText != "new full output" {
		t.Fatalf("full_text = %v", fullText)
	}
}

// "Recent" is about activity. Ordering by when a session STARTED put one
// resumed every day for three months below everything begun this week - on
// the machine this was found, eleven sessions active in the last day were
// buried that way, including the one asking.
func TestRecentOrdersByLastActivityNotByStart(t *testing.T) {
	c := memoryIndex(t)
	for _, session := range [][3]string{
		{"resumed", "2026-06-01T00:00:00Z", "2026-09-30T01:00:00Z"},
		{"fresh", "2026-09-20T00:00:00Z", "2026-09-20T01:00:00Z"},
	} {
		mustExec(t, c,
			`INSERT INTO files(path, mtime, size, session_id, tool, started, ended, msg_count, kind)
             VALUES(?1, 0, 0, ?1, 'codex', ?2, ?3, 1, 'main')`, session[0], session[1], session[2])
	}
	rows, err := Recent(c, 10, nil, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.SessionID)
	}
	if !slices.Equal(ids, []string{"resumed", "fresh"}) {
		t.Fatalf("ids: %q", ids)
	}
	if rows[0].LastActive == nil || *rows[0].LastActive != "2026-09-30T01:00:00Z" {
		t.Fatalf("last_active = %v", rows[0].LastActive)
	}
	if rows[0].Started == nil || *rows[0].Started != "2026-06-01T00:00:00Z" {
		t.Fatalf("started = %v", rows[0].Started)
	}
}

// The point of SyncWith: an embedding program indexes its own sessions with
// its own adapter, which is in no built-in registry.
func TestSyncWithIndexesASessionFromASuppliedAdapter(t *testing.T) {
	c := memoryIndex(t)
	mustSync(t, c, []Adapter{&fakeStore{
		keys:  []StoreKey{{Key: "/data/one/sess-a", Token: 42}},
		scope: strPtr("/data/one/"),
	}}, nil)

	mjolnir := "mjolnir"
	rows, err := Recent(c, 10, &mjolnir, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("the supplied adapter's session was indexed: %d rows", len(rows))
	}
	if rows[0].SessionID != "sess-a" {
		t.Fatalf("session_id = %q", rows[0].SessionID)
	}
	if rows[0].Title != "a restored session" {
		t.Fatalf("title = %q", rows[0].Title)
	}
	if rows[0].MsgCount != 1 {
		t.Fatalf("msg_count = %d", rows[0].MsgCount)
	}
	if rows[0].Archived {
		t.Fatal("a listed session stays live")
	}
}

func TestSyncWithProgressReportsAdaptersInOrderThroughCompletion(t *testing.T) {
	c := memoryIndex(t)
	adapters := []Adapter{
		&fakeStore{keys: []StoreKey{{Key: "/data/one/sess-a", Token: 42}}, scope: strPtr("/data/one/")},
		&fakeStore{keys: []StoreKey{{Key: "/data/two/sess-b", Token: 43}}, scope: strPtr("/data/two/")},
	}
	type report struct {
		adapter, adapters, done int
		total                   *int
	}
	var reports []report
	err := SyncWithProgress(c, adapters, nil, func(p *SyncProgress) {
		reports = append(reports, report{p.Adapter, p.Adapters, p.Done, p.Total})
	})
	if err != nil {
		t.Fatal(err)
	}

	var order []int
	for _, r := range reports {
		order = append(order, r.adapter)
		if r.adapters != 2 {
			t.Fatalf("adapters = %d", r.adapters)
		}
	}
	if !slices.Equal(order, []int{1, 1, 1, 2, 2, 2}) {
		t.Fatalf("order: %v", order)
	}
	for adapter := 1; adapter <= 2; adapter++ {
		var last *report
		for i := range reports {
			if reports[i].adapter == adapter {
				last = &reports[i]
			}
		}
		if last == nil || last.adapters != 2 || last.done != 1 || last.total == nil || *last.total != 1 {
			t.Fatalf("last report of adapter %d: %+v", adapter, last)
		}
	}
}

// A row whose tool only an embedder's adapter knows still shows that tool's
// name, rather than the "unknown" the registry lookup used to give.
func TestASessionKeepsItsOwnToolNameWhenNoAdapterIsRegistered(t *testing.T) {
	c := memoryIndex(t)
	mustSync(t, c, []Adapter{&fakeStore{
		keys:  []StoreKey{{Key: "/data/one/sess-a", Token: 42}},
		scope: strPtr("/data/one/"),
	}}, nil)

	mjolnir := "mjolnir"
	rows, err := Recent(c, 10, &mjolnir, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if ByName("mjolnir") != nil {
		t.Fatal("the built-in registry must not know this tool, or the test proves nothing")
	}
	session, err := SessionFromIndex(c, &rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if session.Tool != "mjolnir" {
		t.Fatalf("tool = %q", session.Tool)
	}
}
