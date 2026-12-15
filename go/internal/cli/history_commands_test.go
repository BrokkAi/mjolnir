package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type fakeHistoryAPI struct {
	search  []core.HistoryQuerySearchHistory
	reads   []core.HistoryQueryReadSession
	actions []core.HistoryQueryQueryActions
	details []struct {
		id            string
		input, output bool
		outputLimit   *uint64
	}
	results map[string]json.RawMessage
}

func (f *fakeHistoryAPI) historySearch(_ context.Context, query core.HistoryQuerySearchHistory) (json.RawMessage, error) {
	f.search = append(f.search, query)
	return f.results["search"], nil
}

func (f *fakeHistoryAPI) historyRead(_ context.Context, query core.HistoryQueryReadSession) (json.RawMessage, error) {
	f.reads = append(f.reads, query)
	return f.results["read"], nil
}

func (f *fakeHistoryAPI) historyActions(_ context.Context, query core.HistoryQueryQueryActions) (json.RawMessage, error) {
	f.actions = append(f.actions, query)
	return f.results["actions"], nil
}

func (f *fakeHistoryAPI) historyAction(_ context.Context, id string, input, output bool, outputLimit *uint64) (json.RawMessage, error) {
	f.details = append(f.details, struct {
		id            string
		input, output bool
		outputLimit   *uint64
	}{id: id, input: input, output: output, outputLimit: outputLimit})
	return f.results["action"], nil
}

func TestHistorySignedSliceAndExitCodeArgv(t *testing.T) {
	parsed, err := parseCommandLine([]string{"history", "read", "session", "--begin", "-1", "--end", "-2"})
	if err != nil {
		t.Fatal(err)
	}
	read, ok := parsed.command.(commandHistory).args.command.(historyCommandRead)
	if !ok || read.begin == nil || *read.begin != -1 || read.end == nil || *read.end != -2 {
		t.Fatalf("read arguments %#v", parsed.command)
	}
	parsed, err = parseCommandLine([]string{"history", "actions", "--exit-code", "-1"})
	if err != nil {
		t.Fatal(err)
	}
	actions, ok := parsed.command.(commandHistory).args.command.(historyCommandActions)
	if !ok || actions.exitCode == nil || *actions.exitCode != -1 {
		t.Fatalf("actions arguments %#v", parsed.command)
	}
}

func TestHistoryParentConflictsWithSessionAndBuildsTreeQuery(t *testing.T) {
	if _, err := parseCommandLine([]string{"history", "actions", "--parent", "p", "--session", "s"}); err == nil {
		t.Fatal("accepted --parent with --session")
	}
	parsed, err := parseCommandLine([]string{"history", "actions", "--parent", "p"})
	if err != nil {
		t.Fatal(err)
	}
	command := parsed.command.(commandHistory).args.command.(historyCommandActions)
	query := command.request()
	if query.SessionID == nil || *query.SessionID != "p" || !query.IncludeSubagents || query.SessionIDs != nil {
		t.Fatalf("tree query %#v", query)
	}
}

func TestHistoryExecuteEverySubcommand(t *testing.T) {
	api := &fakeHistoryAPI{results: map[string]json.RawMessage{
		"search":  json.RawMessage(`{"data":{"mode":"list","total_matched":1,"sessions":[{"session_id":"s","title":"Title","total_messages":2}]},"index_state":"ready"}`),
		"read":    json.RawMessage(`{"data":{"session_id":"s","title":"Title","total_messages":1,"messages":[{"i":0,"role":"user","text":"hello"}],"next":null,"earlier":null},"index_state":"ready"}`),
		"actions": json.RawMessage(`{"data":{"total_matched":1,"actions_coverage":"complete","summary":{"total":1,"by_tool":[]},"actions":[{"action_id":"a","tool":"shell","preview":"echo ok","is_error":false}]},"index_state":"ready"}`),
		"action":  json.RawMessage(`{"data":{"action_id":"a","tool":"shell","source":"wiki","session_id":"s","owner_session_id":"s","preview":"echo ok","is_error":false},"index_state":"ready"}`),
	}}
	for _, test := range []struct {
		name    string
		command historyCommand
		want    string
	}{
		{"search", historyCommandSearch{}, "Title"},
		{"read", historyCommandRead{sessionID: "s"}, "hello"},
		{"actions", historyCommandActions{}, "ACTION_ID"},
		{"action", historyCommandAction{actionID: "a"}, "Action a"},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := captureStdout(t, func() error { return historyExecute(context.Background(), api, test.command) })
			if !strings.Contains(output, test.want) {
				t.Fatalf("output %q does not contain %q", output, test.want)
			}
		})
	}
	if len(api.search) != 1 || len(api.reads) != 1 || len(api.actions) != 1 || len(api.details) != 1 {
		t.Fatalf("calls: %#v %#v %#v %#v", api.search, api.reads, api.actions, api.details)
	}
}

func TestHistorySummaryAliasAggregatesAndRendersUsage(t *testing.T) {
	begin := int64(-5)
	command := historyCommandRead{sessionID: "s", begin: &begin, summary: true}
	if !command.request().Aggregate {
		t.Fatal("summary did not set aggregate")
	}
	api := &fakeHistoryAPI{results: map[string]json.RawMessage{"read": json.RawMessage(`{"data":{
		"session_id":"s","title":"Summary","slice_scope":"full","slice":{"begin":0,"end":2},
		"message_counts":{"user":1,"assistant":1,"tool":0,"total":2},
		"actions_coverage":"complete","actions":{"total":1,"errors":0,"with_exit_code":1,"non_zero_exit":0,"total_duration_ms":12,"unknown_duration":0,"by_tool":[{"tool":"shell","calls":1,"errors":0,"total_duration_ms":12,"max_duration_ms":12}]},
		"observations":[{"kind":"slow_actions","count":1,"samples":[{"i":1,"action_id":"a","tool":"shell","preview":"sleep","duration_ms":12}]}],
		"session_usage":{"root_usage":{"scope":"session_total","totals":{"input_tokens":{"tokens":10,"reported_turns":1}},"coverage":{"recorded_turns":1,"full_turn_reports":1,"provider_cost_turns":1},"turn_cost_usd_ticks":42000000},"valuation":{"pricing_schedule":"test","cost_sources":{},"assumptions":{}}}
	},"index_state":"ready"}`)}}
	output := captureStdout(t, func() error { return historyExecute(context.Background(), api, command) })
	for _, want := range []string{"Messages: 2 total", "Actions: 1 total", "shell  1", "slow_actions", "Action", "a  shell", "Usage (session_total)", "10 tokens", "0.0042", "Assumptions:"} {
		if !strings.Contains(output, want) {
			t.Errorf("output missing %q:\n%s", want, output)
		}
	}
}

func TestHistorySummaryCostCoverage(t *testing.T) {
	tests := []struct {
		name, want string
		root, tree *historyUsage
	}{
		{
			name: "unknown root cost",
			root: &historyUsage{Scope: "root", Coverage: core.UsageCoverage{RecordedTurns: 1, FullTurnReports: 1}, TurnCostUsdTicks: 42000000},
			want: "Usage (root): 1 turns, 1 full-turn reports; priced cost unknown",
		},
		{
			name: "known zero tree cost",
			tree: &historyUsage{Scope: "tree", Coverage: core.UsageCoverage{RecordedTurns: 1, FullTurnReports: 1, ProviderCostTurns: 1}},
			want: "Usage (tree): 1 turns, 1 full-turn reports; priced cost $0.0000000000 USD",
		},
		{
			name: "partial root cost is a lower bound",
			root: &historyUsage{Scope: "root", Coverage: core.UsageCoverage{RecordedTurns: 2, FullTurnReports: 2, ProviderCostTurns: 1, MissingCostTurns: 1}, TurnCostUsdTicks: 12000000},
			want: "Usage (root): 2 turns, 2 full-turn reports; priced cost $0.0012000000 USD [lower bound]",
		},
		{
			name: "partial tree cost is a lower bound",
			tree: &historyUsage{Scope: "tree", Coverage: core.UsageCoverage{RecordedTurns: 2, FullTurnReports: 2, EstimatedCostTurns: 1, MissingCostTurns: 1}, TurnCostUsdTicks: 12000000},
			want: "Usage (tree): 2 turns, 2 full-turn reports; priced cost $0.0012000000 USD [lower bound]",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := &historyReadResponse{SessionUsage: &historySessionUsage{RootUsage: test.root, TreeUsage: test.tree}}
			output := strings.Join(historySummaryLines(response), "\n")
			if !strings.Contains(output, test.want) {
				t.Errorf("summary missing %q:\n%s", test.want, output)
			}
		})
	}
}

func TestHistoryJSONReturnsRawResponseForEverySubcommand(t *testing.T) {
	for _, test := range []struct {
		name    string
		command historyCommand
		key     string
	}{
		{"search", historyCommandSearch{json: true}, "search"},
		{"read", historyCommandRead{sessionID: "s", json: true}, "read"},
		{"summary", historyCommandRead{sessionID: "s", summary: true, json: true}, "read"},
		{"actions", historyCommandActions{json: true}, "actions"},
		{"action", historyCommandAction{actionID: "a", json: true}, "action"},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := json.RawMessage(`{"raw":{"preserved":true}}`)
			api := &fakeHistoryAPI{results: map[string]json.RawMessage{test.key: raw}}
			output := captureStdout(t, func() error { return historyExecute(context.Background(), api, test.command) })
			var decoded map[string]map[string]bool
			if err := json.Unmarshal([]byte(output), &decoded); err != nil || !decoded["raw"]["preserved"] {
				t.Fatalf("JSON output %q: %v", output, err)
			}
			if !historyJSON(test.command) {
				t.Fatal("JSON command not recognized")
			}
		})
	}
}

func TestHistoryHumanRenderingSanitizesEverySurface(t *testing.T) {
	escape := "bad\x1b[31m"
	search := &historySearchResponse{Sessions: []historySession{{SessionID: escape, Title: escape, Hits: []historyMessage{{Role: escape, Excerpt: escape}}}}}
	read := &historyReadResponse{historySession: historySession{SessionID: escape, Title: escape}, Messages: []historyMessage{{Role: escape, Text: escape}}}
	summary := &historyReadResponse{historySession: historySession{SessionID: escape}, MessageCounts: &historyMessageCounts{}, ActionsCoverage: escape, Actions: &historyActionSummary{ByTool: []historyToolSummary{{Tool: escape}}}, Observations: []historyObservation{{Kind: escape, Samples: []historyObservationSample{{ActionID: escape, Tool: escape, Preview: escape}}}}}
	actions := &historyActionsResponse{ActionsCoverage: escape, Actions: []historyActionRecord{{ActionID: escape, Tool: escape, Preview: escape}}}
	output := "out\x1b[31m"
	action := &historyActionRecord{ActionID: escape, Tool: escape, SessionID: escape, Output: &output, DetailWithheldReason: escape}
	for name, lines := range map[string][]string{
		"search": historySearchLines(search), "read": historyReadLines(read, historyCommandRead{}), "summary": historySummaryLines(summary), "actions": historyActionsLines(actions), "action": historyActionLines(action),
	} {
		if text := strings.Join(lines, "\n"); strings.Contains(text, "\x1b") {
			t.Errorf("%s emitted terminal escape: %q", name, text)
		}
	}
}

func TestHistoryReadContinuationFlags(t *testing.T) {
	role := "assistant"
	budget, perMessage := uint64(100), uint64(25)
	value := func(n int64) *int64 { return &n }
	command := historyCommandRead{role: &role, maxChars: &budget, maxMessageChars: &perMessage}
	for _, test := range []struct {
		name     string
		response historyReadResponse
		want     string
		begin    int64
		end      int64
		offset   uint64
		wantTail bool
	}{
		{"next page keeps offset without tail", historyReadResponse{Next: &historyReadCursor{SliceBegin: value(3), SliceEnd: value(8), Offset: value(12)}}, "--begin 3 --end 8 --offset 12 --role assistant --max-chars 100 --max-message-chars 25", 3, 8, 12, false},
		{"earlier slice tails within its absolute bounds", historyReadResponse{Earlier: &historyReadCursor{SliceBegin: value(2), SliceEnd: value(4), Tail: true}}, "--begin 2 --end 4 --tail --role assistant --max-chars 100 --max-message-chars 25", 2, 4, 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			lines := historyCursorLines(&test.response, command)
			if len(lines) != 1 || !strings.HasSuffix(lines[0], test.want) {
				t.Fatalf("continuation %q, want suffix %q", lines, test.want)
			}
			argv := append([]string{"history", "read", "session"}, strings.Fields(test.want)...)
			parsed, err := parseCommandLine(argv)
			if err != nil {
				t.Fatal(err)
			}
			read := parsed.command.(commandHistory).args.command.(historyCommandRead)
			if read.role == nil || *read.role != role || read.maxChars == nil || *read.maxChars != budget || read.maxMessageChars == nil || *read.maxMessageChars != perMessage || read.tail != test.wantTail {
				t.Fatalf("continuation arguments %#v", read)
			}
			query := read.request()
			if query.Tail != test.wantTail {
				t.Fatalf("continuation request tail=%t, want %t", query.Tail, test.wantTail)
			}
			if query.SliceBegin == nil || *query.SliceBegin != test.begin || query.SliceEnd == nil || *query.SliceEnd != test.end || query.Offset != test.offset {
				t.Fatalf("continuation request bounds [%v:%v] offset=%d", query.SliceBegin, query.SliceEnd, query.Offset)
			}
		})
	}
}

func TestHistorySearchFTSEnvelopeRendersHits(t *testing.T) {
	api := &fakeHistoryAPI{results: map[string]json.RawMessage{"search": json.RawMessage(`{"data":{"mode":"search","total_matched":1,"sessions":[{"session_id":"s","title":"Found session","hits":[{"i":1,"role":"user","excerpt":"needle found"}]}]},"index_state":"ready"}`)}}
	output := captureStdout(t, func() error { return historyExecute(context.Background(), api, historyCommandSearch{query: "needle"}) })
	if !strings.Contains(output, "needle found") || !strings.Contains(output, "Found session") {
		t.Fatalf("output: %s", output)
	}
}

func TestHistoryReadLeavesDefaultSliceToServer(t *testing.T) {
	query := (historyCommandRead{sessionID: "s"}).request()
	if query.SliceBegin != nil || query.SliceEnd != nil || query.Limit != 0 || query.MaxChars != core.TextDefault() {
		t.Fatalf("default query %#v", query)
	}
	end := int64(-1)
	query = (historyCommandRead{sessionID: "s", end: &end}).request()
	if query.SliceBegin != nil || query.SliceEnd == nil || *query.SliceEnd != -1 || query.Limit != 0 {
		t.Fatalf("end-only query %#v", query)
	}
}

func TestHistoryReadTailLeavesDefaultSliceToServer(t *testing.T) {
	parsed, err := parseCommandLine([]string{"history", "read", "session", "--tail"})
	if err != nil {
		t.Fatal(err)
	}
	read := parsed.command.(commandHistory).args.command.(historyCommandRead)
	query := read.request()
	if !read.tail || !query.Tail || query.SliceBegin != nil || query.SliceEnd != nil || query.Limit != 0 {
		t.Fatalf("tail query %#v (command %#v)", query, read)
	}
	if _, err := parseCommandLine([]string{"history", "summary", "session", "--tail"}); err == nil {
		t.Fatal("accepted --tail for history summary")
	}
}
