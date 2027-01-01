// Port of mj-daemon/src/controller_tests/move_session.rs: tests of
// `mj_controller::controller::move_session` whose checks reach into the
// daemon layer, so they live in mj-daemon. Rust compiles the module only on
// Unix, because every test and helper starts a Unix stand-in relay or shell
// fixture; these tests skip elsewhere.
//
// The fixtures (`in_place_fixture`, `in_place_operation`,
// `source_recovery_operation`, `start_source_relay_manager`, the recording
// executor) are exported by go/internal/controller/
// controller_move_session_test_fixtures.go.

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/BrokkAi/acp-go"
	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// moveSessionModule is `module_path!()` of controller_tests/move_session.rs.
const moveSessionModule = "mj_daemon::controller_tests::move_session"

func TestMoveProviderChangeIsRefusedBeforeEitherAdmission(t *testing.T) {
	if !moveSessionIsolatedOnEachPlacement(t, "MJ_MOVE_PROVIDER_TRANSPORT_CHILD") {
		return
	}
	installIsolatedWriter(t)
	ctx := t.Context()
	var fixture controller.InPlaceFixture
	switch currentFencedPlacement(t) {
	case fencedOnLocalBare:
		fixture = controller.TestFixturesInPlaceFixture(core.HarnessKindCodex, core.HarnessKindCodex)
	case fencedInContainer:
		fixture = controller.TestFixturesInPlaceFixtureInContainer(core.HarnessKindCodex, core.HarnessKindCodex, installStandInContainer(t))
		// A container session records its workspace, not a raw project
		// directory that another machine could not open.
		workspace, err := core.NewContainerWorkspace(core.LatchRelaySession)
		moveSessionMust(t, err)
		session := fixture.Controller.State.Sessions.IndexMut(core.LatchRelaySession)
		session.ContainerWorkspace = &workspace
		session.ProjectDirectory = nil
		moveSessionMust(t, store.SaveSession(session))
	}
	defer fixture.Drop()
	moveSessionMust(t, fixture.Controller.Config.Save())
	selection := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile).Selection
	catalog := profilecatalog.NewProfileCatalog(ctx)
	prepared, err := fixture.Controller.PrepareMoveSessionControlled(ctx, catalog, selection, core.ProcessExecutor{}, nil, nil)
	moveSessionMust(t, err)
	profile := fixture.Controller.Config.Profiles[controller.InPlaceDestinationProfile]
	moveSessionMust(t, os.WriteFile(filepath.Join(profile.Home, "config.toml"), []byte("model_provider = \"ollama\"\n"), 0o600))
	remote, err := sessionruntime.SpawnRemoteSessionManager(ctx)
	moveSessionMust(t, err)
	defer remote.Shutdown.Close()
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	defer func() {
		if err := upgrades.Shutdown(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	state := runtimeStateNewWithControllerLoader(remote.Control, fixture.Controller, recovery, upgrades.Observer(), controller.ControllerLoad)
	request := core.MoveSessionRequest{Preparation: prepared, ExpectedProvider: core.QuotaProviderOpenAI{}, AcknowledgeInterruption: true}

	api := startTestHTTPAPI(t, state)
	_, err = api.HTTP.StartSessionLifecycle(ctx, client.SessionLifecycleRequestMove{Request: request})
	var apiErr *client.HttpApiError
	if !errors.As(err, &apiErr) || apiErr.Code == nil || *apiErr.Code != core.MoveProviderChangedCode {
		t.Fatalf("terminal admission error = %#v, want provider-changed HTTP refusal", err)
	}
	api.Stop(t)

	action := server.ControllerActionMove{Request: &request}
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	defer answer.Drop()
	spawn := phoneActionSpawn{action: action, control: phoneActionControlForAction(action), daemonRuntime: state, sessions: state.sessionManager}
	err = runPhoneAction(ctx, &spawn, &reply)
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("phone admission error = %v, want refusal", err)
	}
	if code, ok := refusal.Code(); !ok || code != core.MoveProviderChangedCode {
		t.Fatalf("phone refusal code = %q, present %t", code, ok)
	}
	if reply == nil {
		t.Fatal("phone action acknowledged a refused Move")
	}
	operation, err := store.LoadMoveOperation(selection.SessionID)
	moveSessionMust(t, err)
	if operation != nil {
		t.Fatalf("refused Move left an operation: %+v", operation)
	}
}

// moveSessionChild is `IsolatedTest::new(test_name(..))` for the calling test
// with its own store and the fake worker dispatcher.
func moveSessionChild(t *testing.T) *targets.IsolatedTest {
	t.Helper()
	child := targets.NewIsolatedTest(targets.TestName(moveSessionModule, t.Name())).
		Env("MJ_WORKER_BINARY", controller.FakeWorkerDispatcher()).
		IsolatedStore(t.TempDir())
	switch t.Name() {
	case "TestRetryingAnInterruptedInPlaceMoveResumesTheSameOperation", "TestInPlaceMoveChecksActiveWorkBeforeStagingAndCancelsWhenAcknowledged", "TestInPlaceMovePreservesSourceProfileFilesWhenWorkerRefusesRestart", "TestInPlaceMovePreservesFresherCodexLoginWhenDestinationIsPromoted", "TestQuotaMovePreservesIdleActiveGoalAtBothAdmissionGates":
		child.Env("MJ_TEST_FENCED_RELAY", "1")
	}
	return child
}

// moveSessionIsolatedTestChild is `isolated_test_child`: it runs the calling
// test alone in a child with its own store and the test worker binary, and
// reports whether the caller is that child.
func moveSessionIsolatedTestChild(t *testing.T, marker string) bool {
	t.Helper()
	if _, isChild := os.LookupEnv(marker); isChild {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(moveSessionModule, t.Name())).
		Env(marker, "1").
		IsolatedStore(t.TempDir()).
		Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()))
	return false
}

// moveSessionIsolatedOnEachPlacement is moveSessionIsolatedTestChild, once on
// each placement this host runs (fencedPlacements): a Windows host refuses
// Move for a local bare session, so there it runs only in the stand-in
// container.
func moveSessionIsolatedOnEachPlacement(t *testing.T, marker string) bool {
	t.Helper()
	if _, isChild := os.LookupEnv(marker); isChild {
		return true
	}
	for _, placement := range fencedPlacements() {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(moveSessionModule, t.Name())).
			Env(marker, "1").
			Env(fencedPlacementKey, string(placement)).
			IsolatedStore(t.TempDir()).
			Env("MJ_WORKER_BINARY", core.TestWorkerExecutable()))
	}
	return false
}

// moveSessionIsolateDispatch is `isolate_in_place_move_dispatch_test`: the
// child records the requests the stand-in worker serves.
func moveSessionIsolateDispatch(t *testing.T) bool {
	t.Helper()
	const marker = "MJ_TEST_RECORD_IN_PLACE_MOVE_REQUESTS"
	if _, isChild := os.LookupEnv(marker); isChild {
		return true
	}
	runIsolatedChild(t, moveSessionChild(t).
		Env(marker, "1").
		Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayIdleMoveProtocol), 10)))
	return false
}

// moveSessionRecordingExecutor is `recording_executor`: the executor the move
// tests use, running mj-worker's checkpoint operations.
func moveSessionRecordingExecutor() *controller.RecordingProcessExecutor {
	return controller.NewRecordingProcessExecutor(controller.WorkerCheckpoint{
		Restore: worker.RestoreFromSpecFile,
	})
}

func moveSessionMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func moveSessionMustRead(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	moveSessionMust(t, err)
	return contents
}

// moveSessionSnapshot is `read_relay_snapshot(root).unwrap()`.
func moveSessionSnapshot(t *testing.T, root string) core.RelayOperationalState {
	t.Helper()
	snapshot, err := worker.ReadRelaySnapshot(root)
	moveSessionMust(t, err)
	return snapshot.OperationalState()
}

// moveSessionOpenRelay is `DurableRelay::open(root, LATCH_RELAY_SESSION, "1.0.0").unwrap()`;
// the test shuts the relay down where Rust drops it.
func moveSessionOpenRelay(t *testing.T, root string) *worker.DurableRelay {
	t.Helper()
	relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
	moveSessionMust(t, err)
	return relay
}

// moveSessionOpenRelayWhenReleased is moveSessionOpenRelay for a relay whose
// manager has just shut down. Shutdown closes the proxy's pipes and lets its
// reaper stop it, as Rust's drop does, so the stand-in relay process still
// holds the journal's lock (opened with a zero busy timeout) until it exits.
func moveSessionOpenRelayWhenReleased(t *testing.T, root string) *worker.DurableRelay {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		relay, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
		if err == nil {
			return relay
		}
		if !strings.Contains(err.Error(), "database is locked") || time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// moveSessionStoreID is the store id of the relay at `root`.
func moveSessionStoreID(t *testing.T, root string) string {
	t.Helper()
	relay := moveSessionOpenRelay(t, root)
	defer relay.Shutdown()
	storeID := relay.OperationalState().StoreID
	if storeID == nil {
		t.Fatal("the relay has no store id")
	}
	return *storeID
}

func moveSessionLoadMove(t *testing.T) core.MoveOperation {
	t.Helper()
	operation, err := store.LoadMoveOperation(core.LatchRelaySession)
	moveSessionMust(t, err)
	if operation == nil {
		t.Fatal("the Move operation is missing")
	}
	return *operation
}

func moveSessionLoadSession(t *testing.T) core.SessionRecord {
	t.Helper()
	record, err := store.LoadSessionRecord(core.LatchRelaySession)
	moveSessionMust(t, err)
	if record == nil {
		t.Fatal("the session record is missing")
	}
	return *record
}

func moveSessionRequireError(t *testing.T, err error, what string) string {
	t.Helper()
	if err == nil {
		t.Fatalf("called `Result::unwrap_err()` on an `Ok` value (%s)", what)
	}
	return errorChainText(err)
}

// moveSessionJSON decodes the file at path as JSON.
func moveSessionJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	var value map[string]any
	moveSessionMust(t, json.Unmarshal(moveSessionMustRead(t, path), &value))
	return value
}

// moveSessionRelayOk is `matches!(response.body, RelayResponseBody::Ok { .. })`.
func moveSessionRelayOk(t *testing.T, response core.RelayResponseEnvelope) {
	t.Helper()
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("%+v", response)
	}
}

// moveSessionSessionUpdate is `serde_json::from_value(json!(..)).unwrap()` of
// a session update.
func moveSessionSessionUpdate(t *testing.T, raw string) acpschema.SessionUpdate {
	t.Helper()
	var update acpschema.SessionUpdate
	moveSessionMust(t, json.Unmarshal([]byte(raw), &update))
	return update
}

// moveSessionSeedQuotaAssessment is `seed_quota_assessment`.
func moveSessionSeedQuotaAssessment(t *testing.T, relay *worker.DurableRelay, id string) {
	t.Helper()
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       id,
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestSubmit{
			CommandID: id,
			Command:   core.RelayCommandPrompt{Prompt: core.PromptBlocks()},
		},
	})
	moveSessionRelayOk(t, response)
	_, err := relay.ClaimPendingCommands(true)
	moveSessionMust(t, err)
	_, err = relay.RecordCommandCompleted(id, core.RelayCommandOutcomePrompt{StopReason: "quota_limit"})
	moveSessionMust(t, err)
	if assessment := relay.OperationalState().Assessment; assessment != nil {
		updated := core.DeepClone(*assessment)
		action := core.AssessmentActionRecoverQuota
		updated.Action = &action
		updated.Status = core.StatusDeferred
		_, err := relay.RecordObservation(core.RelayObservationTurnAssessmentUpdated{Assessment: updated})
		moveSessionMust(t, err)
	}
}

// Hard-won: #1538: a retried Move stored the destination choice as the source settings
func TestMoveOutcomePublishesSafeRecoveryAndClearsItAfterASuccessfulRetry(t *testing.T) {
	if !moveSessionIsolatedTestChild(t, "MJ_MOVE_OUTCOME_CHILD") {
		return
	}
	installIsolatedWriter(t)
	session := store.CheckpointTestSession(controller.MoveQueueSessionID)
	moveSessionMust(t, store.SaveSession(&session))
	ctl := controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
	ctl.State.Sessions.Insert(session.ID, core.DeepClone(session))
	operation := controller.SourceRecoveryOperation(&session)
	var appliedSize core.SessionResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 2, MemoryBytes: 4 << 30}
	var requestedSize core.SessionResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	appliedMounts := []core.AdditionalMount{{Source: "/source", Destination: "/source", Access: core.MountAccessRo}}
	requestedMounts := []core.AdditionalMount{{Source: "/destination", Destination: "/destination", Access: core.MountAccessRw}}
	source := ctl.State.Sessions.GetMut(session.ID)
	var settings core.TargetRuntimeSettings
	if source.TargetRuntime != nil {
		settings = core.DeepClone(*source.TargetRuntime)
	} else {
		settings = core.TargetRuntimeSettingsFromTemplate(controller.ResumeCompatibilityConfig().Targets["local-bare"])
	}
	settings.ContainerSettings = &core.ContainerSettings{
		ResourceAllocation: appliedSize,
		AdditionalMounts:   appliedMounts,
	}
	source.TargetRuntime = &settings
	operation.Selection.ResourceAllocation = requestedSize
	requestedSelection := slicesClone(requestedMounts)
	operation.Selection.AdditionalMounts = &requestedSelection
	for attempt := range 2 {
		captured := ctl.State.Sessions.Index(session.ID)
		operation.CaptureContainerSettings(captured, ctl.State.MoveInheritedSettings(captured))
		moveSessionMust(t, store.AcceptMoveOperation(&operation, attempt == 0, nil))
		current := ctl.State.Sessions.GetMut(session.ID)
		current.ResourceAllocation = requestedSize
		current.AdditionalMounts = slicesClone(requestedMounts)
		_, err := ctl.FinishMoveResult(&operation,
			async.Result[struct{}]{Err: errors.New("destination failed")},
			&controller.RefusingExecutor{Value: "no command"})
		moveSessionMust(t, err)
		recovery := sessiontypes.ViewerMoveRecoveryFromOperation(&operation)
		if recovery == nil {
			t.Fatal("called `Option::unwrap()` on a `None` value")
		}
		if !reflect.DeepEqual(recovery.SourceResourceAllocation, appliedSize) {
			t.Fatalf("source resource allocation = %+v, want %+v", recovery.SourceResourceAllocation, appliedSize)
		}
		if !reflect.DeepEqual(recovery.SourceAdditionalMounts, appliedMounts) {
			t.Fatalf("source additional mounts = %+v, want %+v", recovery.SourceAdditionalMounts, appliedMounts)
		}
	}
	operation.Selection.ResourceAllocation = nil
	operation.Selection.AdditionalMounts = nil
	captured := ctl.State.Sessions.Index(session.ID)
	operation.CaptureContainerSettings(captured, ctl.State.MoveInheritedSettings(captured))
	if !reflect.DeepEqual(operation.InheritedResourceAllocation, requestedSize) {
		t.Fatalf("inherited resource allocation = %+v, want %+v", operation.InheritedResourceAllocation, requestedSize)
	}
	if !reflect.DeepEqual(operation.InheritedAdditionalMounts, requestedMounts) {
		t.Fatalf("inherited additional mounts = %+v, want %+v", operation.InheritedAdditionalMounts, requestedMounts)
	}
	cleared := ctl.State.Sessions.GetMut(session.ID)
	cleared.ResourceAllocation = nil
	cleared.AdditionalMounts = []core.AdditionalMount{}
	recovery := sessiontypes.ViewerMoveRecoveryFromOperation(&operation)
	if recovery == nil {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	if !reflect.DeepEqual(recovery.DestinationResourceAllocation, requestedSize) {
		t.Fatalf("destination resource allocation = %+v, want %+v", recovery.DestinationResourceAllocation, requestedSize)
	}
	if !reflect.DeepEqual(recovery.DestinationAdditionalMounts, requestedMounts) {
		t.Fatalf("destination additional mounts = %+v, want %+v", recovery.DestinationAdditionalMounts, requestedMounts)
	}
	operation.Phase = core.MovePhaseCapturing
	outcome, err := ctl.FinishMoveResult(&operation,
		async.Result[struct{}]{Err: errors.New("private-token at /private/worker")},
		&controller.RefusingExecutor{Value: "Move outcome must not execute a command"})
	moveSessionMust(t, err)
	if outcome.Outcome != "failed" {
		t.Fatalf("outcome = %q, want failed", outcome.Outcome)
	}
	if !reflect.DeepEqual(operation.Error, outcome.Error) {
		t.Fatalf("operation error = %v, want %v", operation.Error, outcome.Error)
	}
	reopened, err := store.LoadState()
	moveSessionMust(t, err)
	record := reopened.Sessions.Index(session.ID)
	if record.State != core.SessionStateRunning {
		t.Fatalf("state = %v, want running", record.State)
	}
	snapshot := server.ViewerSnapshotFromConfigState(&ctl.Config, &reopened, 1)
	var first *server.ViewerSession
	for row := range snapshot.Sessions.Iter() {
		first = row
		break
	}
	if first == nil {
		t.Fatal("the snapshot has no sessions")
	}
	public := server.ApiSessionFromViewer(first, l10n.Localizer{})
	if !public.HasError {
		t.Fatal("the public session has no error")
	}
	if public.Error == nil {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	message := *public.Error
	if !strings.Contains(message, "capturing the source snapshot") {
		t.Fatalf("message = %q", message)
	}
	if !strings.Contains(message, operation.OperationID) {
		t.Fatalf("message = %q does not name %q", message, operation.OperationID)
	}
	if outcome.Recovery == nil {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	if !strings.Contains(message, *outcome.Recovery) {
		t.Fatalf("message = %q does not contain %q", message, *outcome.Recovery)
	}
	if strings.Contains(message, "private-token") {
		t.Fatalf("message = %q", message)
	}
	if strings.Contains(message, "/private/worker") {
		t.Fatalf("message = %q", message)
	}
	if !reflect.DeepEqual(ctl.State.Sessions.Index(session.ID).LastError, record.LastError) {
		t.Fatalf("last error = %v, want %v", ctl.State.Sessions.Index(session.ID).LastError, record.LastError)
	}
	_, err = ctl.FinishMoveResult(&operation, async.Result[struct{}]{},
		&controller.RefusingExecutor{Value: "Move outcome must not execute a command"})
	moveSessionMust(t, err)
	reopened, err = store.LoadState()
	moveSessionMust(t, err)
	if lastError := reopened.Sessions.Index(session.ID).LastError; lastError != nil {
		t.Fatalf("last error = %q, want none", *lastError)
	}
	durable, err := store.LoadMoveOperation(session.ID)
	moveSessionMust(t, err)
	if durable == nil {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	if durable.Error != nil {
		t.Fatalf("durable Move error = %q, want none", *durable.Error)
	}

	// Completing a Move must not clear another operation's error.
	another := "another failure"
	ctl.State.Sessions.GetMut(session.ID).LastError = &another
	_, err = ctl.FinishMoveResult(&operation, async.Result[struct{}]{},
		&controller.RefusingExecutor{Value: "Move outcome must not execute a command"})
	moveSessionMust(t, err)
	reopened, err = store.LoadState()
	moveSessionMust(t, err)
	if lastError := reopened.Sessions.Index(session.ID).LastError; lastError == nil || *lastError != another {
		t.Fatalf("last error = %v, want %q", lastError, another)
	}
}

// Hard-won: #1673: retrying an in-place Move after a lost reload reply minted a new operation that the worker's dispatch hold refused.
//
// An in-place Move whose reload reply was lost keeps its worker hold, which
// only that same Move may settle. Retrying must resume it, never replace it
// with a new Move that the hold refuses and whose record would drop the
// credential fence.
func TestRetryingAnInterruptedInPlaceMoveResumesTheSameOperation(t *testing.T) {
	skipLocalBareOnWindows(t)
	const marker = "MJ_MOVE_RETRY_SAME_OPERATION_CHILD"
	if _, isChild := os.LookupEnv(marker); !isChild {
		for _, phase := range []string{"interrupted", "failed", "queued"} {
			runIsolatedChild(t, moveSessionChild(t).
				Env(marker, "1").
				Env("MJ_MOVE_RETRY_PHASE", phase).
				Env("MJ_TEST_RECORD_IN_PLACE_MOVE_REQUESTS", "1").
				Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)))
		}
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	moveSessionMust(t, fixture.Controller.Config.Save())
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	moveSessionMust(t, os.WriteFile(filepath.Join(relayRoot, "lose-in-place-restart-reply"), []byte("test"), 0o666))
	ctl := &fixture.Controller
	selection := controller.InPlaceOperation(ctl, controller.InPlaceDestinationProfile).Selection
	catalog := profilecatalog.NewProfileCatalog(ctx)
	executor := moveSessionRecordingExecutor()
	admission := store.SessionAdmission(core.LatchRelaySession)
	attempt := func(preparation core.MovePreparation) core.MoveSessionRequest {
		return core.MoveSessionRequest{Preparation: preparation, Queue: nil, AcknowledgeInterruption: false}
	}
	runtimeFor := func(channels *sessionruntime.SessionManagerChannels) *RuntimeState {
		return moveTestRuntime(t, controller.Controller{Config: core.DeepClone(ctl.Config), State: ctl.State}, channels.Control)
	}

	// The worker commits the reload, then its reply is lost.
	channels := controller.StartSourceRelayManager(ctx, relayRoot)
	state := runtimeFor(channels)
	preparation, err := state.PrepareMoveSession(ctx, selection)
	moveSessionMust(t, err)
	firstID := preparation.OperationID
	outcome, err := ctl.MoveSessionManagedControlledWithAdmission(ctx, &admission, catalog, attempt(preparation), nil, executor, &channels.Control, func() {}, controller.LifecycleWorker{}, nil)
	moveSessionMust(t, err)
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if outcome.Outcome != "interrupted" {
		t.Fatalf("outcome = %+v, want interrupted", outcome)
	}
	interrupted := moveSessionLoadMove(t)
	if interrupted.OperationID != firstID {
		t.Fatalf("operation id = %q, want %q", interrupted.OperationID, firstID)
	}
	if !interrupted.InPlaceState.IsFenced() {
		t.Fatal("the interrupted Move is not fenced")
	}
	if os.Getenv("MJ_MOVE_RETRY_PHASE") == "failed" {
		// A Move that failed while the worker still holds its reload.
		failed := core.DeepClone(interrupted)
		failed.Phase = core.MovePhaseFailed
		moveSessionMust(t, store.SaveMoveOperation(&failed))
	}
	ctl.State, err = store.LoadState()
	moveSessionMust(t, err)
	queued := os.Getenv("MJ_MOVE_RETRY_PHASE") == "queued"
	if queued {
		// Work queued behind the worker's dispatch hold.
		relay := moveSessionOpenRelayWhenReleased(t, relayRoot)
		moveSessionRelayOk(t, relay.Handle(core.RelayRequestEnvelope{
			RequestID:       "queued-behind-hold",
			ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestSubmit{
				CommandID: "queued-behind-hold",
				Command:   core.RelayCommandPrompt{Prompt: core.PromptBlocks()},
			},
		}))
		relay.Shutdown()
	}

	// Moving elsewhere while the worker holds this Move's reload is refused
	// and names the Move to retry.
	channels = controller.StartSourceRelayManager(ctx, relayRoot)
	state = runtimeFor(channels)
	if queued {
		handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 5*time.Second)
		moveSessionMust(t, err)
		moveSessionMust(t, handle.SyncNow(ctx))
	}
	elsewhere := selection
	source := controller.InPlaceSourceProfile
	elsewhere.ProfileID = &source
	_, err = state.PrepareMoveSession(ctx, elsewhere)
	if text := moveSessionRequireError(t, err, "prepare a Move elsewhere"); !strings.Contains(text, "pass --profile "+controller.InPlaceDestinationProfile) {
		t.Fatalf("%s", text)
	}

	// The same Move is a retry of the interrupted one.
	preparation, err = state.PrepareMoveSession(ctx, selection)
	moveSessionMust(t, err)
	if preparation.OperationID != firstID {
		t.Fatalf("operation id = %q, want %q", preparation.OperationID, firstID)
	}
	outcome, err = ctl.MoveSessionManagedControlledWithAdmission(ctx, &admission, catalog, attempt(preparation), nil, executor, &channels.Control, func() {}, controller.LifecycleWorker{}, nil)
	if queued {
		// A plain retry makes no queue choice, so admission refuses it before
		// accepting anything and leaves the retained Move as it was.
		moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
		moveSessionRequireError(t, err, "retry a Move with queued work and no queue choice")
		if refusal, refused := core.RefusalOf(err); !refused || refusal.Kind() != core.RefusalKindPrecondition ||
			!strings.Contains(refusal.Message(), "explicit queue choice") {
			t.Fatalf("the retry was not the queue-choice refusal: %v", err)
		}
		kept := moveSessionLoadMove(t)
		if kept.OperationID != firstID || kept.Phase != interrupted.Phase || !kept.InPlaceState.IsFenced() {
			t.Fatalf("the retained Move changed: %+v, was %+v", kept, interrupted)
		}
		if record := moveSessionLoadSession(t); record.LastProfile != controller.InPlaceSourceProfile {
			t.Fatalf("last profile = %q, want the source %q", record.LastProfile, controller.InPlaceSourceProfile)
		}
		return
	}
	moveSessionMust(t, err)
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if outcome.Outcome != "completed" {
		t.Fatalf("outcome = %+v, want completed", outcome)
	}
	if outcome.OperationID != firstID {
		t.Fatalf("outcome operation id = %q, want %q", outcome.OperationID, firstID)
	}
	settled := moveSessionLoadMove(t)
	if settled.OperationID != firstID {
		t.Fatalf("settled operation id = %q, want %q", settled.OperationID, firstID)
	}
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the settled Move is still fenced")
	}
	if record := moveSessionLoadSession(t); record.LastProfile != controller.InPlaceDestinationProfile {
		t.Fatalf("last profile = %q, want %q", record.LastProfile, controller.InPlaceDestinationProfile)
	}
	requests := string(moveSessionMustRead(t, filepath.Join(relayRoot, "in-place-move-requests.log")))
	if count := strings.Count(requests, "restart_harness_in_place"); count != 1 {
		t.Fatalf("restart_harness_in_place was requested %d times: %q", count, requests)
	}
	if hold := moveSessionSnapshot(t, relayRoot).InPlaceMoveHold; hold != nil {
		t.Fatalf("the relay still holds the dispatch: %+v", hold)
	}
}

func checkMoveFailureHTTP(t *testing.T, state *RuntimeState, selection core.MoveSelection) core.MoveOutcome {
	t.Helper()
	ctx := t.Context()
	api := startTestHTTPAPI(t, state)
	defer api.Stop(t)
	preparation, err := api.HTTP.PrepareMoveSession(ctx, selection)
	moveSessionMust(t, err)
	request := core.MoveSessionRequest{Preparation: preparation}

	// Before acceptance, distinguish a stale confirmation from a
	// daemon error. After acceptance the worker's rejection is
	// a failed outcome in a successful HTTP response.
	stale := request
	stale.Preparation.Fingerprint = "stale"
	_, err = api.HTTP.MoveSession(ctx, stale)
	requireHTTPStatus(t, err, 409)
	if _, ok := client.RefusalText(err); !ok {
		t.Fatalf("stale preparation was not a refusal: %v", err)
	}
	missing := request
	missing.Preparation.Selection.SessionID = "missing-session"
	_, err = api.HTTP.MoveSession(ctx, missing)
	requireHTTPStatus(t, err, 500)
	if _, ok := client.RefusalText(err); ok {
		t.Fatalf("missing session was a refusal: %v", err)
	}

	// The typed client accepts any 2xx. Check the exact status on the wire.
	body, err := core.SerdeJSON(request)
	moveSessionMust(t, err)
	url := api.URL + "/api/v1/sessions/" + request.Preparation.Selection.SessionID + "/lifecycle/move"
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	moveSessionMust(t, err)
	post.Header.Set("Authorization", "Bearer "+testHTTPAPIToken)
	post.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(post)
	moveSessionMust(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("accepted Move returned %s", resp.Status)
	}
	var moved core.MoveOutcome
	moveSessionMust(t, json.NewDecoder(resp.Body).Decode(&moved))
	return moved
}

// A session on a bare target can keep container settings saved for a later
// container. Accepting an in-place Move removes them, and nothing else records
// what they were, so the conversation says it once however the Move ends: on
// its own, by a retry, or under the next daemon. It also says once that the
// session switched, and only when it did.
func TestInPlaceMoveSaysOnceThatItSwitchedAndWhichContainerSettingsItDropped(t *testing.T) { //nolint:tparallel // the defers run only in the serial child; the parent runs parallel subtests
	skipLocalBareOnWindows(t)
	const marker = "MJ_IN_PLACE_DROPPED_SETTINGS_CHILD"
	if _, isChild := os.LookupEnv(marker); !isChild {
		t.Parallel()
		testName := t.Name()
		cases := [][2]string{{"both", "unchanged"}, {"both", "other bare target"}}
		for _, flow := range []string{"queue started", "other policy", "refused", "released", "quota", "quota retried"} {
			cases = append(cases, [2]string{"none", flow})
		}
		for _, saved := range []string{"none", "size", "directories", "both"} {
			for _, flow := range []string{"completed", "retried", "recovered"} {
				cases = append(cases, [2]string{saved, flow})
			}
		}
		for _, test := range cases {
			t.Run(test[0]+"/"+test[1], func(t *testing.T) {
				t.Parallel()
				runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(moveSessionModule, testName)).
					Env("MJ_WORKER_BINARY", controller.FakeWorkerDispatcher()).
					IsolatedStore(t.TempDir()).
					Env(marker, "1").
					Env("MJ_DROPPED_SETTINGS_SAVED", test[0]).
					Env("MJ_DROPPED_SETTINGS_FLOW", test[1]).
					Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)))
			})
		}
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	saved, flow := os.Getenv("MJ_DROPPED_SETTINGS_SAVED"), os.Getenv("MJ_DROPPED_SETTINGS_FLOW")
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	ctl := &fixture.Controller
	ctl.Config.Targets["other-bare"] = core.TargetTemplateLocalBare{}
	moveSessionMust(t, ctl.Config.Save())
	record := *ctl.State.Sessions.Index(core.LatchRelaySession)
	if saved == "size" || saved == "both" {
		record.ResourceAllocation = core.SessionResourceAllocationContainer{Cpus: 4, MemoryBytes: 8 << 30}
	}
	if saved == "directories" || saved == "both" {
		record.AdditionalMounts = []core.AdditionalMount{
			{Source: "/saved/library", Destination: "/library", Access: core.MountAccessRo},
			{Source: "/saved/data", Destination: "/data", Access: core.MountAccessRw},
		}
	}
	moveSessionMust(t, store.SaveSession(&record))
	ctl.State.Sessions.Insert(record.ID, record)
	want := map[string]string{
		"size":        "This session's saved size doesn't apply on a bare target and was dropped.",
		"directories": "This session's attached directories /saved/library, /saved/data don't apply on a bare target and were dropped.",
		"both":        "This session's saved size and attached directories /saved/library, /saved/data don't apply on a bare target and were dropped.",
	}[saved]

	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	quota := strings.HasPrefix(flow, "quota")
	if quota {
		native := filepath.Join(fixture.WorkerRoot, "profile/projects/fixture/native-session.jsonl")
		moveSessionMust(t, os.MkdirAll(filepath.Dir(native), 0o777))
		moveSessionMust(t, os.WriteFile(native, []byte("{\"type\":\"assistant\"}\n"), 0o666))
		relay := moveSessionOpenRelay(t, relayRoot)
		moveSessionSeedQuotaAssessment(t, relay, "quota-user-turn")
		relay.Shutdown()
	}
	channels := controller.StartSourceRelayManager(ctx, relayRoot)
	runtime := func() *RuntimeState {
		loaded := controller.Controller{Config: core.DeepClone(ctl.Config), State: ctl.State}
		if flow == "refused" {
			return newMoveTestRuntime(loaded, channels.Control)
		}
		return moveTestRuntime(t, loaded, channels.Control)
	}
	profile := controller.InPlaceDestinationProfile
	selection := core.MoveSelection{SessionID: record.ID, ProfileID: &profile, SkipKeepPaths: []string{}}
	outcome, operationID, destinationTarget := "completed", "", record.TargetTemplateID
	queueWords := "Queued work was discarded; ready and idle. The interrupted prompt was not replayed."
	var queue *core.ResumeQueueDisposition
	// quotaMove is the automatic switch the daemon starts for a quota stop.
	quotaMove := func(state *RuntimeState) (core.MoveOutcome, error) {
		handle, err := channels.Control.WaitForSession(ctx, record.ID, 5*time.Second)
		moveSessionMust(t, err)
		moveSessionMust(t, handle.SyncNow(ctx))
		request, err := state.prepareQuotaMove(ctx, record.ID, profile, &core.QuotaRecovery{
			UserCommandID: "quota-user-turn", CompletedCommandID: "quota-user-turn", ProfileID: controller.InPlaceSourceProfile,
		})
		moveSessionMust(t, err)
		return state.startQuotaMove(ctx, request, "the source reached its limit", core.QuotaMoveContinuationPrompt, nil)
	}
	switch flow {
	case "unchanged":
		outcome, profile = "unchanged", controller.InPlaceSourceProfile
	case "other bare target":
		destinationTarget = "other-bare"
		selection.TargetTemplateID = &destinationTarget
	case "queue started":
		start := core.ResumeQueueDispositionStart
		queue, queueWords = &start, "Queued work was accepted. The interrupted prompt was not replayed."
	case "other policy":
		profile = controller.InPlaceSourceProfile
		selection.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	case "refused":
		// The worker refuses the reload, so the session stays on its source.
		outcome = "failed"
		moveSessionMust(t, os.WriteFile(filepath.Join(relayRoot, "reject-in-place-restart"), []byte("busy"), 0o666))
	case "released":
		// The daemon ended between recording the switch and hearing that the
		// worker released its queue.
		operation := controller.InPlaceOperation(ctl, profile)
		operationID = operation.OperationID
		worker.SeedInPlaceHold(relayRoot, operationID, true)
		operation.InPlaceState.MarkHandoffComplete()
		operation.InPlaceState.FenceDispatch(moveSessionStoreID(t, relayRoot))
		core.MoveMachineStep(&operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDispatchReleaseStarted})
		moveSessionMust(t, store.SaveMoveOperation(&operation))
	case "retried", "recovered", "quota retried":
		// The daemon that accepted the Move ends before the worker's answer
		// reaches it, and so before it delivers a notice.
		moveSessionMust(t, os.WriteFile(filepath.Join(relayRoot, "lose-in-place-restart-reply"), []byte("test"), 0o666))
		var interrupted core.MoveOutcome
		var err error
		if quota {
			interrupted, err = quotaMove(runtime())
		} else {
			var preparation core.MovePreparation
			preparation, err = runtime().PrepareMoveSession(ctx, selection)
			moveSessionMust(t, err)
			admission := store.SessionAdmission(record.ID)
			interrupted, err = ctl.MoveSessionManagedControlledWithAdmission(ctx, &admission, profilecatalog.NewProfileCatalog(ctx),
				core.MoveSessionRequest{Preparation: preparation}, nil, moveSessionRecordingExecutor(), &channels.Control, func() {}, controller.LifecycleWorker{}, nil)
		}
		moveSessionMust(t, err)
		if interrupted.Outcome != "interrupted" {
			t.Fatalf("outcome = %+v, want interrupted", interrupted)
		}
		operationID = interrupted.OperationID
		moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
		ctl.State, err = store.LoadState()
		moveSessionMust(t, err)
		channels = controller.StartSourceRelayManager(ctx, relayRoot)
	}

	state := runtime()
	switch flow {
	case "recovered", "released":
		_, err := state.recoverMoves(ctx, []core.MoveOperation{moveSessionLoadMove(t)}, nil, nil)
		moveSessionMust(t, err)
		for deadline := time.Now().Add(20 * time.Second); moveSessionLoadMove(t).Phase != core.MovePhaseCompleted; {
			if time.Now().After(deadline) {
				t.Fatalf("the Move was not recovered: %+v", moveSessionLoadMove(t))
			}
			time.Sleep(20 * time.Millisecond)
		}
	default:
		var moved core.MoveOutcome
		var err error
		if flow == "quota" {
			moved, err = quotaMove(state)
		} else if flow == "refused" {
			moved = checkMoveFailureHTTP(t, state, selection)
		} else {
			var preparation core.MovePreparation
			preparation, err = state.PrepareMoveSession(ctx, selection)
			moveSessionMust(t, err)
			moved, err = state.MoveSession(ctx, core.MoveSessionRequest{Preparation: preparation, Queue: queue})
		}
		moveSessionMust(t, err)
		if moved.Outcome != outcome {
			t.Fatalf("outcome = %+v, want %s", moved, outcome)
		}
		if operationID != "" && moved.OperationID != operationID {
			t.Fatalf("the retry ran as %s, want %s", moved.OperationID, operationID)
		}
		operationID = moved.OperationID
	}
	if stored := moveSessionLoadSession(t); stored.ResourceAllocation != nil || len(stored.AdditionalMounts) != 0 {
		t.Fatalf("the settings stayed saved: %+v, %+v", stored.ResourceAllocation, stored.AdditionalMounts)
	}

	handle, err := channels.Control.WaitForSession(ctx, record.ID, 5*time.Second)
	moveSessionMust(t, err)
	// lines are the conversation's lines about the Move, by command, and words
	// are the same lines as they are translated.
	words := map[string]l10n.Message{}
	lines := func() map[string]string {
		moveSessionMust(t, handle.SyncNow(ctx))
		projection, err := store.LoadMaterializedSession(record.ID)
		moveSessionMust(t, err)
		found := map[string]string{}
		for _, item := range projection.Transcript {
			body, ok := item.Body.(core.TranscriptBodySystem)
			if !ok || (!strings.Contains(body.Text, "dropped") && !strings.Contains(body.Text, "Switched from")) {
				continue
			}
			if body.Words == nil || body.Words.English() != body.Text {
				t.Fatalf("the line cannot be translated: %+v", body)
			}
			command := strings.TrimPrefix(item.StableID, "system:notice:")
			words[command], found[command] = *body.Words, body.Text
		}
		return found
	}
	expected := map[string]string{}
	if want != "" {
		expected[operationID+"-settings-notice"] = want
	}
	switched := operationID + "-notice"
	switch flow {
	case "unchanged", "refused":
	case "quota":
		expected[switched] = fmt.Sprintf("Switched from %s to %s in place because the source reached its limit; the workspace and environment were kept. Queued work was accepted.",
			controller.InPlaceSourceProfile, profile)
	default:
		expected[switched] = fmt.Sprintf("Switched from %s / %s to %s / %s in place; the workspace and environment were kept. %s",
			controller.InPlaceSourceProfile, record.TargetTemplateID, profile, destinationTarget, queueWords)
	}
	// The Move's own end delivers the lines; nothing else asks for them here.
	queued := func() []store.SessionNotice {
		notices, err := store.LoadSessionNotices(record.ID)
		moveSessionMust(t, err)
		return notices
	}
	for deadline := time.Now().Add(20 * time.Second); len(queued()) != 0; {
		if time.Now().After(deadline) {
			t.Fatalf("the notice was not delivered: %+v", queued())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := lines(); !reflect.DeepEqual(got, expected) {
		t.Fatalf("the conversation says %q, want %q", got, expected)
	}
	if _, ok := expected[switched]; ok {
		settled := moveSessionLoadMove(t)
		moveSessionMust(t, store.SaveMoveOperation(&settled))
		if again := queued(); len(again) != 0 {
			t.Fatalf("saving the settled Move queued its line again: %+v", again)
		}
	}
	if len(expected) != 0 {
		// A daemon that ends between recording a line and forgetting its
		// notice delivers it again.
		for command := range expected {
			_, err := handle.Submit(ctx, command, core.RecordNoticeOf(words[command]))
			moveSessionMust(t, err)
		}
		if got := lines(); !reflect.DeepEqual(got, expected) {
			t.Fatalf("after a second delivery the conversation says %q, want %q", got, expected)
		}
	}
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
}

// A worker that predates staged reloads can hold a Move whose restart already
// happened (the daemon upgraded mid-Move). Settling that needs no staged
// reload, so the protocol gate must not strand it with its fence up.
//
// Hard-won: #1673: the protocol-91 gate ran before the worker hold was consulted, so recovery refused to settle a restart an older worker had already done.
func TestRecoverySettlesAStartedReloadOnAWorkerOlderThanStagedReload(t *testing.T) {
	skipLocalBareOnWindows(t)
	const marker = "MJ_OLD_WORKER_SETTLE_CHILD"
	if _, isChild := os.LookupEnv(marker); !isChild {
		runIsolatedChild(t, moveSessionChild(t).
			Env(marker, "1").
			Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayStagedInPlaceReloadProtocol-1), 10)))
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile)
	worker.SeedInPlaceHold(relayRoot, operation.OperationID, true)
	// The older worker restarted without staging, so its launch receipt names
	// no reload operation.
	launch, err := json.Marshal(map[string]any{
		"session_id":       core.LatchRelaySession,
		"harness":          "claude",
		"bridge_command":   "/usr/bin/false",
		"bridge_args":      []string{},
		"environment":      map[string]any{},
		"cwd":              "workspace",
		"execution_policy": true,
	})
	moveSessionMust(t, err)
	moveSessionMust(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, "launch.json"), launch, 0o666))
	operation.InPlaceState.FenceDispatch(moveSessionStoreID(t, relayRoot))
	moveSessionMust(t, store.SaveMoveOperation(&operation))
	executor := moveSessionRecordingExecutor()
	admission := store.SessionAdmission(core.LatchRelaySession)
	channels := controller.StartSourceRelayManager(ctx, relayRoot)
	outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control, controller.LifecycleWorker{})
	moveSessionMust(t, err)
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if outcome.Outcome != "completed" {
		t.Fatalf("outcome = %+v, want completed", outcome)
	}
	if record := moveSessionLoadSession(t); record.LastProfile != controller.InPlaceDestinationProfile {
		t.Fatalf("last profile = %q, want %q", record.LastProfile, controller.InPlaceDestinationProfile)
	}
	settled := moveSessionLoadMove(t)
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the settled Move is still fenced")
	}
	if hold := moveSessionSnapshot(t, relayRoot).InPlaceMoveHold; hold != nil {
		t.Fatalf("the relay still holds the dispatch: %+v", hold)
	}
}

// A reconnecting daemon drops a dispatch hold only while its reload never
// took effect, or once the Move that owns it settled the session record. A
// started hold no Move names, or a `Failed` Move that still holds its store
// fence, belongs to a worker running the destination; releasing it would
// leave the record naming the source with nothing left to settle it.
//
// Hard-won: #1673: the orphaned-hold sweep released a started reload's hold and left the worker on the destination while the record named the source.
func TestReconnectReleasesAStartedHoldOnlyAfterItsMoveSettledTheRecord(t *testing.T) { //nolint:tparallel // the defer runs only in the serial child; the parent runs parallel subtests
	skipLocalBareOnWindows(t)
	const marker = "MJ_ORPHANED_HOLD_CHILD"
	if _, isChild := os.LookupEnv(marker); !isChild {
		t.Parallel()
		testName := t.Name()
		for _, reloadStarted := range []string{"no", "yes", "failed-unsettled", "failed-fence-absent", "failed-settled"} {
			t.Run(reloadStarted, func(t *testing.T) {
				t.Parallel()
				runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(moveSessionModule, testName)).
					Env("MJ_WORKER_BINARY", controller.FakeWorkerDispatcher()).
					IsolatedStore(t.TempDir()).
					Env(marker, "1").
					Env("MJ_ORPHANED_HOLD_RELOAD_STARTED", reloadStarted).
					Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)))
			})
		}
		return
	}
	mode := os.Getenv("MJ_ORPHANED_HOLD_RELOAD_STARTED")
	reloadStarted := mode != "no"
	// Only a Move that settled the record after a failed-after-commit reload
	// lets its hold go; a fence merely absent proves nothing.
	keepsHold := mode == "yes" || mode == "failed-unsettled" || mode == "failed-fence-absent"
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	switch mode {
	case "failed-settled":
		worker.SeedFailedAfterCommitHold(relayRoot, "move-overwritten")
	default:
		worker.SeedInPlaceHold(relayRoot, "move-overwritten", reloadStarted)
	}
	if strings.HasPrefix(mode, "failed") {
		// The Move failed after the worker restarted. It lifts its store
		// fence only once the session record matches the worker.
		operation := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile)
		operation.OperationID = "move-overwritten"
		operation.Phase = core.MovePhaseFailed
		operation.InPlaceState.MarkHandoffComplete()
		if mode == "failed-unsettled" {
			operation.InPlaceState.FenceDispatch(moveSessionStoreID(t, relayRoot))
		}
		moveSessionMust(t, store.SaveMoveOperation(&operation))
	} else {
		// No Move record names the hold.
		durable, err := store.LoadMoveOperation(core.LatchRelaySession)
		moveSessionMust(t, err)
		if durable != nil {
			t.Fatalf("a Move record names the hold: %+v", durable)
		}
	}
	channels := controller.StartSourceRelayManager(ctx, relayRoot)
	handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 5*time.Second)
	moveSessionMust(t, err)
	moveSessionMust(t, handle.SyncNow(ctx))
	// The sweep runs when the session manager reconnects; wait for it to
	// release a droppable hold rather than assuming its timing.
	for range 50 {
		if moveSessionSnapshot(t, relayRoot).InPlaceMoveHold == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	hold := moveSessionSnapshot(t, relayRoot).InPlaceMoveHold
	if (hold != nil) != keepsHold {
		t.Fatalf("%s: hold = %+v, want kept = %v", mode, hold, keepsHold)
	}
}

func TestInPlaceMoveKeepsDispatchHoldWhenCleanupRestartStateDisagrees(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !moveSessionIsolateDispatch(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	sourceRelay := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile)
	// An inconsistent retry believes the harness restarted, while the worker
	// still holds pre-commit. Cleanup must preserve the hold and store fence.
	operation.InPlaceState.MarkHandoffComplete()
	reason := "weekly quota exhausted"
	operation.QuotaStopReason = &reason
	operation.Queue = core.ResumeQueueDispositionStart

	channels := controller.StartSourceRelayManager(ctx, sourceRelay)
	admission := store.SessionAdmission(core.LatchRelaySession)
	executeErr := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}, controller.LifecycleWorker{})
	if text := moveSessionRequireError(t, executeErr, "execute the Move"); !strings.Contains(text, "quota Move has no saved continuation action") {
		t.Fatalf("%s", text)
	}
	if !operation.InPlaceState.IsFenced() {
		t.Fatal("the Move is not fenced")
	}
	outcome, err := fixture.Controller.FinishMoveResult(&operation,
		async.Result[struct{}]{Err: executeErr}, moveSessionRecordingExecutor())
	moveSessionMust(t, err)
	if outcome.Outcome != "interrupted" {
		t.Fatalf("outcome = %+v, want interrupted", outcome)
	}
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if got := string(moveSessionMustRead(t, filepath.Join(sourceRelay, "in-place-move-requests.log"))); got != "hold_in_place_move_dispatch\nrelease_in_place_move_dispatch\n" {
		t.Fatalf("requests = %q", got)
	}
	if hold := moveSessionSnapshot(t, sourceRelay).InPlaceMoveHold; hold == nil {
		t.Fatal("the dispatch hold was released")
	}
}

func TestInPlaceMoveRecoveryAtDispatchReleasedOnlyReleases(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !moveSessionIsolateDispatch(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	sourceRelay := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile)
	reason := "weekly quota exhausted"
	operation.QuotaStopReason = &reason
	continuation := core.QuotaMoveContinuationPrompt
	operation.QuotaContinuation = &continuation
	operation.InPlaceState.MarkHandoffComplete()
	operation.Queue = core.ResumeQueueDispositionStart
	relay := moveSessionOpenRelay(t, sourceRelay)
	if relay.OperationalState().StoreID == nil {
		t.Fatal("the relay has no store id")
	}
	storeID := *relay.OperationalState().StoreID
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "seed-dispatch-hold",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestHoldInPlaceMoveDispatch{
			OperationID:     operation.OperationID,
			ExpectedStoreID: storeID,
		},
	})
	moveSessionRelayOk(t, response)
	if relay.OperationalState().InPlaceMoveHold == nil {
		t.Fatal("the relay holds no dispatch")
	}
	relay.Shutdown()
	operation.InPlaceState.FenceDispatch(storeID)

	// Attach while the Capturing operation owns the hold, so reconnect
	// cleanup cannot release it before the recovery branch is exercised.
	moveSessionMust(t, store.SaveMoveOperation(&operation))
	channels := controller.StartSourceRelayManager(ctx, sourceRelay)
	handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 5*time.Second)
	moveSessionMust(t, err)
	moveSessionMust(t, handle.SyncNow(ctx))
	operation.Phase = core.MovePhaseDispatchReleased
	operation.QueueAdmissionStarted = true
	// Recreate the same durable operation for both sides of the crash
	// boundary: before release and after release but before completion.
	for range 2 {
		moveSessionMust(t, store.SaveMoveOperation(&operation))
		stored := moveSessionLoadMove(t)
		admission := store.SessionAdmission(core.LatchRelaySession)
		outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, stored, moveSessionRecordingExecutor(), &channels.Control, controller.LifecycleWorker{})
		moveSessionMust(t, err)
		if outcome.Outcome != "completed" {
			t.Fatalf("outcome = %+v, want completed", outcome)
		}
		settled := moveSessionLoadMove(t)
		if settled.Phase != core.MovePhaseCompleted {
			t.Fatalf("phase = %v, want completed", settled.Phase)
		}
		if !settled.QueueAdmissionFinished {
			t.Fatal("the queue admission did not finish")
		}
	}
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if got := string(moveSessionMustRead(t, filepath.Join(sourceRelay, "in-place-move-requests.log"))); got != "release_in_place_move_dispatch\nrelease_in_place_move_dispatch\n" {
		t.Fatalf("requests = %q", got)
	}
	if hold := moveSessionSnapshot(t, sourceRelay).InPlaceMoveHold; hold != nil {
		t.Fatalf("the relay still holds the dispatch: %+v", hold)
	}
}

func TestInPlaceMoveChecksActiveWorkBeforeStagingAndCancelsWhenAcknowledged(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !moveSessionIsolateDispatch(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	sourceRelay := worker.SeedSourceRelay(fixture.WorkerRoot)
	relay := moveSessionOpenRelay(t, sourceRelay)
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "seed-active-prompt",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestSubmit{
			CommandID: "active-turn-1",
			Command:   core.RelayCommandPrompt{Prompt: core.PromptBlocks()},
		},
	})
	moveSessionRelayOk(t, response)
	claimed, err := relay.ClaimPendingCommands(true)
	moveSessionMust(t, err)
	if len(claimed) != 1 {
		t.Fatalf("claimed %d commands, want 1", len(claimed))
	}
	relay.Shutdown()

	operation := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile)
	operation.AcknowledgeInterruption = false

	channels := controller.StartSourceRelayManager(ctx, sourceRelay)
	admission := store.SessionAdmission(core.LatchRelaySession)
	executeErr := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}, controller.LifecycleWorker{})
	if text := moveSessionRequireError(t, executeErr, "execute the Move"); !strings.Contains(text, "active work started after preparation") {
		t.Fatalf("%s", text)
	}
	// Source files on disk were never touched and the store fence cleared.
	if got := string(moveSessionMustRead(t, filepath.Join(fixture.WorkerRoot, "profile/settings.json"))); got != `{"profile":"source"}` {
		t.Fatalf("settings = %q", got)
	}
	ownership := moveSessionJSON(t, filepath.Join(fixture.WorkerRoot, "ownership.json"))
	if ownership["profile_id"] != controller.InPlaceSourceProfile {
		t.Fatalf("ownership = %v", ownership)
	}
	if operation.InPlaceState.IsFenced() {
		t.Fatal("the Move is fenced")
	}

	// Confirming interruption cancels the active turn before staging
	// destination.
	operation.AcknowledgeInterruption = true
	moveSessionMust(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}, controller.LifecycleWorker{}))
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if operation.Phase != core.MovePhaseCompleted {
		t.Fatalf("phase = %v, want completed", operation.Phase)
	}
	if !operation.InPlaceState.HandoffComplete() {
		t.Fatal("the handoff did not complete")
	}
	if settings := moveSessionJSON(t, filepath.Join(fixture.WorkerRoot, "profile/settings.json")); settings["profile"] != "destination" {
		t.Fatalf("settings = %v", settings)
	}
	if ownership := moveSessionJSON(t, filepath.Join(fixture.WorkerRoot, "ownership.json")); ownership["profile_id"] != controller.InPlaceDestinationProfile {
		t.Fatalf("ownership = %v", ownership)
	}
	state := moveSessionSnapshot(t, sourceRelay)
	if state.InPlaceMoveHold != nil {
		t.Fatalf("the relay still holds the dispatch: %+v", state.InPlaceMoveHold)
	}
	if state.ActivePrompt != nil {
		t.Fatalf("the relay still has an active prompt: %+v", state.ActivePrompt)
	}
}

func TestInPlaceMovePreservesSourceProfileFilesWhenWorkerRefusesRestart(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !moveSessionIsolateDispatch(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	sourceRelay := worker.SeedSourceRelay(fixture.WorkerRoot)
	rejectMarker := filepath.Join(sourceRelay, "reject-in-place-restart")
	moveSessionMust(t, os.WriteFile(rejectMarker, []byte("reject"), 0o666))

	operation := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile)

	channels := controller.StartSourceRelayManager(ctx, sourceRelay)
	admission := store.SessionAdmission(core.LatchRelaySession)
	executeErr := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}, controller.LifecycleWorker{})
	if text := moveSessionRequireError(t, executeErr, "execute the Move"); !strings.Contains(text, "cannot restart harness in place") {
		t.Fatalf("%s", text)
	}
	// Source profile files, ownership.json, and the session record stay
	// intact.
	if got := fixture.Controller.State.Sessions.Index(core.LatchRelaySession).LastProfile; got != controller.InPlaceSourceProfile {
		t.Fatalf("last profile = %q, want %q", got, controller.InPlaceSourceProfile)
	}
	if settings := moveSessionJSON(t, filepath.Join(fixture.WorkerRoot, "profile/settings.json")); settings["profile"] != "source" {
		t.Fatalf("settings = %v", settings)
	}
	if ownership := moveSessionJSON(t, filepath.Join(fixture.WorkerRoot, "ownership.json")); ownership["profile_id"] != controller.InPlaceSourceProfile {
		t.Fatalf("ownership = %v", ownership)
	}
	if operation.InPlaceState.IsFenced() {
		t.Fatal("clearing the store fence re-admits credential sync after a pre-commit refusal")
	}
	retired, err := store.PendingRetiredLogins(core.LatchRelaySession)
	moveSessionMust(t, err)
	if len(retired) != 0 {
		t.Fatalf("pre-commit refusal must clear retired-login authority: %+v", retired)
	}
	// A typed pre-commit refusal remains unambiguous on retry: no candidate
	// overlay has touched the live source home.
	liveStoreID := moveSessionSnapshot(t, sourceRelay).StoreID
	if liveStoreID == nil {
		t.Fatal("store_id")
	}
	operation.InPlaceState.FenceDispatch(*liveStoreID)
	retryErr := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}, controller.LifecycleWorker{})
	if text := moveSessionRequireError(t, retryErr, "retry the Move"); !strings.Contains(text, "cannot restart harness in place") {
		t.Fatalf("%s", text)
	}
	if settings := moveSessionJSON(t, filepath.Join(fixture.WorkerRoot, "profile/settings.json")); settings["profile"] != "source" {
		t.Fatalf("a refused candidate must leave the live source profile alone: %v", settings)
	}
	if operation.InPlaceState.IsFenced() {
		t.Fatal("pre-commit refusal must clear the credential fence")
	}

	// Clearing the refusal lets a retry succeed cleanly.
	moveSessionMust(t, os.Remove(rejectMarker))
	moveSessionMust(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}, controller.LifecycleWorker{}))
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if operation.Phase != core.MovePhaseCompleted {
		t.Fatalf("phase = %v, want completed", operation.Phase)
	}
	if settings := moveSessionJSON(t, filepath.Join(fixture.WorkerRoot, "profile/settings.json")); settings["profile"] != "destination" {
		t.Fatalf("settings = %v", settings)
	}
	if hold := moveSessionSnapshot(t, sourceRelay).InPlaceMoveHold; hold != nil {
		t.Fatalf("the relay still holds the dispatch: %+v", hold)
	}
}

func TestInPlaceMovePreservesFresherCodexLoginWhenDestinationIsPromoted(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !moveSessionIsolateDispatch(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindCodex, core.HarnessKindCodex)
	defer fixture.Drop()
	login := func(access string, refresh string, id string, account string, refreshed string) []byte {
		encoded, err := json.Marshal(map[string]any{
			"auth_mode": "chatgpt",
			"tokens": map[string]any{
				"access_token":  access,
				"refresh_token": refresh,
				"id_token":      id,
				"account_id":    account,
			},
			"last_refresh": refreshed,
		})
		moveSessionMust(t, err)
		return encoded
	}
	staleSource := login("stale-source-access", "stale-source-refresh", "id-source", "acct-source", "2026-01-01T00:00:00Z")
	refreshedSource := login("fresh-source-access", "fresh-source-refresh", "id-source", "acct-source", "2026-02-01T00:00:00Z")
	destinationLogin := login("dest-access", "dest-refresh", "id-dest", "acct-dest", "2026-03-01T00:00:00Z")
	moveSessionMust(t, os.WriteFile(filepath.Join(fixture.SourceHome, "auth.json"), staleSource, 0o666))
	moveSessionMust(t, os.WriteFile(filepath.Join(fixture.DestinationHome, "auth.json"), destinationLogin, 0o666))
	moveSessionMust(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, "profile/auth.json"), refreshedSource, 0o666))

	sourceRelay := worker.SeedSourceRelay(fixture.WorkerRoot)
	relay := moveSessionOpenRelay(t, sourceRelay)
	_, err := relay.RecordSessionUpdate(moveSessionSessionUpdate(t, `{
		"sessionUpdate": "session_info_update",
		"_meta": {
			"execution": {"version": 1, "status": "idle"}
		}
	}`))
	moveSessionMust(t, err)
	relay.Shutdown()

	operation := controller.InPlaceOperation(&fixture.Controller, controller.InPlaceDestinationProfile)

	channels := controller.StartSourceRelayManager(ctx, sourceRelay)
	admission := store.SessionAdmission(core.LatchRelaySession)
	moveSessionMust(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}, controller.LifecycleWorker{}))
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if operation.Phase != core.MovePhaseCompleted {
		t.Fatalf("phase = %v, want completed", operation.Phase)
	}
	retired, err := store.PendingRetiredLogins(core.LatchRelaySession)
	moveSessionMust(t, err)
	if len(retired) != 0 {
		t.Fatalf("successful adoption and acknowledgement must clear durable authority: %+v", retired)
	}
	tokenOf := func(path string) any {
		tokens, ok := moveSessionJSON(t, path)["tokens"].(map[string]any)
		if !ok {
			t.Fatalf("%s has no tokens", path)
		}
		return tokens["access_token"]
	}
	if got := tokenOf(filepath.Join(fixture.SourceHome, "auth.json")); got != "fresh-source-access" {
		t.Fatalf("retired source login must reach the source canonical store: access token = %v", got)
	}
	if got := tokenOf(filepath.Join(fixture.WorkerRoot, "profile/auth.json")); got != "dest-access" {
		t.Fatalf("staged destination access token = %v", got)
	}
}

// slicesClone is `Vec::clone` of a mount list.
func slicesClone(mounts []core.AdditionalMount) []core.AdditionalMount {
	return append([]core.AdditionalMount{}, mounts...)
}

// Hard-won: #1498: idle active goals blocked quota Move at preparation and source lease.
func TestQuotaMovePreservesIdleActiveGoalAtBothAdmissionGates(t *testing.T) {
	skipLocalBareOnWindows(t)
	const marker = "MJ_QUOTA_ACTIVE_ADMISSION_CHILD"
	if _, isChild := os.LookupEnv(marker); !isChild {
		for _, race := range []string{"idle", "running", "completed", "barrier", "reload", "old-worker"} {
			barrier := "0"
			if race == "barrier" {
				barrier = "1"
			}
			maxProtocol := core.RelayIdleMoveProtocol
			if race == "old-worker" {
				maxProtocol--
			}
			runIsolatedChild(t, moveSessionChild(t).
				Env("MJ_QUOTA_ACTIVE_RACE", race).
				Env("MJ_TEST_QUOTA_BARRIER_RACE", barrier).
				Env(marker, "1").
				Env(core.LatchRelayJournalsBeforeClose, core.LateHarnessNotification).
				Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(maxProtocol), 10)))
		}
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	native := filepath.Join(fixture.WorkerRoot, "profile/projects/fixture/native-session.jsonl")
	moveSessionMust(t, os.MkdirAll(filepath.Dir(native), 0o777))
	moveSessionMust(t, os.WriteFile(native, []byte("{\"type\":\"assistant\",\"message\":{\"content\":\"native history\"}}\n"), 0o666))
	moveSessionMust(t, fixture.Controller.Config.Save())
	sourceRelay := worker.SeedSourceRelay(fixture.WorkerRoot)
	relay := moveSessionOpenRelay(t, sourceRelay)
	_, err := relay.RecordSessionUpdate(moveSessionSessionUpdate(t, `{
		"sessionUpdate":"session_info_update", "_meta": {
			"goal":{"objective":"Finish work", "status":"active", "createdAt":42},
			"execution":{"version":1,"status":"idle"}
		}
	}`))
	moveSessionMust(t, err)
	moveSessionSeedQuotaAssessment(t, relay, "quota-user-turn")
	relay.Shutdown()
	if os.Getenv("MJ_QUOTA_ACTIVE_RACE") == "reload" {
		moveSessionMust(t, os.WriteFile(filepath.Join(sourceRelay, "reject-in-place-restart"), []byte("busy"), 0o666))
	}

	channels := controller.StartSourceRelayManager(ctx, sourceRelay)
	handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 5*time.Second)
	moveSessionMust(t, err)
	moveSessionMust(t, handle.SyncNow(ctx))
	ctl := &fixture.Controller
	state := moveTestRuntime(t, controller.Controller{Config: core.DeepClone(ctl.Config), State: ctl.State}, channels.Control)
	// A failed pre-stop Move owns no recovery state. A historical session
	// checkpoint must not force a new profile selection through transfer.
	failed := controller.InPlaceOperation(ctl, controller.InPlaceSourceProfile)
	failed.Phase = core.MovePhaseFailed
	failedError := "failed before stopping source"
	failed.Error = &failedError
	moveSessionMust(t, store.SaveMoveOperation(&failed))
	selection := controller.InPlaceOperation(ctl, controller.InPlaceDestinationProfile).Selection
	manual, err := state.PrepareMoveSession(ctx, selection)
	moveSessionMust(t, err)
	race := os.Getenv("MJ_QUOTA_ACTIVE_RACE")
	if manual.Active != (race == "old-worker") {
		t.Fatalf("only an older worker requires an interruption warning for an idle goal: %s, active %t", race, manual.Active)
	}
	if !manual.InPlace {
		t.Fatal("the Move is not in place")
	}
	if manual.RoutePreview != nil {
		t.Fatalf("route preview = %+v, want none", manual.RoutePreview)
	}
	if manual.StopsSubagents {
		t.Fatal("the Move stops sub-agents")
	}
	quota := core.QuotaRecovery{
		UserCommandID:      "quota-user-turn",
		CompletedCommandID: "quota-user-turn",
		ProfileID:          controller.InPlaceSourceProfile,
		ResetAtMs:          nil,
		RetryAtMs:          nil,
		Notice:             "",
		Submitted:          false,
	}
	request, requestErr := state.prepareQuotaMove(ctx, core.LatchRelaySession, controller.InPlaceDestinationProfile, &quota)
	if race == "old-worker" {
		if text := moveSessionRequireError(t, requestErr, "prepare the quota Move"); !strings.Contains(text, "worker predates the final activity check") {
			t.Fatalf("%s", text)
		}
		durable := moveSessionLoadMove(t)
		if durable.OperationID != failed.OperationID {
			t.Fatalf("operation id = %q, want %q", durable.OperationID, failed.OperationID)
		}
		if !reflect.DeepEqual(durable.Error, failed.Error) {
			t.Fatalf("error = %v, want %v", durable.Error, failed.Error)
		}
		moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
		return
	}
	// Accepting a Move on a bare target removes what the session keeps for a
	// later container. Nobody is asked before an automatic switch, so it does
	// not run.
	if race == "idle" {
		original := *ctl.State.Sessions.Index(core.LatchRelaySession)
		saved := original
		saved.AdditionalMounts = []core.AdditionalMount{{Source: "/saved", Destination: "/saved", Access: core.MountAccessRo}}
		moveSessionMust(t, store.SaveSession(&saved))
		_, err := state.prepareQuotaMove(ctx, core.LatchRelaySession, controller.InPlaceDestinationProfile, &quota)
		if text := moveSessionRequireError(t, err, "prepare the quota Move"); !strings.HasSuffix(text, "Cannot switch profiles automatically: the Move would remove the session's saved container settings") {
			t.Fatal(text)
		}
		moveSessionMust(t, store.SaveSession(&original))
	}
	moveSessionMust(t, requestErr)
	if request.Preparation.Active {
		t.Fatal("the quota Move preparation is active")
	}
	if request.AcknowledgeInterruption {
		t.Fatal("the quota Move acknowledges an interruption")
	}
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if race == "running" || race == "completed" {
		relay := moveSessionOpenRelayWhenReleased(t, sourceRelay)
		if race == "completed" {
			moveSessionSeedQuotaAssessment(t, relay, "new-user-turn")
		} else {
			_, err := relay.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: core.EpochMillis()})
			moveSessionMust(t, err)
		}
		relay.Shutdown()
	}
	channels = controller.StartSourceRelayManager(ctx, sourceRelay)
	handle, err = channels.Control.WaitForSession(ctx, core.LatchRelaySession, 5*time.Second)
	moveSessionMust(t, err)
	moveSessionMust(t, handle.SyncNow(ctx))
	executor := moveSessionRecordingExecutor()
	var admitted atomic.Bool
	admission := store.SessionAdmission(request.Preparation.Selection.SessionID)
	outcome, moveErr := ctl.MoveSessionManagedControlledWithAdmission(ctx, &admission,
		profilecatalog.NewProfileCatalog(ctx), request,
		&struct {
			V0 string
			V1 core.QuotaMoveContinuation
		}{"quota stopped", core.QuotaMoveContinuationPrompt},
		executor, &channels.Control, func() {
			durable, err := store.LoadMoveOperation(core.LatchRelaySession)
			if err != nil || durable == nil {
				t.Errorf("load the Move at acceptance: %v (%v)", err, durable)
				return
			}
			if durable.AcceptedPreparation == nil {
				t.Errorf("acceptance preceded the committed intent")
			}
			if durable.Selection.ProfileID == nil || *durable.Selection.ProfileID != controller.InPlaceDestinationProfile {
				t.Errorf("selected profile = %v, want %q", durable.Selection.ProfileID, controller.InPlaceDestinationProfile)
			}
			if calls := executor.MoveStopCalls(); calls != 0 {
				t.Errorf("source interruption preceded acceptance: %d stop calls", calls)
			}
			if admitted.Swap(true) {
				t.Errorf("the Move was accepted twice")
			}
		}, controller.LifecycleWorker{}, nil)
	if race == "idle" && !admitted.Load() {
		t.Fatal("the idle Move was never accepted")
	}
	if (race == "running" || race == "completed") && admitted.Load() {
		t.Fatalf("the %s Move was accepted", race)
	}
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	if race == "barrier" || race == "reload" {
		// Work began under the hold or at bridge retirement. The aborted attempt
		// must release the worker without consuming the quota assessment.
		moveSessionMust(t, moveErr)
		durable := moveSessionLoadMove(t)
		if outcome.Outcome != controller.QuotaMoveDeferred || durable.Phase != core.MovePhaseCancelled ||
			durable.QuotaCompletedCommandID != nil || durable.InPlaceState.IsFenced() ||
			moveSessionSnapshot(t, sourceRelay).InPlaceMoveHold != nil {
			t.Fatalf("late work did not defer cleanly: %+v, phase %v", outcome, durable.Phase)
		}
		return
	}
	if race != "idle" {
		var text string
		if moveErr != nil {
			text = errorChainText(moveErr)
		} else {
			if outcome.Outcome != "failed" {
				t.Fatalf("outcome = %+v, want failed", outcome)
			}
			if outcome.Error == nil {
				t.Fatal("called `Option::unwrap()` on a `None` value")
			}
			text = *outcome.Error
		}
		expected := map[string]string{"running": "superseded", "completed": "changed"}[race]
		if expected == "" {
			t.Fatalf("unexpected race %q", race)
		}
		if !strings.Contains(text, expected) {
			t.Fatalf("%s does not contain %q", text, expected)
		}
		if calls := executor.MoveStopCalls(); calls != 0 {
			t.Fatalf("stop calls = %d, want 0", calls)
		}
		return
	}
	moveSessionMust(t, moveErr)
	if outcome.Outcome != "completed" {
		t.Fatalf("outcome = %+v, want completed", outcome)
	}
	if got := ctl.State.Sessions.Index(core.LatchRelaySession).LastProfile; got != controller.InPlaceDestinationProfile {
		t.Fatalf("last profile = %q, want %q", got, controller.InPlaceDestinationProfile)
	}
	if got := string(moveSessionMustRead(t, filepath.Join(fixture.WorkerRoot, "build-cache.txt"))); got != "warm cache" {
		t.Fatalf("build cache = %q", got)
	}
	if !strings.Contains(string(moveSessionMustRead(t, native)), "native history") {
		t.Fatal("the native history is gone")
	}
	moved := moveSessionLoadMove(t)
	if !moved.InPlace {
		t.Fatal("the Move is not in place")
	}
	if moved.TransferRoute != nil {
		t.Fatalf("transfer route = %+v, want none", moved.TransferRoute)
	}
	if artifact := moved.RestoreArtifact(); artifact != nil {
		t.Fatalf("restore artifact = %+v, want none", artifact)
	}
	if !moved.InPlaceState.HandoffComplete() {
		t.Fatal("the handoff did not complete")
	}
	liveState := moveSessionSnapshot(t, sourceRelay)
	if liveState.InPlaceMoveHold != nil {
		t.Fatalf("the relay still holds the dispatch: %+v", liveState.InPlaceMoveHold)
	}
	if !liveState.Goal.Active() {
		t.Fatal("the goal is no longer active")
	}
	if !strings.Contains(string(moveSessionMustRead(t, filepath.Join(fixture.WorkerRoot, "profile/settings.json"))), `"destination"`) {
		t.Fatal("the destination profile is not installed")
	}
}

// moveSessionToolRequest is a `SubagentToolRequest` with no originating
// command.
func moveSessionToolRequest(id string, createdAtMs int64, action core.SubagentToolAction) core.SubagentToolRequest {
	return core.SubagentToolRequest{OriginatingCommandID: nil, RequestID: id, CreatedAtMs: createdAtMs, Action: action}
}

// moveSessionPrepareDelegation is `prepare_delegation(LATCH_RELAY_SESSION, ..)`.
func moveSessionPrepareDelegation(t *testing.T, request core.SubagentToolRequest) {
	t.Helper()
	_, err := store.PrepareDelegation(core.LatchRelaySession, store.PreparedDelegation{Request: request, TurnTarget: nil, Spawn: nil})
	moveSessionMust(t, err)
}

// moveSessionQueue decodes the worker's `subagents.json`.
func moveSessionQueue(t *testing.T, path string) map[string]any {
	t.Helper()
	return moveSessionJSON(t, path)
}

// moveSessionWriteQueue is `atomic_write(path, serde_json::to_vec(queue))`.
func moveSessionWriteQueue(t *testing.T, path string, queue map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(queue)
	moveSessionMust(t, err)
	moveSessionMust(t, core.AtomicWrite(path, encoded))
}

// moveSessionRequestValue is `serde_json::to_value(request)`.
func moveSessionRequestValue(t *testing.T, request core.SubagentToolRequest) any {
	t.Helper()
	encoded, err := core.SerdeJSON(request)
	moveSessionMust(t, err)
	var value any
	moveSessionMust(t, json.Unmarshal(encoded, &value))
	return value
}

// moveSessionStoredResult is `load_delegation(..).unwrap().unwrap().1.unwrap()`.
func moveSessionStoredResult(t *testing.T, requestID string) store.StoredDelegationResult {
	t.Helper()
	prepared, result, err := store.LoadDelegation(core.LatchRelaySession, requestID)
	moveSessionMust(t, err)
	if prepared == nil || result == nil {
		t.Fatalf("delegation %s has no stored result: %v %v", requestID, prepared, result)
	}
	return *result
}

// moveSessionNoDelegation is `load_delegation(..).unwrap().is_none()`.
func moveSessionNoDelegation(t *testing.T, requestID string) bool {
	t.Helper()
	prepared, _, err := store.LoadDelegation(core.LatchRelaySession, requestID)
	moveSessionMust(t, err)
	return prepared == nil
}

// A Native source has no parent tools, but its worker still has a request
// queue (`ask_oracle`, `request_review`), so an in-place Move closes it first.
//
// Hard-won: #1470: the child-stop hook could stop daemon-side children after the quota check.
// Hard-won: dd56c0341: foreground Move blocked the result delivery its mutation drain needed.
// Hard-won: 05b7a7f89: review holds blocked replies and legacy wait retirement discarded delivery state.
// Hard-won: #1562: a Move drain held handoff admission while waiting on paused delivery.
func TestInPlaceMoveDrainsTheQueueOfANativeSource(t *testing.T) { //nolint:tparallel // the defer runs only in the serial child; the parent runs parallel subtests
	skipLocalBareOnWindows(t)
	const marker = "MJ_MOVE_NATIVE_DRAIN_CHILD"
	if _, isChild := os.LookupEnv(marker); !isChild {
		t.Parallel()
		testName := t.Name()
		for _, mode := range []string{"complete", "cancel", "handoff"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(moveSessionModule, testName)).
					Env("MJ_WORKER_BINARY", controller.FakeWorkerDispatcher()).
					IsolatedStore(t.TempDir()).
					Env("MJ_MOVE_NATIVE_DRAIN_MODE", mode).
					Env("MJ_TEST_FENCED_RELAY", "1").
					Env(marker, "1").
					Env(core.LatchRecordSubagentAdmission, "1").
					Env(core.LatchRelayJournalsBeforeClose, core.LateHarnessNotification).
					Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayIdleMoveProtocol), 10)))
			})
		}
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := controller.TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	workerRoot := fixture.WorkerRoot
	ctl := &fixture.Controller
	source := ctl.State.Sessions.GetMut(core.LatchRelaySession)
	source.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	moveSessionMust(t, store.SaveSession(source))
	operation := controller.InPlaceOperation(ctl, controller.InPlaceDestinationProfile)
	quotaStopReason := "weekly quota exhausted"
	operation.QuotaStopReason = &quotaStopReason
	continuation := core.QuotaMoveContinuationPrompt
	operation.QuotaContinuation = &continuation
	operation.Queue = core.ResumeQueueDispositionStart
	// A live quota-stopped source has native history and pending recovery.
	native := filepath.Join(workerRoot, "profile/projects/fixture/native-session.jsonl")
	moveSessionMust(t, os.MkdirAll(filepath.Dir(native), 0o777))
	moveSessionMust(t, os.WriteFile(native, []byte("{\"type\":\"assistant\"}\n"), 0o666))
	// The automatic Move must belong to a pending, quota-stopped turn.
	sourceRelay := worker.SeedSourceRelay(workerRoot)
	relay := moveSessionOpenRelay(t, sourceRelay)
	operation.QuotaCompletedCommandID = new("native-source-quota-turn")
	moveSessionSeedQuotaAssessment(t, relay, *operation.QuotaCompletedCommandID)
	relay.Shutdown()
	// An accepted mutation stays pending at the worker while its effect runs.
	request := moveSessionToolRequest("native-mutation", 1, core.SubagentToolActionSendMessage{
		ChildSessionID: "already-accepted-child",
		Message:        "finish before Move",
	})
	moveSessionPrepareDelegation(t, request)
	queuePath := filepath.Join(workerRoot, "subagents.json")
	moveSessionWriteQueue(t, queuePath, map[string]any{
		"requests":                map[string]any{request.RequestID: moveSessionRequestValue(t, request)},
		"results":                 map[string]any{},
		"mutating_admission_open": true,
	})
	reviewRequest := moveSessionToolRequest("review-acceptance", 2, core.SubagentToolActionRequestReview{Paths: []string{}})
	legacyRequest := moveSessionToolRequest("legacy-acceptance", 3, core.SubagentToolActionLegacyWaitAgents{})
	oldListing := moveSessionToolRequest("old-listing", 4, core.SubagentToolActionListAgents{})
	freshListing := moveSessionToolRequest("fresh-listing", 4, core.SubagentToolActionListAgents{})
	queue := moveSessionQueue(t, queuePath)
	for _, request := range []core.SubagentToolRequest{reviewRequest, legacyRequest, oldListing} {
		moveSessionPrepareDelegation(t, request)
		queue["requests"].(map[string]any)[request.RequestID] = moveSessionRequestValue(t, request)
		message := "review registered"
		switch request.RequestID {
		case "legacy-acceptance":
			message = "old wait answer"
		case "old-listing":
			message = "old listing answer"
		}
		moveSessionMust(t, store.RecordDelegationResult(core.LatchRelaySession, core.SubagentToolResult{
			RequestID:     request.RequestID,
			CompletedAtMs: 4,
			IsError:       false,
			Message:       message,
		}))
	}
	queue["requests"].(map[string]any)[freshListing.RequestID] = moveSessionRequestValue(t, freshListing)
	moveSessionWriteQueue(t, queuePath, queue)
	reviewResult := moveSessionStoredResult(t, reviewRequest.RequestID)
	legacyResult, err := store.RetireLegacyWait(core.LatchRelaySession, legacyRequest.RequestID)
	moveSessionMust(t, err)
	if legacyResult == nil {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	wait := async.NewNotify()
	mode := os.Getenv("MJ_MOVE_NATIVE_DRAIN_MODE")
	executor := moveSessionRecordingExecutor()
	var handoffGate *core.Gate
	if mode == "handoff" {
		handoffGate = core.NewGate()
		work, err := handoffGate.Enter("session Move")
		moveSessionMust(t, err)
		executor.HandoffGate = handoffGate
		executor.HandoffWork.With(func(held **core.UpgradeWork) { *held = work })
	}
	executor.DrainWait = wait
	stored := store.StoredDelegationResult{
		Result: core.SubagentToolResult{
			RequestID:     "native-mutation",
			CompletedAtMs: 2,
			IsError:       false,
			Message:       "accepted mutation finished",
		},
		ReportedFinishes: nil,
	}

	channels := controller.StartSourceRelayManager(ctx, sourceRelay)
	handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
	moveSessionMust(t, err)
	gate := core.NewRecoveryGate()
	// A worker-owned review can outlive a foreground Move; its compatible
	// reservation must not exclude the completion work Move waits for.
	review, err := gate.ReserveWhenIdle(ctx, core.LatchRelaySession, nil)
	moveSessionMust(t, err)
	acceptance, refusal := gate.TryStart(core.LatchRelaySession, core.BackgroundWorkDelegationDelivery)
	if refusal != nil {
		t.Fatalf("review acceptance replies cannot wait for the review to finish: %+v", refusal)
	}
	noReconcile := func(context.Context) {}
	for _, result := range []store.StoredDelegationResult{reviewResult, *legacyResult} {
		moveSessionMust(t, delegationDeliver(ctx, handle, acceptance, delegationResultFromStoredDelegationResult(result), noReconcile))
	}
	oldResult := moveSessionStoredResult(t, oldListing.RequestID)
	var reconciled atomic.Bool
	moveSessionMust(t, delegationDeliver(ctx, handle, acceptance, delegationResultFromStoredDelegationResult(oldResult),
		func(context.Context) { reconciled.Store(true) }))
	if !reconciled.Load() {
		t.Fatal("the stored listing result skipped report reconciliation")
	}
	moveSessionMust(t, delegationDeliver(ctx, handle, acceptance, delegationResult{
		result: core.SubagentToolResult{
			RequestID:     freshListing.RequestID,
			CompletedAtMs: 5,
			IsError:       false,
			Message:       "new listing answer",
		},
		persisted: false,
	}, func(context.Context) { t.Errorf("fresh listing must skip report reconciliation") }))
	for _, listing := range []core.SubagentToolRequest{oldListing, freshListing} {
		if !moveSessionNoDelegation(t, listing.RequestID) {
			t.Fatalf("delegation %s is still stored", listing.RequestID)
		}
	}
	acceptance.Release()
	delivered := moveSessionQueue(t, queuePath)
	resultMessage := func(queue map[string]any, id string) any {
		entry, ok := queue["results"].(map[string]any)[id].(map[string]any)
		if !ok {
			t.Fatalf("queue results have no %s: %v", id, queue["results"])
		}
		return entry["message"]
	}
	if got := resultMessage(delivered, "old-listing"); got != "old listing answer" {
		t.Fatalf("old listing result = %v", got)
	}
	if got := resultMessage(delivered, "fresh-listing"); got != "new listing answer" {
		t.Fatalf("fresh listing result = %v", got)
	}
	if got := resultMessage(delivered, "review-acceptance"); got != "review registered" {
		t.Fatalf("review result = %v", got)
	}
	legacyMessage, ok := resultMessage(delivered, "legacy-acceptance").(string)
	if !ok {
		t.Fatal("called `Option::unwrap()` on a `None` value")
	}
	var compatibility map[string]any
	moveSessionMust(t, json.Unmarshal([]byte(legacyMessage), &compatibility))
	if compatibility["status"] != "reports_arrive_as_messages" {
		t.Fatalf("legacy wait compatibility reply = %v", compatibility)
	}
	if !moveSessionNoDelegation(t, "legacy-acceptance") {
		t.Fatal("the legacy wait is still stored")
	}
	foreground, err := gate.EnterForeground(ctx, core.LatchRelaySession, "Move", core.LifecycleOriginPerson, new(atomic.Bool), core.ProcessExecutor{})
	moveSessionMust(t, err)
	// Rust moves the admission into `SessionAdmission::Foreground`; the new
	// handle replaces this one.
	admission := foreground.Admission()
	foreground.Release()
	moving := make(chan error, 1)
	go func() {
		moving <- ctl.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, controller.MoveSourceRelay{}, controller.LifecycleWorker{})
	}()
	awaitNotice := func(finished string) {
		t.Helper()
		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		notified := make(chan struct{})
		go func() {
			if wait.Notified(waitCtx) == nil {
				close(notified)
			}
		}()
		select {
		case <-notified:
		case err := <-moving:
			t.Fatalf("%s: %v", finished, err)
		}
	}
	awaitNotice("Move finished before its mutation")
	deliveryAttempt, refusal := gate.TryStart(core.LatchRelaySession, core.BackgroundWorkDelegationDelivery)
	if refusal != nil {
		t.Fatalf("the owner admits required completion work during drain: %+v", refusal)
	}
	if replacement, refusal := gate.TryStart(core.LatchRelaySession, core.BackgroundWorkWorkerReplacement); refusal == nil {
		replacement.Release()
		t.Fatal("the owner admitted a worker replacement during the drain")
	}
	deliveryLease, err := handle.LeaseConnection(ctx, deliveryAttempt)
	moveSessionMust(t, err)
	deferred := handle.SyncNow(ctx)
	if deferred == nil {
		t.Fatal("called `Result::unwrap_err()` on an `Ok` value")
	}
	if !sessionruntime.RelayJobDeferredMarks(deferred) {
		t.Fatalf("%s", errorChainText(deferred))
	}
	// The actual drain must wait for this known lease deferral rather than
	// treating it as an unavailable worker or a failed Move.
	awaitNotice("Move failed during a delivery lease")
	queue = moveSessionQueue(t, queuePath)
	if queue["mutating_admission_open"] != false {
		t.Fatalf("%v", queue)
	}
	if _, isObject := queue["requests"].(map[string]any)["native-mutation"].(map[string]any); !isObject {
		t.Fatalf("%v", queue)
	}
	var result error
	if mode != "complete" {
		if handoffGate != nil {
			if !handoffGate.TryClose() {
				t.Fatal("handoff must close while the Move awaits paused delivery")
			}
			executor.Shutdown.Store(true)
		}
		executor.Cancelled.Store(true)
		cancelCtx, cancelWait := context.WithCancel(ctx)
		cancelled := make(chan struct{})
		go func() {
			if core.WaitUntilCancelled(cancelCtx, deliveryAttempt.Cancellation()) == nil {
				close(cancelled)
			}
		}()
		select {
		case <-cancelled:
		case err := <-moving:
			t.Fatalf("Move returned before the admitted delivery released ownership: %v", err)
		}
		cancelWait()
		select {
		case err := <-moving:
			t.Fatalf("the Move finished while a delivery lease was held: %v", err)
		default:
		}
		deliveryLease.Release()
	} else {
		deliveryLease.Release()
		moveSessionMust(t, store.RecordStoredDelegationResult(core.LatchRelaySession, stored))
		moveSessionMust(t, delegationDeliver(ctx, handle, deliveryAttempt, delegationResultFromStoredDelegationResult(stored), noReconcile))
		// A cached retry of the acknowledged result issues no second RPC.
		moveSessionMust(t, delegationDeliver(ctx, handle, deliveryAttempt, delegationResultFromStoredDelegationResult(stored), noReconcile))
	}
	deliveryAttempt.Release()
	select {
	case result = <-moving:
	case <-time.After(20 * time.Second):
		t.Fatal("Move drain must complete or cancel while dispatch keeps delivery ownership")
	}
	if mode != "complete" {
		text := moveSessionRequireError(t, result, "drain the Move")
		if mode == "handoff" {
			outcome, err := ctl.FinishMoveResult(&operation, async.Result[struct{}]{Err: result}, executor)
			moveSessionMust(t, err)
			if outcome.Outcome != "interrupted" {
				t.Fatalf("outcome = %+v, want interrupted", outcome)
			}
			durable := moveSessionLoadMove(t)
			if durable.Phase != core.MovePhaseCapturing {
				t.Fatalf("phase = %v, want capturing", durable.Phase)
			}
			if durable.CancellationRequested {
				t.Fatal("handoff must not become a user cancellation")
			}
		} else if !strings.Contains(text, "Move cancelled") {
			t.Fatalf("%s", text)
		}
		prepared, stored, err := store.LoadDelegation(core.LatchRelaySession, "native-mutation")
		moveSessionMust(t, err)
		if prepared == nil {
			t.Fatal("called `Option::unwrap()` on a `None` value")
		}
		if stored != nil {
			t.Fatalf("native-mutation has a stored result: %+v", stored)
		}
		deliveries := strings.TrimSuffix(queuePath, ".json") + ".deliveries"
		if got := string(moveSessionMustRead(t, deliveries)); got != "review-acceptance\nlegacy-acceptance\nold-listing\nfresh-listing\n" {
			t.Fatalf("deliveries = %q", got)
		}
	} else {
		moveSessionMust(t, result)
		if !moveSessionNoDelegation(t, "native-mutation") {
			t.Fatal("the admitted background delivery must acknowledge the durable result")
		}
		deliveries := strings.TrimSuffix(queuePath, ".json") + ".deliveries"
		if got := string(moveSessionMustRead(t, deliveries)); got != "review-acceptance\nlegacy-acceptance\nold-listing\nfresh-listing\nnative-mutation\n" {
			t.Fatalf("deliveries = %q", got)
		}
	}
	moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	admission.Release()
	review.Release()
	if mode == "handoff" {
		// A fresh manager and owner model the next daemon. It reads the
		// operation from storage, delivers the durable result, then resumes.
		channels := controller.StartSourceRelayManager(ctx, sourceRelay)
		handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 10*time.Second)
		moveSessionMust(t, err)
		fresh := core.NewRecoveryGate()
		moveSessionMust(t, store.RecordStoredDelegationResult(core.LatchRelaySession, stored))
		delivery, refusal := fresh.TryStart(core.LatchRelaySession, core.BackgroundWorkDelegationDelivery)
		if refusal != nil {
			t.Fatalf("the next daemon cannot start the delivery: %+v", refusal)
		}
		moveSessionMust(t, delegationDeliver(ctx, handle, delivery, delegationResultFromStoredDelegationResult(stored), noReconcile))
		delivery.Release()
		restored := moveSessionLoadMove(t)
		recoveryAdmission := store.SessionAdmission(core.LatchRelaySession)
		outcome, err := ctl.RecoverMoveManagedControlled(ctx, &recoveryAdmission, restored, moveSessionRecordingExecutor(), &channels.Control, controller.LifecycleWorker{})
		moveSessionMust(t, err)
		if outcome.Outcome != "completed" {
			t.Fatalf("outcome = %+v, want completed", outcome)
		}
		moveSessionMust(t, channels.Shutdown.Shutdown(ctx))
	}
	last, refusal := gate.TryStart(core.LatchRelaySession, core.BackgroundWorkDelegationDelivery)
	if refusal != nil {
		t.Fatalf("completion and cancellation must both release the foreground phase: %+v", refusal)
	}
	last.Release()
	if calls := executor.MoveStopCalls(); calls != 0 {
		t.Fatalf("an automatic Move must never invoke the hook that re-reads and stops children: %d calls", calls)
	}

	queue = moveSessionQueue(t, filepath.Join(workerRoot, "subagents.json"))
	transitions, ok := queue["admission_transitions"].([]any)
	if !ok || len(transitions) < 2 {
		t.Fatalf("%v", queue)
	}
	if !reflect.DeepEqual(transitions[len(transitions)-2:], []any{false, true}) {
		t.Fatalf("Move must close mutation admission and reopen it after completion or cancellation: %v", queue)
	}
	if queue["mutating_admission_open"] != true {
		t.Fatalf("%v", queue)
	}
	requests, ok := queue["requests"].(map[string]any)
	if !ok {
		t.Fatalf("%v", queue)
	}
	if mode == "cancel" {
		if _, isObject := requests["native-mutation"].(map[string]any); !isObject {
			t.Fatalf("%v", queue)
		}
	} else {
		if len(requests) != 0 {
			t.Fatalf("%v", queue)
		}
		if got := resultMessage(queue, "native-mutation"); got != "accepted mutation finished" {
			t.Fatalf("native-mutation result = %v: %v", got, queue)
		}
	}
}

func TestLoginRecoveryMoveCarriesWorkerRetryInPlace(t *testing.T) {
	skipLocalBareOnWindows(t)
	const marker = "MJ_LOGIN_MOVE_CHILD"
	if os.Getenv(marker) == "" {
		// The first run of each harness is a worker one protocol before the
		// one that can carry the harness's retry: Claude's is 137, Codex's 138,
		// so Codex at 137 is refused. The last has work start after
		// preparation: the worker refuses the restart as busy.
		for _, harness := range []core.HarnessKind{core.HarnessKindClaude, core.HarnessKindCodex} {
			beforeLoginRecovery := core.RelayLoginRecoveryMoveProtocol - 1
			if harness == core.HarnessKindCodex {
				beforeLoginRecovery = core.RelayCodexTokenIdentityProtocol - 1
			}
			for _, run := range []struct {
				protocol uint32
				busy     string
				unready  string
			}{{beforeLoginRecovery, "", ""}, {core.RelayProtocolVersion, "", ""}, {core.RelayProtocolVersion, "1", ""}, {core.RelayProtocolVersion, "superseded", ""}, {core.RelayProtocolVersion, "", "1"}, {core.RelayProtocolVersion, "", "gone"}} {
				child := moveSessionChild(t).
					Env(marker, "1").
					Env("MJ_LOGIN_MOVE_HARNESS", string(harness)).
					Env("MJ_LOGIN_MOVE_BUSY", run.busy).
					Env("MJ_LOGIN_MOVE_UNREADY", run.unready).
					Env(core.LatchRelayMaxProtocol, strconv.Itoa(int(run.protocol))).
					Env("MJ_TEST_FENCED_RELAY", "1").
					Env("MJ_TEST_RECORD_IN_PLACE_MOVE_REQUESTS", "purpose")
				if harness == core.HarnessKindClaude {
					child.Env("MJ_TEST_CLAUDE_RELAY", "1")
				}
				runIsolatedChild(t, child)
			}
		}
		return
	}
	harness := core.HarnessKind(os.Getenv("MJ_LOGIN_MOVE_HARNESS"))
	installIsolatedWriter(t)
	ctx := t.Context()
	fixture := controller.TestFixturesInPlaceFixture(harness, harness)
	defer fixture.Drop()
	if harness == core.HarnessKindClaude {
		native := filepath.Join(fixture.WorkerRoot, "profile/projects/fixture/native-session.jsonl")
		moveSessionMust(t, os.MkdirAll(filepath.Dir(native), 0o777))
		moveSessionMust(t, os.WriteFile(native, []byte("{\"type\":\"assistant\"}\n"), 0o666))
	}
	ctl := &fixture.Controller
	moveSessionMust(t, ctl.Config.Save())
	root := worker.SeedSourceRelay(fixture.WorkerRoot)
	if os.Getenv("MJ_LOGIN_MOVE_UNREADY") != "" {
		moveSessionMust(t, os.WriteFile(filepath.Join(root, "test-native-not-ready"), []byte("x"), 0o666))
	}
	relay := moveSessionOpenRelay(t, root)
	relay.SetTurnVerdictHarness(harness)
	const id = "user-turn"
	moveSessionRelayOk(t, relay.Handle(core.RelayRequestEnvelope{RequestID: id, ProtocolVersion: core.RelayProtocolVersion, Request: core.RelayRequestSubmit{CommandID: id, Command: core.RelayCommandPrompt{Prompt: core.PromptBlocks()}}}))
	_, err := relay.ClaimPendingCommands(true)
	moveSessionMust(t, err)
	// The access token the provider refused, and the destination's own login G.
	const refusedToken, destinationToken = "refused-access-token", "destination-access-token"
	destinationLogin := core.HarnessAuthenticationMarker(harness, fixture.DestinationHome)
	// A login that holds no refresh token, as a session's copy does:
	// namesNoExpiry is one the check allows (a Codex token that expires in 2100),
	// expiredAt one already past, expiredAtText Claude's past expiry as the
	// numeric string some stores hold.
	type loginExpiry int
	const (
		namesNoExpiry loginExpiry = iota
		expiredAt
		expiredAtText
	)
	loginBody := func(token string, expiry loginExpiry) []byte {
		past := core.EpochMillis() - 60_000
		if harness == core.HarnessKindCodex {
			// Fixed, so the same token names the same login every time.
			expiresAtMs := int64(4_102_444_800_000)
			if expiry != namesNoExpiry {
				expiresAtMs = past
			}
			return codexLoginFile(t, token, expiresAtMs, "")
		}
		fragment := ""
		switch expiry {
		case namesNoExpiry:
		case expiredAt:
			fragment = fmt.Sprintf(`,"expiresAt":%d`, past)
		case expiredAtText:
			fragment = fmt.Sprintf(`,"expiresAt":"%d"`, past)
		}
		return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"r"%s}}`, token, fragment))
	}
	writeDestinationLoginExpiring := func(token string, expiry loginExpiry) {
		moveSessionMust(t, os.WriteFile(destinationLogin, loginBody(token, expiry), 0o600))
	}
	writeDestinationLogin := func(token string) { writeDestinationLoginExpiring(token, namesNoExpiry) }
	writeDestinationLogin(destinationToken)
	// What the failed turn names is the hash of the login the worker held.
	login := core.LoginIdentity(harness, loginBody(refusedToken, namesNoExpiry)).Hash()
	// A Mac keeps the login in the Keychain: stand in for `security` with the
	// same file, so the destination's login is the test's on every platform.
	programs := t.TempDir()
	moveSessionMust(t, os.WriteFile(filepath.Join(programs, "security"), []byte("#!/bin/sh\n[ -d \"$MJ_TEST_KEYCHAIN_FILE\" ] && exit 1\n[ -f \"$MJ_TEST_KEYCHAIN_FILE\" ] || exit 44\ncat \"$MJ_TEST_KEYCHAIN_FILE\"\n"), 0o700))
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MJ_TEST_KEYCHAIN_FILE", destinationLogin)
	diagnostic := core.TurnDiagnosticFromACP(harness, &acp.RPCError{Code: acp.ErrorCodeAuthRequired, Message: "Authentication required"})
	diagnostic.LoginFingerprint = &login
	_, err = relay.RecordCommandCompleted(id, core.RelayCommandOutcomePrompt{StopReason: "error", Diagnostic: &diagnostic})
	moveSessionMust(t, err)
	binding := core.MoveLoginRecovery{CompletedOrdinal: relay.OperationalState().TurnCompletion.CompletedOrdinal, RejectedLogin: login}
	relay.Shutdown()
	channels := controller.StartSourceRelayManager(ctx, root)
	defer func() { moveSessionMust(t, channels.Shutdown.Shutdown(ctx)) }()
	handle, err := channels.Control.WaitForSession(ctx, core.LatchRelaySession, 5*time.Second)
	moveSessionMust(t, err)
	moveSessionMust(t, handle.SyncNow(ctx))
	manager := channels.Control
	if os.Getenv("MJ_LOGIN_MOVE_UNREADY") == "gone" {
		// A manager that holds no worker for the session: the source is
		// unavailable, which is the source's blocker too.
		other := controller.StartSourceRelayManager(ctx, t.TempDir())
		defer func() { moveSessionMust(t, other.Shutdown.Shutdown(ctx)) }()
		manager = other.Control
	}
	state := moveTestRuntime(t, controller.Controller{Config: core.DeepClone(ctl.Config), State: ctl.State}, manager)
	request, err := state.prepareLoginRecoveryMove(ctx, core.LatchRelaySession, controller.InPlaceDestinationProfile, binding)
	logPath := filepath.Join(root, "in-place-move-requests.log")
	if os.Getenv("MJ_LOGIN_MOVE_UNREADY") != "" {
		// The worker's native session is not ready: not work in flight, but the
		// Move cannot run, and it is the source's blocker for every
		// destination.
		if !errors.Is(err, controller.ErrLoginRecoveryMoveBusy) {
			t.Fatalf("a source that is not ready was refused as %v, want the busy refusal", err)
		}
		if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) {
			t.Fatalf("the worker received Move work: %v", statErr)
		}
		return
	}
	if maxProtocol, _ := strconv.Atoi(os.Getenv(core.LatchRelayMaxProtocol)); uint32(maxProtocol) < harness.LoginRecoveryMoveProtocol() {
		if err == nil || !strings.Contains(err.Error(), "predates the login recovery Move check") {
			t.Fatalf("old worker preparation: %v", err)
		}
		if _, statErr := os.Stat(logPath); !os.IsNotExist(statErr) || moveSessionLoadSession(t).LastProfile != controller.InPlaceSourceProfile {
			t.Fatalf("old worker received Move work or changed profile: %v", statErr)
		}
		return
	}
	moveSessionMust(t, err)
	if os.Getenv("MJ_LOGIN_MOVE_BUSY") == "" {
		// The worker owes the retry only if the destination's own stored login
		// can run it: a destination that signs in another way, holds no login,
		// or holds the refused one is a lasting refusal, and one whose login
		// cannot be read is not (the next destination, or a backoff).
		setDestinationEnvironment := func(environment map[string]string) {
			_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
				profile := config.Profiles[controller.InPlaceDestinationProfile]
				profile.Environment = core.EnvironmentFromMap(environment)
				config.Profiles[controller.InPlaceDestinationProfile] = profile
				return struct{}{}, nil
			})
			moveSessionMust(t, err)
		}
		destinationConfig := filepath.Join(fixture.DestinationHome, "config.toml")
		type refusedDestination struct {
			name       string
			setup      func()
			structural bool
			// contains is a text a refusal that may pass names.
			contains string
		}
		var refusedDestinations []refusedDestination
		if harness == core.HarnessKindClaude {
			refusedDestinations = append(refusedDestinations,
				refusedDestination{"an API key in the profile's environment", func() { setDestinationEnvironment(map[string]string{"ANTHROPIC_API_KEY": "sk-ant-api03-x"}) }, true, ""},
				refusedDestination{"an expired login whose expiry is a string", func() { writeDestinationLoginExpiring(destinationToken, expiredAtText) }, true, ""})
		} else {
			// A custom provider that signs in with its own API key, a login file
			// in API-key mode, and one that holds no login at all.
			refusedDestinations = append(refusedDestinations,
				refusedDestination{"a custom provider's API key", func() {
					moveSessionMust(t, os.WriteFile(destinationConfig, []byte("model_provider = 'acme'\n[model_providers.acme]\nname = 'Acme'\nbase_url = 'https://acme.invalid/v1'\nwire_api = 'responses'\nenv_key = 'ACME_API_KEY'\n"), 0o600))
					setDestinationEnvironment(map[string]string{"ACME_API_KEY": "sk-acme"})
				}, true, ""},
				refusedDestination{"an API-key login file", func() {
					moveSessionMust(t, os.WriteFile(destinationLogin, []byte(`{"auth_mode":"apikey","OPENAI_API_KEY":"sk-from-login"}`), 0o600))
				}, true, ""},
				refusedDestination{"a signed-out login file", func() { moveSessionMust(t, os.WriteFile(destinationLogin, []byte(`{}`), 0o600)) }, true, ""})
		}
		// A Claude profile without a login still launches, and the recovery
		// check refuses it; a Codex profile without one is refused earlier, by
		// the launch check, which asks the person to sign in.
		noLogin := refusedDestination{"no stored login", func() { moveSessionMust(t, os.Remove(destinationLogin)) }, true, ""}
		unreadable := refusedDestination{"a stored login that cannot be read", func() {
			moveSessionMust(t, os.Remove(destinationLogin))
			moveSessionMust(t, os.Mkdir(destinationLogin, 0o700))
		}, false, "read the destination profile's login"}
		if harness == core.HarnessKindCodex {
			noLogin.structural, noLogin.contains = false, "auth.json is missing"
			unreadable.contains = "auth.json is missing"
		}
		for _, refused := range append(refusedDestinations, []refusedDestination{
			{"the refused login", func() { writeDestinationLogin(refusedToken) }, true, ""},
			{"an expired login", func() { writeDestinationLoginExpiring(destinationToken, expiredAt) }, true, ""},
			noLogin,
			unreadable,
		}...) {
			refused.setup()
			_, err := state.prepareLoginRecoveryMove(ctx, core.LatchRelaySession, controller.InPlaceDestinationProfile, binding)
			if err == nil || structuralMoveRefusal(err) != refused.structural || errors.Is(err, controller.ErrLoginRecoveryMoveBusy) ||
				!strings.Contains(err.Error(), refused.contains) {
				t.Fatalf("a destination with %s: prepared with %v, want a structural refusal (%v)", refused.name, err, refused.structural)
			}
			setDestinationEnvironment(nil)
			moveSessionMust(t, os.RemoveAll(destinationConfig))
			moveSessionMust(t, os.RemoveAll(destinationLogin))
			writeDestinationLogin(destinationToken)
		}
		// Change the destination after preparation. Neither candidate can
		// resume the turn. A fresh Move with the restored login must still work.
		type replacementLogin struct {
			name  string
			write func()
		}
		replacements := []replacementLogin{
			{"the refused login", func() { writeDestinationLogin(refusedToken) }},
			{"an expired login", func() { writeDestinationLoginExpiring("expired-destination-token", expiredAt) }},
		}
		if harness == core.HarnessKindClaude {
			// A Codex profile without its login is refused by the launch check
			// before the recovery check runs (see noLogin above).
			replacements = append([]replacementLogin{{"removed", func() { moveSessionMust(t, os.Remove(destinationLogin)) }}}, replacements...)
		}
		for _, replacement := range replacements {
			request, err = state.prepareLoginRecoveryMove(ctx, core.LatchRelaySession, controller.InPlaceDestinationProfile, binding)
			moveSessionMust(t, err)
			replacement.write()
			outcome, err := state.startLoginRecoveryMove(ctx, request, "expired login", nil)
			moveSessionMust(t, err)
			moved := moveSessionLoadMove(t)
			session := moveSessionLoadSession(t)
			// The live worker computes retry intent when publishing its view.
			moveSessionMust(t, handle.SyncNow(ctx))
			snapshot := handle.CurrentView().Snapshot.Operational.Get()
			if outcome.Outcome != controller.QuotaMoveDeferred || moved.Phase != core.MovePhaseCancelled || moved.CancellationRequested ||
				session.LastProfile != controller.InPlaceSourceProfile || session.LastFailureFact() != nil || snapshot.InPlaceMoveHold != nil ||
				snapshot.AuthenticationRetryIntent == nil || *snapshot.AuthenticationRetryIntent != login {
				t.Fatalf("replacement %q: outcome %+v, move %+v, profile %q, failure %+v, hold %+v, retry %v", replacement.name, outcome, moved, session.LastProfile, session.LastFailureFact(), snapshot.InPlaceMoveHold, snapshot.AuthenticationRetryIntent)
			}
			if log := string(moveSessionMustRead(t, logPath)); log != "hold_in_place_move_dispatch\nrelease_in_place_move_dispatch\n" {
				t.Fatalf("worker requests:\n%s", log)
			}
			entries, err := os.ReadDir(filepath.Join(fixture.WorkerRoot, core.ReloadCandidatesDir))
			if (err != nil && !os.IsNotExist(err)) || len(entries) != 0 {
				t.Fatalf("reload candidates after deferral: %v, %v", entries, err)
			}
			moveSessionMust(t, os.Remove(logPath))
			writeDestinationLogin(destinationToken)
		}
		request, err = state.prepareLoginRecoveryMove(ctx, core.LatchRelaySession, controller.InPlaceDestinationProfile, binding)
		moveSessionMust(t, err)
	}
	superseded := os.Getenv("MJ_LOGIN_MOVE_BUSY") == "superseded"
	if superseded {
		moveSessionMust(t, os.WriteFile(filepath.Join(root, "supersede-in-place-restart"), []byte("superseded"), 0o666))
	} else if os.Getenv("MJ_LOGIN_MOVE_BUSY") != "" {
		moveSessionMust(t, os.WriteFile(filepath.Join(root, "reject-in-place-restart"), []byte("busy"), 0o666))
	}
	outcome, err := state.startLoginRecoveryMove(ctx, request, "expired login", nil)
	moveSessionMust(t, err)
	moved := moveSessionLoadMove(t)
	if os.Getenv("MJ_LOGIN_MOVE_BUSY") != "" {
		// Work began after preparation, or the worker no longer owed the retry
		// when the reload arrived: the Move is retired, not failed, and the
		// session stays where it is with the worker released and no Move
		// failure recorded.
		session := moveSessionLoadSession(t)
		if outcome.Outcome != controller.QuotaMoveDeferred || moved.Phase != core.MovePhaseCancelled || moved.CancellationRequested || moved.InPlaceState.IsFenced() ||
			session.LastProfile != controller.InPlaceSourceProfile || session.LastFailureFact() != nil || moveSessionSnapshot(t, root).InPlaceMoveHold != nil {
			t.Fatalf("superseded %v: the login recovery Move was not retired: %+v, move %+v, session failure %+v", superseded, outcome, moved, session.LastFailureFact())
		}
		return
	}
	if outcome.Outcome != "completed" || !moved.InPlace || !reflect.DeepEqual(moved.LoginRecovery, &binding) || moveSessionLoadSession(t).LastProfile != controller.InPlaceDestinationProfile {
		t.Fatalf("outcome %+v, move %+v", outcome, moved)
	}
	// In-place Moves check idle at restart. RequestQuiesce belongs to checkpoint transfers.
	log := string(moveSessionMustRead(t, logPath))
	// The reload carries the failed turn the worker must still owe.
	want := fmt.Sprintf("hold_in_place_move_dispatch\nrestart_harness_in_place login_recovery %d/%s\nrelease_in_place_move_dispatch\n", binding.CompletedOrdinal, binding.RejectedLogin)
	if log != want {
		t.Fatalf("worker requests:\n%s", log)
	}
}
