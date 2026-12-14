package sessionruntime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestIdleAutoParkClientProtocol(t *testing.T) {
	old := &RelayClient{protocolVersion: core.RelayProtocolIdleAutoPark - 1}
	if _, err := old.ReserveAutoParkIdle(context.Background(), "id", 12); !errors.Is(err, ErrIdleAutoParkUnsupported) {
		t.Fatalf("reserve: %v", err)
	}
	if _, err := old.CheckAutoParkProcesses(context.Background(), "id"); !errors.Is(err, ErrIdleAutoParkUnsupported) {
		t.Fatalf("processes: %v", err)
	}
	if _, err := old.ConfirmAutoParkIdle(context.Background(), "id", 4, 7); !errors.Is(err, ErrIdleAutoParkUnsupported) {
		t.Fatalf("confirm: %v", err)
	}
	controller, worker := net.Pipe()
	client := duplexRelayClient(controller, SessionID)
	client.protocolVersion = core.RelayProtocolIdleAutoPark
	defer client.Close()
	done := make(chan error, 1)
	go func() {
		defer worker.Close()
		reader := bufio.NewReader(worker)
		for i := 0; i < 3; i++ {
			request, err := readRequestFrame(reader)
			if err != nil {
				done <- err
				return
			}
			var payload core.RelayResponsePayload
			switch v := request.Request.(type) {
			case core.RelayRequestReserveAutoParkIdle:
				if i != 0 || v.CommandID != "id" || v.MinIdleMs != 12 {
					done <- fmt.Errorf("bad reservation: %+v", v)
					return
				}
				ordinal := uint64(3)
				payload = core.RelayResponsePayloadAutoParkReservation{Ordinal: &ordinal}
			case core.RelayRequestCheckAutoParkProcesses:
				if i != 1 || v.CommandID != "id" {
					done <- fmt.Errorf("bad process request: %+v", v)
					return
				}
				launch := int64(7)
				payload = core.RelayResponsePayloadAutoParkProcesses{Clean: true, LaunchReadyMs: &launch}
			case core.RelayRequestConfirmAutoParkIdle:
				if i != 2 || v.CommandID != "id" || v.ReadyCursor != 4 || v.LaunchReadyMs != 7 {
					done <- fmt.Errorf("bad confirmation: %+v", v)
					return
				}
				payload = core.RelayResponsePayloadAutoParkConfirmed{Confirmed: true}
			default:
				done <- fmt.Errorf("unexpected request %T", v)
				return
			}
			if err := writeResponseFrame(worker, core.RelayResponseEnvelope{RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion, Body: core.RelayResponseBodyOk{Payload: payload}}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	ctx := context.Background()
	reservation, err := client.ReserveAutoParkIdle(ctx, "id", 12)
	if err != nil || reservation.Ordinal == nil || *reservation.Ordinal != 3 {
		t.Fatalf("reservation: %+v, %v", reservation, err)
	}
	processes, err := client.CheckAutoParkProcesses(ctx, "id")
	if err != nil || !processes.Clean || processes.LaunchReadyMs == nil || *processes.LaunchReadyMs != 7 {
		t.Fatalf("processes: %+v, %v", processes, err)
	}
	confirmed, err := client.ConfirmAutoParkIdle(ctx, "id", 4, 7)
	if err != nil || !confirmed.Confirmed {
		t.Fatalf("confirmation: %+v, %v", confirmed, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
