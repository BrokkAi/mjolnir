// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/dsh.rs and the
// dsh test of tests/native_parser_metadata.rs.

package nativeparser

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestBridgeMessagesToolsMetadataAndRedaction(t *testing.T) {
	home := onDiskTempDir(t)
	root := filepath.Join(home, "sessions")
	path := filepath.Join(root, "sample.json")
	cdaWriteFile(t, path, cdaJSON(t, cdaObject{
		"id": "sample", "cwd": "/work/project", "title": "Repair search", "parent_session_id": "parent",
		"created_at": "2026-11-10T12:00:00Z", "updated_at": "2026-11-10T12:01:00Z",
		"messages": []any{
			cdaObject{"role": "system", "content": "private instructions"},
			cdaObject{"role": "user", "content": []any{
				cdaObject{"type": "text", "text": "repair search"},
				cdaObject{"type": "image_url", "image_url": cdaObject{"url": "data:ignored"}},
			}},
			cdaObject{"role": "assistant", "content": "I will edit it", "reasoning_content": "private reasoning", "tool_calls": []any{
				cdaObject{"id": "call1", "type": "function", "function": cdaObject{
					"name": "edit_file", "arguments": "{\"path\":\"src/search.rs\",\"new_text\":\"fixed ghp_123456\\u001b[31m789012345678901234\"}",
				}},
			}},
			cdaObject{"role": "tool", "tool_call_id": "call1", "content": "failed sk-abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJ"},
			cdaObject{"role": "assistant", "content": "retry"},
		},
		"tool_outcomes":    cdaObject{"call1": cdaObject{"status": "failed"}},
		"pending_steering": []any{cdaObject{"content": "not submitted yet"}},
	}))
	adapter := DshInHome(home)
	store := adapter.Store()
	if store.HadError {
		t.Fatal("store reported an error")
	}
	if len(store.Keys) != 1 {
		t.Fatalf("keys = %v", store.Keys)
	}
	if !slices.Equal(store.Files, []string{path}) {
		t.Fatalf("files = %v", store.Files)
	}
	scope, ok := adapter.ReconcileScope()
	if !ok || !strings.HasPrefix(store.Keys[0].Key, scope) {
		t.Fatalf("key %q is not under scope %q", store.Keys[0].Key, scope)
	}
	session, err := ParseSessionKey(adapter, store.Keys[0].Key)
	if err != nil {
		t.Fatal(err)
	}
	if session.Project != "/work/project" {
		t.Fatalf("project = %q", session.Project)
	}
	if session.Title != "Repair search" {
		t.Fatalf("title = %q", session.Title)
	}
	if session.Started == nil || session.Ended == nil || !session.Ended.After(*session.Started) {
		t.Fatalf("started %v, ended %v", session.Started, session.Ended)
	}
	if !session.Subagent {
		t.Fatal("a session with a parent is a subagent")
	}
	if got := cdaCountRole(session, RoleUser); got != 1 {
		t.Fatalf("user messages = %d", got)
	}
	var tool *ToolSummary
	for _, message := range session.Messages {
		if event, ok := message.Tool.(*ToolEventSummary); ok {
			tool = &event.Summary
			break
		}
	}
	if tool == nil {
		t.Fatal("no tool summary")
	}
	if tool.Name != "edit_file" {
		t.Fatalf("tool = %q", tool.Name)
	}
	if tool.IsError == nil || !*tool.IsError {
		t.Fatalf("is_error = %v", tool.IsError)
	}
	serialized := cdaSessionJSON(t, session)
	for _, excluded := range []string{
		"private instructions",
		"private reasoning",
		"not submitted yet",
		"sk-abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJ",
		"ghp_123456",
		"[31m",
		"data:ignored",
	} {
		if strings.Contains(serialized, excluded) {
			t.Fatalf("included %s", excluded)
		}
	}
	if !strings.Contains(serialized, "[redacted:github]") {
		t.Fatalf("expected redacted github token in bridge args: %s", serialized)
	}
}

func TestInvalidBridgeRecordDoesNotBecomeEmptySession(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "broken.json")
	for _, data := range []string{"{", "{}", "[]", "{\"messages\":null}"} {
		cdaWriteFile(t, file, data)
		if _, err := DshInHome(home).Parse(file); err == nil {
			t.Fatalf("%q parsed", data)
		}
	}
}

func TestMissingStoreIsNormalButNonDirectoryIsAListingError(t *testing.T) {
	home := t.TempDir()
	adapter := DshInHome(home)
	if adapter.Store().HadError {
		t.Fatal("a missing store is normal")
	}
	cdaWriteFile(t, filepath.Join(home, "sessions"), "not a directory")
	if !adapter.Store().HadError {
		t.Fatal("a non-directory is a listing error")
	}
}

func TestDiscoveryDoesNotFollowBridgeSymlinks(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "external.json")
	cdaWriteFile(t, external, "{\"messages\":[]}")
	if _, err := core.InstallObstructingLink(external, filepath.Join(root, "link.json")); err != nil {
		t.Fatal(err)
	}
	store := DshInHome(home).Store()
	// Native discovery conservatively protects old rows when a former
	// project/session directory might have been replaced by a symlink.
	if !store.HadError {
		t.Fatal("a symlink in the store is a listing error")
	}
	if len(store.Keys) != 0 {
		t.Fatalf("keys = %v", store.Keys)
	}
}

func TestDshNativeDecodesIdsAndAcpUsesItsFileHeader(t *testing.T) {
	tmp := t.TempDir()
	native := DshInHome(tmp)
	dir := filepath.Join(tmp, "sessions/project/ID~002F~D83D~DE00.ext")
	log := filepath.Join(dir, "session.v2.jsonl")
	cdaWriteLines(t, log,
		cdaObject{"type": "session", "version": 2, "id": "ID/😀.ext", "cwd": "/Dsh/Native ", "createdAt": 1, "delegationDepth": 0, "isSeeded": false},
		cdaObject{"type": "tool/call", "seq": 1, "time": 2, "data": cdaObject{"callId": "x", "name": "write", "arguments": cdaObject{"file_path": "dsh-edited ", "content": "body"}}},
	)
	if id, ok := native.NativeID(dir); !ok || id != "ID/😀.ext" {
		t.Fatalf("native id = %q, %v", id, ok)
	}
	s, err := native.Parse(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawCwd == nil || *s.RawCwd != "/Dsh/Native " {
		t.Fatalf("raw cwd = %v", s.RawCwd)
	}
	if want := []string{"dsh-edited "}; !slices.Equal(s.OperationalEditedPaths, want) {
		t.Fatalf("edited paths = %q", s.OperationalEditedPaths)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if id, ok := native.NativeID(dir); !ok || id != "ID/😀.ext" {
		t.Fatalf("native id after the log is gone = %q, %v", id, ok)
	}
	if id, ok := native.NativeID(filepath.Join(filepath.Dir(dir), "bad~encoding")); ok {
		t.Fatalf("native id of a bad encoding = %q", id)
	}
	acp := DshACPDefault()
	path := filepath.Join(tmp, "Archive-Stem.json")
	cdaWriteFile(t, path, cdaJSON(t, cdaObject{"id": "ACP-Literal", "cwd": "/Dsh/ACP ", "messages": []any{cdaObject{"role": "user", "content": "hello"}}}))
	if id, ok := acp.NativeID(path); !ok || id != "ACP-Literal" {
		t.Fatalf("acp native id = %q, %v", id, ok)
	}
	parsed, err := acp.Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.RawCwd == nil || *parsed.RawCwd != "/Dsh/ACP " {
		t.Fatalf("acp raw cwd = %v", parsed.RawCwd)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if id, ok := acp.NativeID(path); !ok || id != "Archive-Stem" {
		t.Fatalf("acp native id after the file is gone = %q, %v", id, ok)
	}
}
