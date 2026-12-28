package sessionruntime

import (
	"bufio"
	"context"
	"net"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A worker answers a marker read with the ordinal it accepted the marker at.
// Ordinal 0 is a present marker, and only an absent ordinal means missing. An
// error from the worker proves nothing, so no receipt comes with it.
func TestParkedMoveReceiptReadsMarkersFromTheRelay(t *testing.T) {
	const moveID = "move-1"
	zero, five := uint64(0), uint64(5)
	applied, started := core.ParkedMoveAppliedMarker(moveID), core.ParkedMoveStartedMarker(moveID)
	tests := []struct {
		name       string
		sourceHeld bool
		ordinals   map[string]*uint64
		failing    string
		want       *store.ParkedMoveReceipt
		wantAsked  []string
	}{
		{
			name:       "applied marker at ordinal zero is present and ends the search",
			sourceHeld: true,
			ordinals:   map[string]*uint64{applied: &zero, started: &five},
			want:       &store.ParkedMoveReceipt{MoveID: moveID, BootID: "boot-1", State: store.ParkedMoveApplied},
			wantAsked:  []string{applied},
		},
		{
			name:      "no applied marker and no parked source is missing without asking for the started marker",
			ordinals:  map[string]*uint64{started: &five},
			want:      &store.ParkedMoveReceipt{MoveID: moveID, BootID: "boot-1", State: store.ParkedMoveMissing},
			wantAsked: []string{applied},
		},
		{
			name:       "started marker at ordinal zero with a parked source is started",
			sourceHeld: true,
			ordinals:   map[string]*uint64{started: &zero},
			want:       &store.ParkedMoveReceipt{MoveID: moveID, BootID: "boot-1", State: store.ParkedMoveStarted},
			wantAsked:  []string{applied, started},
		},
		{
			name:       "neither marker with a parked source is missing",
			sourceHeld: true,
			want:       &store.ParkedMoveReceipt{MoveID: moveID, BootID: "boot-1", State: store.ParkedMoveMissing},
			wantAsked:  []string{applied, started},
		},
		{
			name:       "an error reading the applied marker returns no receipt",
			sourceHeld: true,
			failing:    applied,
			wantAsked:  []string{applied},
		},
		{
			name:       "an error reading the started marker returns no receipt",
			sourceHeld: true,
			failing:    started,
			wantAsked:  []string{applied, started},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			controller, worker := net.Pipe()
			defer controller.Close()
			asked := make(chan string, 4)
			go func() {
				defer worker.Close()
				reader := bufio.NewReader(worker)
				for {
					request, err := readRequestFrame(reader)
					if err != nil {
						close(asked)
						return
					}
					commandID := request.Request.(core.RelayRequestReadQueuedCommand).CommandID
					asked <- commandID
					body := core.RelayResponseBody(core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadQueuedCommand{
						AcceptedOrdinal: test.ordinals[commandID],
					}})
					if commandID == test.failing {
						body = core.RelayError(core.RelayErrorCodeInvalidState, "the relay cannot read its journal", false, nil)
					}
					if err := writeResponseFrame(worker, core.RelayResponseEnvelope{
						RequestID: request.RequestID, ProtocolVersion: request.ProtocolVersion, Body: body,
					}); err != nil {
						close(asked)
						return
					}
				}
			}()
			client := duplexRelayClient(controller, "session")
			got, err := client.parkedMoveReceipt(context.Background(), moveID, "boot-1", test.sourceHeld)
			controller.Close()
			var askedIDs []string
			for id := range asked {
				askedIDs = append(askedIDs, id)
			}
			requireEqual(t, test.wantAsked, askedIDs, "markers asked")
			if test.failing != "" {
				if err == nil || got != nil {
					t.Fatalf("receipt = %+v, error = %v; want an error and no receipt", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			requireEqual(t, test.want, got, "receipt")
		})
	}
}
