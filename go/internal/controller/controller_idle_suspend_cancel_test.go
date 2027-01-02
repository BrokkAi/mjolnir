//go:build !windows

package controller

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Model both ways recovery can stop a borrower, through the controller
// or through the capture scope published to a replacement worker.
type idleRecoveryExecutor struct {
	*fenceFixtureExecutor
	stops        int
	borrowerLive bool
	modes        []core.WorkerRunMode
	scoped       bool
}

func (e *idleRecoveryExecutor) StopBorrowedWorkersBeforeQuiesce(context.Context) error {
	e.stops++
	e.borrowerLive = false
	return nil
}

func (e *idleRecoveryExecutor) ExecuteWithStdin(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	out, err := e.fenceFixtureExecutor.ExecuteWithStdin(cmd, input)
	if err == nil && slices.Contains(cmd.Args, "publish-launch") {
		var launch core.WorkerLaunchConfig
		if err = json.Unmarshal(e.settings, &launch); err != nil {
			return out, err
		}
		e.modes = append(e.modes, launch.RunMode)
		if scope := launch.SuspendCapture; scope != nil {
			e.scoped = true
			if slices.Contains(scope.ChildSessions, "borrower") {
				e.borrowerLive = false
			}
		}
		// The latch relay reads its mode from the proxy environment.
		if launch.RunMode == core.WorkerRunModeHarness {
			err = os.Unsetenv(core.LatchCheckpointOnly)
		}
	}
	return out, err
}

func TestIdleSuspendCancelledClosing(t *testing.T) { checkIdleSuspendCancelled(t, true, false) }
func TestIdleSuspendCancelledRestart(t *testing.T) { checkIdleSuspendCancelled(t, false, false) }
func TestIdleSuspendCancelledSealed(t *testing.T)  { checkIdleSuspendCancelled(t, true, true) }
func TestIdleSuspendCancelledRestartSealed(t *testing.T) {
	checkIdleSuspendCancelled(t, false, true)
}

func checkIdleSuspendCancelled(t *testing.T, local, sealed bool) {
	t.Helper()
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	const id = core.LatchRelaySession
	relayRoot := filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay")
	requireNoError(t, os.MkdirAll(relayRoot, 0o700))
	journal, err := worker.DurableRelayOpen(relayRoot, id, "1.0.0")
	requireNoError(t, err)
	if sealed {
		_, err = journal.RecordObservation(core.RelayObservationClosed{})
		requireNoError(t, err)
	}
	journal.Shutdown()
	t.Setenv(core.LatchCheckpointOnly, "1")

	c, channels := suspendUpgradeFixture(t)
	installLatchRestartWorker(t)

	ctx := t.Context()
	session := c.State.Sessions.GetMut(id)
	session.State = core.SessionStateClosing
	requireNoError(t, store.SaveLifecycleSession(session))
	root := filepath.Join(os.Getenv("MJ_DATA_DIR"), "workers", id)
	requireNoError(t, os.MkdirAll(root, 0o700))
	attempt, err := originDeltaSuspendLoad(c, id, core.ProcessExecutor{})
	requireNoError(t, err)
	attempt.childSessions = []string{"borrower"}
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, false, true))
	requireNoError(t, core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, core.SuspendRequest{
		ParentFirst:   true,
		Operation:     attempt.operation,
		Checkout:      attempt.checkout,
		ChildSessions: attempt.childSessions,
		Worker:        core.WorkerIdentity{Pid: 1234, Start: 1},
	}))
	if local {
		requireNoError(t, store.RecordClosingCancelRequested(session))
	} else {
		requireNoError(t, attempt.recordRestart(context.Canceled, core.ProcessExecutor{}))
	}
	attempt, err = originDeltaSuspendLoad(c, id, core.ProcessExecutor{})
	requireNoError(t, err)
	admission := store.SessionAdmission(id)
	defer admission.Release()
	e := &idleRecoveryExecutor{fenceFixtureExecutor: newFenceFixtureExecutor(t, newRestartCheckpointExecutor())}
	e.publishFiles = true
	e.borrowerLive = !sealed
	previous := *session
	finished, err := store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (bool, error) {
		capture := &suspendCapture{manager: &channels.Control, retry: CheckpointRetryWithoutCheckpoint}
		defer capture.release()
		var held controllerRelayLease
		defer dropHeldRelay(&held)
		_, done, err := c.prepareCheckpointStop(
			ctx, &admission, id, e, &attempt, &previous, &held, true, capture,
			true, false, SuspendSettlementSuspend, false, "",
		)
		return done, err
	})
	want := []core.WorkerRunMode{core.WorkerRunModeCheckpointOnly}
	if !sealed {
		want = append(want, core.WorkerRunModeHarness)
	}
	if !slices.Equal(e.modes, want) || e.scoped || (!sealed && !e.borrowerLive) {
		t.Errorf("launches=%v scoped=%v live borrower=%v err=%v", e.modes, e.scoped, e.borrowerLive, err)
	}
	if e.stops != 0 {
		t.Errorf("stopped borrowers %d times", e.stops)
	}
	state := c.State.Sessions.Index(id).State
	if sealed {
		if !finished || err != nil || state != core.SessionStateStopped {
			t.Fatalf("finished=%v state=%v err=%v", finished, state, err)
		}
	} else if finished || err == nil || state != core.SessionStateRunning {
		t.Fatalf("finished=%v state=%v err=%v", finished, state, err)
	}
}
