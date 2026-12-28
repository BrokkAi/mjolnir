//go:build unix

// Port of the inline test module `admission_tests` of
// mj-daemon/src/daemon/session_move.rs (`#[cfg(all(test, unix))]`).
//
// A stub of a unit that has not landed yet makes a test skip with the stub's
// name: a stub reached on the test's own goroutine is caught by
// skipWhenUnported, and one reached inside a task (a blocking read, a
// lifecycle's work) arrives as an error whose text names the stub, which
// admissionSkipIfUnported turns into the same skip.

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// admissionTestModule is `module_path!()` of the Rust module.
const admissionTestModule = "mj_daemon::daemon::session_move::admission_tests"

// admissionBound is `BOUND`.
const admissionBound = 5 * time.Second

// admissionMetadata is `metadata`.
func admissionMetadata() client.DaemonMetadata {
	return client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             1,
		Address:         netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0),
		Token:           "right-token",
		StartedAt:       "now",
		BuildVersion:    "test",
		InstanceID:      "",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
}

// admissionOutcome is `outcome`.
func admissionOutcome(status string) core.MoveOutcome {
	return core.MoveOutcome{
		OperationID:      "move-operation",
		SessionID:        "moving-session",
		ProfileID:        "",
		TargetTemplateID: "",
		Outcome:          status,
		Error:            nil,
		PublicError:      nil,
		Recovery:         nil,
	}
}

// admissionRuntimeLoadingTheStore is `RuntimeState::new_with_controller_loader`
// over a remote manager, with `Controller::load` as the loader; the caller
// shuts the worker upgrade coordinator down.
func admissionRuntimeLoadingTheStore(t *testing.T) (*RuntimeState, *WorkerUpgradeCoordinator) {
	t.Helper()
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	admissionUnwrap(t, err)
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	loaded, err := controller.ControllerLoad()
	admissionUnwrap(t, err)
	return runtimeStateNewWithControllerLoader(remote.Control, loaded, recovery, upgrades.Observer(), nil, controller.ControllerLoad), upgrades
}

// admissionMoveSelection is the selection the preparation tests share.
func admissionMoveSelection(sessionID string) core.MoveSelection {
	profile := "other"
	target := "local"
	return core.MoveSelection{
		SessionID:        sessionID,
		ProfileID:        &profile,
		TargetTemplateID: &target,

		OracleChoice:            nil,
		Subagents:               &core.SubagentPolicy{Mode: core.SubagentPolicyNone},
		Consent:                 core.SuspendConsent{},
		SkipKeepPaths:           []string{},
		ClearResourceAllocation: true,
		AdditionalMounts:        nil,
		ResourceAllocation:      nil,
	}
}

// admissionProfiles writes the `codex` and `other` profile homes under root
// into config.
func admissionProfiles(t *testing.T, config *core.Config, root string) {
	t.Helper()
	for _, id := range []string{"codex", "other"} {
		home := filepath.Join(root, id)
		if err := os.MkdirAll(home, 0o777); err != nil {
			t.Fatal(err)
		}
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindCodex, home)
		admissionUnwrap(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte("{}"), 0o600))
	}
}

// Hard-won: 03034132f: a client-controlled in-place flag could skip capacity admission.
func TestForgedMoveEnvironmentDecisionIsRefused(t *testing.T) {
	skipWhenUnported(t, func() {
		if validatePreparedMoveEnvironment(true, false) == nil {
			t.Fatal("a prepared in-place decision the durable one does not make must be refused")
		}
		if validatePreparedMoveEnvironment(false, true) == nil {
			t.Fatal("a prepared not-in-place decision the durable one does not make must be refused")
		}
		if err := validatePreparedMoveEnvironment(true, true); err != nil {
			t.Fatal(err)
		}
		if err := validatePreparedMoveEnvironment(false, false); err != nil {
			t.Fatal(err)
		}
	})
}

func TestMissingRemoteContainerMovePreparationUsesUnavailableSourcePath(t *testing.T) {
	const child = "MJ_TEST_MISSING_CONTAINER_MOVE"
	if _, isChild := os.LookupEnv(child); !isChild {
		root := t.TempDir()
		bin := filepath.Join(root, "bin")
		if err := os.Mkdir(bin, 0o777); err != nil {
			t.Fatal(err)
		}
		core.InstallFakeCommand(bin, "ssh", "case \" $* \" in *' -O check '*|*' ControlMaster=yes '*) exit 0 ;; esac\necho '[]'\n")
		path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(admissionTestModule, t.Name())).
			Env(child, "1").
			Env("PATH", path).
			IsolatedStore(root))
		return
	}
	skipWhenUnported(t, func() {
		ctx := t.Context()
		installIsolatedWriter(t)
		root := core.CurrentDataLayout().Root()
		repository := controller.CommittedRepository(t)
		config := core.DefaultConfig()
		admissionProfiles(t, &config, root)
		var container core.ContainerTemplate
		if err := json.Unmarshal([]byte("{}"), &container); err != nil {
			t.Fatal(err)
		}
		config.Targets["remote"] = core.TargetTemplateSshPodman{
			SSH:               core.SshConnection{Host: "builder.test", User: nil, IdentityFile: nil, ExtraArgs: []string{}},
			ContainerTemplate: container,
		}
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		config.Bundles["project"] = store.LocalBundle(repository)
		admissionUnwrap(t, config.Save())
		session := runtimeTestSession("0123456789abcdef0123456789abcdef", core.DefaultWorkspaceID, core.SessionStateRunning)
		session.TargetTemplateID = "remote"
		containerID, err := core.ResourceName(session.ID)
		admissionUnwrap(t, err)
		session.Target = core.TargetLocatorSshPodman{
			Host:             "builder.test",
			ContainerID:      containerID,
			WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
			BorrowedFrom:     nil,
		}
		admissionUnwrap(t, store.SaveSession(&session))
		state, upgrades := admissionRuntimeLoadingTheStore(t)
		if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(ctx)) {
			t.Fatal("the profile catalog was already installed")
		}
		prepared, err := state.PrepareMoveSession(ctx, admissionMoveSelection(session.ID))
		admissionUnwrap(t, err)
		if !prepared.SourceUnavailable {
			t.Fatal("the missing container's source is not reported unavailable")
		}
		if !prepared.Active {
			t.Fatal("the missing container's source is not reported active")
		}
		if prepared.SourceRecovery != nil {
			t.Fatalf("source recovery = %+v, want none", prepared.SourceRecovery)
		}
		admissionUnwrap(t, upgrades.Shutdown(ctx))
	})
}

func TestGoneSourceMoveGivesResumeHintWithoutTransition(t *testing.T) {
	const child = "MJ_RECOVERY_MOVE_ADMISSION_TEST"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(admissionTestModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	skipWhenUnported(t, func() {
		ctx := t.Context()
		installIsolatedWriter(t)
		root := core.CurrentDataLayout().Root()
		repository := controller.CommittedRepository(t)
		config := core.DefaultConfig()
		admissionProfiles(t, &config, root)
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		config.Bundles["project"] = store.LocalBundle(filepath.Join(root, "missing-repository"))
		admissionUnwrap(t, config.Save())
		session := runtimeTestSession("recovery-move", core.DefaultWorkspaceID, core.SessionStateRunning)
		session.ProjectDirectory = &repository
		machine, err := core.NewMachineID("removed")
		admissionUnwrap(t, err)
		session.MachineID = &machine
		session.TargetTemplateID = "removed"
		session.Target = core.TargetLocatorSshBare{
			Host:      "removed.example.test",
			Workspace: "/missing/recovery-move",
			WorkerID:  nil,
		}
		session.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 * 1024 * 1024 * 1024}
		admissionUnwrap(t, store.SaveSession(&session))
		fields := core.SyncWorkerFields{
			Ordinal:           0,
			AssessmentState:   nil,
			NotificationStack: nil,
			Mailbox: core.CheckpointMailboxRead{
				Mailbox:     core.CanonicalMailbox{},
				WakePrompts: map[string][]json.RawMessage{},
			},
			NativeUseEvidence:    nil,
			PendingPromptContext: nil,
		}
		encoded, err := core.SerdeJSON(fields)
		admissionUnwrap(t, err)
		dir := core.CurrentDataLayout().SessionMirrorBuildDir(session.ID, "")
		admissionUnwrap(t, os.MkdirAll(dir, 0o777))
		admissionUnwrap(t, os.WriteFile(filepath.Join(dir, "fields.json"), encoded, 0o666))
		sum := sha256.Sum256(encoded)
		digest := core.LowerHex(sum[:])
		manifest := checkpoint.Manifest{
			Files: []checkpoint.ManifestFile{{
				Path:        "fields.json",
				SyncType:    core.SyncTypeWholeFile,
				Inode:       nil,
				Storage:     "fields.json",
				Len:         uint64(len(encoded)),
				Sha256:      &digest,
				ChunkHashes: []string{},
				TailSha256:  nil,
				PageSize:    nil,
				PageHashes:  []string{},
				Patches:     []checkpoint.SqlitePatch{},
			}},
			RepositoriesCovered: []string{"project"},
			PrimaryRepository:   nil,
			WorkerFieldsOrdinal: 0,
			Trigger:             "test",
			Git:                 core.GitCaptureBorrowed{},
			GitOrdinal:          nil,
			GitOrdinals:         map[string]uint64{},
			RetainedCheckouts:   map[string]string{},
			GitCaptureTimes:     nil,
			HistoryOnly:         false,
			GitNotices:          []string{},
		}
		manifestJSON, err := core.SerdeJSON(manifest)
		admissionUnwrap(t, err)
		_, err = store.PublishTestGeneration(session.ID, 1, 0, "missing", string(manifestJSON), false)
		admissionUnwrap(t, err)
		admissionUnwrap(t, store.ReplaceMaterializedQueuedPrompts(session.ID, []core.MaterializedQueuedPrompt{{
			AcceptedOrdinal: nil,
			CommandID:       "queued",
			Content:         []any{map[string]any{"type": "text", "text": "work"}},
			QueuedAtMs:      1,
		}}))
		state := testRuntimeStateLoadingTheStore(t)
		if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(ctx)) {
			t.Fatal("the profile catalog was already installed")
		}
		selection := admissionMoveSelection(session.ID)
		prepared, err := state.PrepareMoveSession(ctx, selection)
		admissionUnwrap(t, err)
		hint, ok := prepared.RecoveryHint()
		if !ok {
			t.Fatal("the gone source has no recovery hint")
		}
		profileOnly := prepared
		profileOnly.Selection.TargetTemplateID = nil
		profileHint, ok := profileOnly.RecoveryHint()
		if !ok {
			t.Fatal("the profile-only selection has no recovery hint")
		}
		if !strings.Contains(profileHint, "--target <target>") {
			t.Fatalf("%s", profileHint)
		}
		if !strings.Contains(profileHint, fmt.Sprintf("other than %s", profileOnly.SourceTargetTemplateID)) {
			t.Fatalf("%s", profileHint)
		}
		if !strings.Contains(hint, "live checkpoint") {
			t.Fatalf("%s", hint)
		}
		if !strings.Contains(hint, "mj resume --session recovery-move --target local") {
			t.Fatalf("%s", hint)
		}
		_, err = state.MoveSession(ctx, core.MoveSessionRequest{
			Preparation:             prepared,
			Queue:                   nil,
			AcknowledgeInterruption: false,
		})
		admissionSkipIfUnported(t, err)
		if err == nil {
			t.Fatal("a Move of a gone source must be refused")
		}
		if !strings.Contains(errorChainText(err), hint) {
			t.Fatalf("error %q does not contain the hint %q", errorChainText(err), hint)
		}
		retained, err := store.ReadDurableSessionRecord(session.ID)
		admissionUnwrap(t, err)
		if retained == nil {
			t.Fatal("the session record is gone")
		}
		if retained.State != core.SessionStateRunning {
			t.Fatalf("state = %v, want Running", retained.State)
		}
		pending, err := store.LoadMoveOperation(session.ID)
		admissionUnwrap(t, err)
		if pending != nil {
			t.Fatalf("a refused Move left an operation: %+v", pending)
		}
		archiveDir := filepath.Join(root, "archive")
		admissionUnwrap(t, os.MkdirAll(archiveDir, 0o777))
		archive := controller.WriteCheckpointGateArchive(archiveDir, session.ID, 0)
		archive.CreatedAt = "9999-01-01T00:00:00Z"
		source, err := store.ReadDurableSessionRecord(session.ID)
		admissionUnwrap(t, err)
		if source == nil {
			t.Fatal("the session record is gone")
		}
		source.Checkpoint = &archive
		admissionUnwrap(t, store.SaveSession(source))
		prepared, err = state.PrepareMoveSession(ctx, selection)
		admissionUnwrap(t, err)
		if prepared.SourceRecovery == nil {
			t.Fatal("the legacy archive gives no source recovery")
		}
		if prepared.SourceRecovery.LiveCheckpoint {
			t.Fatal("the legacy archive is reported as a live checkpoint")
		}
		if len(prepared.QueuedCommands) != 0 {
			t.Fatalf("legacy archive queue must replace current queued work: %+v", prepared.QueuedCommands)
		}
		var fenced core.InPlaceMoveState
		fenced.FenceDispatch("lost-store")
		operation := core.MoveOperation{
			AcceptedOrigins:              nil,
			QuotaStopReason:              nil,
			QuotaCompletedCommandID:      nil,
			QuotaContinuation:            nil,
			PreparedDestination:          nil,
			AcceptedPreparation:          nil,
			AcknowledgeInterruption:      false,
			TransferRoute:                nil,
			Consent:                      core.SuspendConsent{},
			SkipKeepPaths:                nil,
			GrantedKeys:                  nil,
			GrantedEc2Rules:              nil,
			InPlaceContinuationCommandID: nil,
			InPlaceState:                 fenced,
			DeferredEnvironmentChanges:   nil,
			SourceSnapshot:               nil,
			SourceCheckpointOnly:         false,
			InPlace:                      true,
			OperationID:                  "lost-move",
			Selection:                    prepared.Selection,
			SourceProfileID:              source.LastProfile,
			SourceTargetTemplateID:       source.TargetTemplateID,
			SourceTarget:                 source.Target,
			SourceNativeSessionID:        nil,
			InheritedResourceAllocation:  nil,
			InheritedAdditionalMounts:    nil,
			SourceAdditionalMounts:       []core.AdditionalMount{},
			SourceResourceAllocation:     nil,
			DestinationTarget:            nil,
			DestinationNativeSessionID:   nil,
			DestinationStoreID:           nil,
			ConfigurationFingerprint:     "",
			Checkpoint:                   nil,
			RecoverySession:              nil,
			Queue:                        core.ResumeQueueDispositionDiscard,
			Phase:                        core.MovePhaseFailed,
			QueueAdmissionStarted:        false,
			QueueAdmissionFinished:       false,
			CancellationRequested:        false,
			CreatedAt:                    source.CreatedAt,
			UpdatedAt:                    source.UpdatedAt,
			Error:                        nil,
		}
		admissionUnwrap(t, store.SaveMoveOperation(&operation))
		if !operation.AwaitsWorkerReload() {
			t.Fatal("the failed in-place Move does not await its worker")
		}
		// The missing repository can make provisioning fail, but Resume must
		// get past an in-place Move, which never holds the gone environment.
		resumeErr := state.ResumeSession(ctx, client.ResumeSessionRequest{
			SessionID:           session.ID,
			WorkspaceID:         session.WorkspaceID,
			ProfileID:           "other",
			TargetTemplateID:    "local",
			AdditionalMounts:    nil,
			ResourceAllocation:  nil,
			DiscardQueue:        false,
			RepositoryPreflight: nil,
		})
		resolved, err := store.LoadMoveOperation(session.ID)
		admissionUnwrap(t, err)
		if resolved == nil {
			t.Fatal("Resume deleted the Move row")
		}
		if refusal, refused := core.RefusalOf(resumeErr); refused && refusal.Equal(core.MoveEnvironmentHeldRefusal()) {
			t.Fatalf("the in-place Move refused Resume: %v", resumeErr)
		}
	})
}

// admissionHeldCommand is `held_command`: a command that records its process
// id and waits for `release`. It runs in a process group of its own, which
// killing this process does not end, so it also ends by itself once its
// directory or this process is gone.
func admissionHeldCommand(directory string, purpose string) core.CommandSpec {
	return core.NewCommandSpec("sh", []string{
		"-c",
		fmt.Sprintf("echo $$ > '%[1]s/pid.part' && mv '%[1]s/pid.part' '%[1]s/pid' && while [ ! -e '%[1]s/release' ] && [ -d '%[1]s' ] && kill -0 %[2]d 2>/dev/null; do sleep 0.05; done", directory, os.Getpid()),
	}).WithPurpose(purpose)
}

// admissionEndHeldCommand is `ReleaseOnDrop`: however the test ends, it
// releases the held command in directory and waits for state's lifecycles, so
// neither outlives the directory.
func admissionEndHeldCommand(t *testing.T, state *RuntimeState, directory string) {
	t.Helper()
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(directory, "release"), nil, 0o666)
		ctx, cancel := context.WithTimeout(context.Background(), shutdownForceExitTimeout)
		defer cancel()
		if err := state.cancelAndWaitLifecycles(ctx); err != nil {
			t.Errorf("stop the held Move: %v", err)
		}
	})
}

// admissionWaitForFile is `wait_for_file`. A lifecycle that ends before the
// file appears did not start the command; when a stub stopped it, the test
// skips naming the stub.
func admissionWaitForFile(t *testing.T, path string, lifecycle lifecycleWatch) {
	t.Helper()
	deadline := time.Now().Add(admissionBound)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if published := lifecycle.Borrow(); published != nil {
			var err error
			if published.Err != nil {
				err = lifecycleResultError(published.Err)
			}
			admissionSkipIfUnported(t, err)
			t.Fatalf("the lifecycle ended before %s appeared: %v", path, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// admissionProcessIsRunning is `process_is_running`: signal 0 only checks
// that the process exists.
func admissionProcessIsRunning(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// admissionHandoff is `handoff`.
func admissionHandoff(t *testing.T, state *RuntimeState) client.DaemonReply {
	t.Helper()
	metadata := admissionMetadata()
	reply, err := handleAction(t.Context(), client.DaemonActionPrepareUpgrade{}, &metadata, state, newCancellationToken(context.Background()))
	admissionUnwrap(t, err)
	return reply
}

// admissionReadPid reads the process id a held command recorded.
func admissionReadPid(t *testing.T, directory string) int {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(directory, "pid"))
	admissionUnwrap(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(text)))
	admissionUnwrap(t, err)
	return pid
}

// admissionWaitMoveOutcome waits for a Move lifecycle's outcome, within the
// bound.
func admissionWaitMoveOutcome(t *testing.T, result lifecycleWatch) core.MoveOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), admissionBound)
	defer cancel()
	outcome, err := runtimeStateWaitLifecycleResult(ctx, result)
	admissionUnwrap(t, err)
	move, ok := outcome.(daemonLifecycleResultMove)
	if !ok {
		t.Fatalf("a Move lifecycle returns a Move outcome, got %T", outcome)
	}
	return move.value
}

// A slow-path Move holds no handoff admission while it copies a workspace: a
// handoff completes without waiting for the copy, the stop that follows kills
// the copy, and the Move reports that it was interrupted for the next daemon
// to resume, as `finish_move_result` does for a Move with a workspace
// transfer.
//
// Hard-won: 571e8aa0: a handoff waited through a resumable Move copy because duplicate admission stayed held.
// Hard-won: 5ca468627: reading the pid before its write finished hung panic cleanup.
// Hard-won: #1562: finishing resumable work during draining was recorded as failure.
func TestAHandoffDoesNotWaitForASlowPathMoveCopy(t *testing.T) {
	const child = "MJ_TEST_SLOW_MOVE_HANDOFF"
	mode, isChild := os.LookupEnv(child)
	if !isChild {
		for _, mode := range []string{"copy", "draining-lapse", "draining-close"} {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(admissionTestModule, t.Name())).
				Env(child, mode).
				Env("MJ_INSTANCE", "slow-move-handoff").
				IsolatedStore(t.TempDir()))
		}
		return
	}
	skipWhenUnported(t, func() {
		// Notify::notify_one stores one permit when nobody waits.
		copyFinished := make(chan struct{}, 1)
		directory := t.TempDir()
		copyCommand := admissionHeldCommand(directory, "copy Move workspace")
		state := testRuntimeState(t)
		admissionEndHeldCommand(t, state, directory)
		result, err := state.startAutomaticLifecycle(t.Context(), "moving-session", lifecycleKindMove,
			func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				outcome, err := state.runMoveControllerWork(ctx, sessionID, control,
					func(_ context.Context, _ controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], _ *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
						if err := executor.BeginResumableWork(); err != nil {
							return core.MoveOutcome{}, err
						}
						_, copied := executor.Execute(&copyCommand)
						select {
						case copyFinished <- struct{}{}:
						default:
						}
						resumed := executor.EndResumableWork("Move control transition")
						if copied == nil && resumed == nil {
							return admissionOutcome("completed"), nil
						}
						if core.UpgradeGate().IsOpen() {
							return core.MoveOutcome{}, errors.New("the copy stopped without a handoff")
						}
						return admissionOutcome("interrupted"), nil
					})
				if err != nil {
					return nil, err
				}
				return daemonLifecycleResultMove{value: outcome}, nil
			})
		admissionUnwrap(t, err)
		admissionWaitForFile(t, filepath.Join(directory, "pid"), result)
		pid := admissionReadPid(t, directory)

		labels := core.UpgradeActiveLabels()
		if slices.Contains(labels, "session lifecycle") || slices.Contains(labels, "database operation") {
			t.Fatalf("the copy holds handoff admission: %v", labels)
		}
		if mode != "copy" {
			other, err := core.UpgradeActivity("other bounded control")
			admissionUnwrap(t, err)
			if _, pending := admissionHandoff(t, state).(client.DaemonReplyUpgradePending); !pending {
				t.Fatal("the handoff did not report itself pending")
			}
			if !core.UpgradeGate().IsOpen() {
				t.Fatal("a pending handoff closed the gate")
			}
			admissionUnwrap(t, os.WriteFile(filepath.Join(directory, "release"), nil, 0o666))
			select {
			case <-copyFinished:
			case <-time.After(admissionBound):
				t.Fatal("the copy never finished")
			}
			waitCtx, cancelWait := context.WithTimeout(t.Context(), admissionBound)
			waiterErr := core.UpgradeGate().WaitForResumableWaiterForTest(waitCtx)
			cancelWait()
			if waiterErr != nil {
				t.Fatalf("no resumable waiter appeared: %v", waiterErr)
			}
			if result.Borrow() != nil {
				t.Fatal("drain refusal must not complete the Move as failure")
			}
			if labels := core.UpgradeActiveLabels(); !slices.Equal(labels, []string{"other bounded control"}) {
				t.Fatalf("active labels = %v, want [other bounded control]", labels)
			}
			if mode == "draining-lapse" {
				core.UpgradeGate().ExpireDrainForTest()
				other.Release()
				if outcome := admissionWaitMoveOutcome(t, result); outcome.Outcome != "completed" {
					t.Fatalf("Move must finish normally after drain lapse, got %q", outcome.Outcome)
				}
				if !core.UpgradeGate().IsOpen() {
					t.Fatal("the gate stayed closed after the drain lapsed")
				}
			} else {
				other.Release()
				if _, done := admissionHandoff(t, state).(client.DaemonReplyDone); !done {
					t.Fatal("the handoff did not complete once the other control ended")
				}
				if outcome := admissionWaitMoveOutcome(t, result); outcome.Outcome != "interrupted" {
					t.Fatalf("closed gate must hand the durable Move to the next daemon, got %q", outcome.Outcome)
				}
			}
			if admissionProcessIsRunning(pid) {
				t.Fatal("the completed copy cannot outlive the test")
			}
			return
		}
		deadline := time.Now().Add(admissionBound)
		for {
			if _, done := admissionHandoff(t, state).(client.DaemonReplyDone); done {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the handoff waited for the copy: %v", core.UpgradeActiveLabels())
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !admissionProcessIsRunning(pid) {
			t.Fatal("the handoff itself cancels nothing")
		}

		// The closing daemon cancels the lifecycles it leaves behind.
		stopping := time.Now()
		stopCtx, cancelStop := context.WithTimeout(t.Context(), shutdownForceExitTimeout)
		admissionUnwrap(t, state.cancelAndWaitLifecycles(stopCtx))
		cancelStop()
		if time.Since(stopping) >= admissionBound {
			t.Fatalf("stopping the lifecycles took %v", time.Since(stopping))
		}
		waitCtx, cancelWait := context.WithTimeout(t.Context(), admissionBound)
		outcome, err := runtimeStateWaitLifecycleResult(waitCtx, result)
		cancelWait()
		admissionUnwrap(t, err)
		move, isMove := outcome.(daemonLifecycleResultMove)
		if !isMove {
			t.Fatalf("a Move lifecycle returns a Move outcome, got %T", outcome)
		}
		if move.value.Outcome != "interrupted" {
			t.Fatalf("outcome = %q, want interrupted", move.value.Outcome)
		}
		deadline = time.Now().Add(admissionBound)
		for admissionProcessIsRunning(pid) {
			if time.Now().After(deadline) {
				t.Fatal("the cancelled copy kept running")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if _, err := os.Stat(filepath.Join(directory, "release")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the release file exists (stat: %v)", err)
		}
	})
}

// An in-place Move copies nothing and keeps its admission for its whole run,
// so a handoff waits for it and then proceeds.
//
// Hard-won: #2333: the first background reader migrated the test's empty store while the finished Move's notice read held the handoff.
func TestAHandoffWaitsForAFastPathMove(t *testing.T) {
	const child = "MJ_TEST_FAST_MOVE_HANDOFF"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(admissionTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "fast-move-handoff").
			IsolatedStore(t.TempDir()))
		return
	}
	skipWhenUnported(t, func() {
		// Migrate the store first, as the daemon does before it serves. A reader
		// that finds no store migrates it under the store's init lock, and
		// spawnPendingNoticeDelivery's read would wait for that lock while
		// holding its "database operation" admission.
		installIsolatedWriter(t)
		directory := t.TempDir()
		swap := admissionHeldCommand(directory, "swap the harness in place")
		state := testRuntimeState(t)
		admissionEndHeldCommand(t, state, directory)
		result, err := state.startAutomaticLifecycle(t.Context(), "moving-session", lifecycleKindMove,
			func(ctx context.Context, state *RuntimeState, sessionID string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				outcome, err := state.runMoveControllerWork(ctx, sessionID, control,
					func(_ context.Context, _ controller.Controller, executor *daemonStageReportingExecutor[core.CancellableProcessExecutor], _ *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
						if _, err := executor.Execute(&swap); err != nil {
							return core.MoveOutcome{}, err
						}
						return admissionOutcome("completed"), nil
					})
				if err != nil {
					return nil, err
				}
				return daemonLifecycleResultMove{value: outcome}, nil
			})
		admissionUnwrap(t, err)
		admissionWaitForFile(t, filepath.Join(directory, "pid"), result)
		if !slices.Contains(core.UpgradeActiveLabels(), "session lifecycle") {
			t.Fatalf("a running in-place Move holds no session lifecycle admission: %v", core.UpgradeActiveLabels())
		}
		if _, pending := admissionHandoff(t, state).(client.DaemonReplyUpgradePending); !pending {
			t.Fatal("the handoff did not wait for the Move")
		}
		admissionUnwrap(t, os.WriteFile(filepath.Join(directory, "release"), nil, 0o666))
		outcome, err := runtimeStateWaitLifecycleResult(t.Context(), result)
		admissionUnwrap(t, err)
		move, isMove := outcome.(daemonLifecycleResultMove)
		if !isMove {
			t.Fatalf("a Move lifecycle returns a Move outcome, got %T", outcome)
		}
		if move.value.Outcome != "completed" {
			t.Fatalf("outcome = %q, want completed", move.value.Outcome)
		}
		deadline := time.Now().Add(admissionBound)
		for {
			if _, done := admissionHandoff(t, state).(client.DaemonReplyDone); done {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the finished Move still holds the handoff")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// Hard-won: #1639: committed LifecycleControl::interrupt() set the flag without waking shutdown_stopped().
func TestCommittedLifecycleInterruptWakesShutdownStopped(t *testing.T) {
	control := NewLifecycleControl()
	if !control.GrantCommit() {
		t.Fatal("a fresh control refused its commit")
	}
	// The waiter must end because interrupt wakes it, never because the test
	// context ended, so it runs under a context of its own.
	waitCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiter := core.Spawn(func() struct{} {
		control.shutdownStopped(waitCtx)
		return struct{}{}
	})
	runtime.Gosched()
	control.interrupt()
	if !control.StoppedForShutdown() {
		t.Fatal("interrupt did not stop the control for shutdown")
	}
	joinCtx, cancelJoin := context.WithTimeout(t.Context(), admissionBound)
	defer cancelJoin()
	if _, err := waiter.Join(joinCtx); err != nil {
		t.Fatalf("interrupt() must wake shutdown_stopped() for committed lifecycles: %v", err)
	}
}

func TestMoveDefaultClampsToAdmissionSample(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	bin := t.TempDir()
	core.InstallFakeCommand(bin, "docker", `echo '{"ServerVersion":"27.0","OSType":"linux"}'`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	installIsolatedWriter(t)
	ctx := t.Context()
	config := core.DefaultConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Targets["docker"] = core.TargetTemplateLocalDocker{ContainerTemplate: core.ContainerTemplate{Image: "test", MemoryHardLimit: ptrTo(true)}}
	bundle := store.LocalBundle(controller.CommittedRepository(t))
	bundle.CPUs, bundle.Memory = ptrTo("20"), ptrTo("64g")
	config.Bundles["project"] = bundle
	resumeMust(t, config.Save())
	session := runtimeTestSession("0123456789abcdef0123456789abcdef", core.DefaultWorkspaceID, core.SessionStateRunning)
	resumeMust(t, store.SaveSession(&session))
	state := testRuntimeStateFollowingStore(t)
	if !state.profileCatalog.Set(profilecatalog.NewProfileCatalog(ctx)) {
		t.Fatal("profile catalog already installed")
	}
	_, states := async.NewWatch(capacityReadings{})
	_, probes := async.NewWatch(capacityProbeSet{})
	if !state.capacity.Set(capacityFeed{
		targets: probes,
		states:  states,
		collect: func(context.Context, core.DeploymentCapacityTarget) (core.DeploymentCapacityUsage, bool, error) {
			// A synthetic pool has no host reserve, so the entire sample fits.
			return core.DeploymentCapacityUsage{MemoryTotalBytes: 40 << 30, MemoryPool: true, LogicalCores: 4}, true, nil
		},
	}) {
		t.Fatal("the capacity feed was already set")
	}
	prepared, err := state.PrepareMoveSession(ctx, core.MoveSelection{SessionID: session.ID, TargetTemplateID: ptrTo("docker"), ClearResourceAllocation: true})
	resumeMust(t, err)
	want := core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 40 << 30}
	if got := prepared.Selection.ResourceAllocation; got != want || !prepared.SizedByDestinationDefault {
		t.Errorf("prepared size = %#v (destination default = %t), want %#v", got, prepared.SizedByDestinationDefault, want)
	}
	capacity, admitted, err := state.reserveContainerCapacityForMove(ctx, &core.MoveSessionRequest{Preparation: prepared})
	resumeMust(t, err)
	defer capacity.Drop()
	if !admitted || capacity.allocation != want {
		t.Fatalf("admitted = %t, size = %#v, want %#v", admitted, capacity.allocation, want)
	}
}
