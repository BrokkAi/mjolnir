// Port of the tests in mj-store/src/database/mailbox.rs.

package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
		// The relay has accepted ordinal 42. Its daemon acknowledgement and
		// the non-retry cleanup transaction can reach the writer in either
		// order.
		if !archiveFirst {
			if err := markMailboxEventAcceptedWith(connection, event.Key, "worker-receipt", 42); err != nil {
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
			if _, failed := mailboxTestState(t, connection, record.ID, event.Key).(MailboxDeliveryStateFailed); !failed {
				t.Fatal("cleanup first must fail the pending message")
			}
			if err := markMailboxEventAcceptedWith(connection, event.Key, "worker-receipt", 42); err != nil {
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
		if err := markMailboxEventAcceptedWith(connection, event.Key, "later-receipt", 99); err != nil {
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
		if err := markMailboxEventAcceptedWith(connection, key, "receipt", 42); err != nil {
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
	if err := markMailboxEventAcceptedWith(connection, "after-seed", "new-receipt", 43); err != nil {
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
	if got := remaining("subagent-question-stopped-child-%"); got != 1 {
		t.Fatalf("stopped child questions = %d", got)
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
	_, err = applyProjectionPageTo(path, "cleared", func(page *ProjectionPage) (struct{}, error) {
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
	mailboxTestEnqueue(t, connection, "cleared", "during")
	mailboxTestEnqueue(t, connection, "cleared", "accepted-before-clear")
	if err := markMailboxEventAcceptedWith(connection, "accepted-before-clear", "delivery", 1); err != nil {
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
	if err := markMailboxEventAcceptedWith(connection, "before", "late-ack", 99); err != nil {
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
