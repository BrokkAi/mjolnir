// Port of the tests in mj-store/src/database/mailbox.rs.

package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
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
			Run(t)
		return
	}
	_ = InstallIsolatedTestWriter()
	record := session("target", "project")
	record.State = core.SessionStateRunning
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	if PromoteDurableCloseKind("target") == nil {
		t.Fatal("a running session cannot be promoted to a permanent close")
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
		return SaveSuspensionIntentWithOrigins(&closing, nil, nil, nil, required, &keep, core.CloseKindClose)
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
	if err := SetSubagentResumeWithParent("target", true); err != nil {
		t.Fatal(err)
	}
	closeKind := func() *string {
		t.Helper()
		var kind *string
		if err := connection.QueryRow("SELECT close_kind FROM sessions WHERE session_id='target'").Scan(&kind); err != nil {
			t.Fatal(err)
		}
		return kind
	}
	expectKind := func(want *string) {
		t.Helper()
		got := closeKind()
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Fatalf("close kind %v, want %v", got, want)
		}
	}
	suspend, closed := "suspend", "close"
	// Durable intent begins with the post-commit Destroying transition.
	destroying := record
	destroying.State = core.SessionStateDestroying
	if err := SaveLifecycleSessionWithCloseKind(&destroying, core.CloseKindSuspend); err != nil {
		t.Fatal(err)
	}
	expectKind(&suspend)
	// Even if SuspendPending cleared resume_with_parent before recovery settled
	// the child, SaveClosedSession preserves the persisted durable Suspend.
	if err := SetSubagentResumeWithParent("target", false); err != nil {
		t.Fatal(err)
	}
	suspended := record
	suspended.State = core.SessionStateStopped
	if err := SaveClosedSession(&suspended); err != nil {
		t.Fatal(err)
	}
	expectKind(&suspend)
	if err := SetSubagentResumeWithParent("target", true); err != nil {
		t.Fatal(err)
	}
	if err := PromoteDurableCloseKind("target"); err != nil {
		t.Fatal(err)
	}
	if resume() {
		t.Fatal("a permanent close clears the resume flag")
	}
	stopped := record
	stopped.State = core.SessionStateStopped
	if err := SaveSuspendedSession(&stopped); err != nil {
		t.Fatal(err)
	}
	expectKind(&closed)
	if err := SaveCheckpointRollback(&record); err != nil {
		t.Fatal(err)
	}
	expectKind(nil)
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
	record.State = core.SessionStateRunning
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
	mailboxTestExec(t, connection, "UPDATE sessions SET state='stopped',close_kind='close' WHERE session_id=?1", record.ID)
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
	record.State = core.SessionStateRunning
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
	record.State = core.SessionStateRunning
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
		"discarded-after-seed",
		"failed",
	} {
		mailboxTestEnqueue(t, connection, record.ID, key)
		if err := recordTestReceipt(connection, key, "receipt", 42); err != nil {
			t.Fatal(err)
		}
	}
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET failure='terminal' WHERE event_key='failed'")
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET accepted_ordinal=10 WHERE event_key IN ('aged-out-before-seed','discarded')")
	mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET accepted_ordinal=NULL WHERE event_key='legacy-null-ordinal'")
	mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms,discarded_reason) VALUES (?1,'discarded',1,?2),(?1,'discarded-after-seed',1,?2)",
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
		{"discarded-after-seed", false},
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
		state, reason, err := mailboxDeliveryStateAndUncertaintyWith(connection, gone, "missing")
		if err != nil {
			t.Fatal(err)
		}
		if state != (MailboxDeliveryStatePending{}) || reason == nil || *reason != core.DestroyedDeliveryUncertainty {
			t.Fatalf("%s: state %#v reason %v", gone, state, reason)
		}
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
	if _, _, err := mailboxDeliveryStateAndUncertaintyWith(connection, "kept", "missing"); err == nil {
		t.Fatal("a live session's missing row is an error")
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
	mailboxTestExec(t, c, "INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at) VALUES ('a','b',1,'issue','t','u','c'),('a','b',2,'issue','t','u','c'); INSERT INTO github_watch_subscriptions VALUES ('a','b',1,'cleared','creator','c'),('a','b',2,'cleared','participant','c'),('a','b',2,'other','creator','c'); INSERT INTO github_query_subscriptions(session_id,owner,repo,follow,clear_ordinal,created_at,query) VALUES ('cleared','a','b',0,0,'c','q'),('other','a','b',0,0,'c','q');")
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
	if got := count("SELECT count(*) FROM github_query_subscriptions WHERE session_id='cleared'"); got != 0 {
		t.Fatalf("cleared query subscriptions %d", got)
	}
	if got := count("SELECT count(*) FROM github_query_subscriptions WHERE session_id='other'"); got != 1 {
		t.Fatalf("other query subscriptions %d", got)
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

// settleFailedParentMessagesWith is Rust's test-only settle_failed_parent_messages_with.
func settleFailedParentMessagesWith(conn Queryer, record *core.SessionRecord) error {
	reason := "child startup failed and was archived; queued message was not delivered"
	if failure := terminalParentMessageFailure(record.State, record.LastError, true); failure != nil {
		reason = *failure
	}
	_, err := settleRecipientMailboxWith(conn, record.ID, reason, core.UnattemptedDispositionFail)
	return err
}

// reofferMirrorMailboxEventsWith is Rust's test-only
// reoffer_mirror_mailbox_events_with.
func reofferMirrorMailboxEventsWith(connection *Connection, sessionID string, retained map[string]struct{}, fieldsOrdinal int64) error {
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cut := mirrorMailboxCut{retained: retained, delivered: map[string]uint64{}, fieldsOrdinal: fieldsOrdinal}
	if err := reofferMirrorMailboxEventsInTx(tx, sessionID, &cut, true); err != nil {
		return err
	}
	return tx.Commit()
}

// mailboxIsolatedChild re-runs the calling test in an isolated store and
// reports whether this process is that child.
func mailboxIsolatedChild(t *testing.T, name, variable string, environment ...string) bool {
	t.Helper()
	if _, ok := os.LookupEnv(variable); ok {
		_ = InstallIsolatedTestWriter()
		return true
	}
	isolated := targets.NewIsolatedTest(targets.TestName("database::mailbox::tests", name)).Env(variable, "1")
	for index := 0; index+1 < len(environment); index += 2 {
		isolated = isolated.Env(environment[index], environment[index+1])
	}
	isolated.IsolatedStore(t.TempDir()).Run(t)
	return false
}

func mailboxTestParentEvent(key string) core.MailboxEvent {
	return core.MailboxEvent{Key: key, Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "hello"}}
}

func mailboxTestSessionEvent(key, source string) core.MailboxEvent {
	return core.MailboxEvent{Key: key, Source: source, Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodySessionMessage{
		From: core.Sender{Type: core.SenderSession, ID: "sender", Title: "sender"}, Text: "hello"}}
}

func mailboxTestOpenDefault(t *testing.T) *Connection {
	t.Helper()
	connection, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	return connection
}

func mailboxTestMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mailboxTestEnqueueDefault(t *testing.T, event core.MailboxEvent, target string, unpark bool) Enqueued {
	t.Helper()
	result, err := EnqueueMailboxEvent(event.Key, target, mailboxTestEventJSON(t, event), true, unpark)
	mailboxTestMust(t, err)
	return result
}

func mailboxTestEnqueuePeer(t *testing.T, event core.MailboxEvent, target string, unpark bool, request string) Enqueued {
	t.Helper()
	result, err := EnqueuePeerMailboxEvent(event.Key, target, mailboxTestEventJSON(t, event), true, unpark, request)
	mailboxTestMust(t, err)
	return result
}

func mailboxTestStateAndUncertainty(t *testing.T, session, key string) (MailboxDeliveryState, *string) {
	t.Helper()
	state, uncertainty, err := MailboxDeliveryStateAndUncertainty(session, key)
	mailboxTestMust(t, err)
	return state, uncertainty
}

func mailboxTestRow(t *testing.T, conn Queryer, key string) *core.OutboxRow {
	t.Helper()
	row, err := readOutboxRow(conn, key)
	mailboxTestMust(t, err)
	if row == nil {
		t.Fatalf("outbox row %s is missing", key)
	}
	return row
}

func mailboxTestCount(t *testing.T, conn Queryer, query string, args ...any) int64 {
	t.Helper()
	var count int64
	mailboxTestMust(t, conn.QueryRow(query, args...).Scan(&count))
	return count
}

func TestMailboxClosedSettlementRechecksRecipientAndPreservesAttemptUncertainty(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMailboxClosedSettlementRechecksRecipientAndPreservesAttemptUncertainty", "MJ_TEST_CLOSED_MAILBOX_SETTLEMENT") {
		return
	}
	for _, mode := range []string{"running", "provisioning", "closed", "attempted"} {
		record := session(mode, "project")
		record.State = core.SessionStateRunning
		mailboxTestMust(t, SaveSession(&record))
		event := mailboxTestSessionEvent("session-message-"+mode, "session_message")
		mailboxTestEnqueueDefault(t, event, mode, false)
		record.State = core.SessionStateStopped
		mailboxTestMust(t, SaveClosedSessionWithCloseKind(&record, core.CloseKindClose))
		if mode == "attempted" {
			connection := mailboxTestOpenDefault(t)
			if started, err := beginMailboxAttemptWith(connection, event.Key, "command", "peer"); err != nil || !started {
				t.Fatalf("begin attempt = %v, %v", started, err)
			}
		}
		if mode == "running" || mode == "provisioning" {
			record.State = core.SessionStateRunning
			if mode == "provisioning" {
				record.State = core.SessionStateProvisioning
			}
			mailboxTestMust(t, SaveResumedSession(&record, nil))
		}
		settled, err := SettleMailboxEventIfClosed(mode, event.Key, "closed for good")
		mailboxTestMust(t, err)
		state, uncertainty := mailboxTestStateAndUncertainty(t, mode, event.Key)
		switch mode {
		case "running", "provisioning":
			if settled || state != (MailboxDeliveryStatePending{}) || uncertainty != nil {
				t.Fatalf("%s: %v %#v %v", mode, settled, state, uncertainty)
			}
		case "closed":
			if !settled || state != (MailboxDeliveryStateFailed{Value: "closed for good"}) {
				t.Fatalf("%s: %v %#v", mode, settled, state)
			}
		default:
			if !settled || state != (MailboxDeliveryStatePending{}) || uncertainty == nil {
				t.Fatalf("%s: %v %#v %v", mode, settled, state, uncertainty)
			}
		}
		if mode == "closed" {
			if settled, err := SettleMailboxEventIfClosed(mode, "missing", "closed"); err != nil || !settled {
				t.Fatalf("missing event: %v, %v", settled, err)
			}
		}
	}
}

func TestMailboxProjectedPeerReceiptsConvergeInBothOrders(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMailboxProjectedPeerReceiptsConvergeInBothOrders", "MJ_TEST_PROJECTED_PEER_RECEIPT_ORDER") {
		return
	}
	for _, order := range []string{"project-first", "discard-first", "catchup-first"} {
		record := session(order, "project")
		record.State = core.SessionStateRunning
		mailboxTestMust(t, SaveSession(&record))
		event := mailboxTestParentEvent("subagent-message-" + order)
		project := func() {
			t.Helper()
			sender := "parent"
			mutation := core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
				core.MaterializedMailboxDeliveryEventAccepted{EventKey: event.Key, SenderSessionID: &sender, FromParent: true, Ordinal: 17}}}
			if _, err := applyProjectionEventTest(DatabasePath(), order, 1, core.RelayEventGenesisDigest, EventDigest(1), &mutation); err != nil {
				t.Fatal(err)
			}
		}
		if order == "project-first" {
			project()
		}
		if order == "discard-first" {
			mailboxTestExec(t, mailboxTestOpenDefault(t), "INSERT INTO mailbox_delivery_state(session_id,event_key,discarded_reason,updated_at_ms) VALUES (?1,?2,?3,1)", order, event.Key, MailboxClearedReason)
		}
		if order == "catchup-first" {
			mailboxTestEnqueuePeer(t, event, order, true, "peer")
		}
		record.State = core.SessionStateStopped
		mailboxTestMust(t, SaveClosedSessionWithCloseKind(&record, core.CloseKindClose))
		if order == "catchup-first" {
			if _, uncertainty := mailboxTestStateAndUncertainty(t, order, event.Key); uncertainty == nil {
				t.Fatal("the closed recipient's attempt is uncertain until its receipt projects")
			}
			project()
		} else {
			mailboxTestEnqueuePeer(t, event, order, true, "peer")
		}
		state, uncertainty := mailboxTestStateAndUncertainty(t, order, event.Key)
		var expected MailboxDeliveryState = MailboxDeliveryStateAccepted{Value: 17}
		if order == "discard-first" {
			expected = MailboxDeliveryStateDiscarded{}
		}
		if state != expected || uncertainty != nil {
			t.Fatalf("%s: %#v %v", order, state, uncertainty)
		}
		if pending, err := PendingMailboxEvents(10); err != nil || len(pending) != 0 {
			t.Fatalf("%s: pending %v, %v", order, pending, err)
		}
		if attempts := mailboxTestCount(t, mailboxTestOpenDefault(t), "SELECT COUNT(*) FROM mailbox_delivery_attempts WHERE event_key=?1", event.Key); attempts != 0 {
			t.Fatalf("%s: attempts %d", order, attempts)
		}
	}
}

func TestMirrorRestoreReconcilesUncertainMailFromTheCut(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMirrorRestoreReconcilesUncertainMailFromTheCut", "MJ_TEST_MIRROR_UNCERTAIN_MAIL") {
		return
	}
	for _, mode := range []string{"delivered", "pending", "absent"} {
		record := session(mode, "project")
		record.State = core.SessionStateRunning
		mailboxTestMust(t, SaveSession(&record))
		event := mailboxTestSessionEvent("session-message-"+mode, "session")
		mailboxTestEnqueuePeer(t, event, mode, false, mode)
		record.State = core.SessionStateStopped
		mailboxTestMust(t, SaveClosedSessionWithCloseKind(&record, core.CloseKindClose))
		if _, uncertainty := mailboxTestStateAndUncertainty(t, mode, event.Key); uncertainty == nil {
			t.Fatalf("%s: the closed recipient's attempt is uncertain", mode)
		}
		mailbox := core.CanonicalMailbox{}
		switch mode {
		case "delivered":
			mailbox.DeliveredEventKeys = map[string]uint64{event.Key: 19}
		case "pending":
			mailbox.PendingEvents = append(mailbox.PendingEvents, event)
		}
		mailboxTestMust(t, ReofferMirrorMailboxEvents(mode, &mailbox, 20))
		row := mailboxTestRow(t, mailboxTestOpenDefault(t), event.Key)
		if row.AttemptID != nil || row.UncertainReason != nil {
			t.Fatalf("%s: row %+v", mode, row)
		}
		if mode == "delivered" {
			state, uncertainty := mailboxTestStateAndUncertainty(t, mode, event.Key)
			if state != (MailboxDeliveryStateAccepted{Value: 19}) || uncertainty != nil {
				t.Fatalf("%s: %#v %v", mode, state, uncertainty)
			}
			if undelivered, err := SessionHasUndeliveredMailboxEvents(mode); err != nil || undelivered {
				t.Fatalf("%s: undelivered %v, %v", mode, undelivered, err)
			}
		} else {
			if row.Accepted {
				t.Fatalf("%s: accepted", mode)
			}
			if undelivered, err := SessionHasUndeliveredMailboxEvents(mode); err != nil || !undelivered {
				t.Fatalf("%s: undelivered %v, %v", mode, undelivered, err)
			}
		}
	}
}

func TestMailboxClosureReconcilesLegacyProjectedReceipts(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMailboxClosureReconcilesLegacyProjectedReceipts", "MJ_TEST_LEGACY_PROJECTED_CLOSURE") {
		return
	}
	for _, method := range []string{"close", "fail", "prune", "single"} {
		for _, attempted := range []bool{false, true} {
			id := fmt.Sprintf("%s-%t", method, attempted)
			record := session(id, "project")
			record.State = core.SessionStateRunning
			mailboxTestMust(t, SaveSession(&record))
			event := mailboxTestParentEvent("subagent-message-" + id)
			mailboxTestEnqueueDefault(t, event, id, true)
			if attempted {
				if started, err := BeginMailboxAttempt(event.Key, "command", "attempt"); err != nil || !started {
					t.Fatalf("begin attempt = %v, %v", started, err)
				}
			}
			connection := mailboxTestOpenDefault(t)
			mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES (?1,?2,17,1)", id, event.Key)
			if method == "close" {
				record.State = core.SessionStateStopped
				mailboxTestMust(t, SaveClosedSessionWithCloseKind(&record, core.CloseKindClose))
				if !attempted {
					if settled, err := SettleMailboxEventIfClosed(id, event.Key, "closed"); err != nil || !settled {
						t.Fatalf("%s: settled %v, %v", id, settled, err)
					}
				}
			} else {
				mailboxTestExec(t, connection, "UPDATE sessions SET state='stopped', close_kind='close' WHERE session_id=?1", id)
				switch method {
				case "single":
					if settled, err := SettleMailboxEventIfClosed(id, event.Key, "closed"); err != nil || !settled {
						t.Fatalf("%s: settled %v, %v", id, settled, err)
					}
				default:
					disposition := core.UnattemptedDispositionPrune
					if method == "fail" {
						disposition = core.UnattemptedDispositionFail
					}
					if _, err := settleRecipientMailboxWith(connection, id, "closed", disposition); err != nil {
						t.Fatal(err)
					}
				}
			}
			state, uncertainty := mailboxTestStateAndUncertainty(t, id, event.Key)
			if state != (MailboxDeliveryStateAccepted{Value: 17}) || uncertainty != nil {
				t.Fatalf("%s: %#v %v", id, state, uncertainty)
			}
			row := mailboxTestRow(t, connection, event.Key)
			if row.AcceptedOrdinal == nil || *row.AcceptedOrdinal != 17 || row.AttemptID != nil {
				t.Fatalf("%s: row %+v", id, row)
			}
		}
	}
}

func TestMailboxPeerCatchupRepairsLegacyFailedReceipts(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMailboxPeerCatchupRepairsLegacyFailedReceipts", "MJ_TEST_LEGACY_PEER_FAILURE") {
		return
	}
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&parent))
	for _, mode := range []string{"archived", "running", "cleared", "projected-discard"} {
		record := session(mode, "project")
		record.State = core.SessionStateRunning
		relation := testSubagent("parent", mode)
		mailboxTestMust(t, SaveSubagentSession(&record, &relation))
		event := mailboxTestParentEvent("subagent-message-" + mode)
		mailboxTestEnqueueDefault(t, event, mode, true)
		if mode == "archived" {
			record.State = core.SessionStateError
			boom := "boom"
			record.LastError = &boom
			mailboxTestMust(t, SaveStartupCleanupOutcome(&record, true, nil))
		} else {
			reason := "child startup failed: boom"
			if mode == "cleared" {
				reason = MailboxClearedReason
			}
			mailboxTestExec(t, mailboxTestOpenDefault(t), "UPDATE mailbox_outbox SET accepted_at='legacy', failure=?2 WHERE event_key=?1", event.Key, reason)
		}
		if mode == "projected-discard" {
			mailboxTestExec(t, mailboxTestOpenDefault(t), "INSERT INTO mailbox_delivery_state(session_id,event_key,discarded_reason,updated_at_ms) VALUES (?1,?2,?3,1)", mode, event.Key, MailboxClearedReason)
		}
		if result := mailboxTestEnqueuePeer(t, event, mode, true, mode); result != (EnqueuedAlreadyQueued{}) {
			t.Fatalf("%s: %#v", mode, result)
		}
		connection := mailboxTestOpenDefault(t)
		row := mailboxTestRow(t, connection, event.Key)
		if mode == "cleared" || mode == "projected-discard" {
			if row.Failure == nil || *row.Failure != MailboxClearedReason || row.AttemptID != nil {
				t.Fatalf("%s: row %+v", mode, row)
			}
			if state, err := MailboxDeliveryStateOf(mode, event.Key); err != nil || state != (MailboxDeliveryStateDiscarded{}) {
				t.Fatalf("%s: %#v, %v", mode, state, err)
			}
		} else {
			if row.Failure != nil || row.AttemptID == nil || *row.AttemptID != mode {
				t.Fatalf("%s: row %+v", mode, row)
			}
			if mode == "archived" {
				if row.UncertainReason == nil || *row.UncertainReason != "child startup failed: boom" {
					t.Fatalf("%s: uncertainty %v", mode, row.UncertainReason)
				}
			} else if row.UncertainReason != nil {
				t.Fatalf("%s: uncertainty %v", mode, row.UncertainReason)
			}
			if row.Accepted != (mode == "archived") {
				t.Fatalf("%s: accepted %v", mode, row.Accepted)
			}
		}
	}
}

func TestMailboxStartupFailureReceiptPreservesCauseInBothOrders(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMailboxStartupFailureReceiptPreservesCauseInBothOrders", "MJ_TEST_STARTUP_FAILURE_RECEIPT_ORDER") {
		return
	}
	for _, state := range []core.SessionState{core.SessionStateError, core.SessionStateStartupCleanup} {
		for _, cleanupFirst := range []bool{false, true} {
			id := fmt.Sprintf("child-%s-%t", state, cleanupFirst)
			record := session(id, "project")
			record.State = core.SessionStateProvisioning
			mailboxTestMust(t, SaveSession(&record))
			event := mailboxTestParentEvent("subagent-message-" + id)
			if !cleanupFirst {
				if result := mailboxTestEnqueueDefault(t, event, id, true); result != (EnqueuedInserted{}) {
					t.Fatalf("%s: %#v", id, result)
				}
			}
			record.State = state
			cause := "checkout missing"
			record.LastError = &cause
			mailboxTestMust(t, SaveStartupCleanupOutcome(&record, true, nil))
			if cleanupFirst {
				_, err := EnqueueMailboxEvent(event.Key, id, mailboxTestEventJSON(t, event), true, true)
				if err == nil || !strings.Contains(err.Error(), "child startup failed: checkout missing") {
					t.Fatalf("%s: enqueue error %v", id, err)
				}
			}
			delivery, err := MailboxDeliveryStateOf(id, event.Key)
			if err != nil || delivery != (MailboxDeliveryStateFailed{Value: "child startup failed: checkout missing"}) {
				t.Fatalf("%s: %#v, %v", id, delivery, err)
			}
		}
	}
}

func TestMailboxAttemptAdmissionSerializesWithPermanentClose(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMailboxAttemptAdmissionSerializesWithPermanentClose", "MJ_TEST_MAILBOX_ATTEMPT_CLOSE_ORDER") {
		return
	}
	for _, attemptFirst := range []bool{false, true} {
		id := "close-first"
		if attemptFirst {
			id = "attempt-first"
		}
		record := session(id, "project")
		record.State = core.SessionStateRunning
		mailboxTestMust(t, SaveSession(&record))
		event := mailboxTestSessionEvent("session-message-"+id, "session_message")
		mailboxTestEnqueueDefault(t, event, id, false)
		if attemptFirst {
			if started, err := BeginMailboxAttempt(event.Key, "command", "attempt"); err != nil || !started {
				t.Fatalf("begin attempt = %v, %v", started, err)
			}
		}
		record.State = core.SessionStateStopped
		mailboxTestMust(t, SaveClosedSessionWithCloseKind(&record, core.CloseKindClose))
		if !attemptFirst {
			if started, err := BeginMailboxAttempt(event.Key, "command", "attempt"); err != nil || started {
				t.Fatalf("a closed recipient admits no attempt: %v, %v", started, err)
			}
		}
		state, uncertain := mailboxTestStateAndUncertainty(t, id, event.Key)
		if attemptFirst {
			if state != (MailboxDeliveryStatePending{}) || uncertain == nil {
				t.Fatalf("%s: %#v %v", id, state, uncertain)
			}
		} else {
			if _, failed := state.(MailboxDeliveryStateFailed); !failed || uncertain != nil {
				t.Fatalf("%s: %#v %v", id, state, uncertain)
			}
			if count := mailboxTestCount(t, mailboxTestOpenDefault(t), "SELECT COUNT(*) FROM mailbox_delivery_attempts WHERE event_key=?1", event.Key); count != 0 {
				t.Fatalf("%s: attempts %d", id, count)
			}
		}
	}
}

func TestMailboxPeerReplayAndCloseIntentTransactions(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMailboxPeerReplayAndCloseIntentTransactions", "MJ_TEST_PEER_CLOSE_INTENTS", "MJ_INSTANCE", "peer-close-intents") {
		return
	}
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&parent))
	create := func(id string) (core.SessionRecord, core.MailboxEvent, string) {
		t.Helper()
		record := session(id, "project")
		record.State = core.SessionStateRunning
		relation := testSubagent("parent", id)
		mailboxTestMust(t, SaveSubagentSession(&record, &relation))
		event := mailboxTestParentEvent("subagent-message-" + id)
		json := mailboxTestEventJSON(t, event)
		if result := mailboxTestEnqueuePeer(t, event, id, true, id); result != (EnqueuedInserted{}) {
			t.Fatalf("%s: %#v", id, result)
		}
		return record, event, json
	}
	record, event, json := create("receipt")
	command := core.MailboxCommandID(event.Key)
	mailboxTestMust(t, MarkMailboxEventAcceptedForAttempt(event.Key, command, 42, "receipt"))
	if result, err := EnqueuePeerMailboxEvent(event.Key, record.ID, json, true, true, "receipt"); err != nil || result != (EnqueuedAlreadyQueued{}) {
		t.Fatalf("replay: %#v, %v", result, err)
	}
	connection := mailboxTestOpenDefault(t)
	if count := mailboxTestCount(t, connection, "SELECT COUNT(*) FROM mailbox_delivery_attempts WHERE event_key=?1", event.Key); count != 0 {
		t.Fatalf("attempts %d", count)
	}
	if state, err := MailboxDeliveryStateOf(record.ID, event.Key); err != nil || state != (MailboxDeliveryStateAccepted{Value: 42}) {
		t.Fatalf("state %#v, %v", state, err)
	}
	for _, mode := range []string{"intent", "permanent", "lifecycle", "promote", "closed", "suspended"} {
		record, event, _ := create(mode)
		record.State = core.SessionStateClosing
		switch mode {
		case "intent":
			keep := false
			mailboxTestMust(t, SaveSuspensionIntentWithOrigins(&record, nil, nil, nil, false, &keep, core.CloseKindClose))
		case "permanent":
			mailboxTestMust(t, SaveLifecycleSession(&record))
			mailboxTestMust(t, RecordPermanentChildCloseIntent(record.ID))
		default:
			mailboxTestMust(t, SaveLifecycleSession(&record))
		}
		key := event.Key
		snapshot, err := ActorSubmissionCheck(record.ID, &key)
		mailboxTestMust(t, err)
		if snapshot.State == nil || *snapshot.State != core.SessionStateClosing || snapshot.CloseKind != nil {
			t.Fatalf("%s: snapshot %+v", mode, snapshot)
		}
		state, uncertainty := mailboxTestStateAndUncertainty(t, record.ID, event.Key)
		if state != (MailboxDeliveryStatePending{}) || uncertainty != nil {
			t.Fatalf("%s: %#v %v", mode, state, uncertainty)
		}
		record.State = core.SessionStateDestroying
		if mode == "suspended" {
			record.State = core.SessionStateStopped
		}
		switch mode {
		case "promote":
			mailboxTestMust(t, SaveLifecycleSessionWithCloseKind(&record, core.CloseKindSuspend))
			if _, uncertainty := mailboxTestStateAndUncertainty(t, record.ID, event.Key); uncertainty != nil {
				t.Fatalf("%s: a suspend keeps the mail resumable", mode)
			}
			mailboxTestMust(t, PromoteDurableCloseKind(record.ID))
		case "closed":
			mailboxTestMust(t, SaveClosedSessionWithCloseKind(&record, core.CloseKindClose))
		case "suspended":
			mailboxTestMust(t, SaveSuspendedSessionWithCloseKind(&record, core.CloseKindClose))
		default:
			mailboxTestMust(t, SaveLifecycleSessionWithCloseKind(&record, core.CloseKindClose))
		}
		state, uncertainty = mailboxTestStateAndUncertainty(t, record.ID, event.Key)
		if state != (MailboxDeliveryStatePending{}) || uncertainty == nil {
			t.Fatalf("%s: %#v %v", mode, state, uncertainty)
		}
	}
	parked, event, _ := create("parked-borrower")
	parked.State = core.SessionStateParked
	mailboxTestMust(t, SaveLifecycleSession(&parked))
	var committed atomic.Bool
	keep := false
	_, err := SaveSuspensionIntentWithOriginsWithCommit(&parked, nil, nil, nil, false, &keep, core.CloseKindClose, func() error {
		committed.Store(true)
		return nil
	})
	mailboxTestMust(t, err)
	if !committed.Load() {
		t.Fatal("the commit callback did not run")
	}
	key := event.Key
	snapshot, err := ActorSubmissionCheck(parked.ID, &key)
	mailboxTestMust(t, err)
	if snapshot.State == nil || *snapshot.State != core.SessionStateDestroying || snapshot.CloseKind == nil || *snapshot.CloseKind != core.CloseKindClose {
		t.Fatalf("parked snapshot %+v", snapshot)
	}
	if _, uncertainty := mailboxTestStateAndUncertainty(t, parked.ID, event.Key); uncertainty == nil {
		t.Fatal("parked: destroying settles the attempt as uncertain")
	}

	failed, event, _ := create("archive-error")
	failed.State = core.SessionStateError
	mailboxTestMust(t, SaveLifecycleSession(&failed))
	mailboxTestMust(t, SetSessionArchived(failed.ID, true))
	state, uncertainty := mailboxTestStateAndUncertainty(t, failed.ID, event.Key)
	if state != (MailboxDeliveryStatePending{}) || uncertainty == nil {
		t.Fatalf("archive-error: %#v %v", state, uncertainty)
	}

	suspended, event, _ := create("archive-suspended")
	suspended.State = core.SessionStateStopped
	mailboxTestMust(t, SetSubagentResumeWithParent(suspended.ID, true))
	mailboxTestMust(t, SaveSuspendedSessionWithCloseKind(&suspended, core.CloseKindSuspend))
	mailboxTestMust(t, SetSessionArchived(suspended.ID, true))
	state, uncertainty = mailboxTestStateAndUncertainty(t, suspended.ID, event.Key)
	if state != (MailboxDeliveryStatePending{}) || uncertainty != nil {
		t.Fatalf("archive-suspended: %#v %v", state, uncertainty)
	}

	missing, event, _ := create("target-missing")
	mailboxTestExec(t, connection, "DELETE FROM session_checkpoints WHERE session_id=?1", missing.ID)
	if lost, changed, err := MarkSessionTargetMissing(missing.ID, "target lost", "2026-01-01T00:00:00Z"); err != nil || !changed || lost != core.SessionStateLost {
		t.Fatalf("target missing: %v %v %v", lost, changed, err)
	}
	if _, uncertainty := mailboxTestStateAndUncertainty(t, missing.ID, event.Key); uncertainty == nil {
		t.Fatal("target-missing: the lost recipient's attempt is uncertain")
	}

	unready, event, _ := create("archived-unready")
	mailboxTestMust(t, SetSessionArchived(unready.ID, true))
	if failedRecord, err := FailUnreadySession(unready.ID, "worker failed", core.SessionStateRunning, unready.UpdatedAt); err != nil || failedRecord == nil {
		t.Fatalf("fail unready: %v, %v", failedRecord, err)
	}
	if _, uncertainty := mailboxTestStateAndUncertainty(t, unready.ID, event.Key); uncertainty == nil {
		t.Fatal("archived-unready: the failed recipient's attempt is uncertain")
	}

	legacy, event, _ := create("legacy-child")
	legacy.State = core.SessionStateStopped
	mailboxTestMust(t, SetSubagentResumeWithParent(legacy.ID, true))
	mailboxTestMust(t, SaveLifecycleSession(&legacy))
	if _, uncertainty := mailboxTestStateAndUncertainty(t, legacy.ID, event.Key); uncertainty != nil {
		t.Fatal("legacy-child: a resumable child keeps its mail")
	}
	mailboxTestMust(t, SetSubagentResumeWithParent(legacy.ID, false))
	if _, uncertainty := mailboxTestStateAndUncertainty(t, legacy.ID, event.Key); uncertainty == nil {
		t.Fatal("legacy-child: a closed child's attempt is uncertain")
	}
}

func TestMailboxSettlementHandlesAttemptedNonMessagesInFailAndPruneModes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("settlement", "project")
	record.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSessionTo(path, &record))
	connection, err := open(path)
	mailboxTestMust(t, err)
	defer connection.Close()
	for _, step := range []struct {
		mode     core.UnattemptedDisposition
		name     string
		state    string
		kind     *string
		archived bool
	}{
		{core.UnattemptedDispositionFail, "Fail", "error", nil, true},
		{core.UnattemptedDispositionPrune, "Prune", "stopped", func() *string { kind := "close"; return &kind }(), false},
	} {
		mailboxTestExec(t, connection, "UPDATE sessions SET state='running',close_kind=NULL,archived=0 WHERE session_id=?1", record.ID)
		attempted, pending := "attempted-"+step.name, "pending-"+step.name
		mailboxTestEnqueue(t, connection, record.ID, attempted)
		mailboxTestEnqueue(t, connection, record.ID, pending)
		if started, err := beginMailboxAttemptWith(connection, attempted, "command", "attempt"); err != nil || !started {
			t.Fatalf("begin attempt = %v, %v", started, err)
		}
		original := *mailboxTestRow(t, connection, pending)
		mailboxTestExec(t, connection, "UPDATE sessions SET state=?2,close_kind=?3,archived=?4 WHERE session_id=?1", record.ID, step.state, step.kind, step.archived)
		if _, err := settleRecipientMailboxWith(connection, record.ID, "closed", step.mode); err != nil {
			t.Fatal(err)
		}
		attemptedRow := mailboxTestRow(t, connection, attempted)
		if attemptedRow.UncertainReason == nil || attemptedRow.Failure != nil {
			t.Fatalf("%s: attempted row %+v", step.name, attemptedRow)
		}
		if !reflect.DeepEqual(*mailboxTestRow(t, connection, pending), original) {
			t.Fatalf("%s: the unattempted row changed", step.name)
		}
	}
}

func TestMailboxSettlementPreservesHistoryAndResumableRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("settlement", "project")
	record.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSessionTo(path, &record))
	connection, err := open(path)
	mailboxTestMust(t, err)
	defer connection.Close()
	keys := []string{"accepted", "uncertain", "pending", "attempted"}
	for _, key := range keys {
		mailboxTestEnqueue(t, connection, record.ID, key)
	}
	mailboxTestMust(t, recordTestReceipt(connection, "accepted", "command", 3))
	if _, err := beginMailboxAttemptWith(connection, "uncertain", "command", "old"); err != nil {
		t.Fatal(err)
	}
	mailboxTestMust(t, writeRowDecision(connection, "uncertain", core.RowDecisionUncertain{Reason: "original"}))
	if _, err := beginMailboxAttemptWith(connection, "attempted", "command", "attempt"); err != nil {
		t.Fatal(err)
	}
	snapshot := func() []core.OutboxRow {
		rows := make([]core.OutboxRow, 0, len(keys))
		for _, key := range keys {
			rows = append(rows, *mailboxTestRow(t, connection, key))
		}
		return rows
	}
	before := snapshot()
	settle := func() int {
		t.Helper()
		removed, err := settleRecipientMailboxWith(connection, record.ID, "closed", core.UnattemptedDispositionKeep)
		mailboxTestMust(t, err)
		return removed
	}
	if settle() != 0 {
		t.Fatal("a live recipient settles nothing")
	}
	mailboxTestExec(t, connection, "UPDATE sessions SET state='stopped',close_kind='suspend' WHERE session_id=?1", record.ID)
	if settle() != 0 {
		t.Fatal("a resumable recipient settles nothing")
	}
	if !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("a resumable recipient's rows changed")
	}
	mailboxTestExec(t, connection, "UPDATE sessions SET close_kind='close' WHERE session_id=?1", record.ID)
	settle()
	for index, key := range keys[:3] {
		if !reflect.DeepEqual(*mailboxTestRow(t, connection, key), before[index]) {
			t.Fatalf("%s changed", key)
		}
	}
	if mailboxTestRow(t, connection, "attempted").UncertainReason == nil {
		t.Fatal("the attempted row did not become uncertain")
	}
}

func TestPermanentChildCloseSurvivesParentSuspendIntent(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestPermanentChildCloseSurvivesParentSuspendIntent", "MJ_TEST_PERMANENT_CHILD_SUSPEND") {
		return
	}
	parent := session("parent", "project")
	mailboxTestMust(t, SaveSession(&parent))
	child := session("child", "project")
	child.State = core.SessionStateClosing
	mailboxTestMust(t, SaveSession(&child))
	connection := mailboxTestOpenDefault(t)
	relation := testSubagent("parent", "child")
	relation.ResumeWithParent = true
	encoded, err := json.Marshal(relation)
	mailboxTestMust(t, err)
	mailboxTestExec(t, connection, "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','parent','key',?1)", string(encoded))
	child.State = core.SessionStateDestroying
	mailboxTestMust(t, SaveLifecycleSessionWithCloseKind(&child, core.CloseKindClose))
	snapshot, err := ActorSubmissionCheck("child", nil)
	mailboxTestMust(t, err)
	if snapshot.ResumeWithParent {
		t.Fatal("a permanent close clears the resume flag")
	}
	yes := true
	for _, resume := range []*bool{&yes, nil} {
		mailboxTestMust(t, SaveSuspensionIntentWithOrigins(&child, nil, nil, nil, false, resume, core.CloseKindSuspend))
		snapshot, err := ActorSubmissionCheck("child", nil)
		mailboxTestMust(t, err)
		if snapshot.CloseKind == nil || *snapshot.CloseKind != core.CloseKindClose || snapshot.ResumeWithParent {
			t.Fatalf("snapshot %+v", snapshot)
		}
	}
}

func TestOwningCloseKindIsPersistedOnlyAfterCommit(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestOwningCloseKindIsPersistedOnlyAfterCommit", "MJ_TEST_OWNING_CLOSE_KIND_SETTLEMENT") {
		return
	}
	for _, step := range []struct {
		id   string
		kind core.CloseKind
	}{{"suspend", core.CloseKindSuspend}, {"close", core.CloseKindClose}} {
		record := session(step.id, "project")
		record.State = core.SessionStateError
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker/" + step.id)}
		mailboxTestMust(t, SaveSession(&record))
		record.State = core.SessionStateClosing
		mailboxTestMust(t, SaveLifecycleSession(&record))
		snapshot, err := ActorSubmissionCheck(step.id, nil)
		mailboxTestMust(t, err)
		if snapshot.CloseKind != nil {
			t.Fatalf("%s: closing records no close kind: %v", step.id, *snapshot.CloseKind)
		}
		for _, state := range []core.SessionState{core.SessionStateDestroying, core.SessionStateStopped} {
			record.State = state
			mailboxTestMust(t, SaveClosedSessionWithCloseKind(&record, step.kind))
			snapshot, err := ActorSubmissionCheck(step.id, nil)
			mailboxTestMust(t, err)
			if snapshot.CloseKind == nil || *snapshot.CloseKind != step.kind {
				t.Fatalf("%s %s: close kind %v", step.id, state, snapshot.CloseKind)
			}
		}
	}
}

func TestParkedBorrowerMailboxRefusalPrecedesCloseCommit(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestParkedBorrowerMailboxRefusalPrecedesCloseCommit", "MJ_TEST_PARKED_MAIL_BEFORE_COMMIT") {
		return
	}
	parent := session("parent", "project")
	mailboxTestMust(t, SaveSession(&parent))
	child := session("child", "project")
	child.State = core.SessionStateParked
	mailboxTestMust(t, SaveSession(&child))
	connection := mailboxTestOpenDefault(t)
	mailboxTestExec(t, connection, "UPDATE environment_bindings SET environment_id=(SELECT environment_id FROM environment_bindings WHERE session_id='parent') WHERE session_id='child'")
	mailboxTestExec(t, connection, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('pending','child','{}',1,0,'now')")
	var committed atomic.Bool
	_, err := SaveSuspensionIntentWithOriginsWithCommit(&child, nil, nil, nil, true, nil, core.CloseKindClose, func() error {
		committed.Store(true)
		return nil
	})
	if err == nil {
		t.Fatal("undelivered mail must refuse the close")
	}
	if committed.Load() {
		t.Fatal("the commit callback ran before the refusal")
	}
	snapshot, err := ActorSubmissionCheck("child", nil)
	mailboxTestMust(t, err)
	if snapshot.State == nil || *snapshot.State != core.SessionStateParked || snapshot.CloseKind != nil {
		t.Fatalf("snapshot %+v", snapshot)
	}
}

func TestPeerCatchupAndRecipientTransitionCommute(t *testing.T) {
	for _, step := range []struct {
		state, kind string
		archived    bool
		uncertain   bool
		child       bool
	}{
		{"stopped", "suspend", false, false, false},
		{"stopped", "suspend", false, false, true},
		{"stopped", "close", false, true, true},
		{"destroying", "close", false, true, false},
		{"error", "close", true, true, false},
	} {
		var firstRow *core.OutboxRow
		for _, transitionFirst := range []bool{false, true} {
			path := filepath.Join(t.TempDir(), "store.sqlite3")
			record := session("child", "project")
			record.State = core.SessionStateRunning
			mailboxTestMust(t, SaveSessionTo(path, &record))
			if step.child {
				parent := session("parent", "project")
				mailboxTestMust(t, SaveSessionTo(path, &parent))
			}
			connection, err := open(path)
			mailboxTestMust(t, err)
			if step.child {
				mailboxTestExec(t, connection, `INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','parent','request','{"resume_with_parent":true}')`)
			}
			event := mailboxTestParentEvent("subagent-message-peer")
			tx, err := connection.BeginWith(TransactionImmediate)
			mailboxTestMust(t, err)
			transition := func() {
				t.Helper()
				mailboxTestExec(t, tx, "UPDATE sessions SET state=?2,close_kind=?3,archived=?4 WHERE session_id=?1", record.ID, step.state, step.kind, step.archived)
				if _, err := settleRecipientMailboxWith(tx, record.ID, "closed", core.UnattemptedDispositionKeep); err != nil {
					t.Fatal(err)
				}
			}
			if transitionFirst {
				transition()
			}
			peerRequest := "peer-request"
			enqueued, err := enqueueMailboxEventWithAttempt(tx, event.Key, record.ID, mailboxTestEventJSON(t, event), true, true, &peerRequest)
			mailboxTestMust(t, err)
			if enqueued != (EnqueuedInserted{}) {
				t.Fatalf("enqueued %#v", enqueued)
			}
			if !transitionFirst {
				transition()
			}
			if !step.uncertain {
				if removed, err := pruneStoppedChildrenWith(tx); err != nil || removed != 0 {
					t.Fatalf("pruned %d, %v", removed, err)
				}
			}
			row := mailboxTestRow(t, tx, event.Key)
			if row.AttemptID == nil || *row.AttemptID != "peer-request" {
				t.Fatalf("attempt %v", row.AttemptID)
			}
			if (row.UncertainReason != nil) != step.uncertain {
				t.Fatalf("%s %s, transition first=%v: uncertainty %v", step.state, step.kind, transitionFirst, row.UncertainReason)
			}
			if row.Failure != nil {
				t.Fatalf("failure %v", *row.Failure)
			}
			if firstRow != nil {
				if !reflect.DeepEqual(row, firstRow) {
					t.Fatalf("%s %s: the two orders differ: %+v vs %+v", step.state, step.kind, row, firstRow)
				}
			} else {
				firstRow = row
			}
			mailboxTestMust(t, tx.Commit())
			connection.Close()
		}
	}
}

func TestMirrorRestoreProjectionAndMailboxCommitOrRollbackTogether(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMirrorRestoreProjectionAndMailboxCommitOrRollbackTogether", "MJ_TEST_ATOMIC_MIRROR_PROJECTION_MAILBOX") {
		return
	}
	for _, mode := range []string{"matching", "replace", "replace-absent"} {
		record := session(mode, "project")
		record.State = core.SessionStateRunning
		mailboxTestMust(t, SaveSession(&record))
		connection := mailboxTestOpenDefault(t)
		if mode == "replace-absent" {
			mailboxTestExec(t, connection, "DELETE FROM materialized_sessions WHERE session_id=?1", mode)
		} else {
			empty := core.MaterializedSessionEmpty(mode)
			mailboxTestMust(t, SaveMaterializedSession(&empty))
		}
		oldGeneration, _, err := ReadProjectionGenerationIfPresent(mode)
		mailboxTestMust(t, err)
		event := mailboxTestParentEvent("subagent-message-" + mode)
		mailboxTestEnqueuePeer(t, event, mode, true, "peer")
		mailboxTestMust(t, MarkMailboxEventAcceptedForAttempt(event.Key, core.MailboxCommandID(event.Key), 26, "peer"))
		mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES (?1,?2,26,1)", mode, event.Key)
		mailbox := core.CanonicalMailbox{}
		projection := core.MaterializedSessionEmpty(mode)
		if mode != "matching" {
			projection.AppliedEventOrdinal = 2
			projection.AppliedEventDigest = EventDigest(2)
		}
		restore := func() (bool, error) {
			if mode == "matching" {
				return AdvanceProjectionGenerationIfFrontierWithMirror(mode, 0, core.RelayEventGenesisDigest, nil, &MirrorMailboxSeed{Mailbox: &mailbox, Ordinal: 20}, nil)
			}
			return true, SaveRestoredMaterializedSession(&projection, false, &MirrorMailboxSeed{Mailbox: &mailbox, Ordinal: 20}, nil)
		}
		accepted := func() {
			t.Helper()
			if state, err := MailboxDeliveryStateOf(mode, event.Key); err != nil || state != (MailboxDeliveryStateAccepted{Value: 26}) {
				t.Fatalf("%s: %#v, %v", mode, state, err)
			}
		}
		if mode == "matching" {
			advanced, err := AdvanceProjectionGenerationIfFrontierWithMirror(mode, 99, EventDigest(99), nil, &MirrorMailboxSeed{Mailbox: &mailbox, Ordinal: 20}, nil)
			mailboxTestMust(t, err)
			if advanced {
				t.Fatal("a frontier mismatch advanced the generation")
			}
			if generation, err := ReadProjectionGeneration(mode); err != nil || generation != oldGeneration {
				t.Fatalf("generation %d, %v", generation, err)
			}
			accepted()
		}
		mailboxTestExec(t, connection, "CREATE TRIGGER test_fail_mail_restore BEFORE DELETE ON mailbox_delivery_state BEGIN SELECT RAISE(ABORT,'injected restore failure'); END")
		if _, err := restore(); err == nil {
			t.Fatalf("%s: the injected failure did not fail the restore", mode)
		}
		generation, _, err := ReadProjectionGenerationIfPresent(mode)
		mailboxTestMust(t, err)
		if generation != oldGeneration {
			t.Fatalf("%s: generation %d after rollback", mode, generation)
		}
		accepted()
		if !mailboxTestExistsReceipt(t, connection, mode, event.Key) {
			t.Fatalf("%s: the rolled-back restore lost the receipt", mode)
		}
		mailboxTestExec(t, connection, "DROP TRIGGER test_fail_mail_restore")
		if ok, err := restore(); err != nil || !ok {
			t.Fatalf("%s: restore %v, %v", mode, ok, err)
		}
		if generation, err := ReadProjectionGeneration(mode); err != nil || generation != oldGeneration+1 {
			t.Fatalf("%s: generation %d, %v", mode, generation, err)
		}
		loaded, err := LoadMaterializedSession(mode)
		mailboxTestMust(t, err)
		wantOrdinal := uint64(2)
		if mode == "matching" {
			wantOrdinal = 0
		}
		if loaded == nil || loaded.AppliedEventOrdinal != wantOrdinal {
			t.Fatalf("%s: applied ordinal %+v", mode, loaded)
		}
		if state, err := MailboxDeliveryStateOf(mode, event.Key); err != nil || state != (MailboxDeliveryStatePending{}) {
			t.Fatalf("%s: %#v, %v", mode, state, err)
		}
		if mailboxTestExistsReceipt(t, connection, mode, event.Key) {
			t.Fatalf("%s: the restore kept the receipt", mode)
		}
		_, err = ApplyProjectionEvent(mode, oldGeneration, 1, core.RelayEventGenesisDigest, EventDigest(1), &core.MaterializedSessionMutation{})
		var superseded *ProjectionSupersededError
		if !errors.As(err, &superseded) {
			t.Fatalf("%s: %v", mode, err)
		}
	}
}

func mailboxTestExistsReceipt(t *testing.T, connection Queryer, session, key string) bool {
	t.Helper()
	var exists bool
	mailboxTestMust(t, connection.QueryRow("SELECT EXISTS(SELECT 1 FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2)", session, key).Scan(&exists))
	return exists
}

func TestMirrorRestoreFencesOldProjectionBeforeReofferingPeerMail(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMirrorRestoreFencesOldProjectionBeforeReofferingPeerMail", "MJ_TEST_MIRROR_MAIL_PROJECTION_FENCE") {
		return
	}
	for _, existing := range []bool{false, true} {
		id := "absent-generation"
		if existing {
			id = "existing-generation"
		}
		record := session(id, "project")
		record.State = core.SessionStateRunning
		mailboxTestMust(t, SaveSession(&record))
		connection := mailboxTestOpenDefault(t)
		mailboxTestExec(t, connection, "DELETE FROM materialized_sessions WHERE session_id=?1", id)
		if existing {
			mailboxTestExec(t, connection, "INSERT INTO materialized_sessions(session_id,projection_generation) VALUES (?1,4)", id)
		}
		stale, _, err := ReadProjectionGenerationIfPresent(id)
		mailboxTestMust(t, err)
		if want := map[bool]uint64{false: 0, true: 4}[existing]; stale != want {
			t.Fatalf("%s: stale generation %d", id, stale)
		}
		event := mailboxTestParentEvent("subagent-message-" + id)
		mailboxTestEnqueuePeer(t, event, id, true, "peer-attempt")
		mailboxTestMust(t, MarkMailboxEventAcceptedForAttempt(event.Key, core.MailboxCommandID(event.Key), 26, "peer-attempt"))
		mailboxTestMust(t, reofferMirrorMailboxEventsWith(connection, id, map[string]struct{}{}, 20))
		if generation, err := ReadProjectionGeneration(id); err != nil || generation != stale+1 {
			t.Fatalf("%s: generation %d, %v", id, generation, err)
		}
		if state, uncertainty := mailboxTestStateAndUncertainty(t, id, event.Key); state != (MailboxDeliveryStatePending{}) || uncertainty != nil {
			t.Fatalf("%s: %#v %v", id, state, uncertainty)
		}
		mutation := core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
			core.MaterializedMailboxDeliveryEventAccepted{EventKey: event.Key, FromParent: true, Ordinal: 26}}}
		_, err = ApplyProjectionEvent(id, stale, 1, core.RelayEventGenesisDigest, EventDigest(1), &mutation)
		var superseded *ProjectionSupersededError
		if !errors.As(err, &superseded) {
			t.Fatalf("%s: %v", id, err)
		}
		if state, uncertainty := mailboxTestStateAndUncertainty(t, id, event.Key); state != (MailboxDeliveryStatePending{}) || uncertainty != nil {
			t.Fatalf("%s: %#v %v", id, state, uncertainty)
		}
		if mailboxTestExistsReceipt(t, connection, id, event.Key) {
			t.Fatalf("%s: the superseded projection left a receipt", id)
		}
	}
}

func TestMirrorRestoreRemovesUnretainedPostCutProjectedReceiptsBeforePeerCatchup(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMirrorRestoreRemovesUnretainedPostCutProjectedReceiptsBeforePeerCatchup", "MJ_TEST_MIRROR_PROJECTED_RECEIPT_CUT") {
		return
	}
	record := session("recipient", "project")
	record.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&record))
	entries := []struct {
		key     string
		ordinal uint64
	}{{"pre-cut", 10}, {"pre-cut-discarded", 15}, {"post-cut-retained", 25}, {"post-cut-lost", 26}, {"post-cut-discarded", 27}}
	var deliveries []core.MaterializedMailboxDeliveryEvent
	for _, entry := range entries {
		deliveries = append(deliveries, core.MaterializedMailboxDeliveryEventAccepted{EventKey: entry.key, FromParent: true, Ordinal: entry.ordinal})
	}
	mutation := core.MaterializedSessionMutation{MailboxDeliveries: deliveries}
	if _, err := applyProjectionEventTest(DatabasePath(), record.ID, 1, core.RelayEventGenesisDigest, EventDigest(1), &mutation); err != nil {
		t.Fatal(err)
	}
	connection := mailboxTestOpenDefault(t)
	mailboxTestExec(t, connection, "UPDATE mailbox_delivery_state SET discarded_reason=?2 WHERE session_id=?1 AND event_key IN ('pre-cut-discarded','post-cut-discarded')", record.ID, MailboxClearedReason)
	mailboxTestMust(t, reofferMirrorMailboxEventsWith(connection, record.ID, map[string]struct{}{"post-cut-retained": {}}, 20))
	preserved := mailboxTestColumn(t, connection, "SELECT event_key FROM mailbox_delivery_state WHERE session_id=?1 ORDER BY event_key", record.ID)
	if !reflect.DeepEqual(preserved, []string{"post-cut-retained", "pre-cut", "pre-cut-discarded"}) {
		t.Fatalf("preserved %v", preserved)
	}
	for _, entry := range entries {
		event := mailboxTestParentEvent(entry.key)
		mailboxTestEnqueuePeer(t, event, record.ID, true, "peer")
	}
	for _, expected := range []struct {
		key   string
		state MailboxDeliveryState
	}{
		{"pre-cut", MailboxDeliveryStateAccepted{Value: 10}},
		{"pre-cut-discarded", MailboxDeliveryStateDiscarded{}},
		{"post-cut-retained", MailboxDeliveryStateAccepted{Value: 25}},
		{"post-cut-lost", MailboxDeliveryStatePending{}},
		{"post-cut-discarded", MailboxDeliveryStatePending{}},
	} {
		state, uncertainty := mailboxTestStateAndUncertainty(t, record.ID, expected.key)
		if state != expected.state || uncertainty != nil {
			t.Fatalf("%s: %#v %v", expected.key, state, uncertainty)
		}
	}
	pending, err := PendingMailboxEvents(10)
	mailboxTestMust(t, err)
	gotPending := make([]string, 0, len(pending))
	for _, item := range pending {
		gotPending = append(gotPending, item.EventKey)
	}
	slices.Sort(gotPending)
	if !reflect.DeepEqual(gotPending, []string{"post-cut-discarded", "post-cut-lost"}) {
		t.Fatalf("pending %+v", gotPending)
	}

	// Outbox rows already accepted after S (both normal and uncertain-discarded)
	// and cleared by a post-S /clear must also be re-offered on mirror restore,
	// while a pre-S cleared outbox row stays discarded.
	for _, tc := range []struct {
		key       string
		ordinal   uint64
		clearFail bool
		want      MailboxDeliveryState
	}{
		{"outbox-pre-clear", 12, true, MailboxDeliveryStateDiscarded{}},
		{"outbox-post-clear-delivery", 26, false, MailboxDeliveryStatePending{}},
		{"outbox-post-clear-failure", 27, true, MailboxDeliveryStatePending{}},
	} {
		event := mailboxTestParentEvent(tc.key)
		mailboxTestEnqueuePeer(t, event, record.ID, true, "attempt-"+tc.key)
		mailboxTestMust(t, MarkMailboxEventAcceptedForAttempt(tc.key, core.MailboxCommandID(tc.key), tc.ordinal, "attempt-"+tc.key))
		mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms,discarded_reason) VALUES (?1,?2,?3,0,?4)", record.ID, tc.key, tc.ordinal, MailboxClearedReason)
		if tc.clearFail {
			mailboxTestExec(t, connection, "UPDATE mailbox_outbox SET failure=?2 WHERE event_key=?1", tc.key, MailboxClearedReason)
		}
	}
	mailboxTestMust(t, reofferMirrorMailboxEventsWith(connection, record.ID, map[string]struct{}{}, 20))
	for _, tc := range []struct {
		key  string
		want MailboxDeliveryState
	}{
		{"outbox-pre-clear", MailboxDeliveryStateDiscarded{}},
		{"outbox-post-clear-delivery", MailboxDeliveryStatePending{}},
		{"outbox-post-clear-failure", MailboxDeliveryStatePending{}},
	} {
		state, uncertainty := mailboxTestStateAndUncertainty(t, record.ID, tc.key)
		if state != tc.want || uncertainty != nil {
			t.Fatalf("%s: %#v %v; want %#v", tc.key, state, uncertainty, tc.want)
		}
	}

	// Unaccepted and uncertain outbox rows cleared before acceptance must also
	// follow the restore cut S: a pre-S /clear (ordinal 18 <= 20) stays
	// discarded, whereas a post-S /clear (ordinal 28 > 20) is re-offered.
	prePending := mailboxTestParentEvent("pending-cleared-before-cut")
	mailboxTestEnqueuePeer(t, prePending, record.ID, true, "attempt-pre-pending")
	mailboxTestMust(t, clearMailboxWith(connection, record.ID, 18))

	postPending := mailboxTestParentEvent("pending-cleared-after-cut")
	mailboxTestEnqueuePeer(t, postPending, record.ID, true, "attempt-post-pending")
	postUncertain := mailboxTestParentEvent("uncertain-cleared-after-cut")
	mailboxTestEnqueuePeer(t, postUncertain, record.ID, true, "attempt-post-uncertain")
	mailboxTestExec(t, connection, "UPDATE mailbox_delivery_attempts SET uncertain_reason='lost reply' WHERE event_key=?1", postUncertain.Key)
	preStillPendingAtS := mailboxTestParentEvent("pre-s-still-pending-cleared-after-cut")
	mailboxTestEnqueuePeer(t, preStillPendingAtS, record.ID, true, "attempt-pre-still-pending")
	mailboxTestMust(t, MarkMailboxEventAcceptedForAttempt(preStillPendingAtS.Key, core.MailboxCommandID(preStillPendingAtS.Key), 19, "attempt-pre-still-pending"))
	mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES (?1,?2,19,0)", record.ID, preStillPendingAtS.Key)
	prePendingClaimedAfterS := mailboxTestParentEvent("pre-s-pending-claimed-after-cut")
	mailboxTestEnqueuePeer(t, prePendingClaimedAfterS, record.ID, true, "attempt-pre-pending-claimed")
	mailboxTestMust(t, MarkMailboxEventAcceptedForAttempt(prePendingClaimedAfterS.Key, core.MailboxCommandID(prePendingClaimedAfterS.Key), 19, "attempt-pre-pending-claimed"))
	mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,delivery_path,carrier_command_id,accepted_ordinal,claimed_ordinal,updated_at_ms) VALUES (?1,?2,'wake','mailbox-wake-25',19,25,0)", record.ID, prePendingClaimedAfterS.Key)
	prePendingAckedAfterS := mailboxTestParentEvent("pre-s-pending-acked-after-cut")
	mailboxTestEnqueuePeer(t, prePendingAckedAfterS, record.ID, true, "attempt-pre-pending-acked")
	mailboxTestMust(t, MarkMailboxEventAcceptedForAttempt(prePendingAckedAfterS.Key, core.MailboxCommandID(prePendingAckedAfterS.Key), 19, "attempt-pre-pending-acked"))
	mailboxTestExec(t, connection, "INSERT INTO mailbox_delivery_state(session_id,event_key,delivery_path,explicitly_acknowledged,accepted_ordinal,claimed_ordinal,updated_at_ms) VALUES (?1,?2,'hook',1,19,26,0)", record.ID, prePendingAckedAfterS.Key)
	mailboxTestMust(t, clearMailboxWith(connection, record.ID, 28))

	mailboxTestMust(t, ReofferMirrorMailboxEvents(record.ID, &core.CanonicalMailbox{
		PendingEvents: []core.MailboxEvent{preStillPendingAtS, prePendingClaimedAfterS, prePendingAckedAfterS},
	}, 20))
	for _, tc := range []struct {
		key  string
		want MailboxDeliveryState
	}{
		{prePending.Key, MailboxDeliveryStateDiscarded{}},
		{postPending.Key, MailboxDeliveryStatePending{}},
		{postUncertain.Key, MailboxDeliveryStatePending{}},
		{preStillPendingAtS.Key, MailboxDeliveryStateAccepted{Value: 19}},
		{prePendingClaimedAfterS.Key, MailboxDeliveryStateAccepted{Value: 19}},
		{prePendingAckedAfterS.Key, MailboxDeliveryStateAccepted{Value: 19}},
	} {
		state, uncertainty := mailboxTestStateAndUncertainty(t, record.ID, tc.key)
		if state != tc.want || uncertainty != nil {
			t.Fatalf("%s: %#v %v; want %#v", tc.key, state, uncertainty, tc.want)
		}
	}
	for _, key := range []string{prePendingClaimedAfterS.Key, prePendingAckedAfterS.Key} {
		var deliveryPath, carrier, discarded *string
		var acked int
		var claimedOrdinal *int64
		if err := connection.QueryRow(
			"SELECT delivery_path, carrier_command_id, explicitly_acknowledged, claimed_ordinal, discarded_reason FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2",
			record.ID, key,
		).Scan(&deliveryPath, &carrier, &acked, &claimedOrdinal, &discarded); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if deliveryPath != nil || carrier != nil || acked != 0 || claimedOrdinal != nil || discarded != nil {
			t.Fatalf("%s: post-S claim fields survived restore: path=%v carrier=%v acked=%d claimed=%v discarded=%v",
				key, deliveryPath, carrier, acked, claimedOrdinal, discarded)
		}
	}
	// A subsequent /clear on the restored worker must now discard those restored
	// pending events rather than treating them as already consumed.
	mailboxTestMust(t, clearMailboxWith(connection, record.ID, 30))
	for _, key := range []string{prePendingClaimedAfterS.Key, prePendingAckedAfterS.Key} {
		state, uncertainty := mailboxTestStateAndUncertainty(t, record.ID, key)
		if state != (MailboxDeliveryStateDiscarded{}) || uncertainty != nil {
			t.Fatalf("%s after post-restore clear: %#v %v; want Discarded", key, state, uncertainty)
		}
	}
}

func mailboxTestColumn(t *testing.T, conn Queryer, query string, args ...any) []string {
	t.Helper()
	values, err := valuesQueryMap(conn, query, args, func(rows *sql.Rows) (string, error) {
		var value string
		err := rows.Scan(&value)
		return value, err
	})
	mailboxTestMust(t, err)
	return values
}

func TestDeliverableMailboxEventsSkipsHeldRecipients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	for _, id := range []string{"live", "suspended", "closed", "parked", "parked-wake", "failed", "failed-message", "failed-child"} {
		record := session(id, "project")
		if err := SaveSessionTo(path, &record); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mailboxTestExec(t, conn, "UPDATE sessions SET state='running' WHERE session_id='live'")
	mailboxTestExec(t, conn, "UPDATE sessions SET state='stopped', close_kind='suspend' WHERE session_id='suspended'")
	mailboxTestExec(t, conn, "UPDATE sessions SET state='stopped', close_kind='close' WHERE session_id='closed'")
	mailboxTestExec(t, conn, "UPDATE sessions SET state='parked' WHERE session_id IN ('parked', 'parked-wake')")
	mailboxTestExec(t, conn, "UPDATE sessions SET state='error', archived=1 WHERE session_id IN ('failed', 'failed-message', 'failed-child')")
	relation, err := json.Marshal(testSubagent("live", "failed-child"))
	mailboxTestMust(t, err)
	mailboxTestExec(t, conn, "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('failed-child','live','key',?1)", string(relation))
	for _, row := range []struct {
		id, kind string
		unpark   int
	}{
		{"live", "github_comment", 0}, {"suspended", "parent_message", 1},
		{"closed", "parent_message", 0}, {"parked", "github_comment", 0},
		{"parked-wake", "github_comment", 1},
		// A closed sub-agent refuses waking mail; a closed top-level session
		// refuses only messages, because the user can still resume it.
		{"failed", "github_comment", 1}, {"failed-message", "session_message", 1},
		{"failed-child", "github_comment", 1},
	} {
		mailboxTestExec(t, conn, `INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES (?1,?1,?2,0,?3,'now')`, row.id, `{"body":{"type":"`+row.kind+`"}}`, row.unpark)
	}
	check := func(want ...string) {
		t.Helper()
		entries, err := deliverableMailboxEventsWith(conn, nil, 10)
		mailboxTestMust(t, err)
		var ids []string
		for _, entry := range entries {
			ids = append(ids, entry.TargetSessionID)
		}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("deliverable = %v, want %v", ids, want)
		}
	}
	check("closed", "failed-child", "failed-message", "live", "parked-wake")
	resumed := session("failed", "project")
	resumed.State = core.SessionStateRunning
	mailboxTestMust(t, saveResumedSessionTo(path, &resumed, nil))
	check("closed", "failed", "failed-child", "failed-message", "live", "parked-wake")
}

// An older daemon queued waking messages for a top-level session without the
// unpark flag. A park must still see them, and never see a quiet or settled one.
// A new waking message starts a parked sub-agent as it does a top-level session.
func TestUndeliveredWakingMailIgnoresTheUnparkFlag(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestUndeliveredWakingMailIgnoresTheUnparkFlag", "MJ_TEST_WAKING_MAIL") {
		return
	}
	orchestrator := session("orchestrator", "project")
	lead := session("lead", "project")
	orchestrator.State, lead.State = core.SessionStateRunning, core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&lead))
	relation := testSubagent(lead.ID, orchestrator.ID)
	mailboxTestMust(t, SaveSubagentSession(&orchestrator, &relation))
	check := func(id string, want bool) {
		t.Helper()
		if got, err := SessionHasUndeliveredWakingMail(id); err != nil || got != want {
			t.Fatalf("%s waking mail = %v, %v, want %v", id, got, err, want)
		}
	}
	event := func(key string, wake bool) (string, string) {
		return key, mailboxTestEventJSON(t, core.MailboxEvent{Key: key, Source: "mjolnir", Wake: wake, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: key}})
	}
	key, encoded := event("quiet", false)
	_, err := EnqueueTurnMailboxEvent(key, lead.ID, encoded, false)
	mailboxTestMust(t, err)
	check(lead.ID, false)
	key, encoded = event("older-daemon", true)
	_, err = EnqueueMailboxEvent(key, lead.ID, encoded, true, false)
	mailboxTestMust(t, err)
	check(lead.ID, true)
	mailboxTestMust(t, MarkMailboxEventFailed(key, "refused"))
	check(lead.ID, false)
	for _, id := range []string{lead.ID, orchestrator.ID} {
		key, encoded = event("turn-"+id, true)
		_, err = EnqueueTurnMailboxEvent(key, id, encoded, true)
		mailboxTestMust(t, err)
	}
	check(lead.ID, true)
	unparks := map[string]bool{}
	entries, err := PendingMailboxEvents(10)
	mailboxTestMust(t, err)
	for _, entry := range entries {
		unparks[entry.EventKey] = entry.Unpark
	}
	if want := map[string]bool{"quiet": false, "turn-lead": true, "turn-orchestrator": true}; !reflect.DeepEqual(unparks, want) {
		t.Fatalf("unpark flags = %v, want %v", unparks, want)
	}
}

func TestArchivePrimaryPrunesOnlyPendingGithubNotices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	record := session("primary", "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, row := range []struct {
		key, kind string
		accepted  any
	}{
		{"pending", "github_comment", nil}, {"uncertain", "github_comment", "now"}, {"history", "github_review", "now"}, {"message", "session_message", nil},
	} {
		mailboxTestExec(t, conn, `INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at,accepted_at) VALUES (?1,'primary',?2,0,0,'now',?3)`, row.key, `{"body":{"type":"`+row.kind+`"}}`, row.accepted)
	}
	mailboxTestExec(t, conn, `INSERT INTO mailbox_delivery_attempts(event_key,attempt_id,command_id,uncertain_reason) VALUES ('uncertain','att-1','cmd-1','closed before ack')`)
	if err := setSessionArchivedTo(path, "primary", true); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key IN ('pending','uncertain') AND failure=?1", MailboxClearedReason).Scan(&count); err != nil || count != 2 {
		t.Fatalf("cleared count=%d err=%v, want 2", count, err)
	}
	if err := conn.QueryRow("SELECT count(*) FROM mailbox_delivery_attempts WHERE event_key='uncertain'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("remaining uncertain attempts=%d err=%v", count, err)
	}
	if err := conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE (event_key='history' AND accepted_at='now' AND failure IS NULL) OR (event_key='message' AND accepted_at IS NULL)").Scan(&count); err != nil || count != 2 {
		t.Fatalf("retained count=%d err=%v", count, err)
	}
}

func TestMailboxLifecycleTransitionPrunesChildWork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	child := session("child", "project")
	child.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSessionTo(path, &parent))
	mailboxTestMust(t, SaveSessionTo(path, &child))
	conn, err := open(path)
	mailboxTestMust(t, err)
	defer conn.Close()
	relation := testSubagent(parent.ID, child.ID)
	encoded, err := json.Marshal(relation)
	mailboxTestMust(t, err)
	mailboxTestExec(t, conn, "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','parent','key',?1)", string(encoded))
	event := core.MailboxEvent{Key: "subagent-message-pending", Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "hello"}}
	_, err = EnqueueMailboxEventWith(conn, event.Key, child.ID, mailboxTestEventJSON(t, event), true, true)
	mailboxTestMust(t, err)
	mailboxTestEnqueueQuestion(t, conn, parent.ID, child.ID, "subagent-question-child")
	child.State = core.SessionStateStopped
	mailboxTestMust(t, saveLifecycleSessionTo(path, &child))
	var count int
	mailboxTestMust(t, conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key IN ('subagent-message-pending','subagent-question-child')").Scan(&count))
	if count != 0 {
		t.Fatalf("remaining child work = %d", count)
	}
}

func TestMailboxLifecycleTransitionNotifiesTarget(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestMailboxLifecycleTransitionNotifiesTarget", "MJ_TEST_MAILBOX_TRANSITION_NOTIFY") {
		return
	}
	record := session("target", "project")
	record.State = core.SessionStateStopped
	mailboxTestMust(t, SaveSession(&record))
	DrainChangedMailboxTargets()
	DrainSubagentQuestionsChanged()
	select {
	case <-OutboxNotify():
	default:
	}
	record.State = core.SessionStateRunning
	mailboxTestMust(t, SaveLifecycleSession(&record))
	select {
	case <-OutboxNotify():
	default:
		t.Fatal("state transition did not wake outbox")
	}
	if got := DrainChangedMailboxTargets(); !reflect.DeepEqual(got, []string{"target"}) {
		t.Fatalf("changed targets = %v", got)
	}
	if !DrainSubagentQuestionsChanged() {
		t.Fatal("live parent did not wake question reconciliation")
	}
}

func TestDeliverableMailboxExcludesResumeWithParentAndArchivedPrimaryGithubEnqueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	parent := session("parent", "project")
	parent.State = core.SessionStateStopped
	parent.Archived = true
	child := session("child", "project")
	child.State = core.SessionStateStopped
	mailboxTestMust(t, SaveSessionTo(path, &parent))
	mailboxTestMust(t, SaveSessionTo(path, &child))
	conn, err := open(path)
	mailboxTestMust(t, err)
	defer conn.Close()

	relation := testSubagent(parent.ID, child.ID)
	relation.ResumeWithParent = true
	encoded, err := json.Marshal(relation)
	mailboxTestMust(t, err)
	mailboxTestExec(t, conn, "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','parent','key',?1)", string(encoded))
	msg := core.MailboxEvent{Key: "subagent-message-rwp", Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "wait"}}
	mailboxTestExec(t, conn, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES (?1,?2,?3,1,0,'now')",
		msg.Key, child.ID, mailboxTestEventJSON(t, msg))
	entries, err := deliverableMailboxEventsWith(conn, nil, 10)
	mailboxTestMust(t, err)
	if len(entries) != 0 {
		t.Fatalf("stopped resume_with_parent child included: %+v", entries)
	}

	ghJSON := `{"key":"gh-archived","source":"github","wake":false,"created_at_ms":2,"body":{"type":"github_comment","owner":"o","repo":"r","number":1,"title":"t","url":"u","author":"a","body":"b"}}`
	stored, err := enqueueGithubEvent(conn, "gh-archived", parent.ID, ghJSON, false)
	mailboxTestMust(t, err)
	if stored {
		t.Fatal("enqueued GitHub notice for archived primary session")
	}
}

func TestDeliverableMailboxHandlesMalformedJSONTargetFilterAndPerTargetLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	liveA := session("live-a", "project")
	liveA.State = core.SessionStateRunning
	liveB := session("live-b", "project")
	liveB.State = core.SessionStateRunning
	archived := session("archived-primary", "project")
	archived.State = core.SessionStateStopped
	archived.Archived = true
	closedChild := session("closed-child", "project")
	closedChild.State = core.SessionStateStopped
	for _, record := range []*core.SessionRecord{&liveA, &liveB, &archived, &closedChild} {
		mailboxTestMust(t, SaveSessionTo(path, record))
	}
	conn, err := open(path)
	mailboxTestMust(t, err)
	defer conn.Close()

	relation, err := json.Marshal(testSubagent(liveA.ID, closedChild.ID))
	mailboxTestMust(t, err)
	// Malformed event_json rows must not abort reads or prunes.
	mailboxTestExec(t, conn, "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('closed-child','live-a','req',?1)", string(relation))
	mailboxTestExec(t, conn, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('bad-closed','closed-child','{broken',0,0,'2026-01-01T00:00:00Z')")
	mailboxTestExec(t, conn, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('subagent-question-bad','live-a','{broken',0,0,'2026-01-01T00:00:00Z')")
	mailboxTestExec(t, conn, "INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('bad-archived','archived-primary','{broken',0,0,'2026-01-01T00:00:00Z')")
	mailboxTestExec(t, conn, `INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('gh-archived','archived-primary','{"body":{"type":"github_comment"}}',0,0,'2026-01-01T00:00:01Z')`)
	// Three non-refusable rows ahead of one parent_message on closed-child must not crowd it out of limit=2.
	for i := 1; i <= 3; i++ {
		mailboxTestExec(t, conn, `INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES (?1,'closed-child','{"body":{"type":"github_comment"}}',0,0,?2)`,
			fmt.Sprintf("closed-note-%d", i), fmt.Sprintf("2026-01-01T00:00:0%dZ", i))
	}
	mailboxTestExec(t, conn, `INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('closed-parent-msg','closed-child','{"body":{"type":"parent_message","text":"hi"}}',1,0,'2026-01-01T00:00:09Z')`)
	for i := 1; i <= 3; i++ {
		mailboxTestExec(t, conn, `INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES (?1,'live-a','{"body":{"type":"plain_text","text":"a"}}',0,0,?2)`,
			fmt.Sprintf("a-%d", i), fmt.Sprintf("2026-01-01T00:00:0%dZ", i))
	}
	mailboxTestExec(t, conn, `INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('b-1','live-b','{"body":{"type":"plain_text","text":"b"}}',0,0,'2026-01-01T00:00:01Z')`)

	entries, err := deliverableMailboxEventsWith(conn, nil, 2)
	mailboxTestMust(t, err)
	var keys []string
	for _, entry := range entries {
		keys = append(keys, entry.EventKey)
	}
	wantAll := []string{"closed-parent-msg", "subagent-question-bad", "a-1", "b-1"}
	if fmt.Sprint(keys) != fmt.Sprint(wantAll) {
		t.Fatalf("full deliverable keys = %v, want %v", keys, wantAll)
	}

	scoped, err := deliverableMailboxEventsWith(conn, []string{"live-b"}, 2)
	mailboxTestMust(t, err)
	if len(scoped) != 1 || scoped[0].EventKey != "b-1" {
		t.Fatalf("scoped deliverable entries = %+v, want [b-1]", scoped)
	}

	pruned, err := prunePendingGithubNoticesForArchivedPrimariesWith(conn, nil)
	mailboxTestMust(t, err)
	if pruned != 1 {
		t.Fatalf("pruned archived github notices = %d, want 1", pruned)
	}
	if _, err := pruneStaleSubagentQuestionsForChildWith(conn, &closedChild.ID, &liveA.ID); err != nil {
		t.Fatalf("prune stale subagent questions failed on malformed JSON: %v", err)
	}
}

func TestForwardedChildQuestionBaselineWakesParentAndRollbackDiscardsTargets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	parent := session("parent-live", "project")
	parent.State = core.SessionStateRunning
	child := session("child-live", "project")
	child.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSessionTo(path, &parent))
	mailboxTestMust(t, SaveSessionTo(path, &child))
	conn, err := open(path)
	mailboxTestMust(t, err)
	defer conn.Close()
	relation, err := json.Marshal(testSubagent(parent.ID, child.ID))
	mailboxTestMust(t, err)
	mailboxTestExec(t, conn, "INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES (?1,?2,'req',?3)",
		child.ID, parent.ID, string(relation))

	_ = DrainChangedMailboxTargets()
	_, _ = DrainMailboxDeliveryWake()

	// Rolled-back tracked transaction must not leak or emit notifications.
	tx, err := conn.Begin()
	mailboxTestMust(t, err)
	committed := false
	flush := trackTxMailboxTargets(tx)
	recordTxMailboxTarget(tx, "rolled-back")
	_ = tx.Rollback()
	flush(&committed)
	if targets, full := DrainMailboxDeliveryWake(); full || len(targets) != 0 {
		t.Fatalf("rollback emitted delivery wake: targets=%v full=%v", targets, full)
	}

	digest := "1111111111111111111111111111111111111111111111111111111111111111"
	req := core.ElicitationRequest{
		ID:      "q-1",
		Message: "Which branch?",
		Fields:  []core.ElicitationField{},
	}
	mat := &core.MaterializedSession{
		SessionID:           child.ID,
		AppliedEventOrdinal: 1,
		AppliedEventDigest:  digest,
		Execution:           core.MaterializedExecutionStateRunning{},
		Transcript:          []*core.TranscriptItem{},
		QueuedPrompts:       []core.MaterializedQueuedPrompt{},
		PendingElicitations: []core.ElicitationRequest{req},
	}
	baseline := &core.LiveSessionBaseline{
		State: core.RelayOperationalState{SessionID: child.ID, LatestOrdinal: 1, LatestDigest: digest},
	}
	installed, err := installLiveSessionBaselineTo(path, mat, baseline, 0)
	mailboxTestMust(t, err)
	if !installed {
		t.Fatal("expected live baseline install to succeed")
	}
	deliveryTargets, full := DrainMailboxDeliveryWake()
	if full || fmt.Sprint(deliveryTargets) != "[parent-live]" {
		t.Fatalf("delivery wake = (%v, %v), want ([parent-live], false)", deliveryTargets, full)
	}
	if reportTargets := DrainChangedMailboxTargets(); fmt.Sprint(reportTargets) != "[parent-live]" {
		t.Fatalf("report wake = %v, want [parent-live]", reportTargets)
	}
}

func TestArchivedPrimaryQueryFollowsWithoutNoticeAndTimelineWakesTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	archived := session("archived-primary", "project")
	archived.State = core.SessionStateStopped
	archived.Archived = true
	live := session("live-primary", "project")
	live.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSessionTo(path, &archived))
	mailboxTestMust(t, SaveSessionTo(path, &live))
	conn, err := open(path)
	mailboxTestMust(t, err)
	defer conn.Close()

	tx, err := conn.Begin()
	mailboxTestMust(t, err)
	committed := false
	flush := trackTxMailboxTargets(tx)
	sub := &GithubQuerySubscription{ID: 7, SessionID: archived.ID, Owner: "acme", Repo: "repo", Follow: true, Query: "is:issue"}
	item := &GithubSeenItem{
		Number: 99, Kind: "issue", Title: "bug", Body: "details", Author: "alice",
		URL: "https://github.com/acme/repo/issues/99", UpdatedAt: "2026-01-01T00:00:00Z", CreatedAt: "2026-01-01T00:00:00Z",
	}
	enqueued, err := deliverQueryMatch(tx, sub, item)
	mailboxTestMust(t, err)
	if enqueued {
		t.Fatal("archived primary should not receive query-match notice")
	}
	// Advance timeline_at and re-deliver the same match; cursor must not rewind.
	mailboxTestExec(t, tx, "UPDATE github_watch_items SET timeline_at='2026-01-02T00:00:00Z' WHERE owner='acme' AND repo='repo' AND number=99")
	_, err = deliverQueryMatch(tx, sub, item)
	mailboxTestMust(t, err)
	mailboxTestMust(t, tx.Commit())
	committed = true
	flush(&committed)

	var watchCount int
	var timelineAt string
	mailboxTestMust(t, conn.QueryRow("SELECT COUNT(*) FROM github_watch_subscriptions WHERE owner='acme' AND repo='repo' AND number=99 AND session_id=?1", archived.ID).Scan(&watchCount))
	mailboxTestMust(t, conn.QueryRow("SELECT timeline_at FROM github_watch_items WHERE owner='acme' AND repo='repo' AND number=99").Scan(&timelineAt))
	if watchCount != 1 || timelineAt != "2026-01-02T00:00:00Z" {
		t.Fatalf("watchCount=%d timelineAt=%s, want 1 and 2026-01-02T00:00:00Z", watchCount, timelineAt)
	}
	// Unarchiving and replaying item 99 (matched while archived) or item 98
	// (cleared on archive) must not re-enqueue either query-match notice.
	mailboxTestExec(t, conn, "UPDATE sessions SET archived=0 WHERE session_id=?1", archived.ID)
	replayed, err := deliverQueryMatch(conn, sub, item)
	mailboxTestMust(t, err)
	if replayed {
		t.Fatal("replayed query match after unarchive should remain deduplicated")
	}
	item98 := *item
	item98.Number = 98
	enqueued98, err := deliverQueryMatch(conn, sub, &item98)
	mailboxTestMust(t, err)
	if !enqueued98 {
		t.Fatal("expected initial query match while unarchived")
	}
	mailboxTestMust(t, setSessionArchivedTo(path, archived.ID, true))
	mailboxTestMust(t, setSessionArchivedTo(path, archived.ID, false))
	replayed98, err := deliverQueryMatch(conn, sub, &item98)
	mailboxTestMust(t, err)
	if replayed98 {
		t.Fatal("archived query match should remain deduplicated after unarchive")
	}

	// Timeline commit must emit a targeted wake for the live subscriber only.
	mailboxTestMust(t, registerGithubWatch(conn, &GithubWatchRegistration{
		Owner: "acme", Repo: "repo", Number: 100, SessionID: live.ID,
		Role: GithubSubscriptionRoleParticipant, SubscribedAt: "2026-01-01T00:00:00Z",
		Kind: "issue", Title: "live", URL: "https://github.com/acme/repo/issues/100", CreatedAt: "2026-01-01T00:00:00Z",
	}))
	_ = DrainChangedMailboxTargets()
	_, _ = DrainMailboxDeliveryWake()
	watch := GithubItemWatch{Owner: "acme", Repo: "repo", Number: 100, TimelineAt: "2026-01-01T00:00:00Z", ReviewCommentsAt: "2026-01-01T00:00:00Z", ProcessedAt: "2026-01-01T00:00:00Z"}
	progress := GithubItemProgress{TimelineAt: "2026-01-01T00:01:00Z", ReviewCommentsAt: "2026-01-01T00:00:00Z", ProcessedAt: "2026-01-01T00:01:00Z"}
	repo := "acme/repo"
	events := []MappedGithubEvent{{
		Key: "comment-1", Timestamp: "2026-01-01T00:01:00Z",
		Body: core.MailboxEventBodyGithubComment{Repo: &repo, Number: 100, Title: "live", Author: "bob", Body: "hi"},
	}}
	out, err := commitGithubTimelineWith(conn, watch, progress, events, nil, nil)
	mailboxTestMust(t, err)
	if !out.committed || !out.enqueued {
		t.Fatalf("unexpected timeline outcome: %+v", out)
	}
	if targets, full := DrainMailboxDeliveryWake(); full || fmt.Sprint(targets) != "[live-primary]" {
		t.Fatalf("timeline delivery wake = (%v, %v), want ([live-primary], false)", targets, full)
	}

	_ = DrainChangedMailboxTargets()
	NotifyReportTargetChanged("child-report-only")
	if targets, full := DrainMailboxDeliveryWake(); full || len(targets) != 0 {
		t.Fatalf("report-only wake queued delivery: targets=%v full=%v", targets, full)
	}
	if reportTargets := DrainChangedMailboxTargets(); fmt.Sprint(reportTargets) != "[child-report-only]" {
		t.Fatalf("report-only targets = %v, want [child-report-only]", reportTargets)
	}
}

func TestFinishedReceiptConvergenceAndRetirement(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestFinishedReceiptConvergenceAndRetirement", "MJ_TEST_FINISHED_RECEIPTS") {
		return
	}
	for _, order := range []string{"project-first", "enqueue-first"} {
		record := session(order, "project")
		record.State = core.SessionStateRunning
		mailboxTestMust(t, SaveSession(&record))
		event := mailboxTestSessionEvent("subagent-finished-"+order, "child")
		project := func() {
			t.Helper()
			mutation := core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{core.MaterializedMailboxDeliveryEventAccepted{EventKey: event.Key, Ordinal: 17}}, FinishedKeyPins: []core.FinishedKeyPin{{EventKey: event.Key, PinID: "pin-1"}}}
			if _, err := applyProjectionEventTest(DatabasePath(), order, 1, core.RelayEventGenesisDigest, EventDigest(1), &mutation); err != nil {
				t.Fatal(err)
			}
		}
		if order == "project-first" {
			project()
		}
		mailboxTestEnqueueDefault(t, event, order, false)
		if order == "enqueue-first" {
			project()
		}
		state, uncertainty := mailboxTestStateAndUncertainty(t, order, event.Key)
		if state != (MailboxDeliveryStateAccepted{Value: 17}) || uncertainty != nil {
			t.Fatalf("%s: %v %v", order, state, uncertainty)
		}
		pending, err := PendingMailboxEvents(10)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range pending {
			if row.EventKey == event.Key {
				t.Fatalf("%s: accepted event pending", order)
			}
		}
		correction := "subagent-finished-unanswered-" + order
		noReceipt := "subagent-finished-no-receipt-" + order
		conn := mailboxTestOpenDefault(t)
		pendingKey := "subagent-finished-pending-" + order
		uncertainKey := "subagent-finished-uncertain-" + order
		for _, key := range []string{pendingKey, uncertainKey} {
			mailboxTestEnqueueDefault(t, mailboxTestSessionEvent(key, "child"), order, false)
			mailboxTestExec(t, conn, "INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES (?1,?2,17,1)", order, key)
		}
		mailboxTestExec(t, conn, "UPDATE mailbox_outbox SET accepted_at='now' WHERE event_key=?1", uncertainKey)
		mailboxTestExec(t, conn, "INSERT INTO mailbox_delivery_attempts(event_key,attempt_id,command_id,uncertain_reason) VALUES (?1,'attempt','command','unknown')", uncertainKey)
		got, err := SettledFinishedKeys(order, []core.FinishedKeyPin{{EventKey: event.Key, PinID: "pin-1"}, {EventKey: event.Key, PinID: "wrong"}, {EventKey: event.Key, PinID: ""}, {EventKey: correction, PinID: "pin-2"}, {EventKey: noReceipt, PinID: "pin-3"}, {EventKey: pendingKey, PinID: "pin-4"}, {EventKey: uncertainKey, PinID: "pin-5"}, {EventKey: "other", PinID: "pin-6"}})
		if err != nil || len(got) != 1 || got[0].EventKey != event.Key {
			t.Fatalf("%s: settled %v: %v", order, got, err)
		}
	}
}

func TestFinishedPinMirrorCutRestoresExactToken(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestFinishedPinMirrorCutRestoresExactToken", "MJ_TEST_FINISHED_PIN_CUT") {
		return
	}
	record := session("pin-cut", "project")
	record.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&record))
	event := mailboxTestSessionEvent("subagent-finished-pin-cut", "child")
	mailboxTestEnqueueDefault(t, event, record.ID, false)
	conn := mailboxTestOpenDefault(t)
	mailboxTestExec(t, conn, "INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms,pin_id) VALUES (?1,?2,3,0,'pin-after')", record.ID, event.Key)
	t0 := core.CanonicalMailbox{PendingEvents: []core.MailboxEvent{event}}
	mailboxTestMust(t, ReofferMirrorMailboxEvents(record.ID, &t0, 4))
	var current sql.NullString
	mailboxTestMust(t, conn.QueryRow("SELECT pin_id FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2", record.ID, event.Key).Scan(&current))
	if current.Valid {
		t.Fatalf("T0 retained %q", current.String)
	}
	t1 := core.CanonicalMailbox{DeliveredEventKeys: map[string]uint64{event.Key: 5}, FinishedKeyPins: map[string]string{event.Key: "pin-at-cut"}}
	mailboxTestMust(t, ReofferMirrorMailboxEvents(record.ID, &t1, 5))
	mailboxTestMust(t, conn.QueryRow("SELECT pin_id FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2", record.ID, event.Key).Scan(&current))
	if !current.Valid || current.String != "pin-at-cut" {
		t.Fatalf("T1 pin %v", current)
	}
	state, err := MailboxDeliveryStateOf(record.ID, event.Key)
	if err != nil || state != (MailboxDeliveryStateAccepted{Value: 5}) {
		t.Fatalf("T1 receipt = %v: %v", state, err)
	}
	settled, err := SettledFinishedKeys(record.ID, []core.FinishedKeyPin{{EventKey: event.Key, PinID: "pin-at-cut"}})
	if err != nil || len(settled) != 1 {
		t.Fatalf("T1 settlement = %v: %v", settled, err)
	}
}

func TestAutoSuspendMailboxHoldsDuringTeardownAndWakesAfterward(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	for _, id := range []string{"parent", "child"} {
		r := session(id, "project")
		if err := SaveSessionTo(path, &r); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	mailboxTestExec(t, conn, `INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','parent','child','{"auto_suspended":true}')`)
	mailboxTestExec(t, conn, `UPDATE sessions SET state='closing',close_kind=NULL WHERE session_id='child'`)
	event := mailboxTestParentEvent("subagent-message-autosuspend")
	if _, err := EnqueueMailboxEventWith(conn, event.Key, "child", mailboxTestEventJSON(t, event), true, true); err != nil {
		t.Fatal(err)
	}
	entries, err := deliverableMailboxEventsWith(conn, nil, 10)
	if err != nil || len(entries) != 0 {
		t.Fatalf("closing: %v %v", entries, err)
	}
	mailboxTestExec(t, conn, `UPDATE sessions SET state='stopped',close_kind='suspend' WHERE session_id='child'`)
	entries, err = deliverableMailboxEventsWith(conn, nil, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("stopped: %v %v", entries, err)
	}
	mailboxTestExec(t, conn, `UPDATE mailbox_outbox SET unpark=0`)
	entries, err = deliverableMailboxEventsWith(conn, nil, 10)
	if err != nil || len(entries) != 0 {
		t.Fatalf("no unpark: %v %v", entries, err)
	}
	mailboxTestExec(t, conn, `UPDATE sessions SET close_kind='close' WHERE session_id='child'`)
	entries, err = deliverableMailboxEventsWith(conn, nil, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("permanent close: %v %v", entries, err)
	}
}

func TestAutoSuspendAtomicEligibilityAndRollback(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestAutoSuspendAtomicEligibilityAndRollback", "MJ_TEST_AUTO_SUSPEND_GUARD") {
		return
	}
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&parent))
	child := session("child", "project")
	child.State = core.SessionStateParked
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker/child")}
	relation := testSubagent("parent", "child")
	relation.Orchestrator = true
	mailboxTestMust(t, SaveSubagentSession(&child, &relation))
	episode := child.UpdatedAt
	mailboxTestMust(t, SaveParkedSubagentSession(&child, episode))
	_, err := SaveIdleParkedSuspensionIntentWithCommit(&child, nil, nil, "different", func() error { return nil })
	if !errors.Is(err, ErrIdleParkedNotEligible) {
		t.Fatalf("stale episode: %v", err)
	}
	conn := mailboxTestOpenDefault(t)
	mailboxTestExec(t, conn, `INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) SELECT 'auto-env','child','active',placement_json FROM environments WHERE owner_session_id='parent' LIMIT 1`)
	mailboxTestExec(t, conn, `UPDATE environment_bindings SET environment_id='auto-env' WHERE session_id='child'`)
	mailboxTestExec(t, conn, `INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('queued','child','{}',1,1,'now')`)
	_, err = SaveIdleParkedSuspensionIntentWithCommit(&child, nil, nil, episode, func() error { return nil })
	if !errors.Is(err, ErrIdleParkedNotEligible) {
		t.Fatalf("pending message: %v", err)
	}
	mailboxTestExec(t, conn, `DELETE FROM mailbox_outbox WHERE event_key='queued'`)
	borrower := session("borrower", "project")
	borrower.State = core.SessionStateStopped
	borrowerRelation := testSubagent("child", "borrower")
	mailboxTestMust(t, SaveSubagentSession(&borrower, &borrowerRelation))
	mailboxTestExec(t, conn, `UPDATE environment_bindings SET environment_id='auto-env' WHERE session_id='borrower'`)
	for _, state := range []core.SessionState{core.SessionStateParked, core.SessionStateStartupCleanup, core.SessionStateError} {
		mailboxTestExec(t, conn, `UPDATE sessions SET state=?1 WHERE session_id='borrower'`, state.AsStr())
		if _, err := SaveIdleParkedSuspensionIntentWithCommit(&child, nil, nil, episode, func() error { return nil }); !errors.Is(err, ErrIdleParkedNotEligible) {
			t.Fatalf("active borrower state %s: %v", state, err)
		}
	}
	mailboxTestExec(t, conn, `UPDATE sessions SET state='stopped' WHERE session_id='borrower'`)
	intent, err := SaveIdleParkedSuspensionIntentWithCommit(&child, nil, nil, episode, func() error { return nil })
	mailboxTestMust(t, err)
	snap, err := ActorSubmissionCheck(child.ID, nil)
	mailboxTestMust(t, err)
	if !snap.AutoSuspended || snap.State == nil || *snap.State != core.SessionStateClosing {
		t.Fatalf("intent: %+v", snap)
	}
	mailboxTestMust(t, RollbackAutoSuspendedClosing(&intent.Previous))
	snap, err = ActorSubmissionCheck(child.ID, nil)
	mailboxTestMust(t, err)
	if snap.AutoSuspended || snap.State == nil || *snap.State != core.SessionStateParked {
		t.Fatalf("rollback: %+v", snap)
	}
	loaded, err := LoadSubagent(child.ID)
	mailboxTestMust(t, err)
	if loaded.ParkedAt == nil || *loaded.ParkedAt != episode {
		t.Fatalf("lost park episode: %+v", loaded)
	}
}

// Only a close in flight, a stopped child, or its resume may carry a
// sub-agent's auto_suspended flag. Any other state the session is written in
// drops it in the same transaction, whichever writer saves the state, and
// keeps the parked_at episode.
func TestAutoSuspendFlagLeavesWithAnyStateThatCannotCarryIt(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestAutoSuspendFlagLeavesWithAnyStateThatCannotCarryIt", "MJ_TEST_AUTO_SUSPEND_FLAG") {
		return
	}
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&parent))
	child := session("child", "project")
	child.State = core.SessionStateParked
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker/child")}
	relation := testSubagent("parent", "child")
	mailboxTestMust(t, SaveSubagentSession(&child, &relation))
	const episode = "2026-12-01T00:00:00Z"
	conn := mailboxTestOpenDefault(t)
	// An idle auto-suspend in flight: Closing, with its intent recorded.
	reset := func() {
		t.Helper()
		mailboxTestExec(t, conn, `UPDATE sessions SET state='closing', close_kind='suspend', closing_consent='{"consent":null}' WHERE session_id='child'`)
		mailboxTestExec(t, conn, `UPDATE subagent_sessions SET record_json=json_set(record_json,'$.auto_suspended',json('true'),'$.parked_at',?1) WHERE child_session_id='child'`, episode)
	}
	writers := map[string]func(*core.SessionRecord) error{
		"lifecycle save": SaveLifecycleSession,
		"session save":   SaveSession,
	}
	for _, tc := range []struct {
		state core.SessionState
		keeps bool
	}{
		{core.SessionStateParked, false},
		{core.SessionStateError, false},
		{core.SessionStateLost, false},
		{core.SessionStateProvisioning, true},
		{core.SessionStateStartupCleanup, true},
		{core.SessionStateStopped, true},
	} {
		for name, write := range writers {
			reset()
			record := child
			record.State = tc.state
			mailboxTestMust(t, write(&record))
			loaded, err := LoadSubagent(child.ID)
			mailboxTestMust(t, err)
			if loaded.AutoSuspended != tc.keeps || loaded.ParkedAt == nil || *loaded.ParkedAt != episode {
				t.Fatalf("%s to %s: auto_suspended=%v parked_at=%v, want auto_suspended=%v and %s",
					name, tc.state, loaded.AutoSuspended, loaded.ParkedAt, tc.keeps, episode)
			}
			if tc.keeps {
				continue
			}
			var kind, consent *string
			mailboxTestMust(t, conn.QueryRow(`SELECT close_kind, closing_consent FROM sessions WHERE session_id='child'`).Scan(&kind, &consent))
			if kind != nil || consent != nil {
				t.Fatalf("%s to %s kept close_kind=%v closing_consent=%v", name, tc.state, kind, consent)
			}
		}
	}
	// The rollback of an auto-suspend still refuses a row that is no longer Closing.
	reset()
	record := child
	record.State = core.SessionStateParked
	mailboxTestMust(t, SaveLifecycleSession(&record))
	if err := RollbackAutoSuspendedClosing(&record); err == nil {
		t.Fatal("the rollback took a session that is not Closing")
	}
}

func TestEnqueueIdleAutoSuspendBlockedNotice(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestEnqueueIdleAutoSuspendBlockedNotice", "MJ_TEST_IDLE_NOTICE") {
		return
	}
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&parent))
	child := session("child", "project")
	child.State = core.SessionStateParked
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker/child")}
	relation := testSubagent(parent.ID, child.ID)
	relation.Orchestrator = true
	mailboxTestMust(t, SaveSubagentSession(&child, &relation))
	episode := child.UpdatedAt
	mailboxTestMust(t, SaveParkedSubagentSession(&child, episode))
	conn := mailboxTestOpenDefault(t)
	mailboxTestExec(t, conn, `INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) SELECT 'auto-env','child','active',placement_json FROM environments WHERE owner_session_id='parent' LIMIT 1`)
	mailboxTestExec(t, conn, `UPDATE environment_bindings SET environment_id='auto-env' WHERE session_id='child'`)
	check := func(key string, want IdleAutoSuspendNoticeResult) {
		t.Helper()
		event := core.MailboxEvent{Key: key, Source: "mjolnir", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: key}}
		got, err := EnqueueIdleAutoSuspendBlockedNotice(child.ID, parent.ID, episode, key, mailboxTestEventJSON(t, event))
		if err != nil || got != want {
			t.Fatalf("%s: got %v err %v, want %v", key, got, err, want)
		}
	}
	check("notice", IdleAutoSuspendNoticeEnqueued)
	if entries, err := PendingMailboxEvents(10); err != nil || len(entries) != 1 || !entries[0].Unpark {
		t.Fatalf("notice cannot start a parked parent: %+v %v", entries, err)
	}
	event := core.MailboxEvent{Key: "notice", Source: "mjolnir", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: "changed"}}
	got, err := EnqueueIdleAutoSuspendBlockedNotice(child.ID, parent.ID, episode, "notice", mailboxTestEventJSON(t, event))
	if err != nil || got != IdleAutoSuspendNoticeAlreadyNotified {
		t.Fatalf("duplicate: %v %v", got, err)
	}
	for _, state := range []string{"running", "stopped"} {
		mailboxTestExec(t, conn, `UPDATE sessions SET state=?1 WHERE session_id='child'`, state)
		check("stale-"+state, IdleAutoSuspendNoticeStale)
	}
	mailboxTestExec(t, conn, `UPDATE sessions SET state='parked' WHERE session_id='child'`)
	mailboxTestExec(t, conn, `UPDATE subagent_sessions SET record_json=json_set(record_json,'$.parked_at','2020-01-01T00:00:00Z') WHERE child_session_id='child'`)
	check("reparked", IdleAutoSuspendNoticeStale)
	mailboxTestExec(t, conn, `UPDATE subagent_sessions SET record_json=json_set(record_json,'$.parked_at',?1) WHERE child_session_id='child'`, episode)
	mailboxTestExec(t, conn, `UPDATE sessions SET state='stopped', close_kind='suspend' WHERE session_id='parent'`)
	check("resume", IdleAutoSuspendNoticeParentSuspended)
	mailboxTestExec(t, conn, `UPDATE sessions SET state='running', close_kind=NULL WHERE session_id='parent'`)
	check("resume", IdleAutoSuspendNoticeEnqueued)
	var count int
	mailboxTestMust(t, conn.QueryRow(`SELECT count(*) FROM mailbox_outbox WHERE event_key IN ('notice','resume','stale-running','stale-stopped','reparked')`).Scan(&count))
	if count != 2 {
		t.Fatalf("notice count %d", count)
	}
}

func TestAutoSuspendPreservesUnansweredChildQuestionsUntilPermanentClose(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestAutoSuspendPreservesUnansweredChildQuestionsUntilPermanentClose", "MJ_TEST_AUTO_QUESTION") {
		return
	}
	parent := session("parent", "project")
	parent.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&parent))
	conn := mailboxTestOpenDefault(t)
	for _, id := range []string{"child1", "child2"} {
		child := session(id, "project")
		child.State = core.SessionStateParked
		child.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker/" + id)}
		relation := testSubagent(parent.ID, id)
		relation.Orchestrator = true
		mailboxTestMust(t, SaveSubagentSession(&child, &relation))
		episode := child.UpdatedAt
		mailboxTestMust(t, SaveParkedSubagentSession(&child, episode))
		mailboxTestExec(t, conn, `INSERT INTO environments(environment_id,owner_session_id,phase,placement_json) SELECT ?1,?2,'active',placement_json FROM environments WHERE owner_session_id='parent' LIMIT 1`, "env-"+id, id)
		mailboxTestExec(t, conn, `UPDATE environment_bindings SET environment_id=?1 WHERE session_id=?2`, "env-"+id, id)
		question := "subagent-question-" + id + "-1"
		message := "subagent-message-" + id
		mailboxTestEnqueueQuestion(t, conn, parent.ID, id, question)
		_, err := SaveIdleParkedSuspensionIntentWithCommit(&child, nil, nil, episode, func() error { return nil })
		mailboxTestMust(t, err)
		assertCount := func(want int) {
			t.Helper()
			var count int
			mailboxTestMust(t, conn.QueryRow(`SELECT count(*) FROM mailbox_outbox WHERE event_key IN (?1,?2)`, question, message).Scan(&count))
			if count != want {
				t.Fatalf("%s: got %d rows, want %d", id, count, want)
			}
		}
		assertCount(1)
		event := core.MailboxEvent{Key: message, Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "hello"}}
		_, err = EnqueueMailboxEventWith(conn, message, id, mailboxTestEventJSON(t, event), true, true)
		mailboxTestMust(t, err)
		child.State = core.SessionStateStopped
		mailboxTestMust(t, SaveSuspendedSessionWithCloseKind(&child, core.CloseKindSuspend))
		assertCount(2)
		if id == "child1" {
			request := core.ElicitationRequest{ID: "pending", Message: "Choose", Fields: []core.ElicitationField{}}
			mat := core.MaterializedSessionEmpty(id)
			mat.PendingElicitations = []core.ElicitationRequest{request}
			mailboxTestMust(t, SaveMaterializedSession(&mat))
			tx, err := conn.Begin()
			mailboxTestMust(t, err)
			mailboxTestMust(t, insertAPIEvent(tx, id, 122, core.ApiEventDataInputRequired{Request: nil}))
			mailboxTestMust(t, insertAPIEvent(tx, id, 123, core.ApiEventDataInputRequired{Request: &request}))
			mailboxTestMust(t, tx.Commit())
			var forwarded int
			mailboxTestMust(t, conn.QueryRow(`SELECT count(*) FROM mailbox_outbox WHERE event_key LIKE 'subagent-question-child1-%' AND event_key<>?1`, question).Scan(&forwarded))
			if forwarded != 1 {
				t.Fatalf("forwarded %d questions on auto-suspended child, want 1", forwarded)
			}
			mailboxTestExec(t, conn, `DELETE FROM mailbox_outbox WHERE event_key LIKE 'subagent-question-child1-%' AND event_key<>?1`, question)
			n, err := ReconcilePendingSubagentQuestions()
			mailboxTestMust(t, err)
			if n != 1 {
				t.Fatalf("reconciled %d questions", n)
			}
			mailboxTestExec(t, conn, `DELETE FROM mailbox_outbox WHERE event_key LIKE 'subagent-question-child1-%' AND event_key<>?1`, question)
		}
		_, err = PruneStaleSubagentQuestions()
		mailboxTestMust(t, err)
		assertCount(2)
		if id == "child1" {
			_, _, err = SaveSuspensionIntentWithOriginsWithCommitPromoted(&child, nil, nil, nil, false, nil, core.CloseKindClose, func() error { return nil })
		} else {
			_, err = RecordPermanentChildCloseIntentWithCommit(id, func() error { return nil })
		}
		mailboxTestMust(t, err)
		assertCount(0)
	}
}

// Hard-won: #2229: input a worker had accepted but not started was in no place
// the wait looked, so its session read as finished. The predicate must hold
// from the enqueue to the end of the turn, whichever place the input is in.
func TestATurnToComeIsSeenInEveryPlaceItsInputMoves(t *testing.T) {
	if !mailboxIsolatedChild(t, "TestATurnToComeIsSeenInEveryPlaceItsInputMoves", "MJ_TEST_TURN_TO_COME") {
		return
	}
	target := session("target", "project")
	target.State = core.SessionStateRunning
	mailboxTestMust(t, SaveSession(&target))
	check := func(stage string, want bool) {
		t.Helper()
		if got, err := SessionHasTurnToCome(target.ID); err != nil || got != want {
			t.Fatalf("%s: a turn to come = %v, %v, want %v", stage, got, err, want)
		}
	}
	ordinal, digest := uint64(0), core.RelayEventGenesisDigest
	project := func(mutation core.MaterializedSessionMutation) {
		t.Helper()
		ordinal++
		next := fmt.Sprintf("%064x", ordinal)
		_, err := ApplyProjectionEvent(target.ID, 0, ordinal, digest, next, &mutation)
		mailboxTestMust(t, err)
		digest = next
	}
	enqueue := func(key string, wake bool) {
		t.Helper()
		event := core.MailboxEvent{Key: key, Source: "mjolnir", Wake: wake, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: key}}
		_, err := EnqueueTurnMailboxEvent(key, target.ID, mailboxTestEventJSON(t, event), wake)
		mailboxTestMust(t, err)
	}
	accepted := func(key string) []core.MaterializedMailboxDeliveryEvent {
		return []core.MaterializedMailboxDeliveryEvent{core.MaterializedMailboxDeliveryEventAccepted{EventKey: key, Ordinal: ordinal + 1}}
	}
	check("nothing asked", false)
	enqueue("quiet", false)
	check("quiet mail", false)

	enqueue("question", true)
	check("in the outbox", true)
	begun, err := BeginMailboxAttempt("question", "deliver", "attempt")
	if err != nil || !begun {
		t.Fatalf("attempt = %v, %v", begun, err)
	}
	mailboxTestMust(t, MarkMailboxEventAcceptedForAttempt("question", "deliver", 1, "attempt"))
	check("accepted, not projected", true)
	project(core.MaterializedSessionMutation{MailboxDeliveries: accepted("question")})
	check("in the worker's mailbox", true)
	queue := []core.MaterializedQueuedPrompt{{CommandID: "wake", Content: []any{}, QueuedAtMs: 1}}
	project(core.MaterializedSessionMutation{QueuedPrompts: &queue, MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{
		core.MaterializedMailboxDeliveryEventClaimedByCommand{EventKeys: []string{"question"}, CarrierCommandID: "wake", Path: core.ProjectedMailboxPathWake, Ordinal: 2},
	}})
	check("in the worker's queue", true)
	queue = []core.MaterializedQueuedPrompt{}
	running := &core.MaterializedTurn{CommandID: "wake", StartedAtMs: 1}
	project(core.MaterializedSessionMutation{QueuedPrompts: &queue, ActiveTurn: &running})
	check("running", true)
	running = nil
	project(core.MaterializedSessionMutation{ActiveTurn: &running})
	check("ended", false)

	// A session adopted from its worker has a report's pin and no carrier.
	enqueue("subagent-finished-pinned", true)
	project(core.MaterializedSessionMutation{MailboxDeliveries: accepted("subagent-finished-pinned"),
		FinishedKeyPins: []core.FinishedKeyPin{{EventKey: "subagent-finished-pinned", PinID: "pin"}}})
	check("a report already handed over", false)
}
