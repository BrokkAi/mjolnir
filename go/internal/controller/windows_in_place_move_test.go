package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// windowsInPlaceMoveFixture is a live session with project memory on a Windows
// host reached over SSH, and an unfenced in-place Move of it.
func windowsInPlaceMoveFixture(t *testing.T) (Controller, core.MoveOperation, core.TargetsTargetLocator, string) {
	t.Helper()
	installIsolatedWriter(t)
	const id = core.LatchRelaySession
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: ".local/share/hel/workspaces"}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	config := core.DefaultConfig()
	config.Targets["windows"] = template
	config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
	project := `C:\work\repo`
	session := store.CheckpointTestSession(id)
	session.TargetTemplateID, session.TargetRuntime = "windows", &runtime
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: "workspace/" + id}
	session.ProjectDirectory = &project
	session.NoProjectMemory = false
	requireNoError(t, store.SaveSession(&session))
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := Controller{Config: config, State: state}
	backend, root, err := controller.workerPlacement(context.Background(), id)
	requireNoError(t, err)
	operation := core.MoveOperation{
		OperationID: "move-windows-in-place",
		InPlace:     true,
		InPlaceState: core.InPlaceMoveState{
			Kind: core.InPlaceMoveStateUnfenced,
		},
		Selection: core.MoveSelection{SessionID: id},
	}
	return controller, operation, backend, root
}

// A Windows in-place Move needs its project memory helper published before the
// session permit, so the Move asks its lifecycle for it before it touches the
// source (#1794).
func TestWindowsInPlaceMoveAsksForItsMemoryHelperBeforeTouchingTheSource(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_IN_PLACE_MOVE_SEED_REQUEST"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	controller, operation, backend, _ := windowsInPlaceMoveFixture(t)
	id := operation.Selection.SessionID
	admission := store.SessionAdmission(id)
	defer admission.Release()
	asked := errors.New("the lifecycle prepares the helper")
	failed := errors.New("the helper could not be published")
	for _, tc := range []struct {
		name   string
		worker LifecycleWorker
		want   error
	}{
		{"not prepared yet", LifecycleWorker{Request: asked}, asked},
		{"preparation failed", LifecycleWorker{Request: asked, Prepared: &PreparedWorker{Err: failed}}, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// No relay or session manager exists: the Move must stop first.
			err := controller.ExecuteMove(t.Context(), &admission, &operation, nil, &checkpointTestsExecutor{}, nil, MoveSourceRelay{}, tc.worker)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ExecuteMove = %v, want %v", err, tc.want)
			}
		})
	}
	// Prepared for this placement, the Move hands the helper on to staging.
	helper := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(helper, []byte(core.WorkerBuildStamp()), 0o600))
	seed, err := workerstaging.NewWindowsStoreRunnerReadOnly(&checkpointTestsExecutor{}, &backend, helper)
	requireNoError(t, err)
	got, err := controller.inPlaceMemorySeed(&operation, LifecycleWorker{Prepared: &PreparedWorker{Backend: backend, Seed: seed}})
	if err != nil || got != seed {
		t.Fatalf("prepared helper = %v, %v", got, err)
	}
}

// Staging the reload candidate of a Windows session with project memory fails
// without the prepared helper, and goes on to the target with it (Gap A of
// #1794).
func TestWindowsInPlaceReloadStagesWithThePreparedMemoryHelper(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_IN_PLACE_RELOAD_SEED"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	controller, operation, backend, root := windowsInPlaceMoveFixture(t)
	id := operation.Selection.SessionID
	reached := errors.New("staging reached the target")
	executor := &checkpointTestsExecutor{execute: func(*core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, reached
	}}
	helper := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(helper, []byte(core.WorkerBuildStamp()), 0o600))
	seed, err := workerstaging.NewWindowsStoreRunnerReadOnly(executor, &backend, helper)
	requireNoError(t, err)
	previous := *controller.State.Sessions.GetShared(id)
	reload := func(seed *workerstaging.WindowsStoreRunner) error {
		state := &inPlacePostHoldState{id: id, expectedStoreID: "store", protocolVersion: core.RelayProtocolVersion, memorySeed: seed}
		var candidate *string
		state.candidateID = &candidate
		return store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
			return controller.executeInPlaceReload(ctx, &operation, executor, nil, state, &previous, &backend, root)
		})
	}
	if err := reload(nil); !errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) {
		t.Fatalf("without the helper: %v", err)
	}
	if err := reload(seed); errors.Is(err, workerstaging.ErrWindowsWorkerNeedsPreparation) || err == nil {
		t.Fatalf("with the helper: %v", err)
	}
}

func TestWindowsInPlaceRecoveryStarted(t *testing.T)      { windowsRecovery(t, true, "") }
func TestWindowsInPlaceRecoveryBeforeCommit(t *testing.T) { windowsRecovery(t, false, "") }

func TestWindowsInPlaceRecoveryQuotaTurnReplaced(t *testing.T) {
	windowsRecovery(t, false, "quota-turn-b")
}
func TestWindowsInPlaceRecoveryQuotaAssessmentSuperseded(t *testing.T) {
	windowsRecovery(t, false, "quota-turn-a")
}

func windowsQuotaStop(t *testing.T, root, id string, status core.Status) {
	t.Helper()
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	defer relay.Shutdown()
	if status == core.StatusDeferred {
		response := relay.Handle(core.RelayRequestEnvelope{
			RequestID: id, ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestSubmit{
				CommandID: id,
				Command:   core.RelayCommandPrompt{Prompt: core.PromptBlocks()},
			},
		})
		if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
			t.Fatalf("%+v", response.Body)
		}
		_, err = relay.ClaimPendingCommands(true)
		requireNoError(t, err)
		_, err = relay.RecordCommandCompleted(id, core.RelayCommandOutcomePrompt{StopReason: "quota_limit"})
		requireNoError(t, err)
	}
	updated := core.DeepClone(*relay.OperationalState().Assessment)
	updated.Action = new(core.AssessmentActionRecoverQuota)
	updated.Status = status
	_, err = relay.RecordObservation(core.RelayObservationTurnAssessmentUpdated{Assessment: updated})
	requireNoError(t, err)
	state := relay.OperationalState()
	if core.QuotaRecoveryIsCurrent(&state) != (status == core.StatusDeferred) || *state.Continuation.CompletedCommandID != id || state.QuotaMoveWorkInFlight() {
		t.Fatalf("unexpected quota state: %+v", state)
	}
}

// Recover a durable dispatch hold with the real session manager and relay.
func windowsRecovery(t *testing.T, started bool, quotaTurn string) {
	if !stagedIsolated(t) {
		return
	}
	// The stand-in writes the target's relative memory replica here.
	t.Chdir(t.TempDir())
	ctx := t.Context()
	c, _, backend, _ := windowsInPlaceMoveFixture(t)
	c.Config.Profiles["other"] = loggedInCodexProfile(t, t.TempDir())
	op := InPlaceOperation(&c, "other")
	op.Phase = core.MovePhaseCapturing
	workerRoot := filepath.Join(t.TempDir(), core.LatchRelaySession)
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	stagedWriteCommittedLaunch(t, workerRoot, op.OperationID)
	launch := tbReadFile(t, filepath.Join(workerRoot, "launch.json"))
	root := worker.SeedSourceRelay(workerRoot)
	if quotaTurn != "" {
		op.QuotaCompletedCommandID = new("quota-turn-a")
		op.QuotaStopReason = new("quota_limit")
		op.QuotaContinuation = new(core.QuotaMoveContinuationPrompt)
		op.Queue = core.ResumeQueueDispositionStart
		windowsQuotaStop(t, root, *op.QuotaCompletedCommandID, core.StatusDeferred)
	}
	worker.SeedInPlaceHold(root, op.OperationID, started)
	snap := tcRelaySnapshot(t, root)
	op.InPlaceState.FenceDispatch(*snap.OperationalState().StoreID)
	requireNoError(t, store.SaveMoveOperation(&op))
	source := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	readLaunch, seeded := false, false
	executor := &checkpointTestsExecutor{executeWithStdin: func(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		// Mirror candidate files into the local stand-in worker root.
		line := cmd.Args[len(cmd.Args)-1]
		if strings.Contains(line, "windows-memory-seed") {
			seeded = true
		}
		data, err := io.ReadAll(input)
		requireNoError(t, err)
		if _, suffix, ok := strings.Cut(line, `\reload-candidates\`); ok {
			relative, _, _ := strings.Cut(suffix, `"`)
			path := filepath.Join(workerRoot, core.ReloadCandidatesDir, strings.ReplaceAll(relative, `\`, "/"))
			requireNoError(t, os.MkdirAll(filepath.Join(filepath.Dir(path), "profile"), 0700))
			if filepath.Base(path) == core.ReloadCandidateManifestFile {
				var manifest core.ReloadCandidateManifest
				requireNoError(t, json.Unmarshal(data, &manifest))
				manifest.TargetProfileHome = filepath.Join(workerRoot, "profile")
				data, err = json.Marshal(manifest)
				requireNoError(t, err)
			}
			if filepath.Base(path) != "profile" {
				requireNoError(t, os.WriteFile(path, data, 0600))
			}
		}
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}, execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {

		if cmd.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
		}
		if cmd.Purpose == "inspect worker launch state" {
			return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
		}
		out := core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}
		if _, name, ok := strings.Cut(cmd.Args[len(cmd.Args)-1], `"--name" "`); ok {
			name = strings.TrimSuffix(name, `"`)
			out.Stdout = targets.AppendSuspendProbe(nil, name, nil, 44)
			if name == "launch.json" {
				readLaunch = true
				out.Stdout = targets.AppendSuspendProbe(nil, name, launch, 0)
			}
		}
		return out, nil
	}}
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	channels := StartSourceRelayManager(ctx, root)
	request := errors.New("prepare seed")
	outcome, err := c.RecoverMoveManagedControlled(ctx, &admission, op, executor, &channels.Control, LifecycleWorker{Request: request})
	if outcome.Error != nil {
		t.Log(*outcome.Error)
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if started {
		if seeded || !readLaunch || err != nil || outcome.Outcome != "completed" || tcLoadSession(t).LastProfile != "other" {
			t.Fatalf("started: %+v %v", outcome, err)
		}
	} else if saved := tcLoadMove(t); seeded || !errors.Is(err, request) || tcLoadSession(t).LastProfile != "codex" || saved.InPlaceState.IsFenced() {
		t.Fatalf("before commit: %+v %v", outcome, err)
	}
	snap = tcRelaySnapshot(t, root)
	if snap.OperationalState().InPlaceMoveHold != nil || !stagedSubagentAdmissionOpen(t, root) {
		t.Fatal("relay still held")
	}

	if !started {
		if quotaTurn != "" {
			status := core.StatusDeferred
			if quotaTurn == *op.QuotaCompletedCommandID {
				status = core.StatusSuperseded
			}
			windowsQuotaStop(t, root, quotaTurn, status)
		}
		seed, err := workerstaging.NewWindowsStoreRunnerReadOnly(executor, &backend, source)
		requireNoError(t, err)
		channels = StartSourceRelayManager(ctx, root)
		outcome, err = c.RecoverMoveManagedControlled(ctx, &admission, tcLoadMove(t), executor, &channels.Control, LifecycleWorker{Prepared: &PreparedWorker{Backend: backend, Seed: seed}})
		requireNoError(t, channels.Shutdown.Shutdown(ctx))
		if outcome.Error != nil {
			t.Log(*outcome.Error)
		}
		if quotaTurn != "" {
			requests := string(tbReadFile(t, filepath.Join(root, "in-place-move-requests.log")))
			snap = tcRelaySnapshot(t, root)
			saved, loadErr := store.LoadMoveOperation(core.LatchRelaySession)
			requireNoError(t, loadErr)
			if err != nil || outcome.Outcome != "failed" || seeded || tcLoadSession(t).LastProfile != "codex" ||
				strings.Contains(requests, "restart_harness_in_place") || strings.Contains(requests, "submit_front") ||
				snap.OperationalState().InPlaceMoveHold != nil || !stagedSubagentAdmissionOpen(t, root) ||
				(saved != nil && saved.InPlaceState.IsFenced()) {
				t.Fatalf("superseded: %+v %v requests=%s", outcome, err, requests)
			}
			return
		}
		if !seeded || err != nil || outcome.Outcome != "completed" || tcLoadSession(t).LastProfile != "other" {
			t.Fatalf("prepared: %+v %v", outcome, err)
		}
	}
}
