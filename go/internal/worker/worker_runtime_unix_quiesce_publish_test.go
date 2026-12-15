// Port of the quiescence tests of mj-worker/src/worker_runtime/unix.rs
// preparation_tests that publish a suspend request.
//
// Linux and macOS only: they publish through publishAndWake, which only a
// worker that can suspend has; a Windows worker does not suspend (#1795).

//go:build linux || darwin

package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestQuiescencePartialPublicationFencesPreparation(t *testing.T) {
	root, relay := quiesceTestOpen(t)
	cut := readyCheckpoint(relay, "barrier-1")
	request := quiesceTestRequest(root, "barrier-1", cut)
	if quiescePrecheck(relay, request, nil) != nil {
		t.Fatal("the precheck answered a cut that needs a stop")
	}
	fenced := false
	answer, stop := acceptCheckedQuiesce(relay, request, func(closed bool) { fenced = closed },
		func(root string, q core.RelayRequestRequestQuiesce, setQuiesced func(bool)) (*core.SuspendRequest, error) {
			suspend := core.SuspendRequest{
				Operation: q.Operation, Worker: core.WorkerIdentity{Pid: 42, Start: 1},
				Checkout: q.Checkout, ChildSessions: q.ChildSessions,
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
		func(root string, q core.RelayRequestRequestQuiesce, set func(bool)) (*core.SuspendRequest, error) {
			suspend := core.SuspendRequest{
				Operation: q.Operation, Worker: core.WorkerIdentity{Pid: 42, Start: 1},
				Checkout: q.Checkout, ChildSessions: q.ChildSessions,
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
		func(root string, q core.RelayRequestRequestQuiesce, set func(bool)) (*core.SuspendRequest, error) {
			suspend := core.SuspendRequest{
				Operation: q.Operation, Worker: core.WorkerIdentity{Pid: 42, Start: 1},
				Checkout: q.Checkout, ChildSessions: q.ChildSessions,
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
