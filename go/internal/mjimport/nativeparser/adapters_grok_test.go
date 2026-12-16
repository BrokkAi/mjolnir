// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/grok.rs.

package nativeparser

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type grokMap = map[string]any

func grokFixture(t *testing.T, home, cwd, id string, summary any, records []any) string {
	t.Helper()
	path := filepath.Join(home, "sessions", cwd, id)
	kgMkdirAll(t, path)
	kgWrite(t, filepath.Join(path, "summary.json"), kgJSON(t, summary))
	kgWrite(t, filepath.Join(path, "chat_history.jsonl"), kgJSONLines(t, records))
	return kgCanonical(t, path)
}

func TestGrokDiscoversSessionDirectoriesAndAccountsForRealBackingFiles(t *testing.T) {
	home := t.TempDir()
	path := grokFixture(t, home, "%2Frepo", "uuid",
		grokMap{"session_summary": "A title", "info": grokMap{"cwd": "/summary/repo"}}, nil)
	kgWrite(t, filepath.Join(home, "sessions/search.db"), "not a session")
	kgMkdirAll(t, filepath.Join(home, "sessions/%2Frepo/not-a-session"))
	adapter := GrokBuildInHome(home)
	store := adapter.Store()
	if store.HadError {
		t.Fatal("had_error")
	}
	if len(store.Keys) != 1 {
		t.Fatalf("keys: %v", store.Keys)
	}
	if store.Keys[0].Key != path {
		t.Fatalf("key %q, want %q", store.Keys[0].Key, path)
	}
	if !kimiAllRegular(t, store.Files) {
		t.Fatalf("files: %v", store.Files)
	}
	if len(store.Files) != 2 {
		t.Fatalf("files: %v", store.Files)
	}
	session, err := adapter.ParseKey(store.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if session.Path != path {
		t.Fatalf("path %q", session.Path)
	}
	if session.ID != ShortID(store.Keys[0].Key) {
		t.Fatalf("id %q", session.ID)
	}
	if session.Tool != "grok-build" {
		t.Fatalf("tool %q", session.Tool)
	}
	if session.Project != "/summary/repo" {
		t.Fatalf("project %q", session.Project)
	}
	if session.Title != "A title" {
		t.Fatalf("title %q", session.Title)
	}
	if session.Started == nil { // mtime fallback for untimed native items
		t.Fatal("started")
	}
	if got := adapter.Discover().Files; !slices.Equal(got, []string{path}) {
		t.Fatalf("discover: %v", got)
	}
}

func TestGrokNativeGeneratedTitleAndSummaryTimestampsArePreserved(t *testing.T) {
	home := t.TempDir()
	path := grokFixture(t, home, "%2Frepo", "uuid", grokMap{
		"generated_title": "Renamed session", "session_summary": "Old prompt",
		"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-02T00:00:00Z",
	}, nil)
	session, err := GrokBuildInHome(home).Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Title != "Renamed session" {
		t.Fatalf("title %q", session.Title)
	}
	wantStarted, _ := parseTS("2026-01-01T00:00:00Z")
	wantEnded, _ := parseTS("2026-01-02T00:00:00Z")
	if session.Started == nil || !session.Started.Equal(wantStarted) {
		t.Fatalf("started %v", session.Started)
	}
	if session.Ended == nil || !session.Ended.Equal(wantEnded) {
		t.Fatalf("ended %v", session.Ended)
	}
}

func TestGrokEncodedAndHashedCwdsSurviveMissingOrMalformedSummary(t *testing.T) {
	home := t.TempDir()
	encoded := grokFixture(t, home, "%2Ftmp%2Fhello%20world%2F%E6%97%A5%E6%9C%AC", "one", grokMap{}, nil)
	hashed := grokFixture(t, home, "repo-123456", "two", grokMap{}, nil)
	kgWrite(t, filepath.Join(filepath.Dir(hashed), ".cwd"), "/long/original/path\n")
	kgWrite(t, filepath.Join(encoded, "summary.json"), "{truncated")
	if err := os.Remove(filepath.Join(hashed, "summary.json")); err != nil {
		t.Fatal(err)
	}
	adapter := GrokBuildInHome(home)
	session, err := adapter.Parse(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != "/tmp/hello world/日本" {
		t.Fatalf("project %q", session.Project)
	}
	session, err = adapter.Parse(hashed)
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != "/long/original/path" {
		t.Fatalf("project %q", session.Project)
	}
	if got, ok := grokPercentDecode("%F0%9F%98%80"); !ok || got != "😀" {
		t.Fatalf("decoded %q, %v", got, ok)
	}
	for _, malformed := range []string{"%", "%Q0", "%0", "%FF", "%日"} {
		if got, ok := grokPercentDecode(malformed); ok {
			t.Fatalf("%q decoded to %q", malformed, got)
		}
	}
}

func TestGrokProjectsConversationToolsReasoningAndCompletedEditsWithoutSyntheticInput(t *testing.T) {
	home := t.TempDir()
	secret := "sk-" + strings.Repeat("b", 48)
	records := []any{
		grokMap{"type": "system", "content": "system prompt"},
		grokMap{"type": "user", "content": []any{
			grokMap{"type": "text", "text": "fix " + secret},
			grokMap{"type": "image", "url": "private-image"},
		}, "timestamp": "2024-01-01T00:00:00Z"},
		grokMap{"type": "user", "synthetic_reason": "compaction_meta", "content": []any{grokMap{"type": "text", "text": "injected"}}},
		grokMap{"type": "reasoning", "summary": []any{grokMap{"type": "summary_text", "text": "Think"}}},
		grokMap{"type": "assistant", "content": "Answer", "tool_calls": []any{
			grokMap{"id": "one", "name": "search_replace", "arguments": kgJSON(t, grokMap{"file_path": "lib.rs", "new_string": secret})},
			grokMap{"id": "two", "name": "search_replace", "arguments": "{\"file_path\":\"pending.rs\"}"},
		}},
		grokMap{"type": "tool_result", "tool_call_id": "one", "content": secret},
		grokMap{"type": "user", "synthetic_reason": "interjection", "content": []any{grokMap{"type": "text", "text": "steering"}}, "time": int64(1704067201000)},
	}
	path := grokFixture(t, home, "%2Frepo", "uuid", grokMap{"session_summary": secret}, records)
	adapter := GrokBuildInHome(home)
	session, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := kgCountRole(session, RoleUser); got != 2 {
		t.Fatalf("user messages: %d", got)
	}
	if session.Messages[1].Text != "Think" {
		t.Fatalf("message 1: %+v", session.Messages[1])
	}
	if session.Messages[2].Text != "Answer" {
		t.Fatalf("message 2: %+v", session.Messages[2])
	}
	call, ok := kgCall(session.Messages[3])
	if !ok || call.Name != "search_replace" || jsIndex(call.Args, "file_path") != "lib.rs" {
		t.Fatalf("message 3: %+v", session.Messages[3])
	}
	result, ok := kgResult(session.Messages[5])
	if !ok || result.CallID == nil || *result.CallID != "one" {
		t.Fatalf("message 5: %+v", session.Messages[5])
	}
	if session.Started == nil || session.Started.UnixMilli() != 1704067200000 {
		t.Fatalf("started %v", session.Started)
	}
	if session.Ended == nil || session.Ended.UnixMilli() != 1704067201000 {
		t.Fatalf("ended %v", session.Ended)
	}
	serialized := kgSessionJSON(t, session)
	if strings.Contains(serialized, secret) {
		t.Fatal("the secret reached the serialized session")
	}
	if strings.Contains(serialized, "private-image") {
		t.Fatal("the image reached the serialized session")
	}
	folded, err := ParseSessionKey(adapter, path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(folded.Messages, kgHasSummary) {
		t.Fatal("no folded tool summary")
	}
}

func TestGrokMalformedLinesAndArgumentsDoNotEraseReadableHistory(t *testing.T) {
	home := t.TempDir()
	path := grokFixture(t, home, "%2Frepo", "uuid", grokMap{}, []any{
		grokMap{"type": "user", "content": "hello"},
		grokMap{"type": "assistant", "tool_calls": []any{grokMap{"id": "bad", "name": "unknown", "arguments": "{bad"}}},
		grokMap{"type": "tool_result", "tool_call_id": "bad", "content": "failure", "is_error": true},
	})
	kgAppend(t, filepath.Join(path, "chat_history.jsonl"), "\n[]\nnot-json\n{truncated")
	session, err := GrokBuildInHome(home).Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.Messages) != 3 {
		t.Fatalf("messages: %d", len(session.Messages))
	}
	if session.Title != "hello" {
		t.Fatalf("title %q", session.Title)
	}
	call, ok := kgCall(session.Messages[1])
	if !ok || call.Args != "{bad" {
		t.Fatalf("message 1: %+v", session.Messages[1])
	}
	if err := os.Rename(filepath.Join(path, "chat_history.jsonl"), filepath.Join(path, "history.jsonl")); err != nil {
		t.Fatal(err)
	}
	if got := len(GrokBuildInHome(home).Store().Keys); got != 1 {
		t.Fatalf("keys: %d", got)
	}
	renamed, err := GrokBuildInHome(home).Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(renamed.Messages) != 3 {
		t.Fatalf("messages: %d", len(renamed.Messages))
	}
}

func TestGrokMetadataOnlyChangeInvalidatesEvenWhenHistoryHasNewerMtime(t *testing.T) {
	home := t.TempDir()
	path := grokFixture(t, home, "repo-hash", "uuid", grokMap{"session_summary": "A"}, nil)
	kgWrite(t, filepath.Join(filepath.Dir(path), ".cwd"), "/repo")
	kgSetModified(t, filepath.Join(path, "chat_history.jsonl"), kgEpochPlus(2000000000))
	adapter := GrokBuildInHome(home)
	first := adapter.Store().Keys[0].Token
	kgSetModified(t, filepath.Join(path, "summary.json"), time.Unix(0, 0))
	second := adapter.Store().Keys[0].Token
	if first == second {
		t.Fatal("a summary mtime change must change the token")
	}
	kgWrite(t, filepath.Join(filepath.Dir(path), ".cwd"), "/new-repo")
	third := adapter.Store().Keys[0].Token
	if second == third {
		t.Fatal("a .cwd change must change the token")
	}
	dirInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	kgWrite(t, filepath.Join(path, "chat_history.jsonl"), "changed")
	if third == adapter.Store().Keys[0].Token {
		t.Fatal("a history change must change the token")
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !dirInfo.ModTime().Equal(after.ModTime()) {
		t.Fatal("the session directory mtime moved")
	}
	if third <= 2000000000 {
		t.Fatalf("token %d", third)
	}
}

func TestGrokModifiedAtUsesBackingFileMetadataWithoutParsingHistoryOrSummary(t *testing.T) {
	home := t.TempDir()
	path := grokFixture(t, home, "repo-hash", "uuid", grokMap{}, nil)
	kgWrite(t, filepath.Join(path, "summary.json"), "invalid JSON")
	kgWrite(t, filepath.Join(path, "chat_history.jsonl"), "invalid JSONL")
	adapter := GrokBuildInHome(home)
	future := kgEpochPlus(2000000000)
	kgSetModified(t, filepath.Join(path, "chat_history.jsonl"), future)
	if got, ok := adapter.ModifiedAt(path); !ok || !got.Equal(future) {
		t.Fatalf("modified_at: %v, %v; want %v", got, ok, future)
	}
	later := future.Add(10 * time.Second)
	cwd := filepath.Join(filepath.Dir(path), ".cwd")
	kgWrite(t, cwd, "/repo")
	kgSetModified(t, cwd, later)
	if got, ok := adapter.ModifiedAt(path); !ok || !got.Equal(later) {
		t.Fatalf("modified_at: %v, %v; want %v", got, ok, later)
	}
}

func TestGrokMissingStoreIsNormalButUnreadableListingIsPartialAndScopeIsPerHome(t *testing.T) {
	home := onDiskTempDir(t)
	if GrokBuildInHome(home).Store().HadError {
		t.Fatal("a missing store is normal")
	}
	kgWrite(t, filepath.Join(home, "sessions"), "not a directory")
	if !GrokBuildInHome(home).Store().HadError {
		t.Fatal("an unreadable listing is partial")
	}
	if err := os.Remove(filepath.Join(home, "sessions")); err != nil {
		t.Fatal(err)
	}
	kgMkdirAll(t, filepath.Join(home, "sessions"))
	adapter := GrokBuildInHome(home)
	scope, ok := adapter.ReconcileScope()
	if !ok {
		t.Fatal("no scope")
	}
	if !strings.HasPrefix(filepath.Join(home, "sessions/repo/uuid"), scope) {
		t.Fatalf("scope %q does not cover the home", scope)
	}
	if strings.HasPrefix(filepath.Join(home, "sessions-other/repo/uuid"), scope) {
		t.Fatalf("scope %q covers a neighbor", scope)
	}
	if runtime.GOOS != "windows" { // Rust: #[cfg(unix)]
		aliasRoot := t.TempDir()
		alias := filepath.Join(aliasRoot, "alias")
		if err := os.Symlink(home, alias); err != nil {
			t.Fatal(err)
		}
		if got, ok := GrokBuildInHome(alias).ReconcileScope(); !ok || got != scope {
			t.Fatalf("alias scope %q, want %q", got, scope)
		}
		aliasAdapter := GrokBuildInHome(alias).KeepConfiguredPaths()
		aliasSessions := filepath.Join(alias, "sessions")
		aliasScope, _ := rootScope(&aliasSessions)
		if aliasScope == scope {
			t.Fatal("the configured spelling must have its own scope")
		}
		if got, ok := aliasAdapter.ReconcileScope(); !ok || got != aliasScope {
			t.Fatalf("configured scope %q, want %q", got, aliasScope)
		}
		for _, key := range aliasAdapter.Store().Keys {
			if !strings.HasPrefix(key.Key, aliasScope) {
				t.Fatalf("key %q outside %q", key.Key, aliasScope)
			}
		}
	}
}

func TestGrokLargeHistoryKeepsMiddleConversationAndBoundsToolOutput(t *testing.T) {
	home := t.TempDir()
	path := grokFixture(t, home, "%2Frepo", "uuid", grokMap{}, []any{
		grokMap{"type": "user", "content": "head"},
		grokMap{"type": "tool_result", "content": strings.Repeat("x", 128*1024)},
		grokMap{"type": "user", "content": "middle"},
		grokMap{"type": "assistant", "content": "answer"},
		grokMap{"type": "tool_result", "content": strings.Repeat("y", 128*1024)},
		grokMap{"type": "user", "content": "tail"},
	})

	session, err := GrokBuildInHome(home).Parse(path)

	if err != nil {
		t.Fatal(err)
	}
	if session.Incomplete {
		t.Fatalf("title %q", session.Title)
	}
	var texts []string
	for _, message := range session.Messages {
		if message.Role == RoleTool {
			result := message.Tool.(*ToolEventPart).Part.(ToolPartResult).Result
			if len(result.Text) != maxToolOutputBytes {
				t.Fatalf("output length: %d", len(result.Text))
			}
			continue
		}
		texts = append(texts, message.Text)
	}
	if want := []string{"head", "middle", "answer", "tail"}; !slices.Equal(texts, want) {
		t.Fatalf("texts: %q, want %q", texts, want)
	}
}

func TestGrokStreamedResultsStillProveEditsInTheMiddleRan(t *testing.T) {
	home := t.TempDir()
	path := grokFixture(t, home, "%2Frepo", "uuid", grokMap{}, []any{
		grokMap{"type": "user", "content": "head"},
		grokMap{"type": "assistant", "tool_calls": []any{grokMap{"id": "one", "name": "search_replace", "arguments": "{\"file_path\":\"middle.rs\"}"}}},
		grokMap{"type": "tool_result", "tool_call_id": "one", "content": strings.Repeat("x", 10000)},
		grokMap{"type": "user", "content": "tail"},
	})

	parsed, err := GrokBuildInHome(home).Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(parsed.OperationalEditedPaths, []string{"middle.rs"}) {
		t.Fatalf("edited: %q", parsed.OperationalEditedPaths)
	}
}
