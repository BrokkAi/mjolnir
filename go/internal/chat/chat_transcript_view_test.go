// Tests of mj-chat/src/chat/transcript.rs (mj-chat/src/chat/transcript/tests.rs),
// continued: terminal output, browser projection, selection, scrollbar and
// link routing.

package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func TestMaterializedTerminalContentRendersOutputAndExitSummary(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-terminal")
	session.AppliedEventOrdinal = 1
	session.AppliedEventDigest = strings.Repeat("a", 64)
	session.Transcript = []*core.TranscriptItem{{
		StableID:        "tool:bash",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body: core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(json.RawMessage(
				`{"toolCallId":"bash","title":"Bash","status":"completed","content":[{"type":"terminal","terminalId":"term-1"}]}`,
			)),
			TerminalOutputs: []core.TerminalOutputRecord{{
				TerminalID: "term-1",
				// Colored output from a real build tool: the escape must not
				// survive into the terminal hel is drawing on.
				Output:   core.NewPackedText("\x1b[32mtests passed\x1b[0m"),
				ExitCode: transcriptPtr(uint32(0)),
			}},
			TerminalRefs: []string{"term-1"},
		},
	}}

	entries := client.MaterializedChatEntries(&session)
	assertStrings(t, transcript.EnglishDetails(entries[0].ToolContent), "tests passed\nexited 0")

	chat := ChatStateFromMaterialized(&session, nil, nil)
	chat.renderMode = client.TranscriptRenderModeRaw
	rendered := transcriptText(chat, 80)
	if !shows(rendered, "tests passed") {
		t.Fatalf("raw rows show the captured output: %#v", rendered)
	}
	if !shows(rendered, "exited 0") {
		t.Fatalf("raw rows show how the terminal ended: %#v", rendered)
	}
	if shows(rendered, "terminal term-1") {
		t.Fatalf("the id placeholder is replaced once output exists: %#v", rendered)
	}
	if shows(rendered, "\x1b") {
		t.Fatalf("escape sequences are sanitized out: %#v", rendered)
	}

	browser := TranscriptSnapshotFromMaterialized(&session).BrowserTranscript(nil)
	if !slices.Equal(browser.Entries[0].Lines, []string{"Bash"}) {
		t.Fatalf("the remote viewer shows the decluttered title, not the output: %#v", browser.Entries[0].Lines)
	}
}

func TestKimiTextAndCapturedTerminalOutputRenderOnceAndOnlyInRawMode(t *testing.T) {
	const output = "toolchain inventory"
	session := core.MaterializedSessionEmpty("session-kimi-terminal")
	session.AppliedEventOrdinal = 1
	session.AppliedEventDigest = strings.Repeat("a", 64)
	session.Transcript = []*core.TranscriptItem{{
		StableID:        "tool:kimi-shell",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body: core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(json.RawMessage(
				`{"toolCallId":"kimi-shell","title":"Execute ` + "`inspect toolchain`" + `","status":"completed","content":[{"type":"content","content":{"type":"text","text":` +
					transcriptJSONString(output) + `}}],"rawOutput":{"type":"Bash","output":` + transcriptJSONBytes(output) +
					`,"exit_code":1,"command":"inspect toolchain"}}`,
			)),
			TerminalOutputs: []core.TerminalOutputRecord{{
				TerminalID: "term-1",
				Output:     core.NewPackedText(output),
				ExitCode:   transcriptPtr(uint32(1)),
			}},
			TerminalRefs: []string{"term-1"},
		},
	}}

	entries := client.MaterializedChatEntries(&session)
	assertStrings(t, transcript.EnglishDetails(entries[0].ToolContent), output, "exited 1")

	chat := ChatStateFromMaterialized(&session, nil, nil)
	rich := transcriptText(chat, 80)
	if shows(rich, output) {
		t.Fatalf("Rich mode shows the tool call, not its duplicate output: %#v", rich)
	}

	chat.renderMode = client.TranscriptRenderModeRaw
	raw := transcriptText(chat, 80)
	if countContaining(raw, output) != 1 {
		t.Fatalf("Raw mode keeps one copy of the output: %#v", raw)
	}
	if !shows(raw, "exited 1") {
		t.Fatalf("%#v", raw)
	}

	if lines := browserLines(&session); shows(lines, output) {
		t.Fatalf("the remote Rich feed suppresses the duplicate output: %#v", lines)
	}
}

func TestLegacyKimiDuplicateIsSuppressedWithoutReprojectingHistory(t *testing.T) {
	const output = "legacy failed output"
	session := core.MaterializedSessionEmpty("session-legacy-kimi-terminal")
	session.AppliedEventOrdinal = 2
	session.AppliedEventDigest = strings.Repeat("a", 64)
	session.Transcript = []*core.TranscriptItem{
		{
			StableID:        "tool:kimi-shell",
			Position:        1,
			CreatedAtMs:     1,
			LastChangedAtMs: 2,
			Body: core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(json.RawMessage(
					`{"toolCallId":"kimi-shell","title":"Execute ` + "`inspect toolchain`" + `","status":"completed","content":[{"type":"content","content":{"type":"text","text":` +
						transcriptJSONString(output) + `}}],"rawOutput":{"type":"Bash","output":` + transcriptJSONBytes(output) +
						`,"exit_code":1,"command":"inspect toolchain"}}`,
				)),
			},
		},
		{
			StableID:        "terminal:term-1",
			Position:        2,
			CreatedAtMs:     2,
			LastChangedAtMs: 2,
			Body: core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
				TerminalID: "term-1",
				Output:     core.NewPackedText(output),
				ExitCode:   transcriptPtr(uint32(1)),
			}),
		},
	}

	entries := client.MaterializedChatEntries(&session)
	if !entries[1].RawOnly {
		t.Fatal("the legacy duplicate is raw-only")
	}
	chat := ChatStateFromMaterialized(&session, nil, nil)
	rich := transcriptText(chat, 80)
	if shows(rich, output) {
		t.Fatalf("an existing duplicate becomes quiet after upgrading: %#v", rich)
	}
	if lines := browserLines(&session); shows(lines, output) {
		t.Fatalf("%#v", lines)
	}
}

const standaloneOutput = "cargo build finished"

func terminalRecord(exitCode *uint32, signal *string) core.TerminalOutputRecord {
	return core.TerminalOutputRecord{
		TerminalID: "term-1",
		Output:     core.NewPackedText(standaloneOutput),
		ExitCode:   exitCode,
		Signal:     signal,
	}
}

func terminalOutputItem(position uint64, record core.TerminalOutputRecord) *core.TranscriptItem {
	return &core.TranscriptItem{
		StableID:        "terminal:" + record.TerminalID,
		Position:        position,
		CreatedAtMs:     int64(position),
		LastChangedAtMs: int64(position),
		Body:            core.TranscriptBodyTerminalOutputOf(record),
	}
}

// standaloneTerminalSession is a hel-hosted command whose output no tool call
// refers to, after an agent message so the feed has something else to show.
func standaloneTerminalSession(record core.TerminalOutputRecord) *core.MaterializedSession {
	session := core.MaterializedSessionEmpty("session-standalone-terminal")
	session.AppliedEventOrdinal = 2
	session.Transcript = []*core.TranscriptItem{
		agentMessageItem("agent:1", 1, "running the build"),
		terminalOutputItem(2, record),
	}
	return &session
}

func fallbackTerminalSession(t *testing.T, record core.TerminalOutputRecord) *core.MaterializedSession {
	t.Helper()
	call := core.FallbackTerminalToolCall(record.TerminalID, "cargo build")
	status := schema.ToolCallStatusFailed
	if record.ExitedCleanly() {
		status = schema.ToolCallStatusCompleted
	}
	call.Status = &status
	encoded, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	session := core.MaterializedSessionEmpty("session-fallback-terminal")
	session.AppliedEventOrdinal = 1
	session.Transcript = []*core.TranscriptItem{{
		StableID:        "tool:" + string(call.ToolCallID),
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 2,
		Body: core.TranscriptBodyTool{
			Call:            core.OpaqueToolCallFromValue(encoded),
			TerminalRefs:    []string{record.TerminalID},
			TerminalOutputs: []core.TerminalOutputRecord{record},
		},
	}}
	return &session
}

func browserLines(session *core.MaterializedSession) []string {
	var lines []string
	for _, entry := range TranscriptSnapshotFromMaterialized(session).BrowserTranscript(nil).Entries {
		lines = append(lines, entry.Lines...)
	}
	return lines
}

func TestACleanlyExitedStandaloneTerminalItemRendersOnlyInRawMode(t *testing.T) {
	session := standaloneTerminalSession(terminalRecord(transcriptPtr(uint32(0)), nil))

	chat := ChatStateFromMaterialized(session, nil, nil)
	rich := transcriptText(chat, 80)
	if !shows(rich, "running the build") {
		t.Fatalf("the rest of the conversation still renders: %#v", rich)
	}
	if shows(rich, standaloneOutput) {
		t.Fatalf("a clean command's output is left out of the rich feed: %#v", rich)
	}
	if shows(rich, "exited 0") {
		t.Fatalf("and so is its exit summary: %#v", rich)
	}

	browser := browserLines(session)
	if !shows(browser, "running the build") {
		t.Fatalf("the rest of the conversation still reaches the remote viewer: %#v", browser)
	}
	if shows(browser, standaloneOutput) {
		t.Fatalf("the remote viewer mirrors the rich feed: %#v", browser)
	}

	chat.renderMode = client.TranscriptRenderModeRaw
	raw := transcriptText(chat, 80)
	if !shows(raw, standaloneOutput) {
		t.Fatalf("raw rows keep the captured output: %#v", raw)
	}
	if !shows(raw, "exited 0") {
		t.Fatalf("raw rows keep how the terminal ended: %#v", raw)
	}
}

func TestConversationRowsFollowLanguageChanges(t *testing.T) {
	defer l10n.Configure(string(l10n.Active()))
	l10n.Configure("en")
	session := fallbackTerminalSession(t, terminalRecord(transcriptPtr(uint32(3)), nil))
	notice := l10n.Msg("Settings")
	event := core.DecisionResponseMailboxEvent(core.DecisionCard{DecisionID: "ship", Headline: "Publish?"}, core.DecisionResponseKindDismiss, "", "", 900)
	session.Transcript = append(session.Transcript,
		terminalOutputItem(2, terminalRecord(transcriptPtr(uint32(7)), nil)),
		&core.TranscriptItem{Position: 3, StableID: "system:3", Body: core.TranscriptBodySystem{Text: notice.English(), Words: &notice}},
		&core.TranscriptItem{Position: 4, StableID: "user:4", Body: core.TranscriptBodyUser{
			Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"Settings"}`)}, Words: &notice,
		}},
		&core.TranscriptItem{Position: 5, StableID: core.MessageItemID(event.Key), Body: core.TranscriptBodyMessage{Event: &event}},
	)
	chat := ChatStateFromMaterialized(session, nil, nil)
	for _, mode := range []client.TranscriptRenderMode{client.TranscriptRenderModeRich, client.TranscriptRenderModeRaw} {
		chat.renderMode = mode
		for _, lang := range []string{"en", "fr", "en"} {
			l10n.Configure(lang)
			rows := strings.Join(transcriptText(chat, 100), "\n")
			for _, want := range []string{l10n.F("exited %d", 3), l10n.F("exited %d", 7), strings.SplitN(core.FormatDecisionResponseTranscriptText(&event, l10n.Current()), "\n", 2)[0]} {
				if !strings.Contains(rows, want) {
					t.Errorf("%v in %s missing %q in %q", mode, lang, want, rows)
				}
			}
			if strings.Count(rows, notice.In(l10n.Current())) != 2 {
				t.Errorf("%v in %s should word both the reply and notice in %q", mode, lang, rows)
			}
		}
	}
}

func TestConversationHelpAndInvalidCallFollowLanguageChanges(t *testing.T) {
	defer l10n.Configure(string(l10n.Active()))
	l10n.Configure("en")
	session := core.MaterializedSessionEmpty("invalid")
	session.Transcript = []*core.TranscriptItem{{
		StableID: "tool:bad", Position: 1,
		Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"title":123}`))},
	}}
	chat := ChatStateFromMaterialized(&session, nil, nil)
	chat.showHelp()
	for _, layout := range []core.ToolOutput{core.ToolOutputGrouped, core.ToolOutputInline} {
		chat.toolDisplay.Layout = layout
		for _, test := range []struct{ language, title, heading string }{
			{"fr", "[appel d'outil invalide]", "Commandes disponibles"},
			{"en", "[invalid tool call]", "Available commands"},
		} {
			l10n.Configure(test.language)
			rows := strings.Join(transcriptText(chat, 120), "\n")
			for _, want := range []string{test.title, test.heading, l10n.T("show available Mjolnir and agent commands")} {
				if !strings.Contains(rows, want) {
					t.Errorf("%s in %s missing %q in %q", layout, test.language, want, rows)
				}
			}
		}
	}
}

func TestLargeTerminalOutputKeepsItsRowsAcrossLanguageChanges(t *testing.T) {
	defer l10n.Configure(string(l10n.Active()))
	l10n.Configure("en")
	const line = "compiling dependency 123456789"
	const count = 2300 // Over 64 KiB even after removing color.
	failed := terminalRecord(transcriptPtr(uint32(3)), nil)
	failed.Output = core.NewPackedText(strings.Repeat("\x1b[31m"+line+"\x1b[0m\n", count) + "build stopped")
	session := fallbackTerminalSession(t, failed)
	tool := session.Transcript[0].Body.(core.TranscriptBodyTool)
	tool.TerminalOutputs = append(tool.TerminalOutputs, core.TerminalOutputRecord{
		TerminalID: "term-2", Signal: transcriptPtr("TERM"),
	})
	session.Transcript[0].Body = tool
	standalone := terminalRecord(transcriptPtr(uint32(7)), nil)
	standalone.TerminalID = "term-3"
	standalone.Output = core.NewPackedText(strings.Repeat("\x1b[32m"+line+"\x1b[0m\n", count) + standaloneOutput)
	session.Transcript = append(session.Transcript, terminalOutputItem(2, standalone))
	entries := client.MaterializedChatEntries(session)
	clean := strings.Repeat(line+"\n", count)
	if output := entries[0].TerminalOutput; len(output) != 3 || output[0].Text != clean+"build stopped" {
		t.Fatal("the failed command should be prepared as sanitized output and two statuses")
	}
	en := []string{"exited 3", "killed by TERM", "exited 7"}
	fr := []string{"code de sortie 3", "arrêté par TERM", "code de sortie 7"}
	for _, mode := range []client.TranscriptRenderMode{client.TranscriptRenderModeRaw, client.TranscriptRenderModeRich} {
		for _, lang := range []string{"en", "fr", "en"} {
			l10n.Configure(lang)
			want, stale := en, fr
			if lang == "fr" {
				want, stale = fr, en
			}
			for _, width := range []int{40, 80} {
				var rows []string
				for i := range entries {
					entry := &entries[i]
					parts := entryBodyParts(entry, mode)
					if i == 0 && (len(parts) < 4 || parts[1] != entries[0].TerminalOutput[0].Text) ||
						i == 1 && (len(parts) != 2 || parts[0] != clean+standaloneOutput) {
						t.Fatalf("entry %d merged its output with a title or status", i)
					}
					estimated := estimatedEntryRows(entry, width, mode, ToolViewSummary{})
					drawn := renderTranscriptEntryWithOptions(entry, width, mode, ToolViewSummary{})
					if delta := estimated - len(drawn); delta < -1 || delta > 1 {
						t.Errorf("%v %s width %d entry %d estimated %d rows, drew %d", mode, lang, width, i, estimated, len(drawn))
					}
					rows = append(rows, lineText(drawn)...)
				}
				text := strings.Join(rows, "\n")
				for _, token := range append([]string{"build stopped", standaloneOutput}, want...) {
					if got := strings.Count(text, token); got != 1 {
						t.Errorf("%v %s width %d rendered %q %d times", mode, lang, width, token, got)
					}
				}
				if got := strings.Count(text, line); got != 2*count {
					t.Errorf("%v %s width %d rendered %d of %d output lines", mode, lang, width, got, 2*count)
				}
				for _, token := range append([]string{"\x1b"}, stale...) {
					if strings.Contains(text, token) {
						t.Errorf("%v %s width %d retained %q", mode, lang, width, token)
					}
				}
			}
		}
	}
}

func TestAFailedFallbackTerminalToolRemainsVisible(t *testing.T) {
	session := fallbackTerminalSession(t, terminalRecord(transcriptPtr(uint32(3)), nil))
	entries := client.MaterializedChatEntries(session)
	if entries[0].RawOnly {
		t.Fatal("the failed fallback is not raw-only")
	}

	chat := ChatStateFromMaterialized(session, nil, nil)
	rich := transcriptText(chat, 80)
	if !shows(rich, "cargo build") {
		t.Fatalf("%#v", rich)
	}
	if !shows(rich, standaloneOutput) {
		t.Fatalf("%#v", rich)
	}
}

func TestAnAbnormallyEndedStandaloneTerminalItemRendersEverywhere(t *testing.T) {
	for _, testCase := range []struct {
		record  core.TerminalOutputRecord
		summary string
	}{
		{terminalRecord(transcriptPtr(uint32(3)), nil), "exited 3"},
		{terminalRecord(nil, transcriptPtr("SIGKILL")), "killed by SIGKILL"},
		{terminalRecord(transcriptPtr(uint32(0)), transcriptPtr("SIGKILL")), "killed by SIGKILL"},
		{terminalRecord(nil, nil), "exit status unavailable"},
	} {
		session := standaloneTerminalSession(testCase.record)

		chat := ChatStateFromMaterialized(session, nil, nil)
		rich := transcriptText(chat, 80)
		if !shows(rich, standaloneOutput) {
			t.Fatalf("%s: the rich feed keeps the output: %#v", testCase.summary, rich)
		}
		if !shows(rich, testCase.summary) {
			t.Fatalf("%s: the rich feed says how it ended: %#v", testCase.summary, rich)
		}

		browser := browserLines(session)
		if !shows(browser, standaloneOutput) {
			t.Fatalf("%s: the remote viewer keeps the output: %#v", testCase.summary, browser)
		}
		if !shows(browser, testCase.summary) {
			t.Fatalf("%s: the remote viewer says how it ended: %#v", testCase.summary, browser)
		}
	}
}

func TestACleanStandaloneTerminalItemBetweenCompletedToolsKeepsOneRun(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-terminal-between-tools")
	session.AppliedEventOrdinal = 3
	session.Transcript = []*core.TranscriptItem{
		fixtureToolItem(1),
		terminalOutputItem(2, terminalRecord(transcriptPtr(uint32(0)), nil)),
		fixtureToolItem(3),
	}
	chat := ChatStateFromMaterialized(&session, nil, nil)
	chat.entries.Append(core.ChatEntryPlain(4, core.ChatRoleUser, "now ship it"))

	text := transcriptText(chat, 80)

	if !slices.Equal(text, []string{
		"✓ read file-1.rs", "✓ read file-3.rs",
		"",
		"❯ You",
		"│ now ship it",
		"",
	}) {
		t.Fatalf("the omitted entry neither renders nor splits the run: %#v", text)
	}
}

// Grok Build's final update replaces `content` with plain text, so the output
// hel captured is attached to the item with nothing in the call pointing at
// it. It is still the only copy of what the command printed.
// Hard-won: b364ed85: Grok replacing a call terminal reference lost its captured output.
func TestAttachedTerminalOutputRendersWhenTheCallNoLongerRefersToIt(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-dropped-terminal")
	session.AppliedEventOrdinal = 1
	session.AppliedEventDigest = strings.Repeat("a", 64)
	session.Transcript = []*core.TranscriptItem{{
		StableID:        "tool:bash",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body: core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(json.RawMessage(
				`{"toolCallId":"bash","title":"Bash","status":"completed","content":[{"type":"content","content":{"type":"text","text":"ran the build"}}]}`,
			)),
			TerminalOutputs: []core.TerminalOutputRecord{{
				TerminalID: "term-1",
				Output:     core.NewPackedText("build finished"),
				ExitCode:   transcriptPtr(uint32(0)),
			}},
			TerminalRefs: []string{"term-1"},
		},
	}}

	entries := client.MaterializedChatEntries(&session)
	if !slices.Equal(transcript.EnglishDetails(entries[0].ToolContent), []string{"ran the build", "build finished\nexited 0"}) {
		t.Fatalf("the captured output follows the content the call still carries: %#v", entries[0].ToolContent)
	}
}

// Codex runs the command in its own terminal, which hel never opened, and
// reports the text in `rawOutput` beside the reference.
func TestCodexRawOutputRendersForATerminalHelHasNoRecordFor(t *testing.T) {
	details := func(rawOutput string) []string {
		var call acp.ToolCall
		if err := json.Unmarshal([]byte(
			`{"toolCallId":"exec","title":"Shell","status":"completed","content":[{"type":"terminal","terminalId":"exec-1"}],"rawOutput":`+rawOutput+`}`,
		), &call); err != nil {
			t.Fatalf("valid ACP tool call: %v", err)
		}
		status := acp.ToolCallStatusPending
		if call.Status != nil {
			status = *call.Status
		}
		return transcript.EnglishDetails(transcript.ToolContentDetails(
			call.Content,
			nil,
			call.RawOutput,
			core.ToolStatusOf(status),
		))
	}

	assertStrings(t, details(`{"formatted_output":"tests passed","exit_code":0}`), "tests passed\nexited 0")
	if got := details(`{"formatted_output":"still running"}`); !slices.Equal(got, []string{"still running"}) {
		t.Fatalf("an exit line needs an exit code to report: %#v", got)
	}
	if got := details(`{"exit_code":0}`); !slices.Equal(got, []string{"terminal exec-1"}) {
		t.Fatalf("without output there is nothing to show but the id: %#v", got)
	}
}

// executeToolCallValue is ToolCall::new(id, "Bash").kind(Execute)
// .status(Completed).raw_input({"command": command}) as JSON.
func executeToolCallValue(t *testing.T, id string, command string) json.RawMessage {
	t.Helper()
	kind := acp.ToolKindExecute
	status := acp.ToolCallStatusCompleted
	call := acp.ToolCall{
		ToolCallID: acp.ToolCallId(id),
		Title:      "Bash",
		Kind:       &kind,
		Status:     &status,
		RawInput:   json.RawMessage(`{"command":` + transcriptJSONString(command) + `}`),
	}
	encoded, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestCurrentStoredToolPresentationIsPreserved(t *testing.T) {
	session := core.MaterializedSessionEmpty("session-stored-tool-summary")
	session.AppliedEventOrdinal = 1
	session.AppliedEventDigest = strings.Repeat("a", 64)
	session.Transcript = []*core.TranscriptItem{{
		StableID:        "tool:git",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body: core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(executeToolCallValue(t, "git", "git add src/lib.rs")),
			Presentation: &core.ToolCallPresentation{
				Summary:        "git",
				Source:         core.NewPackedText("git add src/lib.rs"),
				SourceKind:     core.ToolSummarySourceKindRawInput,
				ToolKind:       acp.ToolKindExecute,
				SummaryVersion: transcript.ToolSummaryVersion,
			},
		},
	}}

	browser := TranscriptSnapshotFromMaterialized(&session).BrowserTranscript(nil)
	assertStrings(t, browser.Entries[0].Lines, "git")
}

func TestStaleStoredToolPresentationIsReparsedForRichSurfaces(t *testing.T) {
	source := "python3 <<'PYEOF'\nprint('x')\nPYEOF\ngrep -n x file | head"
	session := core.MaterializedSessionEmpty("session-stale-tool-summary")
	session.AppliedEventOrdinal = 1
	session.AppliedEventDigest = strings.Repeat("a", 64)
	session.Transcript = []*core.TranscriptItem{{
		StableID:        "tool:heredoc",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body: core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(executeToolCallValue(t, "heredoc", source)),
			Presentation: &core.ToolCallPresentation{
				Summary:        "python3 grep | head",
				Source:         core.NewPackedText(source),
				SourceKind:     core.ToolSummarySourceKindRawInput,
				ToolKind:       acp.ToolKindExecute,
				SummaryVersion: 0,
			},
		},
	}}

	browser := TranscriptSnapshotFromMaterialized(&session).BrowserTranscript(nil)
	assertStrings(t, browser.Entries[0].Lines, "python3 ; grep file | head")
}

func TestBrowserUsesRichGroupOrderAndChangesItsTopologyKey(t *testing.T) {
	first := completedExecuteTool(1, "Running: git add src/lib.rs")
	initial := TranscriptSnapshotFromEntries([]core.ChatEntry{first}).BrowserTranscript(nil)
	if len(initial.Entries) != 1 {
		t.Fatalf("entries %d", len(initial.Entries))
	}
	assertStrings(t, initial.Entries[0].Lines, "git add")

	grouped := TranscriptSnapshotFromEntries([]core.ChatEntry{
		first,
		thought(2, "checking commands"),
		completedExecuteTool(3, "Running: gh pr create --draft"),
	}).BrowserTranscript(nil)

	if grouped.PresentationKey == initial.PresentationKey {
		t.Fatal("the topology key changes")
	}
	if len(grouped.Entries) != 3 {
		t.Fatalf("entries %d", len(grouped.Entries))
	}
	if grouped.Entries[0].Role != "thought" {
		t.Fatalf("role %q", grouped.Entries[0].Role)
	}
	assertStrings(t, grouped.Entries[0].Lines, "checking commands")
	if grouped.Entries[1].Role != "tool" {
		t.Fatalf("role %q", grouped.Entries[1].Role)
	}
	if grouped.Entries[1].ID != 1 {
		t.Fatalf("id %d", grouped.Entries[1].ID)
	}
	if grouped.Entries[1].UpdatedSeq != 1 {
		t.Fatalf("updated seq %d", grouped.Entries[1].UpdatedSeq)
	}
	assertStrings(t, grouped.Entries[1].Lines, "git add")
	assertStrings(t, grouped.Entries[2].Lines, "gh pr create")
}

// transcriptPane is the transcript pane the last frame registered.
func transcriptPane(t *testing.T, chat *ChatState) SurfaceFrame {
	t.Helper()
	pane := chat.FrameSurfaces().Surface(SurfaceIdTranscript{})
	if pane == nil {
		t.Fatal("the transcript is registered")
	}
	return *pane
}

// autoscrollTick is one auto-scroll tick: scroll the transcript, redraw so
// the registry describes the rows now on screen, and re-resolve the still
// pointer against it. This is the sequence the dashboard loop runs on its
// interval.
func autoscrollTick(chat *ChatState, selection *SelectionState, direction int8) {
	if direction < 0 {
		chat.scrollHistoryUp(3)
	} else {
		chat.scrollHistoryDown(3)
	}
	drawnTranscriptSelecting(chat, 40, 12, true)
	selection.Retrack(chat.FrameSurfaces())
}

func selectionRange(t *testing.T, selection *SelectionState, why string) SelectionRange {
	t.Helper()
	selected, ok := selection.Range()
	if !ok {
		t.Fatal(why)
	}
	return selected
}

// A drag held at the transcript's top edge keeps pulling older rows into the
// selection, and the copied text is the cached rows for the whole span —
// including the rows the viewport has scrolled past.
func TestAutoscrollingATranscriptDragSelectsRowsTheViewportScrolledPast(t *testing.T) {
	chat := numberedChat(60)
	drawnTranscript(chat, 40, 12)
	rows := transcriptText(chat, 40)
	pane := transcriptPane(t, chat)
	height := pane.Rect.Dy()
	selection := NewSelectionState()

	// Press on the last visible row, then drag onto the top edge, which is
	// where a held pointer asks for auto-scroll.
	selection.OnMouseDown(pane.Rect.Max.X-1, pane.Rect.Max.Y-1, chat.FrameSurfaces())
	selection.OnMouseDrag(pane.Rect.Min.X, pane.Rect.Min.Y, chat.FrameSurfaces())
	dragging := selectionRange(t, &selection, "dragging")
	span := dragging.End.Row - dragging.Start.Row
	if span+1 != height {
		t.Fatalf("the drag starts covering the viewport: span %d, height %d", span, height)
	}
	surface, direction, ok := selection.AutoscrollRequest(chat.FrameSurfaces())
	if !ok || surface != (SurfaceIdTranscript{}) || direction != -1 {
		t.Fatalf("autoscroll %#v %d %v", surface, direction, ok)
	}

	for range 4 {
		autoscrollTick(chat, &selection, -1)
		grownRange := selectionRange(t, &selection, "still dragging")
		grown := grownRange.End.Row - grownRange.Start.Row
		if grown != span+3 {
			t.Fatalf("each tick pulls three more rows in: %d, want %d", grown, span+3)
		}
		span = grown
	}

	selected := selectionRange(t, &selection, "still dragging")
	if span+1 <= height {
		t.Fatal("the selection outgrew the viewport it started in")
	}
	copied, ok := chat.TranscriptSelectionText(&selected)
	if !ok {
		t.Fatal("the selection has text")
	}
	start := len(rows) - (span + 1)
	// Copying leaves out the role gutter, which only decorates a row.
	expected := make([]string, 0, len(rows)-start)
	for _, row := range rows[start:] {
		expected = append(expected, strings.TrimRightFunc(strings.TrimPrefix(row, roleGutter()), unicode.IsSpace))
	}
	assertStrings(t, strings.Split(copied, "\n"), expected...)
}

func TestScrollingUnderAFrozenBaseMovesTheRegisteredTopRowByTheRowsCrossed(t *testing.T) {
	chat := numberedChat(60)
	drawnTranscript(chat, 40, 12)
	pinned := transcriptPane(t, chat).TopRow

	chat.scrollHistoryUp(3)
	drawnTranscriptSelecting(chat, 40, 12, true)
	if got := pinned - transcriptPane(t, chat).TopRow; got != 3 {
		t.Fatalf("moved %d", got)
	}

	chat.scrollHistoryUp(7)
	drawnTranscriptSelecting(chat, 40, 12, true)
	if got := pinned - transcriptPane(t, chat).TopRow; got != 10 {
		t.Fatalf("moved %d", got)
	}

	chat.scrollHistoryDown(4)
	drawnTranscriptSelecting(chat, 40, 12, true)
	if got := pinned - transcriptPane(t, chat).TopRow; got != 6 {
		t.Fatalf("moved %d", got)
	}

	// With no selection to hold it, the base re-pins to whatever is on screen.
	drawnTranscript(chat, 40, 12)
	if got := transcriptPane(t, chat).TopRow; got != pinned {
		t.Fatalf("top row %d, want %d", got, pinned)
	}
}

func TestTranscriptFocusScrollsWithoutEditingTheComposer(t *testing.T) {
	chat := numberedChat(60)
	drawnTranscript(chat, 40, 12)
	chat.input = "unsent draft"

	action, handled := chat.HandleTranscriptKey(key(tea.KeyUp))
	if !handled || action != (ChatActionNone{}) {
		t.Fatalf("%#v %t", action, handled)
	}
	if _, ok := chat.anchor.(TranscriptAnchorRow); !ok {
		t.Fatalf("%#v", chat.anchor)
	}
	if chat.input != "unsent draft" {
		t.Fatalf("%q", chat.input)
	}

	action, handled = chat.HandleTranscriptKey(key(tea.KeyEnd))
	if !handled || action != (ChatActionNone{}) {
		t.Fatalf("%#v %t", action, handled)
	}
	if chat.anchor != (TranscriptAnchorBottom{}) {
		t.Fatalf("%#v", chat.anchor)
	}

	// A letter is not a transcript key: the host may still offer it to the
	// dashboard, and it never reaches the composer behind the transcript.
	if action, handled = chat.HandleTranscriptKey(key('x')); handled {
		t.Fatalf("%#v", action)
	}
	if chat.input != "unsent draft" {
		t.Fatalf("%q", chat.input)
	}

	action, handled = chat.HandleTranscriptKey(key(tea.KeyTab))
	if !handled || action != (ChatActionCycleFocus{Reverse: false}) {
		t.Fatalf("%#v %t", action, handled)
	}
	action, handled = chat.HandleTranscriptKey(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if !handled || action != (ChatActionCycleFocus{Reverse: true}) {
		t.Fatalf("%#v %t", action, handled)
	}
}

func TestAWidthChangeOrARebuiltCacheInvalidatesAFrozenRowSpace(t *testing.T) {
	chat := numberedChat(60)
	drawnTranscript(chat, 40, 12)
	drawnTranscriptSelecting(chat, 40, 12, true)
	if chat.TranscriptSelectionInvalidated() {
		t.Fatal("a steady layout keeps the row space")
	}

	drawnTranscriptSelecting(chat, 60, 12, true)
	if !chat.TranscriptSelectionInvalidated() {
		t.Fatal("rewrapped rows are not the rows the selection was measured in")
	}

	drawnTranscriptSelecting(chat, 60, 12, true)
	if chat.TranscriptSelectionInvalidated() {
		t.Fatal("the re-pinned space holds")
	}
	chat.invalidateRenderCache()
	drawnTranscriptSelecting(chat, 60, 12, true)
	if !chat.TranscriptSelectionInvalidated() {
		t.Fatal("a rebuilt cache invalidates the row space")
	}
}

func TestAJumpAcrossTheDeepPastInvalidatesInsteadOfWalkingIt(t *testing.T) {
	chat := newTranscriptChat()
	chat.renderMode = client.TranscriptRenderModeRaw
	chat.entries = client.NewEntryList(nil)
	for index := range uint64(40) {
		rows := make([]string, 0, 700)
		for row := range 700 {
			rows = append(rows, fmt.Sprintf("entry %d row %d", index, row))
		}
		chat.entries.Append(core.ChatEntryPlain(index, core.ChatRoleUser, strings.Join(rows, "\n")))
	}
	drawnTranscript(chat, 40, 12)
	drawnTranscriptSelecting(chat, 40, 12, true)
	if chat.TranscriptSelectionInvalidated() {
		t.Fatal("a steady layout keeps the row space")
	}

	chat.HandleKey(ctrlKey(tea.KeyHome))
	drawnTranscriptSelecting(chat, 40, 12, true)

	if !chat.TranscriptSelectionInvalidated() {
		t.Fatal("a jump past the walk budget drops the selection instead of rendering the history")
	}
}

// A range that stops mid-row is cut on the cells the row occupies, so a wide
// grapheme is never split into half a character.
func TestATranscriptEndpointRowIsCutOnTheCellsItOccupies(t *testing.T) {
	chat := newTranscriptChat()
	chat.entries.Append(core.ChatEntryPlain(1, core.ChatRoleAgent, "世界 wide row"))
	drawnTranscript(chat, 40, 24)
	// The body row follows the entry's header; its gutter takes two columns
	// and each of the wide graphemes after it takes two more.
	body := transcriptPane(t, chat).TopRow + 1

	if text, ok := chat.TranscriptSelectionText(&SelectionRange{
		Start: NewContentPos(body, 2),
		End:   NewContentPos(body, 5),
	}); !ok || text != "世界" {
		t.Fatalf("got %q, %v", text, ok)
	}
	if text, ok := chat.TranscriptSelectionText(&SelectionRange{
		Start: NewContentPos(body, 3),
		End:   NewContentPos(body, 8),
	}); !ok || text != "界 wi" {
		t.Fatalf("got %q, %v", text, ok)
	}
}

func scrollbarChat() *ChatState {
	chat := newTranscriptChat()
	var reply strings.Builder
	for line := range 200 {
		fmt.Fprintf(&reply, "line %d\n", line)
	}
	chat.entries = client.NewEntryList([]core.ChatEntry{core.ChatEntryPlain(1, core.ChatRoleAgent, reply.String())})
	drawnTranscript(chat, 60, 24)
	return chat
}

// scrollbarMouse sends a left-button mouse event: kind is a
// tea.MouseClickMsg (Down), tea.MouseMotionMsg (Drag) or tea.MouseReleaseMsg
// (Up) whose position is replaced by column, row.
func scrollbarMouse(chat *ChatState, kind tea.MouseMsg, column int, row int) {
	mouse := kind.Mouse()
	mouse.X, mouse.Y = column, row
	mouse.Button = tea.MouseLeft
	switch kind.(type) {
	case tea.MouseClickMsg:
		chat.HandleMouse(tea.MouseClickMsg(mouse))
	case tea.MouseReleaseMsg:
		chat.HandleMouse(tea.MouseReleaseMsg(mouse))
	default:
		chat.HandleMouse(tea.MouseMotionMsg(mouse))
	}
}

func longReply(seq uint64) core.ChatEntry {
	var reply strings.Builder
	for line := range 100 {
		fmt.Fprintf(&reply, "line %d\n", line)
	}
	return core.ChatEntryPlain(seq, core.ChatRoleAgent, reply.String())
}

// markedScrollbarChat is the user's messages with long replies, and an
// automatic continuation between them that is a user-role prompt the user
// did not write.
func markedScrollbarChat() *ChatState {
	generated := core.ChatEntryPlain(3, core.ChatRoleUser, "Continue.")
	item := *userTranscriptItem(3, "Continue.")
	item.StableID = "user:auto-continue-1-1"
	generated.Source = core.TranscriptSource{Item: &item}
	chat := newTranscriptChat()
	chat.entries = client.NewEntryList([]core.ChatEntry{
		core.ChatEntryPlain(1, core.ChatRoleUser, "first request"),
		longReply(2),
		generated,
		longReply(4),
		core.ChatEntryPlain(5, core.ChatRoleUser, "second request"),
		longReply(6),
		longReply(7),
	})
	return chat
}

func trackSymbol(rows []string, geometry ScrollbarGeometry, row int) string {
	characters := []rune(rows[row])
	if geometry.Track.Min.X < len(characters) {
		return string(characters[geometry.Track.Min.X])
	}
	return ""
}

func transcriptScrollbarGeometry(t *testing.T, chat *ChatState) ScrollbarGeometry {
	t.Helper()
	geometry, ok := chat.transcriptScrollbar.pointer.Geometry()
	if !ok {
		t.Fatal("the scrollbar is drawn")
	}
	return geometry
}

func TestScrollbarMarksMessagesTheUserWroteButNotGeneratedPrompts(t *testing.T) {
	chat := markedScrollbarChat()
	rows := drawnTranscript(chat, 60, 24)
	var entries []int
	for _, message := range chat.transcriptScrollbar.userMessages {
		entries = append(entries, message.entry)
	}
	if !slices.Equal(entries, []int{0, 4}) {
		t.Fatalf("entries %v", entries)
	}
	geometry := transcriptScrollbarGeometry(t, chat)
	marks := slices.Clone(chat.transcriptScrollbar.marks)
	if len(marks) == 0 {
		t.Fatal("the user messages are marked")
	}
	for row := geometry.Track.Min.Y; row < geometry.Track.Max.Y; row++ {
		expected := ThemeGlyphs().ScrollTrack
		switch {
		case row >= geometry.Thumb.Min.Y && row < geometry.Thumb.Max.Y:
			expected = ThemeGlyphs().ScrollThumb
		case slices.ContainsFunc(marks, func(mark UserMessageMark) bool { return mark.trackRow == row }):
			expected = ThemeGlyphs().ScrollMark
		}
		if got := trackSymbol(rows, geometry, row); got != expected {
			t.Fatalf("track row %d: %q, want %q", row, got, expected)
		}
	}
}

func TestClickingAScrollbarMarkOpensItsMessage(t *testing.T) {
	chat := markedScrollbarChat()
	drawnTranscript(chat, 60, 24)
	// Neither message has been drawn yet, so both marks sit at estimated rows.
	marks := slices.Clone(chat.transcriptScrollbar.marks)
	var entries []int
	for _, mark := range marks {
		entries = append(entries, mark.entry)
	}
	if !slices.Equal(entries, []int{0, 4}) {
		t.Fatalf("entries %v", entries)
	}
	for index, text := range []string{"first request", "second request"} {
		mark := marks[index]
		if chat.renderCache.entries[mark.entry] != nil {
			t.Fatalf("entry %d is not drawn yet", mark.entry)
		}
		geometry := transcriptScrollbarGeometry(t, chat)
		scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Track.Min.X, mark.trackRow)
		opened := TranscriptAnchorRow{Entry: mark.entry, Row: 0}
		if chat.anchor != TranscriptAnchor(opened) {
			t.Fatalf("anchor %#v, want %#v", chat.anchor, opened)
		}
		if chat.TranscriptScrollbarDragging() {
			t.Fatal("a mark click starts no drag")
		}
		rows := drawnTranscript(chat, 60, 24)
		if !strings.Contains(rows[2], text) {
			t.Fatalf("%#v", rows)
		}
		// Return to the opening view for the next mark.
		chat.setAnchor(TranscriptAnchorRow{Entry: 6, Row: 0})
		drawnTranscript(chat, 60, 24)
	}
}

func TestTextEstimatesMatchTheDrawnRowsOfCommonEntries(t *testing.T) {
	tool := core.ChatEntryPlain(5, core.ChatRoleTool, "Run cargo test")
	tool.ToolStatus = transcriptPtr(core.ToolStatusCompleted)
	tool.ToolSummary = transcriptPtr("cargo test")
	var output strings.Builder
	for line := range 30 {
		fmt.Fprintf(&output, "out %d\n", line)
	}
	tool.ToolContent = []core.ToolDetail{{Text: output.String()}}
	entries := []core.ChatEntry{
		core.ChatEntryPlain(1, core.ChatRoleUser, "fix the build"),
		core.ChatEntryPlain(2, core.ChatRoleAgent, "one\ntwo\nthree"),
		core.ChatEntryPlain(3, core.ChatRoleAgent, strings.Repeat("word ", 60)),
		core.ChatEntryPlan(4, []core.PlanLine{
			{Text: "first step", Status: core.PlanStatusCompleted},
			{Text: "second step", Status: core.PlanStatusPending},
		}),
		tool,
	}
	inline := ToolViewInline{OutputLines: 6}
	for _, width := range []int{40, 80} {
		for _, mode := range []client.TranscriptRenderMode{client.TranscriptRenderModeRich, client.TranscriptRenderModeRaw} {
			for _, view := range []ToolView{ToolViewSummary{}, inline} {
				for index := range entries {
					entry := &entries[index]
					drawn := len(renderTranscriptEntryWithOptions(entry, width, mode, view))
					estimated := estimatedEntryRows(entry, width, mode, view)
					if estimated != drawn {
						t.Fatalf("%v %q at width %d in %v with %#v: estimated %d, drawn %d",
							entry.Role, entry.Text, width, mode, view, estimated, drawn)
					}
				}
			}
		}
	}
}

// altKey is a press of a named key with Alt held.
func altKey(code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: code, Mod: tea.ModAlt}
}

func TestAltPageKeysJumpBetweenTheMessagesTheUserWrote(t *testing.T) {
	chat := markedScrollbarChat()
	drawnTranscript(chat, 60, 24)
	assertAnchor := func(want TranscriptAnchor) {
		t.Helper()
		if chat.anchor != want {
			t.Fatalf("anchor %#v, want %#v", chat.anchor, want)
		}
	}
	// The opening reveal parks a new view on the latest reply.
	assertAnchor(TranscriptAnchorRow{Entry: 6, Row: 0})

	chat.HandleKey(altKey(tea.KeyPgUp))
	assertAnchor(TranscriptAnchorRow{Entry: 4, Row: 0})
	rows := drawnTranscript(chat, 60, 24)
	if !strings.Contains(rows[2], "second request") {
		t.Fatalf("%#v", rows)
	}

	// The automatic continuation at entry 2 is not a stop.
	chat.HandleKey(altKey(tea.KeyPgUp))
	assertAnchor(TranscriptAnchorRow{Entry: 0, Row: 0})
	chat.HandleKey(altKey(tea.KeyPgUp))
	assertAnchor(TranscriptAnchorRow{Entry: 0, Row: 0})

	// Part way into a reply, the previous stop is the message above it.
	drawnTranscript(chat, 60, 24)
	chat.HandleKey(key(tea.KeyPgDown))
	if anchor, ok := chat.anchor.(TranscriptAnchorRow); !ok || anchor.Entry != 1 {
		t.Fatalf("anchor %#v", chat.anchor)
	}
	chat.HandleKey(altKey(tea.KeyPgUp))
	assertAnchor(TranscriptAnchorRow{Entry: 0, Row: 0})

	chat.HandleKey(altKey(tea.KeyPgDown))
	assertAnchor(TranscriptAnchorRow{Entry: 4, Row: 0})
	chat.HandleKey(altKey(tea.KeyPgDown))
	assertAnchor(TranscriptAnchorBottom{})
}

func TestAConversationThatFitsHasNoScrollbarMarks(t *testing.T) {
	chat := newTranscriptChat()
	chat.entries = client.NewEntryList([]core.ChatEntry{
		core.ChatEntryPlain(1, core.ChatRoleUser, "first request"),
		core.ChatEntryPlain(2, core.ChatRoleAgent, "done"),
		core.ChatEntryPlain(3, core.ChatRoleUser, "second request"),
	})
	rows := drawnTranscript(chat, 60, 24)
	geometry := transcriptScrollbarGeometry(t, chat)
	if geometry.MaxScroll != 0 {
		t.Fatalf("max scroll %d", geometry.MaxScroll)
	}
	if len(chat.transcriptScrollbar.marks) != 0 {
		t.Fatalf("marks %#v", chat.transcriptScrollbar.marks)
	}
	for row := geometry.Track.Min.Y; row < geometry.Track.Max.Y; row++ {
		if trackSymbol(rows, geometry, row) == ThemeGlyphs().ScrollMark {
			t.Fatalf("track row %d is marked", row)
		}
	}
}

func TestScrollbarMarksSkipTheThumbAndMergeRunsIntoTheOldestMessage(t *testing.T) {
	// A 20-row track over 200 content rows maps 10 content rows to each track
	// row. The thumb covers track rows 8 and 9.
	track := uv.Rect(0, 0, 1, 20)
	geometry, ok := NewScrollbarGeometry(track, 200, 80, 20)
	if !ok {
		t.Fatal("the track has geometry")
	}
	if geometry.Thumb.Min.Y != 8 || geometry.Thumb.Dy() != 2 {
		t.Fatalf("thumb %v", geometry.Thumb)
	}
	messages := func(rows []int) []UserMessageRow {
		result := make([]UserMessageRow, 0, len(rows))
		for entry, row := range rows {
			result = append(result, UserMessageRow{entry: entry, row: row})
		}
		return result
	}
	marks := func(rows ...int) [][2]int {
		var result [][2]int
		for _, mark := range userMessageMarks(geometry, 200, messages(rows)) {
			result = append(result, [2]int{mark.trackRow, mark.entry})
		}
		return result
	}
	// Separate messages each get a mark.
	if got := marks(0, 30, 150); !reflect.DeepEqual(got, [][2]int{{0, 0}, {3, 1}, {15, 2}}) {
		t.Fatalf("marks %v", got)
	}
	// A run of messages on adjacent or equal rows shows only its oldest.
	if got := marks(30, 35, 40, 50, 70); !reflect.DeepEqual(got, [][2]int{{3, 0}, {7, 4}}) {
		t.Fatalf("rows 3, 3, 4, 5 merge; row 7 is two rows below the run: %v", got)
	}
	// Messages under the thumb are on screen and get no mark. The thumb
	// separates the marks on either side of it.
	if got := marks(70, 80, 95, 100); !reflect.DeepEqual(got, [][2]int{{7, 0}, {10, 3}}) {
		t.Fatalf("marks %v", got)
	}
	// Nothing is marked when all the content fits.
	fitting, ok := NewScrollbarGeometry(track, 20, 0, 20)
	if !ok {
		t.Fatal("the track has geometry")
	}
	if got := userMessageMarks(fitting, 20, messages([]int{0, 5})); len(got) != 0 {
		t.Fatalf("marks %v", got)
	}
}

func TestScrollbarDragReachesBothEndsAndReleaseStopsCapture(t *testing.T) {
	chat := scrollbarChat()
	geometry := transcriptScrollbarGeometry(t, chat)
	if geometry.MaxScroll == 0 {
		t.Fatal("the reply overflows")
	}
	scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)
	if !chat.TranscriptScrollbarDragging() {
		t.Fatal("the thumb is held")
	}
	scrollbarMouse(chat, tea.MouseMotionMsg{}, 0, 0)
	if chat.anchor != TranscriptAnchor(TranscriptAnchorRow{Entry: 0, Row: 0}) {
		t.Fatalf("anchor %#v", chat.anchor)
	}
	drawnTranscript(chat, 60, 24)
	scrollbarMouse(chat, tea.MouseMotionMsg{}, 0, 65535)
	if !anchorIsBottom(chat.anchor) {
		t.Fatalf("anchor %#v", chat.anchor)
	}
	scrollbarMouse(chat, tea.MouseReleaseMsg{}, 0, 65535)
	if chat.TranscriptScrollbarDragging() {
		t.Fatal("release stops capture")
	}
	scrollbarMouse(chat, tea.MouseMotionMsg{}, 0, 0)
	if !anchorIsBottom(chat.anchor) {
		t.Fatalf("anchor %#v", chat.anchor)
	}
	chat.entries.Append(core.ChatEntryPlain(2, core.ChatRoleAgent, "new output"))
	rows := drawnTranscript(chat, 60, 24)
	if !shows(rows, "new output") {
		t.Fatalf("%#v", rows)
	}
}

func TestGrabbingScrollbarThumbDoesNotJumpAndPreservesGrabOffset(t *testing.T) {
	chat := scrollbarChat()
	var reply strings.Builder
	for line := range 40 {
		fmt.Fprintf(&reply, "line %d\n", line)
	}
	editEntry(chat, 0, func(entry *core.ChatEntry) { *entry = core.ChatEntryPlain(1, core.ChatRoleAgent, reply.String()) })
	chat.anchor = TranscriptAnchorBottom{}
	drawnTranscript(chat, 60, 24)
	geometry := transcriptScrollbarGeometry(t, chat)
	if geometry.Thumb.Dy() <= 1 {
		t.Fatalf("thumb %v", geometry.Thumb)
	}
	grabRow := geometry.Thumb.Max.Y - 1
	scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Track.Min.X, grabRow)
	// The bottom of the scrollbar follows new output, held or not.
	chat.entries.Append(core.ChatEntryPlain(2, core.ChatRoleAgent, "new output"))
	if rows := drawnTranscript(chat, 60, 24); !shows(rows, "new output") {
		t.Fatalf("%#v", rows)
	}
	if !anchorIsBottom(chat.anchor) || !chat.TranscriptScrollbarDragging() {
		t.Fatalf("anchor %#v, dragging %v", chat.anchor, chat.TranscriptScrollbarDragging())
	}
	if got := transcriptScrollbarGeometry(t, chat); got != geometry {
		t.Fatalf("the thumb moved: %+v, was %+v", got, geometry)
	}
	scrollbarMouse(chat, tea.MouseMotionMsg{}, geometry.Track.Min.X, grabRow-1)
	if _, ok := chat.anchor.(TranscriptAnchorRow); !ok {
		t.Fatalf("anchor %#v", chat.anchor)
	}
	if got := chat.transcriptScrollbar.pointer.GrabOffset(); got != geometry.Thumb.Dy()-1 {
		t.Fatalf("grab offset %d", got)
	}
}

func TestScrollbarKeepsUnseenHistoryLazyAndCancelsDragOnResize(t *testing.T) {
	chat := newTranscriptChat()
	chat.entries = client.NewEntryList(nil)
	for index := range uint64(1000) {
		chat.entries.Append(core.ChatEntryPlain(index, core.ChatRoleUser, "message"))
	}
	drawnTranscript(chat, 60, 24)
	drawn := 0
	for _, entry := range chat.renderCache.entries {
		if entry != nil {
			drawn++
		}
	}
	if drawn >= 30 {
		t.Fatalf("%d entries were drawn", drawn)
	}
	geometry := transcriptScrollbarGeometry(t, chat)
	scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)
	drawnTranscript(chat, 40, 20)
	if chat.TranscriptScrollbarDragging() {
		t.Fatal("a resize cancels the drag")
	}
}

func TestScrollbarDragKeepsItsMappingWhenHistoryRendersOrOutputArrives(t *testing.T) {
	chat := newTranscriptChat()
	chat.entries = client.NewEntryList(nil)
	for index := range uint64(100) {
		chat.entries.Append(core.ChatEntryPlain(index, core.ChatRoleUser, strings.Repeat("long message\n", 20)))
	}
	drawnTranscript(chat, 60, 24)
	geometry := transcriptScrollbarGeometry(t, chat)
	scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)
	estimates := slices.Clone(chat.transcriptScrollbar.estimates)
	row := geometry.Track.Min.Y + geometry.Track.Dy()/2
	scrollbarMouse(chat, tea.MouseMotionMsg{}, geometry.Track.Min.X, row)
	drawnTranscript(chat, 60, 24)
	chat.entries.Append(core.ChatEntryPlain(100, core.ChatRoleAgent, "new output"))
	drawnTranscript(chat, 60, 24)
	if !chat.TranscriptScrollbarDragging() {
		t.Fatal("the drag survives")
	}
	if !slices.Equal(chat.transcriptScrollbar.estimates, estimates) {
		t.Fatal("the estimates stay frozen during the drag")
	}
	anchor := chat.anchor
	scrollbarMouse(chat, tea.MouseMotionMsg{}, geometry.Track.Min.X, row)
	drawnTranscript(chat, 60, 24)
	if chat.anchor != anchor {
		t.Fatalf("anchor %#v, want %#v", chat.anchor, anchor)
	}
}

// Hard-won: #2292: a transcript update ended a scrollbar drag, and older
// history arriving also moved the thumb; a drag motion between an update and
// the next draw panicked.
func TestAHeldScrollbarThumbMovesOnlyWithThePointer(t *testing.T) {
	reply := func(position uint64, text string) *core.TranscriptItem {
		return agentMessageItem(fmt.Sprintf("agent:%d", position), position, text)
	}
	items := make([]*core.TranscriptItem, 0, 600)
	for position := uint64(1); position <= 600; position++ {
		item := reply(position, fmt.Sprintf("message %d\n", position)+strings.Repeat("a line\n", int(position%9)))
		if position%50 == 0 {
			item = userTranscriptItem(position, fmt.Sprintf("message %d", position))
		}
		items = append(items, item)
	}
	apply := func(chat *ChatState, items []*core.TranscriptItem) {
		session := core.MaterializedSessionEmpty("drag")
		session.Transcript = items
		session.AppliedEventOrdinal = chat.latestSeq + 1
		chat.ApplyMaterialized(&session, nil, nil)
	}
	for _, step := range []struct {
		name   string
		update func(chat *ChatState, session *core.MaterializedSession)
	}{
		{"a message arrives", func(chat *ChatState, _ *core.MaterializedSession) {
			apply(chat, append(slices.Clone(items), reply(601, strings.Repeat("new\n", 80))))
		}},
		{"every message grows", func(chat *ChatState, _ *core.MaterializedSession) {
			grown := make([]*core.TranscriptItem, 0, len(items))
			for _, item := range items {
				grown = append(grown, reply(item.Position, fmt.Sprintf("message %d\n", item.Position)+strings.Repeat("grown\n", 30)))
			}
			apply(chat, grown)
		}},
		{"messages above the view go", func(chat *ChatState, _ *core.MaterializedSession) {
			apply(chat, slices.Delete(slices.Clone(items), 350, 440))
		}},
		{"messages below the view go", func(chat *ChatState, _ *core.MaterializedSession) {
			apply(chat, slices.Delete(slices.Clone(items), 560, 590))
		}},
		{"the thumb moves, and messages above the view go", func(chat *ChatState, session *core.MaterializedSession) {
			geometry := transcriptScrollbarGeometry(t, chat)
			scrollbarMouse(chat, tea.MouseMotionMsg{}, geometry.Track.Min.X, geometry.Track.Min.Y)
			apply(chat, slices.Delete(slices.Clone(items), 350, 440))
		}},
	} {
		// A motion can reach the chat before the update is drawn.
		for _, drawFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, drawn first %v", step.name, drawFirst), func(t *testing.T) {
				session := core.MaterializedSessionEmpty("drag")
				// Every update below also brings the older messages.
				session.Transcript = items[344:]
				session.AppliedEventOrdinal = 600
				chat := ChatStateFromMaterialized(&session, nil, nil)
				drawnTranscript(chat, 60, 24)
				geometry := transcriptScrollbarGeometry(t, chat)
				middle := geometry.Track.Min.Y + geometry.Track.Dy()/2
				// messageAt is the message the thumb leads to on a track row.
				messageAt := func(row int) uint64 {
					scrollbarMouse(chat, tea.MouseMotionMsg{}, geometry.Track.Min.X, row)
					anchor, ok := chat.anchor.(TranscriptAnchorRow)
					if !ok {
						return math.MaxUint64
					}
					return chat.entries.At(anchor.Entry).StartSeq
				}
				scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)
				var messages []uint64
				for row := geometry.Track.Min.Y; row < geometry.Track.Max.Y; row++ {
					messages = append(messages, messageAt(row))
				}
				message := messageAt(middle)
				drawnTranscript(chat, 60, 24)
				held := transcriptScrollbarGeometry(t, chat)

				step.update(chat, &session)
				if drawFirst {
					drawnTranscript(chat, 60, 24)
				}
				if got := messageAt(middle); got != message {
					t.Fatalf("the same pointer row shows message %d, was %d", got, message)
				}
				drawnTranscript(chat, 60, 24)
				if !chat.TranscriptScrollbarDragging() {
					t.Fatal("the update ended the drag")
				}
				if got := transcriptScrollbarGeometry(t, chat); got != held {
					t.Fatalf("the thumb moved under the pointer: %+v, was %+v", got, held)
				}
				for index, before := range messages {
					got := messageAt(geometry.Track.Min.Y + index)
					remains := slices.ContainsFunc(chat.entries.Range(0, chat.entries.Len()), func(entry core.ChatEntry) bool { return entry.StartSeq == before })
					if remains && got != before || got < before {
						t.Fatalf("track row %d shows message %d, was %d", index, got, before)
					}
				}

				// Release measures the conversation as it is now.
				scrollbarMouse(chat, tea.MouseReleaseMsg{}, geometry.Track.Min.X, middle)
				assertDrawsLikeAFreshView(t, "after release", chat)
			})
		}
	}
}

// The live transcript is the newest 512 items, so each new item drops the
// oldest one, also while older history is still being converted.
//
// Hard-won: #2355: a removal before the loaded items left the view on
// "loading", and history that kept changing was never loaded.
// Hard-won: 93fa5d9a: a same-size compaction rewrite let stale history match
// the current transcript.
func TestUpdatesKeepTheViewAndTheHistory(t *testing.T) {
	tool := func(position uint64, status, newText string) *core.TranscriptItem {
		return fixtureItem(position, fmt.Sprintf("item %04d", position), core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(json.RawMessage(fmt.Sprintf(
				`{"toolCallId":"%d","title":"Edit","kind":"edit","status":"%s","content":[{"type":"diff","path":"/%d.go","oldText":"a\n","newText":%q}]}`,
				position, status, position, newText))),
		})
	}
	reply := func(position uint64, id int, text string) *core.TranscriptItem {
		return agentMessageItem(fmt.Sprintf("item %04d", id), position, text+strings.Repeat("\na line", id%5))
	}
	var opened []*core.TranscriptItem
	for id := 1; id <= 512; id++ {
		switch {
		case id == 256 || id == 257:
			// One delivery, so one position, split between the pending and the
			// loaded items.
			key := fmt.Sprintf("mail %d", id)
			opened = append(opened, fixtureItem(256, core.MessageItemID(key), core.TranscriptBodyMessage{
				Event: &core.MailboxEvent{Key: key, Body: core.MailboxEventBodyParentMessage{Text: key}},
			}))
		case id%10 == 0:
			status := "in_progress"
			if id%20 == 0 {
				status = "completed"
			}
			opened = append(opened, tool(uint64(id), status, "b\n"))
		default:
			opened = append(opened, reply(uint64(id), id, fmt.Sprintf("message %d", id)))
		}
	}
	without := func(from, to int) []*core.TranscriptItem {
		return slices.Delete(slices.Clone(opened), from-1, to)
	}
	replacing := func(item *core.TranscriptItem) []*core.TranscriptItem {
		items := slices.Clone(opened)
		items[item.Position-1] = item
		return items
	}
	after := func(removed, added int) []*core.TranscriptItem {
		items := slices.Clone(opened[removed:])
		for id := 513; id < 513+added; id++ {
			items = append(items, reply(uint64(id), id, "new"))
		}
		return items
	}
	var rewritten []*core.TranscriptItem
	for id := 1001; id <= 1512; id++ {
		rewritten = append(rewritten, reply(uint64(id), id, "rewritten"))
	}
	for _, step := range []struct {
		name    string
		session string
		updates [][]*core.TranscriptItem
		// gone is whether nothing at or below the top of the view remains.
		gone bool
		// next is the message at the top of the view after each update, if
		// the one the reader was at is removed and later ones remain.
		next []string
	}{
		{name: "a new message drops the oldest", updates: [][]*core.TranscriptItem{after(1, 1)}},
		{name: "three new messages drop one each", updates: [][]*core.TranscriptItem{after(1, 1), after(2, 2), after(3, 3)}},
		{name: "every pending item goes", updates: [][]*core.TranscriptItem{after(256, 256)}},
		{name: "an older item returns", updates: [][]*core.TranscriptItem{append([]*core.TranscriptItem{reply(0, 0, "older")}, opened...)}},
		{name: "the item before the view goes", updates: [][]*core.TranscriptItem{without(256, 256)}},
		{name: "the top message goes", updates: [][]*core.TranscriptItem{without(257, 257)}, next: []string{"item 0258"}},
		{name: "the top messages go one by one", updates: [][]*core.TranscriptItem{without(257, 257), without(257, 258), without(257, 259)}, next: []string{"item 0258", "item 0259", "item 0260"}},
		{name: "many messages go at once", updates: [][]*core.TranscriptItem{after(300, 300)}, next: []string{"item 0301"}},
		{name: "the newest messages go", updates: [][]*core.TranscriptItem{opened[:300]}},
		{name: "every loaded message goes", updates: [][]*core.TranscriptItem{opened[:256]}, gone: true},
		{name: "a rewrite of the same length", updates: [][]*core.TranscriptItem{rewritten}, gone: true},
		{name: "a shorter rewrite", updates: [][]*core.TranscriptItem{rewritten[:100]}, gone: true},
		{name: "a cleared conversation", updates: [][]*core.TranscriptItem{nil}, gone: true},
		{name: "a pending message is edited", updates: [][]*core.TranscriptItem{replacing(reply(99, 99, "edited"))}},
		{name: "a pending edit ends", updates: [][]*core.TranscriptItem{replacing(tool(110, "completed", "b\nc\n"))}},
		// The same revision, so only the content differs.
		{name: "a finished edit changes", updates: [][]*core.TranscriptItem{replacing(tool(100, "completed", "b\nc\n"))}},
		{name: "another session", session: "other", updates: [][]*core.TranscriptItem{rewritten}, gone: true},
		{name: "another session at the same positions", session: "other", updates: [][]*core.TranscriptItem{opened}, gone: true},
	} {
		t.Run(step.name, func(t *testing.T) {
			session := core.MaterializedSessionEmpty("history")
			session.Transcript = opened
			session.AppliedEventOrdinal = 2000
			fixture := client.NewReplacementSessionTestFixture("history", 12)
			view := managedView(session)
			fixture.ReplacementView.SendReplace(view)
			handle, err := fixture.Control.Session(context.Background(), "history")
			if err != nil {
				t.Fatal(err)
			}
			// Opening starts the conversion. Its result waits for the pump below.
			active := activeOpenChat(t, handle, nil, fixture.Control, SessionHeaderIdentity{}, "")
			chat := active.ChatState
			chat.setAnchor(TranscriptAnchorRow{Entry: 256, Row: 0})
			drawnTranscript(chat, 60, 24)
			geometry := transcriptScrollbarGeometry(t, chat)
			scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)

			top := opened[256].StableID
			check := func(when string) {
				t.Helper()
				if rows := drawnTranscript(chat, 60, 24); shows(rows, "Loading") {
					t.Fatalf("%s: the view waits for history:\n%s", when, strings.Join(rows, "\n"))
				}
				if step.gone {
					if !anchorIsBottom(chat.anchor) {
						t.Fatalf("%s: anchor %#v", when, chat.anchor)
					}
					return
				}
				anchor, ok := chat.anchor.(TranscriptAnchorRow)
				if !ok || anchor.Row != 0 || *chat.entries.At(anchor.Entry).StableID != top {
					t.Fatalf("%s: anchor %#v, want %s", when, chat.anchor, top)
				}
				if got := transcriptScrollbarGeometry(t, chat); got != geometry || !chat.TranscriptScrollbarDragging() {
					t.Fatalf("%s: thumb %+v, was %+v, dragging %v", when, got, geometry, chat.TranscriptScrollbarDragging())
				}
			}
			for index, items := range step.updates {
				if step.next != nil {
					top = step.next[index]
				}
				if step.session != "" {
					session.SessionID = step.session
				}
				session.Transcript = items
				session.AppliedEventOrdinal++
				fixture.ReplacementView.SendReplace(managedView(session))
				chat.ApplyMaterialized(&session, nil, nil)
				check("after an update")
			}
			diffstats := map[string][]string{}
			for _, item := range session.Transcript {
				if summary, ok := transcript.MaterializedToolDiffstats(item); ok {
					diffstats[item.StableID] = summary
				}
			}
			want := client.MaterializedChatEntriesWithDiffstats(&session, diffstats)
			activePumpUntil(t, active, 30*time.Second, func() bool {
				check("while the history arrives")
				return chatEntriesEqual(t, chat.entries.Range(0, chat.entries.Len()), want)
			}, "the older history or its diff summaries never matched the transcript")
			if notice, ok := chat.Notice(); ok {
				t.Fatalf("notice %q", notice)
			}
		})
	}
}

// A saved position outlives the view it came from, so its message can be gone
// before the reopened view starts, or while that view waits for older history.
func TestAReopenedViewWhoseMessageIsGoneShowsTheNextOne(t *testing.T) {
	session := longMaterializedSession(2 * uint64(TailSeedItems))
	without := func(count int) *core.MaterializedSession {
		updated := cloneMaterializedSession(session)
		updated.Transcript = updated.Transcript[count:]
		updated.AppliedEventOrdinal += uint64(count)
		return updated
	}
	chat := ChatStateFromMaterialized(session, nil, nil)
	chat.setAnchor(TranscriptAnchorRow{Entry: 1, Row: 3})
	saved := chat.TranscriptPosition()

	for _, step := range []struct {
		name            string
		opened, updated int
	}{
		{name: "gone before it opens", opened: 5, updated: 5},
		{name: "gone while it waits", opened: 0, updated: 5},
	} {
		t.Run(step.name, func(t *testing.T) {
			reopened := ChatStateFromMaterialized(without(step.opened), nil, nil)
			reopened.RestoreTranscriptPosition(saved)
			reopened.ApplyMaterialized(without(step.updated), nil, nil)
			drawnTranscript(reopened, 60, 24)
			if want := (TranscriptAnchorRow{Entry: 0, Row: 0}); reopened.anchor != TranscriptAnchor(want) {
				t.Fatalf("anchor %#v, want %#v", reopened.anchor, want)
			}
		})
	}
}

// The reader did not choose the revealed reply, so losing it must not leave the
// view parked on the message after it.
func TestAViewWhoseRevealedReplyIsGoneFollowsNewRows(t *testing.T) {
	session := core.MaterializedSessionEmpty("reveal")
	session.Transcript = []*core.TranscriptItem{agentMessageItem("agent:1", 1, "opening reply")}
	for position := uint64(2); position <= 60; position++ {
		session.Transcript = append(session.Transcript, fixtureSystemItem(position))
	}
	session.AppliedEventOrdinal = 60
	chat := ChatStateFromMaterialized(&session, nil, nil)
	if rows := drawnTranscript(chat, 60, 24); !shows(rows, "opening reply") {
		t.Fatalf("%#v", rows)
	}
	saved := chat.TranscriptPosition()
	for newest := uint64(60); newest <= 61; newest++ {
		updated := cloneMaterializedSession(&session)
		updated.Transcript = updated.Transcript[1:]
		if newest > 60 {
			updated.Transcript = append(updated.Transcript, fixtureSystemItem(newest))
		}
		updated.AppliedEventOrdinal = 61
		live := ChatStateFromMaterialized(&session, nil, nil)
		drawnTranscript(live, 60, 24)
		live.ApplyMaterialized(updated, nil, nil)
		reopened := ChatStateFromMaterialized(updated, nil, nil)
		reopened.RestoreTranscriptPosition(saved)
		for _, view := range []*ChatState{live, reopened} {
			rows := drawnTranscript(view, 60, 24)
			if !shows(rows, fmt.Sprintf("notice %d", newest)) || !anchorIsBottom(view.anchor) {
				t.Fatalf("newest %d: anchor %#v: %#v", newest, view.anchor, rows)
			}
		}
	}
}

// Messages from one delivery share a position, so only their IDs say which one
// comes next.
func TestARemovedMessageLeadsToTheNextOneOfItsDelivery(t *testing.T) {
	session := core.MaterializedSessionEmpty("delivery")
	for _, key := range []string{"a", "b", "c"} {
		session.Transcript = append(session.Transcript, fixtureItem(1, core.MessageItemID(key), core.TranscriptBodyMessage{
			Event: &core.MailboxEvent{Key: key, Body: core.MailboxEventBodyParentMessage{Text: key}},
		}))
	}
	for position := uint64(2); position <= 60; position++ {
		session.Transcript = append(session.Transcript, fixtureSystemItem(position))
	}
	session.AppliedEventOrdinal = 60
	for top := range 3 {
		chat := ChatStateFromMaterialized(&session, nil, nil)
		chat.setAnchor(TranscriptAnchorRow{Entry: top, Row: 1})
		updated := cloneMaterializedSession(&session)
		updated.Transcript = slices.Delete(updated.Transcript, top, top+1)
		updated.AppliedEventOrdinal++
		chat.ApplyMaterialized(updated, nil, nil)
		drawnTranscript(chat, 60, 24)
		if want := (TranscriptAnchorRow{Entry: top, Row: 0}); chat.anchor != TranscriptAnchor(want) {
			t.Fatalf("removed %s: anchor %#v, want %#v", session.Transcript[top].StableID, chat.anchor, want)
		}
	}
}

// Rows from one delivery, receipts and /help can share a position. The reader
// stays at the same row while it remains, and moves to the next one drawn when
// it leaves, in the open view and in one reopened from a terminal handoff.
func TestAReaderAtASharedPositionStaysOrMovesToTheNextRow(t *testing.T) {
	session := core.MaterializedSessionEmpty("shared")
	for position := uint64(1); position <= 40; position++ {
		if position != 20 {
			session.Transcript = append(session.Transcript, fixtureSystemItem(position))
			continue
		}
		for _, key := range []string{"a", "b"} {
			session.Transcript = append(session.Transcript, fixtureItem(20, core.MessageItemID(key), core.TranscriptBodyMessage{
				Event: &core.MailboxEvent{Key: key, Body: core.MailboxEventBodyParentMessage{Text: key}},
			}))
		}
		steered := fixtureUserItem(20)
		steered.StableID = "user:steered"
		session.Transcript = append(session.Transcript,
			fixtureItem(20, core.MailboxEventsItemPrefix+"c", core.TranscriptBodySystem{Text: "Mailbox events:\n  - c"}), steered)
	}
	session.AppliedEventOrdinal = 40

	handoff := func(t *testing.T, chat *ChatState) TranscriptPosition {
		t.Helper()
		encoded, err := json.Marshal(chat.TranscriptPosition())
		if err != nil {
			t.Fatal(err)
		}
		var position TranscriptPosition
		if err := json.Unmarshal(encoded, &position); err != nil {
			t.Fatal(err)
		}
		return position
	}
	check := func(t *testing.T, when string, chat *ChatState, id string, row int) {
		t.Helper()
		anchor, ok := chat.anchor.(TranscriptAnchorRow)
		if !ok {
			t.Fatalf("%s: anchor %#v, want %s", when, chat.anchor, id)
		}
		entry := chat.entries.At(anchor.Entry)
		if got := entryID(&entry); got != id || anchor.Row != row {
			t.Fatalf("%s: at %s row %d, want %s row %d", when, got, anchor.Row, id, row)
		}
	}

	for _, step := range []struct {
		name string
		at   uint64
		help int
		rows []string
	}{
		{name: "a delivery and receipts", at: 20, rows: []string{
			"message:a", "message:b", core.MailboxEventsItemPrefix + "c", "user:steered", "receipt z", "receipt x", "receipt y", "system:21",
		}},
		{name: "receipts from before the first item", at: 0, rows: []string{"receipt z", "receipt x", "receipt y", "system:1"}},
		{name: "help and receipts at the end", at: 40, help: 2, rows: []string{
			"system:40", "help", "help", "receipt z", "receipt x", "receipt y",
		}},
	} {
		// The clock went back before the second receipt, and the third has the same
		// time as the first. The times differ in their number of digits.
		pending := func() []PendingSubmission {
			var receipts []PendingSubmission
			for index, id := range []string{"y", "z", "x"} {
				receipts = append(receipts, PendingSubmission{
					id: id, kind: SubmissionKindPrompt, payload: PromptPayloadText(id),
					status: pendingStatus{kind: pendingUnconfirmed}, finished: true,
					recordedAtMs: []int64{10, 9, 10}[index], submittedAfter: &step.at,
				})
			}
			return receipts
		}
		open := func(session *core.MaterializedSession) *ChatState {
			chat := ChatStateFromMaterialized(session, nil, nil)
			chat.restoreSubmissions(pending())
			for range step.help {
				chat.showHelp()
			}
			return chat
		}
		for offset, name := range step.rows {
			t.Run(fmt.Sprintf("%s/%d %s", step.name, offset, name), func(t *testing.T) {
				help := name == "help"
				receipt, isReceipt := strings.CutPrefix(name, "receipt ")
				at := func() (*ChatState, []string) {
					chat := open(&session)
					first := chat.entryIndex(func(entry *core.ChatEntry) bool {
						return entry.StartSeq == step.at
					})
					var ids []string
					for _, entry := range chat.entries.Range(first, first+len(step.rows)) {
						ids = append(ids, entryID(&entry))
					}
					chat.setAnchor(TranscriptAnchorRow{Entry: first + offset, Row: 1})
					return chat, ids
				}

				chat, ids := at()
				if isReceipt && !strings.HasSuffix(ids[offset], ":"+receipt) || !help && !isReceipt && ids[offset] != name {
					t.Fatalf("row %d is %s", offset, ids[offset])
				}
				chat.syncInlineSubmissions()
				check(t, "receipts redrawn", chat, ids[offset], 1)

				// Every transcript update drops the /help rows.
				updated := cloneMaterializedSession(&session)
				updated.AppliedEventOrdinal++
				if !help {
					updated.Transcript = append(updated.Transcript, fixtureSystemItem(41))
					chat, ids = at()
					position := handoff(t, chat)
					chat.ApplyMaterialized(updated, nil, nil)
					check(t, "updated", chat, ids[offset], 1)
					reopened := ChatStateFromMaterialized(updated, nil, nil)
					reopened.restoreSubmissions(pending())
					reopened.RestoreTranscriptPosition(position)
					check(t, "reopened", reopened, ids[offset], 1)
				}

				next := offset + 1
				for next < len(step.rows) && step.rows[next] == "help" {
					next++
				}
				if next == len(step.rows) {
					return
				}
				left := cloneMaterializedSession(&session)
				left.AppliedEventOrdinal++
				left.Transcript = slices.DeleteFunc(left.Transcript, func(item *core.TranscriptItem) bool {
					return item.StableID == name
				})
				if isReceipt {
					confirmed := fixtureUserItem(41)
					confirmed.StableID = "user:" + receipt
					left.Transcript = append(left.Transcript, confirmed)
				}
				chat, ids = at()
				position := handoff(t, chat)
				chat.ApplyMaterialized(left, nil, nil)
				check(t, "left", chat, ids[next], 0)
				reopened := ChatStateFromMaterialized(left, nil, nil)
				reopened.restoreSubmissions(pending())
				reopened.RestoreTranscriptPosition(position)
				check(t, "left before reopening", reopened, ids[next], 0)
			})
		}
	}

	// Previous builds saved an ID only for messages.
	for saved, want := range map[string]string{
		`{"Entry":{"start_seq":21,"row":1}}`:                         "system:21",
		`{"Entry":{"start_seq":20,"stable_id":null,"row":1}}`:        "message:a",
		`{"Entry":{"start_seq":20,"stable_id":"message:b","row":1}}`: "message:b",
		`{"Row":{"entry":21,"row":1}}`:                               core.MailboxEventsItemPrefix + "c",
	} {
		var position TranscriptPosition
		if err := json.Unmarshal([]byte(saved), &position); err != nil {
			t.Fatal(err)
		}
		reopened := ChatStateFromMaterialized(&session, nil, nil)
		reopened.RestoreTranscriptPosition(position)
		check(t, saved, reopened, want, 1)
	}
}

// The place of a removed message can lead to one that takes no rows, which
// must be passed over.
func TestTheScrollbarPassesOverHiddenEntriesWhereMessagesWereRemoved(t *testing.T) {
	for _, drawFirst := range []bool{true, false} {
		for _, drag := range []bool{true, false} {
			chat := newTranscriptChat()
			for index := range uint64(100) {
				entry := core.ChatEntryPlain(index, core.ChatRoleAgent, strings.Repeat("a line\n", 20))
				entry.RawOnly = index%2 == 1
				chat.entries.Append(entry)
			}
			chat.setAnchor(TranscriptAnchorRow{Entry: 40, Row: 0})
			drawnTranscript(chat, 60, 24)
			geometry := transcriptScrollbarGeometry(t, chat)
			top := geometry.Track.Min.Y
			if drag {
				scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)
			}
			chat.entries.Update(func(entries []core.ChatEntry) []core.ChatEntry { return slices.Delete(entries, 0, 1) })
			if drag && drawFirst {
				drawnTranscript(chat, 60, 24)
			}
			if drag {
				scrollbarMouse(chat, tea.MouseMotionMsg{}, geometry.Track.Min.X, top)
			} else {
				scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Track.Min.X, top)
			}
			anchor, ok := chat.anchor.(TranscriptAnchorRow)
			if !ok || anchor.Row != 0 || chat.entries.At(anchor.Entry).StartSeq != 2 {
				t.Fatalf("drawn first %v, drag %v: anchor %#v", drawFirst, drag, chat.anchor)
			}
		}
	}
}

// A mark stays on screen until the next draw, so it can be clicked after its
// message is gone or has moved.
func TestAMarkClickedBeforeTheNextDrawOpensOnlyItsOwnMessage(t *testing.T) {
	for _, removed := range []int{0, 1} {
		chat := markedScrollbarChat()
		drawnTranscript(chat, 60, 24)
		geometry := transcriptScrollbarGeometry(t, chat)
		mark := chat.transcriptScrollbar.marks[1]
		message := chat.entries.At(mark.entry).StartSeq
		before := chat.entries.At(chat.anchor.(TranscriptAnchorRow).Entry).StartSeq
		gone := mark.entry
		want := before
		if removed == 0 {
			// Another message goes, and this one moves up.
			gone, want = 0, message
		}
		position := chat.TranscriptPosition()
		chat.entries.Update(func(entries []core.ChatEntry) []core.ChatEntry { return slices.Delete(entries, gone, gone+1) })
		chat.RestoreTranscriptPosition(position)
		scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Track.Min.X, mark.trackRow)
		if chat.TranscriptScrollbarDragging() {
			t.Fatal("a mark click starts no drag")
		}
		if got := chat.entries.At(chat.anchor.(TranscriptAnchorRow).Entry).StartSeq; got != want {
			t.Fatalf("the click on message %d's mark shows message %d, want %d", message, got, want)
		}
	}
}

// The opening view moves by itself, to the latest reply and then back to the
// tail when something newer arrives. Holding the thumb is navigation, so it
// has to stop that.
func TestHoldingTheScrollbarThumbStopsTheOpeningReveal(t *testing.T) {
	chat := markedScrollbarChat()
	drawnTranscript(chat, 60, 24)
	if chat.revealedAnchor == nil {
		t.Fatal("the view opens on the latest reply")
	}
	anchor := chat.anchor
	geometry := transcriptScrollbarGeometry(t, chat)
	scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)
	chat.entries.Append(longReply(100))
	drawnTranscript(chat, 60, 24)
	if chat.anchor != anchor {
		t.Fatalf("anchor %#v, was %#v", chat.anchor, anchor)
	}
	if got := transcriptScrollbarGeometry(t, chat); got != geometry {
		t.Fatalf("the thumb moved: %+v, was %+v", got, geometry)
	}
}

func isASCII(text string) bool {
	for index := 0; index < len(text); index++ {
		if text[index] >= 0x80 {
			return false
		}
	}
	return true
}

// `symbols = "ascii"` is for a Linux console or a locale without UTF-8, so
// the conversation has to reach it as well as the borders and status marks.
// The role marks, the header's timestamp separator and the system rule were
// the last Unicode a session with one exchange in it still drew.
func TestTheASCIISymbolSetReachesTheTranscriptRoleMarksAndTimestamps(t *testing.T) {
	chat := newTranscriptChat()
	timed := func(seq uint64, role core.ChatRole, text string) core.ChatEntry {
		entry := core.ChatEntryPlain(seq, role, text)
		entry.RecordedAtMs = transcriptPtr(int64(75_600_000))
		return entry
	}
	chat.entries = client.NewEntryList([]core.ChatEntry{
		timed(1, core.ChatRoleUser, "ask"),
		timed(2, core.ChatRoleAgent, "answer"),
		core.ChatEntryPlain(3, core.ChatRoleThought, "consider"),
		timed(4, core.ChatRoleSystem, "harness session started"),
		core.ChatEntryTool(5, "Edit", nil, core.ToolStatusCompleted),
		core.ChatEntryPlain(6, core.ChatRolePlan, "step one"),
		core.ChatEntryPlain(7, core.ChatRolePlanProposal, "step two"),
	})
	chat.latestSeq = 7

	unicodeRows := transcriptText(chat, 60)
	if !slices.ContainsFunc(unicodeRows, func(line string) bool { return strings.HasPrefix(line, "● Agent · ") }) {
		t.Fatalf("the default set is unchanged: %#v", unicodeRows)
	}

	asciiChat := newTranscriptChat()
	asciiChat.entries = client.NewEntryList(chat.entries.Range(0, chat.entries.Len()))
	asciiChat.latestSeq = 7
	var ascii []string
	WithSymbols(core.SymbolSetAscii, func() {
		ascii = transcriptText(asciiChat, 60)
	})
	for _, line := range ascii {
		if !isASCII(line) {
			t.Fatalf("%q in %#v", line, ascii)
		}
	}
	for _, expected := range []string{"> You - ", "* Agent - ", "o Thinking", "- Mjolnir - "} {
		if !slices.ContainsFunc(ascii, func(line string) bool { return strings.HasPrefix(line, expected) }) {
			t.Fatalf("%q in %#v", expected, ascii)
		}
	}
}

// sessionDItem is one item of R10's session D, as its store held it.
func sessionDItem(t *testing.T, value string) *core.TranscriptItem {
	t.Helper()
	var item core.TranscriptItem
	if err := json.Unmarshal([]byte(value), &item); err != nil {
		t.Fatal(err)
	}
	return &item
}

// sessionDSleep is session D's `sleep 60` tool call with status, last
// changed at lastChangedAtMs.
func sessionDSleep(t *testing.T, status string, lastChangedAtMs int64) *core.TranscriptItem {
	t.Helper()
	return sessionDItem(t, fmt.Sprintf(`{
		"stable_id": "tool:exec-7ee05740-cd4d-46f7-acda-c5154d550799",
		"position": 27,
		"created_at_ms": 1790343723040,
		"last_changed_at_ms": %d,
		"body": {"kind": "tool", "call": {
			"toolCallId": "exec-7ee05740-cd4d-46f7-acda-c5154d550799",
			"title": "sleep 60", "kind": "execute", "status": %s,
			"rawInput": {"command": "sleep 60"}
		}}
	}`, lastChangedAtMs, transcriptJSONString(status)))
}

// R10-1, replayed in the order session D's journal recorded it. Esc ended
// the turn (the "Interrupted" marker, ordinal 35) while the `sleep 60` Codex
// had started kept running, because Codex owns that process; 48 s later the
// command's completion arrived (ordinal 45) and the row turned from
// "running" into "✓ Tool · done", as if the interrupted turn had finished
// the work.
// Hard-won: 5ff5884d: a tool finishing after interruption was rendered as done.
func TestAToolThatEndsAfterItsTurnWasInterruptedIsNotShownAsDone(t *testing.T) {
	prompt := sessionDItem(t, `{
		"stable_id": "user:prompt-7b3aba1e44a67b21c81f588fb67efd01",
		"position": 9,
		"created_at_ms": 1790343719503,
		"last_changed_at_ms": 1790343719503,
		"body": {"kind": "user", "content": [
			{"type": "text", "text": "Run the shell command sleep 60 and then say done."}
		]}
	}`)
	listing := sessionDItem(t, `{
		"stable_id": "tool:exec-listing",
		"position": 20,
		"created_at_ms": 1790343721000,
		"last_changed_at_ms": 1790343721500,
		"body": {"kind": "tool", "call": {
			"toolCallId": "exec-listing", "title": "ls", "kind": "execute",
			"status": "completed", "rawInput": {"command": "ls"}
		}}
	}`)
	interrupted := sessionDItem(t, `{
		"stable_id": "system:turn-interrupted:prompt-7b3aba1e44a67b21c81f588fb67efd01",
		"position": 35,
		"created_at_ms": 1790343735122,
		"last_changed_at_ms": 1790343735122,
		"body": {"kind": "system", "text": "Interrupted"}
	}`)
	// Ordinal 44: the turn has ended and the command is still running.
	session := core.MaterializedSessionEmpty("session-d")
	session.AppliedEventOrdinal = 44
	session.Transcript = []*core.TranscriptItem{
		prompt,
		listing,
		sessionDSleep(t, "in_progress", 1_790_343_723_040),
		interrupted,
	}
	chat := ChatStateFromMaterialized(&session, nil, nil)
	rows := transcriptText(chat, 80)
	if !shows(rows, "● sleep") {
		t.Fatalf("%#v", rows)
	}

	// Ordinal 45: the command ends on its own.
	session.AppliedEventOrdinal = 45
	session.Transcript[2] = sessionDSleep(t, "completed", 1_790_343_782_961)
	chat.ApplyMaterialized(&session, nil, nil)
	rows = transcriptText(chat, 80)
	if !shows(rows, "· ended after interrupt") {
		t.Fatalf("%#v", rows)
	}
	// The command that finished before the interruption is still done.
	if countContaining(rows, "✓ ls") != 1 {
		t.Fatalf("%#v", rows)
	}
	// The web viewer's rows come from the same entries.
	browser := TranscriptSnapshotFromMaterialized(&session).BrowserTranscript(nil)
	var labels []string
	for _, entry := range browser.Entries {
		labels = append(labels, entry.Label)
	}
	if !slices.Contains(labels, "Tool · ended after interrupt") || !slices.Contains(labels, "Tool · done") {
		t.Fatalf("%#v", labels)
	}
}

func clickTextAction(t *testing.T, chat *ChatState, rows []string, text string) ChatAction {
	t.Helper()
	column, row := renderedTextPosition(t, rows, text)
	return chat.HandleMouse(leftClick(column, row))
}

func assertAction(t *testing.T, got ChatAction, want ChatAction) {
	t.Helper()
	// The Debug forms carry every field of the actions these tests expect,
	// and read a nil action as ChatAction::None.
	if debugChatAction(got) != debugChatAction(want) {
		t.Fatalf("action %s, want %s", debugChatAction(got), debugChatAction(want))
	}
}

// Hard-won: 743ae5d4: underlined transcript links dropped their destinations and did nothing on click.
func TestClickingLinkTextOpensThatLinksDestination(t *testing.T) {
	chat := newTranscriptChat()
	chat.entries.Append(core.ChatEntryPlain(
		1,
		core.ChatRoleAgent,
		"See [the report](https://example.com/one) and [the notes](https://example.com/two).",
	))
	rows := drawnTranscript(chat, 80, 12)

	assertAction(t, clickTextAction(t, chat, rows, "notes"), ChatActionOpenLink{URL: "https://example.com/two"})
	assertAction(t, clickTextAction(t, chat, rows, "report"), ChatActionOpenLink{URL: "https://example.com/one"})
	assertAction(t, clickTextAction(t, chat, rows, "See"), ChatActionNone{})
}

func TestLinksWithTheSameTextOpenTheirOwnDestinations(t *testing.T) {
	chat := newTranscriptChat()
	chat.entries.Append(core.ChatEntryPlain(
		1,
		core.ChatRoleAgent,
		"First [issue](https://example.com/a)\n\nSecond [issue](https://example.com/b)",
	))
	rows := drawnTranscript(chat, 80, 12)
	second := slices.IndexFunc(rows, func(row string) bool { return strings.Contains(row, "Second") })
	if second < 0 {
		t.Fatal("second paragraph is drawn")
	}
	line := rows[second]
	offset := strings.Index(line, "issue")
	action := chat.HandleMouse(leftClick(displayWidth(line[:offset]), second))
	assertAction(t, action, ChatActionOpenLink{URL: "https://example.com/b"})
	assertAction(t, clickTextAction(t, chat, rows, "issue"), ChatActionOpenLink{URL: "https://example.com/a"})
}

func TestClickingANonWebLinkCopiesItInsteadOfOpeningIt(t *testing.T) {
	chat := newTranscriptChat()
	chat.entries.Append(core.ChatEntryPlain(
		1,
		core.ChatRoleAgent,
		"Run [this helper](file:///tmp/helper.sh) now.",
	))
	rows := drawnTranscript(chat, 80, 12)

	assertAction(t, clickTextAction(t, chat, rows, "helper"), ChatActionCopyLink{URL: "file:///tmp/helper.sh"})
}

// Hard-won: 743ae5d4: underlined transcript links did nothing on click, including wrapped spans.
func TestALinkWrappedAcrossRowsOpensFromItsContinuationRow(t *testing.T) {
	chat := newTranscriptChat()
	chat.entries.Append(core.ChatEntryPlain(
		1,
		core.ChatRoleAgent,
		"Please read [the open upstream report about integer division](https://example.com/issue) today.",
	))
	rows := drawnTranscript(chat, 28, 16)
	divisionRow := slices.IndexFunc(rows, func(row string) bool { return strings.Contains(row, "division") })
	if divisionRow < 0 {
		t.Fatal("link text is drawn")
	}
	if strings.Contains(rows[divisionRow], "Please") {
		t.Fatalf("the link must wrap for this test: %#v", rows)
	}
	assertAction(t, clickTextAction(t, chat, rows, "division"), ChatActionOpenLink{URL: "https://example.com/issue"})
	assertAction(t, clickTextAction(t, chat, rows, "today"), ChatActionNone{})

	standalone := newTranscriptChat()
	standalone.entries.Append(core.ChatEntryPlain(
		1,
		core.ChatRoleAgent,
		"[alpha bravo charlie delta echo foxtrot golf](https://example.com/only)",
	))
	standaloneRows := drawnTranscript(standalone, 20, 16)
	expected := ChatActionOpenLink{URL: "https://example.com/only"}

	for _, word := range []string{"alpha", "echo", "golf"} {
		got := clickTextAction(t, standalone, standaloneRows, word)
		if !reflect.DeepEqual(got, ChatAction(expected)) {
			t.Fatalf("%s: action %s in %#v", word, debugChatAction(got), standaloneRows)
		}
	}
}

func agentRows(text string, width int) (*ChatState, []string) {
	chat := newTranscriptChat()
	chat.entries.Append(core.ChatEntryPlain(1, core.ChatRoleAgent, text))
	rows := drawnTranscript(chat, width, 24)
	return chat, rows
}

func opens(url string) ChatAction {
	return ChatActionOpenLink{URL: url}
}

func TestAPlainURLOpensWithoutItsTrailingPunctuation(t *testing.T) {
	chat, rows := agentRows(
		"The report is at https://example.com/some_path/report. Also (see https://example.com/x).",
		100,
	)

	assertAction(t, clickTextAction(t, chat, rows, "some_path"), opens("https://example.com/some_path/report"))
	assertAction(t, clickTextAction(t, chat, rows, "example.com/x"), opens("https://example.com/x"))
	assertAction(t, clickTextAction(t, chat, rows, "report is"), ChatActionNone{})
}

func TestAURLInsideALinkLabelOpensTheLinksDestination(t *testing.T) {
	chat, rows := agentRows("[https://example.com/label](https://example.com/dest)", 80)

	assertAction(t, clickTextAction(t, chat, rows, "label"), opens("https://example.com/dest"))
}

// assertDrawsLikeAFreshView draws chat, and a view that never drew before
// over the same entries, and wants the same screen and scrollbar metrics.
func assertDrawsLikeAFreshView(t *testing.T, step string, chat *ChatState) {
	t.Helper()
	// Estimates cover only rows not drawn yet, so the changes at the end of
	// the conversation have to stay off screen.
	chat.setAnchor(TranscriptAnchorRow{Entry: 0, Row: 0})
	fresh := newTranscriptChat()
	fresh.entries = client.NewEntryList(chat.entries.Range(0, chat.entries.Len()))
	fresh.renderMode = chat.renderMode
	fresh.toolDisplay = chat.toolDisplay
	fresh.anchor = chat.anchor
	fresh.revealLatestAgentOnDraw = false
	got := drawnTranscript(chat, 60, 24)
	want := drawnTranscript(fresh, 60, 24)
	if !slices.Equal(chat.transcriptScrollbar.estimates, fresh.transcriptScrollbar.estimates) {
		t.Fatalf("%s: estimates\n%v, a fresh view has\n%v",
			step, chat.transcriptScrollbar.estimates, fresh.transcriptScrollbar.estimates)
	}
	if !slices.Equal(chat.transcriptScrollbar.userMessages, fresh.transcriptScrollbar.userMessages) {
		t.Fatalf("%s: user messages %v, a fresh view has %v",
			step, chat.transcriptScrollbar.userMessages, fresh.transcriptScrollbar.userMessages)
	}
	// The composer and the status rows below it are not the transcript's.
	height := transcriptScrollbarGeometry(t, chat).Track.Max.Y
	if !slices.Equal(got[1:height], want[1:height]) {
		t.Fatalf("%s: drew\n%s\na fresh view draws\n%s",
			step, strings.Join(got[1:height], "\n"), strings.Join(want[1:height], "\n"))
	}
}

// Hard-won: #1983: every transcript update wrapped the whole conversation
// again to size the scrollbar.
//
// The view keeps its old row estimates across updates, so each step below
// changes entries far from the drawn rows, and the estimates have to follow.
// Every item keeps one timestamp: a revision cannot tell the versions apart.
func TestRowEstimatesFollowEveryTranscriptChangeAndOutliveTheOthers(t *testing.T) {
	plan := func(position uint64, steps int) *core.TranscriptItem {
		entries := make([]string, steps)
		for step := range entries {
			entries[step] = `{"content":"a step","priority":"medium","status":"pending"}`
		}
		return fixtureItem(position, fmt.Sprintf("plan:%d", position),
			core.TranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[` + strings.Join(entries, ",") + `]}`)})
	}
	reply := func(position uint64, words int) *core.TranscriptItem {
		return agentMessageItem(fmt.Sprintf("agent:%d", position), position, strings.Repeat("word ", words))
	}
	session := core.MaterializedSessionEmpty("estimates")
	for position := uint64(1); position <= 60; position++ {
		item := reply(position, int(position%7)*20)
		switch position % 5 {
		case 0:
			item = fixtureToolItem(position)
		case 1:
			item = userTranscriptItem(position, "a request")
		}
		session.Transcript = append(session.Transcript, item)
	}
	session.AppliedEventOrdinal = 60
	chat := ChatStateFromMaterialized(&session, nil, nil)
	apply := func(change func(items []*core.TranscriptItem) []*core.TranscriptItem) {
		session.Transcript = change(slices.Clone(session.Transcript))
		session.AppliedEventOrdinal++
		chat.ApplyMaterialized(&session, nil, nil)
	}
	replaceLast := func(item *core.TranscriptItem) {
		apply(func(items []*core.TranscriptItem) []*core.TranscriptItem {
			items[len(items)-1] = item
			return items
		})
	}
	add := func(item *core.TranscriptItem) {
		apply(func(items []*core.TranscriptItem) []*core.TranscriptItem { return append(items, item) })
	}
	assertDrawsLikeAFreshView(t, "opening", chat)

	add(reply(61, 10))
	assertDrawsLikeAFreshView(t, "a new message", chat)
	replaceLast(reply(61, 200))
	assertDrawsLikeAFreshView(t, "a message that grew", chat)
	apply(func(items []*core.TranscriptItem) []*core.TranscriptItem { return items[7:] })
	assertDrawsLikeAFreshView(t, "a window that slid", chat)
	apply(func(items []*core.TranscriptItem) []*core.TranscriptItem { return slices.Delete(items, 30, 33) })
	assertDrawsLikeAFreshView(t, "removed items", chat)

	tool := slices.IndexFunc(chat.entries.Range(0, chat.entries.Len()), func(entry core.ChatEntry) bool { return entry.StartSeq == 50 })
	chat.applyDiffstats(chat.entries.At(tool).Source.Item,
		[]string{"a.go +1 -1", "b.go +2 -2", "c.go +3 -3"}, nil)
	assertDrawsLikeAFreshView(t, "late diffstats", chat)

	add(plan(70, 2))
	assertDrawsLikeAFreshView(t, "a plan", chat)
	replaceLast(plan(70, 9))
	assertDrawsLikeAFreshView(t, "a longer plan", chat)

	// Unconfirmed submissions share the StartSeq of the plan they follow.
	chat.latestSeq = 70
	session.AppliedEventOrdinal = 70
	for id, lines := range []int{1, 12, 4} {
		id := strconv.Itoa(id)
		chat.beginSubmission(id, SubmissionKindPrompt, PromptPayloadText(strings.Repeat("a line\n", lines)), pendingSending)
		chat.unconfirmSubmission(id, "connection reset")
		assertDrawsLikeAFreshView(t, "unconfirmed submission "+id, chat)
	}
	shared := 0
	for index := range chat.entries.All() {
		if chat.entries.At(index).StartSeq == 70 {
			shared++
		}
	}
	if shared != 4 {
		t.Fatalf("%d entries at one StartSeq", shared)
	}
	chat.dismissSubmission("0")
	assertDrawsLikeAFreshView(t, "the first of three submissions gone", chat)
	replaceLast(plan(70, 3))
	assertDrawsLikeAFreshView(t, "the plan above the submissions changed", chat)
	apply(func(items []*core.TranscriptItem) []*core.TranscriptItem { return items[:len(items)-1] })
	assertDrawsLikeAFreshView(t, "the plan above the submissions gone", chat)

	// Entries without a source item, as a live replay builds them.
	last := chat.entries.Len() - 1
	for _, lines := range [][]core.PlanLine{{{Text: "one"}}, {{Text: "one"}, {Text: "two"}, {Text: "three"}}} {
		editEntry(chat, last, func(entry *core.ChatEntry) { *entry = core.ChatEntryPlan(70, lines) })
		assertDrawsLikeAFreshView(t, "a sourceless plan in a submission's place", chat)
	}
	for _, role := range []core.ChatRole{core.ChatRoleAgent, core.ChatRoleMessage} {
		editEntry(chat, last, func(entry *core.ChatEntry) {
			*entry = core.ChatEntryPlain(70, role, strings.Repeat("a line\n", 5))
			id := "message"
			entry.MessageID = &id
		})
		assertDrawsLikeAFreshView(t, "one text under another role", chat)
	}

	chat.renderMode = client.TranscriptRenderModeRaw
	assertDrawsLikeAFreshView(t, "raw mode", chat)
	toolCall := func(output string) *core.TranscriptItem {
		return fixtureItem(80, "tool:80", core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(
			`{"toolCallId":"80","title":"run","status":"in_progress","content":[{"type":"content","content":{"type":"text","text":"` + output + `"}}]}`))})
	}
	add(toolCall("short"))
	assertDrawsLikeAFreshView(t, "a tool call", chat)
	replaceLast(toolCall(strings.Repeat("output ", 100)))
	assertDrawsLikeAFreshView(t, "more output under the same title", chat)
	chat.renderMode = client.TranscriptRenderModeRich
	chat.toolDisplay = ToolDisplay{Layout: core.ToolOutputInline, OutputLines: 5}
	assertDrawsLikeAFreshView(t, "inline tool output", chat)

	// An update measures only what it changed. A mark on each kept estimate
	// shows that it was not made again.
	const mark = 1000
	for index := range chat.transcriptScrollbar.textEstimates {
		chat.transcriptScrollbar.textEstimates[index].rows += mark
	}
	position := session.Transcript[len(session.Transcript)-1].Position + 1
	add(reply(position, 30))
	drawnTranscript(chat, 60, 24)
	var measured []uint64
	for index, estimate := range chat.transcriptScrollbar.estimates {
		if estimate.rows > 0 && estimate.rows < mark && chat.renderCache.entries[index] == nil {
			measured = append(measured, chat.entries.At(index).StartSeq)
		}
	}
	if !slices.Contains(measured, position) || len(measured) > 3 {
		t.Fatalf("one new message measured the entries at %v", measured)
	}
}

func TestScrollingPastFoldedToolsKeepsTheMiddleCallClickable(t *testing.T) {
	chat := newTranscriptChat()
	middle := completedTool(6, "inspect")
	middle.ToolContent = []core.ToolDetail{{Text: "inspection result"}}
	rawOnly := core.ChatEntryPlain(9, core.ChatRoleSystem, "captured terminal output")
	rawOnly.RawOnly = true
	chat.entries.Append(
		completedTool(1, "hidden first"), thought(2, "superseded"),
		completedTool(3, "hidden second"), completedTool(4, "read"),
		completedTool(5, "search"), middle, thought(7, "latest"),
		completedTool(8, "edit"), rawOnly, completedTool(10, "build"), completedTool(11, "test"),
		completedTool(12, "lint"), completedTool(13, "format"), completedTool(14, "check"),
		core.ChatEntryPlain(15, core.ChatRoleUser, "continue"),
		thought(16, "next step"), completedTool(17, "verify"),
	)
	chat.expandedToolCalls = map[uint64]struct{}{6: {}}
	chat.anchor = TranscriptAnchorRow{Entry: 0, Row: 0}
	for _, want := range []string{"○ Thinking", "│ latest", "", "▸ 4 earlier tool calls", "▾ ✓ inspect", "│ inspect", "inspection result"} {
		rows := drawnTranscript(chat, 60, 12)
		if (want != "" && !strings.Contains(rows[1], want)) || !chat.scrollHistoryDown(1) {
			t.Fatalf("expected to scroll past %q, got %q", want, rows[1])
		}
	}
	for _, want := range []string{"✓ edit", "inspection result", "│ inspect", "▾ ✓ inspect"} {
		rows := drawnTranscript(chat, 60, 12)
		if !strings.Contains(rows[1], want) || !chat.scrollHistoryUp(1) {
			t.Fatalf("expected to scroll back from %q, got %q", want, rows[1])
		}
	}
	rows := drawnTranscript(chat, 60, 12)
	target := findClickTarget(t, chat, 6, "expanded middle call")
	if target.Rect.Min.Y != 2 || !strings.Contains(rows[1], "▸ 4 earlier tool calls") || !shows(rows, "inspection result") {
		t.Fatalf("expected expanded call below fold toggle, got %#v in %q", target, rows)
	}
	chat.HandleMouse(leftClick(target.Rect.Min.X, 2))
	chat.anchor = TranscriptAnchorBottom{}
	assertStrings(t, lineText(chat.viewport(60, 100).rows),
		"○ Thinking", "│ latest", "", "▸ 5 earlier tool calls",
		"✓ edit", "✓ build", "✓ test", "✓ lint", "✓ format", "✓ check", "",
		"❯ You", "│ continue", "",
		"○ Thinking", "│ next step", "", "✓ verify", "",
	)
}

func TestSelectionCrossesLongFoldedToolRun(t *testing.T) {
	chat := newTranscriptChat()
	const calls = selectionWalkBudget + 10
	entries := make([]core.ChatEntry, calls)
	for i := range entries {
		entries[i] = completedTool(uint64(i+1), "run")
	}
	chat.entries.Append(entries...)
	chat.entries.Append(core.ChatEntryPlain(calls+1, core.ChatRoleUser, "after the fold"))
	drawnTranscript(chat, 60, 24)
	top := transcriptPane(t, chat).TopRow
	distance, ok := chat.rowsBetween(AnchorRow{}, AnchorRow{entry: calls})
	if !ok || distance != client.DefaultVisibleToolGroupSize+2 {
		t.Fatalf("distance to following message = %d, %v", distance, ok)
	}
	text, ok := chat.TranscriptSelectionText(&SelectionRange{
		Start: NewContentPos(top, 0),
		End:   NewContentPos(top+int(distance)+1, 59),
	})
	if !ok || !strings.Contains(text, "after the fold") {
		t.Fatalf("selection across folded tools = %q, %v", text, ok)
	}
}
