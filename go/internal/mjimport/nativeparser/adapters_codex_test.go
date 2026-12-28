// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/codex.rs.

package nativeparser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// codexObj is a JSON object literal. Rust's `json!` builds a serde_json Map
// that is sorted by key (the crate does not enable preserve_order), so
// codexJSON writes members in sorted order too.
type codexObj = map[string]any

// codexValue converts the maps of a literal to jsonvalue objects.
func codexValue(v any) any {
	switch value := v.(type) {
	case codexObj:
		out := make(map[string]any, len(value))
		for key, member := range value {
			out[key] = codexValue(member)
		}
		return jsonvalue.ObjectOf(out)
	case []any:
		out := make([]any, len(value))
		for i, element := range value {
			out[i] = codexValue(element)
		}
		return out
	case []codexObj:
		out := make([]any, len(value))
		for i, element := range value {
			out[i] = codexValue(element)
		}
		return out
	}
	return v
}

// codexJSON is `Value::to_string`.
func codexJSON(t testing.TB, v any) string {
	t.Helper()
	encoded, err := jsonvalue.Marshal(codexValue(v))
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func codexDialogueFixture(source int, role Role, text, turn string) codexObj {
	var blocks []any
	for _, line := range strings.Split(text, "\n") {
		blocks = append(blocks, codexObj{"text": line})
	}
	var kind string
	var payload codexObj
	switch {
	case source == 0:
		kind, payload = "response_item", codexObj{"type": "message", "role": role.Label(), "content": blocks}
	case source == 1 && role == RoleUser:
		kind, payload = "event_msg", codexObj{"type": "user_message", "message": text}
	case source == 1 && role == RoleAssistant:
		kind, payload = "event_msg", codexObj{"type": "agent_message", "message": text}
	case source == 2 && (role == RoleUser || role == RoleAssistant):
		itemType := "AgentMessage"
		if role == RoleUser {
			itemType = "UserMessage"
		}
		kind, payload = "event_msg", codexObj{"type": "item_completed", "item": codexObj{"type": itemType, "content": blocks}}
	default:
		panic("unreachable")
	}
	if turn != "" {
		payload["turn_id"] = turn
	}
	return codexObj{"type": kind, "payload": payload}
}

func codexWriteRollout(t testing.TB, file string, rows []codexObj) {
	t.Helper()
	lines := make([]string, len(rows))
	for i, row := range rows {
		lines[i] = codexJSON(t, row)
	}
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
}

func codexParseFile(t testing.TB, file string, compressed bool) *Session {
	t.Helper()
	if compressed {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		file += ".zst"
		if err := os.WriteFile(file, zstdFrame(t, string(data)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	session, err := CodexDefault().Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func codexParse(t testing.TB, file string) *Session {
	t.Helper()
	return codexParseFile(t, file, false)
}

type codexRoleText struct {
	role Role
	text string
}

func codexRoleTexts(session *Session) []codexRoleText {
	var out []codexRoleText
	for _, message := range session.Messages {
		out = append(out, codexRoleText{message.Role, message.Text})
	}
	return out
}

func codexTexts(session *Session) []string {
	out := []string{}
	for _, message := range session.Messages {
		if message.Role != RoleTool {
			out = append(out, message.Text)
		}
	}
	return out
}

func codexPermutations() [][3]int {
	return [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
}

func TestDialogueMirrorsPreserveSameTurnRepeatsAndFirstArrivalOrder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-test.jsonl")
	for _, order := range codexPermutations() {
		records := []codexObj{
			{"type": "event_msg", "payload": codexObj{"type": "turn_started", "turn_id": "first"}},
		}
		// Two same-text occurrences from the first source, including a
		// late canonical mirror after the intervening assistant reply.
		for _, source := range order {
			records = append(records,
				codexDialogueFixture(source, RoleUser, "repeat", "first"),
				codexDialogueFixture(source, RoleAssistant, "same\nreply", "first"),
				codexDialogueFixture(source, RoleUser, "repeat", "first"),
				codexDialogueFixture(source, RoleAssistant, "same\nreply", "first"),
			)
		}
		for i := len(order) - 1; i >= 0; i-- {
			source := order[i]
			records = append(records,
				codexDialogueFixture(source, RoleUser, "repeat", "next"),
				codexDialogueFixture(source, RoleAssistant, "same\nreply", "next"),
			)
		}
		codexWriteRollout(t, file, records)
		session := codexParse(t, file)
		var want []codexRoleText
		for i := 0; i < 3; i++ {
			want = append(want, codexRoleText{RoleUser, "repeat"}, codexRoleText{RoleAssistant, "same\nreply"})
		}
		if got := codexRoleTexts(session); !reflect.DeepEqual(got, want) {
			t.Fatalf("source order %v: got %v want %v", order, got, want)
		}
	}
}

func TestDialogueAdoptsUntaggedMirrorsBeforeLateTurnIds(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-test.jsonl")
	var records []codexObj
	for _, id := range []string{"first", "next"} {
		records = append(records,
			codexDialogueFixture(1, RoleUser, "repeat", ""),
			codexDialogueFixture(1, RoleAssistant, "same reply", ""),
			codexDialogueFixture(0, RoleUser, "repeat", ""),
			codexDialogueFixture(2, RoleUser, "repeat", id),
			codexDialogueFixture(2, RoleAssistant, "same reply", id),
			codexDialogueFixture(0, RoleAssistant, "same reply", ""),
		)
	}
	codexWriteRollout(t, file, records)
	s := codexParse(t, file)
	want := []codexRoleText{{RoleUser, "repeat"}, {RoleAssistant, "same reply"}, {RoleUser, "repeat"}, {RoleAssistant, "same reply"}}
	if got := codexRoleTexts(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestDeclinedAndFailedFileChangesCancelTheRawPatchMirror(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-test.jsonl")
	call := func(id, path string) codexObj {
		return codexObj{
			"type": "response_item",
			"payload": codexObj{
				"type": "custom_tool_call", "name": "apply_patch", "call_id": id,
				"input": fmt.Sprintf("*** Begin Patch\n*** Add File: %s\n+content\n*** End Patch", path),
			},
		}
	}
	result := codexObj{
		"type": "response_item",
		"payload": codexObj{
			"type": "custom_tool_call_output", "call_id": "legacy", "output": "patch rejected by user",
		},
	}
	settle := func(id, status, path string) codexObj {
		return codexObj{
			"type": "event_msg",
			"payload": codexObj{
				"type": "item_completed",
				"item": codexObj{"type": "FileChange", "id": id, "status": status, "changes": codexObj{path: codexObj{}}},
			},
		}
	}
	records := []codexObj{
		call("declined", "declined.rs"),
		settle("declined", "declined", "declined.rs"),
		settle("failed", "failed", "failed.rs"),
		call("failed", "failed.rs"),
		call("legacy", "legacy.rs"),
		result,
		call("success", "success.rs"),
		settle("success", "completed", "success.rs"),
	}
	codexWriteRollout(t, file, records)
	for _, compressed := range []bool{false, true} {
		session := codexParseFile(t, file, compressed)
		if want := []string{"success.rs"}; !reflect.DeepEqual(session.OperationalEditedPaths, want) {
			t.Fatalf("compressed %v: got %v want %v", compressed, session.OperationalEditedPaths, want)
		}
	}
}

func TestDialogueReconcilesAttachmentLabelsAndLegacyChunkConcatenation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-test.jsonl")
	response := codexDialogueFixture(0, RoleUser, "Describe this", "one")
	response["payload"].(codexObj)["content"] = []any{
		codexObj{"type": "input_text", "text": "Describe this"},
		codexObj{"type": "input_text", "text": `<audio name=[Audio #1] path="/local.wav">`},
		codexObj{"type": "input_audio", "input_audio": codexObj{"data": "QUJD", "format": "wav"}},
		codexObj{"type": "input_text", "text": "</audio>"},
	}
	completion := codexDialogueFixture(2, RoleUser, "Describe this", "one")
	completion["payload"].(codexObj)["item"].(codexObj)["content"] = []any{
		codexObj{"type": "text", "text": "Describe this"},
		codexObj{"type": "localAudio", "path": "/local.wav"},
	}
	attachment := []codexObj{
		response,
		completion,
		codexDialogueFixture(1, RoleUser, "Describe this", "one"),
	}
	chunks := []codexObj{
		codexDialogueFixture(0, RoleUser, "Explain this\ncode", "two"),
		codexDialogueFixture(1, RoleUser, "Explain thiscode", "two"),
		codexDialogueFixture(2, RoleUser, "Explain this\ncode", "two"),
	}
	for _, order := range [][3]int{{0, 1, 2}, {1, 2, 0}, {2, 0, 1}} {
		var records []codexObj
		for _, i := range order {
			records = append(records, attachment[i])
		}
		for _, i := range order {
			records = append(records, chunks[i])
		}
		codexWriteRollout(t, file, records)
		for _, compressed := range []bool{false, true} {
			session := codexParseFile(t, file, compressed)
			firstChunks := "Explain this\ncode"
			if order[0] == 1 {
				firstChunks = "Explain thiscode"
			}
			if got, want := codexTexts(session), []string{"Describe this", firstChunks}; !reflect.DeepEqual(got, want) {
				t.Fatalf("order %v compressed %v: got %q want %q", order, compressed, got, want)
			}
		}
	}
}

func TestCompressedDialogueExcludesMediaAndMirrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-test.jsonl")
	first := strings.Repeat("A", 95)
	response := codexDialogueFixture(0, RoleUser, first, "one")
	payload := response["payload"].(codexObj)
	payload["content"] = append(payload["content"].([]any),
		codexObj{"type": "input_image", "image_url": "data:image/png;base64," + strings.Repeat("A", 8000)},
		codexObj{"type": "input_audio", "input_audio": codexObj{"data": strings.Repeat("A", 8000)}},
	)
	records := []codexObj{
		{"type": "session_meta", "payload": codexObj{"cwd": "/repo"}},
		response,
		codexDialogueFixture(1, RoleUser, first, "one"),
		codexDialogueFixture(2, RoleUser, first, "one"),
		codexDialogueFixture(2, RoleAssistant, "middle reply", "one"),
		codexDialogueFixture(2, RoleUser, "later middle prompt", "two"),
		{"type": "response_item", "payload": codexObj{"type": "function_call_output", "output": strings.Repeat("tail", 100)}},
	}
	codexWriteRollout(t, file, records)
	session := codexParseFile(t, file, true)
	if session.Incomplete {
		t.Fatalf("title %q", session.Title)
	}
	if got, want := codexTexts(session), []string{first, "middle reply", "later middle prompt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestAnyFileChangeDisablesLegacyOperationalPatchFallback(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-test.jsonl")
	legacy := []codexObj{
		{"type": "response_item", "payload": codexObj{
			"type": "custom_tool_call", "call_id": "x", "name": "apply_patch",
			"input": "*** Begin Patch\n*** Update File: raw  \n@@\n-old\n+new\n*** End Patch",
		}},
		{"type": "response_item", "payload": codexObj{"type": "custom_tool_call_output", "call_id": "x", "output": "Success"}},
	}
	codexWriteRollout(t, file, legacy)
	adapter := CodexDefault()
	session, err := adapter.Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"raw  "}; !reflect.DeepEqual(session.OperationalEditedPaths, want) {
		t.Fatalf("got %q want %q", session.OperationalEditedPaths, want)
	}
	for _, item := range []codexObj{
		{"type": "event_msg", "payload": codexObj{"type": "item_completed", "item": codexObj{"type": "FileChange", "status": "failed", "changes": codexObj{"unrelated spelling": codexObj{}}}}},
		{"type": "event_msg", "payload": codexObj{"type": "item_completed", "item": codexObj{"type": "FileChange", "status": "declined", "changes": codexObj{"raw  ": codexObj{}}}}},
		{"type": "event_msg", "payload": codexObj{"type": "item_completed", "item": codexObj{"type": "FileChange"}}},
		{"type": "session_meta", "payload": codexObj{"history_mode": "paginated"}},
	} {
		records := append(append([]codexObj{}, legacy...), item)
		codexWriteRollout(t, file, records)
		s, err := adapter.Parse(file)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.OperationalEditedPaths) != 0 {
			t.Fatalf("%q", s.OperationalEditedPaths)
		}
	}
}

func TestCompressedPaginatedRolloutSeparatesLargePayloadsFromMetadataAndDialogue(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-test.jsonl")
	records := []codexObj{
		{"type": "session_meta", "payload": codexObj{"cwd": " "}},
		{"type": "compacted", "payload": codexObj{"replacement_history": []any{codexObj{"type": "message", "role": "user", "content": []any{codexObj{"text": "synthetic"}}}}}},
		{"type": "session_meta", "payload": codexObj{"cwd": "/middle-only  ", "history_mode": "paginated"}},
		{"type": "event_msg", "payload": codexObj{"type": "item_completed", "item": codexObj{"type": "CommandExecution", "output": strings.Repeat("x", 255)}}},
		{"type": "event_msg", "payload": codexObj{"type": "item_completed", "item": codexObj{"type": "McpToolCall", "output": strings.Repeat("x", 255)}}},
		{"type": "event_msg", "payload": codexObj{"type": "item_completed", "item": codexObj{"type": "FileChange", "status": "completed", "changes": codexObj{"done  ": codexObj{"diff": strings.Repeat("x", 770)}}}}},
		{"type": "event_msg", "payload": codexObj{"type": "item_completed", "item": codexObj{"type": "FileChange", "status": "failed", "changes": codexObj{"failed": codexObj{}}}}},
		codexDialogueFixture(2, RoleUser, "middle prompt", ""),
		codexDialogueFixture(2, RoleAssistant, "middle reply", ""),
		{"type": "response_item", "payload": codexObj{"type": "function_call_output", "output": strings.Repeat("end", 100)}},
	}
	lines := make([]string, len(records))
	for i, record := range records {
		lines[i] = codexJSON(t, record)
	}
	payload := codexJSON(t, records[7]["payload"])
	lines[7] = fmt.Sprintf(`{ "payload" : %s, "type" : "event_msg" }`, payload)
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	session := codexParseFile(t, file, true)
	if session.Incomplete {
		t.Fatalf("title %q", session.Title)
	}
	if !session.CompactedPrefix {
		t.Fatal("compacted_prefix")
	}
	if session.RawCwd == nil || *session.RawCwd != "/middle-only  " {
		t.Fatalf("raw cwd %v", session.RawCwd)
	}
	if want := []string{"done  "}; !reflect.DeepEqual(session.OperationalEditedPaths, want) {
		t.Fatalf("got %q want %q", session.OperationalEditedPaths, want)
	}
	if got, want := codexTexts(session), []string{"middle prompt", "middle reply"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestCompactionMarkersOnlyDescribeMissingPrefixes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-test.jsonl")
	prompt := codexDialogueFixture(1, RoleUser, "real prompt", "")
	for _, marker := range []codexObj{
		{"type": "compacted", "payload": codexObj{"replacement_history": []any{codexObj{"type": "message", "role": "user", "content": []any{codexObj{"text": "synthetic"}}}}}},
		{"type": "response_item", "payload": codexObj{"type": "compaction", "encrypted_content": "secret"}},
		{"type": "event_msg", "payload": codexObj{"type": "item_completed", "item": codexObj{"type": "ContextCompaction"}}},
	} {
		for _, c := range []struct {
			records []codexObj
			prefix  bool
		}{
			{[]codexObj{marker, prompt}, true},
			{[]codexObj{prompt, marker}, false},
		} {
			codexWriteRollout(t, file, c.records)
			session := codexParse(t, file)
			if session.CompactedPrefix != c.prefix {
				t.Fatalf("compacted_prefix = %v, want %v", session.CompactedPrefix, c.prefix)
			}
			if session.RawCwd != nil {
				t.Fatalf("raw cwd %v", *session.RawCwd)
			}
			if len(session.Messages) != 1 {
				t.Fatalf("%d messages", len(session.Messages))
			}
			if session.Messages[0].Text != "real prompt" {
				t.Fatalf("text %q", session.Messages[0].Text)
			}
		}
	}
}

// An embedder points one adapter at each Codex install. The adapter must
// find that install's rollouts and claim only that install's rows for
// deletion reconciliation.
func TestInHomeDiscoversThatInstallsRolloutsAndScopesReconciliation(t *testing.T) {
	home := t.TempDir()
	day := filepath.Join(home, "sessions", "2026", "01", "01")
	if err := os.MkdirAll(day, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(day, "rollout-2026-01-01T10-00-00-abc.jsonl")
	if err := os.WriteFile(file, []byte("{\"type\":\"session_meta\",\"payload\":{\"cwd\":\"/repo\"}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	adapter := CodexInHome(home)
	found := adapter.Discover()
	if found.HadError {
		t.Fatal("had_error")
	}
	if !reflect.DeepEqual(found.Files, []string{file}) {
		t.Fatalf("got %v want %v", found.Files, []string{file})
	}

	scope, ok := adapter.ReconcileScope()
	if !ok {
		t.Fatal("an explicit install is scoped")
	}
	if !strings.HasPrefix(file, scope) {
		t.Fatalf("%s must be a prefix of the discovered %s", scope, file)
	}
	stock := CodexDefault()
	root, hasRoot := stock.Root()
	var rootArg *string
	if hasRoot {
		rootArg = &root
	}
	wantScope, wantOK := rootScope(rootArg)
	gotScope, gotOK := stock.ReconcileScope()
	if gotScope != wantScope || gotOK != wantOK {
		t.Fatalf("the stock adapter speaks only for its own install: %q %v, want %q %v", gotScope, gotOK, wantScope, wantOK)
	}
}

// Codex marks a rollout a sub-agent's in its session_meta
// (`thread_source: "subagent"`, `source.subagent`). The adapter called every
// rollout a main session, so on one machine 2,925 of 4,725 rollouts -
// sub-agent threads whose task arrives encrypted - filled `list`, `projects`
// and the recall hook as "(no user prompt)" rows.
func TestASubagentRolloutIsParsedAsASubagent(t *testing.T) {
	dir := t.TempDir()
	write := func(name, meta string) string {
		file := filepath.Join(dir, name)
		body := fmt.Sprintf(`{"timestamp":"2026-10-07T00:00:00Z","type":"session_meta","payload":%s}`+"\n"+
			`{"timestamp":"2026-10-07T00:00:01Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"working"}]}}`+"\n", meta)
		if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return file
	}
	main := write("main.jsonl", `{"cwd":"/repo","source":"cli"}`)
	byThread := write("sub1.jsonl", `{"cwd":"/repo","thread_source":"subagent","agent_path":"/root/worker"}`)
	bySource := write("sub2.jsonl", `{"cwd":"/repo","source":{"subagent":{"thread_spawn":{"depth":1}}}}`)
	codex := CodexDefault()
	for _, c := range []struct {
		file string
		want bool
	}{{main, false}, {byThread, true}, {bySource, true}} {
		session, err := codex.Parse(c.file)
		if err != nil {
			t.Fatal(err)
		}
		if session.Subagent != c.want {
			t.Fatalf("%s: subagent = %v, want %v", filepath.Base(c.file), session.Subagent, c.want)
		}
	}
}

// A patch Codex did not apply edited nothing. apply_patch checks every hunk
// before it writes, so a call that failed verification, or that the user
// aborted, wrote none of the files it names. Each output below is a shape
// real rollouts carry.
func codexFailedPatchRollout(t testing.TB) string {
	patch := func(id, name, input string) string {
		return codexJSON(t, codexObj{"type": "response_item", "payload": codexObj{"type": "custom_tool_call", "call_id": id, "name": name, "input": input}})
	}
	output := func(id string, output any) string {
		return codexJSON(t, codexObj{"type": "response_item", "payload": codexObj{"type": "custom_tool_call_output", "call_id": id, "output": output}})
	}
	one := func(path string) string {
		return fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n@@\n-a\n+b\n*** End Patch", path)
	}
	scriptFailed := func(errorText string) any {
		return []any{
			codexObj{"type": "input_text", "text": "Script failed\nWall time 0.3 seconds\nOutput:\n"},
			codexObj{"type": "input_text", "text": "Script error:\n" + errorText},
		}
	}
	// Rust's `{:?}` of a string.
	debug := func(text string) string { return fmt.Sprintf("%q", text) }
	return strings.Join([]string{
		codexJSON(t, codexObj{"type": "session_meta", "payload": codexObj{"cwd": "/repo"}}),
		patch("verify", "apply_patch",
			"*** Begin Patch\n*** Update File: src/a.rs\n@@\n-a\n+b\n*** Update File: src/b.rs\n@@\n-a\n+b\n*** End Patch"),
		output("verify", "apply_patch verification failed: Failed to find expected lines in src/b.rs:\na"),
		patch("exit", "apply_patch", one("src/c.rs")),
		output("exit", `{"output":"Failed to find expected lines in src/c.rs","metadata":{"exit_code":1,"duration_seconds":0.0}}`),
		patch("text", "apply_patch", one("src/t.rs")),
		output("text", "Exit code: 1\nWall time: 0 seconds\nOutput:\nFailed to find expected lines in src/t.rs"),
		patch("process", "apply_patch", one("src/u.rs")),
		output("process", "Process exited with code 1\nOutput:\nFailed to read file to update src/u.rs"),
		patch("abort", "apply_patch", one("src/d.rs")),
		output("abort", "aborted by user after 4.2s"),
		patch("script", "exec", fmt.Sprintf("text(await tools.apply_patch(%s))", debug(one("src/e.rs")))),
		output("script", scriptFailed("apply_patch verification failed: Failed to find expected lines in src/e.rs:\na")),
		// Applied: these stay.
		patch("ok", "apply_patch", one("src/ok.rs")),
		output("ok", `{"output":"Success. Updated the following files:\nM src/ok.rs\n","metadata":{"exit_code":0,"duration_seconds":0.0}}`),
		patch("pending", "apply_patch", one("src/pending.rs")),
		// A script that failed elsewhere may have applied its patch, and of
		// two patches in one script the first may have applied.
		patch("other", "exec", fmt.Sprintf("text(await tools.apply_patch(%s)); boom()", debug(one("src/f.rs")))),
		output("other", scriptFailed("ReferenceError: boom is not defined")),
		// A script that applied its patch and then printed the phrase.
		patch("printed", "exec", fmt.Sprintf("text(await tools.apply_patch(%s)); text(log)", debug(one("src/p.rs")))),
		output("printed", []any{
			codexObj{"type": "input_text", "text": "Script completed\nWall time 0.2 seconds\nOutput:\n"},
			codexObj{"type": "input_text", "text": "Success. Updated the following files:\nM src/p.rs\nlog: apply_patch verification failed: Failed to find expected lines"},
		}),
		patch("two", "exec", fmt.Sprintf("await tools.apply_patch(%s); await tools.apply_patch(%s)", debug(one("src/g.rs")), debug(one("src/h.rs")))),
		output("two", scriptFailed("apply_patch verification failed: Failed to find expected lines in src/h.rs:\na")),
		// Failed once, applied on the retry.
		patch("first", "apply_patch", one("src/r.rs")),
		output("first", "apply_patch verification failed: Failed to find expected lines in src/r.rs:\na"),
		patch("retry", "apply_patch", one("src/r.rs")),
		output("retry", `{"output":"Success. Updated the following files:\nM src/r.rs\n","metadata":{"exit_code":0}}`),
	}, "\n") + "\n"
}

func TestAPatchCodexDidNotApplyEditedNothing(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-2026-10-01T00-00-00-abc.jsonl")
	if err := os.WriteFile(file, []byte(codexFailedPatchRollout(t)), 0o644); err != nil {
		t.Fatal(err)
	}
	session := codexParse(t, file)
	if want := []string{"src/ok.rs", "src/p.rs", "src/r.rs"}; !reflect.DeepEqual(session.OperationalEditedPaths, want) {
		t.Fatalf("got %q want %q", session.OperationalEditedPaths, want)
	}
}

// The same when the patches sit in the middle of a compressed rollout.
func TestACompressedRolloutDropsThePatchesCodexDidNotApply(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-2026-10-01T00-00-00-abc.jsonl")
	filler := func(i int) string {
		return codexJSON(t, codexObj{"type": "response_item", "payload": codexObj{"type": "function_call_output", "call_id": fmt.Sprintf("x%d", i), "output": strings.Repeat("x", 200)}}) + "\n"
	}
	var body strings.Builder
	for i := 0; i < 10; i++ {
		body.WriteString(filler(i))
	}
	body.WriteString(codexFailedPatchRollout(t))
	for i := 10; i < 20; i++ {
		body.WriteString(filler(i))
	}
	if err := os.WriteFile(file, []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	session := codexParseFile(t, file, true)
	if session.Incomplete {
		t.Fatalf("%s", session.Title)
	}
}

// The same for a Codex rollout: its patches in the middle of a compressed file
// are still the files it edited.
func TestACompressedRolloutKeepsEveryFileItPatched(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-2026-10-01T00-00-00-abc.jsonl")
	body := "{\"type\":\"session_meta\",\"payload\":{\"cwd\":\"/repo\"}}\n"
	for i := 0; i < 30; i++ {
		body += fmt.Sprintf(`{"type":"response_item","payload":{"type":"custom_tool_call","call_id":"c%d","name":"apply_patch","input":"*** Begin Patch\n*** Update File: src/f%d.rs\n@@\n-a\n+b\n*** End Patch"}}`+"\n", i, i)
		body += fmt.Sprintf(`{"type":"response_item","payload":{"type":"function_call","call_id":"s%d","name":"shell","arguments":"{\"cmd\":\"apply_patch <<EOF\\n*** Begin Patch\\n*** Add File: src/g%d.rs\\n+x\\n*** End Patch\\nEOF\"}"}}`+"\n", i, i)
	}
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	session := codexParseFile(t, file, true)
	if session.Incomplete {
		t.Fatalf("%s", session.Title)
	}
}

// Only conversation is kept from the middle. A `compacted` record carries the
// whole replacement history, so it contains `"type":"message"` too; kept, 205
// of them filled the 64 MB budget of a real 1.1 GB rollout and 5025 of its
// 6960 conversation lines were dropped. A tool's output that merely mentions
// `user_message` is not conversation either.
func TestOnlyConversationRecordsAreKeptFromTheMiddle(t *testing.T) {
	route := func(line string) bool {
		value, ok := jsParse(line)
		if !ok {
			t.Fatalf("not JSON: %s", line)
		}
		decoded, ok := decodeCodexRouting(value)
		if !ok {
			t.Fatalf("not a Routing: %s", line)
		}
		return codexDialogueRoute(decoded.tags())
	}
	for _, line := range []string{
		`{"timestamp":"t","type":"event_msg","payload":{"type":"user_message","message":"hi"}}`,
		`{"timestamp":"t","type":"event_msg","payload":{"type":"agent_message","message":"ok"}}`,
		`{"timestamp":"t","type":"response_item","payload":{"type":"message","role":"user","content":[]}}`,
		`{"type":"response_item","payload":{"type":"message","role":"assistant","content":[]}}`,
		// Older rollouts wrote a message at the top level.
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`,
	} {
		if !route(line) {
			t.Fatalf("not kept: %s", line)
		}
	}
	for _, line := range []string{
		`{"timestamp":"t","type":"compacted","payload":{"message":"","replacement_history":[{"type":"message","role":"user","content":[]}]}}`,
		`{"timestamp":"t","type":"response_item","payload":{"type":"function_call_output","call_id":"c","output":{"content":[{"type":"message","text":"from a tool"}]}}}`,
	} {
		if route(line) {
			t.Fatalf("kept: %s", line)
		}
	}
}

// The same for a Codex rollout's conversation.
func TestACompressedRolloutKeepsTheConversationInBetween(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rollout-2026-10-01T00-00-00-abc.jsonl")
	body := "{\"type\":\"session_meta\",\"payload\":{\"cwd\":\"/repo\"}}\n"
	for i := 0; i < 30; i++ {
		body += fmt.Sprintf(`{"type":"event_msg","payload":{"type":"user_message","message":"question number %d"}}`+"\n", i)
		body += fmt.Sprintf(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"question number %d"}]}}`+"\n", i)
		body += fmt.Sprintf(`{"type":"response_item","payload":{"type":"function_call_output","call_id":"c%d","output":"bulky output %d"}}`+"\n", i, i)
		body += fmt.Sprintf(`{"type":"event_msg","payload":{"type":"agent_message","message":"answer number %d"}}`+"\n", i)
	}
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	session := codexParseFile(t, file, true)
	if session.Incomplete {
		t.Fatalf("%s", session.Title)
	}
	text := func(role Role) []string {
		out := []string{}
		for _, message := range session.Messages {
			if message.Role == role {
				if message.Role != RoleTool {
					out = append(out, message.Text)
				}
			}
		}
		return out
	}
	var questions, answers []string
	for i := 0; i < 30; i++ {
		questions = append(questions, fmt.Sprintf("question number %d", i))
		answers = append(answers, fmt.Sprintf("answer number %d", i))
	}
	if got := text(RoleUser); !reflect.DeepEqual(got, questions) {
		t.Fatalf("each prompt once: got %q", got)
	}
	if got := text(RoleAssistant); !reflect.DeepEqual(got, answers) {
		t.Fatalf("got %q", got)
	}
}

// A completed response item can still report a failed patch. Results arrive
// as siblings and may be interleaved with other tools.
func TestCodexCustomPatchResultsInImportedHistory(t *testing.T) {
	const rejected = "patch rejected by user"
	const failure = "apply_patch verification failed: missing context in a.go"
	const success = "Success. Updated the following files:\nM b.go\n"
	call := func(id, path string) codexObj {
		return codexObj{"type": "response_item", "payload": codexObj{
			"type": "custom_tool_call", "name": "apply_patch", "status": "completed",
			"id": "item-" + id, "call_id": id,
			"input": "*** Begin Patch\n*** Update File: " + path + "\n@@\n-old\n+new\n*** End Patch",
		}}
	}
	file := filepath.Join(t.TempDir(), "rollout-2026-10-01T00-00-00-abc.jsonl")
	codexWriteRollout(t, file, []codexObj{
		call("first", "a.go"),
		{"type": "response_item", "payload": codexObj{"type": "function_call", "name": "shell", "call_id": "log", "arguments": `{"cmd":"cat log"}`}},
		call("second", "b.go"),
		{"type": "response_item", "payload": codexObj{"type": "custom_tool_call_output", "call_id": "second", "output": codexJSON(t, codexObj{"output": success, "metadata": codexObj{"exit_code": 0}})}},
		{"type": "response_item", "payload": codexObj{"type": "function_call_output", "call_id": "log", "output": failure}},
		{"type": "response_item", "payload": codexObj{"type": "custom_tool_call_output", "call_id": "first", "output": failure + "\nold"}},
		{"type": "response_item", "payload": codexObj{"type": "custom_tool_call", "name": "apply_patch", "call_id": "reject", "input": "*** Begin Patch"}},
		{"type": "response_item", "payload": codexObj{"type": "custom_tool_call_output", "call_id": "reject", "output": rejected}},
		{"type": "response_item", "payload": codexObj{"type": "custom_tool_call", "name": "mj-agents.send_message", "call_id": "private", "input": "{}"}},
		{"type": "response_item", "payload": codexObj{"type": "custom_tool_call_output", "call_id": "private", "output": "private result"}},
	})
	session := codexParse(t, file)
	FoldToolParts(session)
	want := []struct {
		name, output, status, snippet string
	}{
		{"apply_patch", failure + "\nold", "failed", failure},
		{"shell", failure, "completed", ""},
		{"apply_patch", success, "completed", ""},
		{"apply_patch", rejected, "failed", rejected},
		{"mj-agents.send_message", "private result", "completed", ""},
	}
	if len(session.Messages) != len(want) {
		t.Fatalf("expected one message per call, got %v", session.Messages)
	}
	for i, expected := range want {
		event, ok := session.Messages[i].Tool.(*ToolEventSummary)
		if !ok || event.Summary.Name != expected.name || event.Summary.Output == nil || *event.Summary.Output != expected.output {
			t.Fatalf("call %d: got %+v, want %s output %q", i, event, expected.name, expected.output)
		}
		tool, err := event.Summary.CompactNativeTool(i)
		if err != nil {
			t.Fatal(err)
		}
		if !tool.Presentation.DetailTrimmed {
			t.Errorf("call %d: omitted input must remain marked trimmed", i)
		}
		decoded, err := tool.Call.Decode()
		if err != nil {
			t.Fatal(err)
		}
		if expected.name == "apply_patch" {
			if transcript.ToolOutput(&decoded, nil) != expected.output {
				t.Errorf("call %d: expected exact patch output in %s", i, tool.Call.Value())
			}
		} else if len(decoded.RawOutput) != 0 || len(decoded.Content) != 0 {
			t.Errorf("call %d: unexpected content in %s", i, tool.Call.Value())
		}
		if status, _ := tool.Call.RawStatus(); status != expected.status {
			t.Errorf("call %d: status %q, want %q", i, status, expected.status)
		}
		if snippet := tool.Presentation.ErrorSnippet; codexDeref(snippet) != expected.snippet {
			t.Errorf("call %d: snippet %q, want %q", i, codexDeref(snippet), expected.snippet)
		}
	}
}

func TestCodexRollout(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-date-thread_rolloutid.jsonl")
	const header = `{"type":"session_meta","payload":{"id":"thread"}}` + "\n"
	const pair = `{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"abc","input":"await tools.exec_command({cmd:\"pwd\"})"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"abc","output":"Exit code: 1\nOutput:\nfailed"}}
`
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var r CodexRollout
	begin := func() {
		t.Helper()
		if err := r.Begin(t.Context(), home, "thread"); err != nil {
			t.Fatal(err)
		}
	}
	check := func(id string) {
		t.Helper()
		calls, err := r.Results(t.Context())
		if err != nil || len(calls) != 1 || calls[0].Title != "exec" || string(calls[0].ToolCallID) != id || *calls[0].Status != "failed" || string(calls[0].RawOutput) != `{"output":"failed","type":"custom_tool_call_output"}` {
			t.Fatalf("got %+v, %v", calls, err)
		}
	}
	begin()
	if calls, err := r.Results(t.Context()); err != nil || len(calls) != 0 {
		t.Fatalf("no rollout yet: expected no results or warning, got %+v %v", calls, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Begin(ctx, home, "thread"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Begin: %v", err)
	}
	begin()
	if _, err := r.Results(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Results: %v", err)
	}
	begin()
	write(header + pair)
	check("abc")
	begin()
	history := header + pair + strings.ReplaceAll(pair, "abc", "next") + strings.ReplaceAll(pair, "custom_tool_call", "function_call")
	write(history)
	check("next")
	if r.before.Size() != int64(len(history)) {
		t.Fatalf("cursor at %d, want %d", r.before.Size(), len(history))
	}
	begin()
	history += `{"type":"response_item","payload":{"type":"custom_tool_call_output","output":[{"type":"input_text","text":"Script failed\nWall time 0s\nOutput:\nverification failed"}]}}
`
	write(history)
	if calls, err := r.Results(t.Context()); err != nil || len(calls) != 1 || calls[0].ToolCallID == "" || *calls[0].Status != "failed" || !strings.Contains(string(calls[0].RawOutput), "verification failed") {
		t.Fatalf("lost anonymous script failure: %+v %v", calls, err)
	}
	begin()
	write(history +
		strings.ReplaceAll(pair, "failed", strings.Repeat("x", maxToolOutputBytes+1)) + "{broken}\n")
	if calls, err := r.Results(t.Context()); err == nil || len(calls) != 1 || !strings.Contains(string(calls[0].RawOutput), "output bytes omitted") {
		t.Fatalf("expected a marked partial result and a damaged-record warning, got %d results, %v", len(calls), err)
	}
	begin()
	write(header)
	if calls, err := r.Results(t.Context()); err == nil || len(calls) != 0 {
		t.Fatalf("truncated: %+v %v", calls, err)
	}
	begin()
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	write(header + pair)
	if calls, err := r.Results(t.Context()); err == nil || len(calls) != 0 {
		t.Fatalf("replaced: %+v %v", calls, err)
	}
	write(strings.Replace(header, "thread", "other", 1) + pair)
	if err := r.Begin(t.Context(), home, "thread"); err == nil {
		t.Fatal("accepted another thread")
	}
}

func TestCodexRolloutFileChange(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var r CodexRollout
	if err := r.Begin(t.Context(), home, "thread"); err != nil {
		t.Fatal(err)
	}
	data := `{"type":"session_meta","payload":{"id":"thread"}}` + "\n"
	for _, status := range []string{"failed", "declined"} {
		data += fmt.Sprintf(`{"type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"%[1]s","input":"patch"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"%[1]s","output":"done"}}
{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"%[1]s","status":"%[1]s"}}}
`, status)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-date-thread.jsonl"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	calls, err := r.Results(t.Context())
	if err != nil || len(calls) != 2 {
		t.Fatalf("got %v, %v", calls, err)
	}
	for _, call := range calls {
		if call.Status == nil || *call.Status != "failed" {
			t.Errorf("%s FileChange should mark neutral output failed", call.ToolCallID)
		}
	}
}
