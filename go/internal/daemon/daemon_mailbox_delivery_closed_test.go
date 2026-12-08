// Port of the closed-recipient tests of mj-daemon/src/server_runtime/api/tests.rs
// that rust 2097d8203 added for mj-daemon/src/daemon/mailbox_delivery.rs.

package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
