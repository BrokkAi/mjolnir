// Port of the tests of mj-controller/src/controller/lifecycle/tests.rs, lines
// 20-956 (part A, first half). The items they share are in
// controller_lifecycle_tests_support_test.go.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestOwningSettlementRecordsKindAfterClosing(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	for _, entry := range []struct {
		id         string
		settlement SuspendSettlement
		kind       core.CloseKind
	}{
		{"11111111111111111111111111111111", SuspendSettlementSuspend, core.CloseKindSuspend},
		{"22222222222222222222222222222222", SuspendSettlementPermanentClose, core.CloseKindClose},
	} {
		session := store.CheckpointTestSession(entry.id)
		session.State = core.SessionStateError
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/worker/" + entry.id)}
		requireNoError(t, store.SaveSession(&session))
		session.State = core.SessionStateClosing
		requireNoError(t, store.SaveLifecycleSession(&session))
		closeKind := func() *core.CloseKind {
			snapshot, err := store.ActorSubmissionCheck(entry.id, nil)
			requireNoError(t, err)
			return snapshot.CloseKind
		}
		if got := closeKind(); got != nil {
			t.Fatalf("%s: close kind %v before the close committed, want none", entry.id, *got)
		}
		persist := entry.settlement.withCheckpoint(store.RecoveryRetirement{})
		session.State = core.SessionStateDestroying
		requireNoError(t, persist(&session))
		if got := closeKind(); got == nil || *got != entry.kind {
			t.Fatalf("%s: close kind %v after destroying, want %v", entry.id, got, entry.kind)
		}
		session.State = core.SessionStateStopped
		requireNoError(t, persist(&session))
		if got := closeKind(); got == nil || *got != entry.kind {
			t.Fatalf("%s: close kind %v after stopped, want %v", entry.id, got, entry.kind)
		}
	}
}

func TestUnresolvedSuspendErrorSurvivesAnExitedWorker(t *testing.T) {
	probed := false
	absent := func() (core.WorkerRunMode, bool, error) { return core.WorkerRunModeHarness, false, nil }
	_, _, failure := classifyPostStopError(
		withLifecycleFailureReason(errors.New("unconfirmed stop"), sessiontypes.LifecycleFailureReasonSuspendPending),
		false,
		false,
		func() (core.WorkerRunMode, bool, error) {
			probed = true
			return absent()
		},
	)
	if failure == nil {
		t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
	}
	var reason sessiontypes.LifecycleFailureReason
	if !errors.As(failure, &reason) || reason != sessiontypes.LifecycleFailureReasonSuspendPending {
		t.Fatalf("the failure carries %v, want SuspendPending", failure)
	}
	if probed {
		t.Fatal("the worker was probed")
	}
	busy := CheckpointDeferredHarnessBusy()
	for _, entry := range []struct {
		err              error
		quotaUnrequested bool
	}{
		{&busy, false},
		{errors.New("quota stop was never requested"), true},
	} {
		_, decision, err := classifyPostStopError(entry.err, false, entry.quotaUnrequested, absent)
		requireNoError(t, err)
		if decision != core.PostStopErrorDecisionRestartRefusedOriginDelta {
			t.Fatalf("decision = %v, want RestartRefusedOriginDelta", decision)
		}
	}
	_, decision, err := classifyPostStopError(errors.New("explicit suspend"), false, false, absent)
	requireNoError(t, err)
	if decision != core.PostStopErrorDecisionAlreadyStopped {
		t.Fatalf("decision = %v, want AlreadyStopped", decision)
	}
}

// Hard-won: #1986: a cleanup that kept the checkout for want of a recovery copy was retried at every daemon start.
func TestKeptCheckoutCleanupRecordsABlockUntilARecoveryCopyExists(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	id := "0123456789abcdef0123456789abcdef"
	controller := StoppedPodmanCleanupController(id)
	PersistControllerFixture(&controller)
	_, err := lifecycleAScope(t, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.cleanupStoppedTargetWith(ctx, id, &recordingTargets{}, func(*core.SessionRecord) error { return nil }, false)
	})
	if err == nil || err.Error() != controller.State.Sessions.Index(id).KeptCheckoutRefusal().Error() {
		t.Fatalf("cleanup without a recovery copy: %v", err)
	}
	if !controller.DeferredCleanupFailureUnchanged(id) {
		t.Fatal("the recorded cleanup failure is not unchanged while no recovery copy exists")
	}
	checkpointMetadata := WriteNetworkCheckpointArchive(t.TempDir(), id, 7)
	controller.State.Sessions.IndexMut(id).Checkpoint = &checkpointMetadata
	if controller.DeferredCleanupFailureUnchanged(id) {
		t.Fatal("the recorded cleanup failure is unchanged after a verified recovery copy appeared")
	}
}

// Whether a stopped session's target may hold a checkout no verified
// recovery copy covers is asked of the cleanup's own gate, not read from the
// last failure: it holds before any cleanup ran and after a later retry
// recorded another failure. A borrower and an already reclaimed environment
// keep nothing. The recorded kind only paces startup retries, and a row an
// older daemon wrote still does.
func TestAStoppedCheckoutStaysKeptWhateverTheLastCleanupFailureSays(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	id := "0123456789abcdef0123456789abcdef"
	c := StoppedPodmanCleanupController(id)
	PersistControllerFixture(&c)
	kept := func(when string, want bool) {
		t.Helper()
		got, err := c.StoppedCheckoutKept(t.Context(), c.State.Sessions.Index(id))
		requireNoError(t, err)
		if got != want {
			t.Errorf("%s: kept = %v, want %v", when, got, want)
		}
	}
	kept("before any cleanup ran", true)
	_, err := lifecycleAScope(t, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, c.cleanupStoppedTargetWith(ctx, id, &recordingTargets{}, func(*core.SessionRecord) error { return nil }, false)
	})
	if err == nil || err.Error() != c.State.Sessions.Index(id).KeptCheckoutRefusal().Error() {
		t.Fatalf("cleanup without a recovery copy: %v", err)
	}
	if kind := c.State.Sessions.Index(id).FailureKind(); kind != core.SessionFailureDeferredCleanupKeptCheckout {
		t.Fatalf("recorded failure kind %q", kind)
	}
	if !c.DeferredCleanupFailureUnchanged(id) {
		t.Error("a kept checkout is retried at startup")
	}
	c.State.Sessions.IndexMut(id).SetLastFailure(core.SessionFailureDeferredCleanup, "deferred target cleanup failed: database is locked")
	kept("after a retry recorded another failure", true)
	if c.DeferredCleanupFailureUnchanged(id) {
		t.Error("another cleanup failure is not retried at startup")
	}
	c.State.Sessions.IndexMut(id).SetLastFailure(core.SessionFailureDeferredCleanup, "deferred target cleanup failed: "+checkoutKeptFailure+"no verified recovery copy exists")
	if !c.DeferredCleanupFailureUnchanged(id) {
		t.Error("a kept checkout an older daemon recorded is retried at startup")
	}
	c.State.EnvironmentOwners.Insert(id, "fedcba9876543210fedcba9876543210")
	kept("for a borrower", false)
	c.State.EnvironmentOwners.Insert(id, id)
	environment, err := store.SessionEnvironment(id)
	requireNoError(t, err)
	if environment == nil {
		t.Fatal("the fixture has no environment")
	}
	checkpointMetadata := WriteNetworkCheckpointArchive(t.TempDir(), id, 7)
	c.State.Sessions.IndexMut(id).Checkpoint = &checkpointMetadata
	kept("with a verified recovery copy", false)
	c.State.Sessions.IndexMut(id).Checkpoint = nil
	_, _, err = store.BeginEnvironmentRetirement(environment.ID)
	requireNoError(t, err)
	requireNoError(t, store.FinishEnvironmentRetirement(environment.ID))
	kept("in a reclaimed environment", false)
}

// Hard-won: b9c3a052: failed worker restart left close without the target needed for destroy
func TestACloseWhoseRestartLeftNoWorkerRecordsErrorAndKeepsTheTarget(t *testing.T) {
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.State = core.SessionStateRunning
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: "/tmp/mjolnir-close-test"}
	previous := core.DeepClone(session)
	failure := withWorkerRestartLeftNoWorker(errors.New("connect to Mjolnir worker"))

	applyCloseCheckpointFailure(&session, &previous, failure, "2026-08-14T12:00:00Z", nil, closeRollbackWorkerUntouched)

	if session.State != core.SessionStateError {
		t.Fatalf("state = %v, want Error", session.State)
	}
	if session.LastError == nil {
		t.Fatalf("%v", session.LastError)
	}
	if session.LastCheckpointError == nil {
		t.Fatal("last_checkpoint_error is none")
	}
	if session.Target == nil {
		t.Fatal("a forced destroy still needs the target")
	}
	if session.UpdatedAt != "2026-08-14T12:00:00Z" {
		t.Fatalf("updated_at = %q", session.UpdatedAt)
	}
}

func TestACloseWhoseCheckpointFailedWithALiveWorkerReturnsToItsPreviousState(t *testing.T) {
	session := store.CheckpointTestSession("0123456789abcdef0123456789abcdef")
	session.State = core.SessionStateRunning
	session.LastError = nil
	previous := core.DeepClone(session)
	session.State = core.SessionStateClosing
	failure := errors.New("the session was busy")

	applyCloseCheckpointFailure(&session, &previous, failure, "2026-08-14T12:00:00Z", nil, closeRollbackWorkerUntouched)

	if session.State != core.SessionStateRunning {
		t.Fatalf("state = %v, want Running", session.State)
	}
	if session.LastError != nil {
		t.Fatalf("last_error = %q, want none", *session.LastError)
	}
	if session.LastCheckpointError == nil || *session.LastCheckpointError != "the session was busy" {
		t.Fatalf("last_checkpoint_error = %v", session.LastCheckpointError)
	}
}

func TestDeferredCleanupKeepsCheckoutWhenPublishedMirrorFileIsMissing(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	controller := StoppedPodmanCleanupController(sessionID)
	PersistControllerFixture(&controller)
	manifest := map[string]any{
		"files": []any{map[string]any{
			"path": "history", "sync_type": "whole_file", "inode": nil,
			"storage": "missing", "len": 1, "sha256": nil, "chunk_hashes": []any{},
			"tail_sha256": nil, "page_size": nil, "page_hashes": []any{}, "patches": []any{},
		}},
		"repositories_covered": []any{}, "primary_repository": nil, "worker_fields_ordinal": 0,
		"trigger": "test", "git": map[string]any{"type": "borrowed"}, "git_ordinal": nil, "git_notices": []any{},
	}
	encoded, err := json.Marshal(manifest)
	requireNoError(t, err)
	_, err = store.PublishTestGeneration(sessionID, 1, 0, "one", string(encoded), false)
	requireNoError(t, err)
	executor := &recordingTargets{}
	_, failure := lifecycleAScope(t, sessionID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.cleanupStoppedTargetWith(ctx, sessionID, executor, func(*core.SessionRecord) error { return nil }, false)
	})
	if failure == nil {
		t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
	}
	if !strings.Contains(alternateErrorText(failure), "no verified recovery copy") {
		t.Fatalf("%s", alternateErrorText(failure))
	}
	if controller.State.Sessions.Index(sessionID).Target == nil {
		t.Fatal("the target was dropped")
	}
	if controller.State.Sessions.Index(sessionID).LastError == nil {
		t.Fatal("last_error is none")
	}
	if commands := executor.recorded(); len(commands) != 0 {
		t.Fatalf("commands ran: %+v", commands)
	}
}

func TestDeferredCleanupKeepsCheckoutForVerifiedPartialMirror(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	controller := StoppedPodmanCleanupController(sessionID)
	bundle := controller.Config.Bundles["project"]
	second := bundle.Repositories[0]
	second.ID = "second"
	second.Destination = "second"
	bundle.Repositories = append(bundle.Repositories, second)
	controller.Config.Bundles["project"] = bundle
	PersistControllerFixture(&controller)
	files, err := core.SerdeJSON(MirrorGitParts(sessionID, []string{"project"}))
	requireNoError(t, err)
	manifest := map[string]any{
		"files": json.RawMessage(files), "repositories_covered": []any{"project"}, "primary_repository": "project",
		"worker_fields_ordinal": 0, "trigger": "test", "git": map[string]any{"type": "borrowed"},
		"git_ordinal": nil, "git_notices": []any{},
	}
	encoded, err := json.Marshal(manifest)
	requireNoError(t, err)
	_, err = store.PublishTestGeneration(sessionID, 1, 0, "partial", string(encoded), false)
	requireNoError(t, err)
	executor := &recordingTargets{}
	_, failure := lifecycleAScope(t, sessionID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.cleanupStoppedTargetWith(ctx, sessionID, executor, func(*core.SessionRecord) error { return nil }, false)
	})
	if failure == nil {
		t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
	}
	record := controller.State.Sessions.Index(sessionID)
	if failure.Error() != record.KeptCheckoutRefusal().Error() || record.LastError == nil || !strings.Contains(*record.LastError, "missing repositories: second") {
		t.Fatalf("cleanup returned %v, recorded %v", failure, record.LastError)
	}
	if controller.State.Sessions.Index(sessionID).Target == nil {
		t.Fatal("the target was dropped")
	}
	if commands := executor.recorded(); len(commands) != 0 {
		t.Fatalf("commands ran: %+v", commands)
	}
}

// lifecycleAPersisted is one `(record.target.is_some(), record.last_error.clone())`
// a cleanup persisted.
type lifecycleAPersisted struct {
	hasTarget bool
	lastError *string
}

func lifecycleAPersistedOf(record *core.SessionRecord) lifecycleAPersisted {
	persisted := lifecycleAPersisted{hasTarget: record.Target != nil}
	if record.LastError != nil {
		lastError := *record.LastError
		persisted.lastError = &lastError
	}
	return persisted
}

// lifecycleADeferredCleanupStatuses is `DeferredCleanupExecutor { statuses:
// Mutex::new(vec![..]) }`.
func lifecycleADeferredCleanupStatuses(statuses ...int32) *DeferredCleanupExecutor {
	executor := &DeferredCleanupExecutor{}
	executor.Statuses.With(func(queued *[]int32) { *queued = slices.Clone(statuses) })
	return executor
}

func TestDeferredCleanupFailureIsVisibleAndSuccessfulRetryClearsIt(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	_, err := store.LoadState()
	requireNoError(t, err)

	sessionID := "0123456789abcdef0123456789abcdef"
	controller := StoppedPodmanCleanupController(sessionID)
	archiveDir := t.TempDir()
	checkpointMetadata := WriteNetworkCheckpointArchive(archiveDir, sessionID, 7)
	controller.State.Sessions.IndexMut(sessionID).Checkpoint = &checkpointMetadata
	var persisted []lifecycleAPersisted
	PersistControllerFixture(&controller)
	_, failure := lifecycleAScope(t, sessionID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.cleanupStoppedTargetWith(
			ctx,
			sessionID,
			// The cleanup command fails, then the exact-absence probe
			// confirms that the owned target is still present.
			lifecycleADeferredCleanupStatuses(1, 1),
			func(record *core.SessionRecord) error {
				persisted = append(persisted, lifecycleAPersistedOf(record))
				return nil
			},
			false,
		)
	})
	if failure == nil {
		t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
	}
	if !strings.Contains(alternateErrorText(failure), "cleanup failed") {
		t.Fatalf("%s", alternateErrorText(failure))
	}
	if len(persisted) != 1 {
		t.Fatalf("persisted = %+v", persisted)
	}
	if !persisted[0].hasTarget {
		t.Fatal("the persisted record has no target")
	}
	if persisted[0].lastError == nil || !strings.Contains(*persisted[0].lastError, "deferred target cleanup failed") {
		t.Fatalf("persisted last_error = %v", persisted[0].lastError)
	}
	if controller.State.Sessions.Index(sessionID).Target == nil {
		t.Fatal("the target was dropped")
	}
	if controller.State.Sessions.Index(sessionID).LastError == nil {
		t.Fatal("last_error is none")
	}

	var retryPersisted []lifecycleAPersisted
	PersistControllerFixture(&controller)
	_, err = lifecycleAScope(t, sessionID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.cleanupStoppedTargetWith(
			ctx,
			sessionID,
			lifecycleADeferredCleanupStatuses(),
			func(record *core.SessionRecord) error {
				retryPersisted = append(retryPersisted, lifecycleAPersistedOf(record))
				return nil
			},
			false,
		)
	})
	requireNoError(t, err)
	if !reflect.DeepEqual(retryPersisted, []lifecycleAPersisted{{hasTarget: false, lastError: nil}}) {
		t.Fatalf("retry persisted = %+v", retryPersisted)
	}
	if controller.State.Sessions.Index(sessionID).Target != nil {
		t.Fatal("the target survived the retry")
	}
	if controller.State.Sessions.Index(sessionID).LastError != nil {
		t.Fatal("last_error survived the retry")
	}
}

func TestDeferredCleanupPersistenceFailureRestoresTheStoppedRecord(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)

	sessionID := "0123456789abcdef0123456789abcdef"
	controller := StoppedPodmanCleanupController(sessionID)
	archiveDir := t.TempDir()
	checkpointMetadata := WriteNetworkCheckpointArchive(archiveDir, sessionID, 7)
	controller.State.Sessions.IndexMut(sessionID).Checkpoint = &checkpointMetadata
	previous := core.DeepClone(*controller.State.Sessions.Index(sessionID))
	PersistControllerFixture(&controller)
	_, failure := lifecycleAScope(t, sessionID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.cleanupStoppedTargetWith(
			ctx,
			sessionID,
			lifecycleADeferredCleanupStatuses(1, 1),
			func(*core.SessionRecord) error { return errors.New("database unavailable") },
			false,
		)
	})
	if failure == nil {
		t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
	}
	detail := alternateErrorText(failure)
	if !strings.Contains(detail, "cleanup failed") {
		t.Fatalf("%s", detail)
	}
	if !strings.Contains(detail, "database unavailable") {
		t.Fatalf("%s", detail)
	}
	if !reflect.DeepEqual(*controller.State.Sessions.Index(sessionID), previous) {
		t.Fatalf("the record changed:\n got %+v\nwant %+v", *controller.State.Sessions.Index(sessionID), previous)
	}
}

func TestTargetCleanupPersistsDestroyingAndRechecksTheInstalledArchive(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	_, err := store.LoadState()
	requireNoError(t, err)

	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteCheckpointGateArchive(directory, sessionID, 7)
	session := store.CheckpointTestSession(sessionID)
	session.TargetTemplateID = "local"
	session.State = core.SessionStateClosing
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, sessionID)}
	archive := core.DeepClone(checkpointMetadata)
	session.Checkpoint = &archive
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	controller := lifecycleAController(config, session)
	executor := newTargetCleanupRecordingExecutor()
	var persisted []core.SessionState

	PersistControllerFixture(&controller)
	_, err = lifecycleAScope(t, sessionID, func(ctx context.Context) (bool, error) {
		return controller.DestroyAfterVerifiedCheckpointWith(ctx, sessionID, &checkpointMetadata, executor, func(record *core.SessionRecord) error {
			persisted = append(persisted, record.State)
			return nil
		})
	})
	requireNoError(t, err)

	if !slices.Equal(persisted, []core.SessionState{core.SessionStateDestroying, core.SessionStateStopped}) {
		t.Fatalf("persisted = %v", persisted)
	}
	commands := executor.recorded()
	if len(commands) != 2 {
		t.Fatalf("commands = %+v", commands)
	}
	if commands[0].Purpose != "kill retired Mjolnir worker daemon" {
		t.Fatalf("purpose = %q", commands[0].Purpose)
	}
	if !lifecycleAAnyArgContains(&commands[1], "rm -rf") {
		t.Fatalf("args = %q", commands[1].Args)
	}
	stopped := controller.State.Sessions.Index(sessionID)
	if stopped.State != core.SessionStateStopped {
		t.Fatalf("state = %v", stopped.State)
	}
	if stopped.Target != nil {
		t.Fatalf("target = %+v", stopped.Target)
	}
}

func TestPodmanClosePersistsStoppedBeforeDeferredStorageCleanup(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	_, err := store.LoadState()
	requireNoError(t, err)

	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteNetworkCheckpointArchive(directory, sessionID, 7)
	containerID, err := core.ResourceName(sessionID)
	requireNoError(t, err)
	volume := containerID + "-workspace"
	session := store.CheckpointTestSession(sessionID)
	session.TargetTemplateID = "podman"
	session.State = core.SessionStateClosing
	session.Target = core.TargetLocatorLocalPodman{
		BorrowedFrom:     nil,
		ContainerID:      containerID,
		WorkspaceStorage: core.PodmanWorkspaceLocatorVolume{Name: volume},
	}
	archive := core.DeepClone(checkpointMetadata)
	session.Checkpoint = &archive
	config := core.DefaultConfig()
	config.Bundles[session.BundleID] = store.LocalBundle("/project")
	config.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: core.ContainerTemplate{
			Gpus:             nil,
			ShmSize:          nil,
			MemoryHardLimit:  nil,
			BuildCache:       nil,
			Image:            "test:latest",
			PullPolicy:       core.ImagePullPolicyAuto,
			Platform:         nil,
			CPUs:             nil,
			Memory:           nil,
			Environment:      core.NewEnvironment(),
			WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
		},
	}
	controller := lifecycleAController(config, session)
	executor := newPodmanCloseRecordingExecutor()
	type persistedState struct {
		state     core.SessionState
		hasTarget bool
	}
	var persisted []persistedState

	PersistControllerFixture(&controller)
	deferred, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (bool, error) {
		return controller.DestroyAfterVerifiedCheckpointWith(ctx, sessionID, &checkpointMetadata, executor, func(record *core.SessionRecord) error {
			persisted = append(persisted, persistedState{record.State, record.Target != nil})
			return nil
		})
	})
	requireNoError(t, err)

	if !deferred {
		t.Fatal("the storage cleanup was not deferred")
	}
	if !slices.Equal(persisted, []persistedState{{core.SessionStateDestroying, true}, {core.SessionStateStopped, true}}) {
		t.Fatalf("persisted = %+v", persisted)
	}
	commands := executor.recorded()
	if len(commands) != 1 {
		t.Fatalf("commands = %+v", commands)
	}
	if !strings.Contains(lifecycleAArg(t, &commands[0], 1), "podman stop --time 0") {
		t.Fatalf("args = %q", commands[0].Args)
	}
	if strings.Contains(commands[0].Args[1], "podman rm") {
		t.Fatalf("args = %q", commands[0].Args)
	}

	PersistControllerFixture(&controller)
	_, err = lifecycleAScope(t, sessionID, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.cleanupStoppedTargetWith(ctx, sessionID, executor, func(record *core.SessionRecord) error {
			if record.State != core.SessionStateStopped {
				t.Errorf("state = %v, want Stopped", record.State)
			}
			if record.Target != nil {
				t.Errorf("target = %+v, want none", record.Target)
			}
			return nil
		}, false)
	})
	requireNoError(t, err)

	commands = executor.recorded()
	if len(commands) < 4 {
		t.Fatalf("commands = %+v", commands)
	}
	if !lifecycleAStageIs(&commands[1], core.ProvisionStageStoppingTarget) {
		t.Fatalf("commands[1].Stage = %+v", commands[1].Stage)
	}
	if !lifecycleAStageIs(&commands[2], core.ProvisionStageRemovingContainer) {
		t.Fatalf("commands[2].Stage = %+v", commands[2].Stage)
	}
	if !lifecycleAStageIs(&commands[3], core.ProvisionStageRemovingStorage) {
		t.Fatalf("commands[3].Stage = %+v", commands[3].Stage)
	}
	if !lifecycleAStageIs(&commands[len(commands)-1], core.ProvisionStageCleaningCache) {
		t.Fatalf("last stage = %+v", commands[len(commands)-1].Stage)
	}
	if !slices.Contains(commands[3].Args, volume) {
		t.Fatalf("args = %q", commands[3].Args)
	}
	if controller.State.Sessions.Index(sessionID).Target != nil {
		t.Fatal("the target survived the cleanup")
	}
}

func TestVerifiedCloseRetiresManagedCheckoutButKeepsArchiveAndBranch(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	_, err := store.LoadState()
	requireNoError(t, err)

	archiveDirectory := t.TempDir()
	repository := CommittedRepository(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteCheckpointGateArchive(archiveDirectory, sessionID, 7)
	session := ManagedWorktreeSession(repository, sessionID)
	worktree := core.DeepClone(*session.ManagedWorktree)
	requireNoError(t, os.WriteFile(filepath.Join(worktree.WorktreeRoot, "dirty.txt"), []byte("worktree state\n"), 0o666))
	session.State = core.SessionStateClosing
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(archiveDirectory, sessionID)}
	archive := core.DeepClone(checkpointMetadata)
	session.Checkpoint = &archive
	config := core.DefaultConfig()
	config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
	controller := lifecycleAController(config, session)

	PersistControllerFixture(&controller)
	_, err = lifecycleAScope(t, sessionID, func(ctx context.Context) (bool, error) {
		return controller.DestroyAfterVerifiedCheckpointWith(ctx, sessionID, &checkpointMetadata, core.ProcessExecutor{}, func(*core.SessionRecord) error { return nil })
	})
	requireNoError(t, err)

	if lifecycleAExists(worktree.WorktreeRoot) {
		t.Fatalf("%s still exists", worktree.WorktreeRoot)
	}
	if !lifecycleAIsFile(checkpointMetadata.ArchivePath) {
		t.Fatalf("%s is not a file", checkpointMetadata.ArchivePath)
	}
	head := store.TestGit(repository, []string{"show-ref", "--hash", "refs/heads/" + worktree.Branch})
	if len(head) != 40 {
		t.Fatalf("the branch's hash is %q", head)
	}
	if controller.State.Sessions.Index(sessionID).State != core.SessionStateStopped {
		t.Fatalf("state = %v", controller.State.Sessions.Index(sessionID).State)
	}
	// Hard-won: reclaimed ownership skipped a later explicit branch deletion.
	PersistControllerFixture(&controller)
	_, err = lifecycleAScope(t, sessionID, func(ctx context.Context) (DestroyOutcome, error) {
		return controller.forceDestroySessionWith(ctx, sessionID, core.ProcessExecutor{}, BranchDispositionDelete, func(string) error { return nil })
	})
	requireNoError(t, err)
	if branchExists(repository, worktree.Branch) {
		t.Fatalf("the branch %s survived its deletion", worktree.Branch)
	}
}

func TestForceStopReusesVerifiedArchiveAndLeavesSessionResumable(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	_, err := store.LoadState()
	requireNoError(t, err)

	archiveDirectory := t.TempDir()
	repository := CommittedRepository(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteNetworkCheckpointArchive(archiveDirectory, sessionID, 7)
	session := ManagedWorktreeSession(repository, sessionID)
	worktree := core.DeepClone(*session.ManagedWorktree)
	session.State = core.SessionStateRunning
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(archiveDirectory, sessionID)}
	archive := core.DeepClone(checkpointMetadata)
	session.Checkpoint = &archive
	config := core.DefaultConfig()
	config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
	controller := lifecycleAController(config, session)

	PersistControllerFixture(&controller)
	_, err = lifecycleAScope(t, sessionID, func(ctx context.Context) (SuspendWithoutCheckpointOutcome, error) {
		return controller.suspendWithoutCheckpointWith(ctx, sessionID, true, core.ProcessExecutor{}, func(*core.SessionRecord, store.RecoveryRetirement) error { return nil })
	})
	requireNoError(t, err)

	stopped := controller.State.Sessions.Index(sessionID)
	if stopped.State != core.SessionStateStopped {
		t.Fatalf("state = %v", stopped.State)
	}
	if stopped.Target != nil {
		t.Fatalf("target = %+v", stopped.Target)
	}
	if stopped.Checkpoint == nil || !reflect.DeepEqual(*stopped.Checkpoint, checkpointMetadata) {
		t.Fatalf("checkpoint = %+v, want %+v", stopped.Checkpoint, checkpointMetadata)
	}
	if !lifecycleAIsFile(checkpointMetadata.ArchivePath) {
		t.Fatalf("%s is not a file", checkpointMetadata.ArchivePath)
	}
	if lifecycleAExists(worktree.WorktreeRoot) {
		t.Fatalf("%s still exists", worktree.WorktreeRoot)
	}
	if store.TestGit(repository, []string{"show-ref", "--hash", "refs/heads/" + worktree.Branch}) == "" {
		t.Fatalf("the branch %s is gone", worktree.Branch)
	}
}

// A close of a session wedged in provisioning has no relay to latch and no
// harness state to archive, so it tears the target down and settles instead
// of waiting forever (#1059).
//
// Hard-won: 7aea6c5c: wedged provisioning close left its target and lifecycle unsettled
func TestClosingAWedgedProvisioningSessionTearsDownItsTargetAndSettles(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	_, err := store.LoadState()
	requireNoError(t, err)

	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateProvisioning
	session.Checkpoint = nil
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	controller := lifecycleAController(lifecycleALocalBareConfig("local"), session)

	PersistControllerFixture(&controller)
	outcome, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (SuspendWithoutCheckpointOutcome, error) {
		return controller.suspendWithoutCheckpointWith(ctx, sessionID, true, core.ProcessExecutor{}, func(*core.SessionRecord, store.RecoveryRetirement) error { return nil })
	})
	requireNoError(t, err)

	if outcome.Deferred {
		t.Fatal("a bare target needs no storage cleanup pass")
	}
	closed := controller.State.Sessions.Index(sessionID)
	if closed.State != core.SessionStateStopped {
		t.Fatalf("state = %v", closed.State)
	}
	if closed.Target != nil {
		t.Fatalf("target = %+v", closed.Target)
	}
	if lifecycleAExists(workerRoot) {
		t.Fatal("the interrupted provision's worker root is removed")
	}
}

// The same close refuses a session that still has a workspace worth
// archiving, so it can never become a quiet force-destroy.
func TestClosingWithoutACheckpointRefusesASessionThatHasOneToTake(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)

	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, sessionID)}
	controller := lifecycleAController(lifecycleALocalBareConfig("local"), session)

	PersistControllerFixture(&controller)
	outcome, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (SuspendWithoutCheckpointOutcome, error) {
		return controller.suspendWithoutCheckpointWith(ctx, sessionID, true, failingExecutor{}, func(*core.SessionRecord, store.RecoveryRetirement) error { return nil })
	})
	requireNoError(t, err)

	if outcome.Deferred {
		t.Fatal("the cleanup was deferred")
	}
	if len(outcome.Warnings) == 0 {
		t.Fatal("best-effort cleanup failure must surface a warning")
	}
	stopped := controller.State.Sessions.Index(sessionID)
	if stopped.State != core.SessionStateStopped {
		t.Fatalf("state = %v", stopped.State)
	}
	if stopped.Checkpoint != nil {
		t.Fatalf("checkpoint = %+v", stopped.Checkpoint)
	}
	if stopped.Target == nil {
		t.Fatal("target locator must be preserved when best-effort cleanup fails")
	}
}

// I1-2: closing a failed sub-agent that still names its target takes no
// checkpoint (its worker is stopped and a child keeps no archive); it tears
// the target down and settles.
//
// Hard-won: ba6c3427: failed startup child stayed live and could not close without a checkpoint
func TestClosingAFailedSubagentTearsDownItsTargetWithoutACheckpoint(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	profile := targets.LocalNestedProfileRoot(sessionID)
	requireNoError(t, os.MkdirAll(profile, 0o777))
	controller := failedSubagentController(workerRoot, sessionID)

	reports := seedChildReports(t, &controller, sessionID, directory)
	PersistControllerFixture(&controller)
	_, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (SuspendWithoutCheckpointOutcome, error) {
		return controller.suspendWithoutCheckpointWith(ctx, sessionID, true, core.ProcessExecutor{}, func(*core.SessionRecord, store.RecoveryRetirement) error { return nil })
	})
	requireNoError(t, err)

	closed := controller.State.Sessions.Index(sessionID)
	if closed.State != core.SessionStateStopped {
		t.Fatalf("state = %v", closed.State)
	}
	if closed.Target != nil {
		t.Fatalf("target = %+v", closed.Target)
	}
	if lifecycleAExists(workerRoot) {
		t.Fatalf("%s still exists", workerRoot)
	}
	if lifecycleAExists(profile) {
		t.Fatalf("%s still exists", profile)
	}
	// #1333: close keeps reports parents were told to cite.
	if !lifecycleAIsDir(filepath.Join(reports, sessionID)) {
		t.Fatal("close keeps the child's report directory")
	}
	if !lifecycleAIsDir(filepath.Join(reports, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")) {
		t.Fatal("close removed an unrelated report directory")
	}
}

// Hard-won: #3182: deferred cleanup forgot the confirmed discard after Suspend.
func TestConfirmedDiscardSurvivesDeferredCleanupRetry(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	id := "0123456789abcdef0123456789abcdef"
	c := StoppedPodmanCleanupController(id)
	c.State.Sessions.IndexMut(id).State = core.SessionStateRunning
	PersistControllerFixture(&c)
	consent := lifecycleCWithoutCheckpointConsent(true)
	session := c.State.Sessions.IndexMut(id)
	session.State = core.SessionStateClosing
	requireNoError(t, store.SaveSuspensionIntent(session, nil, &consent))
	outcome, err := lifecycleAScope(t, id, func(ctx context.Context) (SuspendWithoutCheckpointOutcome, error) {
		return c.SuspendWithoutCheckpoint(ctx, id, consent.ConfirmNoCheckpoint, newPodmanCloseRecordingExecutor(), nil)
	})
	requireNoError(t, err)
	if !outcome.Deferred {
		t.Fatal("Podman cleanup was not deferred")
	}
	cleanup := func(executor core.CommandExecutor) error {
		t.Helper()
		state, err := store.LoadState()
		requireNoError(t, err)
		c.State = state
		kept, err := c.StoppedCheckoutKept(t.Context(), c.State.Sessions.Index(id))
		requireNoError(t, err)
		if kept {
			t.Error("confirmed discard classified as a kept checkout")
		}
		_, err = lifecycleAScope(t, id, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, c.CleanupStoppedTarget(ctx, id, executor, nil)
		})
		return err
	}
	if err := cleanup(lifecycleADeferredCleanupStatuses(1, 1)); err == nil || !strings.Contains(err.Error(), "cleanup failed") {
		t.Fatalf("expected target cleanup failure, got %v", err)
	}
	executor := newPodmanCloseRecordingExecutor()
	requireNoError(t, cleanup(executor))
	if commands := executor.recorded(); len(commands) < 3 || !lifecycleAStageIs(&commands[2], core.ProvisionStageRemovingStorage) {
		t.Fatalf("workspace was not deleted: %v", commands)
	}
	stopped, err := store.ReadDurableSessionRecord(id)
	requireNoError(t, err)
	saved, err := store.LoadClosingConsent(id)
	requireNoError(t, err)
	if stopped.Target != nil || saved != nil {
		t.Fatal("target or discard consent survived cleanup")
	}
}
