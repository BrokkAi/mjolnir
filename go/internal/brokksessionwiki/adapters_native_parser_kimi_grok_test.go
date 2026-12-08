// Port of the Kimi Code and Grok Build tests of brokk-sessionwiki 0.34.30
// tests/native_parser_metadata.rs.

package brokksessionwiki

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

// nativeWriteLines is the test file's `write_lines`: the records, one per
// line, with a trailing newline, in a freshly created directory.
func nativeWriteLines(t *testing.T, path string, rows []any) {
	t.Helper()
	kgMkdirAll(t, filepath.Dir(path))
	body := kgJSONLines(t, rows)
	kgWrite(t, path, body+"\n")
}

func TestKimiRecursiveWiresUsePerFileIdsAndLiteralCwd(t *testing.T) {
	tmp := t.TempDir()
	adapter := KimiCodeInHome(tmp)
	dir := filepath.Join(tmp, "sessions/KiMi")
	wire := filepath.Join(dir, "agents/main/wire.jsonl")
	event := func(ev any) any { return grokMap{"type": "context.append_loop_event", "event": ev} }
	call := func(id string, args any) any {
		return event(grokMap{"type": "tool.call", "toolCallId": id, "name": "Edit", "args": args})
	}
	result := func(id string, isError bool) any {
		return event(grokMap{"type": "tool.result", "toolCallId": id, "result": grokMap{"isError": isError}})
	}
	prompt := func(text string) any {
		return grokMap{"type": "turn.prompt", "origin": grokMap{"kind": "user"}, "input": text}
	}
	marker := grokMap{"type": "context.compacted"}
	nativeWriteLines(t, wire, []any{
		marker,
		prompt("main"),
		call("shared", grokMap{"path": "main ", "file_path": "wrong"}),
		call("main-only", grokMap{"path": "unpaired"}),
		result("shared", false),
	})
	nativeWriteLines(t, filepath.Join(dir, "agents/nested/x/edited.jsonl"), []any{
		result("main-only", false),
		call("shared", grokMap{"path": "failed"}),
		result("shared", true),
		call("child", grokMap{"file_path": "child  "}),
		result("child", false),
		prompt("child"),
	})
	if runtime.GOOS != "windows" { // Rust: #[cfg(unix)]
		outside := filepath.Join(tmp, "outside")
		nativeWriteLines(t, filepath.Join(outside, "escaped.jsonl"), []any{
			call("escape", grokMap{"path": "symlink"}),
			result("escape", false),
		})
		if err := os.Symlink(outside, filepath.Join(dir, "agents/escaped")); err != nil {
			t.Fatal(err)
		}
	}
	state := filepath.Join(dir, "state.json")
	kgWrite(t, state, kgJSON(t, grokMap{"workDir": " ", "cwd": "/Literal/../Kimi  "}))
	nativeWriteLines(t, filepath.Join(tmp, "session_index.jsonl"), []any{
		grokMap{"sessionId": "KiMi", "sessionDir": dir, "workDir": "/index/../Other "},
	})
	s, err := adapter.Parse(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawCwd == nil || *s.RawCwd != "/Literal/../Kimi  " {
		t.Fatalf("raw_cwd %v", s.RawCwd)
	}
	if id, ok := adapter.NativeID(dir); !ok || id != "KiMi" {
		t.Fatalf("native id %q, %v", id, ok)
	}
	if !slices.Equal(s.OperationalEditedPaths, []string{"main ", "child  "}) {
		t.Fatalf("edited: %q", s.OperationalEditedPaths)
	}
	if !s.CompactedPrefix {
		t.Fatal("compacted_prefix")
	}
	var users []string
	for _, m := range s.Messages {
		if m.Role == RoleUser {
			users = append(users, m.Text)
		}
	}
	if !slices.Equal(users, []string{"main"}) {
		t.Fatalf("users: %q", users)
	}
	if err := os.Remove(state); err != nil {
		t.Fatal(err)
	}
	nativeWriteLines(t, wire, []any{prompt("main"), marker})
	s, err = adapter.Parse(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawCwd == nil || *s.RawCwd != "/index/../Other " {
		t.Fatalf("raw_cwd %v", s.RawCwd)
	}
	if s.CompactedPrefix {
		t.Fatal("compacted_prefix after a prompt")
	}
	if id, ok := adapter.NativeID(filepath.Join(filepath.Dir(dir), "Archived")); !ok || id != "Archived" {
		t.Fatalf("native id %q, %v", id, ok)
	}
}

func TestGrokThoughtAndWriteEvidenceSurviveNativeCompaction(t *testing.T) {
	tmp := t.TempDir()
	adapter := GrokBuildInHome(tmp)
	dir := filepath.Join(tmp, "sessions/%2FDecoded%20Cwd/GroK-ID")
	log := filepath.Join(dir, "chat_history.jsonl")
	marker := grokMap{"type": "user", "synthetic_reason": "compaction_meta", "content": "hidden compaction"}
	prompt := grokMap{"type": "user", "content": "actual prompt"}
	nativeWriteLines(t, log, []any{
		marker,
		prompt,
		grokMap{"type": "reasoning", "summary": []any{grokMap{"type": "summary_text", "text": "Think"}}},
		grokMap{"type": "assistant", "tool_calls": []any{
			grokMap{"name": "search_replace", "id": "ok", "arguments": "{\"file_path\":\"ok \"}"},
			grokMap{"name": "search_replace", "id": "fail", "arguments": grokMap{"file_path": "failed"}},
			grokMap{"name": "search_replace", "id": "pending", "arguments": grokMap{"file_path": "pending"}},
		}},
		grokMap{"type": "tool_result", "tool_call_id": "fail", "is_error": true},
		grokMap{"type": "tool_result", "tool_call_id": "ok"},
	})
	summary := filepath.Join(dir, "summary.json")
	kgWrite(t, summary, kgJSON(t, grokMap{"info": grokMap{"cwd": "../Native  "}}))
	s, err := adapter.Parse(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawCwd == nil || *s.RawCwd != "../Native  " {
		t.Fatalf("raw_cwd %v", s.RawCwd)
	}
	if id, ok := adapter.NativeID(dir); !ok || id != "GroK-ID" {
		t.Fatalf("native id %q, %v", id, ok)
	}
	if !slices.Equal(s.OperationalEditedPaths, []string{"ok "}) {
		t.Fatalf("edited: %q", s.OperationalEditedPaths)
	}
	if !s.CompactedPrefix {
		t.Fatal("compacted_prefix")
	}
	if !slices.ContainsFunc(s.Messages, func(m Message) bool {
		return m.Role == RoleAssistant && m.IsThought && m.Text == "Think"
	}) {
		t.Fatalf("no thought: %+v", s.Messages)
	}
	if slices.ContainsFunc(s.Messages, func(m Message) bool { return m.Text == "hidden compaction" }) {
		t.Fatal("the compaction text became a message")
	}
	if err := os.Remove(summary); err != nil {
		t.Fatal(err)
	}
	nativeWriteLines(t, log, []any{prompt, marker})
	s, err = adapter.Parse(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawCwd == nil || *s.RawCwd != "/Decoded Cwd" {
		t.Fatalf("raw_cwd %v", s.RawCwd)
	}
	if s.CompactedPrefix {
		t.Fatal("compacted_prefix after a prompt")
	}
}
