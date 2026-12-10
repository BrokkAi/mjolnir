package worker

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDisconnectWaitsForWorkspaceEditBeforeReleasingCheckpointBarrier(t *testing.T) {
	root := t.TempDir()
	durable := runtimeRelayOpen(t, root, "1.0.0")
	barrierID := "barrier-disconnect"
	runtimeRelayTestsSubmit(t, durable, barrierID, core.RelayCommandBeginCheckpoint{Reason: runtimeRelayString("edit fence")})
	claimed, err := durable.ClaimPendingCommands(true)
	runtimeRelayMust(t, err)
	if len(claimed) != 1 || claimed[0].CommandID != barrierID {
		t.Fatalf("claimed checkpoint = %#v", claimed)
	}
	_, err = durable.RecordCheckpointReady(barrierID)
	runtimeRelayMust(t, err)
	runtimeRelayTestsSubmit(t, durable, "queued-prompt", runtimeRelayTestsPrompt("wait for the edit"))
	relay := newTestRelayCell(t, durable)
	barriers := map[string]struct{}{barrierID: {}}
	wake := newDispatchWakeChannel()

	editLock, err := core.AcquireFileLockBlocking(core.WorkspaceEditLockPath(root))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if editLock != nil {
			_ = editLock.Release()
		}
	}()
	result := make(chan error, 1)
	go func() { result <- releaseCheckpointBarriers(context.Background(), relay, wake, barriers) }()

	select {
	case err := <-result:
		t.Fatalf("disconnect cleanup returned while edit lock was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	var state core.RelayOperationalState
	relay.Read(func(locked *DurableRelay) {
		state = locked.OperationalState()
	})
	if state.CheckpointBarrier == nil || *state.CheckpointBarrier != barrierID {
		t.Fatalf("barrier while edit lock held = %v", state.CheckpointBarrier)
	}
	var whileHeld []core.ClaimedRelayCommand
	relay.Write(func(locked *DurableRelay) {
		whileHeld, err = locked.ClaimPendingCommands(true)
	})
	runtimeRelayMust(t, err)
	if len(whileHeld) != 0 {
		t.Fatalf("commands dispatched while edit lock held = %#v", whileHeld)
	}
	if err := editLock.Release(); err != nil {
		t.Fatal(err)
	}
	editLock = nil
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("release checkpoint barrier: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("disconnect cleanup did not finish after the edit lock was released")
	}

	relay.Read(func(locked *DurableRelay) {
		state = locked.OperationalState()
	})
	if state.CheckpointBarrier != nil {
		t.Fatalf("barrier after disconnect cleanup = %v", state.CheckpointBarrier)
	}
	var events []core.RelayEvent
	var after []core.ClaimedRelayCommand
	relay.Write(func(locked *DurableRelay) {
		events = runtimeRelayEvents(t, locked)
		after, err = locked.ClaimPendingCommands(true)
	})
	runtimeRelayMust(t, err)
	if !slices.ContainsFunc(events, func(event core.RelayEvent) bool {
		interrupted, ok := event.Observation.(core.RelayObservationCommandInterrupted)
		return ok && interrupted.CommandID == barrierID
	}) {
		t.Fatal("disconnect cleanup did not record the barrier interruption")
	}
	if len(after) != 1 || after[0].CommandID != "queued-prompt" {
		t.Fatalf("commands claimable after disconnect cleanup = %#v", after)
	}
}

// A lock that cannot even be opened is no fence: disconnect cleanup must keep
// the barrier until it can take the lock (#1813).
func TestDisconnectKeepsTheBarrierWhileTheWorkspaceEditLockCannotBeOpened(t *testing.T) {
	root := t.TempDir()
	durable := runtimeRelayOpen(t, root, "1.0.0")
	barrierID := "barrier-unopenable-lock"
	runtimeRelayTestsSubmit(t, durable, barrierID, core.RelayCommandBeginCheckpoint{Reason: runtimeRelayString("edit fence")})
	claimed, err := durable.ClaimPendingCommands(true)
	runtimeRelayMust(t, err)
	if len(claimed) != 1 || claimed[0].CommandID != barrierID {
		t.Fatalf("claimed checkpoint = %#v", claimed)
	}
	_, err = durable.RecordCheckpointReady(barrierID)
	runtimeRelayMust(t, err)
	relay := newTestRelayCell(t, durable)
	// A directory where the lock file belongs cannot be opened for writing.
	lockPath := core.WorkspaceEditLockPath(root)
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		result <- releaseCheckpointBarriers(context.Background(), relay, newDispatchWakeChannel(), map[string]struct{}{barrierID: {}})
	}()
	select {
	case err := <-result:
		t.Fatalf("disconnect cleanup returned without the edit lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	var state core.RelayOperationalState
	relay.Read(func(locked *DurableRelay) {
		state = locked.OperationalState()
	})
	if state.CheckpointBarrier == nil || *state.CheckpointBarrier != barrierID {
		t.Fatalf("barrier while the edit lock cannot be opened = %v", state.CheckpointBarrier)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("release checkpoint barrier: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("disconnect cleanup did not finish once the edit lock could be taken")
	}
	relay.Read(func(locked *DurableRelay) {
		state = locked.OperationalState()
	})
	if state.CheckpointBarrier != nil {
		t.Fatalf("barrier after disconnect cleanup = %v", state.CheckpointBarrier)
	}
}

// A stopping worker must not hang behind an edit that still holds the fence;
// it stops waiting and leaves the barrier held (#1813).
func TestDisconnectFenceWaitEndsOnShutdownAndKeepsTheBarrier(t *testing.T) {
	root := t.TempDir()
	durable := runtimeRelayOpen(t, root, "1.0.0")
	barrierID := "barrier-shutdown"
	runtimeRelayTestsSubmit(t, durable, barrierID, core.RelayCommandBeginCheckpoint{Reason: runtimeRelayString("edit fence")})
	claimed, err := durable.ClaimPendingCommands(true)
	runtimeRelayMust(t, err)
	if len(claimed) != 1 || claimed[0].CommandID != barrierID {
		t.Fatalf("claimed checkpoint = %#v", claimed)
	}
	_, err = durable.RecordCheckpointReady(barrierID)
	runtimeRelayMust(t, err)
	relay := newTestRelayCell(t, durable)
	editLock, err := core.AcquireFileLockBlocking(core.WorkspaceEditLockPath(root))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = editLock.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- releaseCheckpointBarriers(ctx, relay, newDispatchWakeChannel(), map[string]struct{}{barrierID: {}})
	}()
	select {
	case err := <-result:
		t.Fatalf("disconnect cleanup returned while the edit lock was held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("fence wait after shutdown = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fence wait did not end on shutdown")
	}
	var state core.RelayOperationalState
	relay.Read(func(locked *DurableRelay) {
		state = locked.OperationalState()
	})
	if state.CheckpointBarrier == nil || *state.CheckpointBarrier != barrierID {
		t.Fatalf("barrier after an interrupted fence wait = %v", state.CheckpointBarrier)
	}
}
