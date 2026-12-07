// Port of the Codex tests of brokk-sessionwiki 0.34.30
// tests/native_parser_metadata.rs.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func codexCompleted(item codexObj) codexObj {
	return codexObj{"type": "event_msg", "payload": codexObj{"type": "item_completed", "item": item}}
}

func TestCodexReadsPaginatedItemsAndLiteralCompressedIdentity(t *testing.T) {
	const suffix = "A1111111-AbCd-7890-aBcD-ABCDEF123456"
	tmp := t.TempDir()
	adapter := CodexInHome(tmp)
	path := filepath.Join(tmp, "rollout-2026-11-22T10-00-00-"+suffix+".jsonl.zst")
	rows := []codexObj{
		{"type": "session_meta", "payload": codexObj{"id": "Literal-Header-ID", "cwd": " ", "history_mode": "paginated"}},
		{"type": "session_meta", "payload": codexObj{"cwd": "/Native/Codex "}},
		codexCompleted(codexObj{"type": "ContextCompaction", "id": "compacted"}),
		codexCompleted(codexObj{"type": "UserMessage", "content": []any{
			codexObj{"text": "first"}, codexObj{"text": ""}, codexObj{"image": "skip"}, codexObj{"text": "second"},
		}}),
		codexCompleted(codexObj{"type": "AgentMessage", "content": []any{codexObj{"text": "reply"}, codexObj{"text": "continued"}}}),
		codexCompleted(codexObj{"type": "FileChange", "status": "completed", "changes": codexObj{
			"z-last ": codexObj{"type": "update", "unified_diff": "-old\n+new"}, "a-first": codexObj{},
		}}),
		codexCompleted(codexObj{"type": "FileChange", "status": "failed", "changes": codexObj{"bad": codexObj{}}}),
		codexCompleted(codexObj{"type": "FileChange", "status": "declined", "changes": codexObj{"declined": codexObj{}}}),
		codexCompleted(codexObj{"type": "FileChange", "changes": codexObj{"pending": codexObj{}}}),
		codexCompleted(codexObj{"type": "FileChange", "status": "completed", "changes": []any{"array"}}),
	}
	var lines []string
	for _, row := range rows[:5] {
		lines = append(lines, codexJSON(t, row))
	}
	// The sixth record is written by hand: the members of `changes` must
	// keep this order, which a sorted map would not.
	lines = append(lines, `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","status":"completed","changes":{"z-last ":{"type":"update","unified_diff":"-old\n+new"},"a-first":{}}}}}`)
	for _, row := range rows[6:] {
		lines = append(lines, codexJSON(t, row))
	}
	body := strings.Join(lines, "\n")
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoder.EncodeAll([]byte(body), nil), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := adapter.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawCwd == nil || *s.RawCwd != "/Native/Codex " {
		t.Fatalf("raw cwd %v", s.RawCwd)
	}
	if id, ok := adapter.NativeID(path); !ok || id != "Literal-Header-ID" {
		t.Fatalf("native id %q %v", id, ok)
	}
	if !s.CompactedPrefix {
		t.Fatal("compacted_prefix")
	}
	want := []codexRoleText{{RoleUser, "first\nsecond"}, {RoleAssistant, "reply\ncontinued"}}
	if got := codexRoleTexts(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if want := []string{"z-last ", "a-first"}; !reflect.DeepEqual(s.OperationalEditedPaths, want) {
		t.Fatalf("got %q want %q", s.OperationalEditedPaths, want)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if id, ok := adapter.NativeID(path); !ok || id != suffix {
		t.Fatalf("native id %q %v", id, ok)
	}
	if id, ok := adapter.NativeID(filepath.Join(filepath.Dir(path), "rollout-invalid.jsonl.zst")); ok {
		t.Fatalf("native id %q", id)
	}
}

func TestCodexHistoryKeysAndRegistryCwdAreLiteral(t *testing.T) {
	tmp := t.TempDir()
	db := filepath.Join(tmp, "thread_history_1.sqlite")
	conn, err := store.OpenConnection(db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec("CREATE TABLE thread_items (thread_id TEXT, rollout_ordinal INTEGER, created_at_ms INTEGER, item_json TEXT)"); err != nil {
		t.Fatal(err)
	}
	item := codexJSON(t, codexObj{
		"type": "fileChange", "cwd": "/item ", "status": "completed",
		"changes": []any{codexObj{"path": "edited ", "type": "update"}},
	})
	if _, err := conn.Exec("INSERT INTO thread_items VALUES ('LitERAThread', 0, 1, ?)", item); err != nil {
		t.Fatal(err)
	}
	state, err := store.OpenConnection(filepath.Join(tmp, "state_1.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if _, err := state.Exec(`CREATE TABLE threads (id TEXT, cwd TEXT, source TEXT);
        INSERT INTO threads VALUES ('LitERAThread', '/Native/Registry ', 'cli');`); err != nil {
		t.Fatal(err)
	}
	adapter := CodexHistoryInHome(tmp)
	key := db + "\u001fLitERAThread"
	s, err := adapter.ParseKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := adapter.NativeID(key); !ok || id != "LitERAThread" {
		t.Fatalf("native id %q %v", id, ok)
	}
	if s.RawCwd == nil || *s.RawCwd != "/Native/Registry " {
		t.Fatalf("raw cwd %v", s.RawCwd)
	}
	if want := []string{"edited "}; !reflect.DeepEqual(s.OperationalEditedPaths, want) {
		t.Fatalf("got %q want %q", s.OperationalEditedPaths, want)
	}
	if _, err := state.Exec("UPDATE threads SET cwd = '  '"); err != nil {
		t.Fatal(err)
	}
	again, err := adapter.ParseKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if again.RawCwd == nil || *again.RawCwd != "/item " {
		t.Fatalf("raw cwd %v", again.RawCwd)
	}
	if id, ok := adapter.NativeID("/missing.sqlite\u001fArchived"); !ok || id != "Archived" {
		t.Fatalf("native id %q %v", id, ok)
	}
	if id, ok := adapter.NativeID("/missing.sqlite"); ok {
		t.Fatalf("native id %q", id)
	}
}
