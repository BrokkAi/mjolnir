package nativeparser

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// grokHostBlob is one content-addressed entry of `cursorDiskKV`.
type grokHostBlob struct {
	key   string
	value []byte
}

// grokHostBlobs stores each message as a blob named by its SHA-256 and a root
// blob listing them in order as protobuf field 1. The root also carries
// unknown fields a reader must skip: a varint, a fixed64, a fixed32, and
// length-delimited bytes.
func grokHostBlobs(t testing.TB, messages []any) (root string, blobs []grokHostBlob) {
	t.Helper()
	var rootBlob []byte
	rootBlob = append(rootBlob, 0x10, 0x05)                     // field 2, varint
	rootBlob = append(rootBlob, 0x19, 1, 2, 3, 4, 5, 6, 7, 8)   // field 3, fixed64
	rootBlob = append(rootBlob, 0x25, 1, 2, 3, 4)               // field 4, fixed32
	rootBlob = append(rootBlob, 0x1a, 0x04, 'x', 'y', 'z', 'w') // field 3, bytes
	for _, message := range messages {
		value := []byte(kgJSON(t, message))
		sum := sha256.Sum256(value)
		blobs = append(blobs, grokHostBlob{"agentKv:blob:" + hex.EncodeToString(sum[:]), value})
		rootBlob = append(rootBlob, 0x0a, 0x20)
		rootBlob = append(rootBlob, sum[:]...)
	}
	sum := sha256.Sum256(rootBlob)
	root = hex.EncodeToString(sum[:])
	return root, append(blobs, grokHostBlob{"agentKv:blob:" + root, rootBlob})
}

// grokHostDatabase opens a 2.0 session database with the agent host's schema.
// The write-ahead log is never checkpointed by itself, so the caller decides
// which commits reach the main file.
func grokHostDatabase(t testing.TB, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", core.SQLiteFileURI(path, "_pragma=journal_mode(wal)&_pragma=wal_autocheckpoint(0)"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	for _, statement := range []string{
		"CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)",
		"CREATE TABLE IF NOT EXISTS cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)",
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func grokHostPut(t testing.TB, db *sql.DB, table, key string, value []byte) {
	t.Helper()
	if _, err := db.Exec("INSERT INTO "+table+"(key, value) VALUES (?1, ?2)", key, value); err != nil {
		t.Fatal(err)
	}
}

type grokHostSession struct {
	dir, id string
	db      *sql.DB
}

// grokHostFixture writes `meta.json` and `session.sqlite` for one session.
// The manifest names the current root blob, as the agent host does.
func grokHostFixture(t testing.TB, home, id string, meta grokMap, messages []any) *grokHostSession {
	t.Helper()
	dir := filepath.Join(home, "agent-host", "sessions", id)
	kgMkdirAll(t, dir)
	s := &grokHostSession{dir: dir, id: id, db: grokHostDatabase(t, filepath.Join(dir, "session.sqlite"))}
	root := s.setMessages(t, messages)
	fields := grokMap{"schemaVersion": 1, "sessionId": id, "latestRootBlobIdHex": root}
	for key, value := range meta {
		fields[key] = value
	}
	kgWrite(t, filepath.Join(dir, "meta.json"), kgJSON(t, fields))
	return s
}

// setMessages commits a new conversation and points the manifest at it.
func (s *grokHostSession) setMessages(t testing.TB, messages []any) string {
	t.Helper()
	root, blobs := grokHostBlobs(t, messages)
	for _, blob := range blobs {
		grokHostPut(t, s.db, "cursorDiskKV", blob.key, blob.value)
	}
	grokHostPut(t, s.db, "ItemTable", "agentHost:sessionManifest",
		[]byte(kgJSON(t, grokMap{"manifestVersion": 1, "sessionId": s.id, "latestRootBlobIdHex": root, "createdAtMs": int64(1798818870671)})))
	return root
}

func grokHostText(text string) grokMap { return grokMap{"type": "text", "text": text} }

func TestGrokAgentHostProjectsConversationToolsReasoningAndCompletedEdits(t *testing.T) {
	home := t.TempDir()
	secret := "sk-" + strings.Repeat("b", 48)
	messages := []any{
		grokMap{"role": "system", "content": "system prompt"},
		// A migrated 1.0 session keeps string content and its prelude.
		grokMap{"role": "user", "content": "<user_info>\nOS: linux\n</user_info>"},
		grokMap{"role": "user", "content": "<user_query>\nHello " + secret + "\n</user_query>"},
		// A 2.0 user message carries the reminder and the prompt as parts.
		grokMap{"role": "user", "content": []any{
			grokHostText("<system_reminder>\nWorkspace folders changed\n</system_reminder>"),
			grokHostText("<user_query>\nT2\n</user_query>"),
			grokMap{"type": "image", "url": "private-image"},
		}},
		grokMap{"role": "user", "content": []any{grokHostText("<system-reminder>only a reminder</system-reminder>")}},
		grokMap{"role": "assistant", "content": []any{
			grokMap{"type": "reasoning", "text": "Think " + secret},
			grokHostText("Answer"),
			grokMap{"type": "tool-call", "toolCallId": "write", "toolName": "Write", "args": grokMap{"path": "/repo/a.txt", "contents": secret}},
			grokMap{"type": "tool-call", "toolCallId": "replace", "toolName": "StrReplace", "args": grokMap{"path": "/repo/b.txt"}},
			grokMap{"type": "tool-call", "toolCallId": "notebook", "toolName": "EditNotebook", "args": grokMap{"target_notebook": "/repo/n.ipynb"}},
			grokMap{"type": "tool-call", "toolCallId": "delete", "toolName": "Delete", "args": grokMap{"path": "/repo/d.txt"}},
			grokMap{"type": "tool-call", "toolCallId": "failed", "toolName": "Write", "args": grokMap{"path": "/repo/failed.txt"}},
			grokMap{"type": "tool-call", "toolCallId": "read", "toolName": "Read", "args": grokMap{"path": "/repo/read.txt"}},
			grokMap{"type": "tool-call", "toolCallId": "legacy", "toolName": "search_replace", "args": kgJSON(t, grokMap{"file_path": "/repo/legacy.rs"})},
			grokMap{"type": "tool-call", "toolCallId": "pending", "toolName": "Write", "args": grokMap{"path": "/repo/pending.txt"}},
			grokMap{"type": "tool-call", "toolCallId": "msgerr", "toolName": "Write", "args": grokMap{"path": "/repo/msgerr.txt"}},
		}},
		grokMap{"role": "tool", "content": []any{
			grokMap{"type": "tool-result", "toolCallId": "write", "result": "wrote " + secret},
			grokMap{"type": "tool-result", "toolCallId": "replace", "result": grokMap{"ok": true}, "isError": false},
			grokMap{"type": "tool-result", "toolCallId": "notebook", "experimental_content": []any{grokHostText("edited")}},
			grokMap{"type": "tool-result", "toolCallId": "delete", "result": "refused", "providerOptions": grokMap{
				"cursor": grokMap{"highLevelToolCallResult": grokMap{"isError": true}},
			}},
			grokMap{"type": "tool-result", "toolCallId": "failed", "result": "failure", "isError": true},
			grokMap{"type": "tool-result", "toolCallId": "read", "result": "contents"},
			grokMap{"type": "tool-result", "toolCallId": "legacy", "result": "done"},
		}},
		// The call id may sit on the message instead of the part.
		grokMap{"role": "tool", "id": "pending", "content": []any{grokMap{"type": "tool-result", "result": "late"}}},
		// Real Grok 2.0.31 places providerOptions on the top-level tool message.
		grokMap{
			"role":            "tool",
			"id":              "msgerr",
			"content":         []any{grokMap{"type": "tool-result", "toolCallId": "msgerr", "result": "denied"}},
			"providerOptions": grokMap{"cursor": grokMap{"highLevelToolCallResult": grokMap{"isError": true}}},
		},
	}
	s := grokHostFixture(t, home, "11111111-1111-1111-1111-111111111111", grokMap{
		"title": "Meta title", "workspacePaths": []any{"/abs/primary", "/abs/extra"},
		"createdAtMs": int64(1798818870671), "updatedAtMs": int64(1798818873672),
	}, messages)
	grokHostPut(t, s.db, "ItemTable", "agentHost:listingProjection",
		[]byte(kgJSON(t, grokMap{"title": "Projected title", "updatedAtMs": int64(1798818999000)})))

	adapter := GrokBuildAgentHostInHome(home)
	path := kgCanonical(t, s.dir)
	session, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Tool != "grok-build" || session.Path != path || session.ID != ShortID(path) {
		t.Fatalf("identity: %q %q %q", session.Tool, session.Path, session.ID)
	}
	if session.ObservedID == nil || *session.ObservedID != s.id {
		t.Fatalf("observed id %v", session.ObservedID)
	}
	if session.Project != "/abs/primary" || session.RawCwd == nil || *session.RawCwd != "/abs/primary" {
		t.Fatalf("project %q raw %v", session.Project, session.RawCwd)
	}
	if session.Title != "Projected title" {
		t.Fatalf("title %q", session.Title)
	}
	if session.Started == nil || session.Started.UnixMilli() != 1798818870671 {
		t.Fatalf("started %v", session.Started)
	}
	if session.Ended == nil || session.Ended.UnixMilli() != 1798818999000 {
		t.Fatalf("ended %v", session.Ended)
	}
	var users []string
	for _, message := range session.Messages {
		if message.Role == RoleUser {
			users = append(users, message.Text)
		}
	}
	if len(users) != 2 || !strings.HasPrefix(users[0], "Hello ") || users[1] != "T2" {
		t.Fatalf("user messages: %q", users)
	}
	thought := session.Messages[2]
	if !thought.IsThought || !strings.HasPrefix(thought.Text, "Think ") || session.Messages[3].Text != "Answer" {
		t.Fatalf("assistant messages: %+v %+v", thought, session.Messages[3])
	}
	call, ok := kgCall(session.Messages[4])
	if !ok || call.Name != "Write" || call.ID == nil || *call.ID != "write" || jsIndex(call.Args, "path") != "/repo/a.txt" {
		t.Fatalf("call: %+v", session.Messages[4])
	}
	want := []string{"/repo/a.txt", "/repo/b.txt", "/repo/n.ipynb", "/repo/legacy.rs", "/repo/pending.txt"}
	if !slices.Equal(session.OperationalEditedPaths, want) {
		t.Fatalf("edited paths %v, want %v", session.OperationalEditedPaths, want)
	}
	results := map[string]ToolResult{}
	for _, message := range session.Messages {
		if result, ok := kgResult(message); ok && result.CallID != nil {
			results[*result.CallID] = result
		}
	}
	if len(results) != 9 {
		t.Fatalf("results: %d", len(results))
	}
	if !strings.Contains(results["replace"].Text, `"ok"`) || results["notebook"].Text != "edited" || results["pending"].Text != "late" {
		t.Fatalf("result texts: %+v", results)
	}
	if !results["delete"].IsError || !results["failed"].IsError || !results["msgerr"].IsError || results["write"].IsError || results["read"].IsError {
		t.Fatalf("error flags: %+v", results)
	}
	serialized := kgSessionJSON(t, session)
	if strings.Contains(serialized, secret) || strings.Contains(serialized, "private-image") ||
		strings.Contains(serialized, "Workspace folders changed") || strings.Contains(serialized, "OS: linux") {
		t.Fatalf("synthetic or secret text reached the session: %s", serialized)
	}
	folded, err := ParseSessionKey(adapter, path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(folded.Messages, kgHasSummary) {
		t.Fatal("no folded tool summary")
	}
}

func TestGrokAgentHostFallsBackToMetaTitleAndTimestamps(t *testing.T) {
	home := t.TempDir()
	s := grokHostFixture(t, home, "uuid", grokMap{"title": "Meta title", "updatedAtMs": int64(1798818873672)},
		[]any{grokMap{"role": "user", "content": "<user_query>\nplain prompt\n</user_query>"}})
	session, err := GrokBuildAgentHostInHome(home).Parse(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if session.Title != "Meta title" || session.Ended == nil || session.Ended.UnixMilli() != 1798818873672 {
		t.Fatalf("title %q ended %v", session.Title, session.Ended)
	}
	// Started comes from the manifest when meta.json lacks it, the file time
	// when neither has it.
	if session.Started == nil || session.Started.UnixMilli() != 1798818870671 || session.Project != "" || session.RawCwd != nil {
		t.Fatalf("started %v project %q raw %v", session.Started, session.Project, session.RawCwd)
	}
	kgWrite(t, filepath.Join(s.dir, "meta.json"), kgJSON(t, grokMap{"latestRootBlobIdHex": "unused", "sessionId": "uuid"}))
	session, err = GrokBuildAgentHostInHome(home).Parse(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if session.Title != "plain prompt" || session.Ended == nil {
		t.Fatalf("title %q ended %v", session.Title, session.Ended)
	}
}

func TestGrokAgentHostManifestRootIsAuthoritativeOverStaleMeta(t *testing.T) {
	home := t.TempDir()
	s := grokHostFixture(t, home, "uuid", grokMap{"latestRootBlobIdHex": strings.Repeat("0", 64)},
		[]any{grokMap{"role": "user", "content": "<user_query>\ncurrent\n</user_query>"}})
	session, err := GrokBuildAgentHostInHome(home).Parse(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.Messages) != 1 || session.Messages[0].Text != "current" {
		t.Fatalf("messages: %+v", session.Messages)
	}

	// Without a manifest, meta.json names the root.
	if _, err := s.db.Exec("DELETE FROM ItemTable WHERE key = 'agentHost:sessionManifest'"); err != nil {
		t.Fatal(err)
	}
	if _, err := GrokBuildAgentHostInHome(home).Parse(s.dir); err == nil {
		t.Fatal("a stale meta.json root was accepted")
	}
	root, blobs := grokHostBlobs(t, []any{grokMap{"role": "user", "content": "from meta"}})
	for _, blob := range blobs {
		grokHostPut(t, s.db, "cursorDiskKV", blob.key, blob.value)
	}
	kgWrite(t, filepath.Join(s.dir, "meta.json"), kgJSON(t, grokMap{"latestRootBlobIdHex": root}))
	session, err = GrokBuildAgentHostInHome(home).Parse(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.Messages) != 1 || session.Messages[0].Text != "from meta" {
		t.Fatalf("messages: %+v", session.Messages)
	}
}

func TestGrokAgentHostDamagedSessionsFailInsteadOfShrinking(t *testing.T) {
	home := t.TempDir()
	messages := []any{
		grokMap{"role": "user", "content": "first"},
		grokMap{"role": "assistant", "content": "second"},
	}
	fixture := func(id string) *grokHostSession { return grokHostFixture(t, home, id, nil, messages) }
	parse := func(s *grokHostSession) error {
		_, err := GrokBuildAgentHostInHome(home).Parse(s.dir)
		return err
	}
	if err := parse(fixture("healthy")); err != nil {
		t.Fatal(err)
	}

	missing := fixture("missing-blob")
	_, blobs := grokHostBlobs(t, messages)
	if _, err := missing.db.Exec("DELETE FROM cursorDiskKV WHERE key = ?1", blobs[1].key); err != nil {
		t.Fatal(err)
	}
	if err := parse(missing); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing blob: %v", err)
	}

	invalid := fixture("invalid-blob")
	grokHostPut(t, invalid.db, "cursorDiskKV", blobs[0].key, []byte("{not json"))
	if err := parse(invalid); err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Fatalf("invalid blob: %v", err)
	}

	noRoot := fixture("no-root")
	if _, err := noRoot.db.Exec("DELETE FROM ItemTable"); err != nil {
		t.Fatal(err)
	}
	kgWrite(t, filepath.Join(noRoot.dir, "meta.json"), "{}")
	if err := parse(noRoot); err == nil {
		t.Fatal("a session without a root blob parsed")
	}

	badMeta := fixture("bad-meta")
	kgWrite(t, filepath.Join(badMeta.dir, "meta.json"), "{truncated")
	if err := parse(badMeta); err == nil {
		t.Fatal("damaged meta.json parsed")
	}

	// Each of these root blobs is malformed or cut short in its own way,
	// including invalid field-1 references placed beside valid hashes.
	firstHash, err := hex.DecodeString(strings.TrimPrefix(blobs[0].key, "agentKv:blob:"))
	if err != nil {
		t.Fatal(err)
	}
	validEntry := append([]byte{0x0a, 0x20}, firstHash...)
	for name, root := range map[string][]byte{
		"tag":               {0x80},
		"varint":            {0x10, 0x80},
		"length":            {0x0a},
		"field":             {0x0a, 0x20, 1, 2, 3},
		"fixed64":           {0x19, 1, 2},
		"group":             {0x0b},
		"zero":              {0x00, 0x00},
		"field1-short-hash": append(append([]byte(nil), validEntry...), 0x0a, 0x03, 'a', 'b', 'c'),
		"field1-wrong-wire": append(append([]byte(nil), validEntry...), 0x08, 0x05),
	} {
		s := fixture("root-" + name)
		grokHostPut(t, s.db, "cursorDiskKV", "agentKv:blob:"+strings.Repeat("a", 64), root)
		grokHostPut(t, s.db, "ItemTable", "agentHost:sessionManifest",
			[]byte(kgJSON(t, grokMap{"latestRootBlobIdHex": strings.Repeat("a", 64)})))
		if err := parse(s); err == nil {
			t.Fatalf("root blob %s: parsed", name)
		}
	}

	corrupt := fixture("corrupt-db")
	corrupt.db.Close()
	for _, suffix := range []string{"-wal", "-shm"} {
		os.Remove(filepath.Join(corrupt.dir, "session.sqlite"+suffix))
	}
	kgWrite(t, filepath.Join(corrupt.dir, "session.sqlite"), strings.Repeat("not a database ", 100))
	if err := parse(corrupt); err == nil {
		t.Fatal("a corrupt database parsed")
	}
	// The store still lists it, so the indexer sees the failure and keeps the
	// last good row instead of dropping the session.
	if keys := GrokBuildAgentHostInHome(home).Store().Keys; !slices.ContainsFunc(keys, func(k StoreKey) bool { return strings.HasSuffix(k.Key, "corrupt-db") }) {
		t.Fatalf("corrupt session left the store: %v", keys)
	}
}

// A reader on an immutable handle misses commits that sit only in the
// write-ahead log.
func TestGrokAgentHostReadsCommitsThatAreOnlyInTheWriteAheadLog(t *testing.T) {
	home := t.TempDir()
	s := grokHostFixture(t, home, "uuid", nil, []any{grokMap{"role": "user", "content": "first"}})
	if _, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	adapter := GrokBuildAgentHostInHome(home)
	before := adapter.Store()
	if len(before.Keys) != 1 {
		t.Fatalf("keys: %v", before.Keys)
	}
	s.setMessages(t, []any{
		grokMap{"role": "user", "content": "first"},
		grokMap{"role": "assistant", "content": "appended through the log"},
	})
	walInfo, err := os.Stat(filepath.Join(s.dir, "session.sqlite-wal"))
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("no write-ahead log frames: %v", err)
	}
	after := adapter.Store()
	if len(after.Keys) != 1 || after.Keys[0].Token == before.Keys[0].Token {
		t.Fatalf("a log append did not change the token: %v -> %v", before.Keys, after.Keys)
	}
	if !slices.ContainsFunc(after.Files, func(f string) bool { return strings.HasSuffix(f, "session.sqlite-wal") }) {
		t.Fatalf("log not tracked: %v", after.Files)
	}
	session, err := adapter.ParseKey(after.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.Messages) != 2 || session.Messages[1].Text != "appended through the log" {
		t.Fatalf("messages: %+v", session.Messages)
	}
}

func TestGrokAgentHostStoreLayoutAndScope(t *testing.T) {
	home := t.TempDir()
	s := grokHostFixture(t, home, "uuid", nil, []any{grokMap{"role": "user", "content": "hello"}})
	// Stray files and legacy 1.0 directories are not 2.0 sessions. Every
	// directory under agent-host/sessions (including empty or partial ones)
	// stays in the store so polling fails Parse and preserves prior history.
	emptyDir := filepath.Join(home, "agent-host", "sessions", "empty-dir")
	kgMkdirAll(t, emptyDir)
	onlyMeta := filepath.Join(home, "agent-host", "sessions", "only-meta")
	kgMkdirAll(t, onlyMeta)
	kgWrite(t, filepath.Join(onlyMeta, "meta.json"), "{}")
	onlyDatabase := filepath.Join(home, "agent-host", "sessions", "only-database")
	kgMkdirAll(t, onlyDatabase)
	kgWrite(t, filepath.Join(onlyDatabase, "session.sqlite"), "")
	kgWrite(t, filepath.Join(home, "agent-host", "sessions", "stray-file"), "")
	kgMkdirAll(t, filepath.Join(home, "sessions", "%2Frepo", "legacy"))

	adapter := GrokBuildAgentHostInHome(home)
	canonicalHome := kgCanonical(t, home)
	root, ok := adapter.Root()
	wantRoot := filepath.Join(canonicalHome, "agent-host", "sessions")
	if !ok || root != wantRoot {
		t.Fatalf("root %q, want %q", root, wantRoot)
	}
	scope, ok := adapter.ReconcileScope()
	if !ok || scope != wantRoot+string(filepath.Separator) {
		t.Fatalf("scope %q", scope)
	}
	if depth, ok := adapter.PathKeyDepth(); !ok || depth != 1 {
		t.Fatalf("depth %d", depth)
	}
	if adapter.Name() != "grok-build" {
		t.Fatalf("name %q", adapter.Name())
	}
	store := adapter.Store()
	wantKeys := []string{kgCanonical(t, emptyDir), kgCanonical(t, onlyDatabase), kgCanonical(t, onlyMeta), kgCanonical(t, s.dir)}
	gotKeys := make([]string, len(store.Keys))
	for i, key := range store.Keys {
		gotKeys[i] = key.Key
	}
	if store.HadError || !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("store keys = %v, want %v (hadError=%v)", gotKeys, wantKeys, store.HadError)
	}
	for _, partial := range []string{emptyDir, onlyMeta, onlyDatabase} {
		if _, err := adapter.Parse(partial); err == nil {
			t.Fatalf("incomplete 2.0 store %s parsed", partial)
		}
	}
	if id, ok := adapter.NativeID(kgCanonical(t, s.dir)); !ok || id != "uuid" {
		t.Fatalf("native id %q", id)
	}
	if !kimiAllRegular(t, store.Files) {
		t.Fatalf("files: %v", store.Files)
	}
	modified, ok := adapter.ModifiedAt(kgCanonical(t, s.dir))
	if !ok || modified.IsZero() {
		t.Fatalf("modified %v", modified)
	}
	if got := adapter.Discover().Files; !slices.Equal(got, wantKeys) {
		t.Fatalf("discover: %v", got)
	}

	configured := GrokBuildAgentHostInHome(home).KeepConfiguredPaths()
	if root, _ := configured.Root(); root != filepath.Join(home, "agent-host", "sessions") {
		t.Fatalf("configured root %q", root)
	}
	// The 1.0 adapter keeps its own root and depth beside the new one.
	legacy := GrokBuildInHome(home)
	if legacyRoot, _ := legacy.Root(); legacyRoot != filepath.Join(canonicalHome, "sessions") {
		t.Fatalf("legacy root %q", legacyRoot)
	}
	if depth, _ := legacy.PathKeyDepth(); depth != 2 {
		t.Fatalf("legacy depth %d", depth)
	}
	if root, ok := (&GrokBuildAgentHost{}).Root(); ok {
		t.Fatalf("a homeless adapter has root %q", root)
	}
}

func TestGrokAgentHostModifiedAtIgnoresEmptyWALAndParseRecordedKeepsHonestDates(t *testing.T) {
	home := t.TempDir()
	s := grokHostFixture(t, home, "uuid", grokMap{"title": "Untimed"},
		[]any{grokMap{"role": "user", "content": "<user_query>\nhello\n</user_query>"}})
	// Remove createdAtMs from manifest so neither meta nor SQLite carries any timestamp.
	if _, err := s.db.Exec(
		`INSERT OR REPLACE INTO ItemTable(key, value) VALUES ('agentHost:sessionManifest', json_remove((SELECT value FROM ItemTable WHERE key='agentHost:sessionManifest'), '$.createdAtMs'))`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	newer := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, name := range []string{"meta.json", "session.sqlite"} {
		if err := os.Chtimes(filepath.Join(s.dir, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	wal := filepath.Join(s.dir, "session.sqlite-wal")
	if err := os.WriteFile(wal, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(wal, newer, newer); err != nil {
		t.Fatal(err)
	}

	adapter := GrokBuildAgentHostInHome(home)
	modified, ok := adapter.ModifiedAt(s.dir)
	if !ok || !modified.Equal(old) {
		t.Fatalf("ModifiedAt with empty WAL = %v (ok=%v), want %v", modified, ok, old)
	}

	recorded, err := adapter.ParseRecorded(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if recorded.Started != nil || recorded.Ended != nil {
		t.Fatalf("ParseRecorded substituted file mtimes: started=%v ended=%v", recorded.Started, recorded.Ended)
	}

	parsed, err := adapter.Parse(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Started == nil || !parsed.Started.Equal(old) || parsed.Ended == nil || !parsed.Ended.Equal(old) {
		t.Fatalf("Parse fallback dates = started=%v ended=%v, want %v", parsed.Started, parsed.Ended, old)
	}

	// A non-empty WAL still advances ModifiedAt.
	if err := os.WriteFile(wal, []byte("wal-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(wal, newer, newer); err != nil {
		t.Fatal(err)
	}
	modified, ok = adapter.ModifiedAt(s.dir)
	if !ok || !modified.Equal(newer) {
		t.Fatalf("ModifiedAt with non-empty WAL = %v (ok=%v), want %v", modified, ok, newer)
	}
}
