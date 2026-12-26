package transcript

import (
	"encoding/json"
	"testing"

	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func ghTestCall(command any) *acp.ToolCall {
	return newTranscriptTestCall("id", "Bash").kind(acp.ToolKindExecute).rawInput(map[string]any{"command": command}).build()
}

func TestGHItemArgumentSummary(t *testing.T) {
	for command, want := range map[string]string{
		"gh issue view 42": "gh issue view #42",
		"gh -Ro/r issue edit --title 7 --add-label=tag o/r#42":         "gh issue edit #42",
		"gh pr review --approve -- '12'":                               "gh pr review #12",
		"gh pr review --comment 12":                                    "gh pr review #12",
		"gh pr review -c 12":                                           "gh pr review #12",
		"gh issue close -c 99 42":                                      "gh issue close #42",
		"gh issue close -r completed 42":                               "gh issue close #42",
		"gh pr merge -m 42":                                            "gh pr merge #42",
		"gh pr merge -r 42":                                            "gh pr merge #42",
		"gh pr edit -m v2 42":                                          "gh pr edit #42",
		"gh pr edit -r alice 42":                                       "gh pr edit #42",
		"gh pr edit -a alice 42":                                       "gh pr edit #42",
		"gh pr diff --color 8 --patch https://github.com/o/r/pull/123": "gh pr diff #123",
		"gh issue comment -b42 -R o/r 9":                               "gh issue comment #9",
		"gh pr view --json number,title -q.number 7":                   "gh pr view #7",
		"gh issue list --limit 8":                                      "gh issue list",
		"gh pr create --draft":                                         "gh pr create",
		"gh issue view --limit 8":                                      "gh issue view",
		"gh pr checkout branch 12":                                     "gh pr checkout",
		"gh issue view $number 8":                                      "gh issue view",
		"gh issue view 9223372036854775808":                            "gh issue view",
	} {
		if p := ToolCallPresentation(ghTestCall(command)); p.Summary != want {
			t.Errorf("%s: %q want %q", command, p.Summary, want)
		}
	}
}

func TestGHOutputSummary(t *testing.T) {
	const url = `"https://github.com/o/r/issues/17"`
	for _, tc := range []struct{ command, output, want string }{
		{"gh issue view 42", `{"title":"Fix","number":42}`, "gh issue view #42 (Fix)"},
		{"gh issue view 42 --json title", `{"title":"Fix"}`, "gh issue view #42 (Fix)"},
		{"gh pr view", `{"stdout":"title:\tFix\nnumber:\t8\n"}`, "gh pr view #8 (Fix)"},
		{"gh pr view", `{"output":"{\"number\":8,\"title\":\"Fix\"}"}`, "gh pr view #8 (Fix)"},
		{"gh issue create --title 'New issue'", url, "gh issue create #17 (New issue)"},
		{"gh issue create -b 123 -tNew", url, "gh issue create #17 (New)"},
		{"gh issue create --title Draft --title Final --body Details", url, "gh issue create #17 (Final)"},
		{"gh issue create -t Old --title=New", url, "gh issue create #17 (New)"},
		{"gh issue create --title Old -tNew", url, "gh issue create #17 (New)"},
		{`gh issue create --title Old --title "$new"`, url, "gh issue create #17"},
		{`gh issue create --title Old --title="$new"`, url, "gh issue create #17"},
		{`gh issue create --body "$body" --title Real`, url, "gh issue create #17 (Real)"},
		{"gh issue create --body '-t Fake' --title Real", url, "gh issue create #17 (Real)"},
		{"gh issue create --title Draft -- -t Ignored", url, "gh issue create #17 (Draft)"},
		{"gh issue create --title=New", url, "gh issue create #17 (New)"},
		{"gh issue create -t \"$title\"", url, "gh issue create #17"},
		{"gh pr create --draft -t New", `{"text":"created\nhttps://github.com/o/r/pull/5\n"}`, "gh pr create #5 (New)"},
	} {
		call := ghTestCall(tc.command)
		call.RawOutput = json.RawMessage(tc.output)
		p := ToolCallPresentation(call)
		if p.Summary != tc.want || p.Source.Text() != tc.command || p.SourceKind != core.ToolSummarySourceKindRawOutput {
			t.Errorf("%s: %+v want %q", tc.command, p, tc.want)
		}
	}
	for _, cmd := range []string{"gh pr create", "gh issue view 1", "gh issue create | cat", "gh issue create && true", "gh issue create > out", "! gh issue create", "gh issue create &", "gh issue create; true", "gh issue list"} {
		call := ghTestCall(cmd)
		call.RawOutput = json.RawMessage(url)
		if p := ToolCallPresentation(call); p.SourceKind == core.ToolSummarySourceKindRawOutput {
			t.Errorf("%s: %+v", cmd, p)
		}
	}
	for _, output := range []string{`{"title":"ghp_123456789012345678901234567890123456"}`, `{"number":42}`, `{"title":"Other","number":8}`, `"not a title"`} {
		call := ghTestCall("gh issue view 42")
		call.RawOutput = json.RawMessage(output)
		if p := ToolCallPresentation(call); p.Summary != "gh issue view #42" || p.SourceKind != core.ToolSummarySourceKindRawInput {
			t.Fatal(p)
		}
	}
	for _, cmd := range []string{
		"gh issue view 42 --json milestone --jq .milestone",
		`gh issue view 42 --jq="$expr"`,
		"gh issue view 42 -q .milestone",
		"gh issue view 42 --template '{{.title}}'",
		"FOO=$(echo hi) gh issue view 42",
	} {
		call := ghTestCall(cmd)
		call.RawOutput = json.RawMessage(`{"title":"Wrong","number":42}`)
		if p := ToolCallPresentation(call); p.SourceKind == core.ToolSummarySourceKindRawOutput {
			t.Errorf("%s: unexpectedly read output: %+v", cmd, p)
		}
	}
}

func TestGHOutputDoesNotStickAcrossCommandChange(t *testing.T) {
	call := ghTestCall("gh issue view 42")
	var entries []core.ChatEntry
	ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{ToolCall: call})
	first := acp.ToolCallUpdate{ToolCallID: call.ToolCallID, RawOutput: json.RawMessage(`{"title":"Old"}`)}
	UpdateToolCall(call, &first)
	ApplySessionUpdateToEntries(&entries, 2, nil, acp.SessionUpdate{ToolCallUpdate: &first})
	if got := entries[0].ToolPresentation.Summary; got != "gh issue view #42 (Old)" {
		t.Fatalf("after output: %q", got)
	}
	second := acp.ToolCallUpdate{ToolCallID: call.ToolCallID, RawInput: json.RawMessage(`{"command":"gh issue view 99"}`)}
	ApplySessionUpdateToEntries(&entries, 3, nil, acp.SessionUpdate{ToolCallUpdate: &second})
	if got := entries[0].ToolPresentation.Summary; got != "gh issue view #99" {
		t.Fatalf("after command change: %q", got)
	}
}

func TestGHOutputParity(t *testing.T) {
	const result = `{"title":"Fix"}`
	for _, update := range []acp.ToolCallUpdate{{RawOutput: json.RawMessage(result)}, {Content: sendMessageContent(result)}} {
		call := ghTestCall([]string{"gh", "--repo", "o/r", "pr", "view", "8"})
		checkResultParity(t, call, update, "gh pr view #8 (Fix)", "gh pr view #8")
	}
}

func checkResultParity(t *testing.T, call *acp.ToolCall, result acp.ToolCallUpdate, want, fallback string) {
	t.Helper()
	var entries []core.ChatEntry
	ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{ToolCall: call})
	originalKind := toolCallKind(call)
	for i, u := range []acp.ToolCallUpdate{result, {Status: new(acp.ToolCallStatusCompleted)}, {Title: new(call.Title + " ")}, {Status: new(acp.ToolCallStatusFailed)}} {
		u.ToolCallID = call.ToolCallID
		if (i == 0 || i == 3) && !ToolCallUpdateChangesPresentation(call, &u) {
			t.Fatalf("missed update %d", i)
		}
		UpdateToolCall(call, &u)
		ApplySessionUpdateToEntries(&entries, uint64(i+2), nil, acp.SessionUpdate{ToolCallUpdate: &u})
		p := ToolCallPresentation(call)
		if i == 3 {
			want = fallback
		}
		live := entries[0].ToolPresentation
		if p.Summary != want || p.ToolKind != originalKind || live.ToolKind != originalKind || !transcriptPresentationEqual(*live, p) {
			t.Fatalf("step %d: live %+v stored %+v want %s", i, live, p, want)
		}
		if i == 0 {
			p.SummaryVersion--
			p.Summary = "stale"
			if got := MaterializedToolCallPresentation(&p, call); got.Summary != want {
				t.Fatal(got)
			}
		}
	}
}

func TestGHOutputRetention(t *testing.T) {
	call := ghTestCall("gh issue view 42")
	call.Content = sendMessageContent("title:\tFix crash")
	call.Status = new(acp.ToolCallStatusCompleted)
	body := core.TranscriptBody(core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(actionJSON(t, call))})
	enrichSettledToolAt(&body, 0, 0)
	if !CompactToolCallForRetention(&body) {
		t.Fatal("not compacted")
	}
	tool := body.(core.TranscriptBodyTool)
	stored, err := tool.Call.Decode()
	if err != nil {
		t.Fatal(err)
	}
	tool.Presentation.SummaryVersion--
	if p := MaterializedToolCallPresentation(tool.Presentation, &stored); p.Summary != "gh issue view #42 (Fix crash)" || p.SourceKind != core.ToolSummarySourceKindRawOutput {
		t.Fatal(p)
	}
}

func TestGHWrappedOutputParity(t *testing.T) {
	for _, command := range []any{
		[]string{"gh", "issue", "view", "42"},
		[]string{"/bin/bash", "-lc", "gh issue view 42"},
		"bash -lc 'gh issue view 42'",
	} {
		update := acp.ToolCallUpdate{RawOutput: json.RawMessage(`{"title":"Fix"}`)}
		checkResultParity(t, ghTestCall(command), update, "gh issue view #42 (Fix)", "gh issue view #42")
	}
	for _, script := range []string{"gh issue view 42 | cat", "gh issue view 42 > out", "X=1 gh issue view 42"} {
		for _, command := range []any{[]string{"/bin/bash", "-lc", script}, "bash -lc '" + script + "'"} {
			if callUsesOutput(ghTestCall(command)) {
				t.Errorf("accepted %v", command)
			}
		}
	}
	if p := ToolCallPresentation(ghTestCall(`gh issue comment -b "$msg" 42`)); p.Summary != "gh issue comment #42" {
		t.Fatal(p)
	}
}

func TestGHTerminalProjection(t *testing.T) {
	for _, tc := range []struct{ command, output, want string }{
		{"gh issue view 42", `{"title":"Fix"}`, "gh issue view #42 (Fix)"},
		{"gh issue create -t New", "https://github.com/o/r/issues/17", "gh issue create #17 (New)"},
	} {
		call := projectionToolCall(schema.ToolCall{
			ToolCallID: "id", Title: "Bash", Kind: new(schema.ToolKindExecute),
			RawInput: ghTestCall(tc.command).RawInput,
			Content: []schema.ToolCallContent{{
				Kind:     schema.ToolCallContentKindTerminal,
				Terminal: &schema.Terminal{TerminalID: "term"},
			}},
		})
		output := core.RelayObservationTerminalOutput{TerminalID: "term", Output: tc.output}
		for _, events := range [][]core.RelayObservation{{call, output}, {output, call}} {
			session := core.MaterializedSessionEmpty("s")
			for _, event := range events {
				projectionApplyObservation(t, &session, event)
			}
			check := func(want string) {
				t.Helper()
				body := session.Transcript[0].Body.(core.TranscriptBodyTool)
				if body.Presentation == nil || body.Presentation.Summary != want {
					t.Fatalf("%s: got %+v, want %s", tc.command, body.Presentation, want)
				}
			}
			check(tc.want)
			if tc.command != "gh issue view 42" {
				continue
			}
			late := core.RelayObservationTerminalOutput{TerminalID: "term", Output: `{"title":"Changed"}`}
			projectionApplyObservation(t, &session, late)
			check("gh issue view #42 (Changed)")
			late.ExitCode = new(uint32(1))
			projectionApplyObservation(t, &session, late)
			check("gh issue view #42")
			late.ExitCode, late.Truncated = nil, true
			projectionApplyObservation(t, &session, late)
			check("gh issue view #42")
			projectionApplyObservation(t, &session, output)
			projectionApplyObservation(t, &session, projectionToolCallUpdate(schema.ToolCallUpdate{
				ToolCallID: "id", Status: projectionStatus(schema.ToolCallStatusCompleted),
			}))
			body := session.Transcript[0].Body
			enrichSettledToolAt(&body, 0, 0)
			if !CompactToolCallForRetention(&body) || body.(core.TranscriptBodyTool).Presentation.Summary != tc.want {
				t.Fatalf("compacted: %+v", body)
			}
		}
	}
}

func TestGHReloadParkedTerminalAndObserveReplacement(t *testing.T) {
	session := core.MaterializedSessionEmpty("s")
	call := ghTestCall("gh issue view 42")
	call.Content = []acp.ToolCallContent{{
		Kind:     acp.ToolCallContentKindTerminal,
		Terminal: &acp.Terminal{TerminalID: "term"},
	}}
	record := core.TerminalOutputRecord{TerminalID: "term", Output: core.NewPackedText(`{"title":"Fix"}`)}
	session.Transcript = []*core.TranscriptItem{
		{StableID: "terminal:term", Position: 1, Body: core.TranscriptBodyTerminalOutputOf(record)},
		{StableID: "tool:id", Position: 2, Body: core.TranscriptBodyTool{
			Call:         core.OpaqueToolCallFromValue(actionJSON(t, call)),
			TerminalRefs: []string{"term"},
			Presentation: &core.ToolCallPresentation{SummaryVersion: 18, Summary: "stale", SourceKind: core.ToolSummarySourceKindRawOutput},
		}},
	}
	summary := TranscriptSummaryFromMaterialized(&session)
	check := func(want string) {
		t.Helper()
		if name, _ := transcriptGetString(summary.Entries[0].Tool, "name"); name != want {
			t.Fatalf("got %q, want %q", name, want)
		}
	}
	check("gh issue view #42 (Fix)")
	record.Output = core.NewPackedText(`{"title":"Changed"}`)
	summary.ObserveTerminal(&record)
	check("gh issue view #42 (Changed)")
	record.ExitCode = new(uint32(1))
	summary.ObserveTerminal(&record)
	check("gh issue view #42")
}
