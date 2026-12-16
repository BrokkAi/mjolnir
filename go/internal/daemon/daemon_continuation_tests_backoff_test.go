// Port of mj-daemon/src/daemon/continuation/tests.rs, lines 2160 to 2270 and
// 2634 to 2762 (dmn-t2): the quota scheduling backoff and the reconciliation of
// an unanswered Wait. Rust runs both on a paused clock; here they run in
// synctest bubbles, whose `synctest.Wait` is the runtime's `yield_now` loop.

package daemon

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func TestRefusedQuotaSchedulingWaitsForBackoffOrANewAssessment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		remote := continuationRemote(t)
		gate := core.NewRecoveryGate()
		holder, refusal := gate.TryStart("one", core.BackgroundWorkWorkerReplacement)
		if refusal != nil {
			t.Fatalf("the recovery gate refused the holder: %v", refusal)
		}
		var calls atomic.Int64
		environment := continuationEnvironment(remote)
		environment.sessionGate = gate
		environment.quota = func(_ context.Context, _ string, view client.ManagedSessionView, _ bool) (plan, error) {
			calls.Add(1)
			return planWait{value: continuationRecoveryFor(&view, nil)}, nil
		}
		cancellation, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, task := spawnWithGate(environment, *remote.Updates, cancellation, core.NewGate())
		blocked := continuationTestView("one", true)
		continuationQuotaAssessed(&blocked)
		if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		time.Sleep(29 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1: ticks cannot consume the backoff", got)
		}
		// A genuinely new assessment may reconsider immediately.
		// Rust's `Arc::make_mut` clones an assessment the first publication still holds.
		operational := blocked.Snapshot.Operational.Mut()
		assessment := *operational.Assessment
		assessment.Revision++
		operational.Assessment = &assessment
		if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls = %d, want 2", got)
		}
		holder.Release()
		time.Sleep(29 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls = %d, want 2", got)
		}
		time.Sleep(time.Second)
		request, ok := remote.Requests.Recv(t.Context())
		if !ok {
			t.Fatal("no admitted schedule arrived")
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("calls = %d, want 3", got)
		}
		submit := continuationSubmit(t, request, "admitted schedule")
		submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end scheduling probe"}})
		continuationFinish(t, remote, cancel, task)
	})
}

func TestQuotaMoveBacksOffWhenOnlyTheWorkerSeesWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		remote := continuationRemote(t)
		var calls atomic.Int64
		env := continuationEnvironment(remote)
		env.quota = func(context.Context, string, client.ManagedSessionView, bool) (plan, error) {
			calls.Add(1)
			return nil, controller.ErrQuotaMoveBusy
		}
		ctx, cancel := context.WithCancel(t.Context())
		_, task := spawnIn(env, *remote.Updates, ctx)
		defer continuationFinish(t, remote, cancel, task)
		view := continuationTestView("one", true)
		continuationQuotaAssessed(&view)
		if err := remote.Publisher.Publish(ctx, "one", view); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(29 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("expected one immediate recheck, got %d attempts", got)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := calls.Load(); got != 3 {
			t.Fatalf("expected a retry after backoff, got %d attempts", got)
		}
	})
}

func TestPanickedQuotaRecoveryHoldsTheSameEvidenceUntilItChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		remote := continuationRemote(t)
		var calls atomic.Int64
		var fail atomic.Bool
		fail.Store(true)
		environment := continuationEnvironment(remote)
		environment.quota = func(_ context.Context, _ string, view client.ManagedSessionView, _ bool) (plan, error) {
			calls.Add(1)
			if fail.Load() {
				panic("quota resolver boom")
			}
			return planWait{value: continuationRecoveryFor(&view, nil)}, nil
		}
		cancellation, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, task := spawnIn(environment, *remote.Updates, cancellation)
		blocked := continuationTestView("one", true)
		continuationQuotaAssessed(&blocked)
		publish := func() {
			t.Helper()
			if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
				t.Fatal(err)
			}
		}
		advanceAssessment := func() {
			operational := blocked.Snapshot.Operational.Mut()
			assessment := *operational.Assessment
			assessment.Revision++
			operational.Assessment = &assessment
		}
		publish()
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		time.Sleep(31 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("unchanged evidence retried: calls = %d, want 1", got)
		}
		// A new operational snapshot is new evidence and retries promptly.
		advanceAssessment()
		publish()
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("new evidence calls = %d, want 2", got)
		}
		time.Sleep(31 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("new evidence retried unchanged: calls = %d, want 2", got)
		}
		// Once the resolver works again, the next evidence change recovers.
		fail.Store(false)
		advanceAssessment()
		publish()
		request, ok := continuationRequest(t, remote, 3*time.Second)
		if !ok {
			t.Fatal("no quota scheduling after new evidence")
		}
		submit := continuationSubmit(t, request, "quota scheduling after panic")
		if _, isSet := submit.Command.(core.RelayCommandSetQuotaRecovery); !isSet {
			t.Fatalf("command = %#v, want SetQuotaRecovery", submit.Command)
		}
		submit.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end panic evidence probe"}})
		continuationFinish(t, remote, cancel, task)
	})
}

func TestUnansweredWaitReconcilesEvenWhenTheSnapshotAlreadyShowsItIsDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		remote := continuationRemote(t)
		prepared := make(chan struct{}, 16)
		environment := continuationEnvironment(remote)
		environment.quota = func(_ context.Context, _ string, view client.ManagedSessionView, _ bool) (plan, error) {
			prepared <- struct{}{}
			due := core.EpochMillis() - 1000
			return planWait{value: continuationRecoveryFor(&view, &due)}, nil
		}
		cancellation, cancel := context.WithCancel(t.Context())
		defer cancel()
		updates, task := spawnWithGate(environment, *remote.Updates, cancellation, core.NewGate())
		blocked := continuationTestView("one", true)
		continuationQuotaAssessed(&blocked)
		if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
			t.Fatal(err)
		}
		first, ok := remote.Requests.Recv(t.Context())
		if !ok {
			t.Fatal("no Wait arrived")
		}
		wait := continuationSubmit(t, first, "Wait")
		<-prepared
		setRecovery, isSet := wait.Command.(core.RelayCommandSetQuotaRecovery)
		if !isSet || setRecovery.Recovery == nil {
			t.Fatalf("command = %#v, want a recovery", wait.Command)
		}
		recovery := core.DeepClone(*setRecovery.Recovery)
		blocked.Snapshot.Operational.Mut().Continuation.QuotaRecovery = &recovery
		if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
			t.Fatal(err)
		}
		wait.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{
			Message:     "lost acknowledgement",
			Unconfirmed: true,
			Refused:     false,
		}})
		// Drain the CheckingQuota update and let the scope settle before advancing.
		continuationReceive(t, &updates)
		synctest.Wait()
		time.Sleep(30 * time.Second)
		ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
		second, ok := remote.Requests.Recv(ctx)
		stop()
		if !ok {
			t.Fatal("no exact Wait exchange before any due resume")
		}
		retry := continuationSubmit(t, second, "exact Wait exchange before any due resume")
		if retry.CommandID != wait.CommandID {
			t.Fatalf("retry id = %q, want %q", retry.CommandID, wait.CommandID)
		}
		if !reflect.DeepEqual(retry.Command, wait.Command) {
			t.Fatalf("retry = %#v, want %#v", retry.Command, wait.Command)
		}
		retry.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 4})
		third, ok := remote.Requests.Recv(t.Context())
		if !ok {
			t.Fatal("no sync arrived before the resume")
		}
		sync, isSync := third.(sessionruntime.RemoteSessionRequestSync)
		if !isSync {
			t.Fatalf("expected sync before resume, got %T", third)
		}
		sync.Reply.Send(nil)
		ctx, stop = context.WithTimeout(t.Context(), 3*time.Second)
		fourth, ok := remote.Requests.Recv(ctx)
		stop()
		if !ok {
			t.Fatal("no due resume followed the sync")
		}
		resume := continuationSubmit(t, fourth, "due resume")
		if _, isResume := resume.Command.(core.RelayCommandResumeAfterQuota); !isResume {
			t.Fatalf("%#v", resume.Command)
		}
		select {
		case <-prepared:
			t.Fatal("reconciliation does not replan a Wait")
		default:
		}
		resume.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &client.SubmitFailure{Message: "end due resume probe"}})
		continuationFinish(t, remote, cancel, task)
	})
}
