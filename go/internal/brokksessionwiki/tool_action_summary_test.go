package brokksessionwiki

import (
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestFoldToolPartsCapturesActionTimesAndOutcome(t *testing.T) {
	callID := "call"
	started := time.UnixMilli(1000).UTC()
	settled := time.UnixMilli(1500).UTC()
	exit := int64(2)
	signal := "SIGTERM"
	session := &Session{Messages: []Message{
		NewToolCallMessage(&started, ToolCall{ID: &callID, Name: "execute", Args: jsonvalue.Object{{Key: "command", Value: "cargo test"}}}),
		NewToolResultMessage(&settled, ToolResult{CallID: &callID, Text: "failed", IsError: true, ExitCode: &exit, Signal: &signal}),
	}}
	FoldToolParts(session)
	summary := session.Messages[0].Tool.(*ToolEventSummary).Summary
	if summary.StartedAtMs == nil || *summary.StartedAtMs != 1000 || summary.DurationMs == nil || *summary.DurationMs != 500 ||
		summary.ExitCode == nil || *summary.ExitCode != 2 || summary.Signal == nil || *summary.Signal != signal || summary.StableID != callID {
		t.Fatalf("summary = %#v", summary)
	}
	if got := RenderSummary(&summary); got != "→ execute(cargo test) ⇒ error · 1 line — failed" {
		t.Fatalf("RenderSummary = %q", got)
	}

	zero := int64(0)
	session = &Session{Messages: []Message{
		NewToolCallMessage(&started, ToolCall{ID: &callID, Name: "execute", Args: jsonvalue.Object{}}),
		NewToolResultMessage(&settled, ToolResult{CallID: &callID, Text: "failed", IsError: true, DurationMs: &zero}),
	}}
	FoldToolParts(session)
	summary = session.Messages[0].Tool.(*ToolEventSummary).Summary
	if summary.DurationMs == nil || *summary.DurationMs != 0 {
		t.Fatalf("explicit zero duration = %v", summary.DurationMs)
	}
}

func TestFoldToolPartsKeepsPendingStartTime(t *testing.T) {
	started := time.UnixMilli(1000).UTC()
	session := &Session{Messages: []Message{NewToolCallMessage(&started, ToolCall{Name: "execute", Args: jsonvalue.Object{}})}}
	FoldToolParts(session)
	summary := session.Messages[0].Tool.(*ToolEventSummary).Summary
	if summary.StartedAtMs == nil || *summary.StartedAtMs != 1000 || summary.DurationMs != nil {
		t.Fatalf("summary = %#v", summary)
	}
}

func TestCodexOutputOutcomeIsScalarOnlyWhenUnambiguous(t *testing.T) {
	details := codexUnwrapOutputValueDetails(`{"output":"ok","metadata":{"exit_code":0,"duration_seconds":1.2}}`)
	if details.exitCode == nil || *details.exitCode != 0 || details.durationMs == nil || *details.durationMs != 1200 || details.isError {
		t.Fatalf("details = %#v", details)
	}
	multipart := []any{
		jsonvalue.Object{{Key: "text", Value: `{"output":"one","exit_code":1,"duration_seconds":1}`}},
		jsonvalue.Object{{Key: "text", Value: `{"output":"two","exit_code":2,"duration_seconds":2}`}},
	}
	details = codexUnwrapOutputValueDetails(multipart)
	if details.exitCode != nil || details.durationMs != nil || !details.isError || details.text != "one\ntwo" {
		t.Fatalf("multipart details = %#v", details)
	}
}

func TestCodexSeparateMjolnirServerFieldsUseIdentifierSummary(t *testing.T) {
	name := mjolnirQualifiedToolName("mj_memory", "search_history")
	if name != "mj-memory.search_history" {
		t.Fatalf("name = %q", name)
	}
	_, ok := mjolnirSummaryTool(name)
	if ok {
		t.Fatal("memory rendering changed from the existing generic FTS form")
	}
	parsed, ok := core.ParseMjolnirMCPTool(name)
	if !ok {
		t.Fatal("qualified memory name did not parse")
	}
	args := core.MjolnirSummaryArgs(parsed, jsonvalue.Object{{Key: "query", Value: "private"}, {Key: "session_id", Value: "abcdefgh-rest"}})
	if len(args) != 1 || args[0].Key != "session_id" {
		t.Fatalf("args = %#v", args)
	}
}

func TestNativeProtectedCallsNeverUseRawArgumentsAsPreview(t *testing.T) {
	for _, test := range []struct {
		name string
		args any
		want string
	}{
		{"mcp__mj-memory__search_history", jsonvalue.Object{{Key: "session_id", Value: "abcdefgh-rest"}, {Key: "query", Value: "private query"}}, "abcdefgh"},
		{"mcp__mj-util__web_fetch", jsonvalue.Object{{Key: "url", Value: "https://example.invalid/private"}}, ""},
		{"mcp__mj-util__future_tool", jsonvalue.Object{{Key: "input", Value: "private body"}}, ""},
	} {
		session := &Session{Messages: []Message{NewToolCallMessage(nil, ToolCall{Name: test.name, Args: test.args})}}
		FoldToolParts(session)
		preview := session.Messages[0].Tool.(*ToolEventSummary).Summary.CommandPreview
		if preview != test.want {
			t.Errorf("%s preview = %q, want %q", test.name, preview, test.want)
		}
	}
}

func TestOrphanToolResultDropsNegativeDuration(t *testing.T) {
	negative := int64(-1)
	summary := summaryForOrphan(ToolResult{DurationMs: &negative})
	if summary.DurationMs != nil {
		t.Fatalf("duration = %v", *summary.DurationMs)
	}
}

func TestCodexMeasuredDurations(t *testing.T) {
	for text, want := range map[string]int64{"0.4": 400, "0": 0, "10": 10000} {
		d := codexUnwrapOutputValueDetails("Wall time: " + text + " seconds\nExit code: 0\nOutput:\nok")
		if d.durationMs == nil || *d.durationMs != want {
			t.Fatalf("%s: %#v", text, d.durationMs)
		}
	}
	d := codexUnwrapOutputValueDetails([]any{jsonvalue.Object{{Key: "text", Value: "Script completed\nWall time 0.2 seconds\nOutput:\n"}}, jsonvalue.Object{{Key: "text", Value: `{"output":"ok","wall_time_seconds":1.2}`}}})
	if d.durationMs == nil || *d.durationMs != 200 {
		t.Fatalf("multipart: %#v", d.durationMs)
	}
	d = codexUnwrapOutputValueDetails(`{"output":"ok","metadata":{"wall_time_seconds":1.2}}`)
	if d.durationMs == nil || *d.durationMs != 1200 {
		t.Fatalf("json: %#v", d.durationMs)
	}
}

func TestNativeActionPreviewRedactsBeforeClipping(t *testing.T) {
	secret := "sk-abcdef012345678901234567890123"
	args := jsonvalue.Object{{Key: "command", Value: strings.Repeat("x", 105) + " " + secret}}
	summary := summaryForCall(ToolCall{Name: "shell", Args: args}, nil, nil)
	if strings.Contains(summary.CommandPreview, "sk-abcdef") {
		t.Fatalf("preview = %q", summary.CommandPreview)
	}
}
