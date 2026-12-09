// Port of mj-daemon/src/daemon/continuation/tests.rs, lines 2160 to 2270 and
// 2634 to 2762 (dmn-t2): the quota scheduling backoff and the reconciliation of
// an unanswered Wait, and slow_quota_scheduling_finishes_and_yields_to_a_persons_move.
// Rust runs them on a paused clock; here they run in synctest bubbles, whose
// `synctest.Wait` is the runtime's `yield_now` loop.

package daemon

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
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
		environment.quota = func(_ context.Context, _ string, view client.ManagedSessionView) (plan, error) {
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
		if err := remote.Publisher.Publish(t.Context(), "one", blocked); err != nil {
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

func TestUnansweredWaitReconcilesEvenWhenTheSnapshotAlreadyShowsItIsDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		remote := continuationRemote(t)
		prepared := make(chan struct{}, 16)
		environment := continuationEnvironment(remote)
		environment.quota = func(_ context.Context, _ string, view client.ManagedSessionView) (plan, error) {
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
		if err := remote.Publisher.Publish(t.Context(), "one", blocked); err != nil {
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

// Rust drives a real leased relay subprocess and advances a paused tokio clock
// while the relay holds the quota submit. A synctest clock cannot move while a
// goroutine waits on a subprocess pipe, so here the worker is the in-process
// remote session manager inside the bubble, holding the submit unanswered
// while the clock moves 16 s. That covers what the test guards, the schedule's
// own deadlines (the 15 s cap #1562 removed), and both endings. It does not
// cover two things the Rust test also passes through: the relay client's own
// 15 s exchange timeout, after which the session actor reconnects and
// resubmits the same command id, and the Move's connection lease, which only
// the controller daemon's actors grant.
// Hard-won: #1562: the outer quota deadline expired while the worker was still accepting a command.
func TestSlowQuotaSchedulingFinishesAndYieldsToAPersonsMove(t *testing.T) {
	for _, mode := range []string{"complete", "move"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				remote := continuationRemote(t)
				environment := continuationEnvironment(remote)
				gate := environment.sessionGate
				blocked := continuationTestView("one", true)
				continuationQuotaAssessed(&blocked)
				if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				recovery := continuationRecoveryFor(&blocked, nil)
				type outcome struct {
					view *client.ManagedSessionView
					err  error
				}
				scheduling := make(chan outcome, 1)
				go func() {
					view, err := wait(t.Context(), &environment, "one", &blocked, &recovery)
					scheduling <- outcome{view: view, err: err}
				}()
				request, ok := remote.Requests.Recv(t.Context())
				if !ok {
					t.Fatal("the quota Wait never reached the worker")
				}
				held := continuationSubmit(t, request, "the quota Wait")
				// The worker holds the submit past the old 15 s schedule cap.
				time.Sleep(16 * time.Second)
				synctest.Wait()
				select {
				case finished := <-scheduling:
					t.Fatalf("transport queue time must not expire the whole schedule: view %v, error %v", finished.view, finished.err)
				default:
				}
				var moving chan error
				if mode == "move" {
					moving = make(chan error, 1)
					go func() {
						admission, err := gate.EnterForeground(t.Context(), "one", "Move", core.LifecycleOriginPerson, new(atomic.Bool), core.ProcessExecutor{})
						if err == nil {
							admission.Release()
						}
						moving <- err
					}()
					synctest.Wait()
				} else {
					set, isSet := held.Command.(core.RelayCommandSetQuotaRecovery)
					if !isSet || set.Recovery == nil {
						t.Fatalf("command = %#v, want a recovery", held.Command)
					}
					applied := core.DeepClone(*set.Recovery)
					blocked.Snapshot.Operational.Mut().Continuation.QuotaRecovery = &applied
					if err := remote.Publisher.Publish(t.Context(), "one", core.DeepClone(blocked)); err != nil {
						t.Fatal(err)
					}
				}
				held.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 7})
				// An accepted Wait is synchronized before the schedule ends.
				request, ok = remote.Requests.Recv(t.Context())
				if !ok {
					t.Fatal("no sync followed the accepted Wait")
				}
				sync, isSync := request.(sessionruntime.RemoteSessionRequestSync)
				if !isSync {
					t.Fatalf("expected a sync after the accepted Wait, got %T", request)
				}
				sync.Reply.Send(nil)
				result := <-scheduling
				if mode == "move" {
					if result.err == nil {
						t.Fatal("a person's foreground Move preempts scheduling")
					}
					if err := <-moving; err != nil {
						t.Fatalf("the Move could not enter: %v", err)
					}
					return
				}
				if result.err != nil {
					t.Fatalf("quota scheduling failed: %v", result.err)
				}
				if result.view == nil || result.view.Snapshot == nil || result.view.Snapshot.Operational.Get().Continuation.QuotaRecovery == nil {
					t.Fatalf("the schedule finished without the recorded recovery: %+v", result.view)
				}
			})
		})
	}
}
