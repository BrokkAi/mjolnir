//go:build unix

package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// fifoBootHold holds a worker at its PID file, which it writes after it takes
// the root's lock and before it publishes its socket. Opening a FIFO that has
// no reader blocks the write.
type fifoBootHold struct {
	pidFile string
	// yieldedAt is when the daemon last gave up admission; nil while it holds it.
	yieldedAt atomic.Pointer[time.Time]
	// reader stays open until the test ends, so the worker's write succeeds.
	reader *os.File
}

func holdBootAtPidFile(t *testing.T, root string) workerBootHold {
	t.Helper()
	hold := &fifoBootHold{pidFile: filepath.Join(root, core.WorkerPIDFile)}
	requireNoError(t, syscall.Mkfifo(hold.pidFile, 0o600))
	t.Cleanup(func() { _ = hold.reader.Close() })
	return hold
}

func (h *fifoBootHold) AdmissionYielded(yielded bool) {
	if !yielded {
		h.yieldedAt.Store(nil)
		return
	}
	now := time.Now()
	h.yieldedAt.Store(&now)
}

func (h *fifoBootHold) Release(ctx context.Context) error {
	// Only the wait for the held worker keeps admission yielded this long.
	for {
		if since := h.yieldedAt.Load(); since != nil && time.Since(*since) >= time.Second {
			break
		}
		select {
		case <-ctx.Done():
			return errors.New("the daemon never waited for the booting worker without its admission")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if slices.Contains(core.UpgradeActiveLabels(), startWorkerLabel) {
		return errors.New("the daemon took swap admission before the booting worker was ready")
	}
	// Free the path first, so that a worker started later writes its own file.
	held := h.pidFile + ".held"
	if err := os.Rename(h.pidFile, held); err != nil {
		return err
	}
	// A reader unblocks the write. This open does not wait for a writer.
	reader, err := os.OpenFile(held, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	h.reader = reader
	return nil
}

// A daemon that restarts while a Move's source worker boots must wait for that
// worker, without delaying another handoff, before it captures from the source
// or restores the source's agent.
//
// Hard-won: #2435: a Move after a daemon restart refused a source worker that was still booting
func TestMoveWaitsForASourceWorkerThatIsStillBooting(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	runCaptureScopeModes(t, []string{"booting_restart", "booting_rollback"}, holdBootAtPidFile)
}

// A worker serves its relay before its harness is ready. Its restart holds
// settings that only a finished boot may publish, so a Move that finds the
// worker must leave that restart pending.
func TestMoveLeavesAPendingHarnessBootToItsOwner(t *testing.T) {
	const child = "MJ_TEST_PENDING_HARNESS_BOOT_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runInIsolatedSessionRuntimeChild(t, child)
		return
	}
	installIsolatedWriter(t)
	sessionruntime.RegisterLeasedRelaySession()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	id := core.LeasedRelaySession
	root := filepath.Join(sessionruntime.RelayRootForTest(t), id)
	requireNoError(t, os.Mkdir(root, 0o777))
	preparing, err := core.SerdeJSON(core.HarnessPreparationPreparing{Step: "prepare", SinceMs: 1})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, "preparation.json"), preparing, 0o666))
	record, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	requireNoError(t, store.SaveSession(record))
	controller, err := ControllerLoad()
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(ctx, id, "test pending harness boot")
	requireNoError(t, err)
	defer owner.Release()
	scope := owner.Scope(ctx)
	requireNoError(t, owner.BeginRestart(scope, record.Target, ""))
	requireNoError(t, store.AdvanceWorkerRestart(scope, id, owner.BootID(), store.WorkerRestartPhaseSwapping))
	requireNoError(t, store.AdvanceWorkerRestart(scope, id, owner.BootID(), store.WorkerRestartPhaseAwaitingReadiness))
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	target := sessionruntime.LeasedRelayTarget(root)
	alive := &checkpointTestsExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{Stdout: []byte("alive\n")}, nil
	}}
	requireNoError(t, controller.settlePendingCheckpointBoot(scope, id, alive, &backend, root, &target.Spec))
	if pending, err := store.LoadWorkerRestart(id); err != nil || pending == nil {
		t.Fatalf("the harness boot was settled before it was ready: %+v, %v", pending, err)
	}
}
