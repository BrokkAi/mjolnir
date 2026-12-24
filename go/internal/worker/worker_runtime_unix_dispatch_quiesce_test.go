// Port of the quiescence tests of mj-worker/src/worker_runtime/unix/dispatch.rs:
// its mcode_restart_tests and the quiescence tests of startup_tests.

//go:build unix || windows

package worker

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	acp "github.com/BrokkAi/acp-go"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// quiesceChildModes re-runs the calling test in a child process of the test
// binary once per mode, as the Rust tests run current_exe with --exact. In
// the child it reports the mode the child runs.
func quiesceChildModes(t *testing.T, test, marker string, modes ...string) (mode string, inChild bool) {
	t.Helper()
	if mode := os.Getenv(marker); mode != "" {
		return mode, true
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range modes {
		command := exec.Command(executable, "-test.run=^"+test+"$", "-test.v")
		command.Env = append(os.Environ(), marker+"="+mode)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", mode, err, output)
		}
	}
	return "", false
}

// quiesceInvalidState is whether body is the InvalidState refusal.
func quiesceInvalidState(body core.RelayResponseBody) bool {
	failure, ok := body.(core.RelayResponseBodyError)
	return ok && failure.Error.Code == core.RelayErrorCodeInvalidState
}

func quiesceSessionStarted() core.RuntimeEvent {
	return core.RuntimeEventSessionStarted{NativeSessionID: "native"}
}

// Hard-won: #1751: a retry could enter the bridge before its failed turn was retired.
func TestPromptCompletionClosesAdmissionBeforeQueuedPromptCanDispatch(t *testing.T) {
	relay, err := openRelay(t, t.TempDir(), "mcode-restart", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	relay.setAcpReady(true)
	relay.SetTurnVerdictHarness(core.HarnessKindMcode)
	first := prompt("work")
	submitRelay(relay, "first-0001", first)
	if _, err := relay.ClaimPendingCommands(true); err != nil {
		t.Fatal(err)
	}
	submitRelay(relay, "second-0002", prompt("next"))
	relay.operatorAway.restartAfterPrompt("first-0001")
	inFlight := map[string]core.RelayCommand{"first-0001": first}
	configuration := sessionConfigurationReady
	busy := core.TurnDiagnosticFromACP(core.HarnessKindMcode, &acp.RPCError{
		Code: rpcCodeInternalError, Message: "Internal error",
		Data: json.RawMessage(`{"code":"local_session_busy","retryable":true,"reason":"turn-wait-timeout"}`),
	})
	if _, err := recordRuntimeEventWithStartupLocked(relay, inFlight, core.RuntimeEventPromptFinished{
		RequestID: "first-0001", StopReason: "error", Diagnostic: &busy,
	}, &configuration, nil, nil); err != nil {
		t.Fatal(err)
	}
	if relay.isAcpReady() {
		t.Fatal("the relay is still ACP-ready after the stale turn")
	}
	if configuration.isReady() {
		t.Fatal("the session is still configured after the stale turn")
	}
	claimed, err := relay.ClaimPendingCommands(configuration.isReady())
	if err != nil || len(claimed) != 0 {
		t.Fatalf("a queued prompt dispatched into the old bridge: %v, %v", claimed, err)
	}
	if _, err := recordRuntimeEventWithStartupLocked(relay, inFlight, core.RuntimeEventSessionConfigured{
		ConfigOptions: []acpschema.SessionConfigOption{},
	}, &configuration, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !relay.isAcpReady() {
		t.Fatal("the relay is not ACP-ready after the fresh bridge configured")
	}
	claimed, err = relay.ClaimPendingCommands(true)
	if err != nil || len(claimed) == 0 || claimed[0].CommandID != "second-0002" {
		t.Fatalf("claimed %v, %v; want the queued prompt", claimed, err)
	}
}

func TestQuiescenceACPExitDrainsEventsDespiteLiveShellSender(t *testing.T) {
	temp := t.TempDir()
	durable, err := openRelay(t, temp, "quiesce-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	events, received := newRuntimeEventChannel(4)
	startupSubmit(t, relay, "prompt-command", core.RelayCommandPrompt{Prompt: startupTextPrompt("hello")})
	send := func(event core.RuntimeEvent) {
		t.Helper()
		if err := events.Send(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	send(quiesceSessionStarted())
	send(core.RuntimeEventSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
	shells := NewUserShellRegistry(temp, map[string]string{}, events)
	wakes := newDispatchWakeChannel()
	commands := newCommandChannel(1)
	acpExited := newCancellationToken()
	ctx, abort := context.WithCancel(context.Background())
	defer abort()
	coordinator := core.Spawn(func() coordinatorResult {
		accepted, err := runRelayCoordinatorWithQuiesce(ctx, relay, received, wakes, commands, shells,
			&taskMonitors{}, nil, nil, nil, nil, nil, nil, acpExited)
		return coordinatorResult{accepted: accepted, err: err}
	})
	select {
	case <-commands.rx.Ready():
		command, _, _ := commands.rx.TryRecv()
		if prompt, ok := command.(CommandRequestPrompt); !ok || prompt.RequestID != "prompt-command" {
			t.Fatalf("dispatched %#v", command)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the prompt was never dispatched")
	}
	send(core.RuntimeEventWarning{Message: "last ACP event"})
	// The ACP task failed before it reported Stopped.
	type outcome struct {
		accepted *core.SuspendRequest
		err      error
	}
	finished := make(chan outcome, 1)
	go func() {
		accepted, err := awaitCoordinatorAfterACP(relay, abort, coordinator, acpExited, nil)
		finished <- outcome{accepted, err}
	}()
	select {
	case result := <-finished:
		if result.err != nil || result.accepted != nil {
			t.Fatalf("the coordinator ended with %v, %v", result.accepted, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the coordinator never ended after the ACP runtime exited")
	}
	recorded, interrupted := false, false
	relay.Read(func(guard *DurableRelay) {
		replayed, err := guard.EventsAfter(0, core.RelayEventGenesisDigest)
		if err != nil {
			t.Error(err)
			return
		}
		for _, event := range replayed {
			switch observation := event.Observation.(type) {
			case core.RelayObservationWarning:
				recorded = recorded || observation.Message == "last ACP event"
			case core.RelayObservationCommandInterrupted:
				interrupted = interrupted || (observation.CommandID == "prompt-command" &&
					observation.Reason != nil && *observation.Reason == core.OutcomeReasonRuntimeFailure &&
					observation.Message == "ACP runtime stopped before the command completed" &&
					observation.Words != nil && observation.Words.English() == observation.Message)
			default:
			}
		}
	})
	if !recorded {
		t.Fatal("the last ACP event was not recorded")
	}
	if !interrupted {
		t.Fatal("the dispatched prompt must be interrupted on ACP exit")
	}
}

func TestQuiescenceDrainsAnEventAdmittedAfterTheInitialDrain(t *testing.T) {
	temp := t.TempDir()
	durable, err := openRelay(t, temp, "quiesce-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	sender, events := newRuntimeEventChannel(4)
	if events.len() != 0 {
		t.Fatal("a new channel is not empty")
	}
	if err := sender.Send(context.Background(), quiesceSessionStarted()); err != nil {
		t.Fatal(err)
	}
	request := core.RelayRequestRequestQuiesce{
		Operation: "operation", Checkout: temp, ChildSessions: []string{},
		BarrierCommandID: "barrier-1", Expected: cut,
	}
	gate := events.gate
	decision := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, gate, &quiesceMutationGate{}, request)
	})
	if !decision.drainMore {
		t.Fatalf("an admitted event must be drained first: %#v", decision)
	}
	event, ok := events.tryRecv()
	if !ok {
		t.Fatal("the admitted event is not queued")
	}
	shellEvents := newRuntimeEventQueue(1)
	shells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(shellEvents))
	configuration := sessionConfigurationReady
	stopped, err := recordOneRuntimeEvent(context.Background(), relay, map[string]core.RelayCommand{}, event, events,
		&configuration, shells, &taskMonitors{}, nil, nil, nil)
	if err != nil || stopped {
		t.Fatalf("recording the event: stopped %v, %v", stopped, err)
	}
	decision = RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, gate, &quiesceMutationGate{}, request)
	})
	if decision.drainMore || decision.accepted != nil || !quiesceInvalidState(decision.answer) {
		t.Fatalf("a spoiled cut must be refused: %#v", decision)
	}
	if _, err := os.Stat(filepath.Join(temp, core.WorkerSuspendRequest)); err == nil {
		t.Fatal("a refused quiescence left a suspend request")
	}
}

func TestQuiescenceDrainsQueuedRuntimeEventsBeforeCheckingCut(t *testing.T) {
	temp := t.TempDir()
	durable, err := openRelay(t, temp, "quiesce-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	events, received := newRuntimeEventChannel(16)
	if err := events.Send(context.Background(), quiesceSessionStarted()); err != nil {
		t.Fatal(err)
	}
	wakes := newDispatchWakeChannel()
	commands := newCommandChannel(1)
	shells := NewUserShellRegistry(temp, map[string]string{}, RuntimeEventSenderFrom(newRuntimeEventQueue(1)))
	quiesce := newQuiesceQueue()
	reply := newQuiesceReply()
	if err := quiesce.send(&quiesceRequest{
		request: core.RelayRequestRequestQuiesce{
			Operation: "operation", Checkout: temp, ChildSessions: []string{},
			BarrierCommandID: "barrier-1", Expected: cut,
		},
		reply: reply,
	}); err != nil {
		t.Fatal(err)
	}
	ctx, abort := context.WithCancel(context.Background())
	coordinator := core.Spawn(func() coordinatorResult {
		accepted, err := runRelayCoordinatorWithQuiesce(ctx, relay, received, wakes, commands, shells,
			&taskMonitors{}, nil, nil, nil, nil, nil, quiesce, newCancellationToken())
		return coordinatorResult{accepted: accepted, err: err}
	})
	select {
	case answer := <-reply.receive():
		releaseQuiesceReply(answer.guard)
		if !quiesceInvalidState(answer.body) {
			t.Fatalf("answer %#v", answer.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the quiescence was never answered")
	}
	if _, err := os.Stat(filepath.Join(temp, core.WorkerSuspendRequest)); err == nil {
		t.Fatal("a refused quiescence left a suspend request")
	}
	abort()
	_, _ = coordinator.Join(context.Background())
}
