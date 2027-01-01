//go:build !windows

package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type suspendPinExecutor struct {
	core.ProcessExecutor
	interrupt                 bool
	yielded, probed, shutdown atomic.Bool
}

type suspendPinProbe struct {
	core.CommandExecutor
	probe func()
}

func (e *suspendPinProbe) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if cmd.Purpose == "resolve project checkout" {
		e.probe()
	}
	return e.CommandExecutor.Execute(cmd)
}

func (e *suspendPinExecutor) ShutdownInterrupted() bool { return e.shutdown.Load() }

func (e *suspendPinExecutor) CancellationRequestedWithoutDeadline() bool { return e.shutdown.Load() }

func (e *suspendPinExecutor) BeginResumableWork() error {
	if e.shutdown.Load() {
		return errors.New("handoff closed admission")
	}
	e.yielded.Store(true)
	return nil
}

func (e *suspendPinExecutor) EndResumableWork(string) error {
	e.yielded.Store(false)
	if e.interrupt && e.probed.Load() {
		e.shutdown.Store(true)
		return errors.New("handoff closed admission")
	}
	return nil
}

// The legacy folder passes preflight as plain, then becomes a committed
// checkout while the worker prepares a history-only generation. A refusal
// must preserve the last Git copy even across daemon handoff.
func TestHistoryOnlyEligibilityBeforeSuspendPin(t *testing.T) {
	t.Parallel()
	const child = "MJ_HISTORY_ONLY_PIN"
	if !teInChild(t, child, []string{"handoff", "rollback", "shutdown"}, func(test *targets.IsolatedTest, _, _ string) {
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
	manifest, _, _, _ := attachedGitManifest(t, id, CommittedRepository(t), ctlStr("https://example.invalid/project.git"))
	publishTestGeneration(t, id, 1, "prior", mustMarshalManifest(t, &manifest))
	checkPriorGit := func(when string) {
		t.Helper()
		mirror, err := store.LoadPublishedGeneration(id)
		if err != nil || mirror == nil {
			t.Errorf("%s: missing prior mirror: %v", when, err)
			return
		}
		if mirror.Generation != 1 || mirror.BuildDir != "prior" {
			t.Errorf("%s: published %d/%s, want 1/prior", when, mirror.Generation, mirror.BuildDir)
		}
		verified, err := verifyPublishedMirror(t.Context(), mirror, restoreScopeGitOnly)
		if err != nil || !holdsCopiedGit(verified.Manifest()) {
			t.Errorf("%s: prior Git unreadable: %v", when, err)
		}
	}
	checkPriorGit("before suspend")
	mode := os.Getenv(child)
	var preparing atomic.Bool
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}
	daemon := captureWorkerManager(t, ctx, backend, id, func(_ string, repos *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
		if repos == nil {
			// A background sync would publish a native-only generation over the prior mirror.
			return sessionruntime.SyncInputs{}, errors.New("background live sync is disabled for this test")
		}
		if len(*repos) == 0 && !preparing.Load() {
			checkPriorGit("before final sync")
			if mode != "shutdown" {
				if err := os.Rename(hidden, git); err != nil {
					return sessionruntime.SyncInputs{}, err
				}
			}
			preparing.Store(true)
		}
		return sessionruntime.SyncInputsFromRepositories(*repos), nil
	})
	checkUnpinned := func(when string) {
		pin, err := store.LoadSuspendGeneration(id)
		if err != nil {
			t.Errorf("%s: load suspend generation: %v", when, err)
			return
		}
		if pin != nil {
			t.Errorf("%s: unexpected pin %+v", when, pin)
		}
	}
	executor := &suspendPinExecutor{interrupt: mode != "rollback"}
	probe := func() {
		if preparing.Load() && executor.probed.CompareAndSwap(false, true) {
			// Shutdown during a successful plain-folder probe must also veto publication.
			executor.shutdown.Store(mode == "shutdown")
			if !executor.yielded.Load() {
				t.Error("final probe held upgrade admission")
			}
			checkPriorGit("at final probe")
			checkUnpinned("at final probe")
		}
	}
	// Each isolated child observes its own publication probe, not preflight.
	original := newHistoryOnlyPublishProbe
	t.Cleanup(func() { newHistoryOnlyPublishProbe = original })
	newHistoryOnlyPublishProbe = func(wait context.Context) core.CommandExecutor {
		return &suspendPinProbe{CommandExecutor: original(wait), probe: probe}
	}
	manager := daemon()
	admission := store.SessionAdmission(id)
	t.Cleanup(admission.Release)
	consent := &core.SuspendConsent{HistoryOnly: true}
	_, err := ctl.SuspendSessionManagedControlled(ctx, &admission, id, executor, &manager.Control, consent, nil, SuspendSettlementSuspend, CheckpointRetryWithoutCheckpoint)
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
	if !executor.probed.Load() {
		t.Fatalf("no final probe (preparing=%t): %v", preparing.Load(), err)
	}
	if executor.interrupt {
		if !executor.shutdown.Load() || err == nil {
			t.Fatalf("expected handoff: %v", err)
		}
		checkPriorGit("after handoff")
		checkUnpinned("after handoff")
		state, loadErr := store.LoadState()
		requireNoError(t, loadErr)
		ctl.State = state
		record := state.Sessions.Index(id)
		if record.State != core.SessionStateClosing || record.Target == nil {
			t.Fatalf("handoff state=%v target=%v err=%v", record.State, record.Target, err)
		}
		if mode == "shutdown" {
			return // The plain folder remains eligible on the next daemon.
		}
		manager = daemon()
		_, err = ctl.RecoverInterruptedCloseManaged(ctx, &admission, id, core.ProcessExecutor{}, &manager.Control, consent, nil, SuspendSettlementSuspend)
		requireNoError(t, manager.Shutdown.Shutdown(ctx))
	}
	want := "This checkout has no recorded network origin, so --history-only cannot rebuild it. If the checkout is available, suspend without --history-only. If the host is lost, use mj suspend --session " + id + " --without-checkpoint --yes or mj destroy --session " + id + "."
	if executor.interrupt {
		want = "This checkout has no recorded network origin, so Mjolnir cannot rebuild it from the conversation alone. Restore the checkout and try again."
	}
	refusal, ok := core.RefusalOf(err)
	if !errors.Is(err, errHistoryOnlyOrigin) || !ok || refusal.Message() != want || strings.Contains(err.Error(), "final live sync failed") {
		t.Errorf("want missing origin refusal, got %v", err)
	}
	record, readErr := store.ReadDurableSessionRecord(id)
	requireNoError(t, readErr)
	if record.Target == nil || record.State != core.SessionStateParked {
		t.Errorf("rollback state=%v target=%v", record.State, record.Target)
	}
	checkPriorGit("after rollback")
	checkUnpinned("after rollback")
}
