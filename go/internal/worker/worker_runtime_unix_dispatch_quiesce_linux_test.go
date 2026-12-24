// Port of the Linux quiescence tests of mj-worker/src/worker_runtime/unix/dispatch.rs
// startup_tests. Each runs in child processes of the test binary, as the Rust
// tests run current_exe: they make the process a subreaper and accept
// suspend requests. Linux only: a subreaper is Linux's, and a Windows worker
// does not suspend (#1795).

//go:build linux

package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// quiesceLinuxWorker is the worker root a quiescence test runs in: owned,
// with a suspend signal and an acceptance for "operation".
func quiesceLinuxWorker(t *testing.T, temp string) *SuspendSignal {
	t.Helper()
	relayTestsOwnOrphans(t)
	owner, err := WorkerRootOwnerAcquire(temp)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Release)
	RecordStartupStep(temp, "test")
	signal, err := InstallSuspendSignal(temp)
	if err != nil || signal == nil {
		t.Fatalf("suspend signal: %v, %v", signal, err)
	}
	if err := core.WorkerSuspendWrite(temp, core.WorkerSuspendAccepted, core.SuspendCapture{
		Operation: "operation", Checkout: temp, ChildSessions: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	return signal
}

func quiesceRequestFor(temp string, cut core.RelayCursor) core.RelayRequestRequestQuiesce {
	return core.RelayRequestRequestQuiesce{
		Operation: "operation", Checkout: temp, ChildSessions: []string{},
		BarrierCommandID: "barrier-1", Expected: cut,
	}
}

func TestQuiescenceReturnsTheRequestWhenACPExitsFirst(t *testing.T) {
	mode, inChild := quiesceChildModes(t, "TestQuiescenceReturnsTheRequestWhenACPExitsFirst",
		"MJ_TEST_QUIESCE_ACP_EXIT_CHILD", "success", "partial")
	if !inChild {
		return
	}
	temp := t.TempDir()
	partial := mode == "partial"
	if partial {
		marker := filepath.Join(temp, "test-fail-after-suspend-publication")
		if err := os.WriteFile(marker, []byte("fail"), 0o666); err != nil {
			t.Fatal(err)
		}
		previous := suspendPublicationAfterWrite
		suspendPublicationAfterWrite = func(root string) error {
			if _, err := os.Stat(filepath.Join(root, "test-fail-after-suspend-publication")); err == nil {
				return errors.New("injected post-publication failure")
			}
			return nil
		}
		defer func() { suspendPublicationAfterWrite = previous }()
	}
	signal := quiesceLinuxWorker(t, temp)
	durable, err := openRelay(t, temp, "quiesce-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	events, received := newRuntimeEventChannel(4)
	wakes := newDispatchWakeChannel()
	commands := newCommandChannel(1)
	shells := NewUserShellRegistry(temp, map[string]string{}, events)
	quiesce := newQuiesceQueue()
	acpExited := newCancellationToken()
	reply := newQuiesceReply()
	// A mutation of an aborted caller is still running on a blocking thread.
	guard := relay.mutationGate.tryEnter()
	if guard == nil {
		t.Fatal("the mutation gate refused an admission")
	}
	blockingGuard := guard.clone()
	started, release := make(chan struct{}), make(chan struct{})
	go func() {
		defer blockingGuard.release()
		close(started)
		<-release
	}()
	<-started
	guard.release()
	if err := quiesce.send(&quiesceRequest{request: quiesceRequestFor(temp, cut), reply: reply}); err != nil {
		t.Fatal(err)
	}
	ctx, abort := context.WithCancel(context.Background())
	defer abort()
	eventTask := core.Spawn(func() coordinatorResult {
		accepted, err := runRelayCoordinatorWithQuiesce(ctx, relay, received, wakes, commands, shells,
			&taskMonitors{}, nil, nil, nil, nil, nil, quiesce, acpExited)
		return coordinatorResult{accepted: accepted, err: err}
	})
	select {
	case <-reply.receive():
		t.Fatal("the quiescence was answered while a mutation was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	var answer quiesceAnswer
	select {
	case answer = <-reply.receive():
	case <-time.After(5 * time.Second):
		t.Fatal("the quiescence was never answered")
	}
	defer releaseQuiesceReply(answer.guard)
	// The ACP task exits with success.
	finished := make(chan coordinatorResult, 1)
	go func() {
		accepted, err := awaitCoordinatorAfterACP(relay, abort, eventTask, acpExited, nil)
		finished <- coordinatorResult{accepted: accepted, err: err}
	}()
	var result coordinatorResult
	select {
	case result = <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the coordinator never ended after the ACP runtime exited")
	}
	if result.err != nil || result.accepted == nil {
		t.Fatalf("the coordinator ended with %v, %v; want the accepted request", result.accepted, result.err)
	}
	if result.accepted.Operation != "operation" {
		t.Fatalf("accepted %q", result.accepted.Operation)
	}
	if relay.mutationGate.tryEnter() != nil {
		t.Fatal("the mutation gate is still open after the quiescence")
	}
	if partial {
		if _, failed := answer.body.(core.RelayResponseBodyError); !failed {
			t.Fatalf("a publication that failed after it was durable answered %#v", answer.body)
		}
	} else if ok, isOk := answer.body.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("answer %#v", answer.body)
	} else if _, accepted := ok.Payload.(core.RelayResponsePayloadQuiesceAccepted); !accepted {
		t.Fatalf("answer %#v", ok.Payload)
	}
	waitContext, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	woken, err := signal.wait(waitContext)
	if err != nil {
		t.Fatalf("the worker was never woken for the durable request: %v", err)
	}
	if woken.Operation != result.accepted.Operation {
		t.Fatalf("woken for %q, accepted %q", woken.Operation, result.accepted.Operation)
	}
}

func TestQuiescenceCompletesUnderContinuousPassiveOutputAndResumesSendersOnRefusal(t *testing.T) {
	mode, inChild := quiesceChildModes(t, "TestQuiescenceCompletesUnderContinuousPassiveOutputAndResumesSendersOnRefusal",
		"MJ_TEST_QUIESCE_PASSIVE_FLOOD", "accepted", "refused", "mutation")
	if !inChild {
		return
	}
	temp := t.TempDir()
	quiesceLinuxWorker(t, temp)
	durable, err := openRelay(t, temp, "quiesce-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	events, received := newRuntimeEventChannel(4)
	wakes := newDispatchWakeChannel()
	commands := newCommandChannel(1)
	shells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(newRuntimeEventQueue(1)))
	quiesce := newQuiesceQueue()
	acpExited := newCancellationToken()
	ctx, abort := context.WithCancel(context.Background())
	defer abort()
	spawnCoordinator := func() *core.JoinHandle[coordinatorResult] {
		return core.Spawn(func() coordinatorResult {
			accepted, err := runRelayCoordinatorWithQuiesce(ctx, relay, received, wakes, commands, shells,
				&taskMonitors{}, nil, nil, nil, nil, nil, quiesce, acpExited)
			return coordinatorResult{accepted: accepted, err: err}
		})
	}
	request := func() *quiesceReply {
		reply := newQuiesceReply()
		if err := quiesce.send(&quiesceRequest{request: quiesceRequestFor(temp, cut), reply: reply}); err != nil {
			t.Fatal(err)
		}
		return reply
	}
	awaitAnswer := func(reply *quiesceReply, message string) quiesceAnswer {
		t.Helper()
		select {
		case answer := <-reply.receive():
			return answer
		case <-time.After(5 * time.Second):
			t.Fatal(message)
			return quiesceAnswer{}
		}
	}
	awaitDraining := func(message string) {
		t.Helper()
		limit := time.After(5 * time.Second)
		for {
			received.gate.mu.Lock()
			draining := received.gate.draining
			received.gate.mu.Unlock()
			if draining {
				return
			}
			select {
			case <-limit:
				t.Fatal(message)
			case <-time.After(time.Millisecond):
			}
		}
	}
	switch mode {
	case "accepted":
		// Flood both TrySend (like user_shell live output) and async Send with
		// passive updates that leave the checkpoint cut valid.
		var flood sync.WaitGroup
		flood.Add(2)
		go func() {
			defer flood.Done()
			for {
				err := events.TrySend(core.RuntimeEventNotice{Message: "passive-try"})
				if err != nil && !errors.Is(err, async.ErrChannelFull) {
					return
				}
				time.Sleep(0)
			}
		}()
		go func() {
			defer flood.Done()
			for events.Send(context.Background(), core.RuntimeEventWarning{Message: "passive"}) == nil {
				time.Sleep(0)
			}
		}()
		coordinator := spawnCoordinator()
		answer := awaitAnswer(request(), "bounded drain must accept under continuous passive output")
		defer releaseQuiesceReply(answer.guard)
		if ok, isOk := answer.body.(core.RelayResponseBodyOk); !isOk {
			t.Fatalf("answer %#v", answer.body)
		} else if _, accepted := ok.Payload.(core.RelayResponsePayloadQuiesceAccepted); !accepted {
			t.Fatalf("answer %#v", ok.Payload)
		}
		accepted, err := awaitCoordinatorAfterACP(relay, abort, coordinator, acpExited, nil)
		if err != nil || accepted == nil || accepted.Operation != "operation" {
			t.Fatalf("the coordinator ended with %v, %v", accepted, err)
		}
		done := make(chan struct{})
		go func() { flood.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the flooding senders never stopped after the cut was accepted")
		}
	case "refused":
		// Queue a passive event followed by a cut-spoiling event, hold an
		// unsent permit so the drain loop pauses admission, and prove a newly
		// waiting async sender resumes cleanly once the cut is refused.
		if err := events.Send(context.Background(), core.RuntimeEventWarning{Message: "passive"}); err != nil {
			t.Fatal(err)
		}
		held, err := events.Reserve(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		coordinator := spawnCoordinator()
		reply := request()
		awaitDraining("coordinator must pause new admissions while draining")
		if err := events.TrySend(core.RuntimeEventWarning{Message: "dropped-while-draining"}); !errors.Is(err, async.ErrChannelFull) {
			t.Fatalf("a send while draining: %v, want the full channel", err)
		}
		waiting := make(chan error, 1)
		go func() {
			waiting <- events.Send(context.Background(), core.RuntimeEventWarning{Message: "after-refusal"})
		}()
		held.Send(quiesceSessionStarted())
		answer := awaitAnswer(reply, "the quiescence was never answered")
		defer releaseQuiesceReply(answer.guard)
		if !quiesceInvalidState(answer.body) {
			t.Fatalf("answer %#v", answer.body)
		}
		select {
		case err := <-waiting:
			if err != nil {
				t.Fatalf("paused async sender failed after refusal: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("paused async sender must resume after refusal")
		}
		if err := events.TrySend(core.RuntimeEventWarning{Message: "try-send-resumed"}); err != nil {
			t.Fatal(err)
		}
		abort()
		_, _ = coordinator.Join(context.Background())
	default:
		// mutation: holding a mutation guard while emitting a runtime event
		// must never deadlock even when quiescence had paused admission.
		held, err := events.Reserve(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		coordinator := spawnCoordinator()
		reply := request()
		awaitDraining("coordinator must pause new admissions while draining")
		mutation := relay.mutationGate.tryEnter()
		if mutation == nil {
			t.Fatal("the mutation gate refused an admission")
		}
		mutated := make(chan error, 1)
		go func() {
			defer mutation.release()
			err := events.Send(context.Background(), core.RuntimeEventTerminalStarted{
				TerminalID: "term-1", Command: "true", StartedAtMs: 1,
			})
			RelayWriteValue(relay, func(guard *DurableRelay) struct{} {
				if err := guard.spoilCheckpointCut(); err != nil {
					t.Error(err)
				}
				return struct{}{}
			})
			mutated <- err
		}()
		held.Release()
		select {
		case err := <-mutated:
			if err != nil {
				t.Fatalf("sending under a mutation guard failed: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mutation guard holder sending an event must not deadlock")
		}
		answer := awaitAnswer(reply, "the quiescence was never answered")
		defer releaseQuiesceReply(answer.guard)
		if !quiesceInvalidState(answer.body) {
			t.Fatalf("answer %#v", answer.body)
		}
		abort()
		_, _ = coordinator.Join(context.Background())
	}
}
