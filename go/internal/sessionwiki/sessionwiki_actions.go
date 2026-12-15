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
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	acp "github.com/BrokkAi/acp-go/schema/unstable"
	"golang.org/x/text/cases"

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

// historyActionMatcher applies literal, Unicode case-folded filters.
func historyActionMatcher(q *core.HistoryQueryQueryActions, since, until *time.Time) func(historyAction) bool {
	fold := cases.Fold()
	var tool, command, search string
	if q.Tool != nil {
		tool = fold.String(*q.Tool)
	}
	if q.Command != nil {
		command = fold.String(*q.Command)
	}
	if q.Search != nil {
		search = fold.String(*q.Search)
	}
	return func(a historyAction) bool {
		var foldedTool string
		if q.Tool != nil || q.Search != nil {
			foldedTool = fold.String(a.tool)
		}
		if q.Tool != nil && foldedTool != tool && fold.String(a.toolKind) != tool {
			return false
		}
		var preview string
		if q.Command != nil || q.Search != nil {
			preview = fold.String(a.preview)
		}
		if q.Command != nil && !strings.Contains(preview, command) {
			return false
		}
		if q.Search != nil {
			snippet := ""
			if a.errorSnippet != nil {
				snippet = fold.String(*a.errorSnippet)
			}
			if !strings.Contains(foldedTool, search) && !strings.Contains(preview, search) && !strings.Contains(snippet, search) {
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
}

// historyActionCompare gives the stable order used by both paging and cursors.
func historyActionCompare(a, b historyAction) int {
	return historyActionKeyCompare(historyActionKeyOf(a), historyActionKeyOf(b))
}

func historyActionKeyCompare(a, b historyActionKey) int {
	switch {
	case a.Start == nil && b.Start != nil:
		return 1
	case a.Start != nil && b.Start == nil:
		return -1
	case a.Start != nil && b.Start != nil:
		if c := cmp.Compare(*b.Start, *a.Start); c != 0 {
			return c
		}
	}
	return cmp.Or(strings.Compare(a.Source, b.Source), strings.Compare(a.Owner, b.Owner), strings.Compare(a.Session, b.Session), strings.Compare(a.Stable, b.Stable), cmp.Compare(a.Index, b.Index))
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

type historyActionCollection struct {
	actions          []historyAction
	omitted          []any
	consulted        bool
	incomplete       bool
	hasRefreshStatus bool
}

func (c *historyActionCollection) coverage() string {
	if !c.incomplete {
		return "complete"
	}
	if c.consulted {
		return "partial"
	}
	return "unavailable"
}

func (c *historyActionCollection) gap(ctx context.Context, err error) error {
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	if historyWasInterrupted(err) {
		return err
	}
	c.incomplete = true
	return nil
}

// collectRows keeps usable rows and reports one gap per source, including
// query and iteration failures. A successful empty scan is consulted.
func (c *historyActionCollection) collectRows(ctx context.Context, conn store.Queryer, sessionID, query string, decode func(*sql.Rows) (*historyAction, bool, error)) error {
	rows, err := conn.Query(query, sessionID)
	if err != nil {
		if fatal := c.gap(ctx, err); fatal != nil {
			return fatal
		}
		slog.Warn("could not read action source, omitting unavailable actions", "session_id", sessionID)
		return nil
	}
	defer rows.Close()
	failed := false
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		action, read, err := decode(rows)
		if err != nil {
			if fatal := c.gap(ctx, err); fatal != nil {
				return fatal
			}
			failed = true
			continue
		}
		if read {
			c.consulted = true
		}
		if action != nil {
			c.actions = append(c.actions, *action)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		if fatal := c.gap(ctx, err); fatal != nil {
			return fatal
		}
		failed = true
	}
	if failed {
		slog.Warn("could not read some action records, omitting unavailable actions", "session_id", sessionID)
	} else {
		c.consulted = true
	}
	return nil
}

// actionIndexCapabilities are checked once per query, including legacy indexes.
func actionIndexCapabilities(conn store.Queryer) (bool, bool, error) {
	available, err := brokksessionwiki.HasMjToolActions(conn)
	if err != nil || !available {
		return available, false, err
	}
	hasRefreshStatus, err := brokksessionwiki.HasMjToolActionRefreshStatus(conn)
	return available, hasRefreshStatus, err
}

func (c *historyActionCollection) collectIndexed(ctx context.Context, conn store.Queryer, row *brokksessionwiki.SessionRow, indices map[int]bool) error {
	refresh := "0"
	if c.hasRefreshStatus {
		refresh = "w.refresh_failed"
	}
	var failed bool
	err := conn.QueryRow(`SELECT `+refresh+` FROM files f JOIN mj_tool_actions_sessions w ON w.session_id=f.session_id WHERE f.session_id=?1 AND f.path=?2 AND `+brokksessionwiki.MjToolActionsValidConditionSQL("f", "w")+` LIMIT 1`, row.SessionID, row.Path).Scan(&failed)
	if errors.Is(err, sql.ErrNoRows) {
		c.incomplete = true
		return nil
	}
	if err != nil {
		return c.gap(ctx, err)
	}
	if failed {
		c.incomplete = true
	}
	return c.collectRows(ctx, conn, row.SessionID, `SELECT `+historyIndexedActionColumns+` FROM mj_tool_actions a WHERE a.session_id=?1 ORDER BY a.msg_index`, func(rows *sql.Rows) (*historyAction, bool, error) {
		a, err := scanHistoryIndexedAction(rows, row)
		if indices != nil && a.msgIndex >= 0 && !indices[a.msgIndex] {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		id := historyActionID{Kind: "w", Session: row.SessionID, Index: &a.msgIndex, Hash: historyActionHash(a.tool, a.preview)}
		if row.Tool == mjolnirTool && ownsMjolnirSession(row.Path) && a.stableID != "" {
			id = historyActionID{Kind: "m", Session: row.SessionID, ID: a.stableID}
		}
		a.actionID, err = encodeHistoryActionID(id)
		return &a, err == nil, err
	})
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
	var sessionIDs []string
	if q.SessionIDs != nil {
		sessionIDs = *q.SessionIDs
	}
	inputs := core.MergedSearchHistorySessionIDs(sessionIDs, q.SessionID)
	global := len(inputs) == 0
	selected := map[string]bool{}
	unresolved := []any{}
	for _, input := range inputs {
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
	filter, err := historyProjectFilter(ctx, deps, q.Project)
	if err != nil {
		return nil, err
	}
	scope := []string{}
	classificationGap := false
	for id, f := range files {
		if (!global && !selected[id]) || (global && caller != nil && id == *caller) {
			continue
		}
		class := visibility.classify(&f.row)
		if class == queryChild {
			continue
		}
		if filter != nil {
			matched, err := filter(id, f.row.Project, class == queryVisible)
			if err != nil {
				return nil, err
			}
			if !matched {
				continue
			}
		}
		if class == queryUnclassifiable {
			classificationGap = true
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
	available, hasRefreshStatus, err := actionIndexCapabilities(conn)
	if err != nil {
		return nil, err
	}
	collection := historyActionCollection{incomplete: len(unresolved) > 0 || (!available && len(scope) > 0) || classificationGap, hasRefreshStatus: hasRefreshStatus}
	if available {
		for _, id := range scope {
			if err := collection.collectIndexed(ctx, conn, &files[id].row, nil); err != nil {
				return nil, err
			}
		}
	}
	if q.IncludeSubagents {
		if err := historyActionsSubagents(ctx, &collection, scope, files); err != nil {
			return nil, err
		}
	}
	coverage := collection.coverage()
	matched := make([]historyAction, 0, len(collection.actions))
	match := historyActionMatcher(q, since, until)
	for _, a := range collection.actions {
		a = historyProjectAction(a)
		if match(a) {
			matched = append(matched, a)
		}
	}
	slices.SortFunc(matched, historyActionCompare)
	summary := historySummarizeActions(matched)
	var fingerprintScope []string
	if !global {
		fingerprintScope = scope
	}
	fingerprint, err := historyActionsFingerprint(q, caller, fingerprintScope)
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
		start = sort.Search(len(matched), func(i int) bool {
			return historyActionKeyCompare(historyActionKeyOf(matched[i]), c.Key) > 0
		})
	}
	result := jsonvalue.Object{{Key: "total_matched", Value: len(matched)}, {Key: "actions_coverage", Value: coverage}, {Key: "summary", Value: summary}}
	if len(collection.omitted) > 0 {
		result.Set("omitted_purged_children", collection.omitted)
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

// historyProjectAction exposes only safe fields to filtering and summaries.
func historyProjectAction(a historyAction) historyAction {
	if _, _, protected := isProtectedAction(a.tool, nil); protected {
		a.tool = historyProtectedToolName(a.tool)
		a.toolKind = ""
		a.preview = ""
		a.errorSnippet = nil
	} else {
		a.preview = core.RedactSecrets(a.preview)
		if a.errorSnippet != nil {
			snippet := core.RedactSecrets(*a.errorSnippet)
			a.errorSnippet = &snippet
		}
	}
	return a
}

func historyActionValue(a historyAction) jsonvalue.Object {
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

func historyActionsSubagents(ctx context.Context, collection *historyActionCollection, scope []string, files map[string]*searchHistoryFileMeta) error {
	seenOmitted := map[string]bool{}
	var owned []string
	for _, root := range scope {
		row := &files[root].row
		if row.Tool != mjolnirTool {
			continue
		}
		if !ownsMjolnirSession(row.Path) {
			collection.incomplete = true
			continue
		}
		owned = append(owned, root)
	}
	if len(owned) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	db, release, err := historyActionOpenQuery(ctx)
	if err != nil || db == nil {
		if fatal := collection.gap(ctx, err); fatal != nil {
			return fatal
		}
		if err != nil {
			slog.Warn("could not open descendant action store, omitting descendant actions", "error", err)
		}
		return nil
	}
	defer release()
	type childInfo struct {
		id           string
		parent, task sql.NullString
	}
	for _, root := range owned {
		if err := ctx.Err(); err != nil {
			return err
		}
		meta := files[root].row
		children, err := func() ([]childInfo, error) {
			rows, err := db.Query(`WITH RECURSIVE tree(member) AS (SELECT ?1 UNION SELECT a.child_session_id FROM tree JOIN subagent_accounting a ON a.parent_session_id=tree.member) SELECT tree.member, a.parent_session_id, a.task_name FROM tree LEFT JOIN subagent_accounting a ON a.child_session_id=tree.member ORDER BY tree.member`, root)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var children []childInfo
			for rows.Next() {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				var child childInfo
				if err := rows.Scan(&child.id, &child.parent, &child.task); err != nil {
					return nil, err
				}
				children = append(children, child)
			}
			return children, rows.Err()
		}()
		if err != nil {
			if fatal := collection.gap(ctx, err); fatal != nil {
				return fatal
			}
			slog.Warn("could not enumerate descendants, omitting descendant actions", "session_id", root)
		}
		owners := []string{root}
		for _, child := range children {
			if child.id == root {
				continue
			}
			var retained bool
			err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?1) OR EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1)`, child.id).Scan(&retained)
			if err != nil {
				if fatal := collection.gap(ctx, err); fatal != nil {
					return fatal
				}
				slog.Warn("could not inspect descendant, omitting its actions", "session_id", child.id)
				continue
			}
			if !retained {
				if !seenOmitted[child.id] {
					v := jsonvalue.Object{{Key: "session_id", Value: child.id}}
					if child.parent.Valid {
						v.Set("parent_session_id", child.parent.String)
					}
					if child.task.Valid && child.task.String != "" {
						v.Set("task_name", brokksessionwiki.Redact(child.task.String))
					}
					collection.omitted = append(collection.omitted, v)
					collection.incomplete = true
					seenOmitted[child.id] = true
				}
				continue
			}
			owners = append(owners, child.id)
			err = collection.collectRows(ctx, db, child.id, `SELECT stable_id,created_at_ms,body_json FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' ORDER BY position`, func(rows *sql.Rows) (*historyAction, bool, error) {
				var stable, bodyJSON string
				var created int64
				if err := rows.Scan(&stable, &created, &bodyJSON); err != nil {
					return nil, false, err
				}
				body, err := core.DecodeTranscriptBody([]byte(bodyJSON))
				if err != nil {
					return nil, false, err
				}
				tool, ok := body.(core.TranscriptBodyTool)
				if !ok {
					return nil, false, errors.New("non-tool body in tool transcript row")
				}
				a, err := historyActionFromTool("managed_subagent", root, child.id, "", stable, created, tool)
				a.sessionTitle, a.project = meta.Title, meta.Project
				return &a, err == nil, err
			})
			if err != nil {
				return err
			}
		}
		for _, owner := range owners {
			err := collection.collectRows(ctx, db, owner, `SELECT child,stable_id,body FROM native_agent_transcript WHERE owner=?1 AND staging=0 ORDER BY child,position`, func(rows *sql.Rows) (*historyAction, bool, error) {
				var child, stable, raw string
				if err := rows.Scan(&child, &stable, &raw); err != nil {
					return nil, false, err
				}
				var item core.TranscriptItem
				if err := json.Unmarshal([]byte(raw), &item); err != nil {
					return nil, false, err
				}
				tool, ok := item.Body.(core.TranscriptBodyTool)
				if !ok {
					return nil, true, nil
				}
				a, err := historyActionFromTool("native_subagent", owner, child, child, stable, item.CreatedAtMs, tool)
				a.sessionTitle, a.project = meta.Title, meta.Project
				return &a, err == nil, err
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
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
	protectedTool, protectedInput := core.ProtectedMjolnirMCPInput(raw)
	switch {
	case core.IsProtectedMjolnirMCPToolName(call.Title):
		a.tool = historyProtectedToolName(call.Title)
	case call.Name != nil && core.IsProtectedMjolnirMCPToolName(*call.Name):
		a.tool = historyProtectedToolName(*call.Name)
	case protectedInput:
		a.tool = protectedTool.Server + "." + protectedTool.Tool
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
	protected := core.IsProtectedMjolnirMCPToolName(a.tool) || protectedInput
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

func historyActionOpenQuery(ctx context.Context) (store.Queryer, func(), error) {
	path := store.DatabasePath()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	} else if err != nil {
		return nil, nil, err
	}
	db, err := store.OpenConnectionReadOnly(path)
	if err != nil {
		return nil, nil, err
	}
	budget := historyQueryBudget{ctx: ctx}
	query, release, err := budget.install(db)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return query, func() { release(); db.Close() }, nil
}

const historyIndexedActionColumns = `a.msg_index,a.stable_id,a.tool_name,a.tool_kind,a.preview,a.is_error,a.exit_code,a.signal,a.started_at_ms,a.duration_ms,a.output_lines,a.error_snippet`

// scanHistoryIndexedAction leaves tool and preview raw for action ID verification.
func scanHistoryIndexedAction(scanner interface{ Scan(...any) error }, row *brokksessionwiki.SessionRow) (historyAction, error) {
	a := historyAction{source: "wiki", sessionID: row.SessionID, ownerSessionID: row.SessionID, msgIndex: -1, hasMsgIndex: true, sessionTitle: row.Title, project: row.Project, detailHint: "unknown"}
	var isError, exit, start, duration, lines sql.NullInt64
	var signal, snippet sql.NullString
	if err := scanner.Scan(&a.msgIndex, &a.stableID, &a.tool, &a.toolKind, &a.preview, &isError, &exit, &signal, &start, &duration, &lines, &snippet); err != nil {
		return a, err
	}
	if a.msgIndex < 0 {
		return a, errors.New("negative action message index")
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
	if row.Archived {
		a.detailHint = "archived"
	} else if row.Tool == mjolnirTool && ownsMjolnirSession(row.Path) {
		a.detailHint = "likely"
	}
	return a, nil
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
	rows, err := conn.Query(`SELECT `+historyIndexedActionColumns+` FROM mj_tool_actions a JOIN files f ON f.session_id=a.session_id JOIN mj_tool_actions_sessions w ON w.session_id=f.session_id WHERE a.session_id=?1 AND f.path=?3 AND `+predicate+` AND `+brokksessionwiki.MjToolActionsValidConditionSQL("f", "w")+` ORDER BY a.msg_index LIMIT 1`, row.SessionID, value, row.Path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	a, err := scanHistoryIndexedAction(rows, row)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func historyLookupAction(ctx context.Context, conn store.Queryer, visibility *queryVisibility, id historyActionID) (*historyAction, error) {
	var a *historyAction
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
		db, release, err := historyActionOpenQuery(ctx)
		if err != nil {
			return nil, err
		}
		if release != nil {
			defer release()
		}
		session := id.Session
		if id.Kind == "n" {
			session = id.Owner
		}
		root, e := historyActionOwner(conn, db, visibility, session)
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
	return a, nil
}

func historyActionDetail(ctx context.Context, conn store.Queryer, deps *HistoryDeps, visibility *queryVisibility, q *core.HistoryQueryQueryActions) (any, error) {
	id, err := decodeHistoryActionID(*q.ActionID)
	if err != nil {
		return nil, err
	}
	a, err := historyLookupAction(ctx, conn, visibility, id)
	if err != nil {
		return nil, err
	}
	a.actionID = *q.ActionID
	_, _, protected := isProtectedAction(a.tool, nil)
	result := historyActionValue(historyProjectAction(*a))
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
						if _, callKnown, _ := isProtectedAction("", &call); callKnown {
							if preview := transcript.ToolCommandPreview(&call); preview != nil {
								result.Set("preview", *preview)
							}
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
		if raw, err := jsonvalue.Parse(call.RawInput); err == nil {
			if tool, ok := core.ProtectedMjolnirMCPInput(raw); ok {
				protected = true
				if !known {
					found, known = tool, true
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
