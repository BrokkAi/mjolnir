// Port of mj-store/src/database/usage.rs.

package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func recordChildAccounting(connection Queryer, child *core.SubagentRecord, category *string) error {
	// Named columns, so an older writer that omits `category` leaves it NULL
	// and does not clear a value this build already stored.
	if _, err := connection.Exec(`INSERT INTO subagent_accounting(
            child_session_id, parent_session_id, task_name, category
        ) VALUES (?1, ?2, ?3, ?4) ON CONFLICT(child_session_id) DO NOTHING`,
		child.ChildSessionID, child.ParentSessionID, child.TaskName, category); err != nil {
		return err
	}
	var parent, task string
	if err := connection.QueryRow("SELECT parent_session_id, task_name FROM subagent_accounting WHERE child_session_id=?1",
		child.ChildSessionID).Scan(&parent, &task); err != nil {
		return err
	}
	if parent != child.ParentSessionID || task != child.TaskName {
		return fmt.Errorf("accounting identity changed for child %s", child.ChildSessionID)
	}
	return nil
}

// tokenUsageRows is every turn that used tokens: the session's own turns and
// the quiet ones, which session_turn_usage leaves out because it is also the
// list of the session's turns. Whatever counts usage reads this; whatever asks
// about turns reads session_turn_usage. An ordered query selects
// completed_ordinal, so that SQLite reads session_turn_usage in index order and
// sorts only the session's few quiet turns.
const tokenUsageRows = `(SELECT session_id, command_id, completed_ordinal, body FROM session_turn_usage
    UNION ALL SELECT session_id, command_id, completed_ordinal, body FROM session_quiet_turn_usage)`

func recordTurnSelectionAt(connection Queryer, session, command string, configuration *core.SessionConfiguration, startedAtMs *int64) error {
	surface := core.AcpSessionSurfaceFromConfiguration(configuration.Values)
	// A reviewer's launch settings are the authority for its turn. Its
	// projected configuration can record the model without the effort the
	// harness was started with, so read the registered child's selection as
	// the fallback. The relation still exists while the reviewer runs.
	var storedModel, storedEffort *string
	err := connection.QueryRow(`SELECT json_extract(record_json, '$.model'),
                    json_extract(record_json, '$.effort')
             FROM subagent_sessions WHERE child_session_id=?1`, session).Scan(&storedModel, &storedEffort)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	model := storedModel
	if current, ok := surface.CurrentModel(); ok {
		model = &current
	}
	effort := storedEffort
	if current, ok := surface.CurrentEffort(); ok {
		effort = &current
	}
	var modelIdentity *string
	if model != nil {
		modelIdentity = configuration.ResolvedModelIdentity(*model)
	}
	// The session's profile at turn start: a later restart can switch it,
	// and destroying a sub-agent deletes its session row. A child copies its
	// accounting category, including NULL from a registration that predates
	// the column. A session with no accounting row is top-level, so it is
	// `primary`. Older writers name columns and leave `category` untouched.
	_, err = connection.Exec(`INSERT INTO session_turn_selections(
            session_id, command_id, model, effort, profile, harness_kind, model_identity, category, started_at_ms
        ) VALUES (
            ?1, ?2, ?3, ?4,
            (SELECT last_profile FROM sessions WHERE session_id=?1),
            (SELECT harness_kind FROM sessions WHERE session_id=?1),
            ?6,
            CASE
                WHEN EXISTS (
                    SELECT 1 FROM subagent_accounting WHERE child_session_id=?1
                )
                THEN (
                    SELECT category FROM subagent_accounting WHERE child_session_id=?1
                )
                ELSE 'primary'
            END, ?5
        )
        ON CONFLICT(session_id, command_id) DO NOTHING`, session, command, model, effort, startedAtMs, modelIdentity)
	return err
}

// LegacyTurnSelectionScan is where a bounded scan of turn selections stands.
//
//sumtype:decl
type LegacyTurnSelectionScan interface {
	isLegacyTurnSelectionScan()
}

// LegacyTurnSelectionScanFound is a session with an unmatched row written
// before revision 182, and the API event frontier to reconcile it through.
type LegacyTurnSelectionScanFound struct {
	SessionID string
	Frontier  int64
}

// LegacyTurnSelectionScanContinue is the cursor of the next page.
type LegacyTurnSelectionScanContinue struct {
	SessionAfter string
	CommandAfter string
}

// LegacyTurnSelectionScanDone: no page is left.
type LegacyTurnSelectionScanDone struct{}

func (LegacyTurnSelectionScanFound) isLegacyTurnSelectionScan()    {}
func (LegacyTurnSelectionScanContinue) isLegacyTurnSelectionScan() {}
func (LegacyTurnSelectionScanDone) isLegacyTurnSelectionScan()     {}

// NextLegacyTurnSelectionSession scans one bounded primary-key page of
// `session_turn_selections` for unmatched rows written before revision 182
// so daemon shutdown stays interruptible.
func NextLegacyTurnSelectionSession(sessionAfter string, commandAfter *string) (LegacyTurnSelectionScan, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return nextLegacyTurnSelectionSessionWith(connection, sessionAfter, commandAfter, 256)
}

func nextLegacyTurnSelectionSessionWith(connection Queryer, sessionAfter string, commandAfter *string, limit int) (LegacyTurnSelectionScan, error) {
	limit = max(limit, 1)
	type selectionRow struct {
		sessionID, commandID string
		startedAtMs          *int64
	}
	var rows []selectionRow
	err := func() error {
		var queried *sql.Rows
		var err error
		if commandAfter != nil {
			queried, err = connection.Query(`SELECT session_id, command_id, started_at_ms
                 FROM session_turn_selections
                 WHERE (session_id, command_id) > (?1, ?2)
                 ORDER BY session_id, command_id
                 LIMIT ?3`, sessionAfter, *commandAfter, int64(limit))
		} else {
			queried, err = connection.Query(`SELECT session_id, command_id, started_at_ms
                 FROM session_turn_selections
                 WHERE session_id > ?1
                 ORDER BY session_id, command_id
                 LIMIT ?2`, sessionAfter, int64(limit))
		}
		if err != nil {
			return err
		}
		defer queried.Close()
		for queried.Next() {
			var row selectionRow
			if err := queried.Scan(&row.sessionID, &row.commandID, &row.startedAtMs); err != nil {
				return err
			}
			rows = append(rows, row)
		}
		return queried.Err()
	}()
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.startedAtMs != nil {
			continue
		}
		var hasUsage bool
		if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM session_turn_usage WHERE session_id=?1 AND command_id=?2)",
			row.sessionID, row.commandID).Scan(&hasUsage); err != nil {
			return nil, err
		}
		if !hasUsage {
			var frontier int64
			if err := connection.QueryRow("SELECT COALESCE((SELECT MAX(seq) FROM api_events WHERE session_id=?1), 0)",
				row.sessionID).Scan(&frontier); err != nil {
				return nil, err
			}
			return LegacyTurnSelectionScanFound{SessionID: row.sessionID, Frontier: frontier}, nil
		}
	}
	if len(rows) < limit {
		return LegacyTurnSelectionScanDone{}, nil
	}
	last := rows[len(rows)-1]
	return LegacyTurnSelectionScanContinue{SessionAfter: last.sessionID, CommandAfter: last.commandID}, nil
}

// ReconcileLegacyTurnSelectionsBatch reconciles one bounded page of retained
// events, committing before the next page. The result is nil when the page
// held no events.
func ReconcileLegacyTurnSelectionsBatch(session string, after int64, frontier int64) (*int64, error) {
	return submitDatabaseWrite("reconcile legacy turn selections", func(connection *Connection) (*int64, error) {
		return reconcileLegacyTurnSelectionsWith(connection, session, after, frontier)
	})
}

func reconcileLegacyTurnSelectionsWith(connection *Connection, session string, after int64, frontier int64) (*int64, error) {
	tx, err := connection.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	type eventRow struct {
		seq  int64
		body *string
	}
	var events []eventRow
	err = func() error {
		rows, err := tx.Query(`SELECT seq, CASE WHEN json_extract(body, '$.type')='turn_started' THEN body END
             FROM api_events WHERE session_id=?1 AND seq>?2 AND seq<=?3 ORDER BY seq LIMIT 128`, session, after, frontier)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row eventRow
			if err := rows.Scan(&row.seq, &row.body); err != nil {
				return err
			}
			events = append(events, row)
		}
		return rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	for _, event := range events {
		if event.body == nil {
			continue
		}
		decoded, err := core.UnmarshalApiEventData([]byte(*event.body))
		if err != nil {
			return nil, err
		}
		started, ok := decoded.(core.ApiEventDataTurnStarted)
		if !ok {
			continue
		}
		turn := started.Turn
		if turn.SteeredInto != nil {
			if _, err := tx.Exec("DELETE FROM session_turn_selections WHERE session_id=?1 AND command_id=?2 AND started_at_ms IS NULL AND NOT EXISTS (SELECT 1 FROM session_turn_usage u WHERE u.session_id=?1 AND u.command_id=?2)",
				session, turn.CommandID); err != nil {
				return nil, err
			}
		} else {
			if _, err := tx.Exec("UPDATE session_turn_selections SET started_at_ms=?3 WHERE session_id=?1 AND command_id=?2 AND started_at_ms IS NULL AND NOT EXISTS (SELECT 1 FROM session_turn_usage u WHERE u.session_id=?1 AND u.command_id=?2)",
				session, turn.CommandID, turn.StartedAtMs); err != nil {
				return nil, err
			}
		}
	}
	var next *int64
	if len(events) != 0 {
		last := events[len(events)-1].seq
		next = &last
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return next, nil
}

func LoadSessionUsage(sessionID string, afterSeq uint64, limit int) (*core.UsagePage, error) {
	return loadSessionUsageFrom(DatabasePath(), sessionID, afterSeq, limit)
}

func LoadSessionUsageWithPricing(sessionID string, afterSeq uint64, limit int, pricing UsagePricingContext) (*core.UsagePage, error) {
	return loadSessionUsageFrom(DatabasePath(), sessionID, afterSeq, limit, pricing)
}

func contextExists(connection Queryer, session string) (bool, error) {
	var exists bool
	err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM session_contexts WHERE session_id=?1)", session).Scan(&exists)
	return exists, err
}

func loadSessionUsageFrom(path, sessionID string, afterSeq uint64, limit int, contexts ...UsagePricingContext) (*core.UsagePage, error) {
	var pricing UsagePricingContext
	if len(contexts) > 0 {
		pricing = contexts[0]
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
	exists, err := contextExists(tx, sessionID)
	if err != nil || !exists {
		return nil, err
	}
	var latestSeq uint64
	if err := tx.QueryRow("SELECT COALESCE(MAX(completed_ordinal), 0) FROM "+tokenUsageRows+" WHERE session_id=?1",
		sessionID).Scan(&latestSeq); err != nil {
		return nil, err
	}
	bodies, err := valuesQueryMap(tx, "SELECT completed_ordinal, body FROM "+tokenUsageRows+" WHERE session_id=?1 AND completed_ordinal > ?2 ORDER BY completed_ordinal LIMIT ?3",
		[]any{sessionID, afterSeq, int64(min(max(limit, 1), 1000))}, func(rows *sql.Rows) (string, error) {
			var ordinal uint64
			var body string
			err := rows.Scan(&ordinal, &body)
			return body, err
		})
	if err != nil {
		return nil, err
	}
	turns := make([]core.MaterializedTurnOutcome, 0, len(bodies))
	for _, body := range bodies {
		turn, err := deserializeTurnOutcome(body)
		if err != nil {
			return nil, err
		}
		turns = append(turns, turn)
	}
	turnSelections := map[string]core.UsageSelection{}
	for _, turn := range turns {
		selection, err := selectionFor(tx, sessionID, turn.CommandID)
		if err != nil {
			return nil, err
		}
		turnSelections[turn.CommandID] = selection
	}
	summary, err := sessionSummary(tx, sessionID, pricing)
	if err != nil {
		return nil, err
	}
	nextAfterSeq := max(latestSeq, afterSeq)
	if len(turns) > 0 {
		nextAfterSeq = turns[len(turns)-1].CompletedOrdinal
	}
	return &core.UsagePage{
		SessionID:           sessionID,
		Valuation:           summary.Valuation,
		NextAfterSeq:        nextAfterSeq,
		LatestSeq:           latestSeq,
		Turns:               turns,
		Totals:              summary.Totals,
		Coverage:            summary.Coverage,
		ProviderSessionCost: summary.ProviderSessionCost,
		TurnCostUsdTicks:    summary.TurnCostUsdTicks,
		TurnSelections:      turnSelections,
		ByModel:             summary.ByModel,
	}, nil
}

func selectionFor(connection Queryer, session, command string) (core.UsageSelection, error) {
	var selection core.UsageSelection
	err := connection.QueryRow("SELECT model, effort FROM session_turn_selections WHERE session_id=?1 AND command_id=?2",
		session, command).Scan(&selection.Model, &selection.Effort)
	if errors.Is(err, sql.ErrNoRows) {
		return core.UsageSelection{}, nil
	}
	return selection, err
}

// LoadSessionTurnProfileModel is the profile and model selected when a turn
// started, if its selection row has committed. A same-page failure can
// precede that row's projection commit, so the profile falls back to the
// session while the model stays absent. False when the session is unknown.
func LoadSessionTurnProfileModel(session, command string) (string, *string, bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return "", nil, false, err
	}
	defer connection.Close()
	var profile string
	var model *string
	err = connection.QueryRow(`SELECT COALESCE(t.profile, s.last_profile), t.model FROM sessions s
             LEFT JOIN session_turn_selections t ON t.session_id=s.session_id AND t.command_id=?2
             WHERE s.session_id=?1`, session, command).Scan(&profile, &model)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	return profile, model, true, nil
}

// LoadSubagentCategory is the accounting category recorded for a child
// session at registration (`subtle`, `straightforward`, `oracle`, ...). A
// child registered by an older writer has no accounting category, so its
// latest recorded turn selection answers instead; nil when neither exists.
func LoadSubagentCategory(childSessionID string) (*string, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	var category *string
	err = connection.QueryRow(`SELECT `+storedSubagentCategorySQL+` FROM (SELECT ?1 AS child_session_id) c`, childSessionID).Scan(&category)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return category, nil
}

// LoadSessionTurnProfileCurrent is the recorded turn profile and the
// session's current profile from one snapshot. False when the session is
// unknown.
func LoadSessionTurnProfileCurrent(session, command string) (string, string, bool, error) {
	connection, err := openReader(DatabasePath())
	if err != nil {
		return "", "", false, err
	}
	defer connection.Close()
	var recorded, current string
	err = connection.QueryRow(`SELECT COALESCE(t.profile, s.last_profile), s.last_profile FROM sessions s
         LEFT JOIN session_turn_selections t ON t.session_id=s.session_id AND t.command_id=?2
         WHERE s.session_id=?1`, session, command).Scan(&recorded, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return recorded, current, true, nil
}

func counters(usage *core.TokenUsage) map[string]uint64 {
	values := map[string]uint64{
		"total_tokens":  usage.TotalTokens,
		"input_tokens":  usage.InputTokens,
		"output_tokens": usage.OutputTokens,
	}
	for name, value := range map[string]*uint64{
		"thought_tokens":      usage.ThoughtTokens,
		"cached_read_tokens":  usage.CachedReadTokens,
		"cached_write_tokens": usage.CachedWriteTokens,
	} {
		if value != nil {
			values[name] = *value
		}
	}
	return values
}

func estimateModelCost(usage *core.TokenUsage, model *string, totals map[string]core.UsageCounterTotal) (*uint64, error) {
	// An unattributed cache counter is unknown, not zero.
	_, cachedRead := totals["cached_read_tokens"]
	_, cachedWrite := totals["cached_write_tokens"]
	if (usage.CachedReadTokens != nil && !cachedRead) || (usage.CachedWriteTokens != nil && !cachedWrite) {
		return nil, nil
	}
	return core.Estimate(model, totals)
}

// addCounters adds one full-turn report's counters to totals, which must not
// be nil.
func addCounters(totals map[string]core.UsageCounterTotal, values map[string]uint64) error {
	for _, name := range slices.Sorted(maps.Keys(values)) {
		tokens := values[name]
		total := totals[name]
		if total.Tokens > math.MaxUint64-tokens {
			return errors.New("usage token total overflow")
		}
		if total.ReportedTurns == math.MaxUint64 {
			return errors.New("usage turn total overflow")
		}
		total.Tokens += tokens
		total.ReportedTurns++
		totals[name] = total
	}
	return nil
}

// usageGroup is one entry of usageGroups.
type usageGroup struct {
	estimatedTicks uint64 // Per-turn estimate, valid only for a fully priced turn.
	selection      core.UsageSelection
	totals         map[string]core.UsageCounterTotal
}

// usageGroups is Rust's BTreeMap<UsageSelection, BTreeMap<String,
// UsageCounterTotal>>: counter totals per selection, kept in the order
// UsageSelection.Compare defines.
type usageGroups []usageGroup

// entry is the selection's totals, inserted empty when absent (Rust's
// entry(..).or_default()).
func (g *usageGroups) entry(selection core.UsageSelection) map[string]core.UsageCounterTotal {
	index, found := slices.BinarySearchFunc(*g, selection, func(group usageGroup, target core.UsageSelection) int {
		return group.selection.Compare(target)
	})
	if !found {
		*g = slices.Insert(*g, index, usageGroup{selection: selection, totals: map[string]core.UsageCounterTotal{}})
	}
	return (*g)[index].totals
}

// modelTotals is the groups as the summary lists them.
func (g usageGroups) modelTotals() []core.UsageModelTotal {
	totals := make([]core.UsageModelTotal, 0, len(g))
	for _, group := range g {
		totals = append(totals, core.UsageModelTotal{Selection: group.selection, Totals: group.totals})
	}
	return totals
}

// usageAssignment is one entry of attribute's per-selection counter values,
// kept in selection order.
type usageAssignment struct {
	selection core.UsageSelection
	values    map[string]uint64
}

func usageAssignmentEntry(assigned *[]usageAssignment, selection core.UsageSelection) map[string]uint64 {
	index, found := slices.BinarySearchFunc(*assigned, selection, func(entry usageAssignment, target core.UsageSelection) int {
		return entry.selection.Compare(target)
	})
	if !found {
		*assigned = slices.Insert(*assigned, index, usageAssignment{selection: selection, values: map[string]uint64{}})
	}
	return (*assigned)[index].values
}

// attribute attributes each counter once. Partial or inconsistent breakdowns
// retain an unknown remainder instead of assigning it to the configured
// model.
func attribute(usage *core.TokenUsage, selected core.UsageSelection, groups *usageGroups) error {
	values := counters(usage)
	if usage.ProviderDetails == nil || len(usage.ProviderDetails.ModelUsage) == 0 {
		return addCounters(groups.entry(selected), values)
	}
	models := usage.ProviderDetails.ModelUsage
	modelNames := slices.Sorted(maps.Keys(models))
	type part struct {
		model string
		scope core.UsageScope
		count *uint64
	}
	var assigned []usageAssignment
	for _, counter := range slices.Sorted(maps.Keys(values)) {
		total := values[counter]
		parts := make([]part, 0, len(modelNames))
		for _, model := range modelNames {
			report := models[model]
			var count *uint64
			if value, ok := counters(&report)[counter]; ok {
				count = &value
			}
			parts = append(parts, part{model: model, scope: report.Scope, count: count})
		}
		var sum uint64
		valid := true
		for _, part := range parts {
			if part.scope != core.UsageScopeTurn || part.count == nil || sum > math.MaxUint64-*part.count {
				valid = false
				break
			}
			sum += *part.count
		}
		if valid && sum <= total {
			for _, part := range parts {
				model := part.model
				selection := core.UsageSelection{Model: &model}
				if selected.Model != nil && *selected.Model == model {
					selection.Effort = selected.Effort
				}
				usageAssignmentEntry(&assigned, selection)[counter] = *part.count
			}
			if sum < total {
				usageAssignmentEntry(&assigned, core.UsageSelection{})[counter] = total - sum
			}
		} else {
			usageAssignmentEntry(&assigned, core.UsageSelection{})[counter] = total
		}
	}
	for _, assignment := range assigned {
		if err := addCounters(groups.entry(assignment.selection), assignment.values); err != nil {
			return err
		}
	}
	return nil
}

func attributedTurnCostTicksWithModel(usage *core.TokenUsage, selected core.UsageSelection, resolveModel func(*string) *string, overflowMsg string) (*uint64, error) {
	var attributed usageGroups
	if err := attribute(usage, selected, &attributed); err != nil {
		return nil, err
	}
	var sum uint64
	known := len(attributed) > 0
	for _, group := range attributed {
		model := group.selection.Model
		if resolveModel != nil {
			model = resolveModel(model)
		}
		part, err := estimateModelCost(usage, model, group.totals)
		if err != nil {
			return nil, err
		}
		if part == nil {
			known = false
			continue
		}
		if sum > math.MaxUint64-*part {
			return nil, errors.New(overflowMsg)
		}
		sum += *part
	}
	if !known {
		return nil, nil
	}
	return &sum, nil
}

// snapshotBreakdownResolver maps breakdown entries keyed by the recorded launch
// alias to the turn's immutable model_identity snapshot while leaving other
// breakdown models untouched.
func snapshotBreakdownResolver(rawModel, snapshotIdentity *string) func(*string) *string {
	if snapshotIdentity == nil {
		return nil
	}
	resolved := strings.TrimSpace(*snapshotIdentity)
	if resolved == "" || rawModel == nil {
		return nil
	}
	raw := strings.TrimSpace(*rawModel)
	if raw == "" {
		return nil
	}
	return func(model *string) *string {
		if model != nil && strings.EqualFold(strings.TrimSpace(*model), raw) {
			return &resolved
		}
		return model
	}
}

func sessionSummary(connection Queryer, session string, contexts ...UsagePricingContext) (core.UsageSummary, error) {
	var pricing UsagePricingContext
	if len(contexts) > 0 {
		pricing = contexts[0]
	}
	summary := core.UsageSummary{Totals: map[string]core.UsageCounterTotal{}, Valuation: newValuation()}
	var groups usageGroups
	err := func() error {
		rows, err := connection.Query(`SELECT u.completed_ordinal, u.body, s.model, s.effort, s.profile, s.model_identity, s.harness_kind FROM `+tokenUsageRows+` u
        LEFT JOIN session_turn_selections s USING(session_id, command_id) WHERE u.session_id=?1 ORDER BY u.completed_ordinal`, session)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var ordinal uint64
			var body string
			var identity, profile, harness *string
			var selection core.UsageSelection
			if err := rows.Scan(&ordinal, &body, &selection.Model, &selection.Effort, &profile, &identity, &harness); err != nil {
				return err
			}
			turn, err := deserializeTurnOutcome(body)
			if err != nil {
				return err
			}
			summary.Coverage.RecordedTurns++
			usage := turn.Usage
			switch {
			case usage != nil && usage.Scope == core.UsageScopeTurn:
				value, err := addFullTurn(&summary, pricing, usage, selection, pricing.compatibleProfile(profile, harness), identity)
				if err != nil {
					return err
				}
				for _, group := range value.groups {
					if err := mergeTotals(groups.entry(group.selection), group.totals); err != nil {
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
		return core.UsageSummary{}, err
	}

	legacy := map[string]struct{}{}
	err = func() error {
		rows, err := connection.Query(`SELECT command_id, started_at_ms FROM session_turn_selections s
        WHERE session_id=?1 AND NOT EXISTS(SELECT 1 FROM `+tokenUsageRows+` u WHERE u.session_id=s.session_id AND u.command_id=s.command_id)`, session)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var command string
			var startedAtMs *int64
			if err := rows.Scan(&command, &startedAtMs); err != nil {
				return err
			}
			if startedAtMs != nil {
				summary.Coverage.UnfinishedTurns++
			} else {
				legacy[command] = struct{}{}
			}
		}
		return rows.Err()
	}()
	if err != nil {
		return core.UsageSummary{}, err
	}
	if len(legacy) != 0 {
		var active *string
		err := connection.QueryRow("SELECT COALESCE(json_extract(active_turn_json, '$.steered_into'), json_extract(active_turn_json, '$.command_id')) FROM materialized_sessions WHERE session_id=?1",
			session).Scan(&active)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return core.UsageSummary{}, err
		}
		if active != nil {
			if _, ok := legacy[*active]; ok {
				delete(legacy, *active)
				summary.Coverage.UnfinishedTurns++
			}
		}
	}
	if len(legacy) != 0 {
		err := func() error {
			rows, err := connection.Query(`SELECT json_extract(body, '$.data.turn.command_id') FROM api_events
            WHERE session_id=?1 AND json_extract(body, '$.type')='turn_started'
              AND json_extract(body, '$.data.turn.steered_into') IS NOT NULL`, session)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var command string
				if err := rows.Scan(&command); err != nil {
					return err
				}
				delete(legacy, command)
			}
			return rows.Err()
		}()
		if err != nil {
			return core.UsageSummary{}, err
		}
	}
	summary.Coverage.UnfinishedTurns += uint64(len(legacy))
	summary.Valuation.CostSources.IncompleteReportTurns = summary.Coverage.RecordedTurns - summary.Coverage.FullTurnReports
	summary.ByModel = groups.modelTotals()
	cost, err := environmentOptionalString(connection, "SELECT body FROM session_provider_cost WHERE session_id=?1", session)
	if err != nil {
		return core.UsageSummary{}, err
	}
	if cost != nil {
		var providerCost core.ProviderCost
		if err := json.Unmarshal([]byte(*cost), &providerCost); err != nil {
			return core.UsageSummary{}, err
		}
		summary.ProviderSessionCost = &providerCost
	}
	return summary, nil
}

func LoadUsageTree(parent string) (*core.UsageTree, error) {
	return loadUsageTreeFrom(DatabasePath(), parent)
}

func LoadUsageTreeWithPricing(ctx context.Context, parent string, pricing UsagePricingContext) (*core.UsageTree, error) {
	return loadUsageTreeFromContext(ctx, DatabasePath(), parent, pricing)
}

func loadUsageTreeFrom(path, parent string, contexts ...UsagePricingContext) (*core.UsageTree, error) {
	return loadUsageTreeFromContext(context.Background(), path, parent, contexts...)
}

func loadUsageTreeFromContext(ctx context.Context, path, parent string, contexts ...UsagePricingContext) (*core.UsageTree, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var pricing UsagePricingContext
	if len(contexts) > 0 {
		pricing = contexts[0]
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
	return UsageTreeIn(ctx, tx.WithContext(ctx), parent, pricing)
}

// UsageTreeIn prices all descendants in the caller's read snapshot.
func UsageTreeIn(ctx context.Context, query Queryer, parent string, pricing UsagePricingContext) (*core.UsageTree, error) {
	exists, err := contextExists(query, parent)
	if err != nil || !exists {
		return nil, err
	}
	type identity struct {
		sessionID       string
		parentSessionID *string
		taskName        *string
		present         bool
	}
	var identities []identity
	err = func() error {
		rows, err := query.Query(`WITH RECURSIVE tree(id) AS (
        SELECT ?1 UNION SELECT a.child_session_id FROM subagent_accounting a JOIN tree t ON a.parent_session_id=t.id)
        SELECT t.id, a.parent_session_id, a.task_name, EXISTS(SELECT 1 FROM sessions s WHERE s.session_id=t.id)
        FROM tree t LEFT JOIN subagent_accounting a ON a.child_session_id=t.id ORDER BY t.id`, parent)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row identity
			if err := rows.Scan(&row.sessionID, &row.parentSessionID, &row.taskName, &row.present); err != nil {
				return err
			}
			identities = append(identities, row)
		}
		return rows.Err()
	}()
	if err != nil {
		return nil, err
	}
	summary := core.UsageSummary{Totals: map[string]core.UsageCounterTotal{}}
	var groups usageGroups
	sessions := make([]core.UsageTreeSession, 0, len(identities))
	for _, member := range identities {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		memberSummary, err := sessionSummary(query, member.sessionID, pricing)
		if err != nil {
			return nil, err
		}
		if err := mergeSummary(&summary, &memberSummary); err != nil {
			return nil, err
		}
		for _, group := range memberSummary.ByModel {
			if err := mergeTotals(groups.entry(group.Selection), group.Totals); err != nil {
				return nil, err
			}
		}
		sessions = append(sessions, core.UsageTreeSession{
			SessionID:                 member.sessionID,
			ParentSessionID:           member.parentSessionID,
			TaskName:                  member.taskName,
			OperationalSessionPresent: member.present,
			Summary:                   memberSummary,
		})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	summary.ByModel = groups.modelTotals()
	return &core.UsageTree{ParentSessionID: parent, Sessions: sessions, Summary: summary}, nil
}

// mergeTotals adds source's totals into target, which must not be nil.
func mergeTotals(target, source map[string]core.UsageCounterTotal) error {
	for _, name := range slices.Sorted(maps.Keys(source)) {
		value := source[name]
		total := target[name]
		if total.Tokens > math.MaxUint64-value.Tokens {
			return errors.New("usage tree token overflow")
		}
		if total.ReportedTurns > math.MaxUint64-value.ReportedTurns {
			return errors.New("usage tree turn overflow")
		}
		total.Tokens += value.Tokens
		total.ReportedTurns += value.ReportedTurns
		target[name] = total
	}
	return nil
}

func mergeSummary(target, source *core.UsageSummary) error {
	if target.Totals == nil {
		target.Totals = map[string]core.UsageCounterTotal{}
	}
	if err := mergeTotals(target.Totals, source.Totals); err != nil {
		return err
	}
	if target.TurnCostUsdTicks > math.MaxUint64-source.TurnCostUsdTicks {
		return errors.New("usage tree cost overflow")
	}
	target.TurnCostUsdTicks += source.TurnCostUsdTicks
	a, b := &target.Coverage, &source.Coverage
	for _, pair := range []struct {
		target *uint64
		value  uint64
	}{
		{&a.RecordedTurns, b.RecordedTurns},
		{&a.FullTurnReports, b.FullTurnReports},
		{&a.LastRequestReports, b.LastRequestReports},
		{&a.UnspecifiedReports, b.UnspecifiedReports},
		{&a.MissingReports, b.MissingReports},
		{&a.UnfinishedTurns, b.UnfinishedTurns},
		{&a.ProviderCostTurns, b.ProviderCostTurns},
		{&a.EstimatedCostTurns, b.EstimatedCostTurns},
		{&a.MissingCostTurns, b.MissingCostTurns},
	} {
		if *pair.target > math.MaxUint64-pair.value {
			return errors.New("usage coverage overflow")
		}
		*pair.target += pair.value
	}
	if source.Valuation != nil {
		if target.Valuation == nil {
			target.Valuation = newValuation()
		}
		a, b := &target.Valuation.CostSources, &source.Valuation.CostSources
		x, y := &target.Valuation.Assumptions, &source.Valuation.Assumptions
		for _, pair := range []struct {
			dst   *uint64
			value uint64
		}{
			{&a.PartialProviderCostTurns, b.PartialProviderCostTurns}, {&a.IncompleteReportTurns, b.IncompleteReportTurns}, {&x.UsageBilledTurns, y.UsageBilledTurns},
			{&a.ProviderUsdTicks, b.ProviderUsdTicks}, {&a.EstimatedUsdTicks, b.EstimatedUsdTicks},
			{&a.ProviderTurns, b.ProviderTurns}, {&a.EstimatedTurns, b.EstimatedTurns}, {&a.MissingCostTurns, b.MissingCostTurns},
			{&x.SubscriptionAPIEquivalentTurns, y.SubscriptionAPIEquivalentTurns}, {&x.BillingUnknownTurns, y.BillingUnknownTurns},
			{&x.CatalogAliasRepricedTurns, y.CatalogAliasRepricedTurns}, {&x.RequestedModelFallbackTurns, y.RequestedModelFallbackTurns},
		} {
			if *pair.dst > math.MaxUint64-pair.value {
				return errors.New("usage valuation overflow")
			}
			*pair.dst += pair.value
		}
		x.SubscriptionProfiles = append(x.SubscriptionProfiles, y.SubscriptionProfiles...)
		slices.Sort(x.SubscriptionProfiles)
		x.SubscriptionProfiles = slices.Compact(x.SubscriptionProfiles)
	}
	return nil
}

// RecentPlacementRow is one durable session placement loaded from SQLite for
// quota reservation accounting.
type RecentPlacementRow struct {
	SessionID             string
	ProfileID             string
	Category              string
	Harness               *core.HarnessKind
	Model                 *string
	Effort                *string
	CreatedAtEpochSeconds int64
}

// CategoryBurnObservation is locally observed category burn statistics from
// completed sessions.
type CategoryBurnObservation struct {
	MeanAPIUsd       float64
	P90DurationHours float64
	SampleCount      int
}

var observedCategories = []string{
	"straightforward",
	"subtle",
	"reviewer",
	"brief_writer",
	"oracle",
	"orchestrator",
	"primary",
}

// CanonicalObservedCategory is the observed category a recorded category
// counts toward, matched case-insensitively after trimming; `supervisor`
// counts as `orchestrator`.
func CanonicalObservedCategory(category string) (string, bool) {
	category = strings.TrimSpace(category)
	if githubASCIIEqualFold(category, "supervisor") {
		return "orchestrator", true
	}
	for _, observed := range observedCategories {
		if githubASCIIEqualFold(observed, category) {
			return observed, true
		}
	}
	return "", false
}

// usageASCIILower is Rust's `str::to_ascii_lowercase`.
func usageASCIILower(value string) string {
	out := []byte(value)
	for i, b := range out {
		if 'A' <= b && b <= 'Z' {
			out[i] = b + 'a' - 'A'
		}
	}
	return string(out)
}

// CellCostKey is one (category, harness, model, effort) cell. It is
// comparable so it can key a Go map; an empty Harness is a legacy unscoped
// cell, and Effort with HasEffort false is Rust's `None`.
type CellCostKey struct {
	Category  string
	Harness   core.HarnessKind
	Model     string
	Effort    string
	HasEffort bool
}

// NewCellCostKey builds a legacy unscoped key from an optional effort.
func NewCellCostKey(category, model string, effort *string) CellCostKey {
	return NewHarnessCellCostKey(category, "", model, effort)
}

// NewHarnessCellCostKey builds a harness-scoped key from an optional effort.
func NewHarnessCellCostKey(category string, harness core.HarnessKind, model string, effort *string) CellCostKey {
	key := CellCostKey{Category: category, Harness: harness, Model: model}
	if effort != nil {
		key.Effort, key.HasEffort = *effort, true
	}
	return key
}

// EffortOption is the key's effort, nil when it has none.
func (k CellCostKey) EffortOption() *string {
	if !k.HasEffort {
		return nil
	}
	effort := k.Effort
	return &effort
}

// Compare orders keys as Rust's derived Ord does (a missing effort first).
func (k CellCostKey) Compare(other CellCostKey) int {
	return cmp.Or(
		cmp.Compare(k.Category, other.Category),
		cmp.Compare(k.Harness, other.Harness),
		cmp.Compare(k.Model, other.Model),
		usageCompareBool(k.HasEffort, other.HasEffort),
		cmp.Compare(k.Effort, other.Effort),
	)
}

func usageCompareBool(left, right bool) int {
	switch {
	case left == right:
		return 0
	case !left:
		return -1
	}
	return 1
}

type CellCostObservation struct {
	TotalAPIUsd float64
	SampleCount int
}

func turnCostTicks(usage *core.TokenUsage, model *string, resolveModel func(*string) *string) (*uint64, error) {
	if usage.Scope != core.UsageScopeTurn {
		return nil, nil
	}
	if usage.ProviderDetails != nil && usage.ProviderDetails.Cost != nil && !usage.ProviderDetails.Cost.IsPartial {
		ticks := usage.ProviderDetails.Cost.UsdTicks
		return &ticks, nil
	}
	var selection core.UsageSelection
	if model != nil {
		owned := *model
		selection.Model = &owned
	}
	return attributedTurnCostTicksWithModel(usage, selection, resolveModel, "turn cost overflow")
}

func LoadCellCostObservations(maxPerCell int) (map[CellCostKey]CellCostObservation, error) {
	return LoadCellCostObservationsFrom(DatabasePath(), maxPerCell)
}

func LoadCellCostObservationsFrom(path string, maxPerCell int) (map[CellCostKey]CellCostObservation, error) {
	if maxPerCell == 0 {
		return map[CellCostKey]CellCostObservation{}, nil
	}
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return cellCostObservations(connection, maxPerCell)
}

func cellCostObservations(connection Queryer, maxPerCell int) (map[CellCostKey]CellCostObservation, error) {
	sessions, err := environmentTextRows(connection, 1, `WITH categorized AS MATERIALIZED (
            SELECT DISTINCT session_id FROM session_turn_selections WHERE category IS NOT NULL
         )
         SELECT c.session_id FROM categorized c
         LEFT JOIN sessions s ON s.session_id = c.session_id
         JOIN session_contexts sc ON sc.session_id = c.session_id
         WHERE s.session_id IS NULL OR s.state IN ('stopped', 'error', 'lost')
         ORDER BY sc.created_at DESC, c.session_id DESC`)
	if err != nil {
		return nil, err
	}
	results := map[CellCostKey]CellCostObservation{}
nextSession:
	for _, session := range sessions {
		sessionID := session[0]
		categories := map[string]bool{}
		models := map[string]bool{}
		snapshottedRawAliases := map[string]bool{}
		efforts := map[string]bool{}
		var sessionHarness *core.HarnessKind
		harnessUnknown := false
		err := func() error {
			rows, err := connection.Query("SELECT category, model, model_identity, effort, harness_kind FROM session_turn_selections WHERE session_id = ?1", sessionID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var category, rawModel, modelIdentity, effort, harnessText *string
				if err := rows.Scan(&category, &rawModel, &modelIdentity, &effort, &harnessText); err != nil {
					return err
				}
				if harnessText == nil {
					harnessUnknown = true
				} else if harness, err := core.ParseHarnessKind(*harnessText); err != nil {
					harnessUnknown = true
				} else if sessionHarness != nil && *sessionHarness != harness {
					harnessUnknown = true
				} else {
					sessionHarness = &harness
				}
				if category != nil {
					if canonical, ok := CanonicalObservedCategory(*category); ok {
						categories[canonical] = true
					}
				}
				effectiveModel := rawModel
				if modelIdentity != nil && strings.TrimSpace(*modelIdentity) != "" {
					effectiveModel = modelIdentity
					if rawModel != nil {
						if raw := strings.TrimSpace(*rawModel); raw != "" {
							snapshottedRawAliases[usageASCIILower(raw)] = true
						}
					}
				}
				if effectiveModel != nil && sessionHarness != nil && !harnessUnknown {
					launchModel := strings.TrimSpace(*effectiveModel)
					if normalized := core.UsagePricingNormalizeModel(launchModel); normalized != "" {
						models[normalized] = true
					}
				}
				if effort != nil {
					if trimmed := strings.TrimSpace(*effort); trimmed != "" {
						efforts[usageASCIILower(trimmed)] = true
					}
				}
			}
			return rows.Err()
		}()
		if err != nil {
			return nil, err
		}
		if sessionHarness == nil || harnessUnknown || len(categories) == 0 || len(models) != 1 || len(efforts) > 1 {
			continue
		}
		var model string
		for normalized := range models {
			model = normalized
		}
		var effort *string
		for value := range efforts {
			effort = &value
		}
		var needingKeys []CellCostKey
		for _, category := range slices.Sorted(maps.Keys(categories)) {
			key := NewHarnessCellCostKey(category, *sessionHarness, model, effort)
			if observation, ok := results[key]; !ok || observation.SampleCount < maxPerCell {
				needingKeys = append(needingKeys, key)
			}
		}
		if len(needingKeys) == 0 {
			continue
		}

		bodies, err := environmentTextRows(connection, 1, "SELECT body FROM "+tokenUsageRows+" WHERE session_id = ?1", sessionID)
		if err != nil {
			return nil, err
		}
		var sessionTicks *uint64
		for _, body := range bodies {
			var outcome core.ApiTurnOutcome
			if json.Unmarshal([]byte(body[0]), &outcome) != nil {
				continue nextSession
			}
			if outcome.Usage == nil {
				if outcome.Outcome.Kind == core.TurnResultKindCompleted {
					continue nextSession
				}
				// A quota interruption can have no usage of its own.
				continue
			}
			var resolveBreakdown func(*string) *string
			if len(snapshottedRawAliases) > 0 {
				resolveBreakdown = func(breakdownModel *string) *string {
					if breakdownModel != nil && snapshottedRawAliases[usageASCIILower(strings.TrimSpace(*breakdownModel))] {
						return &model
					}
					return breakdownModel
				}
			}
			ticks, err := turnCostTicks(outcome.Usage, &model, resolveBreakdown)
			if err != nil || ticks == nil {
				continue nextSession
			}
			total := uint64(0)
			if sessionTicks != nil {
				total = *sessionTicks
			}
			if total > math.MaxUint64-*ticks {
				total = math.MaxUint64
			} else {
				total += *ticks
			}
			sessionTicks = &total
		}
		if sessionTicks != nil {
			sessionUsd := float64(*sessionTicks) / float64(core.UsdTicksPerDollar)
			for _, key := range needingKeys {
				entry := results[key]
				entry.TotalAPIUsd += sessionUsd
				entry.SampleCount++
				results[key] = entry
			}
		}
	}
	return results, nil
}

// LoadRecentPlacementsSince loads session placements created at or after
// sinceEpochSeconds from sessions + session_contexts + subagent_accounting.
func LoadRecentPlacementsSince(sinceEpochSeconds int64) ([]RecentPlacementRow, error) {
	return LoadRecentPlacementsSinceFrom(DatabasePath(), sinceEpochSeconds)
}

func LoadRecentPlacementsSinceFrom(path string, sinceEpochSeconds int64) ([]RecentPlacementRow, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return recentPlacementsSince(connection, sinceEpochSeconds)
}

// chronoTimestampBounds are the first and last whole seconds chrono's
// DateTime::from_timestamp accepts (-262143-01-01 through
// +262142-12-31T23:59:59).
const (
	chronoMinTimestamp int64 = -8_334_601_228_800
	chronoMaxTimestamp int64 = 8_210_266_876_799
)

// usageRFC3339Seconds is chrono's DateTime::from_timestamp(seconds, 0),
// falling back to the epoch outside its range, written with
// to_rfc3339_opts(SecondsFormat::Secs, true).
func usageRFC3339Seconds(seconds int64) string {
	if seconds < chronoMinTimestamp || seconds > chronoMaxTimestamp {
		seconds = 0
	}
	t := time.Unix(seconds, 0).UTC()
	return core.FormatChronoYear(t.Year()) + t.Format("-01-02T15:04:05Z")
}

func recentPlacementsSince(connection Queryer, sinceEpochSeconds int64) ([]RecentPlacementRow, error) {
	type placementRow struct {
		sessionID, profileID, category, createdAt string
		harnessText, model, effort                *string
	}
	var rows []placementRow
	err := func() error {
		result, err := connection.Query(`SELECT
            sc.session_id,
            COALESCE(s.last_profile, sc.profile_id),
            COALESCE(sa.category, 'primary'),
            sc.created_at,
            sts.harness_kind,
            COALESCE(sts.model_identity, sts.model),
            sts.effort
         FROM session_contexts sc
         LEFT JOIN sessions s ON s.session_id = sc.session_id
         LEFT JOIN subagent_accounting sa ON sa.child_session_id = sc.session_id
         LEFT JOIN session_turn_selections sts ON sts.rowid = (
             SELECT rowid FROM session_turn_selections
             WHERE session_id = sc.session_id AND model IS NOT NULL
             ORDER BY rowid DESC LIMIT 1
         )
         WHERE sc.created_at >= ?1
           AND COALESCE(s.last_profile, sc.profile_id) IS NOT NULL
         ORDER BY sc.created_at ASC`, usageRFC3339Seconds(sinceEpochSeconds))
		if err != nil {
			return err
		}
		defer result.Close()
		for result.Next() {
			var row placementRow
			if err := result.Scan(&row.sessionID, &row.profileID, &row.category, &row.createdAt, &row.harnessText, &row.model, &row.effort); err != nil {
				return err
			}
			rows = append(rows, row)
		}
		return result.Err()
	}()
	if err != nil {
		return nil, err
	}
	placements := make([]RecentPlacementRow, 0, len(rows))
	for _, row := range rows {
		parsed, ok := core.ParseChronoRFC3339(row.createdAt)
		if !ok {
			continue
		}
		if timestamp := parsed.Unix(); timestamp >= sinceEpochSeconds {
			var harness *core.HarnessKind
			if row.harnessText != nil {
				if parsedHarness, err := core.ParseHarnessKind(*row.harnessText); err == nil {
					harness = &parsedHarness
				}
			}
			placements = append(placements, RecentPlacementRow{
				SessionID:             row.sessionID,
				ProfileID:             row.profileID,
				Category:              row.category,
				Harness:               harness,
				Model:                 row.model,
				Effort:                row.effort,
				CreatedAtEpochSeconds: timestamp,
			})
		}
	}
	return placements, nil
}

// HourlyRoleDemandBucket is one hour of completed-turn demand for one role on
// one profile and model, aggregated from tokenUsageRows for weekly
// cross-role reserve planning.
type HourlyRoleDemandBucket struct {
	HourStartMs int64
	// ProfileID is the turn's profile: `COALESCE(s.profile,
	// sess.last_profile)`, so a turn whose selection predates the profile
	// column still attributes to the session's last profile. Nil when both
	// are missing.
	ProfileID *string
	Harness   *core.HarnessKind
	Role      string
	Model     *string
	// ModelIdentity is the immutable turn-start model identity snapshotted
	// from session_turn_selections.model_identity, or nil for pre-upgrade and
	// unresolved turns. When set, callers must treat it as authoritative
	// rather than re-resolving it through live model discovery catalogs.
	ModelIdentity *string
	Effort        *string
	// PinnedSessionID is populated only for `primary` and `orchestrator`
	// turns so active legacy-pinned sessions can be partitioned at solve time
	// without inflating ephemeral child bucket cardinality.
	PinnedSessionID *string
	PricedUsd       float64
	PricedTurns     uint64
	UnpricedTurns   uint64
}

// hourlyRoleDemandSQL matches the expression indexed by
// `session_turn_usage_completed_time` (migration 125) and
// `session_quiet_turn_usage_completed_time` exactly so the time window reads
// as an index range scan.
const hourlyRoleDemandSQL = `SELECT u.session_id, u.body, s.model, s.model_identity, s.effort, s.harness_kind,
            COALESCE(s.profile, sess.last_profile), COALESCE(s.category, a.category),
            a.kind, a.child_session_id IS NOT NULL
    FROM ` + tokenUsageRows + ` u
    LEFT JOIN session_turn_selections s USING(session_id, command_id)
    LEFT JOIN subagent_accounting a ON a.child_session_id=u.session_id
    LEFT JOIN sessions sess ON sess.session_id=u.session_id
    WHERE json_extract(u.body, '$.completed_at_ms') >= ?1
    AND json_extract(u.body, '$.completed_at_ms') <= ?2`

// hourlyDemandRole is the canonical demand role of one completed turn,
// mirroring the usage report's category-first precedence and
// CanonicalObservedCategory's spelling. A child with no known category or
// kind is a `subagent`; a root session's turn is `primary`.
func hourlyDemandRole(isChild bool, category, kind *string) string {
	if category != nil {
		if role, ok := CanonicalObservedCategory(*category); ok {
			return role
		}
	}
	if !isChild {
		return "primary"
	}
	if kind != nil {
		switch *kind {
		case "oracle":
			return "oracle"
		case "reviewer":
			return "reviewer"
		}
	}
	return "subagent"
}

// LoadHourlyRoleDemandBuckets loads every completed turn in [sinceMs,
// untilMs], aggregated into hourly role demand buckets by (hour, profile,
// harness, role, model, effort, pinned session id).
func LoadHourlyRoleDemandBuckets(sinceMs, untilMs int64, catalogs core.ModelCatalogs) ([]HourlyRoleDemandBucket, error) {
	return LoadHourlyRoleDemandBucketsFrom(DatabasePath(), sinceMs, untilMs, catalogs)
}

func LoadHourlyRoleDemandBucketsFrom(path string, sinceMs, untilMs int64, catalogs core.ModelCatalogs) ([]HourlyRoleDemandBucket, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return hourlyRoleDemandBuckets(connection, sinceMs, untilMs, catalogs)
}

// hourlyDemandKey is the (hour, profile, harness, role, model, effort,
// pinned session) tuple key; the Has fields false are Rust's `None`.
type hourlyDemandKey struct {
	hourStartMs      int64
	profileID        string
	hasProfile       bool
	harness          core.HarnessKind
	hasHarness       bool
	role             string
	model            string
	hasModel         bool
	modelIdentity    string
	hasModelIdentity bool
	effort           string
	hasEffort        bool
	pinned           string
	hasPinned        bool
}

func usageOptionalKey(value *string) (string, bool) {
	if value == nil {
		return "", false
	}
	return *value, true
}

func usageOptionalValue(value string, present bool) *string {
	if !present {
		return nil
	}
	return &value
}

func usageOptionalHarnessValue(value core.HarnessKind, present bool) *core.HarnessKind {
	if !present {
		return nil
	}
	return &value
}

// compare orders keys as Rust's tuple Ord does (`None` first).
func (k hourlyDemandKey) compare(other hourlyDemandKey) int {
	return cmp.Or(
		cmp.Compare(k.hourStartMs, other.hourStartMs),
		usageCompareBool(k.hasProfile, other.hasProfile),
		cmp.Compare(k.profileID, other.profileID),
		usageCompareBool(k.hasHarness, other.hasHarness),
		cmp.Compare(k.harness, other.harness),
		cmp.Compare(k.role, other.role),
		usageCompareBool(k.hasModel, other.hasModel),
		cmp.Compare(k.model, other.model),
		usageCompareBool(k.hasModelIdentity, other.hasModelIdentity),
		cmp.Compare(k.modelIdentity, other.modelIdentity),
		usageCompareBool(k.hasEffort, other.hasEffort),
		cmp.Compare(k.effort, other.effort),
		usageCompareBool(k.hasPinned, other.hasPinned),
		cmp.Compare(k.pinned, other.pinned),
	)
}

func hourlyRoleDemandBuckets(connection Queryer, sinceMs, untilMs int64, catalogs core.ModelCatalogs) ([]HourlyRoleDemandBucket, error) {
	type accum struct {
		pricedTicks   uint64
		pricedTurns   uint64
		unpricedTurns uint64
	}
	type demandRow struct {
		sessionID, body string
		selection       core.UsageSelection
		modelIdentity   *string
		harnessText     *string
		profileID       *string
		category, kind  *string
		isChild         bool
	}
	buckets := map[hourlyDemandKey]*accum{}
	pricedModel := func(profileID *string, model *string) *string {
		if model == nil {
			return nil
		}
		priced := catalogs.PricedModel(profileID, *model)
		return &priced
	}
	rows, err := connection.Query(hourlyRoleDemandSQL, sinceMs, untilMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row demandRow
		if err := rows.Scan(&row.sessionID, &row.body, &row.selection.Model, &row.modelIdentity, &row.selection.Effort, &row.harnessText,
			&row.profileID, &row.category, &row.kind, &row.isChild); err != nil {
			return nil, err
		}
		turn, err := deserializeTurnOutcome(row.body)
		if err != nil {
			return nil, err
		}
		role := hourlyDemandRole(row.isChild, row.category, row.kind)
		key := hourlyDemandKey{hourStartMs: core.HourStartMs(turn.CompletedAtMs), role: role}
		key.profileID, key.hasProfile = usageOptionalKey(row.profileID)
		if row.harnessText != nil {
			if harness, err := core.ParseHarnessKind(*row.harnessText); err == nil {
				key.harness, key.hasHarness = harness, true
			}
		}
		hasSnapshot := row.modelIdentity != nil && strings.TrimSpace(*row.modelIdentity) != ""
		var resolved *string
		if hasSnapshot {
			trimmed := strings.TrimSpace(*row.modelIdentity)
			resolved = &trimmed
			key.modelIdentity, key.hasModelIdentity = trimmed, true
		} else {
			resolved = pricedModel(row.profileID, row.selection.Model)
		}
		key.model, key.hasModel = usageOptionalKey(resolved)
		key.effort, key.hasEffort = usageOptionalKey(row.selection.Effort)
		if role == "primary" || role == "orchestrator" {
			key.pinned, key.hasPinned = row.sessionID, true
		}
		bucket, ok := buckets[key]
		if !ok {
			bucket = &accum{}
			buckets[key] = bucket
		}
		var priced *uint64
		if usage := turn.Usage; usage != nil && usage.Scope == core.UsageScopeTurn {
			selection := row.selection
			selection.Model = resolved
			var resolveBreakdown func(*string) *string
			if hasSnapshot {
				resolveBreakdown = snapshotBreakdownResolver(row.selection.Model, resolved)
			} else {
				resolveBreakdown = func(model *string) *string { return pricedModel(row.profileID, model) }
			}
			sum, err := attributedTurnCostTicksWithModel(usage, selection, resolveBreakdown, "hourly demand cost overflow")
			if err != nil {
				return nil, err
			}
			priced = sum
		}
		if priced != nil {
			if bucket.pricedTicks > math.MaxUint64-*priced {
				return nil, errors.New("hourly demand cost overflow")
			}
			bucket.pricedTicks += *priced
			bucket.pricedTurns++
		} else {
			bucket.unpricedTurns++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	keys := slices.SortedFunc(maps.Keys(buckets), hourlyDemandKey.compare)
	result := make([]HourlyRoleDemandBucket, 0, len(keys))
	for _, key := range keys {
		bucket := buckets[key]
		result = append(result, HourlyRoleDemandBucket{
			HourStartMs:     key.hourStartMs,
			ProfileID:       usageOptionalValue(key.profileID, key.hasProfile),
			Harness:         usageOptionalHarnessValue(key.harness, key.hasHarness),
			Role:            key.role,
			Model:           usageOptionalValue(key.model, key.hasModel),
			ModelIdentity:   usageOptionalValue(key.modelIdentity, key.hasModelIdentity),
			Effort:          usageOptionalValue(key.effort, key.hasEffort),
			PinnedSessionID: usageOptionalValue(key.pinned, key.hasPinned),
			PricedUsd:       float64(bucket.pricedTicks) / float64(core.UsdTicksPerDollar),
			PricedTurns:     bucket.pricedTurns,
			UnpricedTurns:   bucket.unpricedTurns,
		})
	}
	return result, nil
}

// LoadCategoryBurnObservations is the bounded query for local category burn
// switchover (N >= minSamples). Intended for lazy startup / hourly background
// refresh, never hot paths.
func LoadCategoryBurnObservations(minSamples, maxPerCategory int) (map[string]CategoryBurnObservation, error) {
	return LoadCategoryBurnObservationsFrom(DatabasePath(), minSamples, maxPerCategory)
}

func LoadCategoryBurnObservationsFrom(path string, minSamples, maxPerCategory int) (map[string]CategoryBurnObservation, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	return categoryBurnObservations(connection, minSamples, maxPerCategory)
}

func categoryBurnObservations(connection Queryer, minSamples, maxPerCategory int) (map[string]CategoryBurnObservation, error) {
	results := map[string]CategoryBurnObservation{}
	limit := int64(maxPerCategory)
	for _, category := range observedCategories {
		sessions, err := environmentTextRows(connection, 3, `SELECT s.session_id, sc.created_at, s.updated_at
         FROM sessions s
         JOIN session_contexts sc ON sc.session_id = s.session_id
         WHERE s.state IN ('stopped', 'error', 'lost')
           AND EXISTS (
               SELECT 1 FROM session_turn_selections sts
               WHERE sts.session_id = s.session_id
                 AND (sts.category = ?1 OR (?1 = 'orchestrator' AND sts.category = 'supervisor'))
           )
         ORDER BY sc.created_at DESC
         LIMIT ?2`, category, limit)
		if err != nil {
			return nil, err
		}
		if len(sessions) < minSamples {
			continue
		}
		usdSamples := make([]float64, 0, len(sessions))
		durationHours := make([]float64, 0, len(sessions))
		for _, session := range sessions {
			sessionID, createdAt, updatedAt := session[0], session[1], session[2]
			start, startOK := core.ParseChronoRFC3339(createdAt)
			end, endOK := core.ParseChronoRFC3339(updatedAt)
			if startOK && endOK {
				seconds := max(core.SaturatingSubInt64(end.Unix(), start.Unix()), 60)
				durationHours = append(durationHours, float64(seconds)/3600.0)
			}
			type turnRow struct {
				body          string
				model         *string
				modelIdentity *string
			}
			var turns []turnRow
			err := func() error {
				rows, err := connection.Query(`SELECT u.body, sts.model, sts.model_identity
         FROM `+tokenUsageRows+` u
         LEFT JOIN session_turn_selections sts
           ON sts.session_id = u.session_id AND sts.command_id = u.command_id
         WHERE u.session_id = ?1`, sessionID)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var row turnRow
					if err := rows.Scan(&row.body, &row.model, &row.modelIdentity); err != nil {
						return err
					}
					turns = append(turns, row)
				}
				return rows.Err()
			}()
			if err != nil {
				return nil, err
			}
			var sessionTicks uint64
			hasCost := false
			for _, turn := range turns {
				var outcome core.ApiTurnOutcome
				if json.Unmarshal([]byte(turn.body), &outcome) != nil {
					continue
				}
				if usage := outcome.Usage; usage != nil {
					effective := turn.model
					if turn.modelIdentity != nil && strings.TrimSpace(*turn.modelIdentity) != "" {
						trimmed := strings.TrimSpace(*turn.modelIdentity)
						effective = &trimmed
					}
					if estimate, err := turnCostTicks(usage, effective, snapshotBreakdownResolver(turn.model, turn.modelIdentity)); err == nil && estimate != nil {
						if sessionTicks > math.MaxUint64-*estimate {
							sessionTicks = math.MaxUint64
						} else {
							sessionTicks += *estimate
						}
						hasCost = true
					}
				}
			}
			if hasCost {
				usdSamples = append(usdSamples, float64(sessionTicks)/float64(core.UsdTicksPerDollar))
			}
		}
		if len(usdSamples) >= minSamples && len(durationHours) >= minSamples {
			var sum float64
			for _, sample := range usdSamples {
				sum += sample
			}
			slices.Sort(durationHours)
			p90 := int(math.Ceil(float64(float64(len(durationHours))*0.90))) - 1
			p90 = min(max(p90, 0), len(durationHours)-1)
			results[category] = CategoryBurnObservation{
				MeanAPIUsd:       sum / float64(len(usdSamples)),
				P90DurationHours: durationHours[p90],
				SampleCount:      min(len(usdSamples), len(durationHours)),
			}
		}
	}
	return results, nil
}
