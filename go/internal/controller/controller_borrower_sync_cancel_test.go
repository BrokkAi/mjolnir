//go:build !windows

package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

type borrowerCancelExecutor struct {
	syncSwapExecutor
	polls    atomic.Int32
	observed chan struct{}
	shutdown atomic.Bool
}

func (e *borrowerCancelExecutor) ShutdownInterrupted() bool {
	// The outer close polls twice as often as the sync wait. Allow a
	// full polling cycle after cancellation even if the first tick was pending.
	if e.cancelled.Load() && e.polls.Add(1) == 4 {
		close(e.observed)
	}
	return e.shutdown.Load()
}

func TestBorrowerSyncCancelWhileDaemonActive(t *testing.T) {
	checkBorrowerSyncCancel(t, false)
}

func TestBorrowerSyncCancelBeforeHandoff(t *testing.T) {
	checkBorrowerSyncCancel(t, true)
}

func checkBorrowerSyncCancel(t *testing.T, handoff bool) {
	t.Helper()
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	controller, channels := suspendUpgradeFixture(t)
	const id = core.LatchRelaySession
	relation := failedSubagentRelation(id)
	controller.State.Subagents.Insert(id, core.SubagentMetadataFrom(&relation))
	session := controller.State.Sessions.IndexMut(id)
	session.State = core.SessionStateClosing
	requireNoError(t, store.SaveLifecycleSession(session))
	requireNoError(t, store.SaveSuspensionIntent(session, nil, &core.SuspendConsent{}))
	admission := store.SessionAdmission(id)
	defer admission.Release()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	slot := channels.Control.SessionGate.ProjectMemorySyncSlot(id)
	var running *core.ProjectMemorySyncGuard
	var turn context.Context
	for started := false; !started; {
		requireNoError(t, slot.WaitAvailable(ctx))
		running, turn, started = slot.StartTurn()
	}
	defer running.Release()
	observed := make(chan struct{})
	e := &borrowerCancelExecutor{observed: observed}
	e.CommandExecutor = newRestartCheckpointExecutor()
	e.syncs = slot
	requireNoError(t, e.EndResumableWork("lifecycle"))
	defer func() { requireNoError(t, e.BeginResumableWork()) }()
	done := make(chan error, 1)
	go func() {
		_, err := controller.SuspendSubagentControlled(ctx, &admission, id, e, &channels.Control, func(context.Context) error {
			t.Error("cancelled close entered teardown")
			return errors.New("unexpected teardown")
		})
		done <- err
	}()
	select {
	case <-turn.Done():
	case err := <-done:
		t.Fatalf("close ended before joining sync: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The dashboard signals cancellation and persists the veto before
	// acknowledging it, while the close is still waiting for the sync.
	closing, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	e.cancelled.Store(true)
	requireNoError(t, store.RecordClosingCancelRequested(closing))
	var failure error
	select {
	case failure = <-done:
		t.Errorf("close returned on personal cancellation while sync still held: %v", failure)
	case <-observed:
		if handoff {
			e.shutdown.Store(true)
		} else {
			running.Release()
		}
		failure = <-done
	case <-ctx.Done():
		t.Fatal("close did not observe cancellation while joining sync")
	}
	running.Release()
	requireNoError(t, slot.WaitAvailable(ctx))
	durable, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	state := controller.State.Sessions.Index(id).State
	veto, err := store.LoadClosingCancelRequested(id)
	requireNoError(t, err)
	if handoff {
		if failure == nil || state != core.SessionStateClosing || durable.State != state || !veto {
			t.Fatalf("handoff = %v, state = %v, durable = %v, veto = %v", failure, state, durable.State, veto)
		}
	} else if !errors.Is(failure, ErrCloseCancelledBeforeCommit) || state != core.SessionStateRunning || durable.State != state || veto {
		t.Fatalf("cancel = %v, state = %v, durable = %v, veto = %v", failure, state, durable.State, veto)
	}
}
