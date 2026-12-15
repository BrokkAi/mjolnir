// Port of mj-sessionwiki/src/sessionwiki/native_tests.rs: profile
// registration against SessionWiki's real adapters, index and search.
//
// Every test here needs package brokksessionwiki (the adapters and the real
// index), so each starts with `defer SkipWhileBrokkSessionwikiUnported(t)`:
// it skips while a function of that package still panics as unported, and
// runs in full afterwards.

package sessionwiki

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// nativeTestWriteSession is Rust's `write_session`: one native session of
// kind under home, returning the path the index keys it by.
func nativeTestWriteSession(t testing.TB, kind core.HarnessKind, home string, cwd string) string {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	encode := func(value any) string {
		t.Helper()
		encoded, err := jsonvalue.Marshal(value)
		must(err)
		return string(encoded)
	}
	switch kind {
	case core.HarnessKindKimi:
		return mjimport.KimiSession(
			home,
			"session_90c30a64-54f7-4261-90f1-e75b1c14311c",
			cwd,
			"Native title",
			`{"type":"turn.prompt","origin":{"kind":"user"},"input":[{"type":"text","text":"remember native indexing"}]}`+"\n"+
				`{"type":"context.append_loop_event","event":{"type":"content.part","part":{"type":"text","text":"hello back"}}}`+"\n",
		)
	case core.HarnessKindGrok:
		return mjimport.GrokSession(
			home,
			cwd,
			`{"type":"user","content":[{"type":"text","text":"remember native indexing"}],"prompt_index":0}`+"\n"+
				`{"type":"assistant","content":"hello back","model_id":"grok-4.6"}`+"\n",
		)
	case core.HarnessKindMuse:
		root, err := checkpoint.MuseSessionsRoot(home)
		must(err)
		path := filepath.Join(root, "2026", "09", "08", mjimport.MuseID, "session.jsonl")
		must(os.MkdirAll(filepath.Dir(path), 0o777))
		mjimport.WriteMuseSession(path, mjimport.MuseID, cwd)
		return path
	case core.HarnessKindDsh:
		path := filepath.Join(home, "sessions", "90c30a64-54f7-4261-90f1-e75b1c14311c.json")
		must(os.MkdirAll(filepath.Dir(path), 0o777))
		must(os.WriteFile(path, []byte(encode(jsonvalue.Object{
			{Key: "id", Value: "90c30a64-54f7-4261-90f1-e75b1c14311c"},
			{Key: "cwd", Value: cwd},
			{Key: "title", Value: "Native title"},
			{Key: "created_at", Value: "2026-11-10T00:00:00Z"},
			{Key: "updated_at", Value: "2026-11-10T00:01:00Z"},
			{Key: "config", Value: jsonvalue.Object{{Key: "model", Value: "deepseek-chat"}}},
			{Key: "messages", Value: []any{
				jsonvalue.Object{{Key: "role", Value: "user"}, {Key: "content", Value: "remember native indexing"}},
				jsonvalue.Object{{Key: "role", Value: "assistant"}, {Key: "content", Value: "hello back"}},
			}},
		})), 0o666))
		return path
	case core.HarnessKindAntigravity:
		// One component per join: the adapter's key uses the platform
		// separator, so a joined "a/b" would differ from it on Windows.
		path := filepath.Join(home, "antigravity-cli", "brain", "90c30a64-54f7-4261-90f1-e75b1c14311c")
		transcriptPath := filepath.Join(path, ".system_generated", "logs", "transcript_full.jsonl")
		must(os.MkdirAll(filepath.Dir(transcriptPath), 0o777))
		must(os.WriteFile(transcriptPath, []byte(strings.Join([]string{
			encode(jsonvalue.Object{
				{Key: "type", Value: "USER_INPUT"},
				{Key: "step_index", Value: int64(1)},
				{Key: "status", Value: "DONE"},
				{Key: "cwd", Value: cwd},
				{Key: "content", Value: "<USER_REQUEST>remember native indexing</USER_REQUEST>"},
			}),
			encode(jsonvalue.Object{
				{Key: "type", Value: "PLANNER_RESPONSE"},
				{Key: "step_index", Value: int64(2)},
				{Key: "status", Value: "DONE"},
				{Key: "content", Value: "hello back"},
			}),
		}, "\n")), 0o666))
		conversations := filepath.Join(home, "antigravity-cli", "conversations")
		must(os.MkdirAll(conversations, 0o777))
		database, err := store.OpenConnection(filepath.Join(conversations, "90c30a64-54f7-4261-90f1-e75b1c14311c.db"))
		must(err)
		must(database.Close())
		return path
	default:
		t.Fatalf("fixture only covers the extracted native adapters: %s", kind)
		return ""
	}
}

// nativeTestSeedLegacyRow is Rust's `seed_legacy_row`: the former mj
// adapter's key and searchable transcript in the real schema, so an adapter
// switch must update that row rather than duplicate it.
func nativeTestSeedLegacyRow(t testing.TB, connection *store.Connection, path string, tool string) string {
	t.Helper()
	id := brokksessionwiki.ShortID(path)
	TagsTestingIndexRow(t, connection, id, tool)
	if _, err := connection.Exec("UPDATE files SET path = ?1 WHERE session_id = ?2", path, id); err != nil {
		t.Fatalf("move the seeded row: %v", err)
	}
	const text = "remember legacy native history"
	inserted, err := connection.Exec("INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', ?2)", id, text)
	if err != nil {
		t.Fatalf("seed the message: %v", err)
	}
	rowid, err := inserted.LastInsertId()
	if err != nil {
		t.Fatalf("read the message row id: %v", err)
	}
	if _, err := connection.Exec("INSERT INTO msgs(rowid, text) VALUES (?1, ?2)", rowid, text); err != nil {
		t.Fatalf("seed the searchable text: %v", err)
	}
	return id
}

func nativeTestSearch(t testing.TB, connection store.Queryer, tool string) []brokksessionwiki.Hit {
	t.Helper()
	hits, err := brokksessionwiki.SearchWithRoles(connection, "remember", 10, &tool, nil, nil)
	if err != nil {
		t.Fatalf("search the index: %v", err)
	}
	return hits
}

func TestMuseNativeSearchAndImportAgreeOnTheXdgRoot(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	nativeConfig := os.Getenv("XDG_CONFIG_HOME")
	if _, set := os.LookupEnv("XDG_CONFIG_HOME"); !set || !filepath.IsAbs(nativeConfig) {
		home, ok := core.UserHome()
		if !ok {
			t.Fatal("the user home is unavailable")
		}
		nativeConfig = filepath.Join(home, ".config")
	}
	nativeConfig = filepath.Join(nativeConfig, "muse")
	importRoot, err := checkpoint.MuseSessionsRoot(nativeConfig)
	if err != nil {
		t.Fatalf("the import root: %v", err)
	}
	indexRoot, ok := brokksessionwiki.MuseInHome(nativeConfig).KeepConfiguredPaths().Root()
	if !ok {
		t.Fatal("the index has no Muse root")
	}
	canonical := func(path string) string {
		if resolved, err := brokksessionwiki.CanonicalizeAsRecorded(path); err == nil {
			return resolved
		}
		// A root that does not exist yet is compared as a path, whichever
		// separators joined it.
		return filepath.Clean(path)
	}
	if canonical(indexRoot) != canonical(importRoot) {
		t.Errorf("native search and import must agree on Muse's XDG data directory on every OS: %q and %q", indexRoot, importRoot)
	}
}

// Hard-won: 3747d578c: the previous Muse adapter used mixed separators in its Windows root.
func TestMuseSharedImportRootPreservesPreviouslyIndexedKeys(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	home, err := brokksessionwiki.CanonicalizeAsRecorded(t.TempDir())
	if err != nil {
		t.Fatalf("canonicalize the home: %v", err)
	}
	cwd := filepath.Join(home, "workspace")
	if err := os.MkdirAll(cwd, 0o777); err != nil {
		t.Fatal(err)
	}
	nativeTestWriteSession(t, core.HarnessKindMuse, home, cwd)
	previous := brokksessionwiki.MuseInHome(home).KeepConfiguredPaths()
	if err := brokksessionwiki.SyncWith(connection, []brokksessionwiki.Adapter{previous}, nil); err != nil {
		t.Fatalf("sync the previous adapter: %v", err)
	}
	before := nativeTestSearch(t, connection, "muse")
	if len(before) != 1 {
		t.Fatalf("hits before = %d, want 1", len(before))
	}

	config := core.DefaultConfig()
	config.Profiles["muse"] = core.NewHarnessProfile(core.HarnessKindMuse, home)
	var adapters []brokksessionwiki.Adapter
	for _, adapter := range nativeAdapters(&config) {
		if adapter.Name() == "muse" {
			adapters = append(adapters, adapter)
		}
	}
	if err := brokksessionwiki.SyncWith(connection, adapters, nil); err != nil {
		t.Fatalf("sync the shared root: %v", err)
	}
	after := nativeTestSearch(t, connection, "muse")
	if len(after) != 1 {
		t.Fatalf("the existing row must not be duplicated: %d hits", len(after))
	}
	if after[0].Row.Path != before[0].Row.Path {
		t.Errorf("path = %q, want %q", after[0].Row.Path, before[0].Row.Path)
	}
	if after[0].Row.SessionID != before[0].Row.SessionID {
		t.Errorf("session id = %q, want %q", after[0].Row.SessionID, before[0].Row.SessionID)
	}
	if after[0].Row.Archived {
		t.Error("the row is archived")
	}
}

// Hard-won: cff4a06e6: canonical Grok/Muse roots changed existing keys beneath symlinked homes.
// Hard-won: 3747d578c: fixture keys and Muse roots must match Windows directory discovery.
func TestNativeProfilesSearchAndReconcileOnlyTheirOwnHome(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	root, err := brokksessionwiki.CanonicalizeAsRecorded(t.TempDir())
	if err != nil {
		t.Fatalf("canonicalize the root: %v", err)
	}
	for _, kind := range []core.HarnessKind{
		core.HarnessKindKimi,
		core.HarnessKindGrok,
		core.HarnessKindMuse,
		core.HarnessKindDsh,
		core.HarnessKindAntigravity,
	} {
		tool := toolName(kind)
		config := core.DefaultConfig()
		var paths []string
		for _, name := range []string{"first", "second", "disabled"} {
			home := filepath.Join(root, tool, name)
			if runtime.GOOS != "windows" && (kind == core.HarnessKindGrok || kind == core.HarnessKindMuse) && name == "first" {
				if err := os.MkdirAll(home, 0o777); err != nil {
					t.Fatal(err)
				}
				linked := filepath.Join(root, tool, "first-link")
				if err := os.Symlink(home, linked); err != nil {
					t.Fatal(err)
				}
				home = linked
			}
			cwd := filepath.Join(home, "workspace")
			if err := os.MkdirAll(cwd, 0o777); err != nil {
				t.Fatal(err)
			}
			path := nativeTestWriteSession(t, kind, home, cwd)
			// Kimi retains canonical directory keys, including Windows'
			// extended prefix. Grok/Muse retain the configured home spelling.
			if kind == core.HarnessKindKimi {
				canonical, err := core.EvalSymlinks(path)
				if err != nil {
					t.Fatal(err)
				}
				path = canonical
			}
			paths = append(paths, path)
			profile := core.NewHarnessProfile(kind, home)
			profile.Enabled = name != "disabled"
			config.Profiles[name] = profile
		}
		config.Profiles["duplicate"] = config.Profiles["first"]
		var adapters []brokksessionwiki.Adapter
		for _, adapter := range nativeAdapters(&config) {
			if adapter.Name() == tool {
				adapters = append(adapters, adapter)
			}
		}
		if len(adapters) != 2 {
			t.Fatalf("only distinct enabled %s homes: %d adapters", tool, len(adapters))
		}
		var legacyID *string
		if kind == core.HarnessKindGrok || kind == core.HarnessKindMuse {
			id := nativeTestSeedLegacyRow(t, connection, paths[0], tool)
			legacyID = &id
		}
		if err := brokksessionwiki.SyncWith(connection, adapters, nil); err != nil {
			t.Fatalf("sync the %s adapters: %v", tool, err)
		}

		hits := nativeTestSearch(t, connection, tool)
		indexed := map[string]struct{}{}
		for _, hit := range hits {
			indexed[hit.Row.Path] = struct{}{}
		}
		expected := map[string]struct{}{paths[0]: {}, paths[1]: {}}
		if !equalStringSets(indexed, expected) {
			t.Errorf("stable path keys for %s: %v, want %v", tool, indexed, expected)
		}
		for _, hit := range hits {
			if hit.Row.Archived {
				t.Errorf("%s: %s is archived", tool, hit.Row.Path)
			}
		}
		if legacyID != nil && !slices.ContainsFunc(hits, func(hit brokksessionwiki.Hit) bool { return hit.Row.SessionID == *legacyID }) {
			t.Errorf("the %s row indexed before the adapter switch keeps its ID", tool)
		}
		for _, hit := range hits {
			path := hit.Row.Path
			if mjimport.NativeSourceImportIssue(kind, path) != nil {
				continue
			}
			// Muse stores its ID above session.jsonl; import must still
			// resolve the indexed path through its harness-specific reader.
			var nativeSessionID string
			switch kind {
			case core.HarnessKindMuse:
				nativeSessionID = filepath.Base(filepath.Dir(path))
			case core.HarnessKindDsh:
				nativeSessionID = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
			default:
				nativeSessionID = filepath.Base(path)
			}
			continuation, err := WikiContinuationOf(hit.Row.SessionID, tool, path, false)
			if err != nil {
				t.Fatalf("continue the %s row: %v", tool, err)
			}
			if want := (WikiContinuationImport{Harness: kind, NativeSessionID: nativeSessionID}); continuation != WikiContinuation(want) {
				t.Errorf("continuation = %#v, want %#v", continuation, want)
			}
			home := config.Profiles["second"].Home
			if path == paths[0] {
				home = config.Profiles["first"].Home
			}
			located, err := mjimport.LocateNativeSession(kind, home, mjimport.ClaudeSessionSelectionNativeSessionID(nativeSessionID))
			if err != nil {
				t.Fatalf("the native import reader must locate the indexed %s session: %v", tool, err)
			}
			locatedPath, err := core.EvalSymlinks(located.SourcePath)
			if err != nil {
				t.Fatal(err)
			}
			indexedPath, err := core.EvalSymlinks(path)
			if err != nil {
				t.Fatal(err)
			}
			if locatedPath != indexedPath {
				t.Errorf("the native import reader and the index disagree on the %s session: %q and %q", tool, locatedPath, indexedPath)
			}
		}

		rows, err := queryRowsFrom(t.Context(), connection, "remember", 100, sessionMembership(nil), false, false,
			newQueryVisibility(&topLevelSnapshot{}, mjimport.NewNativeScanCache()))
		if err != nil {
			t.Fatalf("query the rows: %v", err)
		}
		count := 0
		for _, row := range rows {
			if row.Tool == tool {
				count++
			}
		}
		if count != 2 {
			t.Errorf("%s rows = %d, want 2", tool, count)
		}

		// A standalone writer uses canonical discovery, but the shared index
		// must retain the key and ID established by the former mj adapter.
		if legacyID != nil {
			home := config.Profiles["first"].Home
			var canonical brokksessionwiki.Adapter
			switch kind {
			case core.HarnessKindGrok:
				canonical = brokksessionwiki.GrokBuildInHome(home)
			case core.HarnessKindMuse:
				canonical = brokksessionwiki.MuseInHome(home)
			default:
				t.Fatalf("no canonical writer for %s", tool)
			}
			if err := brokksessionwiki.SyncWith(connection, []brokksessionwiki.Adapter{canonical}, nil); err != nil {
				t.Fatalf("sync the canonical writer: %v", err)
			}
			hits := nativeTestSearch(t, connection, tool)
			reused := map[string]struct{}{}
			for _, hit := range hits {
				reused[hit.Row.Path] = struct{}{}
			}
			if !equalStringSets(reused, expected) {
				t.Errorf("alternate writers must reuse existing %s keys: %v, want %v", tool, reused, expected)
			}
			for _, hit := range hits {
				if hit.Row.Archived {
					t.Errorf("%s: %s is archived", tool, hit.Row.Path)
				}
			}
			if !slices.ContainsFunc(hits, func(hit brokksessionwiki.Hit) bool { return hit.Row.SessionID == *legacyID }) {
				t.Errorf("the %s row keeps its ID after the alternate writer", tool)
			}
		}

		if info, err := os.Stat(paths[0]); err == nil && info.IsDir() {
			err = os.RemoveAll(paths[0])
			if err != nil {
				t.Fatal(err)
			}
		} else if err := os.Remove(paths[0]); err != nil {
			t.Fatal(err)
		}
		// Reconcile just the emptied home. Its scope must not archive the
		// other enabled home's row, even though both publish the same tool.
		var first brokksessionwiki.Adapter
		for _, adapter := range adapters {
			scope, ok := adapter.ReconcileScope()
			if !ok {
				t.Fatalf("%s has no per-home scope", tool)
			}
			if strings.HasPrefix(paths[0], scope) {
				first = adapter
				break
			}
		}
		if first == nil {
			t.Fatalf("no %s adapter covers %s", tool, paths[0])
		}
		if err := brokksessionwiki.SyncWith(connection, []brokksessionwiki.Adapter{first}, nil); err != nil {
			t.Fatalf("reconcile the emptied home: %v", err)
		}
		hits = nativeTestSearch(t, connection, tool)
		if len(hits) != 2 {
			t.Errorf("deleted native sessions remain searchable: %d hits", len(hits))
		}
		for _, hit := range hits {
			if want := hit.Row.Path == paths[0]; hit.Row.Archived != want {
				t.Errorf("%s reconciliation must affect only its own home: %s archived = %v", tool, hit.Row.Path, hit.Row.Archived)
			}
		}
	}
}

// equalStringSets is whether two sets hold the same strings.
func equalStringSets(left, right map[string]struct{}) bool {
	if len(left) != len(right) {
		return false
	}
	for key := range left {
		if _, ok := right[key]; !ok {
			return false
		}
	}
	return true
}

func TestIndexedOpencodeSqliteKeysContinueRemotelyAndCheckMigrationOnImport(t *testing.T) {
	defer SkipWhileBrokkSessionwikiUnported(t)
	TagsTestingLock(t)
	index := TagsTestingIsolatedIndex(t)
	directory := t.TempDir()

	data := filepath.Join(directory, ".data", "opencode")
	if err := os.MkdirAll(data, 0o777); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(data, "opencode.db")
	connection, err := store.OpenConnection(db)
	if err != nil {
		t.Fatalf("open the OpenCode database: %v", err)
	}
	if _, err := connection.Exec(`
        CREATE TABLE session_v2(id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER, parent_id TEXT);
        CREATE TABLE session(id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER, parent_id TEXT);
        INSERT INTO session VALUES ('Legacy-ID', '/work/legacy', 'Legacy', 1794272400000, 1794272400000, NULL);
        INSERT INTO session_v2 VALUES ('Literal-Session_ID', '/work/app', 'Current', 1794272400000, 1794272400000, NULL);
        CREATE TABLE session_message(id TEXT, session_id TEXT, type TEXT, time_created INTEGER, seq INTEGER, data TEXT);
        INSERT INTO session_message VALUES ('user', 'Literal-Session_ID', 'user', 1794272400000, 1, '{"text":"remember imported native session"}');
    `); err != nil {
		t.Fatalf("seed the OpenCode database: %v", err)
	}
	defer connection.Close()
	current := db + "\x1fLiteral-Session_ID"
	adapter := brokksessionwiki.ByName("opencode")
	if adapter == nil {
		t.Fatal("no opencode adapter")
	}
	session, err := adapter.ParseKey(current)
	if err != nil {
		t.Fatalf("parse the current key: %v", err)
	}
	if got := session.Messages[0].Text; got != "remember imported native session" {
		t.Errorf("message = %q", got)
	}
	// The index uses the opaque key with the physical database and native ID,
	// while Session.path is the rendered form for human consumers.
	remoteDB := filepath.Join(directory, "remote", "daemon", ".data", "opencode", "opencode.db")
	if _, err := os.Stat(remoteDB); err == nil {
		t.Fatalf("%s exists", remoteDB)
	}
	remoteKey := remoteDB + "\x1fLiteral-Session_ID"
	TagsTestingIndexRow(t, index, session.ID, "opencode")
	if _, err := index.Exec("UPDATE files SET path = ?1 WHERE session_id = ?2", remoteKey, session.ID); err != nil {
		t.Fatalf("move the row: %v", err)
	}
	var path string
	if err := index.QueryRow("SELECT path FROM files WHERE session_id = ?1", session.ID).Scan(&path); err != nil {
		t.Fatalf("read the path: %v", err)
	}
	continuation, err := WikiContinuationOf(session.ID, "opencode", path, false)
	if err != nil {
		t.Fatalf("continue the row: %v", err)
	}
	if want := (WikiContinuationImport{Harness: core.HarnessKindOpenCode, NativeSessionID: "Literal-Session_ID"}); continuation != WikiContinuation(want) {
		t.Errorf("continuation = %#v, want %#v", continuation, want)
	}
	_, err = mjimport.LocateNativeSession(core.HarnessKindOpenCode, directory, mjimport.ClaudeSessionSelectionNativeSessionID("Legacy-ID"))
	if err == nil || !strings.Contains(err.Error(), "finish migrating") {
		t.Errorf("locating the legacy session = %v, want a migration error", err)
	}
	located, err := mjimport.LocateNativeSession(core.HarnessKindOpenCode, directory, mjimport.ClaudeSessionSelectionNativeSessionID("Literal-Session_ID"))
	if err != nil {
		t.Fatalf("locate the current session: %v", err)
	}
	if located.SourcePath != current {
		t.Errorf("source path = %q, want %q", located.SourcePath, current)
	}
}
