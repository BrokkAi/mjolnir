// Port of the tests in brokk-sessionwiki 0.34.30 src/adapters/claude_code.rs,
// the claude tests of tests/parse.rs and tests/native_parser_metadata.rs, and
// the Claude Code and Codex tests of tests/adapter_redaction.rs.

package nativeparser

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// An embedder points one adapter at each Claude Code install. The adapter
// must find that install's transcripts and claim only that install's rows for
// deletion reconciliation.
func TestInHomeDiscoversThatInstallsSessionsAndScopesReconciliation(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "projects", "-repo")
	file := filepath.Join(project, "11111111-2222-3333-4444-555555555555.jsonl")
	cdaWriteFile(t, file, "{\"type\":\"user\",\"cwd\":\"/repo\"}\n")

	adapter := ClaudeCodeInHome(home)
	found := adapter.Discover()
	if found.HadError {
		t.Fatal("discovery reported an error")
	}
	if !slices.Equal(found.Files, []string{file}) {
		t.Fatalf("files = %v, want %v", found.Files, []string{file})
	}

	scope, ok := adapter.ReconcileScope()
	if !ok {
		t.Fatal("an explicit install is scoped")
	}
	if !strings.HasPrefix(file, scope) {
		t.Fatalf("%s must be a prefix of the discovered %s", scope, file)
	}
	// The stock adapter speaks only for its own install.
	gotScope, gotOK := ClaudeCodeDefault().ReconcileScope()
	root, hasRoot := ClaudeCodeDefault().Root()
	var wantScope string
	var wantOK bool
	if hasRoot {
		wantScope, wantOK = rootScope(&root)
	} else {
		wantScope, wantOK = rootScope(nil)
	}
	if gotScope != wantScope || gotOK != wantOK {
		t.Fatalf("the stock adapter speaks only for its own install: %q, %v != %q, %v", gotScope, gotOK, wantScope, wantOK)
	}
}

func TestAStreamedSessionKeepsTheConversationInBetween(t *testing.T) {
	file := filepath.Join(t.TempDir(), "11111111-2222-3333-4444-555555555555.jsonl")
	var body strings.Builder
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&body, "{\"type\":\"user\",\"timestamp\":\"2026-10-01T00:00:%02dZ\",\"message\":{\"content\":\"question number %d\"}}\n", i, i)
		fmt.Fprintf(&body, "{\"type\":\"user\",\"message\":{\"content\":[{\"type\":\"tool_result\",\"tool_use_id\":\"t%d\",\"content\":\"bulky output %d\"}]}}\n", i, i)
		fmt.Fprintf(&body, "{\"type\":\"assistant\",\"message\":{\"content\":[{\"type\":\"text\",\"text\":\"answer number %d\"}]}}\n", i)
	}
	cdaWriteFile(t, file, body.String())

	session, err := ClaudeCodeDefault().Parse(file)

	if err != nil {
		t.Fatal(err)
	}
	if session.Incomplete {
		t.Fatalf("title = %q", session.Title)
	}
	text := func(role Role) []string {
		var texts []string
		for _, message := range session.Messages {
			if message.Role == role {
				texts = append(texts, message.Text)
			}
		}
		return texts
	}
	var questions, answers []string
	for i := 0; i < 30; i++ {
		questions = append(questions, fmt.Sprintf("question number %d", i))
		answers = append(answers, fmt.Sprintf("answer number %d", i))
	}
	if got := text(RoleUser); !slices.Equal(got, questions) {
		t.Fatalf("questions = %v", got)
	}
	if got := text(RoleAssistant); !slices.Equal(got, answers) {
		t.Fatalf("answers = %v", got)
	}
	results := 0
	for _, message := range session.Messages {
		if message.Tool != nil {
			results++
		}
	}
	if results != 30 {
		t.Fatalf("missing tool results: %d", results)
	}
}

func claudeFixture(t *testing.T, rel string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("testdata", rel))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// parseByName is the parse helper of tests/parse.rs and
// tests/adapter_redaction.rs: the registered adapter of a tool parses the
// path through the shared pass.
func parseByName(t *testing.T, tool, path string) *Session {
	t.Helper()
	adapter := ByName(tool)
	if adapter == nil {
		t.Fatalf("adapter %q exists", tool)
	}
	session, err := ParseSession(adapter, path)
	if err != nil {
		t.Fatalf("parse succeeds: %v", err)
	}
	return session
}

func TestClaudeMainSession(t *testing.T) {
	s := parseByName(t, "claude-code", claudeFixture(t, "claude-code/proj-a/0a000000-0000-4000-8000-000000000001.jsonl"))

	// Title comes from the summary line, not the first user message.
	if s.Title != "Fix CORS preflight failing on /auth routes" {
		t.Fatalf("title = %q", s.Title)
	}
	if s.Tool != "claude-code" {
		t.Fatalf("tool = %q", s.Tool)
	}
	if s.Project != "/home/dev/proj-a" {
		t.Fatalf("project = %q", s.Project)
	}
	if s.Subagent {
		t.Fatal("not a subagent")
	}

	// A malformed line and the isMeta:true boilerplate user turn are dropped;
	// the shared pass folds each tool call and result into one Tool message.
	wantRoles := []string{"user", "assistant", "tool", "tool", "tool", "tool", "assistant"}
	if got := cdaRoles(s); !slices.Equal(got, wantRoles) {
		t.Fatalf("roles = %v, want %v", got, wantRoles)
	}
	for index, want := range map[int]string{
		2: "→ Bash(rg -n cors src/) ⇒ ok · 1 line",
		3: "→ Edit(/home/dev/proj-a/src/middleware/mod.rs) ⇒ error · 2 lines — Edit failed",
		4: "→ Edit(/home/dev/proj-a/src/middleware/mod.rs) ⇒ pending",
		5: "→ Write(/home/dev/proj-a/tests/cors_preflight.rs) ⇒ ok · 5 lines",
	} {
		if s.Messages[index].Text != want {
			t.Fatalf("message %d = %q, want %q", index, s.Messages[index].Text, want)
		}
	}
	event, ok := s.Messages[5].Tool.(*ToolEventSummary)
	if !ok || event.Summary.Output == nil || len(strLines(*event.Summary.Output)) != 5 {
		t.Fatalf("message 5 tool = %#v", s.Messages[5].Tool)
	}

	// The dropped boilerplate must not leak into any message.
	for _, message := range s.Messages {
		if strings.Contains(message.Text, "harness boilerplate") {
			t.Fatalf("boilerplate leaked: %q", message.Text)
		}
	}

	// First user prompt and final assistant message survive intact.
	if !strings.Contains(s.Messages[0].Text, "Preflight requests") {
		t.Fatalf("first message = %q", s.Messages[0].Text)
	}
	foundFinal := false
	for _, message := range s.Messages {
		foundFinal = foundFinal || strings.Contains(message.Text, "14 tests pass")
	}
	if !foundFinal {
		t.Fatal("the final assistant message is missing")
	}

	if s.Started == nil || s.Started.UTC().Format("2006-01-02T15:04:05-07:00") != "2026-06-09T14:01:00+00:00" {
		t.Fatalf("started = %v", s.Started)
	}
}

func TestClaudeSubagentIsFlagged(t *testing.T) {
	s := parseByName(t, "claude-code", claudeFixture(t, "claude-code/proj-a/0a000000-0000-4000-8000-000000000001/subagents/agent-deadbeef.jsonl"))
	if !s.Subagent {
		t.Fatal("files under /subagents/ must be flagged")
	}
	if got := cdaRoles(s); !slices.Equal(got, []string{"user", "assistant"}) {
		t.Fatalf("roles = %v", got)
	}
	if s.Title != "Search the codebase for all CORS references." {
		t.Fatalf("title = %q", s.Title)
	}
}

func TestClaudeAiTitlePrecedesFirstUserMessage(t *testing.T) {
	s := parseByName(t, "claude-code", claudeFixture(t, "claude-code/proj-a/0a000000-0000-4000-8000-000000000002.jsonl"))
	if s.Title != "Repair synthetic schema drift" {
		t.Fatalf("title = %q", s.Title)
	}
	if got := cdaRoles(s); !slices.Equal(got, []string{"user"}) {
		t.Fatalf("roles = %v", got)
	}
}

func TestClaudeUsesLiteralPrimaryCwdAndCompletedEditsPerLog(t *testing.T) {
	tmp := t.TempDir()
	adapter := ClaudeCodeInHome(tmp)
	log := filepath.Join(tmp, "projects/sanitized/LitERAL.jsonl")
	child := filepath.Join(filepath.Dir(log), "LitERAL/subagents/nested/agent.jsonl")
	tool := func(id, name string, input any) cdaObject {
		return cdaObject{"type": "assistant", "message": cdaObject{"content": []any{
			cdaObject{"type": "tool_use", "id": id, "name": name, "input": input},
		}}}
	}
	result := func(id string, isError bool) cdaObject {
		return cdaObject{"type": "user", "message": cdaObject{"content": []any{
			cdaObject{"type": "tool_result", "tool_use_id": id, "is_error": isError},
		}}}
	}
	summary := cdaObject{"type": "user", "isMeta": true, "message": cdaObject{"isCompactSummary": true, "content": "hidden summary"}}
	prompt := cdaObject{"type": "user", "message": cdaObject{"content": "main prompt"}}
	cdaWriteLines(t, log,
		cdaObject{"type": "system", "cwd": "  "},
		summary,
		cdaObject{"type": "file-history-delta", "trackingPath": "/delta/a "},
		cdaObject{"type": "file-history-delta", "trackingPath": "dir/b ", "backup": cdaObject{"realParentDir": "/backup"}},
		tool("write", "Edit", cdaObject{"file_path": "/main/a "}),
		tool("pending", "Write", cdaObject{"file_path": "/pending"}),
		tool("failed", "NotebookEdit", cdaObject{"notebook_path": "/failed"}),
		tool("view", "str_replace_based_edit_tool", cdaObject{"command": "view", "path": "/read"}),
		tool("replace", "str_replace_based_edit_tool", cdaObject{"command": "str_replace", "path": "/changed  "}),
		result("write", false),
		result("failed", true),
		result("view", false),
		result("replace", false),
		cdaObject{"type": "system", "cwd": "/Native/Path "},
		prompt,
		cdaObject{"type": "system", "cwd": "/Later"},
	)
	cdaWriteLines(t, child,
		tool("write", "Write", cdaObject{"file_path": "/unpaired-child"}),
		result("pending", false),
		tool("child", "Write", cdaObject{"file_path": "/child "}),
		result("child", false),
		tool("dupe", "Write", cdaObject{"file_path": "/main/a "}),
		result("dupe", false),
		cdaObject{"type": "user", "message": cdaObject{"content": "child-only prompt"}},
	)
	if runtime.GOOS != "windows" {
		outside := filepath.Join(tmp, "escape.jsonl")
		cdaWriteLines(t, outside, cdaObject{"type": "file-history-delta", "trackingPath": "/symlink"})
		if err := os.Symlink(outside, filepath.Join(filepath.Dir(child), "escape.jsonl")); err != nil {
			t.Fatal(err)
		}
	}
	s, err := adapter.Parse(log)
	if err != nil {
		t.Fatal(err)
	}
	if s.RawCwd == nil || *s.RawCwd != "/Native/Path " {
		t.Fatalf("raw cwd = %v", s.RawCwd)
	}
	if id, ok := adapter.NativeID(log); !ok || id != "LitERAL" {
		t.Fatalf("native id = %q, %v", id, ok)
	}
	wantPaths := []string{"/delta/a ", "/backup/b ", "/main/a ", "/changed  ", "/child "}
	if !slices.Equal(s.OperationalEditedPaths, wantPaths) {
		t.Fatalf("edited paths = %q, want %q", s.OperationalEditedPaths, wantPaths)
	}
	if !s.CompactedPrefix {
		t.Fatal("the source begins with compacted history")
	}
	var prompts []string
	for _, message := range s.Messages {
		if message.Role == RoleUser {
			prompts = append(prompts, message.Text)
		}
	}
	if !slices.Equal(prompts, []string{"main prompt"}) {
		t.Fatalf("prompts = %q", prompts)
	}
	cdaWriteLines(t, log, prompt, summary)
	s, err = adapter.Parse(log)
	if err != nil {
		t.Fatal(err)
	}
	if s.CompactedPrefix {
		t.Fatal("a summary after the first prompt is not a compacted prefix")
	}
	if s.RawCwd != nil {
		t.Fatalf("raw cwd = %q", *s.RawCwd)
	}
	if s.Project != "sanitized" {
		t.Fatalf("project = %q", s.Project)
	}
	missing := filepath.Join(filepath.Dir(log), "Missing.jsonl")
	if id, ok := adapter.NativeID(missing); !ok || id != "Missing" {
		t.Fatalf("native id = %q, %v", id, ok)
	}
}

func TestClaudeMultieditRequiresASuccessResultInItsOwnLog(t *testing.T) {
	tmp := t.TempDir()
	main := filepath.Join(tmp, "session.jsonl")
	child := filepath.Join(tmp, "session/subagents/nested/child.jsonl")
	call := func(id, path string) cdaObject {
		return cdaObject{"type": "assistant", "message": cdaObject{"content": []any{cdaObject{
			"type": "tool_use", "name": "MultiEdit", "id": id, "input": cdaObject{"file_path": path, "edits": []any{}},
		}}}}
	}
	result := func(id string, isError bool) cdaObject {
		return cdaObject{"type": "user", "message": cdaObject{"content": []any{cdaObject{
			"type": "tool_result", "tool_use_id": id, "is_error": isError,
		}}}}
	}
	cdaWriteLines(t, main,
		call("ok", "main "),
		result("ok", false),
		call("unpaired", "no-result"),
		call("error", "failed"),
		result("error", true),
	)
	cdaWriteLines(t, child,
		result("unpaired", false),
		call("ok", "child "),
		result("ok", false),
	)
	adapter := ClaudeCodeInHome(tmp)
	session, err := adapter.Parse(main)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"main ", "child "}; !slices.Equal(session.OperationalEditedPaths, want) {
		t.Fatalf("edited paths = %q, want %q", session.OperationalEditedPaths, want)
	}
}

func claudeSecret(fill rune) string {
	return "sk-" + strings.Repeat(string(fill), 45)
}

func TestCommonTitleRedactsBeforeTheEightyCharacterCap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout-test.jsonl")
	secret := claudeSecret('Z')
	prompt := strings.Repeat("T", 65) + " " + secret
	event := cdaObject{
		"type":    "event_msg",
		"payload": cdaObject{"type": "user_message", "message": prompt},
	}
	cdaWriteFile(t, path, cdaJSON(t, event)+"\n")

	session := parseByName(t, "codex", path)

	if strings.Contains(session.Title, secret[:12]) {
		t.Fatalf("title: %s", session.Title)
	}
	if session.Messages[0].Text != prompt {
		t.Fatalf("message = %q", session.Messages[0].Text)
	}
	if !strings.Contains(session.Messages[0].Text, secret) {
		t.Fatal("the message keeps the secret")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), secret) {
		t.Fatal("the source file is untouched")
	}
}

func TestCommonTitleAndOutputsSanitizeEscapesBeforeRedactionAndBounds(t *testing.T) {
	secret := "ghp_" + strings.Repeat("A", 16) + strings.Repeat("B", 16)
	splitSecret := secret[:10] + "\x1b[31m" + secret[10:] + "\x1b[0m"
	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{"short title", "fix " + splitSecret},
		{"boundary title", strings.Repeat("T", 65) + " " + splitSecret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rollout-test.jsonl")
			event := cdaObject{
				"type":    "event_msg",
				"payload": cdaObject{"type": "user_message", "message": tc.prompt},
			}
			cdaWriteFile(t, path, cdaJSON(t, event)+"\n")
			session := parseByName(t, "codex", path)
			if strings.Contains(session.Title, secret[:10]) || strings.Contains(session.Title, "[31m") || strings.ContainsRune(session.Title, '\x1b') {
				t.Fatalf("title leaked split secret or escape: %q", session.Title)
			}
		})
	}

	// Tool outputs near the 8 KiB boundary, JSON tool outputs with a 20-char
	// prefix before an escaped ANSI split, and Codex JSON exceptions past 8 KiB
	// must sanitize and redact before bounding.
	bounded := boundedRedactedOutput(strings.Repeat("x", maxToolOutputBytes-10) + " " + splitSecret)
	if strings.Contains(bounded, secret[:10]) || strings.Contains(bounded, "[31m") || strings.ContainsRune(bounded, '\x1b') {
		t.Fatalf("bounded output leaked split secret: %q", bounded[max(len(bounded)-64, 0):])
	}
	jsonSplit := `{"message":"ghp_` + strings.Repeat("A", 16) + `\u001b[31m` + strings.Repeat("B", 16) + `"}`
	if got := boundedRedactedOutput(jsonSplit); strings.Contains(got, "AAAA") || strings.Contains(got, "BBBB") || !strings.Contains(got, "[redacted:github]") {
		t.Fatalf("bounded JSON output leaked split secret: %q", got)
	}
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{
			"minified authorization and opaque access_token",
			`{"message":"Authorization: Bearer example","access_token":"opaque-secret"}`,
			`{"message":"[redacted:credential]","access_token":"[redacted:credential]"}`,
		},
		{
			"escaped credential field key",
			`{"access\u001b[31m_token":"opaque-secret","ok":"keep"}`,
			`{"access_token":"[redacted:credential]","ok":"keep"}`,
		},
		{
			"duplicate key plain token",
			`{"cause":"ghp_` + strings.Repeat("A", 36) + `","cause":"ok"}`,
			`{"cause":"ok"}`,
		},
		{
			"duplicate key escaped ansi token",
			`{"cause":"ghp_` + strings.Repeat("A", 16) + `\u001b[31m` + strings.Repeat("B", 16) + `","cause":"ok"}`,
			`{"cause":"ok"}`,
		},
		{
			"duplicate key opaque password",
			`{"password":"opaque-secret","password":"[redacted:credential]"}`,
			`{"password":"[redacted:credential]"}`,
		},
		{
			"nested escaped duplicate key",
			`{"outer":{"ca\u0075se":"ghp_` + strings.Repeat("A", 36) + `","cause":"ok"}}`,
			`{"outer":{"cause":"ok"}}`,
		},
		{
			"harmless multiline duplicate keeps exact layout",
			"{\n  \"cause\": \"first\",\n  \"cause\": \"second\"\n}",
			"{\n  \"cause\": \"first\",\n  \"cause\": \"second\"\n}",
		},
	} {
		if got := boundedRedactedOutput(tc.input); got != tc.want {
			t.Fatalf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
	if title := titleFromMessages([]Message{{Role: RoleUser, Text: "\x1b[0m"}, {Role: RoleUser, Text: "real prompt"}}); title != "real prompt" {
		t.Fatalf("titleFromMessages skipped escape-only prompt = %q", title)
	}
	// Muse call IDs keep their raw pairing keys so distinct IDs differing only
	// by an escape sequence cannot cross-pair reversed results.
	mustParse := func(obj cdaObject) any {
		v, ok := jsParse(cdaJSON(t, obj))
		if !ok {
			t.Fatal("invalid json")
		}
		return v
	}
	proj := &museProjection{calls: map[string]bool{}, results: map[string]bool{}}
	proj.call(mustParse(cdaObject{"id": "a", "name": "first", "args": cdaObject{}}), nil)
	proj.call(mustParse(cdaObject{"id": "a\x1b[0m", "name": "second", "args": cdaObject{}}), nil)
	proj.result(mustParse(cdaObject{"call_id": "a\x1b[0m", "text": "for-second", "is_error": true}), nil)
	proj.result(mustParse(cdaObject{"call_id": "a", "text": "for-first", "is_error": false}), nil)
	museSession := Session{Messages: proj.messages}
	FoldToolParts(&museSession)
	if len(museSession.Messages) != 2 {
		t.Fatalf("muse folded %d messages, want 2", len(museSession.Messages))
	}
	firstSum := museSession.Messages[0].Tool.(*ToolEventSummary).Summary
	secondSum := museSession.Messages[1].Tool.(*ToolEventSummary).Summary
	if firstSum.Output == nil || *firstSum.Output != "for-first" || secondSum.Output == nil || *secondSum.Output != "for-second" {
		t.Fatalf("muse call pairing crossed: first=%+v second=%+v", firstSum, secondSum)
	}
	path := filepath.Join(t.TempDir(), "rollout-exc.jsonl")
	longJSON := `{"message":"failed ` + strings.Repeat("x", 105) + ` ` + secret[:10] + `\u001b[31m` + secret[10:] + `","stack":"` + strings.Repeat("s", maxToolOutputBytes+128) + `"}`
	events := []cdaObject{
		{"type": "response_item", "payload": cdaObject{"type": "custom_tool_call", "name": "exec", "call_id": "exc-1", "input": "throw 1"}},
		{"type": "response_item", "payload": cdaObject{"type": "custom_tool_call_output", "call_id": "exc-1", "output": []any{
			cdaObject{"text": "Script failed\nOutput:\n"},
			cdaObject{"text": "Script error:\n" + longJSON},
		}}},
	}
	var body strings.Builder
	for _, ev := range events {
		body.WriteString(cdaJSON(t, ev) + "\n")
	}
	cdaWriteFile(t, path, body.String())
	session := parseByName(t, "codex", path)
	var tool *Message
	for i := range session.Messages {
		if session.Messages[i].Role == RoleTool {
			tool = &session.Messages[i]
			break
		}
	}
	if tool == nil {
		t.Fatal("missing tool message")
	}
	compacted, err := tool.Tool.(*ToolEventSummary).Summary.CompactNativeTool(0)
	if err != nil {
		t.Fatal(err)
	}
	if compacted.Presentation == nil || compacted.Presentation.ErrorSnippet == nil {
		t.Fatalf("missing error snippet: %+v", compacted.Presentation)
	}
	got := *compacted.Presentation.ErrorSnippet
	if strings.Contains(got, secret[:10]) || strings.Contains(got, "[31m") || !strings.Contains(got, "[redacted:github]") {
		t.Fatalf("error snippet = %q", got)
	}
}

func TestClaudeWriteArgsRedactASecretPastTheOldPreviewCap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claude-session.jsonl")
	secret := claudeSecret('E')
	content := strings.Repeat("N", 190) + " " + secret
	user := cdaObject{"type": "user", "message": cdaObject{"content": "safe prompt"}}
	assistant := cdaObject{"type": "assistant", "message": cdaObject{"content": []any{cdaObject{
		"type": "tool_use", "name": "Write",
		"input": cdaObject{"file_path": "src/safe.rs", "content": content},
	}}}}
	cdaWriteFile(t, path, cdaJSON(t, user)+"\n"+cdaJSON(t, assistant)+"\n")

	session := parseByName(t, "claude-code", path)

	var tool *Message
	for i := range session.Messages {
		if session.Messages[i].Role == RoleTool {
			tool = &session.Messages[i]
			break
		}
	}
	if tool == nil {
		t.Fatal("no tool message")
	}
	if tool.Text != "→ Write(src/safe.rs) ⇒ pending" {
		t.Fatalf("tool text = %q", tool.Text)
	}
	event, ok := tool.Tool.(*ToolEventSummary)
	if !ok {
		t.Fatal("Claude tool call should retain structured args")
	}
	args, ok := jsStr(jsIndex(event.Summary.Args, "content"))
	if !ok {
		t.Fatal("args have no content")
	}
	if strings.Contains(args, secret[:8]) {
		t.Fatal("the secret survived")
	}
	if !strings.Contains(args, strings.Repeat("N", 190)) {
		t.Fatal("args are not preview-truncated")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), secret) {
		t.Fatal("the source file is untouched")
	}
}

func TestClaudeToolArgsAndResultsKeepRedactionWithoutTheOldPreviewCap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claude-tool-redaction.jsonl")
	secret := claudeSecret('C')
	command := strings.Repeat("x", 500) + " " + secret
	call := cdaObject{"type": "assistant", "timestamp": "2026-07-01T10:00:00Z", "message": cdaObject{"content": []any{cdaObject{
		"type": "tool_use", "id": "call-1", "name": "Bash", "input": cdaObject{"command": command},
	}}}}
	result := cdaObject{"type": "user", "timestamp": "2026-07-01T10:00:01Z", "message": cdaObject{"content": []any{cdaObject{
		"type": "tool_result", "tool_use_id": "call-1", "content": "result " + secret,
	}}}}
	cdaWriteFile(t, path, cdaJSON(t, call)+"\n"+cdaJSON(t, result)+"\n")

	session := parseByName(t, "claude-code", path)
	var tool *Message
	for i := range session.Messages {
		if session.Messages[i].Role == RoleTool {
			tool = &session.Messages[i]
			break
		}
	}
	if tool == nil {
		t.Fatal("no tool message")
	}
	if !strings.HasPrefix(tool.Text, "→ Bash(") {
		t.Fatalf("tool text = %q", tool.Text)
	}
	event, ok := tool.Tool.(*ToolEventSummary)
	if !ok {
		t.Fatal("paired Claude call should retain its summary")
	}
	commandArg, ok := jsStr(jsIndex(event.Summary.Args, "command"))
	if !ok {
		t.Fatal("args have no command")
	}
	if len(commandArg) <= 300 {
		t.Fatal("full bounded argument retained")
	}
	if strings.Contains(commandArg, secret[:8]) {
		t.Fatal("the secret survived in the argument")
	}
	if event.Summary.Output == nil {
		t.Fatal("no output")
	}
	if strings.Contains(*event.Summary.Output, secret[:8]) {
		t.Fatal("the secret survived in the output")
	}
	if !strings.Contains(*event.Summary.Output, "[redacted:openai]") {
		t.Fatalf("output = %q", *event.Summary.Output)
	}
}
