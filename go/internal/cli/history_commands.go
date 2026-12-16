package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/spf13/cobra"
)

type historyArgs struct {
	json  bool
	fetch func(context.Context, *apiClient) (json.RawMessage, error)
}

func historyIDs(ids []string) *[]string {
	if len(ids) == 0 {
		return nil
	}
	return &ids
}

func (args *historyArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)

	bind := func(cmd *cobra.Command, fetch func(context.Context, *apiClient) (json.RawMessage, error)) {
		clapOf(cmd).flag(&args.json, "json", jsonHelp)
		leaf(cmd, func() error { args.fetch = fetch; return run() })
	}
	scope := func(c *clapCommand, sessions *[]string, project **string) {
		c.option("project", "Filter by project path or name", storeOptional(project))
		c.option("session", "Restrict to this session; repeat for several sessions", appendString(sessions), multiple())
	}
	sessionScope := func(c *clapCommand, sessions *[]string, project, since, until **string) {
		scope(c, sessions, project)
		c.option("since", "Include sessions overlapping this lower time bound", storeOptional(since))
		c.option("until", "Include sessions overlapping this upper time bound", storeOptional(until))
	}
	page := func(c *clapCommand, order, cursor **string) {
		c.option("order", "Session ordering", storeOptional(order), possibleValues("newest", "oldest"), defaultValue("newest"))
		c.option("cursor", "Resume from a previous next_cursor", storeOptional(cursor))
	}
	var list core.HistoryQueryListSessions
	var listIDs []string
	var listLimit *uint64
	var archived, unarchived bool
	sessions := subcommand("sessions", "List retained sessions and activity counts")
	meta.subcommand(sessions)
	sc := clapOf(sessions)
	sessionScope(sc, &listIDs, &list.Project, &list.Since, &list.Until)
	page(sc, &list.Order, &list.Cursor)
	sc.option("harness", "Filter by harness", storeOptional(&list.Harness))
	sc.flag(&archived, "archived", "Show archived sessions only", conflictsWith("unarchived"))
	sc.flag(&unarchived, "unarchived", "Exclude archived sessions")
	sc.flag(&list.IncludeUsage, "usage", "Include token usage and costs")
	sc.option("limit", "Most sessions to return (1–100)", storeU64(&listLimit, 1))
	bind(sessions, func(ctx context.Context, api *apiClient) (json.RawMessage, error) {
		list.SessionIDs = historyIDs(listIDs)
		if archived || unarchived {
			list.Archived = &archived
		}
		if listLimit != nil {
			list.Limit = *listLimit
		}
		return api.historySessions(ctx, list)
	})
	var search core.HistoryQuerySearchHistory
	var searchIDs []string
	var searchLimit, contextMessages, searchChars *uint64
	searchCmd := subcommand("search", "Search retained session history")
	meta.subcommand(searchCmd)
	searchClap := clapOf(searchCmd)
	searchClap.positional("query", "Full-text query", storeString(&search.Query), required())
	sessionScope(searchClap, &searchIDs, &search.Project, &search.Since, &search.Until)
	page(searchClap, &search.Order, &search.Cursor)
	searchClap.option("role", "Restrict full-text hits to this role", storeOptional(&search.Role), possibleValues("user", "assistant", "tool", "event", "dialogue"))
	searchClap.option("limit", "Most sessions to return (1–50)", storeU64(&searchLimit, 1))
	searchClap.option("context", "Messages of context around each full-text hit (0–5)", storeU64(&contextMessages, 0))
	searchClap.option("max_chars", "Total text budget for returned hits", storeU64(&searchChars, 1))
	bind(searchCmd, func(ctx context.Context, api *apiClient) (json.RawMessage, error) {
		search.SessionIDs = historyIDs(searchIDs)
		if searchLimit != nil {
			search.Limit = *searchLimit
		}
		if contextMessages != nil {
			search.ContextMessages = *contextMessages
		}
		if searchChars != nil {
			search.MaxChars = *searchChars
		}
		return api.historySearch(ctx, search)
	})
	var read core.HistoryQueryReadSession
	var readChars, readOffset *uint64
	readCmd := subcommand("read", "Read a page or signed slice of one session's messages")
	meta.subcommand(readCmd)
	readClap := clapOf(readCmd)
	readClap.positional("session_id", "Session ID or unique prefix", storeString(&read.SessionID), required())
	readClap.option("begin", "Start index before role filtering, counting from the end if negative", storeI64(&read.SliceBegin), allowHyphenValues())
	readClap.option("end", "Exclusive end index before role filtering, counting from the end if negative", storeI64(&read.SliceEnd), allowHyphenValues())
	readClap.option("role", "Restrict messages to this role", storeOptional(&read.Role), possibleValues("user", "assistant", "tool", "event", "dialogue"))
	readClap.option("offset", "Character offset within a single message", storeU64(&readOffset, 0))
	readClap.option("max_chars", "Total text budget for returned messages", storeU64(&readChars, 1))
	readClap.option("max_message_chars", "Per-message character budget", storeU64(&read.MaxMessageChars, 0))
	readClap.flag(&read.Tail, "tail", "Read the last page of the selected range")
	bind(readCmd, func(ctx context.Context, api *apiClient) (json.RawMessage, error) {
		if readChars != nil {
			read.MaxChars = *readChars
		}
		if readOffset != nil {
			read.Offset = *readOffset
		}
		return api.historyRead(ctx, read)
	})
	for _, summary := range []bool{false, true} {
		var q core.HistoryQueryListActions
		var ids, actions []string
		var limit, offset, chars, samples *uint64
		command := subcommand("actions", "List tool calls across retained sessions")
		if summary {
			command = subcommand("summary", "Summarize tool calls across retained sessions")
		}
		meta.subcommand(command)
		c := clapOf(command)
		scope(c, &ids, &q.Project)
		c.option("since", "Earliest action start (use session overlap if unknown)", storeOptional(&q.Since))
		c.option("until", "Latest action start (use session overlap if unknown)", storeOptional(&q.Until))
		c.option("tool", "Filter by tool name", storeOptional(&q.Tool))
		c.option("text", "Find text in tool names, commands, errors or retained parameters", storeOptional(&q.Text))
		c.flag(&q.FailedOnly, "failed", "Show only actions reported as errors")
		c.option("exit_code", "Show only actions with this signed exit code", storeI64(&q.ExitCode), allowHyphenValues())
		c.option("min_duration_ms", "Show only actions lasting at least this many milliseconds", storeI64(&q.MinDurationMs))
		c.option("limit", "Maximum results (1–100)", storeU64(&limit, 1))
		if summary {
			var by, order *string
			c.option("group_by", "Group actions by this field", storeOptional(&by), possibleValues("tool", "command", "session", "error"))
			c.option("sort_by", "Rank groups by this metric", storeOptional(&order), possibleValues("count", "failed", "duration"))
			c.option("samples", "Examples per group (0–5)", storeU64(&samples, 0))
			bind(command, func(ctx context.Context, api *apiClient) (json.RawMessage, error) {
				request := core.HistoryQuerySummarizeActions{SessionIDs: historyIDs(ids), Project: q.Project, Since: q.Since, Until: q.Until, Tool: q.Tool, Text: q.Text, FailedOnly: q.FailedOnly, ExitCode: q.ExitCode, MinDurationMs: q.MinDurationMs, GroupBy: by, SortBy: order}
				if limit != nil {
					request.Limit = *limit
				}
				if samples != nil {
					request.Samples = *samples
				}
				return api.historySummary(ctx, request)
			})
			continue
		}
		c.option("action", "Restrict to this action ID, repeat for several calls", appendString(&actions), multiple())
		c.option("sort", "Action ordering", storeOptional(&q.Sort), possibleValues("newest", "oldest", "slowest"))
		c.flag(&q.IncludeInput, "input", "Include the redacted tool input when retained")
		c.flag(&q.IncludeOutput, "output", "Include the redacted tool output when retained")
		c.option("offset", "Character offset for one action and one detail field", storeU64(&offset, 0))
		c.option("max_chars", "Total character budget for action details", storeU64(&chars, 1))
		c.option("cursor", "Resume from a previous next_cursor", storeOptional(&q.Cursor))
		bind(command, func(ctx context.Context, api *apiClient) (json.RawMessage, error) {
			q.SessionIDs, q.ActionIDs = historyIDs(ids), historyIDs(actions)
			if limit != nil {
				q.Limit = *limit
			}
			if offset != nil {
				q.Offset = *offset
			}
			if chars != nil {
				q.MaxChars = *chars
			}
			return api.historyActions(ctx, q)
		})
	}
	group(cmd, true, nil)
}

func history(ctx context.Context, args historyArgs) error {
	api, err := apiClientConnect(ctx)
	if err != nil {
		return err
	}
	result, err := args.fetch(ctx, api)
	if err != nil {
		return err
	}
	if args.json {
		return printJSON(result)
	}
	return renderHistory(result)
}

func renderHistory(result json.RawMessage) error {
	type row = map[string]any
	var data row
	decoder := json.NewDecoder(bytes.NewReader(result))
	decoder.UseNumber()
	if err := decoder.Decode(&data); err != nil {
		return err
	}
	var lines []string
	records := func(r row, key string) []any { items, _ := r[key].([]any); return items }
	fields := func(r row, keys ...string) string {
		var parts []string
		for _, k := range keys {
			if v, ok := r[k]; ok {
				text, ok := v.(string)
				if !ok {
					b, err := json.Marshal(v)
					if err != nil {
						continue
					}
					text = string(b)
				}
				parts = append(parts, k+"="+text)
			}
		}
		return strings.Join(parts, "  ")
	}
	message := func(m row) string {
		return fmt.Sprintf("[%v] %s  %s  %s", m["i"], m["role"], m["text"], fields(m, "action_id", "offset", "next_offset"))
	}
	action := func(a row) {
		lines = append(lines, fmt.Sprintf("%s  %s[%v]  %s  %s  %s", a["action_id"], a["session_id"], a["i"], a["tool_name"], a["status"], a["command_preview"]))
		for _, keys := range [][]string{{"exit_code", "duration_ms", "error_snippet", "detail_available"}, {"input", "input_excerpt", "input_offset", "input_next_offset", "input_truncated", "input_unavailable"}, {"output", "output_offset", "output_next_offset", "output_truncated", "output_deferred", "output_unavailable"}} {
			if detail := fields(a, keys...); detail != "" {
				lines = append(lines, "  "+detail)
			}
		}
	}
	for _, v := range records(data, "sessions") {
		s := v.(row)
		lines = append(lines, fmt.Sprintf("%s  %s  %s  %s", s["session_id"], s["project"], s["title"], fields(s, "harness", "archived", "action_count", "failed_actions", "subagent_count")))
		if counts, ok := s["message_counts"].(row); ok {
			lines = append(lines, "  "+fields(counts, "total", "user", "assistant", "tool", "event"))
		}
		if usage, ok := s["usage"].(row); ok {
			lines = append(lines, "  "+fields(usage, slices.Sorted(maps.Keys(usage))...))
		}
		for _, v := range records(s, "hits") {
			hit := v.(row)
			before := true
			for _, v := range records(hit, "context") {
				m := v.(row)
				if before && historyIndex(m["i"]) > historyIndex(hit["i"]) {
					lines = append(lines, message(hit))
					before = false
				}
				lines = append(lines, "  "+message(m))
			}
			if before {
				lines = append(lines, message(hit))
			}
		}
	}
	if h, ok := data["session"].(row); ok {
		lines = append(lines, fields(h, "session_id", "title", "project", "harness")+"  "+fields(data, "total_messages", "slice_begin", "slice_end"))
	}
	for _, v := range records(data, "messages") {
		lines = append(lines, message(v.(row)))
	}
	for _, v := range records(data, "actions") {
		action(v.(row))
	}
	if _, ok := data["groups"]; ok {
		lines = append(lines, fields(data, "group_by", "total_groups", "total", "failed", "measured", "total_duration_ms", "max_duration_ms"))
	}
	for _, v := range records(data, "groups") {
		g := v.(row)
		lines = append(lines, fields(g, "kind", "key", "title", "count", "failed", "measured", "total_duration_ms", "max_duration_ms"))
		for _, sample := range records(g, "samples") {
			action(sample.(row))
		}
	}
	if missing := fields(data, "unresolved_session", "unresolved_sessions", "unresolved_action_ids"); missing != "" {
		lines = append(lines, missing)
	}
	if len(lines) == 0 {
		lines = append(lines, l10n.T("No matches"))
	}
	if counts := fields(data, "term_counts", "prefix_hits"); counts != "" {
		lines = append(lines, counts)
	}
	if cursor, ok := data["next_cursor"].(string); ok {
		lines = append(lines, "--cursor "+cursor)
	}
	for _, key := range []string{"next", "earlier"} {
		if page, ok := data[key].(row); ok {
			lines = append(lines, key+"  "+fields(page, "slice_begin", "slice_end", "tail", "offset"))
		}
	}
	if data["index_state"] == "backfilling" {
		lines = append(lines, "index_state=backfilling")
	}
	for i, s := range lines {
		lines[i] = core.SanitizeTerminalText(s)
	}
	printLines(lines)
	return nil
}
func historyIndex(v any) int64 {
	n, _ := v.(json.Number).Int64()
	return n
}
