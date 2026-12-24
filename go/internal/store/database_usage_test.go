// Port of the tests in mj-store/src/database/usage.rs.

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// usageCompleted is a completed turn that reported input tokens.
func usageCompleted(t testing.TB, command string, ordinal, input uint64) core.MaterializedTurnOutcome {
	t.Helper()
	var turn core.MaterializedTurnOutcome
	text := fmt.Sprintf(`{"command_id":%q,"completed_ordinal":%d,"completed_at_ms":100,
            "outcome":{"kind":"completed","stop_reason":"EndTurn"},
            "usage":{"scope":"turn","total_tokens":%d,"input_tokens":%d,"output_tokens":10}}`,
		command, ordinal, input+10, input)
	if err := json.Unmarshal([]byte(text), &turn); err != nil {
		t.Fatal(err)
	}
	return turn
}

// usageConfiguration is a projected configuration choosing model and
// effort.
func usageConfiguration(t testing.TB, values map[string]string) *core.SessionConfiguration {
	t.Helper()
	encoded, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	var configuration core.SessionConfiguration
	if err := json.Unmarshal(encoded, &configuration); err != nil {
		t.Fatal(err)
	}
	return &configuration
}

// usageActiveTurn is Some(Some(turn)), a turn that started.
func usageActiveTurn(command string, position uint64) **core.MaterializedTurn {
	turn := &core.MaterializedTurn{CommandID: command, TurnStartPosition: position, StartedAtMs: int64(position)}
	return &turn
}

// usageClearedTurn is Some(None), a turn that ended.
func usageClearedTurn() **core.MaterializedTurn {
	var turn *core.MaterializedTurn
	return &turn
}

// usageApplyEvents applies mutations to sessionID's projection as events
// 1, 2, ..., chained by their digests.
func usageApplyEvents(t testing.TB, path, sessionID string, events []core.MaterializedSessionMutation) {
	t.Helper()
	if _, err := applyProjectionPageTest(path, sessionID, func(page *ProjectionPage) (struct{}, error) {
		for i := range events {
			if _, err := page.Apply(uint64(i)+1, fmt.Sprintf("%064x", i), fmt.Sprintf("%064x", i+1), &events[i]); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// usageLegacyTurns is turn_outcome.rs's legacy_turns, which the usage
// regressions share in Rust: one stored turn for every legacy outcome
// shape, with and without a provider diagnostic. It is copied here because
// the usage tests are ported apart from the turn outcome tests.
func usageLegacyTurns(t testing.TB) []core.MaterializedTurnOutcome {
	t.Helper()
	var outcomes []core.TurnOutcomeKind
	for _, stopReason := range []string{
		"EndTurn",
		"Cancelled",
		"error",
		"awaiting_input",
		"QuotaLimit",
		"prompt_unanswered",
		"ModelCapacity",
		"Refusal",
	} {
		outcomes = append(outcomes, core.TurnOutcomeKindCompleted{StopReason: stopReason})
	}
	reason := func(reason core.OutcomeReason) *core.OutcomeReason { return &reason }
	for _, why := range []*core.OutcomeReason{
		nil,
		reason(core.OutcomeReasonLegacyUnclassified),
		reason(core.OutcomeReasonRequestedCancellation),
		reason(core.OutcomeReasonWorkerRestarted),
	} {
		outcomes = append(outcomes, core.TurnOutcomeKindInterrupted{Message: "original interruption", Reason: why})
	}
	for _, why := range []*core.OutcomeReason{
		nil,
		reason(core.OutcomeReasonAdmissionRejected),
		reason(core.OutcomeReasonRuntimeFailure),
	} {
		outcomes = append(outcomes, core.TurnOutcomeKindRejected{Message: "original rejection", Reason: why})
	}
	var turns []core.MaterializedTurnOutcome
	for index, outcome := range outcomes {
		for _, diagnostic := range []bool{false, true} {
			var diagnosticValue any
			if diagnostic {
				diagnosticValue = map[string]any{"message": "different provider diagnostic", "code": "service"}
			}
			encoded, err := json.Marshal(map[string]any{
				"command_id":       fmt.Sprintf("turn-%d-%v", index, diagnostic),
				"accepted_ordinal": index + 1, "turn_start_position": index + 1,
				"completed_ordinal": index + 2, "completed_at_ms": 100,
				"outcome":    outcome,
				"diagnostic": diagnosticValue,
				"usage":      map[string]any{"scope": "turn", "input_tokens": 42, "output_tokens": 10, "total_tokens": 52},
			})
			if err != nil {
				t.Fatal(err)
			}
			var turn core.MaterializedTurnOutcome
			if err := json.Unmarshal(encoded, &turn); err != nil {
				t.Fatal(err)
			}
			turns = append(turns, turn)
		}
	}
	return turns
}

func usageMust(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSemanticTurnMigrationPreservesAllBilledTurnsAndExactLastTurns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "semantic-turns.sqlite3")
	turns := usageLegacyTurns(t)
	for i := range turns {
		turn := turns[i]
		record := session(turn.CommandID, "project")
		usageMust(t, SaveSessionTo(path, &record))
		materialized := core.MaterializedSessionEmpty(turn.CommandID)
		materialized.LastTurnOutcome = &turn
		usageMust(t, SaveMaterializedSessionTo(path, &materialized))
	}
	connection, err := OpenConnection(path)
	usageMust(t, err)
	for i := range turns {
		body, err := serializeTurnOutcome(&turns[i])
		usageMust(t, err)
		_, err = connection.Exec("INSERT INTO session_turn_usage VALUES (?1,?1,?2,?3,?4)",
			turns[i].CommandID, turns[i].CompletedOrdinal, turns[i].TurnStartPosition, body)
		usageMust(t, err)
	}
	before := make([]core.UsageSummary, len(turns))
	for i := range turns {
		before[i], err = sessionSummary(connection, turns[i].CommandID)
		usageMust(t, err)
	}
	for i := range turns {
		body, err := json.Marshal(&turns[i])
		usageMust(t, err)
		_, err = connection.Exec("UPDATE session_turn_usage SET body=?2 WHERE session_id=?1", turns[i].CommandID, string(body))
		usageMust(t, err)
		_, err = connection.Exec("UPDATE materialized_sessions SET last_turn_outcome_json=?2 WHERE session_id=?1", turns[i].CommandID, string(body))
		usageMust(t, err)
	}
	restoreGithubV84Schema(t, connection)
	restorePre101SubagentPreference(t, connection)
	restoreReviewStateSchema(t, connection, 81)
	restorePre153TranscriptLayout(t, connection)
	restorePre185MaterializedSessions(t, connection)
	_, err = connection.Exec("DROP TABLE IF EXISTS operator_away_requests; DROP TABLE IF EXISTS operator_away_workers; DROP TABLE IF EXISTS operator_away; ALTER TABLE subagent_sessions DROP COLUMN notification_epoch; ALTER TABLE session_restart_intents DROP COLUMN automatic; ALTER TABLE session_turn_selections DROP COLUMN profile; DELETE FROM schema_migrations WHERE version>=82; UPDATE schema_compatibility SET minimum_compatible_version=81; PRAGMA user_version=81;")
	usageMust(t, err)
	usageMust(t, connection.Close())
	forgetVerifiedSchema(path)
	connection, err = open(path)
	usageMust(t, err)
	defer connection.Close()
	state, err := readSchemaState(connection)
	usageMust(t, err)
	if state.revision != schemaVersion {
		t.Fatalf("revision = %d", state.revision)
	}
	if state.minimumCompatible == nil || *state.minimumCompatible != minimumCompatibleVersion {
		t.Fatalf("minimum compatible = %v", state.minimumCompatible)
	}
	if state.ensureSupportedBy(81) == nil {
		t.Fatal("revision 81 must not read the migrated store")
	}
	for i := range turns {
		turn := turns[i]
		summary, err := sessionSummary(connection, turn.CommandID)
		usageMust(t, err)
		if !reflect.DeepEqual(summary, before[i]) {
			t.Fatalf("%s: summary changed by the migration", turn.CommandID)
		}
		page, err := loadSessionUsageFrom(path, turn.CommandID, 0, 100)
		usageMust(t, err)
		if page == nil || !reflect.DeepEqual(page.Turns, []core.MaterializedTurnOutcome{turn}) {
			t.Fatalf("%s: page turns = %+v", turn.CommandID, page)
		}
		if page.Coverage.RecordedTurns != 1 {
			t.Fatalf("%s: recorded turns = %d", turn.CommandID, page.Coverage.RecordedTurns)
		}
		if page.Totals["input_tokens"].Tokens != 42 {
			t.Fatalf("%s: input tokens = %d", turn.CommandID, page.Totals["input_tokens"].Tokens)
		}
		projected, err := readMaterializedTurnState(connection, turn.CommandID)
		usageMust(t, err)
		if projected == nil || projected.LastTurnOutcome == nil || !reflect.DeepEqual(*projected.LastTurnOutcome, turn) {
			t.Fatalf("%s: projected outcome = %+v", turn.CommandID, projected)
		}
		var body string
		usageMust(t, connection.QueryRow("SELECT last_turn_outcome_json FROM materialized_sessions WHERE session_id=?1", turn.CommandID).Scan(&body))
		var stored core.ApiTurnOutcome
		usageMust(t, json.Unmarshal([]byte(body), &stored))
		if !reflect.DeepEqual(stored, core.ApiTurnOutcomeFrom(&turn)) {
			t.Fatalf("%s: stored outcome = %+v", turn.CommandID, stored)
		}
	}
}

func TestTurnSelectionsFollowEventOrderAndSurviveCleanupAndReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	for _, id := range []string{"root", "child"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
	}
	connection, err := open(path)
	usageMust(t, err)
	_, err = connection.Exec("INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('child','root','investigate')")
	usageMust(t, err)
	usageMust(t, connection.Close())
	one, two := usageCompleted(t, "one", 2, 20), usageCompleted(t, "two", 4, 40)
	events := []core.MaterializedSessionMutation{
		{Configuration: usageConfiguration(t, map[string]string{"model": "sol", "effort": "high"}), ActiveTurn: usageActiveTurn("one", 1)},
		{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &one},
		{Configuration: usageConfiguration(t, map[string]string{"model": "luna", "effort": "low"}), ActiveTurn: usageActiveTurn("two", 3)},
		{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &two},
		{ActiveTurn: usageActiveTurn("crashed", 5)},
	}
	for range 2 {
		usageApplyEvents(t, path, "child", events)
	}
	before, err := loadSessionUsageFrom(path, "child", 0, 1)
	usageMust(t, err)
	if model := before.TurnSelections["one"].Model; model == nil || *model != "sol" {
		t.Fatalf("turn one model = %v", model)
	}
	if len(before.ByModel) != 2 {
		t.Fatalf("models = %d", len(before.ByModel))
	}
	if before.Coverage.UnfinishedTurns != 1 {
		t.Fatalf("unfinished = %d", before.Coverage.UnfinishedTurns)
	}
	if effort := before.ByModel[0].Selection.Effort; effort == nil || *effort != "low" {
		t.Fatalf("first model effort = %v", effort)
	}
	later, err := loadSessionUsageFrom(path, "child", 2, 1)
	usageMust(t, err)
	if model := later.TurnSelections["two"].Model; model == nil || *model != "luna" {
		t.Fatalf("turn two model = %v", model)
	}
	if before.Totals["input_tokens"].Tokens != 60 {
		t.Fatalf("input tokens = %d", before.Totals["input_tokens"].Tokens)
	}
	usageMust(t, deleteSessionFrom(path, "child"))
	usageMust(t, deleteSessionFrom(path, "root"))
	retained, err := loadSessionUsageFrom(path, "child", 0, 1)
	usageMust(t, err)
	if !reflect.DeepEqual(before, retained) {
		t.Fatal("usage must survive session cleanup")
	}
	tree, err := loadUsageTreeFrom(path, "root")
	usageMust(t, err)
	if tree == nil || len(tree.Sessions) != 2 {
		t.Fatalf("tree = %+v", tree)
	}
	if !reflect.DeepEqual(tree.Summary.Totals, before.Totals) {
		t.Fatal("tree totals differ")
	}
	if !reflect.DeepEqual(tree.Summary.ByModel, before.ByModel) {
		t.Fatal("tree models differ")
	}
	if tree.Summary.Coverage.UnfinishedTurns != 1 {
		t.Fatalf("tree unfinished = %d", tree.Summary.Coverage.UnfinishedTurns)
	}
	for _, member := range tree.Sessions {
		if member.OperationalSessionPresent {
			t.Fatalf("%s is still operational", member.SessionID)
		}
	}
	if task := tree.Sessions[0].TaskName; task == nil || *task != "investigate" {
		t.Fatalf("task name = %v", task)
	}
}

// Hard-won: #1554: a reviewer's projected configuration can omit the
// effort its harness was launched with, leaving session_turn_selections
// without the effort the review-arms eval reads.
func TestReviewerTurnSelectionsFallBackToTheRegisteredLaunchSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviewer-selection.sqlite")
	parent := session("root", "project")
	usageMust(t, SaveSessionTo(path, &parent))
	child := session("reviewer", "project")
	var relation core.SubagentRecord
	usageMust(t, json.Unmarshal([]byte(fmt.Sprintf(`{
            "kind": "reviewer",
            "child_session_id": %q,
            "parent_session_id": %q,
            "task_name": "review",
            "profile_id": "codex",
            "model": "gpt-6-terra",
            "effort": "xhigh",
            "working_directory": "",
            "initial_prompt": "review",
            "request_key": "review-key",
            "created_at": "2026-11-16T00:00:00Z",
            "handback_tool": true
        }`, child.ID, parent.ID)), &relation))
	usageMust(t, registerTestSubagent(path, &child, &relation))
	usageApplyEvents(t, path, child.ID, []core.MaterializedSessionMutation{
		{ActiveTurn: usageActiveTurn("review-turn-1", 1)},
		{Configuration: usageConfiguration(t, map[string]string{"model": "sol", "effort": "low"}), ActiveTurn: usageActiveTurn("review-turn-2", 3)},
	})
	connection, err := open(path)
	usageMust(t, err)
	selection := func(command string) [2]*string {
		t.Helper()
		var model, effort *string
		usageMust(t, connection.QueryRow(`SELECT model, effort FROM session_turn_selections
                 WHERE session_id=?1 AND command_id=?2`, child.ID, command).Scan(&model, &effort))
		return [2]*string{model, effort}
	}
	expect := func(got [2]*string, model, effort string) {
		t.Helper()
		if got[0] == nil || *got[0] != model || got[1] == nil || *got[1] != effort {
			t.Fatalf("selection = %v, %v; want %s, %s", got[0], got[1], model, effort)
		}
	}
	expect(selection("review-turn-1"), "gpt-6-terra", "xhigh")
	expect(selection("review-turn-2"), "sol", "low")
	usageMust(t, connection.Close())
	usageMust(t, deleteSessionFrom(path, child.ID))
	connection, err = open(path)
	usageMust(t, err)
	defer connection.Close()
	expect(selection("review-turn-1"), "gpt-6-terra", "xhigh")
}

func TestTreeKeepsRegisteredDescendantsWhenOperationalStateIsRemoved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tree.sqlite")
	state := core.NewStateState()
	for _, id := range []string{"root", "child", "grandchild"} {
		state.Sessions.Insert(id, session(id, "project"))
	}
	usageMust(t, SaveStateTo(path, &state))
	{
		child, parent := "child", "root"
		var relation core.SubagentRecord
		usageMust(t, json.Unmarshal([]byte(fmt.Sprintf(`{
                "child_session_id":%q,"parent_session_id":%q,"task_name":%q,
                "profile_id":"codex","working_directory":"","initial_prompt":"probe",
                "request_key":%q,"created_at":"2026-09-30T00:00:00Z"
            }`, child, parent, child, child)), &relation))
		usageMust(t, registerTestSubagent(path, state.Sessions.Index(child), &relation))
		state.Subagents.Insert(child, core.SubagentMetadataFrom(&relation))
	}
	usageMust(t, SaveStateTo(path, &state))
	// Operational children cannot delegate today; retained accounting
	// still traverses deeper historical/imported relationships.
	connection, err := open(path)
	usageMust(t, err)
	_, err = connection.Exec("INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name) VALUES ('grandchild','child','nested')")
	usageMust(t, err)
	usageMust(t, connection.Close())
	before, err := loadUsageTreeFrom(path, "root")
	usageMust(t, err)
	if before == nil || len(before.Sessions) != 3 {
		t.Fatalf("tree before = %+v", before)
	}
	for id := range state.Sessions.Keys() {
		usageMust(t, deleteSessionFrom(path, id))
	}
	after, err := loadUsageTreeFrom(path, "root")
	usageMust(t, err)
	if after == nil || len(after.Sessions) != 3 {
		t.Fatalf("tree after = %+v", after)
	}
	for _, member := range after.Sessions {
		if member.OperationalSessionPresent {
			t.Fatalf("%s is still operational", member.SessionID)
		}
	}
}

// usageGroupTotals is the totals groups holds for selection, nil when none.
func usageGroupTotals(groups usageGroups, selection core.UsageSelection) map[string]core.UsageCounterTotal {
	for _, group := range groups {
		if group.selection.Compare(selection) == 0 {
			return group.totals
		}
	}
	return nil
}

func TestProviderBreakdownsPartitionCountersWithoutDoubleCountingOrGuessing(t *testing.T) {
	usage := *usageCompleted(t, "one", 1, 100).Usage
	first := usage
	first.InputTokens = 30
	first.OutputTokens = 4
	first.TotalTokens = 34
	second := first
	second.InputTokens = 60
	second.OutputTokens = 6
	second.TotalTokens = 66
	usage.ProviderDetails = &core.ProviderTurnUsage{
		ModelUsage: map[string]core.TokenUsage{"a": first, "b": second},
	}
	modelA, modelB, high := "a", "b", "high"
	selected := core.UsageSelection{Model: &modelA, Effort: &high}
	var groups usageGroups
	usageMust(t, attribute(&usage, selected, &groups))
	if got := usageGroupTotals(groups, selected)["input_tokens"].Tokens; got != 30 {
		t.Fatalf("selected input = %d", got)
	}
	if got := usageGroupTotals(groups, core.UsageSelection{Model: &modelB})["input_tokens"].Tokens; got != 60 {
		t.Fatalf("other model input = %d", got)
	}
	if got := usageGroupTotals(groups, core.UsageSelection{})["input_tokens"].Tokens; got != 10 {
		t.Fatalf("unknown remainder = %d", got)
	}
	for counter, total := range counters(&usage) {
		var sum uint64
		for _, group := range groups {
			sum += group.totals[counter].Tokens
		}
		if sum != total {
			t.Fatalf("%s: attributed %d of %d", counter, sum, total)
		}
	}
	b := usage.ProviderDetails.ModelUsage["b"]
	b.Scope = core.UsageScopeLastRequest
	usage.ProviderDetails.ModelUsage["b"] = b
	groups = nil
	usageMust(t, attribute(&usage, selected, &groups))
	if len(groups) != 1 {
		t.Fatalf("groups = %d", len(groups))
	}
	if got := usageGroupTotals(groups, core.UsageSelection{})["input_tokens"].Tokens; got != 100 {
		t.Fatalf("unknown input = %d", got)
	}
}

func TestUsageSurvivesReopeningAndReplayWithHonestCoverage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	connection, err := open(path)
	usageMust(t, err)
	// Use the same projection setup as the materialized database tests.
	usageMust(t, connection.Close())
	record := session("usage", "project")
	usageMust(t, SaveSessionTo(path, &record))

	var turns []core.MaterializedTurnOutcome
	turnScope, lastRequest, unspecified := core.UsageScopeTurn, core.UsageScopeLastRequest, core.UsageScopeUnspecified
	for i, scope := range []*core.UsageScope{&turnScope, &turnScope, &lastRequest, nil, &unspecified} {
		code := "provider.auth_error"
		status := uint16(403)
		start := uint64(i) + 1
		turn := core.MaterializedTurnOutcome{
			Diagnostic: &core.TurnDiagnostic{
				Message:    "Usage limit exceeded",
				Code:       &code,
				HTTPStatus: &status,
			},
			CommandID:         fmt.Sprintf("p%d", i),
			TurnStartPosition: &start,
			CompletedOrdinal:  uint64(i) + 1,
			CompletedAtMs:     100,
			Outcome:           core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
		}
		if scope != nil {
			calls, duration, elapsed := uint64(2), uint64(1700), uint64(2377)
			details := &core.ProviderTurnUsage{
				ModelCalls:    &calls,
				APIDurationMs: &duration,
				ElapsedMs:     &elapsed,
				ModelUsage:    map[string]core.TokenUsage{},
			}
			if i != 0 {
				cost := core.ProviderTurnCostFromUsdTicks(88_767_200, false)
				details.Cost = &cost
			}
			cached := uint64(0)
			if i == 0 {
				cached = 16
			}
			turn.Usage = &core.TokenUsage{
				ProviderDetails:  details,
				Scope:            *scope,
				TotalTokens:      30,
				InputTokens:      20,
				OutputTokens:     10,
				CachedReadTokens: &cached,
			}
		}
		turns = append(turns, turn)
	}
	for range 2 {
		if _, err := applyProjectionPageTest(path, "usage", func(page *ProjectionPage) (struct{}, error) {
			for i := range turns {
				turn := turns[i]
				prior := core.RelayEventGenesisDigest
				if turn.CompletedOrdinal != 1 {
					prior = fmt.Sprintf("%064x", turn.CompletedOrdinal-1)
				}
				if _, err := page.Apply(turn.CompletedOrdinal, prior, fmt.Sprintf("%064x", turn.CompletedOrdinal),
					&core.MaterializedSessionMutation{
						LastTurnOutcome: &turn,
						ProviderCost:    &core.ProviderCost{Amount: 1.25, Currency: "USD", ObservedAtMs: 100},
					}); err != nil {
					return struct{}{}, err
				}
			}
			return struct{}{}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	connection, err = open(path)
	usageMust(t, err)
	_, err = connection.Exec(`INSERT INTO session_turn_selections(session_id, command_id, model, effort, profile)
             VALUES ('usage', 'p0', 'deepseek-flash', NULL, 'deepseek')`)
	usageMust(t, err)
	usageMust(t, connection.Close())
	first, err := loadSessionUsageFrom(path, "usage", 0, 2)
	usageMust(t, err)
	if len(first.Turns) != 2 {
		t.Fatalf("first page turns = %d", len(first.Turns))
	}
	details := first.Turns[0].Usage.ProviderDetails
	if details.Cost != nil {
		t.Fatal("the first turn reported no provider cost")
	}
	if details.ElapsedMs == nil || *details.ElapsedMs != 2377 {
		t.Fatalf("elapsed = %v", details.ElapsedMs)
	}
	if status := first.Turns[0].Diagnostic.HTTPStatus; status == nil || *status != 403 {
		t.Fatalf("status = %v", status)
	}
	if first.ProviderSessionCost == nil || first.ProviderSessionCost.Amount != 1.25 {
		t.Fatalf("session cost = %+v", first.ProviderSessionCost)
	}
	coverage := first.Coverage
	for name, pair := range map[string][2]uint64{
		"recorded_turns":       {coverage.RecordedTurns, 5},
		"full_turn_reports":    {coverage.FullTurnReports, 2},
		"last_request_reports": {coverage.LastRequestReports, 1},
		"unspecified_reports":  {coverage.UnspecifiedReports, 1},
		"missing_reports":      {coverage.MissingReports, 1},
		"provider_cost_turns":  {coverage.ProviderCostTurns, 1},
		"estimated_cost_turns": {coverage.EstimatedCostTurns, 1},
		"missing_cost_turns":   {coverage.MissingCostTurns, 0},
	} {
		if pair[0] != pair[1] {
			t.Fatalf("%s = %d, want %d", name, pair[0], pair[1])
		}
	}
	// Hard-won: #1449: a cached DeepSeek turn had tokens but no cost.
	if first.TurnCostUsdTicks != 88_767_200+132_960 {
		t.Fatalf("turn cost = %d", first.TurnCostUsdTicks)
	}
	// Only the two whole-turn reports are summed: the last-request and
	// unspecified turns stay out of the totals.
	if total := first.Totals["total_tokens"]; total.Tokens != 60 || total.ReportedTurns != 2 {
		t.Fatalf("total tokens = %+v", total)
	}
	if cached := first.Totals["cached_read_tokens"].Tokens; cached != 16 {
		t.Fatalf("cached read = %d", cached)
	}
	if _, ok := first.Totals["thought_tokens"]; ok {
		t.Fatal("no turn reported thought tokens")
	}
	next, err := loadSessionUsageFrom(path, "usage", first.NextAfterSeq, 2)
	usageMust(t, err)
	if len(next.Turns) != 2 || next.LatestSeq != 5 || !reflect.DeepEqual(next.Totals, first.Totals) {
		t.Fatalf("next page = %d turns, latest %d", len(next.Turns), next.LatestSeq)
	}
	last, err := loadSessionUsageFrom(path, "usage", next.NextAfterSeq, 2)
	usageMust(t, err)
	if len(last.Turns) != 1 || last.Turns[0].Usage.Scope != core.UsageScopeUnspecified {
		t.Fatalf("last page = %+v", last.Turns)
	}
	if last.NextAfterSeq != last.LatestSeq {
		t.Fatalf("next after %d, latest %d", last.NextAfterSeq, last.LatestSeq)
	}
	if !reflect.DeepEqual(last.Totals, first.Totals) {
		t.Fatal("totals differ between pages")
	}
}

func TestRecentPlacementsRebuildIdenticallyFromSqlite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "placements.sqlite3")
	connection, err := open(path)
	usageMust(t, err)
	var workspace string
	usageMust(t, connection.QueryRow("SELECT workspace_id FROM workspaces LIMIT 1").Scan(&workspace))
	const base int64 = 1_795_000_000
	insert := func(id, profile string, timestamp int64) {
		t.Helper()
		created := usageRFC3339Seconds(timestamp)
		_, err := connection.Exec("INSERT INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id) VALUES (?1, 'b1', ?2, ?3, ?4)",
			id, workspace, created, profile)
		usageMust(t, err)
		_, err = connection.Exec(`INSERT INTO sessions(session_id, title, harness_kind, last_profile, target_template_id, state, updated_at)
                 VALUES (?1, 't', 'codex', ?2, 'local', 'running', ?3)`, id, profile, created)
		usageMust(t, err)
	}
	insert("old-primary", "codex1", base-100)
	insert("new-primary", "codex1", base+10)
	insert("new-child", "codex1", base+20)
	_, err = connection.Exec(`INSERT INTO subagent_accounting(child_session_id, parent_session_id, task_name, category)
             VALUES ('new-child', 'new-primary', 'worker', 'subtle')`)
	usageMust(t, err)
	_, err = connection.Exec(`INSERT INTO session_turn_selections(session_id, command_id, model, effort, harness_kind)
             VALUES ('new-child', 'first', 'gpt-6.2-sol', 'high', 'codex'),
                    ('new-child', 'second', 'gpt-6.2-astra', NULL, 'codex')`)
	usageMust(t, err)
	usageMust(t, connection.Close())

	astra := "gpt-6.2-astra"
	codex := core.HarnessKindCodex
	expected := []RecentPlacementRow{
		{SessionID: "new-primary", ProfileID: "codex1", Category: "primary", CreatedAtEpochSeconds: base + 10},
		{SessionID: "new-child", ProfileID: "codex1", Category: "subtle", Harness: &codex, Model: &astra, CreatedAtEpochSeconds: base + 20},
	}
	rebuilt, err := LoadRecentPlacementsSinceFrom(path, base)
	usageMust(t, err)
	if !reflect.DeepEqual(rebuilt, expected) {
		t.Fatalf("placements = %+v", rebuilt)
	}
	connection, err = open(path)
	usageMust(t, err)
	_, err = connection.Exec("DELETE FROM sessions WHERE session_id='new-child'")
	usageMust(t, err)
	usageMust(t, connection.Close())
	rebuilt, err = LoadRecentPlacementsSinceFrom(path, base)
	usageMust(t, err)
	if !reflect.DeepEqual(rebuilt, expected) {
		t.Fatalf("placements after deleting the child = %+v", rebuilt)
	}
}

func TestCellCostObservationsPrefersProviderCostCapsPerCellAndHandlesEfforts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cells.sqlite3")
	connection, err := open(path)
	usageMust(t, err)
	var workspace string
	usageMust(t, connection.QueryRow("SELECT workspace_id FROM workspaces LIMIT 1").Scan(&workspace))
	const sol = "gpt-6.2-sol"
	const opus = "claude-opus-5-5"
	const haiku = "claude-haiku-5-5"
	type followup struct{ model, effort string }
	high := "high"
	cases := []struct {
		id, state, category string
		effort              *string
		followup            *followup
		dollars             uint64
		partial             bool
	}{
		{"claude-breakdown", "stopped", "subtle", nil, nil, 0, false},
		{"minority", "lost", "reviewer", nil, nil, 0, false},
		{"destroyed", "stopped", "reviewer", nil, nil, 4, false},
		{"older", "stopped", "subtle", &high, nil, 9, false},
		{"partial", "error", "subtle", &high, nil, 9, true},
		{"latest", "stopped", " Subtle ", nil, &followup{"openai/gpt-6.2-sol", " High "}, 2, false},
		{"mixed-effort", "stopped", "subtle", &high, &followup{sol, "xhigh"}, 9, false},
		{"mixed-model", "stopped", "subtle", &high, &followup{"gpt-6.2-astra", "high"}, 9, false},
		{"last-request", "stopped", "subtle", &high, nil, 9, false},
		{"missing-usage", "stopped", "subtle", &high, nil, 9, false},
		{"invalid-outcome", "stopped", "subtle", &high, nil, 9, false},
		{"running", "running", "subtle", &high, nil, 9, false},
	}
	for i, c := range cases {
		ts := fmt.Sprintf("2026-11-23T00:00:%02dZ", i)
		_, err := connection.Exec(`INSERT INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id)
                 VALUES (?1, 'b1', ?2, ?3, 'codex')`, c.id, workspace, ts)
		usageMust(t, err)
		_, err = connection.Exec(`INSERT INTO sessions(session_id, title, harness_kind, last_profile, target_template_id, state, updated_at)
                 VALUES (?1, 't', 'codex', 'codex', 'local', ?2, ?3)`, c.id, c.state, ts)
		usageMust(t, err)
		model := sol
		if c.id == "claude-breakdown" {
			model = opus
		}
		_, err = connection.Exec(`INSERT INTO session_turn_selections(session_id, command_id, model, effort, category, harness_kind)
                 VALUES (?1, 'turn', ?2, ?3, ?4, 'codex')`, c.id, model, c.effort, c.category)
		usageMust(t, err)
		if c.followup != nil {
			_, err = connection.Exec(`INSERT INTO session_turn_selections(session_id, command_id, model, effort, harness_kind)
                     VALUES (?1, 'last', ?2, ?3, 'codex')`, c.id, c.followup.model, c.followup.effort)
			usageMust(t, err)
		}
		usage := map[string]any{
			"scope": "turn", "total_tokens": 500_000, "input_tokens": 500_000,
			"output_tokens": 0,
		}
		if c.id == "claude-breakdown" {
			modelUsage := map[string]any{
				"scope": "turn", "total_tokens": 250_000, "input_tokens": 250_000,
				"output_tokens": 0,
			}
			usage["provider_details"] = map[string]any{
				"model_usage": map[string]any{opus: modelUsage, haiku: modelUsage},
			}
		} else {
			cost := core.ProviderTurnCostFromUsdTicks(c.dollars*core.UsdTicksPerDollar, c.partial)
			usage["provider_details"] = map[string]any{"cost": cost}
		}
		body := map[string]any{
			"command_id":        "turn",
			"completed_ordinal": 1,
			"completed_at_ms":   600_000,
			"outcome":           map[string]any{"kind": "completed", "stop_reason": "EndTurn"},
			"usage":             usage,
		}
		text, err := json.Marshal(body)
		usageMust(t, err)
		_, err = connection.Exec(`INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body)
                 VALUES (?1, 'turn', 1, 0, ?2)`, c.id, string(text))
		usageMust(t, err)

		var secondBody *string
		switch c.id {
		case "partial", "last-request", "missing-usage":
			body["command_id"] = "last"
			body["completed_ordinal"] = 2
			if c.id == "last-request" {
				usage["scope"] = "last_request"
			} else {
				body["usage"] = nil
				if c.id == "partial" {
					body["outcome"] = map[string]any{"kind": "failed", "reason": "quota_limit"}
				}
			}
			text, err := json.Marshal(body)
			usageMust(t, err)
			second := string(text)
			secondBody = &second
		case "invalid-outcome":
			second := "{}"
			secondBody = &second
		}
		if secondBody != nil {
			_, err = connection.Exec(`INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body)
                     VALUES (?1, 'last', 2, 0, ?2)`, c.id, *secondBody)
			usageMust(t, err)
		}
	}
	usageMust(t, connection.Close())
	usageMust(t, deleteSessionFrom(path, "destroyed"))

	observed, err := LoadCellCostObservationsFrom(path, 2)
	usageMust(t, err)
	expected := map[CellCostKey]CellCostObservation{
		// 250k input tokens each at $4.00/M and $0.10/M.
		NewHarnessCellCostKey("subtle", core.HarnessKindCodex, opus, nil):  {TotalAPIUsd: 1.025, SampleCount: 1},
		NewHarnessCellCostKey("subtle", core.HarnessKindCodex, sol, &high): {TotalAPIUsd: 3.0, SampleCount: 2},
		NewHarnessCellCostKey("reviewer", core.HarnessKindCodex, sol, nil): {TotalAPIUsd: 4.0, SampleCount: 2},
	}
	if !reflect.DeepEqual(observed, expected) {
		t.Fatalf("observations = %+v", observed)
	}
	placements, err := LoadRecentPlacementsSinceFrom(path, 0)
	usageMust(t, err)
	var latest *RecentPlacementRow
	for i := range placements {
		if placements[i].SessionID == "latest" {
			latest = &placements[i]
			break
		}
	}
	if latest == nil {
		t.Fatal("no placement for latest")
	}
	if latest.Model == nil || *latest.Model != "openai/gpt-6.2-sol" {
		t.Fatalf("latest model = %v", latest.Model)
	}
	if latest.Effort == nil || *latest.Effort != " High " {
		t.Fatalf("latest effort = %v", latest.Effort)
	}
}

// Hard-won: master 1ab4934ad: category_burn_observations divided 1e10 USD ticks by 1e9, inflating local mean_api_usd 10x.
func TestCategoryBurnObservationsScalesUsdTicksByTenBillion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	connection, err := open(path)
	usageMust(t, err)
	var workspace string
	usageMust(t, connection.QueryRow("SELECT workspace_id FROM workspaces LIMIT 1").Scan(&workspace))
	_, err = connection.Exec(`INSERT INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id)
             VALUES ('s1', 'b1', ?1, '2026-11-23T00:00:00Z', 'codex3')`, workspace)
	usageMust(t, err)
	_, err = connection.Exec(`INSERT INTO sessions(session_id, title, harness_kind, last_profile, target_template_id, state, updated_at)
             VALUES ('s1', 't', 'codex', 'codex3', 'local', 'stopped', '2026-11-23T00:10:00Z')`)
	usageMust(t, err)
	_, err = connection.Exec(`INSERT INTO session_turn_selections(session_id, command_id, model, effort, profile, category)
             VALUES ('s1', 'cmd-1', 'gpt-6.2-sol', 'medium', 'codex3', 'subtle')`)
	usageMust(t, err)
	// gpt-6.2-sol input rate is $2 / 1M tokens -> 500,000 input tokens = $1.00 (10^10 ticks).
	body, err := json.Marshal(map[string]any{
		"command_id":        "cmd-1",
		"completed_ordinal": 1,
		"completed_at_ms":   600_000,
		"outcome":           map[string]any{"kind": "completed", "stop_reason": "EndTurn"},
		"usage":             map[string]any{"scope": "turn", "total_tokens": 500_000, "input_tokens": 500_000, "output_tokens": 0},
	})
	usageMust(t, err)
	_, err = connection.Exec(`INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body)
             VALUES ('s1', 'cmd-1', 1, 0, ?1)`, string(body))
	usageMust(t, err)
	usageMust(t, connection.Close())

	observed, err := LoadCategoryBurnObservationsFrom(path, 1, 100)
	usageMust(t, err)
	subtle, ok := observed["subtle"]
	if !ok {
		t.Fatal("subtle observation")
	}
	if math.Abs(subtle.MeanAPIUsd-1.0) >= 1e-6 {
		t.Fatalf("expected $1.00 for 10^10 USD ticks, got %v", subtle.MeanAPIUsd)
	}
}

func insertDemandTurn(t *testing.T, connection Queryer, session, command string, ordinal uint64, completedAtMs int64, usage map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"command_id": command, "completed_ordinal": ordinal,
		"completed_at_ms": completedAtMs,
		"outcome":         map[string]any{"kind": "completed", "stop_reason": "EndTurn"},
		"usage":           usage,
	})
	usageMust(t, err)
	var turn core.MaterializedTurnOutcome
	usageMust(t, json.Unmarshal(encoded, &turn))
	body, err := serializeTurnOutcome(&turn)
	usageMust(t, err)
	_, err = connection.Exec(`INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body)
             VALUES (?1, ?2, ?3, 0, ?4)`, session, command, ordinal, body)
	usageMust(t, err)
}

// pricedDemandUsage is 500,000 input tokens on gpt-6.2-sol at $2 / 1M
// tokens, which prices to $1.00.
func pricedDemandUsage() map[string]any {
	return map[string]any{"scope": "turn", "total_tokens": 500_000, "input_tokens": 500_000, "output_tokens": 0}
}

func insertDemandSelection(t *testing.T, connection Queryer, session, command string, model, profile *string) {
	t.Helper()
	_, err := connection.Exec(`INSERT INTO session_turn_selections(session_id, command_id, model, profile)
             VALUES (?1, ?2, ?3, ?4)`, session, command, model, profile)
	usageMust(t, err)
}

func demandBucket(hourStartMs int64, profile *string, role string, model, pinned *string, pricedUsd float64, pricedTurns, unpricedTurns uint64) HourlyRoleDemandBucket {
	return HourlyRoleDemandBucket{
		HourStartMs:     hourStartMs,
		ProfileID:       profile,
		Role:            role,
		Model:           model,
		PinnedSessionID: pinned,
		PricedUsd:       pricedUsd,
		PricedTurns:     pricedTurns,
		UnpricedTurns:   unpricedTurns,
	}
}

func demandText(value string) *string { return &value }

func TestHourlyRoleDemandQueryUsesTheCompletedTimeIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demand-index.sqlite3")
	connection, err := open(path)
	usageMust(t, err)
	defer connection.Close()
	rows, err := connection.Query("EXPLAIN QUERY PLAN "+hourlyRoleDemandSQL, int64(0), int64(1))
	usageMust(t, err)
	var plan []string
	for rows.Next() {
		var id, parent, notUsed int64
		var detail string
		usageMust(t, rows.Scan(&id, &parent, &notUsed, &detail))
		plan = append(plan, detail)
	}
	usageMust(t, rows.Err())
	usageMust(t, rows.Close())
	for _, table := range []string{"session_turn_usage", "session_quiet_turn_usage"} {
		if !slices.ContainsFunc(plan, func(detail string) bool {
			return strings.Contains(detail, "SEARCH "+table+" USING INDEX "+table+"_completed_time")
		}) {
			t.Fatalf("hourly demand query does not range-scan the completed-time index of %s: %q", table, plan)
		}
	}
	if slices.ContainsFunc(plan, func(detail string) bool { return strings.HasPrefix(detail, "SCAN") }) {
		t.Fatalf("hourly demand query falls back to a full table scan: %q", plan)
	}
}

func TestHourlyRoleDemandBucketsClassifyPinPriceAndAggregate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demand.sqlite3")
	const hour int64 = 1_800_000_000_000 // an exact clock-hour boundary
	catalogs := core.ModelCatalogs{}
	for _, id := range []string{"root", "orch", "rev", "brief", "oracle", "subtle", "sf", "worker"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
	}
	connection, err := open(path)
	usageMust(t, err)
	_, err = connection.Exec(`INSERT INTO subagent_accounting(child_session_id, parent_session_id, task_name, category, kind)
             VALUES ('orch','root','manage','supervisor',NULL),
                    ('rev','root','review',NULL,'reviewer'),
                    ('brief','root','brief','brief_writer',NULL),
                    ('oracle','root','consult',NULL,'oracle'),
                    ('subtle','root','think','subtle','worker'),
                    ('sf','root','work','straightforward','worker'),
                    ('worker','root','work',NULL,'worker');`)
	usageMust(t, err)
	sol, codex := demandText("gpt-6.2-sol"), demandText("codex")
	for index, child := range []string{"orch", "rev", "brief", "oracle", "subtle", "sf", "worker"} {
		command := "c-" + child
		insertDemandSelection(t, connection, child, command, sol, codex)
		insertDemandTurn(t, connection, child, command, uint64(index)+1, hour+100, pricedDemandUsage())
	}
	// The root aggregates a priced and an unpriced turn into separate model
	// buckets in one hour, plus a second priced turn in the next hour.
	insertDemandSelection(t, connection, "root", "r1", sol, codex)
	insertDemandTurn(t, connection, "root", "r1", 8, hour+100, pricedDemandUsage())
	insertDemandSelection(t, connection, "root", "r2", demandText("custom-model"), codex)
	insertDemandTurn(t, connection, "root", "r2", 9, hour+200, pricedDemandUsage())
	insertDemandSelection(t, connection, "root", "r3", sol, codex)
	insertDemandTurn(t, connection, "root", "r3", 10, hour+core.HourMs+100, pricedDemandUsage())
	usageMust(t, connection.Close())

	buckets, err := LoadHourlyRoleDemandBucketsFrom(path, hour, hour+2*core.HourMs-1, catalogs)
	usageMust(t, err)
	expected := []HourlyRoleDemandBucket{
		demandBucket(hour, codex, "brief_writer", sol, nil, 1.0, 1, 0),
		demandBucket(hour, codex, "oracle", sol, nil, 1.0, 1, 0),
		demandBucket(hour, codex, "orchestrator", sol, demandText("orch"), 1.0, 1, 0),
		demandBucket(hour, codex, "primary", demandText("custom-model"), demandText("root"), 0.0, 0, 1),
		demandBucket(hour, codex, "primary", sol, demandText("root"), 1.0, 1, 0),
		demandBucket(hour, codex, "reviewer", sol, nil, 1.0, 1, 0),
		demandBucket(hour, codex, "straightforward", sol, nil, 1.0, 1, 0),
		demandBucket(hour, codex, "subagent", sol, nil, 1.0, 1, 0),
		demandBucket(hour, codex, "subtle", sol, nil, 1.0, 1, 0),
		demandBucket(hour+core.HourMs, codex, "primary", sol, demandText("root"), 1.0, 1, 0),
	}
	if !reflect.DeepEqual(buckets, expected) {
		t.Fatalf("buckets = %+v\nwant %+v", buckets, expected)
	}
}

func TestHourlyRoleDemandBucketsRecoverProfilesAndLeaveGhostsUnattributed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "demand-profiles.sqlite3")
	const hour int64 = 1_800_000_000_000
	catalogs := core.ModelCatalogs{}
	orphan := session("orphan", "project")
	orphan.LastProfile = "codex2"
	withsel := session("withsel", "project")
	withsel.LastProfile = "codex2"
	usageMust(t, SaveSessionTo(path, &orphan))
	usageMust(t, SaveSessionTo(path, &withsel))
	connection, err := open(path)
	usageMust(t, err)
	var workspace string
	usageMust(t, connection.QueryRow("SELECT workspace_id FROM workspaces LIMIT 1").Scan(&workspace))
	// A turn body remains after a destroyed session's operational row: the
	// context satisfies the foreign key, but no `sessions` row is left to
	// recover a profile from.
	_, err = connection.Exec(`INSERT INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id)
             VALUES ('ghost', 'b1', ?1, '2026-11-23T00:00:00Z', 'codex')`, workspace)
	usageMust(t, err)
	// No selection row at all: the session's last profile must carry the turn.
	insertDemandTurn(t, connection, "orphan", "o1", 1, hour+100, pricedDemandUsage())
	// The selection's own profile wins over the session's current one.
	insertDemandSelection(t, connection, "withsel", "w1", nil, demandText("codex3"))
	insertDemandTurn(t, connection, "withsel", "w1", 1, hour+100, pricedDemandUsage())
	insertDemandTurn(t, connection, "ghost", "g1", 1, hour+100, pricedDemandUsage())
	usageMust(t, connection.Close())

	buckets, err := LoadHourlyRoleDemandBucketsFrom(path, hour, hour+core.HourMs-1, catalogs)
	usageMust(t, err)
	expected := []HourlyRoleDemandBucket{
		demandBucket(hour, nil, "primary", nil, demandText("ghost"), 0.0, 0, 1),
		demandBucket(hour, demandText("codex2"), "primary", nil, demandText("orphan"), 0.0, 0, 1),
		demandBucket(hour, demandText("codex3"), "primary", nil, demandText("withsel"), 0.0, 0, 1),
	}
	if !reflect.DeepEqual(buckets, expected) {
		t.Fatalf("buckets = %+v\nwant %+v", buckets, expected)
	}
}

// recordTurnSelection is Rust's cfg(test) record_turn_selection: a selection
// with no recorded start.
func recordTurnSelection(connection Queryer, session, command string, configuration *core.SessionConfiguration) error {
	return recordTurnSelectionAt(connection, session, command, configuration, nil)
}

// Hard-won: #1763: legacy wakes must be reconciled without scanning on new turns.
func TestLegacySelectionReconciliationAndNewTurnFastPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reconcile.sqlite")
	record := session("root", "project")
	usageMust(t, SaveSessionTo(path, &record))
	connection, err := open(path)
	usageMust(t, err)
	defer connection.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := connection.Exec(query, args...)
		usageMust(t, err)
	}
	exec("INSERT INTO session_turn_selections(session_id,command_id,started_at_ms) VALUES ('root','new',123)")
	invalidEvent := `{"type":"turn_started","data":{"turn":{"steered_into":"receiver","command_id":null}}}`
	exec("INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('root',1,?1)", invalidEvent)
	summary, err := sessionSummary(connection, "root")
	usageMust(t, err)
	if summary.Coverage.UnfinishedTurns != 1 {
		t.Fatalf("unfinished turns = %d, want 1", summary.Coverage.UnfinishedTurns)
	}
	exec("DELETE FROM api_events")
	for _, turn := range []struct {
		id       string
		receiver *string
		time     int64
	}{{"old", nil, 10}, {"wake", usageText("old"), 20}} {
		exec("INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root',?1)", turn.id)
		event, err := json.Marshal(map[string]any{"type": "turn_started", "data": map[string]any{"turn": map[string]any{
			"command_id": turn.id, "turn_start_position": turn.time, "started_at_ms": turn.time, "steered_into": turn.receiver,
		}}})
		usageMust(t, err)
		exec("INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('root',?1,?2)", turn.time, string(event))
	}
	firstPage, err := nextLegacyTurnSelectionSessionWith(connection, "", nil, 1)
	usageMust(t, err)
	if want := (LegacyTurnSelectionScanContinue{SessionAfter: "root", CommandAfter: "new"}); firstPage != want {
		t.Fatalf("first page = %#v, want %#v", firstPage, want)
	}
	found, err := nextLegacyTurnSelectionSessionWith(connection, "root", usageText("new"), 1)
	usageMust(t, err)
	if hit, ok := found.(LegacyTurnSelectionScanFound); !ok || hit.SessionID != "root" || hit.Frontier <= 0 {
		t.Fatalf("found = %#v", found)
	}
	cursor, err := reconcileLegacyTurnSelectionsWith(connection, "root", 0, math.MaxInt64)
	usageMust(t, err)
	if cursor == nil {
		t.Fatal("the first page held events")
	}
	if next, err := reconcileLegacyTurnSelectionsWith(connection, "root", *cursor, math.MaxInt64); err != nil || next != nil {
		t.Fatalf("second page = %v, %v", next, err)
	}
	done, err := nextLegacyTurnSelectionSessionWith(connection, "", nil, 10)
	usageMust(t, err)
	if done != (LegacyTurnSelectionScanDone{}) {
		t.Fatalf("scan = %#v, want done", done)
	}
	var old *int64
	usageMust(t, connection.QueryRow("SELECT started_at_ms FROM session_turn_selections WHERE session_id='root' AND command_id='old'").Scan(&old))
	if old == nil || *old != 10 {
		t.Fatalf("old started_at_ms = %v", old)
	}
	var wake bool
	usageMust(t, connection.QueryRow("SELECT EXISTS(SELECT 1 FROM session_turn_selections WHERE session_id='root' AND command_id='wake')").Scan(&wake))
	if wake {
		t.Fatal("a steered wake kept its selection")
	}
	summary, err = sessionSummary(connection, "root")
	usageMust(t, err)
	if summary.Coverage.UnfinishedTurns != 2 {
		t.Fatalf("unfinished turns = %d, want 2", summary.Coverage.UnfinishedTurns)
	}
}

func usageText(value string) *string { return &value }

// Hard-won: #1763: steered wakes left coverage permanently unfinished.
func TestSteeredWakesDoNotCreateUnfinishedTurns(t *testing.T) {
	for _, ending := range []string{"complete", "cancel", "interrupt"} {
		path := filepath.Join(t.TempDir(), "steering.sqlite")
		record := session("root", "project")
		usageMust(t, SaveSessionTo(path, &record))
		turn := func(id string, receiver *string, ordinal uint64) *core.MaterializedTurn {
			return &core.MaterializedTurn{CommandID: id, TurnStartPosition: ordinal, StartedAtMs: int64(ordinal), SteeredInto: receiver}
		}
		apply := func(ordinal uint64, mutation core.MaterializedSessionMutation) {
			t.Helper()
			_, err := applyProjectionEventTest(path, "root", ordinal, fmt.Sprintf("%064x", ordinal-1), fmt.Sprintf("%064x", ordinal), &mutation)
			usageMust(t, err)
		}
		unfinished := func() uint64 {
			t.Helper()
			page, err := loadSessionUsageFrom(path, "root", 0, 100)
			usageMust(t, err)
			if page == nil {
				t.Fatal("the session has no usage")
			}
			return page.Coverage.UnfinishedTurns
		}
		for _, start := range []struct {
			ordinal  uint64
			id       string
			receiver *string
		}{{1, "T0", nil}, {2, "W1", usageText("T0")}, {3, "W2", usageText("T0")}} {
			active := turn(start.id, start.receiver, start.ordinal)
			apply(start.ordinal, core.MaterializedSessionMutation{ActiveTurn: &active})
		}
		if got := unfinished(); got != 1 {
			t.Fatalf("%s: unfinished turns after the wakes = %d, want 1", ending, got)
		}
		outcome := usageCompleted(t, "T0", 4, 42)
		switch ending {
		case "cancel":
			outcome.Usage = nil
			outcome.Outcome = core.TurnOutcomeKindCompleted{StopReason: "Cancelled"}
		case "interrupt":
			outcome.Usage = nil
			outcome.Outcome = core.TurnOutcomeKindInterrupted{Message: "interrupted"}
		}
		apply(4, core.MaterializedSessionMutation{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &outcome})
		if got := unfinished(); got != 0 {
			t.Fatalf("%s: unfinished turns after the turn ended = %d, want 0", ending, got)
		}
		next := turn("T1", nil, 5)
		apply(5, core.MaterializedSessionMutation{ActiveTurn: &next})
		if got := unfinished(); got != 1 {
			t.Fatalf("%s: unfinished turns after a new turn = %d, want 1", ending, got)
		}
	}
}

// Hard-won: #1763: retained legacy wake selections have no usage row.
func TestHistoricalSteeredSelectionsAreExcludedFromSessionAndTree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "historical-steering.sqlite")
	record := session("root", "project")
	usageMust(t, SaveSessionTo(path, &record))
	connection, err := open(path)
	usageMust(t, err)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := connection.Exec(query, args...)
		usageMust(t, err)
	}
	for _, id := range []string{"W1", "W2"} {
		exec("INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root',?1)", id)
		body, err := json.Marshal(map[string]any{"type": "turn_started", "data": map[string]any{"turn": map[string]any{
			"command_id": id, "turn_start_position": 1, "started_at_ms": 1, "steered_into": "T0",
		}}})
		usageMust(t, err)
		exec("INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('root',1,?1)", string(body))
	}
	exec("INSERT INTO session_turn_selections(session_id,command_id) VALUES ('root','T0')")
	outcome := usageCompleted(t, "T0", 4, 42)
	body, err := serializeTurnOutcome(&outcome)
	usageMust(t, err)
	exec("INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES ('root','T0',4,?1)", body)
	// The daemon's reconciliation at startup alone decides that a selection is a
	// wake (#1763). The usage readers do not look at the events again (#2279).
	_, err = reconcileLegacyTurnSelectionsWith(connection, "root", 0, math.MaxInt64)
	usageMust(t, err)
	usageMust(t, connection.Close())
	page, err := loadSessionUsageFrom(path, "root", 0, 100)
	usageMust(t, err)
	if page == nil || page.Coverage.UnfinishedTurns != 0 {
		t.Fatalf("session usage = %+v", page)
	}
	tree, err := loadUsageTreeFrom(path, "root")
	usageMust(t, err)
	if tree == nil || tree.Summary.Coverage.UnfinishedTurns != 0 {
		t.Fatalf("usage tree = %+v", tree)
	}
}

func TestCellCostObservationsCanonicalizeWithinHarnessAndRejectMixedHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harness-cells.sqlite3")
	connection, err := open(path)
	usageMust(t, err)
	var workspace string
	usageMust(t, connection.QueryRow("SELECT workspace_id FROM workspaces LIMIT 1").Scan(&workspace))
	type selection struct {
		harness *string
		model   string
	}
	insert := func(id, currentHarness string, selections []selection, dollars uint64) {
		t.Helper()
		created := "2026-11-23T00:00:00Z"
		_, err := connection.Exec(`INSERT INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id)
                 VALUES (?1, 'b1', ?2, ?3, 'profile')`, id, workspace, created)
		usageMust(t, err)
		_, err = connection.Exec(`INSERT INTO sessions(session_id, title, harness_kind, last_profile, target_template_id, state, updated_at)
                 VALUES (?1, 't', ?2, 'profile', 'local', 'stopped', ?3)`, id, currentHarness, created)
		usageMust(t, err)
		for index, selection := range selections {
			command := fmt.Sprintf("turn-%d", index)
			_, err = connection.Exec(`INSERT INTO session_turn_selections(session_id, command_id, model, effort, profile, category, harness_kind)
                         VALUES (?1, ?2, ?3, 'high', 'profile', 'reviewer', ?4)`, id, command, selection.model, selection.harness)
			usageMust(t, err)
		}
		cost := core.ProviderTurnCostFromUsdTicks(dollars*core.UsdTicksPerDollar, false)
		body, err := json.Marshal(map[string]any{
			"command_id": "turn-0", "completed_ordinal": 1, "completed_at_ms": 600_000,
			"outcome": map[string]any{"kind": "completed", "stop_reason": "EndTurn"},
			"usage": map[string]any{
				"scope": "turn", "total_tokens": 1, "input_tokens": 1, "output_tokens": 0,
				"provider_details": map[string]any{"cost": cost},
			},
		})
		usageMust(t, err)
		var turn core.MaterializedTurnOutcome
		usageMust(t, json.Unmarshal(body, &turn))
		serialized, err := serializeTurnOutcome(&turn)
		usageMust(t, err)
		_, err = connection.Exec(`INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body)
                 VALUES (?1, 'turn-0', 1, 0, ?2)`, id, serialized)
		usageMust(t, err)
	}
	claude, antigravity := demandText("claude"), demandText("antigravity")
	insert("claude", "claude", []selection{{claude, "opus"}}, 1)
	insert("legacy", "claude", []selection{{claude, "opus"}}, 5)
	insert("moved", "antigravity", []selection{{claude, "opus"}}, 3)
	insert("antigravity", "antigravity", []selection{{antigravity, "claude-opus-5-5"}}, 2)
	insert("mixed", "claude", []selection{{claude, "opus"}, {antigravity, "claude-opus-5-5"}}, 4)
	insert("unknown", "claude", []selection{{nil, "opus"}}, 8)
	_, err = connection.Exec(`UPDATE session_turn_selections SET model_identity='claude-opus-5-5' WHERE session_id IN ('claude', 'moved')`)
	usageMust(t, err)
	usageMust(t, connection.Close())

	observed, err := LoadCellCostObservationsFrom(path, 10)
	usageMust(t, err)
	expected := map[CellCostKey]CellCostObservation{
		NewHarnessCellCostKey("reviewer", core.HarnessKindClaude, "opus", demandText("high")):                 {TotalAPIUsd: 5, SampleCount: 1},
		NewHarnessCellCostKey("reviewer", core.HarnessKindClaude, "claude-opus-5-5", demandText("high")):      {TotalAPIUsd: 4, SampleCount: 2},
		NewHarnessCellCostKey("reviewer", core.HarnessKindAntigravity, "claude-opus-5-5", demandText("high")): {TotalAPIUsd: 2, SampleCount: 1},
	}
	if !reflect.DeepEqual(observed, expected) {
		t.Fatalf("observations = %+v, want %+v", observed, expected)
	}
	// A model with no known price, so the alias stays as it was recorded.
	catalogs := core.ModelCatalogs{"profile": {{Value: "opus", Name: "Opus 99.0"}}}
	buckets, err := LoadHourlyRoleDemandBucketsFrom(path, 0, 700_000, catalogs)
	usageMust(t, err)
	foundSnapshot, foundLegacy := false, false
	for _, bucket := range buckets {
		if bucket.ModelIdentity != nil && *bucket.ModelIdentity == "claude-opus-5-5" && bucket.Harness != nil && *bucket.Harness == core.HarnessKindClaude {
			foundSnapshot = true
		}
		if bucket.ModelIdentity == nil && bucket.Model != nil && *bucket.Model == "opus" && bucket.Harness != nil && *bucket.Harness == core.HarnessKindClaude {
			foundLegacy = true
		}
	}
	if !foundSnapshot || !foundLegacy {
		t.Fatalf("hourly buckets missing snapshot=%v or legacy=%v: %+v", foundSnapshot, foundLegacy, buckets)
	}
	placements, err := LoadRecentPlacementsSinceFrom(path, 0)
	usageMust(t, err)
	for _, placement := range placements {
		if placement.SessionID == "legacy" && (placement.Model == nil || *placement.Model != "opus") {
			t.Fatalf("legacy model = %v", placement.Model)
		}
		if placement.SessionID == "moved" && (placement.Harness == nil || *placement.Harness != core.HarnessKindClaude || placement.Model == nil || *placement.Model != "claude-opus-5-5") {
			t.Fatalf("moved placement lost its selection harness: %+v", placement)
		}
	}
}

func TestHourlyRoleDemandGroupsHarnessAndEffort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "harness-demand.sqlite3")
	const hour int64 = 1_800_000_000_000
	for _, id := range []string{"claude-a", "claude-b", "claude-low", "agy"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
	}
	connection, err := open(path)
	usageMust(t, err)
	insert := func(id, command, harness, effort string, ordinal uint64) {
		t.Helper()
		_, err := connection.Exec(`INSERT INTO session_turn_selections(session_id, command_id, model, effort, profile, category, harness_kind)
                 VALUES (?1, ?2, 'gpt-6.2-sol', ?3, 'profile', 'reviewer', ?4)`, id, command, effort, harness)
		usageMust(t, err)
		insertDemandTurn(t, connection, id, command, ordinal, hour+100, pricedDemandUsage())
	}
	insert("claude-a", "a", "claude", "high", 1)
	insert("claude-b", "b", "claude", "high", 2)
	insert("claude-low", "low", "claude", "low", 3)
	insert("agy", "agy", "antigravity", "high", 4)
	usageMust(t, connection.Close())
	buckets, err := LoadHourlyRoleDemandBucketsFrom(path, hour, hour+core.HourMs-1, core.ModelCatalogs{})
	usageMust(t, err)
	if len(buckets) != 3 {
		t.Fatalf("buckets = %+v", buckets)
	}
	antigravity, claude := core.HarnessKindAntigravity, core.HarnessKindClaude
	expected := []HourlyRoleDemandBucket{
		{HourStartMs: hour, ProfileID: demandText("profile"), Harness: &antigravity, Role: "reviewer", Model: demandText("gpt-6.2-sol"), Effort: demandText("high"), PricedUsd: 1, PricedTurns: 1},
		{HourStartMs: hour, ProfileID: demandText("profile"), Harness: &claude, Role: "reviewer", Model: demandText("gpt-6.2-sol"), Effort: demandText("high"), PricedUsd: 2, PricedTurns: 2},
		{HourStartMs: hour, ProfileID: demandText("profile"), Harness: &claude, Role: "reviewer", Model: demandText("gpt-6.2-sol"), Effort: demandText("low"), PricedUsd: 1, PricedTurns: 1},
	}
	if !reflect.DeepEqual(buckets, expected) {
		t.Fatalf("buckets = %+v, want %+v", buckets, expected)
	}
}

func TestHourlyRoleDemandSnapshotPricesAliasKeyedBreakdownAndKeepsOtherModels(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshot-breakdown.sqlite3")
	const hour int64 = 1_800_000_000_000
	record := session("claude-breakdown", "project")
	record.State = core.SessionStateStopped
	usageMust(t, SaveSessionTo(path, &record))
	connection, err := open(path)
	usageMust(t, err)
	var workspace string
	usageMust(t, connection.QueryRow("SELECT workspace_id FROM workspaces LIMIT 1").Scan(&workspace))
	_, err = connection.Exec(`INSERT OR IGNORE INTO session_contexts(session_id, bundle_id, workspace_id, created_at, profile_id)
                 VALUES ('claude-breakdown', 'b1', ?1, '2026-11-23T00:00:00Z', 'profile')`, workspace)
	usageMust(t, err)
	_, err = connection.Exec(`INSERT INTO session_turn_selections(session_id, command_id, model, model_identity, effort, profile, category, harness_kind)
                 VALUES ('claude-breakdown', 'turn-1', 'opus', 'claude-opus-5-5', 'high', 'profile', 'reviewer', 'claude')`)
	usageMust(t, err)
	usage := map[string]any{
		"scope":         "turn",
		"total_tokens":  2_000_000,
		"input_tokens":  2_000_000,
		"output_tokens": 0,
		"provider_details": map[string]any{
			"model_usage": map[string]any{
				"opus":             map[string]any{"scope": "turn", "total_tokens": 1_000_000, "input_tokens": 1_000_000, "output_tokens": 0},
				"claude-haiku-4-5": map[string]any{"scope": "turn", "total_tokens": 1_000_000, "input_tokens": 1_000_000, "output_tokens": 0},
			},
		},
	}
	insertDemandTurn(t, connection, "claude-breakdown", "turn-1", 1, hour+100, usage)
	usageMust(t, connection.Close())

	// Even with a newer live catalog mapping opus -> Opus 5.6, the stored
	// claude-opus-5-5 snapshot prices the "opus" entry while preserving
	// claude-haiku-4-5's own rate.
	buckets, err := LoadHourlyRoleDemandBucketsFrom(path, hour, hour+core.HourMs-1, core.ModelCatalogs{
		"profile": {{Value: "opus", Name: "Opus 5.6"}},
	})
	usageMust(t, err)
	if len(buckets) != 1 {
		t.Fatalf("buckets = %+v", buckets)
	}
	bucket := buckets[0]
	if bucket.ModelIdentity == nil || *bucket.ModelIdentity != "claude-opus-5-5" {
		t.Fatalf("model identity = %v, want claude-opus-5-5", bucket.ModelIdentity)
	}
	if bucket.PricedTurns != 1 || bucket.UnpricedTurns != 0 {
		t.Fatalf("priced=%d unpriced=%d, want 1/0", bucket.PricedTurns, bucket.UnpricedTurns)
	}
	opusRate, ok := core.Rates("claude-opus-5-5")
	if !ok {
		t.Fatal("missing claude-opus-5-5 rate")
	}
	haikuRate, ok := core.Rates("claude-haiku-4-5")
	if !ok {
		t.Fatal("missing claude-haiku-4-5 rate")
	}
	wantUsd := float64(opusRate[0]+haikuRate[0]) / 1000.0
	if math.Abs(bucket.PricedUsd-wantUsd) > 1e-6 {
		t.Fatalf("pricedUsd = %g, want %g", bucket.PricedUsd, wantUsd)
	}

	// Empirical cell cost observations apply the exact same snapshot pricing.
	cells, err := LoadCellCostObservationsFrom(path, 10)
	usageMust(t, err)
	cellKey := NewHarnessCellCostKey("reviewer", core.HarnessKindClaude, "claude-opus-5-5", demandText("high"))
	cell, ok := cells[cellKey]
	if !ok || cell.SampleCount != 1 || math.Abs(cell.TotalAPIUsd-wantUsd) > 1e-6 {
		t.Fatalf("cell = %+v (ok=%v), want sample=1 usd=%g (all=%+v)", cell, ok, wantUsd, cells)
	}
}

func TestTurnSelectionCustomModelIdentityAfterReload(t *testing.T) {
	var options []schema.SessionConfigOption
	usageMust(t, json.Unmarshal([]byte(`[{"id":"llm_model","name":"Model","category":"model","type":"select","currentValue":"opus","options":[{"value":"opus","name":"Opus 5.5"}]}]`), &options))
	values, err := transcript.ConfigurationValues(options)
	usageMust(t, err)
	original := core.SessionConfiguration{Values: values, ModelIdentity: core.ModelIdentityFromConfigOptions(options, nil)}
	encoded, err := json.Marshal(original)
	usageMust(t, err)
	var restored core.SessionConfiguration
	usageMust(t, json.Unmarshal(encoded, &restored))
	path := filepath.Join(t.TempDir(), "usage.sqlite")
	record := session("root", "project")
	usageMust(t, SaveSessionTo(path, &record))
	conn, err := open(path)
	usageMust(t, err)
	defer conn.Close()
	usageMust(t, recordTurnSelection(conn, "root", "turn", &restored))
	var model, identity string
	usageMust(t, conn.QueryRow(`SELECT model, model_identity FROM session_turn_selections WHERE session_id='root' AND command_id='turn'`).Scan(&model, &identity))
	if model != "opus" || identity != "claude-opus-5-5" {
		t.Fatalf("selection: %q %q", model, identity)
	}
}

func TestUsageTreeAndSummaryRespectContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-cancel.sqlite")
	record := session("root", "project")
	usageMust(t, SaveSessionTo(path, &record))
	connection, err := openReader(path)
	usageMust(t, err)
	defer connection.Close()
	tx, err := connection.Begin()
	usageMust(t, err)
	defer tx.Rollback()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// The transaction wrapper passes cancellation to the summary's SQL.
	if _, err := sessionSummary(tx.WithContext(ctx), "root"); !errors.Is(err, context.Canceled) {
		t.Fatalf("summary SQL cancellation: %v", err)
	}
	if _, err := loadUsageTreeFromContext(ctx, path, "root"); !errors.Is(err, context.Canceled) {
		t.Fatalf("tree cancellation: %v", err)
	}
}

func TestUsageTreeDoesNotPriceReusedProfileForDifferentHarness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-harness.sqlite")
	for _, id := range []string{"snapshot", "legacy"} {
		record := session(id, "project")
		usageMust(t, SaveSessionTo(path, &record))
		turn := usageCompleted(t, "turn", 2, 1_000_000)
		turn.Usage.OutputTokens = 0
		turn.Usage.TotalTokens = 1_000_000
		usageApplyEvents(t, path, id, []core.MaterializedSessionMutation{
			{Configuration: usageConfiguration(t, map[string]string{"model": "opus"}), ActiveTurn: usageActiveTurn("turn", 1)},
			{ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn},
		})
	}
	conn, err := open(path)
	usageMust(t, err)
	_, err = conn.Exec(`UPDATE session_turn_selections SET profile='reused', harness_kind='codex', model_identity=CASE WHEN session_id='snapshot' THEN 'claude-opus-5-5' ELSE NULL END`)
	usageMust(t, err)
	usageMust(t, conn.Close())
	catalogs := core.ModelCatalogs{"reused": {{Value: "opus", Name: "Opus 5"}}}
	pricing := UsagePricingContext{Catalogs: &catalogs, ProfileHarness: map[string]core.HarnessKind{"reused": core.HarnessKindClaude}}
	legacy, err := loadUsageTreeFromContext(context.Background(), path, "legacy", pricing)
	usageMust(t, err)
	if legacy.Summary.Coverage.MissingCostTurns != 1 || legacy.Summary.Coverage.EstimatedCostTurns != 0 {
		t.Fatalf("reused profile priced legacy turn: %+v", legacy.Summary)
	}
	snapshot, err := loadUsageTreeFromContext(context.Background(), path, "snapshot", pricing)
	usageMust(t, err)
	if snapshot.Summary.TurnCostUsdTicks != 4*core.UsdTicksPerDollar || snapshot.Summary.Coverage.EstimatedCostTurns != 1 {
		t.Fatalf("stored model identity not priced: %+v", snapshot.Summary)
	}
}
