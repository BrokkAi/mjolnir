// Port of the Codex tests of brokk-sessionwiki 0.34.30 tests/parse.rs.
//
// Golden-file tests for the session adapters: each fixture under
// testdata/codex is a small, realistic rollout including the edge cases the
// parser is supposed to handle (boilerplate dropping, schema variants,
// malformed lines).

package brokksessionwiki

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func codexFixture(rel string) string {
	return filepath.Join("testdata", rel)
}

// codexParseFixture is parse.rs's `parse(tool, rel)`: the named adapter
// through the registry, then ParseSession.
func codexParseFixture(t testing.TB, tool, rel string) *Session {
	t.Helper()
	adapter := ByName(tool)
	if adapter == nil {
		t.Fatalf("adapter %q exists", tool)
	}
	session, err := ParseSession(adapter, codexFixture(rel))
	if err != nil {
		t.Fatalf("parse succeeds: %v", err)
	}
	return session
}

func codexRoles(s *Session) []string {
	roles := []string{}
	for _, message := range s.Messages {
		roles = append(roles, message.Role.Label())
	}
	return roles
}

func codexToolLines(s *Session) []string {
	lines := []string{}
	for _, message := range s.Messages {
		if message.Role.Label() == "tool" {
			lines = append(lines, message.Text)
		}
	}
	return lines
}

// codex_session_with_schema_variants is TestParseCodexSessionWithSchemaVariants
// in parse_render_output_test.go, ported with the tool summaries it reads.

func TestCodexDeduplicatesUserMessageSchemaVariants(t *testing.T) {
	s := codexParseFixture(t, "codex", "codex/rollout-2026-07-13T07-05-40-duplicate-user.jsonl")

	if got, want := codexRoles(s), []string{"user"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("roles %v", got)
	}
	if s.Messages[0].Text != "Explain the synthetic parser failure." {
		t.Fatalf("%q", s.Messages[0].Text)
	}
}

func TestCodexDropsCurrentAgentsInstructionsBoilerplate(t *testing.T) {
	s := codexParseFixture(t, "codex", "codex/rollout-2026-07-13T16-06-13-agents-instructions.jsonl")

	if s.Title != "Fix the synthetic parser." {
		t.Fatalf("title %q", s.Title)
	}
	if got, want := codexRoles(s), []string{"user"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("roles %v", got)
	}
	for _, message := range s.Messages {
		if strings.HasPrefix(message.Text, "# AGENTS.md instructions") {
			t.Fatalf("boilerplate kept: %q", message.Text)
		}
	}
}

func TestCodexKeepsGenuinelyRepeatedPrompts(t *testing.T) {
	// Each prompt arrives in BOTH shapes (event_msg + response_item); the
	// dedup must cancel per PAIR, so a user who sends "continue" twice still
	// indexes two user messages - not one.
	s := codexParseFixture(t, "codex", "codex/rollout-2026-07-13T08-00-00-repeated-prompt.jsonl")

	if got, want := codexRoles(s), []string{"user", "assistant", "user"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("roles %v", got)
	}
	if s.Messages[0].Text != "continue" {
		t.Fatalf("%q", s.Messages[0].Text)
	}
	if s.Messages[2].Text != "continue" {
		t.Fatalf("%q", s.Messages[2].Text)
	}
}

func TestCodexParsesLegacyBareMessages(t *testing.T) {
	s := codexParseFixture(t, "codex", "codex/rollout-2025-08-25T00-04-27-bare-message.jsonl")

	if got, want := codexRoles(s), []string{"user", "assistant"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("roles %v", got)
	}
	if s.Title != "Parse the legacy synthetic rollout." {
		t.Fatalf("title %q", s.Title)
	}
}

func TestCodexIndexesCustomToolCalls(t *testing.T) {
	s := codexParseFixture(t, "codex", "codex/rollout-2026-07-13T16-05-05-custom-tool-call.jsonl")

	if got, want := codexRoles(s), []string{"user", "tool"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("roles %v", got)
	}
	if s.Messages[1].Text != "→ apply_patch(src/synthetic.rs) ⇒ pending" {
		t.Fatalf("%q", s.Messages[1].Text)
	}
}

func TestCodexStructuredToolCallsAndResultsAreSummarized(t *testing.T) {
	s := codexParseFixture(t, "codex", "codex/rollout-2026-10-06T12-00-00-structured-tools.jsonl")

	toolLines := codexToolLines(s)
	want := []string{
		"→ shell(cargo check) ⇒ ok · 1 line",
		"→ shell(cargo test) ⇒ error · 2 lines — error[E0425]: unresolved synthetic name",
		"→ shell(print-many) ⇒ ok · 10 lines",
		"→ apply_patch(src/codex_synthetic.rs) ⇒ ok · 2 lines",
		"→ shell(printf block output) ⇒ ok · 2 lines",
		"→ shell(older-result) ⇒ ok · 1 line",
		"→ shell(echo pending) ⇒ pending",
		"→ exec_command(git status --short && echo \"done\") ⇒ ok · 2 lines",
		"→ exec_command(pwd; rg -n needle missing.rs) ⇒ error · 3 lines — /home/dev/proj",
	}
	if !reflect.DeepEqual(toolLines, want) {
		t.Fatalf("got %q\nwant %q", toolLines, want)
	}
	for _, line := range toolLines {
		if strings.Contains(line, " {") {
			t.Fatalf("raw JSON in %q", line)
		}
	}
}

func TestCodexPlainTextCommandResultsCarryTheirExitCodes(t *testing.T) {
	s := codexParseFixture(t, "codex", "codex/rollout-2026-05-06T12-00-00-text-results.jsonl")

	want := []string{
		"→ exec_command(cargo test) ⇒ error · 2 lines — error[E0425]: unresolved synthetic name",
		"→ exec_command(cargo check) ⇒ ok · 1 line",
		"→ exec_command(sleep 30) ⇒ error · 1 line — timed out after 10s",
		"→ exec_command(pwd) ⇒ ok · 1 line",
	}
	if got := codexToolLines(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// An MCP tool's failure is stated only in the `mcp_tool_call_end` event
// (`isError`, or an `Err` result); the `function_call_output` beside it is
// plain text, so the call read as ok.
func TestCodexMcpToolFailuresAreMarkedAsErrors(t *testing.T) {
	s := codexParseFixture(t, "codex", "codex/rollout-2026-05-07T12-00-00-mcp-errors.jsonl")
	toolLines := codexToolLines(s)
	if len(toolLines) != 3 {
		t.Fatalf("%q", toolLines)
	}
	if !strings.Contains(toolLines[0], "⇒ error") {
		t.Fatalf("%s", toolLines[0])
	}
	if !strings.Contains(toolLines[1], "⇒ ok") {
		t.Fatalf("%s", toolLines[1])
	}
	if !strings.Contains(toolLines[2], "⇒ error") {
		t.Fatalf("%s", toolLines[2])
	}
}

// Some Codex rollouts record an MCP call only as its `mcp_tool_call_end`
// event, with no `function_call` or output beside it. Those calls were not
// indexed at all. A call that also has a `function_call` is not repeated.
// Mjolnir's own MCP calls keep their server on both paths (the paired
// call's namespace, the unpaired event's invocation server), so they
// render through the allowlist with only identifier fields. A paired call
// recorded without a namespace takes the server from its duplicate end
// event by call id, wherever the event falls; an event paired by
// identical arguments to a different tool's call leaves it untouched.
func TestCodexMcpCallsRecordedOnlyAsEventsAreIndexed(t *testing.T) {
	s := codexParseFixture(t, "codex", "codex/rollout-2026-07-08T12-00-00-mcp-events-only.jsonl")
	want := []string{
		"→ navigate(https://example.invalid/a) ⇒ ok · 2 lines",
		"→ navigate(https://example.invalid/b) ⇒ error · 1 line — tool call failed: timeout",
		"→ navigate(https://example.invalid/c) ⇒ ok · 1 line",
		"→ mj-agents.fetch(01234567, /repo/file) ⇒ ok · 1 line",
		"→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 1 line",
		"→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 1 line",
		"→ navigate(https://example.invalid/same) ⇒ pending",
		"→ mj-agents.send_message(01234567, accepted via mailbox) ⇒ ok · 1 line",
	}
	if got := codexToolLines(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}
