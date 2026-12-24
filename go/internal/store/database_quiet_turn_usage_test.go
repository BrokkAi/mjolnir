package store

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

const (
	quietTurnSession = "parked"
	// quietTurnHour is an exact clock hour, so both turns are in one bucket.
	quietTurnHour = int64(1_800_000_000_000)
)

// quietTurnEvents is a person's turn followed by the park question's, each
// with the usage its worker reported.
// While the agent answers, the harness changes the session's model.
func quietTurnEvents(t *testing.T, question string) []core.RelayObservation {
	t.Helper()
	var changed acpschema.SessionUpdate
	dtOK(t, json.Unmarshal([]byte(`{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","name":"Model","category":"model",
		"type":"select","currentValue":"gpt-6-sol","options":[{"value":"gpt-6-sol","name":"Sol"}]}]}`), &changed))
	usage := func(input, output uint64) *core.TokenUsage {
		return &core.TokenUsage{Scope: core.UsageScopeTurn, TotalTokens: input + output, InputTokens: input, OutputTokens: output}
	}
	return []core.RelayObservation{
		core.RelayObservationCommandQueued{CommandID: "person", Command: core.RelayCommandPrompt{}, CreatedAtMs: quietTurnHour},
		core.RelayObservationCommandStarted{CommandID: "person", StartedAtMs: quietTurnHour},
		core.RelayObservationCommandCompleted{CommandID: "person", Outcome: core.RelayCommandOutcomePrompt{StopReason: "end_turn", Usage: usage(1000, 100)}},
		core.RelayObservationCommandQueued{CommandID: question, Command: core.RelayCommandParkQuestion{}, CreatedAtMs: quietTurnHour},
		core.RelayObservationCommandStarted{CommandID: question, StartedAtMs: quietTurnHour},
		core.RelayObservationSessionUpdate{Quiet: true, Update: changed},
		core.RelayObservationCommandCompleted{CommandID: question, Outcome: core.RelayCommandOutcomePrompt{StopReason: "end_turn", Usage: usage(30, 7), Quiet: true}},
	}
}

// The usage of a park question that the agent only answered is in every usage
// report, and nothing that reads the session's turns can see it.
func TestQuietTurnIsCountedAsUsageAndNotAsATurn(t *testing.T) {
	path := dtDatabase(t, "quiet.sqlite")
	record := session(quietTurnSession, "project")
	dtOK(t, SaveSessionTo(path, &record))
	question := core.ParkQuestionCommandID(3)
	events := quietTurnEvents(t, question)
	empty := core.MaterializedSessionEmpty(quietTurnSession)
	empty.Configuration = *usageConfiguration(t, map[string]string{"model": "gpt-6-astra", "effort": "high"})
	commit := func(live *core.MaterializedSession, observations []core.RelayObservation) {
		t.Helper()
		for _, observation := range observations {
			event := core.RelayEvent{
				Format: core.RelayEventFormatV1, Ordinal: live.AppliedEventOrdinal + 1, PreviousDigest: live.AppliedEventDigest,
				RecordedAtMs: quietTurnHour + int64(live.AppliedEventOrdinal) + 1, Observation: observation,
			}
			switch observation := observation.(type) {
			case core.RelayObservationCommandQueued:
				event.CommandID = &observation.CommandID
			case core.RelayObservationCommandStarted:
				event.CommandID = &observation.CommandID
			case core.RelayObservationCommandCompleted:
				event.CommandID = &observation.CommandID
			default:
			}
			event.Digest = dtMust(core.RelayEventDigest(&event))
			mutation := dtMust(transcript.ProjectRelayEvent(live, &event)).Mutation
			dtOK(t, dtApplyPage(path, quietTurnSession, dtPageApply(event.Ordinal, event.PreviousDigest, event.Digest, mutation)))
			dtOK(t, transcript.ApplyCommittedProjectionEvent(live, &event, mutation))
		}
	}
	dtOK(t, SaveMaterializedSessionTo(path, &empty))
	live := dtCloneSession(empty)
	commit(&live, events[:3])

	connection := dtOpen(t, path)
	type turnState struct {
		turns  int64
		last   string
		events int64
		latest []projectedTurnSummary
		report *ChildReportView
	}
	observeTurns := func() turnState {
		t.Helper()
		return turnState{
			turns:  schemaTestInt(t, connection, "SELECT count(*) FROM session_turn_usage"),
			last:   schemaTestText(t, connection, "SELECT last_turn_outcome_json FROM materialized_sessions"),
			events: schemaTestInt(t, connection, "SELECT count(*) FROM api_events"),
			latest: dtMust(projectedTurnSummaries(connection, quietTurnSession)),
			report: dtMust(LoadChildReportView(connection, quietTurnSession)),
		}
	}
	before := observeTurns()

	commit(&live, events[3:6])
	if model := live.Configuration.Values["model"]; model != "gpt-6-sol" {
		t.Fatalf("the model during the question is %v", model)
	}
	for reader, coverage := range usageCoverages(t, path, quietTurnSession, quietTurnHour+1000) {
		if coverage.RecordedTurns != 1 || coverage.UnfinishedTurns != 1 {
			t.Fatalf("while the question runs the %s has %+v", reader, coverage)
		}
	}
	commit(&live, events[6:])

	check := func(when string) {
		t.Helper()
		if after := observeTurns(); !reflect.DeepEqual(after, before) {
			t.Fatalf("%s the session's turns are %+v, want %+v", when, after, before)
		}
		page := dtMust(loadSessionUsageFrom(path, quietTurnSession, 0, 10))
		if len(page.Turns) != 2 || page.Turns[0].CommandID != "person" || page.Turns[1].CommandID != question ||
			page.LatestSeq != 7 || page.NextAfterSeq != 7 {
			t.Fatalf("%s the usage page lists %+v", when, page)
		}
		if usage := page.Turns[1].Usage; usage == nil || usage.TotalTokens != 37 {
			t.Fatalf("%s the question's usage is %+v", when, usage)
		}
		if rest := dtMust(loadSessionUsageFrom(path, quietTurnSession, 3, 1)); len(rest.Turns) != 1 || rest.Turns[0].CommandID != question {
			t.Fatalf("%s the usage page after the person's turn lists %+v", when, rest.Turns)
		}
		complete := func(name string, coverage core.UsageCoverage, totals map[string]core.UsageCounterTotal, models int) {
			t.Helper()
			if coverage.RecordedTurns != 2 || coverage.FullTurnReports != 2 || coverage.UnfinishedTurns != 0 ||
				totals["total_tokens"].Tokens != 1137 || models != 1 {
				t.Fatalf("%s the %s has %+v, %+v and %d models", when, name, coverage, totals, models)
			}
		}
		complete("usage page", page.Coverage, page.Totals, len(page.ByModel))
		tree := dtMust(loadUsageTreeFrom(path, quietTurnSession))
		complete("usage tree", tree.Summary.Coverage, tree.Summary.Totals, len(tree.Summary.ByModel))
		profile := record.LastProfile
		rollup := dtMust(loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{Profile: &profile}, UsagePricingContext{}, nil, nil))
		complete("rollup", rollup.Coverage, rollup.Totals, len(rollup.ByModel))
		report := usageReportLoad(t, path, core.SessionUsageQuery{IncludeSuspended: true, Profile: &profile}, quietTurnHour+1000)
		if len(report.Sessions) != 1 || len(report.Sessions[0].Models) != 1 {
			t.Fatalf("%s the report's sessions are %+v", when, report.Sessions)
		}
		model := report.Sessions[0].Models[0]
		if model.Model == nil || *model.Model != "gpt-6-astra" || model.CostUsdTicks.Unknown {
			t.Fatalf("%s the report prices %+v", when, model)
		}
		complete("report", report.Sessions[0].Coverage, model.Totals, 1)
		buckets := dtMust(hourlyRoleDemandBuckets(connection, quietTurnHour, quietTurnHour+1000, core.ModelCatalogs{}))
		if len(buckets) != 1 || buckets[0].PricedTurns != 2 || buckets[0].UnpricedTurns != 0 {
			t.Fatalf("%s the hourly demand is %+v", when, buckets)
		}
	}
	check("after the answer")

	// A projection rebuilt from the journal records the same turns again.
	dtOK(t, SaveMaterializedSessionTo(path, &empty))
	live = dtCloneSession(empty)
	schemaTestExec(t, connection, "DELETE FROM api_events")
	commit(&live, events)
	check("after a replay")

	// Accounting outlives the session, as for its other turns.
	schemaTestExec(t, connection, "DELETE FROM sessions WHERE session_id=?1", quietTurnSession)
	if schemaTestExists(t, connection, "PRAGMA foreign_key_check") {
		t.Fatal("foreign key violation")
	}
	tree := dtMust(loadUsageTreeFrom(path, quietTurnSession))
	if tree.Summary.Coverage.RecordedTurns != 2 {
		t.Fatalf("after deletion the usage tree has %+v", tree.Summary.Coverage)
	}
}

func TestQuietTurnUsageMigrationKeepsRecordedTurns(t *testing.T) {
	path := dtDatabase(t, "quiet-migration.sqlite")
	record := session("kept", "project")
	dtOK(t, SaveSessionTo(path, &record))
	turn := usageCompleted(t, "turn", 2, 20)
	usageApplyEvents(t, path, record.ID, []core.MaterializedSessionMutation{
		{ActiveTurn: usageActiveTurn("turn", 1)}, {ActiveTurn: usageClearedTurn(), LastTurnOutcome: &turn},
	})
	connection := schemaTestWriter(t, path)
	fresh := schemaTestTexts(t, connection, "SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL ORDER BY type, name")
	floor := *schemaTestState(t, connection).minimumCompatible
	body := schemaTestText(t, connection, "SELECT body FROM session_turn_usage")
	schemaTestExec(t, connection, dropUnfinishedTurnsSQL)
	schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", mirrorManifestRevision)
	schemaTestExec(t, connection, fmt.Sprintf("DROP TABLE session_quiet_turn_usage; DELETE FROM schema_migrations WHERE version>%[1]d; PRAGMA user_version=%[1]d;",
		quietTurnUsageRevision-1))

	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	if state.revision != schemaVersion || *state.minimumCompatible != floor || floor != minimumCompatibleVersion {
		t.Fatalf("revision %d with floor %d, want %d and %d", state.revision, *state.minimumCompatible, schemaVersion, floor)
	}
	if upgraded := schemaTestTexts(t, connection, "SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL ORDER BY type, name"); !reflect.DeepEqual(upgraded, fresh) {
		t.Fatalf("the upgraded schema is %q, want %q", upgraded, fresh)
	}
	if kept := schemaTestText(t, connection, "SELECT body FROM session_turn_usage"); kept != body {
		t.Fatalf("the recorded turn is %s, want %s", kept, body)
	}
	if page := dtMust(loadSessionUsageFrom(path, record.ID, 0, 10)); len(page.Turns) != 1 || page.Coverage.FullTurnReports != 1 {
		t.Fatalf("the usage after the upgrade is %+v", page)
	}
}

// Hard-won: 5c511bda05: a store that recorded the withdrawn revision 218 never got session_quiet_turn_usage
func TestStoresThatRecordedARenumberedRevisionGetEveryMigration(t *testing.T) {
	const dropParkedSource = "ALTER TABLE worker_restart_intents DROP COLUMN parked_source_json;"
	for name, was := range map[string]struct {
		revision int64
		undo     string
	}{
		"218 as the withdrawn oracle digest": {218, dropUnfinishedTurnsSQL + "DROP TABLE session_quiet_turn_usage;" + dropParkedSource +
			"ALTER TABLE subagent_sessions ADD COLUMN oracle_instructions_digest TEXT;"},
		"218 as quiet turns":                       {218, dropUnfinishedTurnsSQL + dropParkedSource},
		"218 as parked source":                     {218, dropUnfinishedTurnsSQL + "DROP TABLE session_quiet_turn_usage;"},
		"219 as parked source":                     {219, dropUnfinishedTurnsSQL},
		"219 as parked source without quiet turns": {219, dropUnfinishedTurnsSQL + "DROP TABLE session_quiet_turn_usage;"},
		"219 as unfinished turns":                  {219, dropParkedSource},
		"220 as parked source":                     {220, ""},
		"220 as parked source without the others":  {220, dropUnfinishedTurnsSQL + "DROP TABLE session_quiet_turn_usage;"},
	} {
		t.Run(name, func(t *testing.T) {
			connection := schemaTestWriter(t, dtDatabase(t, "renumbered.sqlite"))
			shape := func() []string {
				return schemaTestTexts(t, connection, `SELECT m.type || ' ' || m.name || ' ' || COALESCE(c.name, '') FROM sqlite_schema m
                    LEFT JOIN pragma_table_info(m.name) c WHERE COALESCE(c.name, '')<>'oracle_instructions_digest' ORDER BY 1`)
			}
			fresh := shape()
			schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", mirrorManifestRevision)
			schemaTestExec(t, connection, was.undo+fmt.Sprintf(`DELETE FROM schema_migrations WHERE version>=%[1]d;
                INSERT INTO schema_migrations(version, applied_at) VALUES (%[1]d, ''); PRAGMA user_version=%[1]d;`, was.revision))

			schemaTestMust(t, migrateSchema(connection, nil))
			if state := schemaTestState(t, connection); state.revision != schemaVersion {
				t.Fatalf("revision %d, want %d", state.revision, schemaVersion)
			}
			if upgraded := shape(); !reflect.DeepEqual(upgraded, fresh) {
				t.Fatalf("the upgraded schema is %q, want %q", upgraded, fresh)
			}
		})
	}
}
