// Port of the compact-archive and cross-target Move capture tests of
// mj-controller/src/controller/checkpoint/tests.rs.

package controller

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestSuspendedArchiveSerializesCompactToolAndTerminalBodies(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInCloseCutChild(t, core.LateHarnessNotification) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	dataDir := core.CurrentDataLayout().Root()
	relayRoot := filepath.Join(dataDir, "relay")
	requireNoError(t, os.MkdirAll(relayRoot, 0o777))
	relay, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	for _, observation := range []core.RelayObservation{
		core.RelayObservationSessionOpened{
			NativeSessionID:               "native-session",
			NativeContinuityLost:          false,
			ReplacedUnusedNativeSessionID: nil,
			Resumed:                       true,
		},
		core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}},
	} {
		_, err := relay.RecordObservation(observation)
		requireNoError(t, err)
	}
	fullBodyBytes := 0
	for turn := int64(1); turn <= 2; turn++ {
		_, err := relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: turn})
		requireNoError(t, err)
		output := strings.Repeat("tool output\n", 8*1024)
		var patch strings.Builder
		for line := range 8192 {
			fmt.Fprintf(&patch, "changed line %04d\n", line)
		}
		rawInput := strings.Repeat("i", 64*1024)
		tool := map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": fmt.Sprintf("edit-%d", turn),
			"title": "Edit", "kind": "edit", "status": "completed",
			"content": []any{
				map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": output}},
				map[string]any{"type": "diff", "path": "notes.txt", "newText": patch.String()},
			},
			"rawInput": rawInput,
		}
		encodedTool, err := core.SerdeJSON(tool)
		requireNoError(t, err)
		fullBodyBytes += len(encodedTool)
		recordLatchSessionUpdate(t, relay, string(encodedTool))
		terminalID := fmt.Sprintf("unclaimed-%d", turn)
		terminalOutput := strings.Repeat("one\n", 64*1024)
		exitCode := uint32(1)
		terminal := core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
			TerminalID: terminalID,
			Output:     core.NewPackedText(terminalOutput),
			Truncated:  false,
			ExitCode:   &exitCode,
			Signal:     nil,
		})
		encodedTerminal, err := core.SerdeJSON(terminal)
		requireNoError(t, err)
		fullBodyBytes += len(encodedTerminal)
		_, err = relay.RecordObservation(core.RelayObservationTerminalOutput{
			TerminalID: terminalID,
			Output:     terminalOutput,
			Truncated:  false,
			ExitCode:   &exitCode,
			Signal:     nil,
		})
		requireNoError(t, err)
		_, err = relay.RecordObservation(core.RelayObservationHarnessTurnSettled{
			Autonomous:     nil,
			Origin:         nil,
			PromptInFlight: false,
		})
		requireNoError(t, err)
	}
	relay.Shutdown()

	controller, channels, handle := CloseCutController(t, ctx, core.SessionStateClosing)
	WaitUntilTheActorServesAgain(ctx, handle)
	manifest := checkpoint.Manifest{
		Files:               MirrorGitParts(core.LatchRelaySession, []string{"project"}),
		RepositoriesCovered: []string{"project"},
		PrimaryRepository:   nil,
		WorkerFieldsOrdinal: 0,
		Trigger:             "suspend",
		Git:                 core.GitCaptureCaptured{},
		GitOrdinal:          nil,
		GitOrdinals:         map[string]uint64{},
		RetainedCheckouts:   map[string]string{},
		GitCaptureTimes:     nil,
		HistoryOnly:         false,
		GitNotices:          []string{},
	}
	encodedManifest, err := core.SerdeJSON(manifest)
	requireNoError(t, err)
	_, err = store.PublishTestGeneration(core.LatchRelaySession, 1, 0, "compact", string(encodedManifest), false)
	requireNoError(t, err)
	requireNoError(t, store.RecordSuspendGeneration(core.LatchRelaySession, 1, false))
	record := controller.State.Sessions.GetShared(core.LatchRelaySession)
	generation := int64(1)
	selected, err := selectRestoreSource(record, &controller.Config, restoreScopeFullRestore, &generation)
	requireNoError(t, err)
	openedOrdinal := (*uint64)(nil)
	selected.MirrorFields.NativeUseEvidence = &core.NativeSessionUseEvidence{
		Version:         1,
		NativeSessionID: "barrier-native",
		OpenedOrdinal:   openedOrdinal,
		Usage:           core.NativeSessionUseUsed,
	}
	var prepared preparedMirrorArchive
	var prepareErr error
	store.WorkerTestScopeAsync(ctx, core.LatchRelaySession, func(ctx context.Context) struct{} {
		owner, err := store.Require(ctx, core.LatchRelaySession)
		requireNoError(t, err)
		admission := owner.Admission()
		gate, _ := admission.GateAndSession()
		slot := gate.ProjectMemorySyncSlot(core.LatchRelaySession)
		guard, err := slot.Checkpoint(ctx)
		requireNoError(t, err)
		prepared, prepareErr = controller.prepareMirrorArchive(record, &selected, false, nil, guard, false)
		return struct{}{}
	})
	requireNoError(t, prepareErr)
	shutdownLatchSessionManager(ctx, t, channels)
	verified, err := checkpoint.VerifyArchiveStreaming(prepared.Archive.Path)
	requireNoError(t, err)
	if verified.Manifest.Session.NativeSessionID != "barrier-native" {
		t.Fatalf("native session id = %q", verified.Manifest.Session.NativeSessionID)
	}
	restored, err := transcript.MaterializedSessionFromCanonical(core.LatchRelaySession, &verified.CanonicalSession)
	requireNoError(t, err)
	trimmed := 0
	for _, item := range restored.Transcript {
		if core.TranscriptBodyDetailTrimmed(item.Body) {
			trimmed++
		}
	}
	if trimmed != 4 {
		t.Fatalf("trimmed items = %d, want 4", trimmed)
	}
	archive, err := zip.OpenReader(prepared.Archive.Path)
	requireNoError(t, err)
	defer archive.Close()
	var canonicalBytes uint64
	found := false
	for _, file := range archive.File {
		if file.Name == "canonical/session.json" {
			canonicalBytes = file.UncompressedSize64
			found = true
		}
	}
	if !found {
		t.Fatal("the archive has no canonical/session.json")
	}
	if canonicalBytes*5 >= uint64(fullBodyBytes) {
		t.Fatalf("%d of %d", canonicalBytes, fullBodyBytes)
	}
	database, err := store.OpenConnectionReadOnly(store.DatabasePath())
	requireNoError(t, err)
	defer database.Close()
	var bodyBytes uint64
	requireNoError(t, database.QueryRow(
		"SELECT sum(length(CAST(body_json AS BLOB))) FROM materialized_transcript_items WHERE session_id = ?1",
		core.LatchRelaySession,
	).Scan(&bodyBytes))
	if bodyBytes*5 >= uint64(fullBodyBytes) {
		t.Fatalf("%d of %d", bodyBytes, fullBodyBytes)
	}

	details := filepath.Join(dataDir, "tool-details", core.LatchRelaySession+".mjtd")
	if _, err := os.Stat(details); err != nil {
		t.Fatalf("the tool details were not written: %v", err)
	}
	requireNoError(t, store.DeleteSession(core.LatchRelaySession))
	if _, err := os.Stat(details); err == nil {
		t.Fatal("the tool details outlived the session")
	}
}

// syncPeerScript is the Python peer the cross-target Move test puts between
// the daemon and the stand-in relay. It answers the sync requests from the
// stand-in's own fields and forwards every other request. Rust runs the test
// binary with `--exact stand_in_relay::latch_relay_child_serves_stdio`; Go
// selects the same relay with `-test.run`.
const syncPeerScript = `import base64, hashlib, json, os, subprocess, sys, threading
exe, root = sys.argv[1:3]
env = os.environ.copy()
env['MJ_TEST_LATCH_RELAY_ROOT'] = root
# The original worker predates the fence. A replacement can answer only
# after it accepts its launch, even if its settings are already published.
fence = os.path.join(root, 'worker-launch-state.json')
if os.path.exists(fence):
    with open(fence) as f:
        launch = json.load(f)
    if launch['state'] != 'accepted':
        sys.exit(1)
    with open(launch['boot_inputs']) as f:
        if json.load(f).get('run_mode') == 'checkpoint_only':
            env['MJ_TEST_LATCH_CHECKPOINT_ONLY'] = '1'
output_lock = threading.Lock()
child = subprocess.Popen([exe, '-test.run', '^TestLatchRelayChildServesStdio$', '-test.v'], stdin=subprocess.PIPE, stdout=subprocess.PIPE, env=env, text=True, bufsize=1)
def forward():
    for line in child.stdout:
        if line.startswith('{'):
            with output_lock:
                sys.stdout.write(line); sys.stdout.flush()
threading.Thread(target=forward, daemon=True).start()
fields = json.dumps({'ordinal':0,'assessment_state':None,'notification_stack':None,'mailbox':{'mailbox':{},'wake_prompts':{}},'native_use_evidence':None,'pending_prompt_context':None}, separators=(',', ':')).encode()
for line in sys.stdin:
    req = json.loads(line)
    method = req['request']['method']
    params = req['request'].get('params', {})
    if method == 'prepare_sync':
        git = [{'id':r['id'],'capture':{'type':'retained','checkout':r['checkout']}} for r in params['repositories']]
        payload = {'type':'sync_prepared','data':{'prepare_id':'fixture','files':[{'path':'fields.json','sync_type':'whole_file','inode':None,'delta':{'type':'whole','len':len(fields),'sha256':hashlib.sha256(fields).hexdigest()}}],'worker_fields_ordinal':0,'git':git}}
    elif method == 'read_sync_range':
        payload = {'type':'sync_range','data':{'data':base64.b64encode(fields[params['offset']:params['offset']+params['len']]).decode()}}
    elif method == 'release_sync':
        payload = {'type':'sync_released'}
    else:
        child.stdin.write(line); child.stdin.flush(); continue
    with output_lock:
        print(json.dumps({'request_id':req['request_id'],'protocol_version':req['protocol_version'],'result':'ok','payload':payload}),flush=True)
`

// recordingExecutor records the purpose of every command and runs the
// streamed export in this process.
type recordingExecutor struct {
	checkpointTestsExecutor
	mutex         sync.Mutex
	purposes      []string
	borrowerStops int
}

func (e *recordingExecutor) StopBorrowedWorkersBeforeQuiesce(context.Context) error {
	e.borrowerStops++
	if e.borrowerStops == 1 {
		return fmt.Errorf("borrower stop refused")
	}
	return nil
}

func newRecordingExecutor() *recordingExecutor {
	executor := &recordingExecutor{}
	executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
		executor.mutex.Lock()
		executor.purposes = append(executor.purposes, command.Purpose)
		executor.mutex.Unlock()
		return core.ProcessExecutor{}.Execute(command)
	}
	executor.executeWithStdin = func(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
		executor.mutex.Lock()
		executor.purposes = append(executor.purposes, command.Purpose)
		executor.mutex.Unlock()
		return core.ProcessExecutor{}.ExecuteWithStdin(command, input)
	}
	return executor
}

// A cross-target Move pins its mirror generation while retaining the source target without
// overwriting the session's existing suspend checkpoint or tearing down the
// source environment before `DestinationOwns` commits.
// Hard-won: live Move overflowed the default worker stack during relay sync.
func TestACrossTargetMoveCaptureKeepsTheSourceTargetAndPreservesSessionCheckpoint(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !checkpointTestsInChild(t, "MJ_TEST_IN_PLACE_CLOSE_CHILD", func(test *targets.IsolatedTest, root string) {
		test.Env(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion)).
			Env("MJ_DATA_DIR", filepath.Join(root, "data")).
			Env("MJ_CONFIG_DIR", filepath.Join(root, "config"))
	}) {
		return
	}
	enableFencedWorkerFixture(t)
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		dataDirectory := os.Getenv("MJ_DATA_DIR")
		relayRoot := filepath.Join(dataDirectory, "workers", core.LatchRelaySession)
		profileHome := filepath.Join(dataDirectory, "profile")
		archiveDirectory := filepath.Join(dataDirectory, "archives")
		for _, directory := range []string{relayRoot, profileHome, archiveDirectory} {
			requireNoError(t, os.MkdirAll(directory, 0o777))
		}
		requireNoError(t, os.MkdirAll(filepath.Join(relayRoot, "profile"), 0o777))
		peer := filepath.Join(dataDirectory, "sync-peer.py")
		requireNoError(t, os.WriteFile(peer, []byte(syncPeerScript), 0o666))
		executable, err := os.Executable()
		requireNoError(t, err)
		proxy := fmt.Sprintf("%s -u '%s' '%s' '%s'", core.PosixQuote(core.TestPython()), peer, executable, relayRoot)
		core.InstallFakeCommand(relayRoot, "hel", fmt.Sprintf("case \"${2:-}\" in proxy) %s ;; esac\nexit 0\n", proxy))
		// The existing checkpoint represents the seeded observations; Move must
		// retain it while publishing its new mirror generation.
		seed, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
		requireNoError(t, err)
		_, err = seed.RecordObservation(core.RelayObservationSessionOpened{
			NativeSessionID:               "native-session",
			NativeContinuityLost:          false,
			ReplacedUnusedNativeSessionID: nil,
			Resumed:                       true,
		})
		requireNoError(t, err)
		_, err = seed.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}})
		requireNoError(t, err)
		seed.Shutdown()
		nativeSessions := filepath.Join(relayRoot, "profile/sessions/2026/08/14")
		requireNoError(t, os.MkdirAll(nativeSessions, 0o777))
		requireNoError(t, os.WriteFile(
			filepath.Join(nativeSessions, "rollout-native-session.jsonl"),
			[]byte("{\"type\":\"session_meta\",\"payload\":{\"id\":\"native-session\"}}\n"),
			0o666,
		))
		input := CheckpointArchiveInput(core.LatchRelaySession, 2, nil, nil)
		CurrentLatchArchiveMetadata(&input)
		installed := WriteCheckpointArchiveInput(archiveDirectory, core.LatchRelaySession, input)

		repository := CommittedRepository(t)
		session := store.CheckpointTestSession(core.LatchRelaySession)
		session.TargetTemplateID = "local"
		// This stand-in has no connection-owned project-memory transfer endpoint.
		session.NoProjectMemory = true
		session.ProjectDirectory = &repository
		session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(dataDirectory, "workers", core.LatchRelaySession)}
		session.Checkpoint = &installed
		requireNoError(t, store.SaveSession(&session))

		// `validate_move_checkpoint` re-reads the configuration from disk and
		// compares its fingerprint, so the controller's config has to be the
		// persisted one.
		config, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, profileHome)
			config.Targets["local"] = core.TargetTemplateLocalBare{}
			github := "example/project"
			config.Bundles["project"] = core.ProjectBundle{
				PrimaryRepo: "project",
				Repositories: []core.ProjectRepository{{
					ID:           "project",
					Github:       &github,
					Local:        nil,
					Destination:  "project",
					GitRef:       nil,
					MbxNamespace: nil,
				}},
			}
			return struct{}{}, nil
		})
		requireNoError(t, err)

		state := core.NewStateState()
		state.EnvironmentOwners.Insert(core.LatchRelaySession, core.LatchRelaySession)
		state.Sessions.Insert(core.LatchRelaySession, session)
		controller := Controller{Config: config, State: state}

		profileID := "codex"
		targetTemplateID := "local"
		additionalMounts := []core.AdditionalMount{}
		selection := core.MoveSelection{
			Consent:                 core.SuspendConsent{},
			SkipKeepPaths:           nil,
			ClearResourceAllocation: false,
			SessionID:               core.LatchRelaySession,
			ProfileID:               &profileID,
			TargetTemplateID:        &targetTemplateID,
			AdditionalMounts:        &additionalMounts,
			ResourceAllocation:      nil,
		}
		fingerprint, err := controller.moveConfigurationFingerprint(&selection)
		requireNoError(t, err)
		// Preparing a Move from the unavailable harness requires consent.
		operation := core.MoveOperation{
			AcceptedOrigins:              nil,
			QuotaStopReason:              nil,
			QuotaCompletedCommandID:      nil,
			QuotaContinuation:            nil,
			PreparedDestination:          nil,
			AcceptedPreparation:          nil,
			AcknowledgeInterruption:      true,
			TransferRoute:                nil,
			Consent:                      core.SuspendConsent{},
			SkipKeepPaths:                nil,
			GrantedKeys:                  nil,
			GrantedEc2Rules:              nil,
			InPlaceContinuationCommandID: nil,
			InPlaceState:                 core.InPlaceMoveState{Kind: core.InPlaceMoveStateUnfenced},
			DeferredEnvironmentChanges:   nil,
			SourceSnapshot:               nil,
			InPlace:                      false,
			SourceCheckpointOnly:         false,
			OperationID:                  "move-cross-target-capture",
			Selection:                    selection,
			SourceProfileID:              "codex",
			SourceTargetTemplateID:       "local",
			SourceTarget:                 session.Target,
			SourceNativeSessionID:        session.NativeSessionID,
			InheritedResourceAllocation:  nil,
			InheritedAdditionalMounts:    nil,
			SourceAdditionalMounts:       nil,
			SourceResourceAllocation:     nil,
			DestinationTarget:            nil,
			DestinationNativeSessionID:   nil,
			DestinationStoreID:           nil,
			ConfigurationFingerprint:     fingerprint,
			Checkpoint:                   nil,
			RecoverySession:              nil,
			Queue:                        core.ResumeQueueDispositionDiscard,
			Phase:                        core.MovePhaseCapturing,
			QueueAdmissionStarted:        false,
			QueueAdmissionFinished:       false,
			CancellationRequested:        false,
			CreatedAt:                    "2026-08-14T12:00:00Z",
			UpdatedAt:                    "2026-08-14T12:00:00Z",
			Error:                        nil,
		}
		requireNoError(t, store.SaveMoveOperation(&operation))

		channels := spawnLatchSessionManager(ctx, t)
		channels.Control.InstallSyncRepositoryProvider(func(_ string, repositories *[]core.SyncRepository) (sessionruntime.SyncInputs, error) {
			if repositories == nil {
				return sessionruntime.SyncInputsFromRepositories(nil), nil
			}
			return sessionruntime.SyncInputsFromRepositories(*repositories), nil
		})
		unready := filepath.Join(relayRoot, "test-native-not-ready")
		requireNoError(t, os.WriteFile(unready, nil, 0o600))
		target := LatchRelayTarget(relayRoot, nil, ReleaseSupportSupported, false)
		target.Spec = core.NewCommandSpec(core.TestPython(), []string{"-u", peer, executable, relayRoot})
		sendLatchTargets(t, channels, target)
		executor := newRecordingExecutor()
		admission := store.SessionAdmission(core.LatchRelaySession)
		capture := func() (bool, error) {
			return controller.suspendSessionForMove(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, &operation,
				SourceTargetDispositionRetainForInPlaceSwap, MoveSourceRelay{})
		}
		// Move must settle the old Suspend before preparing a checkpoint-only
		// source, or it will mistake its own worker for a pending Suspend.
		stale := core.SuspendCapture{Operation: "attached-suspend", Checkout: repository, SkipCheckoutHolders: true}
		requireNoError(t, core.WorkerSuspendWrite(relayRoot, core.WorkerSuspendAccepted, stale))
		request := core.SuspendRequest{Operation: stale.Operation, Checkout: repository}
		requireNoError(t, core.WorkerSuspendWrite(relayRoot, core.WorkerSuspendRequest, request))
		_, err = capture()
		requireErrorContains(t, err, "in-flight")
		if operation.SourceCheckpointOnly {
			t.Fatal("Move prepared its source before checking the pending Suspend")
		}
		requireNoError(t, os.Remove(filepath.Join(relayRoot, core.WorkerSuspendRequest)))

		// The old harness has stopped by the time a recovery worker can
		// refuse quiescence. Only a new harness launch can restore it.
		execute := executor.execute
		executor.execute = func(command *core.CommandSpec) (core.CommandOutput, error) {
			if command.Purpose == "start detached Mjolnir worker" {
				if err := os.Remove(unready); err != nil && !os.IsNotExist(err) {
					return core.CommandOutput{}, err
				}
				return core.CommandOutput{}, sessionruntime.UnsealedSuspendRefusal{}
			}
			return execute(command)
		}
		// Hand off before the first probe of the retained harness.
		executor.beginResumable = func() error {
			saved, err := store.LoadMoveOperation(core.LatchRelaySession)
			if err != nil {
				return err
			}
			if saved.Error != nil {
				return errors.New("handoff before harness restoration")
			}
			return nil
		}
		_, refusal := capture()
		requireErrorContains(t, refusal, "refused to quiesce")
		executor.execute = execute
		executor.beginResumable = nil
		stored, err := store.LoadMoveOperation(core.LatchRelaySession)
		requireNoError(t, err)
		if stored.Error == nil || !strings.Contains(*stored.Error, "refused to quiesce") {
			t.Fatalf("Move lost its first refusal: %+v", stored)
		}
		lifecycleCRequireDurableState(t, core.LatchRelaySession, core.SessionStateClosing, "")
		refused, err := worker.ReadLaunchRecord(relayRoot)
		requireNoError(t, err)
		pending, err := store.LoadWorkerRestart(core.LatchRelaySession)
		requireNoError(t, err)
		if refused.State != worker.LaunchPending || pending == nil || pending.OperationID != refused.OperationID {
			t.Fatalf("refused launch %+v does not match the pending restart %+v", refused, pending)
		}
		restored, err := controller.RecoverMoveManagedControlled(ctx, &admission, *stored, executor, &channels.Control, LifecycleWorker{})
		requireNoError(t, err)
		if restored.Outcome != "failed" || controller.State.Sessions.Index(core.LatchRelaySession).State != core.SessionStateRunning {
			t.Fatalf("recovery did not restore the source: %+v", restored)
		}
		replacement, err := worker.ReadLaunchRecord(relayRoot)
		requireNoError(t, err)
		if replacement.State != worker.LaunchAccepted || replacement.OperationID == refused.OperationID {
			t.Fatalf("recovery did not replace the refused launch: %+v", replacement)
		}
		operation.Error = nil
		requireNoError(t, store.SaveMoveOperation(&operation))
		launch, err := core.WorkerLaunchConfigRead(filepath.Join(relayRoot, core.FencedWorkerSettingsFile))
		requireNoError(t, err)
		if launch.RunMode != core.WorkerRunModeHarness || launch.SuspendCapture != nil {
			t.Fatalf("Move left the source in %v after refusal: %v", launch.RunMode, launch.SuspendCapture)
		}
		if _, err := os.Stat(filepath.Join(relayRoot, core.WorkerSuspendAccepted)); !os.IsNotExist(err) {
			t.Fatalf("accepted stop remained after rollback: %v (%v)", err, refusal)
		}

		// Retry with the restored, idle harness. The checkpoint worker
		// must not start until the daemon can stop the borrowers.
		operation.AcknowledgeInterruption = false
		operation.SourceCheckpointOnly = false
		_, refusal = capture()
		requireErrorContains(t, refusal, "borrower stop refused")
		if state := controller.State.Sessions.Index(core.LatchRelaySession).State; state != core.SessionStateRunning {
			t.Fatalf("borrower failure left the parent in %v", state)
		}
		deferred, err := capture()
		requireNoError(t, err)
		if stops := executor.borrowerStops; stops != 2 {
			t.Fatalf("borrower stops = %d, want one per accepted parent stop", stops)
		}
		accepted, present, err := core.WorkerSuspendRead[core.SuspendCapture](relayRoot, core.WorkerSuspendAccepted)
		requireNoError(t, err)
		if !present || accepted.Operation == stale.Operation || accepted.SkipCheckoutHolders {
			t.Fatalf("Move did not record a fresh strict capture: %+v", accepted)
		}
		shutdownLatchSessionManager(ctx, t, channels)

		if deferred {
			t.Fatal("a retained target has no deferred storage cleanup")
		}
		sealed := controller.State.Sessions.GetShared(core.LatchRelaySession)
		if sealed.State != core.SessionStateClosing {
			t.Fatalf("state = %v", sealed.State)
		}
		if sealed.Checkpoint == nil || !reflect.DeepEqual(*sealed.Checkpoint, installed) {
			t.Fatalf("checkpoint = %+v, want %+v", sealed.Checkpoint, installed)
		}
		if !reflect.DeepEqual(sealed.Target, session.Target) {
			t.Fatalf("target = %+v, want %+v", sealed.Target, session.Target)
		}
		if operation.Checkpoint != nil {
			t.Fatal("cross-target Move must not install a daemon checkpoint row")
		}
		if operation.SourceSnapshot != nil {
			t.Fatal("the Move holds a source snapshot")
		}
		published, err := store.LoadPublishedGeneration(core.LatchRelaySession)
		requireNoError(t, err)
		if published == nil {
			t.Fatal("no generation was published")
		}
		pinned, err := store.LoadSuspendGeneration(core.LatchRelaySession)
		requireNoError(t, err)
		if pinned == nil || *pinned != (store.SuspendGeneration{Generation: published.Generation, HistoryOnly: false}) {
			t.Fatalf("suspend generation = %+v, published %d", pinned, published.Generation)
		}
		// The durable record has to agree: recovery reads it, not this process.
		persistedState, err := store.LoadState()
		requireNoError(t, err)
		persisted := persistedState.Sessions.GetShared(core.LatchRelaySession)
		if persisted.State != core.SessionStateClosing {
			t.Fatalf("persisted state = %v", persisted.State)
		}
		if !reflect.DeepEqual(persisted.Target, session.Target) {
			t.Fatalf("persisted target = %+v, want %+v", persisted.Target, session.Target)
		}
		if persisted.Checkpoint == nil || !reflect.DeepEqual(*persisted.Checkpoint, installed) {
			t.Fatalf("persisted checkpoint = %+v, want %+v", persisted.Checkpoint, installed)
		}

		executor.mutex.Lock()
		purposes := append([]string(nil), executor.purposes...)
		executor.mutex.Unlock()
		for _, purpose := range purposes {
			lowered := strings.ToLower(purpose)
			if strings.Contains(lowered, "remove exact") || strings.Contains(lowered, "delete") || strings.Contains(lowered, "retire") {
				t.Fatalf("cross-target Move capture must not tear down the source before DestinationOwns, but it ran %s (all: %v)",
					core.RustDebugString(purpose), purposes)
			}
		}
		for _, purpose := range purposes {
			if strings.Contains(purpose, "podman") {
				t.Fatalf("no container command ran at all: %v", purposes)
			}
		}
	})
}
