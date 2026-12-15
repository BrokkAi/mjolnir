// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/antigravity/tests.rs
// and of the antigravity test of tests/native_parser_metadata.rs.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// agyLive is the live capture the Rust tests include with include_str!.
func agyLive(t testing.TB) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "antigravity", "agy-1.5.7-linux.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func agyTranscript(t testing.TB, home, variant, id, name, content string) string {
	t.Helper()
	path := filepath.Join(home, variant, "brain", id, ".system_generated/logs", name)
	cdaWriteFile(t, path, content)
	return path
}

func agyEditLog(t testing.TB, status string) string {
	t.Helper()
	var log strings.Builder
	for _, row := range []cdaObject{
		{"step_index": 0, "type": "USER_INPUT", "created_at": "2026-11-13T12:00:00Z", "content": "<USER_REQUEST>Update auth</USER_REQUEST>", "cwd": "/work/example"},
		{"step_index": 1, "type": "PLANNER_RESPONSE", "tool_calls": []any{cdaObject{
			"name": "edit_file",
			"args": cdaObject{"Path": "src/auth.rs", "Replacement": "token = secret", "api_key": "sk-test_abcdefghijklmnopqrstuvwxyz0123456789"},
		}}},
		{"step_index": 2, "type": "GENERIC", "status": status, "content": "Edit result"},
	} {
		log.WriteString(cdaJSON(t, row) + "\n")
	}
	return log.String()
}

// agyConversationOf is `p.parent().unwrap().parent().unwrap().parent()`: the
// conversation directory of a log file.
func agyConversationOf(t testing.TB, log string) string {
	t.Helper()
	return filepath.Dir(filepath.Dir(filepath.Dir(log)))
}

func TestNativeCaptureParsesMessagesAndPairedTools(t *testing.T) {
	home := onDiskTempDir(t)
	path := agyTranscript(t, home, "antigravity-cli", "cli-session", "transcript.jsonl", agyLive(t))
	a := AntigravityCLIInHome(home)
	store := a.Store()
	if len(store.Keys) != 1 {
		t.Fatalf("keys = %v", store.Keys)
	}
	if store.HadError {
		t.Fatal("had error")
	}
	s, err := ParseSessionKey(a, store.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if s.Title != "Inspect the example project" {
		t.Fatalf("title = %q", s.Title)
	}
	if s.Project != "antigravity" {
		t.Fatalf("a nested read is not a workspace root: %q", s.Project)
	}
	if got := cdaCountRole(s, RoleUser); got != 1 {
		t.Fatalf("user messages = %d", got)
	}
	if got := cdaCountRole(s, RoleTool); got != 3 {
		t.Fatalf("tool messages = %d", got)
	}
	parsed, err := a.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.ID != s.ID {
		t.Fatalf("id = %q, want %q", parsed.ID, s.ID)
	}
	if _, ok := a.ModifiedAt(store.Keys[0].Key); !ok {
		t.Fatal("no modification time")
	}
}

func TestRootsAreIndependentAndIdsDoNotCollide(t *testing.T) {
	h := t.TempDir()
	for _, variant := range []string{"antigravity", "antigravity-cli"} {
		agyTranscript(t, h, variant, "same-id", "transcript.jsonl", agyLive(t))
	}
	ide := AntigravityInHome(h)
	cli := AntigravityCLIInHome(h)
	a := ide.Store()
	b := cli.Store()
	if len(a.Keys) != 1 || len(b.Keys) != 1 {
		t.Fatalf("keys = %v, %v", a.Keys, b.Keys)
	}
	ideSession, err := ide.ParseKey(a.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	cliSession, err := cli.ParseKey(b.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if ideSession.ID == cliSession.ID {
		t.Fatalf("both ids are %q", ideSession.ID)
	}
	ideScope, ideOK := ide.ReconcileScope()
	cliScope, cliOK := cli.ReconcileScope()
	if ideScope == cliScope && ideOK == cliOK {
		t.Fatalf("both scopes are %q", ideScope)
	}
	if !strings.HasPrefix(a.Keys[0].Key, strings.TrimRight(ideScope, string(filepath.Separator))) {
		t.Fatalf("key %q is not under %q", a.Keys[0].Key, ideScope)
	}
}

func TestFullAndCompactShareAKeyAndMetadataFingerprint(t *testing.T) {
	h := onDiskTempDir(t)
	compact := agyTranscript(t, h, "antigravity-cli", "s", "transcript.jsonl", agyLive(t))
	a := AntigravityCLIInHome(h)
	old := a.Store()
	first, err := a.ParseKey(old.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	id := first.ID
	full := agyTranscript(t, h, "antigravity-cli", "s", "transcript_full.jsonl",
		strings.ReplaceAll(agyLive(t), "Inspecting the example project.", "Full reply without truncation."))
	updated := a.Store()
	if old.Keys[0].Key != updated.Keys[0].Key {
		t.Fatalf("keys differ: %q, %q", old.Keys[0].Key, updated.Keys[0].Key)
	}
	if old.Keys[0].Token == updated.Keys[0].Token {
		t.Fatal("the metadata fingerprint must change")
	}
	s, err := a.ParseKey(updated.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != id {
		t.Fatalf("id = %q, want %q", s.ID, id)
	}
	if !slices.ContainsFunc(s.Messages, func(m Message) bool { return m.Text == "Full reply without truncation." }) {
		t.Fatal("the full log's reply is missing")
	}
	if err := os.Remove(full); err != nil {
		t.Fatal(err)
	}
	parsed, err := a.Parse(compact)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.ID != id {
		t.Fatalf("id = %q, want %q", parsed.ID, id)
	}
}

func TestAStaleFullLogDoesNotHideNewCompactTurns(t *testing.T) {
	h := t.TempDir()
	compact := agyTranscript(t, h, "antigravity-cli", "s", "transcript.jsonl", agyLive(t))
	full := agyTranscript(t, h, "antigravity-cli", "s", "transcript_full.jsonl", agyLive(t))
	a := AntigravityCLIInHome(h)
	before := a.Store()
	newer := agyLive(t) + cdaJSON(t, cdaObject{"step_index": 7, "type": "USER_INPUT", "content": "A new live turn"}) + "\n"
	cdaWriteFile(t, compact, newer)
	after := a.Store()
	if before.Keys[0].Token == after.Keys[0].Token {
		t.Fatal("the token must change with the compact log")
	}
	s, err := a.ParseKey(after.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(s.Messages, func(m Message) bool { return m.Text == "A new live turn" }) {
		t.Fatal("the new live turn is missing")
	}
	id := s.ID
	// Once the full log catches up, its richer content wins at equal coverage.
	cdaWriteFile(t, full, strings.ReplaceAll(newer, "A new live turn", "The full untruncated turn"))
	s, err = a.ParseKey(after.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if s.ID != id {
		t.Fatalf("id = %q, want %q", s.ID, id)
	}
	if !slices.ContainsFunc(s.Messages, func(m Message) bool { return m.Text == "The full untruncated turn" }) {
		t.Fatal("the full log's turn is missing")
	}
}

func TestOnlyCompletedEditsAreEvidenceAndArgumentsAreRedacted(t *testing.T) {
	h := t.TempDir()
	a := AntigravityCLIInHome(h)
	for _, status := range []string{"DONE", "ERROR", "RUNNING"} {
		p := agyTranscript(t, h, "antigravity-cli", "s", "transcript.jsonl", agyEditLog(t, status))
		s, err := ParseSession(a, p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(cdaSessionJSON(t, s), "sk-test_abcdefghijklmnopqrstuvwxyz0123456789") {
			t.Fatalf("%s: the secret survived", status)
		}
	}
}

func TestWindowedTranscriptsKeepMiddleEditProvenance(t *testing.T) {
	h := t.TempDir()
	text := agyEditLog(t, "DONE")
	text += cdaJSON(t, cdaObject{"step_index": 3, "type": "GENERIC", "content": strings.Repeat("x", 8000)}) + "\n"
	p := agyTranscript(t, h, "antigravity-cli", "s", "transcript.jsonl", text)
	a := AntigravityCLIInHome(h)
	whole, err := a.Parse(p)
	if err != nil {
		t.Fatal(err)
	}
	cdaWindow(t, 400, 100, 120)
	window, err := a.Parse(p)
	cdaWindowReset()
	if err != nil {
		t.Fatal(err)
	}
	if whole.ActionsPartial || !window.ActionsPartial {
		t.Fatalf("whole partial=%t, window partial=%t", whole.ActionsPartial, window.ActionsPartial)
	}
	if !slices.Equal(whole.OperationalEditedPaths, window.OperationalEditedPaths) {
		t.Fatalf("whole %q, window %q", whole.OperationalEditedPaths, window.OperationalEditedPaths)
	}
}

func TestMalformedLinesAndEmptyFilesAreTolerated(t *testing.T) {
	h := t.TempDir()
	a := AntigravityInHome(h)
	p := agyTranscript(t, h, "antigravity", "s", "transcript.jsonl", agyLive(t)+"\n{bad json")
	if _, err := a.Parse(p); err != nil {
		t.Fatal(err)
	}
	cdaWriteFile(t, p, "")
	if _, err := a.ParseKey(agyConversationOf(t, p)); err == nil {
		t.Fatal("an empty transcript parsed")
	}
}

func TestNativeSummarySuppliesWorkspaceTitleAndParent(t *testing.T) {
	h := t.TempDir()
	agyTranscript(t, h, "antigravity-cli", "s", "transcript.jsonl", agyLive(t))
	db := filepath.Join(h, "antigravity-cli/conversation_summaries.db")
	c, err := store.OpenConnection(db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Exec(`CREATE TABLE conversation_summaries(conversation_id TEXT,title TEXT,workspace_uris TEXT,parent_conversation_id TEXT); INSERT INTO conversation_summaries VALUES('s','Native title','["file:///work/my%20project"]','parent')`); err != nil {
		t.Fatal(err)
	}
	a := AntigravityCLIInHome(h)
	st := a.Store()
	s, err := a.ParseKey(st.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if s.Project != "/work/my project" {
		t.Fatalf("project = %q", s.Project)
	}
	if s.RawCwd == nil || *s.RawCwd != "/work/my project" {
		t.Fatalf("raw cwd = %v", s.RawCwd)
	}
	if s.Title != "Native title" {
		t.Fatalf("title = %q", s.Title)
	}
	if !s.Subagent {
		t.Fatal("a conversation with a parent is a subagent")
	}
}

func TestURIDecodingHandlesUnicodeAndWindows(t *testing.T) {
	for uri, want := range map[string]string{
		"file:///C:/work/a%20b": `C:\work\a b`,
		"file:///work/λ%20test": "/work/λ test",
	} {
		if got, ok := antigravityFileURI(uri); !ok || got != want {
			t.Fatalf("%s: %q, %v", uri, got, ok)
		}
	}
	if got, ok := antigravityFileURI("https://example.test/path"); ok {
		t.Fatalf("got %q", got)
	}
}

func TestMalformedPercentEscapesDoNotPanic(t *testing.T) {
	if got, ok := antigravityFileURI("file:///work/%€"); !ok || got != "/work/%€" {
		t.Fatalf("got %q, %v", got, ok)
	}
}

func TestSymlinkedTranscriptsCannotEscapeTheConversation(t *testing.T) {
	h := t.TempDir()
	p := agyTranscript(t, h, "antigravity-cli", "s", "transcript.jsonl", agyLive(t))
	// An ordinary Windows account can link only a directory, so there the
	// directory that holds the transcript leads outside.
	linked, plant := p, func(target, link string) error { return os.Symlink(target, link) }
	if runtime.GOOS == "windows" {
		linked, plant = filepath.Dir(p), core.InstallDirectoryLink
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Rename(linked, outside); err != nil {
		t.Fatal(err)
	}
	if err := plant(outside, linked); err != nil {
		t.Fatal(err)
	}
	a := AntigravityCLIInHome(h)
	if !a.Store().HadError {
		t.Fatal("an escaping transcript is a listing error")
	}
	if _, err := a.ParseKey(agyConversationOf(t, p)); err == nil {
		t.Fatal("an escaping transcript parsed")
	}
}

func TestNullableSummaryFieldsDoNotDiscardOtherConversations(t *testing.T) {
	h := t.TempDir()
	for _, id := range []string{"empty", "good"} {
		agyTranscript(t, h, "antigravity-cli", id, "transcript.jsonl", agyLive(t))
	}
	c, err := store.OpenConnection(filepath.Join(h, "antigravity-cli/conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Exec(`CREATE TABLE conversation_summaries(conversation_id TEXT,title TEXT,workspace_uris TEXT,parent_conversation_id TEXT); INSERT INTO conversation_summaries VALUES('empty',NULL,NULL,NULL); INSERT INTO conversation_summaries VALUES('good','Valid native title','["file:///work/example"]',NULL)`); err != nil {
		t.Fatal(err)
	}
	a := AntigravityCLIInHome(h)
	before := a.Store()
	find := func(st *Store) StoreKey {
		t.Helper()
		for _, key := range st.Keys {
			if strings.HasSuffix(key.Key, "good") {
				return key
			}
		}
		t.Fatal("no good conversation")
		return StoreKey{}
	}
	good := find(before)
	s, err := a.ParseKey(good.Key)
	if err != nil {
		t.Fatal(err)
	}
	if s.Title != "Valid native title" {
		t.Fatalf("title = %q", s.Title)
	}
	if _, err := c.Exec("UPDATE conversation_summaries SET title='Other update' WHERE conversation_id='empty'"); err != nil {
		t.Fatal(err)
	}
	after := a.Store()
	if good.Token != find(after).Token {
		t.Fatal("unrelated metadata must not invalidate this conversation")
	}
}

func TestAntigravityCliKeysUseTheConversationAndNativeWorkspace(t *testing.T) {
	tmp := t.TempDir()
	adapter := AntigravityCLIInHome(tmp)
	dir := filepath.Join(tmp, "antigravity-cli/brain/CoNversation")
	log := filepath.Join(dir, ".system_generated/logs/transcript_full.jsonl")
	steps := []cdaObject{
		{"type": "PLANNER_RESPONSE", "step_index": 1, "tool_calls": []any{cdaObject{
			"name": "write_to_file", "arguments": cdaObject{"Cwd": "/tool-cwd", "TargetFile": "/edited "},
		}}},
		{"type": "GENERIC", "step_index": 2, "status": "DONE", "cwd": "/Native/Project "},
	}
	write := func(rows ...cdaObject) {
		args := make([]any, len(rows))
		for i, row := range rows {
			args[i] = row
		}
		cdaWriteLines(t, log, args...)
	}
	write(steps...)
	if id, ok := adapter.NativeID(log); !ok || id != "CoNversation" {
		t.Fatalf("native id of the log = %q, %v", id, ok)
	}
	if id, ok := adapter.NativeID(dir); !ok || id != "CoNversation" {
		t.Fatalf("native id of the directory = %q, %v", id, ok)
	}
	s, err := adapter.Parse(log)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawCwd == nil || *s.RawCwd != "/Native/Project " {
		t.Fatalf("raw cwd = %v", s.RawCwd)
	}
	if want := []string{"/edited "}; !slices.Equal(s.OperationalEditedPaths, want) {
		t.Fatalf("edited paths = %q", s.OperationalEditedPaths)
	}
	write(steps[:1]...)
	s, err = adapter.Parse(log)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawCwd != nil {
		t.Fatalf("raw cwd = %q", *s.RawCwd)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if id, ok := adapter.NativeID(log); !ok || id != "CoNversation" {
		t.Fatalf("native id of the removed log = %q, %v", id, ok)
	}
}

// Go-only: modernc.org/sqlite hands back a time.Time for a TEXT value in a
// column declared DATETIME, where rusqlite hands back the text. The summary
// reader must see the stored value either way, or a database that declares
// its modification column as a timestamp would read as having none.
func TestSummaryTimestampColumnDeclaredAsDatetimeIsReadAsStored(t *testing.T) {
	db := filepath.Join(t.TempDir(), "conversation_summaries.db")
	c, err := store.OpenConnection(db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Exec(`CREATE TABLE conversation_summaries(conversation_id TEXT,title TEXT,workspace_uris TEXT,last_modified_time DATETIME);
INSERT INTO conversation_summaries VALUES('text','t','[]','2027-02-01 00:00:00+00:00');
INSERT INTO conversation_summaries VALUES('seconds','t','[]',1700000000);
INSERT INTO conversation_summaries VALUES('millis','t','[]',1700000000123);
INSERT INTO conversation_summaries VALUES('none','t','[]',NULL)`); err != nil {
		t.Fatal(err)
	}
	summaries, err := antigravityReadSummaries(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"text": 1801440000, "seconds": 1700000000, "millis": 1700000000}
	for id, seconds := range want {
		summary := summaries[id]
		if summary == nil || summary.updated == nil || summary.updated.Unix() != seconds {
			t.Fatalf("%s: %+v", id, summary)
		}
	}
	if summary := summaries["none"]; summary == nil || summary.updated != nil {
		t.Fatalf("none: %+v", summary)
	}
}
