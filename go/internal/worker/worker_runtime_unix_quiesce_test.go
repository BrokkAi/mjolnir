// Port of the quiescence tests of mj-worker/src/worker_runtime/unix.rs
// preparation_tests that decide a request_quiesce without a socket.

//go:build unix

package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func quiesceTestRequest(root string, barrier string, cut core.RelayCursor) core.RelayRequestRequestQuiesce {
	return core.RelayRequestRequestQuiesce{
		Operation: "operation", Checkout: root, ChildSessions: []string{},
		BarrierCommandID: barrier, Expected: cut,
	}
}

func quiesceTestOpen(t *testing.T) (string, *DurableRelay) {
	t.Helper()
	root := t.TempDir()
	relay, err := DurableRelayOpen(root, "quiesce-test", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(relay.Shutdown)
	return root, relay
}

func quiesceNoSuspendRequest(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, core.WorkerSuspendRequest)); err == nil {
		t.Fatal("a suspend request was recorded")
	}
}

func TestQuiescenceGoalJournalAndTerminalAdmissionFenceTheCut(t *testing.T) {
	root := t.TempDir()
	relay := preparationTestRelay(t, root)
	t.Cleanup(relay.Close)
	cut := RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor { return readyCheckpoint(guard, "barrier-1") })
	_, receiver := newRuntimeEventChannel(1)
	gate := receiver.gate
	request := quiesceTestRequest(root, "barrier-1", cut)
	admitted := relay.mutationGate.tryEnter()
	if admitted == nil {
		t.Fatal("the mutation gate refused an admission")
	}
	attempt := RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, gate, relay.mutationGate, request)
	})
	if !attempt.drainMore {
		t.Fatalf("an admitted mutation must be waited for: %#v", attempt)
	}
	update := func() acpschema.SessionUpdate {
		var update acpschema.SessionUpdate
		if err := json.Unmarshal([]byte(`{"sessionUpdate":"session_info_update","_meta":{"mjGoalResumePending":"resume"}}`), &update); err != nil {
			t.Fatal(err)
		}
		return update
	}
	if err := goalJournal(relay)(update()); err != nil {
		t.Fatal(err)
	}
	admitted.release()
	attempt = RelayWriteValue(relay, func(guard *DurableRelay) quiesceAttempt {
		return tryAcceptQuiesce(guard, gate, relay.mutationGate, request)
	})
	if attempt.drainMore || attempt.accepted != nil {
		t.Fatalf("the goal journal write must spoil the cut: %#v", attempt)
	}
	cut = RelayWriteValue(relay, func(guard *DurableRelay) core.RelayCursor {
		if _, _, err := guard.CancelCheckpointBarrierOnDisconnect("barrier-1"); err != nil {
			t.Fatal(err)
		}
		return readyCheckpoint(guard, "barrier-2")
	})
	RelayWriteValue(relay, func(guard *DurableRelay) struct{} {
		relay.mutationGate.mu.Lock()
		relay.mutationGate.quiesced = true
		relay.mutationGate.mu.Unlock()
		operation := "operation"
		guard.setQuiescedOperation(&operation)
		return struct{}{}
	})
	err := goalJournal(relay)(update())
	if err == nil || !strings.Contains(err.Error(), "relay session is quiescing") {
		t.Fatalf("the goal journal wrote into a quiescing relay: %v", err)
	}
	relay.Write(func(guard *DurableRelay) {
		refuses := func(what string, err error) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), "relay session is quiescing") {
				t.Errorf("%s: %v", what, err)
			}
		}
		_, err := guard.RecordSessionUpdate(update())
		refuses("record_session_update", err)
		_, err = guard.RecordObservation(core.RelayObservationSessionRestarted{})
		refuses("record_observation", err)
		refuses("agent_terminal_started", guard.AgentTerminalStarted(core.ActiveAgentTerminal{
			TerminalID: "terminal", Command: "false", StartedAtMs: 1,
		}))
		current := guard.OperationalState()
		if current.LatestOrdinal != cut.Ordinal {
			t.Errorf("latest ordinal %d, cut %d", current.LatestOrdinal, cut.Ordinal)
		}
		if current.CheckpointBarrier == nil || *current.CheckpointBarrier != "barrier-2" {
			t.Errorf("checkpoint barrier %v", current.CheckpointBarrier)
		}
		if len(current.ActiveAgentTerminals) != 0 {
			t.Errorf("active terminals %v", current.ActiveAgentTerminals)
		}
	})
}

func TestQuiescenceCompletedReceiptValidatesTheAcceptedScope(t *testing.T) {
	root, relay := quiesceTestOpen(t)
	scope := core.SuspendCapture{Operation: "op", Checkout: root, ChildSessions: []string{"child"}}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, core.SuspendReceipt{Operation: "op"}); err != nil {
		t.Fatal(err)
	}
	request := func(checkout string, children []string) core.RelayRequest {
		return core.RelayRequestRequestQuiesce{
			Operation: "op", Checkout: checkout, ChildSessions: children,
			BarrierCommandID: "barrier", Expected: core.RelayCursor{},
		}
	}
	accepted := func(request core.RelayRequest) bool {
		body := quiescePrecheck(relay, request)
		if body == nil {
			return false
		}
		ok, isOk := (*body).(core.RelayResponseBodyOk)
		if !isOk {
			return false
		}
		_, quiesced := ok.Payload.(core.RelayResponsePayloadQuiesceAccepted)
		return quiesced
	}
	rejected := func(request core.RelayRequest) bool {
		body := quiescePrecheck(relay, request)
		if body == nil {
			return false
		}
		failure, isError := (*body).(core.RelayResponseBodyError)
		return isError && failure.Error.Code == core.RelayErrorCodeInternal
	}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, scope); err != nil {
		t.Fatal(err)
	}
	if !accepted(request(root, []string{"child"})) {
		t.Fatal("a matching scope was refused")
	}
	if !rejected(request(filepath.Join(root, "wrong"), []string{"child"})) {
		t.Fatal("a wrong checkout was accepted")
	}
	if !rejected(request(root, []string{"wrong"})) {
		t.Fatal("wrong child sessions were accepted")
	}
	if err := os.Remove(filepath.Join(root, core.WorkerSuspendAccepted)); err != nil {
		t.Fatal(err)
	}
	if !rejected(request(root, []string{"child"})) {
		t.Fatal("a missing acceptance was accepted")
	}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendAccepted, "op"); err != nil {
		t.Fatal(err)
	}
	if !rejected(request(root, []string{"child"})) {
		t.Fatal("a legacy acceptance satisfied the scoped requirement")
	}
}

func TestQuiescenceRefusesASpoiledCutWithoutRecordingARequest(t *testing.T) {
	root, relay := quiesceTestOpen(t)
	cut := readyCheckpoint(relay, "barrier-1")
	if _, err := relay.RecordObservation(core.RelayObservationSessionRestarted{}); err != nil {
		t.Fatal(err)
	}
	answer, stop := acceptQuiesce(relay, quiesceTestRequest(root, "barrier-1", cut), func(bool) {})
	if !quiesceInvalidState(answer) {
		t.Fatalf("answer %#v", answer)
	}
	if stop != nil {
		t.Fatalf("stop %v", stop)
	}
	quiesceNoSuspendRequest(t, root)
}

func TestQuiescenceRefusesASpoiledCutWithAnOutstandingPermit(t *testing.T) {
	root, relay := quiesceTestOpen(t)
	cut := readyCheckpoint(relay, "barrier-1")
	if _, err := relay.RecordObservation(core.RelayObservationSessionRestarted{}); err != nil {
		t.Fatal(err)
	}
	sender, receiver := newRuntimeEventChannel(1)
	permit, err := sender.Reserve(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer permit.Release()
	mutationGate := &quiesceMutationGate{}
	mutation := mutationGate.tryEnter()
	if mutation == nil {
		t.Fatal("the mutation gate refused an admission")
	}
	decision := tryAcceptQuiesce(relay, receiver.gate, mutationGate, quiesceTestRequest(root, "barrier-1", cut))
	if decision.drainMore || decision.accepted != nil || !quiesceInvalidState(decision.answer) {
		t.Fatalf("a spoiled cut must be refused immediately: %#v", decision)
	}
	quiesceNoSuspendRequest(t, root)
	mutation.release()
	if again := mutationGate.tryEnter(); again == nil {
		t.Fatal("the refusal fenced the mutation gate")
	}
}

func TestQuiescenceNativeAgentSpawnSpoilsTheCutForClose(t *testing.T) {
	root, relay := quiesceTestOpen(t)
	cut := readyCheckpoint(relay, "barrier-1")
	if _, err := relay.RecordObservation(core.RelayObservationNativeAgent{Event: core.NativeAgentEventSpawned{
		SessionID: "child", Name: "child", Task: "work",
	}}); err != nil {
		t.Fatal(err)
	}
	if relay.OperationalState().LatestOrdinal <= cut.Ordinal {
		t.Fatal("the spawn did not advance the journal")
	}
	_, receiver := newRuntimeEventChannel(1)
	decision := tryAcceptQuiesce(relay, receiver.gate, &quiesceMutationGate{}, quiesceTestRequest(root, "barrier-1", cut))
	if decision.drainMore || decision.accepted != nil || !quiesceInvalidState(decision.answer) {
		t.Fatalf("a spawn must spoil the cut: %#v", decision)
	}
	response := relay.Handle(relayRequest("close", core.RelayRequestSubmit{
		CommandID: "close-command",
		Command:   core.RelayCommandClose{BarrierCommandID: "barrier-1", Expected: cut},
	}))
	if !quiesceInvalidState(response.Body) {
		t.Fatalf("close at the spoiled cut: %#v", response.Body)
	}
}

func TestQuiescencePartialPublicationFencesPreparation(t *testing.T) {
	root, relay := quiesceTestOpen(t)
	cut := readyCheckpoint(relay, "barrier-1")
	request := quiesceTestRequest(root, "barrier-1", cut)
	if quiescePrecheck(relay, request) != nil {
		t.Fatal("the precheck answered a cut that needs a stop")
	}
	fenced := false
	answer, stop := acceptCheckedQuiesce(relay, request, func(closed bool) { fenced = closed },
		func(root, operation, checkout string, childSessions []string, setQuiesced func(bool)) (*core.SuspendRequest, error) {
			suspend := core.SuspendRequest{
				Operation: operation, Worker: core.WorkerIdentity{Pid: 42, Start: 1},
				Checkout: checkout, ChildSessions: childSessions,
			}
			err := publishAndWake(root, &suspend, setQuiesced, func(root string, request *core.SuspendRequest) error {
				if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, *request); err != nil {
					return err
				}
				return os.ErrInvalid
			}, func() {})
			if err != nil {
				return nil, err
			}
			return &suspend, nil
		})
	if _, failed := answer.(core.RelayResponseBodyError); !failed {
		t.Fatalf("answer %#v", answer)
	}
	if stop == nil || stop.Operation != "operation" {
		t.Fatalf("stop %v", stop)
	}
	if !fenced {
		t.Fatal("a durable request must fence preparation")
	}
}

func TestQuiescenceUnreadablePublicationFencesWithoutInventingAStop(t *testing.T) {
	root, relay := quiesceTestOpen(t)
	cut := readyCheckpoint(relay, "barrier-1")
	fenced, woke := false, false
	answer, stop := acceptCheckedQuiesce(relay, quiesceTestRequest(root, "barrier-1", cut), func(closed bool) { fenced = closed },
		func(root, operation, checkout string, children []string, set func(bool)) (*core.SuspendRequest, error) {
			suspend := core.SuspendRequest{
				Operation: operation, Worker: core.WorkerIdentity{Pid: 42, Start: 1},
				Checkout: checkout, ChildSessions: children,
			}
			err := publishAndWake(root, &suspend, set, func(root string, _ *core.SuspendRequest) error {
				if err := os.WriteFile(filepath.Join(root, core.WorkerSuspendRequest), []byte("not json"), 0o666); err != nil {
					return err
				}
				return os.ErrInvalid
			}, func() { woke = true })
			if err != nil {
				return nil, err
			}
			return &suspend, nil
		})
	if _, failed := answer.(core.RelayResponseBodyError); !failed {
		t.Fatalf("answer %#v", answer)
	}
	if stop != nil {
		t.Fatalf("stop %v", stop)
	}
	if !fenced || !woke {
		t.Fatalf("fenced %v, woke %v", fenced, woke)
	}
}

func TestQuiescenceUnpublishedFailureKeepsRelayAdmissionOpen(t *testing.T) {
	root, relay := quiesceTestOpen(t)
	cut := readyCheckpoint(relay, "barrier-1")
	mutationGate := &quiesceMutationGate{}
	mutationGate.mu.Lock()
	_, stopped := acceptCheckedQuiesce(relay, quiesceTestRequest(root, "barrier-1", cut),
		func(closed bool) { mutationGate.quiesced = closed },
		func(root, operation, checkout string, children []string, set func(bool)) (*core.SuspendRequest, error) {
			suspend := core.SuspendRequest{
				Operation: operation, Worker: core.WorkerIdentity{Pid: 42, Start: 1},
				Checkout: checkout, ChildSessions: children,
			}
			err := publishAndWake(root, &suspend, set, func(string, *core.SuspendRequest) error {
				return os.ErrInvalid
			}, func() {})
			if err != nil {
				return nil, err
			}
			return &suspend, nil
		})
	mutationGate.mu.Unlock()
	if stopped != nil {
		t.Fatalf("stop %v", stopped)
	}
	if guard := mutationGate.tryEnter(); guard == nil {
		t.Fatal("an unpublished failure fenced the mutation gate")
	}
	if relay.isQuiesced() {
		t.Fatal("an unpublished failure quiesced the relay")
	}
	response := relay.Handle(relayRequest("submit", core.RelayRequestSubmit{
		CommandID: "new-prompt",
		Command:   core.RelayCommandPrompt{Prompt: startupTextPrompt("work")},
	}))
	ok, isOk := response.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("submit after an unpublished failure: %#v", response.Body)
	}
	if _, accepted := ok.Payload.(core.RelayResponsePayloadAccepted); !accepted {
		t.Fatalf("submit after an unpublished failure: %#v", ok.Payload)
	}
}
