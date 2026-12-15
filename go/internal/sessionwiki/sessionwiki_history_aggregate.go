package sessionwiki

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/brokksessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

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
	available, hasRefreshStatus, err := actionIndexCapabilities(conn)
	if err != nil {
		return nil, err
	}
	collection := historyActionCollection{incomplete: !available, hasRefreshStatus: hasRefreshStatus}
	if available {
		if err := collection.collectIndexed(ctx, conn, row, indices); err != nil {
			return nil, err
		}
	}
	actions := collection.actions
	for i := range actions {
		actions[i] = historyProjectAction(actions[i])
	}
	coverage := collection.coverage()
	errorActions := []historyAction{}
	slow := []historyAction{}
	for _, action := range actions {
		if action.isError != nil && *action.isError {
			errorActions = append(errorActions, action)
		}
		if action.durationMs != nil && *action.durationMs >= 5000 {
			slow = append(slow, action)
		}
	}
	slices.SortFunc(slow, func(a, b historyAction) int {
		if *a.durationMs > *b.durationMs {
			return -1
		}
		if *a.durationMs < *b.durationMs {
			return 1
		}
		return a.msgIndex - b.msgIndex
	})
	observations := []any{}
	for _, group := range []struct {
		kind  string
		items []historyAction
	}{{"tool_errors", errorActions}, {"slow_actions", slow}} {
		if len(group.items) == 0 {
			continue
		}
		samples := []any{}
		for _, a := range group.items[:min(5, len(group.items))] {
			sample := jsonvalue.Object{{Key: "i", Value: a.msgIndex}, {Key: "action_id", Value: a.actionID}, {Key: "tool", Value: a.tool}, {Key: "preview", Value: a.preview}}
			if a.exitCode != nil {
				sample.Set("exit_code", *a.exitCode)
			}
			if a.signal != nil {
				sample.Set("signal", *a.signal)
			}
			if a.durationMs != nil {
				sample.Set("duration_ms", *a.durationMs)
			}
			if a.errorSnippet != nil {
				sample.Set("error_snippet", *a.errorSnippet)
			}
			samples = append(samples, sample)
		}
		observations = append(observations, jsonvalue.Object{{Key: "kind", Value: group.kind}, {Key: "count", Value: len(group.items)}, {Key: "samples", Value: samples}})
	}
	result.Set("actions_coverage", coverage)
	result.Set("actions", historySummarizeActions(actions))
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
