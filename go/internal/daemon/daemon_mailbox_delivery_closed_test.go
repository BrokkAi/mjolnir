// Port of the closed-recipient tests of mj-daemon/src/server_runtime/api/tests.rs
// that rust 2097d8203 added for mj-daemon/src/daemon/mailbox_delivery.rs.

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestMailboxDeliveryClosedRefusalRechecksResumeBeforeCommit(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	for _, reopen := range []bool{false, true} {
		id := "closed-peer"
		if reopen {
			id = "reopened-peer"
		}
		session := apiParentRecord(id, "peer")
		session.Checkpoint = &core.CheckpointMetadata{
			ArchivePath:   "fixture.hel.zip",
			Sha256:        strings.Repeat("a", 64),
			CreatedAt:     "2026-08-09T12:00:00Z",
			EventFrontier: 1,
		}
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
		event := core.MailboxEvent{
			Key:         "session-message-" + id,
			Source:      "session_message",
			Wake:        true,
			CreatedAtMs: 1,
			Body: core.MailboxEventBodySessionMessage{
				From: core.Sender{Type: core.SenderSession, ID: "sender", Title: "sender"},
				Text: "hello",
			},
		}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(event.Key, id, string(encoded), true, false); err != nil {
			t.Fatal(err)
		}
		session.State = core.SessionStateStopped
		if err := store.SaveClosedSessionWithCloseKind(&session, core.CloseKindClose); err != nil {
			t.Fatal(err)
		}
		machine := core.DeliveryRecover(id, []core.DeliveryRow{{Key: event.Key}})
		core.DeliveryStep(&machine, core.DeliveryEventSweep{AttemptID: "attempt"})
		ready := core.DeliveryStep(&machine, core.DeliveryEventRecipientReady{
			State:        core.SessionStateStopped,
			Disposition:  core.RecipientDispositionClosedForGood,
			RefuseClosed: true,
			Failure:      "closed",
		})
		if _, refused := lastEffect(ready).(core.DeliveryEffectRefuse); len(ready) != 1 || !refused {
			t.Fatalf("reopen=%v: readiness = %#v, want one refusal", reopen, ready)
		}
		if reopen {
			session.State = core.SessionStateRunning
			if err := store.SaveResumedSession(&session, nil); err != nil {
				t.Fatal(err)
			}
		}
		committed, err := commitClosedRefusal(t.Context(), &machine, id, "closed")
		if err != nil {
			t.Fatal(err)
		}
		if committed == reopen {
			t.Fatalf("reopen=%v: committed = %v", reopen, committed)
		}
		state, err := store.MailboxDeliveryStateOf(id, event.Key)
		if err != nil {
			t.Fatal(err)
		}
		retry := core.DeliveryStep(&machine, core.DeliveryEventSweep{AttemptID: "retry"})
		if reopen {
			if _, pending := state.(store.MailboxDeliveryStatePending); !pending {
				t.Fatalf("reopened recipient: state = %#v, want Pending", state)
			}
			if _, persist := lastEffect(retry).(core.DeliveryEffectPersistRow); len(retry) != 1 || !persist {
				t.Fatalf("reopened recipient: retry = %#v, want one row to persist", retry)
			}
		} else {
			if failed, isFailed := state.(store.MailboxDeliveryStateFailed); !isFailed || failed.Value != "closed" {
				t.Fatalf("closed recipient: state = %#v, want Failed(closed)", state)
			}
			if len(retry) != 0 {
				t.Fatalf("closed recipient: retry = %#v, want none", retry)
			}
		}
	}
}

// Mail that calls for a turn of a top-level session, such as a Decision Card
// answer, outlasts the session's archived failure: the user can still resume it.
func TestWakingMailToAnArchivedFailedTopLevelSessionIsDeliveredAfterResume(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	const id, key = "parent-1", "decision-answer"
	storeParentAndChild(t, "child-1")
	event := core.MailboxEvent{Key: key, Source: "mjolnir", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: "answer"}}
	encoded, err := core.SerdeJSON(event)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueTurnMailboxEvent(key, id, string(encoded), true); err != nil {
		t.Fatal(err)
	}
	exports := newParkingTestExports(core.SessionStateRunning, nil, true)
	setState := func(state core.SessionState, archived bool, save func(*core.SessionRecord) error) {
		t.Helper()
		record, err := store.LoadSessionRecord(id)
		if err != nil || record == nil {
			t.Fatalf("load session: %v", err)
		}
		record.State = state
		if err := save(record); err != nil {
			t.Fatal(err)
		}
		if err := store.SetSessionArchived(id, archived); err != nil {
			t.Fatal(err)
		}
		record.Archived = archived
		exports.mu.Lock()
		exports.records[id] = *record
		exports.mu.Unlock()
	}
	manager := newTestRemoteManager(t, id)
	channels := &sessionruntime.RemoteSessionManagerChannels{Control: manager.control, Publisher: manager.publisher}
	view := continuationTestView(id, false)
	protocol := core.RelayProtocolVersion
	view.Snapshot.Operational.Mut().RelayProtocolVersion = &protocol
	publishAndAwaitView(t, channels, id, view, func(actual client.ManagedSessionView) bool {
		return actual.Connected && actual.Snapshot != nil
	})
	retries := map[string]core.RecipientDelivery{}

	setState(core.SessionStateError, true, store.SaveLifecycleSession)
	if err := processPending(t.Context(), exports, manager.control, context.Background(), retries, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	// The pump may have read the row just before the session was archived.
	rows := []core.DeliveryRow{{Key: key}}
	machine := core.DeliveryRecover(id, rows)
	deliverSessionEventsWithMachine(t.Context(), exports, manager.control, context.Background(), id,
		[]store.MailboxOutboxEntry{{EventKey: key, TargetSessionID: id, EventJSON: string(encoded), Unpark: true}}, &machine)
	state, err := store.MailboxDeliveryStateOf(id, key)
	if _, pending := state.(store.MailboxDeliveryStatePending); err != nil || !pending {
		t.Fatalf("archived recipient: state = %#v, %v, want Pending", state, err)
	}

	setState(core.SessionStateRunning, false, func(record *core.SessionRecord) error { return store.SaveResumedSession(record, nil) })
	done := make(chan error, 1)
	go func() {
		done <- processPending(t.Context(), exports, manager.control, context.Background(), retries, nil, true, nil)
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request, ok := manager.requests.Recv(ctx)
	if !ok {
		t.Fatal("the resumed session did not get its mail")
	}
	submit, ok := request.(sessionruntime.RemoteSessionRequestSubmit)
	if !ok {
		t.Fatalf("request = %T", request)
	}
	if command, ok := submit.Command.(core.RelayCommandDeliverMailboxEvent); !ok || command.Event.Key != key {
		t.Fatalf("submission = %#v", submit.Command)
	}
	submit.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 7})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
