// PENDING: not a Go file yet (the .pending suffix keeps it out of the build).
// It needs the index port, which was still stubs when it was written. Rename
// it to index_native_age_test.go once index.go builds, and check these
// assumed names against index.go: createCacheSchema (Rust's cfg(test)
// create_cache_schema: create_meta_schema, then
// create_cache_schema_with_tokenizer with tokenizer_spec; define it in a
// _test.go file if index.go does not), indexOne(tx, session, key, mtime, size,
// mode) taking a *store.Transaction, newPathKeys(conn, adapter) returning nil
// for no alias support, and the pathKeys methods observe, claim,
// unchangedSinceSnapshot and reconcile. Rust's note_for is a SQL query here.
//
// Port of brokk-sessionwiki 0.34.30 src/index/native_age_tests.rs.
//
// A bounded sync uses actual dates independently of change-token units.

package brokksessionwiki

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/store"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const nativeAgeCutoff int64 = 1_800_000_000

type nativeAgeMap = map[string]any

func nativeAgeWrite(t *testing.T, path string, value any) {
	t.Helper()
	kgMkdirAll(t, filepath.Dir(path))
	kgWrite(t, path, kgJSON(t, value)+"\n")
}

func nativeAgeFixtures(t *testing.T, home, tool string) {
	t.Helper()
	index := ""
	for _, id := range []string{"old", "recent"} {
		root := filepath.Join(home, "sessions")
		switch tool {
		case "kimi-code":
			dir := filepath.Join(root, id)
			nativeAgeWrite(t, filepath.Join(dir, "state.json"), nativeAgeMap{"title": id})
			nativeAgeWrite(t, filepath.Join(dir, "agents/main/wire.jsonl"), nativeAgeMap{
				"type": "turn.prompt", "origin": nativeAgeMap{"kind": "user"},
				"input": []any{nativeAgeMap{"type": "text", "text": "native age fixture"}},
			})
			index += kgJSON(t, nativeAgeMap{"sessionId": id, "sessionDir": dir, "workDir": "/work"}) + "\n"
		case "grok-build":
			nativeAgeWrite(t, filepath.Join(root, "%2Fwork", id, "chat_history.jsonl"), nativeAgeMap{
				"type": "user", "content": []any{nativeAgeMap{"type": "text", "text": "native age fixture"}}, "prompt_index": 0,
			})
		case "muse":
			nativeAgeWrite(t, filepath.Join(root, "2026/11/10", id, "session.jsonl"), nativeAgeMap{
				"schema_version": 1, "id": id, "stream": nativeAgeMap{"kind": "session", "id": id},
				"sequence": 1, "recorded_at": int64(1_700_000_000_000_000),
				"record_type": "event", "durability": "durable",
				"payload_type": "runtime.user_intent.accepted", "payload_schema_version": 1,
				"payload": nativeAgeMap{"intent_id": id, "model_messages": []any{nativeAgeMap{
					"role": "user", "content": []any{nativeAgeMap{"kind": "text", "text": "native age fixture"}},
				}}},
			})
		case "dsh":
			nativeAgeWrite(t, filepath.Join(root, id+".json"), nativeAgeMap{
				"id": id, "cwd": "/work", "messages": []any{nativeAgeMap{"role": "user", "content": "native age fixture"}},
			})
			log := filepath.Join(root, "work", id, "session.v2.jsonl")
			nativeAgeWrite(t, log, nativeAgeMap{
				"type": "session", "version": 2, "id": id, "createdAt": int64(1_700_000_000_000),
				"cwd": "/work", "isSeeded": false, "delegationDepth": 0,
			})
			kgAppend(t, log, kgJSON(t, nativeAgeMap{
				"type": "user/message", "seq": 1, "time": int64(1_700_000_000_001),
				"data": nativeAgeMap{"content": []any{nativeAgeMap{"type": "text", "text": "native age fixture"}}},
			})+"\n")
		default:
			t.Fatalf("unreachable tool %q", tool)
		}
	}
	if tool == "kimi-code" {
		kgWrite(t, filepath.Join(home, "session_index.jsonl"), index)
	}
	err := filepath.WalkDir(home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		isRecent := slices.ContainsFunc(kgComponents(path), func(c kgComponent) bool { return c.name == "recent" }) ||
			entry.Name() == "recent.json" ||
			// A shared index append must not make every old Kimi session recent.
			entry.Name() == "session_index.jsonl"
		seconds := nativeAgeCutoff - 86_400
		if isRecent {
			seconds = nativeAgeCutoff + 60
		}
		return os.Chtimes(path, time.Unix(seconds, 0), time.Unix(seconds, 0))
	})
	if err != nil {
		t.Fatal(err)
	}
}

func nativeAgeMemory(t *testing.T) *store.Connection {
	t.Helper()
	connection, err := store.OpenConnection(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	if err := createCacheSchema(connection); err != nil {
		t.Fatal(err)
	}
	return connection
}

func nativeAgeCount(t *testing.T, conn store.Queryer, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := conn.QueryRow(query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func nativeAgeSearch(t *testing.T, conn store.Queryer, query, tool string) []Hit {
	t.Helper()
	hits, err := SearchWithRoles(conn, query, 10, &tool, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return hits
}

// nativeAgeNote is `note_for`: the note of a session, absent when it has none.
func nativeAgeNote(t *testing.T, conn store.Queryer, session string) *string {
	t.Helper()
	var note string
	err := conn.QueryRow("SELECT note FROM notes WHERE session_id = ?1", session).Scan(&note)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &note
}

func nativeAgeAliasReader(tool, home string, configured bool) Adapter {
	if tool == "muse" {
		reader := MuseInSessionsRoot(filepath.Join(home, "sessions"))
		if configured {
			reader = reader.KeepConfiguredPaths()
		}
		return reader
	}
	reader := GrokBuildInHome(home)
	if configured {
		reader = reader.KeepConfiguredPaths()
	}
	return reader
}

func TestNativeStoresBoundInitialSyncByDateAndReportRealTimeSpans(t *testing.T) {
	directory := t.TempDir()
	for _, tool := range []string{"kimi-code", "grok-build", "muse", "dsh"} {
		home := filepath.Join(directory, tool)
		nativeAgeFixtures(t, home, tool)
		var adapter Adapter
		switch tool {
		case "kimi-code":
			adapter = KimiCodeInHome(home)
		case "grok-build":
			adapter = GrokBuildInHome(home)
		case "muse":
			adapter = MuseInSessionsRoot(filepath.Join(home, "sessions"))
		case "dsh":
			adapter = DshInHome(home)
		}
		report := Report(adapter)
		if report == nil || report.Oldest == nil || report.Newest == nil {
			t.Fatalf("%s: no report: %+v", tool, report)
		}
		if report.Oldest.Unix() != nativeAgeCutoff-86_400 {
			t.Fatalf("%s: oldest %d", tool, report.Oldest.Unix())
		}
		if report.Newest.Unix() != nativeAgeCutoff+60 {
			t.Fatalf("%s: newest %d", tool, report.Newest.Unix())
		}
		connection := nativeAgeMemory(t)
		adapters := []Adapter{adapter}
		cutoff := nativeAgeCutoff
		if err := SyncWith(connection, adapters, &cutoff); err != nil {
			t.Fatal(err)
		}
		indexed := func() int64 { return nativeAgeCount(t, connection, "SELECT count(*) FROM files") }
		recentCount := int64(1)
		if tool == "dsh" {
			recentCount = 2
		}
		if got := indexed(); got != recentCount {
			t.Fatalf("%s: recent sync must skip old histories: %d, want %d", tool, got, recentCount)
		}
		hits := nativeAgeSearch(t, connection, "fixture", tool)
		if int64(len(hits)) != recentCount {
			t.Fatalf("%s: indexed conversation is searchable: %d hits, want %d", tool, len(hits), recentCount)
		}
		for _, hit := range hits {
			if !slices.ContainsFunc(kgComponents(hit.Row.Path), func(c kgComponent) bool {
				return c.name == "recent" || c.name == "recent.json"
			}) {
				t.Fatalf("%s: bounded sync must select recent paths: %q", tool, hit.Row.Path)
			}
		}
		if err := SyncWith(connection, adapters, nil); err != nil {
			t.Fatal(err)
		}
		if got := indexed(); got != recentCount*2 {
			t.Fatalf("%s: full sync still indexes old histories: %d, want %d", tool, got, recentCount*2)
		}
	}
}

// Mj's old Grok/Muse readers wrote keys using the configured profile path,
// even when it was a symlink. New readers must update those same rows and
// reconcile deletions under that spelling rather than create canonical twins.
func TestAliasedProfileKeyPoliciesReuseExistingRowsAndReconcileDeletions(t *testing.T) {
	directory := t.TempDir()
	for _, run := range []struct {
		tool       string
		configured bool
	}{{"grok-build", false}, {"grok-build", true}, {"muse", false}, {"muse", true}} {
		tool, configured := run.tool, run.configured
		home := filepath.Join(directory, fmt.Sprintf("%s-%t", tool, configured))
		nativeAgeFixtures(t, home, tool)
		alias := filepath.Join(directory, fmt.Sprintf("%s-%t-alias", tool, configured))
		if err := core.InstallDirectoryLink(home, alias); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(alias, "sessions")
		adapter := nativeAgeAliasReader(tool, alias, configured)
		var legacyKeys []string
		for _, id := range []string{"old", "recent"} {
			key := filepath.Join(root, "%2Fwork", id)
			if tool == "muse" {
				key = filepath.Join(root, "2026/11/10", id, "session.jsonl")
			}
			if !configured {
				key = kgCanonical(t, key)
			}
			legacyKeys = append(legacyKeys, key)
		}
		connection := nativeAgeMemory(t)
		// Seed either the older embedding keys or the canonical SW 0.34.24 keys.
		transaction, err := connection.Begin()
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range legacyKeys {
			session, err := adapter.ParseKey(key)
			if err != nil {
				t.Fatal(err)
			}
			session.Path = key
			session.ID = ShortID(key)
			if err := indexOne(transaction, session, key, 0, 0, ToolOutputModeSummary, nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := transaction.Commit(); err != nil {
			t.Fatal(err)
		}
		adapters := []Adapter{adapter}
		if err := SyncWith(connection, adapters, nil); err != nil {
			t.Fatal(err)
		}
		hits := nativeAgeSearch(t, connection, "fixture", tool)
		if len(hits) != 2 {
			t.Fatalf("%s: migration must not duplicate legacy rows: %d hits", tool, len(hits))
		}
		for _, hit := range hits {
			if !slices.Contains(legacyKeys, hit.Row.Path) {
				t.Fatalf("%s: %q is not a legacy key %q", tool, hit.Row.Path, legacyKeys)
			}
			if hit.Row.SessionID != ShortID(hit.Row.Path) {
				t.Fatalf("%s: session id %q", tool, hit.Row.SessionID)
			}
			parsed, err := adapters[0].ParseKey(hit.Row.Path)
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Path != hit.Row.Path || parsed.ID != hit.Row.SessionID {
				t.Fatalf("%s: parsed %q %q", tool, parsed.Path, parsed.ID)
			}
			defaultReader := ByName(tool)
			reparsed, err := defaultReader.ParseKey(hit.Row.Path)
			if err != nil {
				t.Fatal(err)
			}
			if reparsed.Path != hit.Row.Path || reparsed.ID != hit.Row.SessionID {
				t.Fatalf("%s: reparsed %q %q", tool, reparsed.Path, reparsed.ID)
			}
		}
		if err := os.RemoveAll(legacyKeys[0]); err != nil {
			t.Fatal(err)
		}
		if err := SyncWith(connection, adapters, nil); err != nil {
			t.Fatal(err)
		}
		hits = nativeAgeSearch(t, connection, "fixture", tool)
		if len(hits) != 2 {
			t.Fatalf("%s: %d hits", tool, len(hits))
		}
		archived := 0
		for _, hit := range hits {
			if hit.Row.Archived {
				archived++
			}
		}
		if archived != 1 {
			t.Fatalf("%s: %d archived", tool, archived)
		}
		if !slices.ContainsFunc(hits, func(hit Hit) bool { return hit.Row.Path == legacyKeys[0] && hit.Row.Archived }) {
			t.Fatalf("%s: the deleted session must be archived", tool)
		}
		if !slices.ContainsFunc(hits, func(hit Hit) bool { return hit.Row.Path == legacyKeys[1] && !hit.Row.Archived }) {
			t.Fatalf("%s: the live session must stay live", tool)
		}
	}
}

func nativeAgeRows(t *testing.T, conn store.Queryer) [][2]string {
	t.Helper()
	rows, err := conn.Query("SELECT path, session_id FROM files ORDER BY path")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var row [2]string
		if err := rows.Scan(&row[0], &row[1]); err != nil {
			t.Fatal(err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStandaloneAndEmbeddedWritersShareAliasIdentityWithoutChurnOrLostNotes(t *testing.T) {
	for _, tool := range []string{"grok-build", "muse"} {
		for _, firstConfigured := range []bool{false, true} {
			directory := t.TempDir()
			home := filepath.Join(directory, "home")
			other := filepath.Join(directory, "other")
			nativeAgeFixtures(t, home, tool)
			nativeAgeFixtures(t, other, tool) // same native IDs, different physical home
			otherPhysical, err := CanonicalizeAsRecorded(other)
			if err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(directory, "alias")
			if err := core.InstallDirectoryLink(home, alias); err != nil {
				t.Fatal(err)
			}
			conn := nativeAgeMemory(t)
			// Cover both writer orders, including a shared sync call whose
			// known-file snapshot initially contains neither spelling.
			if err := SyncWith(conn, []Adapter{
				nativeAgeAliasReader(tool, alias, firstConfigured),
				nativeAgeAliasReader(tool, alias, !firstConfigured),
				nativeAgeAliasReader(tool, other, false),
			}, nil); err != nil {
				t.Fatal(err)
			}
			original := nativeAgeRows(t, conn)
			if len(original) != 4 {
				t.Fatalf("%s: aliases must not add rows: %v", tool, original)
			}
			owned := func(path string) bool { return !kgStartsWith(path, otherPhysical) }
			var recent [2]string
			found := false
			for _, row := range original {
				if owned(row[0]) && strings.Contains(row[0], "recent") {
					recent, found = row, true
					break
				}
			}
			if !found {
				t.Fatalf("no recent row in %v", original)
			}
			if _, err := conn.Exec("INSERT INTO notes VALUES(?1, 'keep this note', 'now')", recent[1]); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Exec("INSERT INTO tags VALUES(?1, 'keep-tag')", recent[1]); err != nil {
				t.Fatal(err)
			}
			changes := nativeAgeCount(t, conn, "SELECT total_changes()")
			for _, mode := range []bool{!firstConfigured, firstConfigured, !firstConfigured} {
				if err := SyncWith(conn, []Adapter{nativeAgeAliasReader(tool, alias, mode)}, nil); err != nil {
					t.Fatal(err)
				}
			}
			if got := nativeAgeRows(t, conn); !slices.Equal(got, original) {
				t.Fatalf("%s: rows changed: %v, then %v", tool, original, got)
			}
			if got := nativeAgeCount(t, conn, "SELECT total_changes()"); got != changes {
				t.Fatalf("%s: switching writer must not reparse/archive unchanged rows: %d, want %d", tool, got, changes)
			}
			source := filepath.Join(home, "sessions/%2Fwork/recent/chat_history.jsonl")
			reply := kgJSON(t, nativeAgeMap{"type": "assistant", "content": "shared alias update"})
			if tool == "muse" {
				source = filepath.Join(home, "sessions/2026/11/10/recent/session.jsonl")
				reply = kgJSON(t, nativeAgeMap{
					"schema_version": 1, "id": "reply", "stream": nativeAgeMap{"kind": "session", "id": "recent"},
					"sequence": 2, "recorded_at": int64(1_700_000_000_000_001), "record_type": "event", "durability": "durable",
					"payload_type": "runtime.session", "payload_schema_version": 1,
					"payload": nativeAgeMap{"kind": "run", "event": nativeAgeMap{
						"kind": "assistant_message_committed", "message_id": "reply", "text": "shared alias update",
					}},
				})
			}
			kgAppend(t, source, reply+"\n")
			if err := SyncWith(conn, []Adapter{nativeAgeAliasReader(tool, alias, !firstConfigured)}, nil); err != nil {
				t.Fatal(err)
			}
			hits := nativeAgeSearch(t, conn, "shared alias update", tool)
			if len(hits) != 1 {
				t.Fatalf("%s: %d hits", tool, len(hits))
			}
			if hits[0].Row.Path != recent[0] || hits[0].Row.SessionID != recent[1] {
				t.Fatalf("%s: hit %q %q, want %q %q", tool, hits[0].Row.Path, hits[0].Row.SessionID, recent[0], recent[1])
			}
			if note := nativeAgeNote(t, conn, recent[1]); note == nil || *note != "keep this note" {
				t.Fatalf("%s: note %v", tool, note)
			}
			var tag string
			if err := conn.QueryRow("SELECT tag FROM tags WHERE session_id=?1", recent[1]).Scan(&tag); err != nil || tag != "keep-tag" {
				t.Fatalf("%s: tag %q, %v", tool, tag, err)
			}
			if got := nativeAgeRows(t, conn); !slices.Equal(got, original) {
				t.Fatalf("%s: rows changed: %v, then %v", tool, original, got)
			}
			oldSource := filepath.Join(home, "sessions/%2Fwork/old/chat_history.jsonl")
			if tool == "muse" {
				oldSource = filepath.Join(home, "sessions/2026/11/10/old/session.jsonl")
			}
			oldBody, err := os.ReadFile(oldSource)
			if err != nil {
				t.Fatal(err)
			}
			if tool == "muse" {
				err = os.Remove(oldSource)
			} else {
				err = os.RemoveAll(filepath.Dir(oldSource))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := SyncWith(conn, []Adapter{nativeAgeAliasReader(tool, alias, !firstConfigured)}, nil); err != nil {
				t.Fatal(err)
			}
			hits = nativeAgeSearch(t, conn, "fixture", tool)
			if len(hits) != 4 {
				t.Fatalf("%s: %d hits", tool, len(hits))
			}
			archived := 0
			for _, hit := range hits {
				if hit.Row.Archived {
					archived++
				}
				if kgStartsWith(hit.Row.Path, otherPhysical) && hit.Row.Archived {
					t.Fatalf("%s: the other store's row %q was archived", tool, hit.Row.Path)
				}
			}
			if archived != 1 {
				t.Fatalf("%s: %d archived", tool, archived)
			}
			kgMkdirAll(t, filepath.Dir(oldSource))
			if err := os.WriteFile(oldSource, oldBody, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := SyncWith(conn, []Adapter{nativeAgeAliasReader(tool, alias, firstConfigured)}, nil); err != nil {
				t.Fatal(err)
			}
			if got := nativeAgeRows(t, conn); !slices.Equal(got, original) {
				t.Fatalf("%s: rows changed: %v, then %v", tool, original, got)
			}
			for _, hit := range nativeAgeSearch(t, conn, "fixture", tool) {
				if hit.Row.Archived {
					t.Fatalf("%s: %q is still archived", tool, hit.Row.Path)
				}
			}
		}
	}
}

func TestAliasesDoNotReconcileADifferentStoreNestedUnderTheSameDirectory(t *testing.T) {
	for _, tool := range []string{"grok-build", "muse"} {
		directory := t.TempDir()
		outer := filepath.Join(directory, "outer")
		nested := filepath.Join(outer, "sessions/nested/profile")
		nativeAgeFixtures(t, outer, tool)
		nativeAgeFixtures(t, nested, tool)
		alias := filepath.Join(directory, "nested-alias")
		if err := core.InstallDirectoryLink(nested, alias); err != nil {
			t.Fatal(err)
		}
		conn := nativeAgeMemory(t)
		if err := SyncWith(conn, []Adapter{nativeAgeAliasReader(tool, alias, true)}, nil); err != nil {
			t.Fatal(err)
		}
		if err := SyncWith(conn, []Adapter{nativeAgeAliasReader(tool, outer, false)}, nil); err != nil {
			t.Fatal(err)
		}
		hits := nativeAgeSearch(t, conn, "fixture", tool)
		if len(hits) != 4 {
			t.Fatalf("%s: %d hits", tool, len(hits))
		}
		for _, hit := range hits {
			if hit.Row.Archived {
				t.Fatalf("%s: outer sync must not archive a nested store: %q", tool, hit.Row.Path)
			}
		}
	}
}

func TestExistingDuplicateAliasOwnerDoesNotChangeWhenFilesRowsAreReplaced(t *testing.T) {
	directory := t.TempDir()
	home := filepath.Join(directory, "home")
	nativeAgeFixtures(t, home, "grok-build")
	alias := filepath.Join(directory, "alias")
	if err := core.InstallDirectoryLink(home, alias); err != nil {
		t.Fatal(err)
	}
	canonical := kgCanonical(t, filepath.Join(home, "sessions/%2Fwork/recent"))
	lexical := filepath.Join(alias, "sessions/%2Fwork/recent")
	keys := kgSortPaths([]string{canonical, lexical})
	adapter := nativeAgeAliasReader("grok-build", alias, false)
	conn := nativeAgeMemory(t)
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// Insertion order deliberately differs from stable path ordering.
	for i := len(keys) - 1; i >= 0; i-- {
		session, err := adapter.ParseKey(keys[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := indexOne(tx, session, keys[i], 0, 0, ToolOutputModeSummary, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	owner := ShortID(keys[0])
	if _, err := conn.Exec("INSERT INTO notes VALUES(?1, 'owner-note', 'now')", owner); err != nil {
		t.Fatal(err)
	}
	for round, configured := range []bool{true, false, true} {
		kgAppend(t, filepath.Join(keys[0], "chat_history.jsonl"),
			"\n"+kgJSON(t, nativeAgeMap{"type": "assistant", "content": fmt.Sprintf("stable alias owner round%d", round)})+"\n")
		if err := SyncWith(conn, []Adapter{nativeAgeAliasReader("grok-build", alias, configured)}, nil); err != nil {
			t.Fatal(err)
		}
		hits := nativeAgeSearch(t, conn, fmt.Sprintf("round%d", round), "grok-build")
		if len(hits) != 1 {
			t.Fatalf("round %d: %d hits", round, len(hits))
		}
		if hits[0].Row.SessionID != owner {
			t.Fatalf("round %d: owner %q, want %q", round, hits[0].Row.SessionID, owner)
		}
		if note := nativeAgeNote(t, conn, owner); note == nil || *note != "owner-note" {
			t.Fatalf("round %d: note %v", round, note)
		}
	}
}

// nativeAgeUnlockedStore is the test's `UnlockedStore`: an adapter that proves
// the indexer holds no writer lock while it lists or parses a store, by taking
// the write lock of the same database from another connection.
type nativeAgeUnlockedStore struct {
	AdapterDefaults
	inner    Adapter
	database string
	failures *nativeAgeFailures
}

type nativeAgeFailures struct {
	mu       sync.Mutex
	messages []string
}

func (f *nativeAgeFailures) add(message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages = append(f.messages, message)
}

func (u *nativeAgeUnlockedStore) probe(what string) {
	probe, err := store.OpenConnection(u.database)
	if err != nil {
		u.failures.add(err.Error())
		return
	}
	defer probe.Close()
	if _, err := probe.Exec("PRAGMA busy_timeout = 10000"); err != nil {
		u.failures.add(err.Error())
		return
	}
	if _, err := probe.Exec("BEGIN IMMEDIATE"); err != nil {
		u.failures.add(what + " must not hold a writer lock: " + err.Error())
		return
	}
	if _, err := probe.Exec("COMMIT"); err != nil {
		u.failures.add(err.Error())
	}
}

func (u *nativeAgeUnlockedStore) Name() string                        { return u.inner.Name() }
func (u *nativeAgeUnlockedStore) Root() (string, bool)                { return u.inner.Root() }
func (u *nativeAgeUnlockedStore) Discover() Discovered                { return u.inner.Discover() }
func (u *nativeAgeUnlockedStore) Parse(path string) (*Session, error) { return u.inner.Parse(path) }
func (u *nativeAgeUnlockedStore) ParseKey(key string) (*Session, error) {
	u.probe("parsing")
	return u.inner.ParseKey(key)
}
func (u *nativeAgeUnlockedStore) ModifiedAt(key string) (time.Time, bool) {
	return u.inner.ModifiedAt(key)
}
func (u *nativeAgeUnlockedStore) ReconcileScope() (string, bool) { return u.inner.ReconcileScope() }
func (u *nativeAgeUnlockedStore) PathKeyDepth() (int, bool)      { return u.inner.PathKeyDepth() }
func (u *nativeAgeUnlockedStore) Store() *Store {
	u.probe("inventory")
	return u.inner.Store()
}

func TestConcurrentAliasWritersChooseOneIdentityWithoutLockingFilesystemReads(t *testing.T) {
	for _, tool := range []string{"grok-build", "muse"} {
		directory := t.TempDir()
		home := filepath.Join(directory, "home")
		nativeAgeFixtures(t, home, tool)
		alias := filepath.Join(directory, "alias")
		if err := core.InstallDirectoryLink(home, alias); err != nil {
			t.Fatal(err)
		}
		database := filepath.Join(directory, "index.db")
		setup, err := store.OpenConnection(database)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := setup.Exec("PRAGMA journal_mode=WAL"); err != nil {
			t.Fatal(err)
		}
		if err := createCacheSchema(setup); err != nil {
			t.Fatal(err)
		}
		setup.Close()
		failures := &nativeAgeFailures{}
		ready := make(chan struct{})
		var group sync.WaitGroup
		for _, configured := range []bool{false, true} {
			group.Add(1)
			go func() {
				defer group.Done()
				conn, err := store.OpenConnection(database)
				if err != nil {
					failures.add(err.Error())
					return
				}
				defer conn.Close()
				if _, err := conn.Exec("PRAGMA busy_timeout = 10000"); err != nil {
					failures.add(err.Error())
					return
				}
				reader := &nativeAgeUnlockedStore{
					inner:    nativeAgeAliasReader(tool, alias, configured),
					database: database,
					failures: failures,
				}
				<-ready
				if err := SyncWith(conn, []Adapter{reader}, nil); err != nil {
					failures.add(err.Error())
				}
			}()
		}
		close(ready)
		group.Wait()
		if len(failures.messages) != 0 {
			t.Fatalf("%s: %q", tool, failures.messages)
		}
		conn, err := store.OpenConnection(database)
		if err != nil {
			t.Fatal(err)
		}
		hits := nativeAgeSearch(t, conn, "fixture", tool)
		conn.Close()
		if len(hits) != 2 {
			t.Fatalf("%s: concurrent policies must share one row per session: %d hits", tool, len(hits))
		}
		for _, hit := range hits {
			if hit.Row.Archived {
				t.Fatalf("%s: %q is archived", tool, hit.Row.Path)
			}
		}
	}
}

func TestStaleAliasInventoryPreservesConcurrentInsertsAndUpdates(t *testing.T) {
	directory := t.TempDir()
	home := filepath.Join(directory, "home")
	nativeAgeFixtures(t, home, "grok-build")
	alias := filepath.Join(directory, "alias")
	if err := core.InstallDirectoryLink(home, alias); err != nil {
		t.Fatal(err)
	}
	conn := nativeAgeMemory(t)
	if err := SyncWith(conn, []Adapter{nativeAgeAliasReader("grok-build", alias, true)}, nil); err != nil {
		t.Fatal(err)
	}
	reader := nativeAgeAliasReader("grok-build", alias, true)
	// Two old inventories: one missed 'old', another already parsed it.
	deletion, err := newPathKeys(conn, reader)
	if err != nil || deletion == nil {
		t.Fatalf("path keys: %v, %v", deletion, err)
	}
	parsing, err := newPathKeys(conn, reader)
	if err != nil || parsing == nil {
		t.Fatalf("path keys: %v, %v", parsing, err)
	}
	keyEnding := func(suffix string) string {
		for _, key := range reader.Store().Keys {
			if strings.HasSuffix(key.Key, suffix) {
				return key.Key
			}
		}
		t.Fatalf("no key ending in %q", suffix)
		return ""
	}
	// A key is a directory on this machine, spelled with its separator.
	old := keyEnding(string(filepath.Separator) + "old")
	recent := keyEnding(string(filepath.Separator) + "recent")
	deletion.observe(recent)
	parsing.observe(old)
	source := filepath.Join(home, "sessions/%2Fwork/old/chat_history.jsonl")
	kgAppend(t, source, kgJSON(t, nativeAgeMap{"type": "assistant", "content": "concurrent fresh update"})+"\n")
	fresh := filepath.Join(home, "sessions/%2Fwork/new/chat_history.jsonl")
	kgMkdirAll(t, filepath.Dir(fresh))
	body, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fresh, body, 0o644); err != nil {
		t.Fatal(err)
	}
	// The other spelling publishes an update and a new row after the snapshots.
	if err := SyncWith(conn, []Adapter{nativeAgeAliasReader("grok-build", alias, false)}, nil); err != nil {
		t.Fatal(err)
	}
	tx, err := conn.BeginWith(store.TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	current, found, err := parsing.claim(tx, old)
	if err != nil || !found {
		t.Fatalf("claim: %v, %v, %v", current, found, err)
	}
	if parsing.unchangedSinceSnapshot(old, current) {
		t.Fatal("a stale parse must not overwrite the competing writer's content")
	}
	archived, err := deletion.reconcile(tx, true)
	if err != nil {
		t.Fatal(err)
	}
	if archived != 0 {
		t.Fatalf("an older inventory must not archive concurrent inserts or updates: %d", archived)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	hits := nativeAgeSearch(t, conn, "fixture", "grok-build")
	if len(hits) != 3 {
		t.Fatalf("%d hits", len(hits))
	}
	for _, hit := range hits {
		if hit.Row.Archived {
			t.Fatalf("%q is archived", hit.Row.Path)
		}
	}
	if got := len(nativeAgeSearch(t, conn, "concurrent fresh update", "grok-build")); got != 2 {
		t.Fatalf("%d hits for the fresh update", got)
	}
}

type countingSharedAdapter struct {
	Adapter
	parsed []string
}

func (a *countingSharedAdapter) ParseKey(key string) (*Session, error) {
	a.parsed = append(a.parsed, key)
	return a.Adapter.ParseKey(key)
}

func TestSharedAliasSyncUsesStoredWitnessAndRepairsMissing(t *testing.T) {
	for _, tool := range []string{"grok-build", "muse"} {
		t.Run(tool, func(t *testing.T) {
			directory := t.TempDir()
			home := filepath.Join(directory, "home")
			nativeAgeFixtures(t, home, tool)
			alias := filepath.Join(directory, "alias")
			if err := core.InstallDirectoryLink(home, alias); err != nil {
				t.Fatal(err)
			}
			conn := nativeAgeMemory(t)
			if err := SyncWith(conn, []Adapter{nativeAgeAliasReader(tool, home, true)}, nil); err != nil {
				t.Fatal(err)
			}
			reader := &countingSharedAdapter{Adapter: nativeAgeAliasReader(tool, alias, true)}
			for range 2 {
				if err := SyncWith(conn, []Adapter{reader}, nil); err != nil {
					t.Fatal(err)
				}
				if len(reader.parsed) != 0 {
					t.Fatalf("unchanged alias parsed: %v", reader.parsed)
				}
			}
			var storedPath, id string
			if err := conn.QueryRow("SELECT path,session_id FROM files WHERE path LIKE '%recent%' LIMIT 1").Scan(&storedPath, &id); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Exec("DELETE FROM mj_tool_actions_sessions WHERE session_id=?1", id); err != nil {
				t.Fatal(err)
			}
			if err := SyncWith(conn, []Adapter{reader}, nil); err != nil {
				t.Fatal(err)
			}
			if len(reader.parsed) != 1 || !strings.HasPrefix(reader.parsed[0], alias+string(filepath.Separator)) {
				t.Fatalf("repair parse keys: %v", reader.parsed)
			}
			current, err := liveMjToolActionsWitnessCurrent(conn, storedPath)
			if err != nil || !current {
				t.Fatalf("stored witness current=%v, err=%v", current, err)
			}
			reader.parsed = nil
			if err := SyncWith(conn, []Adapter{reader}, nil); err != nil {
				t.Fatal(err)
			}
			if len(reader.parsed) != 0 {
				t.Fatalf("repaired alias parsed again: %v", reader.parsed)
			}
			if _, err := conn.Exec("UPDATE files SET archived_at='now' WHERE path=?1", storedPath); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Exec("UPDATE mj_tool_actions_sessions SET archived=1 WHERE session_id=?1", id); err != nil {
				t.Fatal(err)
			}
			if err := SyncWith(conn, []Adapter{reader}, nil); err != nil {
				t.Fatal(err)
			}
			if len(reader.parsed) != 0 {
				t.Fatalf("unchanged archive parsed: %v", reader.parsed)
			}
			current, err = liveMjToolActionsWitnessCurrent(conn, storedPath)
			if err != nil || !current {
				t.Fatalf("restored witness current=%v, err=%v", current, err)
			}
			if _, err := conn.Exec("UPDATE files SET archived_at='now' WHERE path=?1", storedPath); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Exec("DELETE FROM mj_tool_actions_sessions WHERE session_id=?1", id); err != nil {
				t.Fatal(err)
			}
			if err := SyncWith(conn, []Adapter{reader}, nil); err != nil {
				t.Fatal(err)
			}
			if len(reader.parsed) != 1 {
				t.Fatalf("missing archived witness parse: %v", reader.parsed)
			}
			current, err = liveMjToolActionsWitnessCurrent(conn, storedPath)
			if err != nil || !current {
				t.Fatalf("repaired archive witness current=%v, err=%v", current, err)
			}
		})
	}
}
