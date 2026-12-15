// Port of the tests of mj-controller/src/controller/lifecycle/tests.rs, lines
// 991-2202 (part A, second half). The items they share are in
// controller_lifecycle_tests_support_test.go.

package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestBorrowedRootRemovalFailurePreservesCloseAndStartupCleanupForRetry(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	root := t.TempDir()
	id := "0123456789abcdef0123456789abcdef"
	worker := filepath.Join(root, id)
	profile := targets.LocalNestedProfileRoot(id)
	controller := failedSubagentController(worker, id)
	reports := seedChildReports(t, &controller, id, root)
	PersistControllerFixture(&controller)

	finish := func(ctx context.Context, state core.SessionState, executor core.CommandExecutor) error {
		if state == core.SessionStateStartupCleanup {
			return controller.CleanupFailedStartupControlled(ctx, id, executor)
		}
		previous := core.DeepClone(*controller.State.Sessions.Index(id))
		_, err := controller.stopTargetAndSettle(ctx, id, &previous, executor, cloneRetirementPrerequisiteNone, store.SaveLifecycleSession)
		return err
	}

	for _, state := range []core.SessionState{core.SessionStateDestroying, core.SessionStateStartupCleanup} {
		requireNoError(t, os.MkdirAll(worker, 0o777))
		requireNoError(t, os.MkdirAll(profile, 0o777))
		record := controller.State.Sessions.IndexMut(id)
		record.State = state
		// Historical borrowers can still have their lease after clearing placement.
		record.Target = nil
		requireNoError(t, store.SaveLifecycleSession(record))
		store.WorkerTestScope(t.Context(), id, func(ctx context.Context) struct{} {
			failure := finish(ctx, state, refusePrivateRootRemoval{})
			if failure == nil {
				t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
			}
			if !strings.Contains(alternateErrorText(failure), "injected private root removal failure") {
				t.Fatalf("%s", alternateErrorText(failure))
			}
			durable, err := store.ReadDurableSessionRecord(id)
			requireNoError(t, err)
			if durable == nil {
				t.Fatal("the session has no durable record")
			}
			if durable.State != state {
				t.Fatalf("durable state = %v, want %v", durable.State, state)
			}
			if !lifecycleAIsDir(worker) || !lifecycleAIsDir(profile) {
				t.Fatalf("the worker root or the profile is gone: %v %v", lifecycleAIsDir(worker), lifecycleAIsDir(profile))
			}
			requireNoError(t, finish(ctx, state, core.ProcessExecutor{}))
			if lifecycleAExists(worker) || lifecycleAExists(profile) {
				t.Fatalf("the worker root or the profile survived: %v %v", lifecycleAExists(worker), lifecycleAExists(profile))
			}
			if !lifecycleAIsDir(filepath.Join(reports, id)) {
				t.Fatal("the child's report directory is gone")
			}
			return struct{}{}
		})
	}
}

// A reviewer child whose Create was cancelled before the install step has a
// target and no worker root. Its close must finish in one pass instead of
// reconnecting and restarting a worker that never existed; when the probe
// cannot tell, the old recovery path (and its retry) stays.
//
// Hard-won: a8c169cd3: closing a child with no worker root retried a worker restart forever
func TestClosingAChildWithNoWorkerRootSkipsWorkerRecovery(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	workerRoot := filepath.Join(directory, sessionID)
	controller := failedSubagentController(workerRoot, sessionID)
	controller.State.Sessions.IndexMut(sessionID).State = core.SessionStateClosing
	seedChildReports(t, &controller, sessionID, directory)
	if lifecycleAExists(workerRoot) {
		t.Fatalf("%s exists", workerRoot)
	}

	unreachable := &rootProbeExecutor{probeFails: true, worker: "dead"}
	PersistControllerFixture(&controller)
	admission := store.SessionAdmission(sessionID)
	if _, err := controller.SuspendSubagentControlled(t.Context(), &admission, sessionID, unreachable, nil, nil); err == nil {
		t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
	}
	unreachablePurposes := unreachable.recorded()
	if len(unreachablePurposes) == 0 {
		t.Fatal("index out of bounds: the len is 0 but the index is 0")
	}
	if unreachablePurposes[0] != "probe Mjolnir worker daemon liveness" {
		t.Fatalf("a missing worker binary is a dead relay, so the close judges the worker next: %q", unreachablePurposes)
	}
	if slices.ContainsFunc(unreachablePurposes, func(purpose string) bool { return strings.HasPrefix(purpose, "stop a borrowed-target") }) {
		t.Fatalf("an unanswered probe must not be read as an absent root: %q", unreachablePurposes)
	}
	if controller.State.Sessions.Index(sessionID).State == core.SessionStateStopped {
		t.Fatal("the session is Stopped")
	}
	if controller.State.Sessions.Index(sessionID).Target == nil {
		t.Fatal("the target was dropped")
	}

	answered := &rootProbeExecutor{probeFails: false, worker: "dead"}
	PersistControllerFixture(&controller)
	admission = store.SessionAdmission(sessionID)
	if _, err := controller.SuspendSubagentControlled(t.Context(), &admission, sessionID, answered, nil, nil); err != nil {
		t.Fatal(err)
	}
	expected := []string{
		"probe Mjolnir worker daemon liveness",
		"probe Mjolnir worker root",
		"probe Mjolnir worker daemon liveness",
		"stop Mjolnir worker daemon",
		"remove a stopped borrowed-target sub-agent's private worker state",
	}
	if !slices.Equal(answered.recorded(), expected) {
		t.Fatalf("purposes = %q", answered.recorded())
	}
	closed := controller.State.Sessions.Index(sessionID)
	if closed.State != core.SessionStateStopped {
		t.Fatalf("state = %v", closed.State)
	}
	if closed.Target != nil {
		t.Fatalf("target = %+v", closed.Target)
	}
}

// A Create cancelled after install but before the worker reached its durable
// relay leaves a root with the binary and an exit record but no relay state.
// A checkpoint-only worker refuses it, so its close settles like an absent root.
//
// Hard-won: #1438: a partial worker root without relay state kept its close retrying a recovery the worker refuses
// Hard-won: #1438: a child's close left the restart intent of its failed checkpoint-only restart behind
func TestClosingAChildWhoseRootHasNoRelayStateSkipsWorkerRecovery(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	closed := closeChildWithPartialRoot(t, false, "dead")
	if closed == nil {
		return
	}
	if !closed.ok {
		t.Fatal("the close failed")
	}
	expected := []string{
		"probe Mjolnir worker daemon liveness",
		"probe Mjolnir worker root",
		"probe Mjolnir worker daemon liveness",
		"stop Mjolnir worker daemon",
		"remove a stopped borrowed-target sub-agent's private worker state",
	}
	if !slices.Equal(closed.purposes, expected) {
		t.Fatalf("purposes = %q", closed.purposes)
	}
	if closed.state != core.SessionStateStopped {
		t.Fatalf("state = %v", closed.state)
	}
	if closed.intentLeft {
		t.Fatal("teardown proved the worker gone")
	}
}

// A root with relay state keeps the recovery path and is not cleaned up.
func TestClosingAChildWhoseRootHasRelayStateKeepsWorkerRecovery(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	closed := closeChildWithPartialRoot(t, true, "dead")
	if closed == nil {
		return
	}
	if len(closed.purposes) < 2 {
		t.Fatalf("range end index 2 out of range for slice of length %d: %q", len(closed.purposes), closed.purposes)
	}
	if !slices.Equal(closed.purposes[:2], []string{"probe Mjolnir worker daemon liveness", "probe Mjolnir worker root"}) {
		t.Fatalf("purposes = %q", closed.purposes)
	}
	if slices.ContainsFunc(closed.purposes, func(purpose string) bool { return strings.HasPrefix(purpose, "stop a borrowed-target") }) {
		t.Fatalf("%q", closed.purposes)
	}
	if !closed.relayStateKept {
		t.Fatal("the relay state was removed")
	}
}

// A worker that is still starting has written no relay state yet. Its empty
// root is not "nothing to recover": the close keeps the recovery path so the
// conversation the worker is about to start is synchronized, not deleted.
//
// Hard-won: #1438: an empty root of a worker that was still starting read as nothing to recover
func TestClosingAChildWhoseWorkerIsStillStartingKeepsWorkerRecovery(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	closed := closeChildWithPartialRoot(t, false, "starting")
	if closed == nil {
		return
	}
	// The worker is not confirmed dead, so the close stops at the liveness
	// probe: it neither reads the root nor cleans it up.
	if !slices.Equal(closed.purposes, []string{"probe Mjolnir worker daemon liveness"}) {
		t.Fatalf("purposes = %q", closed.purposes)
	}
	if slices.ContainsFunc(closed.purposes, func(purpose string) bool { return strings.HasPrefix(purpose, "stop a borrowed-target") }) {
		t.Fatalf("%q", closed.purposes)
	}
}

// A child closed by an older daemon can retain a checkpoint; reports
// survive there too, not only on the no-checkpoint path.
//
// Hard-won: #1333: close deleted the child's report_dir that parents were told to cite.
func TestCheckpointedCloseKeepsAChildReportDirectory(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	controller := failedSubagentController(workerRoot, sessionID)
	reports := seedChildReports(t, &controller, sessionID, directory)
	checkpointMetadata := WriteCheckpointGateArchive(directory, sessionID, 7)
	session := controller.State.Sessions.IndexMut(sessionID)
	session.State = core.SessionStateClosing
	archive := core.DeepClone(checkpointMetadata)
	session.Checkpoint = &archive

	PersistControllerFixture(&controller)
	_, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (bool, error) {
		return controller.DestroyAfterVerifiedCheckpointWith(ctx, sessionID, &checkpointMetadata, core.ProcessExecutor{}, func(*core.SessionRecord) error { return nil })
	})
	requireNoError(t, err)

	closed := controller.State.Sessions.Index(sessionID)
	if closed.State != core.SessionStateStopped {
		t.Fatalf("state = %v", closed.State)
	}
	if closed.Target != nil {
		t.Fatalf("target = %+v", closed.Target)
	}
	if !lifecycleAIsDir(filepath.Join(reports, sessionID)) {
		t.Fatal("checkpointed close keeps the child's report directory")
	}
	if !lifecycleAIsDir(filepath.Join(reports, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")) {
		t.Fatal("close removed an unrelated report directory")
	}
}

// An in-flight state with nobody to finish it becomes a failure the user can
// read, and a state that still has an owner is left alone (#1070).
//
// Hard-won: 7aea6c5c: interrupted lifecycle recovery left no readable failure cause
func TestReconcilingAnOrphanedInFlightStateRecordsAReadableCause(t *testing.T) {
	sessionID := "0123456789abcdef0123456789abcdef"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateProvisioning
	session.Target = nil
	state := core.NewStateState()
	state.EnvironmentOwners.Insert(sessionID, sessionID)
	state.Sessions.Insert(sessionID, session)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	type persistedFailure struct {
		state     core.SessionState
		lastError *string
	}
	var persisted []persistedFailure
	persist := func(record *core.SessionRecord) error {
		entry := persistedFailure{state: record.State}
		if record.LastError != nil {
			lastError := *record.LastError
			entry.lastError = &lastError
		}
		persisted = append(persisted, entry)
		return nil
	}

	failed, err := controller.failInterruptedLifecycleWith(sessionID, "the daemon stopped while provisioning", persist)
	requireNoError(t, err)
	if !failed {
		t.Fatal("the orphaned state was not failed")
	}
	cause := "the daemon stopped while provisioning"
	if !reflect.DeepEqual(persisted, []persistedFailure{{state: core.SessionStateError, lastError: &cause}}) {
		t.Fatalf("the cause reaches the store, not just memory: %+v", persisted)
	}
	record := controller.State.Sessions.Index(sessionID)
	if record.State != core.SessionStateError {
		t.Fatalf("state = %v", record.State)
	}
	if record.LastError == nil || *record.LastError != cause {
		t.Fatalf("last_error = %v", record.LastError)
	}

	// A record that has already settled is not overwritten by a stale
	// reconciliation decision.
	failed, err = controller.failInterruptedLifecycleWith(sessionID, "a later restart", persist)
	requireNoError(t, err)
	if failed {
		t.Fatal("a settled record was failed again")
	}
	if lastError := controller.State.Sessions.Index(sessionID).LastError; lastError == nil || *lastError != cause {
		t.Fatalf("last_error = %v", lastError)
	}
}

func TestForceStopWithoutARecoveryArchiveDoesNotTouchTheTarget(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1291: local bare fixture; a Windows controller runs no local bare sessions")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)

	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.Checkpoint = nil
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, sessionID)}
	controller := lifecycleAController(lifecycleALocalBareConfig("local"), session)
	executor := newForceStopRecordingExecutor()

	PersistControllerFixture(&controller)
	outcome, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (SuspendWithoutCheckpointOutcome, error) {
		return controller.suspendWithoutCheckpointWith(ctx, sessionID, true, executor, true, func(*core.SessionRecord) error { return nil })
	})
	requireNoError(t, err)

	if outcome.Deferred {
		t.Fatal("the cleanup was deferred")
	}
	stopped := controller.State.Sessions.Index(sessionID)
	if stopped.State != core.SessionStateStopped {
		t.Fatalf("state = %v", stopped.State)
	}
	if stopped.Checkpoint != nil {
		t.Fatalf("checkpoint = %+v", stopped.Checkpoint)
	}
	if stopped.Target != nil {
		t.Fatalf("target = %+v", stopped.Target)
	}
}

func TestDestroyingRetryBlocksCleanupWhenTheArchiveGateChanged(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1292: a local managed checkout runs mkdir and requires POSIX paths")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)

	directory := t.TempDir()
	repository := CommittedRepository(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteCheckpointGateArchive(directory, sessionID, 7)
	session := ManagedWorktreeSession(repository, sessionID)
	worktree := core.DeepClone(*session.ManagedWorktree)
	session.TargetTemplateID = "local"
	session.State = core.SessionStateDestroying
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(directory, sessionID)}
	archive := core.DeepClone(checkpointMetadata)
	session.Checkpoint = &archive
	controller := lifecycleAController(lifecycleALocalBareConfig("local"), session)
	executor := newDestroyingRetryRecordingExecutor()
	var persisted []core.SessionState
	requireNoError(t, os.WriteFile(checkpointMetadata.ArchivePath, []byte("changed after checkpoint"), 0o666))

	PersistControllerFixture(&controller)
	_, failure := lifecycleAScope(t, sessionID, func(ctx context.Context) (bool, error) {
		return controller.DestroyAfterVerifiedCheckpointWith(ctx, sessionID, &checkpointMetadata, executor, func(record *core.SessionRecord) error {
			persisted = append(persisted, record.State)
			return nil
		})
	})

	if failure == nil {
		t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
	}
	if !strings.Contains(core.ErrorChain(failure)[0], "checkpoint SHA changed") {
		t.Fatalf("%s", alternateErrorText(failure))
	}
	var calls int
	executor.calls.With(func(count *int) { calls = *count })
	if calls != 0 {
		t.Fatalf("the executor ran %d commands", calls)
	}
	if len(persisted) != 0 {
		t.Fatalf("persisted = %v", persisted)
	}
	if !lifecycleAIsDir(worktree.WorktreeRoot) {
		t.Fatalf("%s is gone", worktree.WorktreeRoot)
	}
	if controller.State.Sessions.Index(sessionID).State != core.SessionStateDestroying {
		t.Fatalf("state = %v", controller.State.Sessions.Index(sessionID).State)
	}
}

func TestDestroyingRetryFinalizesWhenAppleContainerIsConfirmedAbsent(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	_, err := store.LoadState()
	requireNoError(t, err)

	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteCheckpointGateArchive(directory, sessionID, 7)
	containerID, err := core.ResourceName(sessionID)
	requireNoError(t, err)
	session := store.CheckpointTestSession(sessionID)
	session.TargetTemplateID = "apple"
	session.State = core.SessionStateDestroying
	session.Target = core.TargetLocatorAppleContainer{BorrowedFrom: nil, ContainerID: containerID}
	archive := core.DeepClone(checkpointMetadata)
	session.Checkpoint = &archive
	config := core.DefaultConfig()
	config.Targets["apple"] = core.TargetTemplateAppleContainer{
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
	executor := newAppleAbsentAlreadyRemovedExecutor()
	var persisted []core.SessionState

	PersistControllerFixture(&controller)
	_, err = lifecycleAScope(t, sessionID, func(ctx context.Context) (bool, error) {
		return controller.DestroyAfterVerifiedCheckpointWith(ctx, sessionID, &checkpointMetadata, executor, func(record *core.SessionRecord) error {
			persisted = append(persisted, record.State)
			return nil
		})
	})
	requireNoError(t, err)

	commands := executor.recorded()
	if len(commands) != 3 {
		t.Fatalf("commands = %+v", commands)
	}
	if commands[0].Purpose != "confirm owned container writers stopped through the engine" {
		t.Fatalf("purpose = %q", commands[0].Purpose)
	}
	if commands[1].Program != "sh" {
		t.Fatalf("program = %q", commands[1].Program)
	}
	if !strings.Contains(lifecycleAArg(t, &commands[1], 1), "container rm --force") {
		t.Fatalf("args = %q", commands[1].Args)
	}
	if !strings.Contains(commands[1].Args[1], ".cache/mjolnir/git/sessions") {
		t.Fatalf("args = %q", commands[1].Args)
	}
	if !slices.Equal(commands[2].Args, []string{"list", "--all", "--quiet"}) {
		t.Fatalf("args = %q", commands[2].Args)
	}
	if !slices.Equal(persisted, []core.SessionState{core.SessionStateStopped}) {
		t.Fatalf("persisted = %v", persisted)
	}
	if controller.State.Sessions.Index(sessionID).State != core.SessionStateStopped {
		t.Fatalf("state = %v", controller.State.Sessions.Index(sessionID).State)
	}
}

func TestInterruptedCloseErrorPreservesDestroyingPhase(t *testing.T) {
	sessionID := "0123456789abcdef0123456789abcdef"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateDestroying

	applyInterruptedCloseError(&session, errors.New("podman unavailable"), "2026-08-14T12:00:00Z")

	if session.State != core.SessionStateDestroying {
		t.Fatalf("state = %v", session.State)
	}
	if session.UpdatedAt != "2026-08-14T12:00:00Z" {
		t.Fatalf("updated_at = %q", session.UpdatedAt)
	}
	if session.LastError == nil || !strings.Contains(*session.LastError, "cleanup is safely retryable") {
		t.Fatalf("last_error = %v", session.LastError)
	}
}

func TestForceDestroyFromRunningRemovesTargetWorktreeBranchAndArchive(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1292: a local managed checkout runs mkdir and requires POSIX paths")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	repository := CommittedRepository(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteCheckpointGateArchive(directory, sessionID, 7)
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	session := ManagedWorktreeSession(repository, sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	archive := core.DeepClone(checkpointMetadata)
	session.Checkpoint = &archive
	controller := lifecycleAController(lifecycleALocalBareConfig("local"), session)
	var deleted []string

	PersistControllerFixture(&controller)
	_, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (DestroyOutcome, error) {
		return controller.forceDestroySessionWith(ctx, sessionID, core.ProcessExecutor{}, BranchDispositionDelete, func(id string) error {
			deleted = append(deleted, id)
			return nil
		})
	})
	requireNoError(t, err)

	if lifecycleAExists(workerRoot) {
		t.Fatal("local target must be removed")
	}
	worktreeRoot := filepath.Join(repository, ".mj/worktrees", sessionID)
	if lifecycleAExists(worktreeRoot) {
		t.Fatal("managed worktree must be removed")
	}
	if branchExists(repository, "mj/"+sessionID) {
		t.Fatal("generated branch must be removed")
	}
	if lifecycleAExists(checkpointMetadata.ArchivePath) {
		t.Fatal("archive must be removed")
	}
	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session is still in memory")
	}
	if !slices.Equal(deleted, []string{sessionID}) {
		t.Fatalf("deleted = %q", deleted)
	}
}

// Hard-won: 472aff0b: default force destroy removed the generated branch with its checkout
func TestForceDestroyKeepsTheBranchAndRemovesTheCheckoutByDefault(t *testing.T) {
	lifecycleAIgnoredOnWindows(t, "#1292: a local managed checkout runs mkdir and requires POSIX paths")
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	repository := CommittedRepository(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	session := ManagedWorktreeSession(repository, sessionID)
	session.State = core.SessionStateRunning
	session.TargetTemplateID = "local"
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	session.Checkpoint = nil
	controller := lifecycleAController(lifecycleALocalBareConfig("local"), session)

	PersistControllerFixture(&controller)
	_, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (DestroyOutcome, error) {
		return controller.forceDestroySessionWith(ctx, sessionID, core.ProcessExecutor{}, BranchDispositionKeep, func(string) error { return nil })
	})
	requireNoError(t, err)

	worktreeRoot := filepath.Join(repository, ".mj/worktrees", sessionID)
	if lifecycleAExists(worktreeRoot) {
		t.Fatal("managed worktree must be removed")
	}
	if !branchExists(repository, "mj/"+sessionID) {
		t.Fatal("the session's branch must survive its destruction")
	}
	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session is still in memory")
	}
}

// Hard-won: 27c51a34c: an unreachable host made explicit Destroy impossible.
// The managed clone fixture and its process executor require a POSIX host.
func TestDestroyWarnsWhenCleanupFailsButAutomaticStoppingKeepsTheRecord(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteCheckpointGateArchive(directory, sessionID, 7)
	repository := CommittedRepository(t)
	workerRoot := filepath.Join(directory, sessionID)
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	controller := runningManagedCloneController(repository, workerRoot, sessionID)
	archive := core.DeepClone(checkpointMetadata)
	controller.State.Sessions.IndexMut(sessionID).Checkpoint = &archive
	checkout := filepath.Join(repository, ".mj/clones", sessionID)
	requireNoError(t, store.SaveSession(controller.State.Sessions.Index(sessionID)))
	var deleted []string

	PersistControllerFixture(&controller)
	_, failure := lifecycleAScope(t, sessionID, func(ctx context.Context) (DestroyOutcome, error) {
		return controller.destroySessionWithCleanup(
			ctx,
			sessionID,
			failingExecutor{},
			BranchDispositionDelete,
			func(id string) error {
				deleted = append(deleted, id)
				return nil
			},
			destroyCleanupRequired,
			nil,
		)
	})

	if failure == nil {
		t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
	}
	if !strings.Contains(core.ErrorChain(failure)[0], "teardown unavailable") {
		t.Fatalf("%s", alternateErrorText(failure))
	}
	if !controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("a surviving target must keep the record for a retry")
	}
	if !lifecycleAExists(checkpointMetadata.ArchivePath) {
		t.Fatal("a surviving target must keep the recovery archive")
	}
	if len(deleted) != 0 {
		t.Fatalf("deleted = %q", deleted)
	}
	// The record is being destroyed: it must stop being polled, so the daemon
	// does not keep reconnecting to a worker the destroy stopped (I2-9). It
	// keeps its target, so the next destroy finishes the removal.
	record := controller.State.Sessions.Index(sessionID)
	if record.State != core.SessionStateError {
		t.Fatalf("state = %v", record.State)
	}
	if record.Target == nil {
		t.Fatal("the record lost its target")
	}
	if sessionruntime.SessionTargetIsPollable(record) {
		t.Fatal("the record is still polled")
	}

	PersistControllerFixture(&controller)
	outcome, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (DestroyOutcome, error) {
		return controller.forceDestroySessionWith(ctx, sessionID, failingExecutor{}, BranchDispositionDelete, store.DeleteSession)
	})
	requireNoError(t, err)
	if !lifecycleAExists(workerRoot) {
		t.Fatal("an unconfirmed worker keeps its files")
	}
	if !lifecycleAExists(checkout) {
		t.Fatal("an unconfirmed writer keeps its checkout")
	}
	if len(outcome.Warnings) != 1 {
		t.Fatalf("warnings = %q", outcome.Warnings)
	}
	if !strings.Contains(outcome.Warnings[0], "Resources may remain") {
		t.Fatalf("warnings = %q", outcome.Warnings)
	}
	if lifecycleAExists(checkpointMetadata.ArchivePath) {
		t.Fatal("the archive survived the destroy")
	}
	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session is still in memory")
	}
	state, err := store.LoadState()
	requireNoError(t, err)
	if state.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session is still stored")
	}
}

func TestForceDestroyToleratesAMissingArchive(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	directory := t.TempDir()
	sessionID := "0123456789abcdef0123456789abcdef"
	checkpointMetadata := WriteCheckpointGateArchive(directory, sessionID, 7)
	requireNoError(t, os.Remove(checkpointMetadata.ArchivePath))
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateError
	session.Checkpoint = &checkpointMetadata
	controller := lifecycleAController(core.DefaultConfig(), session)

	PersistControllerFixture(&controller)
	_, err := lifecycleAScope(t, sessionID, func(ctx context.Context) (DestroyOutcome, error) {
		return controller.forceDestroySessionWith(ctx, sessionID, core.ProcessExecutor{}, BranchDispositionDelete, func(string) error { return nil })
	})
	requireNoError(t, err)

	if controller.State.Sessions.ContainsKey(sessionID) {
		t.Fatal("the session is still in memory")
	}
}

// A live session whose harness never advertised itself ends in `Error` with a
// reason a driver can act on, and a record that has moved since the daemon
// observed it is left alone (#1090).
//
// Hard-won: 7bcfe409: unusable harness left a live session without an actionable failure reason
func TestASessionWhoseHarnessNeverBecameUsableIsFailedWithItsReason(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	sessionID := "0123456789abcdef0123456789abcdef"
	session := store.CheckpointTestSession(sessionID)
	session.State = core.SessionStateRunning
	session.UpdatedAt = "2026-09-18T15:28:35Z"
	controller := lifecycleAController(core.DefaultConfig(), session)
	PersistControllerFixture(&controller)
	cause := "the harness never advertised its configuration within 300s"

	failed, err := controller.FailUnreadySession(sessionID, cause, "2026-09-18T15:20:00Z")
	requireNoError(t, err)
	if failed {
		t.Fatal("a record that has moved since the observation belongs to whatever moved it")
	}
	durable, err := store.ReadDurableSessionRecord(sessionID)
	requireNoError(t, err)
	if durable == nil {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	if durable.State != core.SessionStateRunning {
		t.Fatalf("durable state = %v", durable.State)
	}

	failed, err = controller.FailUnreadySession(sessionID, cause, "2026-09-18T15:28:35Z")
	requireNoError(t, err)
	if !failed {
		t.Fatal("the unready session was not failed")
	}
	record := controller.State.Sessions.Index(sessionID)
	if record.State != core.SessionStateError {
		t.Fatalf("state = %v", record.State)
	}
	if record.LastError == nil || *record.LastError != cause {
		t.Fatalf("last_error = %v", record.LastError)
	}
	durable, err = store.ReadDurableSessionRecord(sessionID)
	requireNoError(t, err)
	if durable == nil {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	if durable.State != record.State {
		t.Fatalf("durable state = %v, want %v", durable.State, record.State)
	}
	if !reflect.DeepEqual(durable.LastError, record.LastError) {
		t.Fatalf("durable last_error = %v, want %v", durable.LastError, record.LastError)
	}
	if record.UpdatedAt == "2026-09-18T15:28:35Z" {
		t.Fatal("the failure is a state change of its own")
	}
}
