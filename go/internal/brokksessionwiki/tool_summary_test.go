// Port of the tests in brokk-sessionwiki 0.34.30 src/tool_summary.rs.

package brokksessionwiki

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// Output that ends in a newline - most command output - was counted one line
// too many: "a\nb\n" read as 3 lines.
func TestATrailingNewlineIsNotALine(t *testing.T) {
	for _, c := range []struct {
		text string
		want int
	}{{"a\nb\n", 2}, {"a\nb", 2}, {"a\r\nb\r\n", 2}, {"", 0}} {
		if got := lineCount(c.text); got != c.want {
			t.Fatalf("lineCount(%q) = %d, want %d", c.text, got, c.want)
		}
	}
}

// summaryJSON is `json!(...)`: the text parsed as serde_json reads a Value.
func summaryJSON(t *testing.T, text string) any {
	t.Helper()
	value, ok := jsParse(text)
	if !ok {
		t.Fatalf("not JSON: %s", text)
	}
	return value
}

func summaryOf(name string, args any, output *string, isError *bool) ToolSummary {
	summary := ToolSummary{Name: name, Args: args, IsError: isError}
	if output != nil {
		lines := lineCount(*output)
		summary.Lines = &lines
		summary.Output = output
	}
	return summary
}

func summaryStrPtr(s string) *string { return &s }
func summaryBoolPtr(b bool) *bool    { return &b }

func summarySession(messages []Message) *Session {
	return &Session{
		ID:       "s1",
		Tool:     "test",
		Path:     "test.jsonl",
		Project:  "test",
		Title:    "test",
		Messages: messages,
	}
}

func TestRendersOkErrorPendingAndOrphanLines(t *testing.T) {
	render := func(summary ToolSummary) string { return RenderSummary(&summary) }
	for _, c := range []struct {
		summary ToolSummary
		want    string
	}{
		{
			summaryOf("Read", summaryJSON(t, `{"path":"src/a.rs"}`), summaryStrPtr("ok"), summaryBoolPtr(false)),
			"→ Read(src/a.rs) ⇒ ok · 1 line",
		},
		{
			summaryOf("Bash", summaryJSON(t, `{"command":"cargo test"}`), summaryStrPtr("\nfailed\nmore"), summaryBoolPtr(true)),
			"→ Bash(cargo test) ⇒ error · 3 lines — failed",
		},
		{
			summaryOf("Read", summaryJSON(t, `{}`), nil, nil),
			"→ Read({}) ⇒ pending",
		},
		{
			summaryOf("tool", summaryJSON(t, `{}`), summaryStrPtr(""), summaryBoolPtr(false)),
			"→ tool({}) ⇒ ok · 0 lines",
		},
		{
			summaryOf("tool", summaryJSON(t, `{}`), summaryStrPtr("a\nb"), summaryBoolPtr(false)),
			"→ tool({}) ⇒ ok · 2 lines",
		},
		{
			summaryOf("tool", summaryJSON(t, `{}`), summaryStrPtr("\n"), summaryBoolPtr(true)),
			"→ tool({}) ⇒ error · 1 line",
		},
		{
			summaryOf("Bash", summaryJSON(t, `{"command":"cargo test"}`), summaryStrPtr("{\n  \"message\": \"boom happened\",\n  \"is_error\": true\n}"), summaryBoolPtr(true)),
			"→ Bash(cargo test) ⇒ error · 4 lines — boom happened",
		},
		{
			summaryOf("tool", summaryJSON(t, `{}`), summaryStrPtr(`{"error":"kaput"}`), summaryBoolPtr(true)),
			"→ tool({}) ⇒ error · 1 line — kaput",
		},
		{
			summaryOf("tool", summaryJSON(t, `{}`), summaryStrPtr(`{"detail":"missing"}`), summaryBoolPtr(true)),
			`→ tool({}) ⇒ error · 1 line — {"detail":"missing"}`,
		},
	} {
		if got := render(c.summary); got != c.want {
			t.Fatalf("got %q, want %q", got, c.want)
		}
	}
}

// A trimmed native row's stored snippet is rendered as-is: Output
// holds the snippet itself, so deriving the suffix from Output would
// recut it (here Output is still the old "{" line, which must not win).
func TestRenderSummaryShowsStoredErrorSnippetAsIs(t *testing.T) {
	snippet := strings.TrimSpace(strings.Repeat("unwrapped error ", 15))
	output := "{"
	lines := 6
	summary := ToolSummary{
		Name:         "tool",
		Args:         summaryJSON(t, `{}`),
		Output:       &output,
		ErrorSnippet: &snippet,
		IsError:      summaryBoolPtr(true),
		Lines:        &lines,
	}
	want := "→ tool({}) ⇒ error · 6 lines — " + snippet
	if got := RenderSummary(&summary); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPrimaryArgsFollowToolSpecificAndGenericRules(t *testing.T) {
	cases := []struct{ name, args, want string }{
		{"grep", `{"pattern":"TODO","path":"src"}`, "TODO @ src"},
		{"GLOB", `{"pattern":"*.rs","include":["src","tests"]}`, "*.rs @ src, tests"},
		{"grep", `{"pattern":"TODO"}`, "TODO"},
		{"glob", `{"paths":["a","b"]}`, "a, b"},
		{
			"apply_patch",
			`{"patch":"*** Begin Patch\n*** Update File: src/a.rs\n*** Add File: src/b.rs\n*** End Patch"}`,
			"src/a.rs, src/b.rs",
		},
		{"shell", `{"command":["cargo","test","-p","x"]}`, "cargo test -p x"},
		{"exec_command", `{"cmd":["git","status","--short"]}`, "git status --short"},
		{"bash", `{"command":"pwd"}`, "pwd"},
		{"read", `{"path":"src/a.rs","prompt":"later"}`, "src/a.rs"},
		{"read", `{"file_path":"src/b.rs"}`, "src/b.rs"},
		{"read", `{"filePath":"src/c.rs"}`, "src/c.rs"},
		{"other", `{"command":"make check"}`, "make check"},
		{"other", `{"cmd":"cargo clippy"}`, "cargo clippy"},
		{"other", `{"pattern":"needle"}`, "needle"},
		{"other", `{"url":"https://example.test"}`, ""},
		{"other", `{"query":"where"}`, ""},
		{"other", `{"prompt":"fix it"}`, ""},
		{"other", `{"input":"private"}`, ""},
		{"other", `{"unexpected":"private"}`, ""},
		{"other", `{"n":7}`, ""},
		{"other", `{}`, ""},
	}
	for _, c := range cases {
		if got := primaryArg(c.name, summaryJSON(t, c.args)); got != c.want {
			t.Fatalf("%s %s: got %q, want %q", c.name, c.args, got, c.want)
		}
	}
}

func TestPrimaryArgsCollapseWhitespaceAndTruncateTo120Chars(t *testing.T) {
	if got := oneLine("  alpha\n\t beta  ", 120); got != "alpha beta" {
		t.Fatalf("got %q", got)
	}
	out := oneLine(strings.Repeat("x", 125), 120)
	if utf8.RuneCountInString(out) != 120 {
		t.Fatalf("got %d chars", utf8.RuneCountInString(out))
	}
	if !strings.HasSuffix(out, "…") {
		t.Fatalf("got %q", out)
	}
	summary := summaryOf("tool", summaryJSON(t, `{}`), summaryStrPtr(strings.Repeat("x", 130)), summaryBoolPtr(true))
	want := utf8.RuneCountInString("→ tool({}) ⇒ error · 1 line — ") + 120
	if got := utf8.RuneCountInString(RenderSummary(&summary)); got != want {
		t.Fatalf("got %d chars, want %d", got, want)
	}
}

func summaryCall(id *string, name string, args any) Message {
	return NewToolCallMessage(nil, ToolCall{ID: id, Name: name, Args: args})
}

func summaryResult(callID *string, text string, isError bool) Message {
	return NewToolResultMessage(nil, ToolResult{CallID: callID, Text: text, IsError: isError})
}

func TestPairsByIDOutOfOrderAndByNearestPrecedingCall(t *testing.T) {
	empty := func() any { return summaryJSON(t, `{}`) }
	s := summarySession([]Message{
		summaryCall(summaryStrPtr("a"), "A", empty()),
		summaryCall(summaryStrPtr("b"), "B", empty()),
		summaryResult(summaryStrPtr("b"), "bee", false),
		summaryResult(summaryStrPtr("a"), "aye", false),
		summaryCall(nil, "C", empty()),
		summaryCall(nil, "D", empty()),
		summaryResult(nil, "dee", false),
		summaryResult(nil, "cee", false),
	})
	FoldToolParts(s)
	if len(s.Messages) != 4 {
		t.Fatalf("got %d messages", len(s.Messages))
	}
	for i, want := range []string{
		"→ A({}) ⇒ ok · 1 line",
		"→ B({}) ⇒ ok · 1 line",
		"→ C({}) ⇒ ok · 1 line",
		"→ D({}) ⇒ ok · 1 line",
	} {
		if s.Messages[i].Text != want {
			t.Fatalf("message %d: got %q, want %q", i, s.Messages[i].Text, want)
		}
	}
	if _, ok := s.Messages[0].Tool.(*ToolEventSummary); !ok {
		t.Fatalf("got %T", s.Messages[0].Tool)
	}
}

func TestOrphanPartsAndPendingCallsFoldAndPassIsIdempotent(t *testing.T) {
	s := summarySession([]Message{
		summaryCall(nil, "Open", summaryJSON(t, `{"path":"x"}`)),
		summaryCall(nil, "Later", summaryJSON(t, `{}`)),
		summaryResult(summaryStrPtr("missing"), "problem", true),
	})
	FoldToolParts(s)
	if len(s.Messages) != 3 {
		t.Fatalf("got %d messages", len(s.Messages))
	}
	for i, want := range []string{
		"→ Open(x) ⇒ pending",
		"→ Later({}) ⇒ pending",
		"→ tool({}) ⇒ error · 1 line — problem",
	} {
		if s.Messages[i].Text != want {
			t.Fatalf("message %d: got %q, want %q", i, s.Messages[i].Text, want)
		}
	}
	texts := func() []string {
		var texts []string
		for _, message := range s.Messages {
			texts = append(texts, message.Text)
		}
		return texts
	}
	before := texts()
	FoldToolParts(s)
	if after := texts(); !slices.Equal(after, before) {
		t.Fatalf("got %q, want %q", after, before)
	}
}

func TestRenderOutputFencesAndBoundsBytesAndLines(t *testing.T) {
	s := summaryOf("Read", summaryJSON(t, `{}`), summaryStrPtr("one\ntwo\nthree\nfour"), summaryBoolPtr(false))
	rendered, ok := RenderOutput(&s, 100, 3)
	if !ok {
		t.Fatal("no output")
	}
	if !strings.HasPrefix(rendered, "```text\n") {
		t.Fatalf("got %q", rendered)
	}
	if !strings.HasSuffix(rendered, "\n```") {
		t.Fatalf("got %q", rendered)
	}
	if !strings.Contains(rendered, "lines omitted") {
		t.Fatalf("got %q", rendered)
	}
	capped, ok := RenderOutput(&s, 12, 80)
	if !ok {
		t.Fatal("no output")
	}
	body, ok := strings.CutPrefix(capped, "```text\n")
	if !ok {
		t.Fatalf("got %q", capped)
	}
	body, ok = strings.CutSuffix(body, "\n```")
	if !ok {
		t.Fatalf("got %q", capped)
	}
	if len(body) > 12 {
		t.Fatalf("body is %d bytes: %q", len(body), body)
	}
	empty := summaryOf("Read", summaryJSON(t, `{}`), summaryStrPtr(""), summaryBoolPtr(false))
	if got, ok := RenderOutput(&empty, 100, 80); ok {
		t.Fatalf("got %q", got)
	}
}

func TestMessageJSONOmitsAbsentToolData(t *testing.T) {
	plain := Message{Role: RoleUser, Text: "hello"}
	encoded, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	if _, present := value["tool"]; present {
		t.Fatalf("tool present in %s", encoded)
	}
	call := NewToolCallMessage(nil, ToolCall{Name: "Read", Args: summaryJSON(t, `{"path":"a.rs"}`)})
	encoded, err = json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	value = nil
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	if _, present := value["tool"]; !present {
		t.Fatalf("tool missing from %s", encoded)
	}
	// The serde shape of the call: adjacently tagged, snake_case.
	want := `{"role":"tool","text":"","ts":null,"tool":{"kind":"part","value":{"call":{"id":null,"name":"Read","args":{"path":"a.rs"}}}}}`
	if string(encoded) != want {
		t.Fatalf("got %s, want %s", encoded, want)
	}
}

func TestRenderSummaryRedactsCredentialKeyInFallback(t *testing.T) {
	summary := summaryOf("other", summaryJSON(t, `{"password":"plaintext"}`), nil, nil)
	if got := RenderSummary(&summary); strings.Contains(got, "plaintext") {
		t.Fatalf("credential leaked: %s", got)
	}
}

func TestProtectedFailureSummaryWithholdsOutputAndStoredSnippet(t *testing.T) {
	for _, names := range []struct{ name, action string }{
		{"mj-memory.search_history", ""},
		{"other", "mj-util.web_fetch"},
	} {
		for _, stored := range []bool{false, true} {
			output, snippet := "PRIVATE OUTPUT", "PRIVATE SNIPPET"
			summary := ToolSummary{Name: names.name, ActionToolName: names.action, Args: summaryJSON(t, `{}`), Output: &output, IsError: summaryBoolPtr(true)}
			if stored {
				summary.ErrorSnippet = &snippet
			}
			if got := RenderSummary(&summary); strings.Contains(got, "PRIVATE") || !strings.Contains(got, "error") {
				t.Fatalf("summary = %q", got)
			}
			if got, ok := RenderOutput(&summary, 100, 10); ok {
				t.Fatalf("output = %q", got)
			}
			if got := summary.failureSnippet(); got != "" {
				t.Fatalf("snippet = %q", got)
			}
			success := false
			summary.IsError = &success
			if got, ok := RenderOutput(&summary, 100, 10); ok {
				t.Fatalf("successful protected output = %q", got)
			}
		}
	}
}
