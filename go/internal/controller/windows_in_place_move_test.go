package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// windowsInPlaceMoveFixture is a live session with project memory on a Windows
// host reached over SSH, and an unfenced in-place Move of it.
func windowsInPlaceMoveFixture(t *testing.T) (Controller, core.MoveOperation, core.TargetsTargetLocator, string) {
	t.Helper()
	return sshInPlaceMoveFixture(t, core.SshHostOsWindows)
}

// sshInPlaceMoveFixture is that Move of a session on a bare host of hostOS.
func sshInPlaceMoveFixture(t *testing.T, hostOS core.SshHostOs) (Controller, core.MoveOperation, core.TargetsTargetLocator, string) {
	t.Helper()
	installIsolatedWriter(t)
	const id = core.LatchRelaySession
	template := core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: hostOS}, WorkspacePrefix: ".local/share/hel/workspaces"}
	runtime := core.TargetRuntimeSettingsFromTemplate(template)
	config := core.DefaultConfig()
	config.Targets["windows"] = template
	config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
	project := `C:\work\repo`
	if hostOS != core.SshHostOsWindows {
		project = "/home/dev/repo"
	}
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
		state := &inPlacePostHoldState{id: id, expectedStoreID: "store", protocolVersion: core.RelayProtocolVersion, inPlaceStagingHelpers: inPlaceStagingHelpers{memorySeed: seed}}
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

type windowsMoveCase struct {
	started, missing, noMemory, fresh, fail, cancel bool
	// catalog moves to a custom Codex provider, whose model catalog the
	// staging fetches through the prepared helper on the target.
	catalog   bool
	quotaTurn string
}

func TestWindowsInPlaceRecoveryStarted(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{started: true})
}
func TestWindowsInPlaceRecoveryMissingHelper(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{started: true, missing: true})
}
func TestWindowsInPlaceRecoveryStartedWithCatalogFetchesNothing(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{started: true, catalog: true})
}
func TestWindowsInPlaceRecoveryMissingHelperWithoutMemory(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{started: true, missing: true, noMemory: true})
}
func TestWindowsInPlaceRecoveryBeforeCommit(t *testing.T) { windowsRecovery(t, windowsMoveCase{}) }
func TestWindowsInPlaceFreshHold(t *testing.T)            { windowsRecovery(t, windowsMoveCase{fresh: true}) }
func TestWindowsInPlacePreparationFailure(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{fail: true})
}
func TestWindowsInPlacePreparationCancellation(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{cancel: true})
}

// The catalog fetch needs the helper even when no project memory is staged.
func TestWindowsInPlaceCatalogFreshHoldWithoutProjectMemory(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{fresh: true, noMemory: true, catalog: true})
}
func TestWindowsInPlaceCatalogRecoveryBeforeCommitWithoutProjectMemory(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{noMemory: true, catalog: true})
}
func TestWindowsInPlaceRecoveryQuotaTurnReplaced(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{quotaTurn: "quota-turn-b"})
}
func TestWindowsInPlaceRecoveryQuotaAssessmentSuperseded(t *testing.T) {
	windowsRecovery(t, windowsMoveCase{quotaTurn: "quota-turn-a"})
}

const (
	catalogTestKey  = "catalog-test-key"
	catalogTestBody = `{"models":[{"slug":"acme-1","supported_reasoning_levels":["low"]}]}`
)

// customCatalogProfile is a Codex profile on a provider of its own, whose
// listener counts the requests the daemon itself makes.
func customCatalogProfile(t *testing.T, requests *atomic.Int32) core.HarnessProfile {
	t.Helper()
	provider := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	t.Cleanup(provider.Close)
	home := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = \"acme\"\n\n[model_providers.acme]\nbase_url = \""+provider.URL+"/v1\"\nenv_key = \"ACME_API_KEY\"\nwire_api = \"responses\"\n"), 0o600))
	profile := loggedInCodexProfile(t, home)
	profile.Environment = core.EnvironmentFromMap(map[string]string{"ACME_API_KEY": catalogTestKey})
	return profile
}

func windowsSubmit(t *testing.T, relay *worker.DurableRelay, id string) {
	t.Helper()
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
}

func windowsQuotaStop(t *testing.T, root, id string, status core.Status) {
	t.Helper()
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	defer relay.Shutdown()
	if status == core.StatusDeferred {
		windowsSubmit(t, relay, id)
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
// windowsRecoveryIsolated is stagedIsolated without a fake worker binary,
// which these cases never start: it runs the test in its own process, with
// the stand-in relay's settings, and reports whether this is that process.
func windowsRecoveryIsolated(t *testing.T) bool {
	t.Helper()
	if _, isChild := os.LookupEnv("MJ_TEST_STAGED_MOVE_CHILD"); isChild {
		executable, err := os.Executable()
		requireNoError(t, err)
		t.Setenv("MJ_TEST_FENCE_READ_WORKER", executable)
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::move_session::tests::staged_in_place_tests", t.Name())).
		Env("MJ_TEST_STAGED_MOVE_CHILD", "1").
		Env("MJ_TEST_RECORD_IN_PLACE_MOVE_REQUESTS", "1").
		Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)).
		Env(core.LatchRecordSubagentAdmission, "1").
		IsolatedStore(t.TempDir()))
	return false
}

func windowsRecovery(t *testing.T, tc windowsMoveCase) {
	started, quotaTurn := tc.started, tc.quotaTurn
	if !windowsRecoveryIsolated(t) {
		return
	}
	// The stand-in writes the target's relative memory replica here.
	t.Chdir(t.TempDir())
	ctx := t.Context()
	c, _, _, _ := windowsInPlaceMoveFixture(t)
	c.Config.Profiles["other"] = loggedInCodexProfile(t, t.TempDir())
	// The daemon never reaches a provider whose catalog a Windows target
	// fetches; a hit here would be the daemon's own request.
	var daemonRequests atomic.Int32
	if tc.catalog {
		c.Config.Profiles["other"] = customCatalogProfile(t, &daemonRequests)
	}
	c.State.Sessions.IndexMut(core.LatchRelaySession).NoProjectMemory = tc.noMemory
	op := InPlaceOperation(&c, "other")
	op.Phase = core.MovePhaseCapturing
	workerRoot := filepath.Join(t.TempDir(), core.LatchRelaySession)
	// Registered after the root, so it runs first: the stand-in relay child
	// has ended before the root is removed.
	t.Cleanup(func() { sessionruntime.WaitForRelayProxiesForTest(t) })
	requireNoError(t, os.MkdirAll(workerRoot, 0700))
	stagedWriteCommittedLaunch(t, workerRoot, op.OperationID)
	launch := tbReadFile(t, filepath.Join(workerRoot, "launch.json"))
	root := worker.SeedSourceRelay(workerRoot)
	if quotaTurn != "" {
		op.QuotaCompletedCommandID = new("quota-turn-a")
		op.QuotaStopReason = new("quota_limit")
		op.QuotaContinuation = new(core.QuotaMoveContinuationPrompt)
		op.Queue = core.ResumeQueueDispositionStart
		windowsQuotaStop(t, root, quotaTurn, core.StatusDeferred)
	} else if !started {
		relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
		requireNoError(t, err)
		windowsSubmit(t, relay, "active-turn")
		_, err = relay.ClaimPendingCommands(true)
		requireNoError(t, err)
		windowsSubmit(t, relay, "queued-turn")
		if !tc.fresh {
			// The interrupted daemon left a hold, then the source turn ended.
			response := relay.Handle(core.RelayRequestEnvelope{
				RequestID: "hold-move", ProtocolVersion: core.RelayProtocolVersion,
				Request: core.RelayRequestHoldInPlaceMoveDispatch{
					OperationID: op.OperationID, ExpectedStoreID: *relay.OperationalState().StoreID,
				},
			})
			if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
				t.Fatalf("hold: %+v", response.Body)
			}
			_, err = relay.RecordCommandCompleted("active-turn", core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
			requireNoError(t, err)
		}
		relay.Shutdown()
		op.AcknowledgeInterruption = true
	}
	snap := tcRelaySnapshot(t, root)
	storeID := *snap.OperationalState().StoreID
	if !tc.fresh {
		if started || quotaTurn != "" {
			worker.SeedInPlaceHold(root, op.OperationID, started)
		}
		op.InPlaceState.FenceDispatch(storeID)
	}
	requireNoError(t, store.SaveMoveOperation(&op))
	source := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	missing := tc.missing
	readLaunch, seeded, fetched := false, false, false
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

		if cmd.Purpose == "verify shared Mjolnir worker" {
			if tc.cancel {
				requireNoError(t, store.RequestMoveCancellation(core.LatchRelaySession))
				return core.CommandOutput{}, context.Canceled
			}
			missing = false
			if tc.fail {
				return core.CommandOutput{}, errors.New("publication failed")
			}
		}
		if cmd.Purpose == "fetch Codex model catalog" {
			fetched = true
			input, _ := cmd.SensitiveStdin()
			var request core.CodexCatalogRequest
			requireNoError(t, json.Unmarshal(input, &request))
			if !strings.HasSuffix(request.URL, "/v1/models") || request.APIKey != catalogTestKey ||
				strings.Contains(strings.Join(cmd.Args, " "), catalogTestKey) || !strings.Contains(strings.Join(cmd.Args, " "), "fetch-codex-catalog") {
				t.Fatalf("catalog request %+v command %v", request, cmd.Args)
			}
			return core.CommandOutput{Stdout: []byte(catalogTestBody)}, nil
		}
		if cmd.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
		}
		if cmd.Purpose == "inspect worker launch state" {
			return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
		}
		out := core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}
		if missing && strings.Contains(cmd.Args[len(cmd.Args)-1], "read-suspend-records") {
			return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
		}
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
	var outcome core.MoveOutcome
	var err error
	if tc.fresh {
		err = c.ExecuteMove(ctx, &admission, &op, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{Request: request})
	} else {
		outcome, err = c.RecoverMoveManagedControlled(ctx, &admission, op, executor, &channels.Control, LifecycleWorker{Request: request})
	}
	if outcome.Error != nil {
		t.Log(*outcome.Error)
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	sessionruntime.WaitForRelayProxiesForTest(t)
	if !started || tc.missing {
		saved := tcLoadMove(t)
		snap = tcRelaySnapshot(t, root)
		hold := snap.OperationalState().InPlaceMoveHold
		if expected, ok := saved.InPlaceState.ExpectedStoreIDOf(); seeded || fetched || !errors.Is(err, request) || tcLoadSession(t).LastProfile != "codex" ||
			!ok || expected != storeID || hold == nil || hold.OperationID != op.OperationID || stagedSubagentAdmissionOpen(t, root) {
			t.Fatalf("suspension: %+v %v state=%+v hold=%+v", outcome, err, saved.InPlaceState, hold)
		}
		if !started && quotaTurn == "" {
			if ids := saved.InPlaceState.HeldCommandIDs(); len(ids) != 1 || ids[0] != "queued-turn" || len(snap.QueuedPrompts) != 1 || snap.QueuedPrompts[0].CommandID != "queued-turn" {
				t.Fatalf("held=%v queued=%v active=%v", ids, snap.QueuedPrompts, snap.ActivePrompt)
			}
		}
		if quotaTurn == "quota-turn-a" {
			windowsQuotaStop(t, root, quotaTurn, core.StatusSuperseded)
		}
		prepared := c.PrepareMoveWorker(ctx, &saved, executor)
		if tc.fail || tc.cancel {
			if prepared.Err == nil {
				t.Fatal("publication unexpectedly succeeded")
			}
		} else {
			requireNoError(t, prepared.Err)
		}
		channels = StartSourceRelayManager(ctx, root)
		outcome, err = c.RecoverMoveManagedControlled(ctx, &admission, tcLoadMove(t), executor, &channels.Control, LifecycleWorker{Prepared: prepared, FreshMove: tc.fresh})
		requireNoError(t, channels.Shutdown.Shutdown(ctx))
		sessionruntime.WaitForRelayProxiesForTest(t)
		if outcome.Error != nil {
			t.Log(*outcome.Error)
		}
		if tc.fail || tc.cancel || quotaTurn != "" {
			want := "failed"
			if tc.cancel {
				want = "cancelled"
			}
			requests := string(tbReadFile(t, filepath.Join(root, "in-place-move-requests.log")))
			snap = tcRelaySnapshot(t, root)
			saved, loadErr := store.LoadMoveOperation(core.LatchRelaySession)
			requireNoError(t, loadErr)
			if err != nil || outcome.Outcome != want || seeded || tcLoadSession(t).LastProfile != "codex" ||
				strings.Contains(requests, "restart_harness_in_place") || strings.Contains(requests, "submit_front") ||
				snap.OperationalState().InPlaceMoveHold != nil || !stagedSubagentAdmissionOpen(t, root) ||
				(saved != nil && saved.InPlaceState.IsFenced()) {
				t.Fatalf("unwind: %+v %v requests=%s", outcome, err, requests)
			}
			return
		}
	}
	snap = tcRelaySnapshot(t, root)
	// Reopening the stand-in can resume the interrupted active turn.
	// The held prompt must have been discarded, never promoted.
	if !started && !strings.Contains(string(tbReadFile(t, filepath.Join(root, "in-place-move-requests.log"))), "discard_held_move_commands") {
		t.Fatal("missing discard of held queue")
	}
	if seeded != (!started && !tc.noMemory) || fetched != (tc.catalog && !started) || daemonRequests.Load() != 0 || (started && !readLaunch) || err != nil || outcome.Outcome != "completed" || tcLoadSession(t).LastProfile != "other" ||
		snap.OperationalState().InPlaceMoveHold != nil || !stagedSubagentAdmissionOpen(t, root) ||
		len(snap.QueuedPrompts) != 0 || (snap.ActivePrompt != nil && snap.ActivePrompt.CommandID == "queued-turn") {
		t.Fatalf("settled: %+v %v queued=%v active=%v", outcome, err, snap.QueuedPrompts, snap.ActivePrompt)
	}
}

// The replacement's own store entry is the helper that seeds project memory
// after the stop, so preparing the replacement neither publishes a helper nor
// can fail on one.
func TestPrepareRestartWorkerWindowsMemorySeed(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_RESTART_SEED"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	c, _, backend, _ := windowsInPlaceMoveFixture(t)
	const id = core.LatchRelaySession
	source := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	digest, err := core.WorkerExecutableDigest(source)
	requireNoError(t, err)
	prepare := func(disabled, failEnsure bool) (*PreparedWorker, []string) {
		c.State.Sessions.IndexMut(id).NoProjectMemory = disabled
		var commands []string
		e := &checkpointTestsExecutor{execute: func(cmd *core.CommandSpec) (core.CommandOutput, error) {
			commands = append(commands, cmd.Purpose+": "+strings.Join(cmd.Args, " "))
			if cmd.Purpose == "detect target platform" {
				return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
			}
			if failEnsure && strings.Contains(strings.Join(cmd.Args, " "), "ensure") {
				return core.CommandOutput{}, errors.New("helper unavailable")
			}
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}, executeWithStdin: func(_ *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
			_, err := io.Copy(io.Discard, input)
			return core.CommandOutput{}, err
		}}
		return c.PrepareRestartWorker(t.Context(), id, e), commands
	}
	enabled, enabledCommands := prepare(false, false)
	defer enabled.Close()
	disabled, disabledCommands := prepare(true, false)
	defer disabled.Close()
	failing, _ := prepare(false, true)
	defer failing.Close()
	requireNoError(t, enabled.Err)
	requireNoError(t, disabled.Err)
	requireNoError(t, failing.Err)
	// Memory on and off prepare the same way, and nothing ensures a helper.
	// Only the private staging name and the size of the launch configuration
	// that project memory adds to differ between runs.
	sizes := regexp.MustCompile(`"--size" "\d+"`)
	names := regexp.MustCompile(`hel\.prepared-upgrade-stage-[0-9a-f]+`)
	normalize := func(commands []string) []string {
		out := make([]string, len(commands))
		for i, command := range commands {
			out[i] = sizes.ReplaceAllString(names.ReplaceAllString(command, "<pin>"), `"--size" "N"`)
			if strings.Contains(command, `"ensure"`) {
				t.Errorf("preparing the replacement ensured a helper: %s", command)
			}
		}
		return out
	}
	if on, off := normalize(enabledCommands), normalize(disabledCommands); !slices.Equal(on, off) {
		t.Errorf("project memory changed the preparation:\n%q\n%q", on, off)
	}
	if disabled.Seed != nil || enabled.Seed == nil || failing.Seed == nil || failing.Candidate == nil {
		t.Fatalf("seed on=%v off=%v failing=%v candidate=%v", enabled.Seed, disabled.Seed, failing.Seed, failing.Candidate)
	}
	// The seed runs from the store entry the candidate's own verify used,
	// never from the private pin.
	entry := `\hel.exe"`
	var verify string
	for _, command := range enabledCommands {
		if strings.HasPrefix(command, "verify shared Mjolnir worker: ") {
			verify = command
		}
	}
	_, after, _ := strings.Cut(verify, "worker-binaries\\"+digest)
	if after == "" || !strings.HasPrefix(after, entry) {
		t.Fatalf("no store entry for digest %s in verify command %q", digest, verify)
	}
	storeEntry := `".local\share\hel\worker-binaries\` + digest + `\hel.exe" "worker" "--hel-run" "windows-memory-seed"`
	var ran []string
	record := func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		ran = append(ran, strings.Join(cmd.Args, " "))
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}
	run := &checkpointTestsExecutor{execute: record, executeWithStdin: func(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		_, err := io.Copy(io.Discard, input)
		requireNoError(t, err)
		return record(cmd)
	}}
	requireNoError(t, workerstaging.InstallPreparedWindowsMemorySeed(run, &backend, id, t.TempDir(), `C:\work\repo\.mj`, enabled.Seed, core.MemorySeedAttempt{Boot: "boot", Sequence: 1}))
	if len(ran) != 2 {
		t.Fatalf("seed commands = %q", ran)
	}
	for _, command := range ran {
		if !strings.Contains(command, storeEntry) || strings.Contains(command, enabled.Candidate.Name()) || strings.Contains(command, `"ensure"`) {
			t.Errorf("seed command does not run from the candidate's store entry: %s", command)
		}
	}
}

// A live worker's replacement seeds project memory after the stop from the
// store entry it was staged from. The pass under the worker permit publishes
// and uploads nothing, and a second staging in the same pass (the worker
// started again after the install) or one for a worker that died between the
// two passes still has the helper.
func TestWindowsReplacementSeedsTheProfileFromItsOwnStoreEntry(t *testing.T) {
	const marker = "MJ_TEST_WINDOWS_REPLACEMENT_SEED"
	if os.Getenv(marker) == "" {
		targets.NewIsolatedTest(targets.TestName("controller::tests", t.Name())).IsolatedStore(t.TempDir()).Env(marker, "1").Run(t)
		return
	}
	c, _, backend, root := windowsInPlaceMoveFixture(t)
	const id = core.LatchRelaySession
	source := filepath.Join(t.TempDir(), "hel.exe")
	requireNoError(t, os.WriteFile(source, []byte(core.WorkerBuildStamp()), 0600))
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityLocal{Path: source}},
	}})
	digest, err := core.WorkerExecutableDigest(source)
	requireNoError(t, err)
	var commands []string
	record := func(cmd *core.CommandSpec) (core.CommandOutput, error) {
		if cmd.Purpose == "detect target platform" {
			return core.CommandOutput{Stdout: []byte("AMD64\r\n")}, nil
		}
		commands = append(commands, cmd.Purpose+": "+strings.Join(cmd.Args, " "))
		switch cmd.Purpose {
		case "inspect worker launch state":
			return core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, nil
		case "read worker launch state":
			return core.CommandOutput{Stdout: []byte("{}"), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
	}
	e := &checkpointTestsExecutor{execute: record, executeWithStdin: func(cmd *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		_, err := io.Copy(io.Discard, input)
		requireNoError(t, err)
		return record(cmd)
	}}
	p := c.PrepareRestartWorker(t.Context(), id, e)
	defer p.Close()
	requireNoError(t, p.Err)
	admitted := len(commands)
	lifecycle := LifecycleWorker{Prepared: p}
	stage := func() error {
		return store.WorkerTestScope(t.Context(), id, func(ctx context.Context) error {
			_, err := lifecycle.stage(ctx, &c, id, &backend, root, e, workerstaging.WorkerFilePreparationRefreshProfile, workerstaging.LaunchHistoryStored{}, nil)
			return err
		})
	}
	requireNoError(t, stage())
	// The worker starts again in the same pass, on the installed binary.
	requireNoError(t, stage())
	var seedStages, seedPublishes, promotes int
	for _, command := range commands[admitted:] {
		purpose, line, _ := strings.Cut(command, ": ")
		if purpose == "install the prepared Mjolnir worker" {
			promotes++
		}
		if strings.Contains(line, `"ensure"`) || slices.Contains([]string{"stage replacement Mjolnir worker", "publish and link Mjolnir worker", "publish shared Mjolnir worker"}, purpose) {
			t.Errorf("the pass under the worker permit published a helper: %s", command)
		}
		if !strings.Contains(line, `"windows-memory-seed"`) {
			continue
		}
		if !strings.Contains(line, `".local\share\hel\worker-binaries\`+digest+`\hel.exe" "worker" "--hel-run"`) {
			t.Errorf("seed did not run from the replacement's store entry: %s", command)
		}
		if promotes != 1 {
			t.Errorf("seed ran before the pin was promoted, or after a second promotion: %s", command)
		}
		switch {
		case strings.Contains(line, `"--operation" "stage"`):
			seedStages++
		case strings.Contains(line, `"--operation" "publish"`):
			seedPublishes++
		}
	}
	if seedStages != 2 || seedPublishes != 2 {
		t.Errorf("seed stages=%d publishes=%d, want 2 and 2 in %q", seedStages, seedPublishes, commands[admitted:])
	}
}
