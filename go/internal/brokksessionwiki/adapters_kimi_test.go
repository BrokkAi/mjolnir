// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/kimi.rs.

package brokksessionwiki

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type kimiMap = map[string]any

func kimiFixture(t *testing.T, home, id string, state any, records []any) string {
	t.Helper()
	path := filepath.Join(home, "sessions/workspace", id)
	kgMkdirAll(t, filepath.Join(path, "agents/main"))
	kgWrite(t, filepath.Join(path, "state.json"), kgJSON(t, state))
	kgWrite(t, filepath.Join(path, "agents/main/wire.jsonl"), kgJSONLines(t, records))
	return kgCanonical(t, path)
}

func kimiIndex(t *testing.T, home string, entries []any) {
	t.Helper()
	kgWrite(t, filepath.Join(home, "session_index.jsonl"), kgJSONLines(t, entries))
}

func kimiEntry(path string) kimiMap {
	return kimiMap{"sessionId": filepath.Base(path), "sessionDir": path, "workDir": "/repo/from-index"}
}

func kimiPrompt(text string) kimiMap {
	return kimiMap{
		"type": "turn.prompt", "origin": kimiMap{"kind": "user"},
		"input": []any{kimiMap{"type": "text", "text": text}}, "time": int64(1700000000000),
	}
}

func kimiEvent(event kimiMap) kimiMap {
	return kimiMap{"type": "context.append_loop_event", "event": event, "time": int64(1700000001000)}
}

func kimiStoreKeys(store *Store) []string {
	keys := make([]string, len(store.Keys))
	for i, key := range store.Keys {
		keys[i] = key.Key
	}
	return keys
}

func kimiAllRegular(t *testing.T, files []string) bool {
	t.Helper()
	for _, file := range files {
		info, err := os.Stat(file)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func TestKimiIndexTombstonesArchivesAndUnindexedDirectoriesControlDiscovery(t *testing.T) {
	home := t.TempDir()
	live := kimiFixture(t, home, "session-live", kimiMap{"cwd": "/repo"}, nil)
	deleted := kimiFixture(t, home, "session-deleted", kimiMap{}, nil)
	archived := kimiFixture(t, home, "session-archived", kimiMap{"archived": true}, nil)
	kimiFixture(t, home, "session-unindexed", kimiMap{}, nil)
	kimiIndex(t, home, []any{
		kimiEntry(live),
		kimiEntry(deleted),
		kimiEntry(archived),
		kimiMap{"sessionId": "session-deleted", "deleted": true},
	})
	adapter := KimiCodeInHome(home)
	store := adapter.Store()
	if store.HadError {
		t.Fatal("had_error")
	}
	if len(store.Keys) != 1 {
		t.Fatalf("keys: %v", store.Keys)
	}
	if store.Keys[0].Key != live {
		t.Fatalf("key %q, want %q", store.Keys[0].Key, live)
	}
	if !kimiAllRegular(t, store.Files) {
		t.Fatalf("files: %v", store.Files)
	}
	if len(store.Files) != 3 { // shared index, state, main wire
		t.Fatalf("files: %v", store.Files)
	}
	if got := adapter.Discover().Files; !slices.Equal(got, []string{live}) {
		t.Fatalf("discover: %v", got)
	}
}

func TestKimiCwdAndLegacyTitleMetadataFallBackToIndex(t *testing.T) {
	home := t.TempDir()
	path := kimiFixture(t, home, "session-one", kimiMap{
		"workDir": "relative", "customTitle": "Legacy title", "title": "Generated",
		"createdAt": int64(1700000000000), "updatedAt": int64(1700000001000),
	}, []any{kimiPrompt("hello")})
	kimiIndex(t, home, []any{kimiEntry(path)})
	adapter := KimiCodeInHome(home)
	session, err := adapter.ParseKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if session.ID != ShortID(path) {
		t.Fatalf("id %q", session.ID)
	}
	if session.Path != path {
		t.Fatalf("path %q", session.Path)
	}
	if session.Project != "/repo/from-index" {
		t.Fatalf("project %q", session.Project)
	}
	if session.Title != "Legacy title" {
		t.Fatalf("title %q", session.Title)
	}
	if session.Started == nil || session.Started.UnixMilli() != 1700000000000 {
		t.Fatalf("started %v", session.Started)
	}
	if session.Ended == nil || session.Ended.UnixMilli() != 1700000001000 {
		t.Fatalf("ended %v", session.Ended)
	}
	otherHome := t.TempDir()
	otherAdapter := KimiCodeInHome(otherHome)
	other, err := otherAdapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if other.Project != "/repo/from-index" {
		t.Fatalf("project %q", other.Project)
	}
	kgWrite(t, filepath.Join(path, "state.json"),
		`{"isCustomTitle":false,"title":"Current title","customTitle":"Stale title","cwd":"/state-cwd"}`)
	current, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if current.Title != "Current title" {
		t.Fatalf("title %q", current.Title)
	}
	if current.Project != "/state-cwd" {
		t.Fatalf("project %q", current.Project)
	}
}

func TestKimiConversationIsNotDuplicatedAndToolsRemainStructuredAndRedacted(t *testing.T) {
	home := t.TempDir()
	secret := "sk-" + strings.Repeat("a", 48)
	records := []any{
		kimiPrompt("fix " + secret),
		kimiMap{"type": "context.append_message", "message": kimiMap{"role": "user", "content": "duplicate"}},
		kimiMap{"type": "turn.prompt", "origin": kimiMap{"kind": "agent"}, "input": []any{kimiMap{"type": "text", "text": "synthetic"}}},
		kimiEvent(kimiMap{"type": "content.part", "part": kimiMap{"type": "text", "text": "Done "}}),
		kimiEvent(kimiMap{"type": "content.part", "part": kimiMap{"type": "text", "text": secret}}),
		kimiEvent(kimiMap{"type": "tool.call", "toolCallId": "ok", "name": "Edit", "args": kimiMap{"path": "src/lib.rs", "nested": []any{secret}}}),
		kimiEvent(kimiMap{"type": "tool.result", "toolCallId": "ok", "result": kimiMap{"output": []any{kimiMap{"type": "text", "text": secret}}, "isError": false}}),
		kimiEvent(kimiMap{"type": "tool.call", "toolCallId": "failed", "name": "Write", "args": kimiMap{"path": "failed.rs"}}),
		kimiEvent(kimiMap{"type": "tool.result", "toolCallId": "failed", "result": kimiMap{"output": "failed", "isError": true}}),
		kimiEvent(kimiMap{"type": "tool.call", "toolCallId": "pending", "name": "Write", "args": kimiMap{"path": "pending.rs"}}),
	}
	path := kimiFixture(t, home, "session-tools", kimiMap{"cwd": "/repo", "title": secret}, records)
	adapter := KimiCodeInHome(home)
	session, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Tool != "kimi-code" {
		t.Fatalf("tool %q", session.Tool)
	}
	if got := kgCountRole(session, RoleUser); got != 1 {
		t.Fatalf("user messages: %d", got)
	}
	found := false
	for _, message := range session.Messages {
		if message.Role == RoleAssistant && strings.HasPrefix(message.Text, "Done ") {
			found = true
		}
	}
	if !found {
		t.Fatal("no assistant message starting with Done")
	}
	call, ok := kgCall(session.Messages[2])
	if !ok || call.ID == nil || *call.ID != "ok" || jsIndex(call.Args, "path") != "src/lib.rs" {
		t.Fatalf("message 2: %+v", session.Messages[2])
	}
	result, ok := kgResult(session.Messages[3])
	if !ok || result.IsError || result.CallID == nil || *result.CallID != "ok" {
		t.Fatalf("message 3: %+v", session.Messages[3])
	}
	if strings.Contains(kgSessionJSON(t, session), secret) {
		t.Fatal("the secret reached the serialized session")
	}
	folded, err := ParseSessionKey(adapter, path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(folded.Messages, kgHasSummary) {
		t.Fatal("no folded tool summary")
	}
}

func TestKimiMalformedIndexOrStateMarksListingPartialButBadWireLinesAreSkipped(t *testing.T) {
	home := t.TempDir()
	path := kimiFixture(t, home, "session-one", kimiMap{}, []any{kimiPrompt("survives")})
	kimiIndex(t, home, []any{kimiEntry(path)})
	kgAppend(t, filepath.Join(home, "session_index.jsonl"), "\n{truncated")
	adapter := KimiCodeInHome(home)
	store := adapter.Store()
	if len(store.Keys) != 1 {
		t.Fatalf("keys: %v", store.Keys)
	}
	if !store.HadError {
		t.Fatal("had_error")
	}
	kgAppend(t, filepath.Join(path, "agents/main/wire.jsonl"), "\ninvalid\n{\"type\":\"unknown\"}\n")
	session, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.Messages) != 1 {
		t.Fatalf("messages: %d", len(session.Messages))
	}
	kgWrite(t, filepath.Join(path, "state.json"), "[]")
	if !adapter.Store().HadError {
		t.Fatal("had_error after a bad state")
	}
	if _, err := adapter.Parse(path); err == nil {
		t.Fatal("parse of a bad state must fail")
	}
	if KimiCodeInHome(filepath.Join(home, "missing")).Store().HadError {
		t.Fatal("a missing home is not an error")
	}
}

func TestKimiAllBackingMetadataContributesToIncrementalToken(t *testing.T) {
	home := t.TempDir()
	path := kimiFixture(t, home, "session-one", kimiMap{"title": "A"}, nil)
	kimiIndex(t, home, []any{kimiEntry(path)})
	wire := filepath.Join(path, "agents/main/wire.jsonl")
	kgSetModified(t, wire, kgEpochPlus(2000000000))
	adapter := KimiCodeInHome(home)
	first := adapter.Store().Keys[0].Token
	kgSetModified(t, filepath.Join(path, "state.json"), kgEpochPlus(1700000000))
	second := adapter.Store().Keys[0].Token
	if first == second {
		t.Fatal("state mtime matters even with a newer transcript")
	}
	if second <= 2000000000 {
		t.Fatalf("token %d", second)
	}
	if _, ok := timestampFromMillis(second); ok {
		t.Fatal("a token must never read as a millisecond timestamp")
	}
	dirInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	kgWrite(t, wire, "changed")
	if second == adapter.Store().Keys[0].Token {
		t.Fatal("rewriting the wire must change the token")
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !dirInfo.ModTime().Equal(after.ModTime()) {
		t.Fatal("the session directory mtime moved")
	}
}

func TestKimiNativeApplyCompactionMarksOnlyTheMissingPrefix(t *testing.T) {
	home := t.TempDir()
	marker := kimiMap{"type": "context.apply_compaction", "summary": "hidden"}
	user := kimiPrompt("recoverable prompt")
	path := kimiFixture(t, home, "compacted", kimiMap{}, []any{marker, user})
	adapter := KimiCodeInHome(home)
	session, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if !session.CompactedPrefix {
		t.Fatal("compacted_prefix")
	}
	if len(session.Messages) != 1 || session.Messages[0].Text != "recoverable prompt" {
		t.Fatalf("messages: %+v", session.Messages)
	}
	kimiFixture(t, home, "compacted", kimiMap{}, []any{user, marker})
	again, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.CompactedPrefix {
		t.Fatal("compacted_prefix after a prompt")
	}
}

func TestKimiNestedWireAppendsInvalidateTheSessionAndSymlinksDoNot(t *testing.T) {
	home := t.TempDir()
	path := kimiFixture(t, home, "session-one", kimiMap{}, []any{kimiPrompt("main")})
	kimiIndex(t, home, []any{kimiEntry(path)})
	nested := filepath.Join(path, "agents/child/nested/history.jsonl")
	kgMkdirAll(t, filepath.Dir(nested))
	kgWrite(t, nested, "")

	adapter := KimiCodeInHome(home)
	first := adapter.Store()
	if !slices.Contains(first.Files, nested) {
		t.Fatalf("files: %v", first.Files)
	}
	if runtime.GOOS != "windows" { // Rust: #[cfg(unix)]
		outside := filepath.Join(home, "outside.jsonl")
		kgWrite(t, outside, "ignored")
		link := filepath.Join(path, "agents/child/wire.jsonl")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		kgWrite(t, outside, "different content")
		after := adapter.Store()
		if !slices.Equal(after.Keys, first.Keys) {
			t.Fatalf("keys changed: %v, then %v", first.Keys, after.Keys)
		}
		if slices.Contains(after.Files, link) {
			t.Fatal("a symlinked wire is not a backing file")
		}
		if after.HadError {
			t.Fatal("had_error")
		}
	}
	call := kgJSON(t, kimiEvent(kimiMap{"type": "tool.call", "toolCallId": "edit", "name": "Edit", "args": kimiMap{"path": "raw/path "}}))
	result := kgJSON(t, kimiEvent(kimiMap{"type": "tool.result", "toolCallId": "edit", "result": kimiMap{"isError": false}}))
	kgWrite(t, nested, call+"\n"+result+"\n")
	latest := kgEpochPlus(2_000_000_000)
	kgSetModified(t, nested, latest)
	after := adapter.Store()
	if after.Keys[0].Token == first.Keys[0].Token {
		t.Fatal("a nested wire append must change the token")
	}
	if modified, ok := adapter.ModifiedAt(after.Keys[0].Key); !ok || !modified.Equal(latest) {
		t.Fatalf("modified_at: %v, %v", modified, ok)
	}
	session, err := adapter.ParseKey(after.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(session.OperationalEditedPaths, []string{"raw/path "}) {
		t.Fatalf("edited: %q", session.OperationalEditedPaths)
	}
}

func TestKimiUnrelatedIndexActivityDoesNotReparseExistingHistories(t *testing.T) {
	home := t.TempDir()
	path := kimiFixture(t, home, "session-one", kimiMap{}, nil)
	kimiIndex(t, home, []any{kimiEntry(path)})
	adapter := KimiCodeInHome(home)
	token := func(store *Store) int64 {
		for _, key := range store.Keys {
			if key.Key == path {
				return key.Token
			}
		}
		t.Fatalf("no key %q in %v", path, store.Keys)
		return 0
	}
	original := token(adapter.Store())
	unrelated := kimiFixture(t, home, "session-other", kimiMap{}, nil)
	kgAppend(t, filepath.Join(home, "session_index.jsonl"), "\n"+kgJSON(t, kimiEntry(unrelated))+"\n")
	store := adapter.Store()
	indexFiles := 0
	for _, file := range store.Files {
		if filepath.Base(file) == "session_index.jsonl" {
			indexFiles++
		}
	}
	if indexFiles != 1 {
		t.Fatalf("index files: %d", indexFiles)
	}
	if original != token(store) {
		t.Fatal("unrelated index activity changed the token")
	}
	changed := kimiEntry(path)
	changed["workDir"] = "/repo/changed-cwd"
	kgAppend(t, filepath.Join(home, "session_index.jsonl"), kgJSON(t, changed)+"\n")
	if original == token(adapter.Store()) {
		t.Fatal("a changed entry must change the token")
	}
	session, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != "/repo/changed-cwd" {
		t.Fatalf("project %q", session.Project)
	}
}

func TestKimiDiscoveryPopulatesOneIndexSnapshotReusedAcrossManyParsesAndRefreshedOnAppend(t *testing.T) {
	home := t.TempDir()
	var paths []string
	for n := 0; n < 12; n++ {
		paths = append(paths, kimiFixture(t, home, fmt.Sprintf("session-%d", n), kimiMap{}, nil))
	}
	entries := make([]any, len(paths))
	for i, path := range paths {
		entries[i] = kimiEntry(path)
	}
	kimiIndex(t, home, entries)
	adapter := KimiCodeInHome(home)
	if got := len(adapter.Store().Keys); got != len(paths) {
		t.Fatalf("keys: %d", got)
	}
	for _, path := range paths {
		session, err := adapter.Parse(path)
		if err != nil {
			t.Fatal(err)
		}
		if session.Project != "/repo/from-index" {
			t.Fatalf("project %q", session.Project)
		}
	}
	if got := adapter.indexReads.Load(); got != 1 {
		t.Fatalf("index reads: %d", got)
	}
	if got := len(adapter.Store().Keys); got != len(paths) {
		t.Fatalf("keys: %d", got)
	}
	if got := adapter.indexReads.Load(); got != 1 {
		t.Fatalf("index reads: %d", got)
	}
	changed := kimiEntry(paths[0])
	changed["workDir"] = "/new/cwd"
	kgAppend(t, filepath.Join(home, "session_index.jsonl"), "\n"+kgJSON(t, changed)+"\n")
	session, err := adapter.Parse(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != "/new/cwd" {
		t.Fatalf("project %q", session.Project)
	}
	for _, path := range paths[1:] {
		if _, err := adapter.Parse(path); err != nil {
			t.Fatal(err)
		}
	}
	if got := adapter.indexReads.Load(); got != 2 {
		t.Fatalf("index reads: %d", got)
	}
}

func TestKimiAlternateHomeSnapshotsAreCachedIndependentlyAndKeepDeletedCwdEvidence(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	homes := []string{first, second}
	var paths []string
	for _, home := range homes {
		path := kimiFixture(t, home, "session-shared-id", kimiMap{}, nil)
		row := kimiEntry(path)
		row["workDir"] = home
		kimiIndex(t, home, []any{row, kimiMap{"sessionId": "session-shared-id", "deleted": true}})
		paths = append(paths, path)
	}
	adapter := KimiCodeInHome(filepath.Join(first, "unused-home"))
	for i := 0; i < 3; i++ {
		for j, path := range paths {
			session, err := adapter.Parse(path)
			if err != nil {
				t.Fatal(err)
			}
			if session.Project != homes[j] {
				t.Fatalf("project %q, want %q", session.Project, homes[j])
			}
		}
	}
	if got := adapter.indexReads.Load(); got != 2 {
		t.Fatalf("index reads: %d", got)
	}
	kimiIndex(t, first, []any{kimiEntry(paths[0])})
	session, err := adapter.Parse(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != "/repo/from-index" {
		t.Fatalf("project %q", session.Project)
	}
	if got := adapter.indexReads.Load(); got != 3 {
		t.Fatalf("index reads: %d", got)
	}
	session, err = adapter.Parse(paths[1])
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != second {
		t.Fatalf("project %q, want %q", session.Project, second)
	}
	if got := adapter.indexReads.Load(); got != 3 {
		t.Fatalf("index reads: %d", got)
	}
}

func TestKimiAtomicIndexReplacementRefreshesEvenWithPreservedLengthAndMtime(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Rust compiles this test under cfg(unix) only")
	}
	home := t.TempDir()
	path := kimiFixture(t, home, "session-one", kimiMap{}, nil)
	kimiIndex(t, home, []any{kimiEntry(path)})
	adapter := KimiCodeInHome(home)
	session, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != "/repo/from-index" {
		t.Fatalf("project %q", session.Project)
	}
	indexPath := filepath.Join(home, "session_index.jsonl")
	original, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	replacement := strings.ReplaceAll(string(original), "/repo/from-index", "/repo/next-index")
	if len(replacement) != len(original) {
		t.Fatal("the replacement must keep the length")
	}
	replacementPath := filepath.Join(home, "replacement.jsonl")
	kgWrite(t, replacementPath, replacement)
	kgSetModified(t, replacementPath, info.ModTime())
	if err := os.Rename(replacementPath, indexPath); err != nil {
		t.Fatal(err)
	}
	session, err = adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != "/repo/next-index" {
		t.Fatalf("project %q", session.Project)
	}
	if got := adapter.indexReads.Load(); got != 2 {
		t.Fatalf("index reads: %d", got)
	}
}

func TestKimiModifiedAtIsMetadataOnlyAndIgnoresSharedIndexActivity(t *testing.T) {
	home := t.TempDir()
	path := kimiFixture(t, home, "session-one", kimiMap{}, nil)
	kimiIndex(t, home, []any{kimiEntry(path)})
	adapter := KimiCodeInHome(home)
	future := kgEpochPlus(2000000000)
	kgSetModified(t, filepath.Join(path, "agents/main/wire.jsonl"), future)
	expect := func(want time.Time) {
		t.Helper()
		got, ok := adapter.ModifiedAt(path)
		if !ok || !got.Equal(want) {
			t.Fatalf("modified_at: %v, %v; want %v", got, ok, want)
		}
	}
	expect(future)
	if got := adapter.indexReads.Load(); got != 0 {
		t.Fatalf("index reads: %d", got)
	}
	later := future.Add(10 * time.Second)
	kgSetModified(t, filepath.Join(home, "session_index.jsonl"), later)
	expect(future)
	if got := adapter.indexReads.Load(); got != 0 {
		t.Fatalf("index reads: %d", got)
	}
	kgSetModified(t, filepath.Join(path, "state.json"), later)
	expect(later)
}

func TestKimiScopeUsesCanonicalHomeAndNeverSwallowsNeighborHome(t *testing.T) {
	tmp := onDiskTempDir(t)
	a := filepath.Join(tmp, "a")
	ab := filepath.Join(tmp, "ab")
	kgMkdirAll(t, filepath.Join(a, "sessions"))
	kgMkdirAll(t, filepath.Join(ab, "sessions"))
	scope, ok := KimiCodeInHome(a).ReconcileScope()
	if !ok {
		t.Fatal("no scope")
	}
	if !strings.HasPrefix(filepath.Join(a, "sessions/one"), scope) {
		t.Fatalf("scope %q does not cover the home", scope)
	}
	if strings.HasPrefix(filepath.Join(ab, "sessions/one"), scope) {
		t.Fatalf("scope %q covers a neighbor home", scope)
	}
	if runtime.GOOS != "windows" { // Rust: #[cfg(unix)]
		alias := filepath.Join(tmp, "alias")
		if err := os.Symlink(a, alias); err != nil {
			t.Fatal(err)
		}
		if got, ok := KimiCodeInHome(alias).ReconcileScope(); !ok || got != scope {
			t.Fatalf("alias scope %q, want %q", got, scope)
		}
	}
}

func TestKimiWindowsLargeWireAndRedactsCredentialsSplitBetweenChunks(t *testing.T) {
	home := t.TempDir()
	path := kimiFixture(t, home, "session-one", kimiMap{}, []any{
		kimiPrompt("head"),
		kimiEvent(kimiMap{"type": "content.part", "part": kimiMap{"type": "text", "text": "sk-"}}),
		kimiEvent(kimiMap{"type": "content.part", "part": kimiMap{"type": "text", "text": strings.Repeat("a", 48)}}),
		kimiPrompt("middle user"),
		kimiEvent(kimiMap{"type": "tool.result", "result": kimiMap{"output": strings.Repeat("x", 5000)}}),
		kimiPrompt("tail"),
	})
	lift := kgWindow(100, 100, 300)
	session, err := KimiCodeInHome(home).Parse(path)
	lift()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(session.Title, "[windowed]") {
		t.Fatalf("title %q", session.Title)
	}
	if !slices.ContainsFunc(session.Messages, func(m Message) bool { return m.Text == "middle user" }) {
		t.Fatalf("messages: %+v", session.Messages)
	}
	if strings.Contains(kgSessionJSON(t, session), "sk-"+strings.Repeat("a", 48)) {
		t.Fatal("the credential reached the serialized session")
	}
}

func TestKimiWindowedAndSubagentEditsKeepCompleteProvenanceInSeparateCallNamespaces(t *testing.T) {
	home := t.TempDir()
	call := kimiEvent(kimiMap{"type": "tool.call", "toolCallId": "same-id", "name": "Edit", "args": kimiMap{"path": "main.rs"}})
	result := kimiEvent(kimiMap{"type": "tool.result", "toolCallId": "same-id", "result": kimiMap{"output": strings.Repeat("x", 10000)}})
	path := kimiFixture(t, home, "session-one", kimiMap{}, []any{kimiPrompt("head"), call, result, kimiPrompt("tail")})
	sub := filepath.Join(path, "agents/sub")
	kgMkdirAll(t, sub)
	kgWrite(t, filepath.Join(sub, "wire.jsonl"), strings.Join([]string{
		kgJSON(t, kimiEvent(kimiMap{"type": "tool.call", "toolCallId": "same-id", "name": "Write", "args": kimiMap{"path": "sub.rs"}})),
		kgJSON(t, kimiEvent(kimiMap{"type": "tool.result", "toolCallId": "same-id", "result": kimiMap{"output": "ok"}})),
		kgJSON(t, kimiEvent(kimiMap{"type": "content.part", "part": kimiMap{"type": "text", "text": "subagent text"}})),
	}, "\n"))
	lift := kgWindow(100, 100, 200)
	session, err := KimiCodeInHome(home).Parse(path)
	lift()
	if err != nil {
		t.Fatal(err)
	}
	touched := slices.Clone(session.OperationalEditedPaths)
	slices.Sort(touched)
	if !slices.Equal(touched, []string{"main.rs", "sub.rs"}) {
		t.Fatalf("touched: %q", touched)
	}
	if slices.ContainsFunc(session.Messages, func(m Message) bool { return m.Text == "subagent text" }) {
		t.Fatal("the subagent's text belongs to its own wire")
	}
}
