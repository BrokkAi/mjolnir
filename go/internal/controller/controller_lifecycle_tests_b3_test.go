// Port of the tests of mj-controller/src/controller/lifecycle/tests.rs from
// `lifecycle_refuses_to_destroy_from_replaced_suspend_generation` through
// `lifecycle_recovers_published_suspend_and_seals_newer_destroying_generation`
// (part B, last third): recovering an interrupted suspend or Move from the
// generation it published.

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestLifecycleRefusesToDestroyFromReplacedSuspendGeneration(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	id := "stale-suspend-generation"
	session := store.CheckpointTestSession(id)
	session.State = core.SessionStateClosing
	state := core.NewStateState()
	state.Sessions.Insert(id, session)
	controller := Controller{Config: core.DefaultConfig(), State: state}
	PersistControllerFixture(&controller)
	_, err := store.PublishGeneration(id, 1, 0, "one", store.MirrorManifestSHA256([]byte("{}")), false)
	requireNoError(t, err)
	requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
	_, err = store.PublishGeneration(id, 2, 1, "two", store.MirrorManifestSHA256([]byte("{}")), true)
	requireNoError(t, err)
	lifecycleBInScope(id, func(ctx context.Context) {
		owner, err := store.Require(ctx, id)
		requireNoError(t, err)
		guard, err := holdLiveSyncOnBlockingThread(ctx, owner)
		requireNoError(t, err)
		defer guard.Release()
		_, err = controller.verifySuspendGeneration(id, 1, core.ProcessExecutor{})
		if err == nil {
			t.Fatal("a replaced generation was verified")
		}
		if !strings.Contains(alternateErrorText(err), "no longer published") {
			t.Fatalf("%v", alternateErrorText(err))
		}
	})
	if got := controller.State.Sessions.Index(id).State; got != core.SessionStateClosing {
		t.Fatalf("state = %v", got)
	}
	published, err := store.LoadPublishedGeneration(id)
	requireNoError(t, err)
	if published == nil {
		t.Fatal("no generation is published")
	}
	if published.IsSealed {
		t.Fatal("the replaced generation was sealed")
	}
}

// markerSpyExecutor runs commands for real and records each distinct operation
// the target's ACCEPTED marker names when a command starts. The marker is
// removed again when a refused stop rolls back, so only an observer that runs
// while the stop is in flight can see which identity the recovery accepted.
type markerSpyExecutor struct {
	core.ProcessExecutor
	root string
	mu   sync.Mutex
	seen []string
}

func (e *markerSpyExecutor) spy() {
	accepted, present, err := core.WorkerSuspendRead[core.SuspendCapture](e.root, core.WorkerSuspendAccepted)
	if err != nil || !present {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.seen) == 0 || e.seen[len(e.seen)-1] != accepted.Operation {
		e.seen = append(e.seen, accepted.Operation)
	}
}

func (e *markerSpyExecutor) operations() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.seen)
}

func (e *markerSpyExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.spy()
	return e.ProcessExecutor.Execute(command)
}

func (e *markerSpyExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	e.spy()
	return e.ProcessExecutor.ExecuteWithStdin(command, input)
}

// A daemon that exits after a Parked owner's intent moved it to Closing, and
// before the target's ACCEPTED marker, leaves a close that recovery finishes as
// a parked suspend: it writes the acceptance with the parked identity, replacing
// a live one left from before the session parked. The refusal that follows is
// the controller's own, never "the stop requested before the upgrade". The idle
// auto-suspend rolls back to Parked in the controller's own write, with its
// park episode.
func TestRecoveryOfAParkedOwnersCloseWithoutAcceptanceAcceptsAsParked(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	parentID := "parked-recovery-parent"
	parent := store.CheckpointTestSession(parentID)
	requireNoError(t, store.SaveSession(&parent))
	for _, tc := range []struct {
		name         string
		beforeClose  bool
		staleLiveOne bool
		// wantRefusal is what the recovery's error names. Without a
		// before-close step the controller runs its own preflight and refuses
		// the untracked file. The daemon always passes one, and then the
		// recovered acceptance stands in for the preflight, exactly as the
		// acceptance the daemon writes for a Parked owner does: the capture
		// worker starts, which this fixture has no script for.
		wantRefusal string
	}{
		{"no acceptance with a before-close step", true, false, "start Mjolnir worker"},
		{"no acceptance without one", false, false, "untracked"},
		{"a live acceptance from before the session parked", true, true, "start Mjolnir worker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			id := "parked-recovery-" + strings.ReplaceAll(tc.name, " ", "-")
			workerRoot := filepath.Join(directory, "workers", id)
			requireNoError(t, os.MkdirAll(workerRoot, 0o777))
			child := ManagedCloneSession(CommittedRepository(t), id)
			child.State = core.SessionStateParked
			child.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
			// An untracked file is unsaved work the capture refuses to drop.
			requireNoError(t, os.WriteFile(filepath.Join(*child.ProjectDirectory, "untracked"), []byte("keep"), 0o666))
			relation := failedSubagentRelation(id)
			relation.ParentSessionID = parentID
			relation.RequestKey = id
			relation.Orchestrator = true
			requireNoError(t, store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, true))
			episode := child.UpdatedAt
			requireNoError(t, store.SaveParkedSubagentSession(&child, episode))
			_, err := store.SaveIdleParkedSuspensionIntentWithCommit(&child, &core.SuspendConsent{}, nil, episode, func() error { return nil })
			requireNoError(t, err)
			if intent, err := store.ActorSubmissionCheck(id, nil); err != nil || !intent.AutoSuspended {
				t.Fatalf("the intent did not record the auto-suspend: %+v, %v", intent, err)
			}
			if tc.staleLiveOne {
				requireNoError(t, core.WorkerSuspendWrite(workerRoot, core.WorkerSuspendAccepted, core.SuspendCapture{Operation: "origin-delta-suspend-stale", Checkout: *child.ProjectDirectory}))
			}
			// A new controller after the crash knows only the stored rows.
			state, err := store.LoadState()
			requireNoError(t, err)
			config := core.DefaultConfig()
			config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
			config.Profiles[child.LastProfile] = core.NewHarnessProfile(child.HarnessKind, filepath.Join(directory, "profile"))
			controller := Controller{Config: config, State: state}
			if got := controller.State.Sessions.Index(id).StateBeforeClose(); got != core.SessionStateParked {
				t.Fatalf("the stored close came from %v, want Parked", got)
			}
			manager, err := sessionruntime.SpawnSessionManager(ctx)
			requireNoError(t, err)
			defer shutdownLatchSessionManager(ctx, t, manager)
			var beforeClose BeforeClose
			if tc.beforeClose {
				beforeClose = func(context.Context) error { return nil }
			}
			admission := store.SessionAdmission(id)
			spy := &markerSpyExecutor{root: workerRoot}
			_, recoverErr := controller.RecoverInterruptedCloseManaged(ctx, &admission, id, spy, &manager.Control,
				&core.SuspendConsent{}, beforeClose, SuspendSettlementSuspend)
			if recoverErr == nil {
				t.Fatal("the recovery succeeded despite the untracked file")
			}
			text := alternateErrorText(recoverErr)
			if !strings.Contains(text, tc.wantRefusal) || strings.Contains(text, "before the upgrade") {
				t.Fatalf("refusal = %q, want one naming %q and not blaming an earlier stop", text, tc.wantRefusal)
			}
			operations := spy.operations()
			if len(operations) == 0 || !strings.HasPrefix(operations[len(operations)-1], "parked-origin-delta-suspend-") {
				t.Fatalf("accepted operations seen %q, want the last to be the parked one", operations)
			}
			snapshot, err := store.ActorSubmissionCheck(id, nil)
			requireNoError(t, err)
			if snapshot.State == nil || *snapshot.State != core.SessionStateParked || snapshot.AutoSuspended || snapshot.CloseKind != nil {
				t.Fatalf("after the refused recovery: %+v", snapshot)
			}
			stored, err := store.LoadSubagent(id)
			requireNoError(t, err)
			if stored == nil || stored.ParkedAt == nil || *stored.ParkedAt != episode {
				t.Fatalf("park episode = %+v, want %s", stored, episode)
			}
		})
	}
}

// A Suspend of an Error or Lost session that is refused before it touches the
// worker rolls back to that state, keeping its failure and, for Lost, its
// confirmed-missing target. The rollback does not return it to Running: no
// harness was observed.
func TestUnsealedCloseOfAnInterruptedSuspendRestoresErrorOrLost(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		lost      bool
		wantState core.SessionState
	}{
		{"error after a failed destroy", false, core.SessionStateError},
		{"lost with a missing target", true, core.SessionStateLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			id := "unsealed-" + strings.ReplaceAll(tc.name, " ", "-")
			workerRoot := filepath.Join(directory, "workers", id)
			requireNoError(t, os.MkdirAll(workerRoot, 0o777))
			record := ManagedCloneSession(CommittedRepository(t), id)
			record.State = core.SessionStateRunning
			record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
			wantFailure := core.SessionFailureKind("")
			if tc.lost {
				record.Checkpoint = nil
			} else {
				record.State = core.SessionStateError
				record.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
				wantFailure = core.SessionFailureDestruction
			}
			requireNoError(t, store.SaveSession(&record))
			if tc.lost {
				got, marked, err := store.MarkSessionTargetMissing(id, "managed container is missing", now())
				requireNoError(t, err)
				if !marked || got != core.SessionStateLost {
					t.Fatalf("marked = %v, state %v, want Lost", marked, got)
				}
				wantFailure = core.SessionFailureTargetMissing
			}
			requireNoError(t, store.SaveSuspensionIntentWithOrigins(&record, nil, &core.SuspendConsent{}, nil, false, nil, core.CloseKindSuspend))
			state, err := store.LoadState()
			requireNoError(t, err)
			config := core.DefaultConfig()
			config.Targets["local-bare"] = core.TargetTemplateLocalBare{}
			config.Profiles[record.LastProfile] = core.NewHarnessProfile(record.HarnessKind, filepath.Join(directory, "profile"))
			controller := Controller{Config: config, State: state}
			manager, err := sessionruntime.SpawnSessionManager(ctx)
			requireNoError(t, err)
			defer shutdownLatchSessionManager(ctx, t, manager)
			admission := store.SessionAdmission(id)
			// The Suspend publishes Closing, then the borrowers' stop is
			// refused before any worker is stopped, started, or probed. Its
			// rollback has no live harness to account for, so the session
			// goes back to the state the close was accepted from.
			_, suspendErr := controller.SuspendSessionManagedControlledReserved(ctx, &admission, id, &borrowerRefusingExecutor{}, &manager.Control,
				&core.SuspendConsent{Interrupt: true}, func(context.Context) error { return nil }, SuspendSettlementSuspend, CheckpointRetryAfterRepair, nil)
			if suspendErr == nil || !strings.Contains(alternateErrorText(suspendErr), "borrower stop refused") {
				t.Fatalf("the suspend error = %v, want the borrower stop refusal", suspendErr)
			}
			after, err := store.LoadSessionRecord(id)
			requireNoError(t, err)
			if after.State != tc.wantState || after.FailureKind() != wantFailure {
				t.Fatalf("after the refused suspend: state %v, failure %q; want %v, %q", after.State, after.FailureKind(), tc.wantState, wantFailure)
			}
			if !tc.lost && (after.LastError == nil || *after.LastError != "destroy failed") {
				t.Fatalf("last error = %v, want the destroy failure kept", after.LastError)
			}
			if tc.lost && after.PlacementLoss != core.SessionFailureTargetMissing {
				t.Fatalf("placement loss = %q, want target_missing", after.PlacementLoss)
			}
		})
	}
}

// borrowerRefusingExecutor refuses to stop the workers borrowing the session's
// environment, which a Suspend that interrupts must do before it stops the
// session's own worker.
type borrowerRefusingExecutor struct {
	core.ProcessExecutor
}

func (*borrowerRefusingExecutor) StopBorrowedWorkersBeforeQuiesce(context.Context) error {
	return errors.New("borrower stop refused")
}

func TestLifecycleRecoversRecordedRollbackAfterPublication(t *testing.T) {
	checkRollbackAfterPublication(t, false)
}

func TestSuspendRecoversClosingCancellationAfterPublication(t *testing.T) {
	checkRollbackAfterPublication(t, true)
}

func checkRollbackAfterPublication(t *testing.T, localCancel bool) {
	t.Helper()
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	directory := t.TempDir()
	id := "published-rollback"
	controller, workerRoot := interruptedLocalSuspendFixture(t, directory, id)
	checkout := filepath.Join(directory, "checkout")
	requireNoError(t, os.MkdirAll(checkout, 0o777))
	controller.State.Sessions.GetMut(id).ProjectDirectory = &checkout
	PersistControllerFixture(&controller)
	attempt, err := originDeltaSuspendLoad(&controller, id, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, true, false))
	if localCancel {
		requireNoError(t, store.RecordClosingCancelRequested(controller.State.Sessions.Index(id)))
	} else {
		requireNoError(t, attempt.recordRestart(errors.New("cancelled"), core.ProcessExecutor{}))
	}
	_, err = store.PublishGeneration(id, 1, 0, "one", store.MirrorManifestSHA256([]byte("{}")), false)
	requireNoError(t, err)
	requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(id)
	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		id,
		core.ProcessExecutor{},
		&manager.Control,
		&core.SuspendConsent{},
		func(context.Context) error { panic("rollback entered teardown") },
		SuspendSettlementSuspend,
	)
	if err == nil {
		t.Fatal("the recovery succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "cancelled") {
		t.Fatalf("%v", alternateErrorText(err))
	}
	if got := controller.State.Sessions.Index(id).State; got != core.SessionStateParked {
		t.Fatalf("state = %v: %v", got, alternateErrorText(err))
	}
	generation, err := store.LoadSuspendGeneration(id)
	requireNoError(t, err)
	if generation != nil {
		t.Fatalf("suspend generation = %+v", generation)
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("the checkout went: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workerRoot, core.WorkerSuspendRestart)); err == nil {
		t.Fatal("the restart record remains")
	}
	shutdownLatchSessionManager(ctx, t, manager)
}

// The fields file a final mirror holds, and the manifest entry that names it.
func lifecycleBFieldsFile(t *testing.T) ([]byte, checkpoint.ManifestFile) {
	t.Helper()
	fields, err := core.SerdeJSON(core.SyncWorkerFields{
		Ordinal:           0,
		AssessmentState:   nil,
		NotificationStack: nil,
		Mailbox: core.CheckpointMailboxRead{
			Mailbox:     core.CanonicalMailbox{},
			WakePrompts: map[string][]json.RawMessage{},
		},
		NativeUseEvidence:    nil,
		PendingPromptContext: nil,
	})
	requireNoError(t, err)
	digest := sha256.Sum256(fields)
	hash := core.LowerHex(digest[:])
	return fields, checkpoint.ManifestFile{
		Path:        "fields.json",
		SyncType:    core.SyncTypeWholeFile,
		Inode:       nil,
		Storage:     "fields.json",
		Len:         uint64(len(fields)),
		Sha256:      &hash,
		ChunkHashes: []string{},
		TailSha256:  nil,
		PageSize:    nil,
		PageHashes:  []string{},
		Patches:     []checkpoint.SqlitePatch{},
	}
}

func cleanMoveCaptureFixture(t *testing.T) (Controller, string, core.MoveOperation) {
	t.Helper()
	controller, id := pinnedHistoryFixture(t, "move-clean-receipt", t.TempDir(), nil)
	return controller, id, SourceRecoveryOperation(controller.State.Sessions.Index(id))
}

// Publishes an unsealed history-only mirror as the given generation. A
// generation published after the suspend generation is pinned must be final.
func publishHistoryMirror(t *testing.T, id string, generation int64, final bool) {
	t.Helper()
	fields, fieldsFile := lifecycleBFieldsFile(t)
	manifest := checkpoint.Manifest{
		Files:               []checkpoint.ManifestFile{fieldsFile},
		RepositoriesCovered: []string{},
		PrimaryRepository:   nil,
		WorkerFieldsOrdinal: 0,
		Trigger:             "suspend",
		Git:                 core.GitCaptureBorrowed{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         true,
		GitNotices:          []string{},
	}
	mirror := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
	requireNoError(t, os.MkdirAll(mirror, 0o777))
	requireNoError(t, os.WriteFile(filepath.Join(mirror, "fields.json"), fields, 0o666))
	empty := core.MaterializedSessionEmpty(id)
	requireNoError(t, store.SaveMaterializedSession(&empty))
	manifestJSON, err := core.SerdeJSON(manifest)
	requireNoError(t, err)
	published, err := store.PublishTestGeneration(id, generation, 0, fmt.Sprint("g", generation), string(manifestJSON), final)
	requireNoError(t, err)
	if _, ok := published.(store.PublishOutcomePublished); !ok {
		t.Fatalf("generation %d was not published: %T", generation, published)
	}
}

func pinnedHistoryFixture(t *testing.T, id, checkout string, project *core.ProjectBundleSnapshot) (Controller, string) {
	t.Helper()
	directory := t.TempDir()
	controller, root := interruptedLocalSuspendFixture(t, directory, id)
	record := controller.State.Sessions.GetMut(id)
	record.ProjectDirectory = &checkout
	record.Project = project
	PersistControllerFixture(&controller)
	controller.State.EnvironmentOwners.Insert(id, id)
	attempt, err := originDeltaSuspendLoad(&controller, id, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, false, false))
	receipt, err := json.Marshal(core.SuspendReceipt{Operation: attempt.captureScope().Operation, Error: nil})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(root, core.WorkerSuspendReceipt), receipt, 0o666))
	core.InstallFakeWorker(root, "hel", "exit 0")
	publishHistoryMirror(t, id, 1, false)
	requireNoError(t, store.RecordSuspendGeneration(id, 1, true))
	return controller, id
}

func TestRecoverMoveFinalCaptureCleanReceiptWithoutRequest(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	controller, id, operation := cleanMoveCaptureFixture(t)
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(id)
	_, err = store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.recoverMoveFinalCapture(ctx, &admission, id, &operation, core.ProcessExecutor{}, &manager.Control)
	})
	requireNoError(t, err)
	if operation.RecoverySession == nil {
		t.Fatal("the recovery recorded no session")
	}
	shutdownLatchSessionManager(ctx, t, manager)
}

func TestRecoverMoveFinalCaptureErrorReceiptRollsBackWithoutRequest(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	directory := t.TempDir()
	id := "move-error-receipt"
	controller, workerRoot := interruptedLocalSuspendFixture(t, directory, id)
	checkout := filepath.Join(directory, "checkout")
	requireNoError(t, os.MkdirAll(checkout, 0o777))
	controller.State.Sessions.GetMut(id).ProjectDirectory = &checkout
	PersistControllerFixture(&controller)
	attempt, err := originDeltaSuspendLoad(&controller, id, core.ProcessExecutor{})
	requireNoError(t, err)
	requireNoError(t, attempt.accept(core.ProcessExecutor{}, true, false))
	refused := "stop refused"
	receipt, err := json.Marshal(core.SuspendReceipt{Operation: attempt.captureScope().Operation, Error: &refused})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, core.WorkerSuspendReceipt), receipt, 0o666))
	_, err = store.PublishGeneration(id, 1, 0, "one", store.MirrorManifestSHA256([]byte("{}")), false)
	requireNoError(t, err)
	requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
	operation := SourceRecoveryOperation(controller.State.Sessions.Index(id))
	requireNoError(t, store.SaveMoveOperation(&operation))
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(id)
	_, err = store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, controller.recoverMoveFinalCapture(ctx, &admission, id, &operation, core.ProcessExecutor{}, &manager.Control)
	})
	if err == nil {
		t.Fatal("the recovery succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "stop refused") {
		t.Fatalf("%v", alternateErrorText(err))
	}
	if got := controller.State.Sessions.Index(id).State; got != core.SessionStateParked {
		t.Fatalf("state = %v", got)
	}
	generation, err := store.LoadSuspendGeneration(id)
	requireNoError(t, err)
	if generation != nil {
		t.Fatalf("suspend generation = %+v", generation)
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("the checkout went: %v", err)
	}
	shutdownLatchSessionManager(ctx, t, manager)
}

// Suspend is a separate recovery command, not the action that failed.
func requireRecoveryAdvice(t *testing.T, id, message string) {
	t.Helper()
	message = strings.ReplaceAll(message, "mj suspend --session "+id+" --without-checkpoint", "")
	requireRepairAdvice(t, strings.ReplaceAll(message, id, ""))
}

func TestLifecycleKeepsDestroyingWhenNewerGenerationIsUnusable(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	defer shutdownLatchSessionManager(ctx, t, manager)
	// A pending Destroying session pinned to an empty generation 1 that cannot
	// verify, superseded by a final generation 2 that is either unusable or,
	// with history, a valid unsealed history-only mirror.
	fixture := func(id string, history bool) Controller {
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateClosing
		session.TargetTemplateID = "local-bare"
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), id)}
		projectDirectory := t.TempDir()
		session.ProjectDirectory = &projectDirectory
		controller := lifecycleCController(lifecycleCLocalBareConfig(session.TargetTemplateID), id, session)
		PersistControllerFixture(&controller)
		if owns, _ := controller.State.OwnsEnvironment(id); !owns {
			t.Fatal("expected session to own the local target")
		}
		_, err := store.PublishGeneration(id, 1, 0, "one", store.MirrorManifestSHA256([]byte("{}")), false)
		requireNoError(t, err)
		requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
		controller.State.Sessions.GetMut(id).State = core.SessionStateDestroying
		requireNoError(t, store.SaveLifecycleSession(controller.State.Sessions.Index(id)))
		if history {
			publishHistoryMirror(t, id, 2, true)
		} else {
			_, err := store.PublishGeneration(id, 2, 1, "two", store.MirrorManifestSHA256([]byte("{}")), true)
			requireNoError(t, err)
		}
		return controller
	}
	recoverClose := func(c *Controller, id string, consent core.SuspendConsent) error {
		admission := store.SessionAdmission(id)
		_, err := c.RecoverInterruptedCloseManaged(ctx, &admission, id, core.ProcessExecutor{}, &manager.Control, &consent, nil, SuspendSettlementSuspend)
		return err
	}
	// The recovery refuses without settling: the session stays Destroying with
	// its target and its pin.
	refuses := func(c *Controller, id string, consent core.SuspendConsent, wants ...string) {
		t.Helper()
		err := recoverClose(c, id, consent)
		refusal, ok := core.RefusalOf(err)
		if !ok || !refusal.IsFinal() {
			t.Fatalf("want a final refusal, got %v", err)
		}
		requireRecoveryAdvice(t, id, refusal.Message())
		for _, want := range wants {
			if !strings.Contains(refusal.Message(), want) {
				t.Fatalf("refusal %q lacks %q", refusal.Message(), want)
			}
		}
		record, err := store.ReadDurableSessionRecord(id)
		requireNoError(t, err)
		if record == nil || record.State != core.SessionStateDestroying || record.Target == nil {
			t.Fatalf("expected pending cleanup, got %+v", record)
		}
		pin, err := store.LoadSuspendGeneration(id)
		requireNoError(t, err)
		if pin == nil || pin.Generation != 1 || pin.HistoryOnly {
			t.Fatalf("suspend generation = %+v, want original generation 1", pin)
		}
	}
	settles := func(c *Controller, id string, consent core.SuspendConsent) *core.SessionRecord {
		t.Helper()
		requireNoError(t, recoverClose(c, id, consent))
		stopped, err := store.ReadDurableSessionRecord(id)
		requireNoError(t, err)
		if stopped == nil || stopped.State != core.SessionStateStopped {
			t.Fatalf("expected stopped session, got %+v", stopped)
		}
		pin, err := store.LoadSuspendGeneration(id)
		requireNoError(t, err)
		if pin != nil {
			t.Fatalf("stopped session retained pin %+v", pin)
		}
		checkRecoveryRetirement(t, c, stopped)
		return stopped
	}
	setArchive := func(c *Controller, id string, archive *core.CheckpointMetadata) {
		t.Helper()
		c.State.Sessions.GetMut(id).Checkpoint = archive
		requireNoError(t, store.SaveSession(c.State.Sessions.Index(id)))
	}
	commands := func(id string) []string {
		return []string{"mj suspend --session " + id + " --without-checkpoint", "mj destroy --session " + id}
	}
	unconsented := core.SuspendConsent{}
	withoutCheckpoint := core.SuspendConsent{WithoutCheckpoint: true}
	confirmed := core.SuspendConsent{WithoutCheckpoint: true, ConfirmNoCheckpoint: true}

	// No archive, an incomplete one and a complete older one are all refused,
	// and consent without confirmation cannot stand in for a copy that
	// disappeared after the offer.
	id := "recover-suspend-unusable"
	c := fixture(id, false)
	refuses(&c, id, unconsented, commands(id)...)
	directory := t.TempDir()
	archive := WriteCheckpointGateArchive(directory, id, 7)
	setArchive(&c, id, &archive)
	refuses(&c, id, unconsented, commands(id)...)
	archive = WriteNetworkCheckpointArchive(directory, id, 7)
	setArchive(&c, id, &archive)
	refuses(&c, id, unconsented, commands(id)...)
	requireNoError(t, os.Rename(archive.ArchivePath, archive.ArchivePath+".away"))
	refuses(&c, id, withoutCheckpoint, "cannot resume", "--yes")
	kept := settles(&c, id, confirmed)
	if kept.Checkpoint == nil || kept.PublishedMirror == nil {
		t.Errorf("confirmed discard deleted a recovery copy: archive=%v mirror=%v", kept.Checkpoint, kept.PublishedMirror)
	}

	// Suspend and Resume both choose the older complete archive over
	// a newer unsealed history-only mirror.
	id = "recover-suspend-history-and-archive"
	c = fixture(id, true)
	c.State, err = store.LoadState()
	requireNoError(t, err)
	alone := *c.State.Sessions.Index(id)
	selected, err := selectRestoreSource(&alone, &c.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if mirror, ok := selected.Source.(restoreSourceMirror); !ok || mirror.value.IsSealed {
		t.Fatalf("history mirror does not verify by itself: %T %v", selected.Source, selected.Failures.text())
	}
	archive = WriteNetworkCheckpointArchive(t.TempDir(), id, 7)
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	setArchive(&c, id, &archive)
	selected, err = selectRestoreSource(c.State.Sessions.Index(id), &c.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireLegacyArchiveSource(t, selected)
	pre, err := c.SuspendPreflight(id, false, true, false, core.ProcessExecutor{})
	requireNoError(t, err)
	if summary := pre.ExistingCheckpoint; summary == nil || !summary.Verified || summary.CreatedAt == nil || *summary.CreatedAt != archive.CreatedAt {
		t.Fatalf("preflight chose %+v, want archive %s", summary, archive.CreatedAt)
	}
	refuses(&c, id, unconsented, commands(id)...)
	stopped := settles(&c, id, withoutCheckpoint)
	if !reflect.DeepEqual(stopped.Checkpoint, &archive) {
		t.Fatalf("stopped session checkpoint = %+v, want %+v", stopped.Checkpoint, archive)
	}
	selected, err = selectRestoreSource(stopped, &c.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	requireLegacyArchiveSource(t, selected)
	checkKeptMirror(t, &c, stopped, "g2")

	// History alone requires explicit confirmation before retiring the workspace.
	id = "recover-suspend-history-only"
	c = fixture(id, true)
	refuses(&c, id, withoutCheckpoint, "cannot resume", "--yes")
	c.State, err = store.LoadState()
	requireNoError(t, err)
	checkKeptMirror(t, &c, settles(&c, id, confirmed), "g2")
}

// Hard-won: 7a98e860d: an invalid final mirror could lead to target teardown.
func TestLifecycleInvalidPublishedMirrorRestartsRetainedWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_INVALID_SUSPEND_MIRROR_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(lifecycleTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "invalid-suspend-mirror").
			Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
			IsolatedStore(t.TempDir()))
		return
	}
	checkInvalidPublishedMirror(t, "")
}

// A close accepted from Error or Lost whose final mirror fails verification
// while its harness is still running: the recovery sees the live worker, so it
// starts nothing and the session runs again, without the failure it had.
func TestLifecycleInvalidPublishedMirrorOfAnErrorOrLostSessionWithALiveWorkerRunsAgain(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_INVALID_SUSPEND_MIRROR_FAILED_SOURCE"
	source := os.Getenv(child)
	if source == "" {
		name := targets.TestName(lifecycleTestsModule, t.Name())
		for _, source := range []core.SessionState{core.SessionStateError, core.SessionStateLost} {
			t.Run(string(source), func(t *testing.T) {
				runIsolatedChild(t, targets.NewIsolatedTest(name).
					Env(child, string(source)).
					Env("MJ_INSTANCE", "invalid-suspend-mirror-failed").
					Env("MJ_WORKER_BINARY", core.FakeWorkerDispatcher()).
					IsolatedStore(t.TempDir()))
			})
		}
		return
	}
	checkInvalidPublishedMirror(t, core.SessionState(source))
}

// source is Error or Lost when the close was accepted from that state, with
// the retained worker still alive; empty for a dead worker the rollback
// restarts.
func checkInvalidPublishedMirror(t *testing.T, source core.SessionState) {
	installIsolatedWriter(t)
	ctx := context.Background()
	data, set := os.LookupEnv("MJ_DATA_DIR")
	if !set {
		t.Fatal("MJ_DATA_DIR is not set")
	}
	origin, checkout := initManagedCloneWithOrigin(t, data, core.LatchRelaySession)
	controller, channels, _ := CloseCutControllerWith(t, ctx, core.SessionStateClosing, false)
	controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
	session := controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.TargetTemplateID = "local"
	session.Checkpoint = nil
	attachLocalManagedClone(session, checkout, origin)
	local, isLocal := session.Target.(core.TargetLocatorLocalBare)
	if !isLocal {
		t.Fatal("expected a local worker")
	}
	workerRoot := local.WorkerRoot
	requireNoError(t, os.MkdirAll(workerRoot, 0o777))
	PersistControllerFixture(&controller)
	marker := filepath.Join(workerRoot, "started")
	proxy := LatchRelayProxyCommand(filepath.Join(data, "relay"))
	liveness := fmt.Sprintf("if [ -e '%s' ]; then echo alive; else echo dead; fi", marker)
	if source != "" {
		backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
		requireNoError(t, err)
		launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
		requireNoError(t, err)
		launch.RunMode = core.WorkerRunModeHarness
		requireNoError(t, launch.Write(filepath.Join(workerRoot, "launch.json")))
		liveness = "echo alive"
		session := controller.State.Sessions.IndexMut(core.LatchRelaySession)
		session.State = source
		session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
		requireNoError(t, store.SaveLifecycleSession(session))
		// The intent keeps an Error or Lost row where it is and records it as
		// the source of the close that publishes Closing next.
		requireNoError(t, store.SaveSuspensionIntent(session, nil, &core.SuspendConsent{}))
		session.State = core.SessionStateClosing
		requireNoError(t, store.SaveLifecycleSession(session))
		stored, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if stored.StateBeforeClose() != source {
			t.Fatalf("the close was accepted from %v, want %v", stored.StateBeforeClose(), source)
		}
		controller.State.Sessions.Insert(core.LatchRelaySession, *stored)
	}
	dispatcher := core.FakeWorkerDispatcher()
	if source != "" {
		// Only the script-only dispatcher lets the script answer the
		// liveness probe the rollback makes.
		dispatcher = core.ScriptOnlyFakeDispatcher()
	}
	core.InstallFakeWorkerFrom(dispatcher, workerRoot, "hel", fmt.Sprintf(
		"case \"$1 $2\" in\n'worker liveness') %[3]s;;\n'worker build-id') echo '%[4]s';;\n'worker run') touch '%[1]s';;\n'worker proxy') %[2]s;;\n*) exit 1;;\nesac\n",
		marker, proxy, liveness, core.WorkerBuildStamp()))
	_, err := store.PublishTestGeneration(core.LatchRelaySession, 1, 0, "invalid", "{}", false)
	requireNoError(t, err)
	requireNoError(t, store.RecordSuspendGeneration(core.LatchRelaySession, 1, false))
	admission := store.SessionAdmission(core.LatchRelaySession)
	var childStopped atomic.Bool
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("a worker was started before the recovery")
	}
	_, err = controller.RecoverInterruptedCloseManaged(
		ctx,
		&admission,
		core.LatchRelaySession,
		newFenceFixtureExecutor(t, core.ProcessExecutor{}),
		&channels.Control,
		&core.SuspendConsent{},
		func(context.Context) error {
			childStopped.Store(true)
			return nil
		},
		SuspendSettlementSuspend,
	)
	if err == nil {
		t.Fatal("the recovery succeeded")
	}
	if !strings.Contains(alternateErrorText(err), "verification") {
		t.Fatalf("%v", alternateErrorText(err))
	}
	if childStopped.Load() {
		t.Fatal("verification failure must not cascade to owned children")
	}
	if source == "" {
		requireDetachedWorkerStarted(t, marker)
	} else if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatalf("a worker was already running, and the rollback started another: %s", alternateErrorText(err))
	}
	if got := controller.State.Sessions.Index(core.LatchRelaySession).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v", got)
	}
	if source != "" {
		durable, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		if durable.State != core.SessionStateRunning || durable.LastError != nil {
			t.Fatalf("durable state = %v, last error %v; want Running without one", durable.State, durable.LastError)
		}
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("the checkout went: %v", err)
	}
	if controller.State.Sessions.Index(core.LatchRelaySession).Target == nil {
		t.Fatal("the session lost its target")
	}
	shutdownLatchSessionManager(ctx, t, channels)
}

func TestLifecycleRecoversPublishedSuspendAndSealsNewerDestroyingGeneration(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fields, fieldsFile := lifecycleBFieldsFile(t)
	manifest := checkpoint.Manifest{
		Files:               []checkpoint.ManifestFile{fieldsFile},
		RepositoriesCovered: []string{"project"},
		PrimaryRepository:   nil,
		WorkerFieldsOrdinal: 0,
		Trigger:             "suspend",
		Git:                 core.GitCaptureBorrowed{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	for _, scenario := range []struct {
		id          string
		newer       bool
		missingFile bool
		direct      bool
		historyOnly bool
		lateDelete  bool
	}{
		{"borrowed", false, false, true, false, false},
		{"retained", false, false, true, false, false},
		{"skipped-primary", false, false, true, false, false},
		{"skipped-worktree", false, false, true, false, false},
		{"ssh-bare", false, false, true, false, false},
		{"recover-suspend-final", false, false, false, false, false},
		{"recover-suspend-newer", true, false, false, false, false},
		{"recover-suspend-missing-file", false, true, false, false, false},
		// Hard-won: 7a98e860d: uninterrupted suspend tore down an unverifiable mirror.
		{"direct-suspend-missing-file", false, true, true, false, false},
		{"direct-suspend-late-delete", false, false, true, false, true},
		{"raw-suspend-teardown", false, false, true, false, false},
		{"recover-history-only", false, false, false, true, false},
	} {
		id, newer, missingFile, direct, historyOnly, lateDelete := scenario.id, scenario.newer, scenario.missingFile, scenario.direct, scenario.historyOnly, scenario.lateDelete
		session := store.CheckpointTestSession(id)
		session.State = core.SessionStateClosing
		session.Target = nil
		archive := WriteNetworkCheckpointArchive(t.TempDir(), id, 7)
		archive.CreatedAt = "2000-01-01T00:00:00Z"
		session.Checkpoint = &archive
		if missingFile {
			session.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture(filepath.Join("/workers", id))}
		}
		rawCheckout := t.TempDir()
		if id == "retained" {
			rawCheckout = CommittedRepository(t)
			session.TargetTemplateID = "local"
		}
		if id == "ssh-bare" {
			session.TargetTemplateID = "ssh-bare"
		}
		requireNoError(t, os.WriteFile(filepath.Join(rawCheckout, "user-file"), []byte("keep me"), 0o666))
		session.ProjectDirectory = &rawCheckout
		state := core.NewStateState()
		state.Sessions.Insert(id, session)
		controller := Controller{Config: core.DefaultConfig(), State: state}
		controller.Config.Targets["local"] = core.TargetTemplateLocalBare{}
		controller.Config.Targets["ssh-bare"] = ResumeCompatibilityConfig().Targets["ssh-bare"]
		PersistControllerFixture(&controller)
		controller.State.EnvironmentOwners.Insert(id, id)
		directory := core.CurrentDataLayout().SessionMirrorBuildDir(id, "")
		requireNoError(t, os.MkdirAll(directory, 0o777))
		requireNoError(t, os.WriteFile(filepath.Join(directory, "fields.json"), fields, 0o666))
		scenarioManifest := manifest
		scenarioManifest.Files = slices.Clone(manifest.Files)
		scenarioManifest.RepositoriesCovered = slices.Clone(manifest.RepositoriesCovered)
		if historyOnly {
			// Older sessions can rely on the configured GitHub source.
			controller.Config.Bundles[session.BundleID] = core.ProjectBundle{
				PrimaryRepo:  "project",
				Repositories: []core.ProjectRepository{{ID: "project", Github: ctlStr("owner/project"), Destination: "project"}},
			}
			scenarioManifest.HistoryOnly = true
			scenarioManifest.RepositoriesCovered = []string{}
		} else {
			if id != "borrowed" {
				scenarioManifest.Git = core.GitCaptureCaptured{}
			}
			if id == "retained" {
				scenarioManifest.RetainedCheckouts = map[string]string{"project": rawCheckout}
			}
			for _, file := range MirrorGitParts(id, []string{"project"}) {
				if file.Path != "fields.json" {
					scenarioManifest.Files = append(scenarioManifest.Files, file)
				}
			}
			// A seal that skipped working state cannot replace an archive that held it.
			if skipped, ok := strings.CutPrefix(id, "skipped-"); ok {
				index := slices.IndexFunc(scenarioManifest.Files, func(file checkpoint.ManifestFile) bool { return file.Path == "git/project/metadata.json" })
				path := filepath.Join(directory, scenarioManifest.Files[index].Storage)
				metadata, err := os.ReadFile(path)
				requireNoError(t, err)
				from, to := `"working_state_skipped":false`, `"working_state_skipped":true`
				if skipped == "worktree" {
					from, to = `"worktrees":[]`, `"worktrees":[{"has_uncommitted_state":false,"relative_path":"tree","head":{"Detached":"abc"},"working_state":null,"working_state_skipped":true,"initialized_submodules":[],"index_gitlinks":[]}]`
				}
				metadata = bytes.Replace(metadata, []byte(from), []byte(to), 1)
				requireNoError(t, os.WriteFile(path, metadata, 0o666))
				scenarioManifest.Files[index] = wholeFileManifestEntry("git/project/metadata.json", scenarioManifest.Files[index].Storage, metadata)
			}
		}
		manifestJSON, err := core.SerdeJSON(scenarioManifest)
		requireNoError(t, err)
		empty := core.MaterializedSessionEmpty(id)
		requireNoError(t, store.SaveMaterializedSession(&empty))
		_, err = store.PublishTestGeneration(id, 1, 0, "first", string(manifestJSON), false)
		requireNoError(t, err)
		requireNoError(t, store.RecordSuspendGeneration(id, 1, historyOnly))
		if missingFile {
			requireNoError(t, os.Remove(filepath.Join(directory, "fields.json")))
		}
		if newer {
			controller.State.Sessions.GetMut(id).State = core.SessionStateDestroying
			requireNoError(t, store.SaveLifecycleSession(controller.State.Sessions.Index(id)))
			_, err = store.PublishTestGeneration(id, 2, 1, "second", string(manifestJSON), true)
			requireNoError(t, err)
		}
		if !missingFile {
			mirror, err := store.LoadPublishedGeneration(id)
			requireNoError(t, err)
			if mirror == nil {
				t.Fatalf("%s: no generation is published", id)
			}
			_, err = verifyPublishedSuspendMirror(id, controller.State.Sessions.Index(id), &controller.Config, mirror, historyOnly, acceptedSuspendMirror, core.ProcessExecutor{})
			requireNoError(t, err)
			if historyOnly {
				if _, err := verifyPublishedSuspendMirror(id, controller.State.Sessions.Index(id), &controller.Config, mirror, false, acceptedSuspendMirror, core.ProcessExecutor{}); err == nil {
					t.Fatalf("%s: a full suspend must reject a history-only generation", id)
				}
			}
		}
		admission := store.SessionAdmission(id)
		var recoveryErr error
		if direct {
			_, recoveryErr = store.RunAdmitted(ctx, &admission, id, func(ctx context.Context) (bool, error) {
				guard, err := manager.Control.HoldLiveSync(ctx, id)
				if err != nil {
					return false, err
				}
				defer guard.Release()
				if _, err := controller.verifySuspendGeneration(id, 1, core.ProcessExecutor{}); err != nil {
					return false, err
				}
				if lateDelete {
					if err := os.Remove(filepath.Join(directory, "fields.json")); err != nil {
						return false, err
					}
				}
				return controller.destroyAfterVerifiedGeneration(ctx, id, 1, core.ProcessExecutor{}, SuspendSettlementSuspend, guard)
			})
		} else {
			var beforeClose BeforeClose
			if missingFile {
				beforeClose = func(context.Context) error { return errors.New("unverified mirror entered teardown") }
			}
			_, recoveryErr = controller.RecoverInterruptedCloseManaged(
				ctx,
				&admission,
				id,
				core.ProcessExecutor{},
				&manager.Control,
				&core.SuspendConsent{},
				beforeClose,
				SuspendSettlementSuspend,
			)
		}
		if missingFile || lateDelete {
			if recoveryErr == nil {
				t.Fatalf("%s: the recovery of an invalid mirror succeeded", id)
			}
			if !strings.Contains(alternateErrorText(recoveryErr), "verification") {
				t.Fatalf("%s: %v", id, alternateErrorText(recoveryErr))
			}
			mirror, err := store.LoadPublishedGeneration(id)
			requireNoError(t, err)
			if mirror == nil {
				t.Fatalf("%s: no generation is published", id)
			}
			if mirror.Generation != 1 {
				t.Fatalf("%s: generation = %d", id, mirror.Generation)
			}
			if mirror.IsSealed {
				t.Fatalf("%s: invalid mirror was sealed", id)
			}
			if controller.State.Sessions.Index(id).State == core.SessionStateStopped {
				t.Fatalf("%s: the session was stopped", id)
			}
			if lateDelete && controller.State.Sessions.Index(id).State != core.SessionStateClosing {
				t.Fatalf("%s: state = %v", id, controller.State.Sessions.Index(id).State)
			}
			if _, err := os.Stat(filepath.Join(rawCheckout, "user-file")); err != nil {
				t.Fatalf("%s: the user's file went: %v", id, err)
			}
			continue
		}
		requireNoError(t, recoveryErr)
		contents, err := os.ReadFile(filepath.Join(rawCheckout, "user-file"))
		requireNoError(t, err)
		if string(contents) != "keep me" {
			t.Fatalf("%s: user-file = %q", id, contents)
		}
		mirror, err := store.LoadPublishedGeneration(id)
		requireNoError(t, err)
		if mirror == nil {
			t.Fatalf("%s: no generation is published", id)
		}
		wantGeneration := int64(1)
		if newer {
			wantGeneration = 2
		}
		if mirror.Generation != wantGeneration {
			t.Fatalf("%s: generation = %d, want %d", id, mirror.Generation, wantGeneration)
		}
		if !mirror.IsSealed {
			t.Fatalf("%s: the mirror is not sealed", id)
		}
		if got := controller.State.Sessions.Index(id).State; got != core.SessionStateStopped {
			t.Fatalf("%s: state = %v", id, got)
		}
		stopped, err := store.ReadDurableSessionRecord(id)
		requireNoError(t, err)
		checkRecoveryRetirement(t, &controller, stopped)
		// A full seal keeps the archive unless it is a fresh portable capture.
		if kept := id == "borrowed" || id == "retained" || strings.HasPrefix(id, "skipped-"); (stopped.Checkpoint != nil) != kept {
			t.Fatalf("%s: archive after the seal = %+v, want kept %v", id, stopped.Checkpoint, kept)
		}
		generation, err := store.LoadSuspendGeneration(id)
		requireNoError(t, err)
		if generation != nil {
			t.Fatalf("%s: suspend generation = %+v", id, generation)
		}
	}
	shutdownLatchSessionManager(ctx, t, manager)
}

func TestInterruptedCloseTerminatedEc2(t *testing.T) {
	for _, name := range []string{
		"live", "matching", "history-pin-full-mirror", "newer", "old-zero", "archive", "history", "full-with-consent", "before-failure",
		"missing", "unpublished-intent", "corrupt", "partial", "no-projection", "mismatch",
		"conversation-only-over-legacy", "damaged-over-legacy", "retained-over-legacy", "partial-over-legacy", "older-than-legacy", "broken-legacy",
		"raw-lost", "raw-pinned", "raw-copy-missing", "raw-copy-pinned-missing", "raw-copy-local", "raw-copy-network", "without", "cancelled", "local-delta",
	} {
		t.Run(name, func(t *testing.T) {
			if !inIsolatedStore(t) {
				return
			}
			installIsolatedWriter(t)
			s := terminatedEc2ParkSession(t, core.SessionStateClosing)
			id := s.ID
			rawHistory := strings.HasPrefix(name, "raw-copy-")
			missingOrigin := name == "raw-copy-pinned-missing" || name == "raw-copy-missing" || name == "raw-copy-local"
			raw := name == "raw-lost" || name == "raw-pinned"
			if raw || rawHistory {
				workspace := "/lost/checkout"
				s.Target = core.TargetLocatorSshBare{Host: "host", Workspace: workspace, WorkerID: &id}
				s.TargetRuntime.Kind = core.LocatorKindName(s.Target)
				s.TargetTemplateID = "spot-raw"
				s.ProjectDirectory = &workspace
				if rawHistory {
					path := CommittedRepository(t)
					s.Project = acceptedRawSession(t, path).Project
					if name == "raw-copy-local" {
						s.Project.NetworkSources = map[string]core.NetworkGitSource{"project": {FetchURL: path}}
					} else if name == "raw-copy-network" {
						s.Project.NetworkSources = map[string]core.NetworkGitSource{"project": {FetchURL: FixtureFetchURL}}
					}
					requireNoError(t, store.SaveSession(&s))
				}
			}
			badPin := name == "unpublished-intent" || name == "corrupt"
			fallback := name == "conversation-only-over-legacy" || name == "damaged-over-legacy" || name == "retained-over-legacy" || name == "partial-over-legacy" || name == "older-than-legacy"
			config := core.DefaultConfig()
			if name == "local-delta" {
				repo := purgeOriginDeltaRepository()
				repo.Metadata.Origin = "/local/origin"
				repo.Metadata.OriginDelta.OriginURL = &repo.Metadata.Origin
				archive := writeCheckpointArchive(t.TempDir(), id, 7, []checkpoint.RepositorySnapshot{repo}, nil)
				archive.CreatedAt = "2099-01-01T00:00:00Z"
				s.Checkpoint = &archive
				requireNoError(t, store.SaveSession(&s))
			} else if name == "archive" || name == "before-failure" || name == "matching" || name == "history-pin-full-mirror" || raw || badPin || fallback || name == "broken-legacy" {
				repos := []checkpoint.RepositorySnapshot{NetworkCheckpointRepository(id)}
				if name == "partial-over-legacy" {
					bundle := store.LocalBundle("/project")
					second := bundle.Repositories[0]
					second.ID, second.Destination = "second", "second"
					bundle.Repositories = append(bundle.Repositories, second)
					config.Bundles[s.BundleID] = bundle
					extra := NetworkCheckpointRepository(id)
					extra.Metadata.ID, extra.Metadata.RelativeDestination = second.ID, second.Destination
					repos = append(repos, extra)
				}
				archive := writeCheckpointArchive(t.TempDir(), id, 7, repos, nil)
				archive.CreatedAt = "2020-01-01T00:00:00Z"
				if name == "older-than-legacy" {
					archive.CreatedAt = "2099-01-01T00:00:00Z"
				}
				if name == "broken-legacy" {
					requireNoError(t, os.Remove(archive.ArchivePath))
				}
				s.Checkpoint = &archive
				requireNoError(t, store.SaveSession(&s))
			}
			// Reproduce older records and interrupted writes outside the normal store API.
			editFixture := func(query, sessionID string) {
				t.Helper()
				db, err := store.OpenConnection(store.DatabasePath())
				requireNoError(t, err)
				defer db.Close()
				_, err = db.Exec(query, sessionID)
				requireNoError(t, err)
			}
			const childID = "0123456789abcdef0123456789abcdef"
			var before BeforeClose
			if name == "live" {
				s.State = core.SessionStateRunning
				requireNoError(t, store.SaveSession(&s))
				child := store.CheckpointTestSession(childID)
				target := s.Target.(core.TargetLocatorSshPodman)
				target.BorrowedFrom = &id
				child.Target, child.TargetRuntime, child.TargetTemplateID = target, s.TargetRuntime, s.TargetTemplateID
				relation := failedSubagentRelation(child.ID)
				relation.ParentSessionID = id
				requireNoError(t, store.SaveSubagentSession(&child, &relation))
				s.State = core.SessionStateClosing
				requireNoError(t, store.SaveSession(&s))
				editFixture("UPDATE environment_workers SET runtime_json=NULL WHERE worker_session_id=?", child.ID)
			}
			empty := core.MaterializedSessionEmpty(id)
			requireNoError(t, store.SaveMaterializedSession(&empty))
			without := name == "without" || name == "cancelled"
			mirror := !without && name != "archive" && name != "missing"
			if mirror {
				fields, file := lifecycleBFieldsFile(t)
				repos := []string{"project"}
				historyMirror := rawHistory || name == "history" || name == "conversation-only-over-legacy" || name == "mismatch"
				retained := map[string]string{}
				if raw || name == "retained-over-legacy" {
					retained["project"] = "/lost/checkout"
				}
				if name == "partial" || historyMirror || len(retained) > 0 {
					repos = []string{}
				}
				files := []checkpoint.ManifestFile{file}
				for _, part := range MirrorGitParts(id, repos) {
					if part.Path != "fields.json" {
						files = append(files, part)
					}
				}
				path := filepath.Join(core.CurrentDataLayout().SessionMirrorBuildDir(id, ""), "fields.json")
				requireNoError(t, os.WriteFile(path, fields, 0o600))
				var capture core.GitCapture = core.GitCaptureBorrowed{}
				if name == "matching" || name == "newer" {
					capture = core.GitCaptureCaptured{}
				}
				data, err := core.SerdeJSON(checkpoint.Manifest{HistoryOnly: historyMirror, Files: files, RepositoriesCovered: repos, Trigger: "suspend", Git: capture, GitOrdinals: map[string]uint64{}, RetainedCheckouts: retained, GitNotices: []string{}})
				requireNoError(t, err)
				_, err = store.PublishTestGeneration(id, 1, 0, "first", string(data), false)
				requireNoError(t, err)
				if name == "corrupt" || name == "damaged-over-legacy" {
					requireNoError(t, os.Remove(path))
				}
			}
			if name == "raw-copy-local" || name == "raw-copy-pinned-missing" {
				requireNoError(t, store.RecordSuspendGeneration(id, 1, true))
			}
			if name == "matching" || name == "newer" || badPin || name == "raw-pinned" {
				requireNoError(t, store.RecordSuspendGeneration(id, 1, false))
			}
			switch name {
			case "old-zero":
				editFixture("INSERT INTO session_suspend_generations (session_id,generation) VALUES (?,0)", id)
			case "unpublished-intent":
				editFixture("DELETE FROM session_mirrors WHERE session_id=?", id)
			case "no-projection":
				editFixture("DELETE FROM materialized_sessions WHERE session_id=?", id)
			}
			if name == "newer" {
				data, err := os.ReadFile(filepath.Join(core.CurrentDataLayout().SessionMirrorBuildDir(id, "first"), "manifest.json"))
				requireNoError(t, err)
				_, err = store.PublishTestGeneration(id, 2, 1, "second", string(data), true)
				requireNoError(t, err)
			}
			state, err := store.LoadState()
			requireNoError(t, err)
			c := Controller{Config: config, State: state}
			executor := failingExecutor{}
			if name == "raw-pinned" {
				current, err := store.LoadPublishedGeneration(id)
				requireNoError(t, err)
				// A nil executor makes any attempt to probe the lost checkout fail the test.
				_, err = verifyPublishedSuspendMirror(id, &s, &c.Config, current, false, acceptedSuspendMirror, nil)
				var refusal core.Refusal
				if !errors.As(err, &refusal) {
					t.Fatalf("expected portable checkout refusal, got %v", err)
				}
			}
			if rawHistory {
				_, err := c.SuspendPreflight(id, true, false, true, executor)
				if missingOrigin && !errors.Is(err, errHistoryOnlyOrigin) || !missingOrigin && err != nil {
					t.Fatalf("history-only dry run after host loss: %v", err)
				}
			}
			pre, err := c.SuspendPreflight(id, false, true, false, executor)
			requireNoError(t, err)
			pending := name == "missing" || name == "partial" || raw || missingOrigin || name == "no-projection"
			if rawHistory || name == "history" || name == "mismatch" {
				if pre.ExistingCheckpoint != nil && pre.ExistingCheckpoint.Verified {
					t.Fatal("history-only mirror counted as a workspace checkpoint")
				}
				_, err := c.verifyExistingCheckpointForWithoutCheckpoint(id, false, executor)
				var refusal core.Refusal
				if !errors.As(err, &refusal) || !refusal.IsFinal() {
					t.Fatalf("expected refusal without --yes, got %v", err)
				}
				_, err = c.verifyExistingCheckpointForWithoutCheckpoint(id, true, executor)
				requireNoError(t, err)
			} else if pending || without {
				if pre.ExistingCheckpoint != nil && (!raw || pre.ExistingCheckpoint.Verified) {
					t.Fatalf("unexpected copy %+v", pre.ExistingCheckpoint)
				}
			} else if mirror {
				pub, err := store.LoadPublishedGeneration(id)
				requireNoError(t, err)
				var wantTime string
				if fallback || badPin {
					wantTime = s.Checkpoint.CreatedAt
				} else {
					wantTime = pub.PublishedAt
					if name == "local-delta" {
						cand, err := archiveRestoreCandidate(t.Context(), &s, &c.Config, s.Checkpoint)
						requireNoError(t, err)
						published, err := chronoRFC3339Error("mirror time", pub.PublishedAt)
						requireNoError(t, err)
						if len(cand.missing) != 0 || !cand.time.After(published) {
							t.Fatal("fixture needs a newer complete local-origin archive")
						}
					}
				}
				if summary := pre.ExistingCheckpoint; summary == nil || !summary.Verified || summary.AgeSeconds == nil || *summary.CreatedAt != wantTime {
					t.Fatalf("summary %+v", summary)
				}
				if name == "live" {
					c.State.Sessions.IndexMut(id).Checkpoint = &core.CheckpointMetadata{}
					pre, err = c.SuspendPreflight(id, false, true, false, executor)
					requireNoError(t, err)
					if pre.ExistingCheckpoint == nil || !pre.ExistingCheckpoint.Verified {
						t.Fatal("corrupt archive masked mirror")
					}
					c.State.Sessions.IndexMut(id).Checkpoint = nil
				}
			}
			ctx := t.Context()
			manager, err := sessionruntime.SpawnSessionManager(ctx)
			requireNoError(t, err)
			admission := store.SessionAdmission(id)
			if name == "cancelled" {
				requireNoError(t, store.RecordClosingCancelRequested(&s))
				cancelled, err := store.LoadClosingCancelRequested(id)
				requireNoError(t, err)
				if !cancelled {
					t.Fatal("cancellation not recorded")
				}
			}
			pending = pending || name == "mismatch" || badPin
			called := false
			beforeFailure := errors.New("child failed to suspend")
			if (pending && !rawHistory) || name == "before-failure" {
				before = func(context.Context) error { called = true; return beforeFailure }
			}
			if name == "live" {
				before = func(ctx context.Context) error {
					return store.WorkerTestScope(ctx, childID, func(ctx context.Context) error {
						return stopBorrower(ctx, childID, &c.Config, executor)
					})
				}
			}
			if name == "history-pin-full-mirror" {
				requireNoError(t, store.RecordSuspendGeneration(id, 1, true))
				record := c.State.Sessions.GetMut(id)
				record.State = core.SessionStateDestroying
				requireNoError(t, store.SaveLifecycleSession(record))
			}
			deferred, err := c.RecoverInterruptedCloseManaged(ctx, &admission, id, executor, &manager.Control, &core.SuspendConsent{HistoryOnly: rawHistory || name == "history" || name == "full-with-consent", WithoutCheckpoint: without, ConfirmNoCheckpoint: without}, before, SuspendSettlementSuspend)
			if name == "history-pin-full-mirror" {
				refusal, ok := core.RefusalOf(err)
				if !ok || !refusal.IsFinal() {
					t.Fatalf("no public recovery offer: %v", err)
				}
				requireRecoveryAdvice(t, id, refusal.Message())
				for _, want := range []string{"mj suspend --session " + id + " --without-checkpoint", "mj destroy --session " + id} {
					if !strings.Contains(refusal.Message(), want) {
						t.Fatalf("recovery instructions %q lack %q", refusal.Message(), want)
					}
				}
				admission = store.SessionAdmission(id)
				deferred, err = c.RecoverInterruptedCloseManaged(ctx, &admission, id, executor, &manager.Control, &core.SuspendConsent{WithoutCheckpoint: true}, nil, SuspendSettlementSuspend)
			}
			got := c.State.Sessions.Index(id)
			if missingOrigin {
				record, readErr := store.ReadDurableSessionRecord(id)
				requireNoError(t, readErr)
				if record.State != core.SessionStateClosing || record.Target == nil {
					_, resumeErr := planRawHistoryOnlyMirror(record, &c.Config, executor)
					t.Fatalf("history-only without recorded origin: persisted state %v target %v, Suspend error %v, Resume planning error %v", record.State, record.Target, err, resumeErr)
				}
				if !errors.Is(err, errHistoryOnlyOrigin) || strings.Contains(alternateErrorText(err), "Restore the checkout") {
					t.Fatalf("want missing origin without advice to restore a terminated host: %s", alternateErrorText(err))
				}
				if refusal, ok := core.RefusalOf(err); !ok || !strings.Contains(refusal.Message(), "no recorded network origin") {
					t.Fatalf("expected a missing origin refusal, got %v", err)
				}
				pub, readErr := store.LoadPublishedGeneration(id)
				requireNoError(t, readErr)
				if pub == nil || pub.Generation != 1 {
					t.Fatal("lost published recovery mirror")
				}
				// Existing copies must still give Resume a localized refusal
				// when portable selection filters the mirror before planning.
				selection, readErr := selectRestoreSource(record, &c.Config, restoreScopeFullRestore, nil)
				requireNoError(t, readErr)
				_, resumeErr := selection.intoSource()
				if reason, ok := core.RefusalOf(resumeErr); !ok || !reason.Equal(lostHistoryOnlyCheckoutRefusal()) {
					t.Fatalf("Resume lost its origin refusal: %v", resumeErr)
				}
				if name == "raw-copy-missing" {
					// A temporary archive read failure must keep Restart retryable.
					archiveDirectory := t.TempDir()
					unreadable := WriteCheckpointGateArchive(archiveDirectory, id, 3)
					unreadable.ArchivePath = filepath.Join(archiveDirectory, "unreadable.tar")
					recordWithArchive := *record
					recordWithArchive.Checkpoint = &unreadable
					selectionWithArchive, readErr := selectRestoreSource(&recordWithArchive, &c.Config, restoreScopeFullRestore, nil)
					requireNoError(t, readErr)
					if failures := selectionWithArchive.Failures; len(failures) != 2 || failures.historyOnlyOriginFailure() == nil {
						t.Fatalf("want archive and missing-origin failures, got %s", failures.text())
					}
					requireVerificationRefusal(t, selectionWithArchive)
				}
			}
			if name == "before-failure" || name == "mismatch" {
				intent, loadErr := store.LoadSuspendGeneration(id)
				requireNoError(t, loadErr)
				if intent != nil {
					t.Fatal("generation recorded before successful child suspension")
				}
				if name == "before-failure" {
					pendingRecord, loadErr := store.ReadDurableSessionRecord(id)
					requireNoError(t, loadErr)
					if pendingRecord.Checkpoint == nil || pendingRecord.PublishedMirror == nil {
						t.Fatal("beforeClose failure lost a recovery copy")
					}
					if !called || !errors.Is(err, beforeFailure) || got.State != core.SessionStateClosing {
						t.Fatalf("beforeClose called %v, state %v, error %v", called, got.State, err)
					}
					admission = store.SessionAdmission(id)
					deferred, err = c.RecoverInterruptedCloseManaged(ctx, &admission, id, executor, &manager.Control, &core.SuspendConsent{}, nil, SuspendSettlementSuspend)
					got = c.State.Sessions.Index(id)
				}
			}
			if pending {
				var refusal core.Refusal
				if called || !errors.As(err, &refusal) || !refusal.IsFinal() {
					t.Fatalf("beforeClose called %v, expected final refusal, got %v", called, err)
				}
				requireRecoveryAdvice(t, id, refusal.Message())
				for _, want := range []string{"mj suspend --session " + id + " --without-checkpoint", "--yes", "Work without a verified copy may be lost", "mj destroy --session " + id} {
					if !strings.Contains(refusal.Message(), want) {
						t.Fatalf("recovery instructions %q lack %q", refusal.Message(), want)
					}
				}
				if err == nil || !hasLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonSuspendPending) || got.State != core.SessionStateClosing {
					t.Fatalf("state %v error %v", got.State, err)
				}
				return
			}
			requireNoError(t, err)
			if deferred || got.State != core.SessionStateStopped || got.Target != nil || got.LastError != nil {
				t.Fatalf("deferred %v state %v target %v error %v", deferred, got.State, got.Target, got.LastError)
			}
			intent, err := store.LoadSuspendGeneration(id)
			requireNoError(t, err)
			if intent != nil {
				t.Fatal("generation intent remains")
			}
			reloaded, err := store.ReadDurableSessionRecord(id)
			requireNoError(t, err)
			if reloaded == nil || reloaded.State != core.SessionStateStopped || reloaded.Target != nil || reloaded.LastError != nil {
				t.Fatalf("unexpected persisted session %+v", reloaded)
			}
			checkRecoveryRetirement(t, &c, reloaded)
			selected, err := selectRestoreSource(reloaded, &c.Config, restoreScopeFullRestore, nil)
			requireNoError(t, err)
			if fallback || name == "archive" {
				requireLegacyArchiveSource(t, selected)
				if fallback {
					checkKeptMirror(t, &c, reloaded, "first")
				}
				if !reflect.DeepEqual(reloaded.Checkpoint, s.Checkpoint) {
					t.Fatal("lost archive")
				}
			} else if mirror {
				source, ok := selected.Source.(restoreSourceMirror)
				if !ok {
					t.Fatalf("expected mirror, got %T: %v", selected.Source, selected.Failures)
				}
				pinned := name == "matching" || name == "newer"
				// A pinned seal of a fresh portable capture retires the archive.
				want := s.Checkpoint
				if name == "matching" || name == "newer" {
					want = nil
				}
				if !reflect.DeepEqual(reloaded.Checkpoint, want) {
					t.Errorf("archive after the close = %+v, want %+v", reloaded.Checkpoint, want)
				}
				notice, show := mirrorRestoreNotice(&source.value)
				if source.value.IsSealed != pinned || show == pinned || show && !strings.Contains(notice.English(), source.value.PublishedAt) {
					t.Fatalf("pinned %v, sealed %v, notice %v %v", pinned, source.value.IsSealed, show, notice)
				}
			}
		})
	}
}

func TestTerminatedEc2LegacyBorrowerRetainsRuntimeOnStop(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	owner := terminatedEc2ParkSession(t, core.SessionStateRunning)
	const childID = "0123456789abcdef0123456789abcdef"
	child := store.CheckpointTestSession(childID)
	target := owner.Target.(core.TargetLocatorSshPodman)
	target.BorrowedFrom = &owner.ID
	child.Target, child.TargetRuntime, child.TargetTemplateID = target, owner.TargetRuntime, owner.TargetTemplateID
	child.State = core.SessionStateClosing
	relation := failedSubagentRelation(child.ID)
	relation.ParentSessionID = owner.ID
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	repo := purgeOriginDeltaRepository()
	repo.Metadata.Origin = "/local/origin"
	repo.Metadata.OriginDelta.OriginURL = &repo.Metadata.Origin
	archive := writeCheckpointArchive(t.TempDir(), childID, 7, []checkpoint.RepositorySnapshot{repo}, nil)
	archive.CreatedAt = "2099-01-01T00:00:00Z"
	child.Checkpoint = &archive
	requireNoError(t, store.SaveSession(&child))
	db, err := store.OpenConnection(store.DatabasePath())
	requireNoError(t, err)
	_, err = db.Exec("UPDATE sessions SET target_runtime_json=NULL WHERE session_id=?", childID)
	requireNoError(t, err)
	_, err = db.Exec("UPDATE environment_workers SET runtime_json=NULL WHERE worker_session_id=?", childID)
	requireNoError(t, err)
	requireNoError(t, db.Close())

	empty := core.MaterializedSessionEmpty(childID)
	requireNoError(t, store.SaveMaterializedSession(&empty))
	fields, file := lifecycleBFieldsFile(t)
	files := []checkpoint.ManifestFile{file}
	for _, part := range MirrorGitParts(childID, []string{"project"}) {
		if part.Path != "fields.json" {
			files = append(files, part)
		}
	}
	path := filepath.Join(core.CurrentDataLayout().SessionMirrorBuildDir(childID, ""), "fields.json")
	requireNoError(t, os.WriteFile(path, fields, 0o600))
	data, err := core.SerdeJSON(checkpoint.Manifest{Files: files, RepositoriesCovered: []string{"project"}, Trigger: "suspend", Git: core.GitCaptureBorrowed{}, GitOrdinals: map[string]uint64{}, RetainedCheckouts: map[string]string{}, GitNotices: []string{}})
	requireNoError(t, err)
	_, err = store.PublishTestGeneration(childID, 1, 0, "first", string(data), false)
	requireNoError(t, err)

	state, err := store.LoadState()
	requireNoError(t, err)
	c := Controller{Config: core.DefaultConfig(), State: state}
	ctx := t.Context()
	manager, err := sessionruntime.SpawnSessionManager(ctx)
	requireNoError(t, err)
	admission := store.SessionAdmission(childID)
	deferred, err := c.RecoverInterruptedCloseManaged(ctx, &admission, childID, failingExecutor{}, &manager.Control, &core.SuspendConsent{}, nil, SuspendSettlementSuspend)
	requireNoError(t, err)
	if deferred {
		t.Fatal("legacy borrower close deferred on terminated EC2 host")
	}
	reloaded, err := store.ReadDurableSessionRecord(childID)
	requireNoError(t, err)
	if reloaded == nil || reloaded.State != core.SessionStateStopped || reloaded.Target != nil || reloaded.TargetRuntime == nil {
		t.Fatalf("unexpected stopped legacy borrower %+v", reloaded)
	}
	selected, err := selectRestoreSource(reloaded, &c.Config, restoreScopeFullRestore, nil)
	requireNoError(t, err)
	if _, ok := selected.Source.(restoreSourceMirror); !ok {
		t.Fatalf("expected portable mirror after reload, got %T: %v", selected.Source, selected.Failures)
	}
}
func TestSuspendParkedBorrowerAfterBothEnvironmentsReclaimed(t *testing.T) {
	if !subagentParkInChild(t, parkInContainer) {
		return
	}
	installIsolatedWriter(t)
	owner := terminatedEc2ParkSession(t, core.SessionStateRunning)
	const childID = "0123456789abcdef0123456789abcdef"
	child := store.CheckpointTestSession(childID)
	target := owner.Target.(core.TargetLocatorSshPodman)
	target.BorrowedFrom = &owner.ID
	child.Target, child.TargetRuntime, child.TargetTemplateID = target, owner.TargetRuntime, owner.TargetTemplateID
	child.State = core.SessionStateParked
	relation := failedSubagentRelation(child.ID)
	relation.ParentSessionID = owner.ID
	requireNoError(t, store.SaveSubagentSession(&child, &relation))
	reclaim := func() {
		env, err := store.SessionEnvironment(owner.ID)
		requireNoError(t, err)
		_, _, err = store.BeginEnvironmentRetirement(env.ID)
		requireNoError(t, err)
		requireNoError(t, store.FinishEnvironmentRetirement(env.ID))
	}
	reclaim()
	moved := owner.Target.(core.TargetLocatorSshPodman)
	moved.Host = "new-host"
	owner.Target = moved
	owner.State = core.SessionStateStopped
	requireNoError(t, store.SaveSession(&owner))
	reclaim()
	requireNoError(t, store.SaveSuspensionIntentWithOrigins(&child, nil, nil, nil, false, nil, core.CloseKindSuspend))
	c := loadedParkController(t)
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	requireNoError(t, err)
	admission := store.SessionAdmission(childID)
	executor := newWakeTarget(t)
	deferred, err := c.SuspendSubagentControlledReserved(t.Context(), &admission, childID, executor, &manager.Control, nil, nil, core.CloseKindSuspend)
	requireNoError(t, err)
	stopped, err := store.ReadDurableSessionRecord(childID)
	requireNoError(t, err)
	if deferred || stopped == nil || stopped.State != core.SessionStateStopped || stopped.Target != nil {
		t.Fatalf("deferred=%v, borrower=%+v", deferred, stopped)
	}
	if calls := executor.recordedPurposes(); len(calls) != 0 {
		t.Fatalf("unexpected commands: %v", calls)
	}
}

func checkRecoveryRetirement(t *testing.T, c *Controller, durable *core.SessionRecord) {
	t.Helper()
	record := c.State.Sessions.GetShared(durable.ID)
	if !reflect.DeepEqual(record.Checkpoint, durable.Checkpoint) || durable.PublishedMirror == nil && (record.PublishedMirror != nil || record.PublishedMirrorAtMs != nil) {
		t.Errorf("%s: controller recovery copies differ from committed retirement", durable.ID)
	}
}

func checkKeptMirror(t *testing.T, c *Controller, record *core.SessionRecord, build string) {
	t.Helper()
	current := c.State.Sessions.GetShared(record.ID)
	if record.PublishedMirror == nil || record.PublishedMirror.BuildDir != build ||
		!reflect.DeepEqual(current.PublishedMirror, record.PublishedMirror) ||
		!reflect.DeepEqual(current.PublishedMirrorAtMs, record.PublishedMirrorAtMs) {
		t.Fatalf("expected mirror %s, durable=%+v controller=%+v", build, record.PublishedMirror, current.PublishedMirror)
	}
	_, err := os.Stat(filepath.Join(core.CurrentDataLayout().SessionMirrorBuildDir(record.ID, build), "manifest.json"))
	requireNoError(t, err)
}

func TestHistoryOnlySealRetiresArchive(t *testing.T) {
	if !inIsolatedStore(t) {
		return
	}
	installIsolatedWriter(t)
	s := store.CheckpointTestSession("history-export")
	archive := WriteNetworkCheckpointArchive(t.TempDir(), s.ID, 7)
	archive.CreatedAt = "2000-01-01T00:00:00Z"
	s.Checkpoint = &archive
	s.State = core.SessionStateClosing
	requireNoError(t, store.SaveSession(&s))
	state, err := store.LoadState()
	requireNoError(t, err)
	c := Controller{Config: core.DefaultConfig(), State: state}
	publishHistoryMirror(t, s.ID, 1, true)
	requireNoError(t, store.RecordSuspendGeneration(s.ID, 1, true))
	s.State = core.SessionStateStopped
	requireNoError(t, store.RecoveryRetirement{Archive: &archive, OnCommit: c.recoveryRetired}.SaveSelectedClose(&s, true, core.CloseKindSuspend))
	stopped, err := store.ReadDurableSessionRecord(s.ID)
	requireNoError(t, err)
	checkRecoveryRetirement(t, &c, stopped)
	if stopped.Checkpoint != nil || stopped.PublishedMirror == nil || !stopped.PublishedMirror.IsSealed || !reflect.DeepEqual(stopped.LatestRecoveryCopyAtMs(), stopped.PublishedMirrorAtMs) {
		t.Fatal("a history-only seal should replace the archive with its sealed mirror")
	}
}
