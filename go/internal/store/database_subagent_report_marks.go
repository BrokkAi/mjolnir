package store

import "database/sql"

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
         FROM subagent_report_marks m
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
         WHERE s.parent_session_id = $1
           AND (m.input_seq <> m.checked_seq OR m.child_session_id IN (SELECT jsonb_array_elements_text(mj_json($2))))
         ORDER BY s.row_seq`, parent, string(encoded))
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
 WHERE s.parent_session_id = $1 AND m.child_session_id IN (SELECT jsonb_array_elements_text(mj_json($2)))
 ORDER BY s.row_seq`, parent, string(encoded))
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
	tx, err := connection.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, check := range checks {
		if _, err := tx.Exec(`UPDATE subagent_report_marks SET checked_seq = $2
             WHERE child_session_id = $1 AND input_seq = $2`, check.ChildSessionID, check.InputSeq); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// subagentReportMarkRow is a child's stored counters, for tests.
func subagentReportMarkRow(connection Queryer, child string) (input, checked int64, found bool, err error) {
	err = connection.QueryRow("SELECT input_seq, checked_seq FROM subagent_report_marks WHERE child_session_id = $1", child).Scan(&input, &checked)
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
