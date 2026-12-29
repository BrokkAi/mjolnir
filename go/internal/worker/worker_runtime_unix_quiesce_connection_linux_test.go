// Port of the Linux quiescence tests of mj-worker/src/worker_runtime/unix.rs
// preparation_tests. Each runs in a child process of the test binary, as the
// Rust tests run current_exe: they make the process a subreaper and accept
// suspend requests. Linux only: a subreaper is Linux's, and a Windows worker
// does not suspend (#1795).

//go:build linux

package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// quiesceCancelFlag is a preparation cancel that records it was called.
func quiesceCancelFlag() (cancel context.CancelFunc, cancelled func() bool) {
	var called atomic.Bool
	return func() { called.Store(true) }, called.Load
}

// quiesceStopsWaiting reports whether wait is still blocked after limit; the
// wait is cancelled either way, as Rust drops the timed-out future.
func quiesceStopsWaiting(limit time.Duration, wait func(context.Context) (core.SuspendRequest, error)) bool {
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = wait(ctx)
	}()
	select {
	case <-finished:
		cancel()
		return false
	case <-time.After(limit):
		cancel()
		<-finished
		return true
	}
}

func TestQuiescenceDoesNotWaitForDaemonRoutedSubagentReply(t *testing.T) {
	if _, inChild := quiesceChildModes(t, "TestQuiescenceDoesNotWaitForDaemonRoutedSubagentReply",
		"MJ_TEST_QUIESCE_SUBAGENT_WAIT", "1"); !inChild {
		return
	}
	root := t.TempDir()
	quiesceLinuxWorker(t, root)
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	presence := openDaemonPresenceWithGrace(root, 2*time.Second)
	connection := presence.connect()
	presence.queueDrained(connection.ConnectionID())
	endpoint, err := subagentsOpenEndpoint(root, relay, nil, nil, false, presence)
	if err != nil {
		t.Fatal(err)
	}
	socket, err := subagentsServe(nil, root, endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Release()
	subagent, err := core.ConnectUnixStream(filepath.Join(root, SubagentSocket))
	if err != nil {
		t.Fatal(err)
	}
	defer subagent.Close()
	frame, err := json.Marshal(core.SubagentToolRequest{
		RequestID:   "daemon-wait-request",
		CreatedAtMs: 1,
		Action:      core.SubagentToolActionListAgents{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := subagent.Write(append(frame, '\n')); err != nil {
		t.Fatal(err)
	}
	// The request is queued once the handler has persisted it, but the handler
	// still holds its mutation admission, and releasing it spoils the live
	// checkpoint cut on the relay writer. Take the cut only after that, as the
	// gate's own accounting says the mutation is over; a cut taken earlier is
	// rightly refused as spoiled.
	deadline := time.Now().Add(5 * time.Second)
	for {
		queued, _ := endpoint.snapshot()
		relay.mutationGate.mu.Lock()
		idle := relay.mutationGate.inFlight == 0
		relay.mutationGate.mu.Unlock()
		if len(queued) > 0 && idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the request never reached the daemon queue")
		}
		time.Sleep(time.Millisecond)
	}
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	preparation := async.NewWatchCell(preparationSnapshot{state: core.HarnessPreparationPreparing{Step: "test", SinceMs: 0}})
	cancel, cancelled := quiesceCancelFlag()
	server := preparationStartControlServer(t, root, relay, newDispatchWakeChannel(), preparation, cancel)
	answer := server.request(t, "quiesce", quiesceTestRequest(root, "barrier-1", cut))
	if ok, isOk := answer.Body.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("%#v", answer.Body)
	} else if _, accepted := ok.Payload.(core.RelayResponsePayloadQuiesceAccepted); !accepted {
		t.Fatalf("%#v", ok.Payload)
	}
	if !cancelled() {
		t.Fatal("the preparation was not cancelled")
	}
	if queued, _ := endpoint.snapshot(); len(queued) != 1 {
		t.Fatalf("%d queued requests", len(queued))
	}
	connection.Close()
	if err := subagent.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(subagent).ReadString('\n')
	if line != "" || err == nil {
		t.Fatalf("unavailable handling must be rejected after quiescence: %q, %v", line, err)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the sub-agent socket stayed open: %v", err)
	}
	if queued, _ := endpoint.snapshot(); len(queued) != 1 {
		t.Fatalf("the quiesced queue must not be withdrawn: %d queued", len(queued))
	}
}

func TestQuiescencePreparationWaitsForCancelledBlockingMutation(t *testing.T) {
	if _, inChild := quiesceChildModes(t, "TestQuiescencePreparationWaitsForCancelledBlockingMutation",
		"MJ_TEST_PREPARATION_MUTATION_GATE", "1"); !inChild {
		return
	}
	root := t.TempDir()
	quiesceLinuxWorker(t, root)
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	release := make(chan error, 2)
	block := &projectMemoryIoBlock{started: make(chan struct{}, 1), release: release}
	memory := newProjectMemoryEndpoint(nil)
	memory.ioBlock = block
	runtime := defaultConnectionRuntime()
	runtime.projectMemory = memory
	mutation := quiesceServe(t, relay, runtime)
	if _, err := mutation.client.Write(quiesceFrame("blocked-mutation", core.RelayRequestProjectMemoryTransfer{
		Action: core.ProjectMemoryTransferActionCommitUpload{TransferID: 1},
	})); err != nil {
		t.Fatal(err)
	}
	runtimeRelayNotified(t, block.started, "the project memory mutation to start")
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	// The caller is aborted; its blocking mutation is still running. Rust's
	// abort drops the connection's future at once. Here the connection task
	// is cancelled but still awaits an admitted write (see
	// runSerializedProjectMemoryIO), so it is not joined until the mutation
	// is released: the gate is held by the same blocking mutation either way.
	mutation.abort()
	preparation := async.NewWatchCell(preparationSnapshot{state: core.HarnessPreparationPreparing{Step: "test", SinceMs: 0}})
	cancel, cancelled := quiesceCancelFlag()
	server := preparationStartControlServer(t, root, relay, newDispatchWakeChannel(), preparation, cancel)
	requested := make(chan quiesceExchanged, 1)
	go func() {
		response, err := quiesceRoundTrip(server.conn, server.reader, quiesceFrame("quiesce", quiesceTestRequest(root, "barrier-1", cut)))
		requested <- quiesceExchanged{response, err}
	}()
	select {
	case <-requested:
		t.Fatal("the quiescence was answered while a mutation was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	if cancelled() {
		t.Fatal("the preparation was cancelled for a refused quiescence")
	}
	release <- nil
	answer := quiesceWithin(t, 5*time.Second, requested, "the quiescence answer")
	if answer.err != nil {
		t.Fatal(answer.err)
	}
	if !quiesceInvalidState(answer.response.Body) {
		t.Fatalf("a cut spoiled by the mutation was accepted: %#v", answer.response.Body)
	}
	if cancelled() {
		t.Fatal("the preparation was cancelled for a refused quiescence")
	}
	if guard := relay.mutationGate.tryEnter(); guard == nil {
		t.Fatal("the mutation gate stayed closed")
	} else {
		guard.release()
	}
	quiesceNeverSuspendRequest(t, root)
}

func TestQuiescenceDisconnectedClientCannotPublishAfterWriterQueue(t *testing.T) {
	if _, inChild := quiesceChildModes(t, "TestQuiescenceDisconnectedClientCannotPublishAfterWriterQueue",
		"MJ_TEST_QUIESCE_WRITER_DISCONNECT", "1"); !inChild {
		return
	}
	root := t.TempDir()
	quiesceLinuxWorker(t, root)
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	started, release := make(chan struct{}), make(chan struct{})
	relay.WriteDetached(func(*DurableRelay) {
		close(started)
		<-release
	})
	<-started
	cancel, cancelled := quiesceCancelFlag()
	runtime := defaultConnectionRuntime()
	runtime.preparationCancel = cancel
	connection := quiesceServe(t, relay, runtime)
	if _, err := connection.client.Write(quiesceFrame("quiesce", quiesceTestRequest(root, "barrier-1", cut))); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	connection.client.Close()
	if err := quiesceJoined(t, 2*time.Second, connection.task, "the connection"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if RelayReadValue(relay, func(guard *DurableRelay) bool { return guard.isQuiesced() }) {
		t.Fatal("a disconnected client quiesced the relay")
	}
	quiesceNeverSuspendRequest(t, root)
	if cancelled() {
		t.Fatal("the preparation was cancelled for a disconnected client")
	}
}

func TestQuiescenceBackpressuredReplyReleasesShutdown(t *testing.T) {
	if _, inChild := quiesceChildModes(t, "TestQuiescenceBackpressuredReplyReleasesShutdown",
		"MJ_TEST_QUIESCE_BACKPRESSURE_CHILD", "1"); !inChild {
		return
	}
	root := t.TempDir()
	quiesceLinuxWorker(t, root)
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	client, server := runtimeUnixStreamPair(t)
	// Fill the server's send buffer, so the reply cannot be written.
	filler := make([]byte, 65536)
	filled := 0
	for {
		if err := server.SetWriteDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		written, err := server.Write(filler)
		filled += written
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
		if err != nil {
			t.Fatalf("fill socket: %v", err)
		}
	}
	if err := server.SetWriteDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if filled <= 65536 {
		t.Fatalf("only %d bytes filled the socket", filled)
	}
	connection := quiesceServeOn(t, relay, defaultConnectionRuntime(), client, server)
	if _, err := client.Write(quiesceFrame("quiesce", quiesceTestRequest(root, "barrier-1", cut))); err != nil {
		t.Fatal(err)
	}
	accepted, cancelWait := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelWait()
	if request := relay.quiesceShutdown.waitForAccepted(accepted); request.Operation == "" {
		t.Fatal("the quiescence was never accepted")
	}
	delivered, cancelDelivery := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelDelivery()
	relay.quiesceShutdown.waitUntilRepliesDelivered(delivered)
	if delivered.Err() != nil {
		t.Fatal("the unwritable reply still holds the shutdown")
	}
	if relay.quiesceShutdown.acceptedRequest() == nil {
		t.Fatal("no request was accepted")
	}
	if err := quiesceJoined(t, 2*time.Second, connection.task, "the connection"); err != nil {
		t.Fatal(err)
	}
}

func TestQuiescenceSocketDeliversReplyBeforeShutdownInBothPaths(t *testing.T) {
	mode, inChild := quiesceChildModes(t, "TestQuiescenceSocketDeliversReplyBeforeShutdownInBothPaths",
		"MJ_TEST_QUIESCE_SOCKET_REPLY_CHILD", "preparation", "running")
	if !inChild {
		return
	}
	root := t.TempDir()
	quiesceLinuxWorker(t, root)
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	quiesce := newQuiesceQueue()
	commands := newCommandChannel(1)
	var coordinator *core.JoinHandle[coordinatorResult]
	snapshot := preparationSnapshot{}
	if mode == "running" {
		events, received := newRuntimeEventChannel(4)
		wakes := newDispatchWakeChannel()
		shells := NewUserShellRegistry(root, map[string]string{}, events)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		coordinator = core.Spawn(func() coordinatorResult {
			accepted, err := runRelayCoordinatorWithQuiesce(ctx, relay, received, wakes, commands, shells,
				&taskMonitors{}, nil, nil, nil, nil, nil, quiesce, newCancellationToken())
			return coordinatorResult{accepted: accepted, err: err}
		})
		snapshot = preparationSnapshot{
			state: core.HarnessPreparationStarted{},
			services: &preparedConnectionServices{
				commands: commands,
				reviewer: &reviewCapture{
					SessionID:             "test",
					Cwd:                   root,
					AdditionalDirectories: []string{},
					PrimaryRelay:          relay,
				},
				quiesce: quiesce,
			},
		}
	}
	runtime := defaultConnectionRuntime()
	runtime.preparation = async.NewWatchCell(snapshot)
	connection := quiesceServe(t, relay, runtime)
	shutdown := relay.quiesceShutdown
	teardown := core.Spawn(func() struct{} {
		shutdown.waitForAccepted(context.Background())
		connection.abort()
		return struct{}{}
	})
	answer, err := connection.exchange("quiesce", quiesceTestRequest(root, "barrier-1", cut))
	if err != nil {
		t.Fatal(err)
	}
	if ok, isOk := answer.Body.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("%#v", answer.Body)
	} else if _, accepted := ok.Payload.(core.RelayResponsePayloadQuiesceAccepted); !accepted {
		t.Fatalf("%#v", ok.Payload)
	}
	delivered, cancelDelivery := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelDelivery()
	relay.quiesceShutdown.waitUntilRepliesDelivered(delivered)
	if relay.quiesceShutdown.acceptedRequest() == nil {
		t.Fatal("no request was accepted")
	}
	if coordinator != nil {
		result, err := coordinator.Join(context.Background())
		if err != nil || result.err != nil || result.accepted == nil {
			t.Fatalf("the coordinator ended with %#v, %v", result, err)
		}
	}
	if _, err := teardown.Join(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The abort ended the connection: it did not finish by itself.
	select {
	case <-connection.task.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the connection outlived its abort")
	}
	result, err := connection.task.Join(context.Background())
	if err != nil || !errors.Is(result, context.Canceled) {
		t.Fatalf("the connection ended with %v, %v; want it cancelled", result, err)
	}
}

func TestQuiescenceSignalShutdownWaitsForReplyAndFinishesAcceptedStop(t *testing.T) {
	mode, inChild := quiesceChildModes(t, "TestQuiescenceSignalShutdownWaitsForReplyAndFinishesAcceptedStop",
		"MJ_TEST_QUIESCE_SIGNAL_SHUTDOWN", "accepted", "empty")
	if !inChild {
		return
	}
	relayTestsOwnOrphans(t)
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	if err := os.Mkdir(checkout, 0o777); err != nil {
		t.Fatal(err)
	}
	relay := preparationTestRelay(t, root)
	relay.suspendProgress = newSuspendProgressPublisher(root, nil)
	defer relay.suspendProgress.close()
	accepted := mode == "accepted"
	var guard *quiesceReplyGuard
	if accepted {
		relay.monitorReapers.Add(1)
		guard = relay.quiesceShutdown.tryBeginReply()
		if guard == nil {
			t.Fatal("a fresh shutdown refused a reply")
		}
		if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, core.SuspendCapture{
			Operation: "signal-stop", Checkout: checkout, ChildSessions: []string{},
		}); err != nil {
			t.Fatal(err)
		}
		relay.quiesceShutdown.recordAccepted(core.SuspendRequest{
			Operation:     "signal-stop",
			Worker:        core.WorkerIdentity{Pid: uint32(os.Getpid()), Start: 1},
			Checkout:      checkout,
			ChildSessions: []string{},
		})
	}
	// The client task never ends by itself.
	clients, abortClients := context.WithCancel(context.Background())
	clientDone := make(chan struct{})
	go func() {
		<-clients.Done()
		close(clientDone)
	}()
	shutdown := core.Spawn(func() error {
		return finishSignalShutdownOf(relay, abortClients, clientDone, root, "test-isolated-signal-session", nil, nil)
	})
	if accepted {
		select {
		case <-shutdown.Done():
			t.Fatal("the shutdown finished with a reply still owed")
		case <-time.After(50 * time.Millisecond):
		}
		guard.release()
		// An unresolved monitor writer must be visible without granting
		// permission to checkpoint.
		select {
		case <-shutdown.Done():
			t.Fatal("shutdown overtook a monitor writer")
		case <-time.After(workerStopKillWait + time.Second):
		}
		progress, found, err := core.WorkerSuspendRead[core.SuspendProgress](root, core.WorkerSuspendProgress)
		if err != nil || !found || progress.Operation != "signal-stop" || !progress.WaitingForWriters {
			t.Errorf("pending writer progress: %+v found=%v err=%v", progress, found, err)
		}
		if _, found, err := core.WorkerSuspendRead[core.SuspendReceipt](root, core.WorkerSuspendReceipt); err != nil || found {
			t.Errorf("receipt while writer still active: found=%v err=%v", found, err)
		}
		relay.monitorReapers.Done()
	}
	select {
	case <-shutdown.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the shutdown did not finish")
	}
	if result, err := shutdown.Join(context.Background()); err != nil || result != nil {
		t.Fatalf("the shutdown ended with %v, %v", result, err)
	}
	receipt, found, err := core.WorkerSuspendRead[core.SuspendReceipt](root, core.WorkerSuspendReceipt)
	if err != nil {
		t.Fatal(err)
	}
	if found != accepted {
		t.Fatalf("receipt found = %v, want %v", found, accepted)
	}
	if found {
		if receipt.Operation != "signal-stop" {
			t.Fatalf("receipt operation %q", receipt.Operation)
		}
		if receipt.Error != nil {
			t.Fatalf("receipt error %q", *receipt.Error)
		}
	}
}

func TestQuiescenceReplyGuardsHoldPollingShutdownAndDoNotSignalSelf(t *testing.T) {
	if _, inChild := quiesceChildModes(t, "TestQuiescenceReplyGuardsHoldPollingShutdownAndDoNotSignalSelf",
		"MJ_TEST_QUIESCE_REPLY_GUARD_CHILD", "1"); !inChild {
		return
	}
	relayTestsOwnOrphans(t)
	root := t.TempDir()
	owner, err := WorkerRootOwnerAcquire(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Release)
	RecordStartupStep(root, "test")
	slot, err := InstallSuspendSignal(root)
	if err != nil || slot == nil {
		t.Fatalf("suspend signal: %v, %v", slot, err)
	}
	observed := make(chan os.Signal, 1)
	signal.Notify(observed, syscall.SIGUSR1)
	defer signal.Stop(observed)
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, core.SuspendCapture{
		Operation: "op", Checkout: root, ChildSessions: []string{"borrower"},
	}); err != nil {
		t.Fatal(err)
	}
	shutdown := &quiesceShutdown{}
	guard := shutdown.tryBeginReply()
	if guard == nil {
		t.Fatal("a fresh shutdown refused a reply")
	}
	request, err := requestQuiescenceOnHost(root, core.RelayRequestRequestQuiesce{
		Operation: "op", Checkout: root, ChildSessions: []string{"borrower"}, IdleFor: core.MovePurposeManual,
	}, func(bool) {})
	if err != nil || request == nil {
		t.Fatalf("request: %v, %v", request, err)
	}
	if !request.ParentFirst || len(request.ChildSessions) != 1 {
		t.Fatalf("idle Move must stop the parent first and retain the full checkpoint scope: %#v", request)
	}
	shutdown.recordAccepted(*request)
	select {
	case <-observed:
		t.Fatal("the worker signalled itself")
	case <-time.After(100 * time.Millisecond):
	}
	if !quiesceStopsWaiting(50*time.Millisecond, func(ctx context.Context) (core.SuspendRequest, error) {
		return waitForSuspendBeforeHarness(ctx, slot, shutdown)
	}) {
		t.Fatal("the wait before the harness ended with a reply still owed")
	}
	if !quiesceStopsWaiting(50*time.Millisecond, func(ctx context.Context) (core.SuspendRequest, error) {
		return waitForExternalSuspend(ctx, slot, shutdown)
	}) {
		t.Fatal("the wait for an external suspend ended with a reply still owed")
	}
	guard.release()
	woken, err := waitForSuspendBeforeHarness(context.Background(), slot, shutdown)
	if err != nil || woken.Operation != "op" {
		t.Fatalf("woken for %#v, %v", woken, err)
	}
	if !quiesceStopsWaiting(100*time.Millisecond, func(ctx context.Context) (core.SuspendRequest, error) {
		return waitForExternalSuspend(ctx, slot, shutdown)
	}) {
		t.Fatal("the request that already stopped the worker woke it again")
	}
}

func TestQuiescenceAcceptsALiveCutAndWakesItsWorker(t *testing.T) {
	mode, inChild := quiesceChildModes(t, "TestQuiescenceAcceptsALiveCutAndWakesItsWorker",
		"MJ_TEST_CUT_CHECKED_QUIESCE_CHILD", "success", "partial", "preparation")
	if !inChild {
		return
	}
	root := t.TempDir()
	partial := mode == "partial"
	if partial {
		if err := os.WriteFile(filepath.Join(root, "test-fail-after-suspend-publication"), []byte("fail"), 0o666); err != nil {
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
	suspend := quiesceLinuxWorker(t, root)
	relay, err := openRelay(t, root, "quiesce-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(relay.Shutdown)
	cut := readyCheckpoint(relay, "barrier-1")
	update := func() acpschema.SessionUpdate {
		var update acpschema.SessionUpdate
		if err := json.Unmarshal([]byte(`{"sessionUpdate": "session_info_update", "title": "quiesce held title"}`), &update); err != nil {
			t.Fatal(err)
		}
		return update
	}
	if _, err := relay.RecordSessionUpdate(update()); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationWarning{Message: "quiesce held warning"}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationNativeAgent{
		Event: core.NativeAgentEventUpdate{SessionID: "child", Update: update()},
	}); err != nil {
		t.Fatal(err)
	}
	if got := relay.OperationalState().LatestOrdinal; got != cut.Ordinal {
		t.Fatalf("latest ordinal %d, cut %d", got, cut.Ordinal)
	}
	events, receiver := newRuntimeEventChannel(4)
	request := quiesceTestRequest(root, "barrier-1", cut)
	attempt := func() quiesceAttempt {
		return tryAcceptQuiesce(relay, receiver.gate, &quiesceMutationGate{}, request)
	}
	gateQuiesced := func() bool {
		receiver.gate.mu.Lock()
		defer receiver.gate.mu.Unlock()
		return receiver.gate.quiesced
	}
	refused := func(what string, got quiesceAttempt) {
		t.Helper()
		if _, isError := got.answer.(core.RelayResponseBodyError); !isError || got.accepted != nil || got.drainMore {
			t.Fatalf("%s: %#v", what, got)
		}
		if relay.isQuiesced() {
			t.Fatalf("%s: the relay is quiesced", what)
		}
		if gateQuiesced() {
			t.Fatalf("%s: the event gate is quiesced", what)
		}
	}
	// Reject stale or unrelated scopes without fencing the event gate.
	acceptedPath := filepath.Join(root, core.WorkerSuspendAccepted)
	if err := os.Remove(acceptedPath); err != nil {
		t.Fatal(err)
	}
	type scope struct {
		operation string
		checkout  string
		children  []string
		present   bool
	}
	for _, candidate := range []scope{
		{},
		{"other", root, []string{}, true},
		{"operation", filepath.Join(root, "other"), []string{}, true},
		{"operation", root, []string{"unrelated"}, true},
	} {
		if candidate.present {
			if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, core.SuspendCapture{
				Operation: candidate.operation, Checkout: candidate.checkout, ChildSessions: candidate.children,
			}); err != nil {
				t.Fatal(err)
			}
		}
		refused("scope refusal", attempt())
		quiesceNeverSuspendRequest(t, root)
	}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, core.SuspendCapture{
		Operation: "operation", Checkout: root, ChildSessions: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	identity, found, err := core.WorkerSuspendRead[core.WorkerIdentity](root, core.WorkerSuspendCapability)
	if err != nil || !found {
		t.Fatalf("worker identity: %v, %v", found, err)
	}
	requestPath := filepath.Join(root, core.WorkerSuspendRequest)
	for _, stale := range []struct {
		checkout string
		children []string
	}{
		{filepath.Join(root, "wrong"), []string{}},
		{root, []string{"wrong"}},
	} {
		if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, core.SuspendRequest{
			Operation: "operation", Worker: identity, Checkout: stale.checkout, ChildSessions: stale.children,
		}); err != nil {
			t.Fatal(err)
		}
		fenced := false
		if _, err := requestWithGate(root, "operation", root, []string{}, checkedMove, func(value bool) { fenced = value }); err == nil {
			t.Fatal("a stale request was accepted")
		}
		if fenced {
			t.Fatal("a stale request fenced the gate")
		}
		refused("stale request", attempt())
	}
	if err := os.Remove(requestPath); err != nil {
		t.Fatal(err)
	}
	if mode == "success" {
		if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, core.SuspendRequest{
			Operation: "operation", Worker: identity, Checkout: root, ChildSessions: []string{},
		}); err != nil {
			t.Fatal(err)
		}
	}
	var answer core.RelayResponseBody
	var stop *core.SuspendRequest
	if mode == "preparation" {
		answer, stop = acceptQuiesce(relay, request, func(bool) {})
	} else {
		accepted := attempt()
		if accepted.drainMore {
			t.Fatalf("an empty gate must accept the request: %#v", accepted)
		}
		answer, stop = accepted.answer, accepted.accepted
	}
	if partial {
		if _, isError := answer.(core.RelayResponseBodyError); !isError {
			t.Fatalf("answer %#v", answer)
		}
	} else if ok, isOk := answer.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("answer %#v", answer)
	} else if _, accepted := ok.Payload.(core.RelayResponsePayloadQuiesceAccepted); !accepted {
		t.Fatalf("answer %#v", ok.Payload)
	}
	if stop == nil {
		t.Fatal("no stop request was returned")
	}
	ordinal := relay.OperationalState().LatestOrdinal
	mailbox := core.RelayRequestSubmitPeerMailbox{
		CommandID: "mailbox-new",
		Event: core.MailboxEvent{
			Key: "new", Source: "test", Wake: false, CreatedAtMs: 0,
			Body: core.MailboxEventBodyPlainText{Text: "message"},
		},
		AfterEventKeys: []string{},
	}
	operation := "new-operation"
	for _, rejected := range []core.RelayRequest{
		core.RelayRequestSubmit{CommandID: "new-prompt", Command: core.RelayCommandPrompt{Prompt: preparationPrompt("new work")}},
		mailbox,
		core.RelayRequestReserveIdle{CommandID: "new-reservation"},
		core.RelayRequestReserveSuspendIdle{CommandID: "new-suspend-reservation"},
		core.RelayRequestUpdateCommandRetention{OperationID: &operation, CommandIds: []string{}, ReconcileLegacy: false},
		core.RelayRequestDrainMailbox{HookEvent: "PostToolUse"},
		core.RelayRequestAckMailbox{LeaseID: "lease"},
		core.RelayRequestInstallPromptContext{Text: "new context"},
	} {
		response := relay.Handle(relayRequest("reject-work", rejected))
		if !quiesceInvalidState(response.Body) {
			t.Fatalf("%T answered %#v", rejected, response.Body)
		}
	}
	status := relay.Handle(relayRequest("inspect", core.RelayRequestStatus{}))
	if ok, isOk := status.Body.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("status answered %#v", status.Body)
	} else if _, isStatus := ok.Payload.(core.RelayResponsePayloadStatus); !isStatus {
		t.Fatalf("status answered %#v", ok.Payload)
	}
	if class := quiescedRequestClass(core.RelayRequestAcknowledge{ThroughOrdinal: cut.Ordinal, ThroughDigest: cut.Digest}); class != quiescedRequestInspect {
		t.Fatalf("an acknowledgement is class %v", class)
	}
	acknowledged := relay.Handle(relayRequest("acknowledge", core.RelayRequestAcknowledge{
		ThroughOrdinal: 0, ThroughDigest: core.RelayEventGenesisDigest,
	}))
	if ok, isOk := acknowledged.Body.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("acknowledge answered %#v", acknowledged.Body)
	} else if _, isAcknowledged := ok.Payload.(core.RelayResponsePayloadAcknowledged); !isAcknowledged {
		t.Fatalf("acknowledge answered %#v", ok.Payload)
	}
	retry := relay.Handle(relayRequest("retry-barrier", core.RelayRequestSubmit{
		CommandID: "barrier-1", Command: core.RelayCommandBeginCheckpoint{},
	}))
	if ok, isOk := retry.Body.(core.RelayResponseBodyOk); !isOk {
		t.Fatalf("the barrier retry answered %#v", retry.Body)
	} else if _, isAccepted := ok.Payload.(core.RelayResponsePayloadAccepted); !isAccepted {
		t.Fatalf("the barrier retry answered %#v", ok.Payload)
	}
	if got := relay.OperationalState().LatestOrdinal; got != ordinal {
		t.Fatalf("latest ordinal moved from %d to %d", ordinal, got)
	}
	if mode == "preparation" {
		other := request
		other.Operation = "other-operation"
		if body, _ := acceptQuiesce(relay, other, func(bool) {}); !quiesceInvalidState(body) {
			t.Fatalf("another operation was accepted: %#v", body)
		}
		body, _ := acceptQuiesce(relay, request, func(bool) {})
		if ok, isOk := body.(core.RelayResponseBodyOk); !isOk {
			t.Fatalf("the retry answered %#v", body)
		} else if _, accepted := ok.Payload.(core.RelayResponsePayloadQuiesceAccepted); !accepted {
			t.Fatalf("the retry answered %#v", ok.Payload)
		}
		durable, found, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
		if err != nil || !found || durable.Operation != "operation" {
			t.Fatalf("durable request %#v, %v, %v", durable, found, err)
		}
	}
	if mode != "preparation" {
		sendContext, cancelSend := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelSend()
		if err := events.Send(sendContext, core.RuntimeEventWarning{Message: "after quiescence"}); err == nil {
			t.Fatal("an event was admitted after the quiescence")
		}
	}
	waitContext, stopWaiting := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopWaiting()
	woken, err := suspend.wait(waitContext)
	if err != nil {
		t.Fatalf("the worker was never woken: %v", err)
	}
	if woken.Operation != "operation" || woken.Worker.Pid != uint32(os.Getpid()) {
		t.Fatalf("woken for %#v", woken)
	}
	if err := relay.flushForCleanShutdown(); err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	reopened, err := openRelay(t, root, "quiesce-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Shutdown)
	recorded, err := reopened.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(recorded)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	if !strings.Contains(text, "quiesce held warning") {
		t.Fatal("the held warning was not journaled")
	}
	if count := strings.Count(text, "quiesce held title"); count != 2 {
		t.Fatalf("the held title was journaled %d times, want 2", count)
	}
}
