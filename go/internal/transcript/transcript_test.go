// Port of the tests in mj-transcript/src/transcript.rs.

package transcript

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// transcriptTestCall builds an ACP call as the Rust ToolCall builder does.
type transcriptTestCall struct{ call acp.ToolCall }

func newTranscriptTestCall(id, title string) *transcriptTestCall {
	return &transcriptTestCall{call: acp.ToolCall{ToolCallID: acp.ToolCallId(id), Title: title}}
}

func (b *transcriptTestCall) kind(kind acp.ToolKind) *transcriptTestCall {
	b.call.Kind = &kind
	return b
}

func (b *transcriptTestCall) status(status acp.ToolCallStatus) *transcriptTestCall {
	b.call.Status = &status
	return b
}

func (b *transcriptTestCall) rawInput(value any) *transcriptTestCall {
	b.call.RawInput = transcriptTestJSON(value)
	return b
}

func (b *transcriptTestCall) rawOutput(value any) *transcriptTestCall {
	b.call.RawOutput = transcriptTestJSON(value)
	return b
}

func (b *transcriptTestCall) build() *acp.ToolCall {
	call := b.call
	return &call
}

// transcriptTestJSON encodes a test value; a string is taken as JSON text.
func transcriptTestJSON(value any) json.RawMessage {
	if text, ok := value.(string); ok {
		return json.RawMessage(text)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return encoded
}

// assertTranscriptGolden compares output with the checked-in expected file
// copied from the Rust crate. It never rewrites the file: the expected
// output is the Rust build's.
func assertTranscriptGolden(t *testing.T, name, actual string) {
	t.Helper()
	path := filepath.Join("testdata", "tests", "golden", name+".txt")
	expected, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("could not read golden %s: %v", path, err)
	}
	want := strings.TrimSuffix(string(expected), "\n")
	got := strings.TrimSuffix(actual, "\n")
	if want != got {
		wantLines, gotLines := strings.Split(want, "\n"), strings.Split(got, "\n")
		for i := 0; i < max(len(wantLines), len(gotLines)); i++ {
			var w, g string
			if i < len(wantLines) {
				w = wantLines[i]
			}
			if i < len(gotLines) {
				g = gotLines[i]
			}
			if w != g {
				t.Fatalf("golden output differs at %s line %d\nexpected: %q\nactual:   %q", path, i+1, w, g)
			}
		}
	}
}

func TestStandaloneTerminalRetentionPreservesMultibyteErrorAndOutcome(t *testing.T) {
	firstError := "error " + strings.Repeat("界", 100)
	exitCode := uint32(137)
	signal := "SIGKILL"
	var body core.TranscriptBody = core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
		TerminalID: "term-1",
		Output:     core.NewPackedText(fmt.Sprintf("   \n  %s\n%s\n", firstError, strings.Repeat("stdout\n", 10_000))),
		Truncated:  true,
		ExitCode:   &exitCode,
		Signal:     &signal,
	})

	if !CompactTranscriptBodyForRetention(&body) {
		t.Fatal("the first compaction changed nothing")
	}
	if CompactTranscriptBodyForRetention(&body) {
		t.Fatal("a second compaction changed the row again")
	}
	compact, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(compact) >= 1024 {
		t.Fatalf("compact row is %d bytes", len(compact))
	}
	decoded, err := core.DecodeTranscriptBody(compact)
	if err != nil {
		t.Fatal(err)
	}
	terminal, ok := decoded.(core.TranscriptBodyTerminalOutput)
	if !ok {
		t.Fatalf("expected a terminal record, got %T", decoded)
	}
	record := terminal.Record
	if !record.Output.IsEmpty() {
		t.Fatalf("output kept: %q", record.Output.Text())
	}
	if record.ExitCode == nil || *record.ExitCode != 137 {
		t.Fatalf("exit code %v", record.ExitCode)
	}
	if record.Signal == nil || *record.Signal != "SIGKILL" {
		t.Fatalf("signal %v", record.Signal)
	}
	if !record.Truncated {
		t.Fatal("truncation lost")
	}
	if terminal.OutputLineCount == nil || *terminal.OutputLineCount != 10_003 {
		t.Fatalf("line count %v", terminal.OutputLineCount)
	}
	if terminal.FirstErrorLine == nil || *terminal.FirstErrorLine != firstError[:255] {
		t.Fatalf("first error line %v", terminal.FirstErrorLine)
	}
	if !terminal.DetailTrimmed {
		t.Fatal("detail not marked trimmed")
	}
}

func TestToolErrorSnippetUnwrapsEnvelopesAndCaps(t *testing.T) {
	exactMessage := strings.Repeat("é", 2100)
	overMessage := strings.Repeat("é", 2101)
	// Collapsed JSON with no message/error: `{"detail":"…"}` is 13
	// runes around the padding, so these collapse to 2,320 and 2,321.
	jsonExact := `{"detail":"` + strings.Repeat("x", 2320-len(`{"detail":""}`)) + `"}`
	jsonOver := `{"detail":"` + strings.Repeat("x", 2321-len(`{"detail":""}`)) + `"}`
	for _, c := range []struct {
		name   string
		output string
		want   string
		ok     bool
	}{
		{"pretty message envelope", "{\n  \"message\": \"backend exploded\",\n  \"is_error\": true,\n  \"request_id\": \"r1\"\n}", "backend exploded", true},
		{"error envelope", `{"error": "kaput now", "is_error": true}`, "kaput now", true},
		{"blank message falls back to error", `{"message": "  ", "error": "real problem"}`, "real problem", true},
		{"message whitespace collapses", `{"message":"a\n\t b   c"}`, "a b c", true},
		{"escaped controls in decoded message sanitized", `{"message":"bad \u001b[31mred\u0000 end"}`, "bad red end", true},
		{"message at cap kept whole", `{"message":"` + exactMessage + `"}`, exactMessage, true},
		{"message over cap cut with ellipsis", `{"message":"` + overMessage + `"}`, strings.Repeat("é", 2099) + "…", true},
		{"json object at cap kept whole", jsonExact, jsonExact, true},
		{"json array collapsed whole", "[1,\n 2]", "[1, 2]", true},
		{"trailing junk is not one json value", `{"message":"x"} trailing`, `{"message":"x"} trailing`, true},
		{"first line at cap", strings.Repeat("y", 130) + "\nsecond line", strings.Repeat("y", 119) + "…", true},
		{"execute stderr keeps first line only", "error[E0425]: cannot find value\n   = help: import it\nwarning: unused", "error[E0425]: cannot find value", true},
		{"leading blank lines skipped", "\n\n  \nreal error here\nmore output", "real error here", true},
		{"empty", "", "", false},
		{"whitespace only", " \n\t\n", "", false},
	} {
		got, ok := ToolErrorSnippet(c.output)
		if ok != c.ok || got != c.want {
			t.Fatalf("%s: got (%q, %v), want (%q, %v)", c.name, got, ok, c.want, c.ok)
		}
	}
	// The 2,321-rune JSON value is cut to the 2,320 cap including the
	// ellipsis.
	got, ok := ToolErrorSnippet(jsonOver)
	if !ok || utf8.RuneCountInString(got) != 2320 || !strings.HasSuffix(got, "…") || !strings.HasPrefix(got, `{"detail":"`) {
		t.Fatalf("over-cap json: ok=%v runes=%d head=%q", ok, utf8.RuneCountInString(got), got[:min(len(got), 24)])
	}
}

func TestCompactionRefreshesToolErrorSnippet(t *testing.T) {
	callJSON := json.RawMessage(`{"toolCallId":"c1","title":"Run fetch","kind":"other","status":"failed","content":[{"type":"content","content":{"type":"text","text":"{\n  \"message\": \"backend exploded\",\n  \"is_error\": true\n}"}}]}`)
	oldLine := "{"
	lines := uint64(4)
	isError := true
	// A row settled by an older build holds the old first line; a fresh
	// row holds nothing yet. Compaction must store the unwrapped
	// message either way, while the full output is still available.
	for _, presentation := range []*core.ToolCallPresentation{
		nil,
		{OutputLineCount: &lines, OutputIsError: &isError, FirstErrorLine: &oldLine},
	} {
		var body core.TranscriptBody = core.TranscriptBodyTool{
			Call:         core.OpaqueToolCallFromValue(callJSON),
			Presentation: presentation,
		}
		if !CompactToolCallForRetention(&body) {
			t.Fatal("compaction changed nothing")
		}
		tool, ok := body.(core.TranscriptBodyTool)
		if !ok || tool.Presentation == nil {
			t.Fatal("missing compacted presentation")
		}
		if !tool.Presentation.DetailTrimmed {
			t.Fatal("detail not marked trimmed")
		}
		if tool.Presentation.ErrorSnippet == nil || *tool.Presentation.ErrorSnippet != "backend exploded" {
			t.Fatalf("stored snippet %v, want the unwrapped message", tool.Presentation.ErrorSnippet)
		}
		if tool.Presentation.FirstErrorLine != nil {
			t.Fatalf("legacy first line kept: %q", *tool.Presentation.FirstErrorLine)
		}
	}
}

func TestALiveToolCallRecordsWhenItStartedAndEnded(t *testing.T) {
	var entries []core.ChatEntry
	call := newTranscriptTestCall("tool-1", "cargo test").status(acp.ToolCallStatusInProgress).build()
	started, finished := int64(1_000), int64(91_000)
	ApplySessionUpdateToEntries(&entries, 1, &started, acp.SessionUpdate{Kind: acp.SessionUpdateKindToolCall, ToolCall: call})
	if entries[0].RecordedAtMs == nil || *entries[0].RecordedAtMs != 1_000 {
		t.Fatalf("recorded at %v", entries[0].RecordedAtMs)
	}
	if entries[0].ToolEndedAtMs != nil {
		t.Fatalf("ended at %v", *entries[0].ToolEndedAtMs)
	}

	completed := acp.ToolCallStatusCompleted
	finish := acp.SessionUpdate{Kind: acp.SessionUpdateKindToolCallUpdate, ToolCallUpdate: &acp.ToolCallUpdate{
		ToolCallID: "tool-1",
		Status:     &completed,
	}}
	ApplySessionUpdateToEntries(&entries, 2, &finished, finish)
	if *entries[0].RecordedAtMs != 1_000 {
		t.Fatalf("recorded at %d", *entries[0].RecordedAtMs)
	}
	if entries[0].ToolEndedAtMs == nil || *entries[0].ToolEndedAtMs != 91_000 {
		t.Fatalf("ended at %v", entries[0].ToolEndedAtMs)
	}
}

// I1-18: Claude's question tool is titled with the question itself. Its row
// showed only "Which"; it must show the whole question.
// Hard-won: e570799ccc: a question-tool row displayed only its first word.
func TestAQuestionToolIsSummarizedByItsWholeQuestion(t *testing.T) {
	call := newTranscriptTestCall("ask", "Which file name should I use for the new file?").
		rawInput(`{"questions": [{"question": "Which file name should I use for the new file?", "header": "File name"}]}`).build()
	if got := ToolCallPresentation(call).Summary; got != "Which file name should I use for the new file?" {
		t.Fatalf("summary %q", got)
	}
	read := newTranscriptTestCall("read", "Read src/lib.rs").build()
	if got := ToolCallPresentation(read).Summary; got != "Read" {
		t.Fatalf("summary %q", got)
	}
	stale := core.ToolCallPresentation{
		Summary:        "Which",
		Source:         core.NewPackedText(call.Title),
		SourceKind:     core.ToolSummarySourceKindTitle,
		ToolKind:       acp.ToolKindOther,
		SummaryVersion: 1,
	}
	if got := MaterializedToolCallPresentation(&stale, call).Summary; got != "Which file name should I use for the new file?" {
		t.Fatalf("stored rows written by the old rules are repaired: %q", got)
	}
}

func transcriptExecuteSummary(command string) string {
	call := newTranscriptTestCall("argv", "Bash").kind(acp.ToolKindExecute).rawInput(command).build()
	return ToolCallPresentation(call).Summary
}

// transcriptCommand is the JSON {"command": command}.
func transcriptCommand(command any) string {
	return string(transcriptTestJSON(map[string]any{"command": command}))
}

func TestUnknownLeadingOptionsMakeVerbPositionAmbiguous(t *testing.T) {
	if got := transcriptExecuteSummary(transcriptCommand([]string{"git", "--mystery", "status"})); got != "git" {
		t.Fatalf("summary %q", got)
	}
	if got := transcriptExecuteSummary(transcriptCommand([]string{"cargo", "--mystery", "test"})); got != "cargo" {
		t.Fatalf("summary %q", got)
	}
}

func transcriptAssertCommandSummaries(t *testing.T, cases [][2]string) {
	t.Helper()
	for _, c := range cases {
		if got := transcriptExecuteSummary(transcriptCommand(c[0])); got != c[1] {
			t.Errorf("%s: summary %q, want %q", c[0], got, c[1])
		}
	}
}

func TestGitCommandsWithNestedSubcommandsShowBothVerbs(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"git worktree add ../x mj/session", "git worktree add"},
		{"git -C repo worktree list", "git worktree list"},
		{"git stash push -u -m tag", "git stash push"},
		{"git stash", "git stash"},
		{"git remote -v", "git remote"},
		{"git bisect good abc123", "git bisect good"},
		{"git stash -- src", "git stash"},
		{"git log origin/master", "git log"},
		{"git config user.name", "git config"},
	})
}

func TestProjectToolsAndScriptRunnersShowTheirSubcommands(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"mbx nextest run -p brokk-mj-tui", "mbx nextest"},
		{"mbx +1.91 build bifrost", "mbx build"},
		{"mbx cache stats --json", "mbx cache stats"},
		{"mj daemon restart", "mj daemon restart"},
		{"mj -i test --workspace hel daemon status", "mj daemon status"},
		{"mj transcript abc123", "mj transcript"},
		{"tmux -L mjv-e send-keys -t 0 q", "tmux send-keys"},
		{"tmux -Lmjv capture-pane -p", "tmux capture-pane"},
		{"tmux -S /tmp/sock -2 new-session -d", "tmux new-session"},
		{"uv run pytest -q", "uv run pytest"},
		{"uv run ./scripts/check.py", "uv run check.py"},
		{"uv run --with x pytest", "uv run"},
		{"npm run build", "npm run build"},
		{"npm run-script test:e2e", "npm run-script test:e2e"},
		{"pnpm run lint", "pnpm run lint"},
		{"npm test", "npm test"},
	})
}

func TestANestedShellIsNamedWithoutItsPathAndShowsItsScript(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"cd dir && bash -c 'python x.py'", "cd && bash -c python x.py"},
		{"/bin/bash -c \"python x.py\" | tee log", "bash -c python x.py | tee log"},
		{"true; /usr/bin/zsh -lc 'git status && cargo test'", "true ; zsh -c { git status && cargo test }"},
		{"bash -c \"$script\"", "bash -c"},
		{"/bin/bash script.sh", "bash script.sh"},
		{"bash -c 'bash -c \"uv run pytest\"'", "bash -c uv run pytest"},
	})
	// An argv shell call already stands for its script.
	if got := transcriptExecuteSummary(transcriptCommand([]string{"/bin/bash", "-lc", "python x.py"})); got != "python x.py" {
		t.Fatalf("summary %q", got)
	}
	if got := transcriptExecuteSummary(transcriptCommand([]string{"/bin/zsh", "script.sh"})); got != "zsh script.sh" {
		t.Fatalf("summary %q", got)
	}
}

// Codex reports a command that went through its approval path as one string
// with its shell wrapper. The same script reads the same whether the wrapper
// is there or not.
func TestACommandThatIsOnlyAShellWrapperStandsForItsScript(t *testing.T) {
	script := "python3 - <<'PY'\nprint(\"x\")\nPY"
	wrapped := fmt.Sprintf("/bin/bash -lc \"%s\"", strings.ReplaceAll(strings.ReplaceAll(script, `\`, `\\`), `"`, `\"`))
	presentation := func(command string) core.ToolCallPresentation {
		return ToolCallPresentation(newTranscriptTestCall("call", "Bash").kind(acp.ToolKindExecute).
			rawInput(transcriptCommand(command)).build())
	}
	if got := presentation(script).Summary; got != "python3" {
		t.Fatalf("summary %q", got)
	}
	if got := presentation(wrapped).Summary; got != "python3" {
		t.Fatalf("summary %q", got)
	}
	if got := presentation(wrapped).Source.Text(); got != script {
		t.Fatalf("source %q", got)
	}

	for _, c := range [][2]string{
		{"bash -c 'python x.py'", "python x.py"},
		{"/usr/bin/zsh -lc 'git status && cargo test'", "git status && cargo test"},
		{"bash -c \"cd $dir && make\"", "cd && make"},
		{"bash -c 'cargo test' arg0", "cargo test"},
		// Codex's quoting of a script with both kinds of quote.
		{"/bin/bash -lc \"rg -n '\"'^fn'\"' src | head\"", "rg src | head"},
		// An environment assignment is part of what the command does.
		{"FOO=1 bash -c 'cargo test'", "bash -c cargo test"},
	} {
		if got := presentation(c[0]).Summary; got != c[1] {
			t.Errorf("%s: summary %q, want %q", c[0], got, c[1])
		}
	}
}

// Retention drops a finished call's raw input. Rebuilding its summary from
// the title alone would lose what the input said.
func TestASummaryWhoseInputRetentionDroppedIsKept(t *testing.T) {
	compacted := newTranscriptTestCall("call", "Bash").kind(acp.ToolKindExecute).build()
	stale := core.ToolCallPresentation{
		Summary:        "cargo test",
		Source:         core.NewPackedText("cargo test --workspace"),
		SourceKind:     core.ToolSummarySourceKindRawInput,
		ToolKind:       acp.ToolKindExecute,
		SummaryVersion: 0,
	}
	if got := MaterializedToolCallPresentation(&stale, compacted); !transcriptPresentationEqual(got, stale) {
		t.Fatalf("presentation %+v", got)
	}
	titled := stale
	titled.SourceKind = core.ToolSummarySourceKindTitle
	if got := MaterializedToolCallPresentation(&titled, compacted).Summary; got != "Bash" {
		t.Fatalf("summary %q", got)
	}
}

func transcriptPresentationEqual(a, b core.ToolCallPresentation) bool {
	return a.Summary == b.Summary && a.Source.Equal(b.Source) && a.SourceKind == b.SourceKind &&
		a.ToolKind == b.ToolKind && a.SummaryVersion == b.SummaryVersion
}

func TestQuotedAndDynamicShellVerbsAreDistinguished(t *testing.T) {
	quoted := newTranscriptTestCall("quoted", "Bash").kind(acp.ToolKindExecute).rawInput(`{"command": "git \"status\""}`).build()
	if got := ToolCallPresentation(quoted).Summary; got != "git status" {
		t.Fatalf("summary %q", got)
	}
	dynamic := newTranscriptTestCall("dynamic", "Bash").kind(acp.ToolKindExecute).rawInput(`{"command": "git \"$verb\""}`).build()
	if got := ToolCallPresentation(dynamic).Summary; got != "git" {
		t.Fatalf("summary %q", got)
	}
	dynamicName := newTranscriptTestCall("dynamic-name", "Bash").kind(acp.ToolKindExecute).rawInput(`{"command": "$command status"}`).build()
	if got := ToolCallPresentation(dynamicName).Summary; got != "Bash" {
		t.Fatalf("summary %q", got)
	}
}

// One command named by an expansion does not hide the rest of the script,
// and an assignment on its own reads as what it substitutes.
func TestShellSummaryKeepsTheCommandsAroundAnUnnamedOne(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"T=$(git grep -l 'facts' -- tests | head -1); echo \"file: $T\"; " +
			"S=$(echo $T | cut -d/ -f2); E=\"env -u CARGO\"; " +
			"$E X=1 cargo nextest run --test $S 2>&1 | grep -E 'FAIL'; " +
			"$E cargo clippy 2>&1 | grep -E '^error' | head -3",
			"git grep | head ; echo ; echo | cut ; … | grep ; … | grep | head"},
		{"export T=\"$(git rev-parse HEAD)\"", "git rev-parse"},
		{"A=1 B=$(date)", "date"},
		{"cd dir && $runner test", "cd && …"},
		{"FOO=bar env -i echo $(printf hi)", "env"},
		{"E=x", "Bash"},
	})
}

func TestShellSummarySkipsAssignmentsArgumentsAndNestedSubstitutions(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"FOO=bar env -i bash -c \"echo $(printf hi)\"", "env"},
		{"(cd dir && python x.py) | cat", "(cd && python x.py) | cat"},
	})
}

func TestShellSummaryKeepsListPipelineAndBackgroundOperators(t *testing.T) {
	simple := newTranscriptTestCall("call-1", "Bash").kind(acp.ToolKindExecute).
		rawInput(transcriptCommand("cd dir && python x.py | cat | wc ; print ok")).build()
	presentation := ToolCallPresentation(simple)
	if presentation.Summary != "cd && python x.py | cat | wc ; print" {
		t.Fatalf("summary %q", presentation.Summary)
	}
	if presentation.SourceKind != core.ToolSummarySourceKindRawInput {
		t.Fatalf("source kind %q", presentation.SourceKind)
	}
	transcriptAssertCommandSummaries(t, [][2]string{
		{"'printf' '%s' hi >out |& sed s/hi/bye/ || echo failed & wait; cat <in", "printf > out |& sed || echo & wait ; cat < in"},
	})
}

func TestShellSummaryRemovesStructuralLoopAndGroupSeparators(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"for file in a b; do rm \"$file\"; done; mkdir -p out; nice -n 10 python3 script.py", "rm ; mkdir out ; nice python3 script.py"},
		{"if test -f foo; then rm foo; fi; { mkdir bar; echo done; }", "test ; rm foo ; mkdir bar ; echo"},
		{"echo start; case x in a|b) echo branch;; esac; echo done", "echo ; echo ; echo"},
	})
}

func TestShellSummaryHandlesALoopWithALeadingPipelineAndNice(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"cd /tmp && for spec in a b; do set -- $spec; rm \"$spec\"; mkdir -p \"$spec\"; nice -n 10 ./bin/bifrost \"$spec\"; echo \"$spec\"; done; python3 script.py",
			"cd && set ; rm ; mkdir ; nice bifrost ; echo ; python3 script.py"},
	})
}

// Arithmetic commands and test expressions are syntax, not steps: the
// tree-sitter port needed its own grammar to read `((i++))`.
func TestShellSummarySkipsArithmeticCommandsAndTestExpressions(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"((i++)); echo done", "echo"},
		{"for ((i=0; i<3; i++)); do echo $i; done; ((j++)); rm out", "echo ; rm out"},
		{"[ -f x ] && rm x; [[ -d y ]] || mkdir y", "rm x || mkdir y"},
		{"unset GH_REPO; echo done", "echo"},
	})
}

func TestShellExecutableAcrossSummaries(t *testing.T) {
	var parser CommandParser
	for _, tc := range []struct{ source, summary, group string }{
		{`./tools/\[local\]/git status`, "git status", "git"},
		{`~/bin/git status`, "git status", "git"},
		{`~other/bin/git status`, "git status", "git"},
		{`~other status`, "Bash", ""},
		{`~/bin/g*t status`, "Bash", ""},
		{`'build\debug' status`, `build\debug`, `build\debug`},
		{`./build\* now`, "build*", "build*"},
		{`./build\? now`, "build?", "build?"},
		{`./build\{a,b\} now`, "build{a,b}", "build{a,b}"},
		{`./build{a,b} now`, "Bash", ""},
		{`./g['i'x]t status`, "Bash", ""},
		{`"'git'" status`, "'git'", "'git'"},
		{`'./g[ix]t' now`, "g[ix]t", "g[ix]t"},
		{`./build[ab] now`, "Bash", ""},
		{`./tools/\[local\]/'g'it status`, "git status", "git"},
		{`\\server\share\bin\GIT.EXE status`, "GIT.EXE", "git"},
		{`'\\server\my share\bin\git.exe' status`, "git.exe status", "git"},
		{`"\\server\my share\bin\git.exe" status`, "git.exe status", "git"},
		{`//server/share/bin/GIT.EXE status`, "GIT.EXE", "git"},
		{`/bin/GIT.EXE status`, "GIT.EXE", "GIT.EXE"},
		{`C:/tools\git.exe status`, "git.exe status", "git"},
		{`C:/tools/'GIT.EXE' status`, "GIT.EXE", "git"},
		{`C:/tools/'gi'"t".exe status`, "git.exe status", "git"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			call := newTranscriptTestCall("shared", "Bash").kind(acp.ToolKindExecute).rawInput(transcriptCommand(tc.source)).build()
			if got := ToolCallPresentation(call).Summary; got != tc.summary {
				t.Errorf("summary %q, want %q", got, tc.summary)
			}
			preview := ToolCommandPreview(call)
			if preview == nil {
				t.Fatal("missing command preview")
			}
			if got, ok := parser.CommandPatternKey(*preview); got != tc.group || ok != (tc.group != "") {
				t.Errorf("group %q, %t, want %q", got, ok, tc.group)
			}
		})
	}
}

func TestShellSummaryUsesExecutableBasename(t *testing.T) {
	for _, entry := range []struct {
		command  any
		expected string
	}{
		{"/home/jonathan/Projects/i2m-simple/.venv/bin/python script.py", "python script.py"},
		{[]string{"/home/jonathan/Projects/i2m-simple/.venv/bin/python", "-m", "pytest"}, "python"},
		{"./.venv/bin/python script.py", "python script.py"},
		{"/usr/local/bin/git -C repo status", "git status"},
		{"/bin/bash -lc '/home/jonathan/Projects/i2m-simple/.venv/bin/python a.py'", "python a.py"},
		{[]string{`build\debug`, "status"}, `build\debug`},
		{`'C:\Users\dev\.venv\Scripts\python.exe' script.py`, "python.exe script.py"},
		{`'/tmp/tools/report\python' script.py`, `report\python`},
		{`'/tmp/tools/my\bash' -c 'echo hi'`, `my\bash`},
		{`/opt/bin/my\ script arg`, `my\ script`},
		{`my\ script arg`, `my\ script`},
		{"/foo/bar/ arg", "bar"},
		{"/ arg", "/"},
	} {
		call := newTranscriptTestCall("basename", "Bash").kind(acp.ToolKindExecute).
			rawInput(transcriptCommand(entry.command)).build()
		if got := ToolCallPresentation(call).Summary; got != entry.expected {
			t.Fatalf("command: %v: summary %q, want %q", entry.command, got, entry.expected)
		}
	}

	source := "/home/jonathan/Projects/i2m-simple/.venv/bin/python script.py"
	call := newTranscriptTestCall("cached-path", "Bash").kind(acp.ToolKindExecute).
		rawInput(transcriptCommand(source)).build()
	stale := core.ToolCallPresentation{
		Summary:        "/home/jonathan/Projects/i2m-simple/.venv/bin/python",
		Source:         core.NewPackedText(source),
		SourceKind:     core.ToolSummarySourceKindRawInput,
		ToolKind:       acp.ToolKindExecute,
		SummaryVersion: 12,
	}
	repaired := MaterializedToolCallPresentation(&stale, call)
	if repaired.Summary != "python script.py" {
		t.Fatalf("summary %q", repaired.Summary)
	}
	if repaired.SummaryVersion != ToolSummaryVersion {
		t.Fatalf("summary version %d", repaired.SummaryVersion)
	}
}

func TestShellSummaryInsertsASeparatorAfterAHeredoc(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"python3 <<'PYEOF'\nprint(\"x\")\nPYEOF\ngrep -n x file | head", "python3 ; grep file | head"},
	})
}

func TestMaterializedSummaryFromAnOlderParserIsRepaired(t *testing.T) {
	source := "python3 <<'PYEOF'\nprint(\"x\")\nPYEOF\ngrep -n x file | head"
	call := newTranscriptTestCall("heredoc", "Bash").kind(acp.ToolKindExecute).rawInput(transcriptCommand(source)).build()
	stale := core.ToolCallPresentation{
		Summary:        "python3 grep | head",
		Source:         core.NewPackedText(source),
		SourceKind:     core.ToolSummarySourceKindRawInput,
		ToolKind:       acp.ToolKindExecute,
		SummaryVersion: 0,
	}

	repaired := MaterializedToolCallPresentation(&stale, call)
	if repaired.Summary != "python3 ; grep file | head" {
		t.Fatalf("summary %q", repaired.Summary)
	}
	if repaired.SummaryVersion != ToolSummaryVersion {
		t.Fatalf("version %d", repaired.SummaryVersion)
	}

	current := repaired
	current.Summary = "stored current summary"
	if got := MaterializedToolCallPresentation(&current, call).Summary; got != "stored current summary" {
		t.Fatalf("summary %q", got)
	}
}

func TestGhShellSuffixRecoversFromV19Presentation(t *testing.T) {
	call := newTranscriptTestCall("gh-view", "Bash").kind(acp.ToolKindExecute).
		status(acp.ToolCallStatusCompleted).
		rawInput(transcriptCommand("gh pr view")).
		rawOutput(map[string]any{"stdout": `{"number":42,"title":"Repair widget"}`}).build()
	stored := core.ToolCallPresentation{
		Summary:        "gh pr view",
		Source:         core.NewPackedText("gh pr view"),
		SourceKind:     core.ToolSummarySourceKindRawInput,
		ToolKind:       acp.ToolKindExecute,
		SummaryVersion: 19,
	}

	repaired := MaterializedToolCallPresentation(&stored, call)
	if repaired.Summary != "gh pr view #42 (Repair widget)" || repaired.GithubItemSuffix != " #42 (Repair widget)" {
		t.Fatalf("repaired presentation %+v", repaired)
	}

	filtered := *call
	filtered.RawInput = transcriptTestJSON(transcriptCommand([]string{"gh", "pr", "view", "--json", "body", "-q", ".body"}))
	if got := MaterializedToolCallPresentation(&stored, &filtered); got.Summary != "gh pr view" {
		t.Fatalf("filtered body supplied stale label %+v", got)
	}

	stored.ExitCode = new(int64(1))
	if failed := MaterializedToolCallPresentation(&stored, call); failed.Summary != "gh pr view" {
		t.Fatalf("terminal failure %+v", failed)
	}
	stored.ExitCode = nil
	call.Status = new(acp.ToolCallStatusFailed)
	if failed := MaterializedToolCallPresentation(&stored, call); failed.Summary != "gh pr view" {
		t.Fatalf("failed presentation %+v", failed)
	}
}

func TestExecuteSummaryBoundsTheRetainedSourceBeforeParsing(t *testing.T) {
	command := "echo " + strings.Repeat("argument", toolSummarySourceBytes)
	call := newTranscriptTestCall("bounded", "Bash").kind(acp.ToolKindExecute).rawInput(transcriptCommand(command)).build()

	presentation := ToolCallPresentation(call)
	if presentation.Source.Len() != toolSummarySourceBytes {
		t.Fatalf("source length %d", presentation.Source.Len())
	}
	if presentation.Summary != "echo" {
		t.Fatalf("summary %q", presentation.Summary)
	}
}

func TestTitleWrappersAndMalformedShellFallBackSafely(t *testing.T) {
	wrapped := newTranscriptTestCall("wrapped", "Running: ls -la").kind(acp.ToolKindExecute).build()
	if got := ToolCallPresentation(wrapped).Summary; got != "ls" {
		t.Fatalf("summary %q", got)
	}
	malformed := newTranscriptTestCall("bad", "Bash").kind(acp.ToolKindExecute).rawInput(`{"command": "cd && ("}`).build()
	if got := ToolCallPresentation(malformed).Summary; got != "Bash" {
		t.Fatalf("summary %q", got)
	}
}

func TestToolDisplayTitleStripsRunPrefixForToolNamesOnly(t *testing.T) {
	for _, entry := range [][2]string{
		{"Run update_steps", "update_steps"},
		{"Run update_steps [in_progress]", "update_steps [in_progress]"},
		{"Run manage_task", "manage_task"},
		{"Run default_api:update_steps", "default_api:update_steps"},
		{"Run mcp_mj-agents_spawn_worker", "mj_spawn_worker"},
		{"Run mcp_mj-agents_spawn_worker [in_progress]", "mj_spawn_worker [in_progress]"},
		{"mj-agents_spawn_worker", "mj_spawn_worker"},
		{"Run mj-agents_spawn_worker [in_progress]", "mj_spawn_worker [in_progress]"},
		{"mcp  mj-agents  spawn worker", "mj_spawn_worker"},
		{"mcp  mj-agents  fetch /repo/x", "mj_fetch /repo/x"},
		{"mcp  mj-agents  fetch /repo/file  name", "mj_fetch /repo/file  name"},
		{"mcp  mj-agents  append decision context", "mj_append_decision_context"},
		{"mcp  mj-agents  read remote /repo/big.go", "mj_read_remote /repo/big.go"},
		{"mcp  mj-review  request review", "mj_request_review"},
		{"mcp  mj-agents  bogus tool", "mcp  mj-agents  bogus tool"},
		{"mcp  github  list issues", "mcp  github  list issues"},
		{"Run mcp_github_list_issues", "mcp_github_list_issues"},
		{"Run", "Run"},
		{"Run [in_progress]", "Run [in_progress]"},
		{"Run it?", "Run it?"},
		{"Run the migration before deployment?", "Run the migration before deployment?"},
		{"Run cargo test", "Run cargo test"},
		{"Run cargo [options] test", "Run cargo [options] test"},
		{"Running: ls -la", "Running: ls -la"},
	} {
		if got := ToolDisplayTitle(entry[0]); got != entry[1] {
			t.Fatalf("title: %s: got %q, want %q", entry[0], got, entry[1])
		}
	}

	longArgument := strings.Repeat("word ", 10000)
	if got, want := ToolDisplayTitle("mcp  mj-agents  fetch "+longArgument), "mj_fetch "+strings.TrimSpace(longArgument); got != want {
		t.Fatalf("long dsh argument: got %q, want %q", got, want)
	}

	call := newTranscriptTestCall("steps", "Run update_steps").kind(acp.ToolKindOther).build()
	presentation := ToolCallPresentation(call)
	if presentation.Summary != "update_steps" || presentation.Source.Text() != "update_steps" {
		t.Fatalf("presentation %q from %q", presentation.Summary, presentation.Source.Text())
	}

	stale := core.ToolCallPresentation{
		Summary:        "Run",
		Source:         core.NewPackedText("Run update_steps"),
		SourceKind:     core.ToolSummarySourceKindTitle,
		ToolKind:       acp.ToolKindOther,
		SummaryVersion: 13,
	}
	repaired := MaterializedToolCallPresentation(&stale, call)
	if repaired.Summary != "update_steps" || repaired.Source.Text() != "update_steps" {
		t.Fatalf("repaired %q from %q", repaired.Summary, repaired.Source.Text())
	}
	if repaired.SummaryVersion != ToolSummaryVersion {
		t.Fatalf("summary version %d", repaired.SummaryVersion)
	}

	questionCall := newTranscriptTestCall("question", "Run the migration before deployment?").kind(acp.ToolKindOther).build()
	questionPresentation := ToolCallPresentation(questionCall)
	if questionPresentation.Summary != "Run the migration before deployment?" ||
		questionPresentation.Source.Text() != "Run the migration before deployment?" {
		t.Fatalf("question presentation %q from %q", questionPresentation.Summary, questionPresentation.Source.Text())
	}
}

func TestCodexMjolnirMCPTitle(t *testing.T) {
	for _, entry := range [][2]string{
		{"mj_agents: spawn_worker", "mj_spawn_worker"},
		{"mj-agents: spawn_worker", "mj_spawn_worker"},
		{"mj-review: request_review", "mj_request_review"},
		{"github: spawn_worker", "github: spawn_worker"},
		{"mj-agents: spawn a worker", "mj-agents: spawn a worker"},
	} {
		if got := ToolDisplayTitle(entry[0]); got != entry[1] {
			t.Errorf("title %q: got %q, want %q", entry[0], got, entry[1])
		}
	}

	call := newTranscriptTestCall("spawn", "mj_agents: spawn_worker").kind(acp.ToolKindExecute).
		rawInput(`{"server":"mj_agents","tool":"spawn_worker","arguments":{"task_name":"check"}}`).build()
	presentation := ToolCallPresentation(call)
	if presentation.Summary != "mj_spawn_worker check" || presentation.Source.Text() != "mj_spawn_worker check" {
		t.Fatalf("presentation %q from %q", presentation.Summary, presentation.Source.Text())
	}

	stale := core.ToolCallPresentation{
		Summary:        "mj_agents:",
		SourceKind:     core.ToolSummarySourceKindTitle,
		ToolKind:       acp.ToolKindExecute,
		SummaryVersion: 14,
		DetailTrimmed:  true,
	}
	call.RawInput = nil
	repaired := MaterializedToolCallPresentation(&stale, call)
	if repaired.Summary != "mj_spawn_worker" || repaired.Source.Len() != 0 || !repaired.DetailTrimmed {
		t.Fatalf("retained presentation %+v", repaired)
	}
}

func TestExplicitEmptyRawInputDropsAStaleRawSummary(t *testing.T) {
	initial := newTranscriptTestCall("call", "Bash").kind(acp.ToolKindExecute).rawInput(`{"command": "python script.py"}`).build()
	previous := ToolCallPresentation(initial)
	emptyInput := json.RawMessage(`{"command": null}`)
	updated := UpdateToolCallPresentation(&previous, "Running: ls -la", nil, emptyInput, nil)
	if updated.Summary != "ls" || updated.SourceKind != core.ToolSummarySourceKindTitle {
		t.Fatalf("updated %+v", updated)
	}

	output := json.RawMessage(`{"command": "cat result.txt"}`)
	updated = UpdateToolCallPresentation(&previous, "Running: ls -la", nil, emptyInput, output)
	if updated.Summary != "cat result.txt" || updated.SourceKind != core.ToolSummarySourceKindRawOutput {
		t.Fatalf("updated %+v", updated)
	}

	outputInitial := newTranscriptTestCall("output", "Bash").kind(acp.ToolKindExecute).rawOutput(`{"command": "python result.py"}`).build()
	outputPrevious := ToolCallPresentation(outputInitial)
	emptyOutput := json.RawMessage(`{"command": null}`)
	updated = UpdateToolCallPresentation(&outputPrevious, "Running: ls -la", nil, nil, emptyOutput)
	if updated.Summary != "ls" || updated.SourceKind != core.ToolSummarySourceKindTitle {
		t.Fatalf("updated %+v", updated)
	}
}

func transcriptRenderedToolRow(call *acp.ToolCall) string {
	presentation := ToolCallPresentation(call)
	item := core.TranscriptItem{
		StableID:        "tool:golden",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body: core.TranscriptBodyTool{
			Call:         core.OpaqueToolCallFromValue(transcriptTestJSON(call)),
			Presentation: &presentation,
		},
	}
	return TranscriptItemText(&item)
}

func transcriptAppendToolRow(output *strings.Builder, label string, call *acp.ToolCall) {
	if output.Len() != 0 {
		output.WriteByte('\n')
	}
	fmt.Fprintf(output, "=== %s (transcript row) ===\n", label)
	output.WriteString(transcriptRenderedToolRow(call))
	output.WriteByte('\n')
}

func TestGoldenTranscriptToolRowSummary(t *testing.T) {
	var output strings.Builder
	// Hard-won: #1416: untrusted User, PlanProposal, and System text could emit terminal controls.
	hostile := "safe\x1b]52;c;Y2xpcGJvYXJk\x07\x1b[31mred\x1b[0m"
	for _, row := range []struct {
		label string
		body  core.TranscriptBody
	}{
		{"user message", core.TranscriptBodyUser{Content: []json.RawMessage{transcriptTestJSON(map[string]any{"type": "text", "text": hostile})}}},
		{"agent message", core.TranscriptBodyAgent{Chunks: []json.RawMessage{transcriptTestJSON(map[string]any{"content": map[string]any{"type": "text", "text": hostile}})}}},
		{"thought", core.TranscriptBodyThought{Chunks: []json.RawMessage{transcriptTestJSON(map[string]any{"content": map[string]any{"type": "text", "text": hostile}})}}},
		{"plan", core.TranscriptBodyPlan{Plan: transcriptTestJSON(map[string]any{"entries": []map[string]any{{"content": hostile, "priority": "high", "status": "pending"}}})}},
		{"plan proposal", core.TranscriptBodyPlanProposal{ProposalID: "golden", Plan: hostile}},
		{"system message", core.TranscriptBodySystem{Text: hostile}},
	} {
		item := core.TranscriptItem{
			StableID:        row.label + ":golden",
			Position:        1,
			CreatedAtMs:     1,
			LastChangedAtMs: 1,
			Body:            row.body,
		}
		// A reader is drawn the text; the transcript API keeps it as written.
		fmt.Fprintf(&output, "=== %s (transcript row) ===\n", row.label)
		fmt.Fprintf(&output, "%s\n", TranscriptItemDrawnText(&item))
		fmt.Fprintf(&output, "=== %s (transcript data) ===\n", row.label)
		fmt.Fprintf(&output, "%q\n", TranscriptItemText(&item))
	}
	diff := acp.Diff{Path: "/workspace/new.txt", NewText: "one\ntwo\n"}
	fmt.Fprintf(&output, "=== new file diff detail (transcript row) ===\n")
	fmt.Fprintf(&output, "%s\n", formatDiffstat(&diff))

	terminal := func(exitCode *uint32, signal *string, truncated bool, text string) string {
		record := core.TerminalOutputRecord{
			TerminalID: "term-1",
			Output:     core.NewPackedText(text),
			Truncated:  truncated,
			ExitCode:   exitCode,
			Signal:     signal,
		}
		item := core.TranscriptItem{
			StableID:        "terminal:golden",
			Position:        1,
			CreatedAtMs:     1,
			LastChangedAtMs: 1,
			Body:            core.TranscriptBodyTerminalOutput{Record: record},
		}
		return TranscriptItemText(&item)
	}
	code := func(code uint32) *uint32 { return &code }
	signal := func(signal string) *string { return &signal }
	for _, row := range []struct{ label, row string }{
		{"successful terminal", terminal(code(0), nil, false, "out")},
		{"truncated terminal", terminal(code(1), nil, true, "out")},
		{"signal termination", terminal(nil, signal("SIGKILL"), false, "out")},
		{"released terminal", terminal(nil, nil, false, "out")},
		{"silent signal termination", terminal(nil, signal("SIGTERM"), false, "")},
	} {
		fmt.Fprintf(&output, "\n=== %s (transcript row) ===\n%s\n", row.label, row.row)
	}

	transcriptAppendToolRow(&output, "shell command",
		newTranscriptTestCall("shell", "Terminal").kind(acp.ToolKindExecute).
			rawInput(transcriptCommand([]string{"bash", "-lc", "cd dir && python x.py | cat"})).build())
	transcriptAppendToolRow(&output, "ordinary argv command",
		newTranscriptTestCall("argv", "Execute").kind(acp.ToolKindExecute).
			rawInput(transcriptCommand([]string{"python", "-c", "print(1)"})).build())

	updateCall := newTranscriptTestCall("shell", "Bash").kind(acp.ToolKindExecute).rawInput(`{"command": "cargo test"}`).build()
	original := ToolCallPresentation(updateCall)
	outputUpdate := acp.ToolCallUpdate{RawOutput: transcriptTestJSON(map[string]any{"output": strings.Repeat("x", 128*1024)})}
	fmt.Fprintf(&output, "\n=== output-only update (transcript row) ===\n")
	fmt.Fprintf(&output, "presentation changed: %t\n", ToolCallUpdateChangesPresentation(updateCall, &outputUpdate))
	fmt.Fprintf(&output, "%s\n", original.Summary)
	completed := acp.ToolCallStatusCompleted
	statusUpdate := acp.ToolCallUpdate{Status: &completed}
	fmt.Fprintf(&output, "status-only update changes presentation: %t\n", ToolCallUpdateChangesPresentation(updateCall, &statusUpdate))
	outputCall := newTranscriptTestCall("output", "Bash").kind(acp.ToolKindExecute).build()
	fmt.Fprintf(&output, "output-only call changes presentation: %t\n", ToolCallUpdateChangesPresentation(outputCall, &outputUpdate))
	changedInput := json.RawMessage(`{"command": "cargo check"}`)
	inputUpdate := acp.ToolCallUpdate{RawInput: changedInput}
	fmt.Fprintf(&output, "changed command presentation: %t\n", ToolCallUpdateChangesPresentation(updateCall, &inputUpdate))
	execute := acp.ToolKindExecute
	fmt.Fprintf(&output, "updated row: %s\n", UpdateToolCallPresentation(&original, "Bash", &execute, changedInput, nil).Summary)

	for _, row := range []struct {
		label   string
		command any
	}{
		{"git registered verb", []string{"git", "--no-pager", "status", "--short"}},
		{"cargo registered verb", []string{"cargo", "+nightly", "test", "--package", "hel"}},
		{"go-dev shell command", "go/scripts/go-dev test ./internal/transcript"},
		{"go-dev argv command", []string{"go/scripts/go-dev", "vet", "./internal/transcript"}},
		{"go directory option", "go -C go test ./internal/transcript"},
		{"go double-dash directory option", []string{"go", "--C", "go", "build", "./cmd/mj"}},
		{"go double-dash equals directory option", "go --C=go vet ./..."},
		{"go invalid attached directory option", "go -Cgo build ./cmd/mj"},
		{"go module command", "go -C=go mod tidy -diff"},
		{"go workspace command", []string{"go", "work", "sync"}},
		{"go tool command", "go tool pprof cpu.pprof"},
		{"go-dev module command", "go/scripts/go-dev mod download"},
		{"go-dev workspace command", []string{"go/scripts/go-dev", "work", "sync"}},
		{"go-dev tool command", "go/scripts/go-dev tool pprof cpu.pprof"},
		{"golangci-lint shell command", "golangci-lint run ./..."},
		{"golangci-lint argv command", []string{"golangci-lint", "fmt", "./..."}},
		{"go dry-run tool command", "go tool -n pprof cpu.pprof"},
		{"go-dev dry-run tool command", "go/scripts/go-dev tool -n pprof cpu.pprof"},
		{"CMake build", "cmake --build build --parallel"},
		{"CMake install", "cmake --install build"},
		{"CMake workflow", "cmake --workflow release"},
		{"Make target", "make test"},
		{"Ninja target", "ninja install"},
		{"Meson subprojects", "meson subprojects download"},
		{"Conan profile", "conan profile detect"},
		{"vcpkg install", "vcpkg install zlib"},
		{"dotnet build", "dotnet build app.csproj"},
		{"dotnet tools", "dotnet tool restore"},
		{"NuGet restore", "nuget restore app.sln"},
		{"Maven test", "./mvnw test"},
		{"Gradle Kotlin build", "./gradlew build"},
		{"Ant target", "ant compile"},
		{"npx executable", "npx tsc --noEmit"},
		{"Corepack package manager", "corepack pnpm install"},
		{"Deno task", "deno task check"},
		{"Composer install", "composer install --no-interaction"},
		{"Poetry environment", "poetry env info"},
		{"Pipenv sync", "pipenv sync --dev"},
		{"Conda environment", "conda env list"},
		{"Hatch environment", "hatch env show"},
		{"PDM sync", "pdm sync"},
		{"Ruby Bundler", "bundle exec rspec spec"},
		{"Ruby gems", "gem install rake"},
		{"Rake task", "rake db:migrate"},
		{"Rails generator", "rails generate model User"},
		{"Scala sbt", "sbt compile"},
		{"Scala CLI", "scala-cli test ."},
		{"Coursier fetch", "cs fetch org.scala-lang:scala-library:2.13.16"},
		{"Make build variable", "make CC=clang VERSION=1.2 test"},
		{"Make parallel build", "make -j8 test"},
		{"Make jobs operand", "make -j 8 test"},
		{"Make unlimited jobs", "make -j test"},
		{"Make long jobs option", "make --jobs=8 test"},
		{"Make working directory", "make -C build test"},
		{"Make unknown option", "make --unknown test"},
		{"Ninja parallel build", "ninja -C build -j8 install"},
		{"Maven quiet build", "mvn -q -DskipTests package"},
		{"Maven Windows wrapper", "./mvnw.cmd -B test"},
		{"Gradle background option", "gradle --no-daemon --console=plain build"},
		{"Gradle Windows wrapper", "./gradlew.bat --offline build"},
		{"npx without prompt", "npx --yes --package typescript tsc --noEmit"},
		{"dotnet Windows executable", "dotnet.exe tool restore"},
		{"dotnet solution action deferred", "dotnet sln app.sln add App.csproj"},
		{"dotnet solution inspection deferred", "dotnet sln app.sln list"},
		{"Ninja tool mode deferred", "ninja -C build -t clean"},
		{"gh registered namespace", []string{"gh", "--hostname", "github.example", "pr", "list"}},
		{"docker registered namespace", []string{"docker", "--context", "work", "compose", "up"}},
		{"podman registered namespace", []string{"podman", "machine", "list"}},
		{"uv registered namespace", []string{"uv", "--project", "app", "pip", "install", "ruff"}},
		{"rustup registered namespace", []string{"rustup", "toolchain", "list"}},
		{"npm registered namespace", []string{"npm", "--prefix", "web", "run", "build"}},
		{"mj ec2 shell command", "mj --instance transcript-depth ec2 list --json"},
		{"mj ec2 argv command", []string{"mj", "ec2", "destroy", "builder"}},
		{"mj ec2 global option before action", "mj ec2 --instance transcript-depth list"},
		{"mj image global options before action", []string{"mj", "image", "-itranscript-depth", "--no-splash", "status"}},
		{"mj ui scoped global option before action", "mj ui --json show abc123"},
		{"mj unknown option before action", "mj ec2 --mystery staging list"},
		{"mj image shell command", "mj image build --target builder"},
		{"mj ui argv command", []string{"mj", "-itranscript-depth", "ui", "show", "abc123"}},
		{"mj doctor shell command", "mj doctor instructions --platform linux"},
		{"mj group without subcommand", "mj doctor --json"},
		{"mj dynamic subcommand", `mj ec2 "$action" builder`},
		{"mj positional argument", "mj message --session abc123 'check the build'"},
	} {
		// Hard-won: 152a6e7b6: global options between the group and action hid the action.
		transcriptAppendToolRow(&output, row.label,
			newTranscriptTestCall("argv", "Bash").kind(acp.ToolKindExecute).rawInput(transcriptCommand(row.command)).build())
	}

	shell := newTranscriptTestCall("string", "Bash").kind(acp.ToolKindExecute).
		rawInput(transcriptCommand("git --no-pager status --short")).build()
	argv := newTranscriptTestCall("argv", "Bash").kind(acp.ToolKindExecute).
		rawInput(transcriptCommand([]string{"git", "--no-pager", "status", "--short"})).build()
	fmt.Fprintf(&output, "\n=== shell and argv invocation depth (transcript rows) ===\n")
	fmt.Fprintf(&output, "shell: %s\n", transcriptRenderedToolRow(shell))
	fmt.Fprintf(&output, "argv: %s\n", transcriptRenderedToolRow(argv))

	for _, row := range [][2]string{
		{"sudo wrapper", "sudo -n git status"},
		{"env wrapper", "env FOO=bar git status"},
		{"command wrapper", "command git status"},
	} {
		transcriptAppendToolRow(&output, row[0],
			newTranscriptTestCall("wrapper", "Bash").kind(acp.ToolKindExecute).rawInput(transcriptCommand(row[1])).build())
	}

	for _, row := range []struct {
		label   string
		command []string
	}{
		{"unlisted build tool", []string{"mytool", "build", "src"}},
		{"unlisted script", []string{"mytool", "./script.sh"}},
		{"python script", []string{"python", "script.py"}},
		{"gh API namespace", []string{"gh", "api", "graphql"}},
		{"docker run namespace", []string{"docker", "run", "ubuntu"}},
		{"registered future git verb", []string{"git", "future-verb"}},
		{"absolute git with attached directory", []string{"/usr/bin/git", "-Crepo", "status"}},
		{"git short global option", []string{"git", "-c", "core.pager=cat", "status"}},
		{"gh attached repository option", []string{"gh", "-Rorg/repo", "pr", "list"}},
		{"cargo color option", []string{"cargo", "--color=always", "test"}},
		{"cargo config option", []string{"cargo", "--config", "build.jobs=2", "test"}},
	} {
		transcriptAppendToolRow(&output, row.label,
			newTranscriptTestCall("argv", "Bash").kind(acp.ToolKindExecute).rawInput(transcriptCommand(row.command)).build())
	}

	for _, command := range [][]string{
		{"nice", "-n", "10", "python3", "script.py"},
		{"nice", "--adjustment", "10", "python3", "script.py"},
		{"nice", "--adjustment=10", "python3", "script.py"},
		{"nice", "-10", "python3", "script.py"},
		{"nice", "-n10", "python3", "script.py"},
		{"nice", "--", "python3", "script.py"},
	} {
		transcriptAppendToolRow(&output, "nice command options",
			newTranscriptTestCall("nice", "Bash").kind(acp.ToolKindExecute).rawInput(transcriptCommand(command)).build())
	}
	transcriptAppendToolRow(&output, "nice shell command",
		newTranscriptTestCall("nice-shell", "Bash").kind(acp.ToolKindExecute).
			rawInput(transcriptCommand("nice -n 10 python3 script.py")).build())
	for _, row := range []struct {
		label   string
		command any
	}{
		{"timeout shell command", "timeout git status"},
		{"timeout argv command", []string{"timeout", "30s", "git", "-C", "repo", "worktree", "list"}},
		{"timeout command options", []string{
			"timeout",
			"--foreground",
			"--preserve-status",
			"--verbose",
			"--signal",
			"TERM",
			"--kill-after=5s",
			"1.5m",
			"git",
			"status",
		}},
		{"timeout attached short options", "timeout -sTERM -k5s -- 30 git status"},
		{"nested command wrappers", "nice -n 10 timeout 5m nice -- cargo +nightly test -q"},
		{"recursive script runner", "uv run /usr/bin/timeout 5m git status"},
		{"wrapped shell command", "timeout 1h /bin/bash -lc 'git status && cargo test'"},
		{"timeout in a pipeline", "timeout 10 git status | cat && timeout 2m gh pr list"},
		{"timeout unknown option", "nice timeout --mystery 10 git status"},
		{"timeout dynamic duration", "timeout \"$duration\" git status"},
		{"timeout dynamic command", "timeout 30 \"$command\" status"},
		{"wrapped dynamic verb", "timeout 30 git \"$verb\""},
		{"timeout without command", []string{"timeout", "30"}},
		{"script name is not an invocation", "timeout 30 npm run git status"},
		{"ordinary command arguments are not invocations", "timeout 30 python git status"},
		{"ssh remote command", "ssh builder git status --short"},
		{"ssh remote argv", []string{"ssh", "builder", "git", "-C", "repo", "worktree", "list"}},
		{"ssh quoted remote script", "ssh builder 'cd repo && git status | cat'"},
		{"ssh quoted remote argv script", []string{"ssh", "builder", "git status && cargo test -q"}},
		{"ssh connection options", "/usr/bin/ssh -vvT -p 2222 -o BatchMode=yes -i /keys/build builder git status"},
		{"ssh attached options after destination", "ssh builder -Tp2222 -oBatchMode=yes -- uv run pytest -q"},
		{"ssh wrapped remote shell", "timeout 30 ssh -- builder 'bash -lc \"git status && cargo test\"'"},
		{"ssh without remote command", "ssh builder"},
		{"ssh dynamic destination", "ssh \"$host\" git status"},
		{"ssh dynamic remote script", "ssh builder \"cd $dir && git status\""},
		{"ssh dynamic remote command", "ssh builder \"$script\""},
		{"ssh unknown connection option", "ssh --mystery value builder git status"},
		{"ssh unknown option after destination", "ssh builder --mystery value git status"},
		{"ssh without destination", []string{"ssh", "-p", "2222"}},
		{"ssh nesting budget", strings.Repeat("ssh builder ", 2_000) + "git status"},
	} {
		transcriptAppendToolRow(&output, row.label,
			newTranscriptTestCall("recursive", "Bash").kind(acp.ToolKindExecute).rawInput(transcriptCommand(row.command)).build())
	}
	for _, row := range []struct {
		label, command, summary string
		summaryVersion          uint8
	}{
		{"cached wrapper summary", "nice -n 10 timeout 30 git status", "nice timeout", 4},
		{"cached ssh summary", "ssh builder 'git status'", "ssh", 5},
		{"cached mj ec2 summary", "mj ec2 tune builder", "mj ec2", 11},
	} {
		cached := newTranscriptTestCall("cached-wrapper", "Bash").kind(acp.ToolKindExecute).
			rawInput(transcriptCommand(row.command)).build()
		presentation := ToolCallPresentation(cached)
		presentation.Summary = row.summary
		presentation.SummaryVersion = row.summaryVersion
		item := core.TranscriptItem{
			StableID:        "tool:cached-wrapper",
			Position:        1,
			CreatedAtMs:     1,
			LastChangedAtMs: 1,
			Body: core.TranscriptBodyTool{
				Call:         core.OpaqueToolCallFromValue(transcriptTestJSON(cached)),
				Presentation: &presentation,
			},
		}
		fmt.Fprintf(&output, "\n=== %s (transcript row) ===\n%s\n", row.label, TranscriptItemText(&item))
	}
	transcriptAppendToolRow(&output, "non-execute tool title",
		newTranscriptTestCall("read", "Read src/lib.rs").kind(acp.ToolKindRead).build())
	// The flat text lists a call's terminals as the tool detail does: the
	// output Codex reports for a terminal it opened itself, the bare id when
	// nothing else is known, and no exit line (nor an empty line) while the
	// call still runs.
	for _, row := range []struct {
		label, call string
		records     []core.TerminalOutputRecord
	}{
		{"codex terminal output", `{"toolCallId":"codex","title":"Run cargo test","kind":"execute","status":"completed",
			"rawInput":{"command":"cargo test"},"content":[{"type":"terminal","terminalId":"exec-1"}],
			"rawOutput":{"formatted_output":"tests passed","exit_code":0}}`, nil},
		{"codex terminal output without exit code", `{"toolCallId":"codex","title":"Run cargo test","kind":"execute","status":"completed",
			"rawInput":{"command":"cargo test"},"content":[{"type":"terminal","terminalId":"exec-1"}],
			"rawOutput":{"formatted_output":"tests passed"}}`, nil},
		{"terminal without output", `{"toolCallId":"bare","title":"Run cargo test","kind":"execute","status":"completed",
			"rawInput":{"command":"cargo test"},"content":[{"type":"terminal","terminalId":"exec-2\u001b[31m"}]}`, nil},
		{"running terminal without output", `{"toolCallId":"running","title":"Run cargo test","kind":"execute","status":"in_progress",
			"rawInput":{"command":"cargo test"},"content":[{"type":"terminal","terminalId":"term-1"}]}`,
			[]core.TerminalOutputRecord{{TerminalID: "term-1"}}},
		{"running terminal", `{"toolCallId":"running","title":"Run cargo test","kind":"execute","status":"in_progress",
			"rawInput":{"command":"cargo test"},"content":[{"type":"terminal","terminalId":"term-1"}]}`,
			[]core.TerminalOutputRecord{{TerminalID: "term-1", Output: core.NewPackedText("compiling")}}},
	} {
		var call acp.ToolCall
		if err := json.Unmarshal([]byte(row.call), &call); err != nil {
			t.Fatal(err)
		}
		presentation := ToolCallPresentation(&call)
		item := core.TranscriptItem{
			StableID:        "tool:terminal",
			Position:        1,
			CreatedAtMs:     1,
			LastChangedAtMs: 1,
			Body: core.TranscriptBodyTool{
				Call:            core.OpaqueToolCallFromValue(json.RawMessage(row.call)),
				Presentation:    &presentation,
				TerminalOutputs: row.records,
			},
		}
		fmt.Fprintf(&output, "\n=== %s (transcript row) ===\n%s\n", row.label, TranscriptItemText(&item))
	}

	assertTranscriptGolden(t, "transcript-tool-row-summary", output.String())
}

func TestCodexPatchResultPreservesLiveChat(t *testing.T) {
	var entries []core.ChatEntry
	var call acp.ToolCall
	if err := json.Unmarshal([]byte(`{"toolCallId":"patch","title":"Run command","kind":"execute","status":"failed",
 "content":[{"type":"terminal","terminalId":"remote"}],
 "rawOutput":{"command":"git apply","error":"provider error","formatted_output":"terminal diagnostic","exit_code":7}}`), &call); err != nil {
		t.Fatal(err)
	}
	ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{Kind: acp.SessionUpdateKindToolCall, ToolCall: &call})
	entry := &entries[0]
	summary := *entry.ToolSummary
	update := acp.SessionUpdate{Kind: acp.SessionUpdateKindToolCallUpdate, ToolCallUpdate: &acp.ToolCallUpdate{
		ToolCallID: "patch", RawOutput: json.RawMessage(`{"type":"custom_tool_call_output","output":"patch rejected"}`),
	}}
	ApplySessionUpdateToEntries(&entries, 2, nil, update)
	ApplySessionUpdateToEntries(&entries, 3, nil, update)
	if entry.ToolError == nil || *entry.ToolError != "provider error" || entry.ToolUpdateState.OutputCommand == nil || *entry.ToolSummary != summary {
		t.Errorf("lost error or summary inputs: %+v", entry)
	}
	if len(entry.ToolContent) != 2 || entry.ToolContent[0].Text != "patch rejected" || entry.ToolContent[1].Text != "terminal diagnostic" || !strings.Contains(entry.ToolContent[1].English(), "exited 7") {
		t.Errorf("chat details: %+v", entry.ToolContent)
	}
}
