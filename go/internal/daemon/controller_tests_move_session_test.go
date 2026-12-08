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
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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

// moveSessionRequireUnix is `#[cfg(unix)]` on the module.
func moveSessionRequireUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Rust: #[cfg(unix)] mod move_session")
	}
}

// moveSessionChild is `IsolatedTest::new(test_name(..))` for the calling test
// with its own store and the fake worker dispatcher.
func moveSessionChild(t *testing.T) *targets.IsolatedTest {
	t.Helper()
	return targets.NewIsolatedTest(targets.TestName(moveSessionModule, t.Name())).
		Env("MJ_WORKER_BINARY", controller.FakeWorkerDispatcher()).
		IsolatedStore(t.TempDir())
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
		Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayRetiredLoginAndContinuityProtocol), 10)))
	return false
}

// moveSessionRecordingExecutor is `recording_executor`: the executor the move
// tests use, running mj-worker's checkpoint operations.
func moveSessionRecordingExecutor() *controller.RecordingProcessExecutor {
	return controller.NewRecordingProcessExecutor(controller.WorkerCheckpoint{
		Restore: worker.RestoreFromSpecFile,
		Export: func(input io.Reader) ([]byte, error) {
			exported, err := worker.ExportFromSpecReader(input)
			if err != nil {
				return nil, err
			}
			return core.SerdeJSON(exported)
		},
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
	moveSessionRequireUnix(t)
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
	for range 2 {
		operation.CaptureContainerSettings(ctl.State.Sessions.Index(session.ID))
		moveSessionMust(t, store.AcceptMoveOperation(&operation))
		current := ctl.State.Sessions.GetMut(session.ID)
		current.ResourceAllocation = requestedSize
		current.AdditionalMounts = slicesClone(requestedMounts)
		_, err := ctl.FinishMoveResult(&operation,
			sessionruntime.Result[struct{}]{Err: errors.New("destination failed")},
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
	operation.CaptureContainerSettings(ctl.State.Sessions.Index(session.ID))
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
		sessionruntime.Result[struct{}]{Err: errors.New("private-token at /private/worker")},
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
	public := server.ApiSessionFromViewer(first)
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
	_, err = ctl.FinishMoveResult(&operation, sessionruntime.Result[struct{}]{},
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
	_, err = ctl.FinishMoveResult(&operation, sessionruntime.Result[struct{}]{},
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
	moveSessionRequireUnix(t)
	const marker = "MJ_MOVE_RETRY_SAME_OPERATION_CHILD"
	if _, isChild := os.LookupEnv(marker); !isChild {
		for _, phase := range []string{"interrupted", "failed"} {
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
	outcome, err := ctl.MoveSessionManagedControlledWithAdmission(ctx, &admission, catalog, attempt(preparation), nil, executor, &channels.Control, func() {})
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

	// Moving elsewhere while the worker holds this Move's reload is refused
	// and names the Move to retry.
	channels = controller.StartSourceRelayManager(ctx, relayRoot)
	state = runtimeFor(channels)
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
	outcome, err = ctl.MoveSessionManagedControlledWithAdmission(ctx, &admission, catalog, attempt(preparation), nil, executor, &channels.Control, func() {})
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

// A worker that predates staged reloads can hold a Move whose restart already
// happened (the daemon upgraded mid-Move). Settling that needs no staged
// reload, so the protocol gate must not strand it with its fence up.
//
// Hard-won: #1673: the protocol-91 gate ran before the worker hold was consulted, so recovery refused to settle a restart an older worker had already done.
func TestRecoverySettlesAStartedReloadOnAWorkerOlderThanStagedReload(t *testing.T) {
	moveSessionRequireUnix(t)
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
	outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control)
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
func TestReconnectReleasesAStartedHoldOnlyAfterItsMoveSettledTheRecord(t *testing.T) {
	moveSessionRequireUnix(t)
	const marker = "MJ_ORPHANED_HOLD_CHILD"
	if _, isChild := os.LookupEnv(marker); !isChild {
		for _, reloadStarted := range []string{"no", "yes", "failed-unsettled", "failed-fence-absent", "failed-settled"} {
			runIsolatedChild(t, moveSessionChild(t).
				Env(marker, "1").
				Env("MJ_ORPHANED_HOLD_RELOAD_STARTED", reloadStarted).
				Env(core.LatchRelayMaxProtocol, strconv.FormatUint(uint64(core.RelayProtocolVersion), 10)))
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
	moveSessionRequireUnix(t)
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
	executeErr := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{})
	if text := moveSessionRequireError(t, executeErr, "execute the Move"); !strings.Contains(text, "quota Move has no saved continuation action") {
		t.Fatalf("%s", text)
	}
	if !operation.InPlaceState.IsFenced() {
		t.Fatal("the Move is not fenced")
	}
	outcome, err := fixture.Controller.FinishMoveResult(&operation,
		sessionruntime.Result[struct{}]{Err: executeErr}, moveSessionRecordingExecutor())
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
	moveSessionRequireUnix(t)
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
		outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, stored, moveSessionRecordingExecutor(), &channels.Control)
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
	moveSessionRequireUnix(t)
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
	executeErr := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{})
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
	moveSessionMust(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}))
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
	moveSessionRequireUnix(t)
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
	executeErr := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{})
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
	retryErr := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{})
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
	moveSessionMust(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}))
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
	moveSessionRequireUnix(t)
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
	moveSessionMust(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, moveSessionRecordingExecutor(), &channels.Control, controller.MoveSourceRelay{}))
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
