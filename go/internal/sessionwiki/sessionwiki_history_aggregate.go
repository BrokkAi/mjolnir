package sessionwiki

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type aggregateAction struct {
	i                       int
	stable, tool, preview   string
	isError, exit, duration sql.NullInt64
	signal, snippet         sql.NullString
}

func historyReadAggregate(ctx context.Context, conn store.Queryer, deps *HistoryDeps, ownership *topLevelSnapshot, row *brokksessionwiki.SessionRow, messages []indexedMessage, query *core.HistoryQueryReadSession) (any, error) {
	matching := make([]*indexedMessage, 0, len(messages))
	for i := range messages {
		if historyMatchesRole(query.Role, messages[i].role) {
			matching = append(matching, &messages[i])
		}
	}
	lo, hi := resolvePythonSlice(len(matching), query.SliceBegin, query.SliceEnd)
	if hi < lo {
		hi = lo
	}
	full := lo == 0 && hi == len(matching) && query.Role == nil
	scope := "partial"
	if full {
		scope = "full"
	}
	counts := map[string]int{"user": 0, "assistant": 0, "tool": 0, "total": hi - lo}
	indices := map[int]bool{}
	for _, m := range matching[lo:hi] {
		counts[m.role]++
		indices[m.i] = true
	}
	result := historySessionResponse(ownership, row, len(messages), nil, nil, nil).(jsonvalue.Object)
	result.Delete("messages")
	result.Delete("next")
	result.Delete("earlier")
	result.Set("slice_scope", scope)
	result.Set("slice", jsonvalue.Object{{Key: "begin", Value: lo}, {Key: "end", Value: hi}})
	result.Set("message_counts", counts)
	if query.Role != nil {
		result.Set("filtered_messages", len(matching))
	}
	available, err := brokksessionwiki.HasMjToolActions(conn)
	if err != nil {
		return nil, err
	}
	coverage := "unavailable"
	actions := []aggregateAction{}
	if available {
		coverage = "partial"
		var valid bool
		err = conn.QueryRow(`SELECT EXISTS(SELECT 1 FROM files f JOIN mj_tool_actions_sessions w ON w.session_id=f.session_id WHERE f.session_id=?1 AND `+brokksessionwiki.MjToolActionsValidConditionSQL("f", "w")+`)`, row.SessionID).Scan(&valid)
		if err != nil {
			return nil, err
		}
		if valid {
			coverage = "complete"
			rows, err := conn.Query(`SELECT msg_index,stable_id,tool_name,preview,is_error,exit_code,signal,duration_ms,error_snippet FROM mj_tool_actions WHERE session_id=?1 ORDER BY msg_index`, row.SessionID)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			for rows.Next() {
				var a aggregateAction
				if err = rows.Scan(&a.i, &a.stable, &a.tool, &a.preview, &a.isError, &a.exit, &a.signal, &a.duration, &a.snippet); err != nil {
					return nil, err
				}
				if indices[a.i] {
					actions = append(actions, a)
				}
			}
			if err = rows.Err(); err != nil {
				return nil, err
			}
		}
	}
	type toolStats struct {
		Tool          string `json:"tool"`
		Calls         int    `json:"calls"`
		Errors        int    `json:"errors"`
		TotalDuration int64  `json:"total_duration_ms"`
		MaxDuration   int64  `json:"max_duration_ms"`
	}
	tools := map[string]*toolStats{}
	errorsN, withExit, nonzero, unknown := 0, 0, 0, 0
	var duration int64
	errorActions := []aggregateAction{}
	slow := []aggregateAction{}
	for _, a := range actions {
		stat := tools[a.tool]
		if stat == nil {
			stat = &toolStats{Tool: a.tool}
			tools[a.tool] = stat
		}
		stat.Calls++
		if a.isError.Valid && a.isError.Int64 != 0 {
			errorsN++
			stat.Errors++
			errorActions = append(errorActions, a)
		}
		if a.exit.Valid {
			withExit++
			if a.exit.Int64 != 0 {
				nonzero++
			}
		}
		if a.duration.Valid {
			duration += a.duration.Int64
			stat.TotalDuration += a.duration.Int64
			stat.MaxDuration = max(stat.MaxDuration, a.duration.Int64)
			if a.duration.Int64 >= 5000 {
				slow = append(slow, a)
			}
		} else {
			unknown++
		}
	}
	byTool := make([]*toolStats, 0, len(tools))
	for _, v := range tools {
		byTool = append(byTool, v)
	}
	slices.SortFunc(byTool, func(a, b *toolStats) int {
		if a.Calls != b.Calls {
			return b.Calls - a.Calls
		}
		return strings.Compare(a.Tool, b.Tool)
	})
	slices.SortFunc(slow, func(a, b aggregateAction) int {
		if a.duration.Int64 > b.duration.Int64 {
			return -1
		}
		if a.duration.Int64 < b.duration.Int64 {
			return 1
		}
		return a.i - b.i
	})
	observations := []any{}
	for _, group := range []struct {
		kind  string
		items []aggregateAction
	}{{"tool_errors", errorActions}, {"slow_actions", slow}} {
		if len(group.items) == 0 {
			continue
		}
		samples := []any{}
		for _, a := range group.items[:min(5, len(group.items))] {
			id := historyActionID{Kind: "w", Session: row.SessionID, Index: &a.i, Hash: historyActionHash(a.tool, a.preview)}
			if row.Tool == mjolnirTool && ownsMjolnirSession(row.Path) && a.stable != "" {
				id = historyActionID{Kind: "m", Session: row.SessionID, ID: a.stable}
			}
			encoded, err := encodeHistoryActionID(id)
			if err != nil {
				return nil, err
			}
			preview := core.RedactSecrets(a.preview)
			tool := a.tool
			_, _, protected := isProtectedAction(tool, nil)
			if protected {
				tool = historyProtectedToolName(tool)
				preview = ""
			}
			sample := jsonvalue.Object{{Key: "i", Value: a.i}, {Key: "action_id", Value: encoded}, {Key: "tool", Value: tool}, {Key: "preview", Value: preview}}
			if a.exit.Valid {
				sample.Set("exit_code", a.exit.Int64)
			}
			if a.signal.Valid {
				sample.Set("signal", a.signal.String)
			}
			if a.duration.Valid {
				sample.Set("duration_ms", a.duration.Int64)
			}
			if a.snippet.Valid && !protected {
				sample.Set("error_snippet", core.RedactSecrets(a.snippet.String))
			}
			samples = append(samples, sample)
		}
		observations = append(observations, jsonvalue.Object{{Key: "kind", Value: group.kind}, {Key: "count", Value: len(group.items)}, {Key: "samples", Value: samples}})
	}
	result.Set("actions_coverage", coverage)
	result.Set("actions", jsonvalue.Object{{Key: "total", Value: len(actions)}, {Key: "errors", Value: errorsN}, {Key: "with_exit_code", Value: withExit}, {Key: "non_zero_exit", Value: nonzero}, {Key: "total_duration_ms", Value: duration}, {Key: "unknown_duration", Value: unknown}, {Key: "by_tool", Value: byTool}})
	result.Set("observations", observations)
	if full && row.Tool == mjolnirTool {
		if ownsMjolnirSession(row.Path) {
			var err error
			pricing := store.UsagePricingContext{}
			if deps != nil && deps.UsagePricing != nil {
				pricing, err = deps.UsagePricing()
				if err != nil {
					return nil, err
				}
			}
			tree, err := store.LoadUsageTreeWithPricing(ctx, row.SessionID, pricing)
			if err != nil {
				return nil, err
			}
			if tree != nil {
				summary := func(scope string, s core.UsageSummary) jsonvalue.Object {
					return jsonvalue.Object{{Key: "scope", Value: scope}, {Key: "totals", Value: s.Totals}, {Key: "coverage", Value: s.Coverage}, {Key: "turn_cost_usd_ticks", Value: s.TurnCostUsdTicks}}
				}
				usage := jsonvalue.Object{{Key: "valuation", Value: tree.Summary.Valuation}}
				for _, member := range tree.Sessions {
					if member.SessionID == row.SessionID {
						usage.Set("root_usage", summary("session_total", member.Summary))
						break
					}
				}
				if len(tree.Sessions) > 1 {
					t := summary("tree_total", tree.Summary)
					t.Set("subagent_count", len(tree.Sessions)-1)
					usage.Set("tree_usage", t)
				}
				result.Set("session_usage", usage)
			}
		}
	}
	return result, nil
}

func ownsMjolnirSession(rowPath string) bool {
	rel, err := filepath.Rel(core.CurrentDataLayout().Root(), rowPath)
	return err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
