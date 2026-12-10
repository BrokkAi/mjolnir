package store

import (
	"database/sql"
	"fmt"
	"strings"
)

// subagentReportMarkSources are the tables whose rows the daemon's report
// reconcile reads for a child, and the column of each that names the child.
// A write to any of them moves the child's `input_seq` (see
// subagentReportMarksSQL), so a reconcile that recorded a check at an
// `input_seq` knows nothing it reads has changed while the counter still has
// that value.
//
// `materialized_transcript_items` is deliberately absent. The reconcile reads
// a child's answer from it, but every writer of that table (a projection page
// and a full replacement) also updates the child's `materialized_sessions` row
// in the same transaction, which this list does cover.
var subagentReportMarkSources = []struct{ table, column string }{
	{"materialized_sessions", "session_id"},
	{"materialized_queued_prompts", "session_id"},
	{"session_turn_usage", "session_id"},
	{"subagent_handbacks", "child_session_id"},
	{"subagent_turn_handbacks", "session_id"},
	{"mailbox_outbox", "target_session_id"},
	{"mailbox_delivery_state", "session_id"},
	{"startup_steps", "session_id"},
}

// subagentReportMarkTriggerNames is every trigger subagentReportMarksSQL
// creates, for tests that rewind the revision.
func subagentReportMarkTriggerNames() []string {
	names := []string{
		"subagent_report_marks_subagent_sessions_insert",
		"subagent_report_marks_subagent_sessions_update",
		"subagent_report_marks_sessions_update",
	}
	for _, source := range subagentReportMarkSources {
		for _, event := range []string{"insert", "update", "delete"} {
			names = append(names, fmt.Sprintf("subagent_report_marks_%s_%s", source.table, event))
		}
	}
	return names
}

// subagentReportMarksSQL creates the report marks of revision 191.
//
// One row per sub-agent child holds two counters. `input_seq` moves, in the
// transaction that makes the change, on every write to a row the report
// reconcile reads for that child. `checked_seq` is the `input_seq` at which a
// reconcile last reached a conclusion that rests on stored rows alone. A child
// whose counters differ has changed since it was last checked.
//
// The counters live beside `subagent_sessions`, not in it: the daemon's
// committed-state observer publishes a change of that table as a relation
// change, and a counter that moves on every projected event must not.
func subagentReportMarksSQL() string {
	var sql strings.Builder
	sql.WriteString(`
CREATE TABLE IF NOT EXISTS subagent_report_marks (
    child_session_id TEXT PRIMARY KEY REFERENCES subagent_sessions(child_session_id) ON DELETE CASCADE,
    input_seq INTEGER NOT NULL DEFAULT 1,
    checked_seq INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX IF NOT EXISTS subagent_report_marks_unchecked
    ON subagent_report_marks(child_session_id) WHERE input_seq <> checked_seq;
INSERT OR IGNORE INTO subagent_report_marks(child_session_id) SELECT child_session_id FROM subagent_sessions;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_subagent_sessions_insert
AFTER INSERT ON subagent_sessions BEGIN
    INSERT OR IGNORE INTO subagent_report_marks(child_session_id) VALUES (NEW.child_session_id);
END;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_subagent_sessions_update
AFTER UPDATE OF record_json, parent_session_id ON subagent_sessions BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id = NEW.child_session_id;
END;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_sessions_update
AFTER UPDATE ON sessions BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id IN (OLD.session_id, NEW.session_id);
END;
`)
	for _, source := range subagentReportMarkSources {
		table, column := source.table, source.column
		fmt.Fprintf(&sql, `
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_%[1]s_insert AFTER INSERT ON %[1]s BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id = NEW.%[2]s;
END;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_%[1]s_update AFTER UPDATE ON %[1]s BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id IN (OLD.%[2]s, NEW.%[2]s);
END;
CREATE TRIGGER IF NOT EXISTS subagent_report_marks_%[1]s_delete AFTER DELETE ON %[1]s BEGIN
    UPDATE subagent_report_marks SET input_seq = input_seq + 1 WHERE child_session_id = OLD.%[2]s;
END;
`, table, column)
	}
	return sql.String()
}

// SubagentReportMark is one child's report counter as read from the store.
type SubagentReportMark struct {
	ChildSessionID string
	// InputSeq is the counter's value when it was read. A check recorded at
	// this value is void if the counter has moved since.
	InputSeq int64
}

// UncheckedSubagentReportParents are the parents with at least one child
// whose stored report inputs changed since a reconcile last checked it. The
// scan is forced onto the partial index so its cost follows the number of
// changed children, not the number of children there are.
func UncheckedSubagentReportParents() ([]string, error) {
	return uncheckedSubagentReportParentsFrom(DatabasePath())
}

func uncheckedSubagentReportParentsFrom(path string) ([]string, error) {
	connection, err := openReader(path)
	if err != nil {
		return nil, err
	}
	defer connection.Close()
	parents, err := queryTextColumn(connection, `SELECT DISTINCT s.parent_session_id
         FROM subagent_report_marks m INDEXED BY subagent_report_marks_unchecked
         JOIN subagent_sessions s ON s.child_session_id = m.child_session_id
         WHERE m.input_seq <> m.checked_seq
         ORDER BY s.parent_session_id`)
	return nonNilSlice(parents), err
}

// ReadSubagentReportMarks are the counters of the parent's children that
// changed since they were last checked, and of the parent's children among
// `also`, read in one snapshot. Read them before reading anything a check
// would rest on.
func ReadSubagentReportMarks(parent string, also []string) ([]SubagentReportMark, error) {
	return readSubagentReportMarksFrom(DatabasePath(), parent, also)
}

func readSubagentReportMarksFrom(path string, parent string, also []string) ([]SubagentReportMark, error) {
	connection, done, err := openReadSnapshot(path)
	if err != nil {
		return nil, err
	}
	defer done()
	encoded, err := databaseMarshalJSON(nonNilSlice(also))
	if err != nil {
		return nil, err
	}
	rows, err := connection.Query(`SELECT m.child_session_id, m.input_seq
         FROM subagent_report_marks m JOIN subagent_sessions s ON s.child_session_id = m.child_session_id
         WHERE s.parent_session_id = ?1
           AND (m.input_seq <> m.checked_seq OR m.child_session_id IN (SELECT value FROM json_each(?2)))
         ORDER BY s.rowid`, parent, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var marks []SubagentReportMark
	for rows.Next() {
		var mark SubagentReportMark
		if err := rows.Scan(&mark.ChildSessionID, &mark.InputSeq); err != nil {
			return nil, err
		}
		marks = append(marks, mark)
	}
	return marks, rows.Err()
}

// ReadSubagentReportMarksForChildren reads only the named children of parent.
func ReadSubagentReportMarksForChildren(parent string, children []string) ([]SubagentReportMark, error) {
	if len(children) == 0 {
		return nil, nil
	}
	connection, done, err := openReadSnapshot(DatabasePath())
	if err != nil {
		return nil, err
	}
	defer done()
	encoded, err := databaseMarshalJSON(children)
	if err != nil {
		return nil, err
	}
	rows, err := connection.Query(`SELECT m.child_session_id, m.input_seq
 FROM subagent_report_marks m JOIN subagent_sessions s ON s.child_session_id = m.child_session_id
 WHERE s.parent_session_id = ?1 AND m.child_session_id IN (SELECT value FROM json_each(?2))
 ORDER BY s.rowid`, parent, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var marks []SubagentReportMark
	for rows.Next() {
		var mark SubagentReportMark
		if err := rows.Scan(&mark.ChildSessionID, &mark.InputSeq); err != nil {
			return nil, err
		}
		marks = append(marks, mark)
	}
	return marks, rows.Err()
}

// RecordSubagentReportChecks records that a reconcile reached a conclusion
// for each child from stored rows alone, having read the child's counter at
// the given value before it read those rows. A child whose counter has moved
// since is left unchecked, so the next reconcile examines it again.
func RecordSubagentReportChecks(checks []SubagentReportMark) error {
	if len(checks) == 0 {
		return nil
	}
	pending := append([]SubagentReportMark(nil), checks...)
	_, err := submitDatabaseWrite("record_subagent_report_checks", func(connection *Connection) (unitResult, error) {
		return unitResult{}, recordSubagentReportChecks(connection, pending)
	})
	return err
}

func recordSubagentReportChecks(connection *Connection, checks []SubagentReportMark) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, check := range checks {
		if _, err := tx.Exec(`UPDATE subagent_report_marks SET checked_seq = ?2
             WHERE child_session_id = ?1 AND input_seq = ?2`, check.ChildSessionID, check.InputSeq); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// subagentReportMarkRow is a child's stored counters, for tests.
func subagentReportMarkRow(connection Queryer, child string) (input, checked int64, found bool, err error) {
	err = connection.QueryRow("SELECT input_seq, checked_seq FROM subagent_report_marks WHERE child_session_id = ?1", child).Scan(&input, &checked)
	if err == sql.ErrNoRows {
		return 0, 0, false, nil
	}
	return input, checked, err == nil, err
}

// SettleCommittedPublication returns once the daemon's writer has published
// every write it committed before this call, so a reader of the committed
// in-memory records sees at least what a store read just before the call
// showed. The writer commits a write and then publishes it, in one job; a
// store reader can see the commit before the publication. A job queued behind
// the committed one cannot start before that publication is done.
//
// A process without the writer has no publication to wait for.
func SettleCommittedPublication() error {
	if !DatabaseWriterInstalled() {
		return nil
	}
	_, err := submitDatabaseWrite("settle committed publication", func(*Connection) (unitResult, error) {
		return unitResult{}, nil
	})
	return err
}
