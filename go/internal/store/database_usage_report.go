// Port of mj-store/src/database/usage_report.rs.

// One consistent store snapshot of parent usage and retained descendants.

package store

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// reportTurnsSQL matches the expressions indexed by migration 125. Read the
// selected time window once, regardless of how many historical descendants
// its roots retain.
const reportTurnsSQL = `SELECT u.session_id, u.body, s.model, s.effort, s.profile,
            COALESCE(s.category, a.category), a.kind, s.model_identity, s.harness_kind
    FROM session_turn_usage u
    LEFT JOIN session_turn_selections s USING(session_id, command_id)
    LEFT JOIN subagent_accounting a ON a.child_session_id=u.session_id
    WHERE json_extract(u.body, '$.completed_at_ms') >= ?1
    AND json_extract(u.body, '$.completed_at_ms') <= ?2`

const reportActiveSQL = `SELECT m.session_id, s.profile FROM materialized_sessions m
    LEFT JOIN session_turn_selections s ON s.session_id=m.session_id
        AND s.command_id=COALESCE(json_extract(m.active_turn_json, '$.steered_into'),
                                  json_extract(m.active_turn_json, '$.command_id'))
    WHERE m.active_turn_json IS NOT NULL
    AND COALESCE(s.started_at_ms,
        CASE WHEN json_extract(m.active_turn_json, '$.steered_into') IS NOT NULL
                  AND m.running_started_at_ms IS NOT NULL
             THEN MIN(m.running_started_at_ms, json_extract(m.active_turn_json, '$.started_at_ms'))
        END, json_extract(m.active_turn_json, '$.started_at_ms')) <= ?1`

// LoadSessionUsageReport reads the report. models is each profile's newest
// advertised model list, used to price model aliases.
func LoadSessionUsageReport(query *core.SessionUsageQuery, models map[string][]core.SessionConfigChoice, profileProviders map[string]string) (core.SessionUsageReport, error) {
	return loadWith(DatabasePath(), query, time.Now().UnixMilli(), core.ModelCatalogs(models), profileProviders)
}

func childUsageRole(member string, category, kind *string) (core.UsageAgentRole, error) {
	if category != nil {
		switch *category {
		case "supervisor", "orchestrator":
			return core.UsageAgentRoleOrchestrator, nil
		case "subtle":
			return core.UsageAgentRoleSubtle, nil
		case "straightforward":
			return core.UsageAgentRoleStraightforward, nil
		case "oracle":
			return core.UsageAgentRoleOracle, nil
		case "reviewer", "brief_writer":
			return core.UsageAgentRoleReviewer, nil
		}
	}
	if kind == nil {
		return core.UsageAgentRoleUnclassifiedSubagent, nil
	}
	switch *kind {
	case "oracle":
		return core.UsageAgentRoleOracle, nil
	case "reviewer":
		return core.UsageAgentRoleReviewer, nil
	case "worker":
		return core.UsageAgentRoleSubagent, nil
	}
	return "", fmt.Errorf("unknown usage agent kind %q for %s", *kind, member)
}

// loadFrom is the test entry point (cfg(test) in Rust): no model catalogs.
func loadFrom(path string, query *core.SessionUsageQuery, nowMs int64) (core.SessionUsageReport, error) {
	return loadWith(path, query, nowMs, core.ModelCatalogs{}, map[string]string{})
}

// usageModelKey is a model group's key, Rust's Option<String>.
type usageModelKey struct {
	known bool
	name  string
}

func usageModelKeyOf(model *string) usageModelKey {
	if model == nil {
		return usageModelKey{}
	}
	return usageModelKey{known: true, name: *model}
}

// usageModelGroups is Rust's BTreeMap<Option<String>, ModelUsageEstimate>.
type usageModelGroups map[usageModelKey]*core.ModelUsageEstimate

// add merges one priced share of a turn into the model's group.
func (groups usageModelGroups) add(model *string, cost *uint64, totals map[string]core.UsageCounterTotal) error {
	key := usageModelKeyOf(model)
	group := groups[key]
	if group == nil {
		var name *string
		if model != nil {
			value := *model
			name = &value
		}
		group = &core.ModelUsageEstimate{Model: name, Totals: map[string]core.UsageCounterTotal{}}
		groups[key] = group
	}
	share := core.CostUsdTicks{Unknown: true}
	if cost != nil {
		share = core.KnownCost(*cost)
	}
	sum, err := core.AddCost(group.CostUsdTicks, share)
	if err != nil {
		return errors.New("model cost overflow")
	}
	group.CostUsdTicks = sum
	return mergeTotals(group.Totals, totals)
}

// recordUnreportedTurn counts a completed turn whose usage cannot price this
// model. The row keeps its known full-turn cost, so an unreported turn makes
// it a lower bound rather than unknown.
func (groups usageModelGroups) recordUnreportedTurn(model *string) {
	key := usageModelKeyOf(model)
	group := groups[key]
	if group == nil {
		var name *string
		if model != nil {
			value := *model
			name = &value
		}
		group = &core.ModelUsageEstimate{Model: name, Totals: map[string]core.UsageCounterTotal{}, CostUsdTicks: core.KnownCost(0)}
		groups[key] = group
	}
	group.UnreportedTurns++
}

// sorted is the groups from the highest cost down, ties by model.
func (groups usageModelGroups) sorted() []core.ModelUsageEstimate {
	models := make([]core.ModelUsageEstimate, 0, len(groups))
	for _, group := range groups {
		models = append(models, *group)
	}
	slices.SortStableFunc(models, func(a, b core.ModelUsageEstimate) int {
		if order := core.DescendingCost(a.CostUsdTicks, b.CostUsdTicks); order != 0 {
			return order
		}
		return usageCompareModels(a.Model, b.Model)
	})
	return models
}

// usageCompareModels orders Option<String>: none first, then by bytes.
func usageCompareModels(a, b *string) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	return strings.Compare(*a, *b)
}

// usageSumCosts adds the models' costs; an unknown one makes the sum
// unknown.
func usageSumCosts(models []core.ModelUsageEstimate, overflow string) (core.CostUsdTicks, error) {
	total := core.KnownCost(0)
	for _, model := range models {
		sum, err := core.AddCost(total, model.CostUsdTicks)
		if err != nil {
			return core.CostUsdTicks{}, errors.New(overflow)
		}
		total = sum
	}
	return total, nil
}

// usageAgentRoles is UsageAgentRole in declaration order, which its Ord
// follows.
var usageAgentRoles = []core.UsageAgentRole{
	core.UsageAgentRolePrimary,
	core.UsageAgentRoleOrchestrator,
	core.UsageAgentRoleSubtle,
	core.UsageAgentRoleStraightforward,
	core.UsageAgentRoleOracle,
	core.UsageAgentRoleReviewer,
	core.UsageAgentRoleSubagent,
	core.UsageAgentRoleUnclassifiedSubagent,
}

func loadWith(path string, query *core.SessionUsageQuery, nowMs int64, catalogs core.ModelCatalogs, profileProviders map[string]string) (core.SessionUsageReport, error) {
	connection, err := openReader(path)
	if err != nil {
		return core.SessionUsageReport{}, err
	}
	defer connection.Close()
	tx, err := connection.Begin()
	if err != nil {
		return core.SessionUsageReport{}, err
	}
	defer tx.Rollback()
	graphStart := core.GraphStartMs(nowMs)
	intervals := query.SelectedIntervals(nowMs)
	sinceMs, untilMs := nowMs, nowMs
	if nowMs > math.MinInt64 {
		untilMs = nowMs - 1
	}
	if len(intervals) > 0 {
		sinceMs, untilMs = intervals[0][0], intervals[len(intervals)-1][1]
	}
	hours := make([]core.HourlyUsage, core.UsageGraphHours)
	for n := range hours {
		hours[n] = core.HourlyUsage{StartMs: graphStart + int64(n)*core.HourMs}
	}
	report := core.SessionUsageReport{
		SinceMs:          sinceMs,
		UntilMs:          untilMs,
		ProfileProviders: profileProviders,
		Profiles:         []string{},
		Sessions:         []core.SessionUsageEstimate{},
		AgentUsage:       []core.AgentUsageEstimate{},
		CostUsdTicks:     core.KnownCost(0),
	}
	type root struct {
		id, name, profile, state string
	}
	var roots []root
	err = func() error {
		rows, err := tx.Query(`SELECT session_id, title, session_title_override, acp_session_title, last_profile, state
        FROM sessions s WHERE NOT EXISTS(SELECT 1 FROM subagent_accounting a WHERE a.child_session_id=s.session_id) ORDER BY session_id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, title, profile, state string
			var titleOverride, acpTitle *string
			if err := rows.Scan(&id, &title, &titleOverride, &acpTitle, &profile, &state); err != nil {
				return err
			}
			// Named as the session list names it.
			roots = append(roots, root{
				id:      id,
				name:    core.ListedSessionTitle(id, title, titleOverride, acpTitle),
				profile: profile,
				state:   state,
			})
		}
		return rows.Err()
	}()
	if err != nil {
		return core.SessionUsageReport{}, err
	}
	profiles := map[string]struct{}{}
	for _, root := range roots {
		profiles[root.profile] = struct{}{}
	}
	turnProfiles, err := committedStrings(tx, `SELECT profile FROM session_turn_selections WHERE profile IS NOT NULL
		UNION SELECT profile_id FROM internal_inference_usage`)
	if err != nil {
		return core.SessionUsageReport{}, err
	}
	for _, profile := range turnProfiles {
		profiles[profile] = struct{}{}
	}
	report.Profiles = slices.Sorted(maps.Keys(profiles))
	includesProfile := func(profile *string) bool {
		return query.IncludesProfile(profile, report.ProfileProviders)
	}
	type reportEntry struct {
		estimate core.SessionUsageEstimate
		models   usageModelGroups
	}
	var entries []reportEntry
	// One owner per retained member, decided from the same snapshot as
	// usage.
	owners := map[string]int{}
	for _, root := range roots {
		state, ok := core.SessionStateFromStored(root.state)
		if !ok {
			return core.SessionUsageReport{}, errors.New("unknown usage session state")
		}
		suspended := !state.IsActive()
		if suspended && !query.IncludeSuspended {
			continue
		}
		members, err := committedStrings(tx, `WITH RECURSIVE tree(id) AS (
        SELECT ?1 UNION SELECT a.child_session_id FROM subagent_accounting a JOIN tree t ON a.parent_session_id=t.id)
        SELECT id FROM tree`, root.id)
		if err != nil {
			return core.SessionUsageReport{}, err
		}
		index := len(entries)
		for _, member := range members {
			owners[member] = index
		}
		entries = append(entries, reportEntry{
			estimate: core.SessionUsageEstimate{
				SessionID:     root.id,
				Title:         root.name,
				Profile:       root.profile,
				Suspended:     suspended,
				SubagentCount: max(len(members)-1, 0),
				Models:        []core.ModelUsageEstimate{},
				CostUsdTicks:  core.KnownCost(0),
			},
			models: usageModelGroups{},
		})
	}
	roleGroups := map[core.UsageAgentRole]usageModelGroups{
		core.UsageAgentRolePrimary:  {},
		core.UsageAgentRoleSubagent: {},
		core.UsageAgentRoleReviewer: {},
	}
	// Keyed by each turn's own retained profile, not its parent's.
	type profileKey struct {
		present bool
		name    string
	}
	profileGroups := map[profileKey]*core.ProfileUsageEstimate{}
	profileGroup := func(profile *string) *core.ProfileUsageEstimate {
		key := profileKey{}
		var owned *string
		if profile != nil {
			key = profileKey{present: true, name: *profile}
			name := *profile
			owned = &name
		}
		group, ok := profileGroups[key]
		if !ok {
			group = &core.ProfileUsageEstimate{Profile: owned}
			profileGroups[key] = group
		}
		return group
	}
	type profileRoleKey struct {
		profile profileKey
		role    core.UsageAgentRole
	}
	profileRoleGroups := map[profileRoleKey]usageModelGroups{}
	profileRoleGroup := func(profile *string, role core.UsageAgentRole) usageModelGroups {
		key := profileRoleKey{role: role}
		if profile != nil {
			key.profile = profileKey{present: true, name: *profile}
		}
		groups, ok := profileRoleGroups[key]
		if !ok {
			groups = usageModelGroups{}
			profileRoleGroups[key] = groups
		}
		return groups
	}
	if report.RoleChanges, err = loadRoleAssignmentChangesTx(tx, graphStart, nowMs); err != nil {
		return core.SessionUsageReport{}, err
	}
	type turnRow struct {
		identity    *string
		member      string
		body        string
		selection   core.UsageSelection
		turnProfile *string
		category    *string
		kind        *string
	}
	var turnRows []turnRow
	err = func() error {
		rows, err := tx.Query(reportTurnsSQL, min(sinceMs, graphStart), nowMs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row turnRow
			var harness *string
			if err := rows.Scan(&row.member, &row.body, &row.selection.Model, &row.selection.Effort,
				&row.turnProfile, &row.category, &row.kind, &row.identity, &harness); err != nil {
				return err
			}
			turnRows = append(turnRows, row)
		}
		return rows.Err()
	}()
	if err != nil {
		return core.SessionUsageReport{}, err
	}
	for _, row := range turnRows {
		if !includesProfile(row.turnProfile) {
			continue
		}
		index, ok := owners[row.member]
		if !ok {
			continue
		}
		entry := &entries[index]
		turn, err := deserializeTurnOutcome(row.body)
		if err != nil {
			return core.SessionUsageReport{}, err
		}
		inRows := false
		for _, interval := range intervals {
			if interval[0] <= turn.CompletedAtMs && turn.CompletedAtMs <= interval[1] {
				inRows = true
				break
			}
		}
		bar := -1
		if offset := turn.CompletedAtMs - graphStart; offset >= 0 {
			if hour := offset / core.HourMs; hour < int64(len(hours)) {
				bar = int(hour)
			}
		}
		// Both coverages count the same turns, so a profile's `+` agrees
		// with the sessions it covers.
		var group *core.ProfileUsageEstimate
		if inRows {
			group = profileGroup(row.turnProfile)
			group.Coverage.RecordedTurns++
		}
		if inRows {
			entry.estimate.Coverage.RecordedTurns++
		}
		var role *core.UsageAgentRole
		if inRows {
			value := core.UsageAgentRolePrimary
			if row.member != entry.estimate.SessionID {
				if value, err = childUsageRole(row.member, row.category, row.kind); err != nil {
					return core.SessionUsageReport{}, err
				}
			}
			role = &value
		}
		// unreported is Rust's Some(model) for a turn whose usage cannot be
		// priced; model itself may be unknown.
		resolve := turnModelResolver(&catalogs, row.turnProfile, row.selection.Model, row.identity)
		unreported := false
		var unreportedModel *string
		usage := turn.Usage
		switch {
		case usage != nil && usage.Scope == core.UsageScopeTurn:
			if inRows {
				entry.estimate.Coverage.FullTurnReports++
			}
			if group != nil {
				group.Coverage.FullTurnReports++
			}
			var attributed usageGroups
			if err := attribute(usage, row.selection, &attributed); err != nil {
				return core.SessionUsageReport{}, err
			}
			for _, attributedGroup := range attributed {
				selection := attributedGroup.selection
				selection.Model = resolve(selection.Model)
				cost, err := estimateModelCost(usage, selection.Model, attributedGroup.totals)
				if err != nil {
					return core.SessionUsageReport{}, err
				}
				if bar >= 0 {
					hour := &hours[bar]
					if cost != nil {
						if hour.KnownCostUsdTicks > math.MaxUint64-*cost {
							return core.SessionUsageReport{}, errors.New("hour cost overflow")
						}
						hour.KnownCostUsdTicks += *cost
					} else {
						hour.HasUnknownCost = true
					}
				}
				if role == nil {
					continue
				}
				if group != nil {
					turnCost := core.CostUsdTicks{Unknown: true}
					if cost != nil {
						turnCost = core.KnownCost(*cost)
					}
					if group.CostUsdTicks, err = core.AddCost(group.CostUsdTicks, turnCost); err != nil {
						return core.SessionUsageReport{}, errors.New("profile cost overflow")
					}
				}
				roleGroup := roleGroups[*role]
				if roleGroup == nil {
					roleGroup = usageModelGroups{}
					roleGroups[*role] = roleGroup
				}
				for _, groups := range []usageModelGroups{entry.models, roleGroup, profileRoleGroup(row.turnProfile, *role)} {
					if err := groups.add(selection.Model, cost, attributedGroup.totals); err != nil {
						return core.SessionUsageReport{}, err
					}
				}
			}
		case usage != nil && usage.Scope == core.UsageScopeLastRequest:
			if inRows {
				entry.estimate.Coverage.LastRequestReports++
			}
			if group != nil {
				group.Coverage.LastRequestReports++
			}
			unreported, unreportedModel = true, row.selection.Model
		case usage != nil:
			if inRows {
				entry.estimate.Coverage.UnspecifiedReports++
			}
			if group != nil {
				group.Coverage.UnspecifiedReports++
			}
			unreported, unreportedModel = true, row.selection.Model
		default:
			if inRows {
				entry.estimate.Coverage.MissingReports++
			}
			if group != nil {
				group.Coverage.MissingReports++
			}
			unreported, unreportedModel = true, row.selection.Model
		}
		if role != nil && unreported {
			model := resolve(unreportedModel)
			if model != nil {
				roleGroup := roleGroups[*role]
				if roleGroup == nil {
					roleGroup = usageModelGroups{}
					roleGroups[*role] = roleGroup
				}
				for _, groups := range []usageModelGroups{entry.models, roleGroup} {
					groups.recordUnreportedTurn(model)
				}
			}
			profileRoleGroup(row.turnProfile, *role).recordUnreportedTurn(model)
		}
	}
	// A turn already running at the start of the window can still consume
	// in it.
	type runningTurn struct {
		member  string
		profile *string
	}
	running, err := valuesQueryMap(tx, reportActiveSQL, []any{untilMs}, func(rows *sql.Rows) (runningTurn, error) {
		var turn runningTurn
		err := rows.Scan(&turn.member, &turn.profile)
		return turn, err
	})
	if err != nil {
		return core.SessionUsageReport{}, err
	}
	if len(intervals) == 0 {
		running = nil
	}
	for _, turn := range running {
		if !includesProfile(turn.profile) {
			continue
		}
		if index, ok := owners[turn.member]; ok {
			entries[index].estimate.Coverage.UnfinishedTurns++
			profileGroup(turn.profile).Coverage.UnfinishedTurns++
		}
	}
	report.Hours = hours
	for _, entry := range entries {
		estimate := entry.estimate
		// Keep matching parents and any parent whose tree ran a matching turn.
		if profile := estimate.Profile; !includesProfile(&profile) &&
			estimate.Coverage.RecordedTurns == 0 && estimate.Coverage.UnfinishedTurns == 0 {
			continue
		}
		estimate.Models = entry.models.sorted()
		if estimate.CostUsdTicks, err = usageSumCosts(estimate.Models, "session cost overflow"); err != nil {
			return core.SessionUsageReport{}, err
		}
		if report.CostUsdTicks, err = core.AddCost(report.CostUsdTicks, estimate.CostUsdTicks); err != nil {
			return core.SessionUsageReport{}, errors.New("report cost overflow")
		}
		report.Sessions = append(report.Sessions, estimate)
	}
	slices.SortStableFunc(report.Sessions, func(a, b core.SessionUsageEstimate) int {
		if order := core.DescendingCost(a.CostUsdTicks, b.CostUsdTicks); order != 0 {
			return order
		}
		return strings.Compare(a.SessionID, b.SessionID)
	})
	report.ProfileUsage = make([]core.ProfileUsageEstimate, 0, len(profileGroups))
	for _, group := range profileGroups {
		report.ProfileUsage = append(report.ProfileUsage, *group)
	}
	slices.SortStableFunc(report.ProfileUsage, func(a, b core.ProfileUsageEstimate) int {
		if order := core.DescendingCost(a.CostUsdTicks, b.CostUsdTicks); order != 0 {
			return order
		}
		switch {
		case a.Profile == nil && b.Profile == nil:
			return 0
		case a.Profile == nil:
			return -1
		case b.Profile == nil:
			return 1
		}
		return strings.Compare(*a.Profile, *b.Profile)
	})
	for key, groups := range profileRoleGroups {
		models := groups.sorted()
		cost, err := usageSumCosts(models, "profile role cost overflow")
		if err != nil {
			return core.SessionUsageReport{}, err
		}
		var profile *string
		if key.profile.present {
			name := key.profile.name
			profile = &name
		}
		report.ProfileRoleUsage = append(report.ProfileRoleUsage, core.ProfileRoleUsageEstimate{
			Profile:      profile,
			Role:         key.role,
			Models:       models,
			CostUsdTicks: cost,
		})
	}
	slices.SortStableFunc(report.ProfileRoleUsage, func(a, b core.ProfileRoleUsageEstimate) int {
		if order := core.DescendingCost(a.CostUsdTicks, b.CostUsdTicks); order != 0 {
			return order
		}
		if order := usageCompareModels(a.Profile, b.Profile); order != 0 {
			return order
		}
		return a.Role.Compare(b.Role)
	})
	for _, role := range usageAgentRoles {
		groups, ok := roleGroups[role]
		if !ok {
			continue
		}
		models := groups.sorted()
		cost, err := usageSumCosts(models, "agent role cost overflow")
		if err != nil {
			return core.SessionUsageReport{}, err
		}
		report.AgentUsage = append(report.AgentUsage, core.AgentUsageEstimate{
			Role:         role,
			Models:       models,
			CostUsdTicks: cost,
		})
	}
	if err := loadInternalUsageIntoReport(tx, query, intervals, sinceMs, nowMs, graphStart, &report); err != nil {
		return core.SessionUsageReport{}, err
	}
	return report, nil
}
