package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

var ErrAmbiguousProjectPath = errors.New("ambiguous project path")

// ProjectAmbiguity checks whether a container path matches different bundles.
func ProjectAmbiguity(project string) func(string) error {
	container := project != "" && (!strings.Contains(core.NormalizeProjectPath(project), "/") || strings.HasPrefix(core.NormalizeProjectPath(project), "/workspace/"))
	first := ""
	return func(bundle string) error {
		if !container || bundle == "" {
			return nil
		}
		if first == "" {
			first = bundle
			return nil
		}
		if first != bundle {
			return fmt.Errorf("%w: %s", ErrAmbiguousProjectPath, l10n.T("project path identifies multiple bundles; choose a host checkout path"))
		}
		return nil
	}
}

type rollupRoot struct {
	session core.UsageRollupSession
	summary core.UsageSummary
	bundle  string
	members uint64
}

// LoadUsageRollup reads the retained usage of root trees in one snapshot.
func LoadUsageRollup(ctx context.Context, query core.UsageRollupQuery, pricing UsagePricingContext, profileProviders map[string]string) (*core.UsageRollupReport, error) {
	return loadUsageRollupFrom(ctx, DatabasePath(), query, pricing, profileProviders, nil)
}

func loadUsageRollupFrom(ctx context.Context, path string, query core.UsageRollupQuery, pricing UsagePricingContext, profileProviders map[string]string, projectMatches func(string, string, string) bool) (*core.UsageRollupReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	db := tx.WithContext(ctx)
	roots := map[string]*rollupRoot{}
	var aliases map[string][]string
	if query.Project != nil {
		if projectMatches == nil {
			projectMatches, err = HistoryProjectFilter(db, *query.Project, pricing.Targets)
			if err != nil {
				return nil, err
			}
		}
		aliases, err = ProjectSessionAliases(db)
		if err != nil {
			return nil, err
		}
	}
	report := &core.UsageRollupReport{Query: query, Totals: map[string]core.UsageCounterTotal{}, Valuation: *newValuation()}
	project := ""
	if query.Project != nil {
		project = *query.Project
	}
	ambiguity := ProjectAmbiguity(project)
	err = func() error {
		rows, err := db.Query(`SELECT c.session_id,c.bundle_id,c.workspace_id,w.name,s.session_id,s.title,s.session_title_override,s.acp_session_title,s.state,coalesce(CAST(s.project_directory AS TEXT),h.project),coalesce(s.target_template_id,h.target,''),h.title
   FROM session_contexts c LEFT JOIN subagent_accounting a ON a.child_session_id=c.session_id
   LEFT JOIN sessions s ON s.session_id=c.session_id LEFT JOIN history_sessions h ON h.session_id=c.session_id LEFT JOIN workspaces w ON w.workspace_id=c.workspace_id
   WHERE a.child_session_id IS NULL`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, bundle, workspace, target string
			var retained *string
			var name, present, title, override, acp, state, project *string
			if err := rows.Scan(&id, &bundle, &workspace, &name, &present, &title, &override, &acp, &state, &project, &target, &retained); err != nil {
				return err
			}
			root := &rollupRoot{bundle: bundle, summary: core.UsageSummary{Totals: map[string]core.UsageCounterTotal{}, Valuation: newValuation()}}
			root.session = core.UsageRollupSession{SessionID: id, WorkspaceID: &workspace, WorkspaceName: name, OperationalSessionPresent: present != nil, Project: project}
			if retained != nil {
				root.session.Title = *retained
			}
			if title != nil {
				root.session.Title = core.ListedSessionTitle(id, *title, override, acp)
			}
			if root.session.Title == "" {
				root.session.Title = id
			}
			if state != nil {
				parsed, ok := core.SessionStateFromStored(*state)
				if !ok {
					return errors.New("invalid session state")
				}
				root.session.State = &parsed
			}
			if query.ActiveOnly && (root.session.State == nil || !root.session.State.IsActive()) {
				continue
			}
			if query.Workspace != nil && workspace != *query.Workspace && (name == nil || *name != *query.Workspace) {
				continue
			}
			dir := ""
			if root.session.Project != nil {
				dir = *root.session.Project
			}
			if query.Project != nil {
				matched := projectMatches != nil && projectMatches(target, dir, bundle)
				if !matched && projectMatches != nil {
					for _, alias := range aliases[id] {
						if projectMatches(target, dir, alias) {
							matched = true
							break
						}
					}
				}
				if !matched {
					if dir == "" {
						report.UnresolvedProjectRoots++
					}
					continue
				}
			}
			if err := ambiguity(bundle); err != nil {
				return err
			}
			roots[id] = root
		}
		return rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	owners := map[string]string{}
	err = func() error {
		rows, err := db.Query(`WITH RECURSIVE tree(root,member) AS (
   SELECT c.session_id,c.session_id FROM session_contexts c LEFT JOIN subagent_accounting a ON a.child_session_id=c.session_id WHERE a.child_session_id IS NULL
   UNION SELECT tree.root,a.child_session_id FROM tree JOIN subagent_accounting a ON a.parent_session_id=tree.member)
   SELECT root,member,c.body FROM tree LEFT JOIN session_provider_cost c ON c.session_id=tree.member`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var root, member string
			var cost *string
			if err := rows.Scan(&root, &member, &cost); err != nil {
				return err
			}
			if entry, ok := roots[root]; ok {
				owners[member] = root
				if cost != nil && query.SinceTime == nil && query.UntilTime == nil && query.Provider == nil && query.Profile == nil {
					var amount core.ProviderCost
					if err := json.Unmarshal([]byte(*cost), &amount); err != nil {
						return err
					}
					if report.CumulativeProviderCosts == nil {
						report.CumulativeProviderCosts = map[string]float64{}
					}
					report.CumulativeProviderCosts[amount.Currency] += amount.Amount
				}
				if member != root {
					entry.members++
				}
			}
		}
		return rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	matchesProfile := func(p *string) bool {
		if query.Profile != nil && (p == nil || *p != *query.Profile) {
			return false
		}
		return true
	}
	matchProvider := func(profile, harness *string) bool {
		if query.Provider == nil {
			return true
		}
		if harness != nil {
			kind, err := core.ParseHarnessKind(*harness)
			if err != nil {
				report.UnresolvedProviderTurns++
				return false
			}
			if provider, ok := core.FixedHarnessQuotaProvider(kind); ok {
				return strings.EqualFold(provider.DisplayName(), *query.Provider)
			}
		}
		if profile != nil {
			if current := profileProviders[*profile]; current != "" {
				report.CurrentProfileProviderTurns++
				return strings.EqualFold(current, *query.Provider)
			}
		}
		report.UnresolvedProviderTurns++
		return false
	}
	since, until := int64(math.MinInt64), int64(math.MaxInt64)
	if query.SinceTime != nil {
		since = query.SinceTime.UnixMilli()
	}
	if query.UntilTime != nil {
		until = query.UntilTime.UnixMilli()
	}
	type modelKey struct {
		model, effort                string
		hasModel, hasEffort, unsplit bool
	}
	models := map[modelKey]*core.UsageRollupModel{}
	err = func() error {
		rows, err := db.Query(reportTurnsSQL, since, until)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var member, body string
			var selection core.UsageSelection
			var profile, category, kind, identity, harness *string
			if err := rows.Scan(&member, &body, &selection.Model, &selection.Effort, &profile, &category, &kind, &identity, &harness); err != nil {
				return err
			}
			rootID, ok := owners[member]
			if !ok || !matchesProfile(profile) {
				continue
			}
			root := roots[rootID]
			turn, err := deserializeTurnOutcome(body)
			if err != nil {
				return err
			}
			t := time.UnixMilli(turn.CompletedAtMs)
			if query.SinceTime != nil && t.Before(*query.SinceTime) || query.UntilTime != nil && t.After(*query.UntilTime) {
				continue
			}
			pricingProfile := pricing.compatibleProfile(profile, harness)
			if !matchProvider(pricingProfile, harness) {
				continue
			}
			summary := &root.summary
			summary.Coverage.RecordedTurns++
			usage := turn.Usage
			switch {
			case usage != nil && usage.Scope == core.UsageScopeTurn:
				value, err := addFullTurn(summary, pricing, usage, selection, pricingProfile, identity)
				if err != nil {
					return err
				}
				unsplit := value.source == turnCostProvider && len(value.groups) != 1
				for _, group := range value.groups {
					key := modelKey{}
					if group.selection.Model != nil {
						key.model = *group.selection.Model
						key.hasModel = true
					}
					if group.selection.Effort != nil {
						key.effort = *group.selection.Effort
						key.hasEffort = true
					}
					entry := models[key]
					if entry == nil {
						entry = &core.UsageRollupModel{Model: group.selection.Model, Effort: group.selection.Effort, Totals: map[string]core.UsageCounterTotal{}}
						models[key] = entry
					}
					if err := mergeTotals(entry.Totals, group.totals); err != nil {
						return err
					}
					if value.source == turnCostProvider && !unsplit {
						if err := addRollupModelCost(entry, value.cost, true); err != nil {
							return err
						}
					}
					if value.source == turnCostEstimated {
						if err := addRollupModelCost(entry, group.estimatedTicks, false); err != nil {
							return err
						}
					}
				}
				if unsplit {
					key := modelKey{unsplit: true}
					entry := models[key]
					if entry == nil {
						entry = &core.UsageRollupModel{UnsplitProvider: true, Totals: map[string]core.UsageCounterTotal{}}
						models[key] = entry
					}
					if err := addRollupModelCost(entry, value.cost, true); err != nil {
						return err
					}
				}
			case usage != nil && usage.Scope == core.UsageScopeLastRequest:
				summary.Coverage.LastRequestReports++
			case usage != nil:
				summary.Coverage.UnspecifiedReports++
			default:
				summary.Coverage.MissingReports++
			}
		}
		return rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	if query.SinceTime == nil && query.UntilTime == nil {
		err = func() error {
			rows, err := db.Query(`SELECT s.session_id,s.profile,s.harness_kind FROM session_turn_selections s
        WHERE NOT EXISTS(SELECT 1 FROM ` + tokenUsageRows + ` u WHERE u.session_id=s.session_id AND u.command_id=s.command_id)
        AND (s.started_at_ms IS NOT NULL OR EXISTS (SELECT 1 FROM materialized_sessions m WHERE m.session_id=s.session_id AND COALESCE(json_extract(m.active_turn_json,'$.steered_into'),json_extract(m.active_turn_json,'$.command_id'))=s.command_id) OR NOT EXISTS (SELECT 1 FROM api_events e WHERE e.session_id=s.session_id AND json_extract(e.body,'$.type')='turn_started' AND json_extract(e.body,'$.data.turn.steered_into') IS NOT NULL AND json_extract(e.body,'$.data.turn.command_id')=s.command_id))`)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var profile, harness *string
				if err := rows.Scan(&id, &profile, &harness); err != nil {
					return err
				}
				if root, ok := owners[id]; ok && matchesProfile(profile) && matchProvider(pricing.compatibleProfile(profile, harness), harness) {
					roots[root].summary.Coverage.UnfinishedTurns++
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
	}
	total := core.UsageSummary{Totals: report.Totals, Valuation: newValuation()}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s := &root.summary
		if s.Coverage.RecordedTurns == 0 && s.Coverage.UnfinishedTurns == 0 {
			continue
		}
		s.Valuation.CostSources.IncompleteReportTurns = s.Coverage.RecordedTurns - s.Coverage.FullTurnReports
		if err := mergeSummary(&total, s); err != nil {
			return nil, err
		}
		row := root.session
		row.SubagentCount = root.members
		row.Totals = s.Totals
		row.Coverage = s.Coverage
		row.TurnCostUsdTicks = s.TurnCostUsdTicks
		row.HasKnownCost = s.Coverage.HasKnownCost()
		row.IsLowerBound = s.Coverage.HasCostGaps()
		row.Valuation = *s.Valuation
		report.SessionCount++
		if !row.OperationalSessionPresent {
			report.DestroyedSessionCount++
		}
		if !row.HasKnownCost {
			report.UnknownCostSessions++
		}
		report.Sessions = append(report.Sessions, row)
	}
	report.Coverage = total.Coverage
	report.TurnCostUsdTicks = total.TurnCostUsdTicks
	report.HasKnownCost = total.Coverage.HasKnownCost()
	report.IsLowerBound = total.Coverage.HasCostGaps()
	report.Valuation = *total.Valuation
	slices.SortFunc(report.Sessions, func(a, b core.UsageRollupSession) int {
		if a.HasKnownCost != b.HasKnownCost {
			if a.HasKnownCost {
				return -1
			}
			return 1
		}
		if a.TurnCostUsdTicks > b.TurnCostUsdTicks {
			return -1
		}
		if a.TurnCostUsdTicks < b.TurnCostUsdTicks {
			return 1
		}
		return strings.Compare(a.SessionID, b.SessionID)
	})
	if !query.Details && query.Top > 0 && len(report.Sessions) > query.Top {
		report.Sessions = report.Sessions[:query.Top]
	}
	for _, model := range models {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		report.ByModel = append(report.ByModel, *model)
	}
	slices.SortFunc(report.ByModel, func(a, b core.UsageRollupModel) int {
		if a.UnsplitProvider != b.UnsplitProvider {
			if a.UnsplitProvider {
				return 1
			}
			return -1
		}
		x, y := "", ""
		if a.Model != nil {
			x = *a.Model
		}
		if b.Model != nil {
			y = *b.Model
		}
		if c := strings.Compare(x, y); c != 0 {
			return c
		}
		x, y = "", ""
		if a.Effort != nil {
			x = *a.Effort
		}
		if b.Effort != nil {
			y = *b.Effort
		}
		return strings.Compare(x, y)
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return report, nil
}

func addRollupModelCost(model *core.UsageRollupModel, ticks uint64, provider bool) error {
	if model.TurnCostUsdTicks > math.MaxUint64-ticks || model.PricedTurns == math.MaxUint64 {
		return errors.New("usage model cost overflow")
	}
	if provider {
		if model.ProviderUsdTicks > math.MaxUint64-ticks {
			return errors.New("provider model cost overflow")
		}
		model.ProviderUsdTicks += ticks
	} else {
		if model.EstimatedUsdTicks > math.MaxUint64-ticks {
			return errors.New("estimated model cost overflow")
		}
		model.EstimatedUsdTicks += ticks
	}
	model.TurnCostUsdTicks += ticks
	model.PricedTurns++
	return nil
}
