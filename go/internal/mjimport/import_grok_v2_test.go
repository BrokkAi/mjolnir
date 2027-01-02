package mjimport

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// grokV2SharedID is the id GrokSession gives its 1.0 session, so a 2.0
// session with the same id is that session after Grok Build 2.0 migrated it.
const grokV2SharedID = "01a00c3a-553f-71e0-95ab-aa04396d3ad7"

const grokV2SecondID = "02b11d4b-664f-72f1-a6bc-bb15407e4be8"

// grokV2Session is one Grok Build 2.0 session directory. Its database stays
// open in write-ahead-log mode and is never checkpointed by itself, so its
// conversation lives in `session.sqlite-wal` as it does for a running agent
// host.
type grokV2Session struct {
	id  string
	dir string
	db  *sql.DB
}

func grokV2User(text string) map[string]any {
	return map[string]any{"role": "user", "content": "<user_query>\n" + text + "\n</user_query>"}
}

func grokV2Assistant(text string) map[string]any {
	return map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}}
}

// grokV2Write creates the session with a conversation. An empty cwd leaves
// `workspacePaths` out of `meta.json`; meta adds or replaces its other fields.
func grokV2Write(t *testing.T, home, id, cwd string, meta map[string]any, messages []map[string]any) *grokV2Session {
	t.Helper()
	dir := filepath.Join(home, "agent-host", "sessions", id)
	importTestMkdir(t, dir)
	db, err := sql.Open("sqlite", core.SQLiteFileURI(filepath.Join(dir, "session.sqlite"),
		"_pragma=journal_mode(wal)&_pragma=wal_autocheckpoint(0)"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	for _, statement := range []string{
		"CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)",
		"CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)",
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	session := &grokV2Session{id: id, dir: dir, db: db}
	root := session.commit(t, messages)
	fields := map[string]any{"schemaVersion": 1, "sessionId": id, "latestRootBlobIdHex": root}
	if cwd != "" {
		fields["workspacePaths"] = []any{cwd}
	}
	for key, value := range meta {
		fields[key] = value
	}
	importTestWrite(t, filepath.Join(dir, "meta.json"), nativeTestJSON(t, fields))
	return session
}

func (s *grokV2Session) put(t *testing.T, table, key string, value []byte) {
	t.Helper()
	if _, err := s.db.Exec("INSERT INTO "+table+"(key, value) VALUES (?1, ?2)", key, value); err != nil {
		t.Fatal(err)
	}
}

// commit stores each message as a blob named by its SHA-256 and a root blob
// that lists them in order as protobuf field 1, and points the manifest at it.
func (s *grokV2Session) commit(t *testing.T, messages []map[string]any) string {
	t.Helper()
	var root []byte
	for _, message := range messages {
		value := []byte(nativeTestJSON(t, message))
		sum := sha256.Sum256(value)
		s.put(t, "cursorDiskKV", "agentKv:blob:"+hex.EncodeToString(sum[:]), value)
		root = append(root, 0x0a, 0x20)
		root = append(root, sum[:]...)
	}
	sum := sha256.Sum256(root)
	rootHex := hex.EncodeToString(sum[:])
	s.put(t, "cursorDiskKV", "agentKv:blob:"+rootHex, root)
	s.put(t, "ItemTable", "agentHost:sessionManifest", []byte(nativeTestJSON(t, map[string]any{
		"manifestVersion": 1, "sessionId": s.id, "latestRootBlobIdHex": rootHex, "createdAtMs": int64(1798818870671),
	})))
	return rootHex
}

// grokV2Lines is the user and assistant text of a projection, in order.
func grokV2Lines(t *testing.T, transcript *ClaudeTranscript) []importTestLine {
	t.Helper()
	text := func(raw []byte, path ...string) string {
		value, err := jsonvalue.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		found, _ := importJSONStr(importJSONPointer(value, path...))
		return found
	}
	lines := []importTestLine{}
	for _, item := range transcript.items {
		switch body := item.Body.(type) {
		case core.TranscriptBodyUser:
			lines = append(lines, importTestLine{"user", text(body.Content[0], "text")})
		case core.TranscriptBodyAgent:
			lines = append(lines, importTestLine{"agent", text(body.Chunks[0], "content", "text")})
		default:
		}
	}
	return lines
}

// grokV2Legacy writes a 1.0 session with a recorded working directory and a
// fixed modification time, so an untimed history dates its dialogue by that
// time.
func grokV2Legacy(t *testing.T, home, cwd string) string {
	t.Helper()
	history := `{"type":"user","content":[{"type":"text","text":"legacy prompt"}]}` + "\n" +
		`{"type":"assistant","content":"legacy reply"}` + "\n"
	session := GrokSession(home, cwd, history)
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(session, "chat_history.jsonl"), old, old); err != nil {
		t.Fatal(err)
	}
	return session
}

func grokV2Executor() core.CommandExecutor {
	return core.CancellableProcessExecutorWithTimeout(time.Minute)
}

func TestGrokAgentHostOnlyHomeListsScansAndLocatesSessions(t *testing.T) {
	home := t.TempDir()
	cwd := NativeCwd("/work/app")
	conversation := []map[string]any{grokV2User("hello from grok two"), grokV2Assistant("hello back")}
	grokV2Write(t, home, grokV2SharedID, cwd, map[string]any{
		"title": "Older title", "updatedAtMs": int64(4102444700000),
	}, conversation)
	newest := grokV2Write(t, home, grokV2SecondID, cwd, map[string]any{"updatedAtMs": int64(4102444800000)}, conversation)

	scanned := []SessionScanProgress[LocatedGrokSession]{}
	if err := ScanGrokSessions(home, func(progress SessionScanProgress[LocatedGrokSession]) {
		scanned = append(scanned, progress)
	}); err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, len(scanned), 3)
	importTestEqual(t, scanned[0].Total, 2)

	listed, err := ListGrokSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 {
		t.Fatalf("%#v", listed)
	}
	// The meta's update time orders the listing, newest first.
	importTestEqual(t, listed[0].NativeSessionID, grokV2SecondID)
	importTestEqual(t, listed[0].ModifiedAt.UnixMilli(), int64(4102444800000))
	importTestEqual(t, listed[0].SessionPath, newest.dir)
	importTestEqual(t, listed[0].Cwd, cwd)
	importTestEqual(t, listed[0].Title, grokV2SecondID)
	importTestEqual(t, listed[1].NativeSessionID, grokV2SharedID)
	importTestEqual(t, listed[1].Title, "Older title")

	latest, err := LocateGrokSession(home, ClaudeSessionSelectionLatest{})
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, latest.NativeSessionID, grokV2SecondID)
	named, err := LocateGrokSession(home, ClaudeSessionSelectionNativeSessionID(grokV2SharedID))
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, named.SessionPath, filepath.Join(home, "agent-host", "sessions", grokV2SharedID))

	// The home has no `sessions` directory: a missing id is missing, not a
	// failed read.
	_, err = LocateGrokSession(home, ClaudeSessionSelectionNativeSessionID(importNamedLookupID))
	importTestErrorContains(t, err, "was not found", "read Grok Build sessions directory")

	err = ScanGrokSessions(t.TempDir(), func(SessionScanProgress[LocatedGrokSession]) {})
	importTestErrorContains(t, err, "Grok Build sessions directory is missing", "")
}

// The write-ahead log holds a running session's newest commits, so it counts
// as a write to the session.
func TestGrokAgentHostListingSortsByTheWriteAheadLog(t *testing.T) {
	home := t.TempDir()
	cwd := NativeCwd("/work/app")
	conversation := []map[string]any{grokV2User("hello"), grokV2Assistant("hi")}
	active := grokV2Write(t, home, grokV2SharedID, cwd, nil, conversation)
	idle := grokV2Write(t, home, grokV2SecondID, cwd, nil, conversation)
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	recent := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, session := range []*grokV2Session{active, idle} {
		for _, name := range []string{"meta.json", "session.sqlite", "session.sqlite-wal"} {
			if err := os.Chtimes(filepath.Join(session.dir, name), old, old); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(session.dir, old, old); err != nil {
			t.Fatal(err)
		}
	}
	wal := filepath.Join(active.dir, "session.sqlite-wal")
	if err := os.Chtimes(wal, recent, recent); err != nil {
		t.Fatal(err)
	}

	listed, err := ListGrokSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 {
		t.Fatalf("%#v", listed)
	}
	importTestEqual(t, listed[0].NativeSessionID, grokV2SharedID)
	importTestEqual(t, listed[0].ModifiedAt.UnixMilli(), recent.UnixMilli())
	importTestEqual(t, listed[1].ModifiedAt.UnixMilli(), old.UnixMilli())
}

func TestGrokMigratedHomePrefersTheAgentHostSession(t *testing.T) {
	home := t.TempDir()
	legacy := grokV2Legacy(t, home, NativeCwd("/work/app"))
	migrated := grokV2Write(t, home, grokV2SharedID, NativeCwd("/work/migrated"), nil,
		[]map[string]any{grokV2User("hello"), grokV2Assistant("hi")})

	listed, err := ListGrokSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 {
		t.Fatalf("%#v", listed)
	}
	importTestEqual(t, listed[0].SessionPath, migrated.dir)
	importTestEqual(t, listed[0].Cwd, NativeCwd("/work/migrated"))

	located, err := LocateGrokSession(home, ClaudeSessionSelectionNativeSessionID(grokV2SharedID))
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, located.SessionPath, migrated.dir)
	if located.SessionPath == legacy {
		t.Fatal("the lookup returned the stale 1.0 directory")
	}

	seed, err := RecentProjectDirectories(core.HarnessKindGrok, home, 10, grokV2Executor())
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, seed.Directories, []string{NativeCwd("/work/migrated")})

	// A 1.0 session that 2.0 has not migrated is still listed beside it.
	other := filepath.Join(home, "sessions", "%2Fwork%2Fother", grokV2SecondID)
	importTestMkdir(t, other)
	importTestWrite(t, filepath.Join(other, "chat_history.jsonl"),
		`{"type":"user","content":[{"type":"text","text":"old prompt"}]}`+"\n")
	importTestWrite(t, filepath.Join(home, "sessions", "%2Fwork%2Fother", ".cwd"), NativeCwd("/work/other"))
	listed, err = ListGrokSessions(home)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for _, session := range listed {
		ids = append(ids, session.NativeSessionID)
	}
	slices.Sort(ids)
	importTestEqual(t, ids, []string{grokV2SharedID, grokV2SecondID})
	seed, err = RecentProjectDirectories(core.HarnessKindGrok, home, 10, grokV2Executor())
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(seed.Directories)
	if len(seed.Directories) != 2 {
		t.Fatalf("%v", seed.Directories)
	}
}

// A 2.0 directory owns its id even when it cannot be imported. Falling back
// to the 1.0 copy would import a stale conversation the archive step then
// refuses, so the listing omits the copy and the lookup names the refusal.
func TestGrokBrokenAgentHostSessionIsRefusedInsteadOfFallingBackToTheLegacyCopy(t *testing.T) {
	cwd := NativeCwd("/work/app")
	writeMeta := func(t *testing.T, path string, fields map[string]any) {
		t.Helper()
		importTestMkdir(t, filepath.Dir(path))
		importTestWrite(t, path, nativeTestJSON(t, fields))
	}
	// A complete directory a symlink can point at. The database is not
	// opened: every refusal comes before it is read.
	complete := func(t *testing.T, dir string) {
		t.Helper()
		writeMeta(t, filepath.Join(dir, "meta.json"), map[string]any{"workspacePaths": []any{cwd}})
		importTestWrite(t, filepath.Join(dir, "session.sqlite"), "database")
	}
	for _, test := range []struct {
		name  string
		unix  bool
		build func(t *testing.T, home string, session string)
	}{
		{"missing database", false, func(t *testing.T, home, session string) {
			writeMeta(t, filepath.Join(session, "meta.json"), map[string]any{"workspacePaths": []any{cwd}})
		}},
		{"missing meta", false, func(t *testing.T, home, session string) {
			importTestMkdir(t, session)
			importTestWrite(t, filepath.Join(session, "session.sqlite"), "database")
		}},
		{"no workspace path", false, func(t *testing.T, home, session string) {
			writeMeta(t, filepath.Join(session, "meta.json"), map[string]any{"title": "no workspace"})
			importTestWrite(t, filepath.Join(session, "session.sqlite"), "database")
		}},
		{"relative workspace path", false, func(t *testing.T, home, session string) {
			writeMeta(t, filepath.Join(session, "meta.json"), map[string]any{"workspacePaths": []any{"relative/app"}})
			importTestWrite(t, filepath.Join(session, "session.sqlite"), "database")
		}},
		{"symlinked database", true, func(t *testing.T, home, session string) {
			writeMeta(t, filepath.Join(session, "meta.json"), map[string]any{"workspacePaths": []any{cwd}})
			stored := filepath.Join(home, "stored.sqlite")
			importTestWrite(t, stored, "database")
			importTestSymlink(t, stored, filepath.Join(session, "session.sqlite"))
		}},
		{"symlinked meta", true, func(t *testing.T, home, session string) {
			stored := filepath.Join(home, "stored-meta.json")
			writeMeta(t, stored, map[string]any{"workspacePaths": []any{cwd}})
			importTestMkdir(t, session)
			importTestSymlink(t, stored, filepath.Join(session, "meta.json"))
			importTestWrite(t, filepath.Join(session, "session.sqlite"), "database")
		}},
		{"symlinked session directory", true, func(t *testing.T, home, session string) {
			stored := filepath.Join(home, "stored-session")
			complete(t, stored)
			importTestMkdir(t, filepath.Dir(session))
			importTestSymlink(t, stored, session)
		}},
		{"regular file at session entry", false, func(t *testing.T, home, session string) {
			importTestMkdir(t, filepath.Dir(session))
			importTestWrite(t, session, "not a dir")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.unix {
				importTestSkipUnlessUnix(t)
			}
			home := t.TempDir()
			legacy := grokV2Legacy(t, home, cwd)
			test.build(t, home, filepath.Join(home, "agent-host", "sessions", grokV2SharedID))

			listed, err := ListGrokSessions(home)
			if err != nil || len(listed) != 0 {
				t.Fatalf("the listing offered %#v (%v)", listed, err)
			}
			seed, err := RecentProjectDirectories(core.HarnessKindGrok, home, 10, grokV2Executor())
			if err != nil || len(seed.Directories) != 0 {
				t.Fatalf("recent directories offered %#v (%v)", seed.Directories, err)
			}
			_, err = LocateGrokSession(home, ClaudeSessionSelectionNativeSessionID(grokV2SharedID))
			importTestErrorContains(t, err, "cannot be imported", "was not found")
			if _, err = LocateGrokSession(home, ClaudeSessionSelectionLatest{}); err == nil {
				t.Fatal("the latest session fell back to the stale 1.0 copy")
			}
			if _, err = checkpoint.CollectImportNativeArtifacts(core.HarnessKindGrok, home, grokV2SharedID, legacy); err == nil {
				t.Fatal("capture accepted the legacy copy beside an unusable 2.0 store")
			}
		})
	}
}

// An invalid 2.0 root (regular file or symlink at agent-host or
// agent-host/sessions) must fail with the same root error across scanning,
// recent-project discovery, lookup, and capture, whether or not a legacy
// sessions directory exists beside it.
func TestGrokInvalidAgentHostRootFailsConsistentlyAcrossDiscoveryAndCapture(t *testing.T) {
	cwd := NativeCwd("/work/app")
	complete := func(t *testing.T, dir string) {
		t.Helper()
		importTestMkdir(t, dir)
		importTestWrite(t, filepath.Join(dir, "meta.json"), nativeTestJSON(t, map[string]any{"workspacePaths": []any{cwd}}))
		importTestWrite(t, filepath.Join(dir, "session.sqlite"), "database")
	}
	for _, test := range []struct {
		name      string
		unix      bool
		wantError string
		build     func(t *testing.T, home string, session string)
	}{
		{"symlinked sessions directory", true, "traverses a symlink", func(t *testing.T, home, session string) {
			stored := filepath.Join(home, "stored-sessions")
			complete(t, filepath.Join(stored, filepath.Base(session)))
			importTestMkdir(t, filepath.Dir(filepath.Dir(session)))
			importTestSymlink(t, stored, filepath.Dir(session))
		}},
		{"symlinked agent-host directory", true, "traverses a symlink", func(t *testing.T, home, session string) {
			stored := filepath.Join(home, "stored-agent-host")
			complete(t, filepath.Join(stored, "sessions", filepath.Base(session)))
			importTestSymlink(t, stored, filepath.Dir(filepath.Dir(session)))
		}},
		{"symlinked empty agent-host directory", true, "traverses a symlink", func(t *testing.T, home, session string) {
			stored := filepath.Join(home, "stored-empty-agent-host")
			importTestMkdir(t, filepath.Join(stored, "sessions"))
			importTestSymlink(t, stored, filepath.Dir(filepath.Dir(session)))
		}},
		{"symlinked empty sessions directory", true, "traverses a symlink", func(t *testing.T, home, session string) {
			stored := filepath.Join(home, "stored-empty-sessions")
			importTestMkdir(t, stored)
			importTestMkdir(t, filepath.Dir(filepath.Dir(session)))
			importTestSymlink(t, stored, filepath.Dir(session))
		}},
		{"regular file at agent-host", false, "is not a directory", func(t *testing.T, home, session string) {
			importTestWrite(t, filepath.Dir(filepath.Dir(session)), "not a dir")
		}},
		{"regular file at agent-host sessions", false, "is not a directory", func(t *testing.T, home, session string) {
			importTestMkdir(t, filepath.Dir(filepath.Dir(session)))
			importTestWrite(t, filepath.Dir(session), "not a dir")
		}},
	} {
		for _, withLegacy := range []bool{false, true} {
			suffix := "without legacy"
			if withLegacy {
				suffix = "with legacy"
			}
			t.Run(test.name+" "+suffix, func(t *testing.T) {
				if test.unix {
					importTestSkipUnlessUnix(t)
				}
				home := t.TempDir()
				source := filepath.Join(home, "agent-host", "sessions", grokV2SharedID)
				if withLegacy {
					source = grokV2Legacy(t, home, cwd)
				}
				test.build(t, home, filepath.Join(home, "agent-host", "sessions", grokV2SharedID))

				_, err := ListGrokSessions(home)
				importTestErrorContains(t, err, test.wantError, "sessions directory is missing")
				_, err = RecentProjectDirectories(core.HarnessKindGrok, home, 10, grokV2Executor())
				importTestErrorContains(t, err, test.wantError, "sessions directory is missing")
				_, err = LocateGrokSession(home, ClaudeSessionSelectionNativeSessionID(grokV2SharedID))
				importTestErrorContains(t, err, test.wantError, "was not found")
				_, err = LocateGrokSession(home, ClaudeSessionSelectionLatest{})
				importTestErrorContains(t, err, test.wantError, "sessions directory is missing")
				_, err = checkpoint.CollectImportNativeArtifacts(core.HarnessKindGrok, home, grokV2SharedID, source)
				if withLegacy {
					importTestErrorContains(t, err, test.wantError, "")
				} else if err == nil {
					t.Fatal("capture accepted a session under an invalid 2.0 root")
				}
			})
		}
	}
}

func TestGrokAgentHostDiscoverySurvivesUnreadableLegacyStore(t *testing.T) {
	cwd := NativeCwd("/work/app")
	conversation := []map[string]any{grokV2User("hello"), grokV2Assistant("hi")}
	for _, tc := range []struct {
		name        string
		unix        bool
		breakLegacy func(t *testing.T, legacyRoot string)
	}{
		{"regular file at legacy sessions", false, func(t *testing.T, legacyRoot string) {
			importTestWrite(t, legacyRoot, "not a directory")
		}},
		{"unreadable legacy sessions directory", true, func(t *testing.T, legacyRoot string) {
			if os.Geteuid() == 0 {
				t.Skip("root bypasses directory mode 000")
			}
			importTestMkdir(t, legacyRoot)
			if err := os.Chmod(legacyRoot, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(legacyRoot, 0o700) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.unix {
				importTestSkipUnlessUnix(t)
			}
			home := t.TempDir()
			session := grokV2Write(t, home, grokV2SharedID, cwd, map[string]any{"title": "Two"}, conversation)
			tc.breakLegacy(t, filepath.Join(home, "sessions"))

			listed, err := ListGrokSessions(home)
			if err != nil {
				t.Fatalf("ListGrokSessions failed: %v", err)
			}
			if len(listed) != 1 || listed[0].NativeSessionID != grokV2SharedID || listed[0].SessionPath != session.dir {
				t.Fatalf("unexpected listed sessions: %#v", listed)
			}
			seed, err := RecentProjectDirectories(core.HarnessKindGrok, home, 10, grokV2Executor())
			if err != nil {
				t.Fatalf("RecentProjectDirectories failed: %v", err)
			}
			importTestEqual(t, seed.Directories, []string{cwd})

			latest, err := LocateGrokSession(home, ClaudeSessionSelectionLatest{})
			if err != nil || latest.SessionPath != session.dir {
				t.Fatalf("LocateGrokSession(Latest): %+v (%v)", latest, err)
			}
			named, err := LocateGrokSession(home, ClaudeSessionSelectionNativeSessionID(grokV2SharedID))
			if err != nil || named.SessionPath != session.dir {
				t.Fatalf("LocateGrokSession(ID): %+v (%v)", named, err)
			}
			artifacts, err := checkpoint.CollectImportNativeArtifacts(core.HarnessKindGrok, home, grokV2SharedID, session.dir)
			if err != nil || len(artifacts) == 0 {
				t.Fatalf("CollectImportNativeArtifacts: %d (%v)", len(artifacts), err)
			}
		})
	}
}

func TestReadGrokTranscriptProjectsAWriteAheadLogSession(t *testing.T) {
	home := t.TempDir()
	cwd := NativeCwd("/work/app")
	edited := NativeCwd("/work/app/notes.txt")
	session := grokV2Write(t, home, grokV2SharedID, cwd, map[string]any{"title": "Two"}, []map[string]any{
		{"role": "system", "content": "system prompt"},
		grokV2User("write the notes"),
		{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "writing"},
			map[string]any{"type": "tool-call", "toolCallId": "write", "toolName": "Write", "args": map[string]any{"path": edited}},
		}},
		{"role": "tool", "content": []any{map[string]any{"type": "tool-result", "toolCallId": "write", "result": "wrote"}}},
		grokV2Assistant("done"),
	})
	// The committed conversation is only in the write-ahead log.
	if info, err := os.Stat(filepath.Join(session.dir, "session.sqlite-wal")); err != nil || info.Size() == 0 {
		t.Fatalf("the fixture has no write-ahead log: %v", err)
	}

	transcript, err := ReadGrokTranscript(session.dir)
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, transcript.Cwd, cwd)
	importTestEqual(t, transcript.EditedPaths, []string{edited})
	importTestEqual(t, grokV2Lines(t, &transcript), []importTestLine{
		{"user", "write the notes"},
		{"agent", "writing"},
		{"agent", "done"},
	})

	// An incomplete 2.0 directory fails as one; it is not read as 1.0.
	broken := filepath.Join(home, "agent-host", "sessions", grokV2SecondID)
	importTestMkdir(t, broken)
	if _, err := ReadGrokTranscript(broken); err == nil || !strings.Contains(err.Error(), "read Grok Build session") {
		t.Fatalf("%v", err)
	}
}

// grokV2Request is the request to import one located Grok Build session.
func grokV2Request(home, sourcePath, id, archives string, preview *ClaudeTranscript) NativeImportRequest {
	return NativeImportRequest{
		Harness:          core.HarnessKindGrok,
		HarnessHome:      home,
		NativeSessionID:  id,
		SourcePath:       sourcePath,
		Transcript:       preview,
		BundleID:         "app",
		ArchiveDirectory: archives,
	}
}

func grokV2HasArtifact(paths []string, suffix string) bool {
	return slices.ContainsFunc(paths, func(path string) bool { return strings.HasSuffix(path, suffix) })
}

func grokV2ArchivedPaths(t *testing.T, imported ImportedClaudeSession) []string {
	t.Helper()
	verified, err := checkpoint.VerifyArchiveStreaming(imported.ArchivePath)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{}
	for _, payload := range verified.Manifest.Payloads {
		if payload.Role.Kind == core.PayloadRoleNativeArtifact {
			paths = append(paths, filepath.ToSlash(payload.Role.RelativePath))
		}
	}
	return paths
}

func TestImportNativeSessionCapturesAnAgentHostSessionAndRejectsDrift(t *testing.T) {
	directory := t.TempDir()
	cwd := filepath.Join(directory, "app")
	importTestInitializeRepository(t, cwd, "app")
	home := filepath.Join(directory, "grok")
	session := grokV2Write(t, home, grokV2SharedID, cwd, map[string]any{"updatedAtMs": int64(4102444800000)},
		[]map[string]any{grokV2User("import this"), grokV2Assistant("imported reply")})
	// Recorded session timestamps date the projection independently of the
	// SQLite file's mtime.
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(session.dir, "session.sqlite"), old, old); err != nil {
		t.Fatal(err)
	}

	located, err := LocateNativeSession(core.HarnessKindGrok, home, ClaudeSessionSelectionNativeSessionID(grokV2SharedID))
	if err != nil {
		t.Fatal(err)
	}
	preview, err := ReadNativeTranscript(core.HarnessKindGrok, located.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, grokV2Lines(t, &preview), []importTestLine{{"user", "import this"}, {"agent", "imported reply"}})

	// A session that changed since the preview is refused, and nothing is
	// published.
	config := nativeTestConfig()
	state := core.NewStateState()
	archives := filepath.Join(directory, "drift-archives")
	session.commit(t, []map[string]any{grokV2User("import this"), grokV2Assistant("imported reply"), grokV2User("a later prompt")})
	_, err = ImportNativeSession(&config, &state, grokV2Request(home, located.SourcePath, grokV2SharedID, archives, &preview), nil)
	importTestErrorContains(t, err, "native session changed", "")
	if state.Sessions.Len() != 0 {
		t.Fatal("the refused import registered a session")
	}
	nativeTestNothingPublished(t, archives)

	// Selecting it again captures the write-ahead log's content.
	preview, err = ReadNativeTranscript(core.HarnessKindGrok, located.SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, len(grokV2Lines(t, &preview)), 3)
	archives = filepath.Join(directory, "archives")
	imported, err := ImportNativeSession(&config, &state, grokV2Request(home, located.SourcePath, grokV2SharedID, archives, &preview), nil)
	if err != nil {
		t.Fatal(err)
	}
	record, _ := state.Sessions.Get(imported.SessionID)
	if record.NativeSessionID == nil || *record.NativeSessionID != grokV2SharedID {
		t.Fatalf("%v", record.NativeSessionID)
	}
	// The archive holds the session's two files; the write-ahead log is merged
	// into the captured database.
	paths := grokV2ArchivedPaths(t, imported)
	prefix := "agent-host/sessions/" + grokV2SharedID + "/"
	if len(paths) != 2 || !grokV2HasArtifact(paths, prefix+"meta.json") || !grokV2HasArtifact(paths, prefix+"session.sqlite") {
		t.Fatalf("%v", paths)
	}
}

func TestImportNativeSessionCapturesALegacySessionWithItsCwdFile(t *testing.T) {
	directory := t.TempDir()
	cwd := filepath.Join(directory, "app")
	importTestInitializeRepository(t, cwd, "app")
	home := filepath.Join(directory, "grok")
	// A long working directory is named `{slug}-{hash}` and keeps the real path
	// in a `.cwd` file beside its sessions, outside the session's artifacts.
	// The summary records none, so the projection needs that file.
	cwdDirectory := filepath.Join(home, "sessions", "app-0123456789abcdef")
	session := filepath.Join(cwdDirectory, grokV2SharedID)
	importTestMkdir(t, session)
	importTestWrite(t, filepath.Join(cwdDirectory, ".cwd"), cwd+"\n")
	importTestWrite(t, filepath.Join(session, "summary.json"), `{"session_summary":"A session"}`)
	history := filepath.Join(session, "chat_history.jsonl")
	importTestWrite(t, history, `{"type":"user","content":[{"type":"text","text":"legacy prompt"}]}`+"\n"+
		`{"type":"assistant","content":"legacy reply"}`+"\n")
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(history, old, old); err != nil {
		t.Fatal(err)
	}

	preview, err := ReadGrokTranscript(session)
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, preview.Cwd, cwd)
	config := nativeTestConfig()
	state := core.NewStateState()
	imported, err := ImportNativeSession(&config, &state,
		grokV2Request(home, session, grokV2SharedID, filepath.Join(directory, "archives"), &preview), nil)
	if err != nil {
		t.Fatal(err)
	}
	paths := grokV2ArchivedPaths(t, imported)
	if !grokV2HasArtifact(paths, "sessions/app-0123456789abcdef/"+grokV2SharedID+"/chat_history.jsonl") {
		t.Fatalf("%v", paths)
	}
}

// A preview of the 1.0 directory must not import once Grok Build 2.0 has
// migrated the session, because the archive would then hold a different
// conversation than the user selected.
func TestImportNativeSessionRefusesALegacyPreviewOnceTheSessionMigrated(t *testing.T) {
	directory := t.TempDir()
	cwd := filepath.Join(directory, "app")
	importTestInitializeRepository(t, cwd, "app")
	home := filepath.Join(directory, "grok")
	legacy := grokV2Legacy(t, home, cwd)
	preview, err := ReadGrokTranscript(legacy)
	if err != nil {
		t.Fatal(err)
	}
	grokV2Write(t, home, grokV2SharedID, cwd, nil, []map[string]any{grokV2User("migrated prompt"), grokV2Assistant("migrated reply")})

	config := nativeTestConfig()
	state := core.NewStateState()
	archives := filepath.Join(directory, "archives")
	_, err = ImportNativeSession(&config, &state, grokV2Request(home, legacy, grokV2SharedID, archives, &preview), nil)
	importTestErrorContains(t, err, "has migrated to agent-host/sessions", "")
	if state.Sessions.Len() != 0 {
		t.Fatal("the refused import registered a session")
	}
	nativeTestNothingPublished(t, archives)
}

func TestGrokCaptureNormalizesWindowsSeparatorsAndMatchesUntimedWALClock(t *testing.T) {
	windowsToSlash := func(p string) string { return strings.ReplaceAll(p, `\`, "/") }
	session, ok := grokArtifactSession(`agent-host\sessions\`+grokV2SharedID+`\meta.json`, windowsToSlash)
	if !ok || session != "agent-host/sessions/"+grokV2SharedID {
		t.Fatalf("windows 2.0 session = %q, ok=%v", session, ok)
	}
	legacySession, ok := grokArtifactSession(`sessions\cwd\`+grokV2SharedID+`\chat_history.jsonl`, windowsToSlash)
	if !ok || legacySession != "sessions/cwd/"+grokV2SharedID {
		t.Fatalf("windows 1.0 session = %q, ok=%v", legacySession, ok)
	}
	if _, ok := grokArtifactSession(`agent-host\sessions\`+grokV2SharedID, windowsToSlash); ok {
		t.Fatal("accepted path without file inside session directory")
	}

	// A 2.0 session with no recorded createdAtMs or updatedAtMs anywhere must
	// survive a WAL checkpoint and distinct DB/empty-WAL mtimes between preview
	// and confirmation without false drift.
	directory := t.TempDir()
	cwd := filepath.Join(directory, "app")
	importTestInitializeRepository(t, cwd, "app")
	home := filepath.Join(directory, "grok")
	fixture := grokV2Write(t, home, grokV2SharedID, cwd, map[string]any{"updatedAtMs": nil},
		[]map[string]any{grokV2User("wal untimed"), grokV2Assistant("wal untimed reply")})
	// Strip createdAtMs from agentHost:sessionManifest too so neither meta.json
	// nor SQLite records any timestamp.
	if _, err := fixture.db.Exec(
		`INSERT OR REPLACE INTO ItemTable(key, value) VALUES ('agentHost:sessionManifest', json_remove((SELECT value FROM ItemTable WHERE key='agentHost:sessionManifest'), '$.createdAtMs'))`,
	); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, name := range []string{"meta.json", "session.sqlite"} {
		if err := os.Chtimes(filepath.Join(fixture.dir, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	preview, err := ReadGrokTranscript(fixture.dir)
	if err != nil {
		t.Fatal(err)
	}
	// Checkpoint and truncate the WAL between preview and confirm, then bump
	// both session.sqlite and the zero-length WAL to distinct later timestamps.
	if _, err := fixture.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Close(); err != nil {
		t.Fatal(err)
	}
	laterDB := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	laterWAL := time.Date(2026, 5, 6, 7, 9, 9, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(fixture.dir, "session.sqlite"), laterDB, laterDB); err != nil {
		t.Fatal(err)
	}
	walPath := filepath.Join(fixture.dir, "session.sqlite-wal")
	if err := os.WriteFile(walPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(walPath, laterWAL, laterWAL); err != nil {
		t.Fatal(err)
	}
	config := nativeTestConfig()
	state := core.NewStateState()
	if _, err := ImportNativeSession(&config, &state,
		grokV2Request(home, fixture.dir, grokV2SharedID, filepath.Join(directory, "archives"), &preview), nil); err != nil {
		t.Fatalf("untimed WAL-checkpoint import failed: %v", err)
	}

	// Previewing a closed checkpointed session (creating an empty WAL and
	// touching the session directory) must neither cause confirmation drift nor
	// promote the older session ahead of a newer one for --latest.
	latestHome := filepath.Join(directory, "grok-latest")
	older := grokV2Write(t, latestHome, grokV2SharedID, cwd, map[string]any{"updatedAtMs": nil},
		[]map[string]any{grokV2User("older"), grokV2Assistant("older reply")})
	newer := grokV2Write(t, latestHome, grokV2SecondID, cwd, map[string]any{"updatedAtMs": nil},
		[]map[string]any{grokV2User("newer"), grokV2Assistant("newer reply")})
	for _, s := range []*grokV2Session{older, newer} {
		if _, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			t.Fatal(err)
		}
		if err := s.db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	olderTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	newerTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	futureTime := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, name := range []string{"meta.json", "session.sqlite"} {
		if err := os.Chtimes(filepath.Join(older.dir, name), olderTime, olderTime); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(newer.dir, name), newerTime, newerTime); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Remove(filepath.Join(older.dir, "session.sqlite-wal"))
	_ = os.Remove(filepath.Join(newer.dir, "session.sqlite-wal"))
	olderPreview, err := ReadGrokTranscript(older.dir)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an empty WAL left behind by SQLite read + directory mtime bump.
	if err := os.WriteFile(filepath.Join(older.dir, "session.sqlite-wal"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(older.dir, "session.sqlite-wal"), futureTime, futureTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(older.dir, futureTime, futureTime); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadGrokTranscript(older.dir); err != nil {
		t.Fatal(err)
	}
	latest, err := LocateGrokSession(latestHome, ClaudeSessionSelectionLatest{})
	if err != nil {
		t.Fatal(err)
	}
	importTestEqual(t, latest.NativeSessionID, grokV2SecondID)
	latestState := core.NewStateState()
	if _, err := ImportNativeSession(&config, &latestState,
		grokV2Request(latestHome, older.dir, grokV2SharedID, filepath.Join(directory, "older-archives"), &olderPreview), nil); err != nil {
		t.Fatalf("closed checkpointed session import after empty WAL failed: %v", err)
	}

	// A legacy 1.0 session whose cwd comes from summary.json or the encoded
	// directory name must not fail when an unrelated stale `.cwd` is unreadable.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		legacyHome := filepath.Join(directory, "grok-unreadable-cwd")
		legacy := grokV2Legacy(t, legacyHome, cwd)
		dotCwd := filepath.Join(filepath.Dir(legacy), ".cwd")
		importTestWrite(t, dotCwd, cwd+"\n")
		if err := os.Chmod(dotCwd, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dotCwd, 0o600) })
		legacyPreview, err := ReadGrokTranscript(legacy)
		if err != nil {
			t.Fatal(err)
		}
		legacyState := core.NewStateState()
		if _, err := ImportNativeSession(&config, &legacyState,
			grokV2Request(legacyHome, legacy, grokV2SharedID, filepath.Join(directory, "legacy-archives"), &legacyPreview), nil); err != nil {
			t.Fatalf("legacy import with unreadable unused .cwd failed: %v", err)
		}
	}
}
