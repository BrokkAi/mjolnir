package worker

import (
	"errors"
	"strings"
	"testing"
	"weak"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A shell a person holds open cannot be started again, so an upgrade nobody
// asked for waits for it; and the two decisions are one. The reservation
// that precedes an automatic upgrade is refused while a session terminal's
// shell holds its admission and granted once the shell is gone, and under a
// granted reservation no shell is admitted, so an upgrade never proceeds
// over a shell that started after the worker was found idle. A replacement
// the person asked for is not held up, and a suspend waits only for a command
// that is running in the terminal.
func TestALiveSessionTerminalRefusesAnAutomaticUpgradeAndNoShellStartsUnderAReservation(t *testing.T) {
	reserve := func(cell *RelayCell, commandID string, automatic bool) *uint64 {
		t.Helper()
		response := RelayWriteValue(cell, func(owner *DurableRelay) core.RelayResponseEnvelope {
			return owner.Handle(relayRequest(commandID, core.RelayRequestReserveIdle{CommandID: commandID, Unrequested: automatic}))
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
	release, err := admit(core.RelaySessionTerminalEnsure)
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
	if _, err := admit(core.RelaySessionTerminalEnsure); err == nil {
		t.Fatal("a shell was admitted under the upgrade's reservation")
	}

	if _, err := admit(core.RelaySessionTerminalWrite); err == nil {
		t.Fatal("input was admitted under a reservation")
	}

	// A suspend is refused for a command running in the terminal, as it is
	// for a `!` command, and not for a shell waiting at its prompt.
	suspending := readySuspendRelay(t, t.TempDir())
	defer suspending.Shutdown()
	suspending.sessionTerminalJobs = func() int { return 0 }
	if reason := suspending.suspendBusyReason(nil); reason != nil {
		t.Fatalf("a shell at its prompt refused a suspend: %#v", reason)
	}
	suspending.sessionTerminalJobs = func() int { return 1 }
	if reason, ok := suspending.suspendBusyReason(nil).(core.SuspendBusyReasonBackgroundTask); !ok || !strings.Contains(reason.Detail, "session terminal") {
		t.Fatalf("a command running in the terminal did not refuse a suspend: %#v", suspending.suspendBusyReason(nil))
	}

	// A replacement the person asked for ends the shell with everything
	// else; it does not wait for it.
	asked := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer asked.Close()
	if _, err := sessionTerminalAdmission(asked)(core.RelaySessionTerminalEnsure); err != nil {
		t.Fatal(err)
	}
	if ordinal := reserve(asked, "asked-replacement", false); ordinal == nil {
		t.Fatal("a replacement the person asked for was refused for an open shell")
	}
}

func TestIdleSuspendAndTerminalInputShareAdmission(t *testing.T) {
	cell := NewRelayCell(readySuspendRelay(t, t.TempDir()))
	defer cell.Close()
	cell.hostSessionTerminals(t.TempDir())
	defer cell.terminals.Close()
	admit := cell.terminals.admit
	release, err := admit(core.RelaySessionTerminalWrite)
	if err != nil {
		t.Fatal(err)
	}
	reserve := func(id string) core.RelayResponsePayloadSuspendReservation {
		response := RelayWriteValue(cell, func(owner *DurableRelay) core.RelayResponseEnvelope {
			return owner.Handle(relayRequest(id, core.RelayRequestReserveSuspendIdle{CommandID: id}))
		})
		return rtOkPayload(t, response).(core.RelayResponsePayloadSuspendReservation)
	}
	if reserve("during-write").Refused == nil {
		t.Fatal("idle suspend admitted while terminal input was in flight")
	}
	events, receiver := newRuntimeEventChannel(2)
	owner := weak.Make(cell)
	bridge := servedSession{spec: &LaunchSpec{TerminalOwner: &owner, Harness: core.HarnessKindClaude}, events: events.forBridge()}
	if bridge.tryRetireBridge(core.MovePurposeQuotaRetry) {
		t.Fatal("quota Move retired the bridge during terminal input")
	}
	release()
	if !bridge.tryRetireBridge(core.MovePurposeQuotaRetry) {
		t.Fatal("released input blocked bridge retirement")
	}
	late := core.RuntimeEventNativeAgent{Event: core.NativeAgentEventSpawned{SessionID: "late"}}
	if err := bridge.events.TrySend(late); !errors.Is(err, async.ErrChannelClosed) {
		t.Fatalf("late event from retired bridge: %v", err)
	}
	if err := bridge.events.Send(t.Context(), late); !errors.Is(err, async.ErrChannelClosed) {
		t.Fatalf("late reservation from retired bridge: %v", err)
	}
	if err := events.TrySend(core.RuntimeEventBridgeRetired{}); err != nil {
		t.Fatal(err)
	}
	if err := events.forBridge().TrySend(late); err != nil {
		t.Fatal(err)
	}
	receiver.closeReceiver()
	if reply := reserve("after-write"); reply.Ordinal == nil {
		t.Fatalf("released input blocked idle suspend: %#v", reply)
	}
	if _, err := admit(core.RelaySessionTerminalWrite); err == nil {
		t.Fatal("input admitted after idle suspend reservation")
	}
}
