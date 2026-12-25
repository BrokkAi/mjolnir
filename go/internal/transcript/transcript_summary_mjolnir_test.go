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
