package sessionwiki

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// historyAction is the common representation of indexed and retained tool calls.
type historyAction struct {
	nativeChildID, sessionTitle, project, detailHint, actionID string
	hasMsgIndex                                                bool
	signal                                                     *string
	outputLines                                                *int
	source, ownerSessionID, sessionID, stableID                string
	msgIndex                                                   int
	tool, toolKind, preview                                    string
	errorSnippet                                               *string
	isError                                                    *bool
	exitCode, durationMs, startedAtMs                          *int64
}

// historyActionMatches applies the same literal, action-level filters to every source.
func historyActionMatches(a historyAction, q *core.HistoryQueryQueryActions, since, until *time.Time) bool {
	if q.Tool != nil && !strings.EqualFold(a.tool, *q.Tool) && !strings.EqualFold(a.toolKind, *q.Tool) {
		return false
	}
	if q.Command != nil && !strings.Contains(strings.ToLower(a.preview), strings.ToLower(*q.Command)) {
		return false
	}
	if q.Search != nil {
		needle := strings.ToLower(*q.Search)
		snippet := ""
		if a.errorSnippet != nil {
			snippet = *a.errorSnippet
		}
		if !strings.Contains(strings.ToLower(a.tool), needle) && !strings.Contains(strings.ToLower(a.preview), needle) && !strings.Contains(strings.ToLower(snippet), needle) {
			return false
		}
	}
	if q.FailedOnly && (a.isError == nil || !*a.isError) {
		return false
	}
	if q.ExitCode != nil && (a.exitCode == nil || *a.exitCode != *q.ExitCode) {
		return false
	}
	if q.MinDurationMs != nil && (a.durationMs == nil || *a.durationMs < *q.MinDurationMs) {
		return false
	}
	if since != nil || until != nil {
		if a.startedAtMs == nil {
			return false
		}
		at := time.UnixMilli(*a.startedAtMs)
		if since != nil && at.Before(*since) || until != nil && at.After(*until) {
			return false
		}
	}
	return true
}

// historyActionCompare gives the stable order used by both paging and cursors.
func historyActionCompare(a, b historyAction) int {
	switch {
	case a.startedAtMs == nil && b.startedAtMs != nil:
		return 1
	case a.startedAtMs != nil && b.startedAtMs == nil:
		return -1
	case a.startedAtMs != nil && b.startedAtMs != nil:
		if c := cmp.Compare(*b.startedAtMs, *a.startedAtMs); c != 0 {
			return c
		}
	}
	return cmp.Or(strings.Compare(a.source, b.source), strings.Compare(a.ownerSessionID, b.ownerSessionID), strings.Compare(a.sessionID, b.sessionID), strings.Compare(a.stableID, b.stableID), cmp.Compare(a.msgIndex, b.msgIndex))
}

type historyActionToolSummary struct {
	Tool            string `json:"tool"`
	Calls           int    `json:"calls"`
	Errors          int    `json:"errors"`
	TotalDurationMs int64  `json:"total_duration_ms"`
	MaxDurationMs   int64  `json:"max_duration_ms"`
}

type historyActionSummary struct {
	Total           int                        `json:"total"`
	Errors          int                        `json:"errors"`
	WithExitCode    int                        `json:"with_exit_code"`
	NonZeroExit     int                        `json:"non_zero_exit"`
	TotalDurationMs int64                      `json:"total_duration_ms"`
	UnknownDuration int                        `json:"unknown_duration"`
	ByTool          []historyActionToolSummary `json:"by_tool"`
}

func historySummarizeActions(actions []historyAction) historyActionSummary {
	summary := historyActionSummary{Total: len(actions), ByTool: []historyActionToolSummary{}}
	tools := map[string]*historyActionToolSummary{}
	for _, a := range actions {
		stat := tools[a.tool]
		if stat == nil {
			stat = &historyActionToolSummary{Tool: a.tool}
			tools[a.tool] = stat
		}
		stat.Calls++
		if a.isError != nil && *a.isError {
			summary.Errors++
			stat.Errors++
		}
		if a.exitCode != nil {
			summary.WithExitCode++
			if *a.exitCode != 0 {
				summary.NonZeroExit++
			}
		}
		if a.durationMs == nil {
			summary.UnknownDuration++
		} else {
			summary.TotalDurationMs += *a.durationMs
			stat.TotalDurationMs += *a.durationMs
			stat.MaxDurationMs = max(stat.MaxDurationMs, *a.durationMs)
		}
	}
	for _, stat := range tools {
		summary.ByTool = append(summary.ByTool, *stat)
	}
	slices.SortFunc(summary.ByTool, func(a, b historyActionToolSummary) int {
		return cmp.Or(cmp.Compare(b.Calls, a.Calls), strings.Compare(a.Tool, b.Tool))
	})
	return summary
}

// historyQueryActions keeps source selection separate from action-level filtering.
func historyQueryActions(ctx context.Context, conn store.Queryer, deps *HistoryDeps, visibility *queryVisibility, caller *string, q *core.HistoryQueryQueryActions) (any, error) {
	if q.ActionID != nil {
		return historyActionDetail(ctx, conn, deps, visibility, q)
	}
	files, err := searchHistoryFiles(conn)
	if err != nil {
		return nil, err
	}
	inputs := []string{}
	if q.SessionIDs != nil {
		inputs = append(inputs, (*q.SessionIDs)...)
	}
	if q.SessionID != nil {
		inputs = append(inputs, *q.SessionID)
	}
	global := len(inputs) == 0
	selected := map[string]bool{}
	unresolved := []any{}
	seenInputs := map[string]bool{}
	for _, input := range inputs {
		if seenInputs[input] {
			continue
		}
		seenInputs[input] = true
		target, ok := historySubstituteSelf(input, caller)
		if !ok {
			unresolved = append(unresolved, jsonvalue.Object{{Key: "input", Value: input}, {Key: "status", Value: "not_found"}})
			continue
		}
		lookup, err := historyResolveLookup(conn, target, visibility)
		if err != nil {
			return nil, err
		}
		switch found := lookup.(type) {
		case sessionLookupResolved:
			selected[found.row.SessionID] = true
		case sessionLookupChildNotIndexed:
			entry := jsonvalue.Object{{Key: "input", Value: input}, {Key: "status", Value: "child_not_indexed"}, {Key: "child_session_id", Value: found.childSessionID}, {Key: "parent_session_id", Value: found.parentSessionID}}
			if found.reportDir != nil {
				entry.Set("report_dir", *found.reportDir)
			}
			unresolved = append(unresolved, entry)
		case sessionLookupUnindexedLive:
			unresolved = append(unresolved, jsonvalue.Object{{Key: "input", Value: input}, {Key: "status", Value: "unindexed_live"}, {Key: "session_id", Value: found.sessionID}})
		case sessionLookupAmbiguous:
			candidates := make([]any, 0, len(found.candidates))
			for _, c := range found.candidates {
				candidates = append(candidates, jsonvalue.Object{{Key: "session_id", Value: c.sessionID}, {Key: "title", Value: c.title}, {Key: "started", Value: searchHistoryOptionalString(c.started)}, {Key: "ended", Value: searchHistoryOptionalString(c.ended)}})
			}
			unresolved = append(unresolved, jsonvalue.Object{{Key: "input", Value: input}, {Key: "status", Value: "ambiguous"}, {Key: "candidates", Value: candidates}})
		case sessionLookupNotFound:
			unresolved = append(unresolved, jsonvalue.Object{{Key: "input", Value: input}, {Key: "status", Value: "not_found"}})
		}
	}
	var matcher func(string, string) bool
	if q.Project != nil {
		matcher = func(_ string, p string) bool { return searchHistoryProjectMatch(p, *q.Project) }
		if deps != nil && deps.ProjectMatcher != nil {
			matcher, err = deps.ProjectMatcher(*q.Project)
			if err != nil {
				return nil, err
			}
		}
	}
	scope := []string{}
	for id, f := range files {
		if visibility.isChildLenient(&f.row) || (!global && !selected[id]) || (global && caller != nil && id == *caller) || (matcher != nil && !matcher(id, f.row.Project)) {
			continue
		}
		scope = append(scope, id)
	}
	slices.Sort(scope)
	var since, until *time.Time
	if q.Since != nil {
		t, e := core.ParseHistoryTimeBound(*q.Since, false)
		if e != nil {
			return nil, e
		}
		since = &t
	}
	if q.Until != nil {
		t, e := core.ParseHistoryTimeBound(*q.Until, true)
		if e != nil {
			return nil, e
		}
		until = &t
	}
	available, err := brokksessionwiki.HasMjToolActions(conn)
	if err != nil {
		return nil, err
	}
	coverage := "unavailable"
	actions := []historyAction{}
	if available {
		coverage = "complete"
		for _, id := range scope {
			var valid bool
			err = conn.QueryRow(`SELECT EXISTS(SELECT 1 FROM files f JOIN mj_tool_actions_sessions w ON w.session_id=f.session_id WHERE f.session_id=?1 AND `+brokksessionwiki.MjToolActionsValidConditionSQL("f", "w")+`)`, id).Scan(&valid)
			if err != nil {
				return nil, err
			}
			if !valid {
				coverage = "partial"
				continue
			}
			rows, e := conn.Query(`SELECT a.msg_index,a.stable_id,a.tool_name,a.tool_kind,a.preview,a.is_error,a.exit_code,a.signal,a.started_at_ms,a.duration_ms,a.output_lines,a.error_snippet FROM mj_tool_actions a JOIN files f ON f.session_id=a.session_id JOIN mj_tool_actions_sessions w ON w.session_id=f.session_id WHERE a.session_id=?1 AND `+brokksessionwiki.MjToolActionsValidConditionSQL("f", "w")+` ORDER BY a.msg_index`, id)
			if e != nil {
				return nil, e
			}
			for rows.Next() {
				a := historyAction{source: "wiki", sessionID: id, ownerSessionID: id, hasMsgIndex: true, sessionTitle: files[id].row.Title, project: files[id].row.Project}
				var isError, exit, start, duration, lines sql.NullInt64
				var signal, snippet sql.NullString
				if e = rows.Scan(&a.msgIndex, &a.stableID, &a.tool, &a.toolKind, &a.preview, &isError, &exit, &signal, &start, &duration, &lines, &snippet); e != nil {
					rows.Close()
					return nil, e
				}
				if isError.Valid {
					v := isError.Int64 != 0
					a.isError = &v
				}
				if exit.Valid {
					a.exitCode = &exit.Int64
				}
				if signal.Valid {
					a.signal = &signal.String
				}
				if start.Valid {
					a.startedAtMs = &start.Int64
				}
				if duration.Valid {
					a.durationMs = &duration.Int64
				}
				if lines.Valid {
					v := int(lines.Int64)
					a.outputLines = &v
				}
				if snippet.Valid {
					a.errorSnippet = &snippet.String
				}
				f := files[id].row
				owned := f.Tool == mjolnirTool && ownsMjolnirSession(f.Path)
				a.detailHint = "unknown"
				if f.Archived {
					a.detailHint = "archived"
				} else if owned {
					a.detailHint = "likely"
				}
				actionID := historyActionID{Kind: "w", Session: id, Index: &a.msgIndex, Hash: historyActionHash(a.tool, a.preview)}
				if owned && a.stableID != "" {
					actionID = historyActionID{Kind: "m", Session: id, ID: a.stableID}
				}
				a.actionID, e = encodeHistoryActionID(actionID)
				if e != nil {
					rows.Close()
					return nil, e
				}
				actions = append(actions, a)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return nil, e
			}
		}
	}
	omitted := []any{}
	if q.IncludeSubagents {
		actions, omitted, err = historyActionsSubagents(ctx, actions, scope, files)
		if err != nil {
			return nil, err
		}
	}
	matched := make([]historyAction, 0, len(actions))
	for _, a := range actions {
		if historyActionMatches(a, q, since, until) {
			matched = append(matched, a)
		}
	}
	slices.SortFunc(matched, historyActionCompare)
	summary := historySummarizeActions(matched)
	fingerprint, err := historyActionsFingerprint(q, caller, scope)
	if err != nil {
		return nil, err
	}
	start := 0
	if q.Cursor != nil {
		var c historyActionsCursor
		raw, e := base64.RawURLEncoding.DecodeString(*q.Cursor)
		if e != nil || json.Unmarshal(raw, &c) != nil || c.Version != 1 || c.Fingerprint != fingerprint || c.Checksum != historyActionsCursorChecksum(c) {
			return nil, errors.New("invalid or mismatched actions cursor")
		}
		start = -1
		for i, a := range matched {
			if historyActionKeyEqual(c.Key, historyActionKeyOf(a)) {
				start = i + 1
				break
			}
		}
		if start < 0 {
			return nil, errors.New("invalid or stale actions cursor")
		}
	}
	result := jsonvalue.Object{{Key: "total_matched", Value: len(matched)}, {Key: "actions_coverage", Value: coverage}, {Key: "summary", Value: summary}}
	if len(omitted) > 0 {
		result.Set("omitted_purged_children", omitted)
	}
	if len(unresolved) > 0 {
		result.Set("unresolved_sessions", unresolved)
	}
	if !q.SummaryOnly {
		end := min(len(matched), start+historyLimit(historyInt(q.Limit)))
		for {
			page := make([]any, 0, end-start)
			for _, a := range matched[start:end] {
				page = append(page, historyActionValue(a))
			}
			result.Set("actions", page)
			result.Delete("next_cursor")
			if end < len(matched) && end > start {
				c := historyActionsCursor{Version: 1, Fingerprint: fingerprint, Key: historyActionKeyOf(matched[end-1])}
				c.Checksum = historyActionsCursorChecksum(c)
				b, e := json.Marshal(c)
				if e != nil {
					return nil, e
				}
				result.Set("next_cursor", base64.RawURLEncoding.EncodeToString(b))
			}
			encoded, e := jsonvalue.Marshal(result)
			if e != nil {
				return nil, e
			}
			if len(encoded) < core.MaxResponseBytes-4096 {
				break
			}
			if end == start {
				return nil, errors.New("history response exceeds its byte budget; narrow the query")
			}
			end--
			if end == start && start < len(matched) {
				return nil, errors.New("action exceeds response byte budget")
			}
		}
	}
	encoded, err := jsonvalue.Marshal(result)
	if err != nil {
		return nil, err
	}
	if len(encoded) >= core.MaxResponseBytes-4096 {
		return nil, errors.New("history response exceeds its byte budget; narrow the query")
	}
	return result, nil
}

type historyActionKey struct {
	Start   *int64 `json:"t"`
	Source  string `json:"s"`
	Owner   string `json:"o"`
	Session string `json:"i"`
	Stable  string `json:"d"`
	Index   int    `json:"n"`
}
type historyActionsCursor struct {
	Version     int              `json:"v"`
	Fingerprint string           `json:"f"`
	Key         historyActionKey `json:"k"`
	Checksum    string           `json:"h"`
}

func historyActionsCursorChecksum(c historyActionsCursor) string {
	c.Checksum = ""
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Pointer equality is not value equality; serialize the optional start in a comparable key.
func historyActionKeyOf(a historyAction) historyActionKey {
	return historyActionKey{Start: a.startedAtMs, Source: a.source, Owner: a.ownerSessionID, Session: a.sessionID, Stable: a.stableID, Index: a.msgIndex}
}
func historyActionsFingerprint(q *core.HistoryQueryQueryActions, caller *string, scope []string) (string, error) {
	copyQ := *q
	copyQ.Cursor = nil
	copyQ.Limit = 0
	b, e := json.Marshal(struct {
		Query  core.HistoryQueryQueryActions `json:"q"`
		Caller *string                       `json:"caller"`
		Scope  []string                      `json:"scope"`
	}{copyQ, caller, scope})
	if e != nil {
		return "", e
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}
func historyActionValue(a historyAction) jsonvalue.Object {
	a.preview = core.RedactSecrets(a.preview)
	if a.errorSnippet != nil {
		s := core.RedactSecrets(*a.errorSnippet)
		a.errorSnippet = &s
	}
	if _, _, protected := isProtectedAction(a.tool, nil); protected {
		a.tool = historyProtectedToolName(a.tool)
		a.preview = ""
		a.errorSnippet = nil
	}
	v := jsonvalue.Object{{Key: "source", Value: a.source}, {Key: "session_id", Value: a.sessionID}, {Key: "owner_session_id", Value: a.ownerSessionID}, {Key: "action_id", Value: a.actionID}, {Key: "tool", Value: a.tool}, {Key: "tool_kind", Value: a.toolKind}, {Key: "preview", Value: a.preview}, {Key: "detail_hint", Value: a.detailHint}}
	if a.hasMsgIndex {
		v.Set("i", a.msgIndex)
	}
	if a.stableID != "" {
		v.Set("stable_id", a.stableID)
	}
	if a.nativeChildID != "" {
		v.Set("native_child_id", a.nativeChildID)
	}
	if a.sessionTitle != "" {
		v.Set("session_title", brokksessionwiki.Redact(a.sessionTitle))
	}
	if a.project != "" {
		v.Set("project", brokksessionwiki.Redact(a.project))
	}
	if a.isError != nil {
		v.Set("is_error", *a.isError)
	}
	if a.exitCode != nil {
		v.Set("exit_code", *a.exitCode)
	}
	if a.signal != nil {
		v.Set("signal", *a.signal)
	}
	if a.startedAtMs != nil {
		v.Set("started_at_ms", *a.startedAtMs)
	}
	if a.durationMs != nil {
		v.Set("duration_ms", *a.durationMs)
	}
	if a.outputLines != nil {
		v.Set("output_lines", *a.outputLines)
	}
	if a.errorSnippet != nil {
		v.Set("error_snippet", *a.errorSnippet)
	}
	return v
}

func historyActionsSubagents(ctx context.Context, actions []historyAction, scope []string, files map[string]*searchHistoryFileMeta) ([]historyAction, []any, error) {
	omitted := []any{}
	seenOmitted := map[string]bool{}
	path := store.DatabasePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return actions, omitted, nil
	} else if err != nil {
		return nil, nil, err
	}
	db, err := store.OpenConnectionReadOnly(path)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	for _, root := range scope {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		meta := files[root].row
		if meta.Tool != mjolnirTool || !ownsMjolnirSession(meta.Path) {
			continue
		}
		rows, e := db.Query(`WITH RECURSIVE tree(member) AS (SELECT ?1 UNION SELECT a.child_session_id FROM tree JOIN subagent_accounting a ON a.parent_session_id=tree.member) SELECT tree.member, a.parent_session_id, a.task_name FROM tree LEFT JOIN subagent_accounting a ON a.child_session_id=tree.member ORDER BY tree.member`, root)
		if e != nil {
			return nil, nil, e
		}
		type childInfo struct {
			id           string
			parent, task sql.NullString
		}
		children := []childInfo{}
		for rows.Next() {
			var c childInfo
			if e = rows.Scan(&c.id, &c.parent, &c.task); e != nil {
				rows.Close()
				return nil, nil, e
			}
			children = append(children, c)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return nil, nil, e
		}
		owners := []string{root}
		for _, child := range children {
			if child.id == root {
				continue
			}
			var retained bool
			e = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?1) OR EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1)`, child.id).Scan(&retained)
			if e != nil {
				return nil, nil, e
			}
			if !retained {
				if !seenOmitted[child.id] {
					v := jsonvalue.Object{{Key: "session_id", Value: child.id}}
					if child.parent.Valid {
						v.Set("parent_session_id", child.parent.String)
					}
					if child.task.Valid && child.task.String != "" {
						v.Set("task_name", child.task.String)
					}
					omitted = append(omitted, v)
					seenOmitted[child.id] = true
				}
				continue
			}
			owners = append(owners, child.id)
			rows, e = db.Query(`SELECT stable_id,created_at_ms,body_json FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' ORDER BY position`, child.id)
			if e != nil {
				return nil, nil, e
			}
			for rows.Next() {
				var stable, bodyJSON string
				var created int64
				if e = rows.Scan(&stable, &created, &bodyJSON); e != nil {
					rows.Close()
					return nil, nil, e
				}
				body, err := core.DecodeTranscriptBody([]byte(bodyJSON))
				if err != nil {
					rows.Close()
					return nil, nil, err
				}
				tool, ok := body.(core.TranscriptBodyTool)
				if !ok {
					continue
				}
				a, err := historyActionFromTool("managed_subagent", root, child.id, "", stable, created, tool)
				if err != nil {
					rows.Close()
					return nil, nil, err
				}
				a.sessionTitle = meta.Title
				a.project = meta.Project
				actions = append(actions, a)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return nil, nil, e
			}
		}
		for _, owner := range owners {
			rows, e = db.Query(`SELECT child,stable_id,body FROM native_agent_transcript WHERE owner=?1 AND staging=0 ORDER BY child,position`, owner)
			if e != nil {
				return nil, nil, e
			}
			for rows.Next() {
				var child, stable, raw string
				if e = rows.Scan(&child, &stable, &raw); e != nil {
					rows.Close()
					return nil, nil, e
				}
				var item core.TranscriptItem
				if e = json.Unmarshal([]byte(raw), &item); e != nil {
					rows.Close()
					return nil, nil, e
				}
				tool, ok := item.Body.(core.TranscriptBodyTool)
				if !ok {
					continue
				}
				a, err := historyActionFromTool("native_subagent", owner, child, child, stable, item.CreatedAtMs, tool)
				if err != nil {
					rows.Close()
					return nil, nil, err
				}
				a.sessionTitle = meta.Title
				a.project = meta.Project
				actions = append(actions, a)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return nil, nil, e
			}
		}
	}
	return actions, omitted, nil
}

func historyActionFromTool(source, owner, session, child, stable string, created int64, body core.TranscriptBodyTool) (historyAction, error) {
	a := historyAction{source: source, ownerSessionID: owner, sessionID: session, nativeChildID: child, stableID: stable, startedAtMs: &created, detailHint: "likely"}
	call, err := body.Call.Decode()
	if err != nil {
		return a, fmt.Errorf("decode tool action: %w", err)
	}
	var raw map[string]any
	_ = json.Unmarshal(call.RawInput, &raw)
	server, _ := raw["server"].(string)
	tool, _ := raw["tool"].(string)
	switch {
	case core.IsProtectedMjolnirMCPToolName(call.Title):
		a.tool = historyProtectedToolName(call.Title)
	case call.Name != nil && core.IsProtectedMjolnirMCPToolName(*call.Name):
		a.tool = historyProtectedToolName(*call.Name)
	case core.IsProtectedMjolnirMCPServer(server):
		a.tool = server + "." + tool
	case call.Name != nil && *call.Name != "":
		a.tool = *call.Name
	case server != "" && tool != "":
		a.tool = server + "." + tool
	case call.Kind != nil:
		a.tool = string(*call.Kind)
	default:
		a.tool = "other"
	}
	if call.Kind != nil {
		a.toolKind = string(*call.Kind)
	}
	protected := core.IsProtectedMjolnirMCPToolName(a.tool) || core.IsProtectedMjolnirMCPServer(server)
	if body.Presentation != nil {
		p := body.Presentation
		a.durationMs = p.DurationMs
		a.exitCode = p.ExitCode
		a.signal = p.Signal
		a.isError = p.OutputIsError
		a.errorSnippet = p.ErrorSnippet
		if a.errorSnippet == nil {
			a.errorSnippet = p.FirstErrorLine
		}
		if !protected && p.CommandPreview != nil {
			a.preview = core.RedactSecrets(*p.CommandPreview)
		}
		if p.OutputLineCount != nil {
			n := int(*p.OutputLineCount)
			a.outputLines = &n
		}
	}
	if protected {
		a.errorSnippet = nil
	} else if a.errorSnippet != nil {
		s := core.RedactSecrets(*a.errorSnippet)
		a.errorSnippet = &s
	}
	if a.preview == "" {
		if p := transcript.ToolCommandPreview(&call); p != nil {
			a.preview = *p
		}
	}
	var outputValue any
	if len(call.RawOutput) != 0 {
		outputValue, _ = jsonvalue.Parse(call.RawOutput)
	}
	outcome := transcript.ToolOutcomeFromRawOutput(outputValue)
	for _, terminal := range body.TerminalOutputs {
		outcome.ObserveTerminal(terminal.ExitCode, terminal.Signal)
	}
	if a.exitCode == nil {
		a.exitCode = outcome.ExitCode
	}
	if a.signal == nil {
		a.signal = outcome.Signal
	}
	if a.isError == nil && (call.Status != nil || outcome.IsError()) {
		v := transcript.ToolOutputIsError(&call, body.TerminalOutputs)
		a.isError = &v
	}
	if a.outputLines == nil || (a.errorSnippet == nil && a.isError != nil && *a.isError) {
		output := transcript.ToolOutput(&call, body.TerminalOutputs)
		if output != "" {
			if a.outputLines == nil {
				n := len(strings.Split(strings.TrimSuffix(output, "\n"), "\n"))
				a.outputLines = &n
			}
			if !protected && a.errorSnippet == nil && a.isError != nil && *a.isError {
				s, ok := transcript.ToolErrorSnippet(output)
				if ok {
					s = core.RedactSecrets(s)
					a.errorSnippet = &s
				}
			}
		}
	}
	id := historyActionID{Kind: "m", Session: session, ID: stable}
	if source == "native_subagent" {
		id = historyActionID{Kind: "n", Owner: owner, Child: child, ID: stable}
	}
	a.actionID, err = encodeHistoryActionID(id)
	return a, err
}

func historyActionKeyEqual(a, b historyActionKey) bool {
	if (a.Start == nil) != (b.Start == nil) {
		return false
	}
	if a.Start != nil && *a.Start != *b.Start {
		return false
	}
	a.Start = nil
	b.Start = nil
	return a == b
}

// Only the qualified name, never descriptive title text, leaves a protected call.
func historyProtectedToolName(name string) string {
	if tool, _, ok := core.ParseMjolnirMCPToolTitle(name); ok && core.IsProtectedMjolnirMCPServer(tool.Server) {
		return tool.Server + "." + tool.Tool
	}
	for _, server := range []string{"mj-agents", "mj-review", "mj-memory", "mj-util"} {
		if strings.Contains(name, server) || strings.Contains(name, strings.ReplaceAll(server, "-", "_")) {
			return server + ".unknown"
		}
	}
	return "mj-util.unknown"
}

var errHistoryActionNotFound = errors.New("action not found or not authorized")

// historyActionOwner rechecks the visible root on every drill-down. Accounting
// supplies ancestry; an action ID never establishes ownership by itself.
func historyActionOwner(conn store.Queryer, db store.Queryer, visibility *queryVisibility, id string) (*brokksessionwiki.SessionRow, error) {
	files, err := searchHistoryFiles(conn)
	if err != nil {
		return nil, err
	}
	owned := func(session string) *brokksessionwiki.SessionRow {
		f := files[session]
		if f == nil || f.row.Tool != mjolnirTool || !ownsMjolnirSession(f.row.Path) || visibility.isChildLenient(&f.row) {
			return nil
		}
		return &f.row
	}
	if root := owned(id); root != nil {
		return root, nil
	}
	if db == nil {
		return nil, errHistoryActionNotFound
	}
	rows, err := db.Query(`WITH RECURSIVE ancestors(member) AS (SELECT ?1 UNION SELECT a.parent_session_id FROM ancestors JOIN subagent_accounting a ON a.child_session_id=ancestors.member) SELECT member FROM ancestors WHERE member<>?1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var candidate string
		if err = rows.Scan(&candidate); err != nil {
			return nil, err
		}
		if root := owned(candidate); root != nil {
			return root, nil
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return nil, errHistoryActionNotFound
}

func historyActionOpenStore() (*store.Connection, error) {
	path := store.DatabasePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return store.OpenConnectionReadOnly(path)
}

func historyActionIndexed(conn store.Queryer, row *brokksessionwiki.SessionRow, id historyActionID) (*historyAction, error) {
	available, err := brokksessionwiki.HasMjToolActions(conn)
	if err != nil || !available {
		return nil, err
	}
	predicate := "a.stable_id=?2"
	var value any = id.ID
	if id.Kind == "w" {
		predicate = "a.msg_index=?2"
		value = *id.Index
	}
	rows, err := conn.Query(`SELECT a.msg_index,a.stable_id,a.tool_name,a.tool_kind,a.preview,a.is_error,a.exit_code,a.signal,a.started_at_ms,a.duration_ms,a.output_lines,a.error_snippet FROM mj_tool_actions a JOIN files f ON f.session_id=a.session_id JOIN mj_tool_actions_sessions w ON w.session_id=f.session_id WHERE a.session_id=?1 AND `+predicate+` AND `+brokksessionwiki.MjToolActionsValidConditionSQL("f", "w")+` ORDER BY a.msg_index LIMIT 1`, row.SessionID, value)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	a := historyAction{source: "wiki", ownerSessionID: row.SessionID, sessionID: row.SessionID, hasMsgIndex: true, sessionTitle: row.Title, project: row.Project, detailHint: "unknown"}
	var isError, exit, start, duration, lines sql.NullInt64
	var signal, snippet sql.NullString
	if err = rows.Scan(&a.msgIndex, &a.stableID, &a.tool, &a.toolKind, &a.preview, &isError, &exit, &signal, &start, &duration, &lines, &snippet); err != nil {
		return nil, err
	}
	if isError.Valid {
		b := isError.Int64 != 0
		a.isError = &b
	}
	if exit.Valid {
		a.exitCode = &exit.Int64
	}
	if signal.Valid {
		a.signal = &signal.String
	}
	if start.Valid {
		a.startedAtMs = &start.Int64
	}
	if duration.Valid {
		a.durationMs = &duration.Int64
	}
	if lines.Valid {
		n := int(lines.Int64)
		a.outputLines = &n
	}
	if snippet.Valid {
		a.errorSnippet = &snippet.String
	}
	if row.Archived {
		a.detailHint = "archived"
	} else if row.Tool == mjolnirTool && ownsMjolnirSession(row.Path) {
		a.detailHint = "likely"
	}
	return &a, nil
}

func historyActionDetail(ctx context.Context, conn store.Queryer, deps *HistoryDeps, visibility *queryVisibility, q *core.HistoryQueryQueryActions) (any, error) {
	id, err := decodeHistoryActionID(*q.ActionID)
	if err != nil {
		return nil, err
	}
	var a *historyAction
	var db *store.Connection
	if id.Kind == "w" {
		files, e := searchHistoryFiles(conn)
		if e != nil {
			return nil, e
		}
		f := files[id.Session]
		if f == nil || visibility.isChildLenient(&f.row) {
			return nil, errHistoryActionNotFound
		}
		a, e = historyActionIndexed(conn, &f.row, id)
		if e != nil {
			return nil, e
		}
		if a == nil {
			return nil, errHistoryActionNotFound
		}
		if historyActionHash(a.tool, a.preview) != id.Hash {
			return nil, errors.New("action_id no longer matches the indexed action")
		}
	} else {
		db, err = historyActionOpenStore()
		if err != nil {
			return nil, err
		}
		if db != nil {
			defer db.Close()
		}
		session := id.Session
		if id.Kind == "n" {
			session = id.Owner
		}
		var dbQuery store.Queryer
		if db != nil {
			dbQuery = db
		}
		root, e := historyActionOwner(conn, dbQuery, visibility, session)
		if e != nil {
			return nil, e
		}
		if id.Kind == "m" && session == root.SessionID {
			a, e = historyActionIndexed(conn, root, id)
			if e != nil {
				return nil, e
			}
		}
		if a == nil {
			if db == nil {
				return nil, errHistoryActionNotFound
			}
			if id.Kind == "m" {
				var raw string
				var created int64
				e = db.QueryRow(`SELECT created_at_ms,body_json FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2 AND item_kind='tool'`, session, id.ID).Scan(&created, &raw)
				if errors.Is(e, sql.ErrNoRows) {
					return nil, errHistoryActionNotFound
				}
				if e != nil {
					return nil, e
				}
				body, e := core.DecodeTranscriptBody([]byte(raw))
				if e != nil {
					return nil, e
				}
				tool, ok := body.(core.TranscriptBodyTool)
				if !ok {
					return nil, errHistoryActionNotFound
				}
				source := "managed_subagent"
				if session == root.SessionID {
					source = "wiki"
				}
				projected, e := historyActionFromTool(source, root.SessionID, session, "", id.ID, created, tool)
				if e != nil {
					return nil, e
				}
				a = &projected
			} else {
				var raw string
				e = db.QueryRow(`SELECT body FROM native_agent_transcript WHERE owner=?1 AND child=?2 AND staging=0 AND stable_id=?3`, id.Owner, id.Child, id.ID).Scan(&raw)
				if errors.Is(e, sql.ErrNoRows) {
					return nil, errHistoryActionNotFound
				}
				if e != nil {
					return nil, e
				}
				var item core.TranscriptItem
				if e = json.Unmarshal([]byte(raw), &item); e != nil {
					return nil, e
				}
				tool, ok := item.Body.(core.TranscriptBodyTool)
				if !ok {
					return nil, errHistoryActionNotFound
				}
				projected, e := historyActionFromTool("native_subagent", id.Owner, id.Child, id.Child, id.ID, item.CreatedAtMs, tool)
				if e != nil {
					return nil, e
				}
				a = &projected
			}
			a.sessionTitle = root.Title
			a.project = root.Project
		}
	}
	a.actionID = *q.ActionID
	result := historyActionValue(*a)
	_, _, protected := isProtectedAction(a.tool, nil)
	if protected {
		result.Set("tool", historyProtectedToolName(a.tool))
		result.Set("preview", "")
		result.Delete("error_snippet")
	}
	if q.IncludeInput || q.IncludeOutput {
		if id.Kind == "w" {
			if protected {
				result.Set("detail_withheld_reason", "protected_mjolnir_mcp")
			} else {
				result.Set("detail_unavailable_reason", "archived_or_external_session")
			}
		} else if protected && !q.IncludeInput {
			result.Set("detail_withheld_reason", "protected_mjolnir_mcp")
		} else {
			var detail core.ToolCallDetailResult
			if id.Kind == "n" {
				detail, err = store.LoadNativeAgentToolCallDetail(id.Owner, id.Child, id.ID)
			} else if deps != nil && deps.ToolDetailLoader != nil {
				detail, err = deps.ToolDetailLoader(ctx, id.Session, id.ID)
			} else {
				detail, err = store.LoadToolCallDetail(id.Session, id.ID)
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				if protected {
					result.Set("detail_withheld_reason", "protected_mjolnir_mcp")
				} else {
					result.Set("detail_unavailable_reason", "detail_unavailable")
				}
			} else {
				switch d := detail.(type) {
				case nil:
					if protected {
						result.Set("detail_withheld_reason", "protected_mjolnir_mcp")
					} else {
						result.Set("detail_unavailable_reason", "not_found")
					}
				case core.ToolCallDetailResultUnavailable:
					if protected {
						result.Set("detail_withheld_reason", "protected_mjolnir_mcp")
					} else {
						result.Set("detail_unavailable_reason", "detail_unavailable")
					}
				case core.ToolCallDetailResultFull:
					tool, ok := d.Body.(core.TranscriptBodyTool)
					if !ok {
						return nil, errHistoryActionNotFound
					}
					call, e := tool.Call.Decode()
					if e != nil {
						return nil, errors.New("invalid stored tool detail")
					}
					mjTool, known, isProtected := isProtectedAction(a.tool, &call)
					var input any
					if len(call.RawInput) > 0 {
						input, e = jsonvalue.Parse(call.RawInput)
						if e != nil {
							return nil, errors.New("invalid stored tool input")
						}
					}
					if isProtected {
						result.Set("preview", "")
						result.Delete("error_snippet")
						if known {
							result.Set("tool", mjTool.Server+"."+mjTool.Tool)
						}
						if preview := transcript.ToolCommandPreview(&call); preview != nil {
							result.Set("preview", *preview)
						}
						result.Set("detail_withheld_reason", "protected_mjolnir_mcp")
						if q.IncludeInput && known && input != nil {
							result.Set("input_summary", core.RedactJSONValue(core.MjolnirSummaryArgs(mjTool, input)))
						}
					} else {
						source := "detail"
						if id.Kind == "n" {
							source = "native_store"
						}
						result.Set("detail_source", source)
						if q.IncludeInput && input != nil {
							result.Set("input", core.RedactJSONValue(input))
						}
						if q.IncludeOutput {
							output := core.RedactSecrets(transcript.ToolOutput(&call, tool.TerminalOutputs))
							limit := uint64(8192)
							if q.OutputLimit != nil {
								limit = min(*q.OutputLimit, 262144)
							}
							n := min(len(output), int(limit))
							for n > 0 && !utf8.ValidString(output[:n]) {
								n--
							}
							result.Set("output", output[:n])
							result.Set("output_total_bytes", len(output))
							result.Set("output_truncated", n < len(output))
						}
					}
				default:
					return nil, errors.New("invalid tool detail result")
				}
			}
		}
	}
	if err := historyActionDetailBudget(&result); err != nil {
		return nil, err
	}
	return result, nil
}

// isProtectedAction checks all names independently, including Codex wrappers.
func isProtectedAction(toolName string, call *acp.ToolCall) (core.MjolnirMCPTool, bool, bool) {
	var found core.MjolnirMCPTool
	known, protected := false, false
	check := func(name string) {
		if core.IsProtectedMjolnirMCPServer(name) {
			protected = true
			return
		}
		if !core.IsProtectedMjolnirMCPToolName(name) {
			return
		}
		protected = true
		if tool, _, ok := core.ParseMjolnirMCPToolTitle(name); ok && core.IsProtectedMjolnirMCPServer(tool.Server) {
			found = tool
			known = true
		}
	}
	check(toolName)
	if call != nil {
		check(call.Title)
		if call.Name != nil {
			check(*call.Name)
		}
		var raw map[string]json.RawMessage
		if json.Unmarshal(call.RawInput, &raw) == nil {
			var server, name string
			_ = json.Unmarshal(raw["server"], &server)
			_ = json.Unmarshal(raw["tool"], &name)
			if core.IsProtectedMjolnirMCPServer(server) {
				protected = true
				server = strings.ReplaceAll(strings.TrimPrefix(server, "mcp__"), "_", "-")
				if parsed, ok := core.ParseMjolnirMCPTool(server + "." + name); ok {
					found = parsed
					known = true
				}
			}
		}
	}
	return found, known, protected
}

// historyActionDetailBudget accounts for escaped JSON, not just payload bytes.
func historyActionDetailBudget(result *jsonvalue.Object) error {
	fits := func() (bool, error) {
		encoded, err := jsonvalue.Marshal(*result)
		return len(encoded) < core.MaxResponseBytes-4096, err
	}
	ok, err := fits()
	if err != nil || ok {
		return err
	}
	if raw, exists := result.Get("output"); exists {
		output, _ := raw.(string)
		lo, hi := 0, len(output)
		result.Set("output_truncated", true)
		for lo < hi {
			mid := (lo + hi + 1) / 2
			for mid > lo && mid < len(output) && !utf8.RuneStart(output[mid]) {
				mid--
			}
			if mid == lo {
				break
			}
			result.Set("output", output[:mid])
			good, e := fits()
			if e != nil {
				return e
			}
			if good {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		for lo > 0 && !utf8.ValidString(output[:lo]) {
			lo--
		}
		result.Set("output", output[:lo])
	}
	ok, err = fits()
	if err != nil || ok {
		return err
	}
	if _, exists := result.Get("input"); exists {
		result.Delete("input")
		result.Set("input_omitted_reason", "exceeds_response_budget")
	}
	ok, err = fits()
	if err != nil || ok {
		return err
	}
	// Metadata can itself come from untrusted external indexes.
	for _, key := range []string{"input_summary", "error_snippet", "project", "session_title", "preview", "tool_kind", "tool"} {
		if _, exists := result.Get(key); !exists {
			continue
		}
		result.Delete(key)
		result.Set("metadata_omitted_reason", "exceeds_response_budget")
		ok, err = fits()
		if err != nil || ok {
			return err
		}
	}
	return errors.New("history response exceeds its byte budget")
}
