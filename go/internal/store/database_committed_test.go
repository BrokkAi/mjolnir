// Port of the tests in mj-store/src/database/committed.rs.

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// committedTestWriter starts a writer on path for one test, without
// installing it for the process, and stops it when the test ends: a running
// writer holds the store open, and Windows cannot remove an open file with
// the test's directory. Shutdown answers nil the second time, so a test may
// also stop the writer itself and read the result.
func committedTestWriter(t *testing.T, path string) *DatabaseWriterOwner {
	t.Helper()
	owner, err := startDatabaseWriterAt(path, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := owner.Shutdown(); err != nil {
			t.Errorf("stop the database writer: %v", err)
		}
	})
	return owner
}

// committedExecute runs operation as one writer job.
func committedExecute(writer *DatabaseWriter, label string, operation func(connection *Connection) error) error {
	_, err := DatabaseWriterExecute(writer, label, func(connection *Connection) (struct{}, error) {
		return struct{}{}, operation(connection)
	})
	return err
}

func committedSnapshot(t *testing.T, writer *DatabaseWriter) *CommittedState {
	t.Helper()
	state, err := writer.CommittedState()
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func committedSaveSessions(t *testing.T, path string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		record := session(id, "project")
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBindingChangesPublishIndependentlyOfSessionAndRelationRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	committedSaveSessions(t, path, "owner-a", "owner-b", "member")
	owner := committedTestWriter(t, path)
	before := committedSnapshot(t, owner.writer)
	memberRecord := before.State.Sessions.GetShared("member")
	ownerA := before.State.EnvironmentOwners.GetShared("owner-a")
	if memberRecord == nil || ownerA == nil {
		t.Fatal("bootstrap lost the stored sessions")
	}

	if err := committedExecute(owner.writer, "remove binding", func(connection *Connection) error {
		_, err := connection.Exec("DELETE FROM environment_bindings WHERE session_id='member'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	unbound := committedSnapshot(t, owner.writer)
	if _, known := unbound.State.OwnsEnvironment("member"); known {
		t.Fatal("an unbound session must have no known environment ownership")
	}
	if err := committedExecute(owner.writer, "insert binding", func(connection *Connection) error {
		_, err := connection.Exec(`INSERT INTO environment_bindings(session_id, environment_id)
                 SELECT 'member', environment_id FROM environment_bindings WHERE session_id='owner-a'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	withA := committedSnapshot(t, owner.writer)
	if id, ok := withA.State.EnvironmentOwnerID("member"); !ok || id != "owner-a" {
		t.Fatalf("member owner = %q, %v", id, ok)
	}
	rebind := func(connection Queryer) error {
		_, err := connection.Exec(`UPDATE environment_bindings SET environment_id=(
                     SELECT environment_id FROM environment_bindings WHERE session_id='owner-b'
                 ) WHERE session_id='member'`)
		return err
	}
	rolledBack := committedExecute(owner.writer, "roll back binding", func(connection *Connection) error {
		transaction, err := connection.Begin()
		if err != nil {
			return err
		}
		defer transaction.Rollback()
		if err := rebind(transaction); err != nil {
			return err
		}
		return errors.New("fixture rollback")
	})
	if rolledBack == nil {
		t.Fatal("the rolled back job must fail")
	}
	if committedSnapshot(t, owner.writer) != withA {
		t.Fatal("a rolled back write must not publish")
	}
	if err := committedExecute(owner.writer, "update binding", func(connection *Connection) error {
		return rebind(connection)
	}); err != nil {
		t.Fatal(err)
	}
	withB := committedSnapshot(t, owner.writer)
	if id, ok := withB.State.EnvironmentOwnerID("member"); !ok || id != "owner-b" {
		t.Fatalf("member owner = %q, %v", id, ok)
	}
	if withB.State.Sessions.GetShared("member") != memberRecord {
		t.Fatal("a binding change must not republish the session record")
	}
	if withB.State.EnvironmentOwners.GetShared("owner-a") != ownerA {
		t.Fatal("an untouched owner must stay shared")
	}
	loaded, err := LoadStateFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if !withB.State.EnvironmentOwners.Equal(loaded.EnvironmentOwners, func(a, b *string) bool { return *a == *b }) {
		t.Fatal("published owners differ from the store")
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
}

func TestSessionMirrorPublicationUpdatesRecoveryFact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	record := session("mirror", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	owner := committedTestWriter(t, path)
	published := func(state *core.StateState) *int64 {
		t.Helper()
		record, ok := state.Sessions.Get("mirror")
		if !ok {
			t.Fatal("the session is missing from the state")
		}
		return record.PublishedMirrorAtMs
	}
	if published(&committedSnapshot(t, owner.writer).State) != nil {
		t.Fatal("a session without a mirror must not report one")
	}
	if err := committedExecute(owner.writer, "publish mirror", func(connection *Connection) error {
		_, err := connection.Exec("INSERT INTO session_mirrors (session_id,generation,capture_ordinal,published_at,build_dir,manifest_json) VALUES ('mirror', 1, 1, '2026-01-01T00:00:00Z', 'build', '{}')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if at := published(&committedSnapshot(t, owner.writer).State); at == nil || *at != 1_767_225_600_000 {
		t.Fatalf("the publication must update the committed recovery fact: %v", at)
	}
	loaded, err := LoadStateFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if published(&loaded) == nil {
		t.Fatal("the stored state must report the published mirror")
	}
	if err := committedExecute(owner.writer, "remove mirror", func(connection *Connection) error {
		_, err := connection.Exec("DELETE FROM session_mirrors WHERE session_id='mirror'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if published(&committedSnapshot(t, owner.writer).State) != nil {
		t.Fatal("removing the mirror must clear the committed recovery fact")
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleGenerationIntentUpdatesCommittedSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	record := session("mirror", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	owner := committedTestWriter(t, path)
	pinned := func(state *core.StateState) bool {
		t.Helper()
		record, ok := state.Sessions.Get("mirror")
		if !ok {
			t.Fatal("the session is missing from the state")
		}
		return record.LifecycleGenerationPinned
	}
	if pinned(&committedSnapshot(t, owner.writer).State) {
		t.Fatal("a session with no generation intent must not report one")
	}
	if err := committedExecute(owner.writer, "pin generation", func(connection *Connection) error {
		_, err := connection.Exec("INSERT INTO session_suspend_generations(session_id, generation) VALUES ('mirror', 1)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !pinned(&committedSnapshot(t, owner.writer).State) {
		t.Fatal("the intent must update the committed session")
	}
	loaded, err := LoadStateFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if !pinned(&loaded) {
		t.Fatal("the stored state must report the pinned generation")
	}
	if err := committedExecute(owner.writer, "clear generation", func(connection *Connection) error {
		_, err := connection.Exec("DELETE FROM session_suspend_generations WHERE session_id='mirror'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if pinned(&committedSnapshot(t, owner.writer).State) {
		t.Fatal("clearing the intent must clear the committed fact")
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
}

func TestCompactTurnPublicationsAreCommittedAndSessionSpecific(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	for _, id := range []string{"first", "second"} {
		record := session(id, "project")
		record.State = core.SessionStateRunning
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	owner := committedTestWriter(t, path)
	before := committedSnapshot(t, owner.writer)
	second := before.Turns.GetShared("second")
	if err := committedExecute(owner.writer, "transcript frontier only", func(connection *Connection) error {
		_, err := connection.Exec("UPDATE materialized_sessions SET applied_event_ordinal=99 WHERE session_id='first'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if committedSnapshot(t, owner.writer) != before {
		t.Fatal("transcript updates do not change compact wait facts")
	}
	result := core.CommandResultWorker("clear", core.RelayCommandKindClearContext, core.CommandResultKindSucceeded, nil, nil)
	resultJSON, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	expectedResult := result
	if err := committedExecute(owner.writer, "insert command result", func(connection *Connection) error {
		_, err := connection.Exec("UPDATE materialized_sessions SET last_command_result_json=?1 WHERE session_id='first'", string(resultJSON))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	inserted := committedSnapshot(t, owner.writer)
	if !reflect.DeepEqual(inserted.Turns.Index("first").LastCommandResult, &expectedResult) {
		t.Fatalf("last command result = %+v", inserted.Turns.Index("first").LastCommandResult)
	}
	if !reflect.DeepEqual(inserted.Turns.Index("first").State, before.Turns.Index("first").State) {
		t.Fatal("a command result must leave the turn state alone")
	}
	if !reflect.DeepEqual(inserted.Turns.Index("first").QueuedCommandIDs, before.Turns.Index("first").QueuedCommandIDs) {
		t.Fatal("a command result must leave the queue alone")
	}
	if reflect.DeepEqual(inserted.WaitRevisions.GetShared("first"), before.WaitRevisions.GetShared("first")) {
		t.Fatal("a command result must advance the session's wait revision")
	}
	if !reflect.DeepEqual(inserted.WaitRevisions.GetShared("second"), before.WaitRevisions.GetShared("second")) {
		t.Fatal("the other session's wait revision must not move")
	}
	if err := committedExecute(owner.writer, "delete command result", func(connection *Connection) error {
		_, err := connection.Exec("UPDATE materialized_sessions SET last_command_result_json=NULL WHERE session_id='first'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	deleted := committedSnapshot(t, owner.writer)
	if deleted.Turns.Index("first").LastCommandResult != nil {
		t.Fatalf("last command result = %+v", deleted.Turns.Index("first").LastCommandResult)
	}
	if !reflect.DeepEqual(deleted.Turns.Index("first").State, before.Turns.Index("first").State) {
		t.Fatal("clearing a command result must leave the turn state alone")
	}
	if !reflect.DeepEqual(deleted.Turns.Index("first").QueuedCommandIDs, before.Turns.Index("first").QueuedCommandIDs) {
		t.Fatal("clearing a command result must leave the queue alone")
	}
	if reflect.DeepEqual(deleted.WaitRevisions.GetShared("first"), inserted.WaitRevisions.GetShared("first")) {
		t.Fatal("clearing a command result must advance the session's wait revision")
	}
	if !reflect.DeepEqual(deleted.WaitRevisions.GetShared("second"), inserted.WaitRevisions.GetShared("second")) {
		t.Fatal("the other session's wait revision must not move")
	}
	before = deleted
	rollback := committedExecute(owner.writer, "rollback turn", func(connection *Connection) error {
		transaction, err := connection.Begin()
		if err != nil {
			return err
		}
		defer transaction.Rollback()
		if _, err := transaction.Exec("UPDATE materialized_sessions SET execution_state='running',running_started_at_ms=7 WHERE session_id='first'"); err != nil {
			return err
		}
		return errors.New("rolled back")
	})
	if rollback == nil {
		t.Fatal("the rolled back job must fail")
	}
	if committedSnapshot(t, owner.writer) != before {
		t.Fatal("a rolled back turn must not publish")
	}
	if err := committedExecute(owner.writer, "start first turn", func(connection *Connection) error {
		_, err := connection.Exec("UPDATE materialized_sessions SET execution_state='running',running_started_at_ms=7 WHERE session_id='first'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	running := committedSnapshot(t, owner.writer)
	previousFirst, _ := before.WaitRevisions.Get("first")
	if *running.WaitRevisions.Index("first") == previousFirst {
		t.Fatal("the started session's wait revision must advance")
	}
	if !reflect.DeepEqual(running.WaitRevisions.GetShared("second"), before.WaitRevisions.GetShared("second")) {
		t.Fatal("the other session's wait revision must not move")
	}
	if running.Turns.GetShared("second") != second {
		t.Fatal("the other session's turn must stay shared")
	}
	reason := core.OutcomeReasonWorkerRestarted
	interrupted := core.MaterializedTurnOutcome{
		CommandID:         "prompt-first",
		AcceptedOrdinal:   dtPtr[uint64](1),
		TurnStartPosition: dtPtr[uint64](2),
		CompletedOrdinal:  3,
		CompletedAtMs:     11,
		Outcome: core.TurnOutcomeKindInterrupted{
			Reason:  &reason,
			Message: "worker restarted",
		},
	}
	continuation := core.RestartContinuationID(interrupted.CommandID)
	interruptedJSON, err := serializeTurnOutcome(&interrupted)
	if err != nil {
		t.Fatal(err)
	}
	if err := committedExecute(owner.writer, "record interruption", func(connection *Connection) error {
		_, err := connection.Exec(`UPDATE materialized_sessions
                     SET execution_state='idle', running_started_at_ms=NULL, last_turn_outcome_json=?1
                     WHERE session_id='first'`, interruptedJSON)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	beforeQueue := committedSnapshot(t, owner.writer)
	if err := committedExecute(owner.writer, "queue continuation only", func(connection *Connection) error {
		_, err := connection.Exec(`INSERT INTO materialized_queued_prompts
                     (session_id, ordinal, command_id, content_json, queued_at_ms, accepted_ordinal)
                     VALUES ('first', 0, ?1, '[]', 11, 1)`, continuation)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	queued := committedSnapshot(t, owner.writer)
	if !reflect.DeepEqual(queued.Turns.Index("first").State, beforeQueue.Turns.Index("first").State) {
		t.Fatal("a queue-only change must leave the turn state alone")
	}
	if ids := queued.Turns.Index("first").QueuedCommandIDs; !reflect.DeepEqual(ids, []string{continuation}) {
		t.Fatalf("queued command ids = %v", ids)
	}
	if !(*queued.WaitRevisions.Index("first") > *beforeQueue.WaitRevisions.Index("first")) {
		t.Fatal("a queue-only change must advance the session's wait revision")
	}
	if !reflect.DeepEqual(queued.WaitRevisions.GetShared("second"), beforeQueue.WaitRevisions.GetShared("second")) {
		t.Fatal("the other session's wait revision must not move")
	}

	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
	stored, err := loadMaterializedTurnWithQueueFrom(path, "first")
	if err != nil {
		t.Fatal(err)
	}
	expected := &MaterializedTurnWithQueue{
		State: MaterializedTurnState{
			Execution:       core.MaterializedExecutionStateIdle{},
			ActiveTurn:      nil,
			LastTurnOutcome: &interrupted,
		},
		QueuedCommandIDs: []string{continuation},
	}
	if !reflect.DeepEqual(stored, expected) {
		t.Fatalf("stored turn with queue = %+v, want %+v", stored, expected)
	}
	owner = committedTestWriter(t, path)
	reopened := committedSnapshot(t, owner.writer)
	if !reflect.DeepEqual(reopened.Turns, queued.Turns) {
		t.Fatal("a restarted writer must publish the same turns")
	}
	if err := committedExecute(owner.writer, "drop continuation only", func(connection *Connection) error {
		_, err := connection.Exec("DELETE FROM materialized_queued_prompts WHERE session_id='first'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	dropped := committedSnapshot(t, owner.writer)
	if !reflect.DeepEqual(dropped.Turns, beforeQueue.Turns) {
		t.Fatal("dropping the queue must restore the earlier turns")
	}
	if reflect.DeepEqual(dropped.WaitRevisions.GetShared("first"), reopened.WaitRevisions.GetShared("first")) {
		t.Fatal("dropping the queue must advance the session's wait revision")
	}
	if !reflect.DeepEqual(dropped.WaitRevisions.GetShared("second"), reopened.WaitRevisions.GetShared("second")) {
		t.Fatal("the other session's wait revision must not move")
	}
	if err := committedExecute(owner.writer, "delete projection", func(connection *Connection) error {
		_, err := connection.Exec("DELETE FROM materialized_sessions WHERE session_id='first'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if committedSnapshot(t, owner.writer).Turns.ContainsKey("first") {
		t.Fatal("a deleted projection must not stay published")
	}
	if !running.Turns.ContainsKey("first") {
		t.Fatal("a held snapshot must keep its turn")
	}
}

func TestCommittedFormTimeUsesTheRecordedRaiseAcrossUpdatesAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	record := session("session", "project")
	record.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	owner := committedTestWriter(t, path)
	var lastSeq uint64
	for index, step := range []struct{ raisedAt, expected int64 }{{11, 11}, {99, 11}, {111, 111}, {111, 111}} {
		raisedAt := step.raisedAt
		if err := committedExecute(owner.writer, "record request and activity", func(connection *Connection) error {
			tx, err := connection.Begin()
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if index == 1 {
				// Unstructured input and events without a text ID have no occurrence.
				if err := insertAPIEvent(tx, "session", 98, core.ApiEventDataInputRequired{}); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO api_events(session_id, recorded_at_ms, body) VALUES
 ('session',98,'{"type":"input_resolved","data":{}}'),
 ('session',98,'{"type":"input_required","data":{"request":{"id":42}}}')`); err != nil {
					return err
				}
				var count int
				if err := tx.QueryRow("SELECT count(*) FROM pending_form_raises WHERE session_id='session'").Scan(&count); err != nil {
					return err
				}
				if count != 1 {
					return fmt.Errorf("got %d pending raises, want only form", count)
				}
			}
			request := core.ElicitationRequest{
				ID:      "form",
				Message: strconv.FormatInt(min(raisedAt, 99), 10),
				Fields:  []core.ElicitationField{},
			}
			if raisedAt == 111 {
				if err := insertAPIEvent(tx, "session", 110, core.ApiEventDataInputResolved{
					ElicitationID: request.ID,
					Action:        "submit",
				}); err != nil {
					return err
				}
			}
			encoded, err := json.Marshal([]*core.ElicitationRequest{&request})
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE materialized_sessions SET pending_elicitations_json = ?1,
                             last_activity_at_ms = ?2 WHERE session_id = 'session'`, string(encoded), raisedAt); err != nil {
				return err
			}
			if err := insertAPIEvent(tx, "session", raisedAt, core.ApiEventDataInputRequired{Request: &request}); err != nil {
				return err
			}
			return tx.Commit()
		}); err != nil {
			t.Fatal(err)
		}
		state := committedSnapshot(t, owner.writer)
		seq := state.Turns.Index("session").PendingFormSeqs["form"]
		if seq == 0 || (index == 1 && seq != lastSeq) || (index > 1 && seq <= lastSeq) {
			t.Fatalf("form occurrence at step %d: %d after %d", index, seq, lastSeq)
		}
		lastSeq = seq
		if got := state.Turns.Index("session").PendingFormTimes["form"]; got != step.expected {
			t.Fatalf("form time after raise at %d = %d, want %d", raisedAt, got, step.expected)
		}
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
	// Upgrade with a reused request still pending. The migration must
	// rebuild its occurrence from the pre-upgrade event stream.
	stampSchemaVersion(t, path, pendingFormRevision-1)
	owner = committedTestWriter(t, path)
	if got := committedSnapshot(t, owner.writer).Turns.Index("session").PendingFormSeqs["form"]; got != lastSeq {
		t.Fatalf("restarted form sequence = %d, want %d", got, lastSeq)
	}
	if got := committedSnapshot(t, owner.writer).Turns.Index("session").PendingFormTimes["form"]; got != 111 {
		t.Fatalf("restarted form time = %d", got)
	}
}

// Hard-won: #1971: a write whose result the state check rejects was committed first, so it stopped the daemon and every later start refused the store.
func TestAWriteTheStateCheckRejectsIsRolledBackAndTheWriterKeepsServing(t *testing.T) {
	const invalidSession = "UPDATE sessions SET resource_allocation='[]'"
	const invalidHistory = "INSERT INTO mount_history(host, source, ordinal) VALUES ('project:host', CAST('relative/path' AS BLOB), 0)"
	inTransaction := func(connection *Connection, statement string) error {
		transaction, err := connection.Begin()
		if err != nil {
			return err
		}
		defer transaction.Rollback()
		if _, err := transaction.Exec(statement); err != nil {
			return err
		}
		return transaction.Commit()
	}
	for _, test := range []struct {
		name  string
		write func(path string, connection *Connection) error
		// title is the session's title afterwards: "kept" when the job
		// committed a valid change before the rejected one.
		title string
	}{
		{"one statement", func(_ string, connection *Connection) error {
			_, err := connection.Exec(invalidSession)
			return err
		}, ""},
		{"a transaction", func(_ string, connection *Connection) error {
			return inTransaction(connection, invalidHistory)
		}, ""},
		{"a connection the job opens", func(path string, _ *Connection) error {
			connection, err := open(path)
			if err != nil {
				return err
			}
			defer connection.Close()
			return inTransaction(connection, invalidSession)
		}, ""},
		{"a transaction after a valid one", func(_ string, connection *Connection) error {
			if err := inTransaction(connection, "UPDATE sessions SET title='kept'"); err != nil {
				return err
			}
			return inTransaction(connection, invalidSession)
		}, "kept"},
		// A statement that returns rows commits without passing through
		// Exec or Commit, so nothing has checked its change.
		{"a write made through a query", func(_ string, connection *Connection) error {
			var id string
			return connection.QueryRow(invalidSession + " RETURNING session_id").Scan(&id)
		}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "controller.sqlite")
			committedSaveSessions(t, path, "selected")
			owner := committedTestWriter(t, path)
			if test.title == "" {
				test.title = committedSnapshot(t, owner.writer).State.Sessions.Index("selected").Title
			}
			if err := committedExecute(owner.writer, "invalid change", func(connection *Connection) error {
				return test.write(path, connection)
			}); err == nil {
				t.Fatal("the caller must learn that its change was refused")
			}
			if title := committedSnapshot(t, owner.writer).State.Sessions.Index("selected").Title; title != test.title {
				t.Fatalf("published title = %q, want %q", title, test.title)
			}
			if err := committedExecute(owner.writer, "later change", func(connection *Connection) error {
				_, err := connection.Exec("UPDATE sessions SET title=title || ' later'")
				return err
			}); err != nil {
				t.Fatalf("the writer must keep serving: %v", err)
			}
			if err := owner.Shutdown(); err != nil {
				t.Fatal(err)
			}
			reopened := committedTestWriter(t, path)
			state := committedSnapshot(t, reopened.writer).State
			if title := state.Sessions.Index("selected").Title; title != test.title+" later" || !state.MountHistory.IsEmpty() {
				t.Fatalf("reopened title = %q, history = %v", title, state.MountHistory)
			}
		})
	}
}

// committedRelate stores child as a sub-agent of parent.
func committedRelate(t *testing.T, writer *DatabaseWriter, parent, child string, change func(*core.SubagentRecord)) {
	t.Helper()
	record := testSubagent(parent, child)
	change(&record)
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := committedExecute(writer, "relate "+child, func(connection *Connection) error {
		_, err := connection.Exec("INSERT INTO subagent_sessions(child_session_id, parent_session_id, request_key, record_json) VALUES (?1, ?2, ?3, ?4)",
			child, parent, record.RequestKey, string(encoded))
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Whether a session may have an oracle depends on its owning an environment,
// so a change to the ownership alone can make the stored relation invalid.
func TestAnOwnershipChangeIsCheckedAgainstTheSessionsChildren(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	committedSaveSessions(t, path, "root", "orchestrator", "oracle")
	owner := committedTestWriter(t, path)
	committedRelate(t, owner.writer, "root", "orchestrator", func(record *core.SubagentRecord) { record.Orchestrator = true })
	committedRelate(t, owner.writer, "orchestrator", "oracle", func(record *core.SubagentRecord) { record.Kind = core.SubagentKindOracle })
	err := committedExecute(owner.writer, "borrow the root's environment", func(connection *Connection) error {
		_, err := connection.Exec(`UPDATE environment_bindings SET environment_id=(
                     SELECT environment_id FROM environment_bindings WHERE session_id='root'
                 ) WHERE session_id='orchestrator'`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "borrowed orchestrators cannot spawn oracles") {
		t.Fatalf("ownership change = %v", err)
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if owns, known := committedSnapshot(t, committedTestWriter(t, path).writer).State.OwnsEnvironment("orchestrator"); !known || !owns {
		t.Fatalf("orchestrator owns its environment = %v, %v", owns, known)
	}
}

// A relation is left out of the state while its parent's record cannot be
// read. Once it can, the relation returns, and the sub-agents of its child
// have to be checked as well as the child itself.
func TestAParentThatBecomesReadableIsCheckedAgainstItsWholeSubtree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	committedSaveSessions(t, path, "root", "child", "grandchild")
	setup, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setup.Exec(`PRAGMA ignore_check_constraints=ON;
             UPDATE sessions SET harness_kind='removed-harness' WHERE session_id='root';
             PRAGMA ignore_check_constraints=OFF;`); err != nil {
		t.Fatal(err)
	}
	if err := setup.Close(); err != nil {
		t.Fatal(err)
	}
	owner := committedTestWriter(t, path)
	committedRelate(t, owner.writer, "root", "child", func(*core.SubagentRecord) {})
	committedRelate(t, owner.writer, "child", "grandchild", func(*core.SubagentRecord) {})
	err = committedExecute(owner.writer, "make the root readable", func(connection *Connection) error {
		_, err := connection.Exec("UPDATE sessions SET harness_kind='codex' WHERE session_id='root'")
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "cannot spawn their own sub-agents") {
		t.Fatalf("making the root readable = %v", err)
	}
}

// A child's category comes from a table with no trigger of its own, so the
// transaction that changes it must still refresh what the job publishes.
func TestALaterTransactionRefreshesARecordTheJobAlreadyChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	committedSaveSessions(t, path, "parent", "child")
	owner := committedTestWriter(t, path)
	committedRelate(t, owner.writer, "parent", "child", func(*core.SubagentRecord) {})
	if err := committedExecute(owner.writer, "categorize", func(connection *Connection) error {
		if _, err := connection.Exec("UPDATE subagent_sessions SET record_json=json_set(record_json, '$.task_name', 'renamed')"); err != nil {
			return err
		}
		_, err := connection.Exec(`INSERT INTO subagent_accounting(child_session_id, parent_session_id, task_name, category)
                 VALUES ('child', 'parent', 'renamed', 'subtle')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	published := committedSnapshot(t, owner.writer).State.Subagents.Index("child")
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if stored := committedSnapshot(t, committedTestWriter(t, path).writer).State.Subagents.Index("child"); !reflect.DeepEqual(published, stored) {
		t.Fatalf("published %+v, stored %+v", published, stored)
	}
}

func TestAWriteOutsideTheQueueIsNotRefusedWhenAJobStartsWhileItWaits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	committedSaveSessions(t, path, "selected")
	owner := committedTestWriter(t, path)
	opened := func() *Connection {
		connection, err := open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = connection.Close() })
		return connection
	}
	outside := opened()
	blocker, err := opened().BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	written := make(chan error, 1)
	go func() {
		_, err := outside.Exec("UPDATE sessions SET title='outside'")
		written <- err
	}()
	// Long enough for the write to be waiting for the lock. A slower start
	// only makes the test easier to pass.
	time.Sleep(100 * time.Millisecond)
	job := beginOperation("meanwhile", path, committedSnapshot(t, owner.writer))
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Errorf("a valid write was refused: %v", err)
	}
	if _, _, err := job.finish(opened()); err != nil {
		t.Fatal(err)
	}
}

func TestSecondaryConnectionsPublishCommittedRecordsBeforeTheWriteReply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	owner := committedTestWriter(t, path)
	before := committedSnapshot(t, owner.writer)
	record := session("created", "project")
	team := "team"
	record.StagedAwsProfile = &team
	saved := record
	if err := committedExecute(owner.writer, "create on secondary connection", func(*Connection) error {
		return SaveSessionTo(path, &saved)
	}); err != nil {
		t.Fatal(err)
	}
	after := committedSnapshot(t, owner.writer)
	if !before.State.Sessions.IsEmpty() {
		t.Fatal("the store started with sessions")
	}
	if !reflect.DeepEqual(*after.State.Sessions.Index("created"), record) {
		t.Fatalf("published record = %+v", *after.State.Sessions.Index("created"))
	}
	if after.Sequence != before.Sequence+1 {
		t.Fatalf("sequence = %d after %d", after.Sequence, before.Sequence)
	}
}

// A wait reads a session's startup status and a child's report from the
// published records, so every write to them must publish, keyed to the
// session it changed and equal to what the store holds.
func TestStartupGroupsAndSubagentReportsArePublishedPerSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	for _, id := range []string{"first", "second"} {
		record := session(id, "project")
		record.State = core.SessionStateRunning
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	owner := committedTestWriter(t, path)
	before := committedSnapshot(t, owner.writer)
	if !before.StartupGroups.IsEmpty() || !before.SubagentReports.IsEmpty() {
		t.Fatal("a new store has no startup groups or reports")
	}

	if err := committedExecute(owner.writer, "queue startup", func(connection *Connection) error {
		_, err := connection.Exec(`INSERT INTO startup_steps(session_id,group_id,command_id,step_json,phase)
                     VALUES ('first','group-1','first:prompt','{}','pending'),
                            ('second','group-2','second:prompt','{}','pending')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	queued := committedSnapshot(t, owner.writer)
	if queued.Sequence != before.Sequence+1 {
		t.Fatalf("sequence = %d after %d", queued.Sequence, before.Sequence)
	}
	reader, err := openReader(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, sessionID := range []string{"first", "second"} {
		stored, err := loadLatestStartupStatusWith(reader, sessionID)
		if err != nil || stored == nil {
			t.Fatalf("stored group for %s: %v, %v", sessionID, stored, err)
		}
		if !reflect.DeepEqual(*queued.StartupGroups.Index(sessionID), *stored) {
			t.Fatalf("published group for %s differs from the store", sessionID)
		}
	}
	reader.Close()

	handback := core.SubagentHandback{CommandID: "task", Message: "the report", RecordedAtMs: 7}
	recorded := handback
	if err := committedExecute(owner.writer, "finish one session", func(connection *Connection) error {
		if _, err := connection.Exec(`UPDATE startup_steps SET phase='failed',error='refused'
                     WHERE session_id='first'`); err != nil {
			return err
		}
		_, err := recordSubagentHandbackTo(path, "first", &recorded)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after := committedSnapshot(t, owner.writer)
	failure := after.StartupGroups.Index("first").Failure
	if failure == nil || *failure == nil || **failure != "refused" {
		t.Fatalf("first group failure = %v", failure)
	}
	if got := after.SubagentReports.Index("first").Handback; got == nil || *got != handback {
		t.Fatalf("first report handback = %v", got)
	}
	if !reflect.DeepEqual(*after.StartupGroups.Index("second"), *queued.StartupGroups.Index("second")) {
		t.Fatal("the other session's group is untouched")
	}
	if after.SubagentReports.ContainsKey("second") {
		t.Fatal("the other session has no report")
	}

	// A writer that starts over the same store publishes the same records.
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
	owner = committedTestWriter(t, path)
	bootstrapped := committedSnapshot(t, owner.writer)
	if !reflect.DeepEqual(bootstrapped.StartupGroups, after.StartupGroups) {
		t.Fatal("bootstrapped startup groups differ")
	}
	if !reflect.DeepEqual(bootstrapped.SubagentReports, after.SubagentReports) {
		t.Fatal("bootstrapped reports differ")
	}

	if err := committedExecute(owner.writer, "drop startup", func(connection *Connection) error {
		if _, err := connection.Exec("DELETE FROM startup_steps WHERE session_id='first'"); err != nil {
			return err
		}
		_, err := connection.Exec("DELETE FROM subagent_handbacks")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cleared := committedSnapshot(t, owner.writer)
	if cleared.StartupGroups.ContainsKey("first") || !cleared.StartupGroups.ContainsKey("second") {
		t.Fatal("only the dropped session's group goes away")
	}
	if !cleared.SubagentReports.IsEmpty() {
		t.Fatal("deleted reports must not stay published")
	}
}

func TestRollbackAndNoOpUpdatesDoNotPublishChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	committedSaveSessions(t, path, "selected")
	owner := committedTestWriter(t, path)
	before := committedSnapshot(t, owner.writer)
	result := committedExecute(owner.writer, "rollback", func(connection *Connection) error {
		transaction, err := connection.Begin()
		if err != nil {
			return err
		}
		defer transaction.Rollback()
		if _, err := transaction.Exec("UPDATE sessions SET title='rolled back'"); err != nil {
			return err
		}
		return errors.New("operation failed before commit")
	})
	if result == nil {
		t.Fatal("the rolled back job must fail")
	}
	if err := committedExecute(owner.writer, "no-op update", func(connection *Connection) error {
		_, err := connection.Exec("UPDATE sessions SET title=title")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after := committedSnapshot(t, owner.writer)
	if after.Sequence != before.Sequence {
		t.Fatalf("sequence moved from %d to %d", before.Sequence, after.Sequence)
	}
	if after != before {
		t.Fatal("a rollback or no-op must keep the published snapshot")
	}
	if !reflect.DeepEqual(after.State, before.State) {
		t.Fatal("state changed")
	}
}

func TestACommittedWriteIsPublishedEvenWhenLaterWorkInTheOperationFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	committedSaveSessions(t, path, "selected")
	owner := committedTestWriter(t, path)
	result := committedExecute(owner.writer, "failure after commit", func(connection *Connection) error {
		if _, err := connection.Exec("UPDATE sessions SET title='committed'"); err != nil {
			return err
		}
		return errors.New("later work failed")
	})
	if result == nil || !strings.Contains(result.Error(), "later work failed") {
		t.Fatalf("job result = %v", result)
	}
	if title := committedSnapshot(t, owner.writer).State.Sessions.Index("selected").Title; title != "committed" {
		t.Fatalf("published title = %q", title)
	}
}

func TestDeletingASessionPublishesItsAbsenceAndKeepsAHeldSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	committedSaveSessions(t, path, "selected")
	owner := committedTestWriter(t, path)
	before := committedSnapshot(t, owner.writer)
	if err := committedExecute(owner.writer, "delete with cascading related rows", func(connection *Connection) error {
		_, err := connection.Exec("DELETE FROM sessions WHERE session_id='selected'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !committedSnapshot(t, owner.writer).State.Sessions.IsEmpty() {
		t.Fatal("a deleted session must not stay published")
	}
	if !before.State.Sessions.ContainsKey("selected") {
		t.Fatal("a held snapshot must keep the session")
	}
}

func TestOrphanedStartupGroupsAndHandbacksExcluded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	for _, id := range []string{"kept", "deleted"} {
		record := session(id, "project")
		record.State = core.SessionStateRunning
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	owner := committedTestWriter(t, path)
	if err := committedExecute(owner.writer, "seed startup and handbacks", func(connection *Connection) error {
		if _, err := connection.Exec(`INSERT INTO startup_steps(session_id,group_id,command_id,step_json,phase)
             VALUES ('kept','g-kept','kept:p','{}','done'),
                    ('deleted','g-del','del:p','{}','done'),
                    ('orphan','g-orph','orph:p','{}','done')`); err != nil {
			return err
		}
		_, err := connection.Exec(`INSERT INTO subagent_handbacks(child_session_id,handback_command_id,handback_message,handback_recorded_at_ms)
             VALUES ('kept','c1','ok',1),
                    ('deleted','c2','gone',2),
                    ('orphan','c3','stale',3)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	snap := committedSnapshot(t, owner.writer)
	if snap.StartupGroups.ContainsKey("orphan") || snap.SubagentReports.ContainsKey("orphan") {
		t.Fatal("orphaned rows must not be published incrementally")
	}
	if !snap.StartupGroups.ContainsKey("kept") || !snap.SubagentReports.ContainsKey("kept") {
		t.Fatal("live session rows must remain published")
	}
	if err := deleteSessionFrom(path, "deleted"); err != nil {
		t.Fatal(err)
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
	reader, err := openReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	for _, query := range []string{
		"SELECT COUNT(*) FROM startup_steps WHERE session_id='deleted'",
		"SELECT COUNT(*) FROM subagent_handbacks WHERE child_session_id='deleted'",
	} {
		var count int
		if err := reader.QueryRow(query).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s = (%d, %v), want (0, nil)", query, count, err)
		}
	}
	owner = committedTestWriter(t, path)
	bootstrapped := committedSnapshot(t, owner.writer)
	for _, absent := range []string{"deleted", "orphan"} {
		if bootstrapped.StartupGroups.ContainsKey(absent) || bootstrapped.SubagentReports.ContainsKey(absent) {
			t.Fatalf("bootstrapped snapshot must exclude %s", absent)
		}
	}
	if !bootstrapped.StartupGroups.ContainsKey("kept") || !bootstrapped.SubagentReports.ContainsKey("kept") {
		t.Fatal("bootstrapped snapshot must keep live session rows")
	}
	// Direct SQL deletion of a session without touching auxiliary tables must also evict them.
	if err := committedExecute(owner.writer, "raw session delete", func(connection *Connection) error {
		_, err := connection.Exec("DELETE FROM sessions WHERE session_id='kept'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	evicted := committedSnapshot(t, owner.writer)
	if evicted.StartupGroups.ContainsKey("kept") || evicted.SubagentReports.ContainsKey("kept") {
		t.Fatal("direct session deletion must evict startup group and report")
	}
}

func TestStoppedAndParkedRuntimeStateExcludedAndReloaded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	saveWithState := func(id string, state core.SessionState) {
		t.Helper()
		record := session(id, "project")
		record.State = state
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	saveWithState("running", core.SessionStateRunning)
	saveWithState("parked", core.SessionStateParked)
	saveWithState("stopped", core.SessionStateStopped)
	owner := committedTestWriter(t, path)
	before := committedSnapshot(t, owner.writer)
	if err := committedExecute(owner.writer, "seed runtime records", func(connection *Connection) error {
		if _, err := connection.Exec(`INSERT INTO startup_steps(session_id,group_id,command_id,step_json,phase)
             VALUES ('running','g-running','running:prompt','{}','pending'),
                    ('parked','g-parked','parked:prompt','{}','pending'),
                    ('stopped','g-stopped','stopped:prompt','{}','pending')`); err != nil {
			return err
		}
		_, err := connection.Exec(`INSERT INTO subagent_handbacks(child_session_id,handback_command_id,handback_message,handback_recorded_at_ms)
             VALUES ('running','c1','live',1),
                    ('parked','c2','parked',2),
                    ('stopped','c3','done',3)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	after := committedSnapshot(t, owner.writer)
	if !after.SubagentReports.ContainsKey("running") {
		t.Fatal("running session report must be retained")
	}
	if !after.Turns.ContainsKey("running") {
		t.Fatal("running session turn must be retained")
	}
	if !after.StartupGroups.ContainsKey("running") {
		t.Fatal("running session startup group must be retained")
	}
	for _, id := range []string{"parked", "stopped"} {
		if after.StartupGroups.ContainsKey(id) {
			t.Fatalf("%s session startup group must not be retained", id)
		}
		if after.SubagentReports.ContainsKey(id) {
			t.Fatalf("%s session report must not be retained", id)
		}
		if after.Turns.ContainsKey(id) {
			t.Fatalf("%s session turn must not be retained", id)
		}
		if after.WaitRevisions.GetShared(id) == nil || (before.WaitRevisions.GetShared(id) != nil && *after.WaitRevisions.GetShared(id) <= *before.WaitRevisions.GetShared(id)) {
			t.Fatalf("%s runtime writes must still advance wait revision", id)
		}
	}
	if err := committedExecute(owner.writer, "settle uncached startup groups", func(connection *Connection) error {
		_, err := connection.Exec(`UPDATE startup_steps SET phase='failed',error='settled'
             WHERE session_id IN ('parked','stopped')`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	afterUncachedStartupChanges := committedSnapshot(t, owner.writer)
	for _, id := range []string{"parked", "stopped"} {
		if afterUncachedStartupChanges.StartupGroups.ContainsKey(id) {
			t.Fatalf("%s startup change must not populate the cache", id)
		}
		if *afterUncachedStartupChanges.WaitRevisions.Index(id) <= *after.WaitRevisions.Index(id) {
			t.Fatalf("%s uncached startup change must advance wait revision", id)
		}
	}
	setState := func(id string, state core.SessionState) {
		t.Helper()
		if err := committedExecute(owner.writer, "set session state", func(connection *Connection) error {
			_, err := connection.Exec("UPDATE sessions SET state = ?1 WHERE session_id = ?2", string(state), id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	setState("running", core.SessionStateParked)
	afterPark := committedSnapshot(t, owner.writer)
	if afterPark.StartupGroups.ContainsKey("running") || afterPark.SubagentReports.ContainsKey("running") || afterPark.Turns.ContainsKey("running") {
		t.Fatal("parking a running session must evict its cached startup group, report and turn")
	}
	setState("parked", core.SessionStateRunning)
	afterResume := committedSnapshot(t, owner.writer)
	reloaded := afterResume.SubagentReports.GetShared("parked")
	if reloaded == nil || reloaded.Handback == nil || reloaded.Handback.Message != "parked" {
		t.Fatalf("resuming a parked session must reload its report, got %+v", reloaded)
	}
	if !afterResume.Turns.ContainsKey("parked") {
		t.Fatal("resuming a parked session must reload its turn")
	}
	reloadedStartup := afterResume.StartupGroups.GetShared("parked")
	if reloadedStartup == nil || reloadedStartup.Failure == nil || *reloadedStartup.Failure == nil || **reloadedStartup.Failure != "settled" {
		t.Fatalf("resuming a parked session must reload its startup group, got %+v", reloadedStartup)
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
	owner = committedTestWriter(t, path)
	bootstrapped := committedSnapshot(t, owner.writer)
	if !bootstrapped.StartupGroups.ContainsKey("parked") || !bootstrapped.SubagentReports.ContainsKey("parked") || !bootstrapped.Turns.ContainsKey("parked") {
		t.Fatal("bootstrapped running session startup group/report/turn missing")
	}
	if !reflect.DeepEqual(bootstrapped.StartupGroups, afterResume.StartupGroups) {
		t.Fatal("bootstrapped startup groups differ from the pre-restart retained records")
	}
	if bootstrapped.StartupGroups.ContainsKey("running") || bootstrapped.StartupGroups.ContainsKey("stopped") ||
		bootstrapped.SubagentReports.ContainsKey("running") || bootstrapped.SubagentReports.ContainsKey("stopped") ||
		bootstrapped.Turns.ContainsKey("running") || bootstrapped.Turns.ContainsKey("stopped") {
		t.Fatal("bootstrapped parked/stopped session runtime records must not be retained")
	}
}

func TestCommittedNativeFormOccurrenceSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "controller.sqlite")
	record := session("owner", "project")
	record.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	owner := committedTestWriter(t, path)
	agent := core.NativeAgent{OwnerSessionID: "owner", SessionID: "child", Name: "child", Task: "work", State: core.NativeAgentStateRunning}
	view := core.NativeAgentView{GenerationOrdinal: 1, Agent: agent, Projection: core.MaterializedSessionEmpty(agent.ViewID())}
	write := func(pending bool) {
		t.Helper()
		reqs := []core.ElicitationRequest{}
		if pending {
			reqs = append(reqs, core.ElicitationRequest{ID: "q", Message: "same", Fields: []core.ElicitationField{}})
		}
		view.ApplyActivity(7, &reqs)
		if err := committedExecute(owner.writer, "native input", func(c *Connection) error { return save(c, &view, 0) }); err != nil {
			t.Fatal(err)
		}
	}
	seq := func() uint64 {
		t.Helper()
		children := committedSnapshot(t, owner.writer).NativeAgents.GetShared("owner")
		if children == nil {
			t.Fatal("no native agent")
		}
		summary := children.GetShared("child")
		if summary == nil || len(summary.PendingInputs) != 1 {
			t.Fatalf("summary: %+v", summary)
		}
		return summary.PendingInputs[0].OccurrenceSeq
	}
	write(true)
	first := seq()
	if first == 0 {
		t.Fatal("missing first occurrence")
	}
	write(false)
	write(true)
	second := seq()
	if second <= first {
		t.Fatalf("reused occurrence %d <= %d", second, first)
	}
	if err := committedExecute(owner.writer, "consume native arrival", func(c *Connection) error {
		before, err := loadActivityState(c)
		if err != nil {
			return err
		}
		after := *before
		after.Revision++
		after.NativeSeq = int64(second)
		return commitActivity(c, before, &after)
	}); err != nil {
		t.Fatal(err)
	}
	if err := owner.Shutdown(); err != nil {
		t.Fatal(err)
	}
	owner = committedTestWriter(t, path)
	if got := seq(); got != second {
		t.Fatalf("restarted occurrence %d != %d", got, second)
	}
}

func TestNativeArrivalRecordedWhenReusedInOneBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("owner", "project")
	record.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	owner := committedTestWriter(t, path)
	defer owner.Shutdown()
	agent := core.NativeAgent{OwnerSessionID: "owner", SessionID: "child", Name: "child", Task: "work", State: core.NativeAgentStateRunning}
	view := core.NativeAgentView{GenerationOrdinal: 1, Agent: agent, Projection: core.MaterializedSessionEmpty(agent.ViewID())}
	saveView := func() int64 {
		t.Helper()
		if err := committedExecute(owner.writer, "native batch", func(c *Connection) error { return save(c, &view, 0) }); err != nil {
			t.Fatal(err)
		}
		return committedSnapshot(t, owner.writer).NativeArrivalSeq
	}
	loadArrivals := func(after, through int64) []NativeArrival {
		t.Helper()
		c, done, err := openReadSnapshot(path)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		arrivals, err := nativeArrivals(c, after, through)
		if err != nil {
			t.Fatal(err)
		}
		return arrivals
	}

	req1 := []core.ElicitationRequest{{ID: "q", Message: "first", Fields: []core.ElicitationField{}}}
	view.ApplyActivity(7, &req1)
	seq1 := saveView()
	if got := loadArrivals(0, seq1); len(got) != 1 || got[0].Message != "first" {
		t.Fatalf("first arrival: %+v", got)
	}

	// Unrelated activity with the same open occurrence does not emit a duplicate.
	view.ApplyActivity(8, &req1)
	seqSame := saveView()
	if seqSame != seq1 {
		t.Fatalf("unrelated activity emitted arrival: %d -> %d", seq1, seqSame)
	}

	// Resolve and re-raise the same request ID within one batch before commit.
	empty := []core.ElicitationRequest{}
	req2 := []core.ElicitationRequest{{ID: "q", Message: "second", Fields: []core.ElicitationField{}}}
	view.ApplyActivity(9, &empty)
	view.ApplyActivity(9, &req2)
	seq2 := saveView()
	if got := loadArrivals(seq1, seq2); len(got) != 1 || got[0].Message != "second" {
		t.Fatalf("reused single-batch arrival: %+v", got)
	}

	// Resolve before capture; both durable arrivals remain readable.
	view.ApplyActivity(10, &empty)
	seqResolved := saveView()
	if got := loadArrivals(0, seqResolved); len(got) != 2 || got[0].Message != "first" || got[1].Message != "second" {
		t.Fatalf("resolved durable arrivals: %+v", got)
	}

	// Legacy open prompt (OccurrenceSeq == 0): unchanged stays deduped,
	// single-batch reuse emits a new arrival.
	legacy := core.NativeAgentView{
		GenerationOrdinal: 2,
		Agent:             agent,
		Projection:        core.MaterializedSessionEmpty(agent.ViewID()),
	}
	legacy.Projection.PendingElicitations = []core.ElicitationRequest{{ID: "legacy", Message: "old", Fields: []core.ElicitationField{}}}
	ts := int64(5)
	legacy.Projection.LastActivityAtMs = &ts
	view = legacy
	seqLegacy := saveView()
	if got := loadArrivals(seqResolved, seqLegacy); len(got) != 1 || got[0].Request != "legacy" {
		t.Fatalf("legacy initial arrival: %+v", got)
	}
	legacyStillOpen := []core.ElicitationRequest{{ID: "legacy", Message: "old", Fields: []core.ElicitationField{}}}
	view.ApplyActivity(6, &legacyStillOpen)
	if seqUnchanged := saveView(); seqUnchanged != seqLegacy {
		t.Fatalf("legacy unchanged emitted arrival: %d -> %d", seqLegacy, seqUnchanged)
	}
	legacyReused := []core.ElicitationRequest{{ID: "legacy", Message: "reused", Fields: []core.ElicitationField{}}}
	view.ApplyActivity(7, &empty)
	view.ApplyActivity(7, &legacyReused)
	seqLegacyReused := saveView()
	if got := loadArrivals(seqLegacy, seqLegacyReused); len(got) != 1 || got[0].Message != "reused" {
		t.Fatalf("legacy reused arrival: %+v", got)
	}
}

func TestCommittedContainerUpgrades(t *testing.T) {
	const marker = "MJ_TEST_COMMITTED_UPGRADES"
	if _, ok := os.LookupEnv(marker); !ok {
		targets.NewIsolatedTest(targets.TestName("mj_store::database::committed::tests", t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	w := InstallIsolatedTestWriter()
	defer w.Shutdown()
	const id, op = "owner-id", "upgrade"
	record := session(id, "project")
	record.State = core.SessionStateError
	dtOK(t, SaveSession(&record))
	check := func() {
		t.Helper()
		intent, want, err := RestartWithRecoveryHold(id)
		dtOK(t, err)
		got, ok := committedSnapshot(t, w.writer).RecoveryHolds.Get(id)
		if ok != (intent != nil && intent.ContainerUpgrade != nil) || got != want {
			t.Fatalf("published %q (present %t), want %q (intent %t)", got, ok, want, intent != nil)
		}
	}
	begin := func() {
		dtMust(BeginContainerUpgrade(id, op, new(atomic.Bool), targets.ContainerUpgradeTestPlan(id), nil))
		check()
	}
	commit := func() {
		begin()
		if !dtMust(TryCommitContainerUpgrade(id, op, nil)).IsCommitted() {
			t.Fatal("upgrade did not commit")
		}
		check()
	}
	begin()
	dtOK(t, RequestSessionRestartCancel(id, op))
	check()
	dtOK(t, CancelSessionRestart(id))
	check()
	recordLoss := func(loss any) {
		t.Helper()
		dtOK(t, committedExecute(w.writer, "record loss", func(c *Connection) error {
			_, err := c.Exec("UPDATE sessions SET placement_loss=?2 WHERE session_id=?1", id, loss)
			return err
		}))
	}
	// A loss recorded before the commit ends the upgrade while it can still
	// be cancelled, and names the one step that works there.
	begin()
	recordLoss(string(core.SessionFailureTargetMissing))
	_, err := TryCommitContainerUpgrade(id, op, nil)
	if refusal, refused := core.RefusalOf(err); !refused || !refusal.IsFinal() || refusal.Message() != "The original container or its workspace is unavailable, so Mjolnir could not upgrade it. Cancel this upgrade." {
		t.Fatalf("commit over a recorded loss = %v, want a final refusal to cancel the upgrade", err)
	}
	if intent := dtMust(LoadSessionRestart(id)); intent == nil || intent.Phase != SessionRestartPhaseStopping {
		t.Fatalf("upgrade after the refused commit = %+v, want it still pending", intent)
	}
	recordLoss(nil)
	dtOK(t, RequestSessionRestartCancel(id, op))
	dtOK(t, CancelSessionRestart(id))
	check()
	commit()
	// A loss recorded under a committed upgrade (by an older build) does not
	// take the replacement from it.
	recordLoss(string(core.SessionFailureTargetMissing))
	if !dtMust(TryCommitContainerUpgrade(id, op, nil)).IsCommitted() {
		t.Fatal("a recorded loss stopped a committed upgrade")
	}
	recordLoss(nil)
	dtOK(t, AdvanceSessionRestart(id, op, SessionRestartPhaseRestoringInPlace))
	check()
	dtOK(t, FinishSessionRestart(id, op))
	check()
	commit()
	env := dtMust(SessionEnvironment(id))
	for _, query := range []string{"DELETE FROM environment_bindings WHERE session_id='owner-id'", "INSERT INTO environment_bindings(session_id,environment_id) SELECT 'owner-id',environment_id FROM environments WHERE owner_session_id='owner-id'"} {
		dtOK(t, committedExecute(w.writer, "change binding", func(c *Connection) error { _, err := c.Exec(query); return err }))
		check()
	}
	_, _, err = BeginEnvironmentRetirement(env.ID)
	dtOK(t, err)
	check()
	dtOK(t, FinishEnvironmentRetirement(env.ID))
	check()
	dtMust(BeginSessionDestroy(id))
	check()
	c := dtMust(openReadOnlyConnection(DatabasePath()))
	defer c.Close()
	boot := dtMust(committedStateBootstrap(c, configuredSessionsRoot()))
	if d, _ := boot.RecoveryHolds.Get(id); d != core.RecoveryHoldHeldUpgrade {
		t.Fatalf("bootstrap = %q", d)
	}
	dtOK(t, DeleteSession(id))
	check()

	// A Destroy with no upgrade intent needs no failure message. The
	// publication must change even if the session was already in Error.
	dtOK(t, SaveSession(&record))
	dtMust(BeginSessionDestroy(id))
	dtOK(t, SaveLifecycleSession(&record))
	for _, snapshot := range []*CommittedState{committedSnapshot(t, w.writer), dtMust(committedStateBootstrap(c, configuredSessionsRoot()))} {
		if got, _ := snapshot.RecoveryHolds.Get(id); got != core.RecoveryHoldFailedDestroy {
			t.Fatalf("failed Destroy hold = %q", got)
		}
	}
	dtOK(t, DeleteSession(id))
	check()
}

func TestWriterGenerationAcrossMigrationAndRestart(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	dtOK(t, schemaTestWriter(t, path).Close())
	stampSchemaVersion(t, path, writerGenerationRevision-1)

	owner := committedTestWriter(t, path)
	initial := dtMust(owner.writer.CommittedState())
	if initial.Generation != 1 || initial.Sequence != 0 {
		t.Fatalf("first publication after migration = (%d, %d)", initial.Generation, initial.Sequence)
	}
	sources := []string{"/work"}
	dtOK(t, dtWrite(owner.writer, "remember_mount_sources", func(*Connection) error {
		return rememberSources(path, "local", sources)
	}))
	updated := dtMust(owner.writer.CommittedState())
	if updated.Generation != initial.Generation || updated.Sequence <= initial.Sequence {
		t.Fatalf("publication after mutation = (%d, %d)", updated.Generation, updated.Sequence)
	}
	dtOK(t, owner.Shutdown())

	restarted := dtMust(committedTestWriter(t, path).writer.CommittedState())
	if restarted.Generation != updated.Generation+1 || restarted.Sequence != 0 {
		t.Fatalf("publication after restart = (%d, %d)", restarted.Generation, restarted.Sequence)
	}
	if got, ok := restarted.State.MountHistory.Get("local"); !ok || !reflect.DeepEqual(got, sources) {
		t.Fatalf("mount history after restart = %v, want %v", got, sources)
	}
}

func TestMemorySeedAttemptsAcrossWriterRestart(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	owner := dtMust(startDatabaseWriterAt(path, true))
	defer func() { dtOK(t, owner.Shutdown()) }()
	first := dtMust(NextMemorySeedAttempt())
	second := dtMust(NextMemorySeedAttempt())
	if first.Boot != "0000000000000001" || second.Boot != first.Boot || first.Sequence != 1 || second.Sequence != 2 || second.Fence() <= first.Fence() {
		t.Fatalf("attempts against the same publication: %+v then %+v", first, second)
	}
	dtOK(t, owner.Shutdown())
	owner = dtMust(startDatabaseWriterAt(path, true))
	restarted := dtMust(NextMemorySeedAttempt())
	if restarted.Boot != "0000000000000002" || restarted.Sequence != 1 || restarted.Fence() <= second.Fence() {
		t.Fatalf("attempt after restart: %+v followed %+v", restarted, second)
	}
	slot := databaseWriterSlot()
	slot.mu.Lock()
	owner.writer.memorySeedSequence = math.MaxUint64
	slot.mu.Unlock()
	if _, err := NextMemorySeedAttempt(); err == nil {
		t.Fatal("memory seed sequence wrapped")
	}
}

func checkCommittedWorkspaceListing(t *testing.T, w *DatabaseWriter, path string) *CommittedState {
	t.Helper()
	got := committedSnapshot(t, w)
	if want := dtMust(ListWorkspacesListingFrom(path)); !reflect.DeepEqual(got.Workspaces, want) {
		t.Errorf("published listing = %+v, stored = %+v", got.Workspaces, want)
	}
	return got
}

func TestCommittedWorkspaceListingSessionMove(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	a := dtMust(CreateWorkspaceAt(path, "A"))
	record := session("moving", "project")
	record.State = core.SessionStateRunning
	dtOK(t, SaveSessionTo(path, &record))
	w := committedTestWriter(t, path).writer
	dtOK(t, dtWrite(w, "move session", func(*Connection) error {
		return SetSessionsWorkspaceAt(path, []string{record.ID}, a.ID)
	}))
	checkCommittedWorkspaceListing(t, w, path)
	duplicate := dtMust(DatabaseWriterExecute(w, "get existing workspace", func(*Connection) (core.WorkspaceRecord, error) {
		return CreateOrGetWorkspaceAt(path, "A")
	}))
	checkCommittedWorkspaceListing(t, w, path)
	dtEqual(t, duplicate.ID, a.ID)
}

func TestCommittedWorkspaceListingSessionStop(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	record := session("stopping", "project")
	record.State = core.SessionStateRunning
	dtOK(t, SaveSessionTo(path, &record))
	w := committedTestWriter(t, path).writer
	record.State = core.SessionStateStopped
	dtOK(t, dtWrite(w, "stop session", func(*Connection) error {
		return SaveSessionTo(path, &record)
	}))
	checkCommittedWorkspaceListing(t, w, path)
}

func TestCommittedWorkspaceListingRetiredSessionRemoval(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	committedSaveSessions(t, path, "retired")
	db := schemaTestWriter(t, path)
	dtExec(t, db, "UPDATE sessions SET harness_kind='retired-harness'")
	dtExec(t, db, "UPDATE environments SET phase='reclaimed'")
	w := committedTestWriter(t, path).writer
	// Neither snapshot has a typed session, but the last stored row kept default visible.
	dtTrue(t, dtMust(DatabaseWriterExecute(w, "remove retired session", func(c *Connection) (bool, error) {
		return retiredRemoveSessionWith(c, path, "retired")
	})))
	checkCommittedWorkspaceListing(t, w, path)
}

func TestCommittedWorkspaceListingPublishesMutations(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	w := committedTestWriter(t, path).writer
	ws := dtMust(DatabaseWriterExecute(w, "create workspace", func(*Connection) (core.WorkspaceRecord, error) {
		return CreateWorkspaceAt(path, "First")
	}))
	created := checkCommittedWorkspaceListing(t, w, path)
	dtOK(t, dtWrite(w, "rename workspace", func(*Connection) error {
		return RenameWorkspaceAt(path, ws.ID, "Second")
	}))
	checkCommittedWorkspaceListing(t, w, path)
	// Make touch observable even when both calls land in the same millisecond.
	dtOK(t, dtWrite(w, "backdate workspace", func(c *Connection) error {
		_, err := c.Exec("UPDATE workspaces SET last_opened_at = '2000-01-01T00:00:00Z' WHERE workspace_id = ?", ws.ID)
		return err
	}))
	backdated := checkCommittedWorkspaceListing(t, w, path)
	dtOK(t, dtWrite(w, "touch workspace", func(*Connection) error {
		return TouchWorkspaceAt(path, ws.ID)
	}))
	touched := checkCommittedWorkspaceListing(t, w, path)
	dtOK(t, dtWrite(w, "close workspace", func(*Connection) error {
		return CloseWorkspaceAt(path, ws.ID)
	}))
	checkCommittedWorkspaceListing(t, w, path)
	if created.Workspaces.Workspaces[0].Name != "First" || backdated.Workspaces.Workspaces[0].LastOpenedAt == touched.Workspaces.Workspaces[0].LastOpenedAt {
		t.Fatal("a later mutation changed a previously published workspace")
	}
}

func TestCommittedWorkspaceListingFailureRollsBackRename(t *testing.T) {
	path := dtDatabase(t, "store.sqlite3")
	ws := dtMust(CreateWorkspaceAt(path, "First"))
	db := schemaTestWriter(t, path)
	w := committedTestWriter(t, path).writer
	initial := committedSnapshot(t, w)
	want := dtMust(ListWorkspacesListingFrom(path))
	if !reflect.DeepEqual(initial.Workspaces, want) {
		t.Fatalf("bootstrap = %+v, want %+v", initial.Workspaces, want)
	}

	schemaTestExec(t, db, "ALTER TABLE sessions RENAME COLUMN harness_kind TO hidden_harness_kind")
	// An unrelated publication must carry the listing without querying it.
	dtOK(t, dtWrite(w, "remember mount sources", func(*Connection) error {
		return rememberSources(path, "local", []string{"/work"})
	}))
	before := committedSnapshot(t, w)
	if before.Sequence <= initial.Sequence || !reflect.DeepEqual(before.Workspaces, want) {
		t.Fatal("mount history did not publish with the existing workspace listing")
	}
	rename := func(*Connection) error { return RenameWorkspaceAt(path, ws.ID, "Second") }
	if err := dtWrite(w, "rename workspace", rename); err == nil || !strings.Contains(err.Error(), "harness_kind") {
		t.Fatalf("expected listing failure, got %v", err)
	}
	schemaTestExec(t, db, "ALTER TABLE sessions RENAME COLUMN hidden_harness_kind TO harness_kind")
	if committedSnapshot(t, w) != before || !reflect.DeepEqual(before.Workspaces, want) || !reflect.DeepEqual(dtMust(ListWorkspacesListingFrom(path)), want) {
		t.Fatal("failed rename changed the snapshot or stored workspace")
	}
	dtOK(t, dtWrite(w, "rename workspace", rename))
	if got := committedSnapshot(t, w).Workspaces.Workspaces[0].Name; got != "Second" {
		t.Fatalf("published name after recovery = %q", got)
	}
}
