package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/spf13/cobra"
)

type historyArgs struct{ command historyCommand }

//sumtype:decl
type historyCommand interface{ isHistoryCommand() }

type historyCommandSearch struct {
	query                                      string
	project, role, since, until, order, cursor *string
	sessions                                   []string
	limit, contextMessages, maxChars           *uint64
	json                                       bool
}

type historyCommandRead struct {
	sessionID                      string
	begin, end                     *int64
	role                           *string
	offset, maxChars               *uint64
	maxMessageChars                *uint64
	tail, aggregate, summary, json bool
}

type historyCommandActions struct {
	sessions                       []string
	parent, project, tool, command *string
	search, since, until, cursor   *string
	failed, summary, json          bool
	exitCode, minDurationMs        *int64
	limit                          *uint64
}

type historyCommandAction struct {
	actionID            string
	input, output, json bool
	outputLimit         *uint64
}

func (historyCommandSearch) isHistoryCommand()  {}
func (historyCommandRead) isHistoryCommand()    {}
func (historyCommandActions) isHistoryCommand() {}
func (historyCommandAction) isHistoryCommand()  {}

func (args *historyArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)

	var search historyCommandSearch
	searchCmd := subcommand("search", "Search or list retained session history")
	meta.subcommand(searchCmd)
	searchClap := clapOf(searchCmd)
	searchClap.positional("query", "Full-text query; omit to list sessions", storeString(&search.query))
	searchClap.option("project", "Filter by project path or name", storeOptional(&search.project))
	searchClap.option("session", "Restrict to this session; repeat for several sessions", appendString(&search.sessions), multiple())
	searchClap.option("role", "Restrict full-text hits to this role", storeOptional(&search.role), possibleValues("user", "assistant", "tool", "dialogue"))
	searchClap.option("since", "Include sessions overlapping this lower time bound", storeOptional(&search.since))
	searchClap.option("until", "Include sessions overlapping this upper time bound", storeOptional(&search.until))
	searchClap.option("order", "Session ordering", storeOptional(&search.order), possibleValues("newest", "oldest"), defaultValue("newest"))
	searchClap.option("limit", "Most sessions to return (1–50)", storeU64(&search.limit, 1))
	searchClap.option("context", "Messages of context around each full-text hit (0–5)", storeU64(&search.contextMessages, 0))
	searchClap.option("max_chars", "Total text budget for returned hits", storeU64(&search.maxChars, 1))
	searchClap.option("cursor", "Resume from a previous next_cursor", storeOptional(&search.cursor))
	searchClap.flag(&search.json, "json", jsonHelp)
	leaf(searchCmd, func() error { args.command = search; return run() })

	bindRead := func(summary bool) {
		var read historyCommandRead
		read.summary = summary
		name := "read"
		var about l10n.Text = "Read a page or signed slice of one session's messages"
		if summary {
			name, about = "summary", "Summarize one session's messages, actions, and usage"
		}
		readCmd := subcommand(name, about)
		meta.subcommand(readCmd)
		readClap := clapOf(readCmd)
		readClap.positional("session_id", "Session ID or unique prefix", storeString(&read.sessionID), required())
		readClap.option("begin", "Slice start in role-filtered messages; negative counts from the end", storeI64(&read.begin), allowHyphenValues())
		readClap.option("end", "Exclusive slice end in role-filtered messages; negative counts from the end", storeI64(&read.end), allowHyphenValues())
		readClap.option("role", "Restrict messages to this role", storeOptional(&read.role), possibleValues("user", "assistant", "tool", "dialogue"))
		if !summary {
			readClap.option("offset", "Character offset within the first returned message", storeU64(&read.offset, 0))
			readClap.option("max_chars", "Total text budget for returned messages", storeU64(&read.maxChars, 1))
			readClap.option("max_message_chars", "Per-message character budget", storeU64(&read.maxMessageChars, 0))
			readClap.flag(&read.tail, "tail", "Read the last page of the selected range")
			readClap.flag(&read.aggregate, "aggregate", "Summarize the selected messages instead of printing them")
		}
		readClap.flag(&read.json, "json", jsonHelp)
		leaf(readCmd, func() error { args.command = read; return run() })
	}
	bindRead(false)
	bindRead(true)

	var actions historyCommandActions
	actionsCmd := subcommand("actions", "List or summarize tool calls across retained sessions")
	meta.subcommand(actionsCmd)
	actionsClap := clapOf(actionsCmd)
	actionsClap.option("session", "Restrict to this session; repeat for several sessions", appendString(&actions.sessions), multiple(), conflictsWith("parent"))
	actionsClap.option("parent", "Read this session and every retained descendant", storeOptional(&actions.parent), conflictsWith("session"))
	actionsClap.option("project", "Filter by project path or name", storeOptional(&actions.project))
	actionsClap.option("tool", "Filter by tool name or kind", storeOptional(&actions.tool))
	actionsClap.option("command", "Filter by literal text in the command preview", storeOptional(&actions.command))
	actionsClap.option("search", "Filter by literal text in the tool, preview, or error", storeOptional(&actions.search))
	actionsClap.flag(&actions.failed, "failed", "Show only actions reported as errors")
	actionsClap.option("exit_code", "Show only actions with this signed exit code", storeI64(&actions.exitCode), allowHyphenValues())
	actionsClap.option("min_duration_ms", "Show only actions lasting at least this many milliseconds", storeI64(&actions.minDurationMs))
	actionsClap.option("since", "Include actions started at or after this time", storeOptional(&actions.since))
	actionsClap.option("until", "Include actions started at or before this time", storeOptional(&actions.until))
	actionsClap.flag(&actions.summary, "summary", "Print only aggregate counts and by-tool totals")
	actionsClap.option("limit", "Most actions to return (1–100)", storeU64(&actions.limit, 1))
	actionsClap.option("cursor", "Resume from a previous next_cursor", storeOptional(&actions.cursor))
	actionsClap.flag(&actions.json, "json", jsonHelp)
	leaf(actionsCmd, func() error { args.command = actions; return run() })

	var action historyCommandAction
	actionCmd := subcommand("action", "Inspect one tool call by its action_id")
	meta.subcommand(actionCmd)
	actionClap := clapOf(actionCmd)
	actionClap.positional("action_id", "Opaque action_id from history actions or a summary", storeString(&action.actionID), required())
	actionClap.flag(&action.input, "input", "Include the redacted tool input when retained")
	actionClap.flag(&action.output, "output", "Include the redacted tool output when retained")
	actionClap.option("output_limit", "Maximum output bytes (1–262144)", storeU64(&action.outputLimit, 1), requires("output"))
	actionClap.flag(&action.json, "json", jsonHelp)
	leaf(actionCmd, func() error { args.command = action; return run() })

	group(cmd, true, nil)
}

//sumtype:decl
type historyAPI interface {
	historySearch(context.Context, core.HistoryQuerySearchHistory) (json.RawMessage, error)
	historyRead(context.Context, core.HistoryQueryReadSession) (json.RawMessage, error)
	historyActions(context.Context, core.HistoryQueryQueryActions) (json.RawMessage, error)
	historyAction(context.Context, string, bool, bool, *uint64) (json.RawMessage, error)
}

func history(ctx context.Context, args historyArgs) error {
	if historyJSON(args.command) {
		speakEnglish()
	}
	api, err := apiClientConnect(ctx)
	if err != nil {
		return err
	}
	return historyExecute(ctx, api, args.command)
}

func historyJSON(command historyCommand) bool {
	switch command := command.(type) {
	case historyCommandSearch:
		return command.json
	case historyCommandRead:
		return command.json
	case historyCommandActions:
		return command.json
	case historyCommandAction:
		return command.json
	}
	panic(fmt.Sprintf("unknown history command %T", command))
}

func historyExecute(ctx context.Context, api historyAPI, command historyCommand) error {
	switch command := command.(type) {
	case historyCommandSearch:
		result, err := api.historySearch(ctx, command.request())
		if err != nil {
			return err
		}
		if command.json {
			return printJSON(result)
		}
		var response historySearchResponse
		if err := historyDecode(result, &response); err != nil {
			return err
		}
		printLines(historySearchLines(&response))
		return nil
	case historyCommandRead:
		result, err := api.historyRead(ctx, command.request())
		if err != nil {
			return err
		}
		if command.json {
			return printJSON(result)
		}
		var response historyReadResponse
		if err := historyDecode(result, &response); err != nil {
			return err
		}
		if command.aggregate || command.summary {
			printLines(historySummaryLines(&response))
		} else {
			printLines(historyReadLines(&response, command))
		}
		return nil
	case historyCommandActions:
		result, err := api.historyActions(ctx, command.request())
		if err != nil {
			return err
		}
		if command.json {
			return printJSON(result)
		}
		var response historyActionsResponse
		if err := historyDecode(result, &response); err != nil {
			return err
		}
		printLines(historyActionsLines(&response))
		return nil
	case historyCommandAction:
		result, err := api.historyAction(ctx, command.actionID, command.input, command.output, command.outputLimit)
		if err != nil {
			return err
		}
		if command.json {
			return printJSON(result)
		}
		var response historyActionRecord
		if err := historyDecode(result, &response); err != nil {
			return err
		}
		printLines(historyActionLines(&response))
		return nil
	}
	panic(fmt.Sprintf("unknown history command %T", command))
}

func historyDecode(data json.RawMessage, target any) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(data, &envelope) == nil {
		if payload, ok := envelope["data"]; ok && string(payload) != "null" {
			data = payload
		}
	}
	if err := json.Unmarshal(data, target); err != nil {
		return l10n.Errorf("decode the history response: %w", err)
	}
	return nil
}

func (c historyCommandSearch) request() core.HistoryQuerySearchHistory {
	query := core.HistoryQuerySearchHistory{Query: c.query, Project: c.project, Role: c.role, Since: c.since, Until: c.until, Order: c.order, Cursor: c.cursor, Limit: 20, MaxChars: core.TextDefault()}
	if len(c.sessions) > 0 {
		ids := append([]string(nil), c.sessions...)
		query.SessionIDs = &ids
	}
	if c.limit != nil {
		query.Limit = *c.limit
	}
	if c.contextMessages != nil {
		query.ContextMessages = *c.contextMessages
	}
	if c.maxChars != nil {
		query.MaxChars = *c.maxChars
	}
	return query
}

func (c historyCommandRead) request() core.HistoryQueryReadSession {
	query := core.HistoryQueryReadSession{SessionID: c.sessionID, Role: c.role, SliceBegin: c.begin, SliceEnd: c.end, Tail: c.tail, Aggregate: c.aggregate || c.summary, Limit: core.PageDefault(), MaxChars: core.TextDefault(), MaxMessageChars: c.maxMessageChars}
	if query.SliceBegin == nil && query.SliceEnd == nil {
		begin := int64(0)
		query.SliceBegin = &begin
	}
	if c.offset != nil {
		query.Offset = *c.offset
	}
	if c.maxChars != nil {
		query.MaxChars = *c.maxChars
	}
	return query
}

func (c historyCommandActions) request() core.HistoryQueryQueryActions {
	query := core.HistoryQueryQueryActions{Project: c.project, Tool: c.tool, Command: c.command, Search: c.search, FailedOnly: c.failed, ExitCode: c.exitCode, MinDurationMs: c.minDurationMs, Since: c.since, Until: c.until, SummaryOnly: c.summary, Cursor: c.cursor, Limit: 50}
	if len(c.sessions) > 0 {
		ids := append([]string(nil), c.sessions...)
		query.SessionIDs = &ids
	}
	if c.parent != nil {
		query.SessionID = c.parent
		query.IncludeSubagents = true
	}
	if c.limit != nil {
		query.Limit = *c.limit
	}
	return query
}

func historyCell(text string) string { return core.SanitizeTerminalText(text) }

func historyPreview(text string, limit int) string {
	text = strings.Join(strings.Fields(historyCell(text)), " ")
	if limit > 0 && utf8.RuneCountInString(text) > limit {
		runes := []rune(text)
		text = string(runes[:limit-1]) + "…"
	}
	return text
}

func historyOptional(value *string) string {
	if value == nil {
		return "-"
	}
	return historyCell(*value)
}

type historyMessage struct {
	I             int              `json:"i"`
	Role          string           `json:"role"`
	Text          string           `json:"text"`
	Excerpt       string           `json:"excerpt"`
	Offset        int              `json:"offset"`
	ExcerptOffset int              `json:"excerpt_offset"`
	TextChars     int              `json:"text_chars"`
	Truncated     bool             `json:"truncated"`
	NextOffset    *int             `json:"next_offset"`
	ContextBefore []historyMessage `json:"context_before"`
	ContextAfter  []historyMessage `json:"context_after"`
}

type historySession struct {
	SessionID     string           `json:"session_id"`
	Title         string           `json:"title"`
	Tool          string           `json:"tool"`
	Project       string           `json:"project"`
	Started       *string          `json:"started"`
	Ended         *string          `json:"ended"`
	IndexedAt     *string          `json:"indexed_at"`
	Active        *bool            `json:"active"`
	Archived      *bool            `json:"archived"`
	TotalMessages int              `json:"total_messages"`
	HitsInSession int              `json:"hits_in_session"`
	Hits          []historyMessage `json:"hits"`
}

type historySearchResponse struct {
	Mode            string            `json:"mode"`
	Sessions        []historySession  `json:"sessions"`
	TotalMatched    *int              `json:"total_matched"`
	NextCursor      *string           `json:"next_cursor"`
	SelfOmitted     int               `json:"self_omitted"`
	SelfHitsOmitted int               `json:"self_hits_omitted"`
	TimeFilterScope string            `json:"time_filter_scope"`
	Unresolved      []json.RawMessage `json:"unresolved_sessions"`
	Notices         []json.RawMessage `json:"notices"`
}

type historySlice struct {
	Begin int `json:"begin"`
	End   int `json:"end"`
}

type historyMessageCounts struct {
	User      int `json:"user"`
	Assistant int `json:"assistant"`
	Tool      int `json:"tool"`
	Total     int `json:"total"`
}

type historyToolSummary struct {
	Tool            string `json:"tool"`
	Calls           int    `json:"calls"`
	Errors          int    `json:"errors"`
	TotalDurationMs int64  `json:"total_duration_ms"`
	MaxDurationMs   int64  `json:"max_duration_ms"`
}

type historyActionSummary struct {
	Total           int                  `json:"total"`
	Errors          int                  `json:"errors"`
	WithExitCode    int                  `json:"with_exit_code"`
	NonZeroExit     int                  `json:"non_zero_exit"`
	TotalDurationMs int64                `json:"total_duration_ms"`
	UnknownDuration int                  `json:"unknown_duration"`
	ByTool          []historyToolSummary `json:"by_tool"`
}

type historyObservationSample struct {
	I            int     `json:"i"`
	ActionID     string  `json:"action_id"`
	Tool         string  `json:"tool"`
	Preview      string  `json:"preview"`
	ExitCode     *int64  `json:"exit_code"`
	DurationMs   *int64  `json:"duration_ms"`
	ErrorSnippet *string `json:"error_snippet"`
}

type historyObservation struct {
	Kind    string                     `json:"kind"`
	Count   int                        `json:"count"`
	Samples []historyObservationSample `json:"samples"`
}

type historyUsage struct {
	Scope            string                            `json:"scope"`
	Totals           map[string]core.UsageCounterTotal `json:"totals"`
	Coverage         core.UsageCoverage                `json:"coverage"`
	TurnCostUsdTicks uint64                            `json:"turn_cost_usd_ticks"`
	SubagentCount    int                               `json:"subagent_count"`
}

type historySessionUsage struct {
	RootUsage *historyUsage           `json:"root_usage"`
	TreeUsage *historyUsage           `json:"tree_usage"`
	Valuation *core.ValuationMetadata `json:"valuation"`
}

type historyReadResponse struct {
	historySession
	SliceScope       string                `json:"slice_scope"`
	Slice            *historySlice         `json:"slice"`
	MessageCounts    *historyMessageCounts `json:"message_counts"`
	FilteredMessages *int                  `json:"filtered_messages"`
	ActionsCoverage  string                `json:"actions_coverage"`
	Actions          *historyActionSummary `json:"actions"`
	Observations     []historyObservation  `json:"observations"`
	SessionUsage     *historySessionUsage  `json:"session_usage"`
	Messages         []historyMessage      `json:"messages"`
	Next             *historyReadCursor    `json:"next"`
	Earlier          *historyReadCursor    `json:"earlier"`
}

type historyReadCursor struct {
	SliceBegin *int64 `json:"slice_begin,omitempty"`
	SliceEnd   *int64 `json:"slice_end,omitempty"`
	Offset     *int64 `json:"offset,omitempty"`
	Tail       bool   `json:"tail,omitempty"`
}

type historyActionRecord struct {
	Source                  string          `json:"source"`
	SessionID               string          `json:"session_id"`
	OwnerSessionID          string          `json:"owner_session_id"`
	ActionID                string          `json:"action_id"`
	Tool                    string          `json:"tool"`
	ToolKind                string          `json:"tool_kind"`
	Preview                 string          `json:"preview"`
	DetailHint              string          `json:"detail_hint"`
	SessionTitle            string          `json:"session_title"`
	Project                 string          `json:"project"`
	I                       *int            `json:"i"`
	StableID                string          `json:"stable_id"`
	IsError                 *bool           `json:"is_error"`
	ExitCode                *int64          `json:"exit_code"`
	Signal                  *string         `json:"signal"`
	StartedAtMs             *int64          `json:"started_at_ms"`
	DurationMs              *int64          `json:"duration_ms"`
	ErrorSnippet            *string         `json:"error_snippet"`
	Input                   json.RawMessage `json:"input"`
	InputSummary            json.RawMessage `json:"input_summary"`
	Output                  *string         `json:"output"`
	OutputTotalBytes        *int            `json:"output_total_bytes"`
	OutputTruncated         bool            `json:"output_truncated"`
	DetailSource            string          `json:"detail_source"`
	DetailWithheldReason    string          `json:"detail_withheld_reason"`
	DetailUnavailableReason string          `json:"detail_unavailable_reason"`
}

type historyActionsResponse struct {
	TotalMatched          int                   `json:"total_matched"`
	ActionsCoverage       string                `json:"actions_coverage"`
	Summary               historyActionSummary  `json:"summary"`
	Actions               []historyActionRecord `json:"actions"`
	NextCursor            *string               `json:"next_cursor"`
	OmittedPurgedChildren []struct {
		SessionID string `json:"session_id"`
		TaskName  string `json:"task_name"`
	} `json:"omitted_purged_children"`
	Unresolved []json.RawMessage `json:"unresolved_sessions"`
}

func historySearchLines(response *historySearchResponse) []string {
	var lines []string
	if response.Mode == "list" {
		matched := len(response.Sessions)
		if response.TotalMatched != nil {
			matched = *response.TotalMatched
		}
		lines = append(lines, l10n.F("Sessions: %d matched, %d shown", matched, len(response.Sessions)))
	} else {
		lines = append(lines, l10n.F("Full-text sessions: %d", len(response.Sessions)))
	}
	for _, session := range response.Sessions {
		lines = append(lines, l10n.F("%s  %s", historyCell(session.SessionID), historyCell(session.Title)))
		metadata := []string{}
		if session.Tool != "" {
			metadata = append(metadata, l10n.F("tool %s", historyCell(session.Tool)))
		}
		if session.Project != "" {
			metadata = append(metadata, l10n.F("project %s", historyCell(session.Project)))
		}
		if session.Started != nil {
			metadata = append(metadata, l10n.F("started %s", historyOptional(session.Started)))
		}
		if session.Ended != nil {
			metadata = append(metadata, l10n.F("ended %s", historyOptional(session.Ended)))
		}
		metadata = append(metadata, l10n.F("%d messages", session.TotalMessages))
		if session.Archived != nil && *session.Archived {
			metadata = append(metadata, l10n.T("archived"))
		}
		lines = append(lines, "  "+strings.Join(metadata, "; "))
		for _, hit := range session.Hits {
			for _, context := range hit.ContextBefore {
				lines = append(lines, historyHitLine("context", &context))
			}
			lines = append(lines, historyHitLine("hit", &hit))
			for _, context := range hit.ContextAfter {
				lines = append(lines, historyHitLine("context", &context))
			}
		}
	}
	if response.NextCursor != nil {
		lines = append(lines, l10n.F("Next page: --cursor %s", historyCell(*response.NextCursor)))
	}
	if response.SelfOmitted > 0 || response.SelfHitsOmitted > 0 {
		lines = append(lines, l10n.F("Omitted from the calling session: %d sessions, %d hits", response.SelfOmitted, response.SelfHitsOmitted))
	}
	if len(response.Unresolved) > 0 {
		lines = append(lines, l10n.F("Unresolved session selectors: %d", len(response.Unresolved)))
	}
	return lines
}

func historyHitLine(kind string, hit *historyMessage) string {
	text := hit.Excerpt
	if text == "" {
		text = hit.Text
	}
	return l10n.F("  %s #%d %s: %s", kind, hit.I, historyCell(hit.Role), historyPreview(text, 500))
}

func historyReadLines(response *historyReadResponse, command historyCommandRead) []string {
	lines := []string{
		l10n.F("Session %s  %s", historyCell(response.SessionID), historyCell(response.Title)),
		l10n.F("Messages: %d total, %d shown", response.TotalMessages, len(response.Messages)),
	}
	for _, message := range response.Messages {
		text := message.Text
		if text == "" {
			text = message.Excerpt
		}
		lines = append(lines, l10n.F("[%d] %s", message.I, historyCell(message.Role)), historyCell(text))
		if message.Truncated {
			offset := message.Offset
			if message.NextOffset != nil {
				offset = *message.NextOffset
			}
			lines = append(lines, l10n.F("  [truncated at %d of %d characters]", offset, message.TextChars))
		}
	}
	lines = append(lines, historyCursorLines(response, command)...)
	return lines
}

func historyCursorLines(response *historyReadResponse, command historyCommandRead) []string {
	var lines []string
	if text := historyCursorText(response.Next, command); text != "" {
		lines = append(lines, l10n.F("Next: %s", text))
	}
	if text := historyCursorText(response.Earlier, command); text != "" {
		lines = append(lines, l10n.F("Earlier: %s", text))
	}
	return lines
}

func historyCursorText(cursor *historyReadCursor, command historyCommandRead) string {
	if cursor == nil {
		return ""
	}
	parts := []string{}
	if cursor.SliceBegin != nil {
		parts = append(parts, fmt.Sprintf("--begin %d", *cursor.SliceBegin))
	}
	if cursor.SliceEnd != nil {
		parts = append(parts, fmt.Sprintf("--end %d", *cursor.SliceEnd))
	}
	if cursor.Offset != nil && *cursor.Offset != 0 {
		parts = append(parts, fmt.Sprintf("--offset %d", *cursor.Offset))
	}
	if cursor.Tail {
		parts = append(parts, "--tail")
	}
	if command.role != nil {
		parts = append(parts, "--role "+historyCell(*command.role))
	}
	if command.maxChars != nil {
		parts = append(parts, fmt.Sprintf("--max-chars %d", *command.maxChars))
	}
	if command.maxMessageChars != nil {
		parts = append(parts, fmt.Sprintf("--max-message-chars %d", *command.maxMessageChars))
	}
	return strings.Join(parts, " ")
}

func historySummaryLines(response *historyReadResponse) []string {
	lines := []string{l10n.F("Session %s  %s", historyCell(response.SessionID), historyCell(response.Title))}
	if response.Slice != nil {
		lines = append(lines, l10n.F("Slice: [%d:%d] (%s)", response.Slice.Begin, response.Slice.End, historyCell(response.SliceScope)))
	}
	if counts := response.MessageCounts; counts != nil {
		lines = append(lines, l10n.F("Messages: %d total; %d user, %d assistant, %d tool", counts.Total, counts.User, counts.Assistant, counts.Tool))
	}
	if response.FilteredMessages != nil {
		lines = append(lines, l10n.F("Messages matching the role filter: %d", *response.FilteredMessages))
	}
	if response.Actions != nil {
		lines = append(lines, historyActionSummaryLines(response.ActionsCoverage, response.Actions)...)
	}
	for _, observation := range response.Observations {
		lines = append(lines, l10n.F("%s: %d", historyCell(observation.Kind), observation.Count))
		for _, sample := range observation.Samples {
			line := l10n.F("  %s  %s  #%d  %s", historyCell(sample.ActionID), historyCell(sample.Tool), sample.I, historyPreview(sample.Preview, 160))
			if sample.ExitCode != nil {
				line += l10n.F("  exit %d", *sample.ExitCode)
			}
			if sample.DurationMs != nil {
				line += l10n.F("  %d ms", *sample.DurationMs)
			}
			lines = append(lines, line)
			if sample.ErrorSnippet != nil {
				lines = append(lines, l10n.F("    error: %s", historyPreview(*sample.ErrorSnippet, 240)))
			}
		}
	}
	if response.SessionUsage != nil {
		for _, usage := range []*historyUsage{response.SessionUsage.RootUsage, response.SessionUsage.TreeUsage} {
			if usage != nil {
				lines = append(lines, historyUsageLines(usage)...)
			}
		}
		if response.SessionUsage.Valuation != nil {
			lines = append(lines, usageValuationLine(response.SessionUsage.Valuation))
		}
	}
	return lines
}

func historyActionSummaryLines(coverage string, summary *historyActionSummary) []string {
	lines := []string{
		l10n.F("Actions: %d total, %d errors; coverage %s", summary.Total, summary.Errors, historyCell(coverage)),
		l10n.F("Exit codes: %d reported, %d nonzero; duration %d ms, %d unknown", summary.WithExitCode, summary.NonZeroExit, summary.TotalDurationMs, summary.UnknownDuration),
	}
	if len(summary.ByTool) > 0 {
		lines = append(lines, l10n.T("TOOL  CALLS  ERRORS  TOTAL_MS  MAX_MS"))
	}
	for _, tool := range summary.ByTool {
		lines = append(lines, l10n.F("%s  %d  %d  %d  %d", historyCell(tool.Tool), tool.Calls, tool.Errors, tool.TotalDurationMs, tool.MaxDurationMs))
	}
	return lines
}

func historyUsageLines(usage *historyUsage) []string {
	cost := usageCostText(usage.TurnCostUsdTicks, usage.Coverage.HasKnownCost(), usage.Coverage.HasCostGaps())
	lines := []string{
		l10n.F("Usage (%s): %d turns, %d full-turn reports; priced cost %s", historyCell(usage.Scope), usage.Coverage.RecordedTurns, usage.Coverage.FullTurnReports, cost),
	}
	if usage.SubagentCount > 0 {
		lines = append(lines, l10n.F("Sub-agents included: %d", usage.SubagentCount))
	}
	for _, counter := range sortedKeys(usage.Totals) {
		total := usage.Totals[counter]
		lines = append(lines, l10n.F("  %s  %d tokens (%d turns)", historyCell(counter), total.Tokens, total.ReportedTurns))
	}
	return lines
}

func historyActionsLines(response *historyActionsResponse) []string {
	lines := []string{l10n.F("Matched actions: %d; coverage %s", response.TotalMatched, historyCell(response.ActionsCoverage))}
	lines = append(lines, historyActionSummaryLines(response.ActionsCoverage, &response.Summary)...)
	if len(response.Actions) > 0 {
		lines = append(lines, l10n.T("ACTION_ID  TOOL  STATUS  DURATION  PREVIEW"))
	}
	for _, action := range response.Actions {
		lines = append(lines, l10n.F("%s  %s  %s  %s  %s", historyCell(action.ActionID), historyCell(action.Tool), historyActionStatus(&action), historyActionDuration(&action), historyPreview(action.Preview, 120)))
	}
	if response.NextCursor != nil {
		lines = append(lines, l10n.F("Next page: --cursor %s", historyCell(*response.NextCursor)))
	}
	for _, child := range response.OmittedPurgedChildren {
		lines = append(lines, l10n.F("Omitted purged child: %s  %s", historyCell(child.SessionID), historyCell(child.TaskName)))
	}
	if len(response.Unresolved) > 0 {
		lines = append(lines, l10n.F("Unresolved session selectors: %d", len(response.Unresolved)))
	}
	return lines
}

func historyActionStatus(action *historyActionRecord) string {
	if action.Signal != nil {
		return l10n.F("signal %s", historyCell(*action.Signal))
	}
	if action.ExitCode != nil {
		return l10n.F("exit %d", *action.ExitCode)
	}
	if action.IsError != nil && *action.IsError {
		return l10n.T("error")
	}
	if action.IsError != nil {
		return l10n.T("ok")
	}
	return l10n.T("unknown")
}

func historyActionDuration(action *historyActionRecord) string {
	if action.DurationMs == nil {
		return "-"
	}
	return fmt.Sprintf("%dms", *action.DurationMs)
}

func historyActionLines(action *historyActionRecord) []string {
	lines := []string{
		l10n.F("Action %s", historyCell(action.ActionID)),
		l10n.F("Tool: %s (%s)", historyCell(action.Tool), historyCell(action.ToolKind)),
		l10n.F("Session: %s  %s", historyCell(action.SessionID), historyCell(action.SessionTitle)),
		l10n.F("Source: %s; owner: %s; detail: %s", historyCell(action.Source), historyCell(action.OwnerSessionID), historyCell(action.DetailHint)),
		l10n.F("Status: %s; duration: %s", historyActionStatus(action), historyActionDuration(action)),
	}
	if action.Project != "" {
		lines = append(lines, l10n.F("Project: %s", historyCell(action.Project)))
	}
	if action.I != nil {
		lines = append(lines, l10n.F("Message index: %d", *action.I))
	}
	if action.StartedAtMs != nil {
		lines = append(lines, l10n.F("Started at (Unix milliseconds): %d", *action.StartedAtMs))
	}
	if action.Preview != "" {
		lines = append(lines, l10n.F("Preview: %s", historyCell(action.Preview)))
	}
	if action.ErrorSnippet != nil {
		lines = append(lines, l10n.F("Error: %s", historyCell(*action.ErrorSnippet)))
	}
	if len(action.InputSummary) > 0 {
		lines = append(lines, l10n.T("Input summary:"), historyJSONCell(action.InputSummary))
	}
	if len(action.Input) > 0 {
		lines = append(lines, l10n.T("Input:"), historyJSONCell(action.Input))
	}
	if action.Output != nil {
		lines = append(lines, l10n.T("Output:"), historyCell(*action.Output))
		if action.OutputTruncated {
			total := 0
			if action.OutputTotalBytes != nil {
				total = *action.OutputTotalBytes
			}
			lines = append(lines, l10n.F("[output truncated; %d bytes total]", total))
		}
	}
	if action.DetailWithheldReason != "" {
		lines = append(lines, l10n.F("Detail withheld: %s", historyCell(action.DetailWithheldReason)))
	}
	if action.DetailUnavailableReason != "" {
		lines = append(lines, l10n.F("Detail unavailable: %s", historyCell(action.DetailUnavailableReason)))
	}
	return lines
}

func historyJSONCell(value json.RawMessage) string {
	encoded, err := core.SerdeJSONPretty(value)
	if err != nil {
		return historyCell(string(value))
	}
	return historyCell(string(encoded))
}
