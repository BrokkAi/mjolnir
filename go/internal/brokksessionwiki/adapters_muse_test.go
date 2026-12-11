// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/muse.rs.

package brokksessionwiki

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const museTestTime int64 = 1_788_872_000_000_000

// museJSON is serde_json's `to_string` of a Value built from Go maps (keys
// sorted, as the standalone crate's `json!` objects are).
func museJSON(t testing.TB, value any) string {
	t.Helper()
	encoded, err := jsonvalue.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// museValue is a Value as the parser reads it, from Go maps.
func museValue(t testing.TB, value any) any {
	t.Helper()
	parsed, err := jsonvalue.Parse([]byte(museJSON(t, value)))
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// Native envelope and payload shapes from mj-checkpoint's Muse fixtures.
func museRecord(sequence uint64, payloadType string, payload any) map[string]any {
	return map[string]any{
		"schema_version": 1,
		"id":             fmt.Sprintf("record-%d", sequence),
		"stream":         map[string]any{"kind": "session", "id": "session-1"},
		"sequence":       sequence,
		"recorded_at":    museTestTime + int64(sequence),
		"record_type":    "event", "durability": "durable",
		"payload_type": payloadType, "payload_schema_version": 1,
		"payload": payload,
	}
}

func museIntent(sequence uint64, id, text string) map[string]any {
	return museRecord(sequence, "runtime.user_intent.accepted", map[string]any{
		"intent_id": id,
		"model_messages": []any{map[string]any{
			"role": "user", "content": []any{map[string]any{"kind": "text", "text": text}},
		}},
	})
}

func museRun(sequence uint64, event any) map[string]any {
	return museRecord(sequence, "runtime.session", map[string]any{"kind": "run", "run_id": "run-1", "event": event})
}

func museFrame(t testing.TB, children []any) map[string]any {
	encoded := make([]any, len(children))
	for i, child := range children {
		encoded[i] = map[string]any{"child_index": i, "record_json": museJSON(t, child)}
	}
	return map[string]any{
		"retained_frame": "session_permission_transaction", "frame_schema_version": 1,
		"outer_log_ordinal": 1, "transaction_id": "tx-1", "content_sha256": "sha256:opaque",
		"children": encoded,
	}
}

func museWrite(t testing.TB, root, relative string, records []any) string {
	t.Helper()
	path := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	for _, record := range records {
		body.WriteString(museJSON(t, record))
		body.WriteString("\n")
	}
	if err := os.WriteFile(path, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func museTexts(session *Session, role Role) []string {
	texts := []string{}
	for _, message := range session.Messages {
		if message.Role == role {
			texts = append(texts, message.Text)
		}
	}
	return texts
}

func musePtr(s string) *string { return &s }

// museWindow runs f with the over-cap window limits Rust's TEST_WINDOW sets.
func museWindow(limits *[3]uint64, f func()) {
	windowLimitsOverride.Store(limits)
	defer windowLimitsOverride.Store(nil)
	f()
}

// museSessionJSON is `serde_json::to_string(&session)`: the fields the
// crate's Serialize writes (raw_cwd, operational_edited_paths and
// compacted_prefix are skipped).
func museSessionJSON(t testing.TB, session *Session) string {
	t.Helper()
	optionalTime := func(ts *time.Time) any {
		if ts == nil {
			return nil
		}
		return ts.Format("2006-01-02T15:04:05.999999999Z")
	}
	messages := []any{}
	for _, message := range session.Messages {
		entry := map[string]any{"role": string(message.Role), "text": message.Text, "ts": optionalTime(message.Ts)}
		switch event := message.Tool.(type) {
		case *ToolEventPart:
			switch part := event.Part.(type) {
			case ToolPartCall:
				entry["tool"] = map[string]any{"kind": "part", "value": map[string]any{"call": map[string]any{
					"id": museOptional(part.Call.ID), "name": part.Call.Name, "args": part.Call.Args,
				}}}
			case ToolPartResult:
				entry["tool"] = map[string]any{"kind": "part", "value": map[string]any{"result": map[string]any{
					"call_id": museOptional(part.Result.CallID), "text": part.Result.Text, "is_error": part.Result.IsError,
				}}}
			}
		case *ToolEventSummary:
			entry["tool"] = map[string]any{"kind": "summary", "value": map[string]any{
				"name": event.Summary.Name, "args": event.Summary.Args, "output": museOptional(event.Summary.Output),
			}}
		}
		if message.IsThought {
			entry["is_thought"] = true
		}
		messages = append(messages, entry)
	}
	return museJSON(t, map[string]any{
		"id": session.ID, "tool": session.Tool, "path": session.Path, "project": session.Project,
		"started": optionalTime(session.Started), "ended": optionalTime(session.Ended),
		"title": session.Title, "subagent": session.Subagent, "messages": messages,
	})
}

func museOptional(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func TestNativeAndPrivateConfigHomesUseDistinctDataRoots(t *testing.T) {
	config := "/xdg/config"
	data := "/xdg/data"
	if got := sessionsRootAt(rustJoinPath(config, "muse"), &config, &data); got == nil || *got != rustJoinPath(data, "muse/sessions") {
		t.Fatalf("got %v", got)
	}
	private := "/profiles/private-muse"
	if got := sessionsRootAt(private, &config, &data); got == nil || *got != rustJoinPath(private, ".data/muse/sessions") {
		t.Fatalf("got %v", got)
	}
	if root, ok := MuseInHome(private).Root(); !ok || root != rustJoinPath(private, ".data/muse/sessions") {
		t.Fatalf("got %q, %v", root, ok)
	}
	if config, _ := nativeDirectories(); config != nil {
		native, nativeOK := MuseInHome(rustJoinPath(*config, "muse")).Root()
		stock, stockOK := MuseDefault().Root()
		if native != stock || nativeOK != stockOK {
			t.Fatalf("%q, %v != %q, %v", native, nativeOK, stock, stockOK)
		}
	}
	if got := sessionsRootAt(rustJoinPath(config, "muse"), &config, nil); got != nil {
		t.Fatalf("got %q", *got)
	}
}

func TestNativeDirectoriesUseXdgDefaultsOnEveryPlatform(t *testing.T) {
	// These are user homes, not platform application-data directories. The
	// same path operations apply when built on macOS or Windows.
	for _, home := range []string{"/Users/alice", `C:\Users\alice`} {
		wantConfig, wantData := rustJoinPath(home, ".config"), rustJoinPath(home, ".local/share")
		config, data := nativeDirectoriesAt(&home, nil, nil)
		if config == nil || *config != wantConfig || data == nil || *data != wantData {
			t.Fatalf("%q: got %v, %v", home, config, data)
		}
		config, data = nativeDirectoriesAt(&home, musePtr("relative/config"), musePtr(""))
		if config == nil || *config != wantConfig || data == nil || *data != wantData {
			t.Fatalf("%q: got %v, %v", home, config, data)
		}
	}
	directory := t.TempDir()
	config := filepath.Join(directory, "custom-config")
	data := filepath.Join(directory, "custom-data")
	resolvedConfig, resolvedData := nativeDirectoriesAt(nil, &config, &data)
	if resolvedConfig == nil || *resolvedConfig != config {
		t.Fatalf("got %v", resolvedConfig)
	}
	if resolvedData == nil || *resolvedData != data {
		t.Fatalf("got %v", resolvedData)
	}
	got := sessionsRootAt(rustJoinPath(config, "muse"), resolvedConfig, resolvedData)
	if got == nil || *got != rustJoinPath(data, "muse/sessions") {
		t.Fatalf("got %v", got)
	}
	if config, data := nativeDirectoriesAt(nil, musePtr("relative"), nil); config != nil || data != nil {
		t.Fatalf("got %v, %v", config, data)
	}
}

func TestDiscoversOnlyTopLevelDatedSessionsAndKeepsFileKeys(t *testing.T) {
	root := t.TempDir()
	path := museWrite(t, root, "2026/09/08/session-1/session.jsonl", nil)
	for _, relative := range []string{
		"2026/09/08/session-1/subagent/child/session.jsonl",
		"2026/09/08/session-1/other.jsonl",
		"2026/9/08/session-2/session.jsonl",
		"2026/13/08/session-2/session.jsonl",
		"2026/02/30/session-2/session.jsonl",
		"202x/09/08/session-2/session.jsonl",
		"2026/09/08/invalid id/session.jsonl",
		"session.jsonl",
	} {
		museWrite(t, root, relative, nil)
	}
	adapter := MuseInSessionsRoot(root)
	path, err := CanonicalizeAsRecorded(path)
	if err != nil {
		t.Fatal(err)
	}
	found := adapter.Discover()
	if found.HadError {
		t.Fatal("discovery reported an error")
	}
	if !slices.Equal(found.Files, []string{path}) {
		t.Fatalf("got %v", found.Files)
	}
	store := adapter.Store()
	if store.HadError {
		t.Fatal("store reported an error")
	}
	if !slices.Equal(store.Files, found.Files) {
		t.Fatalf("got %v", store.Files)
	}
	if len(store.Keys) != 1 {
		t.Fatalf("got %v", store.Keys)
	}
	if store.Keys[0].Key != path {
		t.Fatalf("got %q", store.Keys[0].Key)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if store.Keys[0].Token != info.ModTime().UnixMilli() {
		t.Fatalf("got %d", store.Keys[0].Token)
	}
	parsed, err := adapter.ParseKey(store.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.ID != ShortID(store.Keys[0].Key) {
		t.Fatalf("got %q", parsed.ID)
	}
	if parsed.Path != path {
		t.Fatalf("got %q", parsed.Path)
	}
	scope, ok := adapter.ReconcileScope()
	if !ok || !strings.HasPrefix(store.Keys[0].Key, scope) {
		t.Fatalf("%q does not start with %q", store.Keys[0].Key, scope)
	}
}

func TestTranscriptGrowthUpdatesTheTokenWithoutChangingDirectoryMtime(t *testing.T) {
	directory := t.TempDir()
	path := museWrite(t, directory, "2026/09/08/session-1/session.jsonl", []any{museIntent(1, "intent-1", "initial prompt")})
	transcript, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer transcript.Close()
	initialMtime := time.UnixMilli(1_788_872_000_100)
	if err := os.Chtimes(path, time.Time{}, initialMtime); err != nil {
		t.Fatal(err)
	}
	directoryInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	directoryMtime := directoryInfo.ModTime()
	adapter := MuseInSessionsRoot(directory)
	before := adapter.Store()
	if before.HadError {
		t.Fatal("store reported an error")
	}
	if len(before.Keys) != 1 {
		t.Fatalf("got %v", before.Keys)
	}
	original, err := adapter.ParseKey(before.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if got := museTexts(original, RoleAssistant); len(got) != 0 {
		t.Fatalf("got %v", got)
	}

	answer := "new searchable transcript-growth beacon"
	line := museJSON(t, museRun(2, map[string]any{
		"kind": "assistant_message_committed", "message_id": "answer-1", "text": answer,
	}))
	if _, err := fmt.Fprintln(transcript, line); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, time.Time{}, initialMtime.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	after := adapter.Store()
	if after.HadError {
		t.Fatal("store reported an error")
	}
	if len(after.Keys) != 1 {
		t.Fatalf("got %v", after.Keys)
	}
	if before.Keys[0].Key != after.Keys[0].Key {
		t.Fatal("the file key stays stable")
	}
	if after.Keys[0].Token != before.Keys[0].Token+1 {
		t.Fatalf("got %d, before %d", after.Keys[0].Token, before.Keys[0].Token)
	}
	if before.Keys[0].Token/1000 != after.Keys[0].Token/1000 {
		t.Fatalf("got %d, %d", before.Keys[0].Token, after.Keys[0].Token)
	}
	modified, ok := adapter.ModifiedAt(after.Keys[0].Key)
	if !ok || modified.UnixMilli() != after.Keys[0].Token {
		t.Fatalf("got %v, %v", modified, ok)
	}
	directoryInfo, err = os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if !directoryInfo.ModTime().Equal(directoryMtime) {
		t.Fatalf("directory mtime moved: %v -> %v", directoryMtime, directoryInfo.ModTime())
	}
	refreshed, err := adapter.ParseKey(after.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.ID != original.ID {
		t.Fatalf("got %q, want %q", refreshed.ID, original.ID)
	}
	if got := museTexts(refreshed, RoleAssistant); !slices.Equal(got, []string{answer}) {
		t.Fatalf("got %v", got)
	}
}

func TestMissingRootsAreNormalButFailedWalksProtectReconciliation(t *testing.T) {
	directory := t.TempDir()
	missing := MuseInSessionsRoot(filepath.Join(directory, "missing"))
	if missing.Discover().HadError {
		t.Fatal("a missing root is not an error")
	}
	if missing.Store().HadError {
		t.Fatal("a missing root is not an error")
	}
	file := filepath.Join(directory, "not-a-directory")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	broken := MuseInSessionsRoot(file).Store()
	if !broken.HadError {
		t.Fatal("a root that is not a directory is an error")
	}
	if len(broken.Keys) != 0 {
		t.Fatalf("got %v", broken.Keys)
	}
}

func TestConfiguredScopesPreserveAliasesWhileScanningExcludesSymlinkEscapes(t *testing.T) {
	directory := t.TempDir()
	root := filepath.Join(directory, "real")
	native := museWrite(t, root, "2026/09/08/session-1/session.jsonl", nil)
	outside := filepath.Join(directory, "outside")
	escaped := museWrite(t, outside, "2026/09/08/session-2/session.jsonl", nil)
	symlinks := [][2]string{
		{filepath.Join(outside, "2026"), filepath.Join(root, "2025")},
		{filepath.Dir(escaped), filepath.Join(root, "2026/09/08/linked-session")},
	}
	for _, link := range symlinks {
		if err := core.InstallDirectoryLink(link[0], link[1]); err != nil {
			t.Fatal(err)
		}
	}
	linkedFile := filepath.Join(root, "2026/09/08/linked-file")
	if err := os.MkdirAll(linkedFile, 0o755); err != nil {
		t.Fatal(err)
	}
	// A file link out of the root. An ordinary Windows user can plant only a
	// hard link, which is the file itself under a second name and no escape,
	// so there the directory links above carry the case.
	if runtime.GOOS != "windows" {
		if err := os.Symlink(escaped, filepath.Join(linkedFile, "session.jsonl")); err != nil {
			t.Fatal(err)
		}
	}
	if err := core.InstallDirectoryLink(root, filepath.Join(directory, "alias")); err != nil {
		t.Fatal(err)
	}
	original := MuseInSessionsRoot(root)
	canonicalAlias := MuseInSessionsRoot(filepath.Join(directory, "alias"))
	if !reflect.DeepEqual(museScope(original), museScope(canonicalAlias)) {
		t.Fatalf("%v != %v", museScope(original), museScope(canonicalAlias))
	}
	if !slices.Equal(canonicalAlias.Discover().Files, original.Discover().Files) {
		t.Fatalf("%v != %v", canonicalAlias.Discover().Files, original.Discover().Files)
	}
	alias := MuseInSessionsRoot(filepath.Join(directory, "alias")).KeepConfiguredPaths()
	originalRoot, originalOK := original.Root()
	aliasRoot, aliasOK := alias.Root()
	if originalRoot != aliasRoot || originalOK != aliasOK {
		t.Fatalf("%q != %q", originalRoot, aliasRoot)
	}
	if reflect.DeepEqual(museScope(original), museScope(alias)) {
		t.Fatalf("%v == %v", museScope(original), museScope(alias))
	}
	aliasPath := filepath.Join(directory, "alias/2026/09/08/session-1/session.jsonl")
	if got := alias.Discover().Files; !slices.Equal(got, []string{aliasPath}) {
		t.Fatalf("got %v", got)
	}
	if scope, ok := alias.ReconcileScope(); !ok || !strings.HasPrefix(aliasPath, scope) {
		t.Fatalf("%q does not start with %q", aliasPath, scope)
	}
	aliasCanonical, err := core.EvalSymlinks(aliasPath)
	if err != nil {
		t.Fatal(err)
	}
	nativeCanonical, err := core.EvalSymlinks(native)
	if err != nil {
		t.Fatal(err)
	}
	if aliasCanonical != nativeCanonical {
		t.Fatalf("%q != %q", aliasCanonical, nativeCanonical)
	}
	if alias.Discover().HadError {
		t.Fatal("the alias walk reported an error")
	}
	if _, err := alias.Parse(filepath.Join(linkedFile, "session.jsonl")); err == nil {
		t.Fatal("a symlinked session file must not parse")
	}
}

func museScope(adapter *Muse) *string {
	scope, ok := adapter.ReconcileScope()
	if !ok {
		return nil
	}
	return &scope
}

func TestPartialWalkStillReturnsReadableSessions(t *testing.T) {
	directory := t.TempDir()
	path := museWrite(t, directory, "2026/09/08/session-1/session.jsonl", nil)
	blocked := filepath.Join(directory, "2026/10")
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0o0); err != nil {
		t.Fatal(err)
	}
	_, readErr := os.ReadDir(blocked)
	denied := readErr != nil
	store := MuseInSessionsRoot(directory).Store()
	if err := os.Chmod(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	canonical, err := CanonicalizeAsRecorded(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.Files, []string{canonical}) {
		t.Fatalf("got %v", store.Files)
	}
	if denied && !store.HadError {
		t.Fatal("an unreadable directory must mark the listing partial")
	}
}

func TestIndexesActiveConversationMetadataAndDeduplicatesCommits(t *testing.T) {
	directory := t.TempDir()
	records := []any{
		museRecord(1, "runtime.session.metadata", map[string]any{"kind": "metadata", "record": map[string]any{"workspace_root": "/old"}}),
		museIntent(2, "intent-1", "continue"),
		museIntent(3, "intent-1", "continue"),
		museRecord(4, "runtime.user_intent.materialized", map[string]any{"intent_id": "intent-1", "outcome": map[string]any{"run_id": "run-1"}}),
		museRun(5, map[string]any{"kind": "assistant_message_committed", "message_id": "answer-1", "text": "hello back"}),
		museRun(6, map[string]any{"kind": "assistant_message_committed", "message_id": "answer-1", "text": "hello back"}),
		museIntent(7, "intent-2", "continue"),
		museRecord(8, "runtime.session.metadata", map[string]any{"kind": "metadata", "record": map[string]any{"workspace_root": "/work"}}),
		museRecord(9, "session.name.changed", map[string]any{"new_name": "Old title"}),
		museRecord(10, "session.name.changed", map[string]any{"new_name": "Native title"}),
		museRun(11, map[string]any{"kind": "started"}),
	}
	path := museWrite(t, directory, "session-1/session.jsonl", records)
	session, err := MuseDefault().Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Tool != "muse" {
		t.Fatalf("got %q", session.Tool)
	}
	if session.Project != "/work" {
		t.Fatalf("got %q", session.Project)
	}
	if session.Title != "Native title" {
		t.Fatalf("got %q", session.Title)
	}
	if session.Subagent {
		t.Fatal("a Muse session is never a subagent")
	}
	if got := museTexts(session, RoleUser); !slices.Equal(got, []string{"continue", "continue"}) {
		t.Fatalf("got %v", got)
	}
	if got := museTexts(session, RoleAssistant); !slices.Equal(got, []string{"hello back"}) {
		t.Fatalf("got %v", got)
	}
	if session.Started == nil || session.Started.UnixMicro() != museTestTime+1 {
		t.Fatalf("got %v", session.Started)
	}
	if session.Ended == nil || session.Ended.UnixMicro() != museTestTime+11 {
		t.Fatalf("got %v", session.Ended)
	}
	if ts := session.Messages[0].Ts; ts == nil || ts.UnixMicro() != museTestTime+2 {
		t.Fatalf("got %v", ts)
	}
	if ts := session.Messages[1].Ts; ts == nil || ts.UnixMicro() != museTestTime+5 {
		t.Fatalf("got %v", ts)
	}
}

func TestRetainedFramesFlattenBothChildEncodingsWithoutProjectPollution(t *testing.T) {
	directory := t.TempDir()
	child := museIntent(1, "intent-1", "inside the frame")
	foreign := museIntent(20, "foreign", "foreign stream")
	foreign["stream"].(map[string]any)["id"] = "child-session"
	records := []any{
		museFrame(t, []any{
			child,
			foreign,
			museRecord(21, "runtime.session.metadata", map[string]any{"record": map[string]any{"workspace_root": "/wrong"}}),
		}),
		museRecord(2, "runtime.session.metadata", map[string]any{"record": map[string]any{"workspace_root": "/work"}}),
		child,
		map[string]any{
			"retained_frame": "permission", "frame_schema_version": 1,
			"children_json": museJSON(t, []any{
				map[string]any{"record_json": "bad json"},
				map[string]any{"record_json": museJSON(t, museRun(3, map[string]any{"kind": "assistant_message_committed", "message_id": "answer", "text": "retained answer"}))},
				map[string]any{"record_json": nil},
			}),
		},
	}
	path := museWrite(t, directory, "session-1/session.jsonl", records)
	session, err := MuseDefault().Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != "/work" {
		t.Fatalf("got %q", session.Project)
	}
	if session.Title != "inside the frame" {
		t.Fatalf("got %q", session.Title)
	}
	if got := museTexts(session, RoleUser); !slices.Equal(got, []string{"inside the frame"}) {
		t.Fatalf("got %v", got)
	}
	if got := museTexts(session, RoleAssistant); !slices.Equal(got, []string{"retained answer"}) {
		t.Fatalf("got %v", got)
	}
}

func TestToolBatchesKeepStructuredCallsResultsPathsAndRedactAllText(t *testing.T) {
	directory := t.TempDir()
	secret := "sk-abcdefghijklmnopqrstuvwxyz123456789012345678901234567890"
	records := []any{
		museIntent(1, "intent", "fix "+secret),
		museRecord(2, "session.name.changed", map[string]any{"new_name": "title " + secret}),
		museRun(3, map[string]any{"kind": "assistant_tool_calls_committed", "message_id": "tools", "tool_calls": []any{
			map[string]any{"id": "provider-id", "call_id": "call-1", "name": "write_file", "args": museJSON(t, map[string]any{"path": "src/lib.rs", "content": secret})},
			map[string]any{"call_id": "call-2", "name": "edit_file", "args": map[string]any{"path": "src/lib.rs", "replacement": secret}},
			map[string]any{"call_id": "call-3", "name": "read_file", "args": map[string]any{"path": "read-only.rs"}},
			map[string]any{"call_id": "call-4", "name": "bash", "args": "malformed arguments"},
		}}),
		museRun(4, map[string]any{"kind": "tool_result_batch_committed", "batch_id": "batch", "results": []any{
			map[string]any{"tool_call_id": "call-1", "tool_call_index": 0, "text": "saved " + secret},
			map[string]any{"tool_call_id": "call-2", "text": "failed", "is_error": true},
			map[string]any{"tool_call_id": "call-3", "text": strings.Repeat("x", 20_000)},
		}}),
		museRun(5, map[string]any{"kind": "assistant_message_committed", "message_id": "answer", "text": "done " + secret}),
	}
	path := museWrite(t, directory, "session-1/session.jsonl", records)
	adapter := MuseDefault()
	raw, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(museSessionJSON(t, raw), secret) {
		t.Fatal("the secret survived in the session")
	}
	event, ok := raw.Messages[1].Tool.(*ToolEventPart)
	if !ok {
		t.Fatal("structured call missing")
	}
	call, ok := event.Part.(ToolPartCall)
	if !ok {
		t.Fatal("structured call missing")
	}
	if call.Call.ID == nil || *call.Call.ID != "call-1" {
		t.Fatalf("got %v", call.Call.ID)
	}
	if got := jsIndex(call.Call.Args, "path"); got != "src/lib.rs" {
		t.Fatalf("got %v", got)
	}
	anyError := false
	for _, message := range raw.Messages {
		if part, ok := message.Tool.(*ToolEventPart); ok {
			if result, ok := part.Part.(ToolPartResult); ok && result.Result.IsError {
				anyError = true
			}
		}
	}
	if !anyError {
		t.Fatal("no result is marked as an error")
	}
	folded, err := ParseSession(adapter, path)
	if err != nil {
		t.Fatal(err)
	}
	var summaries []*ToolSummary
	for _, message := range folded.Messages {
		if summary, ok := message.Tool.(*ToolEventSummary); ok {
			summaries = append(summaries, &summary.Summary)
		}
	}
	if len(summaries) != 4 {
		t.Fatalf("got %d summaries", len(summaries))
	}
	if summaries[0].Name != "write_file" {
		t.Fatalf("got %q", summaries[0].Name)
	}
	if summaries[0].Output == nil || !strings.HasPrefix(*summaries[0].Output, "saved ") {
		t.Fatalf("got %v", summaries[0].Output)
	}
	if summaries[1].IsError == nil || !*summaries[1].IsError {
		t.Fatalf("got %v", summaries[1].IsError)
	}
	if summaries[2].Output == nil || len(*summaries[2].Output) > 8192 {
		t.Fatalf("got %v", summaries[2].Output)
	}
}

func TestMalformedUnknownRecordsAndTruncatedTailPreserveValidTurns(t *testing.T) {
	directory := t.TempDir()
	unknown := museIntent(1, "unknown", "unsupported envelope")
	unknown["schema_version"] = 99
	future := museIntent(2, "future", "unsupported payload")
	future["payload_schema_version"] = 99
	records := []any{
		nil,
		"scalar",
		[]any{},
		map[string]any{"payload": map[string]any{}},
		unknown,
		future,
		museRecord(3, "future.payload", map[string]any{"text": "unknown"}),
		museRecord(4, "runtime.user_intent.accepted", map[string]any{"intent_id": "intent"}),
		museIntent(5, "intent", "valid user"),
		museRun(6, map[string]any{"kind": "assistant_message_committed", "message_id": "answer", "text": false}),
		museRun(7, map[string]any{"kind": "assistant_message_committed", "message_id": "answer", "text": "valid answer"}),
		map[string]any{"retained_frame": "broken", "frame_schema_version": 1, "children": 42},
		map[string]any{"retained_frame": "future", "frame_schema_version": 99, "children": []any{}},
	}
	path := museWrite(t, directory, "session-1/session.jsonl", records)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(file, "not json"); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprint(file, "{\"schema_version\":1,"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	session, err := MuseDefault().Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := museTexts(session, RoleUser); !slices.Equal(got, []string{"valid user"}) {
		t.Fatalf("got %v", got)
	}
	if got := museTexts(session, RoleAssistant); !slices.Equal(got, []string{"valid answer"}) {
		t.Fatalf("got %v", got)
	}
	if session.Title != "valid user" {
		t.Fatalf("got %q", session.Title)
	}
}

func TestIntentFallbacksAndIdlessRepeatedPromptsPreserveDistinctTurns(t *testing.T) {
	directory := t.TempDir()
	records := []any{
		museRecord(1, "runtime.user_intent.accepted", map[string]any{"refill_blocks": []any{
			map[string]any{"type": "image", "text": "ignore"}, map[string]any{"type": "text", "text": "refill"},
		}}),
		museRecord(2, "runtime.user_intent.accepted", map[string]any{"prompt": "continue"}),
		museRecord(3, "runtime.user_intent.accepted", map[string]any{"text": "continue"}),
		museRecord(4, "runtime.user_intent.accepted", map[string]any{
			"model_messages": []any{map[string]any{"content": []any{
				map[string]any{"kind": "text", "text": "first"}, map[string]any{"type": "text", "text": "second"},
			}}},
			"prompt": "ignore fallback",
		}),
	}
	path := museWrite(t, directory, "session-1/session.jsonl", records)
	session, err := MuseDefault().Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"refill", "continue", "continue", "first\nsecond"}
	if got := museTexts(session, RoleUser); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestRetainedFrameDepthAndDecodeBudgetsAreBounded(t *testing.T) {
	child := museIntent(1, "intent", "bounded")
	var nested any = child
	for i := 0; i < 10; i++ {
		nested = museFrame(t, []any{nested})
	}
	emitted := 0
	count := func(any, bool) { emitted++ }
	museFlatten(museValue(t, nested), false, 0, &museFrameBudget{bytes: 1_000_000, records: 100}, count)
	if emitted != 0 {
		t.Fatalf("got %d", emitted)
	}
	museFlatten(museValue(t, museFrame(t, []any{child})), false, 0, &museFrameBudget{bytes: 1, records: 100}, count)
	if emitted != 0 {
		t.Fatalf("got %d", emitted)
	}
	museFlatten(museValue(t, museFrame(t, []any{child, child})), false, 0, &museFrameBudget{bytes: 1_000_000, records: 2}, count)
	if emitted != 1 {
		t.Fatalf("got %d", emitted)
	}
}

func TestLargeSessionsUseBoundedUtilWindows(t *testing.T) {
	directory := t.TempDir()
	records := []any{museIntent(1, "start", "first prompt")}
	for sequence := uint64(2); sequence < 20; sequence++ {
		records = append(records, museRun(sequence, map[string]any{"kind": "padding", "text": strings.Repeat("x", 1000)}))
	}
	records = append(records, museIntent(20, "end", "latest prompt"))
	path := museWrite(t, directory, "session-1/session.jsonl", records)
	var parsed *Session
	var err error
	museWindow(&[3]uint64{1024, 1024, 1024}, func() { parsed, err = MuseDefault().Parse(path) })
	if err != nil {
		t.Fatal(err)
	}
	if got := museTexts(parsed, RoleUser); !slices.Equal(got, []string{"first prompt", "latest prompt"}) {
		t.Fatalf("got %v", got)
	}
}

func TestWindowedSessionsKeepLastNativeWorkspaceAndBothWriteFamilies(t *testing.T) {
	directory := t.TempDir()
	workspace := func(sequence uint64, cwd string) map[string]any {
		return museRecord(sequence, "runtime.session.metadata", map[string]any{"record": map[string]any{"workspace_root": cwd}})
	}
	foreign := workspace(7, "/foreign")
	foreign["stream"].(map[string]any)["id"] = "foreign"
	records := []any{
		workspace(1, "/head"),
		museIntent(2, "head", "initial prompt"),
		museRun(3, map[string]any{"kind": "assistant_tool_calls_committed", "tool_calls": []any{
			map[string]any{"name": "edit_file", "args": map[string]any{"file_path": "edit  "}, "call_id": "edit"},
		}}),
		museRun(4, map[string]any{
			"kind": "alternate_tool_call", "tool_name": "rename_file",
			"input": "{\"nested\":[{\"targetPath\":\"sk-proj-abcdefghijklmnopqrstuvwxyz0123456789 \"}]}",
		}),
		museRun(5, map[string]any{"kind": "tool_call_started", "name": "read_or_write", "args": map[string]any{"path": "read"}}),
		workspace(6, "/middle/final  "),
		foreign,
		museFrame(t, []any{workspace(9, "/retained")}),
		workspace(10, " "),
		museIntent(11, "tail", "final prompt"),
	}
	path := museWrite(t, directory, "session-1/session.jsonl", records)
	adapter := MuseInSessionsRoot(directory)
	for _, window := range []*[3]uint64{nil, {400, 400, 400}} {
		var session *Session
		var err error
		museWindow(window, func() { session, err = adapter.Parse(path) })
		if err != nil {
			t.Fatal(err)
		}
		if session.RawCwd == nil || *session.RawCwd != "/middle/final  " {
			t.Fatalf("got %v", session.RawCwd)
		}
		want := []string{"edit  ", "sk-proj-abcdefghijklmnopqrstuvwxyz0123456789 "}
		if !slices.Equal(session.OperationalEditedPaths, want) {
			t.Fatalf("got %q, want %q", session.OperationalEditedPaths, want)
		}
		if session.CompactedPrefix {
			t.Fatal("a Muse session has no compacted prefix")
		}
	}
}

func TestWindowedSessionsKeepOmittedEditProvenanceWithoutGrowingMessages(t *testing.T) {
	directory := t.TempDir()
	tool := func(sequence uint64, id, path string) map[string]any {
		return museRun(sequence, map[string]any{
			"kind": "assistant_tool_calls_committed", "tool_calls": []any{map[string]any{
				"call_id": id, "name": "edit_file", "args": map[string]any{"path": path, "replacement": "updated"},
			}},
		})
	}
	foreign := tool(6, "foreign-call", "foreign.rs")
	foreign["stream"].(map[string]any)["id"] = "child-session"
	records := []any{
		museIntent(1, "first", "first prompt"),
		museFrame(t, []any{tool(2, "retained-call", "head.rs")}),
		museRun(3, map[string]any{"kind": "padding", "text": strings.Repeat("x", 5000)}),
		museIntent(4, "middle", "omitted middle conversation"),
		museFrame(t, []any{tool(5, "omitted-call", "middle.rs"), foreign}),
		museRun(7, map[string]any{"kind": "tool_result_batch_committed", "results": []any{map[string]any{
			"tool_call_id": "omitted-call", "text": strings.Repeat("omitted output", 100),
		}}}),
		museRun(8, map[string]any{"kind": "padding", "text": strings.Repeat("x", 5000)}),
		museRun(9, map[string]any{"kind": "assistant_message_committed", "message_id": "latest", "text": "latest answer"}),
		museIntent(10, "last", "latest prompt"),
	}
	path := museWrite(t, directory, "session-1/session.jsonl", records)
	adapter := MuseDefault()
	full, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	var windowLines []string
	var windowed bool
	var windowErr error
	var parsed *Session
	var parseErr error
	museWindow(&[3]uint64{2048, 2048, 2048}, func() {
		windowLines, windowed, windowErr = SessionLines(path)
		parsed, parseErr = adapter.Parse(path)
	})
	if windowErr != nil {
		t.Fatal(windowErr)
	}
	if !windowed {
		t.Fatal("the session was not windowed")
	}
	for _, line := range windowLines {
		if strings.Contains(line, "middle.rs") {
			t.Fatal("the window kept the omitted middle")
		}
	}
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	if len(parsed.Messages) != 4 {
		t.Fatalf("got %d messages", len(parsed.Messages))
	}
	if len(parsed.Messages) >= len(full.Messages) {
		t.Fatalf("%d windowed messages, %d full", len(parsed.Messages), len(full.Messages))
	}
	if got := museTexts(parsed, RoleUser); !slices.Equal(got, []string{"first prompt", "latest prompt"}) {
		t.Fatalf("got %v", got)
	}
	if got := museTexts(parsed, RoleAssistant); !slices.Equal(got, []string{"latest answer"}) {
		t.Fatalf("got %v", got)
	}
	var calls []ToolCall
	for _, message := range parsed.Messages {
		if part, ok := message.Tool.(*ToolEventPart); ok {
			if call, ok := part.Part.(ToolPartCall); ok {
				calls = append(calls, call.Call)
			}
		}
	}
	if len(calls) != 1 {
		t.Fatalf("the head's retained call is not duplicated by the provenance pass: got %d calls", len(calls))
	}
	if calls[0].ID == nil || *calls[0].ID != "retained-call" {
		t.Fatalf("got %v", calls[0].ID)
	}
}
