// Port of the tests in mj-store/src/database/mailbox.rs.

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func mailboxTestEventJSON(t *testing.T, event core.MailboxEvent) string {
	t.Helper()
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func mailboxTestExec(t *testing.T, conn Queryer, query string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func mailboxTestState(t *testing.T, conn Queryer, sessionID, key string) MailboxDeliveryState {
	t.Helper()
	state, err := mailboxDeliveryStateWith(conn, sessionID, key)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// Hard-won: #1765: uncertain accepted mail must prevent suspend.
func TestMailboxSuspendAdmissionTracksPendingAndUncertainRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("session", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	pending := func() bool {
		t.Helper()
		found, err := sessionHasUndeliveredMailboxEventsWith(connection, "session")
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if pending() {
		t.Fatal("an empty mailbox has nothing undelivered")
	}
	mailboxTestExec(t, connection, "INSERT INTO mailbox_outbox(event_key, target_session_id, event_json, wake, unpark, created_at) VALUES ('event', 'session', '{}', 1, 0, 'now')")
	if !pending() {
		t.Fatal("an unaccepted event is undelivered")
	}
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET failure='failed' WHERE event_key='event'")
	if pending() {
		t.Fatal("a failed event is not undelivered")
	}
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET failure=NULL, accepted_at='now' WHERE event_key='event'")
	if pending() {
		t.Fatal("an accepted event is not undelivered")
	}
	mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_attempts(event_key, attempt_id, command_id, uncertain_reason) VALUES ('event', 'attempt', 'command', 'unknown')")
	if !pending() {
		t.Fatal("an uncertain acceptance is undelivered")
	}
	other, err := sessionHasUndeliveredMailboxEventsWith(connection, "other")
	if err != nil || other {
		t.Fatalf("other session = %v, %v", other, err)
	}
}

// Hard-won: #1765: suspend intent and queued work must serialize in SQLite.
func TestSuspendIntentAtomicallyChecksMailboxAndStartup(t *testing.T) {
	const child = "MJ_TEST_ATOMIC_SUSPEND_QUEUES"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("database::mailbox::tests",
			"TestSuspendIntentAtomicallyChecksMailboxAndStartup")).
			Env(child, "1").
			Env("MJ_INSTANCE", "atomic-suspend-queues").
			IsolatedStore(t.TempDir()).
			Run()
		return
	}
	_ = InstallIsolatedTestWriter()
	record := session("target", "project")
	record.State = core.SessionStateRunning
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	parent := session("parent", "project")
	if err := SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	connection, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	relation := testSubagent("parent", "target")
	relation.ResumeWithParent = true
	encoded, err := json.Marshal(relation)
	if err != nil {
		t.Fatal(err)
	}
	mailboxTestExec(t, connection, "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('target','parent','key',?1)", string(encoded))
	resume := func() bool {
		t.Helper()
		var value *bool
		if err := connection.QueryRow("SELECT json_extract(record_json, '$.resume_with_parent') FROM subagent_sessions WHERE child_session_id='target'").Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value != nil && *value
	}
	closing := record
	closing.State = core.SessionStateClosing
	save := func(required bool) error {
		keep := false
		return SaveSuspensionIntentWithOrigins(&closing, nil, nil, nil, required, &keep)
	}
	state := func() core.SessionState {
		t.Helper()
		current, found, err := LoadSessionState("target")
		if err != nil || !found {
			t.Fatalf("session state = %v, %v, %v", current, found, err)
		}
		return current
	}
	mailboxTestExec(t, connection, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('event','target','{}',1,0,'now')")
	if save(true) == nil {
		t.Fatal("an undelivered mailbox event must refuse the suspend")
	}
	if state() != core.SessionStateRunning {
		t.Fatalf("state = %v", state())
	}
	if !resume() {
		t.Fatal("a refused suspend must not clear the resume flag")
	}
	mailboxTestExec(t, connection, "DELETE FROM mailbox_outbox")
	mailboxTestExec(t, connection, "INSERT INTO startup_steps(session_id,command_id,step_json,phase,group_id) VALUES ('target','cmd','{}','pending','group')")
	if save(true) == nil {
		t.Fatal("a queued startup prompt must refuse the suspend")
	}
	if state() != core.SessionStateRunning {
		t.Fatalf("state = %v", state())
	}
	if !resume() {
		t.Fatal("a refused suspend must not clear the resume flag")
	}
	mailboxTestExec(t, connection, "DELETE FROM startup_steps")
	if err := save(true); err != nil {
		t.Fatal(err)
	}
	if resume() {
		t.Fatal("an accepted suspend must set the resume flag it was given")
	}
	if state() != core.SessionStateClosing {
		t.Fatalf("state = %v", state())
	}
}

// Hard-won: #1765: closing and mailbox admission must share the writer transaction.
func TestMailboxClosingRefusesNewMessagesButPreservesRetries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("target", "project")
	record.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	message := func(key string, body core.MailboxEventBody) core.MailboxEvent {
		return core.MailboxEvent{Key: key, Source: "sender", Wake: true, CreatedAtMs: 1, Body: body}
	}
	body := func() core.MailboxEventBody {
		return core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: "sender", Title: "sender"},
			Text: "hello",
		}
	}
	enqueue := func(event core.MailboxEvent) (Enqueued, error) {
		return EnqueueMailboxEventWith(connection, event.Key, record.ID, mailboxTestEventJSON(t, event), true, false)
	}
	first := message("first", body())
	if inserted, err := enqueue(first); err != nil || inserted != (EnqueuedInserted{}) {
		t.Fatalf("first = %#v, %v", inserted, err)
	}
	mailboxTestExec(t, connection, "UPDATE sessions SET state='closing' WHERE session_id='target'")
	if retried, err := enqueue(first); err != nil || retried != (EnqueuedAlreadyQueued{}) {
		t.Fatalf("retry = %#v, %v", retried, err)
	}
	for _, event := range []core.MailboxEvent{
		message("new", body()),
		message("parent", core.MailboxEventBodyParentMessage{Text: "hello"}),
	} {
		if _, err := enqueue(event); err == nil {
			t.Fatalf("%s: a closing target accepted a new message", event.Key)
		}
		var exists bool
		if err := connection.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)", event.Key).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatalf("%s: a refused message was queued", event.Key)
		}
	}
	notification := message("notification", core.MailboxEventBodyOperatorAway{Request: "away"})
	if inserted, err := enqueue(notification); err != nil || inserted != (EnqueuedInserted{}) {
		t.Fatalf("notification = %#v, %v", inserted, err)
	}
	operation := moveTestOperation(&record)
	if err := saveMoveOperationWith(connection, &operation); err != nil {
		t.Fatal(err)
	}
	if inserted, err := enqueue(message("during-move", body())); err != nil || inserted != (EnqueuedInserted{}) {
		t.Fatalf("during move = %#v, %v", inserted, err)
	}
}

func TestStoppedChildPruningPreservesOutstandingAttemptForReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("child", "project")
	record.State = core.SessionStateStopped
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for _, key := range []string{"subagent-message-pending", "subagent-message-attempt"} {
		event := core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "hello"}}
		if _, err := EnqueueMailboxEventWith(connection, key, record.ID, mailboxTestEventJSON(t, event), true, true); err != nil {
			t.Fatal(err)
		}
	}
	if started, err := beginMailboxAttemptWith(connection, "subagent-message-attempt", "command", "attempt"); err != nil || !started {
		t.Fatalf("begin attempt = %v, %v", started, err)
	}
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := pruneStoppedChildrenWith(tx); err != nil || removed != 1 {
		t.Fatalf("removed = %d, %v", removed, err)
	}
	if row, err := readOutboxRow(tx, "subagent-message-pending"); err != nil || row != nil {
		t.Fatalf("pending row = %+v, %v", row, err)
	}
	if _, uncertainty, err := mailboxDeliveryStateAndUncertaintyWith(tx, record.ID, "subagent-message-attempt"); err != nil || uncertainty == nil {
		t.Fatalf("uncertainty = %v, %v", uncertainty, err)
	}
	if err := applyRowEvent(tx, "subagent-message-attempt", core.RowEventAccepted{CommandID: "command", Ordinal: 1, AttemptID: "attempt"}); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, tx, record.ID, "subagent-message-attempt"); state != (MailboxDeliveryStateAccepted{Value: 1}) {
		t.Fatalf("state = %#v", state)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestStartupCleanupSkipsInvalidRowsAndSettlesValidParentMail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("child", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for _, key := range []string{"settled-invalid", "pending-invalid", "valid"} {
		event := core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "hello"}}
		if _, err := EnqueueMailboxEventWith(connection, key, record.ID, mailboxTestEventJSON(t, event), true, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := recordTestReceipt(connection, "settled-invalid", "receipt", 1); err != nil {
		t.Fatal(err)
	}
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET event_json='not json' WHERE event_key IN ('settled-invalid','pending-invalid')")
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	mailboxTestExec(t, tx, "UPDATE sessions SET state='error',archived=1,last_error='startup cancelled' WHERE session_id=?1", record.ID)
	if err := settleFailedParentMessagesWith(tx, &record); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, failed := mailboxTestState(t, connection, record.ID, "valid").(MailboxDeliveryStateFailed); !failed {
		t.Fatal("the valid parent message must be settled as failed")
	}
	if state := mailboxTestState(t, connection, record.ID, "pending-invalid"); state != (MailboxDeliveryStatePending{}) {
		t.Fatalf("pending-invalid = %#v", state)
	}
	if state := mailboxTestState(t, connection, record.ID, "settled-invalid"); state != (MailboxDeliveryStateAccepted{Value: 1}) {
		t.Fatalf("settled-invalid = %#v", state)
	}
}

func TestOutstandingAttemptIsUncertainAndRestoreFencesItsLateReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("child", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	event := core.MailboxEvent{Key: "parent-message", Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "hello"}}
	if _, err := EnqueueMailboxEventWith(connection, event.Key, record.ID, mailboxTestEventJSON(t, event), true, true); err != nil {
		t.Fatal(err)
	}
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	if started, err := beginMailboxAttemptWith(tx, event.Key, "command", "old"); err != nil || !started {
		t.Fatalf("begin attempt = %v, %v", started, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = connection.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	mailboxTestExec(t, tx, "UPDATE sessions SET state='error',archived=1,last_error='startup cancelled' WHERE session_id=?1", record.ID)
	if err := settleFailedParentMessagesWith(tx, &record); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	state, uncertainty, err := mailboxDeliveryStateAndUncertaintyWith(connection, record.ID, event.Key)
	if err != nil {
		t.Fatal(err)
	}
	if state != (MailboxDeliveryStatePending{}) {
		t.Fatalf("state = %#v", state)
	}
	if uncertainty == nil || !strings.Contains(*uncertainty, "startup cancelled") {
		t.Fatalf("uncertainty = %v", uncertainty)
	}
	if err := reofferMirrorMailboxEventsWith(connection, record.ID, map[string]struct{}{}, 0); err != nil {
		t.Fatal(err)
	}
	if err := applyRowEvent(connection, event.Key, core.RowEventAccepted{CommandID: "command", Ordinal: 1, AttemptID: "old"}); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, connection, record.ID, event.Key); state != (MailboxDeliveryStatePending{}) {
		t.Fatalf("after the fenced receipt: %#v", state)
	}
	tx, err = connection.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	if started, err := beginMailboxAttemptWith(tx, event.Key, "command", "new"); err != nil || !started {
		t.Fatalf("begin attempt = %v, %v", started, err)
	}
	if err := applyRowEvent(tx, event.Key, core.RowEventAccepted{CommandID: "command", Ordinal: 1, AttemptID: "old"}); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, tx, record.ID, event.Key); state != (MailboxDeliveryStatePending{}) {
		t.Fatalf("after the stale receipt: %#v", state)
	}
	if err := applyRowEvent(tx, event.Key, core.RowEventAccepted{CommandID: "command", Ordinal: 1, AttemptID: "new"}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, connection, record.ID, event.Key); state != (MailboxDeliveryStateAccepted{Value: 1}) {
		t.Fatalf("after the new receipt: %#v", state)
	}
}

func TestFinalRefusalDistinguishesWorkerAnswerFromDaemonFinality(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("child", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	attempt := "attempt"
	for _, refusal := range []struct {
		key     string
		attempt *string
	}{{"before-submit", nil}, {"after-submit", &attempt}} {
		key := refusal.key
		mailboxTestEnqueue(t, connection, record.ID, key)
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			t.Fatal(err)
		}
		if started, err := beginMailboxAttemptWith(tx, key, "command", "attempt"); err != nil || !started {
			t.Fatalf("begin attempt = %v, %v", started, err)
		}
		if state, reason, err := mailboxDeliveryStateAndUncertaintyWith(tx, record.ID, key); err != nil || state != (MailboxDeliveryStatePending{}) || reason != nil {
			t.Fatalf("after begin: %#v, %v, %v", state, reason, err)
		}
		if err := applyRowEvent(tx, key, core.RowEventFailed{Reason: "worker refused", AttemptID: refusal.attempt}); err != nil {
			t.Fatal(err)
		}
		state, reason, err := mailboxDeliveryStateAndUncertaintyWith(tx, record.ID, key)
		if err != nil {
			t.Fatal(err)
		}
		if refusal.attempt != nil {
			if state != (MailboxDeliveryStateFailed{Value: "worker refused"}) || reason != nil {
				t.Fatalf("%s: %#v, %v", key, state, reason)
			}
		} else {
			if state != (MailboxDeliveryStatePending{}) || reason == nil || *reason != "worker refused" {
				t.Fatalf("%s: %#v, %v", key, state, reason)
			}
			if err := applyRowEvent(tx, key, core.RowEventAccepted{CommandID: "command", Ordinal: 1, AttemptID: "attempt"}); err != nil {
				t.Fatal(err)
			}
			if state := mailboxTestState(t, tx, record.ID, key); state != (MailboxDeliveryStateAccepted{Value: 1}) {
				t.Fatalf("%s after receipt: %#v", key, state)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if refusal.attempt != nil {
			if err := reofferMirrorMailboxEventsWith(connection, record.ID, map[string]struct{}{}, 0); err != nil {
				t.Fatal(err)
			}
			if state := mailboxTestState(t, connection, record.ID, key); state != (MailboxDeliveryStateFailed{Value: "worker refused"}) {
				t.Fatalf("%s after restore: %#v", key, state)
			}
		}
	}
}

func TestClearDiscardsUncertainMailAndRejectsLateReceipt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("child", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	mailboxTestEnqueue(t, connection, record.ID, "uncertain")
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	if started, err := beginMailboxAttemptWith(tx, "uncertain", "command", "attempt"); err != nil || !started {
		t.Fatalf("begin attempt = %v, %v", started, err)
	}
	if err := applyRowEvent(tx, "uncertain", core.RowEventFailed{Reason: "worker refused"}); err != nil {
		t.Fatal(err)
	}
	if _, uncertainty, err := mailboxDeliveryStateAndUncertaintyWith(tx, record.ID, "uncertain"); err != nil || uncertainty == nil {
		t.Fatalf("uncertainty = %v, %v", uncertainty, err)
	}
	if err := clearMailboxWith(tx, record.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := applyRowEvent(tx, "uncertain", core.RowEventAccepted{CommandID: "command", Ordinal: 1, AttemptID: "attempt"}); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, tx, record.ID, "uncertain"); state != (MailboxDeliveryStateDiscarded{}) {
		t.Fatalf("state = %#v", state)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestClearPreservesUncertainMailConsumedInProjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("child", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for _, entry := range []struct {
		key          string
		carrier      *string
		acknowledged bool
	}{
		{"carrier", mailboxTestPtr("carrier-command"), false},
		{"ack", nil, true},
		{"pending", nil, false},
	} {
		mailboxTestEnqueue(t, connection, record.ID, entry.key)
		if started, err := beginMailboxAttemptWith(connection, entry.key, "command", "attempt"); err != nil || !started {
			t.Fatalf("begin attempt = %v, %v", started, err)
		}
		if err := applyRowEvent(connection, entry.key, core.RowEventFailed{Reason: "unavailable"}); err != nil {
			t.Fatal(err)
		}
		mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,carrier_command_id,explicitly_acknowledged,updated_at_ms) VALUES (?1,?2,?3,?4,1)",
			record.ID, entry.key, entry.carrier, entry.acknowledged)
	}
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		t.Fatal(err)
	}
	if err := clearMailboxWith(tx, record.ID, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"carrier", "ack"} {
		state, reason, err := mailboxDeliveryStateAndUncertaintyWith(connection, record.ID, key)
		if err != nil {
			t.Fatal(err)
		}
		if state != (MailboxDeliveryStatePending{}) || reason == nil || *reason != "unavailable" {
			t.Fatalf("%s: %#v, %v", key, state, reason)
		}
		var discarded *string
		if err := connection.QueryRow("SELECT discarded_reason FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2", record.ID, key).Scan(&discarded); err != nil {
			t.Fatal(err)
		}
		if discarded != nil {
			t.Fatalf("%s: discarded %q", key, *discarded)
		}
	}
	if state := mailboxTestState(t, connection, record.ID, "pending"); state != (MailboxDeliveryStateDiscarded{}) {
		t.Fatalf("pending = %#v", state)
	}
}

func mailboxTestPtr(value string) *string { return &value }

func TestMailboxAttemptMigrationFencesPreviousRevisionAndPreservesRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("child", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	mailboxTestEnqueue(t, connection, record.ID, "existing")
	restorePre185MaterializedSessions(t, connection)
	mailboxTestExec(t, connection, fmt.Sprintf("DROP TABLE mailbox_delivery_attempts; DELETE FROM schema_migrations WHERE version >= %d; UPDATE schema_compatibility SET minimum_compatible_version=%d WHERE singleton=1; PRAGMA user_version=%d;",
		mailboxAttemptRevision, historyOnlyIntentRevision, historyOnlyIntentRevision))
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	forgetVerifiedSchema(path)
	migrated, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	schema, err := readSchemaState(migrated)
	if err != nil {
		t.Fatal(err)
	}
	if schema.revision < mailboxAttemptRevision {
		t.Fatalf("revision %d", schema.revision)
	}
	if schema.minimumCompatible == nil || *schema.minimumCompatible < mailboxAttemptRevision {
		t.Fatalf("minimum compatible %v", schema.minimumCompatible)
	}
	if schema.ensureSupportedBy(historyOnlyIntentRevision) == nil {
		t.Fatal("a revision-178 build can still open the store")
	}
	if state := mailboxTestState(t, migrated, record.ID, "existing"); state != (MailboxDeliveryStatePending{}) {
		t.Fatalf("existing = %#v", state)
	}
}

// Hard-won: b0a5dd7c0: final startup cleanup could mask an already accepted worker message while its receipt write waited.
func TestWorkerReceiptWinsStartupArchiveInEitherTransactionOrder(t *testing.T) {
	for _, archiveFirst := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "store.sqlite3")
		record := session("child", "project")
		record.State = core.SessionStateProvisioning
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
		connection, err := open(path)
		if err != nil {
			t.Fatal(err)
		}
		event := core.MailboxEvent{
			Key:         "subagent-message-accepted",
			Source:      "parent",
			Wake:        true,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyParentMessage{Text: "consumed by worker before cleanup"},
		}
		if _, err := EnqueueMailboxEventWith(connection, event.Key, record.ID, mailboxTestEventJSON(t, event), true, true); err != nil {
			t.Fatal(err)
		}
		if started, err := beginMailboxAttemptWith(connection, event.Key, "worker-receipt", "test-attempt"); err != nil || !started {
			t.Fatalf("begin attempt = %v, %v", started, err)
		}
		// The relay has accepted ordinal 42. Its daemon acknowledgement and
		// the non-retry cleanup transaction can reach the writer in either
		// order.
		if !archiveFirst {
			if err := recordTestReceipt(connection, event.Key, "worker-receipt", 42); err != nil {
				t.Fatal(err)
			}
		}
		tx, err := connection.BeginWith(TransactionImmediate)
		if err != nil {
			t.Fatal(err)
		}
		mailboxTestExec(t, tx, "UPDATE sessions SET state='error',archived=1,last_error='startup cancelled' WHERE session_id=?1", record.ID)
		if err := settleFailedParentMessagesWith(tx, &record); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if archiveFirst {
			if _, pending := mailboxTestState(t, connection, record.ID, event.Key).(MailboxDeliveryStatePending); !pending {
				t.Fatal("cleanup first must leave the attempted message pending")
			}
			if err := recordTestReceipt(connection, event.Key, "worker-receipt", 42); err != nil {
				t.Fatal(err)
			}
		}
		if state := mailboxTestState(t, connection, record.ID, event.Key); state != (MailboxDeliveryStateAccepted{Value: 42}) {
			t.Fatalf("archive first: %v: %#v", archiveFirst, state)
		}
		// Neither repeated cleanup nor a later receipt rewrites a recorded
		// receipt.
		if err := settleFailedParentMessagesWith(connection, &record); err != nil {
			t.Fatal(err)
		}
		if err := recordTestReceipt(connection, event.Key, "later-receipt", 99); err != nil {
			t.Fatal(err)
		}
		var commandID *string
		var ordinal *uint64
		var failure *string
		if err := connection.QueryRow("SELECT accepted_command_id,accepted_ordinal,failure FROM mailbox_outbox WHERE event_key=?1", event.Key).
			Scan(&commandID, &ordinal, &failure); err != nil {
			t.Fatal(err)
		}
		if commandID == nil || *commandID != "worker-receipt" || ordinal == nil || *ordinal != 42 || failure != nil {
			t.Fatalf("receipt = (%v, %v, %v)", commandID, ordinal, failure)
		}
		_ = connection.Close()
	}
}

func mailboxTestEnqueue(t *testing.T, connection Queryer, sessionID, key string) {
	t.Helper()
	event := core.MailboxEvent{
		Key:         key,
		Source:      "test",
		Wake:        false,
		CreatedAtMs: 1,
		Body:        core.MailboxEventBodyPlainText{Text: key},
	}
	if _, err := EnqueueMailboxEventWith(connection, key, sessionID, mailboxTestEventJSON(t, event), false, false); err != nil {
		t.Fatal(err)
	}
}

func TestMirrorRestoreReoffersOnlyReceiptsAbsentFromSeed(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "store.sqlite3")
	record := session("child", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for _, key := range []string{
		"pending-in-seed",
		"delivered-in-seed",
		"after-seed",
		"aged-out-before-seed",
		"legacy-null-ordinal",
		"discarded",
		"failed",
	} {
		mailboxTestEnqueue(t, connection, record.ID, key)
		if err := recordTestReceipt(connection, key, "receipt", 42); err != nil {
			t.Fatal(err)
		}
	}
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET failure='terminal' WHERE event_key='failed'")
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET accepted_ordinal=10 WHERE event_key='aged-out-before-seed'")
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET accepted_ordinal=NULL WHERE event_key='legacy-null-ordinal'")
	mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms,discarded_reason) VALUES (?1,'discarded',1,?2)",
		record.ID, MailboxClearedReason)
	retained := map[string]struct{}{"pending-in-seed": {}, "delivered-in-seed": {}}
	if err := reofferMirrorMailboxEventsWith(connection, record.ID, retained, 20); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []struct {
		key      string
		accepted bool
	}{
		{"pending-in-seed", true},
		{"delivered-in-seed", true},
		{"after-seed", false},
		{"aged-out-before-seed", true},
		{"discarded", true},
		{"failed", true},
	} {
		var acceptedAt, commandID *string
		var ordinal *uint64
		if err := connection.QueryRow("SELECT accepted_at, accepted_command_id, accepted_ordinal FROM mailbox_outbox WHERE event_key=?1", expected.key).
			Scan(&acceptedAt, &commandID, &ordinal); err != nil {
			t.Fatal(err)
		}
		if (acceptedAt != nil) != expected.accepted {
			t.Fatalf("%s: accepted_at set = %v, want %v", expected.key, acceptedAt != nil, expected.accepted)
		}
		if (commandID != nil) != expected.accepted {
			t.Fatalf("%s: accepted_command_id set = %v, want %v", expected.key, commandID != nil, expected.accepted)
		}
		if (ordinal != nil) != expected.accepted {
			t.Fatalf("%s: accepted_ordinal set = %v, want %v", expected.key, ordinal != nil, expected.accepted)
		}
	}
	var legacyAccepted *string
	var legacyOrdinal *int64
	if err := connection.QueryRow("SELECT accepted_at, accepted_ordinal FROM mailbox_outbox WHERE event_key='legacy-null-ordinal'").
		Scan(&legacyAccepted, &legacyOrdinal); err != nil {
		t.Fatal(err)
	}
	if legacyAccepted == nil {
		t.Fatal("a receipt from before mirrors was re-offered")
	}
	if legacyOrdinal != nil {
		t.Fatalf("the legacy receipt gained an ordinal %d", *legacyOrdinal)
	}
	if err := recordTestReceipt(connection, "after-seed", "new-receipt", 43); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, connection, record.ID, "after-seed"); state != (MailboxDeliveryStateAccepted{Value: 43}) {
		t.Fatalf("state after the new receipt: %#v", state)
	}
}

func mailboxTestEnqueueQuestion(t *testing.T, connection Queryer, parent, child, key string) {
	t.Helper()
	event := core.MailboxEvent{
		Key:         key,
		Source:      "session_message",
		Wake:        true,
		CreatedAtMs: 1,
		Body: core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: child, Title: child},
			Text: fmt.Sprintf("Your sub-agent asked this question: pick one. Answer with send_message to session_id %s.", child),
		},
	}
	if _, err := EnqueueMailboxEventWith(connection, key, parent, mailboxTestEventJSON(t, event), true, true); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #1345: a forwarded question outlived the child that could
// receive its answer; delivery then invited a send_message that failed.
//
// Pending questions from children that stopped, closed, or vanished are
// pruned; a live child's question and accepted delivery history stay.
func TestStaleChildQuestionsArePrunedButLiveAndAcceptedOnesStay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	if err := SaveSessionTo(path, &parent); err != nil {
		t.Fatal(err)
	}
	for _, child := range []struct {
		id    string
		state core.SessionState
	}{
		{"running-child", core.SessionStateRunning},
		{"stopped-child", core.SessionStateStopped},
		{"gone-child", core.SessionStateRunning},
	} {
		record := session(child.id, "project")
		record.State = child.state
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	mailboxTestEnqueueQuestion(t, connection, "parent", "running-child", "subagent-question-running-child-1")
	mailboxTestEnqueueQuestion(t, connection, "parent", "stopped-child", "subagent-question-stopped-child-1")
	mailboxTestEnqueueQuestion(t, connection, "parent", "gone-child", "subagent-question-gone-child-1")
	mailboxTestEnqueueQuestion(t, connection, "parent", "stopped-child", "subagent-question-stopped-child-2")
	mailboxTestEnqueueQuestion(t, connection, "parent", "stopped-child", "subagent-question-stopped-child-attempt")
	if started, err := beginMailboxAttemptWith(connection, "subagent-question-stopped-child-attempt", "command", "attempt"); err != nil || !started {
		t.Fatalf("begin attempt = %v, %v", started, err)
	}
	// Accepted delivery history is not pruned.
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET accepted_at='now' WHERE event_key='subagent-question-stopped-child-2'")
	// The child row disappearing entirely is terminal too. The deletion
	// trigger removes rows addressed TO it; questions FROM it remain.
	mailboxTestExec(t, connection, "DELETE FROM sessions WHERE session_id='gone-child'")
	removed, err := pruneStaleSubagentQuestionsWith(connection)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("removed %d, want 2", removed)
	}
	remaining := func(pattern string) uint64 {
		var count uint64
		if err := connection.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key LIKE ?1", pattern).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := remaining("subagent-question-running-child-%"); got != 1 {
		t.Fatalf("running child questions = %d", got)
	}
	if got := remaining("subagent-question-stopped-child-%"); got != 2 {
		t.Fatalf("stopped child questions = %d", got)
	}
	if _, uncertainty, err := mailboxDeliveryStateAndUncertaintyWith(connection, "parent", "subagent-question-stopped-child-attempt"); err != nil || uncertainty == nil {
		t.Fatalf("uncertainty = %v, %v", uncertainty, err)
	}
	if got := remaining("subagent-question-gone-child-%"); got != 0 {
		t.Fatalf("gone child questions = %d", got)
	}
}

func mailboxCompleteClear(path string, fail bool) error {
	materialized, err := LoadMaterializedSessionFrom(path, "cleared")
	if err != nil {
		return err
	}
	if materialized == nil {
		return errors.New("cleared session has no projection")
	}
	commandID := fmt.Sprintf("clear-%d", materialized.AppliedEventOrdinal+1)
	command := core.RelayCommandKindClearContext
	event := core.RelayEvent{
		Format:         core.RelayEventFormatV1,
		Ordinal:        materialized.AppliedEventOrdinal + 1,
		PreviousDigest: materialized.AppliedEventDigest,
		RecordedAtMs:   10,
		CommandID:      &commandID,
		Observation: core.RelayObservationCommandCompleted{
			CommandID: commandID,
			Command:   &command,
			Outcome:   core.RelayCommandOutcomeContextCleared{NativeSessionID: "fresh"},
		},
	}
	event.Digest, err = core.RelayEventDigest(&event)
	if err != nil {
		return err
	}
	projected, err := transcript.ProjectRelayEvent(materialized, &event)
	if err != nil {
		return err
	}
	_, err = applyProjectionPageTest(path, "cleared", func(page *ProjectionPage) (struct{}, error) {
		if _, err := page.Apply(event.Ordinal, event.PreviousDigest, event.Digest, &projected.Mutation); err != nil {
			return struct{}{}, err
		}
		if fail {
			return struct{}{}, errors.New("injected clear rollback")
		}
		return struct{}{}, nil
	})
	return err
}

// Hard-won: session cleanup: deleted and destroyed sessions must not retain subscriptions.
func TestRowsOfAGoneSessionCannotOutliveIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	for _, id := range []string{"deleted", "destroyed", "kept"} {
		record := session(id, "project")
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	for number, sessionID := range []string{"deleted", "destroyed", "kept"} {
		mailboxTestEnqueue(t, connection, sessionID, "message-"+sessionID)
		mailboxTestExec(t, connection, "INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at) VALUES ('a','b',?1,'issue','t','u','c')", int64(number))
		mailboxTestExec(t, connection, "INSERT INTO github_watch_subscriptions VALUES ('a','b',?1,?2,'creator','c')", int64(number), sessionID)
	}
	mailboxTestExec(t, connection, "DELETE FROM sessions WHERE session_id='deleted'")
	mailboxTestExec(t, connection, "UPDATE sessions SET state='destroyed-with-data-loss' WHERE session_id='destroyed'")
	for _, gone := range []string{"deleted", "destroyed", "never-existed"} {
		var count int64
		if err := connection.QueryRow("SELECT (SELECT count(*) FROM mailbox_outbox WHERE target_session_id=?1)+(SELECT count(*) FROM github_watch_subscriptions WHERE session_id=?1)", gone).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s: %d rows", gone, count)
		}
		result, err := connection.Exec("INSERT INTO github_watch_subscriptions VALUES ('a','b',5,?1,'participant','c')", gone)
		if err != nil {
			t.Fatal(err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 0 {
			t.Fatalf("%s: inserted %d, %v", gone, changed, err)
		}
	}
	var watches int64
	if err := connection.QueryRow("SELECT count(*) FROM github_watch_items").Scan(&watches); err != nil {
		t.Fatal(err)
	}
	if watches != 1 {
		t.Fatalf("watches %d", watches)
	}
}

func TestClearGithubSubscriptionsCommitsWithProjectionAndReplayPreservesNewerInterest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	for _, id := range []string{"cleared", "other"} {
		record := session(id, "project")
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	c, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	mailboxTestExec(t, c, "INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at) VALUES ('a','b',1,'issue','t','u','c'),('a','b',2,'issue','t','u','c'); INSERT INTO github_watch_subscriptions VALUES ('a','b',1,'cleared','creator','c'),('a','b',2,'cleared','participant','c'),('a','b',2,'other','creator','c');")
	count := func(query string) int64 {
		t.Helper()
		var value int64
		if err := c.QueryRow(query).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if err := mailboxCompleteClear(path, true); err == nil {
		t.Fatal("the injected rollback did not fail the clear")
	}
	if got := count("SELECT count(*) FROM github_watch_subscriptions"); got != 3 {
		t.Fatalf("subscriptions %d", got)
	}
	if err := mailboxCompleteClear(path, false); err != nil {
		t.Fatal(err)
	}
	if got := count("SELECT count(*) FROM github_watch_items"); got != 1 {
		t.Fatalf("watches %d", got)
	}
	if got := count("SELECT count(*) FROM github_watch_subscriptions WHERE session_id='cleared'"); got != 0 {
		t.Fatalf("cleared subscriptions %d", got)
	}
	mailboxTestExec(t, c, "INSERT INTO github_watch_subscriptions VALUES ('a','b',2,'cleared','participant','c')")
	empty := core.MaterializedSessionEmpty("cleared")
	if err := SaveMaterializedSessionTo(path, &empty); err != nil {
		t.Fatal(err)
	}
	if err := mailboxCompleteClear(path, false); err != nil {
		t.Fatal(err)
	}
	if got := count("SELECT count(*) FROM github_watch_subscriptions WHERE session_id='cleared'"); got != 1 {
		t.Fatalf("cleared subscriptions %d", got)
	}
}

// Hard-won: 2b74434f9: queued daemon events survived /clear and historical resets could discard newer mail.
func TestClearMailboxCommitsWithProjectionAndReplayPreservesNewerEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	for _, id := range []string{"cleared", "other"} {
		record := session(id, "project")
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	mailboxTestEnqueue(t, connection, "cleared", "before")
	if started, err := beginMailboxAttemptWith(connection, "before", "late-ack", "test-attempt"); err != nil || !started {
		t.Fatalf("begin attempt = %v, %v", started, err)
	}
	mailboxTestEnqueue(t, connection, "cleared", "during")
	mailboxTestEnqueue(t, connection, "cleared", "accepted-before-clear")
	if err := recordTestReceipt(connection, "accepted-before-clear", "delivery", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Exec("INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES ('cleared','accepted-before-clear',1,1)"); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, connection, "cleared", "accepted-before-clear"); state != (MailboxDeliveryStateAccepted{Value: 1}) {
		t.Fatalf("accepted-before-clear: %#v", state)
	}
	mailboxTestEnqueue(t, connection, "other", "other-message")
	if err := mailboxCompleteClear(path, true); err == nil {
		t.Fatal("the injected failure must roll the clear back")
	}
	if state := mailboxTestState(t, connection, "cleared", "before"); state != (MailboxDeliveryStatePending{}) {
		t.Fatalf("before: %#v", state)
	}
	if err := mailboxCompleteClear(path, false); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, connection, "cleared", "accepted-before-clear"); state != (MailboxDeliveryStateDiscarded{}) {
		t.Fatalf("accepted-before-clear after clear: %#v", state)
	}
	var acceptedFailure *string
	if err := connection.QueryRow("SELECT failure FROM mailbox_outbox WHERE event_key='accepted-before-clear'").Scan(&acceptedFailure); err != nil {
		t.Fatal(err)
	}
	if acceptedFailure != nil {
		t.Fatalf("failure %q", *acceptedFailure)
	}
	for _, key := range []string{"before", "during"} {
		if state := mailboxTestState(t, connection, "cleared", key); state != (MailboxDeliveryStateDiscarded{}) {
			t.Fatalf("%s: %#v", key, state)
		}
	}
	// A late acknowledgement cannot overwrite the terminal discard.
	if err := recordTestReceipt(connection, "before", "late-ack", 99); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, connection, "cleared", "before"); state != (MailboxDeliveryStateDiscarded{}) {
		t.Fatalf("before after late ack: %#v", state)
	}
	mailboxTestEnqueue(t, connection, "cleared", "after")
	_ = connection.Close()
	empty := core.MaterializedSessionEmpty("cleared")
	if err := SaveMaterializedSessionTo(path, &empty); err != nil {
		t.Fatal(err)
	}
	if err := mailboxCompleteClear(path, false); err != nil {
		t.Fatal(err)
	}
	connection, err = open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if state := mailboxTestState(t, connection, "cleared", "after"); state != (MailboxDeliveryStatePending{}) {
		t.Fatalf("after: %#v", state)
	}
	if state := mailboxTestState(t, connection, "other", "other-message"); state != (MailboxDeliveryStatePending{}) {
		t.Fatalf("other-message: %#v", state)
	}
	if err := mailboxCompleteClear(path, false); err != nil {
		t.Fatal(err)
	}
	if state := mailboxTestState(t, connection, "cleared", "after"); state != (MailboxDeliveryStateDiscarded{}) {
		t.Fatalf("after second clear: %#v", state)
	}
	mailboxTestEnqueue(t, connection, "cleared", "before")
	if state := mailboxTestState(t, connection, "cleared", "before"); state != (MailboxDeliveryStateDiscarded{}) {
		t.Fatalf("before re-enqueued: %#v", state)
	}
}

// recordTestReceipt is Rust's record_test_receipt: the attempt that precedes
// a receipt, then the receipt.
func recordTestReceipt(connection Queryer, key, command string, ordinal uint64) error {
	if _, err := beginMailboxAttemptWith(connection, key, command, "test-attempt"); err != nil {
		return err
	}
	return applyRowEvent(connection, key, core.RowEventAccepted{CommandID: command, Ordinal: ordinal, AttemptID: "test-attempt"})
}
