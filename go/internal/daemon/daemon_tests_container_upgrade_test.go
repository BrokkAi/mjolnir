// Port of mj-daemon/src/daemon/tests.rs, lines 5636 to 6470 (dmn-t2): the
// relay turn that retires a recorded lifecycle failure, and the container
// upgrade and replacement tests that hold durable authority over a session's
// environment.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: 89a44ed8c: a failed Move remained visible after turns started outside phone actions.
func TestRelayTurnStartRetiresOnlyTheRecordedPublicLifecycleFailure(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	observe := func(view *client.ManagedSessionView, observation core.RelayObservation) {
		t.Helper()
		snapshot := view.Snapshot
		materialized := &snapshot.Materialized
		event := core.RelayEvent{
			Format:         core.RelayEventFormatV1,
			Ordinal:        materialized.AppliedEventOrdinal + 1,
			PreviousDigest: materialized.AppliedEventDigest,
			Digest:         "",
			RecordedAtMs:   100,
			CommandID:      nil,
			Observation:    observation,
		}
		digest, err := core.RelayEventDigest(&event)
		if err != nil {
			t.Fatal(err)
		}
		event.Digest = digest
		projected, err := transcript.ProjectRelayEvent(materialized, &event)
		if err != nil {
			t.Fatal(err)
		}
		if err := transcript.ApplyCommittedProjectionEvent(materialized, &event, projected.Mutation); err != nil {
			t.Fatal(err)
		}
		snapshot.Window = core.ProjectionWindowOf(materialized)
	}
	settled := core.RelayObservationHarnessTurnSettled{Autonomous: nil, Origin: nil, PromptInFlight: false}
	ctx := t.Context()

	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	failure := core.MoveFailurePrefix + " while checkpointing"
	session.SetLastFailure(core.SessionFailureMove, failure)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.installRelaySessions(map[string]struct{}{session.ID: {}})
		return struct{}{}
	})

	// Reattachment to a turn already running when the failure was recorded
	// establishes a frontier. Neither replay nor its completion is recovery.
	view := readyStartupView()
	observe(&view, core.RelayObservationHarnessTurnStarted{StartedAtMs: 100})
	if err := state.publishSession(ctx, session.ID, cloneStartupView(view)); err != nil {
		t.Fatal(err)
	}
	observe(&view, settled)
	if err := state.publishSession(ctx, session.ID, cloneStartupView(view)); err != nil {
		t.Fatal(err)
	}
	if record, _ := state.SessionRecord(session.ID); !reflect.DeepEqual(record.LastError, session.LastError) {
		t.Fatalf("last error = %v, want %v", record.LastError, session.LastError)
	}

	// A mailbox/event wake has no ControllerAction. Coalesce its whole turn
	// to ensure recovery is based on the start, even if it already ended.
	observe(&view, core.RelayObservationHarnessTurnStarted{StartedAtMs: 200})
	observe(&view, settled)
	if err := state.publishSession(ctx, session.ID, cloneStartupView(view)); err != nil {
		t.Fatal(err)
	}
	startupTestWaitUntil(t, 10*time.Second, "the new relay turn to clear the public failure", func() bool {
		record, _ := state.SessionRecord(session.ID)
		return record.LastError == nil
	})
	if saved, err := store.LoadSessionRecord(session.ID); err != nil || saved == nil || saved.LastError != nil {
		t.Fatalf("saved record = %+v (%v), want one without a last error", saved, err)
	}

	rawError := "ssh host private-worker: connection refused"
	session.LastError = &rawError
	session.UpdatedAt = "2026-10-26T12:00:00Z"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	observe(&view, core.RelayObservationHarnessTurnStarted{StartedAtMs: 300})
	if err := state.publishSession(ctx, session.ID, cloneStartupView(view)); err != nil {
		t.Fatal(err)
	}
	state.ClearRecordedLifecycleFailure(ctx, session.ID, rawError)
	if saved, err := store.LoadSessionRecord(session.ID); err != nil || saved == nil || saved.LastError == nil || *saved.LastError != rawError {
		t.Fatalf("saved record = %+v (%v), want the raw error kept", saved, err)
	}

	// A background clear may run after another lifecycle failure was written.
	again := core.MoveFailurePrefix + " again"
	session.SetLastFailure(core.SessionFailureMove, again)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	observedError := *session.LastError
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	// A different failure must survive even when the timestamp is unchanged.
	later := core.MoveFailurePrefix + " a later operation"
	session.SetLastFailure(core.SessionFailureMove, later)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state.ClearRecordedLifecycleFailure(ctx, session.ID, observedError)
	if saved, err := store.LoadSessionRecord(session.ID); err != nil || saved == nil || !reflect.DeepEqual(saved.LastError, session.LastError) {
		t.Fatalf("saved record = %+v (%v), want the later failure kept", saved, err)
	}
	if cleared, err := loaded.ClearRecordedLifecycleFailure(session.ID, observedError); err != nil || cleared {
		t.Fatalf("a stale controller cleared a different failure: %v, %v", cleared, err)
	}

	// Unrelated writes can bump updated_at while a clear waits to run.
	// Exercise both the daemon entry and a controller loaded before the write.
	observedError = *session.LastError
	loaded, err = controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	session.UpdatedAt = "2026-10-26T12:00:01Z"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	if cleared, err := loaded.ClearRecordedLifecycleFailure(session.ID, observedError); err != nil || !cleared {
		t.Fatalf("a controller loaded before an unrelated write did not clear the failure: %v, %v", cleared, err)
	}
	session.UpdatedAt = "2026-10-26T12:00:02Z"
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state.ClearRecordedLifecycleFailure(ctx, session.ID, observedError)
	if saved, err := store.LoadSessionRecord(session.ID); err != nil || saved == nil || saved.LastError != nil {
		t.Fatalf("saved record = %+v (%v), want the failure cleared", saved, err)
	}
}

// cloneStartupView is `view.clone()`: the snapshot is shared by pointer, so a
// view published earlier must not change when the test observes the next event.
func cloneStartupView(view client.ManagedSessionView) client.ManagedSessionView {
	if view.Snapshot != nil {
		snapshot := *view.Snapshot
		snapshot.Materialized = core.DeepClone(snapshot.Materialized)
		view.Snapshot = &snapshot
	}
	return view
}

// containerUpgradeTestSession is the session of the container upgrade tests:
// running, in the default workspace, with the given target.
func containerUpgradeTestSession(target core.TargetLocator, template string) core.SessionRecord {
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.TargetTemplateID = template
	session.Target = target
	return session
}

// Hard-won: #1326: image maintenance recreated an otherwise current session container.
func TestACurrentWorkerInAnOlderContainerKeepsItsEnvironment(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	resource, err := core.ResourceName("session-1")
	if err != nil {
		t.Fatal(err)
	}
	session := containerUpgradeTestSession(core.TargetLocatorLocalDocker{ContainerID: resource}, "docker")
	template := core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{}}
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(template)
	requested := core.ContainerSettingsRequested(&session)
	if requested.AdditionalMounts == nil {
		// Rust's empty Vec; the store reads it back as an empty slice.
		requested.AdditionalMounts = []core.AdditionalMount{}
	}
	runtimeSettings.ContainerSettings = &requested
	session.TargetRuntime = &runtimeSettings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	durable, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	loaded := controller.Controller{Config: core.DefaultConfig(), State: durable}
	build := core.WorkerBuildID()
	admission := store.SessionAdmission("session-1")
	outcome, err := loaded.UpgradeSessionWorker(t.Context(), &admission, "session-1", core.ProcessExecutor{}, &state.sessionManager, &build)
	if err != nil {
		t.Fatal(err)
	}
	if _, current := outcome.(controller.WorkerUpgradeOutcomeAlreadyCurrent); !current {
		t.Fatalf("outcome = %#v, want AlreadyCurrent", outcome)
	}
	saved, err := store.LoadSessionRecord("session-1")
	if err != nil || saved == nil || !reflect.DeepEqual(*saved, session) {
		t.Fatalf("saved record = %+v (%v), want %+v", saved, err, session)
	}
	restarts, err := store.LoadSessionRestarts()
	if err != nil || len(restarts) != 0 {
		t.Fatalf("restarts = %+v (%v), want none", restarts, err)
	}
}

// A completed preparation failure must retain a cancellable owner, rather than
// leaving an invisible durable intent that prevents every later lifecycle.
func TestFailedContainerPreparationCanBeCancelledAfterResultPublication(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	// Sources with a target, whose failures and losses are their own.
	source := runtimeTestSession("failing-source", core.DefaultWorkspaceID, core.SessionStateRunning)
	source.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/isolated/failing-source")}
	lost := runtimeTestSession("lost-source", core.DefaultWorkspaceID, core.SessionStateRunning)
	lost.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/isolated/lost-source")}
	for _, record := range []*core.SessionRecord{&source, &lost} {
		if err := store.SaveSession(record); err != nil {
			t.Fatal(err)
		}
	}
	state := testRuntimeState(t)
	feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
		sessions.Insert(source.ID, source)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	// whilePending runs inside the upgrade's lifecycle once its intent is bound.
	var whilePending func(sessionID string)
	failPreparation := func(sessionID string) {
		t.Helper()
		result, err := state.startOrJoinLifecycle(ctx, sessionID, lifecycleKindUpgradeContainer,
			func(_ context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				intent, err := store.BeginContainerUpgrade(id, "upgrade-test", control.Cancelled, targets.ContainerUpgradeTestPlan(id), nil)
				if err != nil {
					return nil, err
				}
				if err := state.bindRestartIntent(id, intent.OperationID); err != nil {
					return nil, err
				}
				if whilePending != nil {
					whilePending(id)
				}
				return nil, errors.New("fixture image preparation failure before stopping the worker")
			})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runtimeStateWaitLifecycleResult(ctx, result); err == nil {
			t.Fatal("the failed preparation reported success")
		}
		state.removeCompletedLifecycle(result)
	}
	requireCancellable := func(sessionID string) {
		t.Helper()
		cancellable := false
		for _, view := range state.ActiveLifecycles() {
			cancellable = cancellable || (view.SessionID == sessionID && view.Cancellable)
		}
		if !cancellable {
			t.Fatalf("no cancellable lifecycle remains for %s: %+v", sessionID, state.ActiveLifecycles())
		}
	}

	// The upgrade has replaced nothing yet, so a harness that fails now is the
	// source's. Its failure is recorded, and Cancel leaves it for Resume.
	missing := client.ManagedSessionView{
		Error: &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindTargetMissing, Message: "the source container was removed"},
	}
	// A running upgrade that has not committed can wait for a long time, and
	// it lets recovery run while it stages the worker.
	whilePending = func(id string) {
		if _, _, found := state.missingTargetRecord(id, &missing); !found {
			t.Error("a running pending upgrade hid its source's missing target")
		}
	}
	failPreparation(source.ID)
	whilePending = nil
	observed, err := store.LoadSessionRecord(source.ID)
	if err != nil || observed == nil {
		t.Fatalf("source record = %+v (%v)", observed, err)
	}
	// Nor has it touched the container, so a missing one is a real loss and
	// a stopped worker is recovery's to probe. (Completing the lifecycle
	// reloaded the sessions the fixture holds.)
	feedEditSessions(state, func(sessions *core.SnapshotMap[string, core.SessionRecord]) {
		sessions.Insert(source.ID, *observed)
	})
	if _, _, found := state.missingTargetRecord(source.ID, &missing); !found {
		t.Error("a failed pending upgrade hid its source's missing target")
	}
	recovery := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  observed.Target,
		LivenessProbe: targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("probe-source", nil)),
		Restart:       targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{Description: "restart the source worker"}),
	}
	// The refusing executor panics on the first command recovery runs.
	probed := func() (ran any) {
		defer func() { ran = recover() }()
		outcome, err := sessionruntime.RecoverWorkerControlled(ctx, recovery, true, &source.ID, &controller.RefusingExecutor{Value: "recovery"})
		t.Logf("recovery ran no command: %#v (%v)", outcome, err)
		return nil
	}()
	if !strings.Contains(fmt.Sprint(probed), "probe-source") {
		t.Errorf("recovery of a source whose upgrade is pending did not probe it: %v", probed)
	}
	failPreparation(lost.ID)
	if _, changed, err := store.MarkSessionTargetMissing(lost.ID, "the source container was removed", "later"); err != nil || !changed {
		t.Errorf("a pending upgrade hid a missing target: %v, %v", changed, err)
	}
	// The recorded loss stops the upgrade from committing over the source it
	// cannot replace without, and leaves it cancellable.
	commit, err := store.TryCommitContainerUpgrade(lost.ID, "upgrade-test", nil)
	if refusal, refused := core.RefusalOf(err); !refused || !refusal.IsFinal() || refusal.Message() != "The original container or its workspace is unavailable, so Mjolnir could not upgrade it. Cancel this upgrade." {
		t.Errorf("commit over a recorded missing source = %#v (%v), want a final refusal to cancel the upgrade", commit, err)
	}
	if intent, err := store.LoadSessionRestart(lost.ID); err != nil || intent == nil || intent.Phase != store.SessionRestartPhaseStopping {
		t.Errorf("upgrade after the refused commit = %+v (%v), want it still pending", intent, err)
	}
	if err := state.CancelContainerUpgrade(ctx, lost.ID); err != nil {
		t.Fatal(err)
	}
	if failed, err := store.FailUnreadySession(source.ID, "the source's harness failed", observed.State, observed.UpdatedAt); err != nil || failed == nil {
		t.Fatalf("a pending upgrade hid the source's failure: %+v (%v)", failed, err)
	}
	requireCancellable(source.ID)
	if err := state.CancelContainerUpgrade(ctx, source.ID); err != nil {
		t.Fatal(err)
	}
	failed, err := store.LoadSessionRecord(source.ID)
	if err != nil || failed == nil || failed.State != core.SessionStateError {
		t.Fatalf("source record after Cancel = %+v (%v), want error", failed, err)
	}
	var capture wiretypes.RuntimeProjection
	capture.Records.Insert(source.ID, *failed)
	verdProject(&capture, &wiretypes.RuntimeProjection{}, nil, nil)
	if verdict := verdictOf(t, &capture, source.ID); verdict.Resume != wiretypes.SessionOfferReady || verdict.Restart != wiretypes.SessionOfferHidden {
		t.Fatalf("resume = %v, restart = %v; want Ready, Hidden", verdict.Resume, verdict.Restart)
	}

	failPreparation("session-1")
	requireCancellable("session-1")
	if err := state.CancelContainerUpgrade(ctx, "session-1"); err != nil {
		t.Fatal(err)
	}
	if restarts, err := store.LoadSessionRestarts(); err != nil || len(restarts) != 0 {
		t.Fatalf("restarts = %+v (%v), want none", restarts, err)
	}
	if active := state.ActiveLifecycles(); len(active) != 0 {
		t.Fatalf("active lifecycles = %+v, want none", active)
	}
	saved, err := store.LoadSessionRecord("session-1")
	if err != nil || saved == nil {
		t.Fatalf("saved record = %+v (%v)", saved, err)
	}
	if message, public := saved.PublicError(); !public || saved.FailureKind() != core.SessionFailureContainerUpgrade {
		t.Fatalf("public error = %q (%v), want the container upgrade failure", message, public)
	}
	restored := *saved
	restored.LastError, restored.LastFailure = nil, nil
	restored.UpdatedAt = session.UpdatedAt
	// Recording the failure advanced the database-owned generation.
	restored.FailureGeneration = session.FailureGeneration
	if !reflect.DeepEqual(restored, session) {
		t.Fatalf("saved record = %+v, want %+v", restored, session)
	}

	// A late upgrade Cancel must not cancel the next ordinary operation.
	release := make(chan struct{}, 1)
	suspend, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend,
		func(_ context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			<-release
			return daemonLifecycleResultDone{}, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.CancelContainerUpgrade(ctx, "session-1"); err == nil {
		t.Fatal("a late upgrade Cancel was accepted by an ordinary operation")
	}
	accepted := withOwner(state, func(owner *runtimeStateOwner) bool {
		return owner.lifecycle["session-1"].control.cancelAccepted()
	})
	if accepted {
		t.Fatal("the late upgrade Cancel cancelled the next ordinary operation")
	}
	notifyPermit(release)
	if _, err := runtimeStateWaitLifecycleResult(ctx, suspend); err != nil {
		t.Fatalf("the ordinary operation failed: %v", err)
	}
}

func TestAPendingContainerUpgradeCancelsWithoutRecordingASessionFailure(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	record := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	ready := make(chan struct{}, 1)
	result, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindUpgradeContainer,
		func(_ context.Context, state *RuntimeState, id string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			cancelled := control.Cancelled
			if _, err := store.BeginContainerUpgrade(id, "upgrade-test", cancelled, targets.ContainerUpgradeTestPlan(id), nil); err != nil {
				return nil, err
			}
			if err := state.bindRestartIntent(id, "upgrade-test"); err != nil {
				return nil, err
			}
			notifyPermit(ready)
			for !cancelled.Load() {
				time.Sleep(10 * time.Millisecond)
			}
			return nil, errors.New("pending container upgrade cancelled; environment retained")
		})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(60 * time.Second):
		t.Fatal("the upgrade never recorded its intent")
	}
	if err := state.CancelContainerUpgrade(ctx, "session-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, result); err != nil {
		t.Fatalf("the cancelled upgrade reported a failure: %v", err)
	}
	if restarts, err := store.LoadSessionRestarts(); err != nil || len(restarts) != 0 {
		t.Fatalf("restarts = %+v (%v), want none", restarts, err)
	}
	saved, err := store.LoadSessionRecord("session-1")
	if err != nil || saved == nil || !reflect.DeepEqual(*saved, record) {
		t.Fatalf("saved record = %+v (%v), want %+v", saved, err, record)
	}
}

// A recovered committed request must keep the same cancellation boundary even
// when inspection fails before the replacement helper can be entered again.
func TestRecoveredContainerReplacementKeepsCommitAuthorityAfterFailure(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	resource, err := core.ResourceName("session-1")
	if err != nil {
		t.Fatal(err)
	}
	record := containerUpgradeTestSession(core.TargetLocatorLocalPodman{ContainerID: resource, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}, "podman")
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginContainerUpgrade("session-1", "upgrade-test", new(atomic.Bool), targets.ContainerUpgradeTestPlan("session-1"), nil); err != nil {
		t.Fatal(err)
	}
	if commit, err := store.TryCommitContainerUpgrade("session-1", "upgrade-test", nil); err != nil || !commit.IsCommitted() {
		t.Fatalf("commit = %#v (%v), want committed", commit, err)
	}
	state := testRuntimeState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	requestKey := "recovered"
	result, err := state.admitLifecycle(ctx, "session-1", lifecycleKindUpgradeContainer,
		lifecycleStart{
			origin:              core.LifecycleOriginAutomatic,
			resumeWorkspaceID:   nil,
			requestKey:          &requestKey,
			control:             nil,
			phase:               lifecyclePhaseRetiringContainer{},
			moveOperationID:     nil,
			deferrableAdmission: nil,
			holdsThroughDrain:   false,
		},
		func(_ context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			if err := state.bindRestartIntent(id, "upgrade-test"); err != nil {
				return nil, err
			}
			return nil, errors.New("fixture engine unavailable before committed recovery")
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, result); err == nil {
		t.Fatal("the failed recovery reported success")
	}
	state.removeCompletedLifecycle(result)
	if err := state.CancelLifecycleWithIntent(ctx, "session-1"); err == nil {
		t.Fatal("a committed replacement was cancelled")
	}
	if _, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend,
		func(_ context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			return daemonLifecycleResultDone{}, nil
		}); err == nil {
		t.Fatal("a Suspend was admitted over a committed replacement")
	}
	restarts, err := store.LoadSessionRestarts()
	if err != nil || len(restarts) == 0 || restarts[0].Phase != store.SessionRestartPhaseRecreatingContainer {
		t.Fatalf("restarts = %+v (%v), want one recreating the container", restarts, err)
	}
	committed, accepted := withOwner2(state, func(owner *runtimeStateOwner) (bool, bool) {
		active := owner.lifecycle["session-1"]
		return active.control.isCommitted(), active.control.cancelAccepted()
	})
	if !committed {
		t.Fatal("the recovered lifecycle lost its commit")
	}
	if accepted {
		t.Fatal("the recovered lifecycle accepted a cancel")
	}

	missing := client.ManagedSessionView{
		Connected:            false,
		ConnectionGeneration: 0,
		Error:                &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindTargetMissing, Message: "retained source was renamed"},
	}
	if _, _, found := state.missingTargetRecord("session-1", &missing); found {
		t.Fatal("a retained upgrade source was recorded as a missing target")
	}
	if _, changed, err := store.MarkSessionTargetMissing("session-1", "stale missing-target observation", "later"); err != nil || changed {
		t.Fatalf("a stale missing-target write changed the session: %v, %v", changed, err)
	}
	saved, err := store.LoadSessionRecord("session-1")
	if err != nil || saved == nil {
		t.Fatalf("saved record = %+v (%v)", saved, err)
	}
	// The error state would refuse the retry that Resume then asks for.
	if failed, err := store.FailUnreadySession("session-1", "the replacement's harness failed", saved.State, saved.UpdatedAt); err != nil || failed != nil {
		t.Fatalf("a harness failure settled a session its upgrade owns: %+v (%v)", failed, err)
	}
	if !reflect.DeepEqual(saved.Target, record.Target) {
		t.Fatalf("target = %+v, want %+v", saved.Target, record.Target)
	}
	if saved.State != core.SessionStateRunning {
		t.Fatalf("state = %v, want Running", saved.State)
	}
	if background, err := store.CurrentBackgroundSession(saved, false); err != nil || background != nil {
		t.Fatalf("current background session = %+v (%v), want none", background, err)
	}
	executor := &controller.RefusingExecutor{Value: "background recovery accessed retained upgrade storage"}
	recovery := sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  saved.Target,
		Target:        nil,
		Workspace:     nil,
		LivenessProbe: targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("must-not-run", nil)),
		ExitRecord:    nil,
		BinaryRefresh: nil,
		LaunchRefresh: nil,
		Restart:       targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{Description: "background recovery must stay suppressed", Commands: nil}),
	}
	sessionID := "session-1"
	outcome, err := sessionruntime.RecoverWorkerControlled(ctx, recovery, true, &sessionID, executor)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Kind != sessionruntime.WorkerRecoveryOutcomeKindSuppressed {
		t.Fatalf("recovery outcome = %#v, want Suppressed", outcome)
	}
	durable, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	loaded := controller.Controller{Config: core.DefaultConfig(), State: durable}
	admission := store.SessionAdmission("session-1")
	older := "older-build"
	upgrade, err := loaded.UpgradeSessionWorker(ctx, &admission, "session-1", executor, &state.sessionManager, &older)
	if err != nil {
		t.Fatal(err)
	}
	if _, deferred := upgrade.(controller.WorkerUpgradeOutcomeDeferred); !deferred {
		t.Fatalf("upgrade outcome = %#v, want Deferred", upgrade)
	}
}

// A failed committed upgrade keeps the session's source and storage until it is
// retried or the session is destroyed. Its lifecycle entry is evicted once
// enough later lifecycles complete, and a new daemon has none, so admission
// must ask the durable intent.
func TestACommittedContainerUpgradeRefusesStopsAfterItsLifecycleIsForgotten(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	record := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeSaveSession(t, &record)
	checkRemoved := commitUpgradeForDestroy(t, record.ID)
	state := testRuntimeState(t)
	insertTestSession(state, record)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	requestKey := "recovered"
	result, err := state.admitLifecycle(ctx, "session-1", lifecycleKindUpgradeContainer,
		lifecycleStart{origin: core.LifecycleOriginAutomatic, requestKey: &requestKey, phase: lifecyclePhaseRetiringContainer{}},
		func(_ context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			if err := state.bindRestartIntent(id, "upgrade-test"); err != nil {
				return nil, err
			}
			return nil, errors.New("fixture engine unavailable during committed recovery")
		})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, result); err == nil {
		t.Fatal("the failed upgrade reported success")
	}
	receipt := withOwner(state, func(owner *runtimeStateOwner) client.LifecycleReceipt {
		return client.LifecycleReceipt{SessionID: record.ID, OperationID: owner.lifecycle[record.ID].operationID}
	})
	state.removeCompletedLifecycle(result)
	done := func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		return daemonLifecycleResultDone{}, nil
	}
	for index := range completeLifecycleRetainedOutcomes {
		if _, err := state.runLifecycle(ctx, fmt.Sprintf("other-%d", index), lifecycleKindSuspend, done); err != nil {
			t.Fatal(err)
		}
	}
	if forgotten := withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle["session-1"] == nil }); !forgotten {
		t.Fatal("the failed upgrade's lifecycle entry was not evicted; the fixture no longer reaches the condition")
	}

	completion, err := state.waitSessionLifecycle(ctx, receipt)
	if unavailable, ok := completion.(client.LifecycleCompletionLifecycleObservationUnavailable); err != nil || !ok || unavailable.Receipt != receipt {
		t.Fatalf("evicted receipt = %#v, %v, want unavailable", completion, err)
	}

	refusesStops := func(state *RuntimeState) {
		t.Helper()
		refused := func(operation string, err error) {
			t.Helper()
			refusal, refused := core.RefusalOf(err)
			if !refused || !refusal.IsFinal() || !strings.Contains(refusal.Message(), "its source and storage are kept") || !strings.Contains(refusal.Message(), "Retry the upgrade") {
				t.Errorf("%s over a committed replacement = %v, want the retained-upgrade refusal", operation, err)
			}
		}
		_, err := state.runHousekeepingPark(ctx, "session-1", done)
		refused("Park", err)
		_, err = state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindSuspend, done)
		refused("Suspend", err)
		_, err = state.admitPermanentCloseLifecycle(ctx, "session-1", lifecycleKindSuspend, lifecycleStartRequest("close", nil, nil), nil, false, done)
		refused("Close", err)
	}
	refusesStops(state)
	// A new daemon has no lifecycle entry for the upgrade.
	refusesStops(testRuntimeState(t))

	retryKey := "retry"
	retry, err := state.admitLifecycle(ctx, "session-1", lifecycleKindUpgradeContainer, lifecycleStartRequest(retryKey, nil, nil),
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			return nil, errors.New("fixture retry fails again")
		})
	if err != nil {
		t.Fatalf("the upgrade's retry was refused: %v", err)
	}
	if _, err := runtimeStateWaitLifecycleResult(ctx, retry); err == nil {
		t.Fatal("the fixture retry reported success")
	}
	resumeMust(t, state.ForceDestroySession(ctx, record.ID, controller.BranchDispositionKeep))
	checkRemoved()
	if intent, err := store.LoadSessionRestart("session-1"); err != nil || intent != nil {
		t.Fatalf("intent after Destroy = %+v (%v), want none", intent, err)
	}
}

// A daemon before #2378 could record an error over a session whose upgrade was
// committed. Resume is refused there, so recovery must make the retry available
// again even when the upgrade fails once more. An error under a pending upgrade
// is the source's own, and recovery must keep it.
func TestUpgradeRecoveryRepairsAnErrorOnlyAfterTheReplacementCommitted(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	// No engine can run: the recovered upgrade fails while it prepares.
	t.Setenv("PATH", t.TempDir())
	state := testRuntimeState(t)
	want := map[string]core.SessionState{"committed": core.SessionStateRunning, "uncommitted": core.SessionStateError}
	for id := range want {
		record := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/isolated/" + id)}
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
		if _, err := store.BeginContainerUpgrade(id, "upgrade-"+id, new(atomic.Bool), targets.ContainerUpgradeTestPlan(id), nil); err != nil {
			t.Fatal(err)
		}
		if id == "committed" {
			if commit, err := store.TryCommitContainerUpgrade(id, "upgrade-"+id, nil); err != nil || !commit.IsCommitted() {
				t.Fatalf("commit = %#v (%v), want committed", commit, err)
			}
		}
		record.State = core.SessionStateError
		cause := "the harness failed"
		record.LastError = &cause
		if err := store.SaveLifecycleSession(&record); err != nil {
			t.Fatal(err)
		}
		insertTestSession(state, record)
	}
	intents, err := store.LoadSessionRestarts()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.recoverRestarts(t.Context(), intents); err != nil {
		t.Fatal(err)
	}
	for id, wantState := range want {
		result := withOwner(state, func(owner *runtimeStateOwner) lifecycleWatch {
			return owner.lifecycle[id].result.Clone()
		})
		_, upgradeErr := runtimeStateWaitLifecycleResult(t.Context(), result)
		result.Close()
		if upgradeErr == nil {
			t.Fatalf("the %s upgrade succeeded without an engine", id)
		}
		saved, err := store.LoadSessionRecord(id)
		if err != nil || saved == nil || saved.State != wantState {
			t.Fatalf("%s: saved record = %+v (%v), want %s", id, saved, err, wantState)
		}
		if intent, err := store.LoadSessionRestart(id); err != nil || intent == nil {
			t.Fatalf("%s: intent = %+v (%v), want the upgrade retained", id, intent, err)
		}
	}
}

// Child wake/creation and container replacement must choose under the same
// database writer, even if the parent's previous idle observation is stale.
func TestContainerReplacementSerializesWithChildWakeAndRegistration(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx := t.Context()
	parent := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("child-1", core.DefaultWorkspaceID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/isolated/child-1")}
	childRecord := runtimeTestSubagent("child-1", "session-1")
	if err := store.SaveSubagentSession(&child, &childRecord); err != nil {
		t.Fatal(err)
	}
	plan := targets.ContainerUpgradeTestPlan("session-1")
	if _, err := store.BeginContainerUpgrade("session-1", "upgrade-test", new(atomic.Bool), plan, nil); err != nil {
		t.Fatal(err)
	}
	wake := store.WorkerRestartIntent{OperationID: "wake-1", Target: child.Target, DesiredBuild: "fixture"}
	owner, err := store.WorkerTestPermit(ctx, "child-1", "test child wake")
	if err != nil || owner == nil {
		t.Fatalf("worker permit = %v (%v), want one", owner, err)
	}
	defer owner.Release()
	scoped := owner.Scope(ctx)
	commit := func() store.ContainerUpgradeCommit {
		t.Helper()
		commit, err := store.TryCommitContainerUpgrade("session-1", "upgrade-test", nil)
		if err != nil {
			t.Fatal(err)
		}
		return commit
	}
	if err := store.BeginSessionUnpark(scoped, "child-1", &wake, nil, nil); err != nil {
		t.Fatal(err)
	}
	if commit().IsCommitted() {
		t.Fatal("a replacement committed over a child that is waking")
	}
	if err := store.FinishWorkerRestart(scoped, "child-1", "wake-1"); err != nil {
		t.Fatal(err)
	}
	child.State = core.SessionStateParked
	if err := store.SaveSession(&child); err != nil {
		t.Fatal(err)
	}
	preparing := runtimeTestSession("preparing-child", core.DefaultWorkspaceID, core.SessionStateProvisioning)
	preparingRecord := runtimeTestSubagent("preparing-child", "session-1")
	if err := store.SaveSubagentSession(&preparing, &preparingRecord); err != nil {
		t.Fatal(err)
	}
	if commit().IsCommitted() {
		t.Fatal("a registered child owns startup before its target is assigned")
	}
	// The parent's pending upgrade does not own the child's startup: hiding its
	// failure would leave the child in the upgrade's way.
	preparing.State = core.SessionStateRunning
	if err := store.SaveSession(&preparing); err != nil {
		t.Fatal(err)
	}
	if failed, err := store.FailUnreadySession("preparing-child", "the child's harness failed", preparing.State, preparing.UpdatedAt); err != nil || failed == nil || failed.State != core.SessionStateError {
		t.Fatalf("failed child = %+v (%v), want its failure recorded", failed, err)
	}
	if !commit().IsCommitted() {
		t.Fatal("the replacement did not commit once no child could start")
	}
	if err := store.BeginSessionUnpark(scoped, "child-1", &wake, nil, nil); err == nil {
		t.Fatal("a child woke over a committed replacement")
	}
	newChild := runtimeTestSession("child-2", core.DefaultWorkspaceID, core.SessionStateProvisioning)
	newChildRecord := runtimeTestSubagent("child-2", "session-1")
	if err := store.SaveSubagentSession(&newChild, &newChildRecord); err == nil {
		t.Fatal("a child registered over a committed replacement")
	}
	if loaded, err := store.LoadSessionRecord("child-2"); err != nil || loaded != nil {
		t.Fatalf("child-2 = %+v (%v), want none", loaded, err)
	}
	if restart, err := store.LoadWorkerRestart("child-1"); err != nil || restart != nil {
		t.Fatalf("worker restart = %+v (%v), want none", restart, err)
	}
	if err := store.RequestSessionRestartCancel("session-1", "upgrade-test"); err == nil {
		t.Fatal("a committed replacement accepted a cancel")
	}
	restarts, err := store.LoadSessionRestarts()
	if err != nil || len(restarts) == 0 || !reflect.DeepEqual(restarts[0].ContainerUpgrade, &plan) {
		t.Fatalf("restarts = %+v (%v), want the plan %+v", restarts, err, plan)
	}
}

// Hard-won: 955f4204: Restart admission must serialize settings edits without granting replacement authority.
func TestRestartComparesPersistedAppliedSettingsAndSerializesMountEdits(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	resource, err := core.ResourceName("session-1")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	session.Target = core.TargetLocatorLocalPodman{ContainerID: resource, WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	session.AdditionalMounts = []core.AdditionalMount{{Source: "/srv/reference", Destination: "/reference", Access: core.MountAccessRo}}
	template := core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{}}
	runtimeSettings := core.TargetRuntimeSettingsFromTemplate(template)
	applied := core.ContainerSettingsRequested(&session)
	runtimeSettings.ContainerSettings = &applied
	session.TargetRuntime = &runtimeSettings
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	intent, err := store.BeginSessionRestart("session-1", "restart-settings", new(atomic.Bool), true)
	if err != nil {
		t.Fatal(err)
	}
	if intent.ContainerRecreationAcknowledged {
		t.Fatal("a Restart that changes nothing acknowledged a container recreation")
	}
	if intent.ContainerUpgrade != nil {
		t.Fatalf("a Restart carries a container upgrade: %+v", intent.ContainerUpgrade)
	}
	_, refused := store.SetSessionContainerSettings("session-1", store.ValidatedContainerSettings{Baseline: store.ContainerSettingsBaselineOf(&session)}, "later")
	if refused == nil {
		t.Fatal("a settings edit was accepted while a Restart owned the session")
	}
	if _, isRefusal := core.RefusalOf(refused); !isRefusal {
		t.Fatalf("the settings edit failed with %v, want a refusal", refused)
	}

	if err := store.AdvanceSessionRestart("session-1", "restart-settings", store.SessionRestartPhaseRecreatingContainer); err == nil {
		t.Fatal("a Restart advanced to recreating the container without authority")
	}
	restarts, err := store.LoadSessionRestarts()
	if err != nil || len(restarts) == 0 || restarts[0].Phase != store.SessionRestartPhaseStopping {
		t.Fatalf("restarts = %+v (%v), want one still stopping", restarts, err)
	}
	if err := store.CancelSessionRestart("session-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetSessionContainerSettings("session-1", store.ValidatedContainerSettings{Baseline: store.ContainerSettingsBaselineOf(&session)}, "later"); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #1898: a wake that started the stopped container after an upgrade
// stopped it made the engine refuse the replacement.
func TestContainerReplacementWaitsForAWakeThatHasSavedNothingYet(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	parent := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("child-1", core.DefaultWorkspaceID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/isolated/child-1")}
	childRecord := runtimeTestSubagent("child-1", "session-1")
	if err := store.SaveSubagentSession(&child, &childRecord); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginContainerUpgrade("session-1", "upgrade-test", new(atomic.Bool), targets.ContainerUpgradeTestPlan("session-1"), nil); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	releaseUpgrade, releaseWake := make(chan struct{}), make(chan struct{})
	hold := func(release chan struct{}) func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		return func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			<-release
			return daemonLifecycleResultDone{}, nil
		}
	}
	upgrade, err := state.startOrJoinLifecycle(ctx, "session-1", lifecycleKindUpgradeContainer, hold(releaseUpgrade))
	if err != nil {
		t.Fatal(err)
	}
	wake, err := state.startOrJoinLifecycle(ctx, "child-1", lifecycleKindUnpark, hold(releaseWake))
	if err != nil {
		t.Fatal(err)
	}
	if committed, err := state.tryCommitContainerUpgrade("session-1", "upgrade-test"); err != nil || committed {
		t.Fatalf("commit during the wake = %v (%v), want it to wait", committed, err)
	}
	close(releaseWake)
	if _, err := runtimeStateWaitLifecycleResult(ctx, wake); err != nil {
		t.Fatal(err)
	}
	if committed, err := state.tryCommitContainerUpgrade("session-1", "upgrade-test"); err != nil || !committed {
		t.Fatalf("commit after the wake = %v (%v), want committed", committed, err)
	}
	close(releaseUpgrade)
	if _, err := runtimeStateWaitLifecycleResult(ctx, upgrade); err != nil {
		t.Fatal(err)
	}
}

// pinTestEngine stands in for Podman on a host that holds one upgrade's
// temporary image tag, the file "pin".
func pinTestEngine(t *testing.T) string {
	t.Helper()
	return `#!/bin/sh
cd "${0%/*}" || exit 1
printf '%s\n' "$*" >>log
case "$*" in
    "image inspect "*)
        touch inspected
        ` + core.TestShellWait(t, "[ -f stall ]") + `
        if [ -f unreachable ]; then echo "connection refused" >&2; exit 125; fi
        if [ ! -f pin ]; then echo "image not known" >&2; exit 125; fi
        echo sha256:target ;;
    "container inspect "*)
        [ -f backup ] || { echo "no such container" >&2; exit 1; }
        case "$3" in
            *-upgrade-upgrade-test|source-container) id=source-container ;;
            *) [ ! -f renamed ] || { echo "no such container" >&2; exit 1; }
               id=replacement ;;
        esac
        echo '[{"Id":"'"$id"'","Name":"fixture","Image":"sha256:image","Mounts":[],"HostConfig":{},"State":{"Status":"exited","Running":false},"Config":{"Image":"fixture","Labels":{"dev.mj.managed":"true","dev.mj.session":"session-1","dev.mj.container-upgrade":"upgrade-test"}}}]' ;;
    "rm source-container") rm backup ;;
    "untag "*) rm pin ;;
    "container ls "*|"volume ls "*|"rm --force "*|info*) ;;
    *) echo "no such container" >&2; exit 1 ;;
esac
`
}

func commitUpgradeForDestroy(t *testing.T, id string) func() {
	t.Helper()
	dir := t.TempDir()
	plan := targets.ContainerUpgradeTestPlan(id)
	if runtime.GOOS != "windows" {
		plan.ImagePinReserved = true
		core.InstallScriptOnlyFake(dir, "podman", strings.ReplaceAll(pinTestEngine(t), "session-1", id))
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
		for _, name := range []string{"pin", "backup", "renamed"} {
			resumeMust(t, os.WriteFile(filepath.Join(dir, name), nil, 0600))
		}
	}
	_, err := store.BeginContainerUpgrade(id, "upgrade-test", new(atomic.Bool), plan, nil)
	resumeMust(t, err)
	if commit, err := store.TryCommitContainerUpgrade(id, "upgrade-test", nil); err != nil || !commit.IsCommitted() {
		t.Fatalf("commit = %#v (%v), want committed", commit, err)
	}
	return func() {
		t.Helper()
		for _, name := range []string{"pin", "backup"} {
			if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s after destroy: %v", name, err)
			}
		}
	}
}

func TestContainerUpgradeWaitingNoticeLocalizesBlockers(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	parent := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeMust(t, store.SaveSession(&parent))
	child := runtimeTestSession("child-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/isolated/child-1")}
	record := runtimeTestSubagent(child.ID, parent.ID)
	resumeMust(t, store.SaveSubagentSession(&child, &record))
	_, err := store.BeginContainerUpgrade(parent.ID, "upgrade-test", new(atomic.Bool), targets.ContainerUpgradeTestPlan(parent.ID), nil)
	resumeMust(t, err)
	move := retainedStartupTestMove(&child)
	resumeMust(t, store.SaveMoveOperation(&move))
	spawn := core.SubagentToolRequest{RequestID: "request-new-child", CreatedAtMs: 1, Action: core.SubagentToolActionSpawnOrchestrator{TaskName: "audit deps", Instructions: "work"}}
	_, err = store.PrepareDelegation(parent.ID, store.PreparedDelegation{Request: spawn})
	resumeMust(t, err)
	state := testRuntimeState(t)
	release := make(chan struct{})
	upgrade, err := state.startOrJoinLifecycle(t.Context(), parent.ID, lifecycleKindUpgradeContainer, closeTestWaiter(release))
	resumeMust(t, err)
	defer func() {
		close(release)
		_, err := runtimeStateWaitLifecycleResult(t.Context(), upgrade)
		resumeMust(t, err)
	}()
	if committed, err := state.tryCommitContainerUpgrade(parent.ID, "upgrade-test"); err != nil || committed {
		t.Fatalf("commit = %v (%v), want it to wait", committed, err)
	}
	metadata := wiretypes.RuntimeMetadata{Lifecycles: state.ActiveLifecycles()}
	frame := wiretypes.RuntimeFrame{Kind: wiretypes.RuntimeFrameDelta, Changes: &wiretypes.RuntimeDelta{Metadata: &metadata}}
	for _, tc := range []struct {
		language l10n.Language
		want     string
	}{
		{"en", "Container upgrade waiting for moving session child-1, worker session child-1 (Running), accepted delegation requests"},
		{"fr", "Mise à niveau du conteneur en attente de la session child-1 en cours de déplacement, la session de worker child-1 (En cours d'exécution), demandes de délégation acceptées"},
		{"es", "La actualización del contenedor espera a la sesión child-1 en proceso de traslado, la sesión de worker child-1 (En ejecución), las solicitudes de delegación aceptadas"},
		{"pt-BR", "A atualização do contêiner está aguardando a sessão child-1 em transferência, a sessão de worker child-1 (Em execução), as solicitações de delegação aceitas"},
	} {
		got := frame.In(l10n.For(tc.language)).Changes.Metadata.Lifecycles[0].Notice
		if got == nil {
			t.Fatalf("%s: missing notice", tc.language)
		}
		if *got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.language, *got, tc.want)
		}
	}
}
