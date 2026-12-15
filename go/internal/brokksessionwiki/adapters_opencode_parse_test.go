// Port of the OpenCode and Muse tests of brokk-sessionwiki 0.34.30
// tests/parse.rs (opencode_multi_file_session, opencode_v2_sqlite_session)
// and tests/native_parser_metadata.rs (muse_private_copies_resolve_recorded_stream_id,
// opencode_directory_distinguishes_null_and_empty).
//
// The fixtures are tests/fixtures/opencode copied byte for byte.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestOpencodeMultiFileSession(t *testing.T) {
	// OpenCode splits a session across session/message/part JSON files; the
	// adapter is handed the session file and joins the rest from the store.
	adapter := ByName("opencode")
	if adapter == nil {
		t.Fatal("adapter exists")
	}
	s, err := ParseSession(adapter, filepath.Join("testdata", "fixtures", "opencode/storage/session/proj1/ses_aaa.json"))
	if err != nil {
		t.Fatal(err)
	}

	if s.Tool != "opencode" {
		t.Fatalf("got %q", s.Tool)
	}
	if s.Title != "Add retry to the HTTP client" { // from session.title
		t.Fatalf("got %q", s.Title)
	}
	if s.Project != "/home/dev/myapp" { // session.directory
		t.Fatalf("got %q", s.Project)
	}
	if s.Subagent {
		t.Fatal("not a subagent")
	}

	// reasoning parts are dropped; text parts and tool parts are folded into
	// compact summaries in id order; the malformed part file is skipped; the
	// patch part contributes no message.
	if got, want := ocTestRoles(s), []string{"user", "assistant", "tool", "tool", "tool", "tool"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !strings.Contains(s.Messages[0].Text, "retry with exponential backoff") {
		t.Fatalf("got %q", s.Messages[0].Text)
	}
	found := false
	for _, message := range s.Messages {
		if strings.Contains(message.Text, "3-attempt retry") {
			found = true
		}
		if strings.Contains(message.Text, "thinking about") { // reasoning dropped
			t.Fatalf("reasoning kept: %q", message.Text)
		}
	}
	if !found {
		t.Fatal("the assistant's reply is missing")
	}
	toolLines := []string{}
	for _, message := range s.Messages {
		if strings.HasPrefix(message.Text, "→ ") {
			toolLines = append(toolLines, message.Text)
		}
	}
	want := []string{
		"→ edit(/home/dev/myapp/src/http/client.ts) ⇒ ok · 1 line",
		"→ bash(false) ⇒ error · 2 lines — Command failed: exit 1",
		"→ read(README.md) ⇒ ok · 10 lines",
		"→ read(config.json) ⇒ pending",
	}
	if !slices.Equal(toolLines, want) {
		t.Fatalf("got %q, want %q", toolLines, want)
	}

	// epoch-millis timestamp is parsed (not an RFC3339 string).
	if s.Started == nil || !s.Started.Equal(ocTestMillis(1718630400000)) {
		t.Fatalf("got %v", s.Started)
	}
}

func TestOpencodeV2SQLiteSession(t *testing.T) {
	// OpenCode v2.1.1 schema (session_v2 and session_message in SQLite store)
	path := ocTestDatabase(t, ocTestV2(t))
	adapter := ByName("opencode")
	if adapter == nil {
		t.Fatal("adapter exists")
	}
	key := path + "\u001f" + "ses_v2_sanitized_001"
	s, err := ParseSessionKey(adapter, key)
	if err != nil {
		t.Fatal(err)
	}

	if s.Tool != "opencode" {
		t.Fatalf("got %q", s.Tool)
	}
	if s.Title != "Migrate authentication to JWT" {
		t.Fatalf("got %q", s.Title)
	}
	if s.Project != "/home/developer/opencode-v2-demo" {
		t.Fatalf("got %q", s.Project)
	}
	if s.RawCwd == nil || *s.RawCwd != "/home/developer/opencode-v2-demo" {
		t.Fatalf("got %v", s.RawCwd)
	}
	if id, ok := adapter.NativeID(key); !ok || id != "ses_v2_sanitized_001" {
		t.Fatalf("got %q, %v", id, ok)
	}
	if want := []string{"src/auth.ts", "src/routes.ts", "scripts/rebuild.sh"}; !slices.Equal(s.OperationalEditedPaths, want) {
		t.Fatalf("got %v, want %v", s.OperationalEditedPaths, want)
	}
	if s.Subagent {
		t.Fatal("not a subagent")
	}
	if got, want := ocTestRoles(s), []string{"user", "assistant", "tool", "assistant", "tool", "tool"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if s.Started == nil || !s.Started.Equal(ocTestMillis(1718630400000)) {
		t.Fatalf("got %v", s.Started)
	}
	if s.Ended == nil || !s.Ended.Equal(ocTestMillis(1718630500000)) {
		t.Fatalf("got %v", s.Ended)
	}
}

// ocNativeWriteLines is `write_lines` of native_parser_metadata.rs.
func ocNativeWriteLines(t testing.TB, path string, rows []any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lines := make([]string, len(rows))
	for i, row := range rows {
		lines[i] = museJSON(t, row)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ocNativeID is `native_id` of native_parser_metadata.rs.
func ocNativeID(adapter Adapter, path string) *string {
	id, ok := adapter.NativeID(path)
	if !ok {
		return nil
	}
	return &id
}

func ocTestOptEqual(got *string, want *string) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

func TestMusePrivateCopiesResolveRecordedStreamID(t *testing.T) {
	tmp := t.TempDir()
	adapter := MuseInSessionsRoot(tmp)
	path := filepath.Join(tmp, "private/session.jsonl")
	ocNativeWriteLines(t, path, []any{map[string]any{
		"schema_version": 1, "stream": map[string]any{"kind": "session", "id": "Native-MuSE"},
		"payload_type": "runtime.session.metadata", "payload_schema_version": 1,
		"payload": map[string]any{"record": map[string]any{"workspace_root": "/Muse/Root "}},
	}})
	if got := ocNativeID(adapter, path); !ocTestOptEqual(got, musePtr("Native-MuSE")) {
		t.Fatalf("got %v", got)
	}
	session, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if !ocTestOptEqual(session.RawCwd, musePtr("/Muse/Root ")) {
		t.Fatalf("got %v", session.RawCwd)
	}
	linkedDir := filepath.Join(tmp, "linked")
	if err := os.MkdirAll(linkedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(linkedDir, "session.jsonl")
	if _, err := core.InstallObstructingLink(path, linked); err != nil {
		t.Fatal(err)
	}
	id, ok, definitive := adapter.NativeIDDefinitive(linked)
	if !ok || id != "linked" || definitive {
		t.Fatalf("linked source: %q, %v, %v", id, ok, definitive)
	}
	gone := filepath.Join(tmp, "Archived-MuSE/session.jsonl")
	if got := ocNativeID(adapter, gone); !ocTestOptEqual(got, musePtr("Archived-MuSE")) {
		t.Fatalf("got %v", got)
	}
}

func TestOpencodeDirectoryDistinguishesNullAndEmpty(t *testing.T) {
	tmp := t.TempDir()
	adapter := ByName("opencode")
	if adapter == nil {
		t.Fatal("adapter exists")
	}
	db := filepath.Join(tmp, "opencode.db")
	conn := ocTestOpen(t, db)
	ocTestExec(t, conn,
		`CREATE TABLE session(id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
         CREATE TABLE message(id TEXT, session_id TEXT, time_created INTEGER, data TEXT);
         CREATE TABLE part(id TEXT, message_id TEXT, session_id TEXT, time_created INTEGER, data TEXT);`)
	for _, row := range []struct {
		id  string
		cwd *string
	}{
		{"LitERAL", musePtr("/OpenCode/SQL ")},
		{"NoCwd", nil},
		{"Empty", musePtr("")},
	} {
		var cwd any
		if row.cwd != nil {
			cwd = *row.cwd
		}
		ocTestExec(t, conn, "INSERT INTO session VALUES (?1, NULL, ?2, 'title', 10, 20)", row.id, cwd)
		key := db + "\u001f" + row.id
		if got := ocNativeID(adapter, key); !ocTestOptEqual(got, musePtr(row.id)) {
			t.Fatalf("%s: got %v", row.id, got)
		}
		session, err := adapter.ParseKey(key)
		if err != nil {
			t.Fatal(err)
		}
		if !ocTestOptEqual(session.RawCwd, row.cwd) {
			t.Fatalf("%s: got %v, want %v", row.id, session.RawCwd, row.cwd)
		}
	}
	legacy := filepath.Join(tmp, "Legacy-Key.json")
	if err := os.WriteFile(legacy, []byte(museJSON(t, map[string]any{"id": "Legacy-Literal", "directory": "/Legacy "})), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ocNativeID(adapter, legacy); !ocTestOptEqual(got, musePtr("Legacy-Literal")) {
		t.Fatalf("got %v", got)
	}
	session, err := adapter.Parse(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if !ocTestOptEqual(session.RawCwd, musePtr("/Legacy ")) {
		t.Fatalf("got %v", session.RawCwd)
	}
	if err := os.WriteFile(legacy, []byte(`{"id":"Legacy-Literal"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	session, err = adapter.Parse(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if session.RawCwd != nil {
		t.Fatalf("got %v", *session.RawCwd)
	}
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if got := ocNativeID(adapter, legacy); !ocTestOptEqual(got, musePtr("Legacy-Key")) {
		t.Fatalf("got %v", got)
	}
	if got := ocNativeID(adapter, "missing.db\u001fArchive"); !ocTestOptEqual(got, musePtr("Archive")) {
		t.Fatalf("got %v", got)
	}
}
