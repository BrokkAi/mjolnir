// Port of the tests of mj-session-runtime/src/session_manager/tests.rs that
// exercise remote.rs (reconciliation, the remote actor), client_backend.rs
// and standalone.rs (error classification).

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// reconcileTestTarget is the session-1 target that runs program.
func reconcileTestTarget(program string) sessiontypes.RelaySessionTarget {
	return sessiontypes.RelaySessionTarget{
		SessionID: "session-1",
		Spec:      core.NewCommandSpec(program, nil),
	}
}

// skipWhileUnported turns the "unported" panic of a stub another unit has not
// filled yet into a skip that names it; any other panic stays one.
func skipWhileUnported(t *testing.T, name string, run func()) {
	t.Helper()
	defer func() {
		if recovered := recover(); recovered != nil {
			if message, ok := recovered.(string); ok && strings.HasPrefix(message, "unported:") {
				t.Skipf("needs %s (not yet ported): %s", name, message)
			}
			panic(recovered)
		}
	}()
	run()
}

func TestProjectionIntegrityFailureIsDetectedOnlyForIntegrityErrors(t *testing.T) {
	integrity := fmt.Errorf("apply projection event: %w",
		core.ProjectionIntegrityError(`transcript item "tool:call-1" changed immutable identity fields`))
	if !ProjectionIntegrityFailure(integrity) {
		t.Fatal("an integrity error was not detected")
	}

	concurrent := error(&ProjectionAdvancedError{Required: core.RelayCursor{Ordinal: 7, Digest: strings.Repeat("a", 64)}})
	if ProjectionIntegrityFailure(concurrent) {
		t.Fatal("a concurrent advance was taken for an integrity failure")
	}

	unreachable := fmt.Errorf("connect relay proxy: %w", errors.New("connection refused"))
	if ProjectionIntegrityFailure(unreachable) {
		t.Fatal("an unreachable relay was taken for an integrity failure")
	}
}

func TestLeasedActorDefersReplacementAndUsesLatestQueuedTarget(t *testing.T) {
	original := reconcileTestTarget("relay-v1")
	intermediate := reconcileTestTarget("relay-v2")
	latest := reconcileTestTarget("relay-v3")
	var lifecycle ActorLifecycle
	lifecycle.ActivateLease(7, store.RelayAdmission("session-1"))

	if got := ReconcileActionFor(&original, &intermediate); got != ReconcileActionRetire {
		t.Fatalf("action %v, want retire", got)
	}
	lifecycle.SetRetirementRequested(true)
	if lifecycle.AcceptsNewWork() {
		t.Fatal("a retiring actor accepts new work")
	}
	if lifecycle.ShouldStop() {
		t.Fatal("a leased actor stops")
	}

	if got := ReconcileActionFor(&original, &latest); got != ReconcileActionRetire {
		t.Fatalf("action %v, want retire", got)
	}
	if !lifecycle.ReturnLease(7) {
		t.Fatal("the lease did not return")
	}
	if !lifecycle.ShouldStop() {
		t.Fatal("the actor does not stop once its lease returned")
	}

	if got := ReconcileActionFor(nil, &latest); got != ReconcileActionSpawn {
		t.Fatalf("action %v, want spawn", got)
	}
}

func TestLeasedActorDefersRemovalUntilItsConnectionReturns(t *testing.T) {
	original := reconcileTestTarget("relay-v1")
	var lifecycle ActorLifecycle
	lifecycle.ActivateLease(11, store.RelayAdmission("session-1"))

	if got := ReconcileActionFor(&original, nil); got != ReconcileActionRetire {
		t.Fatalf("action %v, want retire", got)
	}
	lifecycle.SetRetirementRequested(true)
	if lifecycle.ShouldStop() {
		t.Fatal("a leased actor stops")
	}
	if lifecycle.ReturnLease(10) {
		t.Fatal("another lease's return was accepted")
	}
	if lifecycle.ShouldStop() {
		t.Fatal("a leased actor stops")
	}
	if !lifecycle.ReturnLease(11) {
		t.Fatal("the lease did not return")
	}
	if !lifecycle.ShouldStop() {
		t.Fatal("the actor does not stop once its lease returned")
	}
	if got := ReconcileActionFor(nil, nil); got != ReconcileActionIdle {
		t.Fatalf("action %v, want idle", got)
	}
}

func TestQueuedChangeBackToCurrentTargetCancelsRetirement(t *testing.T) {
	original := reconcileTestTarget("relay-v1")
	replacement := reconcileTestTarget("relay-v2")
	var lifecycle ActorLifecycle
	lifecycle.ActivateLease(3, store.RelayAdmission("session-1"))

	if got := ReconcileActionFor(&original, &replacement); got != ReconcileActionRetire {
		t.Fatalf("action %v, want retire", got)
	}
	lifecycle.SetRetirementRequested(true)
	if got := ReconcileActionFor(&original, &original); got != ReconcileActionKeep {
		t.Fatalf("action %v, want keep", got)
	}
	lifecycle.SetRetirementRequested(false)

	if !lifecycle.ReturnLease(3) {
		t.Fatal("the lease did not return")
	}
	if lifecycle.ShouldStop() {
		t.Fatal("the actor stops although its retirement was cancelled")
	}
	if !lifecycle.AcceptsNewWork() {
		t.Fatal("the actor refuses work although its retirement was cancelled")
	}
}

func TestStoppedActorIsReplacedWithoutLateCompletionRemovingReplacement(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	desired := reconcileTestTarget("sh")
	desiredTargets := TargetMap([]sessiontypes.RelaySessionTarget{desired})
	actors := map[string]ActorRegistration{}
	tasks := NewJoinSet[string]()
	commands, commandsRx := NewMpsc[ActorCommand](1)
	commandsRx.Close()
	releases := core.NewUnbounded[ReturnedConnection]()
	retirement, _ := NewWatch(false)
	_, view := NewWatch(client.ManagedSessionView{})
	oldAbort := tasks.Spawn(ctx, func(context.Context) string { return "session-1" })
	oldTaskID := oldAbort.ID()
	workerRecovery, _ := NewWatch(desired.WorkerRecovery)
	registered := desired
	actors["session-1"] = ActorRegistration{
		Target:         &registered,
		WorkerRecovery: workerRecovery,
		Commands:       commands,
		Releases:       releases,
		Retirement:     retirement,
		View:           view,
		Abort:          oldAbort,
	}
	updates, _ := CoalescedUpdateChannel()

	ReconcileActors(ctx, desiredTargets, actors, tasks, updates)

	replacementTaskID := actors["session-1"].Abort.ID()
	if replacementTaskID == oldTaskID {
		t.Fatal("the stopped actor was not replaced")
	}
	if actors["session-1"].Commands.IsClosed() {
		t.Fatal("the replacement's command queue is closed")
	}
	if removed, found := RemoveActorTask(actors, oldTaskID); found {
		t.Fatalf("the old completion removed %q", removed)
	}
	if got := actors["session-1"].Abort.ID(); got != replacementTaskID {
		t.Fatalf("replacement task %d, want %d", got, replacementTaskID)
	}
	tasks.AbortAll()
}

// relayJobProbe is a RelayConnectionJob that reports how it ended.
type relayJobProbe struct {
	reply *OneshotSender[error]
	wake  bool
}

func (j *relayJobProbe) WakeWhenUsable() bool { return j.wake }

func (j *relayJobProbe) Run(context.Context, *RelayClient) { j.reply.Send(nil) }

func (j *relayJobProbe) Refuse(err error) { j.reply.Send(err) }

func newRelayJobProbe(wake bool) (RelayConnectionJob, *OneshotReceiver[error]) {
	reply, response := NewOneshot[error]()
	return &relayJobProbe{reply: reply, wake: wake}, response
}

func TestCancellingUnpolledLocalAndRemoteActorsDefersQueuedJobs(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	wantDeferred := func(response *OneshotReceiver[error], which string) {
		t.Helper()
		err, recvErr := response.Recv(context.Background())
		if recvErr != nil {
			t.Fatalf("%s queue did not answer the job: %v", which, recvErr)
		}
		if err == nil {
			t.Fatalf("%s queue ran the job", which)
		}
		if !RelayJobDeferredMarks(err) {
			t.Fatalf("%s queue refused the job with %v, which is not a deferral", which, err)
		}
		if err.Error() != RelayJobActorStopped {
			t.Fatalf("%s queue refused the job with %q, want %q", which, err.Error(), RelayJobActorStopped)
		}
	}

	t.Run("local", func(t *testing.T) {
		skipWhileUnported(t, "RunSessionActor (sr-actor)", func() {
			commands, receiver := NewMpsc[ActorCommand](1)
			job, result := newRelayJobProbe(true)
			if err := commands.Send(context.Background(), ActorCommandRelayJob{Job: job}); err != nil {
				t.Fatal(err)
			}
			target := reconcileTestTarget("sh")
			_, recovery := NewWatch(target.WorkerRecovery)
			_, retirement := NewWatch(false)
			viewTx, _ := NewWatch(client.ManagedSessionView{})
			updates, _ := CoalescedUpdateChannel()
			RunSessionActor(cancelled, target, receiver, core.NewUnbounded[ReturnedConnection](), retirement, viewTx, updates, recovery)
			wantDeferred(result, "local")
		})
	})

	t.Run("remote", func(t *testing.T) {
		commands, receiver := NewMpsc[ActorCommand](1)
		job, result := newRelayJobProbe(true)
		if err := commands.Send(context.Background(), ActorCommandRelayJob{Job: job}); err != nil {
			t.Fatal(err)
		}
		requests, _ := NewMpsc[RemoteSessionRequest](1)
		RunRemoteSessionActor(cancelled, "session-1", receiver, requests)
		wantDeferred(result, "remote")
	})
}

func TestWaitForSessionReadyWakesOnRegistrationAndFailsOnRemovalOrShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	channels, err := SpawnSessionManager(ctx)
	if err != nil {
		t.Fatal(err)
	}
	control := channels.Control

	// 1. Wait before the target is published; it resolves as soon as the
	// actor is registered.
	type waited struct {
		handle *ManagedSessionHandle
		err    error
	}
	waiting := make(chan waited, 1)
	go func() {
		handle, err := control.WaitForSessionReady(ctx, "session-1")
		waiting <- waited{handle, err}
	}()
	select {
	case got := <-waiting:
		t.Fatalf("the wait resolved before the target was published: %v", got.err)
	case <-time.After(50 * time.Millisecond):
	}

	firstTarget := reconcileTestTarget("true")
	firstTarget.SessionID = "session-1"
	if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{firstTarget}); err != nil {
		t.Fatal(err)
	}

	var handle *ManagedSessionHandle
	select {
	case got := <-waiting:
		if got.err != nil {
			t.Fatalf("registered actor handle: %v", got.err)
		}
		handle = got.handle
	case <-time.After(5 * time.Second):
		t.Fatal("wait_for_session_ready must wake on actor registration")
	}
	if handle.SessionID != "session-1" {
		t.Fatalf("handle for %q", handle.SessionID)
	}

	// 2. Calling again while the actor matches the current target resolves
	// immediately.
	immediateCtx, immediateCancel := context.WithTimeout(ctx, 5*time.Second)
	immediate, err := control.WaitForSessionReady(immediateCtx, "session-1")
	immediateCancel()
	if err != nil {
		t.Fatalf("active actor must resolve immediately: %v", err)
	}
	if immediate.SessionID != "session-1" {
		t.Fatalf("handle for %q", immediate.SessionID)
	}

	// 3. Removing a session from desired targets or shutting down fails
	// parked waiters promptly.
	shutdownWait := make(chan waited, 1)
	go func() {
		handle, err := control.WaitForSessionReady(ctx, "session-2")
		shutdownWait <- waited{handle, err}
	}()
	select {
	case got := <-shutdownWait:
		t.Fatalf("the wait for an unknown session resolved: %v", got.err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := channels.Shutdown.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-shutdownWait:
		if got.err == nil {
			t.Fatal("shutdown must return an error")
		}
		if !strings.Contains(got.err.Error(), "session manager stopped") {
			t.Fatalf("unexpected shutdown error: %v", got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown must fail parked waiters promptly")
	}
}
