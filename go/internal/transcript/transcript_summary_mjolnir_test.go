package transcript

import (
	"encoding/json"
	"strings"
	"testing"

	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestMjolnirProtectedTargets(t *testing.T) {
	for _, tc := range []struct{ title, input, want string }{
		{"mcp__mj-agents__read_remote", `{"path":"/repo/big.go"}`, "mj_read_remote big.go"},
		{"Run mcp_mj-agents_fetch", `{"path":"dir/file"}`, "mj_fetch file"},
		{"mj_agents: spawn_worker", `{"task_name":"check"}`, "mj_spawn_worker check"},
		{"mj-agents_spawn_orchestrator", `{"task_name":"lead"}`, "mj_spawn_orchestrator lead"},
		{"mcp  mj-agents  read remote /repo/big.go", `{"path":"/repo/big.go"}`, "mj_read_remote big.go"},
		{"mcp  mj-agents  read remote /repo/big.go", "", "mj_read_remote"},
		{"mj-agents.send_message [in_progress]", `{"session_ids":["0e37f2940123","a1b2c3d4-abcd","self"]}`, "mj_send_message 0e37f294 a1b2c3d4 +1"},
		{"mj-agents.send_message", `{"session_id":"peer-session"}`, "mj_send_message peer-session"},
		{"mj-agents.close", `{"child_session_id":"abcd1234abcd"}`, "mj_close abcd1234"},
		{"mj-agents.list_agents", `{"target":"dev"}`, "mj_list_agents dev"},
		{"mj-agents.append_decision_context", `{"decision_id":"dec_abcd1234abcd"}`, "mj_append_decision_context dec_abcd1234"},
		{"mj-agents.withdraw_decision", `{"decision_id":"dec_test"}`, "mj_withdraw_decision dec_test"},
		{"mj-agents.propose_decision", `{"review_root":"/work/project"}`, "mj_propose_decision project"},
		{"mj-review.request_review", `{"paths":["a/b","a/b","a/c","d"]}`, "mj_request_review b c +1"},
		{"mj-review.override_review", `{"path":"a/b"}`, "mj_override_review b"},
		{"mj-review.set_baseline", `{"path":"a/b","commit":"0123456789abcd"}`, "mj_set_baseline b 01234567"},
		{"mj-util.web_fetch", `{"url":"https://user:pass@example.org:8443/private?token=xyz#private"}`, "mj_web_fetch example.org"},
		{"mj-util.monitor", `{"command":"cat dir/file"}`, "mj_monitor cat file"},
		{"mj-util.monitor_stop", `{"task_id":"task1"}`, "mj_monitor_stop task1"},
		{"mj-util.gh_subscribe", `{"target":"https://github.com/o/r/pull/123?private"}`, "mj_gh_subscribe o/r#123"},
		{"mj-util.gh_subscribe", `{"target":"https://api.github.com/repos/o/r/issues/42?private"}`, "mj_gh_subscribe o/r#42"},
		{"mj-util.gh_subscribe", `{"target":"42"}`, "mj_gh_subscribe #42"},
		{"mj-util.gh_subscribe", `{"target":"https://private@github.com/o/r/issues/123"}`, "mj_gh_subscribe"},
		{"mj-util.gh_subscribe", `{"target":"owner/ghp_123456789012345678901234567890123456#1"}`, "mj_gh_subscribe"},
		{"mj-util.gh_subscribe", `{"target":"owner/` + strings.Repeat("a", 120) + `#1"}`, "mj_gh_subscribe"},
		{"mj-util.monitor", `{"command":"npx 'https://example.org/pkg?token=private'"}`, "mj_monitor"},
		{"mj-util.monitor", `{"command":"` + strings.Repeat("echo x; ", 80) + `"}`, "mj_monitor"},
		{"mj-util.monitor", `{"command":"echo ` + strings.Repeat("x", toolSummarySourceBytes+10) + `"}`, "mj_monitor"},
		{"mcp__mj-agents__ghp_123456789012345678901234567890123456", "", "mj_unknown"},
		{"mcp__mj-agents__" + strings.Repeat("a", 80), "", "mj_unknown"},
		{"mj-util.gh_unsubscribe", `{"subscription_id":"sub1"}`, "mj_gh_unsubscribe sub1"},
		{"mj-util.cron_delete", `{"id":"job1"}`, "mj_cron_delete job1"},
		{"mj-memory.read_session", `{"session_id":"self"}`, "mj_read_session self"},
		{"mj-memory.list_sessions", `{"harness":"codex"}`, "mj_list_sessions codex"},
		{"mj-memory.list_actions", `{"tool":"Read"}`, "mj_list_actions Read"},
		{"mj-memory.summarize_actions", `{"group_by":"tool"}`, "mj_summarize_actions tool"},
		{"mj-memory.search_history", `{"project":"/repo/project"}`, "mj_search_history project"},
		{"mcp  mj-memory  search_history private query", "", "mj_search_history"},
		{"mcp__mj-util__future_tool", `{"path":"private"}`, "mj_future_tool"},
		{"mj-agents.fetch", `{"encoded":true,"path":"private"}`, "mj_fetch"},
		{"mj-agents.read_remote", `{"path":"/[redacted:secret]/private"}`, "mj_read_remote"},
		{"mj-agents.spawn_worker", `{"task_name":"[redacted:secret] private"}`, "mj_spawn_worker"},
		{"mj-agents.handback", "", "mj_handback"},
		{"mj-util.gh_subscribe", "", "mj_gh_subscribe"},
	} {
		args := map[string]any{}
		if tc.input != "" {
			if err := json.Unmarshal([]byte(tc.input), &args); err != nil {
				t.Fatal(err)
			}
		}
		for _, key := range strings.Fields("instructions message summary query prompt finding reason evidence context_qa text waiting_for description headline options overrides unlisted") {
			args[key] = "private"
		}
		call := &acp.ToolCall{Title: tc.title, RawInput: actionJSON(t, args)}
		p := ToolCallPresentation(call)
		if p.Summary != tc.want || strings.Contains(p.Source.Text(), "private") || strings.Contains(p.Source.Text(), "query") || ToolCommandPreview(call) != nil {
			t.Errorf("%s: got %q from %q want %q", tc.title, p.Summary, p.Source.Text(), tc.want)
		}
	}
}

func TestMjolnirRetention(t *testing.T) {
	for _, tc := range []struct{ name, key, value, want string }{
		{"read_remote", "path", "/repo/report.md", "mj_read_remote report.md"},
		{"spawn_worker", "task_name", "map-mcp", "mj_spawn_worker map-mcp"},
	} {
		body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, map[string]any{
			"toolCallId": "x", "title": tc.name, "status": "failed", "rawOutput": "private",
			"rawInput": map[string]any{"server": "mj_agents", "tool": tc.name, "arguments": map[string]any{tc.key: tc.value, "instructions": "private"}},
		}))})
		enrichSettledToolAt(&body, 0, 0)
		if got := body.(core.TranscriptBodyTool).Presentation; got.Summary != tc.want || got.CommandPreview != nil || got.ErrorSnippet != nil {
			t.Fatal(got)
		}
		if !CompactToolCallForRetention(&body) {
			t.Fatal("not compacted")
		}
		tool := body.(core.TranscriptBodyTool)
		call, err := tool.Call.Decode()
		if err != nil || call.Title != "mj-agents."+tc.name || call.RawInput != nil {
			t.Fatalf("%+v %v", call, err)
		}
		tool.Presentation.SummaryVersion--
		if p := MaterializedToolCallPresentation(tool.Presentation, &call); p.Summary != tc.want || p.CommandPreview != nil || p.ErrorSnippet != nil {
			t.Fatal(p)
		}
	}
	// Non-string tool in a protected envelope must stay private and never leak rawInput.
	badEnv := &acp.ToolCall{
		Title:    "Remote",
		RawInput: actionJSON(t, map[string]any{"server": "mj_memory", "tool": 123, "path": "private.txt"}),
	}
	if name, prot := HistoryToolName(badEnv); !prot || name != "unknown" {
		t.Fatalf("bad envelope history: %q %v", name, prot)
	}
	if p := ToolCallPresentation(badEnv); p.Summary != "mj_unknown" || strings.Contains(p.Source.Text(), "private") || ToolCommandPreview(badEnv) != nil {
		t.Fatalf("bad envelope presentation: %+v preview=%v", p, ToolCommandPreview(badEnv))
	}
	// Bare protected server envelope must not adopt an unrelated protected server's title allowlist.
	crossServer := &acp.ToolCall{
		Title:    "mj-agents.read_remote",
		RawInput: actionJSON(t, map[string]any{"server": "mj_memory", "path": "/repo/private.go"}),
	}
	if tool, prot := ResolveMjolnirMCPCall(crossServer); !prot || tool.CanonicalTitle() != "mj-memory.unknown" {
		t.Fatalf("cross server: %+v %v", tool, prot)
	}
	// Envelope without arguments must not read its own `tool` metadata as a filter.
	emptyEnv := &acp.ToolCall{
		Title:    "list_actions",
		RawInput: actionJSON(t, map[string]any{"server": "mj_memory", "tool": "list_actions"}),
	}
	if p := ToolCallPresentation(emptyEnv); p.Summary != "mj_list_actions" {
		t.Fatalf("empty envelope: %+v", p)
	}
	// Foreign envelope must not bypass protection or feed external args into a protected tool.
	foreignEnvCall := &acp.ToolCall{
		Title:    "mj-agents.read_remote",
		RawInput: actionJSON(t, map[string]any{"server": "other", "tool": "x", "arguments": map[string]any{"path": "/repo/private.go"}}),
	}
	if p := ToolCallPresentation(foreignEnvCall); p.Summary != "mj_read_remote" || strings.Contains(p.Source.Text(), "private") {
		t.Fatalf("foreign envelope args leaked: %+v", p)
	}
	foreignEnvBody := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, map[string]any{
		"toolCallId": "f", "title": "mcp  mj-memory  search_history private query", "status": "completed",
		"rawInput": map[string]any{"server": "other", "tool": "x"},
	}))})
	if !CompactToolCallForRetention(&foreignEnvBody) {
		t.Fatal("foreign envelope over protected title not compacted")
	}
	if call, err := foreignEnvBody.(core.TranscriptBodyTool).Call.Decode(); err != nil || call.Title != "mj-memory.search_history" {
		t.Fatalf("foreign envelope compacted call=%+v err=%v", call, err)
	}
	// Conflicting protected Name is canonicalized to the winning envelope identity on compaction.
	conflictBody := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, map[string]any{
		"toolCallId": "c", "title": "read_remote", "name": "mcp__mj-agents__fetch", "status": "completed",
		"rawInput": map[string]any{"server": "mj_agents", "tool": "read_remote", "arguments": map[string]any{"path": "/repo/report.md"}},
	}))})
	if !CompactToolCallForRetention(&conflictBody) {
		t.Fatal("conflict not compacted")
	}
	conflictTool := conflictBody.(core.TranscriptBodyTool)
	conflictCall, err := conflictTool.Call.Decode()
	if err != nil || conflictCall.Title != "mj-agents.read_remote" || conflictCall.Name == nil || *conflictCall.Name != "mj-agents.read_remote" {
		t.Fatalf("conflict call=%+v err=%v", conflictCall, err)
	}
	if name, prot := HistoryToolName(&conflictCall); !prot || name != "read_remote" || conflictTool.Presentation.Summary != "mj_read_remote report.md" {
		t.Fatalf("conflict history=%q %v summary=%q", name, prot, conflictTool.Presentation.Summary)
	}
}

func TestMjolnirLiveParity(t *testing.T) {
	call := newTranscriptTestCall("id", "mj_agents: read_remote").status(acp.ToolCallStatusPending).build()
	var entries []core.ChatEntry
	ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{ToolCall: call})
	for i, u := range []acp.ToolCallUpdate{
		{RawInput: json.RawMessage(`{"path":"/repo/report.md"}`)},
		{Status: new(acp.ToolCallStatusCompleted)},
		{Title: new("mj-agents.read_remote")},
	} {
		u.ToolCallID = call.ToolCallID
		UpdateToolCall(call, &u)
		ApplySessionUpdateToEntries(&entries, uint64(i+2), nil, acp.SessionUpdate{ToolCallUpdate: &u})
		p := ToolCallPresentation(call)
		if p.Summary != "mj_read_remote report.md" || p.Source.Text() != "mj_read_remote /repo/report.md" || !transcriptPresentationEqual(*entries[0].ToolPresentation, p) {
			t.Fatalf("step %d: %+v vs %+v", i, entries[0].ToolPresentation, p)
		}
	}
}

func sendMessageContent(text string) []acp.ToolCallContent {
	return []acp.ToolCallContent{{
		Kind:    acp.ToolCallContentKindContent,
		Content: &acp.Content{Content: acp.ContentBlock{Kind: acp.ContentBlockKindText, Text: &acp.TextContent{Text: text}}},
	}}
}

// A send_message summary names its recipients by session title, read from
// the result wherever a harness delivers it, and falls back to the call's ids.
func TestMjolnirSendMessageSummaryNamesRecipientsFromResult(t *testing.T) {
	const input = `{"session_id":"0e37f2940123","message":"private"}`
	const fixTitle = `{\"session_title\":\"Fix auth bug\",\"status\":\"accepted\"}`
	batch := func(entries ...string) string { return `{"results":[` + strings.Join(entries, ",") + `]}` }
	titled := func(id, title string) string {
		return `{"session_id":"` + id + `","session_title":"` + title + `"}`
	}
	for _, tc := range []struct {
		name, output, contentText string
		failed                    bool
		want                      string
	}{
		{name: "direct", output: `{"session_title":"Fix auth bug","status":"accepted"}`, want: "mj_send_message Fix auth bug"},
		{name: "codex result envelope", output: `{"result":{"content":[{"type":"text","text":"` + fixTitle + `"}]}}`, want: "mj_send_message Fix auth bug"},
		{name: "structuredContent", output: `{"structuredContent":{"session_title":"Fix auth bug"}}`, want: "mj_send_message Fix auth bug"},
		{name: "content text", contentText: `{"session_title":"Fix auth bug"}`, want: "mj_send_message Fix auth bug"},
		{name: "two recipients", output: batch(titled("a", "map-tests"), titled("b", "fix-bug")), want: "mj_send_message map-tests, fix-bug"},
		{name: "three recipients", output: batch(titled("a", "map-tests"), titled("b", "fix-bug"), titled("c", "docs")), want: "mj_send_message map-tests, fix-bug +1"},
		{name: "one recipient untitled", output: batch(`{"recipient":"fedcba9876543210"}`, titled("b", "fix-bug")), want: "mj_send_message fedcba98, fix-bug"},
		{name: "no title", output: `{"status":"accepted","via":"mailbox"}`, want: "mj_send_message 0e37f294"},
		{name: "batch without titles", output: batch(`{"session_id":"a"}`), want: "mj_send_message 0e37f294"},
		{name: "secret title", output: `{"session_title":"ghp_123456789012345678901234567890123456"}`, want: "mj_send_message 0e37f294"},
		{name: "failed call", output: `{"session_title":"Fix auth bug"}`, failed: true, want: "mj_send_message 0e37f294"},
	} {
		call := newTranscriptTestCall("id", "mj-agents.send_message").rawInput(input).build()
		if tc.output != "" {
			call.RawOutput = json.RawMessage(tc.output)
		}
		if tc.contentText != "" {
			call.Content = sendMessageContent(tc.contentText)
		}
		if tc.failed {
			status := acp.ToolCallStatusFailed
			call.Status = &status
		}
		p := ToolCallPresentation(call)
		wantKind := core.ToolSummarySourceKindRawOutput
		if tc.want == "mj_send_message 0e37f294" {
			wantKind = core.ToolSummarySourceKindRawInput
		}
		if p.Summary != tc.want || p.SourceKind != wantKind || strings.Contains(p.Source.Text(), "private") ||
			strings.Contains(p.Source.Text(), "ghp_") || ToolCommandPreview(call) != nil {
			t.Errorf("%s: got %q (%v) from %q, want %q", tc.name, p.Summary, p.SourceKind, p.Source.Text(), tc.want)
		}
	}
	control := newTranscriptTestCall("id", "mj-agents.send_message").rawInput(input).rawOutput(map[string]any{"session_title": "Fix\x1b[31m auth\x07 bug"}).build()
	if p := ToolCallPresentation(control); strings.ContainsAny(p.Summary, "\x1b\x07") || !strings.HasPrefix(p.Summary, "mj_send_message Fix") {
		t.Errorf("control characters: %q", p.Summary)
	}
}

func TestMjolnirSendMessageTitleSurvivesRetention(t *testing.T) {
	body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, map[string]any{
		"toolCallId": "x", "title": "send_message", "status": "completed",
		"rawOutput": map[string]any{"status": "accepted", "session_title": "Fix auth bug"},
		"rawInput":  map[string]any{"server": "mj_agents", "tool": "send_message", "arguments": map[string]any{"session_id": "0e37f2940123", "message": "private"}},
	}))})
	enrichSettledToolAt(&body, 0, 0)
	const want = "mj_send_message Fix auth bug"
	if got := body.(core.TranscriptBodyTool).Presentation; got.Summary != want || got.CommandPreview != nil || got.ErrorSnippet != nil {
		t.Fatal(got)
	}
	if !CompactToolCallForRetention(&body) {
		t.Fatal("not compacted")
	}
	tool := body.(core.TranscriptBodyTool)
	call, err := tool.Call.Decode()
	if err != nil || call.RawInput != nil || call.RawOutput != nil {
		t.Fatalf("%+v %v", call, err)
	}
	tool.Presentation.SummaryVersion--
	if p := MaterializedToolCallPresentation(tool.Presentation, &call); p.Summary != want || p.CommandPreview != nil || p.ErrorSnippet != nil {
		t.Fatal(p)
	}
}

// The live entry and the stored call give one summary at every step, the
// result's names surviving the status and title updates that follow it.
func TestMjolnirSendMessageLiveParity(t *testing.T) {
	const fixTitle = `{"session_title":"Fix auth bug"}`
	completed := acp.ToolCallStatusCompleted
	for name, result := range map[string]acp.ToolCallUpdate{
		"raw output": {RawOutput: json.RawMessage(fixTitle), Status: &completed},
		"content":    {Content: sendMessageContent(fixTitle), Status: &completed},
	} {
		call := newTranscriptTestCall("id", "mj_agents: send_message").kind(acp.ToolKindFetch).status(acp.ToolCallStatusPending).build()
		var entries []core.ChatEntry
		ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{ToolCall: call})
		otherChannelNoise := acp.ToolCallUpdate{Content: sendMessageContent("delivered")}
		if name == "content" {
			otherChannelNoise = acp.ToolCallUpdate{RawOutput: json.RawMessage(`{"status":"accepted"}`)}
		}
		steps := []struct {
			update acp.ToolCallUpdate
			want   string
		}{
			{acp.ToolCallUpdate{RawInput: json.RawMessage(`{"session_id":"0e37f2940123"}`)}, "mj_send_message 0e37f294"},
			{result, "mj_send_message Fix auth bug"},
			{otherChannelNoise, "mj_send_message Fix auth bug"},
			{acp.ToolCallUpdate{Status: &completed}, "mj_send_message Fix auth bug"},
			{acp.ToolCallUpdate{Title: new("mj-agents.send_message")}, "mj_send_message Fix auth bug"},
			{acp.ToolCallUpdate{Status: new(acp.ToolCallStatusFailed)}, "mj_send_message 0e37f294"},
			{acp.ToolCallUpdate{Status: &completed}, "mj_send_message Fix auth bug"},
		}
		for i, step := range steps {
			u := step.update
			u.ToolCallID = call.ToolCallID
			UpdateToolCall(call, &u)
			ApplySessionUpdateToEntries(&entries, uint64(i+2), nil, acp.SessionUpdate{ToolCallUpdate: &u})
			p := ToolCallPresentation(call)
			if p.ToolKind != acp.ToolKindFetch || entries[0].ToolPresentation.ToolKind != acp.ToolKindFetch || p.Summary != step.want || !transcriptPresentationEqual(*entries[0].ToolPresentation, p) {
				t.Fatalf("%s step %d: live %+v vs stored %+v, want %q", name, i, entries[0].ToolPresentation, p, step.want)
			}
		}
	}
	// Replacing rawOutput with {} falls back to an earlier titled content block,
	// and replacing content with plain text falls back to the input ID.
	call := newTranscriptTestCall("id2", "mj-agents.send_message").kind(acp.ToolKindFetch).rawInput(`{"session_id":"0e37f2940123"}`).build()
	var entries []core.ChatEntry
	ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{ToolCall: call})
	for i, step := range []struct {
		update acp.ToolCallUpdate
		want   string
	}{
		{acp.ToolCallUpdate{RawOutput: json.RawMessage(`{"session_title":"FromRaw"}`)}, "mj_send_message FromRaw"},
		{acp.ToolCallUpdate{Content: sendMessageContent(`{"session_title":"FromContent"}`)}, "mj_send_message FromRaw"},
		{acp.ToolCallUpdate{RawOutput: json.RawMessage(`{}`)}, "mj_send_message FromContent"},
		{acp.ToolCallUpdate{Content: sendMessageContent("plain")}, "mj_send_message 0e37f294"},
	} {
		u := step.update
		u.ToolCallID = call.ToolCallID
		UpdateToolCall(call, &u)
		ApplySessionUpdateToEntries(&entries, uint64(i+2), nil, acp.SessionUpdate{ToolCallUpdate: &u})
		p := ToolCallPresentation(call)
		if p.Summary != step.want || !transcriptPresentationEqual(*entries[0].ToolPresentation, p) {
			t.Fatalf("fallback step %d: live %+v vs stored %+v, want %q", i, entries[0].ToolPresentation, p, step.want)
		}
	}
}

func TestMjolnirSubscribeSummary(t *testing.T) {
	const result = `{"number":42,"title":"Fix crash"}`
	const want = "mj_gh_subscribe #42 (Fix crash)"
	for _, output := range []string{result, `{"structuredContent":` + result + `}`, `{"result":{"content":[{"type":"text","text":"{\"number\":42,\"title\":\"Fix crash\"}"}]}}`} {
		call := newTranscriptTestCall("id", "mj-util.gh_subscribe").rawInput(`{"target":"42"}`).rawOutput(output).build()
		if p := ToolCallPresentation(call); p.Summary != want || p.SourceKind != core.ToolSummarySourceKindRawOutput {
			t.Errorf("%s: %+v", output, p)
		}
	}
	for _, tc := range []struct{ input, output, want string }{
		{`{"target":"42"}`, `{"owner":"BrokkAi","repo":"mjolnir","number":42,"title":"Fix crash"}`, "mj_gh_subscribe BrokkAi/mjolnir#42 (Fix crash)"},
		{`{"target":"BrokkAi/other#42"}`, result, "mj_gh_subscribe BrokkAi/other#42 (Fix crash)"},
		{`{"target":"https://github.com/BrokkAi/other/pull/42"}`, result, "mj_gh_subscribe BrokkAi/other#42 (Fix crash)"},
		{`{"target":"BrokkAi/other#99"}`, result, "mj_gh_subscribe #42 (Fix crash)"},
		{`{"target":"42"}`, `{"owner":"bad owner","repo":"mjolnir","number":42,"title":"Fix crash"}`, "mj_gh_subscribe #42 (Fix crash)"},
	} {
		call := newTranscriptTestCall("id", "mj-util.gh_subscribe").rawInput(tc.input).rawOutput(tc.output).build()
		if p := ToolCallPresentation(call); p.Summary != tc.want || p.SourceKind != core.ToolSummarySourceKindRawOutput {
			t.Errorf("%s / %s: got %+v, want %q", tc.input, tc.output, p, tc.want)
		}
	}
	for _, output := range []string{`{"query":"open"}`, `{"number":42,"title":""}`, `{"number":42,"title":"ghp_123456789012345678901234567890123456"}`, `{"number":0,"title":"Bad"}`, `{"number":1.5,"title":"Bad"}`, `{"number":1e30,"title":"Bad"}`} {
		call := newTranscriptTestCall("id", "mj-util.gh_subscribe").rawInput(`{"target":"42"}`).rawOutput(output).build()
		if p := ToolCallPresentation(call); p.Summary != "mj_gh_subscribe #42" {
			t.Errorf("%s: %+v", output, p)
		}
	}
	completed := acp.ToolCallStatusCompleted
	for name, update := range map[string]acp.ToolCallUpdate{
		"content":    {Content: sendMessageContent(result), Status: &completed},
		"raw output": {RawOutput: json.RawMessage(result), Status: &completed},
	} {
		call := newTranscriptTestCall("id", "mj-util.gh_subscribe").kind(acp.ToolKindFetch).rawInput(`{"target":"42"}`).build()
		var entries []core.ChatEntry
		ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{ToolCall: call})
		steps := []struct {
			update acp.ToolCallUpdate
			want   string
		}{
			{update, want},
			{acp.ToolCallUpdate{Status: &completed}, want},
			{acp.ToolCallUpdate{Title: new("mj-util.gh_subscribe ")}, want},
			{acp.ToolCallUpdate{Status: new(acp.ToolCallStatusFailed)}, "mj_gh_subscribe #42"},
		}
		for i, step := range steps {
			u := step.update
			u.ToolCallID = call.ToolCallID
			if (i == 0 || i == 3) && !ToolCallUpdateChangesPresentation(call, &u) {
				t.Fatalf("%s step %d: missed presentation change", name, i)
			}
			UpdateToolCall(call, &u)
			ApplySessionUpdateToEntries(&entries, uint64(i+2), nil, acp.SessionUpdate{ToolCallUpdate: &u})
			p := ToolCallPresentation(call)
			if p.ToolKind != acp.ToolKindFetch || entries[0].ToolPresentation.ToolKind != acp.ToolKindFetch || p.Summary != step.want || !transcriptPresentationEqual(*entries[0].ToolPresentation, p) {
				t.Fatalf("%s step %d: live %+v vs stored %+v, want %q", name, i, entries[0].ToolPresentation, p, step.want)
			}
		}
	}
}

func TestMjolnirSubscribeRetention(t *testing.T) {
	const result = `{"number":42,"title":"Fix crash"}`
	for name, contentOnly := range map[string]bool{"raw output": false, "content only": true} {
		call := newTranscriptTestCall("id", "mj-util.gh_subscribe").rawInput(`{"target":"42"}`).status(acp.ToolCallStatusCompleted).build()
		if contentOnly {
			call.Content = sendMessageContent(result)
		} else {
			call.RawOutput = json.RawMessage(result)
		}
		body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, call))})
		enrichSettledToolAt(&body, 0, 0)
		const want = "mj_gh_subscribe #42 (Fix crash)"
		if p := body.(core.TranscriptBodyTool).Presentation; p.Summary != want || p.CommandPreview != nil || p.ErrorSnippet != nil {
			t.Fatalf("%s: %+v", name, p)
		}
		if core.TranscriptBodyIsLegacyCompactedTool(body) {
			t.Fatalf("%s: uncompacted call flagged as legacy compacted", name)
		}
		if !CompactToolCallForRetention(&body) {
			t.Fatalf("%s: not compacted", name)
		}
		tool := body.(core.TranscriptBodyTool)
		stored, err := tool.Call.Decode()
		if err != nil {
			t.Fatal(err)
		}
		tool.Presentation.SummaryVersion--
		if p := MaterializedToolCallPresentation(tool.Presentation, &stored); p.Summary != want {
			t.Fatalf("%s: %+v", name, p)
		}
	}
}

func TestMessageNamesAfterRetention(t *testing.T) {
	for _, tc := range []struct{ name, input, output, suffix string }{
		{"single", `{"session_id":"0e37f2940123","message":"private"}`, `{"session_title":"Original"}`, ""},
		{"mixed", `{"session_ids":["0e37f294","abcdef012345","123456789abc"],"message":"private"}`, `{"results":[{"accepted":true,"session_id":"0e37f2940123","session_title":"Original"},{"accepted":false,"session_title":"Refused","error":"failed"},{"accepted":true,"session_id":"123456789abc"}]}`, ", abcdef01 +1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := strings.Replace(tc.input, "private", strings.Repeat("private", 700), 1)
			call := newTranscriptTestCall("x", "mj-agents.send_message").rawInput(input).status(acp.ToolCallStatusCompleted).build()
			call.RawOutput = json.RawMessage(tc.output)
			body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, call))})
			enrichSettledToolAt(&body, 0, 0)
			if !CompactToolCallForRetention(&body) {
				t.Fatal("not compacted")
			}
			stored := actionJSON(t, core.TranscriptItem{Body: body})
			if strings.Contains(string(stored), "private") {
				t.Fatal("compaction kept the message body")
			}
			item := new(core.TranscriptItem)
			if err := json.Unmarshal(stored, item); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"First", "Second"} {
				item = WithMessageNames(item, func(id string, _ int) string {
					if id != "0e37f2940123" {
						t.Fatalf("unexpected lookup %q", id)
					}
					return name
				})
				if got, want := item.Body.(core.TranscriptBodyTool).Presentation.Summary, "mj_send_message "+name+tc.suffix; got != want {
					t.Fatalf("got %q, want %q", got, want)
				}
			}
		})
	}
}

func TestMessageNamesRefusalWithoutOutputID(t *testing.T) {
	call := newTranscriptTestCall("x", "mj-agents.send_message").rawInput(`{"session_ids":["abcdef012345","0e37f2940123"]}`).status(acp.ToolCallStatusCompleted).build()
	call.RawOutput = json.RawMessage(`{"results":[{"accepted":false,"session_title":"Refused","error":"failed"},{"accepted":true}]}`)
	body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, call))})
	enrichSettledToolAt(&body, 0, 0)
	if got := body.(core.TranscriptBodyTool).Presentation.Summary; strings.Contains(got, "Refused") {
		t.Fatal(got)
	}
	for _, trimmed := range []bool{false, true} {
		if trimmed && !CompactToolCallForRetention(&body) {
			t.Fatal("not compacted")
		}
		item := WithMessageNames(&core.TranscriptItem{Body: body}, func(id string, _ int) string {
			if id != "0e37f2940123" {
				t.Fatalf("unexpected lookup %q", id)
			}
			return "Live"
		})
		if got := item.Body.(core.TranscriptBodyTool).Presentation.Summary; got != "mj_send_message abcdef01, Live" {
			t.Fatal(got)
		}
	}
}

// A harness can deliver the result before identifying the MCP tool (#3197).
func TestMjolnirResultBeforeIdentity(t *testing.T) {
	for _, tc := range []struct{ name, server, tool, result, want string }{
		{"single", "mj-agents", "send_message", `{"session_title":"Fix auth"}`, "mj_send_message Fix auth"},
		{"batch", "mj-agents", "send_message", `{"results":[{"session_title":"Auth"},{"session_title":"Docs"}]}`, "mj_send_message Auth, Docs"},
		{"subscribe", "mj-util", "gh_subscribe", `{"number":42,"title":"Fix crash"}`, "mj_gh_subscribe #42 (Fix crash)"},
	} {
		identities := map[string]acp.ToolCallUpdate{
			"name":  {Name: new("mcp__" + tc.server + "__" + tc.tool)},
			"title": {Title: new(tc.server + "." + tc.tool)},
			"rawInput": {RawInput: actionJSON(t, map[string]any{
				"server": strings.ReplaceAll(tc.server, "-", "_"), "tool": tc.tool, "arguments": map[string]any{},
			})},
		}
		for channel, result := range map[string]acp.ToolCallUpdate{
			"rawOutput": {RawOutput: json.RawMessage(tc.result)},
			"content":   {Content: sendMessageContent(tc.result)},
		} {
			for field, identity := range identities {
				t.Run(tc.name+"/"+channel+"/"+field, func(t *testing.T) {
					for _, delivery := range []string{"initial", "update"} {
						call := newTranscriptTestCall("id", "Remote").kind(acp.ToolKindFetch).status(acp.ToolCallStatusPending).build()
						var entries []core.ChatEntry
						updates := []acp.ToolCallUpdate{result, identity}
						if delivery == "initial" {
							call.RawOutput, call.Content = result.RawOutput, result.Content
							updates = updates[1:]
						}
						ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{ToolCall: call})
						for i, u := range updates {
							u.ToolCallID = call.ToolCallID
							UpdateToolCall(call, &u)
							ApplySessionUpdateToEntries(&entries, uint64(i+2), nil, acp.SessionUpdate{ToolCallUpdate: &u})
						}
						p := ToolCallPresentation(call)
						live := entries[0].ToolPresentation
						if p.Summary != tc.want || p.SourceKind != core.ToolSummarySourceKindRawOutput || !transcriptPresentationEqual(*live, p) {
							t.Errorf("%s: live %+v vs stored %+v, want %q", delivery, live, p, tc.want)
						}
					}
				})
			}
		}
	}
}

func TestMjolnirResultOrderParity(t *testing.T) {
	raw := acp.ToolCallUpdate{RawOutput: json.RawMessage(`{"session_title":"Private raw","number":42,"title":"Private issue"}`)}
	content := acp.ToolCallUpdate{Content: sendMessageContent(`{"session_title":"Private content","number":43,"title":"Private PR"}`)}
	clearRaw := acp.ToolCallUpdate{RawOutput: json.RawMessage("null")}
	clearContent := acp.ToolCallUpdate{Content: []acp.ToolCallContent{}}
	failed := acp.ToolCallUpdate{Status: new(acp.ToolCallStatusFailed)}
	completed := acp.ToolCallUpdate{Status: new(acp.ToolCallStatusCompleted)}
	message := acp.ToolCallUpdate{Title: new("mcp__mj_agents__send_message")}
	subscribe := acp.ToolCallUpdate{Title: new("mcp__mj_util__gh_subscribe")}
	bash := acp.ToolCallUpdate{Title: new("Bash")}

	for name, steps := range map[string][]acp.ToolCallUpdate{
		"failure before identity":    {raw, failed, message, completed},
		"output during failure":      {failed, content, subscribe, completed},
		"correction before identity": {failed, raw, completed, subscribe},
		"replace during failure":     {content, raw, failed, clearRaw, message, completed, clearContent},
		"clear both before identity": {content, raw, clearContent, clearRaw, message},
		"initial failure":            {{Title: message.Title, Status: failed.Status, RawOutput: raw.RawOutput}, completed},
		"failure with identity":      {content, {Title: subscribe.Title, Status: failed.Status}, completed},
		"output with identity":       {content, {Title: message.Title, Status: failed.Status, RawOutput: raw.RawOutput}, completed},
		"switch tools":               {raw, content, message, subscribe, clearRaw, message, clearContent},
		"foreign name":               {{Name: new("OtherTool")}, content, {Name: new("mcp__mj-agents__send_message")}},
		"foreign envelope":           {raw, {RawInput: json.RawMessage(`{"server":"foreign","tool":"send_message"}`)}, message},
		"foreign title":              {raw, {Title: new("mcp__github__create_issue")}, subscribe},
		"agent prefix":               {{Title: new("mcp__mj_agents__")}, raw, message},
		"utility prefix":             {{Title: new("mcp__mj_util__")}, content, subscribe},
		"other tools":                {{Title: new("Read")}, raw, content, {Title: new("Run Bash [completed]")}, {Title: new("mj-agents.list_agents")}},
		"execute":                    {{Kind: new(acp.ToolKindExecute)}, bash, raw, message, bash},
	} {
		t.Run(name, func(t *testing.T) {
			call := newTranscriptTestCall("id", "").build()
			var entries []core.ChatEntry
			for i, step := range steps {
				step.ToolCallID = call.ToolCallID
				UpdateToolCall(call, &step)
				update := acp.SessionUpdate{ToolCallUpdate: &step}
				if i == 0 {
					update = acp.SessionUpdate{ToolCall: call}
				}
				ApplySessionUpdateToEntries(&entries, uint64(i+1), nil, update)
				live := entries[0].ToolPresentation
				if !callUsesMjolnirOutput(call) || toolCallStatus(call) == acp.ToolCallStatusFailed {
					if strings.Contains(*entries[0].ToolSummary, "Private") || strings.Contains(live.Source.Text(), "Private") {
						t.Fatalf("step %d exposed a result: %q, %q", i, *entries[0].ToolSummary, live.Source.Text())
					}
				}
				if p := ToolCallPresentation(call); *entries[0].ToolSummary != p.Summary || !transcriptPresentationEqual(*live, p) {
					t.Fatalf("step %d: live %q (%s), stored %q (%s)", i, *entries[0].ToolSummary, live.SourceKind, p.Summary, p.SourceKind)
				}
			}
		})
	}
}
