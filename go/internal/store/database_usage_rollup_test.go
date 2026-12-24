package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestUsageRollupStopsWhenCancelledDuringProjectScan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	for _, id := range []string{"one", "two"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	project := "project"
	called := false
	_, err := loadUsageRollupFrom(ctx, path, core.UsageRollupQuery{Project: &project}, UsagePricingContext{}, nil, func(_, _, _ string) bool {
		called = true
		cancel()
		return true
	})
	if !called || !errors.Is(err, context.Canceled) {
		t.Fatalf("called=%v err=%v, want cancellation", called, err)
	}
}

func TestUsageRollupRetainsDestroyedTree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	for _, id := range []string{"root", "child", "grandchild"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
	}
	conn, err := open(path)
	usageMust(t, err)
	_, err = conn.Exec(`INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('child','root','one'),('grandchild','child','two')`)
	usageMust(t, err)
	usageMust(t, conn.Close())
	turn := usageCompleted(t, "one", 2, 20)
	usageApplyEvents(t, path, "grandchild", []core.MaterializedSessionMutation{{Configuration: usageConfiguration(t, map[string]string{"model": "gpt-5.6-sol"}), ActiveTurn: usageActiveTurn("one", 1)}, {ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn}})
	for _, id := range []string{"grandchild", "child", "root"} {
		usageMust(t, deleteSessionFrom(path, id))
	}
	tree, err := loadUsageTreeFrom(path, "root")
	usageMust(t, err)
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{}, UsagePricingContext{}, nil, nil)
	usageMust(t, err)
	if report.SessionCount != 1 || report.DestroyedSessionCount != 1 || len(report.Sessions) != 1 || report.Sessions[0].SubagentCount != 2 {
		t.Fatalf("report: %+v", report)
	}
	if !reflect.DeepEqual(report.Totals, tree.Summary.Totals) || !reflect.DeepEqual(report.Coverage, tree.Summary.Coverage) || report.TurnCostUsdTicks != tree.Summary.TurnCostUsdTicks {
		t.Fatalf("rollup %+v vs tree %+v", report, tree.Summary)
	}
	project := "project"
	filtered, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Project: &project}, UsagePricingContext{}, nil, func(id, dir, bundle string) bool { return dir == "" && bundle == "project" })
	usageMust(t, err)
	if filtered.SessionCount != 1 || filtered.UnresolvedProjectRoots != 0 {
		t.Fatalf("bundle-resolved destroyed root: %+v", filtered)
	}
}

func TestUsageRollupRanksKnownLowerBoundsAndZero(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ranking.sqlite")
	for _, id := range []string{"ten", "five", "zero", "unknown"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
	}
	for _, tc := range []struct {
		id    string
		ticks *uint64
	}{{"ten", new(uint64)}, {"five", new(uint64)}, {"zero", new(uint64)}, {"unknown", nil}} {
		if tc.id == "ten" {
			*tc.ticks = 10 * core.UsdTicksPerDollar
		}
		if tc.id == "five" {
			*tc.ticks = 5 * core.UsdTicksPerDollar
		}
		turn := usageCompleted(t, "one", 2, 20)
		if tc.ticks != nil {
			cost := core.ProviderTurnCostFromUsdTicks(*tc.ticks, false)
			turn.Usage.ProviderDetails = &core.ProviderTurnUsage{Cost: &cost}
		}
		events := []core.MaterializedSessionMutation{{ActiveTurn: usageActiveTurn("one", 1)}, {ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn}}
		if tc.id == "ten" {
			unknownTurn := usageCompleted(t, "two", 4, 20)
			events = append(events, core.MaterializedSessionMutation{ActiveTurn: usageActiveTurn("two", 3)}, core.MaterializedSessionMutation{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &unknownTurn})
		}
		usageApplyEvents(t, path, tc.id, events)
	}
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Top: 2}, UsagePricingContext{}, nil, nil)
	usageMust(t, err)
	if len(report.Sessions) != 2 || report.Sessions[0].SessionID != "ten" || !report.Sessions[0].IsLowerBound || report.Sessions[1].SessionID != "five" || report.UnknownCostSessions != 1 {
		t.Fatalf("report: %+v", report)
	}
	all, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{}, UsagePricingContext{}, nil, nil)
	usageMust(t, err)
	if !all.Sessions[2].HasKnownCost || all.Sessions[2].SessionID != "zero" || all.Sessions[3].HasKnownCost {
		t.Fatalf("ordering: %+v", all.Sessions)
	}
}

func TestUsageRollupTimeIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "index.sqlite")
	record := session("root", "project")
	usageMust(t, SaveSessionTo(path, &record))
	conn, err := openReader(path)
	usageMust(t, err)
	defer conn.Close()
	rows, err := conn.Query("EXPLAIN QUERY PLAN "+reportTurnsSQL, int64(100), int64(200))
	usageMust(t, err)
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		usageMust(t, rows.Scan(&id, &parent, &unused, &detail))
		plan += detail + "\n"
	}
	usageMust(t, rows.Err())
	for _, table := range []string{"session_turn_usage", "session_quiet_turn_usage"} {
		if !strings.Contains(plan, "SEARCH "+table+" USING INDEX "+table+"_completed_time") {
			t.Fatalf("completed-at index of %s missing: %s", table, plan)
		}
	}
}

func TestUsageRollupFiltersDescendantTurnProfiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.sqlite")
	for _, id := range []string{"root", "child"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
	}
	conn, err := open(path)
	usageMust(t, err)
	_, err = conn.Exec(`INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('child','root','task')`)
	usageMust(t, err)
	usageMust(t, conn.Close())
	for _, id := range []string{"root", "child"} {
		turn := usageCompleted(t, "one", 2, 20)
		usageApplyEvents(t, path, id, []core.MaterializedSessionMutation{{ActiveTurn: usageActiveTurn("one", 1)}, {ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn}})
	}
	conn, err = open(path)
	usageMust(t, err)
	_, err = conn.Exec(`UPDATE session_turn_selections SET harness_kind=NULL, profile=CASE session_id WHEN 'root' THEN 'api' ELSE 'subscription' END`)
	usageMust(t, err)
	usageMust(t, conn.Close())
	profile, provider := "subscription", "Anthropic"
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Profile: &profile, Provider: &provider}, UsagePricingContext{}, map[string]string{"api": "OpenAI", "subscription": "Anthropic"}, nil)
	usageMust(t, err)
	if report.SessionCount != 1 || report.Coverage.RecordedTurns != 1 || report.Totals["input_tokens"].Tokens != 20 {
		t.Fatalf("report: %+v", report)
	}
}

func TestUsageRollupProviderAttribution(t *testing.T) {
	path := filepath.Join(t.TempDir(), "providers.sqlite")
	for _, id := range []string{"fixed", "dynamic", "missing", "mismatch", "legacy", "unknown", "placeholder"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
		turn := usageCompleted(t, "done", 2, 1_000_000)
		usageApplyEvents(t, path, id, []core.MaterializedSessionMutation{
			{Configuration: usageConfiguration(t, map[string]string{"model": "opus"}), ActiveTurn: usageActiveTurn("done", 1)},
			{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn},
		})
	}
	conn, err := open(path)
	usageMust(t, err)
	for _, row := range []struct{ id, profile, harness string }{
		{"fixed", "reused", core.HarnessKindClaude.ID()},
		{"dynamic", "open", core.HarnessKindOpenCode.ID()},
		{"missing", "removed", core.HarnessKindOpenCode.ID()},
		{"mismatch", "reused", core.HarnessKindOpenCode.ID()},
		{"legacy", "open", ""},
		{"unknown", "open", "future-harness"},
		{"placeholder", "unavailable", core.HarnessKindOpenCode.ID()},
	} {
		var harness any
		if row.harness != "" {
			harness = row.harness
		}
		_, err = conn.Exec(`UPDATE session_turn_selections SET profile=?2,harness_kind=?3,model_identity='claude-opus-5-5' WHERE session_id=?1`, row.id, row.profile, harness)
		usageMust(t, err)
		_, err = conn.Exec(`INSERT INTO session_turn_selections(session_id,command_id,profile,harness_kind,started_at_ms) VALUES (?1,'pending',?2,?3,1)`, row.id, row.profile, harness)
		usageMust(t, err)
	}
	usageMust(t, conn.Close())
	pricing := UsagePricingContext{
		ProfileHarness: map[string]core.HarnessKind{"reused": core.HarnessKindCodex, "open": core.HarnessKindOpenCode, "unavailable": core.HarnessKindOpenCode},
		ProfileBilling: map[string]wiretypes.QuotaBilling{"reused": wiretypes.QuotaBillingSubscription},
	}
	providers := map[string]string{"reused": "OpenAI", "open": "OpenAI"}
	provider := "anthropic"
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Provider: &provider}, pricing, providers, nil)
	usageMust(t, err)
	if report.Coverage.RecordedTurns != 1 || report.Coverage.UnfinishedTurns != 1 || report.UnresolvedProviderTurns != 8 || report.CurrentProfileProviderTurns != 4 {
		t.Fatalf("provider attribution: %+v", report)
	}
	if report.Valuation.Assumptions.BillingUnknownTurns != 1 || report.Valuation.Assumptions.SubscriptionAPIEquivalentTurns != 0 || report.TurnCostUsdTicks == 0 {
		t.Fatalf("reused profile valuation: %+v", report.Valuation)
	}
	profile := "reused"
	all, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Profile: &profile}, pricing, nil, nil)
	usageMust(t, err)
	filtered, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Profile: &profile, Provider: &provider}, pricing, providers, nil)
	usageMust(t, err)
	// The mismatched dynamic-harness turn is unknown under the provider filter;
	// the fixed-harness row retains its cost and billing assumption in both.
	if filtered.TurnCostUsdTicks*2 != all.TurnCostUsdTicks || all.Valuation.Assumptions.BillingUnknownTurns != 2 || filtered.Valuation.Assumptions.BillingUnknownTurns != 1 {
		t.Fatalf("filter changed valuation: all=%+v filtered=%+v", all, filtered)
	}
	profile = "removed"
	onlyMissing, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Profile: &profile, Provider: &provider}, pricing, providers, nil)
	usageMust(t, err)
	if onlyMissing.UnresolvedProviderTurns != 2 || onlyMissing.CurrentProfileProviderTurns != 0 {
		t.Fatalf("profile gating: %+v", onlyMissing)
	}
	after := time.UnixMilli(100).Add(time.Nanosecond)
	window, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Provider: &provider, SinceTime: &after}, pricing, providers, nil)
	usageMust(t, err)
	if window.UnresolvedProviderTurns != 0 || window.CurrentProfileProviderTurns != 0 || window.Coverage.RecordedTurns != 0 {
		t.Fatalf("time gating: %+v", window)
	}
}

func TestUsageRollupDoesNotMergeBundlesAtSameContainerPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projects.sqlite")
	for _, id := range []string{"alpha", "beta"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
		turn := usageCompleted(t, "one", 2, 20)
		usageApplyEvents(t, path, id, []core.MaterializedSessionMutation{{ActiveTurn: usageActiveTurn("one", 1)}, {ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn}})
	}
	conn, err := open(path)
	usageMust(t, err)
	_, err = conn.Exec(`UPDATE sessions SET project_directory=CAST('/workspace/repo' AS BLOB)`)
	usageMust(t, err)
	_, err = conn.Exec(`UPDATE session_contexts SET bundle_id=session_id`)
	usageMust(t, err)
	usageMust(t, conn.Close())
	host := "/host/alpha"
	matcher := func(_ string, _ string, bundle string) bool { return bundle == "alpha" }
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Project: &host}, UsagePricingContext{}, nil, matcher)
	usageMust(t, err)
	if len(report.Sessions) != 1 || report.Sessions[0].SessionID != "alpha" {
		t.Fatalf("report: %+v", report)
	}
	container := "/workspace/repo"
	_, err = loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Project: &container}, UsagePricingContext{}, nil, func(_, _, _ string) bool { return true })
	if !errors.Is(err, ErrAmbiguousProjectPath) {
		t.Fatalf("ambiguous container path: %v", err)
	}
}

func TestUsageValuationPropagatesToPageAndTree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "valuation.sqlite")
	for _, id := range []string{"root", "child"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
	}
	conn, err := open(path)
	usageMust(t, err)
	_, err = conn.Exec(`INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('child','root','task')`)
	usageMust(t, err)
	usageMust(t, conn.Close())
	for _, id := range []string{"root", "child"} {
		turn := usageCompleted(t, "one", 2, 20)
		cost := core.ProviderTurnCostFromUsdTicks(7, false)
		turn.Usage.ProviderDetails = &core.ProviderTurnUsage{Cost: &cost}
		usageApplyEvents(t, path, id, []core.MaterializedSessionMutation{{ActiveTurn: usageActiveTurn("one", 1)}, {ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn}})
	}
	page, err := loadSessionUsageFrom(path, "root", 0, 20)
	usageMust(t, err)
	tree, err := loadUsageTreeFrom(path, "root")
	usageMust(t, err)
	if page.Valuation == nil || page.Valuation.CostSources.ProviderUsdTicks != 7 || tree.Summary.Valuation == nil || tree.Summary.Valuation.CostSources.ProviderUsdTicks != 14 || tree.Summary.Valuation.CostSources.ProviderTurns != 2 {
		t.Fatalf("page=%+v tree=%+v", page.Valuation, tree.Summary.Valuation)
	}
}

func TestUsageRollupTimeBoundsUseExactInstants(t *testing.T) {
	path := filepath.Join(t.TempDir(), "time.sqlite")
	record := session("root", "project")
	usageMust(t, SaveSessionTo(path, &record))
	turn := usageCompleted(t, "one", 2, 20)
	usageApplyEvents(t, path, "root", []core.MaterializedSessionMutation{{ActiveTurn: usageActiveTurn("one", 1)}, {ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn}})
	after := time.UnixMilli(100).Add(time.Microsecond)
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{SinceTime: &after}, UsagePricingContext{}, nil, nil)
	usageMust(t, err)
	if report.SessionCount != 0 {
		t.Fatalf("included turn before bound: %+v", report)
	}
	before := time.UnixMilli(100).Add(-time.Microsecond)
	report, err = loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{UntilTime: &before}, UsagePricingContext{}, nil, nil)
	usageMust(t, err)
	if report.SessionCount != 0 {
		t.Fatalf("included turn after bound: %+v", report)
	}
}

func TestUsageRollupDoesNotSplitProviderCostAcrossModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.sqlite")
	record := session("root", "project")
	usageMust(t, SaveSessionTo(path, &record))
	turn := usageCompleted(t, "one", 2, 20)
	cost := core.ProviderTurnCostFromUsdTicks(123, false)
	turn.Usage.ProviderDetails = &core.ProviderTurnUsage{Cost: &cost, ModelUsage: map[string]core.TokenUsage{
		"gpt-5.6-sol": {Scope: core.UsageScopeTurn, InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		"gpt-6-sol":   {Scope: core.UsageScopeTurn, InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}}
	estimated := usageCompleted(t, "two", 4, 20)
	estimated.Usage.ProviderDetails = &core.ProviderTurnUsage{ModelUsage: map[string]core.TokenUsage{
		"gpt-5.6-sol": {Scope: core.UsageScopeTurn, InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
		"gpt-6-sol":   {Scope: core.UsageScopeTurn, InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}}
	partial := usageCompleted(t, "three", 6, 20)
	partial.Usage.ProviderDetails = &core.ProviderTurnUsage{ModelUsage: map[string]core.TokenUsage{
		"gpt-5.6-sol": {Scope: core.UsageScopeTurn, InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
	}}
	usageApplyEvents(t, path, "root", []core.MaterializedSessionMutation{
		{ActiveTurn: usageActiveTurn("one", 1)},
		{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn},
		{ActiveTurn: usageActiveTurn("two", 3)},
		{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &estimated},
		{ActiveTurn: usageActiveTurn("three", 5)},
		{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &partial},
	})
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{}, UsagePricingContext{}, nil, nil)
	usageMust(t, err)
	found := false
	for _, model := range report.ByModel {
		if model.UnsplitProvider {
			found = true
			if model.ProviderUsdTicks != 123 {
				t.Fatalf("unsplit: %+v", model)
			}
		} else if model.ProviderUsdTicks != 0 {
			t.Fatalf("split provider cost: %+v", model)
		}
	}
	if !found {
		t.Fatalf("missing unsplit bucket: %+v", report.ByModel)
	}
	// Estimated turn "two" prices both served models; partial turn "three"
	// has an unattributed remainder, so its cost is missing and it must
	// contribute nothing per-model. Per-model ticks must sum to the total;
	// the pricing math itself is covered by the pricing tests.
	var modelSum uint64
	for _, model := range report.ByModel {
		modelSum += model.TurnCostUsdTicks
	}
	if modelSum != report.TurnCostUsdTicks {
		t.Fatalf("per-model sum=%d total=%d: %+v", modelSum, report.TurnCostUsdTicks, report.ByModel)
	}
	if report.Coverage.ProviderCostTurns != 1 || report.Coverage.EstimatedCostTurns != 1 || report.Coverage.MissingCostTurns != 1 {
		t.Fatalf("coverage: %+v", report.Coverage)
	}
}

func TestUsageRollupFiltersDeletedWorkspaceByID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workspace.sqlite")
	record := session("root", "project")
	usageMust(t, SaveSessionTo(path, &record))
	turn := usageCompleted(t, "one", 2, 20)
	usageApplyEvents(t, path, "root", []core.MaterializedSessionMutation{{ActiveTurn: usageActiveTurn("one", 1)}, {ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn}})
	conn, err := open(path)
	usageMust(t, err)
	_, err = conn.Exec(`INSERT INTO workspaces(workspace_id,name,name_key,created_at,last_opened_at) VALUES ('deleted','Deleted','deleted','now','now')`)
	usageMust(t, err)
	_, err = conn.Exec(`UPDATE session_contexts SET workspace_id='deleted' WHERE session_id='root'`)
	usageMust(t, err)
	_, err = conn.Exec(`DELETE FROM workspaces WHERE workspace_id='deleted'`)
	usageMust(t, err)
	usageMust(t, conn.Close())
	workspace := "deleted"
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Workspace: &workspace}, UsagePricingContext{}, nil, nil)
	usageMust(t, err)
	if len(report.Sessions) != 1 || report.Sessions[0].WorkspaceName != nil || *report.Sessions[0].WorkspaceID != "deleted" {
		t.Fatalf("report: %+v", report)
	}
}

func TestUsageRollupPricesHistoricalModelIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "historic-model.sqlite")
	for _, id := range []string{"fallback", "breakdown", "pre-snapshot"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
		turn := usageCompleted(t, "turn", 2, 1_000_000)
		turn.Usage.OutputTokens = 0
		turn.Usage.TotalTokens = 1_000_000
		if id == "breakdown" {
			turn.Usage.ProviderDetails = &core.ProviderTurnUsage{ModelUsage: map[string]core.TokenUsage{
				"opus": {Scope: core.UsageScopeTurn, InputTokens: 1_000_000, TotalTokens: 1_000_000},
			}}
		}
		usageApplyEvents(t, path, id, []core.MaterializedSessionMutation{
			{Configuration: usageConfiguration(t, map[string]string{"model": "opus"}), ActiveTurn: usageActiveTurn("turn", 1)},
			{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn},
		})
	}
	conn, err := open(path)
	usageMust(t, err)
	_, err = conn.Exec(`UPDATE session_turn_selections SET profile='claude', model_identity=CASE WHEN session_id='pre-snapshot' THEN NULL ELSE 'claude-opus-5-5' END`)
	usageMust(t, err)
	usageMust(t, conn.Close())

	// The current catalog retargets the launch alias to Opus 5; two turns
	// retain their original Opus 5.5 identity, while the old turn has none.
	catalogs := core.ModelCatalogs{"claude": {{Value: "opus", Name: "Opus 5"}}}
	pricing := UsagePricingContext{Catalogs: &catalogs}
	want := map[string]uint64{
		"fallback":     4 * core.UsdTicksPerDollar,
		"breakdown":    4 * core.UsdTicksPerDollar,
		"pre-snapshot": 5 * core.UsdTicksPerDollar,
	}
	for id, cost := range want {
		page, err := loadSessionUsageFrom(path, id, 0, 20, pricing)
		usageMust(t, err)
		if page == nil || page.TurnCostUsdTicks != cost || page.Coverage.EstimatedCostTurns != 1 || page.Coverage.MissingCostTurns != 0 {
			t.Fatalf("%s: page=%+v, want cost %d", id, page, cost)
		}
		if selection := page.TurnSelections["turn"]; selection.Model == nil || *selection.Model != "opus" {
			t.Fatalf("%s selection: %+v", id, selection)
		}
		if len(page.ByModel) != 1 || page.ByModel[0].Selection.Model == nil || *page.ByModel[0].Selection.Model != "opus" {
			t.Fatalf("%s model groups: %+v", id, page.ByModel)
		}
	}
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{}, pricing, nil, nil)
	usageMust(t, err)
	if report.TurnCostUsdTicks != 13*core.UsdTicksPerDollar || report.Coverage.EstimatedCostTurns != 3 || report.Coverage.MissingCostTurns != 0 {
		t.Fatalf("rollup: %+v", report)
	}
	if len(report.Sessions) != len(want) {
		t.Fatalf("rollup sessions: %+v", report.Sessions)
	}
	for _, row := range report.Sessions {
		if cost, ok := want[row.SessionID]; !ok || row.TurnCostUsdTicks != cost {
			t.Fatalf("rollup session: %+v", row)
		}
	}
	if len(report.ByModel) != 1 || report.ByModel[0].Model == nil || *report.ByModel[0].Model != "opus" || report.ByModel[0].TurnCostUsdTicks != report.TurnCostUsdTicks || report.ByModel[0].EstimatedUsdTicks != report.TurnCostUsdTicks {
		t.Fatalf("rollup model groups: %+v", report.ByModel)
	}
}

func TestUsageRollupContainerAmbiguityIncludesArchivedBundleAliases(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archived-projects.sqlite")
	for _, id := range []string{"alpha", "beta"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
		turn := usageCompleted(t, "one", 2, 20)
		usageApplyEvents(t, path, id, []core.MaterializedSessionMutation{
			{ActiveTurn: usageActiveTurn("one", 1)},
			{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn},
		})
		usageMust(t, deleteSessionFrom(path, id))
	}
	conn, err := open(path)
	usageMust(t, err)
	_, err = conn.Exec(`UPDATE session_contexts SET bundle_id=session_id`)
	usageMust(t, err)
	_, err = conn.Exec(`INSERT OR IGNORE INTO project_session_aliases(session_id,bundle_id) VALUES ('alpha','alias-alpha'),('beta','alias-beta')`)
	usageMust(t, err)
	usageMust(t, conn.Close())
	container := "/workspace/repo"
	matcher := func(_ string, dir, bundle string) bool {
		return dir == "" && (bundle == "alias-alpha" || bundle == "alias-beta")
	}
	_, err = loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Project: &container}, UsagePricingContext{}, nil, matcher)
	if !errors.Is(err, ErrAmbiguousProjectPath) {
		t.Fatalf("different retained bundles: %v", err)
	}

	// Renamed aliases for one underlying project must still combine.
	conn, err = open(path)
	usageMust(t, err)
	_, err = conn.Exec(`UPDATE session_contexts SET bundle_id='same-project'`)
	usageMust(t, err)
	usageMust(t, conn.Close())
	report, err := loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Project: &container}, UsagePricingContext{}, nil, matcher)
	usageMust(t, err)
	if report.SessionCount != 2 || report.DestroyedSessionCount != 2 {
		t.Fatalf("same retained bundle: %+v", report)
	}
}
