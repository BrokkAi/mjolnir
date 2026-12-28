package worker

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	schema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// parkTestRelay is a connected session that has finished one turn.
func parkTestRelay(t *testing.T, root string) *RelayCell {
	t.Helper()
	relay := parkTestReopen(t, root)
	relay.Write(func(owner *DurableRelay) {
		submitRelay(owner, "turn-command", prompt("work"))
		rtMust(owner.ClaimPendingCommands(true))
		rtMust(owner.RecordObservation(core.RelayObservationSessionUpdate{Update: agentTextChunk("all done")}))
		finishPrompt(owner, "turn-command")
	})
	return relay
}

// parkTestReopen opens the session's relay as a worker that has connected its
// agent does.
func parkTestReopen(t *testing.T, root string) *RelayCell {
	t.Helper()
	relay := readySuspendRelay(t, root)
	offered := ""
	relay.parkToolBlocker = &offered
	return NewRelayCell(relay)
}

// parkAsk sends the park question with scan as the look at the worker's
// processes. It returns the accepted command ID or the refusal.
func parkAsk(t *testing.T, relay *RelayCell, scan func(*WorkObserver) core.Observed[core.ProcessFacts]) (string, string) {
	t.Helper()
	commandID := RelayWriteValue(relay, func(owner *DurableRelay) string {
		if inquiry := owner.snapshot.CurrentParkInquiry(); inquiry != nil {
			return core.ParkQuestionCommandID(inquiry.Since)
		}
		return core.ParkQuestionCommandID(0)
	})
	observer := workFactsTestObserver("park", 4_000_000)
	envelope := relayRequest("ask", core.RelayRequestSubmit{CommandID: commandID, Command: core.RelayCommandParkQuestion{}})
	response := decidePark(context.Background(), relay, envelope, *parkRequestOf(envelope.Request), nil, &observer, nil, scan)
	switch body := response.Body.(type) {
	case core.RelayResponseBodyOk:
		if _, accepted := body.Payload.(core.RelayResponsePayloadAccepted); !accepted {
			t.Fatalf("answer %#v", body.Payload)
		}
		return commandID, ""
	case core.RelayResponseBodyError:
		if body.Error.Code != core.RelayErrorCodeInvalidState || body.Error.Message == "" {
			t.Fatalf("refusal %#v", body.Error)
		}
		return "", body.Error.Message
	}
	t.Fatalf("answer %#v", response.Body)
	return "", ""
}

func parkMustAsk(t *testing.T, relay *RelayCell) string {
	t.Helper()
	commandID, refused := parkAsk(t, relay, parkNoProcesses)
	if refused != "" {
		t.Fatalf("the question was refused: %s", refused)
	}
	return commandID
}

func parkClaimQuestion(owner *DurableRelay, commandID string) {
	claimed := rtMust(owner.ClaimPendingCommands(true))
	if len(claimed) != 1 || claimed[0].CommandID != commandID || claimed[0].HiddenPromptContext != nil {
		panic("the question was not claimed alone")
	}
}

func parkInquiryOf(relay *RelayCell) *core.ParkInquiry {
	return RelayWriteValue(relay, func(owner *DurableRelay) *core.ParkInquiry { return core.DeepClone(owner.snapshot.ParkInquiry) })
}

// parkCall is the update that shows a call of the park tool.
func parkCall() schema.SessionUpdate {
	call := schema.ToolCall{ToolCallID: "park-1", Title: "mcp__mj-util__park"}
	return schema.SessionUpdate{Kind: schema.SessionUpdateKindToolCall, ToolCall: &call}
}

// The question and the reservation are one decision: what refuses the one
// refuses the other, and only the agent's answer tells them apart.
func TestTheParkQuestionIsAskedOnlyWhenItsAnswerIsAllThatIsMissing(t *testing.T) {
	relay := parkTestRelay(t, t.TempDir())
	defer relay.Close()
	if ordinal, refused := requestPark(t, relay, "unasked-command", 0, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "not been asked") {
		t.Fatalf("parked without asking: %v %q", ordinal, refused)
	}
	busy := func(*WorkObserver) core.Observed[core.ProcessFacts] {
		return core.ObservedKnown(core.ProcessFacts{Running: 1})
	}
	if id, refused := parkAsk(t, relay, busy); id != "" || !strings.Contains(refused, "still running") {
		t.Fatalf("asked beside a running process: %q %q", id, refused)
	}
	approval := "a person would have to approve"
	relay.Write(func(owner *DurableRelay) { owner.parkToolBlocker = &approval })
	if id, refused := parkAsk(t, relay, parkNoProcesses); id != "" || refused != approval {
		t.Fatalf("asked although a person must approve: %q %q", id, refused)
	}
	offered := ""
	relay.Write(func(owner *DurableRelay) {
		owner.parkToolBlocker = &offered
		owner.snapshot.Config["mode"] = "plan"
	})
	if id, refused := parkAsk(t, relay, parkNoProcesses); id != "" || !strings.Contains(refused, "plan mode") {
		t.Fatalf("asked in plan mode: %q %q", id, refused)
	}
	relay.Write(func(owner *DurableRelay) { delete(owner.snapshot.Config, "mode") })
	// Without the look at the processes the question is never taken.
	relay.Write(func(owner *DurableRelay) {
		response := owner.Handle(relayRequest("bare", core.RelayRequestSubmit{
			CommandID: core.ParkQuestionCommandID(owner.snapshot.ParkInquiry.Since), Command: core.RelayCommandParkQuestion{}}))
		if _, refused := response.Body.(core.RelayResponseBodyError); !refused {
			t.Errorf("a question nobody vetted was taken: %#v", response.Body)
		}
	})

	// A declaration in an ordinary turn needs no question, and no idle time.
	if err := RelayWriteValue(relay, func(owner *DurableRelay) error { return owner.recordParkAnswer("") }); err == nil {
		t.Fatal("a declaration outside a turn was taken")
	}
	relay.Write(func(owner *DurableRelay) {
		submitRelay(owner, "second-command", prompt("park this session"))
		rtMust(owner.ClaimPendingCommands(true))
		rtNoErr(owner.recordParkAnswer(""))
		finishPrompt(owner, "second-command")
	})
	if ordinal, refused := requestPark(t, relay, "declared-command", time.Hour, parkNoProcesses); ordinal == nil {
		t.Fatalf("refused a session that asked to be parked: %s", refused)
	}
}

// Silence means that nothing is pending. What the agent waits for, and a turn in
// which it had no say, start another idle interval, after which it is asked
// again under a new command ID.
func TestTheEndOfTheParkQuestionDecidesWhetherTheSessionMayPark(t *testing.T) {
	prose := core.RelayObservationSessionUpdate{Update: agentTextChunk("Nothing to do.")}
	for _, row := range []struct {
		name  string
		park  bool
		steps func(owner *DurableRelay, question string)
	}{
		{"silence", true, func(owner *DurableRelay, question string) { finishPrompt(owner, question) }},
		{"prose", true, func(owner *DurableRelay, question string) {
			rtMust(owner.RecordObservation(prose))
			finishPrompt(owner, question)
		}},
		{"park", true, func(owner *DurableRelay, question string) {
			rtNoErr(owner.recordParkAnswer(""))
			finishPrompt(owner, question)
		}},
		{"other tools", true, func(owner *DurableRelay, question string) {
			rtMust(owner.RecordObservation(core.RelayObservationSessionUpdate{Update: toolCallUpdate()}))
			rtMust(owner.RecordObservation(prose))
			finishPrompt(owner, question)
		}},
		{"waiting", false, func(owner *DurableRelay, question string) {
			rtNoErr(owner.recordParkAnswer("a nightly build"))
			finishPrompt(owner, question)
		}},
		{"provider error", false, func(owner *DurableRelay, question string) {
			rtMust(owner.RecordCommandCompleted(question, core.RelayCommandOutcomePrompt{StopReason: "end_turn", Diagnostic: &core.TurnDiagnostic{Message: "overloaded"}}))
		}},
		{"quota", false, func(owner *DurableRelay, question string) {
			rtMust(owner.RecordCommandCompleted(question, core.RelayCommandOutcomePrompt{StopReason: core.QuotaStopReason}))
		}},
		{"cancelled", false, func(owner *DurableRelay, question string) {
			rtMust(owner.RecordCommandCompleted(question, core.RelayCommandOutcomePrompt{StopReason: "cancelled"}))
		}},
		{"rejected", false, func(owner *DurableRelay, question string) {
			rtMust(owner.RecordCommandRejected(question, core.OutcomeReasonAdmissionRejected, "no"))
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			relay := parkTestRelay(t, t.TempDir())
			defer relay.Close()
			question := parkMustAsk(t, relay)
			relay.Write(func(owner *DurableRelay) { parkClaimQuestion(owner, question) })
			if ordinal, _ := requestPark(t, relay, "early-command", 0, parkNoProcesses); ordinal != nil {
				t.Fatal("parked while the agent was answering")
			}
			relay.Write(func(owner *DurableRelay) { row.steps(owner, question) })
			// The question's own turn restarted the idle clock, so no session
			// has been idle for an hour now.
			ordinal, refused := requestPark(t, relay, "after-command", time.Hour, parkNoProcesses)
			if (ordinal != nil) != row.park {
				t.Fatalf("parked %t, refused %q", ordinal != nil, refused)
			}
			if row.park {
				return
			}
			relay.Write(func(owner *DurableRelay) { owner.idleFloorMs = core.EpochMillis() })
			if again := parkMustAsk(t, relay); again == question {
				t.Fatal("the next question has the ID of the last one")
			}
		})
	}
}

// parkEndAnswered runs the question's turn to an end that lets the session park.
func parkEndAnswered(t *testing.T, relay *RelayCell) *core.ParkInquiry {
	t.Helper()
	question := parkMustAsk(t, relay)
	relay.Write(func(owner *DurableRelay) {
		parkClaimQuestion(owner, question)
		finishPrompt(owner, question)
	})
	inquiry := parkInquiryOf(relay)
	if inquiry == nil || inquiry.State != core.ParkStateDone {
		t.Fatalf("inquiry %#v", inquiry)
	}
	return inquiry
}

// The answer outlives the worker. A turn, whoever starts it, forgets it.
func TestAParkAnswerOutlivesTheWorkerButNotTheNextTurn(t *testing.T) {
	root := t.TempDir()
	relay := parkTestRelay(t, root)
	before := parkEndAnswered(t, relay)
	relay.Close()

	relay = parkTestReopen(t, root)
	defer relay.Close()
	if after := parkInquiryOf(relay); !core.ValueEqual(after, before) {
		t.Fatalf("after the restart %#v, want %#v", after, before)
	}
	for _, turn := range []struct {
		name string
		run  func(owner *DurableRelay)
	}{
		{"a turn the agent started", func(owner *DurableRelay) {
			rtMust(owner.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()}))
			rtMust(owner.RecordObservation(core.RelayObservationHarnessTurnSettled{}))
		}},
		{"a prompt", func(owner *DurableRelay) {
			submitRelay(owner, "next-command", prompt("go on"))
			rtMust(owner.ClaimPendingCommands(true))
			finishPrompt(owner, "next-command")
		}},
	} {
		relay.Write(func(owner *DurableRelay) {
			next := relayStagedSnapshot(&owner.snapshot)
			next.ParkInquiry = core.DeepClone(before)
			rtNoErr(owner.commitSnapshot(next))
			turn.run(owner)
		})
		if inquiry := parkInquiryOf(relay); inquiry == nil || inquiry.State != core.ParkStateWaiting || inquiry.Since <= before.Since {
			t.Fatalf("%s left %#v", turn.name, inquiry)
		}
	}
}

// A session that was parked and is started again without a message, by a person
// who wants to look at it, waits like any other instead of parking at once.
func TestAParkedSessionThatIsReopenedWaitsAgain(t *testing.T) {
	root := t.TempDir()
	relay := parkTestRelay(t, root)
	before := parkEndAnswered(t, relay)
	if ordinal, refused := requestPark(t, relay, "park-command", 0, parkNoProcesses); ordinal == nil {
		t.Fatal(refused)
	}
	relay.Close()

	relay = parkTestReopen(t, root)
	defer relay.Close()
	if inquiry := parkInquiryOf(relay); inquiry == nil || inquiry.State != core.ParkStateWaiting || inquiry.Since <= before.Since {
		t.Fatalf("the reopened session has %#v", inquiry)
	}
	if ordinal, _ := requestPark(t, relay, "again-command", 0, parkNoProcesses); ordinal != nil {
		t.Fatal("parked again at once")
	}
}

// A question whose turn the worker did not finish is not sent late and is not
// taken for silence: the agent is asked anew.
func TestAStrandedParkQuestionIsNoAnswer(t *testing.T) {
	for _, started := range []bool{false, true} {
		root := t.TempDir()
		relay := parkTestRelay(t, root)
		question := parkMustAsk(t, relay)
		if started {
			relay.Write(func(owner *DurableRelay) { parkClaimQuestion(owner, question) })
		}
		relay.Close()

		relay = parkTestReopen(t, root)
		relay.Write(func(owner *DurableRelay) {
			if claimed := rtMust(owner.ClaimPendingCommands(true)); len(claimed) != 0 {
				t.Errorf("started %t: the restarted worker sent %#v", started, claimed)
			}
			if owner.snapshot.ActivePrompt != nil || len(owner.snapshot.QueuedPrompts) != 0 || owner.snapshot.Execution != core.RelayExecutionStateIdle {
				t.Errorf("started %t: the question is still there", started)
			}
		})
		if ordinal, refused := requestPark(t, relay, "unanswered-command", 0, parkNoProcesses); ordinal != nil || !strings.Contains(refused, "not been asked") {
			t.Fatalf("started %t: parked without an answer: %v %q", started, ordinal, refused)
		}
		again := parkMustAsk(t, relay)
		if again == question {
			t.Fatalf("started %t: the new question has the old ID", started)
		}
		relay.Write(func(owner *DurableRelay) { parkClaimQuestion(owner, again) })
		relay.Close()
	}
}

// Input that arrives while the question runs is the next turn. Nothing steers
// it into the question or hands it over as mail, on any delivery path.
func TestInputDuringTheParkQuestionIsTheNextTurn(t *testing.T) {
	relay := parkTestRelay(t, t.TempDir())
	defer relay.Close()
	question := parkMustAsk(t, relay)
	relay.Write(func(owner *DurableRelay) {
		supported := true
		owner.SetSteeringSupported(&supported)
		owner.SetAutomaticSteering(true)
		owner.SetSteeringDeliveryMode(core.HarnessKindClaude, true)
		parkClaimQuestion(owner, question)
		submitRelay(owner, "mail-command", core.RelayCommandDeliverMailboxEvent{Event: checkpointTestsParentMail("note", true)})
		submitRelay(owner, "urgent-command", prompt("do this first"))
		if controls := owner.OperationalState().TurnControls; controls != nil && controls.Primary != nil && controls.Primary.Kind != core.TurnControlKindInterrupt {
			t.Errorf("the question offers %v", controls.Primary.Kind)
		}
		if claimed := rtMust(owner.ClaimPendingCommands(true)); len(claimed) != 0 {
			t.Errorf("claimed during the question: %#v", claimed)
		}
		drained := rtMust(owner.DrainMailbox("PostToolBatch", nil)).(core.RelayResponsePayloadMailboxDrained)
		if drained.LeaseID != nil {
			t.Errorf("a tool hook took %#v", drained)
		}
		finishPrompt(owner, question)
		claimed := rtMust(owner.ClaimPendingCommands(true))
		if len(claimed) != 1 || claimed[0].CommandID != "urgent-command" || claimed[0].HiddenPromptContext == nil || !strings.Contains(*claimed[0].HiddenPromptContext, "message note") {
			t.Errorf("the next turn is %#v", claimed)
		}
		if claimed := rtMust(owner.ClaimPendingCommands(true)); len(claimed) != 0 {
			t.Errorf("delivered twice: %#v", claimed)
		}
		finishPrompt(owner, "urgent-command")
	})
}

// parkChangedMembers names the snapshot members in which two relays states
// differ, apart from the command ledger and the journal's frontier.
func parkChangedMembers(before, after *core.RelaySnapshot) []string {
	var changed []string
	for _, part := range relayDBParts {
		if part.name == "command_meta" {
			continue
		}
		for _, field := range part.fields {
			if !bytes.Equal(rtMust(relayDBEncodeField(field.value(before))), rtMust(relayDBEncodeField(field.value(after)))) {
				changed = append(changed, field.name)
			}
		}
	}
	slices.Sort(changed)
	return changed
}

// The question's turn leaves no trace in what the session's last turn left: no
// assessment, rating, reply, retry or liveness, whether it ends well or fails.
func TestTheParkQuestionLeavesTheLastTurnsStateAlone(t *testing.T) {
	quota := core.TurnDiagnostic{}
	execution := func(owner *DurableRelay, status string) {
		rtMust(owner.RecordSessionUpdate(rtSessionInfoMeta(fmt.Sprintf(`{"goal":null,"execution":{"version":1,"status":%q,"turnId":"native"}}`, status))))
	}
	for _, end := range []struct {
		name string
		run  func(owner *DurableRelay, question string)
	}{
		// Codex reports a turn of its own inside the prompt's and may end it
		// later. Every event of either is the question's.
		{"answered by Codex", func(owner *DurableRelay, question string) {
			first, digest := owner.snapshot.LatestOrdinal, owner.snapshot.LatestDigest
			execution(owner, "running")
			rtMust(owner.RecordSessionUpdate(agentTextChunk("nothing pending")))
			finishPrompt(owner, question)
			state := owner.OperationalState()
			if state.WithoutParkQuestion().Goal.Running() || state.WithoutParkQuestion().HarnessTurn != nil || !state.Goal.Running() {
				t.Error("the rest of the question's turn shows as work, or the worker's own state hides it")
			}
			execution(owner, "idle")
			for _, event := range rtMust(owner.EventsAfter(first, digest)) {
				if event.CommandID == nil || *event.CommandID != question {
					t.Errorf("event %d of the question's turn does not carry its ID: %#v", event.Ordinal, event.Observation)
				}
			}
			first, digest = owner.snapshot.LatestOrdinal, owner.snapshot.LatestDigest
			rtMust(owner.RecordObservation(core.RelayObservationWarning{Message: "later"}))
			if events := rtMust(owner.EventsAfter(first, digest)); events[0].CommandID != nil {
				t.Error("an event after the question's turn carries its ID")
			}
		}},
		{"answered", func(owner *DurableRelay, question string) {
			rtMust(owner.RecordObservation(core.RelayObservationSessionUpdate{Update: agentTextChunk("nothing pending")}))
			rtMust(owner.RecordObservation(core.RelayObservationSessionUpdate{Update: parkCall()}))
			rtNoErr(owner.recordParkAnswer(""))
			finishPrompt(owner, question)
		}},
		{"failed", func(owner *DurableRelay, question string) {
			rtMust(owner.RecordCommandCompleted(question, core.RelayCommandOutcomePrompt{StopReason: "error", Diagnostic: &quota}))
		}},
		{"rejected", func(owner *DurableRelay, question string) {
			rtMust(owner.RecordCommandRejected(question, core.OutcomeReasonAdmissionRejected, "no"))
		}},
	} {
		t.Run(end.name, func(t *testing.T) {
			relay := parkTestRelay(t, t.TempDir())
			defer relay.Close()
			before := RelayWriteValue(relay, func(owner *DurableRelay) core.RelaySnapshot {
				owner.SetHarnessTurnPolicy(HarnessTurnPolicyCodexAdapter)
				execution(owner, "idle")
				return owner.snapshot.Clone()
			})
			question := parkMustAsk(t, relay)
			relay.Write(func(owner *DurableRelay) {
				parkClaimQuestion(owner, question)
				end.run(owner, question)
				// The question ends the last reply's stream, as the transcript
				// does, so no later text joins that reply.
				if changed := parkChangedMembers(&before, &owner.snapshot); !slices.Equal(changed, []string{"idle_since_ms", "message_stream", "park_inquiry"}) {
					t.Errorf("the question changed %q", changed)
				}
			})
		})
	}
}

// A question the agent answers with work is a turn like any other: what it did
// needs a reader.
func TestAParkQuestionAnsweredWithWorkIsAnOrdinaryTurn(t *testing.T) {
	relay := parkTestRelay(t, t.TempDir())
	defer relay.Close()
	question := parkMustAsk(t, relay)
	relay.Write(func(owner *DurableRelay) {
		parkClaimQuestion(owner, question)
		rtMust(owner.RecordObservation(core.RelayObservationSessionUpdate{Update: parkCall()}))
		if !owner.snapshot.QuietParkQuestion() {
			t.Error("calling park counts as work")
		}
		rtMust(owner.RecordObservation(core.RelayObservationSessionUpdate{Update: toolCallUpdate()}))
		if owner.snapshot.QuietParkQuestion() {
			t.Error("another tool does not count as work")
		}
		rtMust(owner.RecordObservation(core.RelayObservationSessionUpdate{Update: agentTextChunk("I fixed one more thing")}))
		finishPrompt(owner, question)
		if turn := owner.snapshot.TurnCompletion; turn == nil || turn.CommandID != question {
			t.Errorf("the latest finished turn is %#v", turn)
		}
	})
}

// A legacy mode list the fold no longer reads, after the catalogue that set
// the mode dropped its selector (#3196), does not block a park question.
func TestStaleLegacyPlanDoesNotBlockParkQuestion(t *testing.T) {
	relay := parkTestRelay(t, t.TempDir())
	defer relay.Close()
	relay.Write(func(owner *DurableRelay) {
		owner.SetTurnVerdictHarness(core.HarnessKindOpenCode)
		owner.snapshot.Modes = &schema.SessionModeState{CurrentModeID: "plan"}
		inquiry := owner.snapshot.CurrentParkInquiry()
		if reason := owner.parkQuestionBlocker(core.ParkQuestionCommandID(inquiry.Since), inquiry); reason != "" {
			t.Errorf("stale legacy Plan blocker = %q", reason)
		}
		owner.snapshot.Config["mode"] = "plan"
		if reason := owner.parkQuestionBlocker(core.ParkQuestionCommandID(inquiry.Since), inquiry); !strings.Contains(reason, "plan mode") {
			t.Errorf("recorded Plan blocker = %q", reason)
		}
	})
}

func TestCodexPlanBlocksParkQuestion(t *testing.T) {
	relay := parkTestRelay(t, t.TempDir())
	defer relay.Close()
	relay.Write(func(owner *DurableRelay) {
		owner.SetTurnVerdictHarness(core.HarnessKindCodex)
		owner.snapshot.Config["collaboration_mode"] = "plan"
		inquiry := owner.snapshot.CurrentParkInquiry()
		if reason := owner.parkQuestionBlocker(core.ParkQuestionCommandID(inquiry.Since), inquiry); !strings.Contains(reason, "plan mode") {
			t.Errorf("Codex Plan blocker = %q", reason)
		}
	})
}
