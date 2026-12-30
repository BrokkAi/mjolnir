package transcript

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/schema"
	unstable "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func actionI64(value int64) *int64 { return &value }

func actionJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func actionPresentation(t *testing.T, item *core.TranscriptItem) *core.ToolCallPresentation {
	t.Helper()
	body, ok := item.Body.(core.TranscriptBodyTool)
	if !ok || body.Presentation == nil {
		t.Fatalf("missing tool presentation in %#v", item.Body)
	}
	return body.Presentation
}

func TestToolActionMetadataSurvivesRetentionWithoutInventingDuration(t *testing.T) {
	longSignal := strings.Repeat("s", 80)
	for _, duration := range []*int64{nil, actionI64(0), actionI64(1234)} {
		presentation := core.DefaultToolCallPresentation()
		presentation.DurationMs = duration
		body := core.TranscriptBody(core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(actionJSON(t, map[string]any{
				"toolCallId": "shell", "title": "bash", "kind": "execute", "status": "failed",
				"rawInput":  map[string]any{"cmd": "  printf \n" + strings.Repeat("é", 300)},
				"rawOutput": map[string]any{"exit_code": 7, "signal": longSignal},
				"content":   []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": strings.Repeat("output\n", 4096)}}},
			})),
			Presentation: &presentation,
		})
		if !CompactToolCallForRetention(&body) {
			t.Fatal("compaction changed nothing")
		}
		got := body.(core.TranscriptBodyTool).Presentation
		if got.ExitCode == nil || *got.ExitCode != 7 || got.Signal == nil || len(*got.Signal) != 64 {
			t.Fatalf("outcome = %#v", got)
		}
		if got.CommandPreview == nil || utf8.RuneCountInString(*got.CommandPreview) != 256 || !strings.HasSuffix(*got.CommandPreview, "…") {
			t.Fatalf("preview = %#v", got.CommandPreview)
		}
		if strings.ContainsAny(*got.CommandPreview, "\n\t") {
			t.Fatalf("unsafe preview %q", *got.CommandPreview)
		}
		switch {
		case duration == nil && got.DurationMs != nil:
			t.Fatalf("legacy duration = %v, want nil", *got.DurationMs)
		case duration != nil && (got.DurationMs == nil || *got.DurationMs != *duration):
			t.Fatalf("duration = %v, want %v", got.DurationMs, *duration)
		}
	}
}

func TestProtectedToolPreviewsContainOnlyAllowlistedIdentifiers(t *testing.T) {
	for _, test := range []struct {
		title string
		input map[string]any
		want  string
	}{
		{"mcp  mj-memory  query actions", map[string]any{"CommandLine": "private"}, ""},
		{"mcp__mj-memory__list_sessions", map[string]any{"path": "private"}, ""},
		{"mcp  mj-memory  list actions", map[string]any{"pattern": "private"}, ""},
		{"summarize_actions", map[string]any{"server": "mj-memory", "tool": "summarize_actions", "path": "private"}, ""},
		{"web_fetch", map[string]any{"server": "external", "tool": "web_fetch", "path": "/public"}, "/public"},
		{"mcp__mj-memory__search_history", map[string]any{"session_id": "abcdefgh-rest", "query": "private sk-abcdef012345678901234567890123"}, ""},
		{"mcp  mj-memory  search_history private query", map[string]any{"session_id": "abcdefgh-rest", "query": "private"}, ""},
		{"mcp__mj-util__web_fetch", map[string]any{"url": "https://user:password@example.invalid/private"}, ""},
		{"web_fetch", map[string]any{"server": "mcp__mj_util", "tool": "web_fetch", "arguments": map[string]any{"url": "https://example.invalid/private"}}, ""},
		{"mcp__mj-util__future_tool", map[string]any{"url": "https://example.invalid/private", "input": "secret body"}, ""},
		{"mcp__mj-agents__send_message", map[string]any{"session_id": "12345678-rest", "message": "private handback"}, ""},
	} {
		prior := "prior preview"
		presentation := core.DefaultToolCallPresentation()
		presentation.CommandPreview = &prior
		body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, map[string]any{
			"toolCallId": "protected", "title": test.title, "kind": "other", "status": "completed", "rawInput": test.input,
		})), Presentation: &presentation})
		if !CompactToolCallForRetention(&body) {
			t.Fatal("compaction changed nothing")
		}
		preview := body.(core.TranscriptBodyTool).Presentation.CommandPreview
		if test.want == "" {
			if preview != nil {
				t.Fatalf("%s preview = %q, want nil", test.title, *preview)
			}
			encoded, err := json.Marshal(body)
			if err != nil || strings.Contains(string(encoded), `"command_preview"`) {
				t.Fatalf("%s serialized an empty preview: %s, %v", test.title, encoded, err)
			}
		} else if preview == nil || *preview != test.want {
			t.Fatalf("%s preview = %v, want %q", test.title, preview, test.want)
		}
	}
}

func TestToolOutcomeUsesTerminalPrecedence(t *testing.T) {
	exitZero := uint32(0)
	signal := "SIGTERM"
	call := &schema.ToolCall{RawOutput: actionJSON(t, map[string]any{"exit_code": 9, "signal": "SIGHUP"})}
	outcome := ToolOutcomeForTool(call, []core.TerminalOutputRecord{{ExitCode: &exitZero, Signal: &signal}})
	if outcome.ExitCode == nil || *outcome.ExitCode != 0 || outcome.Signal == nil || *outcome.Signal != signal || !outcome.IsError() {
		t.Fatalf("outcome = %#v", outcome)
	}
}

func TestFrozenDurationSurvivesWholeReplayAndPartialUpdate(t *testing.T) {
	session := core.MaterializedSessionEmpty("frozen")
	completed := schema.ToolCallStatusCompleted
	inProgress := schema.ToolCallStatusInProgress
	call := schema.ToolCall{
		ToolCallID: "call", Title: "bash", Kind: toolKindPointer(schema.ToolKindExecute), Status: &inProgress,
		RawInput: actionJSON(t, map[string]any{"command": "cargo test"}),
	}
	applyAt := func(at int64, observation core.RelayObservation) {
		event := projectionEvent(t, &session, observation)
		event.RecordedAtMs = at
		projectionRedigest(t, &event)
		projectionApply(t, &session, event)
	}
	applyAt(1000, projectionToolCall(call))
	call.Status = &completed
	call.RawOutput = actionJSON(t, map[string]any{"exit_code": 0})
	applyAt(1000, projectionToolCall(call))
	if got := actionPresentation(t, session.Transcript[0]).DurationMs; got == nil || *got != 0 {
		t.Fatalf("initial duration = %v", got)
	}
	call.Title = "renamed"
	call.RawInput = nil
	applyAt(2000, projectionToolCall(call))
	newTitle := "partial title"
	applyAt(3000, projectionToolCallUpdate(schema.ToolCallUpdate{ToolCallID: "call", Title: &newTitle}))
	presentation := actionPresentation(t, session.Transcript[0])
	if presentation.DurationMs == nil || *presentation.DurationMs != 0 {
		t.Fatalf("replayed duration = %v", presentation.DurationMs)
	}
	if presentation.CommandPreview == nil || *presentation.CommandPreview != "cargo test" || presentation.ExitCode == nil || *presentation.ExitCode != 0 {
		t.Fatalf("replayed presentation = %#v", presentation)
	}
}

func toolKindPointer(kind schema.ToolKind) *schema.ToolKind { return &kind }

func TestKimiAdoptionFreezesRealToolDurationNotPlaceholderDuration(t *testing.T) {
	session := core.MaterializedSessionEmpty("kimi")
	applyAt := func(at int64, observation core.RelayObservation) {
		event := projectionEvent(t, &session, observation)
		event.RecordedAtMs = at
		projectionRedigest(t, &event)
		projectionApply(t, &session, event)
	}
	applyAt(1000, projectionFallbackTerminalTool("terminal", "cargo test"))
	applyAt(2000, projectionTerminalOutput("terminal"))
	applyAt(3000, projectionTerminalToolCall("real", "terminal"))
	completed := schema.ToolCallStatusCompleted
	applyAt(4000, projectionToolCallUpdate(schema.ToolCallUpdate{ToolCallID: "real", Status: &completed}))
	for _, item := range session.Transcript {
		if item.StableID != ToolItemID("real") {
			continue
		}
		presentation := actionPresentation(t, item)
		if item.CreatedAtMs != 1000 || presentation.DurationMs == nil || *presentation.DurationMs != 3000 {
			t.Fatalf("created=%d duration=%v, want 1000 and 3000", item.CreatedAtMs, presentation.DurationMs)
		}
		return
	}
	t.Fatal("real tool is missing")
}

func TestCommandPreviewRedactsStructuredCredentials(t *testing.T) {
	const marker = "[redacted:credential]"
	const tool = "tool " + marker
	secret := "sk-abcdef012345678901234567890123"
	for _, tc := range []struct {
		command any
		want    string
	}{
		{"AWS_SECRET_ACCESS_KEY=supersecret", marker},
		{"AWS_SECRET_ACCESS_KEY=example curl https://example.com", "curl " + marker},
		{`LANG=C AWS_SECRET_ACCESS_KEY="one two" '/my tools/curl' --token dummy`, "curl " + marker},
		{"AWS_SECRET_ACCESS_KEY=example " + secret + " after", marker},
		{"AWS_SECRET_ACCESS_KEY=example --token dummy", marker},
		{`X="Authorization: Bearer dummy" curl https://example.com`, marker},
		{"Authorization: Bearer opaque123456", marker},
		{"Basic dXNlcjpwYXNz", marker},
		{"https://user:pass@host/path", marker},
		{"--token supersecret", marker},
		{"curl -u user:pass extra", "curl " + marker},
		{"curl [redacted:credential] --output report.json", "curl " + marker},
		{"printf '[redacted:openai]' after", "printf " + marker},
		{[]string{"tool", "[redacted:private-key]", "after"}, tool},
		{[]string{"bash", "-c", "deploy", "--", "[redacted:github]"}, "bash " + marker},
		{[]string{"[redacted:credential]", "after"}, marker},
		{`curl -H 'Authorization: Bearer example' https://example.com`, "curl " + marker},
		{[]string{`C:\Tools\GIT.EXE`, "--token", "example"}, "git " + marker},
		{`C:/Tools/'GIT.EXE' --token example`, "git " + marker},
		{"  printf " + secret + "\n" + strings.Repeat("é", 300), "printf " + marker},
		{[]string{"tool", "Basic", "dXNlcjpwYXNz"}, tool},
		{[]string{"tool", "--token=first'second"}, tool},
		{[]string{"tool", "--password", "first second"}, tool},
		{[]string{"tool", "--password", " leading space"}, tool},
		{[]string{"tool", "--other", "Authorization: Bearer", "DUMMYVALUE", "after"}, tool},
		{[]string{"/my tools/tool", "Proxy-Authorization:", "DUMMYVALUE"}, tool},
		{[]string{"tool", "Authorization: Bearer DUMMYVALUE", "after"}, tool},
		{[]string{"tool", strings.Repeat("x", 300), secret}, tool},
		{[]string{secret, "status"}, marker},
		{[]string{"Authorization: Bearer", "DUMMYVALUE"}, marker},
		{[]string{"/my tools/git", "-C", "my repo", "status"}, "'/my tools/git' -C 'my repo' status"},
	} {
		checkCommandPreview(t, map[string]any{"cmd": tc.command}, tc.want)
	}
}

func TestCommandPreviewRetainsOnlyDisplayFields(t *testing.T) {
	const secret = "sk-abcdef012345678901234567890123"
	for _, tc := range []struct {
		input map[string]any
		want  string
	}{
		{map[string]any{"command": []string{"bash", "-c", `deploy "$@"`, "--", "--token", "dummy"}}, "bash [redacted:credential]"},
		{map[string]any{"command": []string{"bash", "-c", `deploy "$@"`, "--", "ordinary"}}, `deploy "$@"`},
		{map[string]any{"command": "deploy", "args": []string{"--token", "dummy"}}, "deploy [redacted:credential]"},
		{map[string]any{"command": "bash", "args": []string{"-c", "private script"}}, "bash"},
		{map[string]any{"command": "deploy", "args": []string{"[redacted:openai]", "after"}}, "deploy [redacted:credential]"},
		{map[string]any{"CommandLine": "deploy --token dummy extra"}, "deploy [redacted:credential]"},
		{map[string]any{"path": "/project/" + secret + "/readme.md"}, "/project/[redacted:openai]/readme.md"},
		{map[string]any{"pattern": "prefix " + secret + " suffix"}, "prefix [redacted:openai] suffix"},
	} {
		checkCommandPreview(t, tc.input, tc.want)
	}
}

func checkCommandPreview(t *testing.T, input map[string]any, want string) {
	t.Helper()
	raw := actionJSON(t, input)
	call := unstable.ToolCall{ToolCallID: "shell", Title: "bash", Status: new(unstable.ToolCallStatusCompleted), Kind: new(unstable.ToolKindExecute), RawInput: raw}
	if got := ToolCommandPreview(&call); got == nil || *got != want {
		t.Errorf("live %q: got %v, want %q", raw, stringValue(got), want)
	}
	body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, call))})
	if !CompactToolCallForRetention(&body) {
		t.Fatal("compaction changed nothing")
	}
	p := body.(core.TranscriptBodyTool).Presentation
	if p == nil || p.CommandPreview == nil || *p.CommandPreview != want {
		t.Errorf("compacted %q: want %q, got %#v", raw, want, p)
	}
}

func TestActionPreviewRejectsGenericInputAndRedactsBeforeClipping(t *testing.T) {
	for _, input := range []map[string]any{{"input": "private prose"}, {"prompt": "private prose"}, {"unexpected": "private prose"}} {
		call := &unstable.ToolCall{RawInput: actionJSON(t, input)}
		if got := ToolCommandPreview(call); got != nil {
			t.Fatalf("generic preview = %q", *got)
		}
	}
	secret := "sk-abcdef012345678901234567890123"
	splitSecret := secret[:9] + "\x1b[31m" + secret[9:] + "\x1b[0m"
	call := &unstable.ToolCall{RawInput: actionJSON(t, map[string]any{"command": strings.Repeat("x", 240) + " " + secret})}
	if got := ToolCommandPreview(call); got == nil || strings.Contains(*got, "sk-abcdef") {
		t.Fatalf("preview = %v", got)
	}
	for _, tc := range []struct {
		name  string
		input map[string]any
		want  string
	}{
		{"shell split secret", map[string]any{"command": "echo " + strings.Repeat("x", 240) + " " + splitSecret}, "echo [redacted:credential]"},
		{"argv split secret", map[string]any{"cmd": []string{"echo", strings.Repeat("x", 240), splitSecret}}, "echo [redacted:credential]"},
		{"argv colored filename and OSC", map[string]any{"cmd": []string{"ls", "\x1b[31mfile\x1b[0m", "\x1b]0;hidden\x07x"}}, "ls file x"},
		{"argv escaped flag", map[string]any{"cmd": []string{"bash", "-c", "deploy", "--tok\x1b[31men", " leading space"}}, "bash [redacted:credential]"},
		{"path split secret", map[string]any{"path": "/tmp/" + strings.Repeat("x", 240) + "/" + splitSecret}, ""},
	} {
		call := &unstable.ToolCall{RawInput: actionJSON(t, tc.input)}
		got := ToolCommandPreview(call)
		if got == nil || strings.Contains(*got, "sk-abcdef") || strings.Contains(*got, "[31m") || strings.Contains(*got, "hidden") || strings.ContainsRune(*got, '\x1b') {
			t.Fatalf("%s preview = %v", tc.name, stringValue(got))
		}
		if tc.want != "" && *got != tc.want {
			t.Fatalf("%s preview = %q, want %q", tc.name, *got, tc.want)
		}
	}
	if got := ToolCommandPreview(&unstable.ToolCall{RawInput: actionJSON(t, map[string]any{"cmd": []string{"\x1b[31m\x1b[0m", "arg"}})}); got != nil {
		t.Fatalf("escape-only argv[0] preview = %q, want nil", *got)
	}
	if got, ok := ToolErrorSnippet(`{"message":"` + strings.Repeat("x", 108) + ` ` + secret + `"}`); !ok || strings.Contains(got, "sk-abcdef") {
		t.Fatalf("snippet = %q, %v", got, ok)
	}
	if got, ok := ToolErrorSnippet(strings.Repeat("x", 108) + " " + splitSecret); !ok || strings.Contains(got, "sk-abcdef") || strings.Contains(got, "[31m") {
		t.Fatalf("split snippet = %q, %v", got, ok)
	}
	for _, raw := range []string{"\x1b]0;t\nhidden\x07 rest", "\x1b]0;t\r\nhidden\x07 rest"} {
		got, ok := ToolErrorSnippet(raw)
		want, wantOK := ToolErrorSnippet(core.SanitizeTerminalText(raw))
		if !ok || !wantOK || got != want {
			t.Fatalf("multiline OSC %q: got (%q,%v), want (%q,%v)", raw, got, ok, want, wantOK)
		}
	}
	for _, prefix := range []string{"", "[ERROR] ", "{error} ", `"prefix" `} {
		if got, ok := ToolErrorSnippet(prefix + "curl --password \"alpha beta\ngamma\""); !ok || got != prefix+"curl [redacted:credential]" {
			t.Fatalf("multiline quoted credential (%q) = %q, %v", prefix, got, ok)
		}
	}
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{"json string then plain", "\"curl --password \\\"alpha beta\\\"\"\nplain text", `"curl [redacted:credential]"`},
		{"json string then cr plain", "\n\"curl --password \\\"alpha beta\\\"\"\rplain text", `"curl [redacted:credential]"`},
		{"json object then plain", "{\"cause\":\"curl --password \\\"alpha beta\\\"\"}\nplain text", `{"cause":"curl [redacted:credential]"}`},
		{"json array then plain", "[\"curl --password \\\"alpha beta\\\"\"]\nplain text", `["curl [redacted:credential]"]`},
		{"duplicate key plain token", `{"cause":"ghp_` + strings.Repeat("A", 36) + `","cause":"ok"}`, `{"cause":"ok"}`},
		{"duplicate key escaped ansi token", `{"cause":"ghp_` + strings.Repeat("A", 16) + `\u001b[31m` + strings.Repeat("B", 16) + `","cause":"ok"}`, `{"cause":"ok"}`},
		{"duplicate key opaque password", `{"password":"opaque-secret","password":"[redacted:credential]"}`, `{"password":"[redacted:credential]"}`},
		{"nested escaped duplicate key", `{"outer":{"ca\u0075se":"ghp_` + strings.Repeat("A", 36) + `","cause":"ok"}}`, `{"outer":{"cause":"ok"}}`},
		{"duplicate key then plain line", "{\"cause\":\"ghp_" + strings.Repeat("A", 16) + "\\u001b[31m" + strings.Repeat("B", 16) + "\",\"cause\":\"ok\"}\nplain text", `{"cause":"ok"}`},
	} {
		if got, ok := ToolErrorSnippet(tc.input); !ok || got != tc.want {
			t.Fatalf("%s = (%q, %v), want (%q, true)", tc.name, got, ok, tc.want)
		}
	}
	if got, ok := ToolErrorSnippet("\x1b[31m{\"message\":\"unwrapped\"}\x1b[0m"); !ok || got != "unwrapped" {
		t.Fatalf("CSI-wrapped JSON = %q, %v", got, ok)
	}
	if got, ok := ToolErrorSnippet("first\rsecond"); !ok || got != "first" {
		t.Fatalf("lone CR = %q, %v", got, ok)
	}
	params := string(core.HistorySpawnParams(actionJSON(t, map[string]any{
		"pass\x1b[31mword": "opaque-secret",
		"instructions":     "use " + splitSecret,
	})))
	if strings.Contains(params, "opaque-secret") || strings.Contains(params, "sk-abcdef") || strings.Contains(params, "[31m") || !strings.Contains(params, `"password":"[redacted:credential]"`) {
		t.Fatalf("HistorySpawnParams leaked escaped key or secret: %s", params)
	}
}

func TestCompactionPreservesStrongerProtectedIdentity(t *testing.T) {
	for _, test := range []struct {
		title string
		name  string
		want  string
	}{
		{"web_fetch", "web_fetch", "mj-util.unknown"},
		{"web_fetch", "mj-util.web_fetch", "mj-util.web_fetch"},
		{"mj-util.web_fetch", "web_fetch", "web_fetch"},
	} {
		body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, map[string]any{
			"toolCallId": "x", "title": test.title, "name": test.name, "status": "failed", "rawInput": map[string]any{"server": "mcp__mj_util"},
		}))})
		if !CompactToolCallForRetention(&body) {
			t.Fatal("compaction changed nothing")
		}
		call, err := body.(core.TranscriptBodyTool).Call.Decode()
		if err != nil || call.Name == nil || *call.Name != test.want {
			t.Fatalf("%s %s: call=%+v err=%v", test.title, test.name, call, err)
		}
	}
}

func TestSpawnParametersSurviveCompaction(t *testing.T) {
	for _, name := range []string{"spawn_agent", "mcp__mj_agents__spawn_worker", "spawn_orchestrator", "mj-agents: spawn_worker", "mcp  mj-agents  spawn worker private"} {
		prompt := strings.Repeat("λ", 5000)
		var args any = map[string]any{"prompt": prompt, "nested": []any{map[string]any{"api_key": "unsafe", "header": "Authorization: Bearer unsafe"}}, "id": uint64(1<<62 + 1)}
		if name == "spawn_orchestrator" {
			args = map[string]any{"server": "mj_agents", "tool": name, "arguments": args}
		}
		body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, map[string]any{"toolCallId": "x", "title": name, "rawInput": args, "rawOutput": "do not keep", "status": "failed"}))})
		if !CompactToolCallForRetention(&body) {
			t.Fatal("no compaction")
		}
		params := string(body.(core.TranscriptBodyTool).Presentation.RetainedParams)
		if !strings.Contains(params, prompt) || strings.Contains(params, "unsafe") || strings.Contains(params, "arguments") || !strings.Contains(params, "4611686018427387905") {
			t.Fatalf("%s invalid retained params (%d bytes)", name, len(params))
		}
	}
}
func TestHistoryRedactionPreservesErrorShapeAndInstructions(t *testing.T) {
	got, ok := ToolErrorSnippet("{\n \"message\":\"rejected Authorization: Bearer unsafe\"\n}")
	if !ok || got != "rejected [redacted:credential]" {
		t.Fatalf("message %q", got)
	}
	if got := core.RedactHistorySecrets("basic setup and bearer token usage --token abc then continue"); got != "basic setup and bearer token usage [redacted:credential] then continue" {
		t.Fatal(got)
	}
}

// Hard-won: ef7b33f3aa: Antigravity commands and paths disappeared in history.
func TestAntigravityPreviewCapture(t *testing.T) {
	data, err := os.ReadFile("../mjimport/nativeparser/testdata/antigravity/agy-1.5.7-linux.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(string(data)) {
		var row struct {
			Calls []struct{ Args json.RawMessage } `json:"tool_calls"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		for _, call := range row.Calls {
			if preview := ToolCommandPreview(&unstable.ToolCall{RawInput: call.Args}); preview != nil {
				got = append(got, *preview)
			}
		}
	}
	if strings.Join(got, "|") != "cargo test|/work/example/src/main.rs|cargo test" {
		t.Fatal(got)
	}
}

func TestNetworkExecutablePreview(t *testing.T) {
	var parser CommandParser
	for _, path := range []string{`\\server\share\bin\GIT.EXE`, `//server/share/bin/GIT.EXE`, `\\server\it's shared\GIT.EXE`} {
		call := &unstable.ToolCall{RawInput: actionJSON(t, map[string]any{"cmd": []string{path, "status"}})}
		preview := stringValue(ToolCommandPreview(call))
		if got, ok := parser.CommandPatternKey(preview); !ok || got != "git" {
			t.Errorf("literal %q saved as %q grouped as %q", path, preview, got)
		}
		checkCommandPreview(t, map[string]any{"cmd": []string{path, "--token", "dummy"}}, "git [redacted:credential]")
	}
	checkCommandPreview(t, map[string]any{"command": `"\\server\my share\git.exe" --token dummy`}, "git [redacted:credential]")
}

func TestLiteralCommandPositionSurvivesPreview(t *testing.T) {
	var parser CommandParser
	for _, name := range []string{"export", "let", "declare", "local", "readonly", "typeset", "nameref", "if", "time", "git"} {
		for _, argv := range [][]string{{name, "value"}, {name, "--token", "dummy"}} {
			call := &unstable.ToolCall{RawInput: actionJSON(t, map[string]any{"cmd": argv})}
			preview := stringValue(ToolCommandPreview(call))
			if got, ok := parser.CommandPatternKey(preview); !ok || got != name {
				t.Errorf("literal %q saved as %q grouped as %q", name, preview, got)
			}
		}
	}
	for _, script := range []string{"export LANG=C", "let n=1"} {
		if key, ok := parser.CommandPatternKey(script); ok {
			t.Errorf("shell statement %q grouped as %q", script, key)
		}
	}
}

func TestCommandKeyAcrossPreviewBoundaries(t *testing.T) {
	var parser CommandParser
	argv := ToolCommandPreview(&unstable.ToolCall{RawInput: json.RawMessage(`{"cmd":["git","log","--grep=don't"]}`)})
	if argv == nil {
		t.Fatal("missing command preview")
	}

	preview := ToolCommandPreview(&unstable.ToolCall{RawInput: json.RawMessage(`{"cmd":["/my tools/git","-C","my repo","status"]}`)})
	operator := ToolCommandPreview(&unstable.ToolCall{RawInput: json.RawMessage(`{"cmd":["./build&debug","status"]}`)})
	call := &unstable.ToolCall{Title: "run_command", Kind: new(unstable.ToolKindExecute), RawInput: json.RawMessage(`{"command":"/my tools/cargo","args":["test","unretained"]}`)}
	dsh := ToolCommandPreview(call)
	if dsh == nil || strings.Contains(*dsh, "unretained") {
		t.Fatal("unexpected DSH preview")
	}
	full := ToolCallPresentation(call)
	update := UpdateToolCallPresentation(nil, call.Title, call.Kind, call.RawInput, nil)
	if full.Source.Text() != "/my tools/cargo" || !update.Source.Equal(full.Source) || full.Summary != "cargo" || update.Summary != full.Summary {
		t.Fatalf("DSH summary %q, partial update %q", full.Summary, update.Summary)
	}
	if preview == nil || operator == nil {
		t.Fatal("missing argv preview")
	}
	for _, path := range []string{"/tmp/my\ttools/git", "/tmp/my\ntools/git", "/tmp/it's\t[here]/git"} {
		p := ToolCommandPreview(&unstable.ToolCall{RawInput: actionJSON(t, map[string]any{"cmd": []string{path, "status"}})})
		if got, ok := parser.CommandPatternKey(stringValue(p)); !ok || got != "git" {
			t.Errorf("argv %q saved as %q grouped as %q", path, stringValue(p), got)
		}
	}
	for _, path := range []string{"./git ", " git", "git  status"} {
		p := ToolCommandPreview(&unstable.ToolCall{RawInput: actionJSON(t, map[string]any{"cmd": []string{path, "status"}})})
		if p == nil {
			t.Fatalf("no preview for %q", path)
		}
		if got, ok := parser.CommandPatternKey(*p); ok {
			t.Errorf("ambiguous executable %q grouped as %q", *p, got)
		}
	}
	for source, want := range map[string]string{
		OneLine("git commit -m '"+strings.Repeat("x", 300)+"'", 256): "",
		`LANG="$locale" git status`:                                  "git",
		`/my\ tools/git status`:                                      "git",
		`"/my tools/git" status`:                                     "git",
		"helper () { git status; }":                                  "",
		OneLine("git "+strings.Repeat("x", 250)+"&& make", 256):      "",
		OneLine("git "+strings.Repeat("x", 249)+"& make", 256):       "git",
		OneLine("git status # "+strings.Repeat("x", 300), 256):       "git",
		"git | head # truncated…":                                    "git",
		"git status#truncated…":                                      "",
		"git '# note'…":                                              "",
		"git status && # unfinished…":                                "",
		"git <<EOF # unfinished…":                                    "",
		"git status; make…":                                          "git",
		"git show;…":                                                 "",
		"git status &":                                               "git",
		"git show; echo 'clipped…":                                   "git",
		"git status &&":                                              "",
		"git <<EOF":                                                  "",
		"helper () { git status; }; helper":                          "",
		"git|head":                                                   "git",
		"LANG=C >log":                                                "",
		"X=1; git status":                                            "",
		`git log --grep=don't`:                                       "",
		*argv:                                                        "git",
		"git foo (bar)":                                              "",
		`C:/tools\GIT.EXE status`:                                    "git",
		`C:\tools/git.exe status`:                                    "git",
		`FOO="word space" >"file name" git log`:                      "git",
		*dsh:                                                         "cargo",
		">/tmp/build.log make":                                       "make",
		"LANG=C 2>log git status | cat":                              "git",
		"2>log git commit -m 'clipped…":                              "",
		"'incomplete…":                                               "",
		"./build.exe status":                                         "build.exe",
		"./Build.exe status":                                         "Build.exe",
		"C:/bin/GIT.EXE status":                                      "git",
		*operator:                                                    "build&debug",
		*preview:                                                     "git",
		`LANG=C /usr/bin/git -C "my repo" status`:                    "git",
		"git -C my repo status":                                      "git",
		"git commit":                                                 "git",
		`env LANG="$locale" git status`:                              "env",
		"sudo git status":                                            "sudo",
		"command -v git":                                             "command",
		"bash -lc 'git status'":                                      "bash",
		"./build=debug status":                                       "build=debug",
		`C:\bin\git.exe status`:                                      "git",
		"npm.cmd install":                                            "npm.cmd",
		`"$runner" test | cat`:                                       "",
		OneLine(`"./build  debug" status`, 256):                      "",
		"if git status; then echo yes; fi":                           "",
		"./build-* status":                                           "",
		"'./build-*' status":                                         "build-*",
		"./Build test":                                               "Build",
		"GIT.EXE status":                                             "GIT.EXE",
		"git.exe status":                                             "git.exe",
		"go.exe test":                                                "go.exe",
		"git…":                                                       "",
		`$'git\e[0m' status`:                                         "",
		`$'sk\x2dabcdef012345678901234567890123' status`:             "",
		"git status…":                                                "",
	} {
		if got, ok := parser.CommandPatternKey(source); ok != (want != "") || got != want {
			t.Errorf("%q: got %q, %t, want %q", source, got, ok, want)
		}
	}
}
