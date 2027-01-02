package transcript

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestFileSummarySources(t *testing.T) {
	for _, tc := range []struct {
		title       string
		kind        acp.ToolKind
		input, want string
	}{
		{"Read", acp.ToolKindRead, `{"file_path":"/src/main.go"}`, "Read main.go"},
		{"Write", acp.ToolKindEdit, `{"file_path":"C:\\dir\\x.txt"}`, "Write x.txt"},
		{"Edit", acp.ToolKindEdit, `{"file_path":"\\\\host\\share\\x.txt"}`, "Edit x.txt"},
		{"read_file", acp.ToolKindOther, `{"Path":"dir/x"}`, "read_file x"},
		{"write_file", acp.ToolKindEdit, `{"Path":"dir/y"}`, "write_file y"},
		{"edit_file", acp.ToolKindEdit, `{"Path":"dir/z"}`, "edit_file z"},
		{"apply_patch", acp.ToolKindEdit, `"*** Add File: a/x"`, "apply_patch x"},
		{"apply_patch", acp.ToolKindOther, `{"input":"*** Begin Patch\n*** Update File: d/x\n*** Add File: d/y\n*** Delete File: a/x\n*** Delete File: z"}`, "apply_patch x y +2"},
		{"Read src/lib.rs", acp.ToolKindRead, "", "Read lib.rs"},
		{"List files", acp.ToolKindRead, "", "List"},
		{"Read file", acp.ToolKindRead, "", "Read"},
		{"Grep", acp.ToolKindOther, `{"pattern":"ab","path":"src/a"}`, "Grep"},
		{"Glob", acp.ToolKindSearch, `{"pattern":"*","path":"src/a"}`, "Glob"},
		{"Read", acp.ToolKindRead, `{"server":"mj_agents","tool":"spawn_worker","path":"src/a"}`, "mj_spawn_worker"},
		{"Which file? ", acp.ToolKindRead, `{"path":"src/a"}`, "Which file?"},
		{"Read", acp.ToolKindRead, `{"path":"[redacted:secret]/a"}`, "Read"},
		{"run_command", acp.ToolKindExecute, `{"CommandLine":"cat src/test.go > out.log","args":["ignored"]}`, "cat test.go > out.log"},
	} {
		call := newTranscriptTestCall("id", tc.title).kind(tc.kind).build()
		if tc.input != "" {
			call.RawInput = json.RawMessage(tc.input)
		}
		if got := ToolCallPresentation(call).Summary; got != tc.want {
			t.Errorf("%s got %q want %q", tc.title, got, tc.want)
		}
	}
}

func TestFileSummaryUpdatesAndRetention(t *testing.T) {
	call := newTranscriptTestCall("id", "Edit").kind(acp.ToolKindEdit).status(acp.ToolCallStatusCompleted).rawInput(`{"path":"dir/file.go"}`).build()
	var entries []core.ChatEntry
	ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{ToolCall: call})
	if got := entries[0].ToolPresentation.Source.Text(); got != "Edit dir/file.go" {
		t.Fatal(got)
	}
	status := acp.ToolCallStatusCompleted
	for i, tc := range []struct {
		fields acp.ToolCallUpdate
		want   string
	}{
		{acp.ToolCallUpdate{Status: &status}, "Edit file.go"},
		{acp.ToolCallUpdate{RawInput: json.RawMessage("{}")}, "Edit"},
		{acp.ToolCallUpdate{Content: []acp.ToolCallContent{{Kind: acp.ToolCallContentKindDiff, Diff: &acp.Diff{Path: "src/test.go"}}}}, "Edit test.go"},
		{acp.ToolCallUpdate{Locations: []acp.ToolCallLocation{{Path: "other/path.go"}}}, "Edit path.go"},
	} {
		tc.fields.ToolCallID = call.ToolCallID
		if ToolCallUpdateChangesPresentation(call, &tc.fields) != (i > 0) {
			t.Errorf("change detection %d", i)
		}
		ApplySessionUpdateToEntries(&entries, uint64(i+2), nil, acp.SessionUpdate{ToolCallUpdate: &tc.fields})
		if got := *entries[0].ToolSummary; got != tc.want {
			t.Errorf("step %d got %q want %q", i, got, tc.want)
		}
		UpdateToolCall(call, &tc.fields)
	}
	call.RawInput = nil
	p := ToolCallPresentation(call)
	var body core.TranscriptBody = core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(transcriptTestJSON(call)), Presentation: &p}
	if core.TranscriptBodyIsLegacyCompactedTool(body) || !CompactToolCallForRetention(&body) || body.(core.TranscriptBodyTool).Presentation.Summary != "Edit path.go" {
		t.Fatal("lost location during retention")
	}

	staleCall := newTranscriptTestCall("stale", "Read").kind(acp.ToolKindRead).status(acp.ToolCallStatusCompleted).rawInput(`{"file_path":"/src/main.go"}`).build()
	stalePresentation := core.ToolCallPresentation{
		Summary:        "Read",
		Source:         core.NewPackedText("Read"),
		SourceKind:     core.ToolSummarySourceKindTitle,
		ToolKind:       acp.ToolKindRead,
		SummaryVersion: ToolSummaryVersion - 1,
	}
	var staleBody core.TranscriptBody = core.TranscriptBodyTool{
		Call:         core.OpaqueToolCallFromValue(transcriptTestJSON(staleCall)),
		Presentation: &stalePresentation,
	}
	if !CompactToolCallForRetention(&staleBody) {
		t.Fatal("expected stale call compaction")
	}
	compacted := staleBody.(core.TranscriptBodyTool).Presentation
	if compacted == nil || compacted.Summary != "Read main.go" || compacted.SummaryVersion != ToolSummaryVersion {
		t.Fatalf("stale compaction got %+v, want Read main.go v%d", compacted, ToolSummaryVersion)
	}
}

func TestShellFileSummaries(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{"cat > foo.bar", "cat > foo.bar"},
		{"> foo.bar cat", "cat > foo.bar"},
		{"cat <<'EOF' > /tmp/foo.bar\ndata\nEOF\nls", "cat > foo.bar ; ls"},
		{"grep x | head | sort > baz.csv", "grep | head | sort > baz.csv"},
		{"echo hi >> $K/ledger.md", "echo >> ledger.md"},
		{"cmd 2>/dev/null > /dev/null", "cmd"},
		{"cmd 2>&1 | tee run.log", "cmd | tee run.log"},
		{"make 2> build.err", "make 2> build.err"},
		{"(a && b) > out.log", "(a && b) > out.log"},
		{"{ echo a; echo b; } > out.txt", "{ echo ; echo } > out.txt"},
		{"> empty.txt", "> empty.txt"},
		{"cat 0< input 1>| out 2>> err", "cat < input > out 2>> err"},
		{"sort < input.csv 2> errors.log > output.csv", "sort < input.csv 2> errors.log > output.csv"},
		{"cmd > $OUT", "cmd"},
		{`cat "$K/requests/foo.json" "$f" "$dst/" "$PREFIX.txt" "$DIR/$FILE"`, "cat foo.json"},
		{`cat "$K"/requests/pending/pr-23003* 'dir/a b'`, `cat pr-23003* a\ b`},
		{"head -n 20 /d/a", "head a"},
		{"head -20 /d/a", "head a"},
		{"tail -n +1 -F a", "tail a"},
		{"tee -a a", "tee a"},
		{"cp -r d/a d/b", "cp a b"},
		{"mv a b", "mv a b"},
		{"rm -rf a.go b.go c.go d.go", "rm a.go b.go +2"},
		{"chmod +x build.sh", "chmod build.sh"},
		{`unzip -qo out.zip -d "$dst/"`, "unzip out.zip"},
		{"python3 build.py", "python3 build.py"},
		{"python3 -c 'print()'", "python3"},
		{"python3 - <<'PY'\npass\nPY", "python3"},
		{"bash -eu -o pipefail dir/verify.sh", "bash verify.sh"},
		{"bash -s -- production < scripts/deploy.sh", "bash < deploy.sh"},
		{"sh -s -- arg < scripts/deploy.sh", "sh < deploy.sh"},
		{"bash -c 'git status'", "git status"},
		{"grep -inE pat -A25 a", "grep a"},
		{"rg -g '*.go' pat -t go src/file.go", "rg file.go"},
		{"sed -i '' 's/a/b/' file", "sed file"},
		{"sed -i 's/a/b/' file", "sed"},
		{"awk -F, '{print}' foo=1 file.csv", "awk file.csv"},
		{`jq -c --arg x y '.' "$D/foo.json"`, "jq foo.json"},
		{"cat a --unknown b", "cat"},
		{"sort -nr -k2,2 -t, dir/data.csv", "sort data.csv"},
		{"cut -d: -f1 /etc/passwd", "cut passwd"},
		{"ls -la src/tests", "ls tests"},
		{"node --require preload --no-warnings tools/test.js", "node test.js"},
		{"node --eval 'console.log(1)'", "node"},
		{"python3 -m module name", "python3"},
		{"python3 -IB -X dev dir/test.py", "python3 test.py"},
		{"perl -Mstrict dir/test.pl", "perl test.pl"},
		{"chown --reference=orig dir/test", "chown test"},
		{"grep -ePAT -m10 src/test", "grep test"},
		{"rg --files -g '*.go' src/lib", "rg lib"},
		{"sed -i.bak -e 's/a/b/' dir/file", "sed file"},
		{"sed -i .bak -e 's/a/b/' dir/file", "sed"},
		{"sed --in-place 's/a/b/' dir/file", "sed file"},
		{"sed --in-place=.bak 's/a/b/' dir/file", "sed file"},
		{"jq --args . text", "jq"},
		{"cmd 3<>in &>>log", "cmd 3<> in &>> log"},
		{"while a; do b; done >log", "{ a ; b } > log"},
		{"cat /dev/null /dev/fd/3 NUL - '*' 'https://example.org/a'", "cat"},
	})
}

func TestFilePresentationLiveParity(t *testing.T) {
	call := newTranscriptTestCall("id", "Read").kind(acp.ToolKindRead).rawInput(`{"path":"dir/file.go","command":"cat src/script"}`).build()
	call.Name = new("mcp__mj_agents__spawn_worker")
	var entries []core.ChatEntry
	ApplySessionUpdateToEntries(&entries, 1, nil, acp.SessionUpdate{ToolCall: call})
	check := func(step int, want string) {
		t.Helper()
		p := ToolCallPresentation(call)
		if p.Summary != want || !transcriptPresentationEqual(*entries[0].ToolPresentation, p) {
			t.Fatalf("step %d live %+v materialized %+v want %q", step, entries[0].ToolPresentation, p, want)
		}
	}
	check(0, "mj_spawn_worker")
	for i, tc := range []struct {
		update  acp.ToolCallUpdate
		changed bool
		want    string
	}{
		{acp.ToolCallUpdate{Status: new(acp.ToolCallStatusInProgress)}, false, "mj_spawn_worker"},
		{acp.ToolCallUpdate{Name: new("read_file")}, true, "Read file.go"},
		{acp.ToolCallUpdate{Title: new("Edit")}, true, "Edit file.go"},
		{acp.ToolCallUpdate{Title: new("Read")}, true, "Read file.go"},
		{acp.ToolCallUpdate{Title: new("Read /new/path")}, true, "Read file.go"},
		{acp.ToolCallUpdate{Kind: new(acp.ToolKindExecute), RawInput: json.RawMessage(`{"command":"cat src/script","path":"dir/file.go"}`)}, true, "cat script"},
		{acp.ToolCallUpdate{Kind: new(acp.ToolKindRead), Title: new("Read")}, true, "Read file.go"},
		{acp.ToolCallUpdate{RawInput: json.RawMessage("{}"), Locations: []acp.ToolCallLocation{{Path: "dir/report:123"}}}, true, "Read report:123"},
		{acp.ToolCallUpdate{Locations: []acp.ToolCallLocation{{Path: "dir/report:123", Line: new(uint32(9))}}}, false, "Read report:123"},
		{acp.ToolCallUpdate{Locations: []acp.ToolCallLocation{{Path: "a/lib.rs"}, {Path: "b/lib.rs"}, {Path: "a/lib.rs"}}}, true, "Read lib.rs +1"},
		{acp.ToolCallUpdate{Name: new("mcp__mj_agents__spawn_worker")}, true, "mj_spawn_worker"},
		{acp.ToolCallUpdate{Kind: new(acp.ToolKindExecute), Title: new("Bash"), RawInput: json.RawMessage(`{"command":"cat src/script"}`)}, true, "mj_spawn_worker"},
		{acp.ToolCallUpdate{Name: new("bash")}, true, "cat script"},
		{acp.ToolCallUpdate{Name: new("mcp__mj_agents__spawn_worker"), RawInput: json.RawMessage("{}"), RawOutput: json.RawMessage(`{"command":"cat src/from_out.go"}`)}, true, "mj_spawn_worker"},
		{acp.ToolCallUpdate{Name: new("bash")}, true, "cat from_out.go"},
		{acp.ToolCallUpdate{RawOutput: json.RawMessage("{}")}, true, "Bash"},
	} {
		tc.update.ToolCallID = call.ToolCallID
		if ToolCallUpdateChangesPresentation(call, &tc.update) != tc.changed {
			t.Errorf("step %d change detection", i+1)
		}
		prevPtr := entries[0].ToolPresentation
		UpdateToolCall(call, &tc.update)
		ApplySessionUpdateToEntries(&entries, uint64(i+2), nil, acp.SessionUpdate{ToolCallUpdate: &tc.update})
		if !tc.changed && entries[0].ToolPresentation != prevPtr {
			t.Errorf("step %d recomputed presentation on unchanged update", i+1)
		}
		check(i+1, tc.want)
	}
}

func TestFilePresentationPathTitlesAndSearches(t *testing.T) {
	for _, tc := range []struct {
		title string
		kind  acp.ToolKind
		want  string
	}{
		{"/tmp/probe/workspace/README.md", acp.ToolKindRead, "Read README.md"},
		{"/tmp/my folder/README.md", acp.ToolKindRead, "Read README.md"},
		{"/dev/null", acp.ToolKindRead, "Read"},
		{"/tmp/[redacted:credential]", acp.ToolKindRead, "Read"},
		{"fs.readFile", acp.ToolKindRead, "fs.readFile"},
		{"a/file", acp.ToolKindEdit, "Edit file"},
		{"~/x", acp.ToolKindDelete, "Delete x"},
		{`C:\folder\foo`, acp.ToolKindMove, "Move foo"},
	} {
		p := ToolCallPresentation(newTranscriptTestCall("id", tc.title).kind(tc.kind).build())
		if p.Summary != tc.want || p.Source.Text() != tc.title {
			t.Errorf("%q got %+v", tc.title, p)
		}
	}
	call := newTranscriptTestCall("id", "Read").kind(acp.ToolKindRead).rawInput(`{"path":"dir/file.go"}`).build()
	prev := ToolCallPresentation(call)
	if p := UpdateToolCallPresentation(&prev, "Read /new/path", nil, nil, nil); p.Summary != "Read path" {
		t.Errorf("stale presentation %+v", p)
	}
	for _, input := range []string{`{"pattern":"*"}`, `{"url":"http://example.test"}`, `{"query":"foo"}`} {
		call := newTranscriptTestCall("id", "Search").kind(acp.ToolKindOther).rawInput(input).build()
		call.Locations = []acp.ToolCallLocation{{Path: "private/file"}}
		if got := ToolCallPresentation(call).Summary; got != "Search" {
			t.Errorf("%s got %q", input, got)
		}
	}
}

func TestFileSummaryPatchHeaders(t *testing.T) {
	for input, want := range map[string]string{
		`{"message":"*** Add File: a/file"}`:                                                "apply_patch",
		`{"input":"Example:\n*** Add File: a/file"}`:                                        "apply_patch",
		`{"body":"  *** Update File: a/file\n*** Move to: b/moved"}`:                        "apply_patch file moved",
		`{"patch":"*** Begin Patch\n*** Update File: a/lib.rs\n*** Update File: b/lib.rs"}`: "apply_patch lib.rs +1",
	} {
		call := newTranscriptTestCall("id", "apply_patch").kind(acp.ToolKindEdit).rawInput(input).build()
		if got := ToolCallPresentation(call).Summary; got != want {
			t.Errorf("%s got %q", input, got)
		}
	}
}

func TestSummaryFileNameBounds(t *testing.T) {
	for _, bad := range []string{"foo…", "a{b", "a}b", "}{", strings.Repeat("本", 256)} {
		if _, ok := summaryFileName(bad); ok {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, ok := summaryFileName(strings.Repeat("本", 255)); !ok {
		t.Error("rejected 255 runes")
	}
}

func TestFileOptionArities(t *testing.T) {
	for name, opts := range operandOptions {
		if strings.ContainsAny(opts.flags, opts.values) {
			t.Errorf("%s short flags overlap", name)
		}
		for _, flag := range strings.Fields(opts.longFlags) {
			if slices.Contains(strings.Fields(opts.longValues), flag) {
				t.Errorf("%s --%s conflicts", name, flag)
			}
		}
	}
}

func TestFileSummaryOperandSelection(t *testing.T) {
	transcriptAssertCommandSummaries(t, [][2]string{
		{`sort [redacted:credential] tr '\n' ' '`, "sort"},
		{`cat "$DIR\file"`, "cat"},
		{`cat C:\$DIR\file`, "cat file"},
		{`cat '-'n file.txt`, "cat file.txt"},
		{`cp "$D/recent-607/"{custody.jsonl,live.json,preliminary-eligibility.json,validate_scratch.py,verdicts.json}`, "cp custody.jsonl live.json +3"},
		{"cp dir/{a/foo.go,b/bar.go}", "cp foo.go bar.go"},
		{"ls pending/pr-{22940,23118,23132}-*", "ls pr-22940-* pr-23118-* +1"},
		{"ls dir/{a,{b,c}}", "ls"},
		{"ls dir/{a,}", "ls"},
		{"ls dir/'{a,b}'", "ls {a,b}"},
		{"ls a/.git b/.git c/.git", "ls .git +2"},
		{"ls a/.git b/.git c/other", "ls .git other +1"},
		{"cp a/.git b/.git", "cp .git .git"},
		{"diff a/lib.rs b/lib.rs", "diff lib.rs lib.rs"},
		{"grep --color -T pattern file", "grep file"},
		{"grep --colour pattern file", "grep file"},
		{"rg --no-mmap pattern a/analyzer b/analyzer", "rg analyzer +1"},
		{"ls -w 80 dir", "ls dir"},
		{"stat -f FORMAT filename", "stat"},
		{"stat -t '%Y' filename", "stat"},
		{"ls -D '%F' dir", "ls"},
		{"chown --preserve-root user file", "chown file"},
		{"chmod -x script.sh", "chmod script.sh"},
		{"awk -E program file", "awk file"},
		{"awk '1' out=/tmp/value file.txt dir/a=b.txt", "awk file.txt a=b.txt"},
		{"sed -i bak -e 's/a/b/' src/input.txt", "sed"},
		{"sed -e 's/a/b/' -i .bak src/input.txt", "sed"},
		{"sed -e p -i .hidden second", "sed"},
		{"sed -e p -i .env", "sed"},
		{"sed -e p -i ./src/input.txt second", "sed"},
		{"sed -e p -i -- .hidden second", "sed"},
		{"node --experimental-loader lib.js script.js", "node script.js"},
		{"node --experimental-new lib.js script.js", "node"},
		{"node --trace-uncaught script.js", "node script.js"},
		{"python3.11 dir/script.py", "python3.11 script.py"},
		{"python3.foo dir/script.py", "python3.foo"},
		{"grep file.go -e pattern", "grep file.go"},
		{"rg file.go --regexp pattern", "rg file.go"},
		{"grep pattern -- -e", "grep -e"},
		{"rmdir -pv old/dir", "rmdir dir"},
		{"gofmt -sw src/x.go", "gofmt x.go"},
		{"rustfmt --check --edition 2021 src/x.rs", "rustfmt x.rs"},
		{"{ :; } > out.log", "> out.log"},
		{"(:) > out.log", "> out.log"},
		{"a; [ -f input ] > result.txt && b", "a ; > result.txt && b"},
		{"unset X 2> err.log", "2> err.log"},
		{"[[ -f x ]] > out.txt", "> out.txt"},
		{"((i++)) > out.txt", "> out.txt"},
		{"let x=1 > out.txt", "> out.txt"},
		{"a; { [ -e foo ]; } > log; b", "a ; > log ; b"},
		{"for f in a b; do echo \"$f\"; done > out.log", "echo > out.log"},
		{"{ printf x; cat; } > out.log", "{ printf ; cat } > out.log"},
		{"{ (a) > inner.log; } > outer.log", "{ (a) > inner.log } > outer.log"},
		{"(cd d && make) > log\ncat log", "(cd && make) > log ; cat log"},
		{"x=1 > out.log", "> out.log"},
		{"result=$(cat input.txt) > out.txt", "cat input.txt ; > out.txt"},
		{"export result=$(cat input.txt) > out.txt", "cat input.txt ; > out.txt"},
		{"export x=1 > out.txt", "> out.txt"},
		{"sort -o /tmp/results.csv", "sort -o results.csv"},
		{"sort -uo /tmp/results.csv dir/in.csv", "sort -o results.csv in.csv"},
		{"sort -o /tmp/results.csv src/input.csv > stdout.log", "sort -o results.csv input.csv > stdout.log"},
		{"sort -o /tmp/cl-master.txt /tmp/cl-master.txt", "sort -o cl-master.txt cl-master.txt"},
		{"sort -o/tmp/results.csv", "sort -o results.csv"},
		{"sort --output=/tmp/results.csv", "sort -o results.csv"},
		{"sort --output=dir/results.csv src/input.csv > stdout.log", "sort -o results.csv input.csv > stdout.log"},
		{`sort --output="$DIR/results.csv"`, "sort -o results.csv"},
		{"sort -o /tmp/out.csv a.csv b.csv c.csv", "sort -o out.csv a.csv b.csv +1"},
		{"sort -o /tmp/a.csv -o /dev/null", "sort"},
		{"zstd -o /tmp/out.zst dir/in.bin", "zstd -o out.zst in.bin"},
		{"patch -o /tmp/out.go dir/in.go", "patch -o out.go in.go"},
		{"bash -c 'echo a; echo b' > out.log", "bash -c { echo ; echo } > out.log"},
		{"{ bash -c 'echo a; echo b'; } > out.log", "bash -c { echo ; echo } > out.log"},
		{"bash -c 'echo a > inner.log' > out.log", "bash -c { echo > inner.log } > out.log"},
		{"timeout 30 bash -lc 'grep x | head' 2> err.log", "timeout bash -c { grep | head } 2> err.log"},
		{"ssh builder 'cat > report'", "ssh builder { cat > report }"},
		{"ssh builder cat > report", "ssh builder cat > report"},
		{"ssh builder 'cat > report' > local.log", "ssh builder { cat > report } > local.log"},
		{"cmd >& out.log", "cmd >& out.log"},
		{"cmd >&2; cmd >&-; cmd 2>&1", "cmd ; cmd ; cmd"},
		{"cat 'a|b'", `cat a\|b`},
		{"echo > 'a;b'", `echo > a\;b`},
		{"cat 'a&b' 'a<b' 'a>b'", `cat a\&b a\<b +1`},
		{"cat 'a(b)'", `cat a\(b\)`},
		{"which go", "which go"},
		{"which -a python3", "which python3"},
		{"which -s git", "which git"},
		{"which -as go", "which go"},
		{"which --all go", "which go"},
		{"which -- go", "which go"},
		{"which go git", "which go git"},
		{"which go git cargo", "which go git +1"},
		{"which /usr/bin/git", "which git"},
		{`which "$tool"`, "which"},
		{"which -x 4 go", "which"},
		{"which --unknown go", "which"},
		{"which -a go 2>/dev/null && go version", "which go && go version"},
		{"which", "which"},
	})
	if got := transcriptExecuteSummary(transcriptCommand([]string{"cat", "dir/{a,b}"})); got != "cat {a,b}" {
		t.Errorf("argv %q", got)
	}
	if got := transcriptExecuteSummary(transcriptCommand([]string{"sort", "-o", "/tmp/results.csv", "src/input.csv"})); got != "sort -o results.csv input.csv" {
		t.Errorf("sort argv %q", got)
	}
	if got := transcriptExecuteSummary(transcriptCommand([]string{"which", "-a", "go", "git"})); got != "which go git" {
		t.Errorf("which argv %q", got)
	}
	cached := newTranscriptTestCall("cached-which", "Bash").kind(acp.ToolKindExecute).
		rawInput(transcriptCommand("which go")).build()
	stale := ToolCallPresentation(cached)
	stale.Summary = "which"
	stale.SummaryVersion = ToolSummaryVersion - 1
	item := core.TranscriptItem{
		StableID:        "tool:cached-which",
		Position:        1,
		CreatedAtMs:     1,
		LastChangedAtMs: 1,
		Body: core.TranscriptBodyTool{
			Call:         core.OpaqueToolCallFromValue(transcriptTestJSON(cached)),
			Presentation: &stale,
		},
	}
	if got := TranscriptItemText(&item); got != "which go" {
		t.Errorf("stale cached which got %q, want %q", got, "which go")
	}
}
