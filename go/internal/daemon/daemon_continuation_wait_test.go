package daemon

import (
	"reflect"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Hard-won: #1562: a new assessment changed the payload of an uncertain quota command.
func TestQuotaScheduleKeepsTheIdenticalCommandUntilAcceptanceIsKnown(t *testing.T) {
	for _, accepted := range []bool{true, false} {
		t.Run(map[bool]string{true: "accepted", false: "refused"}[accepted], func(t *testing.T) {
			remote := continuationRemote(t)
			env := continuationEnvironment(remote)
			blocked := continuationTestView("one", true)
			publishAndAwaitView(t, remote, "one", core.DeepClone(blocked), func(v client.ManagedSessionView) bool {
				return v.Snapshot != nil && v.Snapshot.Materialized.LastTurnOutcome != nil && v.Snapshot.Materialized.LastTurnOutcome.CommandID == "request"
			})
			run := func(view client.ManagedSessionView, recovery *core.QuotaRecovery) <-chan error {
				done := make(chan error, 1)
				go func() { _, err := wait(t.Context(), &env, "one", &view, recovery, nil); done <- err }()
				return done
			}
			awaitDone := func(label string, done <-chan error) error {
				t.Helper()
				select {
				case err := <-done:
					return err
				case <-remote.Requests.Requests.Ready():
					req, ok, _ := remote.Requests.Requests.TryRecv()
					t.Fatalf("%s sent unexpected relay request: %#v (received=%v)", label, req, ok)
					return nil
				case <-time.After(5 * time.Second):
					t.Fatalf("waiting for %s timed out", label)
					return nil
				}
			}
			first := run(blocked, func() *core.QuotaRecovery { r := continuationRecoveryFor(&blocked, nil); return &r }())
			req, ok := continuationRequest(t, remote, 3*time.Second)
			if !ok {
				t.Fatal("first schedule")
			}
			original := continuationSubmit(t, req, "first schedule")
			original.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "lost acknowledgement", Unconfirmed: true}})
			if err := awaitDone("first schedule", first); err == nil {
				t.Fatal("lost acknowledgement succeeded")
			}
			blocked.Snapshot.Materialized.LastTurnOutcome.CompletedOrdinal++
			blocked.Snapshot.Materialized.LastTurnOutcome.CommandID = "next-request"
			operational := blocked.Snapshot.Operational.Mut()
			next := "next-request"
			operational.Continuation.CompletedCommandID = &next
			operational.Continuation.QuotaRecovery = nil
			operational.LatestOrdinal++
			operational.LatestDigest = "new evidence"
			publishAndAwaitView(t, remote, "one", core.DeepClone(blocked), func(v client.ManagedSessionView) bool {
				return v.Snapshot != nil && v.Snapshot.Materialized.LastTurnOutcome != nil && v.Snapshot.Materialized.LastTurnOutcome.CommandID == "next-request"
			})
			second := run(blocked, nil)
			req, ok = continuationRequest(t, remote, 3*time.Second)
			if !ok {
				t.Fatal("reconciliation")
			}
			retry := continuationSubmit(t, req, "reconciliation")
			if retry.CommandID != original.CommandID || !reflect.DeepEqual(retry.Command, original.Command) {
				t.Fatalf("retry = %#v, original = %#v", retry, original)
			}
			if !accepted {
				retry.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "old fallback evidence is stale", Refused: true}})
			} else {
				retry.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 4})
				req, ok = continuationRequest(t, remote, 3*time.Second)
				if !ok {
					t.Fatal("acceptance sync")
				}
				sync, ok := req.(sessionruntime.RemoteSessionRequestSync)
				if !ok {
					t.Fatalf("acceptance sync: %T", req)
				}
				sync.Reply.Send(nil)
			}
			if err := awaitDone("reconciliation", second); err != nil {
				t.Fatal(err)
			}
			recovery := continuationRecoveryFor(&blocked, nil)
			third := run(blocked, &recovery)
			req, ok = continuationRequest(t, remote, 3*time.Second)
			if !ok {
				t.Fatal("new completion")
			}
			newer := continuationSubmit(t, req, "new completion")
			if newer.CommandID == original.CommandID || reflect.DeepEqual(newer.Command, original.Command) {
				t.Fatal("new completion reused old command")
			}
			newer.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 5})
			req, ok = continuationRequest(t, remote, 3*time.Second)
			if !ok {
				t.Fatal("new acceptance sync")
			}
			sync, ok := req.(sessionruntime.RemoteSessionRequestSync)
			if !ok {
				t.Fatalf("new acceptance sync: %T", req)
			}
			sync.Reply.Send(nil)
			if err := awaitDone("new completion", third); err != nil {
				t.Fatal(err)
			}
			final := run(blocked, &recovery)
			if err := awaitDone("answered completion", final); err != nil {
				t.Fatal(err)
			}
			if req, ok, _ := remote.Requests.Requests.TryRecv(); ok {
				t.Fatalf("answered completion resubmitted: %#v", req)
			}
			if err := remote.Shutdown.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
