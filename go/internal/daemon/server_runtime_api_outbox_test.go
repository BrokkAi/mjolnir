package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestOutboxMarksUnreadableEventFailedOnceAndStopsSelectingIt(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	const key = "subagent-message-unreadable"
	const raw = `{"key":`
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`INSERT INTO mailbox_outbox(event_key, target_session_id, event_json, wake, unpark, created_at) VALUES (?1, 'child-1', ?2, 1, 1, 'now')`, key, raw); err != nil {
		t.Fatal(err)
	}
	deliverable, err := store.DeliverableMailboxEvents(10)
	if err != nil || len(deliverable) != 1 || deliverable[0].EventKey != key {
		t.Fatalf("deliverable before delivery = %#v, %v", deliverable, err)
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	for range 2 {
		if err := processPending(t.Context(), exports, sessionruntime.SessionManagerControl{}, context.Background(),
			map[string]core.RecipientDelivery{}, nil, false, nil); err != nil {
			t.Fatalf("process pending: %v", err)
		}
	}
	if got := strings.Count(logs.String(), "mailbox outbox row contains an invalid event"); got != 1 {
		t.Fatalf("invalid-event ERROR logged %d times, want 1:\n%s", got, logs.String())
	}
	deliverable, err = store.DeliverableMailboxEvents(10)
	if err != nil || len(deliverable) != 0 {
		t.Fatalf("deliverable after delivery = %#v, %v", deliverable, err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after delivery = %#v, %v", pending, err)
	}
	state, err := store.MailboxDeliveryStateOf("child-1", key)
	failed, isFailed := state.(store.MailboxDeliveryStateFailed)
	if err != nil || !isFailed || !strings.Contains(failed.Value, "unreadable") {
		t.Fatalf("state = %#v, %v", state, err)
	}
	var storedJSON string
	var acceptedAt, failure *string
	if err := conn.QueryRow(`SELECT event_json, accepted_at, failure FROM mailbox_outbox WHERE event_key=?1`, key).
		Scan(&storedJSON, &acceptedAt, &failure); err != nil {
		t.Fatal(err)
	}
	if storedJSON != raw || acceptedAt == nil || failure == nil || *failure != failed.Value {
		t.Fatalf("row = json %q, accepted_at %v, failure %v; want raw %q and failure %q",
			storedJSON, acceptedAt, failure, raw, failed.Value)
	}
}

func TestOutboxFailsQueuedParentMessageForProtocol33AndReportsIt(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	event := core.MailboxEvent{Key: "subagent-message-queued-before-worker-version", Source: "parent", Wake: true, CreatedAtMs: 123, Body: core.MailboxEventBodyParentMessage{Text: "trusted parent message"}}
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(event.Key, "child-1", string(data), true, true); err != nil {
		t.Fatal(err)
	}
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	remote.Targets.SendReplace([]sessiontypes.RelaySessionTarget{{SessionID: "child-1", Spec: core.NewCommandSpec("true", nil)}})
	view := continuationTestView("child-1", false)
	protocol := core.RelayLegacyMailboxProtocol
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	if err := remote.Publisher.Publish(t.Context(), "child-1", view); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Control.Client().WaitForSession(t.Context(), "child-1", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	exports := newParkingTestExports(core.SessionStateRunning, nil, false)
	pending, err := store.PendingMailboxEvents(10)
	if err != nil {
		t.Fatal(err)
	}
	rows := []core.DeliveryRow{{Key: event.Key}}
	machine := core.DeliveryRecover("child-1", rows)
	core.DeliveryStep(&machine, core.DeliveryEventRefresh{Rows: rows})
	core.DeliveryStep(&machine, core.DeliveryEventPace{Sweep: true})
	deliverSessionEventsWithMachine(t.Context(), exports, remote.Control, context.Background(), "child-1", pending, &machine)
	reason := "This queued parent message reached an older mj worker that cannot receive structured mailbox events; it was not delivered."
	pending, err = store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	if _, ok, _ := remote.Requests.Requests.TryRecv(); ok {
		t.Fatal("legacy submit occurred")
	}
	messages, err := store.SubagentMailboxMessages("parent-1")
	if err != nil || len(messages) != 1 || messages[0].Accepted || messages[0].Failure == nil || *messages[0].Failure != reason {
		t.Fatalf("messages = %#v, %v", messages, err)
	}
	parent := continuationTestView("parent-1", false)
	backend := NewApiBackend(client.NewSessionControl(parkingViewControl{id: "parent-1", view: parent}), func(string) (core.SessionState, bool) { return core.SessionStateRunning, true }, exports)
	answer := backend.executeSubagentToolPrepared(t.Context(), "parent-1", core.SubagentToolRequest{RequestID: "list-after-message-failure", CreatedAtMs: core.EpochMillis(), Action: core.SubagentToolActionListAgents{}}, nil, nil, core.PeerEvidenceFromMailbox(false), nil)
	if answer.IsError {
		t.Fatal(answer.Message)
	}
	var response map[string]any
	if err := json.Unmarshal([]byte(answer.Message), &response); err != nil {
		t.Fatal(err)
	}
	agents, ok := response["agents"].([]any)
	if !ok || len(agents) == 0 {
		t.Fatalf("response = %v", response)
	}
	child := agents[0].(map[string]any)
	deliveries, ok := child["message_deliveries"].([]any)
	if child["state"] != "running" || !ok || len(deliveries) == 0 {
		t.Fatalf("child = %v", child)
	}
	want := map[string]any{"request_id": "queued-before-worker-version", "event_key": event.Key, "created_at_ms": float64(123), "status": "failed", "via": "mailbox", "error": reason}
	if !reflect.DeepEqual(deliveries[0], want) || !reflect.DeepEqual(child["input_deliveries"], deliveries) {
		t.Fatalf("child = %v", child)
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: 193f015e: pending parent messages for stopped children accumulated forever in the outbox.
func TestOutboxPrunesPendingMessagesForStoppedChildrenOnly(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	parent := apiParentRecord("parent-1", "parent")
	parent.State = core.SessionStateStopped
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	enqueue := func(key, target, source string, unpark bool) {
		t.Helper()
		event := core.MailboxEvent{Key: key, Source: source, Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: fmt.Sprintf("event %s", key)}}
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(key, target, string(encoded), true, unpark); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("subagent-message-delivered", "child-1", "parent", true)
	recordMailboxReceipt(t, "subagent-message-delivered", "mailbox-delivered", 1)
	child := apiParentRecord("child-1", "helper")
	child.State = core.SessionStateStopped
	if err := store.SaveSession(&child); err != nil {
		t.Fatal(err)
	}
	enqueue("subagent-message-pending", "child-1", "parent", true)
	enqueue("api:parent-1:keep-for-resume", "parent-1", "api", false)
	count, err := store.PrunePendingMessagesForStoppedChildren()
	if err != nil || count != 1 {
		t.Fatalf("pruned = %d, %v", count, err)
	}
	pending, err := store.PendingMailboxEvents(10)
	if err != nil || len(pending) != 1 || pending[0].EventKey != "api:parent-1:keep-for-resume" {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	history, err := store.SubagentMailboxMessages("parent-1")
	if err != nil || len(history) != 1 || history[0].EventKey != "subagent-message-delivered" || !history[0].Accepted {
		t.Fatalf("history = %#v, %v", history, err)
	}
}

func TestMailboxDeliveryKeepsPeerAttemptsPendingForRecoverableError(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	enqueue := func(id string) {
		t.Helper()
		event := core.MailboxEvent{Key: "subagent-message-" + id, Source: "parent", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyParentMessage{Text: "recover"}}
		encoded, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueuePeerMailboxEvent(event.Key, "child-1", string(encoded), true, true, id); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("before-error")
	child, err := store.LoadSessionRecord("child-1")
	if err != nil || child == nil {
		t.Fatalf("child = %#v, %v", child, err)
	}
	child.State = core.SessionStateError
	if err := store.SaveLifecycleSession(child); err != nil {
		t.Fatal(err)
	}
	enqueue("after-error")
	exports := newParkingTestExports(core.SessionStateError, nil, true)
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.PendingMailboxEvents(10)
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %#v, %v", events, err)
	}
	for _, row := range events {
		rows := []core.DeliveryRow{{Key: row.EventKey}}
		machine := core.DeliveryRecover("child-1", rows)
		core.DeliveryStep(&machine, core.DeliveryEventRefresh{Rows: rows})
		core.DeliveryStep(&machine, core.DeliveryEventPace{Sweep: true})
		deliverSessionEventsWithMachine(t.Context(), exports, remote.Control, context.Background(), "child-1", []store.MailboxOutboxEntry{row}, &machine)
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, id := range []string{"before-error", "after-error"} {
		key := "subagent-message-" + id
		state, uncertainty, err := store.MailboxDeliveryStateAndUncertainty("child-1", key)
		if err != nil || uncertainty != nil {
			t.Fatalf("state = %#v, uncertainty %v, %v", state, uncertainty, err)
		}
		if _, ok := state.(store.MailboxDeliveryStatePending); !ok {
			t.Fatalf("state = %#v", state)
		}
		var attempt bool
		if err := conn.QueryRow(`SELECT EXISTS(SELECT 1 FROM mailbox_delivery_attempts WHERE event_key=?1)`, key).Scan(&attempt); err != nil {
			t.Fatal(err)
		}
		if !attempt {
			t.Fatalf("peer attempt %s lost", key)
		}
	}
	if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type unparkingStoreExports struct {
	*parkingTestExports
	sessionID string
}

func (e *unparkingStoreExports) RetryUnparkSession(ctx context.Context, id string) error {
	return e.UnparkSession(ctx, id)
}

func (e *unparkingStoreExports) UnparkSession(ctx context.Context, id string) error {
	if err := e.parkingTestExports.UnparkSession(ctx, id); err != nil {
		return err
	}
	record, err := store.LoadSessionRecord(e.sessionID)
	if err != nil {
		return err
	}
	if record == nil {
		return fmt.Errorf("session %s not found", e.sessionID)
	}
	record.State = core.SessionStateRunning
	return store.SaveLifecycleSession(record)
}

// Hard-won: #1993: a second waiting event hid the first event's wait time.
func TestMailboxWaitingNoticesSurviveSweepsWithAnotherWaitingEvent(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	notices := waitingNotices().Lock()
	clear(*notices)
	waitingNotices().Unlock()
	t.Cleanup(func() {
		notices := waitingNotices().Lock()
		clear(*notices)
		waitingNotices().Unlock()
	})
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	manager := newTestRemoteManager(t, "child-1")
	channels := &sessionruntime.RemoteSessionManagerChannels{Control: manager.control, Publisher: manager.publisher}
	publishConnected := func(protocol uint32) {
		view := continuationTestView("child-1", false)
		view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
		publishAndAwaitView(t, channels, "child-1", view, func(actual client.ManagedSessionView) bool {
			return actual.Connected && actual.Snapshot != nil &&
				actual.Snapshot.Operational.Get().RelayProtocolVersion != nil &&
				*actual.Snapshot.Operational.Get().RelayProtocolVersion == protocol
		})
	}
	exports := &unparkingStoreExports{parkingTestExports: newParkingTestExports(core.SessionStateRunning, nil, true), sessionID: "child-1"}
	setChildState := func(state core.SessionState) {
		t.Helper()
		record, err := store.LoadSessionRecord("child-1")
		if err != nil || record == nil {
			t.Fatalf("load child: %v", err)
		}
		record.State = state
		if err := store.SaveLifecycleSession(record); err != nil {
			t.Fatal(err)
		}
		exports.setChildState(state)
	}
	enqueue := func(key string, createdAtMs uint64, unpark bool) {
		t.Helper()
		event := core.MailboxEvent{Key: key, Source: "sender", Wake: true, CreatedAtMs: createdAtMs, Body: core.MailboxEventBodyPlainText{Text: key}}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(key, "child-1", string(encoded), true, unpark); err != nil {
			t.Fatal(err)
		}
	}
	acceptNext := func(key string, ordinal uint64) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		request, ok := manager.requests.Recv(ctx)
		if !ok {
			t.Fatal("mailbox submission did not arrive")
		}
		submit, ok := request.(sessionruntime.RemoteSessionRequestSubmit)
		if !ok {
			t.Fatalf("request = %T", request)
		}
		command, ok := submit.Command.(core.RelayCommandDeliverMailboxEvent)
		if !ok || command.Event.Key != key {
			t.Fatalf("submission = %#v, want %s", submit.Command, key)
		}
		submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: ordinal})
	}
	sweep := func(retries map[string]core.RecipientDelivery, keys ...string) {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			done <- processPending(t.Context(), exports, manager.control, context.Background(), retries, nil, true, nil)
		}()
		for index, key := range keys {
			acceptNext(key, uint64(7+index))
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mailbox sweep timed out")
		}
	}
	waitingCount := func(key string) int {
		count := 0
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "event_key="+key) && strings.Contains(line, "mailbox event is waiting for delivery") {
				count++
			}
		}
		return count
	}
	stoppedLines := func(key string) []string {
		var lines []string
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "event_key="+key) && strings.Contains(line, "mailbox event stopped waiting") {
				lines = append(lines, line)
			}
		}
		return lines
	}

	// Event A is deliverable but its older worker protocol holds it waiting.
	publishConnected(core.RelayLegacyMailboxProtocol - 1)
	enqueue("event-a", 1000, false)
	retries := map[string]core.RecipientDelivery{}
	if err := processPending(t.Context(), exports, manager.control, context.Background(), retries, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	if got := waitingCount("event-a"); got != 1 {
		t.Fatalf("waiting lines for A = %d, want 1:\n%s", got, logs.String())
	}

	// A held row keeps its session pending even though a sweep returns no
	// deliverable event for that session.
	setChildState(core.SessionStateParked)
	if err := processPending(t.Context(), exports, manager.control, context.Background(), retries, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	if got := waitingCount("event-a"); got != 1 {
		t.Fatalf("waiting lines for A after held sweep = %d, want 1:\n%s", got, logs.String())
	}

	// Unparking B makes it deliverable while A stays held; B also waits.
	enqueue("event-b", 2000, true)
	sweep(retries)
	if got := waitingCount("event-a"); got != 1 {
		t.Fatalf("waiting lines for A after B waited = %d, want 1:\n%s", got, logs.String())
	}
	if got := waitingCount("event-b"); got != 1 {
		t.Fatalf("waiting lines for B = %d, want 1:\n%s", got, logs.String())
	}
	if lines := stoppedLines("event-a"); len(lines) != 0 {
		t.Fatalf("A stopped waiting before settling: %v", lines)
	}

	// Both events settle independently and each logs its own wait time.
	publishConnected(core.RelayProtocolVersion)
	sweep(retries, "event-a", "event-b")
	if got := waitingCount("event-a"); got != 1 {
		t.Fatalf("waiting lines for A after settle = %d, want 1:\n%s", got, logs.String())
	}
	if got := waitingCount("event-b"); got != 1 {
		t.Fatalf("waiting lines for B after settle = %d, want 1:\n%s", got, logs.String())
	}
	for _, key := range []string{"event-a", "event-b"} {
		lines := stoppedLines(key)
		if len(lines) != 1 {
			t.Fatalf("stopped waiting lines for %s = %v, want 1:\n%s", key, lines, logs.String())
		}
		if !strings.Contains(lines[0], "outcome=accepted") || strings.Contains(lines[0], "waited_ms=0") {
			t.Fatalf("stopped waiting line for %s = %s", key, lines[0])
		}
	}
}
