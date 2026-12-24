package store

import "fmt"

// unfinishedTurnsSQL is every turn that started and has no completion report:
// it has a selection and no row in tokenUsageRows. All the usage reports count
// these rows. A turn that a restore lost stays here, because its usage is
// missing from the totals. An active turn always has a selection: the page that
// starts it records one, and no complete projection is installed with a turn.
//
// running is whether the turn is its session's active turn, which a park
// question never is. started_at_ms can be NULL for a selection written before
// revision 182. Such a selection can also be a steered wake, which is not a
// turn of its own. ReconcileLegacyTurnSelectionsBatch deletes those from the
// recorded events; this query must not read the events again, because that work
// would grow with a session's history.
//
// CROSS JOIN is deliberate: it makes SQLite read session_unfinished_turns first
// and look up each selection, instead of scanning every selection ever made.
const unfinishedTurnsSQL = `(SELECT o.session_id, o.command_id, s.profile, s.harness_kind,
        m.session_id IS NOT NULL AS running,
        COALESCE(s.started_at_ms,
            CASE WHEN json_extract(m.active_turn_json, '$.steered_into') IS NOT NULL
                      AND m.running_started_at_ms IS NOT NULL
                 THEN MIN(m.running_started_at_ms, json_extract(m.active_turn_json, '$.started_at_ms'))
            END, json_extract(m.active_turn_json, '$.started_at_ms')) AS started_at_ms
    FROM session_unfinished_turns o
    CROSS JOIN session_turn_selections s ON s.session_id=o.session_id AND s.command_id=o.command_id
    LEFT JOIN materialized_sessions m ON m.session_id=o.session_id
        AND o.command_id=COALESCE(json_extract(m.active_turn_json, '$.steered_into'),
                                  json_extract(m.active_turn_json, '$.command_id')))`

// migrateUnfinishedTurns adds the set of turns without a completion report.
//
// Compatible: the triggers keep the set right for the writes of older builds,
// which do not know it. A selection can be recorded after its usage, when a
// replay starts a finished turn again, so its insert checks for usage. Usage
// rows are only inserted or replaced, never deleted; a replace fires the insert
// trigger. The backfill reads keys, not turn bodies. The dropped index served
// only the query that this set replaces.
func migrateUnfinishedTurns(connection *Connection) error {
	const noUsage = `NOT EXISTS (SELECT 1 FROM session_turn_usage u
            WHERE u.session_id=%[1]s.session_id AND u.command_id=%[1]s.command_id)
        AND NOT EXISTS (SELECT 1 FROM session_quiet_turn_usage u
            WHERE u.session_id=%[1]s.session_id AND u.command_id=%[1]s.command_id)`
	const forget = `DELETE FROM session_unfinished_turns WHERE session_id=%[1]s.session_id AND command_id=%[1]s.command_id;`
	_, err := connection.Exec(fmt.Sprintf(`BEGIN IMMEDIATE;
        CREATE TABLE IF NOT EXISTS session_unfinished_turns (
            session_id TEXT NOT NULL,
            command_id TEXT NOT NULL,
            PRIMARY KEY(session_id, command_id)
        ) STRICT, WITHOUT ROWID;
        INSERT OR IGNORE INTO session_unfinished_turns
            SELECT session_id, command_id FROM session_turn_selections s WHERE %[2]s;
        CREATE TRIGGER IF NOT EXISTS unfinished_turn_started AFTER INSERT ON session_turn_selections
            WHEN %[3]s
            BEGIN INSERT INTO session_unfinished_turns VALUES (NEW.session_id, NEW.command_id); END;
        CREATE TRIGGER IF NOT EXISTS unfinished_turn_deleted AFTER DELETE ON session_turn_selections
            BEGIN %[4]s END;
        CREATE TRIGGER IF NOT EXISTS unfinished_turn_reported AFTER INSERT ON session_turn_usage
            BEGIN %[5]s END;
        CREATE TRIGGER IF NOT EXISTS unfinished_quiet_turn_reported AFTER INSERT ON session_quiet_turn_usage
            BEGIN %[5]s END;
        DROP INDEX IF EXISTS materialized_sessions_active_usage;
        INSERT INTO schema_migrations(version, applied_at)
            VALUES (%[1]d, strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now'));
        PRAGMA user_version=%[1]d;
        COMMIT;`, unfinishedTurnsRevision, fmt.Sprintf(noUsage, "s"), fmt.Sprintf(noUsage, "NEW"),
		fmt.Sprintf(forget, "OLD"), fmt.Sprintf(forget, "NEW")))
	return err
}
