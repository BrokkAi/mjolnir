package sessionruntime

import (
	"bufio"
	"errors"
	"net"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A worker that does not look at its processes is never asked to be parked,
// not even with the plain reservation it understands, because it would grant
// it over a running process. A current worker's refusal reaches the caller.
func TestParkReservationIsNeverSentToAnOlderWorker(t *testing.T) {
	controller, worker := net.Pipe()
	defer worker.Close()
	asked := make(chan core.RelayRequestEnvelope, 2)
	served := make(chan error, 1)
	go func() {
		request, err := readRequestFrame(bufio.NewReader(worker))
		if err != nil {
			served <- err
			return
		}
		asked <- request
		reason := "1 process(es) are still running"
		served <- writeResponseFrame(worker, core.RelayResponseEnvelope{
			RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion,
			Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadIdleReservation{Refused: &reason}},
		})
	}()
	client := duplexRelayClientAt(controller, SessionID, core.RelayIdleParkProtocol-1)
	defer client.Close()
	terms := core.IdleParkTerms{MinIdleMs: 60_000}
	if _, err := client.ReserveIdleForPark(t.Context(), "old", terms); !errors.Is(err, ErrIdleParkUnsupported) {
		t.Fatalf("an older worker: %v", err)
	}
	client.protocolVersion = core.RelayIdleParkProtocol
	refused, err := client.ReserveIdleForPark(t.Context(), "current", terms)
	if err != nil || refused != "1 process(es) are still running" {
		t.Fatalf("refused %q, %v", refused, err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	// The first request the worker saw is the one sent at protocol 129.
	if request, ok := (<-asked).Request.(core.RelayRequestReserveIdle); !ok || request.CommandID != "current" || request.Park == nil || *request.Park != terms {
		t.Fatalf("the worker was asked %#v", request)
	}
}
