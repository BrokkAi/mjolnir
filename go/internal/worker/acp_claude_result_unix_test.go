//go:build unix || windows

// Port of the #[cfg(unix)] items of mj-worker/src/acp/claude_result_tests.rs:
// the runtime's events recorded into a real durable relay.

package worker

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type claudeRelayPeer struct {
	probe    *claudeProbe
	relay    *RelayCell
	inFlight map[string]core.RelayCommand
}

func newClaudeRelayPeer(t *testing.T) *claudeRelayPeer {
	t.Helper()
	return newClaudeRelayPeerOver(t, 64*1024)
}

// newClaudeRelayPeerOver is newClaudeRelayPeer over a duplex of capacity
// bytes.
func newClaudeRelayPeerOver(t *testing.T, capacity int) *claudeRelayPeer {
	t.Helper()
	durable, err := openRelay(t, t.TempDir(), claudeSession, "test")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	durable.SetBackgroundWorkPolicy(BackgroundWorkPolicyAirTasks)
	relay := NewRelayCell(durable)
	owner := weak.Make(relay)
	peer := &claudeRelayPeer{
		probe:    openClaudeProbeOver(t, false, &owner, capacity),
		relay:    relay,
		inFlight: map[string]core.RelayCommand{},
	}
	for {
		if _, configured := peer.event().(core.RuntimeEventSessionConfigured); configured {
			break
		}
	}
	return peer
}

func (p *claudeRelayPeer) event() core.RuntimeEvent {
	p.probe.t.Helper()
	event := p.probe.event()
	if _, err := recordRuntimeEvent(p.relay, p.inFlight, event); err != nil {
		p.probe.t.Fatal(err)
	}
	return event
}

func (p *claudeRelayPeer) prompt() map[string]any {
	p.probe.t.Helper()
	command := core.RelayCommandPrompt{Prompt: textPrompt("start background work")}
	var claimed []core.ClaimedRelayCommand
	var err error
	p.relay.Write(func(relay *DurableRelay) {
		submitRelay(relay, "prompt-1", command)
		claimed, err = relay.ClaimPendingCommands(true)
	})
	if err != nil || len(claimed) != 1 {
		p.probe.t.Fatalf("claimed = %#v, err = %v", claimed, err)
	}
	p.inFlight["prompt-1"] = command
	return p.probe.prompt("prompt-1", "start background work")
}

func (p *claudeRelayPeer) finished() {
	p.probe.t.Helper()
	for {
		if _, finished := p.event().(core.RuntimeEventPromptFinished); finished {
			return
		}
	}
}

func (p *claudeRelayPeer) waitFor(matches func(core.RuntimeEvent) bool) {
	p.probe.t.Helper()
	for !matches(p.event()) {
	}
}

func isClaudeTurnResult(event core.RuntimeEvent) bool {
	_, ok := event.(core.RuntimeEventClaudeTurnResult)
	return ok
}

func isAirTaskChanged(event core.RuntimeEvent) bool {
	_, ok := event.(core.RuntimeEventAirTaskChanged)
	return ok
}

func (p *claudeRelayPeer) taskCompleted(taskID string) {
	p.probe.t.Helper()
	p.probe.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
		"sessionId": claudeSession, "update": map[string]any{"sessionUpdate": "async_task_state_update",
			"asyncTaskId": taskID, "state": "completed"},
	}})
}

// Hold an approved reply on the probe's live bridge until the test releases it.
func (p *claudeRelayPeer) holdGuardianReply(t *testing.T) (PendingElicitations, func()) {
	t.Helper()
	owner := p.probe.operatorAway
	state := owner.lockState()
	var pending PendingElicitations
	if len(state.bridges) == 1 {
		for id := range state.bridges {
			pending.bridge = &PendingBridge{owner: owner, id: id}
		}
	}
	owner.mu.Unlock()
	if pending.bridge == nil {
		t.Fatal("expected one live bridge")
	}
	ticket := pending.approvals().beginReview()
	if ticket == nil {
		t.Fatal("the bridge refused a review before cancellation")
	}
	withdrawn, finish := ticket.settleAllow(t.Context())
	t.Cleanup(finish)
	if withdrawn {
		t.Fatal("the reply should precede the interrupt")
	}
	return pending, finish
}

func TestClaudeLifecycleStopOrdersApprovalsAcrossPendingResults(t *testing.T) {
	for _, announced := range []bool{false, true} {
		peer := newClaudeRelayPeer(t)
		if announced {
			peer.probe.autonomousTurn("owned")
			peer.waitFor(isAirTaskChanged)
		} else {
			peer.relay.Write(func(r *DurableRelay) {
				rtMust(r.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
			})
		}
		peer.relay.Write(func(r *DurableRelay) {
			submitRelay(r, "lifecycle-stop", core.RelayCommandCancelTurn{})
		})
		claim := rtMust(claimPendingForDispatch(peer.relay, true, 1, nil))
		rtEqual(t, len(claim.pending), 1)
		stop, ok := claim.pending[0].command.(CommandRequestCancelUnpromptedTurn)
		if !ok {
			t.Fatal("lifecycle Stop did not retain its autonomous target")
		}
		peer.inFlight[stop.RequestID] = core.RelayCommandCancelTurn{}
		peer.probe.command(stop)
		if peer.probe.message()["method"] != "session/cancel" {
			t.Fatal("expected a stop")
		}
		peer.waitFor(func(event core.RuntimeEvent) bool {
			_, ok := event.(core.RuntimeEventCancelApplied)
			return ok
		})
		ask := func(id string) {
			request := guardianReservationRequest()
			request.SessionID = claudeSession
			peer.probe.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": "session/request_permission", "params": request})
		}
		ask("late")
		if reply := peer.probe.message(); jsonAt(reply, "result", "outcome", "outcome") != "cancelled" {
			t.Fatalf("the stopped turn reopened a form: %v", reply)
		}
		// The reader sees the result before the coordinator records it.
		// A raw result alone cannot settle an announced cycle.
		peer.probe.sdkResult(claudeSuccess("task-notification"))
		if announced {
			ask("trailing")
			peer.waitFor(isClaudeTurnResult)
			if reply := peer.probe.message(); jsonAt(reply, "result", "outcome", "outcome") != "cancelled" {
				t.Fatalf("trailing result released approvals: %v", reply)
			}
			peer.taskCompleted("owned")
		}
		ask("successor")
		peer.probe.noMessage(30 * time.Millisecond)
		if announced {
			peer.waitFor(isAirTaskChanged)
		} else {
			peer.waitFor(isClaudeTurnResult)
		}
		form := peer.probe.elicitationRequested()
		rtNoErr(peer.probe.resolve(form.ID, core.ElicitationResponse{Action: core.ElicitationResponseDecline}))
		if reply := peer.probe.message(); reply["id"] != "successor" || jsonAt(reply, "result", "outcome", "optionId") != "reject" {
			t.Fatalf("expected an answerable successor form, got %v", reply)
		}
	}
}

func TestAutonomousInterruptRechecksTheTurnInTheACPInbox(t *testing.T) {
	for _, when := range []string{"current", "already settled", "settled during reply", "current after reply"} {
		peer := newClaudeRelayPeer(t)
		var target core.TurnInterruptTarget
		claimed := RelayWriteValue(peer.relay, func(relay *DurableRelay) []core.ClaimedRelayCommand {
			ordinal := rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1}))
			target = core.TurnInterruptTargetAutonomous{StartOrdinal: ordinal}
			submitRelay(relay, "exact-interrupt", core.RelayCommandCancelTurnTarget{Target: target})
			return rtMust(relay.ClaimPendingCommands(true))
		})
		rtEqual(t, len(claimed), 1)
		advance := func() {
			peer.relay.Write(func(relay *DurableRelay) {
				rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{}))
				rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 2}))
			})
		}
		if when == "already settled" {
			advance()
		}
		var pending PendingElicitations
		var finish func()
		if when == "settled during reply" || when == "current after reply" {
			pending, finish = peer.holdGuardianReply(t)
		}
		releases := peer.relay.Releases()
		peer.probe.command(CommandRequestCancelUnpromptedTurn{RequestID: "exact-interrupt", Target: target})
		if finish != nil {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			err := releases.Changed(ctx)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			if ticket := pending.approvals().beginReview(); ticket == nil {
				t.Fatal("permissions withdrawn before the approved reply finished")
			} else {
				ticket.Close()
			}
			if when == "settled during reply" {
				advance()
			}
			finish()
		}
		var event core.RuntimeEvent
		for {
			event = peer.probe.event()
			if rejected, ok := event.(core.RuntimeEventCommandRejected); ok && rejected.RequestID == "exact-interrupt" {
				break
			}
			if applied, ok := event.(core.RuntimeEventCancelApplied); ok && applied.RequestID == "exact-interrupt" {
				break
			}
		}
		if when == "already settled" || when == "settled during reply" {
			if _, ok := event.(core.RuntimeEventCommandRejected); !ok {
				t.Fatalf("event = %#v", event)
			}
		} else {
			if _, ok := event.(core.RuntimeEventCancelApplied); !ok {
				t.Fatalf("event = %#v", event)
			}
			if message := peer.probe.message(); message["method"] != "session/cancel" {
				t.Fatalf("message = %v", message)
			}
			if finish != nil {
				late := pending.approvals().register(pendingTestQuestion("late"), "", AwayRequestPlan{})
				if late != nil || pending.approvals().beginReview() != nil {
					t.Fatal("approved requests reopened before the stopped Claude cycle ended")
				}
			}
			// The result can reach the relay before CancelApplied does.
			result := cycleResult(t, "task-notification")
			rtNoErr(RelayWriteValue(peer.relay, func(relay *DurableRelay) error {
				return relay.ClaudeTurnResult(&result)
			}))
			last := RelayReadValue(peer.relay, func(relay *DurableRelay) core.RelayObservation {
				return rtLastObservation(t, relay)
			})
			rtEqual(t, last.(core.RelayObservationHarnessTurnSettled).Autonomous.StopReason, "cancelled")
			if finish != nil {
				ticket := pending.approvals().beginReview()
				if ticket == nil {
					t.Fatal("approval withdrawal outlived the stopped Claude cycle")
				}
				ticket.Close()
			}
		}
	}
}

// The relay writer never waits on the harness: session/cancel is written to the
// harness's stdin after the writer op that checks the turn, so a harness that
// has stopped reading a full pipe does not stop the relay from recording.
func TestUnpromptedCancelLeavesTheRelayWriterFreeWhileTheHarnessStdinIsFull(t *testing.T) {
	peer := newClaudeRelayPeerOver(t, 16)
	var startOrdinal uint64
	var claimed []core.ClaimedRelayCommand
	var err error
	peer.relay.Write(func(relay *DurableRelay) {
		var ordinal uint64
		ordinal, err = relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1})
		if err != nil {
			return
		}
		startOrdinal = ordinal
		submitRelay(relay, "exact-interrupt", core.RelayCommandCancelTurnTarget{
			Target: core.TurnInterruptTargetAutonomous{StartOrdinal: startOrdinal},
		})
		claimed, err = relay.ClaimPendingCommands(true)
	})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claimed = %#v, err = %v", claimed, err)
	}
	pending, finish := peer.holdGuardianReply(t)
	finish()
	old := pending.approvals().register(pendingTestQuestion("old"), "", AwayRequestPlan{})
	stdin := peer.probe.agentStream.in
	stdin.hold(true)
	t.Cleanup(func() { stdin.hold(false) })
	peer.probe.command(CommandRequestCancelUnpromptedTurn{
		RequestID: "exact-interrupt",
		Target:    core.TurnInterruptTargetAutonomous{StartOrdinal: startOrdinal},
	})
	for deadline := time.Now().Add(5 * time.Second); !stdin.full(); {
		if time.Now().After(deadline) {
			t.Fatal("the runtime never wrote session/cancel into the full pipe")
		}
		time.Sleep(time.Millisecond)
	}
	read := make(chan struct{})
	go func() {
		peer.relay.Read(func(*DurableRelay) {})
		close(read)
	}()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay writer waits on the harness's stdin")
	}
	peer.relay.Write(func(relay *DurableRelay) {
		rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnSettled{}))
		rtMust(relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 2}))
	})
	if acpTestsAnswerState(old) != "empty" {
		t.Fatal("old form was answered before the cancel write completed")
	}
	next := pending.approvals().register(pendingTestQuestion("next"), "", AwayRequestPlan{})
	stdin.hold(false)
	for {
		event := peer.probe.event()
		if applied, ok := event.(core.RuntimeEventCancelApplied); ok && applied.RequestID == "exact-interrupt" {
			break
		}
	}
	if message := peer.probe.message(); message["method"] != "session/cancel" {
		t.Fatalf("message = %v", message)
	}
	if acpTestsAnswerState(old) != "closed" || acpTestsAnswerState(next) != "empty" {
		t.Fatal("cancel must close only the stopped turn's forms")
	}
}

// Notification ingress can outrun the prompt loop even though the adapter
// emits the response first. The relay restores that order before queue
// claims.
func TestAnAutonomousSpawnWaitsForThePromptBoundaryUnlessItAlreadyEnded(t *testing.T) {
	for _, endedFirst := range []bool{false, true} {
		peer := newClaudeRelayPeer(t)
		prompt := peer.prompt()
		peer.probe.chunk("Started background work.")
		peer.probe.sdkResult(claudeSuccess("human"))
		peer.waitFor(isClaudeTurnResult)
		{
			var state core.RelayOperationalState
			peer.relay.Write(func(relay *DurableRelay) {
				state = relay.OperationalState()
			})
			if state.ActivePrompt == nil || state.HarnessTurn != nil || state.Execution != core.RelayExecutionStateRunning {
				t.Fatalf("state = %+v", state)
			}
		}
		peer.probe.autonomousTurn("next-turn")
		peer.waitFor(isAirTaskChanged)
		if endedFirst {
			peer.taskCompleted("next-turn")
			peer.waitFor(isAirTaskChanged)
		}
		{
			var controls *core.TurnControls
			peer.relay.Write(func(relay *DurableRelay) {
				if relay.OperationalState().HarnessTurn != nil {
					t.Fatal("no harness turn starts inside the prompt")
				}
				submitRelay(relay, "queued-prompt", core.RelayCommandPrompt{Prompt: textPrompt("next request")})
				claimed, err := relay.ClaimPendingCommands(true)
				if err != nil || len(claimed) != 0 {
					t.Fatalf("claimed = %#v, err = %v", claimed, err)
				}
				controls = relay.OperationalState().TurnControls
			})
			if controls == nil || !reflect.DeepEqual(controls.Interrupt, core.RelayCommand(core.RelayCommandCancelTurn{})) ||
				controls.Primary == nil || !reflect.DeepEqual(controls.Primary.Command, core.RelayCommand(core.RelayCommandCancelTurn{})) {
				t.Fatalf("controls = %#v", controls)
			}
		}
		peer.probe.result(prompt, map[string]any{"stopReason": "end_turn"})
		peer.finished()
		{
			peer.relay.Write(func(relay *DurableRelay) {
				if (relay.OperationalState().HarnessTurn != nil) != !endedFirst {
					t.Fatalf("harness turn = %v, ended first = %v", relay.OperationalState().HarnessTurn, endedFirst)
				}
				events, err := relay.EventsAfter(0, core.RelayEventGenesisDigest)
				if err != nil {
					t.Fatal(err)
				}
				boundary, start := -1, -1
				for i, event := range events {
					switch observation := event.Observation.(type) {
					case core.RelayObservationCommandCompleted:
						if observation.CommandID == "prompt-1" && boundary < 0 {
							boundary = i
						}
					case core.RelayObservationHarnessTurnStarted:
						if start < 0 {
							start = i
						}
					default:
					}
				}
				if boundary < 0 {
					t.Fatal("the prompt completed")
				}
				claimed, err := relay.ClaimPendingCommands(true)
				if err != nil {
					t.Fatal(err)
				}
				if endedFirst {
					if start >= 0 {
						t.Fatal("no harness turn started")
					}
					if len(claimed) == 0 || claimed[0].CommandID != "queued-prompt" {
						t.Fatalf("claimed = %#v", claimed)
					}
				} else {
					if start <= boundary {
						t.Fatalf("start = %d, boundary = %d", start, boundary)
					}
					if len(claimed) != 0 {
						t.Fatalf("claimed = %#v", claimed)
					}
				}
			})
		}
		if !endedFirst {
			peer.probe.chunk("Autonomous answer")
			peer.probe.sdkResult(claudeSuccess("task-notification"))
			peer.waitFor(isClaudeTurnResult)
			var claimed []core.ClaimedRelayCommand
			var err error
			peer.relay.Write(func(relay *DurableRelay) {
				claimed, err = relay.ClaimPendingCommands(true)
			})
			if err != nil || len(claimed) != 0 {
				t.Fatalf("claimed = %#v, err = %v", claimed, err)
			}
			peer.taskCompleted("next-turn")
			peer.waitFor(isAirTaskChanged)
			peer.relay.Write(func(relay *DurableRelay) {
				claimed, err = relay.ClaimPendingCommands(true)
			})
			if err != nil || len(claimed) == 0 || claimed[0].CommandID != "queued-prompt" {
				t.Fatalf("claimed = %#v, err = %v", claimed, err)
			}
		}
		peer.probe.close()
	}
}

func TestANativeChildCanSendOutputAndRequestPermissionAfterThePromptResponse(t *testing.T) {
	peer := newClaudeRelayPeer(t)
	prompt := peer.prompt()
	peer.probe.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
		"sessionId": claudeSession, "update": map[string]any{"sessionUpdate": "subagent_spawned", "subagentSessionId": "child",
			"name": "review", "task": "inspect source", "capabilities": map[string]any{}},
	}})
	peer.probe.chunk("The child is reviewing.")
	peer.probe.result(prompt, map[string]any{"stopReason": "end_turn"})
	peer.finished()
	childState := func() core.NativeAgentState {
		return RelayWriteValue(peer.relay, func(relay *DurableRelay) core.NativeAgentState {

			state := relay.OperationalState()
			if state.ActivePrompt != nil {
				t.Fatal("the prompt ended")
			}
			for _, agent := range state.NativeAgents {
				if agent.SessionID == "child" {
					return agent.State
				}
			}
			t.Fatal("the child is known")
			return ""
		})
	}
	if state := childState(); state != core.NativeAgentStateRunning {
		t.Fatalf("child = %v", state)
	}
	peer.probe.send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
		"sessionId": "child", "update": map[string]any{"sessionUpdate": "agent_message_chunk",
			"content": map[string]any{"type": "text", "text": "Still reviewing."}},
	}})
	peer.waitFor(func(event core.RuntimeEvent) bool {
		native, ok := event.(core.RuntimeEventNativeAgent)
		if !ok {
			return false
		}
		_, update := native.Event.(core.NativeAgentEventUpdate)
		return update
	})
	peer.probe.send(map[string]any{"jsonrpc": "2.0", "id": "child-permission", "method": "session/request_permission",
		"params": map[string]any{"sessionId": "child", "toolCall": map[string]any{"toolCallId": "child-read", "title": "Read source", "kind": "read"},
			"options": []any{map[string]any{"optionId": "approve", "name": "Approve once", "kind": "allow_once"},
				map[string]any{"optionId": "reject", "name": "Reject", "kind": "reject_once"}}},
	})
	var request core.ElicitationRequest
	peer.waitFor(func(event core.RuntimeEvent) bool {
		requested, ok := event.(core.RuntimeEventElicitationRequested)
		request = requested.Request
		return ok
	})
	if !strings.Contains(request.Message, "child") {
		t.Fatalf("message = %s", request.Message)
	}
	// Hard-won: 509af374e: a child's call ID can match an unrelated parent row.
	if request.ToolPermission.ToolCallID != nil {
		t.Fatalf("tool call id = %v", *request.ToolPermission.ToolCallID)
	}
	if err := peer.probe.resolve(request.ID, core.ElicitationResponse{Action: core.ElicitationResponseDecline}); err != nil {
		t.Fatal(err)
	}
	answer := peer.probe.message()
	if answer["id"] != "child-permission" || jsonAt(answer, "result", "outcome", "optionId") != "reject" {
		t.Fatalf("answer = %v", answer)
	}
	{
		var state core.RelayOperationalState
		peer.relay.Write(func(relay *DurableRelay) {
			state = relay.OperationalState()
		})
		if state.ActivePrompt != nil || state.HarnessTurn != nil {
			t.Fatalf("state = %+v", state)
		}
	}
	if state := childState(); state != core.NativeAgentStateRunning {
		t.Fatalf("child = %v", state)
	}
	peer.probe.close()
}

// #1137: the cancellation acknowledgement and an SDK cycle result can arrive
// while Claude's prompt is still running. Only the prompt response lets the
// worker claim the Move's checkpoint; the controller needs no idle guess.
func TestAMoveCheckpointWaitsForTheCancelledClaudePromptResponse(t *testing.T) {
	durable, err := openRelay(t, t.TempDir(), claudeSession, "test")
	if err != nil {
		t.Fatal(err)
	}
	durable.SetHarnessTurnPolicy(HarnessTurnPolicyClaudeAdapter)
	relay := NewRelayCell(durable)
	inFlight := map[string]core.RelayCommand{}
	probe := newClaudeProbe(t)
	record := func(event core.RuntimeEvent) {
		t.Helper()
		if _, err := recordRuntimeEvent(relay, inFlight, event); err != nil {
			t.Fatal(err)
		}
	}
	for {
		event := probe.event()
		_, configured := event.(core.RuntimeEventSessionConfigured)
		record(event)
		if configured {
			break
		}
	}
	command := core.RelayCommandPrompt{Prompt: textPrompt("go")}
	{
		relay.Write(func(guard *DurableRelay) {
			submitRelay(guard, "prompt-1", command)
			claimed, err := guard.ClaimPendingCommands(true)
			if err != nil || len(claimed) == 0 || claimed[0].CommandID != "prompt-1" {
				t.Fatalf("claimed = %#v, err = %v", claimed, err)
			}
			reason := "Move"
			submitRelay(guard, "move-cut", core.RelayCommandBeginCheckpoint{Reason: &reason})
			submitRelay(guard, "cancel-1", core.RelayCommandCancelTurn{})
			claimed, err = guard.ClaimPendingCommands(true)
			if err != nil || len(claimed) != 1 || claimed[0].CommandID != "cancel-1" {
				t.Fatalf("claimed = %#v, err = %v", claimed, err)
			}
		})
	}
	inFlight["prompt-1"] = command
	inFlight["cancel-1"] = core.RelayCommandCancelTurn{}
	prompt := probe.prompt("prompt-1", "go")
	probe.command(CommandRequestCancel{RequestID: "cancel-1"})
	if message := probe.message(); message["method"] != "session/cancel" {
		t.Fatalf("message = %v", message)
	}
	probe.sdkResult(claudeSuccess("human"))
	// Cross the pipe buffer boundary while the cancelled prompt still owns
	// work.
	probe.chunk(strings.Repeat("still working ", 8192))
	acknowledged, cycleResult, outputReceived := false, false, false
	for !(acknowledged && cycleResult && outputReceived) {
		event := probe.event()
		switch event := event.(type) {
		case core.RuntimeEventCancelApplied:
			acknowledged = true
		case core.RuntimeEventClaudeTurnResult:
			cycleResult = true
		case core.RuntimeEventSessionUpdate:
			if jsonAt(decodeJSONValue(t, event.Update), "sessionUpdate") == "agent_message_chunk" {
				outputReceived = true
			}
		case core.RuntimeEventPromptFinished:
			t.Fatal("the cancelled prompt has not answered")
		default:
		}
		record(event)
		var claimed []core.ClaimedRelayCommand
		var err error
		var state core.RelayOperationalState
		relay.Write(func(guard *DurableRelay) {
			claimed, err = guard.ClaimPendingCommands(true)
			state = guard.OperationalState()
		})
		if err != nil || len(claimed) != 0 || state.CheckpointReady != nil || state.ActivePrompt == nil {
			t.Fatalf("claimed = %#v, err = %v, state = %+v", claimed, err, state)
		}
	}
	probe.result(prompt, map[string]any{"stopReason": "cancelled"})
	for {
		event := probe.event()
		_, finished := event.(core.RuntimeEventPromptFinished)
		record(event)
		if finished {
			break
		}
	}
	{
		var state core.RelayOperationalState
		relay.Write(func(guard *DurableRelay) {
			claimed, err := guard.ClaimPendingCommands(true)
			if err != nil || len(claimed) != 1 || claimed[0].CommandID != "move-cut" {
				t.Fatalf("claimed = %#v, err = %v", claimed, err)
			}
			if _, err := guard.RecordCheckpointReady("move-cut"); err != nil {
				t.Fatal(err)
			}
			state = guard.OperationalState()
		})
		if state.CheckpointReady == nil || state.ActivePrompt != nil {
			t.Fatalf("state = %+v", state)
		}
	}
	probe.close()
}
