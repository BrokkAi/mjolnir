// Test helpers shared by the Claude Code, DSH and Antigravity adapter tests.

package brokksessionwiki

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// cdaObject is a JSON object literal, `json!({...})` in the Rust tests.
type cdaObject = map[string]any

// cdaJSON is `Value::to_string`: compact serde_json text.
func cdaJSON(t testing.TB, value any) string {
	t.Helper()
	data, err := core.SerdeJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// onDiskTempDir is t.TempDir spelled as on disk. An adapter canonicalizes its
// root (CanonicalizeAsRecorded), so its keys, scopes, files and the session
// ids hashed from keys use that spelling. macOS's temporary directory is
// under /var, a symlink to /private/var, so a test that compares those with
// paths it built from the raw t.TempDir must start from the canonical one.
func onDiskTempDir(t testing.TB) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// cdaWriteFile writes data to path, creating its directory.
func cdaWriteFile(t testing.TB, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// cdaWriteLines writes each row as a line of JSON (the tests' `write_lines`).
func cdaWriteLines(t testing.TB, path string, rows ...any) {
	t.Helper()
	var body strings.Builder
	for _, row := range rows {
		body.WriteString(cdaJSON(t, row))
		body.WriteString("\n")
	}
	cdaWriteFile(t, path, body.String())
}

// cdaClone is a copy of a JSON object literal (`header.clone()`).
func cdaClone(object cdaObject) cdaObject { return maps.Clone(object) }

// cdaSetMtime sets a file's modification time.
func cdaSetMtime(t testing.TB, path string, modified time.Time) {
	t.Helper()
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
}

// cdaSessionJSON is the text `serde_json::to_string(&session)` would write,
// as far as the tests need it: every field the session carries, so a test can
// look for text that must not appear anywhere in it.
func cdaSessionJSON(t testing.TB, session *Session) string {
	t.Helper()
	messages := make([]any, 0, len(session.Messages))
	for _, message := range session.Messages {
		entry := cdaObject{"role": string(message.Role), "text": message.Text, "ts": message.Ts}
		if message.IsThought {
			entry["is_thought"] = true
		}
		switch event := message.Tool.(type) {
		case *ToolEventPart:
			switch part := event.Part.(type) {
			case ToolPartCall:
				entry["tool"] = cdaObject{"kind": "part", "value": cdaObject{"call": cdaObject{
					"id": part.Call.ID, "name": part.Call.Name, "args": part.Call.Args,
				}}}
			case ToolPartResult:
				entry["tool"] = cdaObject{"kind": "part", "value": cdaObject{"result": cdaObject{
					"call_id": part.Result.CallID, "text": part.Result.Text, "is_error": part.Result.IsError,
				}}}
			}
		case *ToolEventSummary:
			entry["tool"] = cdaObject{"kind": "summary", "value": cdaObject{
				"name": event.Summary.Name, "args": event.Summary.Args, "output": event.Summary.Output,
				"is_error": event.Summary.IsError, "lines": event.Summary.Lines,
			}}
		}
		messages = append(messages, entry)
	}
	return cdaJSON(t, cdaObject{
		"id": session.ID, "tool": session.Tool, "path": session.Path, "project": session.Project,
		"started": session.Started, "ended": session.Ended, "title": session.Title,
		"subagent": session.Subagent, "messages": messages,
	})
}

// cdaRoles is the role label of every message.
func cdaRoles(session *Session) []string {
	roles := make([]string, len(session.Messages))
	for i, message := range session.Messages {
		roles[i] = message.Role.Label()
	}
	return roles
}

// cdaCountRole is how many messages have the role.
func cdaCountRole(session *Session, role Role) int {
	count := 0
	for _, message := range session.Messages {
		if message.Role == role {
			count++
		}
	}
	return count
}

// cdaWindow sets the byte window adapters read over-cap sessions with, for the
// rest of the test (Rust's `TEST_WINDOW`).
func cdaWindow(t testing.TB, limit, head, tail uint64) {
	t.Helper()
	windowLimitsOverride.Store(&[3]uint64{limit, head, tail})
	t.Cleanup(func() { windowLimitsOverride.Store(nil) })
}

// cdaWindowReset lifts the byte window (`TEST_WINDOW.set(None)`).
func cdaWindowReset() { windowLimitsOverride.Store(nil) }
