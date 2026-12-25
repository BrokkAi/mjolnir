package worker

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/BrokkAi/acp-go/jsonvalue"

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

// A wakeup or cron job lives only in the worker process. While one is
// pending, a replacement nobody asked for is refused, and one the person
// asked for is not. Under a granted reservation nothing can be scheduled, so
// no wakeup is lost between the decision and the stop.
func TestAPendingWakeupOrCronJobRefusesAnUnrequestedReplacement(t *testing.T) {
	root := t.TempDir()
	cell := NewRelayCell(readySuspendRelay(t, root))
	defer cell.Close()
	guard := utilMCPTestService(t, root, cell, newDispatchWakeChannel())
	defer guard.Shutdown()
	reserve := func(commandID string, unrequested bool) *uint64 {
		t.Helper()
		response := RelayWriteValue(cell, func(owner *DurableRelay) core.RelayResponseEnvelope {
			return owner.Handle(relayRequest(commandID, core.RelayRequestReserveIdle{CommandID: commandID, Unrequested: unrequested}))
		})
		return rtOkPayload(t, response).(core.RelayResponsePayloadIdleReservation).Ordinal
	}
	// The release is a write from the timer's own goroutine.
	settled := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			pending := RelayWriteValue(cell, func(owner *DurableRelay) int { return owner.scheduledWakes })
			if pending == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d wakes stayed pending, want %d", pending, want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	wakeup := func(stop bool) error {
		_, err := guard.service.schedule(jsonvalue.Object{
			{Key: "stop", Value: stop}, {Key: "delay_seconds", Value: int64(600)},
			{Key: "prompt", Value: "check"}, {Key: "reason", Value: "test"},
		}, time.Minute)
		return err
	}
	cron := jsonvalue.Object{{Key: "cron", Value: "0 0 29 2 *"}, {Key: "prompt", Value: "leap"}}

	// Replacing a wakeup leaves one pending, not two and not none.
	for range 2 {
		if err := wakeup(false); err != nil {
			t.Fatal(err)
		}
	}
	settled(1)
	if reserve("over-wakeup", true) != nil {
		t.Fatal("an unrequested replacement was reserved over a pending wakeup")
	}
	view, err := utilMCPCronCreate(guard.service, cron)
	if err != nil {
		t.Fatal(err)
	}
	if err := wakeup(true); err != nil {
		t.Fatal(err)
	}
	settled(1)
	if reserve("over-cron", true) != nil {
		t.Fatal("an unrequested replacement was reserved over a cron job")
	}
	id, _ := view.(jsonvalue.Object).Get("id")
	if _, err := utilMCPCronDelete(guard.service, id.(string)); err != nil {
		t.Fatal(err)
	}
	settled(0)
	if reserve("nothing-pending", true) == nil {
		t.Fatal("an unrequested replacement was refused with nothing pending")
	}
	if err := wakeup(false); err == nil {
		t.Fatal("a wakeup was scheduled under a reservation")
	}
	if _, err := utilMCPCronCreate(guard.service, cron); err == nil {
		t.Fatal("a cron job was scheduled under a reservation")
	}

	askedRoot := t.TempDir()
	asked := NewRelayCell(readySuspendRelay(t, askedRoot))
	defer asked.Close()
	askedGuard := utilMCPTestService(t, askedRoot, asked, newDispatchWakeChannel())
	defer askedGuard.Shutdown()
	if _, err := utilMCPCronCreate(askedGuard.service, cron); err != nil {
		t.Fatal(err)
	}
	cell = asked
	if reserve("asked-replacement", false) == nil {
		t.Fatal("a replacement the person asked for was refused for a cron job")
	}
}

// A shell whose admission is granted after Close has begun is not started, and
// Close waits until that is settled (#2650).
func TestClosingSessionTerminalsWaitsForAShellThatAwaitsItsAdmission(t *testing.T) {
	// No shell can be found, so an attempt to start one has its own error.
	t.Setenv("PATH", "")
	var terminals *SessionTerminals
	var released atomic.Bool
	closed := make(chan struct{})
	terminals = NewSessionTerminals(t.TempDir(), func(core.RelaySessionTerminalOperation) (func(), error) {
		closeSessionTerminalsDuringAStart(t, terminals, closed)
		return func() { released.Store(true) }, nil
	})
	if _, err := terminals.ensure(80, 24); err == nil || err.Error() != "the session's worker is stopping" {
		t.Errorf("the start that Close overtook answered %v", err)
	}
	acpTestsReceive(t, closed, 10*time.Second, "the terminals do not close")
	if !released.Load() {
		t.Error("the shell that did not start kept its admission")
	}
}

// closeSessionTerminalsDuringAStart closes the terminals, and reports it when
// that ends before the caller lets an admission in progress go on. closed is
// closed at the end.
func closeSessionTerminalsDuringAStart(t *testing.T, terminals *SessionTerminals, closed chan struct{}) {
	go func() {
		defer close(closed)
		terminals.Close()
	}()
	for deadline, began := time.Now().Add(60*time.Second), false; !began; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("Close did not begin")
			return
		}
		terminals.mu.Lock()
		began = terminals.closed
		terminals.mu.Unlock()
	}
	select {
	case <-closed:
		t.Error("the terminals closed while an admission was in progress")
	case <-time.After(100 * time.Millisecond):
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
