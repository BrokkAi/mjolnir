// Port of the tests of mj-sessionwiki/src/sessionwiki/top_level.rs.
//
// Tests that run SessionWiki's real adapters or index start with
// `defer SkipWhileBrokkSessionwikiUnported(t)`: they skip while a function of
// package brokksessionwiki still panics as unported, and run in full
// afterwards.

package sessionwiki

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type testRevisionAdapter struct {
	brokksessionwiki.AdapterDefaults
	tool                     string
	files                    []string
	shared                   []brokksessionwiki.StoreKey
	discoveries, inventories int
}

func (a *testRevisionAdapter) Name() string         { return a.tool }
func (a *testRevisionAdapter) Root() (string, bool) { return "", false }
func (a *testRevisionAdapter) Discover() brokksessionwiki.Discovered {
	a.discoveries++
	return brokksessionwiki.Discovered{Files: a.files}
}
func (a *testRevisionAdapter) Parse(string) (*brokksessionwiki.Session, error) { return nil, nil }
func (a *testRevisionAdapter) Store() *brokksessionwiki.Store {
	a.inventories++
	if a.shared == nil {
		return nil
	}
	return &brokksessionwiki.Store{Keys: a.shared}
}

func captureTestRevisions(adapters []brokksessionwiki.Adapter) []*brokksessionwiki.SourceCatalog {
	catalogs := make([]*brokksessionwiki.SourceCatalog, 0, len(adapters))
	for _, adapter := range adapters {
		catalog := brokksessionwiki.CaptureSources(adapter)
		if catalog.Store() == nil {
			catalog.Discover()
		}
		catalogs = append(catalogs, catalog)
	}
	return catalogs
}

func topLevelTestWrite(t testing.TB, path string, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// topLevelTestUnder is `relative` under `root` with this platform's
// separators, the spelling discovery produces and the index stores as text.
func topLevelTestUnder(root string, relative string) string {
	path := root
	for _, part := range strings.Split(relative, "/") {
		path = filepath.Join(path, part)
	}
	return path
}

// topLevelTestJSON is serde_json's `json!(..).to_string()`: object keys come
// out sorted.
func topLevelTestJSON(t testing.TB, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func topLevelTestSortedSet(set map[string]struct{}) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func topLevelTestDiscovered(adapters []brokksessionwiki.Adapter) []string {
	var files []string
	for _, adapter := range adapters {
		files = append(files, adapter.Discover().Files...)
	}
	slices.Sort(files)
	return files
}

// Hard-won: 92ae7603: Mjolnir read compressed Codex rollout headers as plain text.
func TestCompressedCodexRolloutsIndexParentsAndExcludeChildren(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	home := t.TempDir()
	parentID := "019a0000-0000-7000-8000-000000000001"
	childID := "019a0000-0000-7000-8000-000000000002"
	parent := filepath.Join(home, "sessions", fmt.Sprintf("rollout-%s.jsonl.zst", parentID))
	child := filepath.Join(home, "archived_sessions", fmt.Sprintf("rollout-%s.jsonl.zst", childID))
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		path   string
		id     string
		source any
	}{
		{parent, parentID, "cli"},
		{child, childID, map[string]any{"subagent": map[string]any{"parent_thread_id": parentID}}},
	} {
		if err := os.MkdirAll(filepath.Dir(entry.path), 0o755); err != nil {
			t.Fatal(err)
		}
		text := fmt.Sprintf("%s\n%s\n",
			topLevelTestJSON(t, map[string]any{"type": "session_meta", "payload": map[string]any{"id": entry.id, "source": entry.source}}),
			topLevelTestJSON(t, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": "compressed quokka"}}),
		)
		if err := os.WriteFile(entry.path, encoder.EncodeAll([]byte(text), nil), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cache := mjimport.NewNativeScanCache()
	adapters, excluded := topLevelPrepare(
		[]brokksessionwiki.Adapter{brokksessionwiki.CodexInHome(home), brokksessionwiki.CodexArchivedIn(home)},
		cache,
	)
	for _, adapter := range adapters {
		if adapter.Discover().HadError {
			t.Error("discovery reported an error")
		}
	}
	if got, want := topLevelTestSortedSet(excluded), []string{child}; !slices.Equal(got, want) {
		t.Fatalf("excluded = %q, want %q", got, want)
	}
	if err := brokksessionwiki.SyncWith(connection, adapters, nil); err != nil {
		t.Fatalf("sync: %v", err)
	}
	ownership := &topLevelSnapshot{}
	if _, err := topLevelPrune(connection, excluded, ownership); err != nil {
		t.Fatalf("prune: %v", err)
	}
	rows, err := queryRowsFrom(t.Context(), connection, "", 10, sessionMembership(nil), false, false, newQueryVisibility(ownership, cache))
	if err != nil {
		t.Fatalf("query rows: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	if rows[0].NativeID == nil || *rows[0].NativeID != parentID {
		t.Errorf("native id = %v, want %q", rows[0].NativeID, parentID)
	}
}

// Hard-won: 92ae7603: the native filter dropped the history adapter's store methods.
func TestCodexHistorySurvivesPreparationAndPrunesNativeAndOwnedChildren(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	home := t.TempDir()
	historyPath := filepath.Join(home, "thread_history_1.sqlite")
	history, err := store.OpenConnection(historyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	if _, err := history.Exec(`CREATE TABLE thread_items(thread_id TEXT NOT NULL, turn_id TEXT NOT NULL,
            item_id TEXT NOT NULL, rollout_ordinal INTEGER NOT NULL,
            created_at_ms INTEGER NOT NULL, item_json TEXT NOT NULL,
            item_type TEXT NOT NULL DEFAULT '', updated_at_ordinal INTEGER NOT NULL DEFAULT 0,
            started_at_ms INTEGER, completed_at_ms INTEGER,
            PRIMARY KEY (thread_id, turn_id, item_id));`); err != nil {
		t.Fatal(err)
	}
	registry, err := store.OpenConnection(filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if _, err := registry.Exec(`CREATE TABLE threads(id TEXT PRIMARY KEY, rollout_path TEXT NOT NULL,
            cwd TEXT NOT NULL, title TEXT NOT NULL, source TEXT NOT NULL,
            thread_source TEXT, history_mode TEXT NOT NULL DEFAULT 'paginated');`); err != nil {
		t.Fatal(err)
	}
	parent := "019a0000-0000-7000-8000-000000000001"
	nativeChild := "019a0000-0000-7000-8000-000000000002"
	ownedChild := "019a0000-0000-7000-8000-000000000003"
	for _, entry := range [][2]string{{parent, "cli"}, {nativeChild, "subagent"}, {ownedChild, "cli"}} {
		id, source := entry[0], entry[1]
		if _, err := registry.Exec(`INSERT INTO threads(id, rollout_path, cwd, title, source, thread_source)
                VALUES (?1, '', '/repo', 'registry title', 'cli', ?2)`, id, source); err != nil {
			t.Fatal(err)
		}
		item := topLevelTestJSON(t, map[string]any{
			"type": "userMessage", "id": "u",
			"content": []any{map[string]any{"type": "text", "text": "history quokka"}},
		})
		if _, err := history.Exec(`INSERT INTO thread_items(thread_id, turn_id, item_id, rollout_ordinal, created_at_ms, item_json)
                VALUES (?1, 't1', 'i1', 0, 1790000000000, ?2)`, id, item); err != nil {
			t.Fatal(err)
		}
	}
	ownership := &topLevelSnapshot{childNativeIDs: map[store.NativeConversationKey]struct{}{{Harness: core.HarnessKindCodex, NativeSessionID: ownedChild}: {}}}
	cache := mjimport.NewNativeScanCache()
	for pass := range 2 {
		adapters, excluded := topLevelPrepare(
			[]brokksessionwiki.Adapter{brokksessionwiki.CodexHistoryInHome(home)},
			cache,
		)
		if files := adapters[0].Discover().Files; len(files) != 0 {
			t.Errorf("pass %d: discovered %q, want none", pass, files)
		}
		if err := brokksessionwiki.SyncWith(connection, adapters, nil); err != nil {
			t.Fatalf("pass %d: sync: %v", pass, err)
		}
		pruned, err := topLevelPrune(connection, excluded, ownership)
		if err != nil {
			t.Fatalf("pass %d: prune: %v", pass, err)
		}
		if pruned != 2 {
			t.Errorf("pass %d: pruned %d sessions, want 2", pass, pruned)
		}
		rows, err := queryRowsFrom(t.Context(), connection, "", 10, sessionMembership(nil), false, false, newQueryVisibility(ownership, cache))
		if err != nil {
			t.Fatalf("pass %d: query rows: %v", pass, err)
		}
		if len(rows) != 1 {
			t.Fatalf("pass %d: rows = %d, want 1", pass, len(rows))
		}
		if rows[0].NativeID == nil || *rows[0].NativeID != parent {
			t.Errorf("pass %d: native id = %v, want %q", pass, rows[0].NativeID, parent)
		}
		if rows[0].Archived {
			t.Errorf("pass %d: the row is archived", pass)
		}
		var path string
		if err := connection.QueryRow("SELECT path FROM files").Scan(&path); err != nil {
			t.Fatalf("pass %d: read the indexed path: %v", pass, err)
		}
		if want := fmt.Sprintf("%s\u001f%s", historyPath, parent); path != want {
			t.Errorf("pass %d: path = %q, want %q", pass, path, want)
		}
	}
}

// Hard-won: 92ae7603: a history key or moved rollout made every listing fail.
func TestMissingSourcesUseIndexedKindAndKeepClaudeSubagentPathsHidden(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	home := t.TempDir()
	TagsTestingIndexRow(t, connection, "missing", "codex")
	path := filepath.Join(home, "019a0000-0000-7000-8000-000000000001.jsonl")
	if _, err := connection.Exec("UPDATE files SET path = ?1", path); err != nil {
		t.Fatal(err)
	}
	recent, err := brokksessionwiki.Recent(connection, 1, nil, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) == 0 {
		t.Fatal("the cached row is not listed")
	}
	row := recent[0]
	ownership := &topLevelSnapshot{}
	cache := mjimport.NewNativeScanCache()
	child, err := isChild(&row, ownership, cache)
	if err != nil {
		t.Fatal(err)
	}
	if child {
		t.Error("a row whose source is missing is a child")
	}
	row.Kind = "sub"
	child, err = isChild(&row, ownership, cache)
	if err != nil {
		t.Fatal(err)
	}
	if !child {
		t.Error("a sub row is not a child")
	}
	row.Kind = "main"
	row.Tool = "claude-code"
	row.Path = filepath.Join(home, "subagents", "missing.jsonl")
	child, err = isChild(&row, ownership, cache)
	if err != nil {
		t.Fatal(err)
	}
	if !child {
		t.Error("a Claude path under subagents is not a child")
	}
}

func TestNativeDiscoveryIndexesParentsAndNeverHandsChildrenToTheParser(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	home := t.TempDir()
	codex := filepath.Join(home, "codex")
	claude := filepath.Join(home, "claude")
	parent := topLevelTestUnder(codex, "sessions/rollout-parent.jsonl")
	legacy := topLevelTestUnder(codex, "sessions/rollout-legacy.jsonl")
	execParent := topLevelTestUnder(codex, "sessions/rollout-exec.jsonl")
	child := topLevelTestUnder(codex, "sessions/rollout-child.jsonl")
	nativeParent := topLevelTestUnder(claude, "projects/project/parent.jsonl")
	sdkParent := topLevelTestUnder(claude, "projects/project/sdk-parent.jsonl")
	sidechain := topLevelTestUnder(claude, "projects/project/sidechain.jsonl")
	nested := topLevelTestUnder(claude, "projects/project/parent/subagents/agent-child.jsonl")
	message := "\n{\"type\":\"event_msg\",\"payload\":{\"type\":\"user_message\",\"message\":\"quokka transcript\"}}\n"
	topLevelTestWrite(t, parent, `{"type":"session_meta","payload":{"id":"parent","source":"cli"}}`+message)
	topLevelTestWrite(t, legacy, `{"type":"session_meta","payload":{"id":"legacy"}}`+message)
	topLevelTestWrite(t, child, `{"type":"session_meta","payload":{"id":"child","source":{"subagent":{"parent_thread_id":"parent"}}}}`+message)
	topLevelTestWrite(t, execParent, `{"type":"session_meta","payload":{"id":"exec-parent","source":"exec"}}`+message)
	claudeMessage := "{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"quokka transcript\"}}\n"
	topLevelTestWrite(t, nativeParent, claudeMessage)
	topLevelTestWrite(t, sdkParent, "{\"entrypoint\":\"sdk\"}\n"+claudeMessage)
	topLevelTestWrite(t, sidechain, "{\"isSidechain\":true}\n"+claudeMessage)
	topLevelTestWrite(t, nested, claudeMessage)
	cache := mjimport.NewNativeScanCache()
	adapters, excluded := topLevelPrepare(
		[]brokksessionwiki.Adapter{brokksessionwiki.CodexInHome(codex), brokksessionwiki.ClaudeCodeInHome(claude)},
		cache,
	)
	discovered := topLevelTestDiscovered(adapters)
	wantDiscovered := []string{parent, legacy, execParent, nativeParent, sdkParent}
	slices.Sort(wantDiscovered)
	if !slices.Equal(discovered, wantDiscovered) {
		t.Errorf("discovered = %q, want %q", discovered, wantDiscovered)
	}
	wantExcluded := []string{child, sidechain, nested}
	slices.Sort(wantExcluded)
	if got := topLevelTestSortedSet(excluded); !slices.Equal(got, wantExcluded) {
		t.Errorf("excluded = %q, want %q", got, wantExcluded)
	}
	if err := brokksessionwiki.SyncWith(connection, adapters, nil); err != nil {
		t.Fatalf("sync: %v", err)
	}
	pruned, err := topLevelPrune(connection, excluded, &topLevelSnapshot{})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if pruned != 0 {
		t.Errorf("pruned %d sessions, want 0", pruned)
	}
	rows, err := connection.Query("SELECT path FROM files")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var indexed []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			t.Fatal(err)
		}
		indexed = append(indexed, path)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(indexed)
	if !slices.Equal(indexed, discovered) {
		t.Errorf("indexed = %q, want %q", indexed, discovered)
	}
	for _, path := range []string{parent, nativeParent} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("the parent %s is gone: %v", path, err)
		}
	}
}

func TestUnreadableNativeMetadataIsNotEvidenceToDeleteASession(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	home := t.TempDir()
	path := filepath.Join(home, "sessions/rollout-broken.jsonl")
	topLevelTestWrite(t, path, "this is not JSON\n")
	adapters, excluded := topLevelPrepare(
		[]brokksessionwiki.Adapter{brokksessionwiki.CodexInHome(home)},
		mjimport.NewNativeScanCache(),
	)
	if len(excluded) != 0 {
		t.Errorf("excluded = %q, want none", topLevelTestSortedSet(excluded))
	}
	discovery := adapters[0].Discover()
	if !discovery.HadError {
		t.Error("the discovery reports no error")
	}
	if len(discovery.Files) != 0 {
		t.Errorf("discovered %q, want none", discovery.Files)
	}
}

func TestPruningRemovesLiveArchivedAndMisclassifiedChildrenIncludingCuration(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := connection.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	for _, id := range []string{"parent", "child", "owned-child", "native-child", "archive-child"} {
		TagsTestingIndexRow(t, connection, id, mjolnirTool)
		inserted, err := connection.Exec("INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', 'quokka')", id)
		if err != nil {
			t.Fatal(err)
		}
		rowID, err := inserted.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		exec("INSERT INTO msgs(rowid, text) VALUES (?1, 'quokka')", rowID)
		exec("INSERT INTO tags VALUES (?1, 'curated')", id)
		exec("INSERT INTO notes VALUES (?1, 'note', 'now')", id)
		exec("INSERT INTO summaries VALUES (?1, 'summary', 'now')", id)
	}
	exec("UPDATE files SET kind = 'sub' WHERE session_id = 'child'")
	// An archive can survive without its cache row, and must not rehydrate.
	exec("INSERT INTO archive(session_id, path, mtime, size, tool, kind, transcript, touched, archived_at) VALUES ('archive-child', '/archive/child', 0, 0, 'codex', 'sub', '[]', '[]', 'now')")
	exec("DELETE FROM files WHERE session_id = 'archive-child'")
	excluded := map[string]struct{}{"/checkpoints/native-child": {}}
	ownership := &topLevelSnapshot{childSessionIDs: map[string]struct{}{"owned-child": {}}}
	for _, want := range []int{4, 0} {
		pruned, err := topLevelPrune(connection, excluded, ownership)
		if err != nil {
			t.Fatalf("prune: %v", err)
		}
		if pruned != want {
			t.Errorf("pruned %d sessions, want %d", pruned, want)
		}
	}
	for _, table := range []string{"files", "messages", "tags", "notes", "summaries"} {
		rows, err := connection.Query(fmt.Sprintf("SELECT session_id FROM %s", table))
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		if !slices.Equal(ids, []string{"parent"}) {
			t.Errorf("%s: ids = %q, want [parent]", table, ids)
		}
	}
	var archived int64
	if err := connection.QueryRow("SELECT count(*) FROM archive").Scan(&archived); err != nil {
		t.Fatal(err)
	}
	if archived != 0 {
		t.Errorf("archive holds %d rows, want 0", archived)
	}
	hits, err := brokksessionwiki.SearchWithRoles(connection, "quokka", 10, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Errorf("search found %d sessions, want 1", len(hits))
	}
	exec("INSERT INTO msgs(msgs, rank) VALUES ('integrity-check', 1)")
}

func TestTabChildMemoUsesIndexChangeToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "019a0000-0000-7000-8000-000000000002.jsonl")
	row := brokksessionwiki.SessionRow{SessionID: path, Path: path, Tool: "codex", Kind: "main"}
	visibility := func() *queryVisibility { return newQueryVisibility(&topLevelSnapshot{}, mjimport.NewNativeScanCache()) }
	if tabChild(visibility(), &row, 1, 10) {
		t.Fatal("missing source classified as child")
	}
	topLevelTestWrite(t, path, `{"type":"session_meta","payload":{"id":"019a0000-0000-7000-8000-000000000002","source":{"subagent":{"parent_thread_id":"parent"}}}}`+"\n")
	if !tabChild(visibility(), &row, 1, 10) {
		t.Fatal("missing source was remembered after the child appeared")
	}
	topLevelTestWrite(t, path, `{"type":"session_meta","payload":{"id":"019a0000-0000-7000-8000-000000000002"}}`+"\n")
	if !tabChild(visibility(), &row, 1, 10) {
		t.Fatal("warm lookup reread the changed source")
	}
	// The index records whole seconds and compares size, so a rewrite
	// within the same second shows only as a new size.
	if tabChild(visibility(), &row, 1, 20) {
		t.Fatal("new index size under the same mtime did not reclassify the source")
	}

	// A source that cannot be read is skipped, but not remembered: once it
	// reads again the next search classifies it under the same index token.
	unreadable := filepath.Join(t.TempDir(), "019a0000-0000-7000-8000-000000000003.jsonl")
	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}
	failing := brokksessionwiki.SessionRow{SessionID: unreadable, Path: unreadable, Tool: "codex", Kind: "main"}
	if !tabChild(visibility(), &failing, 1, 10) {
		t.Fatal("unreadable source was admitted")
	}
	if err := os.Remove(unreadable); err != nil {
		t.Fatal(err)
	}
	topLevelTestWrite(t, unreadable, `{"type":"session_meta","payload":{"id":"019a0000-0000-7000-8000-000000000003"}}`+"\n")
	if tabChild(visibility(), &failing, 1, 10) {
		t.Fatal("a source that reads again stayed skipped under the same index token")
	}

	retainedPath := filepath.Join(t.TempDir(), "019a0000-0000-7000-8000-000000000004.jsonl")
	retained := brokksessionwiki.SessionRow{SessionID: retainedPath, Path: retainedPath, Tool: "codex", Kind: "main", Archived: true}
	if tabChild(visibility(), &retained, 7, 20) {
		t.Fatal("archived missing source classified as child")
	}
	tabChildMemo.Lock()
	decision, found := tabChildMemo.entries[tabChildKey{retained.SessionID, retained.Path}]
	tabChildMemo.Unlock()
	if !found || !decision.archived || decision.mtime != 7 || decision.size != 20 {
		t.Fatalf("archived missing source was not memoised: %+v, found=%v", decision, found)
	}
	topLevelTestWrite(t, retainedPath, `{"type":"session_meta","payload":{"id":"019a0000-0000-7000-8000-000000000004","source":{"subagent":{"parent_thread_id":"parent"}}}}`+"\n")
	if tabChild(visibility(), &retained, 7, 20) {
		t.Fatal("archived source was reread instead of using retained metadata")
	}
	retained.Archived = false
	if !tabChild(visibility(), &retained, 7, 20) {
		t.Fatal("restored live source reused the archived decision")
	}
}

func TestTopLevelPruneUsesStoredNativeID(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	TagsTestingIndexRow(t, connection, "header-child", "codex")
	if _, err := connection.Exec(`UPDATE files SET path='/tmp/11111111-1111-4111-8111-111111111111.jsonl', native_id='22222222-2222-4222-8222-222222222222' WHERE session_id='header-child'`); err != nil {
		t.Fatal(err)
	}
	ownership := topLevelSnapshot{childNativeIDs: map[store.NativeConversationKey]struct{}{{Harness: core.HarnessKindCodex, NativeSessionID: "22222222-2222-4222-8222-222222222222"}: {}}}
	count, err := topLevelPrune(connection, nil, &ownership)
	if err != nil || count != 1 {
		t.Fatalf("prune stored native identity: count=%d err=%v", count, err)
	}
	var exists int
	if err := connection.QueryRow(`SELECT COUNT(*) FROM files WHERE session_id='header-child'`).Scan(&exists); err != nil || exists != 0 {
		t.Fatalf("pruned child remains: %d %v", exists, err)
	}
}

func TestIndexerSyncWarmsTabChildMemo(t *testing.T) {
	const child = "MJ_TEST_WIKI_WARM_SYNC"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("sessionwiki", "TestIndexerSyncWarmsTabChildMemo")).
			Env(child, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	path := filepath.Join(t.TempDir(), "019a0000-0000-7000-8000-000000000004.jsonl")
	topLevelTestWrite(t, path, `{"type":"session_meta","payload":{"id":"019a0000-0000-7000-8000-000000000004"}}`+"\n")
	if _, err := connection.Exec(`INSERT INTO files(path, tool, session_id, project, title, mtime, size, msg_count) VALUES (?, 'codex', ?, '', '', 1, 10, 0)`, path, path); err != nil {
		t.Fatal(err)
	}
	retainedPath := filepath.Join(t.TempDir(), "019a0000-0000-7000-8000-000000000005.jsonl")
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if err := warmTabChildren(stopped, connection, mjimport.NewNativeScanCache()); err != nil {
		t.Fatal(err)
	}
	gate := core.UpgradeGate()
	gate.BeginDraining()
	if err := warmTabChildren(context.Background(), connection, mjimport.NewNativeScanCache()); err != nil {
		t.Fatal(err)
	}
	gate.ExpireDrainForTest()
	tabChildMemo.Lock()
	_, remembered := tabChildMemo.entries[tabChildKey{path, path}]
	tabChildMemo.Unlock()
	if remembered {
		t.Fatal("cancelled or draining warm-up classified a source")
	}
	owner := newIndexer()
	started, release, warmed := make(chan struct{}), make(chan struct{}), make(chan struct{}, 2)
	go owner.run()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go owner.runWarm(ctx, func(ctx context.Context) {
		select {
		case <-started:
		default:
			close(started)
			<-release
		}
		owner.postSyncWork(ctx)
		warmed <- struct{}{}
	})
	wiki := WikiIndexer{inner: owner}
	if err := wiki.SyncNow(ctx, true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := wiki.SyncNow(ctx, false); err != nil {
		t.Fatalf("sync while warm-up is blocked: %v", err)
	}
	if _, err := connection.Exec(`INSERT INTO files(path, tool, session_id, project, title, mtime, size, msg_count, archived_at) VALUES (?, 'claude-code', ?, '', '', 2, 11, 0, '2099-01-01')`, retainedPath, retainedPath); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	fixtures := []struct{ tool, path, body, want string }{
		{"dsh", filepath.Join(root, "dsh", "name.json"), `{"id":"Dsh-Real"}`, "Dsh-Real"},
		{"muse", filepath.Join(root, "other", "session.jsonl"), `{"schema_version":1,"stream":{"kind":"session","id":"Muse-Real"},"payload_type":"runtime.session.metadata","payload_schema_version":1,"payload":{"record":{}}}` + "\n", "Muse-Real"},
		{"opencode", filepath.Join(root, "name.json"), `{"id":"ses_real"}`, "ses_real"},
		{"codex", filepath.Join(root, "rollout-019a0000-0000-7000-8000-000000000001.jsonl"), `{"type":"session_meta","payload":{"id":"CODEX-Real"}}` + "\n", "CODEX-Real"},
		{"opencode", filepath.Join(root, "opencode.db") + "\x1fses_db", "", "ses_db"},
	}
	byTool := map[string]*testRevisionAdapter{}
	for _, tool := range []string{"dsh", "muse", "opencode", "codex"} {
		byTool[tool] = &testRevisionAdapter{tool: tool}
	}
	shared := &testRevisionAdapter{tool: "opencode", shared: []brokksessionwiki.StoreKey{}}
	irrelevant := &testRevisionAdapter{tool: "muse", shared: []brokksessionwiki.StoreKey{{Key: "not-indexed", Token: 1}}}
	adapters := []brokksessionwiki.Adapter{byTool["dsh"], byTool["muse"], byTool["opencode"], byTool["codex"], shared, irrelevant}
	for _, f := range fixtures {
		if f.body != "" {
			topLevelTestWrite(t, f.path, f.body)
		}
		var mtime, size int64
		if f.body != "" {
			var err error
			mtime, size, err = brokksessionwiki.FileChangeToken(f.path)
			if err != nil {
				t.Fatal(err)
			}
			byTool[f.tool].files = append(byTool[f.tool].files, f.path)
		} else {
			mtime = 42
			shared.shared = append(shared.shared, brokksessionwiki.StoreKey{Key: f.path, Token: mtime})
		}
		if _, err := connection.Exec(`INSERT INTO files(path, tool, session_id, project, title, mtime, size, msg_count) VALUES (?, ?, ?, '', '', ?, ?, 0)`, f.path, f.tool, f.path, mtime, size); err != nil {
			t.Fatal(err)
		}
	}
	missing := filepath.Join(root, "missing.json")
	if _, err := connection.Exec(`INSERT INTO files(path, tool, session_id, project, title, mtime, size, msg_count) VALUES (?, 'dsh', ?, '', '', 1, 10, 0)`, missing, missing); err != nil {
		t.Fatal(err)
	}
	emptyPath := filepath.Join(root, "rollout-2026-01-01T00-00-00-00000000-0000-4000-8000-000000000001.jsonl")
	topLevelTestWrite(t, emptyPath, "")
	emptyMtime, emptySize, err := brokksessionwiki.FileChangeToken(emptyPath)
	if err != nil || emptySize != 0 {
		t.Fatalf("empty file token: %d %d %v", emptyMtime, emptySize, err)
	}
	if _, err := connection.Exec(`INSERT INTO files(path,tool,session_id,mtime,size) VALUES (?, 'codex', ?, ?, 0)`, emptyPath, emptyPath, emptyMtime); err != nil {
		t.Fatal(err)
	}
	byTool["codex"].files = append(byTool["codex"].files, emptyPath)
	byTool["dsh"].files = append(byTool["dsh"].files, missing)
	owner.mu.Lock()
	owner.nativeTokenAdapters = captureTestRevisions(adapters)
	for _, adapter := range byTool {
		adapter.discoveries = 0
		adapter.inventories = 0
	}
	shared.inventories = 0
	irrelevant.inventories = 0
	owner.mu.Unlock()
	beforeWarm := wiki.State()
	close(release)
	for range 2 {
		select {
		case <-warmed:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	afterWarm, err := wiki.WatchAfter(ctx, beforeWarm.Epoch, beforeWarm.Version, func(time.Duration) {})
	if err != nil || afterWarm.Version <= beforeWarm.Version {
		t.Fatalf("backfill did not publish: %+v %v", afterWarm, err)
	}
	owner.postSyncWork(ctx)
	if got := wiki.State().Version; got != afterWarm.Version {
		t.Fatalf("empty backfill published version %d, want %d", got, afterWarm.Version)
	}
	for tool, adapter := range byTool {
		if adapter.discoveries != 0 || adapter.inventories != 0 {
			t.Fatalf("%s file adapter walked during backfill: discover=%d store=%d", tool, adapter.discoveries, adapter.inventories)
		}
	}
	if shared.inventories != 2 || irrelevant.inventories != 0 {
		t.Fatalf("shared inventories: relevant=%d unrelated=%d", shared.inventories, irrelevant.inventories)
	}
	var emptyID *string
	if err := connection.QueryRow(`SELECT native_id FROM files WHERE path=?`, emptyPath).Scan(&emptyID); err != nil || emptyID == nil || *emptyID != "00000000-0000-4000-8000-000000000001" {
		t.Fatalf("empty file identity: %v %v", emptyID, err)
	}
	for _, f := range fixtures {
		var got *string
		if err := connection.QueryRow(`SELECT native_id FROM files WHERE path = ?`, f.path).Scan(&got); err != nil || got == nil || *got != f.want {
			t.Fatalf("native id for %s = %v, %v; want %s", f.path, got, err, f.want)
		}
	}
	var missingID *string
	if err := connection.QueryRow(`SELECT native_id FROM files WHERE path = ?`, missing).Scan(&missingID); err != nil || missingID != nil {
		t.Fatalf("missing source = %v, %v", missingID, err)
	}
	topLevelTestWrite(t, missing, `{"id":"now-readable"}`)
	missingMtime, missingSize, err := brokksessionwiki.FileChangeToken(missing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec(`UPDATE files SET mtime=?, size=? WHERE path=?`, missingMtime, missingSize, missing); err != nil {
		t.Fatal(err)
	}
	if _, err := backfillNativeIDs(ctx, connection, captureTestRevisions(adapters)); err != nil {
		t.Fatal(err)
	}
	if err := connection.QueryRow(`SELECT native_id FROM files WHERE path = ?`, missing).Scan(&missingID); err != nil || missingID == nil || *missingID != "now-readable" {
		t.Fatalf("retried source = %v, %v", missingID, err)
	}
	// Another writer holds the lock at the first row, then commits during
	// this pass. The first row is deferred; the second must still be filled.
	var candidates []nativeBackfillRow
	for _, name := range []string{"busy-one.json", "busy-two.json"} {
		path := filepath.Join(root, name)
		topLevelTestWrite(t, path, `{"id":"`+name+`"}`)
		if _, err := connection.Exec(`INSERT INTO files(path,tool,session_id,mtime,size) VALUES (?, 'dsh', ?, 1, 1)`, path, path); err != nil {
			t.Fatal(err)
		}
		var rowid int64
		if err := connection.QueryRow(`SELECT rowid FROM files WHERE path = ?`, path).Scan(&rowid); err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, nativeBackfillRow{rowid: rowid, sessionID: path, path: path, tool: "dsh", mtime: 1, size: 1})
	}
	indexPath, ok := brokksessionwiki.ExistingDBPath()
	if !ok {
		t.Fatal("isolated index missing")
	}
	other, err := store.OpenConnectionReadWrite(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	blocker, err := other.BeginWith(store.TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	if _, err := blocker.Exec(`UPDATE files SET title='concurrent' WHERE path=?`, candidates[0].path); err != nil {
		t.Fatal(err)
	}
	visits := 0
	count, err := backfillNativeRows(ctx, connection, candidates, func(ctx context.Context, c *store.Connection, row nativeBackfillRow) (bool, error) {
		visits++
		if visits == 2 {
			if err := blocker.Commit(); err != nil {
				return false, err
			}
		}
		return commitNativeID(ctx, c, row, "busy-id")
	})
	if err != nil || count != 1 {
		t.Fatalf("busy pass: count=%d err=%v", count, err)
	}
	var first, second *string
	if err := connection.QueryRow(`SELECT native_id FROM files WHERE path=?`, candidates[0].path).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if err := connection.QueryRow(`SELECT native_id FROM files WHERE path=?`, candidates[1].path).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if first != nil || second == nil {
		t.Fatalf("busy row %v, later row %v", first, second)
	}
	if worked, err := commitNativeID(ctx, connection, candidates[0], "busy-id"); err != nil || !worked {
		t.Fatalf("deferred retry: worked=%v err=%v", worked, err)
	}
	// A changed source must not acquire a new identity against an old token.
	stale := filepath.Join(root, "stale.json")
	topLevelTestWrite(t, stale, `{"id":"old"}`)
	mt, sz, err := brokksessionwiki.FileChangeToken(stale)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec(`INSERT INTO files(path,tool,session_id,mtime,size) VALUES (?, 'dsh', ?, ?, ?)`, stale, stale, mt, sz); err != nil {
		t.Fatal(err)
	}
	byTool["dsh"].files = append(byTool["dsh"].files, stale)
	count, err = backfillNativeIDsWith(ctx, connection, captureTestRevisions(adapters), func(kind core.HarnessKind, path string) (string, bool, bool) {
		id, ok, definitive := mjimport.NativeSessionIDFromPathDefinitive(kind, path)
		if path == stale {
			topLevelTestWrite(t, path, `{"id":"replacement-longer"}`)
		}
		return id, ok, definitive
	})
	if err != nil || count != 0 {
		t.Fatalf("source replaced during read: count=%d err=%v", count, err)
	}
	var staleID *string
	if err := connection.QueryRow(`SELECT native_id FROM files WHERE path=?`, stale).Scan(&staleID); err != nil || staleID != nil {
		t.Fatalf("stale identity %v: %v", staleID, err)
	}
	if count, err = backfillNativeIDs(ctx, connection, captureTestRevisions(adapters)); err != nil || count != 0 {
		t.Fatalf("changed before pass: count=%d err=%v", count, err)
	}

	// Muse's real shared-store token is millisecond mtime, not file size.
	museRoot := filepath.Join(root, "muse-shared")
	musePath := filepath.Join(museRoot, "2026", "01", "01", "muse-stream", "session.jsonl")
	topLevelTestWrite(t, musePath, `{"schema_version":1,"stream":{"kind":"session","id":"muse-stream"},"payload_type":"runtime.session.metadata","payload_schema_version":1,"payload":{"record":{}}}`+"\n")
	museAdapter := brokksessionwiki.MuseInSessionsRoot(museRoot).KeepConfiguredPaths()
	museStore := museAdapter.Store()
	if len(museStore.Keys) != 1 {
		t.Fatalf("Muse store: %+v", museStore)
	}
	museToken := museStore.Keys[0].Token
	if _, err := connection.Exec(`INSERT INTO files(path,tool,session_id,mtime,size) VALUES (?, 'muse', ?, ?, 0)`, musePath, musePath, museToken); err != nil {
		t.Fatal(err)
	}
	count, err = backfillNativeIDsWith(ctx, connection, captureTestRevisions([]brokksessionwiki.Adapter{museAdapter}), func(kind core.HarnessKind, path string) (string, bool, bool) {
		id, ok, definitive := mjimport.NativeSessionIDFromPathDefinitive(kind, path)
		changed := time.UnixMilli(museToken + 5000)
		if err := os.Chtimes(path, changed, changed); err != nil {
			t.Fatal(err)
		}
		return id, ok, definitive
	})
	if err != nil || count != 0 {
		t.Fatalf("changed Muse token: count=%d err=%v", count, err)
	}
	var museID *string
	if err := connection.QueryRow(`SELECT native_id FROM files WHERE path=?`, musePath).Scan(&museID); err != nil || museID != nil {
		t.Fatalf("changed Muse identity %v: %v", museID, err)
	}
	tabChildMemo.Lock()
	retained, found := tabChildMemo.entries[tabChildKey{retainedPath, retainedPath}]
	tabChildMemo.Unlock()
	if !found || !retained.archived || retained.child {
		t.Fatalf("warm-up did not memoise the missing archived source: %+v, found=%v", retained, found)
	}
	var mtime, size int64
	if err := connection.QueryRow("SELECT mtime, size FROM files WHERE path = ?", path).Scan(&mtime, &size); err != nil {
		t.Fatal(err)
	}
	topLevelTestWrite(t, path, `{"type":"session_meta","payload":{"id":"019a0000-0000-7000-8000-000000000004","source":{"subagent":{"parent_thread_id":"parent"}}}}`+"\n")
	if err := warmTabChildren(ctx, connection, mjimport.NewNativeScanCache()); err != nil {
		t.Fatal(err)
	}
	row := brokksessionwiki.SessionRow{SessionID: path, Path: path, Tool: "codex", Kind: "main"}
	if tabChild(newQueryVisibility(&topLevelSnapshot{}, mjimport.NewNativeScanCache()), &row, mtime, size) {
		t.Fatal("sync did not warm the indexed decision")
	}
}

func TestWarmLoopStopsOnCancellationAndSkipsDrain(t *testing.T) {
	const child = "MJ_TEST_WIKI_WARM_DRAIN"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("sessionwiki", "TestWarmLoopStopsOnCancellationAndSkipsDrain")).
			Env(child, "1").IsolatedStore(t.TempDir()).Run()
		return
	}
	gate := core.UpgradeGate()
	gate.BeginDraining()
	defer gate.ExpireDrainForTest()
	owner := newIndexer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	passed := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		owner.runWarm(ctx, func(context.Context) { passed <- struct{}{} })
		close(done)
	}()
	owner.warmNotify <- struct{}{}
	// A second send waits until the first wake was consumed, without sleeps.
	owner.warmNotify <- struct{}{}
	cancel()
	<-done
	select {
	case <-passed:
		t.Fatal("warm pass ran while draining")
	default:
	}
	gate.ExpireDrainForTest()
	owner = newIndexer()
	ctx, cancel = context.WithCancel(context.Background())
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		owner.runWarm(ctx, func(context.Context) {
			close(started)
			<-release
		})
		close(finished)
	}()
	owner.warmNotify <- struct{}{}
	<-started
	owner.warmNotify <- struct{}{}
	cancel()
	close(release)
	<-finished
	// The inert test indexer never starts a goroutine or waits for cancellation.
	InertWikiIndexer().RunWarm(context.Background())
}
