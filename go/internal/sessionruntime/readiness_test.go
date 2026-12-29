// Tests of mj-session-runtime/src/readiness.rs (its `#[cfg(test)]` module).
//
// The Rust tests that start paused (`start_paused = true`) run in a
// testing/synctest bubble, whose clock moves only when every goroutine in it
// is blocked, as tokio's paused clock does; `time.Sleep` in the test body is
// `tokio::time::advance`, and synctest.Wait is the `yield_now` calls.

package sessionruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// asyncResult is a function running on its own goroutine: Rust's spawned
// task, with is_finished and its join.
type asyncResult[T any] struct {
	done  chan struct{}
	value T
	err   error
}

func goAsync[T any](work func() (T, error)) *asyncResult[T] {
	result := &asyncResult[T]{done: make(chan struct{})}
	go func() {
		result.value, result.err = work()
		close(result.done)
	}()
	return result
}

func (r *asyncResult[T]) finished() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

func (r *asyncResult[T]) join() (T, error) {
	<-r.done
	return r.value, r.err
}

// readinessProbe is a NativeSessionProbe whose readiness is a function. Its
// other methods are the defaults of the Rust trait.
type readinessProbe struct {
	protocol  uint32
	readiness func(ctx context.Context) (NativeSessionReadiness, error)
}

func (p *readinessProbe) ProtocolVersion() uint32 {
	if p.protocol != 0 {
		return p.protocol
	}
	return DefaultProbeProtocolVersion()
}

func (p *readinessProbe) NativeSessionReadiness(ctx context.Context) (NativeSessionReadiness, error) {
	return p.readiness(ctx)
}

func (p *readinessProbe) ReadinessObservation(ctx context.Context) (NativeSessionReadiness, *ReadinessPosition, error) {
	return DefaultProbeReadinessObservation(ctx, p)
}

func (p *readinessProbe) WaitReadinessChange(ctx context.Context, observed ReadinessPosition, interrupted <-chan struct{}) (bool, error) {
	return DefaultProbeWaitReadinessChange(ctx, p, observed, interrupted)
}

func readinessOf(kind NativeSessionReadinessKind) NativeSessionReadiness {
	return NativeSessionReadiness{Kind: kind}
}

func newCancellableExecutor(cancelled *atomic.Bool) core.CommandExecutor {
	return core.NewCancellableProcessExecutor(cancelled)
}

type stageTransition struct {
	stage   core.ProvisionStage
	started bool
}

// recordingStageExecutor records the stage transitions it is told of and
// must never run a command.
type recordingStageExecutor struct {
	ctExecutor
	mu          sync.Mutex
	transitions []stageTransition
}

func newRecordingStageExecutor() *recordingStageExecutor {
	executor := &recordingStageExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		panic(fmt.Sprintf("readiness must not execute %s", command.Program))
	}
	return executor
}

func (e *recordingStageExecutor) StageStarted(stage core.ProvisionStage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.transitions = append(e.transitions, stageTransition{stage, true})
}

func (e *recordingStageExecutor) StageFinished(stage core.ProvisionStage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.transitions = append(e.transitions, stageTransition{stage, false})
}

func TestNativeSessionPreparationStageCarriesWorkerStepAndStartTime(t *testing.T) {
	ready := false
	probe := &readinessProbe{readiness: func(context.Context) (NativeSessionReadiness, error) {
		if ready {
			return NativeSessionReadiness{Kind: NativeSessionReadinessKindReady, SessionID: "native-1"}, nil
		}
		ready = true
		return NativeSessionReadiness{Kind: NativeSessionReadinessKindPreparing, Step: "bridge-start", SinceMs: 123_456}, nil
	}}
	executor := newRecordingStageExecutor()
	nativeSessionID, err := WaitForNativeSessionInStage(
		context.Background(), probe, executor,
		core.ProvisionStage{Kind: core.ProvisionStageInstalling, Harness: core.HarnessKindCodex},
		core.HarnessKindCodex,
	)
	if err != nil {
		t.Fatal(err)
	}

	if nativeSessionID != "native-1" {
		t.Fatalf("native session id = %q", nativeSessionID)
	}
	preparing := core.ProvisionStage{
		Kind:    core.ProvisionStagePreparingHarness,
		Harness: core.HarnessKindCodex,
		Step:    "bridge-start",
		SinceMs: 123_456,
	}
	if !slices.Contains(executor.transitions, stageTransition{preparing, true}) {
		t.Fatalf("no start of %+v in %+v", preparing, executor.transitions)
	}
	if !slices.Contains(executor.transitions, stageTransition{preparing, false}) {
		t.Fatalf("no end of %+v in %+v", preparing, executor.transitions)
	}
	if got := preparing.Label(); got != "Preparing Codex: bridge-start" {
		t.Fatalf("label = %q", got)
	}
	if seconds, ok := preparing.StartedAtEpochSeconds(); !ok || seconds != 123 {
		t.Fatalf("started at = %d, %v", seconds, ok)
	}
}

func TestNativeSessionPreparationFailureNamesWorkerStepAndMessage(t *testing.T) {
	probe := &readinessProbe{readiness: func(context.Context) (NativeSessionReadiness, error) {
		return NativeSessionReadiness{Kind: NativeSessionReadinessKindPreparationFailed, Step: "install-codex", Error: "npm exited with status 1"}, nil
	}}
	executor := newCancellableExecutor(new(atomic.Bool))
	_, err := WaitForNativeSession(context.Background(), probe, executor, core.HarnessKindCodex)
	if err == nil {
		t.Fatal("a failed preparation was accepted")
	}

	if got, want := err.Error(), "harness preparation failed at install-codex: npm exited with status 1"; got != want {
		t.Fatalf("error = %q, want %q", got, want)
	}
	var failure sessiontypes.HarnessPreparationFailure
	if !errors.As(err, &failure) {
		t.Fatalf("error %v is not a HarnessPreparationFailure", err)
	}
	if want := (sessiontypes.HarnessPreparationFailure{Step: "install-codex", ErrorText: "npm exited with status 1"}); failure != want {
		t.Fatalf("failure = %+v, want %+v", failure, want)
	}
}

func TestNativeSessionWaitObservesWorkerFailureWithoutItsOwnDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var state atomic.Uint32
		var sawStarted atomic.Bool
		probe := &readinessProbe{readiness: func(context.Context) (NativeSessionReadiness, error) {
			switch state.Load() {
			case 0:
				return NativeSessionReadiness{Kind: NativeSessionReadinessKindPreparing, Step: "install-codex", SinceMs: 1_000}, nil
			case 1:
				sawStarted.Store(true)
				return readinessOf(NativeSessionReadinessKindStarted), nil
			default:
				return NativeSessionReadiness{Kind: NativeSessionReadinessKindPreparationFailed, Step: "session-open", Error: "worker startup deadline expired"}, nil
			}
		}}
		executor := newCancellableExecutor(new(atomic.Bool))
		wait := goAsync(func() (string, error) {
			return WaitForNativeSession(context.Background(), probe, executor, core.HarnessKindCodex)
		})

		synctest.Wait()
		time.Sleep(core.NativeSessionStartupTimeout + time.Second)
		synctest.Wait()
		if wait.finished() {
			t.Fatal("preparation must suspend the timeout")
		}

		state.Store(1)
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		if !sawStarted.Load() {
			t.Fatal("the wait never read the Started state")
		}
		time.Sleep(core.NativeSessionStartupTimeout - time.Second)
		synctest.Wait()
		if wait.finished() {
			t.Fatal("Started must receive the full 300 seconds")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if wait.finished() {
			t.Fatal("only the worker may decide startup expired")
		}
		state.Store(2)
		time.Sleep(100 * time.Millisecond)
		_, err := wait.join()
		var failure sessiontypes.HarnessPreparationFailure
		if !errors.As(err, &failure) {
			t.Fatalf("error %v is not a HarnessPreparationFailure", err)
		}
	})
}

// A Move reopened sub-agent admission while the worker was still at
// "review-baseline" and failed; the prepared wait must hold until Started.
func TestHarnessPreparedWaitHoldsWhilePreparingAndReturnsAtStarted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var state atomic.Uint32
		probe := &readinessProbe{readiness: func(context.Context) (NativeSessionReadiness, error) {
			switch state.Load() {
			case 0:
				return NativeSessionReadiness{Kind: NativeSessionReadinessKindPreparing, Step: "review-baseline", SinceMs: 1_000}, nil
			case 1:
				return readinessOf(NativeSessionReadinessKindStarted), nil
			default:
				return NativeSessionReadiness{Kind: NativeSessionReadinessKindReady, SessionID: "native-1"}, nil
			}
		}}
		executor := newCancellableExecutor(new(atomic.Bool))
		starting := core.ProvisionStage{Kind: core.ProvisionStageStarting}
		wait := goAsync(func() (struct{}, error) {
			return struct{}{}, WaitForHarnessPreparedInStage(context.Background(), probe, executor, starting, core.HarnessKindClaude)
		})
		time.Sleep(core.NativeSessionStartupTimeout * 2)
		synctest.Wait()
		if wait.finished() {
			t.Fatal("preparing must hold the wait")
		}

		state.Store(1)
		time.Sleep(200 * time.Millisecond)
		if _, err := wait.join(); err != nil {
			t.Fatal(err)
		}

		// A worker that predates preparation reporting is already prepared.
		legacy := &readinessProbe{readiness: func(context.Context) (NativeSessionReadiness, error) {
			return readinessOf(NativeSessionReadinessKindWaiting), nil
		}}
		executor = newCancellableExecutor(new(atomic.Bool))
		if err := WaitForHarnessPreparedInStage(context.Background(), legacy, executor, starting, core.HarnessKindClaude); err != nil {
			t.Fatal(err)
		}

		// A preparation failure still surfaces as the typed failure.
		failed := &readinessProbe{readiness: func(context.Context) (NativeSessionReadiness, error) {
			return NativeSessionReadiness{Kind: NativeSessionReadinessKindPreparationFailed, Step: "review-baseline", Error: "boom"}, nil
		}}
		err := WaitForHarnessPreparedInStage(context.Background(), failed, executor, starting, core.HarnessKindClaude)
		var failure sessiontypes.HarnessPreparationFailure
		if !errors.As(err, &failure) {
			t.Fatalf("error %v is not a HarnessPreparationFailure", err)
		}
	})
}

func TestLegacyNativeSessionWaitKeepsItsDeadlineUntilWorkerUpgrade(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		probe := &readinessProbe{
			protocol: core.RelayWorkerStartupDeadlineProtocol - 1,
			readiness: func(context.Context) (NativeSessionReadiness, error) {
				return readinessOf(NativeSessionReadinessKindWaiting), nil
			},
		}
		executor := newCancellableExecutor(new(atomic.Bool))
		wait := goAsync(func() (string, error) {
			return WaitForNativeSession(context.Background(), probe, executor, core.HarnessKindCodex)
		})
		synctest.Wait()
		time.Sleep(core.NativeSessionStartupTimeout - time.Second)
		synctest.Wait()
		if wait.finished() {
			t.Fatal("the legacy wait ended before its deadline")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		_, err := wait.join()
		if err == nil || !strings.Contains(err.Error(), "did not report session startup") {
			t.Fatalf("error = %v", err)
		}
	})
}

func TestNativeSessionWaitStopsAsSoonAsCancellationIsObserved(t *testing.T) {
	cancelled := new(atomic.Bool)
	polls := 0
	probe := &readinessProbe{readiness: func(context.Context) (NativeSessionReadiness, error) {
		polls++
		cancelled.Store(true)
		return readinessOf(NativeSessionReadinessKindWaiting), nil
	}}
	executor := newCancellableExecutor(cancelled)

	_, err := WaitForNativeSession(context.Background(), probe, executor, core.HarnessKindCodex)

	if err == nil {
		t.Fatal("a cancelled wait succeeded")
	}
	if polls != 1 {
		t.Fatalf("polls = %d", polls)
	}
	// Readers such as the daemon's handoff check ask the error, not its text.
	if !strings.Contains(err.Error(), "operation cancelled while waiting for ACP runtime startup") || !core.CancellationOnlyError(err) {
		t.Fatalf("error = %v, cancellation %v", err, core.CancellationOnlyError(err))
	}
}

func TestNativeSessionWaitCancelsWhileReadinessProbeIsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cancelled := new(atomic.Bool)
		polls := 0
		probe := &readinessProbe{readiness: func(ctx context.Context) (NativeSessionReadiness, error) {
			polls++
			<-ctx.Done()
			return NativeSessionReadiness{}, ctx.Err()
		}}
		executor := newCancellableExecutor(cancelled)
		cancellation := goAsync(func() (struct{}, error) {
			time.Sleep(10 * time.Millisecond)
			cancelled.Store(true)
			return struct{}{}, nil
		})
		started := time.Now()

		_, err := WaitForNativeSession(context.Background(), probe, executor, core.HarnessKindCodex)
		if _, err := cancellation.join(); err != nil {
			t.Fatal(err)
		}

		if err == nil {
			t.Fatal("a cancelled wait succeeded")
		}
		if polls != 1 {
			t.Fatalf("polls = %d", polls)
		}
		if elapsed := time.Since(started); elapsed >= 250*time.Millisecond {
			t.Fatalf("took %v", elapsed)
		}
		if !strings.Contains(err.Error(), "operation cancelled while waiting for ACP runtime startup") || !core.CancellationOnlyError(err) {
			t.Fatalf("error = %v, cancellation %v", err, core.CancellationOnlyError(err))
		}
	})
}

type attemptOutcome int

const (
	attemptHang attemptOutcome = iota
	attemptRefuse
	attemptAccept
)

// fakeStartingWorker is a scripted stand-in for a worker that is still
// binding its control socket. It fails every connection until
// acceptsAfterAttempts, reports a recorded death once deathAfterAttempts
// attempts ran, and otherwise looks alive on the step steps names for that
// attempt.
type fakeStartingWorker struct {
	attempts              atomic.Int64
	acceptsAfterAttempts  *int
	deathAfterAttempts    *int
	vanishesAfterAttempts *int
	// stuckStep reports this same step every time: a worker that is not
	// moving.
	stuckStep *string
	// progressing reports a different step every attempt: a worker that is
	// moving.
	progressing bool
	// refusal is the sentence a refusing worker left in its exit record.
	refusal         *string
	cancelOnAttempt *atomic.Bool
	// hangs: a connect that is not yet accepted never returns, like a hello
	// to a socket nobody accepts on.
	hangs        bool
	connectDelay time.Duration
	inspections  atomic.Int64
	// steps reports the step of the same number, counting from one, once
	// that many attempts have run: a record that advances through its steps.
	steps []string
	// notStartedUntil shows no process and no record until this many
	// attempts have run: a detached launch whose worker has not started yet.
	notStartedUntil *int
	// script is what the attempts do, by start order, before hangs and
	// acceptsAfterAttempts decide the rest.
	script []attemptOutcome
	// probeHangs: a probe that never returns until it is cancelled, like an
	// `ssh` that keeps being refused before authentication.
	probeHangs bool
	// probeDelay is how long a probe takes to answer; what it sees is read
	// when it starts.
	probeDelay time.Duration
	// probeCancelled is set once a hanging probe saw its cancellation.
	probeCancelled atomic.Bool
}

func intPtr(value int) *int { return &value }

func neverAccepts() *fakeStartingWorker { return &fakeStartingWorker{} }

func acceptingAfter(attempts int) *fakeStartingWorker {
	return &fakeStartingWorker{acceptsAfterAttempts: intPtr(attempts)}
}

func (w *fakeStartingWorker) connectAttempt(ctx context.Context) (string, error) {
	if w.connectDelay > 0 {
		timer := time.NewTimer(w.connectDelay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		}
	}
	w.attempts.Add(1)
	if w.cancelOnAttempt != nil {
		w.cancelOnAttempt.Store(true)
	}
	attempt := int(w.attempts.Load())
	if attempt-1 < len(w.script) {
		switch w.script[attempt-1] {
		case attemptHang:
			<-ctx.Done()
			return "", ctx.Err()
		case attemptRefuse:
			return "", fmt.Errorf("connect attempt %d refused", attempt)
		case attemptAccept:
			return "relay", nil
		}
	}
	if w.acceptsAfterAttempts != nil && int(w.attempts.Load()) >= *w.acceptsAfterAttempts {
		return "relay", nil
	}
	if w.hangs {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return "", fmt.Errorf("connect attempt %d refused", w.attempts.Load())
}

func (w *fakeStartingWorker) inspect(ctx context.Context, cancelled *atomic.Bool) (workerstaging.WorkerProbe, error) {
	result := w.inspectNow()
	if !w.probeHangs {
		if w.probeDelay > 0 {
			time.Sleep(w.probeDelay)
		}
		return result, nil
	}
	// Like the real probe, this keeps running after the wait drops its
	// handle, and stops only when told.
	for !cancelled.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	w.probeCancelled.Store(true)
	return workerstaging.WorkerProbe{}, errors.New("the worker probe was cancelled")
}

func (w *fakeStartingWorker) inspectNow() workerstaging.WorkerProbe {
	w.inspections.Add(1)
	attempts := int(w.attempts.Load())
	if w.notStartedUntil != nil && attempts < *w.notStartedUntil {
		return workerstaging.WorkerProbe{Startup: nil, Exit: nil, Pids: []uint32{}}
	}
	exited := w.deathAfterAttempts != nil && attempts >= *w.deathAfterAttempts
	gone := w.vanishesAfterAttempts != nil && attempts >= *w.vanishesAfterAttempts
	// The history holds only the steps reached so far; a stuck worker has
	// reached all of them.
	reached := w.steps
	if w.stuckStep == nil {
		reached = w.steps[:min(max(int(w.inspections.Load()), 1), len(w.steps))]
	}
	var step *string
	switch {
	case w.stuckStep != nil:
		step = w.stuckStep
	case len(reached) > 0:
		last := reached[len(reached)-1]
		step = &last
	case w.progressing:
		progress := fmt.Sprintf("step-%d", w.inspections.Load())
		step = &progress
	}
	probe := workerstaging.WorkerProbe{Pids: []uint32{41}}
	if exited || gone {
		probe.Pids = []uint32{}
	}
	if step != nil {
		history := make([]workerstaging.WorkerStartupStep, len(reached))
		for index, reachedStep := range reached {
			history[index] = workerstaging.WorkerStartupStep{Step: reachedStep}
		}
		probe.Startup = &workerstaging.WorkerStartupRecord{Step: *step, Steps: history}
	}
	if exited {
		probe.Exit = &workerstaging.WorkerExitRecord{Reason: "durable relay open failed", Refusal: w.refusal}
	}
	return probe
}

func stringPtr(value string) *string { return &value }

func idleExecutor() core.CommandExecutor {
	return newCancellableExecutor(new(atomic.Bool))
}

// settleBubble lets the goroutines a wait abandoned (probes and attempts
// that were still running when it returned) finish before the bubble ends:
// the clock stops advancing once the bubble's main goroutine has returned,
// and tokio drops such tasks with its runtime.
func settleBubble() {
	time.Sleep(10 * time.Minute)
}

func connectFake(w *fakeStartingWorker, executor core.CommandExecutor) (string, error) {
	return connectToStartingWorker[string](context.Background(), w, executor, workerStartupConnectTimeout)
}

// Hard-won: b5e0edb9: startup gave up before a worker completed its delayed relay startup
func TestStartupConnectRetriesUntilWorkerAccepts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := acceptingAfter(4)

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if got := worker.attempts.Load(); got != 4 {
			t.Fatalf("attempts = %d", got)
		}
	})
}

// Hard-won: b5e0edb9: startup waited through its timeout after the worker had recorded death
func TestStartupConnectReportsAWorkerThatRecordedItsDeath(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := &fakeStartingWorker{deathAfterAttempts: intPtr(1)}
		started := time.Now()

		_, err := connectFake(worker, idleExecutor())
		if err == nil {
			t.Fatal("a dead worker was connected")
		}

		if got := worker.attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d", got)
		}
		if elapsed := time.Since(started); elapsed >= workerStartupConnectInterval {
			t.Fatalf("took %v", elapsed)
		}
		reported := err.Error()
		if !strings.Contains(reported, "the worker exited: durable relay open failed") {
			t.Fatal(reported)
		}
		if !strings.Contains(reported, "connect attempt 1 refused") {
			t.Fatal(reported)
		}
	})
}

// A worker that stopped on a precondition wrote a sentence for whoever
// asked. It has to reach the caller as a refusal, or a 409 with that
// sentence becomes a 500 with nothing.
func TestStartupConnectCarriesARefusingWorkersOwnSentence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		executor := idleExecutor()
		const refusalText = "the checkout still has an unknown holder"
		for _, test := range []struct {
			step           string
			steps          []string
			refusal        *string
			expectUnsealed bool
		}{
			{"checkout-quiescence", nil, stringPtr(refusalText), true},
			{"checkout-quiescence", []string{"serving"}, stringPtr(refusalText), false},
			{"login-environment", nil, stringPtr(refusalText), false},
			{"checkout-quiescence", nil, nil, false},
		} {
			worker := &fakeStartingWorker{
				deathAfterAttempts: intPtr(1),
				refusal:            test.refusal,
				stuckStep:          stringPtr(test.step),
				steps:              test.steps,
			}
			_, err := connectFake(worker, executor)
			if err == nil {
				t.Fatal("a dead worker was connected")
			}
			var unsealed UnsealedSuspendRefusal
			if got := errors.As(err, &unsealed); got != test.expectUnsealed {
				t.Fatalf("step %q: unsealed refusal = %v, want %v: %v", test.step, got, test.expectUnsealed, err)
			}
			refusal, found := core.RefusalOf(err)
			if test.refusal == nil {
				if found {
					t.Fatalf("step %q: unexpected refusal %q", test.step, refusal.Message())
				}
			} else if !found || !refusal.Equal(core.RefusalPrecondition(*test.refusal)) {
				t.Fatalf("step %q: refusal = %+v, %v", test.step, refusal, found)
			}
		}
	})
}

func TestStartupConnectStopsAsSoonAsCancellationIsObserved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		cancelled := new(atomic.Bool)
		worker := &fakeStartingWorker{cancelOnAttempt: cancelled}

		_, err := connectFake(worker, newCancellableExecutor(cancelled))
		if err == nil {
			t.Fatal("a cancelled wait connected")
		}

		if got := worker.attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d", got)
		}
		if !strings.Contains(err.Error(), "operation cancelled while connecting to the worker relay") {
			t.Fatal(err)
		}
	})
}

// A worker whose startup steps keep changing is doing work proportional
// to the session's own data, so the wait must outlast its first window
// rather than reporting a healthy worker as a failure.
// Hard-won: 9c9c8c9b: startup timed out a worker that continued making recorded progress
func TestStartupConnectWaitsPastTheFirstWindowForAWorkerThatIsProgressing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		// 100 attempts at 500ms is 50 seconds, well past the 30-second window.
		worker := acceptingAfter(100)
		worker.progressing = true
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if elapsed := time.Since(started); elapsed <= workerStartupConnectTimeout {
			t.Fatalf("the wait must have outlasted its first window, took %v", elapsed)
		}
	})
}

// A worker whose process is gone will never answer, so the wait ends at
// once and says which step it got to rather than timing out.
// Hard-won: 9c9c8c9b: startup waited for a worker process that had already vanished
func TestStartupConnectReportsAWorkerWhoseProcessVanished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := &fakeStartingWorker{
			vanishesAfterAttempts: intPtr(1),
			stuckStep:             stringPtr(core.WorkerStartupStepLoginEnvironment),
		}
		started := time.Now()

		_, err := connectFake(worker, idleExecutor())
		if err == nil {
			t.Fatal("a vanished worker was connected")
		}

		if got := worker.attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d", got)
		}
		if elapsed := time.Since(started); elapsed >= workerStartupConnectInterval {
			t.Fatalf("took %v", elapsed)
		}
		reported := err.Error()
		if !strings.Contains(reported, "the worker process is gone") {
			t.Fatal(reported)
		}
		if !strings.Contains(reported, "login-environment") {
			t.Fatal(reported)
		}
	})
}

// A worker that is alive but never leaves one step is waited for up to
// the ceiling, not failed at a per-step grace: alive on one step is slow,
// not stuck. The failure at the ceiling names the step it never left and
// that the worker was still alive.
// Hard-won: 9c9c8c9b: startup reported no progress instead of the live worker’s last recorded step
func TestStartupConnectFailsAtTheCeilingNamingTheStepALiveWorkerNeverLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := &fakeStartingWorker{stuckStep: stringPtr("review-baseline")}
		started := time.Now()

		_, err := connectFake(worker, idleExecutor())
		if err == nil {
			t.Fatal("a worker that never accepts was connected")
		}

		if elapsed := time.Since(started); elapsed != workerStartupConnectCeiling {
			t.Fatalf("a live worker must be waited for up to the ceiling, took %v", elapsed)
		}
		reported := err.Error()
		if !strings.Contains(reported, "review-baseline") {
			t.Fatal(reported)
		}
		if !strings.Contains(reported, "still alive") {
			t.Fatal(reported)
		}
		if strings.Contains(reported, "without progress") {
			t.Fatal(reported)
		}
	})
}

// aliveThenUnprobeableWorker is found alive on one step by its first
// probe and cannot be probed after that.
type aliveThenUnprobeableWorker struct {
	inspections atomic.Int64
}

func (w *aliveThenUnprobeableWorker) connectAttempt(context.Context) (string, error) {
	return "", errors.New("connect attempt refused")
}

func (w *aliveThenUnprobeableWorker) inspect(context.Context, *atomic.Bool) (workerstaging.WorkerProbe, error) {
	if w.inspections.Add(1) == 1 {
		return workerstaging.WorkerProbe{
			Pids: []uint32{41},
			Startup: &workerstaging.WorkerStartupRecord{
				Step:  "durable-relay",
				Steps: []workerstaging.WorkerStartupStep{{Step: "durable-relay"}},
			},
		}, nil
	}
	return workerstaging.WorkerProbe{}, errors.New("the worker could not be reached")
}

// A worker seen alive on a step, after which every probe fails, fails at
// the ceiling naming that step and the probe failure — not as still
// alive, which only an earlier probe saw.
func TestStartupConnectNamesTheLastStepWhenLaterProbesFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := &aliveThenUnprobeableWorker{}
		started := time.Now()

		_, err := connectToStartingWorker[string](context.Background(), worker, idleExecutor(), workerStartupConnectTimeout)
		if err == nil {
			t.Fatal("a worker that never accepts was connected")
		}

		if elapsed := time.Since(started); elapsed != workerStartupConnectCeiling {
			t.Fatalf("a live sighting must be waited for up to the ceiling, took %v", elapsed)
		}
		var failure WorkerStartupFailure
		if !errors.As(err, &failure) || !failure.OwnershipUnknown {
			t.Fatalf("missing unknown ownership: %v", err)
		}
		if !strings.Contains(failure.Error(), "unknown") {
			t.Fatalf("misleading failure: %s", failure.Error())
		}
		reported := err.Error()
		if !strings.Contains(reported, "durable-relay") {
			t.Fatal(reported)
		}
		if !strings.Contains(reported, "the worker could not be reached") {
			t.Fatal(reported)
		}
		if strings.Contains(reported, "still alive") {
			t.Fatal(reported)
		}
	})
}

// brieflyAliveWorker is seen alive with no startup record by its first
// probe and is gone, still with no record or exit, after that.
type brieflyAliveWorker struct {
	inspections atomic.Int64
}

func (w *brieflyAliveWorker) connectAttempt(context.Context) (string, error) {
	return "", errors.New("connect attempt refused")
}

func (w *brieflyAliveWorker) inspect(context.Context, *atomic.Bool) (workerstaging.WorkerProbe, error) {
	if w.inspections.Add(1) == 1 {
		return workerstaging.WorkerProbe{Pids: []uint32{41}}, nil
	}
	return workerstaging.WorkerProbe{}, nil
}

// A worker seen alive before its first startup record, then gone with
// still no record and no exit, is a failed launch: the successful probes
// that find neither process nor record restore the initial window
// instead of holding the wait to the ceiling on the first sighting.
func TestStartupConnectFailsAtTheInitialWindowWhenABrieflyAliveWorkerVanishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := &brieflyAliveWorker{}
		started := time.Now()

		_, err := connectToStartingWorker[string](context.Background(), worker, idleExecutor(), workerStartupConnectTimeout)
		if err == nil {
			t.Fatal("a vanished worker was connected")
		}

		if elapsed := time.Since(started); elapsed != workerStartupConnectTimeout {
			t.Fatalf("took %v, want the initial window, well before the %v ceiling", elapsed, workerStartupConnectCeiling)
		}
		reported := err.Error()
		if !strings.Contains(reported, "recorded no startup step") {
			t.Fatal(reported)
		}
		if strings.Contains(reported, "still alive") {
			t.Fatal(reported)
		}
	})
}

// A live worker slow on the durable-relay step under CPU saturation stays
// on that one step for 80 s while the connect attempt hangs, then binds
// and serves. The wait must succeed, not fail the worker at 60 s.
// Hard-won: #1876: a live worker slow on one startup step under CPU saturation was failed after 60 s and replaced
func TestStartupConnectWaitsForALiveWorkerSlowOnOneStartupStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := acceptingAfter(1)
		worker.connectDelay = 80 * time.Second
		worker.stuckStep = stringPtr("durable-relay")
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if elapsed := time.Since(started); elapsed != 80*time.Second {
			t.Fatalf("took %v, want the full 80 s slow step", elapsed)
		}
		if got := worker.attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d", got)
		}
	})
}

// A worker that stays on the login-environment step while its shell probe
// runs is alive, so the wait runs to the startup ceiling like any live
// worker instead of reporting a healthy, slow startup as a failure.
// Hard-won: #1452: a fixed 10s probe cap contradicted the startup ceiling,
// and raising only the cap still died at the stall grace; the probe budget
// and the startup wait must be one budget.
func TestStartupConnectOutlastsASlowLoginShellProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		// 150 attempts at 500ms is 75 seconds: past the first window,
		// well inside the startup ceiling.
		worker := acceptingAfter(150)
		worker.stuckStep = stringPtr(core.WorkerStartupStepLoginEnvironment)
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if elapsed := time.Since(started); elapsed <= workerStartupConnectTimeout {
			t.Fatalf("the wait must outlast its first window for a running probe, took %v", elapsed)
		}
	})
}

// The login probe's deadline and the startup wait's ceiling are one
// budget: the probe must always fit inside the ceiling, with slack for
// the launch itself, so a shell startup that overran reports the worker's
// own exit record instead of the wait giving up on a living worker.
func TestLoginProbeDeadlineFitsInsideTheWorkerStartupCeiling(t *testing.T) {
	if harnessinstall.LoginEnvironmentProbeTimeout+60*time.Second > core.NativeSessionStartupTimeout {
		t.Fatalf("login probe budget %d plus 60s launch slack must fit the %d startup ceiling",
			int(harnessinstall.LoginEnvironmentProbeTimeout/time.Second), int(core.NativeSessionStartupTimeout/time.Second))
	}
}

// Hard-won: #1853: an attempt started at the deadline was still pending when
// the final probe settled, so the failure named a timeout instead of the last
// refused attempt.
func TestStartupConnectGivesUpWithTheLastErrorAfterTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := neverAccepts()
		started := time.Now()

		_, err := connectFake(worker, idleExecutor())
		if err == nil {
			t.Fatal("a worker that never accepts was connected")
		}

		if attempts := worker.attempts.Load(); attempts <= 1 {
			t.Fatalf("%d attempts", attempts)
		}
		if elapsed := time.Since(started); elapsed < workerStartupConnectTimeout {
			t.Fatalf("took %v", elapsed)
		}
		reported := err.Error()
		if want := fmt.Sprintf("connect attempt %d refused", worker.attempts.Load()); !strings.Contains(reported, want) {
			t.Fatalf("%q not in %s", want, reported)
		}
	})
}

// The failure behind #1192: the worker's socket accepts a connection into
// its backlog but nobody answers the hello, so the attempt never returns.
// The wait probes progress while retaining the attempt until it answers.
// Hard-won: da519db5: one hanging relay attempt hid later worker progress and caused a false timeout
func TestStartupConnectExtendsPastAHangingAttemptWhileTheRecordAdvances(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		// One slow attempt spans repeated progress probes and the first
		// window, with the worker alive throughout.
		worker := acceptingAfter(1)
		worker.connectDelay = 75 * time.Second
		worker.progressing = true
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if elapsed := time.Since(started); elapsed <= workerStartupConnectTimeout {
			t.Fatalf("the wait must have outlasted its first window, took %v", elapsed)
		}
	})
}

// The #1192 hang itself: an attempt made before the worker accepted is
// never answered. Once the record shows "serving", a fresh attempt must
// connect instead of the wait sitting on the old one until the ceiling.
// Hard-won: ee2e05027: an attempt hanging from before "serving" was kept until the ceiling
func TestStartupConnectReplacesAnAttemptThatHangsFromBeforeServing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := acceptingAfter(2)
		worker.hangs = true
		worker.steps = []string{"start", "durable-relay", "bind-socket", "serving", "harness-resolve"}
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if got := worker.attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d", got)
		}
		if elapsed := time.Since(started); elapsed >= workerStartupConnectTimeout {
			t.Fatalf("took %v", elapsed)
		}
	})
}

// The attempt that hung from before "serving" is not the only one that can
// go unanswered: the extra attempt started at "serving" can fail, and a
// later one must still be allowed while the first is pending.
// Hard-won: 2c66b7651: a hanging attempt blocked every later attempt once the extra attempt at "serving" had failed
func TestStartupConnectRetriesBesideAHungAttemptAfterTheServingAttemptFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := neverAccepts()
		worker.script = []attemptOutcome{attemptHang, attemptRefuse, attemptAccept}
		worker.steps = []string{"start", "serving", "harness-resolve"}
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if got := worker.attempts.Load(); got != 3 {
			t.Fatalf("attempts = %d", got)
		}
		if elapsed := time.Since(started); elapsed >= workerStartupConnectTimeout {
			t.Fatalf("took %v", elapsed)
		}
	})
}

// An attempt that hangs after "serving" was already observed is replaced
// one probe later, not at the ceiling, and a replacement that also hangs
// is replaced in turn.
// Hard-won: 2c66b7651: an attempt hanging after "serving" was observed held the wait until the ceiling
func TestStartupConnectReplacesAttemptsThatHangAfterServingWasObserved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := neverAccepts()
		worker.script = []attemptOutcome{attemptHang, attemptHang, attemptAccept}
		worker.steps = []string{"serving"}
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if got := worker.attempts.Load(); got != 3 {
			t.Fatalf("attempts = %d", got)
		}
		if elapsed := time.Since(started); elapsed > 2*workerStartupProbeInterval+workerStartupConnectInterval {
			t.Fatalf("took %v", elapsed)
		}
	})
}

// A worker that is not yet accepting keeps its slow attempt alone: a
// completed probe is no evidence that the attempt is stuck.
func TestStartupConnectAddsNoAttemptBesideAPendingOneBeforeServing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := acceptingAfter(1)
		worker.connectDelay = 20 * time.Second
		worker.progressing = true

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if got := worker.attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d", got)
		}
	})
}

// A probe against a target that keeps refusing never returns on its own.
// It must not hide a connection that finished, and it is cancelled when
// the wait ends.
// Hard-won: 5cb64e019: a probe retrying SSH refusals blocked the wait from taking a finished connection
func TestStartupConnectReturnsARelayWhileAProbeNeverReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := acceptingAfter(1)
		worker.probeHangs = true
		worker.connectDelay = 5 * time.Second
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if elapsed := time.Since(started); elapsed != 5*time.Second {
			t.Fatalf("took %v", elapsed)
		}
		time.Sleep(100 * time.Millisecond)
		if !worker.probeCancelled.Load() {
			t.Fatal("the probe was left running")
		}
	})
}

// With no connection to take, a probe that never returns holds the wait
// only until the ceiling, not forever, and is cancelled then.
// Hard-won: 5cb64e019: a probe retrying SSH refusals blocked the wait past every deadline
func TestStartupConnectFailsAtTheCeilingWhileAProbeNeverReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := neverAccepts()
		worker.probeHangs = true
		started := time.Now()

		_, err := connectFake(worker, idleExecutor())
		if err == nil {
			t.Fatal("a worker that never accepts was connected")
		}

		if elapsed := time.Since(started); elapsed != workerStartupConnectCeiling {
			t.Fatalf("took %v, want %v", elapsed, workerStartupConnectCeiling)
		}
		reported := err.Error()
		if !strings.Contains(reported, "connect attempt") {
			t.Fatal(reported)
		}
		if !strings.Contains(reported, "did not accept a connection") {
			t.Fatal(reported)
		}
		time.Sleep(100 * time.Millisecond)
		if !worker.probeCancelled.Load() {
			t.Fatal("the probe was left running")
		}
	})
}

// The first record appears in a probe that is still running when the
// first window closes. Its answer extends the wait, so the slow worker
// that was making progress is not reported as one that was not.
func TestStartupConnectExtendsOnProgressFoundByAProbeRunningAtTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		// The first attempt fails at once, which starts the first probe. With
		// 10 s probes and a 3 s gap they begin at 0 s, 13 s and 26 s. The
		// attempts then fail every 0.5 s until the 81st at about 40 s. The
		// record appears with attempt 50, at about 24.5 s, so only the probe
		// that starts at 26 s sees it, and it answers at 36 s, after the 30 s
		// deadline.
		worker := acceptingAfter(81)
		worker.probeDelay = 10 * time.Second
		worker.notStartedUntil = intPtr(50)
		worker.progressing = true
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if elapsed := time.Since(started); elapsed <= workerStartupConnectTimeout {
			t.Fatalf("took %v", elapsed)
		}
	})
}

// The record appears after the last regular probe and before the
// deadline, with no probe running when the deadline comes. A final probe
// must see it, so the wait is extended instead of failing on stale state.
// Hard-won: 681fc64d1: the wait failed at the deadline on the last sampled state, without looking again
func TestStartupConnectTakesAFinalProbeAtTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		// Attempts fail every 0.5 s and instant probes run every 3 s, the last
		// regular one at 27 s. The record appears with attempt 58, at about
		// 28.5 s; the worker accepts with attempt 90, at about 44.5 s.
		worker := acceptingAfter(90)
		worker.notStartedUntil = intPtr(58)
		worker.progressing = true
		started := time.Now()

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if elapsed := time.Since(started); elapsed <= workerStartupConnectTimeout {
			t.Fatalf("took %v", elapsed)
		}
	})
}

// Hard-won: ee2e05027: probing before connecting consumed the previous worker's death record
func TestStartupConnectTriesConnectionBeforeReadingOldDeathRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := acceptingAfter(1)
		worker.deathAfterAttempts = intPtr(0)

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if got := worker.inspections.Load(); got != 0 {
			t.Fatalf("inspections = %d", got)
		}
	})
}

// blockingStartingProbe connects after 4 s and blocks 2 s in its probe, as a
// probe that holds its thread does.
type blockingStartingProbe struct{}

func (blockingStartingProbe) connectAttempt(ctx context.Context) (string, error) {
	timer := time.NewTimer(4 * time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
		return "relay", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// inspect: the first probe starts after 3 s. The connection completes at 4 s
// while this probe blocks, and the deadline is 4.5 s.
func (blockingStartingProbe) inspect(context.Context, *atomic.Bool) (workerstaging.WorkerProbe, error) {
	time.Sleep(2 * time.Second)
	return workerstaging.WorkerProbe{Startup: nil, Exit: nil, Pids: []uint32{41}}, nil
}

// Hard-won: ee2e05027: a synchronous startup probe stopped polling an otherwise successful connection
func TestStartupConnectCompletesDuringABlockingProbePastTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		relay, err := connectToStartingWorker[string](context.Background(), blockingStartingProbe{}, idleExecutor(), 4500*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
	})
}

// Hard-won: da519db5: its per-attempt cut-off cancelled every connection slower than one probe interval
func TestStartupConnectPreservesSlowAttemptAfterServing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := acceptingAfter(1)
		worker.steps = []string{"start", "bind-socket", "serving", "acp-session-open"}
		worker.stuckStep = stringPtr("acp-session-open")
		worker.connectDelay = 70 * time.Second

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
		if got := worker.attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d", got)
		}
	})
}

// A hang after serving waits to the ceiling and names the last step,
// preserving the fact that the worker had already started accepting.
// Hard-won: da519db5: hanging relay attempts hid the last recorded startup step in the failure
func TestStartupConnectNamesTheLastRecordedStepWhenAnAttemptHangsAfterServing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := neverAccepts()
		worker.hangs = true
		worker.steps = []string{"start", "bind-socket", "serving", "harness-resolve"}
		started := time.Now()

		_, err := connectFake(worker, idleExecutor())
		if err == nil {
			t.Fatal("a worker that never accepts was connected")
		}

		if elapsed := time.Since(started); elapsed != workerStartupConnectCeiling {
			t.Fatalf("an accepting worker must be waited for up to the ceiling, took %v", elapsed)
		}
		reported := err.Error()
		if !strings.Contains(reported, "harness-resolve") {
			t.Fatal(reported)
		}
		if !strings.Contains(reported, "accepting connections") {
			t.Fatal(reported)
		}
		if strings.Contains(reported, "never published") {
			t.Fatal(reported)
		}
		if strings.Contains(reported, "no startup step") {
			t.Fatal(reported)
		}
		if !strings.Contains(reported, "still pending") {
			t.Fatal(reported)
		}
	})
}

// A detached launch returns before the worker's own process exists. On a
// loaded machine the first probes can find no process and no record, which
// is a worker that has not started yet, not one that died.
// Hard-won: 5578e1b4: startup treated a worker that had not begun reporting as immediately dead
func TestStartupConnectWaitsForAWorkerThatHasNotStartedYet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := acceptingAfter(6)
		worker.notStartedUntil = intPtr(4)
		worker.progressing = true

		relay, err := connectFake(worker, idleExecutor())
		if err != nil {
			t.Fatal(err)
		}

		if relay != "relay" {
			t.Fatalf("relay = %q", relay)
		}
	})
}

// A worker that never shows up at all is still reported, at the deadline,
// as one that recorded nothing.
func TestStartupConnectReportsAWorkerThatNeverStartedAtTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := neverAccepts()
		worker.notStartedUntil = intPtr(math.MaxInt)
		started := time.Now()

		_, err := connectFake(worker, idleExecutor())
		if err == nil {
			t.Fatal("a worker that never started was connected")
		}

		if elapsed := time.Since(started); elapsed < workerStartupConnectTimeout {
			t.Fatalf("took %v", elapsed)
		}
		if reported := err.Error(); !strings.Contains(reported, "it recorded no startup step") {
			t.Fatal(reported)
		}
	})
}

func TestLegacyReadinessPollingBacksOffWithABoundedCancellationPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls []time.Time
		probe := &readinessProbe{
			protocol: 57,
			readiness: func(context.Context) (NativeSessionReadiness, error) {
				polls = append(polls, time.Now())
				if len(polls) == 5 {
					return NativeSessionReadiness{Kind: NativeSessionReadinessKindReady, SessionID: "ready"}, nil
				}
				return readinessOf(NativeSessionReadinessKindWaiting), nil
			},
		}
		executor := newCancellableExecutor(new(atomic.Bool))
		if _, err := WaitForNativeSession(context.Background(), probe, executor, core.HarnessKindCodex); err != nil {
			t.Fatal(err)
		}
		var delays []int64
		for index := 1; index < len(polls); index++ {
			delays = append(delays, polls[index].Sub(polls[index-1]).Milliseconds())
		}
		if want := []int64{100, 200, 400, 500}; !reflect.DeepEqual(delays, want) {
			t.Fatalf("delays = %v, want %v", delays, want)
		}
	})
}

// readinessPeerState is the operational state a duplex worker serves: a
// fresh relay's, preparing its harness.
func readinessPeerState(t *testing.T) core.RelayOperationalState {
	t.Helper()
	relay, err := worker.DurableRelayOpen(t.TempDir(), SessionID, "test")
	if err != nil {
		t.Fatal(err)
	}
	// The state is all the test needs. A relay left open keeps relay.db open,
	// and Windows cannot then remove the test's directory.
	defer relay.Shutdown()
	state := relay.OperationalState()
	state.HarnessPreparation = core.HarnessPreparationPreparing{Step: "prepare", SinceMs: 0}
	return state
}

// readinessPeerReply writes one ok response for request to the duplex peer.
func readinessPeerReply(conn net.Conn, request core.RelayRequestEnvelope, payload core.RelayResponsePayload) error {
	frame, err := core.SerdeJSON(core.RelayResponseEnvelope{
		RequestID:       request.RequestID,
		ProtocolVersion: request.ProtocolVersion,
		Body:            core.RelayResponseBodyOk{Payload: payload},
	})
	if err != nil {
		return err
	}
	_, err = conn.Write(append(frame, '\n'))
	return err
}

// readinessPeerRequest reads one request frame from the duplex client.
func readinessPeerRequest(reader *bufio.Reader) (core.RelayRequestEnvelope, error) {
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return core.RelayRequestEnvelope{}, err
	}
	var request core.RelayRequestEnvelope
	if err := json.Unmarshal(line, &request); err != nil {
		return core.RelayRequestEnvelope{}, err
	}
	return request, nil
}

func TestReadinessChangeWaitUsesExactProbeDigestAndAbandonsOnCancel(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%v", cancel), func(t *testing.T) {
			state := readinessPeerState(t)
			expectedDigest, err := core.RelayStateDigest(&state)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				controller, workerEnd := net.Pipe()
				client := duplexRelayClient(controller, SessionID)
				defer client.Close()
				cancelled := new(atomic.Bool)
				release := make(chan struct{})
				peer := goAsync(func() (struct{}, error) {
					defer workerEnd.Close()
					reader := bufio.NewReader(workerEnd)
					for i := range 3 {
						request, err := readinessPeerRequest(reader)
						if err != nil {
							return struct{}{}, err
						}
						var payload core.RelayResponsePayload
						if i == 1 {
							wait, ok := request.Request.(core.RelayRequestWaitForChange)
							if !ok {
								return struct{}{}, fmt.Errorf("expected wait, got %#v", request.Request)
							}
							if wait.AfterOrdinal != state.LatestOrdinal {
								return struct{}{}, fmt.Errorf("after ordinal %d, want %d", wait.AfterOrdinal, state.LatestOrdinal)
							}
							if wait.StateDigest == nil || *wait.StateDigest != expectedDigest {
								return struct{}{}, fmt.Errorf("state digest %v, want %s", wait.StateDigest, expectedDigest)
							}
							if cancel {
								cancelled.Store(true)
								<-release
								return struct{}{}, nil
							}
							payload = core.RelayResponsePayloadChangeObserved{
								LatestOrdinal: state.LatestOrdinal,
								StateDigest:   expectedDigest,
							}
						} else {
							if _, ok := request.Request.(core.RelayRequestStatus); !ok {
								return struct{}{}, fmt.Errorf("expected status, got %#v", request.Request)
							}
							status := state
							if i == 0 {
								status.HarnessPreparation = core.HarnessPreparationPreparing{Step: "prepare", SinceMs: 0}
							} else {
								status.Execution = core.RelayExecutionStateClosed
							}
							// Digest must describe exactly the state sent in the first status.
							payload = core.RelayResponsePayloadStatus{State: status}
						}
						if err := readinessPeerReply(workerEnd, request, payload); err != nil {
							return struct{}{}, err
						}
					}
					return struct{}{}, nil
				})
				executor := newCancellableExecutor(cancelled)
				_, err := WaitForNativeSession(context.Background(), client, executor, core.HarnessKindCodex)
				if err == nil {
					t.Fatal("the wait succeeded")
				}
				if cancel {
					if _, err := client.Status(context.Background()); err == nil {
						t.Fatal("the abandoned connection answered a status request")
					}
					close(release)
				}
				if _, err := peer.join(); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestReadinessQueueOnlyWakeDisablesChangeWaitAndBacksOff(t *testing.T) {
	state := readinessPeerState(t)
	digest, err := core.RelayStateDigest(&state)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		controller, workerEnd := net.Pipe()
		client := duplexRelayClient(controller, SessionID)
		defer client.Close()
		peer := goAsync(func() (struct{}, error) {
			defer workerEnd.Close()
			reader := bufio.NewReader(workerEnd)
			var polls []time.Time
			waits := 0
			for {
				request, err := readinessPeerRequest(reader)
				if err != nil {
					return struct{}{}, err
				}
				var payload core.RelayResponsePayload
				switch typed := request.Request.(type) {
				case core.RelayRequestStatus:
					polls = append(polls, time.Now())
					status := state
					if len(polls) == 5 {
						status.Execution = core.RelayExecutionStateClosed
						status.HarnessPreparation = nil
					}
					payload = core.RelayResponsePayloadStatus{State: status}
				case core.RelayRequestWaitForChange:
					waits++
					if typed.AfterOrdinal != state.LatestOrdinal {
						return struct{}{}, fmt.Errorf("after ordinal %d, want %d", typed.AfterOrdinal, state.LatestOrdinal)
					}
					if typed.StateDigest == nil || *typed.StateDigest != digest {
						return struct{}{}, fmt.Errorf("state digest %v, want %s", typed.StateDigest, digest)
					}
					payload = core.RelayResponsePayloadChangeObserved{
						LatestOrdinal:        state.LatestOrdinal,
						StateDigest:          digest,
						SubagentQueueChanged: true,
					}
				default:
					return struct{}{}, fmt.Errorf("unexpected request %#v", request.Request)
				}
				if err := readinessPeerReply(workerEnd, request, payload); err != nil {
					return struct{}{}, err
				}
				if len(polls) == 5 {
					break
				}
			}
			if waits != 1 {
				return struct{}{}, fmt.Errorf("waits = %d: readiness cannot drain the queue, so stop issuing waits", waits)
			}
			var delays []int64
			for index := 1; index < len(polls); index++ {
				delays = append(delays, polls[index].Sub(polls[index-1]).Milliseconds())
			}
			if want := []int64{100, 200, 400, 500}; !reflect.DeepEqual(delays, want) {
				return struct{}{}, fmt.Errorf("delays = %v, want %v", delays, want)
			}
			return struct{}{}, nil
		})
		executor := newCancellableExecutor(new(atomic.Bool))
		_, err := WaitForNativeSession(context.Background(), client, executor, core.HarnessKindCodex)
		if err == nil || !strings.Contains(err.Error(), "stopped before starting") {
			t.Fatalf("error = %v", err)
		}
		if _, err := peer.join(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestReadinessDoesNotTreatExitAsDeadWhileWorkerHoldsRoot(t *testing.T) {
	probe := workerstaging.WorkerProbe{Pids: []uint32{12}, Holder: "held", Exit: &workerstaging.WorkerExitRecord{Reason: "old exit"}}
	if result := verdict(&probe); result.Hopeless {
		t.Fatalf("live worker treated as dead: %+v", result)
	}
}

type windowsLaunchBeforeLock struct{ stale *workerstaging.WorkerProbe }

func (windowsLaunchBeforeLock) connectAttempt(context.Context) (string, error) {
	return "", errors.New("not yet listening")
}
func (w windowsLaunchBeforeLock) inspect(context.Context, *atomic.Bool) (workerstaging.WorkerProbe, error) {
	if w.stale != nil {
		return *w.stale, nil
	}
	probe := workerstaging.WorkerProbe{Holder: "free", Pids: []uint32{}, Startup: &workerstaging.WorkerStartupRecord{LaunchID: "old", Step: "old"}, Exit: &workerstaging.WorkerExitRecord{LaunchID: "old", Reason: "previous launch"}}
	probe.KeepLaunchEvidence("new")
	return probe, nil
}
func TestWindowsReadinessDoesNotRetryFromPreviousLaunchRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		_, err := connectToStartingWorker[string](context.Background(), windowsLaunchBeforeLock{}, idleExecutor(), workerStartupConnectTimeout)
		var failure WorkerStartupFailure
		if !errors.As(err, &failure) || !failure.OwnershipUnknown || !strings.Contains(err.Error(), "cannot tell this launch's records") {
			t.Fatalf("unsafe readiness result: %v", err)
		}
	})
}

type windowsDelayedStart struct{ inspected atomic.Bool }

func (w *windowsDelayedStart) connectAttempt(context.Context) (string, error) {
	if w.inspected.Load() {
		return "connected", nil
	}
	return "", errors.New("launch has not locked yet")
}
func (w *windowsDelayedStart) inspect(context.Context, *atomic.Bool) (workerstaging.WorkerProbe, error) {
	w.inspected.Store(true)
	probe := workerstaging.WorkerProbe{Holder: "free", Pids: []uint32{}, Startup: &workerstaging.WorkerStartupRecord{LaunchID: "old", Step: "old"}, Exit: &workerstaging.WorkerExitRecord{LaunchID: "old", Reason: "previous launch"}}
	probe.KeepLaunchEvidence("new")
	return probe, nil
}
func TestWindowsDelayedLaunchStillConnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		worker := &windowsDelayedStart{}
		result, err := connectToStartingWorker[string](context.Background(), worker, idleExecutor(), workerStartupConnectTimeout)
		if err != nil || result != "connected" || !worker.inspected.Load() {
			t.Fatalf("result=%q inspected=%v err=%v", result, worker.inspected.Load(), err)
		}
	})
}

func TestLegacyWindowsFreeRootEvidenceIsDiagnostic(t *testing.T) {
	probe := workerstaging.WorkerProbe{Holder: "free", Startup: &workerstaging.WorkerStartupRecord{Step: "old"}, Exit: &workerstaging.WorkerExitRecord{Reason: "old exit"}}
	if got := verdict(&probe); got.Hopeless {
		t.Fatalf("legacy records ended wait: %+v", got)
	}
	for _, record := range []struct {
		name    string
		startup *workerstaging.WorkerStartupRecord
	}{
		{"serving", &workerstaging.WorkerStartupRecord{Step: "serving"}},
		{"pre-socket failure", &workerstaging.WorkerStartupRecord{Step: "working-directory"}},
	} {
		t.Run(record.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer settleBubble()
				stale := workerstaging.WorkerProbe{Holder: "free", Startup: record.startup, Exit: &workerstaging.WorkerExitRecord{Reason: "old exit"}}
				started := time.Now()
				_, err := connectToStartingWorker[string](context.Background(), windowsLaunchBeforeLock{stale: &stale}, idleExecutor(), workerStartupConnectTimeout)
				var failure WorkerStartupFailure
				if !errors.As(err, &failure) || !failure.OwnershipUnknown || failure.ReachedSocket {
					t.Fatalf("unsafe readiness result: %+v, %v", failure, err)
				}
				if elapsed := time.Since(started); elapsed != workerStartupConnectTimeout {
					t.Fatalf("stale records changed wait: %v", elapsed)
				}
			})
		})
	}
	probe.Startup.LaunchID = "current"
	probe.Exit.LaunchID = "current"
	if got := verdict(&probe); !got.Hopeless {
		t.Fatalf("fenced exit ignored: %+v", got)
	}
}

type legacyWindowsDelayedStart struct{ inspected atomic.Bool }

func (w *legacyWindowsDelayedStart) connectAttempt(context.Context) (string, error) {
	if w.inspected.Load() {
		return "connected", nil
	}
	return "", errors.New("launch has not locked yet")
}
func (w *legacyWindowsDelayedStart) inspect(context.Context, *atomic.Bool) (workerstaging.WorkerProbe, error) {
	w.inspected.Store(true)
	return workerstaging.WorkerProbe{Holder: "free", Startup: &workerstaging.WorkerStartupRecord{Step: "old"}, Exit: &workerstaging.WorkerExitRecord{Reason: "old exit"}}, nil
}
func TestLegacyWindowsDelayedLaunchStillConnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defer settleBubble()
		w := &legacyWindowsDelayedStart{}
		result, err := connectToStartingWorker[string](context.Background(), w, idleExecutor(), workerStartupConnectTimeout)
		if err != nil || result != "connected" {
			t.Fatalf("result=%q err=%v", result, err)
		}
	})
}
