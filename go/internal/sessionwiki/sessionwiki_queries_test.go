// Tests of the queries and restore half of mj-sessionwiki/src/sessionwiki.rs:
// continuing an indexed session, the resume and history listings, text
// search, transcript previews and restoring a transcript as a snapshot.

package sessionwiki

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// skipWhileQueryDependenciesUnported is deferred by a test that goes through
// a module another part of the Go port is still filling in (package
// brokksessionwiki, or this package's top_level, transcript_grep,
// search_query, indexed_messages and history modules): a stub's "unported"
// panic skips the test with that reason instead of failing it, and every
// other panic goes on. A panic from sessionwiki.rs itself is never skipped.
// Once a body exists, the test runs in full.
func skipWhileQueryDependenciesUnported(t testing.TB) {
	recovered := recover()
	if recovered == nil {
		return
	}
	if message, ok := recovered.(string); ok {
		for _, prefix := range []string{
			"unported: brokk-sessionwiki ",
			"unported: mj-sessionwiki/src/sessionwiki/top_level.rs ",
			"unported: mj-sessionwiki/src/sessionwiki/transcript_grep.rs ",
			"unported: mj-sessionwiki/src/sessionwiki/search_query.rs ",
			"unported: mj-sessionwiki/src/sessionwiki/indexed_messages.rs ",
			"unported: mj-sessionwiki/src/sessionwiki/history.rs ",
			"unported: mj-sessionwiki/src/sessionwiki/search_history.rs ",
		} {
			if strings.HasPrefix(message, prefix) {
				t.Skipf("needs a module not yet ported: %s", message)
			}
		}
	}
	panic(recovered)
}

// The dispatch `mj resume --wiki` takes, over rows built by hand: the branch
// has to be right without an index behind it.

func TestAClaudeCodeRowIsImportedWithTheUUIDFromItsPath(t *testing.T) {
	path := "/home/user/.claude/projects/-home-user-app/7f3a1c20-0b11-4a55-9e0d-2c8a5d6f1b44.jsonl"
	got, err := WikiContinuationOf("abc123", "claude-code", path, false)
	if err != nil {
		t.Fatal(err)
	}
	want := WikiContinuationImport{
		Harness:         core.HarnessKindClaude,
		NativeSessionID: "7f3a1c20-0b11-4a55-9e0d-2c8a5d6f1b44",
	}
	if got != want {
		t.Errorf("continuation = %#v, want %#v", got, want)
	}
}

// A Codex rollout's file name is a timestamp and the thread UUID, so the stem
// alone is not the id `mj import codex --session` takes.
func TestACodexRowPreservesLiteralSourceAndArchivedRolloutIDs(t *testing.T) {
	directory := t.TempDir()
	id := "7F3A1C20-0B11-4A55-9E0D-2C8A5D6F1B44"
	path := filepath.Join(directory, fmt.Sprintf("rollout-2026-09-18T09-15-00-%s.jsonl", id))
	fromID := func(id string) WikiContinuation {
		return WikiContinuationImport{Harness: core.HarnessKindCodex, NativeSessionID: id}
	}
	for _, path := range []string{path, strings.TrimSuffix(path, ".jsonl") + ".jsonl.zst"} {
		got, err := WikiContinuationOf("abc123", "codex", path, false)
		if err != nil {
			t.Fatal(err)
		}
		if got != fromID(id) {
			t.Errorf("continuation of %s = %#v, want %#v", path, got, fromID(id))
		}
	}
	if err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"id":"Literal-ID","session_id":"parent"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := WikiContinuationOf("abc123", "codex", path, false)
	if err != nil {
		t.Fatal(err)
	}
	if got != fromID("Literal-ID") {
		t.Errorf("continuation = %#v, want %#v", got, fromID("Literal-ID"))
	}
}

func TestSearchableNativeRowsWithoutAnImportableSourceCannotContinue(t *testing.T) {
	for _, row := range []struct{ tool, path, reason string }{
		{"antigravity", "/home/.gemini/antigravity/brain/ID", "Antigravity IDE"},
		{"dsh", "/home/.dsh/sessions/project/ID", "DSH CLI store"},
		{"opencode", "/home/opencode/storage/session/project/ID.json", "migrating"},
	} {
		_, err := WikiContinuationOf("abc123", row.tool, row.path, false)
		if err == nil {
			t.Fatalf("%s: expected an error", row.tool)
		}
		if !strings.Contains(err.Error(), row.reason) {
			t.Errorf("%s: %v does not contain %q", row.tool, err, row.reason)
		}
	}
	path := "/home/user/.codex/thread_history_1.sqlite\x1f7F3A1C20-0B11-4A55-9E0D-2C8A5D6F1B44"
	_, err := WikiContinuationOf("abc123", "codex", path, false)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "only import Codex sessions with a rollout log") {
		t.Errorf("%v does not name the missing rollout log", err)
	}
}

// queryTestInsertMessage adds one message to the index's cache and to its
// full-text table, as the indexer does.
func queryTestInsertMessage(t testing.TB, conn *store.Connection, sessionID, role, text string) {
	t.Helper()
	result, err := conn.Exec("INSERT INTO messages(session_id, role, text) VALUES (?1, ?2, ?3)", sessionID, role, text)
	if err != nil {
		t.Fatalf("insert a message: %v", err)
	}
	rowID, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("read the message's row id: %v", err)
	}
	if _, err := conn.Exec("INSERT INTO msgs(rowid, text) VALUES (?1, ?2)", rowID, text); err != nil {
		t.Fatalf("index a message: %v", err)
	}
}

// queryTestSetKind is `UPDATE files SET kind`: main or sub-agent.
func queryTestSetKind(t testing.TB, conn *store.Connection, sessionID, kind string) {
	t.Helper()
	if _, err := conn.Exec("UPDATE files SET kind = ?2 WHERE session_id = ?1", sessionID, kind); err != nil {
		t.Fatalf("set the session kind: %v", err)
	}
}

// queryTestIDs is the sorted ids query_rows_for_test returns.
func queryTestIDs(t testing.TB, query string, limit int, includeToolMatches bool) []string {
	t.Helper()
	rows, err := queryRowsForTest(query, limit, includeToolMatches)
	if err != nil {
		t.Fatalf("query the index: %v", err)
	}
	ids := []string{}
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	return ids
}

func assertIDs(t testing.TB, got []string, want ...string) {
	t.Helper()
	if got == nil {
		got = []string{}
	}
	if want == nil {
		want = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("ids = %q, want %q", got, want)
	}
}

func TestQueryRowsStopsWhenItsContextIsCancelled(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)
	TagsTestingIndexRow(t, connection, "listed", mjolnirTool)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := QueryRows(ctx, "listed", 10, sessionMembership(nil), nil, nil, true, false, false, "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("QueryRows with a cancelled context = %v, want context.Canceled", err)
	}
	visibility := newQueryVisibilityContext(ctx, &topLevelSnapshot{}, mjimport.NewNativeScanCache())
	if _, err := queryRowsFrom(ctx, connection, "", 10, sessionMembership(nil), true, false, visibility); !errors.Is(err, context.Canceled) {
		t.Fatalf("queryRowsFrom with a cancelled context = %v, want context.Canceled", err)
	}
	if _, err := queryRowsTabbedFrom(ctx, connection, "", 10, nil, nil, false, false, client.WikiSearchTabSuspended, visibility, sessionMembership(nil)); !errors.Is(err, context.Canceled) {
		t.Fatalf("queryRowsTabbedFrom with a cancelled context = %v, want context.Canceled", err)
	}
}

func TestListingSessionsWorksWhileTheTokenizerMigratesButSearchingAsksToRetry(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)
	TagsTestingIndexRow(t, connection, "listed", mjolnirTool)
	if _, err := brokksessionwiki.SetTokenizerSpec(connection, "trigram"); err != nil {
		t.Fatal(err)
	}
	snapshot := topLevelSnapshot{}
	cache := mjimport.NewNativeScanCache()
	visibility := newQueryVisibility(&snapshot, cache)
	rows, err := queryRowsFrom(t.Context(), connection, "", 10, sessionMembership(nil), true, false, visibility)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Errorf("listed %d rows, want 1", len(rows))
	}
	_, err = queryRowsFrom(t.Context(), connection, "listed", 10, sessionMembership(nil), true, false, visibility)
	if err == nil {
		t.Fatal("searching while the tokenizer migrates must fail")
	}
	if !strings.Contains(err.Error(), "retry shortly") {
		t.Errorf("%v does not ask to retry", err)
	}
}

// indexedSession is Rust's `indexed`: a Mjolnir session with the given
// messages.
func indexedSession(messages ...queryTestMessage) *brokksessionwiki.Session {
	started := time.UnixMilli(1_700_000_000_000).UTC()
	session := &brokksessionwiki.Session{
		ID:       "0123456789abcdef0123456789abcdef",
		Tool:     "mjolnir",
		Path:     "/sessions/0123456789abcdef0123456789abcdef",
		Project:  "/home/dev/project",
		Started:  &started,
		Title:    "the archived session",
		Subagent: false,
	}
	for _, message := range messages {
		session.Messages = append(session.Messages, brokksessionwiki.Message{Role: message.role, Text: message.text})
	}
	return session
}

// queryTestMessage is one (role, text) pair of Rust's `indexed` argument.
type queryTestMessage struct {
	role brokksessionwiki.Role
	text string
}

func TestGoldenWikiResumePreviewSearch(t *testing.T) {
	defer skipWhileQueryDependenciesUnported(t)
	var out strings.Builder
	response := func(label string, transcript client.WikiHitTranscript) {
		pretty, err := core.SerdeJSONPretty(transcript)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "=== %s (%d preview blocks) ===\n", label, len(transcript.Blocks))
		fmt.Fprintf(&out, "%s\n", pretty)
	}

	caseInsensitive := indexedSession(
		queryTestMessage{brokksessionwiki.RoleUser, "Make the Tests green"},
		queryTestMessage{brokksessionwiki.RoleAssistant, "the tests are green now"},
	)
	response("case-insensitive query with user and assistant hits", hitTranscript(caseInsensitive, "TESTS", 0, 4_000))

	toolOnlyAndAssistant := indexedSession(
		queryTestMessage{brokksessionwiki.RoleUser, "make it build"},
		queryTestMessage{brokksessionwiki.RoleTool, "cargo build --needle"},
		queryTestMessage{brokksessionwiki.RoleAssistant, "it builds"},
	)
	response("query found only in tool output", hitTranscript(toolOnlyAndAssistant, "needle", 1, 4_000))
	response("tool context beside an assistant hit", hitTranscript(toolOnlyAndAssistant, "builds", 1, 4_000))

	core.AssertGolden(t, "testdata", "wiki-resume-preview-search", out.String())
}

// Context messages come back around each hit, with the gap between two
// groups counted rather than silently closed.
func TestTranscriptHitsKeepsContextAndMarksOmissions(t *testing.T) {
	defer skipWhileQueryDependenciesUnported(t)
	session := indexedSession(
		queryTestMessage{brokksessionwiki.RoleUser, "zero"},
		queryTestMessage{brokksessionwiki.RoleAssistant, "one needle one"},
		queryTestMessage{brokksessionwiki.RoleTool, "two"},
		queryTestMessage{brokksessionwiki.RoleUser, "three"},
		queryTestMessage{brokksessionwiki.RoleAssistant, "four"},
		queryTestMessage{brokksessionwiki.RoleTool, "five"},
		queryTestMessage{brokksessionwiki.RoleUser, "six needle six"},
		queryTestMessage{brokksessionwiki.RoleAssistant, "seven"},
		queryTestMessage{brokksessionwiki.RoleUser, "eight"},
	)

	found := hitTranscript(session, "needle", 1, 4_000)

	type shownBlock struct {
		role          string
		text          string
		omittedBefore int
	}
	var shown []shownBlock
	for _, block := range found.Blocks {
		shown = append(shown, shownBlock{block.Role, block.Text, block.OmittedBefore})
	}
	want := []shownBlock{
		{"user", "zero", 0},
		{"assistant", "one needle one", 0},
		{"tool", "two", 0},
		{"tool", "five", 2},
		{"user", "six needle six", 0},
		{"assistant", "seven", 0},
	}
	if !slices.Equal(shown, want) {
		t.Errorf("blocks = %v, want %v", shown, want)
	}
	if found.OmittedAfter != 1 {
		t.Errorf("omitted after = %d, want 1: the last message is not shown", found.OmittedAfter)
	}
	if len(found.Blocks[0].Hits) != 0 {
		t.Errorf("context has no hits, got %v", found.Blocks[0].Hits)
	}
}

// A long message is cut down to the caller's budget around its first hit,
// not from the start, so the match is always in what comes back.
func TestTranscriptHitsWindowKeepsTheFirstHit(t *testing.T) {
	defer skipWhileQueryDependenciesUnported(t)
	filler := strings.Repeat("x", 4_000)
	session := indexedSession(queryTestMessage{brokksessionwiki.RoleUser, fmt.Sprintf("%s needle %s", filler, filler)})

	found := hitTranscript(session, "needle", 0, 100)

	block := found.Blocks[0]
	if !block.Truncated {
		t.Error("the long message must be truncated")
	}
	if count := len([]rune(block.Text)); count != 100 {
		t.Errorf("text has %d characters, want 100", count)
	}
	if len(block.Hits) != 1 {
		t.Fatalf("the windowed text keeps its hit: got %d hits", len(block.Hits))
	}
	start, end := block.Hits[0][0], block.Hits[0][1]
	if block.Text[start:end] != "needle" {
		t.Errorf("hit text = %q, want needle", block.Text[start:end])
	}
	if start < 20 {
		t.Errorf("the window keeps lead-in before the hit, got %d", start)
	}
}

// Compaction attaches assistant and tool items to the open turn, so an index
// that starts mid-conversation must not produce a snapshot whose first item
// has no turn to join.
func TestMessagesBeforeTheFirstPromptAreDropped(t *testing.T) {
	snapshot, err := snapshotOf(indexedSession(
		queryTestMessage{brokksessionwiki.RoleAssistant, "still working"},
		queryTestMessage{brokksessionwiki.RoleUser, "carry on"},
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Transcript) != 1 {
		t.Fatalf("transcript has %d items, want 1", len(snapshot.Transcript))
	}
	if snapshot.Transcript[0].Position != 1 {
		t.Errorf("position = %d, want 1", snapshot.Transcript[0].Position)
	}
	if err := snapshot.Validate(); err != nil {
		t.Errorf("the snapshot must validate: %v", err)
	}

	_, err = snapshotOf(indexedSession(queryTestMessage{brokksessionwiki.RoleAssistant, "nobody asked"}))
	if err == nil {
		t.Fatal("a session with no prompt cannot be restored")
	}
	if !strings.Contains(err.Error(), "no prompt") {
		t.Errorf("a session with no prompt cannot be restored: %v", err)
	}
	// `mj sessions --session` offers a restore by the same rule.
	if hasPrompt(indexedSession(queryTestMessage{brokksessionwiki.RoleAssistant, "nobody asked"})) {
		t.Error("an assistant message is no prompt")
	}
	if !hasPrompt(indexedSession(queryTestMessage{brokksessionwiki.RoleUser, "carry on"})) {
		t.Error("a user message is a prompt")
	}
}

// A Mjolnir row carries the target, profile and harness the sync stored in
// the index; a row from another tool carries none, because only Mjolnir
// writes those tags.
func TestQueryRowsReturnsTheIndexedTargetProfileAndHarness(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)
	TagsTestingIndexRow(t, connection, "mj-session", mjolnirTool)
	TagsTestingIndexRow(t, connection, "codex-session", "codex")
	target, profile, harness := "Prod-Box", "codex-Main", "codex"
	if err := TagsWrite(connection, "mj-session", &MjTags{Target: &target, Profile: &profile, Harness: &harness}); err != nil {
		t.Fatalf("write the session metadata: %v", err)
	}

	rows, err := queryRowsForTest("", 10, false)
	if err != nil {
		t.Fatalf("query the index: %v", err)
	}
	findRow := func(id string) *client.WikiRow {
		for i := range rows {
			if rows[i].ID == id {
				return &rows[i]
			}
		}
		return nil
	}
	mjolnir := findRow("mj-session")
	if mjolnir == nil {
		t.Fatal("the Mjolnir row is returned")
	}
	for name, field := range map[string]struct {
		got  *string
		want string
	}{"target": {mjolnir.Target, "Prod-Box"}, "profile": {mjolnir.Profile, "codex-Main"}, "harness": {mjolnir.Harness, "codex"}} {
		if field.got == nil || *field.got != field.want {
			t.Errorf("%s = %v, want %q", name, field.got, field.want)
		}
	}
	codex := findRow("codex-session")
	if codex == nil {
		t.Fatal("the Codex row is returned")
	}
	if codex.Target != nil || codex.Profile != nil || codex.Harness != nil {
		t.Errorf("a row from another tool carries no tags, got %v %v %v", codex.Target, codex.Profile, codex.Harness)
	}
}

// jsonField is value[key] of a JSON object in acp-go's jsonvalue
// representation.
func jsonField(t testing.TB, value any, key string) any {
	t.Helper()
	switch object := value.(type) {
	case jsonvalue.Object:
		field, ok := object.Get(key)
		if !ok {
			t.Fatalf("no field %q in %v", key, object.Keys())
		}
		return plainJSONField(t, field)
	case map[string]any:
		field, ok := object[key]
		if !ok {
			t.Fatalf("no field %q in %v", key, object)
		}
		return field
	default:
		t.Fatalf("%T is not a JSON object", value)
		return nil
	}
}

// plainJSONField is a history result member as the JSON a client reads, which
// is what the Rust tests see in their serde_json::Value: the typed rows the
// history code returns (for example []client.WikiRow) become []any of
// map[string]any. Members that are already plain JSON values pass through.
func plainJSONField(t testing.TB, field any) any {
	t.Helper()
	switch field.(type) {
	case nil, bool, string, []any, map[string]any, jsonvalue.Object:
		return field
	}
	switch reflect.TypeOf(field).Kind() {
	case reflect.Slice, reflect.Struct, reflect.Map, reflect.Pointer:
	default:
		return field
	}
	encoded, err := core.SerdeJSON(field)
	if err != nil {
		t.Fatalf("encode %T as JSON: %v", field, err)
	}
	var plain any
	if err := json.Unmarshal(encoded, &plain); err != nil {
		t.Fatalf("decode %T as plain JSON: %v", field, err)
	}
	return plain
}

// historyStringIDs is the strings at key of each element of the array at
// value["sessions"].
func historyStringIDs(t testing.TB, value any, key string) []string {
	t.Helper()
	sessions, ok := jsonField(t, value, "sessions").([]any)
	if !ok {
		t.Fatalf("sessions is not an array: %T", jsonField(t, value, "sessions"))
	}
	ids := []string{}
	for _, session := range sessions {
		id, ok := jsonField(t, session, key).(string)
		if !ok {
			t.Fatalf("%s is not a string: %T", key, jsonField(t, session, key))
		}
		ids = append(ids, id)
	}
	return ids
}

func TestStandaloneIndexedChildrenAreHiddenFromEveryHistoryListing(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)
	home := t.TempDir()
	// Joined part by part: the index stores the native spelling discovery
	// produces, and a lookup by path compares that text.
	project := filepath.Join(home, "projects", "project")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		filepath.Join(project, "00000000-0000-4000-8000-000000000001.jsonl"),
		filepath.Join(project, "00000000-0000-4000-8000-000000000002.jsonl"),
		filepath.Join(project, "00000000-0000-4000-8000-000000000003.jsonl"),
		filepath.Join(project, "00000000-0000-4000-8000-000000000004.jsonl"),
	}
	transcript := func(timestamp, content string, sidechain bool) string {
		return fmt.Sprintf("{\"type\":\"user\",\"cwd\":\"/src/project\",\"entrypoint\":\"cli\",\"timestamp\":\"%s\",\"isSidechain\":%t,\"message\":{\"role\":\"user\",\"content\":\"%s\"}}\n",
			timestamp, sidechain, content)
	}
	for index, path := range paths {
		isChild := index >= 2
		content := "quokka parent conversation"
		if isChild {
			content = "quokka quokka quokka quokka quokka quokka"
		}
		timestamp := "2026-10-05T00:00:00Z"
		switch index {
		case 0:
			timestamp = "2026-10-04T00:00:00Z"
		case 1:
			timestamp = "2026-10-03T00:00:00Z"
		}
		if err := os.WriteFile(path, []byte(transcript(timestamp, content, index == 3)), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// This is a standalone SessionWiki sync: it sees no Mjolnir ownership
	// relation and stores both child transcripts as ordinary main rows.
	syncHome := func() {
		t.Helper()
		if err := brokksessionwiki.SyncWith(connection, []brokksessionwiki.Adapter{brokksessionwiki.ClaudeCodeInHome(home)}, nil); err != nil {
			t.Fatalf("sync the index: %v", err)
		}
	}
	syncHome()
	for _, path := range paths[2:] {
		var kind string
		if err := connection.QueryRow("SELECT kind FROM files WHERE path = ?1", path).Scan(&kind); err != nil {
			t.Fatal(err)
		}
		if kind != "main" {
			t.Errorf("the standalone sync misclassified %q: kind %q", path, kind)
		}
	}

	mjChildID := "mj-child-session"
	nativeMjChildID := "00000000-0000-4000-8000-000000000003"
	state := core.NewStateState()
	childRecord := store.TestSession(mjChildID, "test-project")
	childRecord.HarnessKind = core.HarnessKindClaude
	childRecord.NativeSessionID = &nativeMjChildID
	state.Sessions.Insert(mjChildID, childRecord)
	childSubagent := core.SubagentRecord{
		Kind:             core.SubagentKindWorker,
		ChildSessionID:   mjChildID,
		ParentSessionID:  "mj-parent-session",
		TaskName:         "child",
		ProfileID:        "codex",
		WorkingDirectory: "/src/project",
		InitialPrompt:    "child task",
		RequestKey:       "test-child",
		CreatedAt:        "2026-10-05T00:00:00Z",
	}
	state.Subagents.Insert(mjChildID, core.SubagentMetadataFrom(&childSubagent))
	ownership := topLevelSnapshotFromState(&state, store.NativeConversations{})
	idsForPaths := make([]string, len(paths))
	for index, path := range paths {
		if err := connection.QueryRow("SELECT session_id FROM files WHERE path = ?1", path).Scan(&idsForPaths[index]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := connection.Exec("UPDATE files SET title = 'standalone-only-name' WHERE session_id = ?1", idsForPaths[2]); err != nil {
		t.Fatal(err)
	}

	childNativeIDs := []string{"00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004"}
	nativeIDsOf := func(paths []string) []string {
		ids := []string{}
		for _, path := range paths {
			if id, ok := brokksessionwiki.NativeIDOf(path); ok {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return ids
	}
	rawHits, err := brokksessionwiki.SearchWithRoles(connection, "quokka", 10, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var firstSearchPaths []string
	for _, hit := range rawHits[:min(2, len(rawHits))] {
		firstSearchPaths = append(firstSearchPaths, hit.Row.Path)
	}
	if got := nativeIDsOf(firstSearchPaths); !slices.Equal(got, childNativeIDs) {
		t.Errorf("first search ids = %q, want %q", got, childNativeIDs)
	}
	rawRecent, err := brokksessionwiki.Recent(connection, 2, nil, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var recentPaths []string
	for _, row := range rawRecent {
		recentPaths = append(recentPaths, row.Path)
	}
	if got := nativeIDsOf(recentPaths); !slices.Equal(got, childNativeIDs) {
		t.Errorf("first recent ids = %q, want %q", got, childNativeIDs)
	}
	sortedIDs := func(rows []client.WikiRow) []string {
		ids := []string{}
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		slices.Sort(ids)
		return ids
	}
	parentIDs := slices.Clone(idsForPaths[:2])
	slices.Sort(parentIDs)
	resume, err := queryRowsWithSnapshotForTest("quokka", 2, false, &ownership)
	if err != nil {
		t.Fatal(err)
	}
	assertIDs(t, sortedIDs(resume), parentIDs...)

	recent, err := queryRowsWithSnapshotForTest("", 2, false, &ownership)
	if err != nil {
		t.Fatal(err)
	}
	assertIDs(t, sortedIDs(recent), parentIDs...)
	named, err := queryRowsWithSnapshotForTest("standalone-only-name", 10, false, &ownership)
	if err != nil {
		t.Fatal(err)
	}
	if len(named) != 0 {
		t.Errorf("a child's title must not find it: %v", sortedIDs(named))
	}
	// A pasted native id finds a top-level session and hides a child, as
	// every other way of naming a child does.
	byIDWith := func(ownership *topLevelSnapshot, id string) []string {
		t.Helper()
		rows, err := queryRowsWithSnapshotForTest(id, 10, false, ownership)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		return ids
	}
	assertIDs(t, byIDWith(&ownership, "00000000-0000-4000-8000-000000000001"), idsForPaths[0])
	for _, child := range childNativeIDs {
		if ids := byIDWith(&ownership, child); len(ids) != 0 {
			t.Errorf("child %s must stay hidden, got %q", child, ids)
		}
	}

	searchSessions := core.HistoryRequest{
		RequestID: "test-search",
		Query:     core.HistoryQuerySearchSessions{Query: "quokka", Limit: 2},
	}
	history, err := historyQueryInWith(connection, &searchSessions, &ownership, mjimport.NewNativeScanCache())
	if err != nil {
		t.Fatal(err)
	}
	historyIDs := historyStringIDs(t, history, "id")
	slices.Sort(historyIDs)
	assertIDs(t, historyIDs, parentIDs...)

	_, err = historyQueryInWith(connection, &core.HistoryRequest{
		RequestID: "test-child-brief",
		Query:     core.HistoryQueryGetSessionBrief{SessionID: idsForPaths[2], MaxChars: 200},
	}, &ownership, mjimport.NewNativeScanCache())
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("the brief of a child must be not found, got %v", err)
	}

	// The child ran `/clear`: its record names the conversation from before,
	// and its row was overwritten with the one it is in now, so the
	// conversation log holds both. The record alone would leave the second
	// transcript to be listed as its own.
	clearedNativeID := "00000000-0000-4000-8000-000000000005"
	clearedPath := filepath.Join(project, clearedNativeID+".jsonl")
	if err := os.WriteFile(clearedPath, []byte(transcript("2026-10-02T00:00:00Z", "quokka after the clear", false)), 0o600); err != nil {
		t.Fatal(err)
	}
	syncHome()
	if ids := byIDWith(&ownership, clearedNativeID); len(ids) != 1 {
		t.Errorf("the record alone does not own the conversation after the clear: got %d rows", len(ids))
	}
	claudeConversation := func(nativeID string, releasedSeq int64) map[store.NativeConversationKey]int64 {
		return map[store.NativeConversationKey]int64{{Harness: core.HarnessKindClaude, NativeSessionID: nativeID}: releasedSeq}
	}
	cleared := topLevelSnapshotFromState(&state, store.NativeConversations{mjChildID: claudeConversation(clearedNativeID, 0)})
	if ids := byIDWith(&cleared, clearedNativeID); len(ids) != 0 {
		t.Errorf("the conversation the child's row was overwritten with is the child's too: got %q", ids)
	}
	// The union keeps the conversation the record names.
	if ids := byIDWith(&cleared, "00000000-0000-4000-8000-000000000003"); len(ids) != 0 {
		t.Errorf("the conversation the record names stays the child's: got %q", ids)
	}

	// One native id has one owner. The child logged this conversation and
	// cleared away from it, and a top-level session has since imported it,
	// so its row names it now: the lookup resolves to the session that holds
	// it, and the transcript is not hidden as the child's.
	importingState := state
	importingRecord := store.TestSession("mj-importing-session", "test-project")
	importingRecord.HarnessKind = core.HarnessKindClaude
	importingRecord.NativeSessionID = &clearedNativeID
	importingState.Sessions.Insert(importingRecord.ID, importingRecord)
	imported := topLevelSnapshotFromState(&importingState, store.NativeConversations{mjChildID: claudeConversation(clearedNativeID, 0)})
	if owner, ok := imported.exactNativeSessionID(clearedNativeID); !ok || owner != "mj-importing-session" {
		t.Errorf("a row that names the conversation now beats another session's logged claim: got %q (%v)", owner, ok)
	}
	if imported.ownsIndexedChild(clearedNativeID, clearedPath, "claude-code", "main", nil) {
		t.Error("the imported conversation is no longer the child's")
	}
	if ids := byIDWith(&imported, clearedNativeID); len(ids) != 1 {
		t.Errorf("the imported conversation is listed as a top-level session's own: got %q", ids)
	}
	// A clear starts the agent over; it does not give the conversation away.
	// An identity only the log names still resolves to the session that was
	// in it.
	loggedOnly := "00000000-0000-4000-8000-000000000006"
	kept := topLevelSnapshotFromState(&importingState, store.NativeConversations{
		mjChildID:              claudeConversation(clearedNativeID, 0),
		"mj-importing-session": claudeConversation(loggedOnly, 0),
	})
	if owner, ok := kept.exactNativeSessionID(loggedOnly); !ok || owner != "mj-importing-session" {
		t.Errorf("an identity only the log names still belongs to the session that was in it: got %q (%v)", owner, ok)
	}

	// With no session holding it now, the session that most recently stopped
	// holding it owns it: the child released this conversation before the
	// importing session did, so the importing session's later release wins
	// even though the child's id sorts first.
	releasedState := importingState
	released := releasedState.Sessions.GetMut("mj-importing-session")
	if released == nil {
		t.Fatal("the importing session is in the state")
	}
	released.NativeSessionID = nil
	latest := topLevelSnapshotFromState(&releasedState, store.NativeConversations{
		mjChildID:              claudeConversation(clearedNativeID, 1),
		"mj-importing-session": claudeConversation(clearedNativeID, 2),
	})
	if owner, ok := latest.exactNativeSessionID(clearedNativeID); !ok || owner != "mj-importing-session" {
		t.Errorf("the session that released the conversation last owns it: got %q (%v)", owner, ok)
	}
	if latest.ownsIndexedChild(clearedNativeID, clearedPath, "claude-code", "main", nil) {
		t.Error("the conversation the importing session released is not the child's")
	}
	if ids := byIDWith(&latest, clearedNativeID); len(ids) != 1 {
		t.Errorf("the conversation stays listed as the importing session's own: got %q", ids)
	}
}

func TestEveryQueryPathExcludesSubAgentsIncludingAgentHistory(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)
	for _, session := range []struct{ id, kind string }{{"main-session", "main"}, {"sub-session", "sub"}} {
		TagsTestingIndexRow(t, connection, session.id, "claude")
		queryTestSetKind(t, connection, session.id, session.kind)
		queryTestInsertMessage(t, connection, session.id, "user", "fix the bridge derivation zq")
	}

	// The recent list, full-text search, short-query scan, and title match.
	for _, query := range []string{"", "bridge derivation", "zq", "an indexed session"} {
		assertIDs(t, queryTestIDs(t, query, 10, false), "main-session")
		assertIDs(t, queryTestIDs(t, query, 10, true), "main-session")
	}
	history, err := historyQueryInWith(connection, &core.HistoryRequest{
		RequestID: "test-search-history",
		Query: core.HistoryQuerySearchHistory{
			Query:           "bridge derivation",
			Limit:           10,
			ContextMessages: 0,
			MaxChars:        16_000,
		},
	}, &topLevelSnapshot{}, mjimport.NewNativeScanCache())
	if err != nil {
		t.Fatalf("search indexed history: %v", err)
	}
	sessions, ok := jsonField(t, history, "sessions").([]any)
	if !ok || len(sessions) != 1 {
		t.Fatalf("history sessions = %v, want one", jsonField(t, history, "sessions"))
	}
	if id := jsonField(t, sessions[0], "session_id"); id != "main-session" {
		t.Errorf("session_id = %v, want main-session", id)
	}
}

// I1-5: a phrase only a sub-agent wrote reaches its parent's index as tool
// text (Claude Code records the Task prompt and the sub-agent's answer as the
// parent's tool call and tool result). The resume search matched the parent
// on it while the preview, which never anchors on tool output, said "no
// hits". A match counts only where the preview can show it.
// Hard-won: e53bc221: A child-only transcript phrase must not make the parent match when its preview has no hits.
func TestAPhraseOnlyInASubAgentsTranscriptDoesNotMatchItsParent(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)
	for _, session := range []struct{ id, kind string }{{"parent", "main"}, {"child", "sub"}} {
		TagsTestingIndexRow(t, connection, session.id, "claude")
		queryTestSetKind(t, connection, session.id, session.kind)
	}
	queryTestInsertMessage(t, connection, "parent", "user", "look into the relay journal")
	queryTestInsertMessage(t, connection, "parent", "tool", "Task {\"prompt\":\"read the journal\"}")
	queryTestInsertMessage(t, connection, "parent", "tool", "the journal uses a quokka checksum")
	queryTestInsertMessage(t, connection, "parent", "assistant", "The journal is fine; the parent zebra ends here.")
	queryTestInsertMessage(t, connection, "child", "user", "read the journal")
	queryTestInsertMessage(t, connection, "child", "assistant", "the journal uses a quokka checksum")

	if ids := queryTestIDs(t, "quokka", 10, false); len(ids) != 0 {
		t.Errorf("a tool-only match must not count: %q", ids)
	}
	// Agent history keeps the parent's tool text, but never child rows.
	assertIDs(t, queryTestIDs(t, "quokka", 10, true), "parent")
	assertIDs(t, queryTestIDs(t, "parent zebra", 10, false), "parent")

	history, err := historyQueryInWith(connection, &core.HistoryRequest{
		RequestID: "test-tool-search",
		Query:     core.HistoryQuerySearchSessions{Query: "quokka", Limit: 10},
	}, &topLevelSnapshot{}, mjimport.NewNativeScanCache())
	if err != nil {
		t.Fatalf("search indexed history: %v", err)
	}
	sessions, ok := jsonField(t, history, "sessions").([]any)
	if !ok || len(sessions) == 0 {
		t.Fatalf("history sessions = %v, want at least one", jsonField(t, history, "sessions"))
	}
	if id := jsonField(t, sessions[0], "id"); id != "parent" {
		t.Errorf("id = %v, want parent", id)
	}
}

// Hard-won: e53bc221: Short-query fallback must not restore the tool-only false match fixed in trigram search.
func TestShortQueryScanAlsoIgnoresToolOnlyMatches(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)
	TagsTestingIndexRow(t, connection, "parent", "claude")
	if _, err := connection.Exec("INSERT INTO messages(session_id, role, text) VALUES ('parent', 'tool', 'qx')"); err != nil {
		t.Fatalf("insert a message: %v", err)
	}
	rows, err := queryRowsForTest("qx", 10, false)
	if err != nil {
		t.Fatalf("query the index: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("a tool-only match must not count: %v", rows)
	}
}

func TestResumeSearchUsesConversationalHitsAndAndsTermsInOneMessage(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)

	TagsTestingIndexRow(t, connection, "mixed", "claude")
	queryTestInsertMessage(t, connection, "mixed", "tool", strings.Repeat("amber manta tool output ", 20))
	queryTestInsertMessage(t, connection, "mixed", "user", "amber and manta appear in this conversation")
	TagsTestingIndexRow(t, connection, "same-message", "claude")
	queryTestInsertMessage(t, connection, "same-message", "assistant", "amber appears before manta")
	TagsTestingIndexRow(t, connection, "split-messages", "claude")
	queryTestInsertMessage(t, connection, "split-messages", "user", "amber appears here")
	queryTestInsertMessage(t, connection, "split-messages", "assistant", "manta appears there")

	rows, err := queryRowsForTest("amber manta", 10, false)
	if err != nil {
		t.Fatalf("search conversational messages: %v", err)
	}
	ids := []string{}
	var mixed *client.WikiRow
	for i := range rows {
		ids = append(ids, rows[i].ID)
		if rows[i].ID == "mixed" {
			mixed = &rows[i]
		}
	}
	slices.Sort(ids)
	assertIDs(t, ids, "mixed", "same-message")
	if mixed == nil || mixed.Snippet == nil {
		t.Fatal("role-filtered snippet")
	}
	snippet := *mixed.Snippet
	if !strings.Contains(snippet, " and ") || !strings.Contains(snippet, "appe") {
		t.Errorf("snippet %q lacks the conversation's text", snippet)
	}
	if strings.Contains(snippet, "tool output") {
		t.Errorf("snippet %q holds tool output", snippet)
	}
}

func TestResumeSearchPreservesShortNFCAndCJKQueries(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)
	for _, session := range []struct{ id, text string }{
		{"short-query", "The short token qx appears here"},
		{"nfc-query", "The café is open"},
		{"cjk-query", "東京の会話を検索する"},
	} {
		TagsTestingIndexRow(t, connection, session.id, "codex")
		queryTestInsertMessage(t, connection, session.id, "assistant", session.text)
	}

	for _, search := range []struct{ query, expected string }{
		{"qx", "short-query"},
		{"cafe\u0301", "nfc-query"},
		{"東京*", "cjk-query"},
	} {
		rows, err := queryRowsForTest(search.query, 10, false)
		if err != nil {
			t.Fatalf("search %s: %v", core.RustDebugString(search.query), err)
		}
		ids := []string{}
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		if !slices.Equal(ids, []string{search.expected}) {
			t.Errorf("query %s: ids = %q, want [%q]", core.RustDebugString(search.query), ids, search.expected)
		}
	}
}

func TestRoleFilterKeepsAFullPageAfterMoreThan200ToolOnlyHits(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)

	query := "quokka kalimba"
	toolText := fmt.Sprintf("%s tool output", strings.Repeat("quokka kalimba ", 16))
	for index := range 250 {
		id := fmt.Sprintf("tool-only-%03d", index)
		TagsTestingIndexRow(t, connection, id, "claude")
		queryTestInsertMessage(t, connection, id, "tool", toolText)
	}
	for index := range 200 {
		id := fmt.Sprintf("conversation-%03d", index)
		TagsTestingIndexRow(t, connection, id, "claude")
		queryTestInsertMessage(t, connection, id, "user", "quokka kalimba appears once in this conversation")
	}

	unfiltered, err := brokksessionwiki.SearchWithRoles(connection, query, 200, nil, nil, nil)
	if err != nil {
		t.Fatalf("search all indexed roles: %v", err)
	}
	if len(unfiltered) != 200 {
		t.Fatalf("unfiltered search returned %d hits, want 200", len(unfiltered))
	}
	for _, hit := range unfiltered {
		if !strings.HasPrefix(hit.Row.SessionID, "tool-only-") {
			t.Fatalf("tool-only hits must outrank conversational hits in the fixture: %s", hit.Row.SessionID)
		}
	}

	// A full page of message hits must not evaluate title matches. Parsing
	// this native title-only session would increment the shared cache's count.
	nativeID := "7f3a1c20-0b11-4a55-9e0d-2c8a5d6f1b44"
	nativePath := filepath.Join(t.TempDir(), "rollout-2026-09-18T09-15-00-"+nativeID+".jsonl")
	metadata := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"source\":\"cli\"}}\n", nativeID)
	if err := os.WriteFile(nativePath, []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	TagsTestingIndexRow(t, connection, "title-only", "codex")
	if _, err := connection.Exec("UPDATE files SET path = ?2, title = 'quokka kalimba title', ended = '2026-02-01T00:00:00Z' WHERE session_id = 'title-only'", "title-only", nativePath); err != nil {
		t.Fatal(err)
	}
	olderNativeID := "7f3a1c20-0b11-4a55-9e0d-2c8a5d6f1b45"
	olderNativePath := filepath.Join(t.TempDir(), "rollout-2026-09-18T09-15-00-"+olderNativeID+".jsonl")
	olderMetadata := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"source\":\"cli\"}}\n", olderNativeID)
	if err := os.WriteFile(olderNativePath, []byte(olderMetadata), 0o600); err != nil {
		t.Fatal(err)
	}
	TagsTestingIndexRow(t, connection, "title-older", "codex")
	if _, err := connection.Exec("UPDATE files SET path = ?2, title = 'quokka kalimba older', ended = '2026-01-01T00:00:00Z' WHERE session_id = 'title-older'", "title-older", olderNativePath); err != nil {
		t.Fatal(err)
	}
	cache := mjimport.NewNativeScanCache()
	visibility := newQueryVisibility(&topLevelSnapshot{}, cache)
	rows, err := queryRowsFrom(t.Context(), connection, query, 200, sessionMembership(nil), false, false, visibility)
	if err != nil {
		t.Fatalf("search a full conversational page: %v", err)
	}
	if len(rows) != 200 {
		t.Fatalf("the page holds %d rows, want 200", len(rows))
	}
	if parsed := cache.ParsedFiles(); parsed != 0 {
		t.Fatalf("a full message page parsed %d native title matches, want 0", parsed)
	}
	for _, row := range rows {
		if !strings.HasPrefix(row.ID, "conversation-") {
			t.Errorf("row %s is not a conversation", row.ID)
		}
	}

	// With one place left, only the newest title match is read and returned.
	if _, err := connection.Exec("INSERT INTO msgs(msgs, rowid, text) SELECT 'delete', id, text FROM messages WHERE session_id = 'conversation-199'"); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("DELETE FROM messages WHERE session_id = 'conversation-199'"); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("DELETE FROM files WHERE session_id = 'conversation-199'"); err != nil {
		t.Fatal(err)
	}
	rows, err = queryRowsFrom(t.Context(), connection, query, 200, sessionMembership(nil), false, false, visibility)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 200 {
		t.Fatalf("one remaining place returned %d rows, want 200", len(rows))
	}
	if rows[len(rows)-1].ID != "title-only" {
		t.Fatalf("one remaining place returned %s last, want title-only", rows[len(rows)-1].ID)
	}
	if parsed := cache.ParsedFiles(); parsed != 1 {
		t.Fatalf("one remaining place parsed %d native title matches, want 1", parsed)
	}
}

func TestFullTextSearchPageLimitAndRecentSessionOrder(t *testing.T) {
	TagsTestingLock(t)
	connection := TagsTestingIsolatedIndex(t)
	defer skipWhileQueryDependenciesUnported(t)
	const (
		ownedNative  = "0a000000-0000-4000-8000-000000000001"
		childNative  = "0a000000-0000-4000-8000-000000000002"
		sharedNative = "0a000000-0000-4000-8000-000000000011"
	)
	importable := map[core.NativeIdentity]struct{}{}
	index := func(id, tool, path, kind, title, text, ended string, archived bool) {
		if !archived {
			if harness, native, ok := brokksessionwiki.ResolveWikiNative(tool, path, nil, nil); ok {
				importable[core.NativeIdentity{Harness: harness, NativeSessionID: native}] = struct{}{}
			}
		}
		TagsTestingIndexRow(t, connection, id, tool)
		queryTestSetKind(t, connection, id, kind)
		if text != "" {
			queryTestInsertMessage(t, connection, id, "user", text)
		}
		var archivedAt any
		if archived {
			archivedAt = "2026-01-01T00:00:00Z"
		}
		if _, err := connection.Exec(`UPDATE files SET path = ?2, title = ?3, started = '2020-01-01T00:00:00Z',
			ended = ?4, archived_at = ?5 WHERE session_id = ?1`, id, path, title, ended, archivedAt); err != nil {
			t.Fatal(err)
		}
	}
	// Every tab has an older message match and a newer title-only match.
	// Newer active, child, owned-native and other-tab matches must not take
	// the one place on its page in either order.
	index("suspended-message", mjolnirTool, "/checkpoints/suspended-message", "main", "held", "restic held", "2026-01-01T00:00:00Z", false)
	index("suspended-title", mjolnirTool, "/checkpoints/suspended-title", "main", "restic held title", "unrelated", "2026-02-01T00:00:00Z", false)
	index("active-held", mjolnirTool, "/checkpoints/active-held", "main", "active", "restic active", "2026-12-01T00:00:00Z", false)
	index("child-held", mjolnirTool, "/checkpoints/child-held", "main", "child", "restic child", "2026-11-01T00:00:00Z", false)
	index("archived-active", mjolnirTool, "/checkpoints/archived-active", "main", "active archive", "restic active archive", "2026-10-01T00:00:00Z", true)

	index("archived-message", "codex", "/native/archived-message.jsonl", "main", "archive", "restic archive", "2026-03-01T00:00:00Z", true)
	index("archived-title", "codex", "/native/archived-title.jsonl", "main", "restic archive title", "unrelated", "2026-04-01T00:00:00Z", true)
	index("import-message", "codex", "/native/0a000000-0000-4000-8000-000000000003.jsonl", "main", "import", "restic import staleadoption", "2026-05-01T00:00:00Z", false)
	index("archived-import-copy", "codex", "/retained/0a000000-0000-4000-8000-000000000003.jsonl", "main", "copied", "archiveduniqueterm", "2028-05-01T00:00:00Z", true)
	index("archived-other-harness", "claude-code", "/retained/claude/0a000000-0000-4000-8000-000000000003.jsonl", "main", "different harness", "", "2028-05-01T00:00:00Z", true)
	index("archived-owned-copy", "codex", "/retained/"+ownedNative+".jsonl", "main", "owned archive", "staleadoption", "2028-05-01T00:00:00Z", true)
	index("import-title", "codex", "/native/0a000000-0000-4000-8000-000000000004.jsonl", "main", "restic import title", "unrelated", "2026-06-01T00:00:00Z", false)
	index("owned-native", "codex", "/native/"+ownedNative+".jsonl", "main", "owned", "restic owned staleadoption", "2026-09-01T00:00:00Z", false)
	index("shared-codex", "codex", "/native/"+sharedNative+".jsonl", "main", "cross harness", "", "2026-05-01T00:00:00Z", false)
	index("child-native", "codex", "/native/"+childNative+".jsonl", "main", "native child", "restic native child", "2026-08-01T00:00:00Z", false)
	index("kind-child", "codex", "/native/kind-child.jsonl", "sub", "kind child", "restic kind child", "2026-07-01T00:00:00Z", false)
	index("claude-path-child", "claude-code", "/native/parent/subagents/child.jsonl", "main", "restic path child", "restic path child", "2026-12-19T00:00:00Z", false)
	index("unjoinable", "codex", "/native/no-id.jsonl", "main", "restic unjoinable", "restic unjoinable", "2027-12-18T00:00:00Z", false)
	index("unsupported-tool", "unknown", "/native/unsupported.jsonl", "main", "restic unsupported", "restic unsupported", "2026-12-18T00:00:00Z", false)
	index("checkout-native", "codex", "/native/checkout.jsonl", "main", "restic checkout", "restic checkout", "2026-12-17T00:00:00Z", false)
	if _, err := connection.Exec("UPDATE files SET project = '/managed/checkout/project' WHERE session_id = 'checkout-native'"); err != nil {
		t.Fatal(err)
	}

	// Title matching covers every admitted session, not only the newest.
	if _, err := connection.Exec(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 2001)
		INSERT INTO files(path, tool, session_id, project, title, mtime, size, msg_count, started, ended)
		SELECT '/filler/' || x, 'codex', 'filler-' || x, '/other', 'other', 0, 0, 0, '2026-01-01T00:00:00Z', '2030-01-01T00:00:00Z' FROM n`); err != nil {
		t.Fatal(err)
	}
	live := map[string]struct{}{
		"suspended-message": {}, "suspended-title": {}, "active-held": {}, "child-held": {}, "archived-active": {},
	}
	active := map[string]struct{}{"active-held": {}, "archived-active": {}}
	ownership := &topLevelSnapshot{importableNative: importable, adoptedNative: map[core.NativeIdentity]struct{}{}}
	ownership.adoptedNative = map[core.NativeIdentity]struct{}{
		{Harness: core.HarnessKindCodex, NativeSessionID: ownedNative}:   {},
		{Harness: core.HarnessKindClaude, NativeSessionID: sharedNative}: {},
	}
	ownership.childSessionIDs = map[string]struct{}{"child-held": {}}
	ownership.childNativeIDs = map[core.NativeIdentity]struct{}{{Harness: core.HarnessKindCodex, NativeSessionID: childNative}: {}}
	ownership.localCheckoutRoots = []string{"/managed/checkout"}
	index("unicode-title", mjolnirTool, "/checkpoints/unicode-title", "main", "Équipe", "unrelated", "2026-02-15T00:00:00Z", false)
	live["unicode-title"] = struct{}{}
	for _, tc := range []struct {
		name       string
		tab        client.WikiSearchTab
		rankedWant string
		recentWant string
	}{
		{"suspended", client.WikiSearchTabSuspended, "suspended-message", "suspended-title"},
		{"archived", client.WikiSearchTabArchived, "archived-message", "archived-title"},
		{"import", client.WikiSearchTabImport, "import-message", "import-title"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range []struct {
				recent bool
				want   string
			}{{false, tc.rankedWant}, {true, tc.recentWant}} {
				rows, err := queryRowsTabbedFrom(t.Context(), connection, "restic", 1, live, active, false, order.recent, tc.tab, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) != 1 || rows[0].ID != order.want {
					t.Fatalf("recent=%v rows = %+v, want %s", order.recent, rows, order.want)
				}
				if tc.tab == client.WikiSearchTabSuspended && (rows[0].HelSessionID == nil || *rows[0].HelSessionID != order.want) {
					t.Fatalf("recent=%v HelSessionID = %v, want %s", order.recent, rows[0].HelSessionID, order.want)
				}
			}
		})
	}
	// Legacy GET has no membership; POST with an empty list has no members.
	legacy := *ownership
	legacy.importableNative = nil
	empty := *ownership
	empty.importableNative = map[core.NativeIdentity]struct{}{}
	for _, tc := range []struct {
		snapshot    *topLevelSnapshot
		tab         client.WikiSearchTab
		query, want string
	}{
		{&legacy, client.WikiSearchTabImport, "restic import", "import-message"},
		{&legacy, client.WikiSearchTabArchived, "copied", ""},
		{&empty, client.WikiSearchTabImport, "restic import", ""},
		{&empty, client.WikiSearchTabArchived, "copied", "archived-import-copy"},
	} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, tc.query, 10, live, active, false, false, tc.tab, newQueryVisibility(tc.snapshot, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || tc.want == "" && len(rows) != 0 || tc.want != "" && (len(rows) == 0 || rows[0].ID != tc.want) {
			t.Fatalf("membership fallback %s %q: %+v %v", tc.tab, tc.query, rows, err)
		}
	}
	// Legacy dashboards cannot join DSH or Muse, and exclude managed checkouts.
	for _, item := range []struct {
		row, tool, path, native, marker string
		archived                        bool
	}{
		{"legacy-dsh", "dsh", "/native/dsh", "dsh-legacy", "legacydsh", false}, {"legacy-dsh-copy", "dsh", "/retained/dsh", "dsh-legacy", "legacydsh", true},
		{"legacy-muse", "muse", "/native/muse", "muse-legacy", "legacymuse", false}, {"legacy-muse-copy", "muse", "/retained/muse", "muse-legacy", "legacymuse", true},
		{"legacy-managed", "codex", "/native/30000000-0000-4000-8000-000000000001.jsonl", "30000000-0000-4000-8000-000000000001", "legacymanaged", false},
		{"legacy-managed-copy", "codex", "/retained/30000000-0000-4000-8000-000000000001.jsonl", "30000000-0000-4000-8000-000000000001", "legacymanaged", true},
		{"legacy-supported", "codex", "/native/30000000-0000-4000-8000-000000000002.jsonl", "30000000-0000-4000-8000-000000000002", "legacysupported", false},
	} {
		index(item.row, item.tool, item.path, "main", item.marker, "legacyfilterword "+item.marker, "2029-01-01T00:00:00Z", item.archived)
		if _, err := connection.Exec("UPDATE files SET native_id=? WHERE session_id=?", item.native, item.row); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := connection.Exec("UPDATE files SET project='/managed/checkout/project' WHERE session_id='legacy-managed'"); err != nil {
		t.Fatal(err)
	}
	for _, recent := range []bool{false, true} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, "legacyfilterword", 1, live, active, false, recent, client.WikiSearchTabImport, newQueryVisibility(&legacy, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 1 || rows[0].ID != "legacy-supported" {
			t.Fatalf("legacy Import recent=%v: %+v %v", recent, rows, err)
		}
	}
	for query, want := range map[string]string{"legacydsh": "legacy-dsh-copy", "legacymuse": "legacy-muse-copy", "legacymanaged": "legacy-managed-copy"} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, query, 1, live, active, false, false, client.WikiSearchTabArchived, newQueryVisibility(&legacy, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 1 || rows[0].ID != want {
			t.Fatalf("legacy Archived %s: %+v %v", query, rows, err)
		}
	}
	for _, item := range []struct {
		harness         core.HarnessKind
		id, query, want string
	}{{core.HarnessKindDsh, "dsh-legacy", "legacydsh", "legacy-dsh"}, {core.HarnessKindMuse, "muse-legacy", "legacymuse", "legacy-muse"}, {core.HarnessKindCodex, "30000000-0000-4000-8000-000000000001", "legacymanaged", "legacy-managed"}} {
		importable[core.NativeIdentityKey(item.harness, item.id)] = struct{}{}
		rows, err := queryRowsTabbedFrom(t.Context(), connection, item.query, 10, live, active, false, false, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 1 || (rows[0].ID != item.want && rows[0].ID != item.want+"-copy") {
			t.Fatalf("listed Import %s: %+v %v", item.query, rows, err)
		}
	}

	{
		// A released dashboard joins OpenCode DB keys, not legacy JSON paths.
		index("legacy-opencode-json", "opencode", "/native/session.json", "main", "legacy json", "legacyopencode", "2029-01-01T00:00:00Z", false)
		index("legacy-opencode-copy", "opencode", "/retained/session.json", "main", "legacy json", "legacyopencode", "2029-01-01T00:00:00Z", true)
		index("legacy-opencode-db", "opencode", "/native/opencode.db\x1fses_database", "main", "legacy db", "legacyopencode", "2028-01-01T00:00:00Z", false)
		if _, err := connection.Exec("UPDATE files SET native_id='ses_json' WHERE session_id IN ('legacy-opencode-json', 'legacy-opencode-copy')"); err != nil {
			t.Fatal(err)
		}
		if _, err := connection.Exec("UPDATE files SET native_id='ses_database' WHERE session_id='legacy-opencode-db'"); err != nil {
			t.Fatal(err)
		}
		for tab, want := range map[client.WikiSearchTab]string{client.WikiSearchTabImport: "legacy-opencode-db", client.WikiSearchTabArchived: "legacy-opencode-copy"} {
			rows, err := queryRowsTabbedFrom(t.Context(), connection, "legacyopencode", 1, live, active, false, true, tab, newQueryVisibility(&legacy, mjimport.NewNativeScanCache()), sessionMembership(live))
			if err != nil || len(rows) != 1 || rows[0].ID != want {
				t.Fatalf("legacy OpenCode %s: %+v %v", tab, rows, err)
			}
		}
		importable[core.NativeIdentityKey(core.HarnessKindOpenCode, "ses_json")] = struct{}{}
		rows, err := queryRowsTabbedFrom(t.Context(), connection, "legacyopencode", 10, live, active, false, false, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 2 {
			t.Fatalf("listed OpenCode JSON and DB: %+v %v", rows, err)
		}

	}

	{
		upperID := "ABCDEF12-3456-4789-ABCD-0123456789AB"
		index("upper-fallback", "codex", "/native/"+upperID+".jsonl", "main", "upper fallback", "uppercasefallbacktoken", "2026-01-01T00:00:00Z", false)
		key := core.NativeIdentityKey(core.HarnessKindCodex, upperID)
		importable[key] = struct{}{}
		rows, err := queryRowsTabbedFrom(t.Context(), connection, "uppercasefallbacktoken", 10, live, active, false, false, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 1 || rows[0].ID != "upper-fallback" {
			t.Fatalf("upper membership: %+v %v", rows, err)
		}
		if rows[0].NativeID == nil || *rows[0].NativeID != upperID {
			t.Fatalf("upper returned identity: %+v", rows[0].NativeID)
		}
		ownership.childNativeIDs[key] = struct{}{}
		rows, err = queryRowsTabbedFrom(t.Context(), connection, "uppercasefallbacktoken", 10, live, active, false, false, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 0 {
			t.Fatalf("upper child: %+v %v", rows, err)
		}
		delete(ownership.childNativeIDs, key)
	}
	for _, recent := range []bool{false, true} {
		for tab, want := range map[client.WikiSearchTab]string{client.WikiSearchTabImport: "import-message", client.WikiSearchTabArchived: "archived-owned-copy"} {
			rows, err := queryRowsTabbedFrom(t.Context(), connection, "staleadoption", 1, live, active, false, recent, tab, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].ID != want {
				t.Fatalf("recent=%v tab=%s stale membership rows = %+v, want %s", recent, tab, rows, want)
			}
		}
		importRows, err := queryRowsTabbedFrom(t.Context(), connection, "archiveduniqueterm", 1, live, active, false, recent, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil {
			t.Fatal(err)
		}
		if len(importRows) != 1 || importRows[0].ID != "archived-import-copy" {
			t.Fatalf("recent=%v archived-only Import search = %+v", recent, importRows)
		}
		copies, err := queryRowsTabbedFrom(t.Context(), connection, "copied", 1, live, active, false, recent, client.WikiSearchTabArchived, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil {
			t.Fatal(err)
		}
		if len(copies) != 0 {
			t.Fatalf("recent=%v: importable archived copy appeared: %+v", recent, copies)
		}
		for query, want := range map[string]string{"different harness": "archived-other-harness", "owned archive": "archived-owned-copy"} {
			rows, err := queryRowsTabbedFrom(t.Context(), connection, query, 1, live, active, false, recent, client.WikiSearchTabArchived, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].ID != want {
				t.Fatalf("recent=%v query=%q: got %+v, want %s", recent, query, rows, want)
			}
		}
	}
	for _, recent := range []bool{false, true} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, "équipe", 1, live, active, false, recent, client.WikiSearchTabSuspended, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ID != "unicode-title" {
			t.Fatalf("recent=%v Unicode title rows = %+v, want unicode-title", recent, rows)
		}
	}

	rows, err := queryRowsTabbedFrom(t.Context(), connection, "restic", 1, live, active, true, true, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "import-message" {
		t.Fatalf("user-only rows = %+v, want no title match", rows)
	}

	index("opencode-hit", "opencode", "/data/opencode.db\x1fses_testNative123", "main", "unique open code", "", "2027-01-01T00:00:00Z", false)
	openRows, err := queryRowsTabbedFrom(t.Context(), connection, "unique open code", 1, live, active, false, true, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
	if err != nil {
		t.Fatal(err)
	}
	if len(openRows) != 1 || openRows[0].NativeID == nil || *openRows[0].NativeID != "ses_testNative123" {
		t.Fatalf("OpenCode result: %+v", openRows)
	}
	for _, recent := range []bool{false, true} {
		byID, err := queryRowsTabbedFrom(t.Context(), connection, "SES_TEST", 1, live, active, false, recent, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil {
			t.Fatal(err)
		}
		if len(byID) != 1 || byID[0].ID != "opencode-hit" {
			t.Fatalf("recent=%v OpenCode ID search = %+v", recent, byID)
		}
		cross, err := queryRowsTabbedFrom(t.Context(), connection, "cross harness", 1, live, active, false, recent, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil {
			t.Fatal(err)
		}
		if len(cross) != 1 || cross[0].ID != "shared-codex" {
			t.Fatalf("recent=%v cross-harness import = %+v", recent, cross)
		}
	}

	// Two indexed copies of one native transcript join the same Import row:
	// the page lists the session once, and a word only the older copy holds
	// still finds it.
	index("copy-old", "codex", "/native/a/0a000000-0000-4000-8000-000000000009.jsonl", "main", "copy", "duplicated copy with an earlier turn", "2027-02-01T00:00:00Z", false)
	index("copy-new", "codex", "/native/b/0a000000-0000-4000-8000-000000000009.jsonl", "main", "copy", "duplicated copy", "2027-02-01T00:00:00Z", false)
	index("copy-archived", "codex", "/native/c/0a000000-0000-4000-8000-000000000009.jsonl", "main", "copy", "duplicated copy", "2028-02-01T00:00:00Z", true)
	if _, err := connection.Exec("UPDATE files SET mtime = CASE session_id WHEN 'copy-old' THEN 100 ELSE 200 END WHERE session_id IN ('copy-old', 'copy-new')"); err != nil {
		t.Fatal(err)
	}
	for _, recent := range []bool{false, true} {
		copies, err := queryRowsTabbedFrom(t.Context(), connection, "duplicated", 2, live, active, false, recent, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil {
			t.Fatal(err)
		}
		if len(copies) != 1 || (copies[0].ID != "copy-old" && copies[0].ID != "copy-new" && copies[0].ID != "copy-archived") {
			t.Fatalf("recent=%v copies = %+v, want the session once", recent, copies)
		}
		older, err := queryRowsTabbedFrom(t.Context(), connection, "earlier", 2, live, active, false, recent, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil {
			t.Fatal(err)
		}
		if len(older) != 1 || older[0].ID != "copy-old" {
			t.Fatalf("recent=%v older-copy match = %+v, want copy-old", recent, older)
		}
	}
	index("copy-other", "codex", "/native/0a000000-0000-4000-8000-000000000012.jsonl", "main", "copy", "duplicated copy", "2026-01-01T00:00:00Z", false)
	for _, recent := range []bool{false, true} {
		copies, err := queryRowsTabbedFrom(t.Context(), connection, "duplicated", 2, live, active, false, recent, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil {
			t.Fatal(err)
		}
		if len(copies) != 2 || (copies[0].ID != "copy-other" && copies[1].ID != "copy-other") {
			t.Fatalf("recent=%v duplicate copies left the page unfilled: %+v", recent, copies)
		}
	}

	// The indexed ID wins over a different source filename, and identities
	// belonging to different harnesses cannot hide each other.
	index("dsh-stored", "dsh", "/native/unrelated.json", "main", "stored", "other", "2026-01-01T00:00:00Z", false)
	index("codex-cross-child", "codex", "/native/another.jsonl", "main", "stored cross child", "other", "2026-01-01T00:00:00Z", false)
	if _, err := connection.Exec(`UPDATE files SET native_id = CASE session_id WHEN 'dsh-stored' THEN 'Literal-DSH-ID' ELSE 'CROSS-HARNESS-ID' END WHERE session_id IN ('dsh-stored', 'codex-cross-child')`); err != nil {
		t.Fatal(err)
	}
	ownership.childNativeIDs[core.NativeIdentity{Harness: core.HarnessKindClaude, NativeSessionID: "cross-harness-id"}] = struct{}{}
	importable[core.NativeIdentity{Harness: core.HarnessKindDsh, NativeSessionID: "Literal-DSH-ID"}] = struct{}{}
	importable[core.NativeIdentity{Harness: core.HarnessKindCodex, NativeSessionID: "CROSS-HARNESS-ID"}] = struct{}{}
	for _, tc := range []struct{ query, want string }{{"Literal-DSH-ID", "dsh-stored"}, {"CROSS-HARNESS-ID", "codex-cross-child"}} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, tc.query, 1, live, active, false, false, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 1 || rows[0].ID != tc.want {
			t.Fatalf("stored ID %q: %+v, %v", tc.query, rows, err)
		}
	}

	index("muse-stored", "muse", "/native/muse/session.jsonl", "main", "muse", "muse membership token", "2026-01-01T00:00:00Z", false)
	if _, err := connection.Exec(`UPDATE files SET native_id = 'Muse-Real' WHERE session_id = 'muse-stored'`); err != nil {
		t.Fatal(err)
	}
	importable[core.NativeIdentity{Harness: core.HarnessKindMuse, NativeSessionID: "Muse-Real"}] = struct{}{}
	// A dashboard snapshot can predate a Muse Native adoption.
	index("muse-retained", "muse", "/retained/muse/session.jsonl", "main", "muse retained", "museadoptedword", "2026-01-01T00:00:00Z", true)
	if _, err := connection.Exec(`UPDATE files SET native_id = 'Muse-Real' WHERE session_id = 'muse-retained'`); err != nil {
		t.Fatal(err)
	}
	ownership.adoptedNative[core.NativeIdentityKey(core.HarnessKindMuseNative, "Muse-Real")] = struct{}{}
	for tab, want := range map[client.WikiSearchTab]string{client.WikiSearchTabImport: "", client.WikiSearchTabArchived: "muse-retained"} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, "museadoptedword", 1, live, active, false, false, tab, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || want == "" && len(rows) != 0 || want != "" && (len(rows) != 1 || rows[0].ID != want) {
			t.Fatalf("Muse adoption %s: %+v %v", tab, rows, err)
		}
	}
	delete(ownership.adoptedNative, core.NativeIdentityKey(core.HarnessKindMuse, "Muse-Real"))
	index("dsh-punct", "dsh", "/native/punct.json", "main", "punct", "", "2026-01-01T00:00:00Z", false)
	index("muse-short", "muse", "/native/short.jsonl", "main", "short", "", "2026-01-01T00:00:00Z", false)
	if _, err := connection.Exec(`UPDATE files SET native_id = CASE session_id WHEN 'dsh-punct' THEN 'X:y/z' ELSE 'ab' END WHERE session_id IN ('dsh-punct','muse-short')`); err != nil {
		t.Fatal(err)
	}
	importable[core.NativeIdentityKey(core.HarnessKindDsh, "X:y/z")] = struct{}{}
	importable[core.NativeIdentityKey(core.HarnessKindMuse, "ab")] = struct{}{}
	for query, want := range map[string]string{"X:y/z": "dsh-punct", "ab": "muse-short"} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, query, 1, live, active, false, false, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 1 || rows[0].ID != want {
			t.Fatalf("literal %q: %+v %v", query, rows, err)
		}
		all, err := queryRowsFrom(t.Context(), connection, query, 1, sessionMembership(live), false, false, newQueryVisibility(ownership, mjimport.NewNativeScanCache()))
		if err != nil || len(all) != 1 || all[0].ID != want {
			t.Fatalf("untabbed literal %q: %+v %v", query, all, err)
		}
	}

	for _, item := range []struct {
		row, tool, native string
		harness           core.HarnessKind
	}{
		{"open-upper", "opencode", "ses_AbCd1234", core.HarnessKindOpenCode}, {"open-lower", "opencode", "ses_abcd1234", core.HarnessKindOpenCode},
		{"dsh-upper", "dsh", "Case:ID", core.HarnessKindDsh}, {"dsh-lower", "dsh", "case:ID", core.HarnessKindDsh},
		{"dsh-project", "dsh", "ProjectAlpha", core.HarnessKindDsh},
	} {
		index(item.row, item.tool, "/native/"+item.row, "main", "identity", "", "2026-01-01T00:00:00Z", false)
		if _, err := connection.Exec("UPDATE files SET native_id=? WHERE session_id=?", item.native, item.row); err != nil {
			t.Fatal(err)
		}
		importable[core.NativeIdentityKey(item.harness, item.native)] = struct{}{}
	}
	for query, want := range map[string]string{"ses_AbCd1234": "open-upper", "ses_abcd1234": "open-lower", "Case:ID": "dsh-upper", "case:ID": "dsh-lower", "projecta": ""} {
		for _, tabbed := range []bool{true, false} {
			var rows []client.WikiRow
			var err error
			visibility := newQueryVisibility(ownership, mjimport.NewNativeScanCache())
			if tabbed {
				rows, err = queryRowsTabbedFrom(t.Context(), connection, query, 10, live, active, false, false, client.WikiSearchTabImport, visibility, sessionMembership(live))
			} else {
				rows, err = queryRowsFrom(t.Context(), connection, query, 10, sessionMembership(live), false, false, visibility)
			}
			if err != nil || want == "" && len(rows) != 0 || want != "" && (len(rows) != 1 || rows[0].ID != want) {
				t.Fatalf("literal %q tabbed=%v: %+v %v", query, tabbed, rows, err)
			}
		}
	}

	// An exact native ID on another tab must not suppress this tab's prefix.
	for _, item := range []struct {
		row, native string
		archived    bool
	}{
		{"hidden-upper-uuid", "ABCD0000-0000-4000-8000-000000000001", true},
		{"import-lower-uuid", "abcd0000-0000-4000-8000-000000000001", false},
		{"hidden-exact-hex", "abcd1234", true},
		{"import-hex-prefix", "abcd1234-0000-4000-8000-000000000001", false},
	} {
		index(item.row, "codex", "/native/"+item.row+".jsonl", "main", "prefix candidate", "", "2026-01-01T00:00:00Z", item.archived)
		if _, err := connection.Exec("UPDATE files SET native_id=? WHERE session_id=?", item.native, item.row); err != nil {
			t.Fatal(err)
		}
		if !item.archived {
			importable[core.NativeIdentityKey(core.HarnessKindCodex, item.native)] = struct{}{}
		}
	}
	for query, want := range map[string]string{"ABCD0000-0000-4000-8000-000000000001": "import-lower-uuid", "abcd1234": "import-hex-prefix"} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, query, 1, live, active, false, false, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 1 || rows[0].ID != want {
			t.Fatalf("hidden exact %q: %+v %v", query, rows, err)
		}
	}

	// Apply ID match precedence before taking the page.
	index("ab000000-prefix", "dsh", "/native/prefix-row", "main", "rank prefix", "", "2026-01-01T00:00:00Z", false)
	index("z-literal-native", "dsh", "/native/literal-row", "main", "rank literal", "", "2026-01-01T00:00:00Z", false)
	if _, err := connection.Exec("UPDATE files SET native_id=CASE session_id WHEN 'ab000000-prefix' THEN 'other-id' ELSE 'ab000000' END WHERE session_id IN ('ab000000-prefix','z-literal-native')"); err != nil {
		t.Fatal(err)
	}
	importable[core.NativeIdentityKey(core.HarnessKindDsh, "other-id")] = struct{}{}
	importable[core.NativeIdentityKey(core.HarnessKindDsh, "ab000000")] = struct{}{}
	for _, recent := range []bool{false, true} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, "ab000000", 1, live, active, false, recent, client.WikiSearchTabImport, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || len(rows) != 1 || rows[0].ID != "z-literal-native" {
			t.Fatalf("ID rank recent=%v: %+v %v", recent, rows, err)
		}
	}

	index("unlisted-claude", "claude-code", "/native/10000000-0000-4000-8000-000000000001.jsonl", "main", "unlisted", "unlistedmembershipword", "2026-01-01T00:00:00Z", false)
	index("unlisted-retained", "claude-code", "/retained/10000000-0000-4000-8000-000000000001.jsonl", "main", "unlisted", "unlistedmembershipword", "2026-01-01T00:00:00Z", true)
	delete(importable, core.NativeIdentity{Harness: core.HarnessKindClaude, NativeSessionID: "10000000-0000-4000-8000-000000000001"})
	for _, tc := range []struct {
		query string
		tab   client.WikiSearchTab
		want  string
	}{{"muse membership token", client.WikiSearchTabImport, "muse-stored"}, {"unlistedmembershipword", client.WikiSearchTabArchived, "unlisted-retained"}, {"unlistedmembershipword", client.WikiSearchTabImport, ""}} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, tc.query, 1, live, active, false, false, tc.tab, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || tc.want == "" && len(rows) != 0 || tc.want != "" && (len(rows) != 1 || rows[0].ID != tc.want) {
			t.Fatalf("membership %q tab %s: %+v, %v", tc.query, tc.tab, rows, err)
		}
	}

	// The scan can know a conversation before its live source is indexed.
	index("scan-only-copy", "codex", "/retained/20000000-0000-4000-8000-000000000001.jsonl", "main", "retained", "scanonlycopyword", "2026-01-01T00:00:00Z", true)
	importable[core.NativeIdentity{Harness: core.HarnessKindCodex, NativeSessionID: "20000000-0000-4000-8000-000000000001"}] = struct{}{}
	for _, tab := range []client.WikiSearchTab{client.WikiSearchTabImport, client.WikiSearchTabArchived} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, "scanonlycopyword", 1, live, active, false, false, tab, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil || tab == client.WikiSearchTabImport && (len(rows) != 1 || rows[0].ID != "scan-only-copy") || tab == client.WikiSearchTabArchived && len(rows) != 0 {
			t.Fatalf("scan-only copy on %s: %+v %v", tab, rows, err)
		}
	}

	// An exact ID remains ahead of message and activity matches in both orders.
	index("abcdef1234567890", "codex", "/native/pasted.jsonl", "main", "pasted", "the ID abcdef1234567890 appears here", "2026-01-01T00:00:00Z", true)
	index("mentions-id", "codex", "/native/mentions.jsonl", "main", "mention", "abcdef1234567890", "2026-12-01T00:00:00Z", true)
	for _, recent := range []bool{false, true} {
		rows, err := queryRowsTabbedFrom(t.Context(), connection, "abcdef1234567890", 1, live, active, false, recent, client.WikiSearchTabArchived, newQueryVisibility(ownership, mjimport.NewNativeScanCache()), sessionMembership(live))
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ID != "abcdef1234567890" {
			t.Fatalf("recent=%v ID rows = %+v, want the pasted ID first", recent, rows)
		}
		if rows[0].Snippet == nil || !strings.Contains(*rows[0].Snippet, "abcdef1234567890") || !strings.Contains(*rows[0].Snippet, "\x02") {
			t.Fatalf("recent=%v ID match lacks highlighted message snippet: %+v", recent, rows[0].Snippet)
		}
	}
}

// Text search against SessionWiki's real schema and query implementation.

type textSearchSession struct {
	id       string
	messages [][2]string
}

// textSearchIndex is Rust's text_search::index. The caller holds the shared
// index lock.
func textSearchIndex(t testing.TB, sessions []textSearchSession) *store.Connection {
	t.Helper()
	connection := TagsTestingIsolatedIndex(t)
	for _, session := range sessions {
		TagsTestingIndexRow(t, connection, session.id, "mjolnir")
		for _, message := range session.messages {
			queryTestInsertMessage(t, connection, session.id, message[0], message[1])
		}
	}
	return connection
}

func TestWikiMembershipKeepsStoppedAndLostSessionsInCapturedSnapshot(t *testing.T) {
	TagsTestingLock(t)
	defer skipWhileQueryDependenciesUnported(t)
	connection := textSearchIndex(t, []textSearchSession{
		{"stopped", [][2]string{{"user", "quokka stopped"}}},
		{"lost", [][2]string{{"user", "quokka lost"}}},
		{"archived", [][2]string{{"user", "quokka archived"}}},
	})
	var records core.SnapshotMap[string, core.SessionRecord]
	records.Insert("stopped", core.SessionRecord{ID: "stopped", State: core.SessionStateStopped})
	records.Insert("lost", core.SessionRecord{ID: "lost", State: core.SessionStateLost})
	captured := records
	known := captured.ContainsKey
	records.Remove("stopped")
	if !known("stopped") || !known("lost") || known("archived") {
		t.Fatal("membership did not retain the captured session snapshot")
	}
	for _, entry := range []struct {
		id     string
		status client.WikiSessionStatus
	}{
		{"stopped", client.WikiSessionStatusMine},
		{"lost", client.WikiSessionStatusMine},
		{"archived", client.WikiSessionStatusArchived},
	} {
		info, err := wikiSessionFrom(connection, entry.id, known, &topLevelSnapshot{}, mjimport.NewNativeScanCache())
		if err != nil || info == nil || info.Status != entry.status {
			t.Fatalf("session %s: info = %+v, error = %v", entry.id, info, err)
		}
		row := wikiRow(brokksessionwiki.SessionRow{Tool: mjolnirTool, Path: "/checkpoints/" + entry.id}, nil, known)
		if (row.HelSessionID != nil) != (entry.status == client.WikiSessionStatusMine) {
			t.Fatalf("row %s: session id = %v", entry.id, row.HelSessionID)
		}
	}
	held := map[string]struct{}{}
	for id := range captured.Keys() {
		held[id] = struct{}{}
	}
	matches, err := textMatchesIn(connection, "quokka", held, false, &topLevelSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	assertTextMatches(t, matches, textSearchMatches("lost", client.SessionTextMatchKindUser, "stopped", client.SessionTextMatchKindUser))
}

func textSearchLive(ids ...string) map[string]struct{} {
	live := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		live[id] = struct{}{}
	}
	return live
}

func textSearchMatches(kinds ...any) []client.SessionTextMatch {
	matches := []client.SessionTextMatch{}
	for i := 0; i < len(kinds); i += 2 {
		matches = append(matches, client.SessionTextMatch{SessionID: kinds[i].(string), Kind: kinds[i+1].(client.SessionTextMatchKind)})
	}
	return matches
}

func assertTextMatches(t testing.TB, got, want []client.SessionTextMatch) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("matches = %v, want %v", got, want)
	}
}

// Hard-won: 84c6e0274: Live search treated phrase delimiters as literal quote characters.
func TestGoldenSessionsFilterSearch(t *testing.T) {
	TagsTestingLock(t)
	defer skipWhileQueryDependenciesUnported(t)
	connection := textSearchIndex(t, []textSearchSession{
		{"said-by-user", [][2]string{{"user", "please fix the Zebra crossing"}}},
		{"said-by-agent", [][2]string{{"assistant", "the zebra is fixed"}}},
		{"only-in-tool", [][2]string{{"tool", "zebra stack trace"}, {"user", "hello"}}},
		{"both", [][2]string{{"assistant", "a ZEBRA appears"}, {"user", "a zebra please"}}},
		{"gone", [][2]string{{"user", "zebra"}}},
		{"billing", [][2]string{{"assistant", "October 1–31, USD before credits: café 東京"}}},
		{"scattered", [][2]string{{"user", "credits arrive after the USD before taxes"}}},
		{"split", [][2]string{{"user", "USD before"}, {"assistant", "credits"}}},
		{"quoted", [][2]string{{"user", "a literal \"quoted phrase\"; caféine"}}},
		{"short", [][2]string{{"assistant", `qx qy % _ \`}}},
		{"phrase-only-in-tool", [][2]string{{"tool", "USD before credits"}}},
	})
	initialLive := textSearchLive("said-by-user", "said-by-agent", "only-in-tool", "both")
	found, err := textMatchesIn(connection, "zebra", initialLive, false, &topLevelSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	assertTextMatches(t, found, textSearchMatches(
		"both", client.SessionTextMatchKindUser,
		"said-by-agent", client.SessionTextMatchKindAgent,
		"said-by-user", client.SessionTextMatchKindUser,
	))
	prettyFound, err := core.SerdeJSONPretty(found)
	if err != nil {
		t.Fatal(err)
	}
	var rendered strings.Builder
	fmt.Fprintf(&rendered, "=== controller text search response (%d matches) ===\n%s\n", len(found), prettyFound)
	live := textSearchLive("billing", "scattered", "split", "quoted", "short", "phrase-only-in-tool")
	recent, err := brokksessionwiki.Recent(connection, 100, nil, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var sessionIDs []string
	for _, row := range recent {
		if _, isLive := live[row.SessionID]; !isLive {
			continue
		}
		row := row
		if _, err := brokksessionwiki.SessionFromIndex(connection, &row); err != nil {
			t.Fatal(err)
		}
		sessionIDs = append(sessionIDs, row.SessionID)
	}
	slices.Sort(sessionIDs)
	for _, query := range []string{
		"\"usd before credits\"",
		"usd before credits",
		"october \"usd before credits\"",
		"\"usd before credits",
		"\"\"\"quoted phrase\"\"\"",
		"\"qx\" \"qy\"",
		"qx %_",
		"\"%\"",
		"\"_\"",
		"\"\\\"",
		"\"cafe\u0301\"",
		"\"東京\"",
		"café caf",
		"\"\"",
		"\" \"",
	} {
		found, err := textMatchesIn(connection, query, live, false, &topLevelSnapshot{})
		if err != nil {
			t.Fatal(err)
		}
		// The independently shipped index and our previews must agree on the
		// same query, including escapes and short/CJK terms.
		roles := conversationRoles
		tool := "mjolnir"
		indexed, err := brokksessionwiki.SearchWithRoles(connection, query, 100, &tool, nil, &roles)
		if err != nil {
			t.Fatal(err)
		}
		indexedIDs := map[string]struct{}{}
		for _, hit := range indexed {
			if _, isLive := live[hit.Row.SessionID]; isLive {
				indexedIDs[hit.Row.SessionID] = struct{}{}
			}
		}
		foundIDs := map[string]struct{}{}
		for _, hit := range found {
			foundIDs[hit.SessionID] = struct{}{}
		}
		if !mapsEqualKeys(foundIDs, indexedIDs) {
			t.Errorf("index disagreement for %s: found %v, index %v", core.RustDebugString(query), foundIDs, indexedIDs)
		}
		prettyFound, err := core.SerdeJSONPretty(found)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&rendered, "=== query %s ===\n", core.RustDebugString(query))
		fmt.Fprintf(&rendered, "%s\n", prettyFound)
		for _, id := range sessionIDs {
			preview, err := ftsHitTranscript(connection, id, query, 0, 4_000, false)
			if err != nil {
				t.Fatal(err)
			}
			_, hasIndexed := indexedIDs[id]
			if (len(preview.Blocks) != 0) != hasIndexed {
				t.Errorf("preview disagreement for %s in %s", core.RustDebugString(query), id)
			}
			if len(preview.Blocks) != 0 {
				prettyPreview, err := core.SerdeJSONPretty(preview)
				if err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(&rendered, "preview %s:\n", id)
				fmt.Fprintf(&rendered, "%s\n", prettyPreview)
			}
		}
	}
	core.AssertGolden(t, "testdata", "sessions-filter-search", rendered.String())
}

// The user-only filter excludes a session whose only match is an
// assistant message from every search the resume dialog runs, and keeps
// the session whose user said the term. Preview context around a user
// anchor may still be any role.
func TestUserOnlyExcludesAssistantOnlyMatches(t *testing.T) {
	TagsTestingLock(t)
	defer skipWhileQueryDependenciesUnported(t)
	connection := textSearchIndex(t, []textSearchSession{
		{"assistant-only", [][2]string{{"user", "please summarise the report"}, {"assistant", "the quokka verdict is ready"}}},
		{"user-said", [][2]string{{"user", "the quokka question"}, {"assistant", "noted"}}},
	})
	live := textSearchLive("assistant-only", "user-said")

	all, err := textMatchesIn(connection, "quokka", live, false, &topLevelSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	// The shorter user message ranks ahead of the longer assistant message,
	// rather than the sessions being returned in session-ID order.
	assertTextMatches(t, all, textSearchMatches(
		"user-said", client.SessionTextMatchKindUser,
		"assistant-only", client.SessionTextMatchKindAgent,
	))
	onlyUser, err := textMatchesIn(connection, "quokka", live, true, &topLevelSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	assertTextMatches(t, onlyUser, textSearchMatches("user-said", client.SessionTextMatchKindUser))

	visibility := newQueryVisibility(&topLevelSnapshot{}, mjimport.NewNativeScanCache())
	rowIDs := func(rows []client.WikiRow) []string {
		ids := []string{}
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		slices.Sort(ids)
		return ids
	}
	rows, err := queryRowsFrom(t.Context(), connection, "quokka", 10, sessionMembership(nil), false, false, visibility)
	if err != nil {
		t.Fatal(err)
	}
	assertIDs(t, rowIDs(rows), "assistant-only", "user-said")
	rows, err = queryRowsFrom(t.Context(), connection, "quokka", 10, sessionMembership(nil), false, true, visibility)
	if err != nil {
		t.Fatal(err)
	}
	assertIDs(t, rowIDs(rows), "user-said")
	// Both fixture sessions are titled "an indexed session", which no
	// message says: a title match alone lists them, but not with the filter.
	rows, err = queryRowsFrom(t.Context(), connection, "indexed", 10, sessionMembership(nil), false, false, visibility)
	if err != nil {
		t.Fatal(err)
	}
	assertIDs(t, rowIDs(rows), "assistant-only", "user-said")
	rows, err = queryRowsFrom(t.Context(), connection, "indexed", 10, sessionMembership(nil), false, true, visibility)
	if err != nil {
		t.Fatal(err)
	}
	assertIDs(t, rowIDs(rows))

	hasHit := func(transcript client.WikiHitTranscript) bool {
		for _, block := range transcript.Blocks {
			if len(block.Hits) > 0 {
				return true
			}
		}
		return false
	}
	preview, err := ftsHitTranscript(connection, "assistant-only", "quokka", 1, 4_000, false)
	if err != nil {
		t.Fatal(err)
	}
	if !hasHit(preview) {
		t.Fatalf("assistant-only preview must hit without the filter: %+v", preview)
	}
	preview, err = ftsHitTranscript(connection, "assistant-only", "quokka", 1, 4_000, true)
	if err != nil {
		t.Fatal(err)
	}
	if hasHit(preview) {
		t.Fatalf("assistant-only preview must not hit with the filter: %+v", preview)
	}
	preview, err = ftsHitTranscript(connection, "user-said", "quokka", 1, 4_000, true)
	if err != nil {
		t.Fatal(err)
	}
	if !hasHit(preview) {
		t.Fatalf("user-said preview must still hit with the filter: %+v", preview)
	}

	// A better-scoring non-live session must not enter the ranking or change
	// the live sessions' order.
	TagsTestingIndexRow(t, connection, "non-live", "mjolnir")
	queryTestInsertMessage(t, connection, "non-live", "user", "quokka")
	all, err = textMatchesIn(connection, "quokka", live, false, &topLevelSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	assertTextMatches(t, all, textSearchMatches(
		"user-said", client.SessionTextMatchKindUser,
		"assistant-only", client.SessionTextMatchKindAgent,
	))
	// A nil connection proves that no live IDs returns before querying.
	none, err := textMatchesIn(nil, "quokka", nil, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertTextMatches(t, none, textSearchMatches())
}

func mapsEqualKeys(left, right map[string]struct{}) bool {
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

func TestShortTokensMatchWithExplicitPrefixes(t *testing.T) {
	TagsTestingLock(t)
	defer skipWhileQueryDependenciesUnported(t)
	connection := textSearchIndex(t, []textSearchSession{
		{"a", [][2]string{{"user", "go to the zoo P2 v2"}}},
		{"b", [][2]string{{"assistant", "zoo"}}},
		{"c", [][2]string{{"tool", "zoo"}}},
	})
	got, err := textMatchesIn(connection, "zo*", textSearchLive("a", "b", "c"), false, &topLevelSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	assertTextMatches(t, got, textSearchMatches("b", client.SessionTextMatchKindAgent, "a", client.SessionTextMatchKindUser))
	for _, query := range []string{"P2", "v2"} {
		got, err := textMatchesIn(connection, query, textSearchLive("a"), false, &topLevelSnapshot{})
		if err != nil {
			t.Fatal(err)
		}
		assertTextMatches(t, got, textSearchMatches("a", client.SessionTextMatchKindUser))
	}
	// Punctuation is handled by the native tokenizer.
	got, err = textMatchesIn(connection, "%z", textSearchLive("a"), false, &topLevelSnapshot{})
	if err != nil {
		t.Fatal(err)
	}
	assertTextMatches(t, got, textSearchMatches())
}
