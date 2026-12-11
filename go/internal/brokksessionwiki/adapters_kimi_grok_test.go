// Go-only test helpers for the Kimi Code and Grok Build tests: Rust's
// `serde_json::json!` and `to_string`, and `File::set_times`.

package brokksessionwiki

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// kgJSONValue converts the Go literals tests write (maps, slices, strings,
// ints, bools, nil) into jsonvalue's representation, objects with their keys
// sorted as serde_json's default map keeps them.
func kgJSONValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		object := make(map[string]any, len(v))
		for key, member := range v {
			object[key] = kgJSONValue(member)
		}
		return jsonvalue.ObjectOf(object)
	case []any:
		array := make([]any, len(v))
		for i, element := range v {
			array[i] = kgJSONValue(element)
		}
		return array
	case int:
		return int64(v)
	case []string:
		array := make([]any, len(v))
		for i, element := range v {
			array[i] = element
		}
		return array
	}
	return value
}

// kgJSON is `value.to_string()`.
func kgJSON(t testing.TB, value any) string {
	t.Helper()
	encoded, err := jsonvalue.Marshal(kgJSONValue(value))
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// kgJSONLines is the records as `Vec<Value>` joined with newlines, as the
// Rust fixtures write them (no trailing newline).
func kgJSONLines(t testing.TB, records []any) string {
	t.Helper()
	lines := make([]string, len(records))
	for i, record := range records {
		lines[i] = kgJSON(t, record)
	}
	return strings.Join(lines, "\n")
}

func kgWrite(t testing.TB, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func kgMkdirAll(t testing.TB, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func kgAppend(t testing.TB, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// kgSetModified is `File::set_times` with only a modified time.
func kgSetModified(t testing.TB, path string, modified time.Time) {
	t.Helper()
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
}

func kgEpochPlus(seconds int64) time.Time { return time.Unix(seconds, 0) }

func kgCanonical(t testing.TB, path string) string {
	t.Helper()
	canonical, err := core.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

// kgWindow limits session windowing for one parse, as Rust's `TEST_WINDOW`
// does, and returns the function that lifts it.
func kgWindow(limit, head, tail uint64) func() {
	windowLimitsOverride.Store(&[3]uint64{limit, head, tail})
	return func() { windowLimitsOverride.Store(nil) }
}

// kgSessionJSON is `serde_json::to_string(&session)`: the serialized form of
// a session, for the tests that assert a secret never reaches it.
func kgSessionJSON(t testing.TB, session *Session) string {
	t.Helper()
	timestamp := func(ts *time.Time) any {
		if ts == nil {
			return nil
		}
		return ts.UTC().Format(time.RFC3339Nano)
	}
	messages := make([]any, len(session.Messages))
	for i, message := range session.Messages {
		object := map[string]any{
			"role": message.Role.Label(),
			"text": message.Text,
			"ts":   timestamp(message.Ts),
		}
		if message.IsThought {
			object["is_thought"] = true
		}
		switch tool := message.Tool.(type) {
		case *ToolEventPart:
			switch part := tool.Part.(type) {
			case ToolPartCall:
				object["tool"] = map[string]any{"kind": "part", "value": map[string]any{"call": map[string]any{
					"id": kgOptional(part.Call.ID), "name": part.Call.Name, "args": part.Call.Args,
				}}}
			case ToolPartResult:
				object["tool"] = map[string]any{"kind": "part", "value": map[string]any{"result": map[string]any{
					"call_id": kgOptional(part.Result.CallID), "text": part.Result.Text, "is_error": part.Result.IsError,
				}}}
			}
		case *ToolEventSummary:
			summary := tool.Summary
			var lines any
			if summary.Lines != nil {
				lines = int64(*summary.Lines)
			}
			var isError any
			if summary.IsError != nil {
				isError = *summary.IsError
			}
			object["tool"] = map[string]any{"kind": "summary", "value": map[string]any{
				"name": summary.Name, "args": summary.Args, "output": kgOptional(summary.Output),
				"is_error": isError, "lines": lines,
			}}
		}
		messages[i] = object
	}
	return kgJSON(t, map[string]any{
		"id":       session.ID,
		"tool":     session.Tool,
		"path":     session.Path,
		"project":  session.Project,
		"started":  timestamp(session.Started),
		"ended":    timestamp(session.Ended),
		"title":    session.Title,
		"subagent": session.Subagent,
		"messages": messages,
	})
}

func kgOptional(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// kgCall is the tool call a message carries before pairing.
func kgCall(message Message) (ToolCall, bool) {
	event, ok := message.Tool.(*ToolEventPart)
	if !ok {
		return ToolCall{}, false
	}
	part, ok := event.Part.(ToolPartCall)
	return part.Call, ok
}

// kgResult is the tool result a message carries before pairing.
func kgResult(message Message) (ToolResult, bool) {
	event, ok := message.Tool.(*ToolEventPart)
	if !ok {
		return ToolResult{}, false
	}
	part, ok := event.Part.(ToolPartResult)
	return part.Result, ok
}

// kgHasSummary is whether a message carries a paired tool summary.
func kgHasSummary(message Message) bool {
	_, ok := message.Tool.(*ToolEventSummary)
	return ok
}

func kgCountRole(session *Session, role Role) int {
	count := 0
	for _, message := range session.Messages {
		if message.Role == role {
			count++
		}
	}
	return count
}
