//go:build !windows

package controller

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type suspendPinExecutor struct {
	core.ProcessExecutor
	probe                                func()
	yielded, probed, interrupt, shutdown bool
}

func (e *suspendPinExecutor) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if cmd.Purpose == "resolve project checkout" {
		e.probe()
	}
	return e.ProcessExecutor.Execute(cmd)
}

func (e *suspendPinExecutor) ShutdownInterrupted() bool { return e.shutdown }

func (e *suspendPinExecutor) CancellationRequestedWithoutDeadline() bool { return e.shutdown }

func (e *suspendPinExecutor) BeginResumableWork() error {
	if e.shutdown {
		return errors.New("handoff closed admission")
	}
	e.yielded = true
	return nil
}

func (e *suspendPinExecutor) EndResumableWork(string) error {
	e.yielded = false
	if e.interrupt && e.probed {
		e.shutdown = true
		return errors.New("handoff closed admission")
	}
	return nil
}

// The legacy folder passes preflight as plain, then becomes a committed
// checkout while the worker publishes its history-only generation.
func TestHistoryOnlyEligibilityBeforeSuspendPin(t *testing.T) {
	t.Parallel()
	const child = "MJ_HISTORY_ONLY_PIN"
	if !teInChild(t, child, []string{"handoff", "rollback"}, func(test *targets.IsolatedTest, _, _ string) {
		test.Env("MJ_WORKER_BINARY", core.TestWorkerExecutable())
	}) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	const id = core.LatchRelaySession
	data := os.Getenv("MJ_DATA_DIR")
	ctl, root := interruptedLocalSuspendFixture(t, data, id)
	profile := filepath.Join(data, "profile")
	requireNoError(t, os.MkdirAll(profile, 0700))
	ctl.Config = seedCaptureWorker(t, root, id, profile)
	path := CommittedRepository(t)
	git := filepath.Join(path, ".git")
	hidden := filepath.Join(t.TempDir(), "git")
	requireNoError(t, os.Rename(git, hidden))
	session := ctl.State.Sessions.IndexMut(id)
	session.State = core.SessionStateParked
	session.NoProjectMemory = true
	session.Project = nil
	session.Checkpoint = nil
	session.ProjectDirectory = &path
	ctl.Config.Bundles[session.BundleID] = store.LocalBundle(path)
	PersistControllerFixture(&ctl)
	var changed atomic.Bool
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	daemon := captureWorkerManager(t, ctx, backend, id, func(_ string, repos *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
		if repos == nil {
			return sessionruntime.SyncInputsFromRepositories(nil), nil
		}
		if len(*repos) == 0 && !changed.Load() {
			if err := os.Rename(hidden, git); err != nil {
				return sessionruntime.SyncInputs{}, err
			}
			changed.Store(true)
		}
		return sessionruntime.SyncInputsFromRepositories(*repos), nil
	})
	checkUnpinned := func(when string) {
		pin, err := store.LoadSuspendGeneration(id)
		requireNoError(t, err)
		if pin != nil {
			t.Errorf("%s: unexpected pin %+v", when, pin)
		}
	}
	checkPublished := func() {
		mirror, err := store.LoadPublishedGeneration(id)
		requireNoError(t, err)
		if mirror == nil {
			t.Fatal("expected published generation")
		}
	}
	executor := &suspendPinExecutor{interrupt: os.Getenv(child) == "handoff"}
	executor.probe = func() {
		if changed.Load() && !executor.probed {
			executor.probed = true
			if !executor.yielded {
				t.Error("final probe held upgrade admission")
			}
			checkPublished()
			checkUnpinned("at final probe")
		}
	}
	manager := daemon()
	admission := store.SessionAdmission(id)
	t.Cleanup(admission.Release)
	consent := &core.SuspendConsent{HistoryOnly: true}
	_, err := ctl.SuspendSessionManagedControlled(ctx, &admission, id, executor, &manager.Control, consent, nil, SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint)
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
	if !executor.probed {
		t.Fatalf("no final probe (changed=%t): %v", changed.Load(), err)
	}
	if executor.interrupt {
		if !executor.shutdown || err == nil {
			t.Fatalf("expected handoff: %v", err)
		}
		checkPublished()
		checkUnpinned("after handoff")
		state, loadErr := store.LoadState()
		requireNoError(t, loadErr)
		ctl.State = state
		record := state.Sessions.Index(id)
		if record.State != core.SessionStateClosing || record.Target == nil {
			t.Fatalf("handoff state=%v target=%v err=%v", record.State, record.Target, err)
		}
		manager = daemon()
		_, err = ctl.RecoverInterruptedCloseManaged(ctx, &admission, id, core.ProcessExecutor{}, &manager.Control, consent, nil, SuspendSettlementSuspend)
		requireNoError(t, manager.Shutdown.Shutdown(ctx))
	}
	if !errors.Is(err, errHistoryOnlyOrigin) {
		t.Errorf("want missing origin refusal, got %v", err)
	}
	record, readErr := store.ReadDurableSessionRecord(id)
	requireNoError(t, readErr)
	if record.Target == nil || record.State != core.SessionStateParked {
		t.Errorf("rollback state=%v target=%v", record.State, record.Target)
	}
	checkUnpinned("after rollback")
}
