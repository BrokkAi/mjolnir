package cli

import (
	"context"
	"encoding/json"
	"fmt"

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
	sessions                     []string
	project, tool, command       *string
	search, since, until, cursor *string
	failed, summary, json        bool
	exitCode, minDurationMs      *int64
	limit                        *uint64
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
	actionsClap.option("session", "Restrict to this session; repeat for several sessions", appendString(&actions.sessions), multiple())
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
	actionClap.option("output_limit", "Maximum preview bytes (1–262144)", storeU64(&action.outputLimit, 1))
	actionClap.flag(&action.json, "json", jsonHelp)
	leaf(actionCmd, func() error { args.command = action; return run() })

	group(cmd, true, nil)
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
	query := core.HistoryQueryReadSession{SessionID: c.sessionID, Role: c.role, SliceBegin: c.begin, SliceEnd: c.end, Tail: c.tail, Aggregate: c.aggregate || c.summary, MaxChars: core.TextDefault(), MaxMessageChars: c.maxMessageChars}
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
	if c.limit != nil {
		query.Limit = *c.limit
	}
	return query
}

func history(ctx context.Context, args historyArgs) error {
	api, err := apiClientConnect(ctx)
	if err != nil {
		return err
	}
	var result json.RawMessage
	var asJSON bool
	switch c := args.command.(type) {
	case historyCommandSearch:
		asJSON = c.json
		result, err = api.historySearch(ctx, c.request())
	case historyCommandRead:
		asJSON = c.json
		result, err = api.historyRead(ctx, c.request())
	case historyCommandActions:
		asJSON = c.json
		result, err = api.historyActions(ctx, c.request())
	case historyCommandAction:
		asJSON = c.json
		result, err = api.historyAction(ctx, c.actionID, c.input, c.output, c.outputLimit)
	}
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(result)
	}
	type message struct {
		I          int
		Role, Text string
	}
	var response struct {
		Sessions []struct {
			ID             string `json:"session_id"`
			Title, Project string
			Hits           []struct {
				I       int
				Text    string
				Context []message
			}
		}

		Messages []message
		Actions  []struct {
			ID      string `json:"action_id"`
			Session string `json:"session_id"`
			Name    string `json:"tool_name"`
			Status  string
			Command string `json:"command_preview"`
		}
		Unresolved               []json.RawMessage `json:"unresolved_sessions"`
		TotalMessages            int               `json:"total_messages"`
		NextCursor               string            `json:"next_cursor"`
		Next, Earlier, Following json.RawMessage
		IndexState               string `json:"index_state"`
	}
	if err := json.Unmarshal(result, &response); err != nil {
		return err
	}
	var lines []string
	for _, s := range response.Sessions {
		lines = append(lines, fmt.Sprintf("%s  %s  %s", s.ID, s.Project, s.Title))
		for _, h := range s.Hits {
			hit := fmt.Sprintf("%s[%d]  %s", s.ID, h.I, h.Text)
			for _, m := range h.Context {
				if m.I > h.I && hit != "" {
					lines = append(lines, hit)
					hit = ""
				}
				lines = append(lines, fmt.Sprintf("  [%d] %s  %s", m.I, m.Role, m.Text))
			}
			if hit != "" {
				lines = append(lines, hit)
			}
		}
	}
	for _, entry := range response.Unresolved {
		lines = append(lines, "unresolved_session="+string(entry))
	}
	if len(response.Messages) > 0 {
		lines = append(lines, fmt.Sprintf("total_messages=%d", response.TotalMessages))
	}
	for _, m := range response.Messages {
		lines = append(lines, fmt.Sprintf("[%d] %s  %s", m.I, m.Role, m.Text))
	}
	for _, a := range response.Actions {
		lines = append(lines, fmt.Sprintf("%s  %s  %s  %s  %s", a.ID, a.Session, a.Name, a.Status, a.Command))
	}
	if len(lines) == 0 {
		return printJSON(result)
	}
	if response.NextCursor != "" {
		lines = append(lines, "--cursor "+response.NextCursor)
	}
	for _, v := range []json.RawMessage{response.Next, response.Earlier, response.Following} {
		if len(v) > 0 && string(v) != "null" {
			lines = append(lines, string(v))
		}
	}
	if response.IndexState == "backfilling" {
		lines = append(lines, "index_state=backfilling")
	}
	for i, s := range lines {
		lines[i] = core.SanitizeTerminalText(s)
	}
	printLines(lines)
	return nil
}
