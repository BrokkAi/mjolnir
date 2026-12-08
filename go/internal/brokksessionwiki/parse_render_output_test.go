// Port of the parse.rs golden test brokk-sessionwiki 0.34.30
// tests/parse.rs codex_session_with_schema_variants, which reads a folded
// tool summary and renders its output through tool_summary::render_output.
// The fixture is tests/fixtures/codex/ copied byte for byte.

package brokksessionwiki

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func summaryFixtureParse(t *testing.T, tool, rel string) *Session {
	t.Helper()
	adapter := ByName(tool)
	if adapter == nil {
		t.Fatal("adapter exists")
	}
	session, err := ParseSession(adapter, filepath.Join("testdata", "fixtures", rel))
	if err != nil {
		t.Fatalf("parse succeeds: %v", err)
	}
	return session
}

func TestParseCodexSessionWithSchemaVariants(t *testing.T) {
	s := summaryFixtureParse(t, "codex",
		"codex/rollout-2026-06-11T13-00-00-019eb9b2-1466-7e93-8b85-5b596295e96b.jsonl")

	if s.Tool != "codex" {
		t.Fatalf("got %q", s.Tool)
	}
	if s.Project != "/home/dev/api-server" {
		t.Fatalf("got %q", s.Project)
	}
	if s.Title != "Write property-based tests for the rate limiter." {
		t.Fatalf("got %q", s.Title)
	}

	// environment_context boilerplate and reasoning are dropped; function
	// calls and their outputs become one compact Tool message each, while
	// both response_item and event_msg message shapes parse.
	var roles []string
	for _, m := range s.Messages {
		roles = append(roles, m.Role.Label())
	}
	if want := []string{"user", "tool", "tool", "assistant", "user", "assistant"}; !slices.Equal(roles, want) {
		t.Fatalf("got %v, want %v", roles, want)
	}
	for _, m := range s.Messages {
		if strings.Contains(m.Text, "environment_context") {
			t.Fatalf("boilerplate kept: %q", m.Text)
		}
	}
	if s.Messages[1].Text != "→ shell(cargo test) ⇒ pending" {
		t.Fatalf("got %q", s.Messages[1].Text)
	}
	if !strings.HasPrefix(s.Messages[2].Text, "→ shell(apply_patch *** Begin Patch") {
		t.Fatalf("got %q", s.Messages[2].Text)
	}
	if !strings.HasSuffix(s.Messages[2].Text, " ⇒ ok · 1 line") {
		t.Fatalf("got %q", s.Messages[2].Text)
	}
	for _, m := range s.Messages {
		if strings.Contains(m.Text, "10000 cases passed") {
			t.Fatalf("output leaked into the compact line: %q", m.Text)
		}
	}
	event, ok := s.Messages[2].Tool.(*ToolEventSummary)
	if !ok {
		t.Fatal("the apply_patch call should retain the anonymous structured result")
	}
	if event.Summary.Output == nil || *event.Summary.Output != "10000 cases passed" {
		t.Fatalf("got %v", event.Summary.Output)
	}
	rendered, ok := RenderOutput(&event.Summary, 8*1024, 80)
	if !ok || rendered != "```text\n10000 cases passed\n```" {
		t.Fatalf("got %q, %v", rendered, ok)
	}
	found := false
	for _, m := range s.Messages {
		if strings.Contains(m.Text, "2.1M ops/sec") {
			found = true
		}
	}
	if !found {
		t.Fatal("2.1M ops/sec missing")
	}
}
