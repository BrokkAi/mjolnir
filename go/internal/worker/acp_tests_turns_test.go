// Port of mj-worker/src/acp/tests.rs: the tests of running turns: the stall
// watchdog, the OpenCode tool-registry hold, steering, and cancellation with
// the bridge restart it can cause.
//
// The in-memory cancellation and steering timeout tests use testing/synctest
// to exercise the production deadlines.

package worker

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func acpTestsDuration(duration time.Duration) *time.Duration { return &duration }

// Issue #1020: a harness blocked inside one long tool call sends nothing at
// all, and the watchdog used to fail the turn for it. The tool call is the
// sign of life; only its own, much longer bound may end such a turn.
func TestATurnBlockedInALongToolCallIsNotFailed(t *testing.T) {
	client, bridgeStream := acpTestsDuplex(64 * 1024)
	observed := make(chan string, 256)
	go silentAfterPromptBridge(t, bridgeStream, observed, true)
	defer bridgeStream.Close()
	requests := newCommandChannel(4)
	eventsQueue := newRuntimeEventQueue(64)
	events := eventsQueue.rx
	spec := silentBridgeSpec(core.StallPolicy{
		Silence:  acpTestsDuration(200 * time.Millisecond),
		ToolCall: acpTestsDuration(3_600 * time.Second),
	})
	// The relay records the tool call the bridge announced; the watchdog reads
	// the same handle, which is the whole of the fix.
	tools := spec.ToolsInFlight
	driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
	defer driver.abort()
	sendTestCommand(requests, acpTestsPromptRequest("prompt-1", "build it"))
	var methods []string
	waitForBridgePrompt(t, observed, &methods)
	// Record the tool call the bridge announced, exactly as the worker runtime
	// does when it applies the update to the relay.
	waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
		update, ok := acpTestsUpdateValue(t, event)
		return ok && acpTestsGet(update, "sessionUpdate") == "tool_call"
	})
	inProgress := acpschema.ToolCallStatusInProgress
	tools.ObserveForOwner(
		&acpschema.SessionUpdate{
			Kind:     acpschema.SessionUpdateKindToolCall,
			ToolCall: &acpschema.ToolCall{ToolCallID: "long-build", Title: "Long build", Status: &inProgress},
		},
		core.EpochMillis(),
		core.ForegroundOwnerPrompt{Value: "prompt-1"},
	)

	// Well past the silence bound, and nothing has arrived since the tool call.
	time.Sleep(1_500 * time.Millisecond)
	event, _, timedOut := acpTestsNext(events, driver, 200*time.Millisecond)
	if !timedOut {
		switch event.(type) {
		case core.RuntimeEventPromptFinished, core.RuntimeEventWarning:
			t.Fatalf("a turn blocked in a tool call must not be failed: %#v", event)
		default:
		}
	}

	requests.rx.Close()
	driver.waitBriefly(5 * time.Second)
}

// The tool call's own bound is the upper limit that still ends a turn, so a
// bridge that dies leaving a tool card open cannot hold the turn forever. It
// could not be forced in a live session — Muse keeps emitting Reminder tool
// cards, which are activity — so it is covered here.
// Hard-won: a11622f: The watchdog slept past short tool calls, so the advertised tool-call timeout never fired.
func TestAToolCallThatOutlivesItsBoundEndsTheTurn(t *testing.T) {
	client, bridgeStream := acpTestsDuplex(64 * 1024)
	observed := make(chan string, 256)
	go silentAfterPromptBridge(t, bridgeStream, observed, true)
	defer bridgeStream.Close()
	requests := newCommandChannel(4)
	eventsQueue := newRuntimeEventQueue(64)
	events := eventsQueue.rx
	spec := silentBridgeSpec(core.StallPolicy{
		Silence:  acpTestsDuration(3_600 * time.Second),
		ToolCall: acpTestsDuration(400 * time.Millisecond),
	})
	tools := spec.ToolsInFlight
	driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
	defer driver.abort()
	sendTestCommand(requests, acpTestsPromptRequest("prompt-1", "build it"))
	var methods []string
	waitForBridgePrompt(t, observed, &methods)
	inProgress := acpschema.ToolCallStatusInProgress
	tools.ObserveForOwner(
		&acpschema.SessionUpdate{
			Kind:     acpschema.SessionUpdateKindToolCall,
			ToolCall: &acpschema.ToolCall{ToolCallID: "long-build", Title: "Long build", Status: &inProgress},
		},
		core.EpochMillis(),
		core.ForegroundOwnerPrompt{Value: "prompt-1"},
	)

	warning := waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
		_, ok := event.(core.RuntimeEventWarning)
		return ok
	}).(core.RuntimeEventWarning)
	if !strings.Contains(warning.Message, "long-build") {
		t.Fatalf("names the tool call: %s", warning.Message)
	}
	if !strings.Contains(warning.Message, "MJ_TURN_TOOL_STALL_TIMEOUT_MS") {
		t.Fatalf("names the knob that raises the limit: %s", warning.Message)
	}

	finished := waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
		_, ok := event.(core.RuntimeEventPromptFinished)
		return ok
	}).(core.RuntimeEventPromptFinished)
	if finished.StopReason != turnStalledStopReason {
		t.Fatalf("stop reason %q", finished.StopReason)
	}

	requests.rx.Close()
	driver.waitBriefly(5 * time.Second)
}

// The other half: a harness that really has gone quiet, with nothing in
// flight, still loses its turn, and the reason travels with the outcome
// instead of living only in the transcript.
func TestASilentHarnessFailsTheTurnWithAReason(t *testing.T) {
	client, bridgeStream := acpTestsDuplex(64 * 1024)
	observed := make(chan string, 256)
	go silentAfterPromptBridge(t, bridgeStream, observed, false)
	defer bridgeStream.Close()
	requests := newCommandChannel(4)
	eventsQueue := newRuntimeEventQueue(64)
	events := eventsQueue.rx
	spec := silentBridgeSpec(core.StallPolicy{
		Silence:  acpTestsDuration(200 * time.Millisecond),
		ToolCall: acpTestsDuration(3_600 * time.Second),
	})
	driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
	defer driver.abort()
	sendTestCommand(requests, acpTestsPromptRequest("prompt-1", "say something"))
	var methods []string
	waitForBridgePrompt(t, observed, &methods)

	warning := waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
		_, ok := event.(core.RuntimeEventWarning)
		return ok
	}).(core.RuntimeEventWarning)
	if !strings.Contains(warning.Message, "no tool call was open") {
		t.Fatalf("the transcript says why the short bound applied: %s", warning.Message)
	}

	finished := waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
		_, ok := event.(core.RuntimeEventPromptFinished)
		return ok
	}).(core.RuntimeEventPromptFinished)
	if finished.StopReason != turnStalledStopReason {
		t.Fatalf("stop reason %q", finished.StopReason)
	}
	if finished.Diagnostic == nil {
		t.Fatal("the outcome carries the reason, not only the transcript")
	}
	if finished.Diagnostic.Code == nil || *finished.Diagnostic.Code != turnStalledStopReason {
		t.Fatalf("diagnostic code %v", finished.Diagnostic.Code)
	}
	if !strings.Contains(finished.Diagnostic.Message, "stopped responding") {
		t.Fatalf("diagnostic %#v", finished.Diagnostic)
	}

	requests.rx.Close()
	driver.waitBriefly(5 * time.Second)
}

// OpenCode before 2.2.6 reloads its tool registry 100 ms after an MCP server
// connects and signals nobody, so its first prompt waits 250 ms from the open
// (a prompt queued at open is held; a later prompt is not). A version that is
// missing or unparseable takes the same safe side. 2.2.6 and later wait for
// the tools themselves (anomalyco/opencode#60490) and get no hold.
//
// Rust measures on a paused clock, where an unheld prompt takes no time at
// all; in real time an unheld prompt arrives well inside the hold.
func TestTheFirstPromptOfAnOlderOpencodeWaitsForTheToolRegistryAnd226DoesNot(t *testing.T) {
	const hold = 250 * time.Millisecond
	for _, scenario := range []struct {
		version *string
		held    bool
	}{
		{acpTestsStringPointer("2.2.1"), true},
		{acpTestsStringPointer("2.2.5"), true},
		{acpTestsStringPointer("not-a-version"), true},
		{nil, true},
		{acpTestsStringPointer("2.2.6"), false},
		{acpTestsStringPointer("2.3.0"), false},
	} {
		version := "<none>"
		if scenario.version != nil {
			version = *scenario.version
		}
		client, bridgeStream := acpTestsDuplex(64 * 1024)
		observed := make(chan string, 256)
		// The bridge's own clock: it reads session/new before the worker's
		// hold starts and the prompt after it ends, while this goroutine may
		// take the report of either late.
		var readAt sync.Map
		go promptEchoingBridgeReporting(t, bridgeStream, observed, scenario.version, func(report string) {
			readAt.Store(report, time.Now())
		})
		spec := reloadFallbackSpec(core.HarnessKindOpenCode)
		spec.ResumeSession = nil
		requests := newCommandChannel(4)
		eventsQueue := newRuntimeEventQueue(64)
		events := eventsQueue.rx
		sendTestCommand(requests, acpTestsPromptRequest("first", "first"))
		driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
		observe := func(expected string) time.Time {
			t.Helper()
			for {
				if acpTestsReceive(t, observed, ioTimeout, "the bridge keeps reporting") == expected {
					at, _ := readAt.Load(expected)
					return at.(time.Time)
				}
			}
		}
		opened := observe("session/new")
		first := observe("session/prompt:first")
		if waited := first.Sub(opened); scenario.held && waited < hold {
			t.Fatalf("the first prompt reached OpenCode %s %v after the open", version, waited)
		} else if !scenario.held && waited >= hold {
			t.Fatalf("OpenCode %s must not hold its first prompt: it waited %v", version, waited)
		}
		waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
			finished, ok := event.(core.RuntimeEventPromptFinished)
			return ok && finished.RequestID == "first"
		})
		sent := time.Now()
		sendTestCommand(requests, acpTestsPromptRequest("second", "second"))
		if waited := observe("session/prompt:second").Sub(sent); waited >= hold {
			t.Fatalf("a later prompt must not be delayed: it waited %v", waited)
		}
		requests.rx.Close()
		if _, err := driver.wait(t, 5*time.Second, "the runtime ends with its requests"); err != nil {
			t.Fatal(err)
		}
		bridgeStream.Close()
	}
}

func TestCancelSteersTheQueuedPromptWhenTheAgentSupportsIt(t *testing.T) {
	exerciseImageSteering(t, false, "injected")
}

func TestTenLargePhotosReachAcpForBothPromptAndSteering(t *testing.T) {
	started := time.Now()
	exerciseImageSteering(t, true, "injected")
	if elapsed := time.Since(started); elapsed > 20*time.Second {
		t.Fatalf("large image delivery must not deadlock: it took %v", elapsed)
	}
}

func TestSteeringTimeoutKeepsObservingAndRepeatedEscapeNeverCancels(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		exerciseImageSteering(t, false, "hold")
	})
}

func TestFailedSteeringDoesNotFallBackToCancellation(t *testing.T) {
	exerciseImageSteering(t, false, "failed")
}

func TestUnexpectedSteeringDeliveryIsHeldWithoutCancellation(t *testing.T) {
	exerciseImageSteering(t, false, "startedNewTurn")
}

func TestReturnedSteeringLeavesThePromptToMjWithoutCancellation(t *testing.T) {
	exerciseImageSteering(t, false, "promptRequired")
}

// Hard-won: 410851f: A Kimi bridge restarted unnecessarily after it acknowledged cancellation.
func TestAcknowledgedCancelKeepsTheBridgeForTheNextPrompt(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client, bridgeStream := acpTestsDuplex(64 * 1024)
		observed := make(chan string, 256)
		complete := make(chan struct{}, 1)
		go stalledPromptBridge(t, bridgeStream, observed, complete)
		defer bridgeStream.Close()
		requests := newCommandChannel(4)
		eventsQueue := newRuntimeEventQueue(64)
		events := eventsQueue.rx
		spec := acpTestsSpec(core.HarnessKindKimi, "scripted", acpTestsCurrentDir(t))
		driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
		defer driver.abort()
		var methods []string
		sendTestCommand(requests, acpTestsPromptRequest("prompt-1", "go"))
		waitForBridgePrompt(t, observed, &methods)
		sendTestCommand(requests, CommandRequestCancel{RequestID: "cancel-1"})
		waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
			applied, ok := event.(core.RuntimeEventCancelApplied)
			return ok && applied.RequestID == "cancel-1"
		})
		// Advance the bubble to one second before the cancellation deadline.
		synctest.Wait()
		time.Sleep(59 * time.Second)
		complete <- struct{}{}
		waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
			finished, ok := event.(core.RuntimeEventPromptFinished)
			return ok && finished.RequestID == "prompt-1"
		})

		// The acknowledged cancel leaves the bridge in place, so the next prompt
		// runs on the same connection and the same native session.
		sendTestCommand(requests, acpTestsPromptRequest("prompt-2", "carry on"))
		waitForBridgePrompt(t, observed, &methods)
		complete <- struct{}{}
		waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
			finished, ok := event.(core.RuntimeEventPromptFinished)
			return ok && finished.RequestID == "prompt-2"
		})
		requests.rx.Close()
		restart, err := driver.wait(t, 5*time.Second, "runtime exits")
		if err != nil {
			t.Fatalf("a cancelled prompt must not fail the runtime: %v", err)
		}
		// `runInner` emits `HarnessRestarting` exactly when the bridge asks for a
		// restart, so no restart request means no restart event.
		if restart != nil {
			t.Fatalf("an acknowledged cancel must not restart the bridge: %#v", restart)
		}
		for {
			event, ok := acpTestsTryRecvEvent(events)
			if !ok {
				break
			}
			if _, restarting := event.(core.RuntimeEventHarnessRestarting); restarting {
				t.Fatalf("unexpected restart: %#v", event)
			}
		}
		initializes, opens := 0, 0
		for _, method := range methods {
			switch method {
			case "initialize":
				initializes++
			case "session/new", "session/load":
				opens++
			}
		}
		if initializes != 1 {
			t.Fatalf("the second prompt must not re-handshake: %q", methods)
		}
		if opens != 1 {
			t.Fatalf("the second prompt must reuse the open session: %q", methods)
		}
	})
}

func TestCancelNotificationOutcomesPreserveEventsAndError(t *testing.T) {
	queue := newRuntimeEventQueue(2)
	received := queue.rx
	sendError, err := reportCancel(context.Background(), RuntimeEventSenderFrom(queue), "sent", nil)
	if err != nil || sendError != nil {
		t.Fatalf("%v %v", sendError, err)
	}
	if applied, ok := (recvTest(received)).(core.RuntimeEventCancelApplied); !ok || applied.RequestID != "sent" {
		t.Fatalf("applied %#v", applied)
	}

	failure := acpInternalErrorWithoutData()
	expected := acpErrorDisplay(failure)
	sendError, err = reportCancel(context.Background(), RuntimeEventSenderFrom(queue), "failed", failure)
	if err != nil || sendError == nil || *sendError != expected {
		t.Fatalf("%v %v", sendError, err)
	}
	rejected, ok := (recvTest(received)).(core.RuntimeEventCommandRejected)
	if !ok || rejected.RequestID != "failed" || rejected.Message != "cancel ACP prompt: "+expected {
		t.Fatalf("rejected %#v", rejected)
	}
}

func TestUnackedCancelRestartsTheHarnessAfterSixtySeconds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client, bridgeStream := acpTestsDuplex(64 * 1024)
		observed := make(chan string, 256)
		// Held, never sent and never closed: the prompt is never settled.
		complete := make(chan struct{}, 1)
		go stalledPromptBridge(t, bridgeStream, observed, complete)
		defer bridgeStream.Close()
		requests := newCommandChannel(4)
		eventsQueue := newRuntimeEventQueue(64)
		events := eventsQueue.rx
		spec := acpTestsSpec(core.HarnessKindKimi, "scripted", acpTestsCurrentDir(t))
		driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
		defer driver.abort()
		sendTestCommand(requests, acpTestsPromptRequest("prompt-1", "go"))
		for acpTestsReceive(t, observed, 5*time.Second, "the prompt must reach the bridge") != "session/prompt" {
		}
		sendTestCommand(requests, CommandRequestCancel{RequestID: "cancel-1"})
		waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
			applied, ok := event.(core.RuntimeEventCancelApplied)
			return ok && applied.RequestID == "cancel-1"
		})
		interrupted := acpTestsWaitForEventWithin(t, events, cancelAckTimeout+ioTimeout, func(event core.RuntimeEvent) bool {
			interrupted, ok := event.(core.RuntimeEventCommandInterrupted)
			return ok && interrupted.RequestID == "prompt-1"
		}).(core.RuntimeEventCommandInterrupted)
		if !strings.Contains(interrupted.Message, "60s") {
			t.Fatal(interrupted.Message)
		}
		requests.rx.Close()
		restart, err := driver.wait(t, 5*time.Second, "runtime exits after an unacked cancel")
		if err != nil {
			t.Fatalf("an unacked cancel restarts instead of failing the runtime: %v", err)
		}
		if resume, ok := restart.(SessionRestartResume); !ok || resume.Value != "scripted" {
			t.Fatalf("restart %#v, want a resume of scripted", restart)
		}
	})
}

// Hard-won: 410851f: A queued Kimi prompt reached a replacement bridge untracked and desynchronized the relay.
func TestARequestQueuedAcrossARestartNeverReachesTheFreshBridge(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		scriptedSpec := func(resumeSession *string) LaunchSpec {
			spec := acpTestsSpec(core.HarnessKindKimi, "scripted", acpTestsCurrentDir(t))
			spec.ResumeSession = resumeSession
			return spec
		}

		// The first bridge stalls its prompt, so an unacknowledged cancel restarts
		// the harness the way `runInner` would.
		firstClient, firstBridge := acpTestsDuplex(64 * 1024)
		firstObserved := make(chan string, 256)
		complete := make(chan struct{}, 1)
		go stalledPromptBridge(t, firstBridge, firstObserved, complete)
		requests := newCommandChannel(4)
		eventsQueue := newRuntimeEventQueue(64)
		events := eventsQueue.rx
		firstDriver := acpTestsStartDrive(acpTestsTransport(firstClient), scriptedSpec(nil), requests, eventsQueue, NewShared[*OpenedSession](nil), false)
		defer firstDriver.abort()
		sendTestCommand(requests, acpTestsPromptRequest("prompt-1", "go"))
		var firstMethods []string
		waitForBridgePrompt(t, firstObserved, &firstMethods)
		sendTestCommand(requests, CommandRequestCancel{RequestID: "cancel-1"})
		waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
			applied, ok := event.(core.RuntimeEventCancelApplied)
			return ok && applied.RequestID == "cancel-1"
		})
		acpTestsWaitForEventWithin(t, events, cancelAckTimeout+ioTimeout, func(event core.RuntimeEvent) bool {
			interrupted, ok := event.(core.RuntimeEventCommandInterrupted)
			return ok && interrupted.RequestID == "prompt-1"
		})
		restart, err := firstDriver.wait(t, 5*time.Second, "runtime exits after an unacked cancel")
		if err != nil {
			t.Fatalf("an unacked cancel restarts instead of failing the runtime: %v", err)
		}
		if resume, ok := restart.(SessionRestartResume); !ok || resume.Value != "scripted" {
			t.Fatalf("restart %#v, want a resume of scripted", restart)
		}
		firstBridge.Close()

		// The worker queued this before it saw `HarnessRestarting`, so it is
		// already in the set the worker interrupted. The fresh bridge must drop it
		// instead of running it untracked on the reloaded session.
		sendTestCommand(requests, acpTestsPromptRequest("late-prompt", "stale"))

		secondClient, secondBridge := acpTestsDuplex(64 * 1024)
		secondObserved := make(chan string, 256)
		go promptEchoingBridge(t, secondBridge, secondObserved)
		defer secondBridge.Close()
		secondDriver := acpTestsStartDrive(acpTestsTransport(secondClient), scriptedSpec(acpTestsStringPointer("scripted")), requests, eventsQueue, NewShared[*OpenedSession](nil), true)
		defer secondDriver.abort()
		waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
			_, ok := event.(core.RuntimeEventSessionConfigured)
			return ok
		})

		// A command dispatched after the worker sees the fresh session does run.
		sendTestCommand(requests, acpTestsPromptRequest("after-restart", "fresh"))
		waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
			finished, ok := event.(core.RuntimeEventPromptFinished)
			return ok && finished.RequestID == "after-restart"
		})
		requests.rx.Close()
		restart, err = secondDriver.wait(t, 5*time.Second, "the second bridge exits when its requests end")
		if err != nil {
			t.Fatalf("the second bridge must not fail the runtime: %v", err)
		}
		if restart != nil {
			t.Fatalf("restart %#v", restart)
		}
		var secondMethods []string
		for {
			method, ok := acpTestsTryRecv(secondObserved)
			if !ok {
				break
			}
			secondMethods = append(secondMethods, method)
		}
		if want := []string{"initialize", "session/load", "session/prompt:fresh"}; !slices.Equal(secondMethods, want) {
			t.Fatalf("the queued prompt must never reach the fresh bridge: %q", secondMethods)
		}
	})
}

// Hard-won: #1705: a mailbox wake ended empty after a child had produced output.
func TestKimiFakeAcpPreservesTurnBoundariesAroundAnEmptyMailboxWake(t *testing.T) {
	client, server := acpTestsDuplex(64 * 1024)
	peer := make(chan int, 1)
	go func() {
		defer server.Close()
		bridge := acpTestsBridge(server)
		prompts := 0
		defer func() { peer <- prompts }()
		for {
			request, ok := bridge.next(t)
			if !ok {
				return
			}
			method, ok := request["method"].(string)
			if !ok {
				continue
			}
			id := request["id"]
			var result any
			switch method {
			case "initialize":
				result = map[string]any{"protocolVersion": 1}
			case "session/new":
				result = map[string]any{"sessionId": "scripted"}
			case "session/prompt":
				prompts++
				if prompts != 2 {
					update := map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
						"sessionId": "scripted",
						"update": map[string]any{"sessionUpdate": "agent_message_chunk",
							"content": map[string]any{"type": "text", "text": "child report"}},
					}}
					if !bridge.send(update) {
						return
					}
				}
				result = map[string]any{"stopReason": "end_turn"}
			default:
				continue
			}
			if !bridge.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result}) {
				return
			}
		}
	}()
	transport := acpTestsTransport(client)
	requests := newCommandChannel(4)
	eventsQueue := newRuntimeEventQueue(64)
	events := eventsQueue.rx
	spec := reloadFallbackSpec(core.HarnessKindKimi)
	spec.ResumeSession = nil
	driver := make(chan error, 1)
	go func() {
		_, err := drive(context.Background(), transport, spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
		driver <- err
	}()
	for _, step := range []struct{ id, expected string }{
		{"subagent-input-original", "EndTurn"},
		{"mailbox-wake-12345678", core.PromptUnansweredStopReason},
		{"subagent-input-next", "EndTurn"},
	} {
		sendTestCommand(requests, CommandRequestPrompt{
			RequestID: step.id,
			Prompt:    []acpschema.ContentBlock{acpFeaturesText("continue")},
		})
	prompt:
		for {
			var event core.RuntimeEvent
			select {
			case <-events.Ready():
				received, open, _ := events.TryRecv()
				if !open {
					t.Fatalf("the event queue closed before %s finished", step.id)
				}
				event = received
			case <-time.After(5 * time.Second):
				t.Fatalf("no finish for %s", step.id)
			}
			if finished, ok := event.(core.RuntimeEventPromptFinished); ok {
				if finished.RequestID != step.id || finished.StopReason != step.expected {
					t.Fatalf("finished (%s, %s), want (%s, %s)", finished.RequestID, finished.StopReason, step.id, step.expected)
				}
				break prompt
			}
		}
	}
	requests.rx.Close()
	select {
	case err := <-driver:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the driver did not stop")
	}
	select {
	case prompts := <-peer:
		if prompts != 3 {
			t.Fatalf("%d prompts", prompts)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fake bridge did not stop")
	}
}

func TestAntigravityConcurrentPromptsChainAndSumUsage(t *testing.T) {
	exerciseAntigravityPromptSteering(t, 0)
}

func TestAntigravityCancelAfterPromptSteering(t *testing.T) {
	exerciseAntigravityPromptSteering(t, 1)
}

func TestAntigravitySteeredPromptFinishesBeforeOriginal(t *testing.T) {
	exerciseAntigravityPromptSteering(t, 2)
}

func TestAntigravityCancelledHandoffReturnsSteer(t *testing.T) {
	exerciseAntigravityPromptSteering(t, 3)
}

func TestAntigravityFailedHandoffRejectsRefusedSteer(t *testing.T) {
	exerciseAntigravityPromptSteering(t, 4)
}

func TestAntigravityOriginalFinishesDuringAttachmentPreparation(t *testing.T) {
	exerciseAntigravityPromptSteering(t, 5)
}

func TestAntigravityEarlyCancelledSteerWaitsForOriginal(t *testing.T) {
	exerciseAntigravityPromptSteering(t, 6)
}

func TestAntigravityCancelReturnsSteerDuringAttachmentPreparation(t *testing.T) {
	exerciseAntigravityPromptSteering(t, 7)
}

// antigravityPromptSteeringBridge is a fake agy 1.5.16: it keeps one prompt
// open at a time and accepts a second `session/prompt` by ending the first,
// and answers the open prompt when finish arrives. handoff reports that the
// bridge failed the original while accepting a second prompt, and original
// that the first prompt reached the bridge.
func antigravityPromptSteeringBridge(t *testing.T, stream io.ReadWriter, scenario int, finish <-chan struct{}, handoff, original chan<- struct{}) {
	bridge := acpTestsBridge(stream)
	lines := acpTestsLines(t, bridge)
	usage := map[string]any{"totalTokens": 3, "inputTokens": 1, "outputTokens": 2}
	var active any
	haveActive := false
	refuseNext := scenario == 0
	for {
		select {
		case request, ok := <-lines:
			if !ok {
				return
			}
			method, ok := request["method"].(string)
			if !ok {
				continue
			}
			id := request["id"]
			var response any
			switch {
			case method == "initialize":
				response = acpTestsResult(id, map[string]any{"protocolVersion": 1, "agentInfo": map[string]any{"name": "antigravity", "version": "1.5.16"}})
			case method == "session/new":
				response = acpTestsResult(id, map[string]any{"sessionId": "agy", "modes": map[string]any{
					"currentModeId": "auto", "availableModes": []any{map[string]any{"id": "auto", "name": "Auto"}},
				}})
			case method == "session/prompt" && haveActive && refuseNext:
				refuseNext = false
				response = map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{
					"code": -32603, "message": "Can't add this prompt to session agy: the running prompt is waiting for a permission or question answer",
				}}
			case method == "session/prompt" && haveActive && (scenario == 3 || scenario == 4):
				old := active
				active = id
				if !bridge.send(map[string]any{"jsonrpc": "2.0", "id": old, "error": map[string]any{"code": -32603, "message": "original failed"}}) {
					return
				}
				handoff <- struct{}{}
			case method == "session/prompt" && haveActive && (scenario == 2 || scenario == 6):
				stopReason := "end_turn"
				if scenario == 6 {
					stopReason = "cancelled"
				}
				if !bridge.send(acpTestsResult(id, map[string]any{"stopReason": stopReason, "usage": usage})) {
					return
				}
			case method == "session/cancel":
				old := active
				haveActive = false
				response = acpTestsResult(old, map[string]any{"stopReason": "cancelled", "usage": usage})
			case method == "session/prompt":
				if scenario == 7 && haveActive {
					t.Error("cancelled preparation sent a prompt")
				}
				if haveActive {
					response = acpTestsResult(active, map[string]any{"stopReason": "end_turn", "usage": usage})
					active = id
				} else {
					active, haveActive = id, true
					original <- struct{}{}
				}
			case method == "session/set_mode":
				response = acpTestsResult(id, map[string]any{})
			}
			if response != nil && !bridge.send(response) {
				return
			}
		case _, ok := <-finish:
			if !ok {
				return
			}
			id := active
			haveActive = false
			var response any
			switch scenario {
			case 3:
				response = acpTestsResult(id, map[string]any{"stopReason": "cancelled"})
			case 4:
				response = map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32600, "message": "refused"}}
			default:
				response = acpTestsResult(id, map[string]any{"stopReason": "end_turn", "usage": usage})
			}
			if !bridge.send(response) {
				return
			}
		}
	}
}

func exerciseAntigravityPromptSteering(t *testing.T, scenario int) {
	t.Helper()
	client, server := acpTestsDuplex(65536)
	finish := make(chan struct{}, 1)
	handoff := make(chan struct{}, 1)
	original := make(chan struct{}, 1)
	go func() {
		defer server.Close()
		antigravityPromptSteeringBridge(t, server, scenario, finish, handoff, original)
	}()
	requests := newCommandChannel(8)
	eventsQueue := newRuntimeEventQueue(64)
	events := eventsQueue.rx
	spec := reloadFallbackSpec(core.HarnessKindAntigravity)
	spec.ResumeSession = nil
	driver := acpTestsStartDrive(acpTestsTransport(client), spec, requests, eventsQueue, NewShared[*OpenedSession](nil), false)
	defer driver.abort()
	waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
		connected, ok := event.(core.RuntimeEventConnected)
		return ok && connected.SteeringSupported != nil && *connected.SteeringSupported
	})
	sendTestCommand(requests, CommandRequestPrompt{RequestID: "first", Prompt: []acpschema.ContentBlock{acpTestsText("one")}})
	acpTestsReceive(t, original, ioTimeout, "the original prompt reaches the bridge")
	temp := t.TempDir()
	var checkpointRelay *DurableRelay
	if scenario == 1 {
		checkpointRelay = rtMust(openRelay(t, temp, "agy-test-session", "test"))
		submitRelay(checkpointRelay, "prompt-first", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{acpTestsText("one")}})
		rtMust(checkpointRelay.ClaimPendingCommands(true))
		submitRelay(checkpointRelay, "prompt-queued", core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{acpTestsText("second")}})
		submitRelay(checkpointRelay, "steer-first", core.RelayCommandSteer{ActivePromptID: "prompt-first", QueuedPromptID: "prompt-queued"})
		rtMust(checkpointRelay.ClaimPendingCommands(true))
		submitRelay(checkpointRelay, "checkpoint-first", core.RelayCommandBeginCheckpoint{
			Reason:                     nil,
			PreservesUncertainSteering: true,
		})
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	// entered is closed when the steer's attachment preparation reaches the
	// stub (scenarios 5 and 7), the signal Rust gets from its blocked thread
	// starting (started_rx).
	entered := make(chan struct{})
	if scenario == 5 || scenario == 7 {
		// Rust holds the steer in attachment preparation by exhausting the
		// runtime's blocking threads; Go holds the attachment work itself.
		//
		// The preparation goroutine reads the seam when it calls it, so the
		// seam is restored only once the stub has returned: the stub's
		// return is ordered after that read, and the wait after the return.
		// The scenario waits for entered before it ends the turn, so by the
		// time the test is over the preparation has read the seam and the
		// cleanup always has the stub to wait for.
		var enteredOnce sync.Once
		stubReturned := make(chan struct{})
		var returnedOnce sync.Once
		previous := steeringResolveAttachments
		steeringResolveAttachments = func(_ string, prompt []acpschema.ContentBlock) ([]acpschema.ContentBlock, error) {
			enteredOnce.Do(func() { close(entered) })
			defer returnedOnce.Do(func() { close(stubReturned) })
			<-release
			return prompt, nil
		}
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(release) })
			select {
			case <-entered:
				<-stubReturned
			default:
				// The scenario failed before the preparation started; no
				// goroutine has reached the stub.
			}
			steeringResolveAttachments = previous
		})
	}
	steer := func(id, text string, attachments bool) {
		var root *string
		if attachments {
			root = &temp
		}
		sendTestCommand(requests, CommandRequestSteer{
			RequestID:      id,
			ActivePromptID: "first",
			SteeringPrompt: core.ClaimedSteeringPrompt{
				QueuedCommandID: id,
				AttachmentRoot:  root,
				Prompt:          []acpschema.ContentBlock{acpTestsText(text)},
			},
		})
	}
	if scenario == 0 {
		steer("refused", "refused", false)
		waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
			rejected, ok := event.(core.RuntimeEventCommandRejected)
			return ok && rejected.RequestID == "refused" && rejected.Reason == core.OutcomeReasonCommandFailed
		})
	}
	steers := []string{"second"}
	if scenario == 0 {
		steers = []string{"second", "third"}
	}
	for _, id := range steers {
		steer(id, id, scenario == 5 || scenario == 7)
		switch {
		case scenario == 5 || scenario == 7:
			steer("blocked", "blocked", false)
			waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
				rejected, ok := event.(core.RuntimeEventCommandRejected)
				return ok && rejected.RequestID == "blocked"
			})
			acpTestsReceive(t, entered, ioTimeout, "the steer's attachments are being prepared")
			if scenario == 7 {
				sendTestCommand(requests, CommandRequestCancelTurnFor{RequestID: "cancel", ActivePromptID: "first"})
			} else {
				finish <- struct{}{}
			}
			for {
				event := acpTestsReceiveEvent(t, events, ioTimeout, "the steer is returned")
				if _, ok := event.(core.RuntimeEventSteerApplied); ok {
					t.Fatal("a steer in preparation was applied")
				}
				if returned, ok := event.(core.RuntimeEventSteerReturned); ok && returned.RequestID == id {
					break
				}
			}
			releaseOnce.Do(func() { close(release) })
		case scenario == 6:
			for {
				event := acpTestsReceiveEvent(t, events, ioTimeout, "the cancelled steer is returned")
				switch event.(type) {
				case core.RuntimeEventSteerApplied, core.RuntimeEventPromptFinished:
					t.Fatalf("unexpected %#v", event)
				default:
				}
				if interrupted, ok := event.(core.RuntimeEventCommandInterrupted); ok && interrupted.RequestID == id &&
					interrupted.Reason == core.OutcomeReasonRequestedCancellation {
					break
				}
			}
		case scenario >= 3:
			acpTestsReceive(t, handoff, ioTimeout, "the bridge fails the original")
			for {
				event := acpTestsReceiveEvent(t, events, ioTimeout, "the failed original is reported")
				if _, ok := event.(core.RuntimeEventSteerApplied); ok {
					t.Fatal("a steer was applied before its prompt finished")
				}
				if _, ok := event.(core.RuntimeEventWarning); ok {
					break
				}
			}
			finish <- struct{}{}
			for {
				event := acpTestsReceiveEvent(t, events, ioTimeout, "the steer is settled")
				if _, ok := event.(core.RuntimeEventSteerApplied); ok {
					t.Fatalf("premature application: %#v", event)
				}
				if interrupted, ok := event.(core.RuntimeEventCommandInterrupted); ok && scenario == 3 &&
					interrupted.RequestID == id && interrupted.Reason == core.OutcomeReasonRequestedCancellation {
					break
				}
				if rejected, ok := event.(core.RuntimeEventCommandRejected); ok && scenario == 4 &&
					rejected.RequestID == id && rejected.Reason == core.OutcomeReasonCommandFailed {
					break
				}
			}
		default:
			waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
				applied, ok := event.(core.RuntimeEventSteerApplied)
				return ok && applied.RequestID == id
			})
			if checkpointRelay != nil {
				rtMust(checkpointRelay.RecordCommandCompleted("steer-first", core.RelayCommandOutcomeSteered{QueuedCommandID: "prompt-queued"}))
			}
		}
	}
	if scenario == 0 || scenario == 2 || scenario == 6 {
		if scenario == 2 || scenario == 6 {
			steer("blocked", "blocked", false)
			for {
				event := acpTestsReceiveEvent(t, events, ioTimeout, "the second steer is refused")
				if _, ok := event.(core.RuntimeEventPromptFinished); ok {
					t.Fatal("original prompt finished before release")
				}
				if rejected, ok := event.(core.RuntimeEventCommandRejected); ok && rejected.RequestID == "blocked" {
					break
				}
			}
		}
		finish <- struct{}{}
	}
	if scenario == 1 {
		sendTestCommand(requests, CommandRequestCancelTurnFor{RequestID: "cancel", ActivePromptID: "first"})
	}
	result := waitForRuntimeEvent(t, events, func(event core.RuntimeEvent) bool {
		_, ok := event.(core.RuntimeEventPromptFinished)
		return ok
	}).(core.RuntimeEventPromptFinished)
	if scenario >= 3 {
		requests.rx.Close()
		if _, err := driver.wait(t, 5*time.Second, "runtime exits"); err != nil {
			t.Fatalf("steering does not fail the runtime: %v", err)
		}
		return
	}
	if result.Usage == nil {
		t.Fatal("missing usage")
	}
	want := [3]uint64{6, 2, 4}
	if scenario == 0 {
		want = [3]uint64{9, 3, 6}
	}
	if got := [3]uint64{result.Usage.TotalTokens, result.Usage.InputTokens, result.Usage.OutputTokens}; got != want {
		t.Fatalf("usage %v, want %v", got, want)
	}
	if scenario == 1 {
		if result.StopReason != "Cancelled" {
			t.Fatalf("stop reason %q", result.StopReason)
		}
		rtMust(checkpointRelay.RecordCommandCompleted("prompt-first", core.RelayCommandOutcomePrompt{
			WorkFacts:  nil,
			Diagnostic: nil,
			StopReason: result.StopReason,
			Usage:      nil,
		}))
		claimed := rtMust(checkpointRelay.ClaimPendingCommands(true))
		rtEqual(t, claimed[0].CommandID, "checkpoint-first")
		rtMust(checkpointRelay.RecordCheckpointReady("checkpoint-first"))
		if checkpointRelay.OperationalState().CheckpointReady == nil {
			t.Fatal("the checkpoint did not become ready")
		}
	}
	if result.Usage.Scope != core.UsageScopeTurn {
		t.Fatalf("scope %q", result.Usage.Scope)
	}
	requests.rx.Close()
	if _, err := driver.wait(t, 5*time.Second, "runtime exits"); err != nil {
		t.Fatalf("steering does not fail the runtime: %v", err)
	}
}

// Codex can announce the next turn before the prompt RPC answers. The Stop
// for the original prompt arrives after the handoff, with no permission wait.
func TestCodexInterruptCannotAdoptASuccessorBeforePromptReply(t *testing.T) {
	probe := planProbeWithHarness(t, core.ExecutionPolicyConfiguredApprovals, false, core.HarnessKindCodex)
	announce := func(status, id string) {
		t.Helper()
		probe.send(map[string]any{
			"jsonrpc": "2.0", "method": "session/update",
			"params": map[string]any{"sessionId": "plan-session", "update": map[string]any{
				"sessionUpdate": "session_info_update", "_meta": map[string]any{
					"execution": map[string]any{"version": 1, "status": status, "turnId": id},
				},
			}},
		})
		waitForRuntimeEvent(t, probe.events, func(event core.RuntimeEvent) bool {
			update, ok := acpTestsUpdateValue(t, event)
			return ok && acpTestsGet(update, "_meta", "execution", "turnId") == id
		})
	}
	start := func(id string) map[string]any {
		probe.command(acpTestsPromptRequest(id, "go"))
		prompt := probe.message()
		if prompt["method"] != "session/prompt" {
			t.Fatalf("expected prompt, got %v", prompt)
		}
		return prompt
	}
	prompt := start("original-prompt")
	announce("running", "first")
	announce("running", "second")
	probe.command(CommandRequestCancelTurnFor{RequestID: "old-stop", ActivePromptID: "original-prompt"})
	event := probe.event()
	if rejected, ok := event.(core.RuntimeEventCommandRejected); !ok || rejected.RequestID != "old-stop" || rejected.Message != core.InterruptPromptTurnChanged {
		t.Fatalf("expected a visible refusal for the stale stop, got %+v", event)
	}
	probe.noMessage()

	// Cancel on the successor's permission must leave it available to skip.
	probe.send(map[string]any{
		"jsonrpc": "2.0", "id": "next-tool", "method": "session/request_permission",
		"params": map[string]any{
			"sessionId": "plan-session",
			"toolCall":  map[string]any{"toolCallId": "next-tool", "kind": "execute", "title": "run checks"},
			"options": []any{
				map[string]any{"optionId": "approved", "name": "Allow", "kind": "allow_once"},
				map[string]any{"optionId": "decline", "name": "Skip", "kind": "reject_once"},
			},
		},
	})
	form := probe.elicitationRequested()
	if err := probe.resolve(form.ID, core.ElicitationResponse{Action: core.ElicitationResponseCancel}); err == nil || err.Error() != core.InterruptPromptTurnChanged {
		t.Fatalf("expected a handoff explanation on the open permission, got %v", err)
	}
	probe.noMessage()
	if err := probe.resolve(form.ID, core.ElicitationResponse{Action: core.ElicitationResponseDecline}); err != nil {
		t.Fatal(err)
	}
	if answer := probe.message(); answer["id"] != "next-tool" || jsonAt(answer, "result", "outcome", "optionId") != "decline" {
		t.Fatalf("expected Skip on the same permission, got %v", answer)
	}
	probe.answered(prompt)
	probe.finished()
	announce("idle", "second")

	// The next prompt owns its own native execution.
	next := start("next-prompt")
	announce("running", "third")
	probe.command(CommandRequestCancelTurnFor{RequestID: "new-stop", ActivePromptID: "next-prompt"})
	if msg := probe.message(); msg["method"] != "session/cancel" {
		t.Fatalf("expected cancel for the new turn, got %v", msg)
	}
	probe.result(next, map[string]any{"stopReason": "cancelled"})
	waitForRuntimeEvent(t, probe.events, func(event core.RuntimeEvent) bool {
		finished, ok := event.(core.RuntimeEventPromptFinished)
		return ok && finished.RequestID == "next-prompt"
	})
	// The prompt has answered but Codex still reports the stopped execution.
	plan, _, _ := bridgePlanRequest(t, core.HarnessKindCodex)
	requestPlan := func(id string) {
		probe.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "session/request_permission", "params": plan})
	}
	requestPlan("late-plan")
	if reply := probe.message(); reply["id"] != "late-plan" || jsonAt(reply, "result", "outcome", "outcome") != "cancelled" {
		t.Fatalf("late plan reply = %v", reply)
	}
	announce("running", "fourth")
	requestPlan("new-plan")
	if err := probe.answer(probe.elicitationRequested().ID); err != nil {
		t.Fatal(err)
	}
	if reply := probe.message(); reply["id"] != "new-plan" || jsonAt(reply, "result", "outcome", "optionId") != "implement_plan" {
		t.Fatalf("new plan reply = %v", reply)
	}
	probe.close()
}
