// Port of brokk-sessionwiki 0.34.30 tests/schema.rs.
//
// The durable schema versions independently of the disposable cache, and
// durable data (summaries, tags, notes, archive) survives every upgrade.

package brokksessionwiki

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func durableVersion(t *testing.T, conn store.Queryer) string {
	t.Helper()
	value, err := queryString(conn, "SELECT value FROM meta WHERE key='durable_version'")
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestOpenStampsBaselineDurableVersionAndIsIdempotent(t *testing.T) {
	isolatedIndexDir(t)
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	// A fresh DB is stamped at baseline (1), then the registered migrations
	// run immediately (v2 tag normalization, a no-op on empty tables).
	if got := durableVersion(t, conn); got != "2" {
		t.Fatalf("fresh DB lands on latest: %q", got)
	}
	conn.Close()
	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := durableVersion(t, conn); got != "2" {
		t.Fatalf("re-open is a no-op: %q", got)
	}
}

func seedDurables(t *testing.T, conn *store.Connection) {
	t.Helper()
	mustExec(t, conn, `INSERT INTO files(path,mtime,size,session_id,tool,project,title,started,ended,msg_count,kind)
         VALUES('/s/x.jsonl',0,0,'sx','claude-code','/p','t','2026-06-10T10:00:00+00:00','2026-06-10T10:00:00+00:00',1,'main')`)
	if err := SetSummary(conn, "sx", "did the thing"); err != nil {
		t.Fatal(err)
	}
	if err := AddTag(conn, "sx", "spike"); err != nil {
		t.Fatal(err)
	}
	if err := SetNote(conn, "sx", "remember this"); err != nil {
		t.Fatal(err)
	}
}

func hasTag(t *testing.T, conn store.Queryer, tag string) bool {
	t.Helper()
	counts, err := TagCounts(conn)
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range counts {
		if count.Tag == tag {
			return true
		}
	}
	return false
}

func assertDurablesIntact(t *testing.T, conn store.Queryer) {
	t.Helper()
	note, err := NoteFor(conn, "sx")
	if err != nil {
		t.Fatal(err)
	}
	if note == nil || *note != "remember this" {
		t.Fatalf("note: %v", note)
	}
	if !hasTag(t, conn, "spike") {
		t.Fatal("tag spike missing")
	}
	var summary *string
	if err := conn.QueryRow("SELECT summary FROM summaries WHERE session_id='sx'").Scan(&summary); err != nil {
		t.Fatal(err)
	}
	if summary == nil || *summary != "did the thing" {
		t.Fatalf("summary: %v", summary)
	}
}

func TestDurablesSurviveACacheSchemaBump(t *testing.T) {
	isolatedIndexDir(t)
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, "DELETE FROM files; DELETE FROM summaries; DELETE FROM tags; DELETE FROM notes;")
	seedDurables(t, conn)
	mustExec(t, conn, "PRAGMA user_version = 0") // force cache drop+rebuild on reopen
	conn.Close()
	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	assertDurablesIntact(t, conn) // cache rebuilt, durables untouched
}

func TestAdoptsBaselineOnAPreFeatureIndex(t *testing.T) {
	isolatedIndexDir(t)
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, "DELETE FROM files; DELETE FROM summaries; DELETE FROM tags; DELETE FROM notes;")
	seedDurables(t, conn)
	// simulate a real v5 index from before this feature: no meta table
	mustExec(t, conn, "DROP TABLE meta")
	mustExec(t, conn, "PRAGMA user_version = 5")
	conn.Close()
	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := durableVersion(t, conn); got != "2" {
		t.Fatalf("pre-feature index adopts baseline, then runs forward migrations: %q", got)
	}
	assertDurablesIntact(t, conn)
}

func TestMigrationV2HealsLegacyNfdTags(t *testing.T) {
	dir := isolatedIndexDir(t)
	conn, err := Open() // fresh DB is already at the latest version
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, "DELETE FROM files; DELETE FROM tags;")
	mustExec(t, conn, `INSERT INTO files(path,mtime,size,session_id,tool,project,title,started,ended,msg_count,kind)
         VALUES('/s/t.jsonl',0,0,'tg1','claude-code','/p','t','2026-06-10T10:00:00+00:00','2026-06-10T10:00:00+00:00',1,'main')`)
	// Simulate rows a pre-fix binary wrote: raw NFD bytes, under durable v1.
	mustExec(t, conn, "INSERT INTO tags(session_id, tag) VALUES ('tg1', ?1)", "café")
	mustExec(t, conn, "UPDATE meta SET value = '1' WHERE key = 'durable_version'")
	conn.Close()

	// Upgrade: reopen runs v2, which re-normalizes the stored rows (and takes
	// the pre-migration backup).
	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if got := durableVersion(t, conn); got != "2" {
		t.Fatalf("durable version: %q", got)
	}
	stored, err := queryString(conn, "SELECT tag FROM tags WHERE session_id='tg1'")
	if err != nil {
		t.Fatal(err)
	}
	if stored != "café" {
		t.Fatalf("legacy NFD row converged on NFC: %q", stored)
	}
	// ...and it is reachable again through the normalized lookups.
	tag := "café"
	rows, err := Recent(conn, 10, nil, nil, &tag, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("legacy tag filterable after the migration: %d", len(rows))
	}
	if removed, err := RemoveTag(conn, "tg1", "café"); err != nil || removed != 1 {
		t.Fatalf("remove: %d, %v", removed, err)
	}
	// The one-time backup of the durable data was taken before migrating.
	if !pathExists(filepath.Join(dir, "index.db.bak-v1")) {
		t.Fatal("VACUUM INTO backup before the first pending migration")
	}
}

// v9Schema is the index layout shipped as schema 9: the file-provenance
// tables (`touched`, `edits`) and an `archive` table whose `touched` column
// is `NOT NULL`.
const v9Schema = `
    CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
    CREATE TABLE files(
        path TEXT PRIMARY KEY, mtime INTEGER NOT NULL, size INTEGER NOT NULL,
        session_id TEXT NOT NULL, tool TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
        title TEXT NOT NULL DEFAULT '', started TEXT, ended TEXT,
        msg_count INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT 'main',
        archived_at TEXT, reader INTEGER NOT NULL DEFAULT 0);
    CREATE INDEX idx_files_session ON files(session_id);
    CREATE TABLE messages(
        id INTEGER PRIMARY KEY, session_id TEXT NOT NULL, role TEXT NOT NULL,
        text TEXT NOT NULL, full_text TEXT);
    CREATE INDEX idx_messages_session ON messages(session_id);
    CREATE TABLE summaries(session_id TEXT PRIMARY KEY, summary TEXT NOT NULL, created TEXT NOT NULL);
    CREATE TABLE tags(session_id TEXT NOT NULL, tag TEXT NOT NULL, PRIMARY KEY (session_id, tag));
    CREATE INDEX idx_tags_tag ON tags(tag);
    CREATE TABLE notes(session_id TEXT PRIMARY KEY, note TEXT NOT NULL, updated TEXT NOT NULL);
    CREATE TABLE archive(
        session_id TEXT PRIMARY KEY, path TEXT NOT NULL, mtime INTEGER NOT NULL,
        size INTEGER NOT NULL, tool TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
        title TEXT NOT NULL DEFAULT '', started TEXT, ended TEXT,
        msg_count INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT 'main',
        transcript TEXT NOT NULL, touched TEXT NOT NULL, archived_at TEXT NOT NULL);
    CREATE TABLE touched(session_id TEXT NOT NULL, path TEXT NOT NULL, PRIMARY KEY (session_id, path));
    CREATE INDEX idx_touched_path ON touched(path);
    CREATE TABLE edits(
        session_id TEXT NOT NULL, path TEXT NOT NULL, kind TEXT NOT NULL,
        ts TEXT, snippet TEXT NOT NULL);
    CREATE INDEX idx_edits_path ON edits(path);
    CREATE INDEX idx_edits_session ON edits(session_id);
    CREATE VIRTUAL TABLE msgs USING fts5(
        text, content='messages', content_rowid='id', tokenize='trigram');
`

const oldTranscript = `[["user","why does the retry loop spin"],["assistant","the backoff was never reset"]]`

// writeV9Index writes a schema-9 index holding one archived session (its
// original file is gone) plus the curation rows for it.
func writeV9Index(t *testing.T, dir string) {
	t.Helper()
	conn, err := store.OpenConnection(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mustExec(t, conn, v9Schema)
	mustExec(t, conn, `INSERT INTO meta VALUES('durable_version','2');
         INSERT INTO files(path,mtime,size,session_id,tool,project,title,started,ended,
                           msg_count,kind,archived_at,reader)
           VALUES('/gone/old.jsonl',0,0,'old1','codex','/proj/api','retry loop',
                  '2026-06-10T10:00:00+00:00','2026-06-10T10:05:00+00:00',2,'main',
                  '2026-06-12 00:00:00',3);
         INSERT INTO messages(id,session_id,role,text) VALUES
           (1,'old1','user','why does the retry loop spin'),
           (2,'old1','assistant','the backoff was never reset');
         INSERT INTO msgs(rowid,text) VALUES
           (1,'why does the retry loop spin'),(2,'the backoff was never reset');
         INSERT INTO touched VALUES('old1','/proj/api/src/retry.rs');
         INSERT INTO edits VALUES('old1','/proj/api/src/retry.rs','edit',NULL,'reset()');
         INSERT INTO summaries VALUES('old1','Fixed the retry backoff','2026-06-12');
         INSERT INTO tags VALUES('old1','spike');
         INSERT INTO notes VALUES('old1','keep this one','2026-06-12');`)
	mustExec(t, conn, `INSERT INTO archive VALUES('old1','/gone/old.jsonl',0,0,'codex','/proj/api','retry loop',
                '2026-06-10T10:00:00+00:00','2026-06-10T10:05:00+00:00',2,'main',?1,
                '["/proj/api/src/retry.rs"]','2026-06-12 00:00:00')`, oldTranscript)
	mustExec(t, conn, `INSERT INTO files(path,mtime,size,session_id,tool,project,title,msg_count,reader) VALUES('/gone/live.jsonl',0,0,'live1','external-test','/proj','live preserved',1,3);
        INSERT INTO messages(id,session_id,role,text) VALUES(3,'live1','user','unarchived platypus');
        INSERT INTO msgs(rowid,text) VALUES(3,'unarchived platypus');`)
	mustExec(t, conn, "PRAGMA user_version = 9")
}

func tableExists(t *testing.T, conn store.Queryer, name string) bool {
	t.Helper()
	exists, err := queryBool(conn, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?1)", name)
	if err != nil {
		t.Fatal(err)
	}
	return exists
}

func archiveColumns(t *testing.T, conn store.Queryer) []string {
	t.Helper()
	rows, err := conn.Query("SELECT name FROM pragma_table_info('archive')")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		columns = append(columns, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return columns
}

// archiveANewSession indexes one Claude Code session from a scratch HOME,
// deletes its file, and syncs again so the index archives it.
func archiveANewSession(t *testing.T, conn *store.Connection, tag string) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "sessionwiki-test-schema-home-"+tag)
	project := filepath.Join(home, ".claude", "projects", "newproj")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(project, "bbbbbbbb-0000-4000-8000-000000000def.jsonl")
	content := `{"type":"user","cwd":"/home/dev/app","timestamp":"2026-06-10T10:00:00.000Z","message":{"role":"user","content":"cache invalidation question"}}` + "\n" +
		`{"type":"assistant","cwd":"/home/dev/app","timestamp":"2026-06-10T10:00:10.000Z","message":{"role":"assistant","content":[{"type":"text","text":"Clear it on write."}]}}` + "\n"
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	only := "claude-code"
	if err := Sync(conn, &only); err != nil {
		t.Fatal(err)
	}
	recent, err := Recent(conn, 50, nil, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var sessionID string
	for _, row := range recent {
		if strings.Contains(row.Title, "cache invalidation") {
			sessionID = row.SessionID
			break
		}
	}
	if sessionID == "" {
		t.Fatal("new session indexed")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := Sync(conn, &only); err != nil {
		t.Fatal(err)
	}
	archived, err := queryInt(conn, "SELECT count(*) FROM archive WHERE session_id = ?1", sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if archived != 1 {
		t.Fatalf("the pruned session was archived: %d", archived)
	}
	touched, err := queryString(conn, "SELECT touched FROM archive WHERE session_id=?1", sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if touched != "[]" {
		t.Fatalf("touched: %q", touched)
	}
	return sessionID
}

func TestAFreshIndexHasNoProvenanceTablesAndArchivesNewSessions(t *testing.T) {
	isolatedIndexDir(t)
	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if SchemaVersion != 10 {
		t.Fatalf("schema version: %d", SchemaVersion)
	}
	if tableExists(t, conn, "touched") {
		t.Fatal("touched exists")
	}
	if tableExists(t, conn, "edits") {
		t.Fatal("edits exists")
	}
	if !slices.Contains(archiveColumns(t, conn), "touched") {
		t.Fatal("archive.touched missing")
	}
	archiveANewSession(t, conn, "fresh")
}

func TestAV9IndexUpgradesToV10AndKeepsEveryDurableRow(t *testing.T) {
	dir := isolatedIndexDir(t)
	writeV9Index(t, dir)

	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { conn.Close() }()

	if rows, err := ResolveOrdered(conn, "live1"); err != nil || len(rows) != 1 {
		t.Fatalf("resolve live1: %d, %v", len(rows), err)
	}
	hits, err := Search(conn, "platypus", 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(hits, func(h Hit) bool { return h.Row.SessionID == "live1" }) {
		t.Fatalf("platypus hits: %v", hits)
	}
	legacy, err := queryString(conn, "SELECT touched FROM archive WHERE session_id='old1'")
	if err != nil {
		t.Fatal(err)
	}
	if legacy != `["/proj/api/src/retry.rs"]` {
		t.Fatalf("legacy touched: %q", legacy)
	}
	// Only provenance tables are removed from the cache.
	version, err := queryInt(conn, "PRAGMA user_version")
	if err != nil {
		t.Fatal(err)
	}
	if version != SchemaVersion {
		t.Fatalf("user_version: %d", version)
	}
	if tableExists(t, conn, "touched") {
		t.Fatal("touched dropped")
	}
	if tableExists(t, conn, "edits") {
		t.Fatal("edits dropped")
	}
	if columns := archiveColumns(t, conn); !slices.Contains(columns, "touched") {
		t.Fatalf("archive.touched retained: %v", columns)
	}
	if got := durableVersion(t, conn); got != "2" {
		t.Fatalf("durable version: %q", got)
	}

	// The archived session survives byte for byte.
	var title, project, transcript, archivedAt string
	var msgCount int64
	if err := conn.QueryRow(`SELECT title, project, transcript, archived_at, msg_count
             FROM archive WHERE session_id = 'old1'`).Scan(&title, &project, &transcript, &archivedAt, &msgCount); err != nil {
		t.Fatal(err)
	}
	if title != "retry loop" || project != "/proj/api" || transcript != oldTranscript ||
		archivedAt != "2026-06-12 00:00:00" || msgCount != 2 {
		t.Fatalf("archive row: %q %q %q %q %d", title, project, transcript, archivedAt, msgCount)
	}

	// ...is back in the live cache, flagged archived, searchable and readable.
	rows, err := ResolveOrdered(conn, "old1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("resolve old1: %d", len(rows))
	}
	if !rows[0].Archived {
		t.Fatal("old1 is not flagged archived")
	}
	hits, err = Search(conn, "backoff", 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(hits, func(h Hit) bool { return h.Row.SessionID == "old1" }) {
		t.Fatalf("backoff hits: %v", hits)
	}
	session, err := SessionFromIndex(conn, &rows[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(session.Messages) != 2 {
		t.Fatalf("messages: %d", len(session.Messages))
	}

	// Curation rows are untouched.
	if note, err := NoteFor(conn, "old1"); err != nil || note == nil || *note != "keep this one" {
		t.Fatalf("note: %v, %v", note, err)
	}
	if !hasTag(t, conn, "spike") {
		t.Fatal("tag spike missing")
	}
	summary, err := queryString(conn, "SELECT summary FROM summaries WHERE session_id = 'old1'")
	if err != nil {
		t.Fatal(err)
	}
	if summary != "Fixed the retry backoff" {
		t.Fatalf("summary: %q", summary)
	}

	// New archive rows fill the deprecated NOT NULL column with an empty list.
	newSessionID := archiveANewSession(t, conn, "upgraded")
	total, err := queryInt(conn, "SELECT count(*) FROM archive")
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("old and new archives side by side: %d", total)
	}

	// Reopening is a no-op, and both archives survive another cache rebuild.
	conn.Close()
	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, conn, "PRAGMA user_version = 0")
	conn.Close()
	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{"old1", newSessionID} {
		rows, err := ResolveOrdered(conn, sid)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 {
			t.Fatalf("%s rehydrated: %d", sid, len(rows))
		}
		if !rows[0].Archived {
			t.Fatalf("%s is not archived", sid)
		}
	}
}

func TestV9LargeConversationRepairsKeepTheirRevisionGate(t *testing.T) {
	for _, revision := range []*int{nil, intPtr(1), intPtr(2), intPtr(3)} {
		name := "None"
		if revision != nil {
			name = fmt.Sprintf("Some(%d)", *revision)
		}
		t.Run(name, func(t *testing.T) {
			dir := isolatedIndexDir(t)
			writeV9Index(t, dir)
			raw, err := store.OpenConnection(filepath.Join(dir, "index.db"))
			if err != nil {
				t.Fatal(err)
			}
			// Isolate this gate from the independent Codex MCP transcript repair.
			mustExec(t, raw, "INSERT INTO meta(key,value) VALUES('codex_mcp_reparsed','2')")
			for _, tool := range []string{"claude-code", "codex"} {
				mustExec(t, raw, `INSERT INTO files(path,mtime,size,session_id,tool,title,reader,msg_count)
                 VALUES(?1,123,456,?1,?2,'[large] incomplete conversation',4,1)`,
					"/gone/"+tool+".jsonl", tool)
			}
			if revision != nil {
				mustExec(t, raw, "INSERT INTO meta(key,value) VALUES('large_provenance_reparsed',?1)", fmt.Sprint(*revision))
			}
			raw.Close()
			conn, err := Open()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if rows, err := ResolveOrdered(conn, "live1"); err != nil || len(rows) != 1 {
				t.Fatalf("resolve live1: %d, %v", len(rows), err)
			}
			hits, err := Search(conn, "platypus", 10, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(hits, func(h Hit) bool { return h.Row.SessionID == "live1" }) {
				t.Fatalf("platypus hits: %v", hits)
			}
			for _, tool := range []string{"claude-code", "codex"} {
				var mtime, size int64
				if err := conn.QueryRow("SELECT mtime,size FROM files WHERE path=?1", "/gone/"+tool+".jsonl").Scan(&mtime, &size); err != nil {
					t.Fatal(err)
				}
				wantMtime, wantSize := int64(-1), int64(-1)
				if revision != nil && *revision == 3 {
					wantMtime, wantSize = 123, 456
				}
				if mtime != wantMtime || size != wantSize {
					t.Fatalf("%s, revision %s: (%d, %d)", tool, name, mtime, size)
				}
			}
			mark, err := queryString(conn, "SELECT value FROM meta WHERE key='large_provenance_reparsed'")
			if err != nil {
				t.Fatal(err)
			}
			if mark != "3" {
				t.Fatalf("mark: %q", mark)
			}
			// The sync entry point also checks the gate; it must leave a repaired stamp alone.
			mustExec(t, conn, "UPDATE files SET mtime=789,size=456 WHERE title LIKE '[large]%'")
			if err := SyncWith(conn, nil, nil); err != nil {
				t.Fatal(err)
			}
			untouched, err := queryInt(conn, "SELECT count(*) FROM files WHERE title LIKE '[large]%' AND mtime=789")
			if err != nil {
				t.Fatal(err)
			}
			if untouched != 2 {
				t.Fatalf("untouched: %d", untouched)
			}
		})
	}
}

func intPtr(value int) *int { return &value }

// The schema version is part of the shared index file: the Rust build and
// the standalone command read the same one.
func TestIndexSchemaIsTen(t *testing.T) {
	if SchemaVersion != 10 {
		t.Fatalf("schema version: %d", SchemaVersion)
	}
}

// An index written before indexed_at existed (same SchemaVersion, no
// column) gains the column in place on open: no rebuild, no lost rows, and
// pre-existing rows read as unknown (NULL).
func TestFilesTableGainsIndexedAtInPlace(t *testing.T) {
	dir := isolatedIndexDir(t)
	raw, err := store.OpenConnection(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, raw, `
        CREATE TABLE meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
        CREATE TABLE files(
            path TEXT PRIMARY KEY, mtime INTEGER NOT NULL, size INTEGER NOT NULL,
            session_id TEXT NOT NULL, tool TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
            title TEXT NOT NULL DEFAULT '', started TEXT, ended TEXT,
            msg_count INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT 'main',
            archived_at TEXT, reader INTEGER NOT NULL DEFAULT 0);
        CREATE INDEX idx_files_session ON files(session_id);
        CREATE TABLE messages(
            id INTEGER PRIMARY KEY, session_id TEXT NOT NULL, role TEXT NOT NULL,
            text TEXT NOT NULL, full_text TEXT);
        CREATE INDEX idx_messages_session ON messages(session_id);
        CREATE TABLE summaries(session_id TEXT PRIMARY KEY, summary TEXT NOT NULL, created TEXT NOT NULL);
        CREATE TABLE tags(session_id TEXT NOT NULL, tag TEXT NOT NULL, PRIMARY KEY (session_id, tag));
        CREATE INDEX idx_tags_tag ON tags(tag);
        CREATE TABLE notes(session_id TEXT PRIMARY KEY, note TEXT NOT NULL, updated TEXT NOT NULL);
        CREATE TABLE archive(
            session_id TEXT PRIMARY KEY, path TEXT NOT NULL, mtime INTEGER NOT NULL,
            size INTEGER NOT NULL, tool TEXT NOT NULL, project TEXT NOT NULL DEFAULT '',
            title TEXT NOT NULL DEFAULT '', started TEXT, ended TEXT,
            msg_count INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT 'main',
            transcript TEXT NOT NULL, touched TEXT NOT NULL, archived_at TEXT NOT NULL);
        CREATE VIRTUAL TABLE msgs USING fts5(
            text, content='messages', content_rowid='id', tokenize='trigram');
        INSERT INTO meta VALUES('durable_version','2');
        INSERT INTO files(path,mtime,size,session_id,tool,project,title,started,ended,msg_count,kind,reader)
          VALUES('/s/x.jsonl',7,8,'sx','claude-code','/p','kept title',
                 '2026-06-10T10:00:00+00:00','2026-06-10T11:00:00+00:00',3,'main',1);
        PRAGMA user_version = 10`)
	oldRows, err := Recent(raw, 10, nil, nil, nil, true)
	if err != nil || len(oldRows) != 1 || oldRows[0].NativeID != nil {
		t.Fatalf("read old cache before repair: %+v, %v", oldRows, err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	conn, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	has, err := FilesHasIndexedAt(conn)
	if err != nil || !has {
		t.Fatalf("indexed_at after open: %v, %v", has, err)
	}
	var indexedAt *string
	if err := conn.QueryRow("SELECT indexed_at FROM files WHERE session_id = 'sx'").Scan(&indexedAt); err != nil {
		t.Fatal(err)
	}
	if indexedAt != nil {
		t.Fatalf("pre-existing row indexed_at = %q, want NULL (unknown)", *indexedAt)
	}
	var nativeID *string
	if err := conn.QueryRow("SELECT native_id FROM files WHERE session_id = 'sx'").Scan(&nativeID); err != nil {
		t.Fatal(err)
	}
	if nativeID != nil {
		t.Fatalf("pre-existing identity = %v; want unknown", nativeID)
	}
	title, err := queryString(conn, "SELECT title FROM files WHERE session_id = 'sx'")
	if err != nil {
		t.Fatal(err)
	}
	if title != "kept title" {
		t.Fatalf("title after upgrade: %q", title)
	}
	// Repair an index that already has native_id but predates its token.
	mustExec(t, conn, "UPDATE files SET native_id='preserved-id' WHERE session_id='sx'; ALTER TABLE files DROP COLUMN native_id_token")

	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopening is a no-op: the column exists, so no ALTER or rebuild loop.
	conn, err = Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	var retained string
	var token *string
	if err := conn.QueryRow("SELECT native_id, native_id_token FROM files WHERE session_id='sx'").Scan(&retained, &token); err != nil || retained != "preserved-id" || token != nil {
		t.Fatalf("identity token repair: id=%q token=%v error=%v", retained, token, err)
	}

	if rows, err := queryInt(conn, "SELECT count(*) FROM files"); err != nil || rows != 1 {
		t.Fatalf("rows after reopen: %d, %v", rows, err)
	}
	version, err := queryInt(conn, "PRAGMA user_version")
	if err != nil {
		t.Fatal(err)
	}
	if version != SchemaVersion {
		t.Fatalf("user_version: %d", version)
	}
}
