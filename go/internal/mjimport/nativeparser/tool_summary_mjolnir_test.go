package nativeparser

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// Mjolnir's own MCP tools render through the allowlist in every harness
// spelling: only the listed identifier fields appear, whatever else the
// call carried.
func TestMjolnirToolSummariesRenderAllowlistedIdentifiers(t *testing.T) {
	sentinels := []string{
		"SENTINEL-INSTRUCTIONS", "SENTINEL-MESSAGE", "SENTINEL-EVIDENCE",
		"SENTINEL-FINDING", "SENTINEL-REASON", "SENTINEL-HEADLINE",
		"SENTINEL-REPORT", "SENTINEL-ORACLE", "SENTINEL-UNKNOWN",
	}
	cases := []struct {
		server, tool, args, want string
	}{
		{core.SubagentMCPServer, "spawn_orchestrator",
			`{"task_name":"plan-x","target":"remote-1","repos":["r1","r2"],"instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-agents.spawn_orchestrator(plan-x, remote-1, r1, r2)"},
		{core.SubagentMCPServer, "spawn_worker",
			`{"task_name":"fix-parser","task_type":"straightforward","working_directory":"/repo/sub","instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-agents.spawn_worker(fix-parser, straightforward, /repo/sub)"},
		{core.SubagentMCPServer, "fetch",
			`{"session_id":"0123456789abcdef","path":"/tmp/out.txt","ls":true,"instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-agents.fetch(01234567, /tmp/out.txt, ls)"},
		{core.SubagentMCPServer, "fetch",
			`{"session_id":"0123456789abcdef","path":"/tmp/out.txt"}`,
			"mj-agents.fetch(01234567, /tmp/out.txt)"},
		{core.SubagentMCPServer, "read_remote",
			`{"session_id":"0123456789abcdef","path":"/repo/big.go","start_line":120,"end_line":240,"byte_offset":999999,"instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-agents.read_remote(01234567, /repo/big.go, 120, 240)"},
		{core.SubagentMCPServer, "read_remote",
			`{"session_id":"0123456789abcdef","path":"/repo/big.go","start_line":"120","byte_offset":999999}`,
			"mj-agents.read_remote(01234567, /repo/big.go)"},
		{core.SubagentMCPServer, "close",
			`{"child_session_id":"abcdef0123456789","instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-agents.close(abcdef01)"},
		{core.SubagentMCPServer, "append_decision_context",
			`{"decision_id":"dec-1","evidence":[{"type":"markdown","text":"SENTINEL-EVIDENCE"}]}`,
			"mj-agents.append_decision_context(dec-1)"},
		{core.SubagentMCPServer, "withdraw_decision",
			`{"decision_id":"dec-2","instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-agents.withdraw_decision(dec-2)"},
		{core.SubagentMCPServer, "list_agents",
			`{"instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-agents.list_agents()"},
		{core.SubagentMCPServer, "list_targets",
			`{"instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-agents.list_targets()"},
		{core.SubagentMCPServer, "propose_decision",
			`{"headline":"SENTINEL-HEADLINE","options":[{"label":"x"}]}`,
			"mj-agents.propose_decision()"},
		{core.SubagentMCPServer, "handback",
			`{"message":"SENTINEL-REPORT"}`,
			"mj-agents.handback()"},
		{core.SubagentMCPServer, "ask_oracle",
			`{"message":"SENTINEL-ORACLE"}`,
			"mj-agents.ask_oracle()"},
		{core.SubagentMCPServer, "bogus_tool",
			`{"message":"SENTINEL-UNKNOWN","path":"/sentinel-unknown"}`,
			"mj-agents.bogus_tool()"},
		{core.ReviewMCPServer, "request_review",
			`{"paths":["/repo/a","/repo/b"],"base":"default","instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-review.request_review(/repo/a, /repo/b, base=default)"},
		{core.ReviewMCPServer, "request_review",
			`{"paths":["/repo/a"]}`,
			"mj-review.request_review(/repo/a)"},
		{core.ReviewMCPServer, "set_baseline",
			`{"path":"/repo/a","commit":"abc1234","instructions":"SENTINEL-INSTRUCTIONS"}`,
			"mj-review.set_baseline(/repo/a, abc1234)"},
		{core.ReviewMCPServer, "override_review",
			`{"path":"/repo/a","overrides":[{"finding":"SENTINEL-FINDING","reason":"SENTINEL-REASON"},{"finding":"x","reason":"y"}]}`,
			"mj-review.override_review(/repo/a, 2 overrides)"},
		{core.ReviewMCPServer, "override_review",
			`{"overrides":[{"finding":"SENTINEL-FINDING","reason":"SENTINEL-REASON"}]}`,
			"mj-review.override_review(1 override)"},
		{core.ReviewMCPServer, "bogus_tool",
			`{"message":"SENTINEL-UNKNOWN"}`,
			"mj-review.bogus_tool()"},
	}
	for _, c := range cases {
		underscore := strings.ReplaceAll(c.server, "-", "_")
		spellings := []string{
			"mcp__" + c.server + "__" + c.tool,
			"mcp__" + underscore + "__" + c.tool,
			"mcp_" + c.server + "_" + c.tool,
			"mcp:" + c.server + "/" + c.tool,
			"mcp." + c.server + "." + c.tool,
			c.server + "_" + c.tool,
			c.server + "." + c.tool,
			underscore + "." + c.tool,
			"Run mcp_" + c.server + "_" + c.tool,
			"Run mcp__" + c.server + "__" + c.tool + " [in_progress]",
		}
		if c.tool != "bogus_tool" {
			// dsh-acp's spaced spelling resolves only known tools.
			spellings = append(spellings, "mcp  "+c.server+"  "+strings.ReplaceAll(c.tool, "_", " "))
		}
		for _, name := range spellings {
			summary := summaryOf(name, summaryJSON(t, c.args), summaryStrPtr("done"), summaryBoolPtr(false))
			want := "→ " + c.want + " ⇒ ok · 1 line"
			got := RenderSummary(&summary)
			if got != want {
				t.Errorf("%s %s: got %q, want %q", name, c.args, got, want)
			}
			for _, sentinel := range sentinels {
				if strings.Contains(got, sentinel) {
					t.Errorf("%s leaked %q: %q", name, sentinel, got)
				}
			}
			// The indexer stores the projection; rendering it again must
			// give the same line.
			if tool, ok := mjolnirSummaryTool(name); ok {
				projected := summary
				projected.Args = MjolnirSummaryArgs(tool, summary.Args)
				if again := RenderSummary(&projected); again != want {
					t.Errorf("%s projected: got %q, want %q", name, again, want)
				}
			}
		}
	}
}

// Private history queries stay out of summaries. Foreign calls keep their arguments.
func TestMemoryQueryIsWithheldFromSummary(t *testing.T) {
	summary := summaryOf("mcp__mj-memory__search_history", summaryJSON(t, `{"query":"zephyr"}`), summaryStrPtr("done"), summaryBoolPtr(false))
	if got, want := RenderSummary(&summary), "→ mj-memory.search_history() ⇒ ok · 1 line"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// A bare generic name is another server's tool until a harness
	// qualifies it: `fetch` without its server renders as it always has.
	summary = summaryOf("fetch", summaryJSON(t, `{"path":"/x"}`), summaryStrPtr("done"), summaryBoolPtr(false))
	if got, want := RenderSummary(&summary), "→ fetch(/x) ⇒ ok · 1 line"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// A foreign server's colliding tool name is not relabeled: only a
	// name carrying the mj-agents/mj-review server renders allowlisted.
	summary = summaryOf("request_review", summaryJSON(t, `{"paths":["/github/repo"],"base":"default"}`), summaryStrPtr("done"), summaryBoolPtr(false))
	if got, want := RenderSummary(&summary), "→ request_review(default) ⇒ ok · 1 line"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// dsh-acp's spaced spelling carries its path argument in the title;
	// the allowlist fields still come from the call's arguments.
	summary = summaryOf("mcp  mj-agents  fetch /repo/x", summaryJSON(t, `{"session_id":"0123456789abcdef","path":"/repo/x"}`), summaryStrPtr("done"), summaryBoolPtr(false))
	if got, want := RenderSummary(&summary), "→ mj-agents.fetch(01234567, /repo/x) ⇒ ok · 1 line"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSendMessageOutcomeRendersOnlyOnSuccess(t *testing.T) {
	args := `{"session_id":"0123456789abcdef","message":"SENTINEL-MESSAGE"}`
	accepted := `{"status":"accepted","via":"mailbox"}`
	cases := []struct {
		name, output string
		isError      bool
		want         string
	}{
		{"mcp__mj-agents__send_message", accepted, false,
			"→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 1 line"},
		{"mcp_mj-agents_send_message", "{\n  \"status\": \"accepted\",\n  \"via\": \"mailbox\"\n}", false,
			"→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 4 lines"},
		{"mj-agents.send_message", `{"content":[{"type":"text","text":"{\"status\":\"accepted\",\"via\":\"mailbox\"}"}],"isError":false}`, false,
			"→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 1 line"},
		{"mcp__mj_agents__send_message", `[{"type":"text","text":"{\"status\":\"accepted\",\"via\":\"mailbox\"}"}]`, false,
			"→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 1 line"},
		{"mcp__mj-agents__send_message", `{"structuredContent":{"status":"queued","via":"mailbox"}}`, false,
			"→ mj-agents.send_message(01234567, queued via mailbox) ⇒ ok · 1 line"},
		{"mcp__mj-agents__send_message", `{"result":{"content":[{"type":"text","text":"{\"status\":\"accepted\",\"via\":\"mailbox\"}"}]},"error":null}`, false,
			"→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 1 line"},
	}
	for _, c := range cases {
		summary := summaryOf(c.name, summaryJSON(t, args), summaryStrPtr(c.output), summaryBoolPtr(c.isError))
		if got := RenderSummary(&summary); got != c.want {
			t.Errorf("%s output %s: got %q, want %q", c.name, c.output, got, c.want)
		}
	}
	// `session_ids`: every id truncated, joined ahead of the outcome. A
	// per-recipient result list has no top-level status, so none renders;
	// a top-level status still does.
	multiArgs := `{"session_ids":["0123456789abcdef","fedcba9876543210"],"message":"SENTINEL-MESSAGE"}`
	perRecipient := `[{"session_id":"0123456789abcdef","status":"accepted","via":"mailbox"},{"session_id":"fedcba9876543210","status":"accepted","via":"mailbox"}]`
	multi := summaryOf("mcp__mj-agents__send_message", summaryJSON(t, multiArgs), summaryStrPtr(perRecipient), summaryBoolPtr(false))
	if got, want := RenderSummary(&multi), "→ mj-agents.send_message(01234567, fedcba98) ⇒ ok · 1 line"; got != want {
		t.Fatalf("session_ids per-recipient: got %q, want %q", got, want)
	}
	multiOK := summaryOf("mcp__mj-agents__send_message", summaryJSON(t, multiArgs), summaryStrPtr(accepted), summaryBoolPtr(false))
	if got, want := RenderSummary(&multiOK), "→ mj-agents.send_message(01234567, fedcba98, accepted via mailbox) ⇒ ok · 1 line"; got != want {
		t.Fatalf("session_ids top-level status: got %q, want %q", got, want)
	}
	// The outcome also reads the extracted Outcome, which is never
	// stored as output.
	byOutcome := ToolSummary{
		Name: "mcp__mj-agents__send_message", Args: summaryJSON(t, args),
		Outcome: "accepted via mailbox", IsError: summaryBoolPtr(false),
	}
	if got, want := RenderSummary(&byOutcome), "→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 0 lines"; got != want {
		t.Fatalf("Outcome outcome: got %q, want %q", got, want)
	}
	if _, ok := RenderOutput(&byOutcome, 100, 80); ok {
		t.Fatal("Outcome rendered as stored output")
	}
	// On error the outcome is absent, and the message body never appears.
	summary := summaryOf("mcp__mj-agents__send_message", summaryJSON(t, args), summaryStrPtr(accepted), summaryBoolPtr(true))
	got := RenderSummary(&summary)
	if strings.Contains(got, "accepted via mailbox") || strings.Contains(got, "SENTINEL-MESSAGE") {
		t.Fatalf("error line %q carries the outcome or the message", got)
	}
	pending := summaryOf("mcp__mj-agents__send_message", summaryJSON(t, args), nil, nil)
	if got, want := RenderSummary(&pending), "→ mj-agents.send_message(01234567) ⇒ pending"; got != want {
		t.Fatalf("pending: got %q, want %q", got, want)
	}
}

// A successful send_message names its recipients by session title when the
// result carries one; ids stay the fallback.
func TestSendMessageRendersRecipientSessionTitles(t *testing.T) {
	args := `{"session_id":"0123456789abcdef","message":"SENTINEL-MESSAGE"}`
	multiArgs := `{"session_ids":["0123456789abcdef","fedcba9876543210"],"message":"SENTINEL-MESSAGE"}`
	cases := []struct {
		name, args, output string
		isError            bool
		want               string
	}{
		{"mcp__mj-agents__send_message", args, `{"status":"accepted","via":"mailbox","session_title":"Fix auth bug"}`, false,
			"→ mj-agents.send_message(Fix auth bug, accepted via mailbox) ⇒ ok · 1 line"},
		{"mcp__mj-agents__send_message", args, `{"structuredContent":{"status":"queued","session_title":"Fix auth bug"}}`, false,
			"→ mj-agents.send_message(Fix auth bug, queued) ⇒ ok · 1 line"},
		{"mcp__mj-agents__send_message", multiArgs, `{"results":[{"session_id":"0123456789abcdef","session_title":"map-tests"},{"session_id":"fedcba9876543210","session_title":"fix-bug"}]}`, false,
			"→ mj-agents.send_message(map-tests, fix-bug) ⇒ ok · 1 line"},
		{"mcp__mj-agents__send_message", multiArgs, `{"results":[{"session_id":"0123456789abcdef","session_title":"map-tests"},{"session_id":"fedcba9876543210","error":"gone"}]}`, false,
			"→ mj-agents.send_message(map-tests, fedcba98) ⇒ ok · 1 line"},
		{"mcp__mj-agents__send_message", args, `{"status":"accepted","session_title":"token ghp_123456789012345678901234567890123456"}`, false,
			"→ mj-agents.send_message(01234567, accepted) ⇒ ok · 1 line"},
	}
	for _, c := range cases {
		summary := summaryOf(c.name, summaryJSON(t, c.args), summaryStrPtr(c.output), summaryBoolPtr(c.isError))
		got := RenderSummary(&summary)
		if strings.Contains(got, "SENTINEL-MESSAGE") || strings.Contains(got, "ghp_") {
			t.Errorf("output %s leaked: %q", c.output, got)
		}
		if got != c.want {
			t.Errorf("output %s: got %q, want %q", c.output, got, c.want)
		}
	}
	// A failed call has no recipient names: its own ids render.
	failed := summaryOf("mcp__mj-agents__send_message", summaryJSON(t, args), summaryStrPtr(`{"session_title":"Fix auth bug"}`), summaryBoolPtr(true))
	if names, ok := sendMessageRecipientNames(&failed); ok {
		t.Errorf("failed call named recipients %q", names)
	}
}

func TestMjolnirToolSummaryCapsLongIdentifiers(t *testing.T) {
	args := `{"task_name":"` + strings.Repeat("x", 200) + `","working_directory":"` + strings.Repeat("y", 200) + `","instructions":"SENTINEL-INSTRUCTIONS"}`
	summary := summaryOf("mcp__mj-agents__spawn_worker", summaryJSON(t, args), summaryStrPtr("done"), summaryBoolPtr(false))
	got := RenderSummary(&summary)
	head, _, _ := strings.Cut(got, " ⇒")
	if n := utf8.RuneCountInString(head); n > 160 {
		t.Fatalf("head is %d chars: %q", n, got)
	}
	if strings.Contains(got, "SENTINEL-INSTRUCTIONS") {
		t.Fatalf("leaked instructions: %q", got)
	}
}

func TestImportedMjolnirPresentation(t *testing.T) {
	input := prepareInput("spawn_worker", []byte(`{"server":"mj_agents","tool":"spawn_worker","arguments":{"task_name":"map-mcp","instructions":"private"}}`))
	p := input.presentation
	if !input.protected || input.title != "mj-agents.spawn_worker" || p.Summary != "mj_spawn_worker map-mcp" || p.Source.Len() != 0 || !p.DetailTrimmed || p.CommandPreview != nil || len(p.RetainedParams) == 0 {
		t.Fatalf("imported %+v", input)
	}
	dsh := ToolSummary{Name: "mcp  mj-agents  read remote /repo/big.go", Args: summaryJSON(t, `{"path":"/repo/big.go"}`)}
	body, err := dsh.CompactNativeTool(0)
	if err != nil {
		t.Fatal(err)
	}
	call, err := body.Call.Decode()
	if err != nil || call.Title != "mj-agents.read_remote" || body.Presentation.SourceKind != core.ToolSummarySourceKindRawInput {
		t.Fatalf("dsh imported call=%+v pres=%+v err=%v", call, body.Presentation, err)
	}
	body.Presentation.SummaryVersion--
	if got := transcript.MaterializedToolCallPresentation(body.Presentation, &call); got.Summary != "mj_read_remote big.go" {
		t.Fatalf("dsh imported after bump: %+v", got)
	}
	bad := prepareInput("Remote", []byte(`{"server":"mj_memory","tool":123,"path":"private.txt"}`))
	if !bad.protected || bad.title != "mj-memory.unknown" || bad.presentation.Summary != "mj_unknown" || bad.presentation.CommandPreview != nil {
		t.Fatalf("bad imported envelope: %+v", bad)
	}
}
