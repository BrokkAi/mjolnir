// Tests of mj-session-runtime/src/session_manager/tests.rs that exercise
// handle.rs.

package sessionruntime

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: post-create credential sync: closed actor channels used to turn a deferred job into a hard failure.
func TestRelayJobSentToClosedActorIsDeferred(t *testing.T) {
	commands, receiver := async.NewMpsc[ActorCommand](1)
	receiver.Close()
	view := async.NewWatchCell(client.ManagedSessionView{}).Reader()
	handle := &ManagedSessionHandle{
		SessionID: "session-1",
		Commands:  commands,
		Releases:  async.NewUnbounded[ReturnedConnection](),
		View:      view,
	}
	job, result := smRelayJobPair(true)

	handle.RunOnConnection(context.Background(), job)

	err := smMustRecv(t, result, time.Second, "job was answered")
	if err == nil {
		t.Fatal("the job was not refused")
	}
	if !RelayJobDeferredMarks(err) {
		t.Fatalf("%v is not a deferred relay job", err)
	}
	if err.Error() != RelayJobActorStopped {
		t.Fatalf("error = %q, want %q", err.Error(), RelayJobActorStopped)
	}
}

// Hard-won: 26296a699: a refused delegation claim lost its deferral marker, so every retry logged a warning.
func TestRefusedClaimKeepsItsDeferralMarker(t *testing.T) {
	commands, receiver := async.NewMpsc[ActorCommand](1)
	receiver.Close()
	view := async.NewWatchCell(client.ManagedSessionView{}).Reader()
	handle := &ManagedSessionHandle{
		SessionID: "session-1",
		Commands:  commands,
		Releases:  async.NewUnbounded[ReturnedConnection](),
		View:      view,
	}
	_, err := handle.ClaimSubagentRequests(context.Background(), []string{"request-1"})
	if err == nil {
		t.Fatal("the claim was not refused")
	}
	if !RelayJobDeferredMarks(err) {
		t.Fatalf("%v is not a deferred relay job", err)
	}
}

// A lease request the actor never received gives its relay reservation back,
// so the session's next lease does not wait for a lease nobody holds (#2992).
func TestLeaseRequestThatIsNotSentReleasesItsReservation(t *testing.T) {
	const id = "session-1"
	// Ended before use: Lease answers at once when the session is free and
	// fails when it is still leased; Send fails once the queue is full.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, test := range []struct {
		name    string
		prepare func(t *testing.T, commands async.MpscSender[ActorCommand], receiver *async.MpscReceiver[ActorCommand])
	}{
		{"cancelled while the queue is full", func(t *testing.T, commands async.MpscSender[ActorCommand], _ *async.MpscReceiver[ActorCommand]) {
			if err := commands.Send(context.Background(), ActorCommandLease{}); err != nil {
				t.Fatal(err)
			}
		}},
		{"actor stopped", func(_ *testing.T, _ async.MpscSender[ActorCommand], receiver *async.MpscReceiver[ActorCommand]) {
			receiver.Close()
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var cancelled atomic.Bool
			admission, err := core.NewRecoveryGate().EnterForeground(context.Background(), id, "restart", core.LifecycleOriginPerson, &cancelled, core.ProcessExecutor{})
			if err != nil {
				t.Fatal(err)
			}
			defer admission.Release()
			commands, receiver := async.NewMpsc[ActorCommand](1)
			test.prepare(t, commands, receiver)
			handle := &ManagedSessionHandle{SessionID: id, Commands: commands, Releases: async.NewUnbounded[ReturnedConnection](), View: async.NewWatchCell(client.ManagedSessionView{}).Reader()}
			if lease, err := handle.LeaseConnection(ended, admission); err == nil {
				t.Fatalf("the lease request was sent: %#v", lease)
			}
			next, err := admission.Admission().Lease(ended, id)
			if err != nil {
				t.Fatalf("the unsent request kept the session leased: %v", err)
			}
			next.Release()
		})
	}
}
