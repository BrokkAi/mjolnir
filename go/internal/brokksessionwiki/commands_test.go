// Port of the briefing tests in brokk-sessionwiki 0.34.30 src/commands.rs.
//
// Not ported: a_printed_cd_quotes_a_folder_the_shell_would_split,
// parse_duration_units, neutralize_field_drops_fence_punctuation_and_controls,
// strip_controls_keep_newlines_preserves_markdown and
// parse_duration_rejects_out_of_range_instead_of_panicking test the
// standalone command line's helpers, which Mjolnir does not use.

package brokksessionwiki

import (
	"strings"
	"testing"
)

func TestABriefDoesNotCarryCredentialsOffTheMachine(t *testing.T) {
	// Every consumer of `brief_text` sends it somewhere: `brief` is written to
	// be pasted into another session, `recall` prints it for the same,
	// `summarize` pipes it to an external LLM CLI, and the MCP server hands it
	// to a connected agent. The index these same messages are stored in has
	// had credentials stripped since the beginning; this path had not.
	secret := "sk-abcdefghijklmnopqrstuvwxyz0123456789ABCD"
	// At a 1,600-char budget each message block is capped at 400 chars. The
	// raw token starts at byte 382 of this rendered block, so clipping first
	// would leave an 18-char prefix that no longer matches the redactor.
	// Redacting the complete body first leaves the whole marker.
	straddling := strings.Repeat("x", 366) + " " + secret + " " + strings.Repeat("z", 500)
	session := &Session{
		ID:      "s1",
		Tool:    "claude-code",
		Path:    "/tmp/" + secret + "/s.jsonl",
		Project: "/tmp/" + secret,
		Title:   "rotate " + secret,
		Messages: []Message{
			{Role: RoleUser, Text: "here is the key " + secret + " use it"},
			{Role: RoleAssistant, Text: straddling},
		},
	}
	out := briefText(session, 1600, false, true)
	if strings.Contains(out, secret) {
		t.Fatalf("the brief still carries it:\n%s", out)
	}
	if strings.Count(out, "[redacted:openai]") < 5 {
		t.Fatalf("title, project, source, and both complete bodies are redacted before budgeting:\n%s", out)
	}
	// Ordinary prose is untouched - the bar is high-confidence shapes only.
	if !strings.Contains(out, "here is the key") || !strings.Contains(out, "use it") {
		t.Fatalf("prose was changed:\n%s", out)
	}
}

// The library entry point an embedding program renders a briefing with: the
// same markdown the CLI prints, minus the local Source path.
func TestBriefMarkdownRendersASessionWithoutItsSourcePath(t *testing.T) {
	lines := 2
	session := &Session{
		ID:      "s1",
		Tool:    "mjolnir",
		Path:    "/home/someone/data/sessions/s1",
		Project: "/proj",
		Title:   "fix the parser",
		Messages: []Message{
			{Role: RoleUser, Text: "fix the parser"},
			{Role: RoleAssistant, Text: "done, the parser is fixed"},
			{
				Role: RoleTool,
				Text: "→ Edit(src/parse.rs) ⇒ ok · 2 lines",
				Tool: &ToolEventSummary{Summary: ToolSummary{
					Name:    "Edit",
					Args:    summaryJSON(t, `{"file_path":"src/parse.rs"}`),
					Output:  summaryStrPtr("patch output\ncontinued"),
					IsError: summaryBoolPtr(false),
					Lines:   &lines,
				}},
			},
		},
	}

	md := BriefMarkdown(session, 4000, true)
	for _, want := range []string{
		"**User:**\nfix the parser",
		"**Assistant:**\ndone, the parser is fixed",
		"> [tool] → Edit(src/parse.rs) ⇒ ok · 2 lines",
		"```text\npatch output\ncontinued\n```",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("missing %q in:\n%s", want, md)
		}
	}
	if strings.Contains(md, "/home/someone") {
		t.Fatal("the local source path must stay out of an embedder's briefing")
	}

	withoutTools := BriefMarkdown(session, 4000, false)
	if !strings.Contains(withoutTools, "> [tool] → Edit(src/parse.rs) ⇒ ok · 2 lines") {
		t.Fatalf("missing the tool line in:\n%s", withoutTools)
	}
	if strings.Contains(withoutTools, "patch output") {
		t.Fatalf("tool output without include_tools:\n%s", withoutTools)
	}
}
