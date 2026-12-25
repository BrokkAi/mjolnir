// Tests of mj-session-runtime/src/session_manager/tests.rs that exercise
// handle.rs.

package sessionruntime

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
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
