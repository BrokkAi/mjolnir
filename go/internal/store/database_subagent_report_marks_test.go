package store

import (
	"path/filepath"
	"slices"
	"testing"
)

const (
	reportMarkParent   = "11111111111111111111111111111111"
	reportMarkChild    = "22222222222222222222222222222222"
	reportMarkSibling  = "33333333333333333333333333333333"
	reportMarkOutsider = "44444444444444444444444444444444"
)

// reportMarkStore is a store at revision 190 holding a parent with two
// children and an unrelated session, then upgraded to this build.
func reportMarkStore(t *testing.T) (string, *Connection) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	parent, child := subagentPair(t, path)
	sibling := session(reportMarkSibling, "bundle-1")
	relation := testSubagent(parent.ID, sibling.ID)
	schemaTestMust(t, registerTestSubagent(path, &sibling, &relation))
	schemaTestSaveSession(t, path, session(reportMarkOutsider, "bundle-1"))
	if child.ID != reportMarkChild {
		t.Fatalf("fixture child %s", child.ID)
	}
	stampSchemaVersion(t, path, subagentReportMarksRevision-1)
	return path, schemaTestWriter(t, path)
}

func reportMarkSeq(t *testing.T, connection *Connection, child string) (int64, int64) {
	t.Helper()
	input, checked, found, err := subagentReportMarkRow(connection, child)
	schemaTestMust(t, err)
	if !found {
		t.Fatalf("child %s has no report counters", child)
	}
	return input, checked
}

// Every existing child must be examined once after the upgrade (the counters
// start unequal. Revision 191 itself is compatible; the later finish-pin
// migration fences older daemons that cannot restore pin identities.
func TestSubagentReportMarksMigrationSelectsEveryExistingChildOnce(t *testing.T) {
	path, connection := reportMarkStore(t)
	state := schemaTestState(t, connection)
	schemaTestExpectState(t, state, schemaVersion, minimumCompatibleVersion)

	schemaTestMustFail(t, state.ensureSupportedBy(subagentReportMarksRevision-1), "a pre-pin build")
	schemaTestMustFail(t, state.ensureSupportedBy(agentTextWatermarkRevision-1), "a pre-pin build")
	// A revision-191 writer names only its known columns and leaves the new
	// watermark intact.
	schemaTestExec(t, connection, "UPDATE materialized_sessions SET last_agent_text_at_ms=42 WHERE session_id='"+reportMarkParent+"'")
	schemaTestExec(t, connection, "UPDATE materialized_sessions SET last_activity_at_ms=99 WHERE session_id='"+reportMarkParent+"'")
	if got := schemaTestInt(t, connection, "SELECT last_agent_text_at_ms FROM materialized_sessions WHERE session_id='"+reportMarkParent+"'"); got != 42 {
		t.Fatalf("older writer lost text watermark: %d", got)
	}

	marks, err := readSubagentReportMarksFrom(path, reportMarkParent, nil)
	schemaTestMust(t, err)
	var children []string
	for _, mark := range marks {
		children = append(children, mark.ChildSessionID)
	}
	if !slices.Equal(children, []string{reportMarkChild, reportMarkSibling}) {
		t.Fatalf("children selected after the upgrade %v", children)
	}
	parents, err := uncheckedSubagentReportParentsFrom(path)
	schemaTestMust(t, err)
	if !slices.Equal(parents, []string{reportMarkParent}) {
		t.Fatalf("parents %v", parents)
	}
	if count := schemaTestInt(t, connection, "SELECT count(*) FROM subagent_report_marks"); count != 2 {
		t.Fatalf("%d counters for 2 children", count)
	}

	schemaTestMust(t, recordSubagentReportChecks(connection, marks))
	marks, err = readSubagentReportMarksFrom(path, reportMarkParent, nil)
	schemaTestMust(t, err)
	if len(marks) != 0 {
		t.Fatalf("checked children are still selected: %v", marks)
	}
	// A child asked for by name is returned whether or not it changed.
	marks, err = readSubagentReportMarksFrom(path, reportMarkParent, []string{reportMarkSibling, reportMarkOutsider})
	schemaTestMust(t, err)
	if len(marks) != 1 || marks[0].ChildSessionID != reportMarkSibling {
		t.Fatalf("named children %v", marks)
	}
}

// Each table the reconcile reads for a child must move that child's counter,
// and only that child's, for every kind of write and whichever build wrote it.
// Removing a trigger makes this fail.
func TestSubagentReportMarksMoveOnEveryWriteTheReconcileReads(t *testing.T) {
	path, connection := reportMarkStore(t)
	if _, err := connection.Exec("INSERT OR IGNORE INTO materialized_sessions(session_id) VALUES (?1)", reportMarkChild); err != nil {
		t.Fatal(err)
	}
	child := reportMarkChild
	writes := []struct {
		name string
		sql  string
	}{
		{"sessions update", "UPDATE sessions SET state = state WHERE session_id = ?1"},
		{"subagent relation update", "UPDATE subagent_sessions SET record_json = json_set(record_json, '$.task_name', 'moved') WHERE child_session_id = ?1"},
		{"projection update", "UPDATE materialized_sessions SET last_activity_at_ms = 7 WHERE session_id = ?1"},
		{"queued prompt insert", "INSERT INTO materialized_queued_prompts(session_id, ordinal, command_id, content_json, queued_at_ms) VALUES (?1, 0, 'queued', '[]', 1)"},
		{"queued prompt update", "UPDATE materialized_queued_prompts SET queued_at_ms = 2 WHERE session_id = ?1"},
		{"queued prompt delete", "DELETE FROM materialized_queued_prompts WHERE session_id = ?1"},
		{"turn usage insert", "INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, body) VALUES (?1, 'turn', 1, '{}')"},
		{"turn usage update", "UPDATE session_turn_usage SET completed_ordinal = 2 WHERE session_id = ?1"},
		{"turn usage delete", "DELETE FROM session_turn_usage WHERE session_id = ?1"},
		{"handback insert", "INSERT INTO subagent_handbacks(child_session_id) VALUES (?1)"},
		{"handback update", "UPDATE subagent_handbacks SET handback_message = 'done' WHERE child_session_id = ?1"},
		{"handback delete", "DELETE FROM subagent_handbacks WHERE child_session_id = ?1"},
		{"turn handback insert", "INSERT INTO subagent_turn_handbacks(session_id, root_command_id, message, recorded_at_ms) VALUES (?1, 'root', 'm', 1)"},
		{"turn handback update", "UPDATE subagent_turn_handbacks SET message = 'n' WHERE session_id = ?1"},
		{"turn handback delete", "DELETE FROM subagent_turn_handbacks WHERE session_id = ?1"},
		{"outbox insert", "INSERT INTO mailbox_outbox(event_key, target_session_id, event_json, wake, created_at) VALUES ('key', ?1, '{}', 1, 'now')"},
		{"outbox update", "UPDATE mailbox_outbox SET failure = 'refused' WHERE target_session_id = ?1"},
		{"outbox delete", "DELETE FROM mailbox_outbox WHERE target_session_id = ?1"},
		{"delivery state insert", "INSERT INTO mailbox_delivery_state(session_id, event_key, updated_at_ms) VALUES (?1, 'key', 1)"},
		{"delivery state update", "UPDATE mailbox_delivery_state SET explicitly_acknowledged = 1 WHERE session_id = ?1"},
		{"delivery state delete", "DELETE FROM mailbox_delivery_state WHERE session_id = ?1"},
		{"startup step insert", "INSERT INTO startup_steps(session_id, command_id, step_json) VALUES (?1, 'start', '{}')"},
		{"startup step update", "UPDATE startup_steps SET phase = 'done' WHERE session_id = ?1"},
		{"startup step delete", "DELETE FROM startup_steps WHERE session_id = ?1"},
	}
	for _, write := range writes {
		marks, err := readSubagentReportMarksFrom(path, reportMarkParent, []string{reportMarkChild, reportMarkSibling})
		schemaTestMust(t, err)
		schemaTestMust(t, recordSubagentReportChecks(connection, marks))
		beforeInput, beforeChecked := reportMarkSeq(t, connection, child)
		siblingInput, _ := reportMarkSeq(t, connection, reportMarkSibling)
		if beforeInput != beforeChecked {
			t.Fatalf("%s: counters not equal before the write", write.name)
		}
		schemaTestExec(t, connection, write.sql, child)
		afterInput, afterChecked := reportMarkSeq(t, connection, child)
		if afterInput <= beforeInput || afterChecked != beforeChecked {
			t.Errorf("%s: input %d -> %d, checked %d -> %d; the write left the child looking unchanged", write.name, beforeInput, afterInput, beforeChecked, afterChecked)
		}
		if laterSibling, _ := reportMarkSeq(t, connection, reportMarkSibling); laterSibling != siblingInput {
			t.Errorf("%s: moved the sibling's counter", write.name)
		}
	}
	// A session that is nobody's child gets no counters and no error.
	schemaTestExec(t, connection, "UPDATE sessions SET state = state WHERE session_id = ?1", reportMarkOutsider)
	if count := schemaTestInt(t, connection, "SELECT count(*) FROM subagent_report_marks WHERE child_session_id = ?1", reportMarkOutsider); count != 0 {
		t.Fatalf("an unrelated session gained counters")
	}
}

// A check recorded at a counter value the child has moved past must not
// stick, or the change would go unexamined.
func TestSubagentReportCheckIsVoidWhenTheCounterMovedAfterItWasRead(t *testing.T) {
	path, connection := reportMarkStore(t)
	marks, err := readSubagentReportMarksFrom(path, reportMarkParent, nil)
	schemaTestMust(t, err)
	schemaTestExec(t, connection, "UPDATE sessions SET state = state WHERE session_id = ?1", reportMarkChild)
	schemaTestMust(t, recordSubagentReportChecks(connection, marks))
	unchecked, err := readSubagentReportMarksFrom(path, reportMarkParent, nil)
	schemaTestMust(t, err)
	if len(unchecked) != 1 || unchecked[0].ChildSessionID != reportMarkChild {
		t.Fatalf("still unchecked %v, want only the child written after the read", unchecked)
	}
}

// The relation's creation and removal keep the counters in step.
func TestSubagentReportMarksFollowTheRelation(t *testing.T) {
	path, connection := reportMarkStore(t)
	late := session("55555555555555555555555555555555", "bundle-1")
	relation := testSubagent(reportMarkParent, late.ID)
	schemaTestMust(t, registerTestSubagent(path, &late, &relation))
	if input, checked := reportMarkSeq(t, connection, late.ID); input == checked {
		t.Fatalf("a new child starts checked: %d, %d", input, checked)
	}
	schemaTestExec(t, connection, "DELETE FROM subagent_sessions WHERE child_session_id = ?1", late.ID)
	if count := schemaTestInt(t, connection, "SELECT count(*) FROM subagent_report_marks WHERE child_session_id = ?1", late.ID); count != 0 {
		t.Fatalf("counters outlived the relation")
	}
}
