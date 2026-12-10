package worker

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A shell a person holds open cannot be started again, so an upgrade nobody
// asked for waits for it; and the two decisions are one. The reservation
// that precedes an automatic upgrade is refused while a session terminal's
// shell holds its admission and granted once the shell is gone, and under a
// granted reservation no shell is admitted, so an upgrade never proceeds
// over a shell that started after the worker was found idle. A replacement
// the person asked for is not held up.
func TestALiveSessionTerminalRefusesAnAutomaticUpgradeAndNoShellStartsUnderAReservation(t *testing.T) {
	reserve := func(cell *RelayCell, commandID string, automatic bool) *uint64 {
		t.Helper()
		response := RelayWriteValue(cell, func(owner *DurableRelay) core.RelayResponseEnvelope {
			return owner.Handle(relayRequest(commandID, core.RelayRequestReserveIdle{CommandID: commandID, AutomaticUpgrade: automatic}))
		})
		reservation, ok := rtOkPayload(t, response).(core.RelayResponsePayloadIdleReservation)
		if !ok {
			t.Fatalf("unexpected reservation %#v", response.Body)
		}
		return reservation.Ordinal
	}

	cell := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer cell.Close()
	admit := sessionTerminalAdmission(cell)
	release, err := admit()
	if err != nil {
		t.Fatal(err)
	}
	if ordinal := reserve(cell, "automatic", true); ordinal != nil {
		t.Fatalf("an automatic upgrade was reserved (ordinal %d) over a live shell", *ordinal)
	}
	if barrier := RelayWriteValue(cell, func(owner *DurableRelay) *string { return owner.OperationalState().CheckpointBarrier }); barrier != nil {
		t.Fatalf("the refused reservation left barrier %q", *barrier)
	}
	// The shell exits. Its release is a write behind this one on the same
	// writer, so the reservation that follows sees it.
	release()
	if ordinal := reserve(cell, "automatic", true); ordinal == nil {
		t.Fatal("an automatic upgrade was refused after the shell had exited")
	}
	if _, err := admit(); err == nil {
		t.Fatal("a shell was admitted under the upgrade's reservation")
	}

	// A replacement the person asked for ends the shell with everything
	// else; it does not wait for it.
	asked := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer asked.Close()
	if _, err := sessionTerminalAdmission(asked)(); err != nil {
		t.Fatal(err)
	}
	if ordinal := reserve(asked, "asked-replacement", false); ordinal == nil {
		t.Fatal("a replacement the person asked for was refused for an open shell")
	}
}
