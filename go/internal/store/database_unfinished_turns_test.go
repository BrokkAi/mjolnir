package store

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// dropUnfinishedTurnsSQL undoes unfinishedTurnsRevision, except its ledger row.
const dropUnfinishedTurnsSQL = `DROP TRIGGER unfinished_turn_started; DROP TRIGGER unfinished_turn_deleted;
    DROP TRIGGER unfinished_turn_reported; DROP TRIGGER unfinished_quiet_turn_reported;
    DROP TABLE session_unfinished_turns;
    CREATE INDEX materialized_sessions_active_usage
        ON materialized_sessions(json_extract(active_turn_json, '$.started_at_ms'),
            session_id, json_extract(active_turn_json, '$.command_id'))
        WHERE active_turn_json IS NOT NULL;`

// usageCoverages is the coverage of a store's only session in every report that
// counts unfinished turns.
func usageCoverages(t *testing.T, path, sessionID string, now int64) map[string]core.UsageCoverage {
	t.Helper()
	report := usageReportLoad(t, path, core.SessionUsageQuery{IncludeSuspended: true}, now)
	if len(report.Sessions) != 1 {
		t.Fatalf("the report's sessions are %+v", report.Sessions)
	}
	return map[string]core.UsageCoverage{
		"page":   dtMust(loadSessionUsageFrom(path, sessionID, 0, 10)).Coverage,
		"tree":   dtMust(loadUsageTreeFrom(path, sessionID)).Summary.Coverage,
		"rollup": dtMust(loadUsageRollupFrom(context.Background(), path, core.UsageRollupQuery{}, UsagePricingContext{}, nil, nil)).Coverage,
		"report": report.Sessions[0].Coverage,
	}
}

func TestUsageReadersAgreeOnUnfinishedTurnsAcrossRestoreAndReplay(t *testing.T) {
	const now = 100 * core.HourMs
	path := dtDatabase(t, "unfinished.sqlite")
	record := session("root", "project")
	dtOK(t, SaveSessionTo(path, &record))
	turn := core.MaterializedTurn{CommandID: "turn", TurnStartPosition: 1, StartedAtMs: now - 10}
	active := &turn
	start := core.MaterializedSessionMutation{ActiveTurn: &active}
	outcome := usageCompleted(t, "turn", 2, 20)
	outcome.CompletedAtMs = now
	expect := func(when string, unfinished uint64) {
		t.Helper()
		for reader, coverage := range usageCoverages(t, path, record.ID, now) {
			if coverage.UnfinishedTurns != unfinished {
				t.Fatalf("%s the %s has %+v, want %d unfinished", when, reader, coverage, unfinished)
			}
		}
	}
	restore := func() {
		t.Helper()
		idle := core.MaterializedSessionEmpty(record.ID)
		dtOK(t, SaveMaterializedSessionTo(path, &idle))
	}
	inHour := func(hour int64) uint64 {
		t.Helper()
		return usageReportLoad(t, path, core.SessionUsageQuery{HourStartMs: &hour, IncludeSuspended: true}, now).Sessions[0].Coverage.UnfinishedTurns
	}

	usageApplyEvents(t, path, record.ID, []core.MaterializedSessionMutation{start})
	expect("while the turn runs", 1)
	// It started in the hour before this one and still runs.
	if before, current := inHour(now-core.HourMs), inHour(now); before != 1 || current != 1 {
		t.Fatalf("the running turn is in the hours %d and %d times", before, current)
	}

	// The restored snapshot has no active turn: the turn's usage is lost.
	restore()
	expect("after a restore", 1)
	if before, current := inHour(now-core.HourMs), inHour(now); before != 1 || current != 0 {
		t.Fatalf("the lost turn is in the hours %d and %d times", before, current)
	}

	usageApplyEvents(t, path, record.ID, []core.MaterializedSessionMutation{
		start, {ActiveTurn: usageClearedTurn(), LastTurnOutcome: &outcome},
	})
	expect("after the replay reports the turn", 0)

	// A second replay starts the turn again, but its usage is already recorded.
	restore()
	usageApplyEvents(t, path, record.ID, []core.MaterializedSessionMutation{start})
	expect("while a replay repeats a reported turn", 0)
}

func TestUnfinishedTurnsMigrationBackfillsAndFollowsOlderWriters(t *testing.T) {
	path := dtDatabase(t, "unfinished-migration.sqlite")
	record := session("root", "project")
	dtOK(t, SaveSessionTo(path, &record))
	connection := schemaTestWriter(t, path)
	fresh := schemaTestTexts(t, connection, "SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL ORDER BY type, name")
	floor := *schemaTestState(t, connection).minimumCompatible
	schemaTestExec(t, connection, "UPDATE schema_compatibility SET minimum_compatible_version=?1", mirrorManifestRevision)
	schemaTestExec(t, connection, dropUnfinishedTurnsSQL+fmt.Sprintf(
		"DELETE FROM schema_migrations WHERE version>%[1]d; PRAGMA user_version=%[1]d;", unfinishedTurnsRevision-1))

	// The statements of the builds before this revision.
	start := func(command string) {
		t.Helper()
		schemaTestExec(t, connection, `INSERT INTO session_turn_selections(session_id, command_id, started_at_ms)
            VALUES ('root', ?1, 1) ON CONFLICT(session_id, command_id) DO NOTHING`, command)
	}
	report := func(table, command string) {
		t.Helper()
		outcome := usageCompleted(t, command, 2, 20)
		schemaTestExec(t, connection, "INSERT OR REPLACE INTO "+table+"(session_id, command_id, completed_ordinal, body) VALUES ('root', ?1, 2, ?2)",
			command, dtMust(serializeTurnOutcome(&outcome)))
	}
	expect := func(when string, commands ...string) {
		t.Helper()
		if got := schemaTestTexts(t, connection, "SELECT command_id FROM session_unfinished_turns ORDER BY 1"); !slices.Equal(got, commands) {
			t.Fatalf("%s the unfinished turns are %q, want %q", when, got, commands)
		}
	}
	for _, command := range []string{"open", "reported", "quiet"} {
		start(command)
	}
	report("session_turn_usage", "reported")
	report("session_quiet_turn_usage", "quiet")

	schemaTestMust(t, migrateSchema(connection, nil))
	state := schemaTestState(t, connection)
	if state.revision != schemaVersion || *state.minimumCompatible != floor || floor != minimumCompatibleVersion {
		t.Fatalf("revision %d with floor %d, want %d and %d", state.revision, *state.minimumCompatible, schemaVersion, floor)
	}
	if upgraded := schemaTestTexts(t, connection, "SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL ORDER BY type, name"); !reflect.DeepEqual(upgraded, fresh) {
		t.Fatalf("the upgraded schema is %q, want %q", upgraded, fresh)
	}
	expect("after the upgrade", "open")

	start("next")
	start("next question")
	start("wake")
	// A replay records a reported turn's start again.
	schemaTestExec(t, connection, "DELETE FROM session_turn_selections WHERE command_id='reported'")
	start("reported")
	start("quiet")
	expect("after older writes", "next", "next question", "open", "wake")
	for range 2 {
		report("session_turn_usage", "next")
		report("session_quiet_turn_usage", "next question")
	}
	start("next")
	schemaTestExec(t, connection, "DELETE FROM session_turn_selections WHERE command_id='wake'")
	expect("after older reports", "open")
}
