// Tests of mj-session-runtime/src/session_manager/tests.rs that exercise
// handle.rs.

package sessionruntime

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: post-create credential sync: closed actor channels used to turn a deferred job into a hard failure.
func TestRelayJobSentToClosedActorIsDeferred(t *testing.T) {
	commands, receiver := NewMpsc[ActorCommand](1)
	receiver.Close()
	_, view := NewWatch(client.ManagedSessionView{})
	handle := &ManagedSessionHandle{
		SessionID: "session-1",
		Commands:  commands,
		Releases:  core.NewUnbounded[ReturnedConnection](),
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
