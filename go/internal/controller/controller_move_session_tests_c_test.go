// Port of the second half of `mod staged_in_place_tests` in
// mj-controller/src/controller/move_session/tests.rs: the in-place Move cases
// from `in_place_move_uses_live_native_session_id` through
// `active_fenced_move_on_a_recreated_store_settles_as_failed`, with their
// helpers `run_case`, `subagent_admission_open` and `write_committed_launch`.
//
// Each case drives a real session manager against the stand-in relay (this
// test binary run again, lib_test.go), so each runs alone in a child process
// with its own store (`stagedIsolated`).

package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Rust: `Result::unwrap` of `database::load_session_record(..).unwrap()
// .unwrap()`.
func tcLoadSession(t *testing.T) core.SessionRecord {
	t.Helper()
	record, err := store.LoadSessionRecord(core.LatchRelaySession)
	requireNoError(t, err)
	if record == nil {
		t.Fatal("the session record is missing")
	}
	return *record
}

// Rust: `database::load_move_operation(..).unwrap().unwrap()`.
func tcLoadMove(t *testing.T) core.MoveOperation {
	t.Helper()
	operation, err := store.LoadMoveOperation(core.LatchRelaySession)
	requireNoError(t, err)
	if operation == nil {
		t.Fatal("the Move operation is missing")
	}
	return *operation
}

// Rust: `mj_worker::stand_in_relay::read_relay_snapshot(..).unwrap()`.
func tcRelaySnapshot(t *testing.T, relayRoot string) core.RelaySnapshot {
	t.Helper()
	snapshot, err := worker.ReadRelaySnapshot(relayRoot)
	requireNoError(t, err)
	return snapshot
}

// tcStep names the step a fixture error came from, which `t.Helper` hides.
func tcStep(step string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", step, err)
}

// Rust: `Result::unwrap_err`.
func tcRequireError(t *testing.T, err error) error {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error, got none")
	}
	return err
}

// Rust: the hold a started relay reports in its operational state.
func tcRequireHold(t *testing.T, relayRoot string) core.InPlaceMoveHold {
	t.Helper()
	snapshot := tcRelaySnapshot(t, relayRoot)
	operational := snapshot.OperationalState()
	if operational.InPlaceMoveHold == nil {
		t.Fatal("the relay holds no in-place Move dispatch")
	}
	return *operational.InPlaceMoveHold
}

func tcMoveOutcomeText(outcome core.MoveOutcome) string {
	encoded, err := json.Marshal(outcome)
	if err != nil {
		return err.Error()
	}
	return string(encoded)
}

func stagedRunCase(t *testing.T, mode string) {
	t.Helper()
	installIsolatedWriter(t)
	ctx := context.Background()
	destinationKind := core.HarnessKindClaude
	if mode == "subagent-cross" {
		destinationKind = core.HarnessKindCodex
	}
	fixture := TestFixturesInPlaceFixture(destinationKind, core.HarnessKindClaude)
	defer fixture.Drop()
	if mode == "live-native" {
		session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
		if session == nil {
			t.Fatal("the fixture session is missing")
		}
		stale := "stale-native"
		session.NativeSessionID = &stale
		requireNoError(t, store.SaveSession(session))
	}
	sourceSession := *fixture.Controller.State.Sessions.Index(core.LatchRelaySession)
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	if strings.HasPrefix(mode, "subagent-") {
		parent := sourceSession
		parent.ID = "parent-move"
		parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(filepath.Dir(fixture.WorkerRoot), parent.ID)}
		requireNoError(t, tcStep("save the parent session", store.SaveSession(&parent)))
		encoded, err := json.Marshal(map[string]any{
			"child_session_id": sourceSession.ID, "parent_session_id": parent.ID,
			"task_name": "move child", "profile_id": InPlaceSourceProfile,
			"working_directory": "", "initial_prompt": "work", "request_key": "live-child",
			"model": "stale-spawn-model", "created_at": sourceSession.CreatedAt,
		})
		requireNoError(t, err)
		var relation core.SubagentRecord
		requireNoError(t, json.Unmarshal(encoded, &relation))
		requireNoError(t, tcStep("save the sub-agent session", store.SaveSubagentSession(&sourceSession, &relation)))
		fixture.Controller.State, err = store.LoadState()
		requireNoError(t, tcStep("load the state", err))
		group := core.GeneratedPromptSubagentSpawnID(relation.Kind.StartupRequestKey(relation.RequestKey))
		prompt := store.StartupStepID(group, "prompt")
		seed, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
		requireNoError(t, err)
		seed.Handle(core.RelayRequestEnvelope{
			RequestID:       "seed-assignment",
			ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestSubmit{
				CommandID: prompt,
				Command:   core.RelayCommandPrompt{Prompt: textPrompt("original assignment")},
			},
		})
		claimed, err := seed.ClaimPendingCommands(true)
		requireNoError(t, err)
		if len(claimed) != 1 {
			t.Fatalf("claimed %d commands, want 1", len(claimed))
		}
		_, err = seed.RecordCommandCompleted(prompt, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
		requireNoError(t, err)
		// Rust drops the seed here, which releases the relay root for the
		// relay the Move starts.
		seed.Shutdown()
	}
	before := stagedLiveFiles(t, fixture.WorkerRoot)
	var marker string
	switch mode {
	case "refused":
		marker = "reject-in-place-restart"
	case "lost-reply":
		marker = "lose-in-place-restart-reply"
	case "failed", "legacy-failed":
		marker = "fail-in-place-after-commit"
	}
	if marker != "" {
		requireNoError(t, os.WriteFile(filepath.Join(relayRoot, marker), []byte("test"), 0o666))
	}
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)

	channels := StartSourceRelayManager(ctx, relayRoot)
	executor := stagedMoveExecutor()
	admission := store.SessionAdmission(core.LatchRelaySession)
	result := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{})
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	switch mode {
	case "refused":
		_ = tcRequireError(t, result)
		if after := stagedLiveFiles(t, fixture.WorkerRoot); !reflect.DeepEqual(after, before) {
			t.Fatal("a refused reload changed the live worker files")
		}
		stagedAssertCandidatesEmpty(t, fixture.WorkerRoot)
		if operation.InPlaceState.IsFenced() {
			t.Fatal("a refused reload left the credential fence")
		}
		if held := operation.InPlaceState.HeldCommandIDs(); len(held) != 0 {
			t.Fatalf("held command ids = %v", held)
		}
		session := tcLoadSession(t)
		if session.LastProfile != InPlaceSourceProfile {
			t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceSourceProfile)
		}
		if session.State != core.SessionStateRunning {
			t.Fatalf("state = %q, want running", session.State)
		}
		relay := tcRelaySnapshot(t, relayRoot)
		if relay.OperationalState().InPlaceMoveHold != nil {
			t.Fatal("the relay still holds the dispatch")
		}
	case "success", "live-native", "subagent-same", "subagent-cross":
		requireNoError(t, result)
		session := tcLoadSession(t)
		if session.LastProfile != InPlaceDestinationProfile {
			t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceDestinationProfile)
		}
		if session.State != core.SessionStateRunning {
			t.Fatalf("state = %q, want running", session.State)
		}
		stagedAssertCandidatesEmpty(t, fixture.WorkerRoot)
		record, err := worker.ReadLaunchRecord(fixture.WorkerRoot)
		requireNoError(t, err)
		if record.Revision != 4 || record.State != worker.LaunchAccepted {
			t.Fatalf("launch record after reload = %+v, want accepted revision 4", record)
		}
		launch, err := core.WorkerLaunchConfigRead(filepath.Join(fixture.WorkerRoot, core.FencedWorkerSettingsFile))
		requireNoError(t, err)
		if launch.AcceptedReloadOperationID == nil || *launch.AcceptedReloadOperationID != operation.OperationID {
			t.Fatalf("accepted reload operation id = %v, want %q", launch.AcceptedReloadOperationID, operation.OperationID)
		}
		if mode == "live-native" {
			if launch.NativeSessionID == nil || *launch.NativeSessionID != "native-session" {
				t.Fatalf("launch native session id = %v", launch.NativeSessionID)
			}
			if session.NativeSessionID == nil || *session.NativeSessionID != "native-session" {
				t.Fatalf("session native session id = %v", session.NativeSessionID)
			}
		}
		if strings.HasPrefix(mode, "subagent-") {
			if launch.InitialModel != nil {
				t.Fatalf("initial model = %q, want none", *launch.InitialModel)
			}
			if calls := executor.MoveStopCalls(); calls != 0 {
				t.Fatalf("move stop calls = %d, want 0", calls)
			}
		}
		if destinationKind == core.HarnessKindClaude {
			settings, err := os.ReadFile(filepath.Join(fixture.WorkerRoot, "profile", "settings.json"))
			requireNoError(t, err)
			if !strings.Contains(string(settings), "destination") {
				t.Fatalf("settings.json = %q, want the destination profile", settings)
			}
		}
	case "lost-reply":
		_ = tcRequireError(t, result)
		if !operation.InPlaceState.IsFenced() {
			t.Fatal("a lost reply must keep the fence")
		}
		if session := tcLoadSession(t); session.LastProfile != InPlaceSourceProfile {
			t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceSourceProfile)
		}
		requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, "profile", "settings.json"), []byte("worker-configured destination"), 0o666))
		requireNoError(t, os.WriteFile(filepath.Join(fixture.DestinationHome, "settings.json"), []byte("invalid canonical settings: staging must be skipped"), 0o666))
		// A restart that already committed under an older worker must settle
		// forward without sending a new reload.
		legacyChannels, err := sessionruntime.SpawnSessionManager(ctx)
		requireNoError(t, err)
		legacy := LatchRelayTarget(relayRoot, nil, ReleaseSupportSupported, false)
		legacy.Spec.Env[core.LatchRelayMaxProtocol] = "92"
		requireNoError(t, legacyChannels.Targets.Send([]sessiontypes.RelaySessionTarget{legacy}))
		outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &legacyChannels.Control, LifecycleWorker{})
		requireNoError(t, err)
		requireNoError(t, legacyChannels.Shutdown.Shutdown(ctx))
		if outcome.Outcome != "completed" {
			t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
		}
		settings, err := os.ReadFile(filepath.Join(fixture.WorkerRoot, "profile", "settings.json"))
		requireNoError(t, err)
		if string(settings) != "worker-configured destination" {
			t.Fatalf("settings.json = %q", settings)
		}
		if session := tcLoadSession(t); session.LastProfile != InPlaceDestinationProfile {
			t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceDestinationProfile)
		}
		requests, err := os.ReadFile(filepath.Join(relayRoot, "in-place-move-requests.log"))
		requireNoError(t, err)
		if count := strings.Count(string(requests), "restart_harness_in_place"); count != 1 {
			t.Fatalf("restart_harness_in_place requests = %d, want 1", count)
		}
		stagedAssertCandidatesEmpty(t, fixture.WorkerRoot)
	case "failed", "legacy-failed":
		if mode == "failed" {
			// The stand-in writes the failure in the root's selected layout.
			layout, err := core.LocalWorkerRootLayout(fixture.WorkerRoot)
			requireNoError(t, err)
			exit := tbReadFile(t, filepath.Join(fixture.WorkerRoot, layout.ExitEvidence))
			var evidence map[string]any
			requireNoError(t, json.Unmarshal(exit, &evidence))
			evidence["launch_id"] = "older-launch"
			stale, err := json.Marshal(evidence)
			requireNoError(t, err)
			requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.FencedWorkerExitFile), stale, 0o666))
			_, found, err := fixture.Controller.committedInPlaceFailure(&operation, executor)
			requireNoError(t, err)
			if found {
				t.Fatal("a previous worker exit was attributed to the accepted launch")
			}
			evidence["launch_id"] = "stand-in-launch"
			exit, err = json.Marshal(evidence)
			requireNoError(t, err)
			requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.FencedWorkerExitFile), exit, 0o666))
		}
		executeError := tcRequireError(t, result)
		outcome, err := fixture.Controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: executeError}, executor)
		requireNoError(t, err)
		session := tcLoadSession(t)
		if session.LastProfile != InPlaceDestinationProfile {
			t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceDestinationProfile)
		}
		if session.State != core.SessionStateError {
			t.Fatalf("state = %q, want error", session.State)
		}
		if session.LastError == nil || *session.LastError != "replacement harness failed after commit" {
			t.Fatalf("last error = %v", session.LastError)
		}
		if outcome.PublicError != nil {
			t.Fatalf("the raw post-commit reload diagnostic is not published: %q", *outcome.PublicError)
		}
		if operation.InPlaceState.IsFenced() {
			t.Fatal("the failed Move left the fence")
		}
		if operation.Phase != core.MovePhaseFailed {
			t.Fatalf("phase = %q, want failed", operation.Phase)
		}
		if operation.QueueAdmissionStarted {
			t.Fatal("reload failure must precede queue release")
		}
		requireNoSwitchedInPlaceNotice(t)
		committed := stagedLiveFiles(t, fixture.WorkerRoot)
		// Recreate the daemon crash window: worker committed B and wrote its
		// exit failure, while the database still names A.
		requireNoError(t, store.SaveSession(&sourceSession))
		fixture.Controller.State.Sessions.Insert(core.LatchRelaySession, sourceSession)
		operation.Phase = core.MovePhaseCapturing
		operation.Error = nil
		relay := tcRelaySnapshot(t, relayRoot)
		operational := relay.OperationalState()
		if operational.StoreID == nil {
			t.Fatal("the relay has no store id")
		}
		operation.InPlaceState.FenceDispatch(*operational.StoreID)
		requireNoError(t, store.SaveMoveOperation(&operation))
		channels = StartSourceRelayManager(ctx, relayRoot)
		outcome, err = fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control, LifecycleWorker{})
		requireNoError(t, err)
		requireNoError(t, channels.Shutdown.Shutdown(ctx))
		if outcome.Outcome != "failed" {
			t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
		}
		session = tcLoadSession(t)
		if session.LastProfile != InPlaceDestinationProfile {
			t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceDestinationProfile)
		}
		if session.State != core.SessionStateError {
			t.Fatalf("state = %q, want error", session.State)
		}
		if session.LastError == nil || *session.LastError != "replacement harness failed after commit" {
			t.Fatalf("last error = %v", session.LastError)
		}
		saved := tcLoadMove(t)
		if _, fenced := saved.InPlaceState.ExpectedStoreIDOf(); fenced {
			t.Fatal("the recovered Move still names an expected store")
		}
		if live := stagedLiveFiles(t, fixture.WorkerRoot); !reflect.DeepEqual(live, committed) {
			t.Fatal("recovery changed the committed live worker files")
		}
	default:
		panic("unreachable run_case mode " + mode)
	}
}

func stagedSubagentAdmissionOpen(t *testing.T, relayRoot string) bool {
	t.Helper()
	path := filepath.Join(filepath.Dir(relayRoot), core.LatchRelaySession, "subagents.json")
	contents, err := os.ReadFile(path)
	requireNoError(t, err)
	var queue map[string]any
	requireNoError(t, json.Unmarshal(contents, &queue))
	open, ok := queue["mutating_admission_open"].(bool)
	if !ok {
		t.Fatalf("mutating_admission_open is not a boolean: %v", queue["mutating_admission_open"])
	}
	return open
}

func stagedWriteCommittedLaunch(t *testing.T, workerRoot string, operationID string) {
	t.Helper()
	stagedWriteCommittedLaunchWithEnvironment(t, workerRoot, operationID, map[string]string{})
}

func stagedWriteCommittedLaunchWithEnvironment(t *testing.T, workerRoot string, operationID string, environment map[string]string) {
	t.Helper()
	home := filepath.Join(workerRoot, "profile")
	if environment["AWS_PROFILE"] != "" {
		workerstaging.ApplyAwsLaunchEnvironment(environment, home, &core.AwsCredentialSource{Environment: environment}, core.SshHostOsPosix)
	}
	encoded, err := json.Marshal(map[string]any{
		"session_id":                   core.LatchRelaySession,
		"harness":                      "claude",
		"bridge_command":               "/usr/bin/false",
		"bridge_args":                  []string{},
		"harness_home":                 home,
		"environment":                  environment,
		"cwd":                          "workspace",
		"execution_policy":             true,
		"accepted_reload_operation_id": operationID,
	})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(workerRoot, "launch.json"), encoded, 0o666))
}

// Hard-won: in-place Move staged a stale database native session ID over the live worker's ID.
func TestInPlaceMoveUsesLiveNativeSessionID(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedRunCase(t, "live-native")
	}
}

func TestSubagentMoveLiveSameHarnessKeepsCurrentModel(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedRunCase(t, "subagent-same")
	}
}

func TestSubagentMoveLiveCrossHarnessDiscardsSpawnModel(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedRunCase(t, "subagent-cross")
	}
}

func TestInPlaceMoveLostReplyRetrySkipsStagingAndRestart(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedRunCase(t, "lost-reply")
	}
}

func TestInPlaceMoveFailedCommittedReloadAndDeadRecoverySettleDestinationError(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedRunCase(t, "failed")
	}
}

func TestLegacyInPlaceMoveFailedCommittedReloadSettlesAndReleasesFence(t *testing.T) {
	skipLocalBareOnWindows(t)
	if stagedIsolated(t) {
		stagedRunCase(t, "legacy-failed")
	}
}

func TestInPlaceMoveDatabaseFailureAfterCommitKeepsFenceUntilRecovery(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "fail-in-place-after-commit"), []byte("test"), 0o666))
	connection, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer connection.Close()
	_, err = connection.Exec("CREATE TRIGGER reject_destination_session BEFORE UPDATE ON sessions WHEN NEW.last_profile = 'claude-destination' BEGIN SELECT RAISE(ABORT, 'injected destination write failure'); END;")
	requireNoError(t, err)
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)

	channels := StartSourceRelayManager(ctx, relayRoot)
	executor := stagedMoveExecutor()
	admission := store.SessionAdmission(core.LatchRelaySession)
	executeError := tcRequireError(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if text := alternateErrorText(executeError); !strings.Contains(text, "injected destination write failure") {
		t.Fatalf("%s", text)
	}
	if !operation.InPlaceState.IsFenced() {
		t.Fatal("the Move must keep its fence after the committed reload")
	}
	if session := tcLoadSession(t); session.LastProfile != InPlaceSourceProfile {
		t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceSourceProfile)
	}
	receipt, err := core.WorkerLaunchConfigRead(filepath.Join(fixture.WorkerRoot, core.FencedWorkerSettingsFile))
	requireNoError(t, err)
	if receipt.AcceptedReloadOperationID == nil || *receipt.AcceptedReloadOperationID != operation.OperationID {
		t.Fatalf("accepted reload operation id = %v, want %q", receipt.AcceptedReloadOperationID, operation.OperationID)
	}
	outcome, err := fixture.Controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: executeError}, executor)
	requireNoError(t, err)
	if outcome.Outcome != "interrupted" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	interrupted := tcLoadMove(t)
	if _, fenced := interrupted.InPlaceState.ExpectedStoreIDOf(); !fenced {
		t.Fatal("the interrupted Move must keep its expected store id")
	}
	_, err = connection.Exec("DROP TRIGGER reject_destination_session;")
	requireNoError(t, err)
	fixture.Controller.State, err = store.LoadState()
	requireNoError(t, err)
	channels = StartSourceRelayManager(ctx, relayRoot)
	outcome, err = fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if outcome.Outcome != "failed" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	session := tcLoadSession(t)
	if session.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceDestinationProfile)
	}
	if session.State != core.SessionStateError {
		t.Fatalf("state = %q, want error", session.State)
	}
	settled := tcLoadMove(t)
	if _, fenced := settled.InPlaceState.ExpectedStoreIDOf(); fenced {
		t.Fatal("the recovered Move still names an expected store")
	}
}

// Hard-won: #1673: a reload failure was settled and its hold released after a daemon handoff had closed admission.
func TestInPlaceMoveReloadFailureAfterAdmissionClosedSettlesNothing(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "reject-in-place-restart"), []byte("test"), 0o666))
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)

	channels := StartSourceRelayManager(ctx, relayRoot)
	executor := stagedMoveExecutor()
	refused := "in-place Move reload"
	executor.RefuseResume = &refused
	admission := store.SessionAdmission(core.LatchRelaySession)
	executeError := tcRequireError(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if text := alternateErrorText(executeError); !strings.Contains(text, "handoff") {
		t.Fatalf("%s", text)
	}
	// The successor daemon decides: the hold and fence stay, and nothing was
	// written to the session record.
	hold := tcRequireHold(t, relayRoot)
	if hold.OperationID != operation.OperationID {
		t.Fatalf("hold operation id = %q, want %q", hold.OperationID, operation.OperationID)
	}
	if !operation.InPlaceState.IsFenced() {
		t.Fatal("the fence must stay")
	}
	if session := tcLoadSession(t); session.LastProfile != InPlaceSourceProfile {
		t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceSourceProfile)
	}
}

// Hard-won: #1673: an unbounded in-place reload wait outlived daemon shutdown and cancellation.
func TestInPlaceMoveInterruptDuringReloadReturnsPromptlyAndRecoverySettles(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	stallMarker := filepath.Join(relayRoot, "stall-in-place-restart-reply")
	requireNoError(t, os.WriteFile(stallMarker, []byte("test"), 0o666))
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)

	channels := StartSourceRelayManager(ctx, relayRoot)
	executor := stagedMoveExecutor()
	admission := store.SessionAdmission(core.LatchRelaySession)
	var interruptedAt time.Time
	interrupt := make(chan struct{})
	go func() {
		defer close(interrupt)
		// The worker removes the marker once it has recorded the restart,
		// just before it stalls the reply. The request log is written when
		// the request arrives, before the restart is recorded (#1905).
		for attempt := 0; attempt < 200; attempt++ {
			if _, err := os.Stat(stallMarker); errors.Is(err, fs.ErrNotExist) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		executor.Shutdown.Store(true)
		interruptedAt = time.Now()
	}()
	result := fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{})
	returnedAt := time.Now()
	<-interrupt
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if elapsed := returnedAt.Sub(interruptedAt); elapsed >= time.Second {
		t.Fatalf("interruption took %v", elapsed)
	}
	executeError := alternateErrorText(tcRequireError(t, result))
	if !strings.Contains(executeError, "interrupted") {
		t.Fatalf("%s", executeError)
	}
	// The worker's hold and our fence stay for recovery.
	if !operation.InPlaceState.IsFenced() {
		t.Fatal("the fence must stay")
	}
	if session := tcLoadSession(t); session.LastProfile != InPlaceSourceProfile {
		t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceSourceProfile)
	}
	if hold := tcRequireHold(t, relayRoot); !hold.HarnessRestarted {
		t.Fatalf("%+v", hold)
	}
	// The next daemon settles the Move from the hold.
	var err error
	fixture.Controller.State, err = store.LoadState()
	requireNoError(t, err)
	executor = stagedMoveExecutor()
	channels = StartSourceRelayManager(ctx, relayRoot)
	outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if outcome.Outcome != "completed" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	if session := tcLoadSession(t); session.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceDestinationProfile)
	}
}

func TestReleasedReloadFailureKeepsItsRetryWhenTheNoticeWriteFails(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.InPlaceState.FenceDispatch("store")
	operation.InPlaceState.MarkHandoffComplete()
	core.MoveMachineStep(&operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDispatchReleaseStarted})
	requireNoError(t, store.SaveMoveOperation(&operation))
	connection, err := sql.Open("sqlite", store.DatabasePath())
	requireNoError(t, err)
	defer connection.Close()
	_, err = connection.Exec("CREATE TRIGGER reject_notice BEFORE INSERT ON session_notices BEGIN SELECT RAISE(ABORT, 'notice write failed'); END")
	requireNoError(t, err)
	failure := committedReloadFailure{message: "startup failed"}
	err = fixture.Controller.settleInPlaceReloadFailure(&operation, failure)
	if err == nil || !strings.Contains(err.Error(), "notice write failed") {
		t.Fatalf("settle failed reload: %v", err)
	}
	_, err = fixture.Controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: err}, stagedMoveExecutor())
	requireNoError(t, err)
	retry := tcLoadMove(t)
	if retry.Phase != core.MovePhaseDispatchReleased || !retry.QueueAdmissionIncomplete() {
		t.Fatalf("lost retry after failed notice: %+v", retry)
	}
	_, err = connection.Exec("DROP TRIGGER reject_notice")
	requireNoError(t, err)
	requireNoError(t, fixture.Controller.settleInPlaceReloadFailure(&retry, failure))
	requireInterruptedSwitchNotice(t, retry, "The reload failed, but the session kept the new profile.")
}

func TestInPlaceMoveCancelledAfterTheHoldWasReleased(t *testing.T) {
	checkMoveAfterHoldReleased(t, core.MovePhaseCancelled, "The Move was cancelled, but the session kept the new profile.")
}

func TestInPlaceMoveFailedAfterTheHoldWasReleased(t *testing.T) {
	checkMoveAfterHoldReleased(t, core.MovePhaseFailed, "The Move failed, but the session kept the new profile.")
}

func checkMoveAfterHoldReleased(t *testing.T, phase core.MovePhase, reason string) {
	t.Helper()
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	requireNoError(t, fixture.Controller.applyInPlaceDestination(&operation))
	requireNoError(t, store.SaveResumedSession(fixture.Controller.State.Sessions.Index(core.LatchRelaySession), nil))
	operation.InPlaceState.FenceDispatch("store")
	operation.InPlaceState.MarkHandoffComplete()
	core.MoveMachineStep(&operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindFenceAborted})
	failure := errors.New("queue preparation failed")
	if phase == core.MovePhaseCancelled {
		operation.CancellationRequested = true
		failure = core.OperationCancelled("cancelled")
	}
	requireNoError(t, store.SaveMoveOperation(&operation))
	_, err := fixture.Controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: failure}, stagedMoveExecutor())
	requireNoError(t, err)
	if settled := tcLoadMove(t); settled.Phase != phase || settled.InPlaceState.Kind != core.InPlaceMoveStateSettledOnDestination {
		t.Fatalf("expected %s on the destination, got %+v", phase, settled)
	}
	requireInterruptedSwitchNotice(t, operation, reason)
	requireNoError(t, store.DeleteSessionNotice(operation.NoticeCommandID()))
	requireNoError(t, fixture.Controller.retireDeadInPlaceMove(core.LatchRelaySession, "the environment was rebuilt"))
	requireNoSwitchedInPlaceNotice(t)
}

func TestInPlaceMoveCancelledAfterStartedSettlesDestinationAndInstallsRecentHandoff(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindCodex)
	defer fixture.Drop()
	source := *fixture.Controller.State.Sessions.Index(core.LatchRelaySession)
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	envelope := func(request core.RelayRequest) core.RelayRequestEnvelope {
		return core.RelayRequestEnvelope{
			RequestID:       "cancel-seed",
			ProtocolVersion: core.RelayProtocolVersion,
			Request:         request,
		}
	}
	seed, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	history := "Keep the source conversation context when cancellation retains destination ownership."
	seed.Handle(envelope(core.RelayRequestSubmit{
		CommandID: "cmd-cancel-history",
		Command:   core.RelayCommandPrompt{Prompt: textPrompt(history)},
	}))
	claimed, err := seed.ClaimPendingCommands(true)
	requireNoError(t, err)
	if len(claimed) != 1 {
		t.Fatalf("claimed %d commands, want 1", len(claimed))
	}
	seed.Handle(envelope(core.RelayRequestSubmit{
		CommandID: "cmd-existing-user",
		Command:   core.RelayCommandPrompt{Prompt: textPrompt("existing queued user work")},
	}))
	seedOperational := seed.OperationalState()
	if seedOperational.StoreID == nil {
		t.Fatal("the seed relay has no store id")
	}
	storeID := *seedOperational.StoreID
	held := seed.Handle(envelope(core.RelayRequestHoldInPlaceMoveDispatch{
		OperationID:     operation.OperationID,
		ExpectedStoreID: storeID,
	}))
	heldOk, isOk := held.Body.(core.RelayResponseBodyOk)
	if !isOk {
		t.Fatalf("hold expected: %#v", held.Body)
	}
	heldPayload, isHeld := heldOk.Payload.(core.RelayResponsePayloadInPlaceMoveDispatchHeld)
	if !isHeld {
		t.Fatalf("hold expected: %#v", heldOk.Payload)
	}
	capturedPendingCommandIDs := heldPayload.CapturedPendingCommandIDs
	if !reflect.DeepEqual(capturedPendingCommandIDs, []string{"cmd-existing-user"}) {
		t.Fatalf("captured pending command ids = %v", capturedPendingCommandIDs)
	}
	_, err = seed.RecordCommandCompleted("cmd-cancel-history", core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
	requireNoError(t, err)
	// Rust: `drop(seed)`.
	seed.Shutdown()
	operation.InPlaceState.FenceDispatch(storeID)
	operation.InPlaceState.RecordHeldCommandIDs(capturedPendingCommandIDs)
	requireNoError(t, store.SaveMoveOperation(&operation))

	executor := stagedMoveExecutor()
	admission := store.SessionAdmission(core.LatchRelaySession)
	channels := StartSourceRelayManager(ctx, relayRoot)
	relay, err := moveSourceRelayLease(ctx, &admission, &channels.Control, core.LatchRelaySession)
	requireNoError(t, err)
	owner := relay.owner()
	if owner == nil {
		t.Fatal("the leased relay holds no worker permit")
	}
	requireNoError(t, fixture.Controller.applyInPlaceDestination(&operation))
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: fixture.WorkerRoot}
	candidate, err := core.NewCommandID("cancel-candidate")
	requireNoError(t, err)
	_, err = fixture.Controller.prepareWorkerFilesFor(owner.ScopeBlocking(ctx), core.LatchRelaySession, &backend, fixture.WorkerRoot, executor,
		workerstaging.WorkerFilePreparation{
			Kind:            workerstaging.WorkerFilePreparationStageCandidate,
			OperationID:     operation.OperationID,
			ExpectedStoreID: storeID,
			CandidateID:     candidate,
			WorkerProtocol:  core.RelayProtocolVersion,
		},
		workerstaging.LaunchHistoryStored{})
	requireNoError(t, err)
	launch, err := fixture.Controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
	requireNoError(t, err)
	conn := controllerRelayLeaseConnectionMut(&relay.v0)
	requireNoError(t, conn.Client.RestartHarnessInPlace(ctx, core.RelayRequestRestartHarnessInPlace{
		OperationID: operation.OperationID, ExpectedStoreID: storeID, LaunchConfig: launch, CandidateID: &candidate,
	}))
	status, err := conn.Client.Status(ctx)
	requireNoError(t, err)
	if status.InPlaceMoveHold == nil {
		t.Fatal("the relay holds no in-place Move dispatch")
	}
	if phase := status.InPlaceMoveHold.ReloadPhase; phase == nil || phase.Phase != core.InPlaceReloadPhaseStarted {
		t.Fatalf("reload phase = %+v, want started", phase)
	}
	// The reply was lost before the controller published destination B.
	fixture.Controller.State.Sessions.Insert(core.LatchRelaySession, source)
	stale := core.MoveFailurePrefix + ": stale cancellation failure"
	{
		session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
		session.SetLastFailure(core.SessionFailureMove, stale)
		requireNoError(t, store.SaveSession(session))
	}
	if session := tcLoadSession(t); session.LastProfile != InPlaceSourceProfile {
		t.Fatalf("last profile = %q, want %q", session.LastProfile, InPlaceSourceProfile)
	}
	relay.Drop()
	owner.Release()
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	operation.CancellationRequested = true
	operation.Queue = core.ResumeQueueDispositionStart
	quotaStopReason := "quota exhausted"
	operation.QuotaStopReason = &quotaStopReason
	quotaContinuation := core.QuotaMoveContinuationPrompt
	operation.QuotaContinuation = &quotaContinuation
	continuationCommandID := "cmd-must-not-continue"
	operation.InPlaceContinuationCommandID = &continuationCommandID
	requireNoError(t, store.SaveMoveOperation(&operation))
	channels = StartSourceRelayManager(ctx, relayRoot)
	outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, operation, executor, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if outcome.Outcome != "cancelled" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	if outcome.Error == nil || !strings.Contains(*outcome.Error, "destination retained") {
		t.Fatalf("outcome error = %v", outcome.Error)
	}
	record := tcLoadSession(t)
	if record.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("last profile = %q, want %q", record.LastProfile, InPlaceDestinationProfile)
	}
	if record.HarnessKind != core.HarnessKindClaude {
		t.Fatalf("harness kind = %q, want claude", record.HarnessKind)
	}
	if record.LastError != nil {
		t.Fatalf("last error = %q", *record.LastError)
	}
	if inMemory := fixture.Controller.State.Sessions.Index(core.LatchRelaySession).LastError; inMemory != nil {
		t.Fatalf("the in-memory view must clear the stale Move failure too: %q", *inMemory)
	}
	requireInterruptedSwitchNotice(t, operation, "The Move was cancelled, but the session kept the new profile.")
	settled := tcLoadMove(t)
	if !settled.InPlaceState.HandoffComplete() {
		t.Fatal("the handoff must be complete")
	}
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the settled Move must not be fenced")
	}
	if held := settled.InPlaceState.HeldCommandIDs(); len(held) != 0 {
		t.Fatalf("held command ids = %v", held)
	}
	snapshot := tcRelaySnapshot(t, relayRoot)
	if snapshot.InPlaceMoveHold != nil {
		t.Fatal("the relay still holds the dispatch")
	}
	if _, handled := snapshot.HandledCommands["cmd-must-not-continue"]; handled {
		t.Fatal("the quota continuation must not run on a cancelled Move")
	}
	if dispatch := snapshot.Dispatches["cmd-existing-user"]; dispatch.State != core.RelayDispatchStateInFlight {
		t.Fatalf("cmd-existing-user dispatch state = %q, want in flight", dispatch.State)
	}
	if snapshot.PendingPromptContext != nil {
		t.Fatalf("pending prompt context = %+v", snapshot.PendingPromptContext)
	}
	frozen, retained := snapshot.FrozenPromptContexts["cmd-existing-user"]
	if !retained {
		t.Fatal("started command retains the handoff")
	}
	if !strings.Contains(frozen, history) {
		t.Fatalf("%s", frozen)
	}
	requests, err := os.ReadFile(filepath.Join(relayRoot, "in-place-move-requests.log"))
	requireNoError(t, err)
	if strings.Contains(string(requests), "submit_front") {
		t.Fatalf("a cancelled Move must not submit its continuation: %s", requests)
	}
	if strings.Contains(string(requests), "discard_held_move_commands") {
		t.Fatalf("a cancelled Move must not discard its held commands: %s", requests)
	}
}

// A lost reply to `HoldInPlaceMoveDispatch` leaves the worker's hold
// durable. The Move must keep its fence and closed sub-agent admission, and
// the same operation must complete on retry.
func TestLostHoldReplyKeepsTheFenceAndTheSameOperationFinishes(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "lose-in-place-hold-reply"), []byte("test"), 0o666))
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	firstID := operation.OperationID
	admission := store.SessionAdmission(core.LatchRelaySession)

	channels := StartSourceRelayManager(ctx, relayRoot)
	executor := stagedMoveExecutor()
	executeError := tcRequireError(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
	// The worker committed the hold before its reply was lost.
	if !operation.InPlaceState.IsFenced() {
		t.Fatalf("%s", alternateErrorText(executeError))
	}
	if operation.OperationID != firstID {
		t.Fatalf("operation id = %q, want %q", operation.OperationID, firstID)
	}
	outcome, err := fixture.Controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: executeError}, executor)
	requireNoError(t, err)
	if outcome.Outcome != "interrupted" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	// The lost reply is ambiguous, so sub-agent admission stays closed.
	if stagedSubagentAdmissionOpen(t, relayRoot) {
		t.Fatal("a lost hold reply must not reopen sub-agent admission")
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	interrupted := tcLoadMove(t)
	if interrupted.OperationID != firstID {
		t.Fatalf("operation id = %q, want %q", interrupted.OperationID, firstID)
	}
	if !interrupted.InPlaceState.IsFenced() {
		t.Fatal("the interrupted Move must stay fenced")
	}
	fixture.Controller.State, err = store.LoadState()
	requireNoError(t, err)

	channels = StartSourceRelayManager(ctx, relayRoot)
	executor = stagedMoveExecutor()
	retried := tcLoadMove(t)
	requireNoError(t, fixture.Controller.ExecuteMove(ctx, &admission, &retried, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
	outcome, err = fixture.Controller.FinishMoveResult(&retried, async.Result[struct{}]{}, executor)
	requireNoError(t, err)
	if outcome.Outcome != "completed" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	if outcome.OperationID != firstID {
		t.Fatalf("outcome operation id = %q, want %q", outcome.OperationID, firstID)
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	settled := tcLoadMove(t)
	if settled.OperationID != firstID {
		t.Fatalf("operation id = %q, want %q", settled.OperationID, firstID)
	}
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the settled Move must not be fenced")
	}
	if !stagedSubagentAdmissionOpen(t, relayRoot) {
		t.Fatal("sub-agent admission must be open after the Move")
	}
}

// An `Internal` error is raised after the hold was committed, exactly like a
// failed snapshot persist. It is ambiguous: keep the fence, finish the same
// operation on retry, and never reopen admission on the failure.
func TestInternalHoldErrorAfterCommitKeepsTheFenceUntilRetry(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "internal-in-place-hold"), []byte("test"), 0o666))
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	firstID := operation.OperationID
	admission := store.SessionAdmission(core.LatchRelaySession)

	channels := StartSourceRelayManager(ctx, relayRoot)
	executor := stagedMoveExecutor()
	executeError := tcRequireError(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
	if text := alternateErrorText(executeError); !strings.Contains(text, "persist relay snapshot failed after commit") {
		t.Fatalf("%s", text)
	}
	if !operation.InPlaceState.IsFenced() {
		t.Fatal("the Move must keep its fence")
	}
	outcome, err := fixture.Controller.FinishMoveResult(&operation, async.Result[struct{}]{Err: executeError}, executor)
	requireNoError(t, err)
	if outcome.Outcome != "interrupted" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	if stagedSubagentAdmissionOpen(t, relayRoot) {
		t.Fatal("a committed hold with a failed reply must not reopen sub-agent admission")
	}

	// The retry reuses the committed hold and finishes the Move.
	retried := tcLoadMove(t)
	requireNoError(t, fixture.Controller.ExecuteMove(ctx, &admission, &retried, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
	outcome, err = fixture.Controller.FinishMoveResult(&retried, async.Result[struct{}]{}, executor)
	requireNoError(t, err)
	if outcome.Outcome != "completed" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	if outcome.OperationID != firstID {
		t.Fatalf("outcome operation id = %q, want %q", outcome.OperationID, firstID)
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if !stagedSubagentAdmissionOpen(t, relayRoot) {
		t.Fatal("sub-agent admission must be open after the Move")
	}
}

// A typed pre-commit refusal proves the worker holds nothing: the Move
// clears its fence and reopens sub-agent admission.
func TestRejectedHoldBeforeCommitClearsTheFenceAndReopensAdmission(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "reject-in-place-hold"), []byte("test"), 0o666))
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	admission := store.SessionAdmission(core.LatchRelaySession)

	channels := StartSourceRelayManager(ctx, relayRoot)
	executor := stagedMoveExecutor()
	executeError := tcRequireError(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
	if text := alternateErrorText(executeError); !strings.Contains(text, "dispatch is already held") {
		t.Fatalf("%s", text)
	}
	if operation.InPlaceState.IsFenced() {
		t.Fatal("a pre-commit refusal must clear the credential fence")
	}
	if !stagedSubagentAdmissionOpen(t, relayRoot) {
		t.Fatal("a pre-commit refusal must reopen sub-agent admission")
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
}

// A retried `DispatchReleased` Move finishes the idempotent release instead
// of entering the cross-target suspend path, and no stale process-local queue
// hold survives it.
func TestRetryingDispatchReleasedReleasesAndClearsTheQueueHold(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseDispatchReleased
	operation.QueueAdmissionStarted = true
	operation.InPlaceState.MarkHandoffComplete()
	seed, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
	requireNoError(t, err)
	seedOperational := seed.OperationalState()
	if seedOperational.StoreID == nil {
		t.Fatal("the seed relay has no store id")
	}
	// Rust: the temporary relay is dropped at the end of the statement.
	seed.Shutdown()
	operation.InPlaceState.FenceDispatch(*seedOperational.StoreID)
	worker.SeedInPlaceHold(relayRoot, operation.OperationID, true)
	requireNoError(t, store.SaveMoveOperation(&operation))
	// What a daemon restarted at `DispatchReleased` reconstructs.
	RestoreMoveQueueHold(&operation)
	if !sessionruntime.MoveHasPendingQueue(core.LatchRelaySession) {
		t.Fatal("the restored Move must hold the queue")
	}
	if !sessionruntime.MoveOwnsSession(core.LatchRelaySession) {
		t.Fatal("the restored Move must own the session")
	}
	session := tcLoadSession(t)
	interruptedMessage := core.MoveFailurePrefix + " Move failed: interrupted while releasing dispatch"
	session.SetLastFailure(core.SessionFailureMove, interruptedMessage)
	requireNoError(t, store.SaveLifecycleSession(&session))
	admission := store.SessionAdmission(core.LatchRelaySession)
	executor := stagedMoveExecutor()

	channels := StartSourceRelayManager(ctx, relayRoot)
	requireNoError(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, executor, &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
	outcome, err := fixture.Controller.FinishMoveResult(&operation, async.Result[struct{}]{}, executor)
	requireNoError(t, err)
	if outcome.Outcome != "completed" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if operation.Phase != core.MovePhaseCompleted {
		t.Fatalf("phase = %q, want completed", operation.Phase)
	}
	if sessionruntime.MoveHasPendingQueue(core.LatchRelaySession) {
		t.Fatal("the queue hold survived the release")
	}
	if sessionruntime.MoveOwnsSession(core.LatchRelaySession) {
		t.Fatal("the Move still owns the session")
	}
	record := tcLoadSession(t)
	if record.LastError != nil {
		t.Fatalf("last error = %q", *record.LastError)
	}
	if sessionruntime.MoveRefusesCommand(core.LatchRelaySession, core.RelayCommandPrompt{Prompt: core.PromptBlocks()}) {
		t.Fatal("a finished Move must not refuse commands")
	}
	if calls := executor.MoveStopCalls(); calls != 0 {
		t.Fatalf("a retried release must not suspend the source: %d move stop calls", calls)
	}
	snapshot := tcRelaySnapshot(t, relayRoot)
	if snapshot.OperationalState().InPlaceMoveHold != nil {
		t.Fatal("the relay still holds the dispatch")
	}
}

// Hard-won: #2179: an interrupted in-place Move offered a retry that preparation and execution both refused.
func TestRetryingAnInterruptedInPlaceMoveFinishesItsQueue(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Selection.Consent = core.SuspendConsent{DiscardUntracked: true, AbortOperations: true}
	operation.Phase = core.MovePhaseFailed
	operation.QueueAdmissionStarted = true
	operation.Queue = core.ResumeQueueDispositionStart
	operation.InPlaceState = core.InPlaceMoveState{Kind: core.InPlaceMoveStateSettledOnDestination}
	worker.SeedInPlaceHold(relayRoot, operation.OperationID, true)
	requireNoError(t, store.SaveMoveOperation(&operation))
	// A daemon that starts while the worker is live leaves the retry in place.
	requireNoError(t, releaseInPlaceMoveSources(&fixture.Controller.State, []core.MoveOperation{operation}))
	if stored := tcLoadMove(t); !stored.OffersRetry() {
		t.Fatalf("startup withdrew the retry: %+v", stored)
	}
	session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
	session.LastProfile = InPlaceDestinationProfile
	catalog := profilecatalog.NewProfileCatalog(ctx)
	for _, state := range []core.SessionState{core.SessionStateError, core.SessionStateRunning} {
		session.State = state
		requireNoError(t, store.SaveLifecycleSession(session))
		elsewhere := operation.Selection
		elsewhere.ProfileID = ctlStr(InPlaceSourceProfile)
		if _, err := fixture.Controller.PrepareMoveSessionControlled(ctx, catalog, elsewhere, core.ProcessExecutor{}, nil, nil); err == nil ||
			!strings.Contains(err.Error(), "must be retried with the selection") {
			t.Fatalf("%s: another destination: %v", state, err)
		}
		// `mj move` asks for consent, so its repeated command line leaves it out.
		repeated := operation.Selection
		repeated.Consent = core.SuspendConsent{}
		prepared, err := fixture.Controller.PrepareMoveSessionControlled(ctx, catalog, repeated, core.ProcessExecutor{}, nil, nil)
		requireNoError(t, err)
		if !prepared.InPlace || prepared.OperationID != operation.OperationID || prepared.Selection.Consent != operation.Selection.Consent ||
			prepared.LockedQueue == nil || *prepared.LockedQueue != operation.Queue {
			t.Fatalf("%s: preparation = %+v", state, prepared)
		}
	}

	admission := store.SessionAdmission(core.LatchRelaySession)
	channels := StartSourceRelayManager(ctx, relayRoot)
	requireNoError(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, stagedMoveExecutor(), &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	if settled := tcLoadMove(t); settled.Phase != core.MovePhaseCompleted || settled.QueueAdmissionIncomplete() {
		t.Fatalf("settled = %+v", settled)
	}
	snapshot := tcRelaySnapshot(t, relayRoot)
	if snapshot.OperationalState().InPlaceMoveHold != nil {
		t.Fatal("the relay still holds the dispatch")
	}
}

// A `DispatchReleased` row whose recorded store no longer exists completes:
// the recreated relay cannot carry the old hold.
func TestDispatchReleasedWithARecreatedStoreCompletesWithoutARelease(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseDispatchReleased
	operation.QueueAdmissionStarted = true
	operation.InPlaceState.MarkHandoffComplete()
	operation.InPlaceState.FenceDispatch("store-that-was-replaced")
	requireNoError(t, store.SaveMoveOperation(&operation))
	admission := store.SessionAdmission(core.LatchRelaySession)

	channels := StartSourceRelayManager(ctx, relayRoot)
	outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, tcLoadMove(t), stagedMoveExecutor(), &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	if outcome.Outcome != "completed" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	settled := tcLoadMove(t)
	if settled.Phase != core.MovePhaseCompleted {
		t.Fatalf("phase = %q, want completed", settled.Phase)
	}
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the settled Move must not be fenced")
	}
	if !settled.QueueAdmissionFinished {
		t.Fatal("queue admission must be finished")
	}
	// Rust: `fs::read_to_string(..).unwrap_or_default()`.
	var requests string
	if contents, err := os.ReadFile(filepath.Join(relayRoot, "in-place-move-requests.log")); err == nil {
		requests = string(contents)
	}
	if strings.Contains(requests, "release_in_place_move_dispatch") {
		t.Fatalf("a recreated store with no hold needs no release: %s", requests)
	}
}

// A cancelled fenced Move on a recreated store settles cleanly instead of
// refusing, and keeps the source because no launch committed.
func TestCancelledFencedMoveSettlesOnARecreatedStore(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseFailed
	operation.CancellationRequested = true
	operation.InPlaceState.FenceDispatch("store-that-was-replaced")
	requireNoError(t, store.SaveMoveOperation(&operation))
	admission := store.SessionAdmission(core.LatchRelaySession)

	channels := StartSourceRelayManager(ctx, relayRoot)
	outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, tcLoadMove(t), stagedMoveExecutor(), &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	if outcome.Outcome != "cancelled" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	settled := tcLoadMove(t)
	if settled.Phase != core.MovePhaseCancelled {
		t.Fatalf("phase = %q, want cancelled", settled.Phase)
	}
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the settled Move must not be fenced")
	}
	if !settled.QueueAdmissionFinished {
		t.Fatal("queue admission must be finished")
	}
	if record := tcLoadSession(t); record.LastProfile != InPlaceSourceProfile {
		t.Fatalf("last profile = %q, want %q", record.LastProfile, InPlaceSourceProfile)
	}
	requireNoSwitchedInPlaceNotice(t)
}

// An active non-cancelled fenced Move whose store was recreated settles as
// failed through the same reconciliation, deciding `started` from the
// committed launch rather than re-executing the Move.
func TestActiveFencedMoveOnARecreatedStoreSettlesAsFailed(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	ctx := context.Background()
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.Phase = core.MovePhaseCapturing
	operation.InPlaceState.FenceDispatch("store-that-was-replaced")
	stagedWriteCommittedLaunchWithEnvironment(t, fixture.WorkerRoot, operation.OperationID, map[string]string{"AWS_PROFILE": "accepted", "CLAUDE_CODE_USE_MANTLE": "1"})
	requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.FencedWorkerSettingsFile), tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json")), 0o666))
	requireNoError(t, store.SaveMoveOperation(&operation))
	admission := store.SessionAdmission(core.LatchRelaySession)
	executor := stagedMoveExecutor()

	channels := StartSourceRelayManager(ctx, relayRoot)
	outcome, err := fixture.Controller.RecoverMoveManagedControlled(ctx, &admission, tcLoadMove(t), executor, &channels.Control, LifecycleWorker{})
	requireNoError(t, err)
	if outcome.Outcome != "failed" {
		t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
	}
	requireNoError(t, channels.Shutdown.Shutdown(ctx))
	settled := tcLoadMove(t)
	if settled.Phase != core.MovePhaseFailed {
		t.Fatalf("phase = %q, want failed", settled.Phase)
	}
	if settled.InPlaceState.IsFenced() {
		t.Fatal("the settled Move must not be fenced")
	}
	record := tcLoadSession(t)
	requireMoveAWS(t, &fixture.Controller, &record, "accepted", "managed:CLAUDE_CODE_USE_MANTLE")
	if record.LastProfile != InPlaceDestinationProfile {
		t.Fatalf("the committed launch proves the destination was applied: last profile = %q, want %q", record.LastProfile, InPlaceDestinationProfile)
	}
	requireInterruptedSwitchNotice(t, operation, "The Move failed, but the session kept the new profile.")
	if calls := executor.MoveStopCalls(); calls != 0 {
		t.Fatalf("settling a changed store must not re-execute the Move: %d move stop calls", calls)
	}
}

// requireSwitchedInPlaceNotice checks that the store holds one line for the
// conversation: that the Move switched the session in place.
func requireSwitchedInPlaceNotice(t *testing.T, operationID, text string) {
	t.Helper()
	notices, err := store.LoadSessionNotices(core.LatchRelaySession)
	requireNoError(t, err)
	if len(notices) != 1 || notices[0].CommandID != operationID+"-notice" || notices[0].Text != text ||
		notices[0].Words == nil || notices[0].Words.English() != text {
		t.Fatalf("queued lines = %+v, want one that says %q", notices, text)
	}
}

func requireInterruptedSwitchNotice(t *testing.T, operation core.MoveOperation, reason string) {
	t.Helper()
	requireSwitchedInPlaceNotice(t, operation.OperationID, fmt.Sprintf(
		"Switched from %s / %s to %s / %s in place. %s",
		operation.SourceProfileID, operation.SourceTargetTemplateID, *operation.Selection.ProfileID, *operation.Selection.TargetTemplateID, reason))
}

func requireNoSwitchedInPlaceNotice(t *testing.T) {
	t.Helper()
	notices, err := store.LoadSessionNotices(core.LatchRelaySession)
	requireNoError(t, err)
	if len(notices) != 0 {
		t.Fatalf("queued lines = %+v, want none", notices)
	}
}

// A Resume that rebuilt the environment closes the Move, but the environment
// that the Move switched is gone.
func TestAnInPlaceMoveClosedByARebuiltEnvironmentReportsTheSwitch(t *testing.T) {
	if !stagedIsolated(t) {
		return
	}
	installIsolatedWriter(t)
	fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
	defer fixture.Drop()
	operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
	operation.InPlaceState.MarkHandoffComplete()
	core.MoveMachineStep(&operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDispatchReleaseStarted})
	requireNoError(t, store.SaveMoveOperation(&operation))
	requireNoError(t, fixture.Controller.retireDeadInPlaceMove(core.LatchRelaySession, "the environment was rebuilt"))
	if settled := tcLoadMove(t); settled.Phase != core.MovePhaseCompleted || !settled.QueueAdmissionFinished {
		t.Fatalf("the Move is not closed: %+v", settled)
	}
	requireInterruptedSwitchNotice(t, operation, "The environment was lost before the Move finished.")
	requireNoError(t, store.DeleteSessionNotice(operation.NoticeCommandID()))
	requireNoError(t, fixture.Controller.retireDeadInPlaceMove(core.LatchRelaySession, "the environment was rebuilt"))
	requireNoSwitchedInPlaceNotice(t)
}

func TestDeadInPlaceMoveWithoutAProfileSwitchLeavesNoNotice(t *testing.T) {
	for _, tc := range []struct {
		name, destination string
		released          bool
	}{
		{"before switch", InPlaceDestinationProfile, false},
		{"same profile", InPlaceSourceProfile, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !stagedIsolated(t) {
				return
			}
			installIsolatedWriter(t)
			fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
			defer fixture.Drop()
			operation := InPlaceOperation(&fixture.Controller, tc.destination)
			if !tc.released {
				operation.InPlaceState.FenceDispatch("relay-store")
				// Only Resume chose the destination profile.
				session := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
				session.LastProfile = InPlaceDestinationProfile
				requireNoError(t, store.SaveResumedSession(session, nil))
			} else {
				operation.InPlaceState.MarkHandoffComplete()
				core.MoveMachineStep(&operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDispatchReleaseStarted})
			}
			requireNoError(t, store.SaveMoveOperation(&operation))
			requireNoError(t, fixture.Controller.retireDeadInPlaceMove(core.LatchRelaySession, "the environment was rebuilt"))
			if !tcLoadMove(t).QueueAdmissionFinished {
				t.Fatal("Move still owns the queue")
			}
			requireNoSwitchedInPlaceNotice(t)
		})
	}
}

// An in-place Move from an earlier release can still have to admit its queue
// on the destination. It says that the session switched as any other does.
func TestAnEarlierReleasesInPlaceMoveSaysThatItSwitched(t *testing.T) {
	skipLocalBareOnWindows(t)
	for _, stored := range []string{"retained checkpoint", "before revision 148"} {
		t.Run(stored, func(t *testing.T) {
			if !stagedIsolated(t) {
				return
			}
			installIsolatedWriter(t)
			ctx := context.Background()
			fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, core.HarnessKindClaude)
			defer fixture.Drop()
			relayRoot := worker.SeedSourceRelay(fixture.WorkerRoot)
			stagedInstallLatchRelayProxy(t, fixture.WorkerRoot, relayRoot)
			operation := InPlaceOperation(&fixture.Controller, InPlaceDestinationProfile)
			record := fixture.Controller.State.Sessions.GetMut(core.LatchRelaySession)
			record.LastProfile = InPlaceDestinationProfile
			if stored == "before revision 148" {
				legacy := core.LegacyMoveOperation{
					InPlace: true, OperationID: operation.OperationID, SourceProfileID: InPlaceSourceProfile,
					SourceTargetTemplateID: record.TargetTemplateID, DestinationTarget: record.Target,
					DestinationNativeSessionID: record.NativeSessionID, Checkpoint: record.Checkpoint,
					Queue: core.ResumeQueueDispositionDiscard, Phase: core.LegacyMovePhaseStartingQueue, QueueAdmissionStarted: true,
				}
				_, err := fixture.Controller.RecoverLegacyMoveOperation(ctx, core.LatchRelaySession, &legacy, stagedMoveExecutor())
				requireNoError(t, err)
				// What the daemon does once the recovery returns.
				requireNoError(t, store.DeleteMoveOperation(core.LatchRelaySession))
			} else {
				operation.Phase = core.MovePhaseSourceRetired
				operation.QueueAdmissionStarted = true
				operation.Checkpoint = record.Checkpoint
				operation.DestinationTarget = record.Target
				operation.DestinationNativeSessionID = record.NativeSessionID
				if !operation.CheckpointRetained() {
					t.Fatal("the fixture retains no checkpoint")
				}
				requireNoError(t, store.SaveMoveOperation(&operation))
				admission := store.SessionAdmission(core.LatchRelaySession)
				channels := StartSourceRelayManager(ctx, relayRoot)
				requireNoError(t, fixture.Controller.ExecuteMove(ctx, &admission, &operation, nil, stagedMoveExecutor(), &channels.Control, MoveSourceRelay{}, LifecycleWorker{}))
				outcome, err := fixture.Controller.FinishMoveResult(&operation, async.Result[struct{}]{}, stagedMoveExecutor())
				requireNoError(t, err)
				if outcome.Outcome != "completed" {
					t.Fatalf("outcome = %s", tcMoveOutcomeText(outcome))
				}
				requireNoError(t, channels.Shutdown.Shutdown(ctx))
			}
			requireSwitchedInPlaceNotice(t, operation.OperationID, fmt.Sprintf(
				"Switched from %s / %s to %s / %s in place; the workspace and environment were kept. Queued work was discarded; ready and idle. The interrupted prompt was not replayed.",
				InPlaceSourceProfile, record.TargetTemplateID, InPlaceDestinationProfile, record.TargetTemplateID))
		})
	}
}

func requireMoveAWS(t *testing.T, c *Controller, persisted *core.SessionRecord, profile, provider string) {
	t.Helper()
	for where, row := range map[string]*core.SessionRecord{"store": persisted, "controller": c.State.Sessions.Index(core.LatchRelaySession)} {
		if stringOrEmpty(row.StagedAwsProfile) != profile || stringOrEmpty(row.LaunchedAwsProvider) != provider {
			t.Fatalf("%s AWS profile=%q provider=%q, want %q and %q", where, stringOrEmpty(row.StagedAwsProfile), stringOrEmpty(row.LaunchedAwsProvider), profile, provider)
		}
	}
}

// A dead worker's launch proves the switch. A failed Move write must also
// roll back the session that settleRepairFailure will persist.
func TestCommittedReloadRepairIsAtomic(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source core.HarnessKind
		stage  core.InPlaceMoveStateKind
		native string
	}{
		{"native", core.HarnessKindClaude, core.InPlaceMoveStateHandoffComplete, "native-session"},
		{"cross", core.HarnessKindCodex, core.InPlaceMoveStateDestinationCommitted, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !stagedIsolated(t) {
				return
			}
			installIsolatedWriter(t)
			fixture := TestFixturesInPlaceFixture(core.HarnessKindClaude, tc.source)
			defer fixture.Drop()
			c := &fixture.Controller
			const id = core.LatchRelaySession
			session := c.State.Sessions.GetMut(id)
			session.NativeSessionID = ctlStr("native-session")
			session.StagedAwsProfile = ctlStr("source")
			session.LaunchedAwsProvider = ctlStr("CLAUDE_CODE_USE_BEDROCK")
			requireNoError(t, store.SaveResumedSession(session, nil))
			op := InPlaceOperation(c, InPlaceDestinationProfile)
			op.Phase = core.MovePhaseFailed
			op.InPlaceState.FenceDispatch("relay-store")
			requireNoError(t, store.SaveMoveOperation(&op))
			stagedWriteCommittedLaunchWithEnvironment(t, fixture.WorkerRoot, op.OperationID, map[string]string{"AWS_PROFILE": "accepted", "CLAUDE_CODE_USE_MANTLE": "1"})
			requireNoError(t, os.WriteFile(filepath.Join(fixture.WorkerRoot, core.FencedWorkerSettingsFile), tbReadFile(t, filepath.Join(fixture.WorkerRoot, "launch.json")), 0600))
			db, err := sql.Open("sqlite", store.DatabasePath())
			requireNoError(t, err)
			defer db.Close()
			_, err = db.Exec(`CREATE TRIGGER reject_switch BEFORE UPDATE ON session_moves
				WHEN json_extract(NEW.operation_json,'$.in_place_destination_committed')
				  OR json_extract(NEW.operation_json,'$.in_place_harness_restarted')
				BEGIN SELECT RAISE(ABORT,'injected Move failure'); END;`)
			requireNoError(t, err)
			changed, err := c.settleCommittedInPlaceReload(id, stagedMoveExecutor())
			if changed || err == nil || !strings.Contains(err.Error(), "injected Move failure") {
				t.Fatalf("changed=%v, err=%v", changed, err)
			}
			persisted, live := tcLoadSession(t), c.State.Sessions.Index(id)
			requireMoveAWS(t, c, &persisted, "source", "CLAUDE_CODE_USE_BEDROCK")
			for _, row := range []*core.SessionRecord{&persisted, live} {
				if row.LastProfile != InPlaceSourceProfile || stringOrEmpty(row.NativeSessionID) != "native-session" {
					t.Fatalf("after %v: profile=%q native=%q, want the source", err, row.LastProfile, stringOrEmpty(row.NativeSessionID))
				}
			}
			if fence := tcLoadMove(t).InPlaceState; !reflect.DeepEqual(fence, op.InPlaceState) {
				t.Fatalf("after %v: fence=%+v, want %+v", err, fence, op.InPlaceState)
			}
			requireNoSwitchedInPlaceNotice(t)

			_, err = db.Exec("DROP TRIGGER reject_switch")
			requireNoError(t, err)
			changed, err = c.settleCommittedInPlaceReload(id, stagedMoveExecutor())
			requireNoError(t, err)
			persisted, fence := tcLoadSession(t), tcLoadMove(t).InPlaceState
			requireMoveAWS(t, c, &persisted, "accepted", "managed:CLAUDE_CODE_USE_MANTLE")
			if !changed || persisted.LastProfile != InPlaceDestinationProfile || fence.Kind != tc.stage ||
				stringOrEmpty(persisted.NativeSessionID) != tc.native || (tc.native == "" && persisted.NativeSessionID != nil) {
				t.Fatalf("retry changed=%v profile=%q native=%q fence=%+v", changed, persisted.LastProfile, stringOrEmpty(persisted.NativeSessionID), fence)
			}
			requireNoSwitchedInPlaceNotice(t)
			// Resume restores onto a third profile before dispatch release.
			session = c.State.Sessions.GetMut(id)
			session.LastProfile = "claude-third"
			requireNoError(t, store.SaveResumedSession(session, nil))
			requireNoError(t, c.retireDeadInPlaceMove(id, "the environment was rebuilt"))
			requireInterruptedSwitchNotice(t, op, "The environment was lost before the Move finished.")
		})
	}
}
