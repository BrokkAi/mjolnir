package store

import (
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

// WikiRootMeta is the retained metadata for a root no longer in sessions.
type WikiRootMeta struct{ Title, Project string }

type rollupRoot struct {
	session core.UsageRollupSession
	summary core.UsageSummary
	bundle  string
	members uint64
}

// LoadUsageRollup reads the retained usage of root trees in one snapshot.
func LoadUsageRollup(query core.UsageRollupQuery, pricing UsagePricingContext, profileProviders map[string]string, projectMatches func(sessionID, projectDir, bundleID string) bool, wikiMeta map[string]WikiRootMeta) (*core.UsageRollupReport, error) {
	return loadUsageRollupFrom(DatabasePath(), query, pricing, profileProviders, projectMatches, wikiMeta)
}

func loadUsageRollupFrom(path string, query core.UsageRollupQuery, pricing UsagePricingContext, profileProviders map[string]string, projectMatches func(string, string, string) bool, wikiMeta map[string]WikiRootMeta) (*core.UsageRollupReport, error) {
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
	roots := map[string]*rollupRoot{}
	aliases := map[string][]string{}
	err = func() error {
		rows, err := tx.Query("SELECT session_id,bundle_id FROM project_session_aliases")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var session, bundle string
			if err := rows.Scan(&session, &bundle); err != nil {
				return err
			}
			aliases[session] = append(aliases[session], bundle)
		}
		return rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	report := &core.UsageRollupReport{Query: query, Totals: map[string]core.UsageCounterTotal{}, Valuation: *newValuation()}
	var containerBundles map[string]bool
	if query.Project != nil && strings.HasPrefix(core.NormalizeProjectPath(*query.Project), "/workspace/") {
		containerBundles = map[string]bool{}
	}
	err = func() error {
		rows, err := tx.Query(`SELECT c.session_id,c.bundle_id,c.workspace_id,w.name,s.session_id,s.title,s.session_title_override,s.acp_session_title,s.state,CAST(s.project_directory AS TEXT)
   FROM session_contexts c LEFT JOIN subagent_accounting a ON a.child_session_id=c.session_id
   LEFT JOIN sessions s ON s.session_id=c.session_id LEFT JOIN workspaces w ON w.workspace_id=c.workspace_id
   WHERE a.child_session_id IS NULL`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, bundle, workspace string
			var name, present, title, override, acp, state, project *string
			if err := rows.Scan(&id, &bundle, &workspace, &name, &present, &title, &override, &acp, &state, &project); err != nil {
				return err
			}
			root := &rollupRoot{bundle: bundle, summary: core.UsageSummary{Totals: map[string]core.UsageCounterTotal{}, Valuation: newValuation()}}
			root.session = core.UsageRollupSession{SessionID: id, WorkspaceID: &workspace, WorkspaceName: name, OperationalSessionPresent: present != nil, Project: project}
			if title != nil {
				root.session.Title = core.ListedSessionTitle(id, *title, override, acp)
			} else if meta, ok := wikiMeta[id]; ok {
				root.session.Title = meta.Title
				if project == nil && meta.Project != "" {
					root.session.Project = &meta.Project
				}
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
				matched := projectMatches != nil && projectMatches(id, dir, bundle)
				if !matched && projectMatches != nil {
					for _, alias := range aliases[id] {
						if projectMatches(id, dir, alias) {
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
			if containerBundles != nil && core.NormalizeProjectPath(dir) == core.NormalizeProjectPath(*query.Project) {
				containerBundles[bundle] = true
			}
			roots[id] = root
		}
		return rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	if len(containerBundles) > 1 {
		return nil, fmt.Errorf("%w: %s", ErrAmbiguousProjectPath, l10n.T("project path identifies multiple bundles; choose a host checkout path"))
	}
	owners := map[string]string{}
	err = func() error {
		rows, err := tx.Query(`WITH RECURSIVE tree(root,member) AS (
   SELECT c.session_id,c.session_id FROM session_contexts c LEFT JOIN subagent_accounting a ON a.child_session_id=c.session_id WHERE a.child_session_id IS NULL
   UNION SELECT tree.root,a.child_session_id FROM tree JOIN subagent_accounting a ON a.parent_session_id=tree.member)
   SELECT root,member FROM tree`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var root, member string
			if err := rows.Scan(&root, &member); err != nil {
				return err
			}
			if entry, ok := roots[root]; ok {
				owners[member] = root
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
		if query.Provider != nil && (p == nil || !strings.EqualFold(profileProviders[*p], *query.Provider)) {
			return false
		}
		return true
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
		rows, err := tx.Query(reportTurnsSQL, since, until)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var member, body string
			var selection core.UsageSelection
			var profile, category, kind *string
			if err := rows.Scan(&member, &body, &selection.Model, &selection.Effort, &profile, &category, &kind); err != nil {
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
			summary := &root.summary
			summary.Coverage.RecordedTurns++
			usage := turn.Usage
			switch {
			case usage != nil && usage.Scope == core.UsageScopeTurn:
				summary.Coverage.FullTurnReports++
				if err := addCounters(summary.Totals, counters(usage)); err != nil {
					return err
				}
				acc := usageValuationAcc{metadata: summary.Valuation, pricing: pricing}
				cost, source, err := acc.add(usage, selection, profile)
				if err != nil {
					return err
				}
				switch source {
				case 1:
					summary.Coverage.ProviderCostTurns++
				case 2:
					summary.Coverage.EstimatedCostTurns++
				default:
					summary.Coverage.MissingCostTurns++
				}
				if summary.TurnCostUsdTicks > math.MaxUint64-cost {
					return errors.New("turn cost overflow")
				}
				summary.TurnCostUsdTicks += cost
				var groups usageGroups
				if err := attribute(usage, selection, &groups); err != nil {
					return err
				}
				unsplit := source == 1 && len(groups) != 1
				for _, group := range groups {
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
					if source == 1 && !unsplit {
						if err := addRollupModelCost(entry, cost, true); err != nil {
							return err
						}
					}
					if source == 2 {
						model := group.selection.Model
						if model != nil && pricing.Catalogs != nil {
							priced := pricing.Catalogs.PricedModel(profile, *model)
							model = &priced
						}
						part, err := estimateModelCost(usage, model, group.totals)
						if err != nil {
							return err
						}
						if part != nil {
							if err := addRollupModelCost(entry, *part, false); err != nil {
								return err
							}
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
					if err := addRollupModelCost(entry, cost, true); err != nil {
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
			rows, err := tx.Query(`SELECT s.session_id,s.profile FROM session_turn_selections s
        WHERE NOT EXISTS(SELECT 1 FROM session_turn_usage u WHERE u.session_id=s.session_id AND u.command_id=s.command_id)
        AND (s.started_at_ms IS NOT NULL OR EXISTS (SELECT 1 FROM materialized_sessions m WHERE m.session_id=s.session_id AND COALESCE(json_extract(m.active_turn_json,'$.steered_into'),json_extract(m.active_turn_json,'$.command_id'))=s.command_id) OR NOT EXISTS (SELECT 1 FROM api_events e WHERE e.session_id=s.session_id AND json_extract(e.body,'$.type')='turn_started' AND json_extract(e.body,'$.data.turn.steered_into') IS NOT NULL AND json_extract(e.body,'$.data.turn.command_id')=s.command_id))`)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				var profile *string
				if err := rows.Scan(&id, &profile); err != nil {
					return err
				}
				if root, ok := owners[id]; ok && matchesProfile(profile) {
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
		s := &root.summary
		if s.Coverage.RecordedTurns == 0 && s.Coverage.UnfinishedTurns == 0 {
			continue
		}
		if err := mergeSummary(&total, s); err != nil {
			return nil, err
		}
		row := root.session
		row.SubagentCount = root.members
		row.Totals = s.Totals
		row.Coverage = s.Coverage
		row.TurnCostUsdTicks = s.TurnCostUsdTicks
		row.HasKnownCost = s.Coverage.ProviderCostTurns+s.Coverage.EstimatedCostTurns > 0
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
	report.HasKnownCost = total.Coverage.ProviderCostTurns+total.Coverage.EstimatedCostTurns > 0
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
