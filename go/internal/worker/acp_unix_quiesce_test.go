// Port of the quiescence tests and the MiniMax restart test of
// mj-worker/src/acp/tests.rs.

//go:build unix || windows

package worker

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"weak"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestQuiescenceTerminalCreateRefusesBeforeRegistrationAndFork(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "spawned")
	owner := acpTestsRelayCell(t, root, "terminal-fence")
	weakOwner := weak.Make(owner)
	runner := startScriptedRuntimeWithOwner(t, &weakOwner)
	_ = runner.agent.call(t, "terminal/output", terminalParams("missing"))
	owner.mutationGate.mu.Lock()
	owner.mutationGate.quiesced = true
	owner.mutationGate.mu.Unlock()
	answer := runner.agent.call(t, "terminal/create", map[string]any{
		"sessionId": "scripted", "command": "/bin/sh", "args": []any{"-c", "touch " + core.PosixQuote(marker)},
	})
	if _, ok := answer["error"]; !ok {
		t.Fatalf("a terminal create in a quiescing relay is refused: %v", answer)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the refused terminal ran")
	}
	active := RelayReadValue(owner, func(guard *DurableRelay) int { return len(guard.OperationalState().ActiveAgentTerminals) })
	if active != 0 {
		t.Fatalf("active terminals %d", active)
	}
	runner.stop(t)
	runtime.KeepAlive(owner)
}

// holdTerminalSpawn holds the next client terminal between its announcement
// and its spawn.
func holdTerminalSpawn(t *testing.T) *terminalSpawnTestGate {
	gate := &terminalSpawnTestGate{reached: make(chan struct{}), release: make(chan struct{})}
	terminalSpawnTestGateMu.Lock()
	terminalSpawnGate = gate
	terminalSpawnTestGateMu.Unlock()
	t.Cleanup(func() {
		terminalSpawnTestGateMu.Lock()
		terminalSpawnGate = nil
		terminalSpawnTestGateMu.Unlock()
	})
	return gate
}

// The relay offers to stop a client terminal from the moment that it is
// announced (#2619).
func TestATerminalStoppedBeforeItsCommandStartsNeverRunsIt(t *testing.T) {
	for _, stopped := range []string{"background task", "turn"} {
		t.Run(stopped, func(t *testing.T) {
			gate := holdTerminalSpawn(t)
			root := t.TempDir()
			marker := filepath.Join(root, "ran")
			owner := acpTestsRelayCell(t, root, "terminal-stop")
			weakOwner := weak.Make(owner)
			runner := startScriptedRuntimeWithOwner(t, &weakOwner)
			requestID := runner.agent.send("terminal/create", map[string]any{
				"sessionId": "scripted", "command": "/bin/sh", "args": []any{"-c", "touch " + core.PosixQuote(marker)},
			})
			acpTestsReceive(t, gate.reached, answerTimeout, "the terminal is announced")
			target := RelayWriteValue(owner, func(guard *DurableRelay) core.BackgroundTaskStopTarget {
				commands := guard.backgroundCommands()
				if len(commands) != 1 || !commands[0].CanStop {
					t.Errorf("the relay offers %#v", commands)
					return nil
				}
				target, err := guard.BackgroundTaskStopTarget(commands[0].ID)
				if err != nil {
					t.Error(err)
				}
				return target
			})
			if stopped == "turn" {
				owner.Write(func(guard *DurableRelay) {
					submitRelay(guard, "stop-turn", core.RelayCommandCancelTurn{})
					rtMust(guard.ClaimPendingCommands(true))
				})
				sendTestCommand(runner.requests, CommandRequestCancel{RequestID: "stop-turn"})
				// The answer to a later command shows that the stop is done.
				target = core.BackgroundTaskStopTargetHostedTerminal{TerminalID: "missing"}
			}
			resolved := make(chan error, 1)
			sendTestCommand(runner.requests, CommandRequestStopBackgroundTask{Target: target, Resolved: resolved})
			if err := acpTestsReceive(t, resolved, answerTimeout, "the stop is answered"); stopped != "turn" && err != nil {
				t.Errorf("stop the starting terminal: %v", err)
			}
			close(gate.release)
			answer := runner.agent.answer(t, requestID)
			if terminal, started := acpTestsString(acpTestsGet(answer, "result", "terminalId")); started {
				t.Errorf("the stopped terminal started: %v", answer)
				runner.agent.call(t, "terminal/wait_for_exit", terminalParams(terminal))
			}
			if _, err := os.Stat(marker); err == nil {
				t.Error("the command of the stopped terminal ran")
			}
			runner.stop(t)
			failed := 0
			for _, event := range runner.observed.events {
				if _, ok := event.(core.RuntimeEventTerminalStartFailed); ok {
					failed++
				}
				if warning, ok := event.(core.RuntimeEventWarning); ok {
					t.Errorf("the requested stop is warned about: %s", warning.Message)
				}
			}
			if failed != 1 {
				t.Errorf("the terminal's card was settled %d times", failed)
			}
			if active := RelayReadValue(owner, func(guard *DurableRelay) int { return len(guard.OperationalState().ActiveAgentTerminals) }); active != 0 {
				t.Errorf("the relay still lists %d terminals", active)
			}
			runtime.KeepAlive(owner)
		})
	}
}

func TestQuiescenceTerminalSpawnCrossingCutWaitsThenSpoilsIt(t *testing.T) {
	skipOnWindows(t, windowsLacksClientTerminals)
	gate := holdTerminalSpawn(t)
	root := t.TempDir()
	owner := acpTestsRelayCell(t, root, "terminal-cut")
	weakOwner := weak.Make(owner)
	runner := startScriptedRuntimeWithOwner(t, &weakOwner)
	_ = runner.agent.call(t, "terminal/output", terminalParams("missing"))
	requestID := runner.agent.send("terminal/create", map[string]any{
		"sessionId": "scripted", "command": "/bin/sh", "args": []any{"-c", "sleep 30"},
	})
	select {
	case <-gate.reached:
	case <-time.After(answerTimeout):
		t.Fatal("the terminal spawn never reached its gate")
	}
	deadline := time.Now().Add(answerTimeout)
	for {
		started := false
		runner.observed.mu.Lock()
		for _, event := range runner.observed.events {
			if _, ok := event.(core.RuntimeEventTerminalStarted); ok {
				started = true
			}
		}
		runner.observed.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the terminal start was never announced")
		}
		time.Sleep(5 * time.Millisecond)
	}
	_, receiver := newRuntimeEventChannel(1)
	eventGate := receiver.gate
	mutation := owner.mutationGate
	request := core.RelayRequestRequestQuiesce{
		Operation: "operation", Checkout: root, ChildSessions: []string{},
		BarrierCommandID: "barrier-1",
	}
	// The cut is taken and tried under one hold of the relay. The terminal's
	// start is announced before it is journaled, so between two holds the
	// journal can advance past the cut, and the attempt then answers that the
	// cut is stale instead of waiting for the spawn.
	attempt := RelayWriteValue(owner, func(guard *DurableRelay) quiesceAttempt {
		request.Expected = readyCheckpoint(guard, "barrier-1")
		return tryAcceptQuiesce(guard, eventGate, mutation, request)
	})
	if !attempt.drainMore {
		t.Fatalf("a terminal spawn in flight must be waited for: %#v", attempt)
	}
	close(gate.release)
	answer := runner.agent.answer(t, requestID)
	result, _ := answer["result"].(map[string]any)
	terminal, ok := result["terminalId"].(string)
	if !ok {
		t.Fatalf("terminal did not start: %v", answer)
	}
	deadline = time.Now().Add(answerTimeout)
	for {
		mutation.mu.Lock()
		inFlight := mutation.inFlight
		mutation.mu.Unlock()
		if inFlight == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the terminal's mutation guard was never released")
		}
		time.Sleep(time.Millisecond)
	}
	decision := RelayWriteValue(owner, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, eventGate, mutation, request)
	})
	if decision.drainMore || decision.accepted != nil || !quiesceInvalidState(decision.answer) {
		t.Fatalf("a terminal started across the cut must spoil it: %#v", decision)
	}
	_ = runner.agent.call(t, "terminal/kill", terminalParams(terminal))
	runner.stop(t)
	runtime.KeepAlive(owner)
}

// Hard-won: #1751: a failed MiniMax prompt left its runtime turn active.
func TestMcodeFailedPromptRequestsRestartAfterPublishingCompletion(t *testing.T) {
	client, bridgeStream := acpTestsDuplex(64 * 1024)
	fakeDone := make(chan struct{})
	go func() {
		defer close(fakeDone)
		bridge := acpTestsBridge(bridgeStream)
		for {
			request, ok := bridge.next(t)
			if !ok {
				return
			}
			id, hasID := request["id"]
			if !hasID {
				continue
			}
			method, _ := request["method"].(string)
			var response map[string]any
			switch method {
			case "initialize":
				response = acpTestsResult(id, map[string]any{"protocolVersion": 1})
			case "session/new":
				response = acpTestsResult(id, map[string]any{"sessionId": "native"})
			case "session/prompt":
				response = map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{
					"code": -32603, "message": "Session already has an active Turn",
					"data": map[string]any{"code": "local_session_busy", "retryable": true, "reason": "turn-wait-timeout"},
				}}
			default:
				response = acpTestsResult(id, map[string]any{})
			}
			if !bridge.send(response) {
				return
			}
		}
	}()
	requests := newCommandChannel(4)
	eventsQueue := newRuntimeEventQueue(64)
	events := eventsQueue.rx
	spec := silentBridgeSpec(core.StallPolicy{})
	spec.Harness = core.HarnessKindMcode
	shared := spec.OperatorAway
	driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
	sendTestCommand(requests, CommandRequestPrompt{RequestID: "prompt-0001", Prompt: []acpschema.ContentBlock{{
		Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "work"},
	}}})
	acpTestsWaitForEventWithin(t, events, ioTimeout, func(event core.RuntimeEvent) bool {
		finished, ok := event.(core.RuntimeEventPromptFinished)
		return ok && finished.RequestID == "prompt-0001"
	})
	if !shared.takeRestartAfterPrompt("prompt-0001") {
		t.Fatal("the restart was not requested before the completion was published")
	}
	restart, err := driver.wait(t, 5*time.Second, "the runtime must end the bridge for a restart")
	if err != nil {
		t.Fatal(err)
	}
	resume, ok := restart.(SessionRestartResume)
	if !ok || resume.Value != "native" {
		t.Fatalf("restart %#v", restart)
	}
	requests.rx.Close()
	client.Close()
	select {
	case <-fakeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the fake bridge never stopped")
	}
}
