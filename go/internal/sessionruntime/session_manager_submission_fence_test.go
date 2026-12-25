// Port of the actor submission fence tests of
// mj-session-runtime/src/session_manager/tests.rs
// (actor_submission_fence_marker_survives_submit_reply,
// install_prompt_context_is_fenced_without_dropping_connection,
// mailbox_fenced_receipt_waits_for_reconnect_clear,
// mailbox_submission_check_failure_waits_for_reconnect_clear,
// mailbox_fenced_terminal_outcomes_remain_visible,
// actor_submission_check_failure_keeps_connection,
// actor_retry_fenced_after_reconnect_keeps_connection,
// actor_preconnect_fence_does_not_start_worker and the two
// reconnect_skips_notification_pruning tests).

//go:build unix

package sessionruntime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestActorSubmissionFenceMarkerSurvivesSubmitReply(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		var err error = fmt.Errorf("%w: %w", SubmissionFenced{}, errors.New("fenced"))
		if !uncertain {
			err = fmt.Errorf("%w: %w", NotSent{}, err)
		}
		reply, response := async.NewOneshot[SubmitReply]()
		failure := SubmitFailureOf(err)
		reply.Send(SubmitReply{Failure: &failure})
		_, received := PendingRelaySubmit{Response: response}.Wait(context.Background())
		if received == nil || !IsSubmissionFenced(received) {
			t.Fatalf("the fence marker was lost: %v", received)
		}
		var unconfirmed client.DeliveryUnconfirmed
		if errors.As(received, &unconfirmed) != uncertain {
			t.Fatalf("uncertain = %v, error = %v", uncertain, received)
		}
	}
}

// smMailboxEvent enqueues a plain-text mailbox event for the leased session.
func smMailboxEvent(t *testing.T, key, text string) core.MailboxEvent {
	t.Helper()
	event := core.MailboxEvent{Key: key, Source: "test", Wake: false, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: text}}
	encoded, err := core.SerdeJSON(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueMailboxEvent(key, core.LeasedRelaySession, string(encoded), false, false); err != nil {
		t.Fatal(err)
	}
	return event
}

// smSubmissionActor drives the real submission path without an eager actor
// reconnect: it answers each submission through DeliverSubmit over connection.
type smSubmissionActor struct {
	handle *ManagedSessionHandle
	stop   context.CancelFunc
	done   chan struct{}
}

func smStartSubmissionActor(t *testing.T, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, gate *core.RecoveryGate) *smSubmissionActor {
	t.Helper()
	commandsTx, commandsRx := async.NewMpsc[ActorCommand](8)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	view := viewTx.Reader()
	updates, _ := CoalescedUpdateChannel()
	updates.SessionGate = gate
	handle := &ManagedSessionHandle{
		SessionID: core.LeasedRelaySession,
		Commands:  commandsTx,
		Releases:  async.NewUnbounded[ReturnedConnection](),
		View:      view,
	}
	ctx, stop := context.WithCancel(context.Background())
	actor := &smSubmissionActor{handle: handle, stop: stop, done: make(chan struct{})}
	go func() {
		defer close(actor.done)
		for {
			command, ok := commandsRx.Recv(ctx)
			if !ok {
				break
			}
			submit, isSubmit := command.(ActorCommandSubmit)
			if !isSubmit {
				continue
			}
			snapshot, _ := DeliverSubmit(ctx, target, connection, DeferredSubmit{
				QueuedAt:  submit.QueuedAt,
				CommandID: submit.CommandID,
				Command:   submit.Command,
				Reply:     submit.Reply,
			}, updates, smActorSync(gate, target, connection))
			if snapshot != nil {
				PublishView(target.SessionID, client.ManagedSessionView{Snapshot: snapshot, Connected: true}, viewTx, updates)
			}
		}
		if *connection != nil {
			if err := (*connection).Detach(context.Background()); err != nil {
				t.Errorf("detach: %v", err)
			}
		}
	}()
	t.Cleanup(func() { actor.finish(t) })
	return actor
}

func (a *smSubmissionActor) finish(t *testing.T) {
	t.Helper()
	a.stop()
	select {
	case <-a.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the submission actor did not stop")
	}
}

func smSetCloseKind(t *testing.T, value any) {
	t.Helper()
	database, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if _, err := database.Exec("UPDATE sessions SET close_kind=?1 WHERE session_id=?2", value, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
}

func TestInstallPromptContextIsFencedWithoutDroppingConnection(t *testing.T) {
	const child = "MJ_TEST_INSTALL_PROMPT_CONTEXT_FENCE"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestInstallPromptContextIsFencedWithoutDroppingConnection")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	target := LeasedRelayTarget(root)
	commandsTx, commandsRx := async.NewMpsc[ActorCommand](8)
	releases := async.NewUnbounded[ReturnedConnection]()
	_, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	view := viewTx.Reader()
	updates, _ := CoalescedUpdateChannel()
	gate := core.NewRecoveryGate()
	updates.SessionGate = gate
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	ctx, stopActor := context.WithCancel(context.Background())
	actorDone := make(chan struct{})
	t.Cleanup(func() {
		stopActor()
		<-actorDone
	})
	go func() {
		defer close(actorDone)
		RunSessionActor(ctx, target, commandsRx, releases, retirementRx, viewTx, updates, recoveryRx)
	}()
	handle := &ManagedSessionHandle{SessionID: core.LeasedRelaySession, Commands: commandsTx, Releases: releases, View: view}
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	generation := view.Borrow().ConnectionGeneration
	submits := func() int {
		log, err := os.ReadFile(filepath.Join(root, core.RelayRequestLog))
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, line := range strings.Split(string(log), "\n") {
			if line == "submit" {
				count++
			}
		}
		return count
	}
	before := submits()
	hold := gate.AcquireCloseKind(core.LeasedRelaySession, core.CloseKindClose)
	err := handle.InstallPromptContext(ctx, "must not send")
	if err == nil || !strings.Contains(err.Error(), "submission fenced") {
		t.Fatalf("error = %v", err)
	}
	if got := submits(); got != before {
		t.Fatalf("submits = %d, want %d", got, before)
	}
	if !view.Borrow().Connected {
		t.Fatal("the fence dropped the connection")
	}
	hold.Release()
	if err := handle.SyncNow(ctx); err != nil {
		t.Fatal(err)
	}
	if got := view.Borrow().ConnectionGeneration; got != generation {
		t.Fatalf("connection generation = %d, want %d", got, generation)
	}
	stopActor()
	select {
	case <-actorDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the actor did not stop")
	}
}

// smAcceptedBeforeDisconnectedClear connects, delivers one mailbox event and
// records its receipt, detaches, and has the worker complete /clear while the
// controller is disconnected, without importing the relay journal into
// SQLite. It returns the connection state the submission path starts from.
func smAcceptedBeforeDisconnectedClear(t *testing.T, root string, gate *core.RecoveryGate) (target sessiontypes.RelaySessionTarget, event core.MailboxEvent, ordinal uint64) {
	t.Helper()
	ctx := context.Background()
	target = LeasedRelayTarget(root)
	target.Spec.Env[core.RelaySessionConfigured] = "1"
	target.Spec.Env[core.ClearMailboxControl] = "1"
	event = smMailboxEvent(t, "accepted-before-disconnected-clear", "old message")
	connection, err := ConnectStandaloneSession(ctx, &target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	commandID := store.MailboxCommandID(event.Key)
	if started, err := store.BeginMailboxAttempt(event.Key, commandID, "test-attempt"); err != nil || !started {
		t.Fatalf("begin mailbox attempt: %v %v", started, err)
	}
	ordinal, err = SubmitActorCommand(ctx, gate, &target, &connection, commandID,
		core.RelayCommandDeliverMailboxEvent{Event: event}, smActorSync(gate, &target, &connection))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkMailboxEventAcceptedForAttempt(event.Key, commandID, ordinal, "test-attempt"); err != nil {
		t.Fatal(err)
	}
	smRequireAccepted(t, event.Key, ordinal)
	if err := connection.Detach(ctx); err != nil {
		t.Fatal(err)
	}
	func() {
		lock, err := os.OpenFile(filepath.Join(root, "journal-owner.lock"), os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		worker.SeedContextClear(root, "original", "replacement")
	}()
	smRequireAccepted(t, event.Key, ordinal)
	return target, event, ordinal
}

func smRequireAccepted(t *testing.T, key string, ordinal uint64) {
	t.Helper()
	snapshot, err := store.ActorSubmissionCheck(core.LeasedRelaySession, &key)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, ok := snapshot.Mailbox.(store.MailboxSubmissionStateAccepted); !ok || accepted.Value != ordinal {
		t.Fatalf("mailbox state = %#v, want Accepted(%d)", snapshot.Mailbox, ordinal)
	}
}

func smRequireDeliveryAccepted(t *testing.T, key string, ordinal uint64) {
	t.Helper()
	state, err := store.MailboxDeliveryStateOf(core.LeasedRelaySession, key)
	if err != nil {
		t.Fatal(err)
	}
	if accepted, ok := state.(store.MailboxDeliveryStateAccepted); !ok || accepted.Value != ordinal {
		t.Fatalf("delivery state = %#v, want Accepted(%d)", state, ordinal)
	}
}

func TestMailboxFencedReceiptWaitsForReconnectClear(t *testing.T) {
	const child = "MJ_TEST_RECONNECT_ACCEPTED_MAILBOX_CLEAR"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestMailboxFencedReceiptWaitsForReconnectClear")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	gate := store.WorkerTestGate()
	target, event, ordinal := smAcceptedBeforeDisconnectedClear(t, root, gate)
	hold := gate.AcquireCloseKind(core.LeasedRelaySession, core.CloseKindClose)
	var connection *StandaloneSession
	actor := smStartSubmissionActor(t, &target, &connection, gate)
	ctx := context.Background()
	// The first delivery must see the stale receipt while the close hold is
	// active.
	delivery, err := actor.handle.DeliverMailboxEvent(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	if _, pending := delivery.(store.MailboxEventDeliveryPending); !pending {
		t.Fatalf("delivery = %#v, want Pending", delivery)
	}
	smRequireDeliveryAccepted(t, event.Key, ordinal)
	hold.Release()
	delivery, err = actor.handle.DeliverMailboxEvent(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	if _, discarded := delivery.(store.MailboxEventDeliveryDiscarded); !discarded {
		t.Fatalf("delivery = %#v, want Discarded", delivery)
	}
	actor.finish(t)
}

func TestMailboxSubmissionCheckFailureWaitsForReconnectClear(t *testing.T) {
	const child = "MJ_TEST_SUBMISSION_CHECK_ACCEPTED_MAILBOX_CLEAR"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestMailboxSubmissionCheckFailureWaitsForReconnectClear")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	gate := store.WorkerTestGate()
	target, event, ordinal := smAcceptedBeforeDisconnectedClear(t, root, gate)
	smSetCloseKind(t, "invalid")
	var connection *StandaloneSession
	actor := smStartSubmissionActor(t, &target, &connection, gate)
	ctx := context.Background()
	// The first delivery must see the stale receipt when the pre-connect
	// check fails.
	delivery, err := actor.handle.DeliverMailboxEvent(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	pending, ok := delivery.(store.MailboxEventDeliveryPending)
	if !ok {
		t.Fatalf("a failed pre-connect check must defer the stale receipt: %#v", delivery)
	}
	if !strings.Contains(pending.Value, "actor submission check failed") {
		t.Fatalf("reason = %q", pending.Value)
	}
	if strings.Contains(pending.Value, "submission fenced") {
		t.Fatalf("reason = %q", pending.Value)
	}
	smSetCloseKind(t, nil)
	smRequireDeliveryAccepted(t, event.Key, ordinal)
	delivery, err = actor.handle.DeliverMailboxEvent(ctx, event)
	if err != nil {
		t.Fatal(err)
	}
	if _, discarded := delivery.(store.MailboxEventDeliveryDiscarded); !discarded {
		t.Fatalf("delivery = %#v, want Discarded", delivery)
	}
	actor.finish(t)
}

func TestMailboxFencedTerminalOutcomesRemainVisible(t *testing.T) {
	const child = "MJ_TEST_FENCED_MAILBOX_TERMINAL"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestMailboxFencedTerminalOutcomesRemainVisible")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	target := LeasedRelayTarget(root)
	gate := store.WorkerTestGate()
	hold := gate.AcquireCloseKind(core.LeasedRelaySession, core.CloseKindClose)
	var connection *StandaloneSession
	actor := smStartSubmissionActor(t, &target, &connection, gate)
	for _, tc := range []struct {
		key, reason string
		expected    store.MailboxEventDelivery
	}{
		{"discarded-event", store.MailboxClearedReason, store.MailboxEventDeliveryDiscarded{}},
		{"failed-event", "unsupported by worker", store.MailboxEventDeliveryFailed{Value: "unsupported by worker"}},
	} {
		event := smMailboxEvent(t, tc.key, tc.key)
		if err := store.MarkMailboxEventFailed(tc.key, tc.reason); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		outcome, err := actor.handle.DeliverMailboxEvent(ctx, event)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		requireEqual(t, tc.expected, outcome, tc.key)
	}
	hold.Release()
	actor.finish(t)
	if connection != nil {
		t.Fatal("the fenced submissions opened a connection")
	}
}

func TestActorSubmissionCheckFailureKeepsConnection(t *testing.T) {
	const child = "MJ_TEST_ACTOR_SUBMISSION_CHECK_FAILURE"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestActorSubmissionCheckFailureKeepsConnection")
		return
	}
	for _, notSent := range []bool{false, true} {
		var err error = fmt.Errorf("%w: %w", SubmissionCheckFailed{}, errors.New("lookup failed"))
		if notSent {
			err = fmt.Errorf("%w: %w", NotSent{}, err)
		}
		if submissionDropsConnection(err) {
			t.Fatalf("a failed check drops the connection: %v", err)
		}
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	opened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	relay := &lockedRelay{relay: opened}
	target := LeasedRelayTarget(root)
	relayClient, peer := relayAckRacePeer(t, relay, nil)
	connection, err := connectStandaloneInner(ctx, &target, relayClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	latest := func() uint64 {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		return relay.relay.LatestOrdinal()
	}
	before := latest()
	event := core.MailboxEvent{Key: "missing-event", Source: "test", Wake: false, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: "not sent"}}
	updates, _ := CoalescedUpdateChannel()
	reply, response := async.NewOneshot[SubmitReply]()
	if snapshot, err := DeliverSubmit(ctx, &target, &connection, DeferredSubmit{
		QueuedAt:  time.Now(),
		CommandID: "missing-event",
		Command:   core.RelayCommandDeliverMailboxEvent{Event: event},
		Reply:     reply,
	}, updates, smActorSync(updates.SessionGate, &target, &connection)); snapshot != nil || err != nil {
		t.Fatalf("a submission that never reached the worker caught up: %v, %v", snapshot, err)
	}
	answer, err := response.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if answer.Failure == nil {
		t.Fatal("a missing outbox row was accepted")
	}
	failure := answer.Failure
	if failure.Failure.Unconfirmed || failure.submissionFenced {
		t.Fatalf("failure = %+v", failure)
	}
	if !strings.Contains(failure.Failure.Message, "the command was not sent to the worker") {
		t.Fatalf("message = %q", failure.Failure.Message)
	}
	if !strings.Contains(failure.Failure.Message, "actor submission check failed") {
		t.Fatalf("message = %q", failure.Failure.Message)
	}
	if connection == nil {
		t.Fatal("the failed check dropped the connection")
	}
	if got := latest(); got != before {
		t.Fatalf("latest ordinal %d, want %d", got, before)
	}
	connection.Close()
	<-peer
}

func TestActorRetryFencedAfterReconnectKeepsConnection(t *testing.T) {
	const child = "MJ_TEST_RETRY_RECONNECT_FENCE"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestActorRetryFencedAfterReconnectKeepsConnection")
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	opened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	relay := &lockedRelay{relay: opened}
	// Every worker this target starts holds as it starts until the test
	// releases it.
	startHold := filepath.Join(root, "start-hold")
	if err := os.WriteFile(startHold, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(root)
	target.Spec.Env[core.StandInRelayStartHold] = startHold
	ready := startHold + ".reached"
	release := startHold + ".release"
	relayClient, peer := relayAckRacePeer(t, relay, nil)
	connection, err := connectStandaloneInner(ctx, &target, relayClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	// The peer goes away: the next submission fails and reconnects.
	relayClient.Close()
	<-peer
	// The peer's relay is dropped, so the worker the reconnect starts can open
	// the journal.
	relay.mu.Lock()
	opened.Shutdown()
	relay.mu.Unlock()
	gate := core.NewRecoveryGate()
	command := smPrompt("retry")
	type submitted struct{ err error }
	result := make(chan submitted, 1)
	go func() {
		_, err := SubmitActorCommand(ctx, gate, &target, &connection, "retry", command, smActorSync(gate, &target, &connection))
		result <- submitted{err}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the reconnect never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	hold := gate.AcquireCloseKind(core.LeasedRelaySession, core.CloseKindClose)
	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	err = (<-result).err
	var notSent NotSent
	if err == nil || !IsSubmissionFenced(err) || errors.As(err, &notSent) {
		t.Fatalf("error = %v", err)
	}
	if submissionDropsConnection(err) {
		t.Fatal("a fenced retry drops the connection")
	}
	if connection == nil {
		t.Fatal("the fenced retry dropped the connection")
	}
	hold.Release()
	if err := connection.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestActorPreconnectFenceDoesNotStartWorker(t *testing.T) {
	const child = "MJ_TEST_PRECONNECT_FENCE"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestActorPreconnectFenceDoesNotStartWorker")
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	target := LeasedRelayTarget(root)
	target.Spec = core.NewCommandSpec("sh", []string{"-c", `touch "$MJ_TEST_DIAL_MARKER"`})
	dialed := filepath.Join(root, "dialed")
	target.Spec.Env["MJ_TEST_DIAL_MARKER"] = dialed
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("session record: %v, %v", record, err)
	}
	record.State = core.SessionStateClosing
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	var connection *StandaloneSession
	command := smPrompt("not sent")
	requireNotSent := func(commandID string) {
		t.Helper()
		_, err := SubmitActorCommand(ctx, gate, &target, &connection, commandID, command, smActorSync(gate, &target, &connection))
		var notSent NotSent
		if !errors.As(err, &notSent) {
			t.Fatalf("error = %v", err)
		}
		if _, statErr := os.Stat(dialed); statErr == nil {
			t.Fatal("the worker was dialed")
		}
		if connection != nil {
			t.Fatal("a connection was opened")
		}
	}
	requireNotSent("closing")
	record.State = core.SessionStateRunning
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	hold := gate.AcquireCloseKind(core.LeasedRelaySession, core.CloseKindClose)
	requireNotSent("held")
	hold.Release()
}

// smSessionAcceptedPrompt connects, submits one prompt and detaches, and
// returns its ordinal.
func smSessionAcceptedPrompt(t *testing.T, target *sessiontypes.RelaySessionTarget, commandID string) uint64 {
	t.Helper()
	ctx := context.Background()
	first, err := ConnectStandaloneSession(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.Close() })
	ordinal, err := first.SubmitAccepted(ctx, commandID, smPrompt("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Detach(ctx); err != nil {
		t.Fatal(err)
	}
	return ordinal
}

func TestReconnectSkipsNotificationPruningWhenDurablyClosing(t *testing.T) {
	const child = "MJ_TEST_CLOSING_RECONNECT_NOTIFICATION"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestReconnectSkipsNotificationPruningWhenDurablyClosing")
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	target := LeasedRelayTarget(root)
	ordinal := smSessionAcceptedPrompt(t, &target, "notification-fence-setup")
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("session record: %v, %v", record, err)
	}
	record.State = core.SessionStateClosing
	record.ViewedThroughEventOrdinal = ordinal
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if state.CloseKinds.ContainsKey(core.LeasedRelaySession) {
		t.Fatal("the session has a durable close kind")
	}
	gate := core.NewRecoveryGate()
	var connection *StandaloneSession
	t.Cleanup(func() {
		if connection != nil {
			connection.Close()
		}
	})
	if _, err := SyncActorConnection(ctx, gate, &target, &connection); err != nil {
		t.Fatal(err)
	}
	operational := connection.OperationalState()
	if !operational.SupportsNotificationStack() {
		t.Fatal("the worker has no notification stack")
	}
	if operational.LatestOrdinal < ordinal {
		t.Fatalf("latest ordinal %d, want at least %d", operational.LatestOrdinal, ordinal)
	}
	requireEqual(t, uint64(0), operational.NotificationsReadThrough, "notifications read through")
	if err := connection.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestReconnectSkipsNotificationPruningWhenFenceLookupFails(t *testing.T) {
	const child = "MJ_TEST_RECONNECT_PRUNE_LOOKUP_FAILURE"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestReconnectSkipsNotificationPruningWhenFenceLookupFails")
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	target := LeasedRelayTarget(root)
	ordinal := smSessionAcceptedPrompt(t, &target, "prune-lookup-setup")
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	if err != nil || record == nil {
		t.Fatalf("session record: %v, %v", record, err)
	}
	record.ViewedThroughEventOrdinal = ordinal
	if err := store.SaveSession(record); err != nil {
		t.Fatal(err)
	}
	// Corrupt only the uncached lookup input, leaving the committed view and
	// every other part of relay attachment readable.
	smSetCloseKind(t, "invalid")
	if _, err := store.ActorSubmissionCheck(core.LeasedRelaySession, nil); err == nil {
		t.Fatal("the corrupted lookup succeeded")
	}
	gate := core.NewRecoveryGate()
	var connection *StandaloneSession
	t.Cleanup(func() {
		if connection != nil {
			connection.Close()
		}
	})
	if _, err := SyncActorConnection(ctx, gate, &target, &connection); err != nil {
		t.Fatalf("lookup failure must not prevent attachment: %v", err)
	}
	if connection == nil {
		t.Fatal("the healthy connection is retained")
	}
	operational := connection.OperationalState()
	if _, _, _, eligible := NotificationsRead(operational, ordinal); !eligible {
		t.Fatal("a read-notification prune was eligible")
	}
	requireEqual(t, uint64(0), operational.NotificationsReadThrough, "lookup failure must fail closed for pruning")
	if _, err := store.ActorSubmissionCheck(core.LeasedRelaySession, nil); err == nil {
		t.Fatal("the corrupted lookup succeeded")
	}
	smSetCloseKind(t, nil)
	if err := connection.Detach(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestActorDurableCommandAdmission(t *testing.T) {
	const child = "MJ_TEST_ACTOR_DURABLE_COMMAND_ADMISSION"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestActorDurableCommandAdmission")
		return
	}
	ctx := context.Background()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := smRelayRoot(t)
	opened, err := worker.DurableRelayOpen(root, core.LeasedRelaySession, "test")
	if err != nil {
		t.Fatal(err)
	}
	relay := &lockedRelay{relay: opened}
	target := LeasedRelayTarget(root)
	calls := &relayCallLog{}
	relayClient, peer := relayRecordingPeer(t, relay, nil, calls)
	connection, err := connectStandaloneInner(ctx, &target, relayClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { connection.Close(); <-peer }()
	db, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,body) VALUES (?1,'completed',1,'{"accepted_ordinal":1}')`, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json) VALUES (?1,'user:legacy',61,1,1,'{"kind":"user","content":[{"type":"text","text":"duplicate"}]}')`, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id      string
		command core.RelayCommand
		ordinal int
	}{
		{"removed", smPrompt("old queued"), 70}, {"clear-all", core.RelayCommandClearQueuedPrompts{}, 71},
	} {
		digest, err := core.RelayCommandIdentityDigest(row.command)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO materialized_accepted_commands(session_id,command_id,accepted_ordinal,command_digest,terminal_ordinal) VALUES (?1,?2,?3,?4,72)`, core.LeasedRelaySession, row.id, row.ordinal, digest); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json) VALUES (?1,'shell:old-shell',62,1,1,'{"kind":"system","text":"Shell · done\n$ old"}')`, core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	latest := func() uint64 { relay.mu.Lock(); defer relay.mu.Unlock(); return relay.relay.LatestOrdinal() }
	gate := core.NewRecoveryGate()
	if _, err := SubmitActorCommand(ctx, gate, &target, &connection, "12345678-1234-4234-8234-123456789abd", smPrompt("active prompt"), smActorSync(gate, &target, &connection)); err != nil {
		t.Fatal(err)
	}
	if _, err := SubmitActorCommand(ctx, gate, &target, &connection, "12345678-1234-4234-8234-123456789abc", smPrompt("new queued prompt"), smActorSync(gate, &target, &connection)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	before := latest()
	func() {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		if len(relay.relay.OperationalState().QueuedPrompts) != 1 {
			t.Fatal("fresh prompt was not queued")
		}
	}()
	ordinal, err := SubmitActorCommand(ctx, gate, &target, &connection, "completed", smPrompt("duplicate"), smActorSync(gate, &target, &connection))
	if err != nil || ordinal != 1 {
		t.Fatalf("completed: ordinal %d, error %v", ordinal, err)
	}
	for _, row := range []struct {
		id      string
		command core.RelayCommand
		ordinal uint64
	}{
		{"removed", smPrompt("old queued"), 70}, {"clear-all", core.RelayCommandClearQueuedPrompts{}, 71},
	} {
		got, err := SubmitActorCommand(ctx, gate, &target, &connection, row.id, row.command, smActorSync(gate, &target, &connection))
		if err != nil || got != row.ordinal {
			t.Fatalf("%s: %d %v", row.id, got, err)
		}
	}
	_, err = SubmitActorCommand(ctx, gate, &target, &connection, "removed", smPrompt("different"), smActorSync(gate, &target, &connection))
	var rejected *RelayRejected
	if !IsFinalRejection(err) || !errors.As(err, &rejected) || rejected.Err.Code != core.RelayErrorCodeInvalidRequest || rejected.Err.Message != store.CommandIDConflictMessage {
		t.Fatalf("conflict: %v", err)
	}
	_, err = SubmitActorCommand(ctx, gate, &target, &connection, "old-shell", core.RelayCommandRunUserShell{Command: "other"}, smActorSync(gate, &target, &connection))
	if !IsFinalRejection(err) || !errors.As(err, &rejected) || rejected.Err.Message != store.UnverifiableLegacyCommandMessage || rejected.Err.Code != core.RelayErrorCodeInvalidState || connection == nil || submissionDropsConnection(err) {
		t.Fatalf("unverifiable: %v", err)
	}
	_, err = SubmitActorCommand(ctx, gate, &target, &connection, "legacy", smPrompt("duplicate"), smActorSync(gate, &target, &connection))
	if !IsFinalRejection(err) {
		t.Fatalf("legacy: expected final rejection, got %v", err)
	}
	if connection == nil || submissionDropsConnection(err) {
		t.Fatal("rejection dropped connection")
	}
	func() {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		queue := relay.relay.OperationalState().QueuedPrompts
		if len(queue) != 1 || queue[0].CommandID != "12345678-1234-4234-8234-123456789abc" {
			t.Fatalf("queue after retry = %#v", queue)
		}
	}()
	if got := latest(); got != before {
		t.Fatalf("worker ordinal changed from %d to %d", before, got)
	}
	// A relay-local command is accepted and finished in the submit that
	// reaches its owner, so the daemon learns it as terminal and answers a
	// retry itself.
	const clearID = "12345678-1234-4234-8234-123456789abe"
	clearOrdinal, err := SubmitActorCommand(ctx, gate, &target, &connection, clearID, core.RelayCommandClearQueuedPrompts{}, smActorSync(gate, &target, &connection))
	if err != nil {
		t.Fatal(err)
	}
	if latest() <= clearOrdinal {
		t.Fatal("worker accepted the clear without finishing it")
	}
	relay.mu.Lock()
	remaining := len(relay.relay.OperationalState().QueuedPrompts)
	relay.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("clear left %d queued prompts", remaining)
	}
	if _, err := connection.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.ActorSubmissionCheckForCommand(target.SessionID, nil, clearID, core.RelayCommandClearQueuedPrompts{})
	if err != nil {
		t.Fatal(err)
	}
	if accepted, ok := snapshot.Command.(store.CommandSubmissionStateAccepted); !ok || accepted.Value != clearOrdinal {
		t.Fatalf("finished clear: %#v", snapshot.Command)
	}
	finished := latest()
	calls.clear()
	got, err := SubmitActorCommand(ctx, gate, &target, &connection, clearID, core.RelayCommandClearQueuedPrompts{}, smActorSync(gate, &target, &connection))
	if err != nil || got != clearOrdinal {
		t.Fatalf("clear retry: ordinal %d, want %d, error %v", got, clearOrdinal, err)
	}
	if calls.contains("submit") {
		t.Fatal("finished clear retry reached the worker")
	}
	if got := latest(); got != finished {
		t.Fatalf("clear retry moved the worker from %d to %d", finished, got)
	}
	// A worker that predates the one-commit finish can still run under this
	// daemon with a relay-local command accepted but unfinished. The daemon
	// keeps it pending so a retry reaches that worker, which finishes it.
	const legacyPendingID = "12345678-1234-4234-8234-123456789abf"
	relay.mu.Lock()
	legacyOrdinal, err := relay.relay.RecordObservation(core.RelayObservationCommandQueued{CommandID: legacyPendingID, Command: core.RelayCommandClearQueuedPrompts{}, CreatedAtMs: 1})
	relay.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, err = store.ActorSubmissionCheckForCommand(target.SessionID, nil, legacyPendingID, core.RelayCommandClearQueuedPrompts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := snapshot.Command.(store.CommandSubmissionStatePending); !ok {
		t.Fatalf("unfinished legacy command: %#v", snapshot.Command)
	}
	// The retry reaches the worker. A current worker answers it from its
	// journal and appends nothing; the older worker's finish on this retry is
	// not in this tree to run.
	calls.clear()
	unfinished := latest()
	got, err = SubmitActorCommand(ctx, gate, &target, &connection, legacyPendingID, core.RelayCommandClearQueuedPrompts{}, smActorSync(gate, &target, &connection))
	if err != nil || got != legacyOrdinal {
		t.Fatalf("unfinished legacy retry: ordinal %d, want %d, error %v", got, legacyOrdinal, err)
	}
	if !calls.contains("submit") {
		t.Fatalf("unfinished legacy retry did not reach the worker: %v", calls.snapshot())
	}
	if got := latest(); got != unfinished {
		t.Fatalf("unfinished legacy retry moved the worker from %d to %d", unfinished, got)
	}

}
