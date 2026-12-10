// Port of the park-side tests of mj-controller/src/controller/subagent_park.rs.

package controller

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/sessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Stands in for the target: every command succeeds, and the first one,
// which is the park's stop, also sends the child a prompt through its
// actor, the way a parent's `send_message` can race a park.
type racingStop struct {
	core.CommandExecutorDefaults
	// container carries out the commands of the parkInContainer placement.
	container *parkContainer
	purposes  async.Mutex[[]string]
	racer     async.Mutex[*sessionruntime.ManagedSessionHandle]
	// The outcome of the racing prompt, delivered once.
	raced chan error
}

func newRacingStop(t *testing.T) *racingStop {
	return &racingStop{container: newParkContainer(t), raced: make(chan error, 1)}
}

// Rust: `CommandExecutor::pause_deadline`.
func (r *racingStop) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (r *racingStop) CancellationRequestedWithoutDeadline() bool {
	return r.CancellationRequested()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (r *racingStop) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (r *racingStop) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return r.ExecuteWithStdin(command, input)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup`.
func (r *racingStop) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return r.Execute(command)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup_with_timeout`.
func (r *racingStop) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return r.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::execute`.
func (r *racingStop) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	r.purposes.With(func(purposes *[]string) { *purposes = append(*purposes, command.Purpose) })
	var handle *sessionruntime.ManagedSessionHandle
	r.racer.With(func(racer **sessionruntime.ManagedSessionHandle) {
		handle = *racer
		*racer = nil
	})
	if handle != nil {
		go func() {
			_, err := handle.Submit(context.Background(), "raced-prompt", core.RelayCommandPrompt{Prompt: textPrompt("one more thing")})
			r.raced <- err
		}()
	}
	if r.container != nil {
		if output, answered := r.container.answer(command); answered {
			return output, nil
		}
	}
	return core.CommandOutput{Status: 0, Stdout: []byte{}, Stderr: []byte{}}, nil
}

func (r *racingStop) recordedPurposes() []string {
	var purposes []string
	r.purposes.With(func(recorded *[]string) { purposes = slices.Clone(*recorded) })
	return purposes
}

// What the daemon's target refresher does: once the store says the child
// is in `state`, the session manager no longer holds it. The returned
// function stops and joins it.
func startTargetRefresher(t *testing.T, channels *sessionruntime.SessionManagerChannels, state core.SessionState) func() {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			current, ok, err := store.LoadSessionState(core.LatchRelaySession)
			if err == nil && ok && current == state {
				channels.Targets.SendReplace([]sessiontypes.RelaySessionTarget{})
				return
			}
			select {
			case <-time.After(25 * time.Millisecond):
			case <-stop:
				return
			}
		}
	}()
	// The tests stop it where the park is over and defer it for the paths that
	// fail first, so stopping twice must do nothing the second time.
	var once sync.Once
	return func() {
		once.Do(func() { close(stop) })
		<-done
	}
}

func TestParkingStopsAnIdleChildKeepsItsRecordAndTurnsAwayARacingPrompt(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		registerParkChild(t, root)
		// The child ran `/clear`: its row still names the conversation from
		// before, while its worker's journal owns the one it is in now.
		child, err := store.LoadSessionRecord(core.LatchRelaySession)
		requireNoError(t, err)
		before := "pre-clear-thread"
		child.NativeSessionID = &before
		requireNoError(t, store.SaveSession(child))
		seed, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
		requireNoError(t, err)
		_, err = seed.RecordObservation(core.RelayObservationSessionOpened{
			NativeSessionID:               "post-clear-thread",
			Resumed:                       false,
			NativeContinuityLost:          false,
			ReplacedUnusedNativeSessionID: nil,
		})
		requireNoError(t, err)
		start, err := seed.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1})
		requireNoError(t, err)
		ordinal, err := seed.RecordObservation(core.RelayObservationHarnessTurnSettled{Autonomous: &core.SettledHarnessTurn{StartOrdinal: start, StopReason: "end_turn"}})
		requireNoError(t, err)
		seed.Shutdown()
		channels := spawnLatchSessionManager(ctx, t)
		sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
		handle := waitForLatchSession(ctx, t, channels)
		executor := newRacingStop(t)
		executor.racer.With(func(racer **sessionruntime.ManagedSessionHandle) { *racer = handle })
		stopRefresher := startTargetRefresher(t, channels, core.SessionStateParked)
		defer stopRefresher()

		controller := loadedParkController(t)
		admission := store.SessionAdmission(core.LatchRelaySession)
		outcome, err := controller.ParkSubagentWorker(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, nil, &ordinal)
		requireNoError(t, err)

		if outcome != ParkOutcomeParked {
			t.Fatalf("outcome = %v", outcome)
		}
		if !slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
			t.Fatalf("the child's worker was stopped: %v", executor.recordedPurposes())
		}
		// The prompt that arrived during the park never reached the stopped
		// worker, and its sender is told so for certain, so it can start the
		// child again and send it once more.
		var raced error
		select {
		case raced = <-executor.raced:
		case <-time.After(10 * time.Second):
			t.Fatal("the stop raced a prompt")
		}
		if raced == nil {
			t.Fatal("a prompt that arrived during the park is turned away")
		}
		var unconfirmed client.DeliveryUnconfirmed
		if errors.As(raced, &unconfirmed) {
			t.Fatalf("a turned-away prompt is known not to be delivered: %v", raced)
		}
		// Everything but the worker stays.
		stored, err := store.LoadState()
		requireNoError(t, err)
		parked := stored.Sessions.Index(core.LatchRelaySession)
		if parked.State != core.SessionStateParked {
			t.Fatalf("state = %v", parked.State)
		}
		if parked.Target == nil {
			t.Fatal("a parked child keeps its target")
		}
		if !stored.Subagents.ContainsKey(core.LatchRelaySession) {
			t.Fatal("the relation is gone")
		}
		// Park is a lifecycle handoff, so the row now names the conversation
		// the worker's journal owned at it, which the parked Move reads.
		if parked.NativeSessionID == nil || *parked.NativeSessionID != "post-clear-thread" {
			t.Fatalf("native session = %v", parked.NativeSessionID)
		}
		// Nothing logged the conversation from before the clear: the row
		// alone would leave it with no owner, and its transcript would
		// resurface as a top-level wiki and import row. Park's overwrite is
		// what logs it, so the ownership view the wiki builds from the store
		// still owns both.
		for _, nativeSessionID := range []string{"pre-clear-thread", "post-clear-thread"} {
			owner, ok, err := sessionwiki.ChildSessionOwningNativeConversation(nativeSessionID)
			requireNoError(t, err)
			if !ok || owner != core.LatchRelaySession {
				t.Fatalf("the parked child still owns %s: %q, %v", nativeSessionID, owner, ok)
			}
		}
		report, err := store.LoadSubagentReport(core.LatchRelaySession)
		requireNoError(t, err)
		if report.Handback == nil || report.Handback.Message != "The parser has three entry points." {
			t.Fatalf("handback = %+v", report.Handback)
		}
		if _, err := channels.Control.Session(ctx, core.LatchRelaySession); err == nil {
			t.Fatal("the session manager still holds the parked child")
		}
		stopRefresher()
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// I1-2: a child whose first prompt is refused for good has its worker
// stopped and is recorded as failed with the cause, keeping its record,
// relation and target, instead of staying a live idle session.
// Hard-won: ba6c34276ced: a refused first prompt left a live idle child whose parent had already seen the error.
func TestAChildWhoseStartFailedIsStoppedAndRecordedAsFailed(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		registerParkChild(t, root)
		channels := spawnLatchSessionManager(ctx, t)
		sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
		waitForLatchSession(ctx, t, channels)
		stopRefresher := startTargetRefresher(t, channels, core.SessionStateError)
		defer stopRefresher()
		executor := newRacingStop(t)
		cause := "this agent does not offer high as a effort"

		controller := loadedParkController(t)
		admission := store.SessionAdmission(core.LatchRelaySession)
		outcome, err := controller.FailSubagentStartWorker(ctx, &admission, core.LatchRelaySession, cause, nil, executor, &channels.Control)
		requireNoError(t, err)

		if outcome != ParkOutcomeParked {
			t.Fatalf("outcome = %v", outcome)
		}
		if !slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon") {
			t.Fatalf("the child's worker was stopped: %v", executor.recordedPurposes())
		}
		stored, err := store.LoadState()
		requireNoError(t, err)
		child := stored.Sessions.Index(core.LatchRelaySession)
		if child.State != core.SessionStateError {
			t.Fatalf("state = %v", child.State)
		}
		if child.LastError == nil || *child.LastError != cause {
			t.Fatalf("last error = %v", child.LastError)
		}
		if child.Target == nil {
			t.Fatal("the failed child keeps its target")
		}
		if !stored.Subagents.ContainsKey(core.LatchRelaySession) {
			t.Fatal("the relation is gone")
		}
		if _, err := channels.Control.Session(ctx, core.LatchRelaySession); err == nil {
			t.Fatal("the session manager still holds the failed child")
		}
		stopRefresher()
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// #1816: a seeded start's failed-start stop decides on the worker it
// reserved. The protocol that chose the stop may name a worker since
// replaced, and the brief may have been accepted after the daemon looked.
// A current worker or one holding its brief's receipt keeps running; only an
// undecided legacy worker is stopped; unknown protocol does not authorize a stop.
type seededStopCase struct {
	protocol      uint32
	briefAccepted bool
	recordError   bool
	want          ParkOutcome
	stops         bool
}

func runSeededStartStop(t *testing.T, tc seededStopCase) {
	t.Helper()
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	if tc.protocol != 0 {
		// The stand-in relay negotiates protocol 58 unless told otherwise.
		t.Setenv(core.LatchRelayMaxProtocol, strconv.Itoa(int(tc.protocol)))
	}
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		registerParkChild(t, root)
		brief := "seeded-brief"
		if tc.briefAccepted {
			body := `{"command_id":"seeded-brief","accepted_ordinal":1,"completed_ordinal":2}`
			connection, err := sql.Open("sqlite", store.DatabasePath())
			requireNoError(t, err)
			_, err = connection.Exec(`INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)`, core.LatchRelaySession, brief, 2, nil, body)
			requireNoError(t, err)
			requireNoError(t, connection.Close())
		}
		if tc.recordError {
			child, err := store.LoadSessionRecord(core.LatchRelaySession)
			requireNoError(t, err)
			child.State = core.SessionStateError
			cause := "the worker recorded its startup failure"
			child.LastError = &cause
			requireNoError(t, store.SaveLifecycleSession(child))
		}
		channels := spawnLatchSessionManager(ctx, t)
		defer shutdownLatchSessionManager(ctx, t, channels)
		sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
		if !tc.recordError {
			waitForLatchSession(ctx, t, channels)
		}
		if tc.stops {
			stopRefresher := startTargetRefresher(t, channels, core.SessionStateError)
			defer stopRefresher()
		}
		executor := newRacingStop(t)

		controller := loadedParkController(t)
		admission := store.SessionAdmission(core.LatchRelaySession)
		outcome, err := controller.FailSubagentStartWorker(ctx, &admission, core.LatchRelaySession, "refused", &brief, executor, &channels.Control)
		requireNoError(t, err)

		if outcome != tc.want {
			t.Fatalf("outcome = %v, want %v", outcome, tc.want)
		}
		if stopped := slices.Contains(executor.recordedPurposes(), "stop Mjolnir worker daemon"); stopped != tc.stops {
			t.Fatalf("worker stopped = %v, want %v: %v", stopped, tc.stops, executor.recordedPurposes())
		}
		stored, err := store.LoadState()
		requireNoError(t, err)
		child := stored.Sessions.Index(core.LatchRelaySession)
		switch {
		case tc.stops:
			if child.State != core.SessionStateError || child.LastError == nil || *child.LastError != "refused" {
				t.Fatalf("record = %v, %v", child.State, child.LastError)
			}
		case tc.recordError:
			if child.State != core.SessionStateError || child.LastError == nil || *child.LastError == "refused" {
				t.Fatalf("record = %v, %v", child.State, child.LastError)
			}
		default:
			if child.State != core.SessionStateRunning || child.LastError != nil {
				t.Fatalf("record = %v, %v", child.State, child.LastError)
			}
		}
	})
}

func TestASeededStartFailureLeavesACurrentWorkerRunning(t *testing.T) {
	runSeededStartStop(t, seededStopCase{protocol: core.RelayStartupFailureExitProtocol, want: ParkOutcomeBusy})
}

func TestASeededStartFailureLeavesAWorkerThatTookItsBriefRunning(t *testing.T) {
	runSeededStartStop(t, seededStopCase{briefAccepted: true, want: ParkOutcomeBusy})
}

func TestASeededStartFailureStopsAnUndecidedLegacyWorker(t *testing.T) {
	runSeededStartStop(t, seededStopCase{want: ParkOutcomeParked, stops: true})
}

func TestASeededStartFailureDoesNotStopAnUnknownWorker(t *testing.T) {
	runSeededStartStop(t, seededStopCase{recordError: true, want: ParkOutcomeBusy})
}

// A judgment of an earlier turn must not stop a worker that completed a newer turn.
func TestStaleJudgmentDoesNotParkIdleChild(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		registerParkChild(t, root)
		seed, err := worker.DurableRelayOpen(root, core.LatchRelaySession, "1.0.0")
		requireNoError(t, err)
		start, err := seed.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 1})
		requireNoError(t, err)
		old, err := seed.RecordObservation(core.RelayObservationHarnessTurnSettled{Autonomous: &core.SettledHarnessTurn{StartOrdinal: start, StopReason: "end_turn"}})
		requireNoError(t, err)
		start, err = seed.RecordObservation(core.RelayObservationHarnessTurnStarted{StartedAtMs: 2})
		requireNoError(t, err)
		_, err = seed.RecordObservation(core.RelayObservationHarnessTurnSettled{Autonomous: &core.SettledHarnessTurn{StartOrdinal: start, StopReason: "end_turn"}})
		requireNoError(t, err)
		seed.Shutdown()
		channels := spawnLatchSessionManager(ctx, t)
		sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
		waitForLatchSession(ctx, t, channels)
		executor := newRacingStop(t)
		controller := loadedParkController(t)
		admission := store.SessionAdmission(core.LatchRelaySession)
		outcome, err := controller.ParkSubagentWorker(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, nil, &old)
		requireNoError(t, err)
		if outcome != ParkOutcomeBusy {
			t.Fatalf("outcome = %v, want busy", outcome)
		}
		if purposes := executor.recordedPurposes(); len(purposes) != 0 {
			t.Fatalf("worker commands = %v, want none", purposes)
		}
		state, ok, err := store.LoadSessionState(core.LatchRelaySession)
		requireNoError(t, err)
		if !ok || state != core.SessionStateRunning {
			t.Fatalf("state = %v, %v, want running", state, ok)
		}
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

func TestAChildWithWorkInFlightIsNotParked(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		registerParkChild(t, root)
		channels := spawnLatchSessionManager(ctx, t)
		sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, true))
		waitForLatchSession(ctx, t, channels)
		executor := newRacingStop(t)

		controller := loadedParkController(t)
		admission := store.SessionAdmission(core.LatchRelaySession)
		outcome, err := controller.ParkSubagentWorker(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, nil, nil)
		requireNoError(t, err)

		if outcome != ParkOutcomeBusy {
			t.Fatalf("outcome = %v", outcome)
		}
		if purposes := executor.recordedPurposes(); len(purposes) != 0 {
			t.Fatalf("nothing stopped: %v", purposes)
		}
		state, ok, err := store.LoadSessionState(core.LatchRelaySession)
		requireNoError(t, err)
		if !ok || state != core.SessionStateRunning {
			t.Fatalf("state = %v, %v", state, ok)
		}
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

func TestStartupFailureStopsTheLiveWorkerOfAnErrorChild(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		registerParkChild(t, root)
		id := core.LatchRelaySession
		child, err := store.ReadDurableSessionRecord(id)
		requireNoError(t, err)
		failed, err := store.FailUnreadySession(id, "original readiness error", child.State, child.UpdatedAt)
		requireNoError(t, err)
		if failed == nil {
			t.Fatal("the child was not failed")
		}
		channels := spawnLatchSessionManager(ctx, t)
		target := newWakeTarget(t)

		controller := loadedParkController(t)
		admission := store.SessionAdmission(id)
		outcome, err := controller.FailSubagentStartWorker(ctx, &admission, id, "later startup rejection", nil, target, &channels.Control)
		requireNoError(t, err)
		if outcome != ParkOutcomeParked {
			t.Fatalf("outcome = %v", outcome)
		}
		want := []string{
			"probe Mjolnir worker daemon liveness",
			"stop Mjolnir worker daemon",
			"remove a parked sub-agent's daemon-return notice",
		}
		if purposes := target.recordedPurposes(); !slices.Equal(purposes, want) {
			t.Fatalf("%v != %v", purposes, want)
		}
		persisted, err := store.ReadDurableSessionRecord(id)
		requireNoError(t, err)
		if persisted.State != core.SessionStateError {
			t.Fatalf("state = %v", persisted.State)
		}
		if !reflect.DeepEqual(persisted.LastError, failed.LastError) {
			t.Fatalf("last error = %v, want %v", persisted.LastError, failed.LastError)
		}
		shutdownLatchSessionManager(ctx, t, channels)
	})
}

// Hard-won: 6927da2ba976: Issue #1161 exhausted a shipped container's process slots and left users with a Cannot fork failure.
func TestOnlyAFullTargetIsRewrittenAndABareOneReadsNoContainerCounts(t *testing.T) {
	backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: "/tmp/workers/child"}
	unrelated := explainProcessExhaustion(errors.New("the harness exited"), &backend, "child")
	if unrelated.Error() != "the harness exited" {
		t.Fatalf("%v", unrelated)
	}

	full := explainProcessExhaustion(
		errors.New("start the parked sub-agent's worker: sh: 1: Cannot fork"),
		&backend,
		"child",
	)
	message := full.Error()
	const prefix = "the target machine ran out of process slots"
	if !strings.HasPrefix(message, prefix) {
		t.Fatalf("%s", message)
	}
	if !strings.Contains(message, "Close sub-agents you no longer need") {
		t.Fatalf("%s", message)
	}
	if !strings.Contains(message, "Cannot fork") {
		t.Fatalf("the original error stays: %s", message)
	}
}

// Hard-won: #1633: parking a Codex sub-agent discarded a refreshed login in its staged home before the next unpark overwrote it.
func TestParkingCodexSubagentPullsRefreshedLoginKeyedByStagedProfile(t *testing.T) {
	if !subagentParkInChild(t) {
		return
	}
	installIsolatedWriter(t)
	skipWhenUnported(t, func() {
		ctx := context.Background()
		root := t.TempDir()
		canonicalA := filepath.Join(root, "canonical-a")
		canonicalB := filepath.Join(root, "canonical-b")
		requireNoError(t, os.MkdirAll(canonicalA, 0o755))
		requireNoError(t, os.MkdirAll(canonicalB, 0o755))

		login := func(suffix string, lastRefresh string, access string, refresh string) []byte {
			encoded, err := json.Marshal(map[string]any{
				"auth_mode": "chatgpt",
				"tokens": map[string]any{
					"access_token":  access,
					"refresh_token": refresh,
					"id_token":      "id-" + suffix,
					"account_id":    "acct-" + suffix,
				},
				"last_refresh": lastRefresh,
			})
			requireNoError(t, err)
			return encoded
		}
		staleA := login("a", "2026-01-01T00:00:00Z", "stale-access-a", "stale-refresh-a")
		refreshedA := login("a", "2026-02-01T00:00:00Z", "fresh-access-a", "fresh-refresh-a")
		staleB := login("b", "2026-01-01T00:00:00Z", "stale-access-b", "stale-refresh-b")
		requireNoError(t, os.WriteFile(filepath.Join(canonicalA, "auth.json"), staleA, 0o644))
		requireNoError(t, os.WriteFile(filepath.Join(canonicalB, "auth.json"), staleB, 0o644))

		config := ResumeCompatibilityConfig()
		config.Profiles["codex-a"] = core.NewHarnessProfile(core.HarnessKindCodex, canonicalA)
		config.Profiles["codex-b"] = core.NewHarnessProfile(core.HarnessKindCodex, canonicalB)
		if currentParkPlacement(t) == parkInContainer {
			config.Targets[parkContainerTemplateID] = parkContainerTemplate()
		}

		parent := store.CheckpointTestSession(parkParentID)
		parent.LastProfile = "codex-a"
		parent.ProjectDirectory = &root
		parent.TargetTemplateID = "local-bare"
		placeParkSession(t, &parent, root)
		requireNoError(t, store.SaveSession(&parent))
		child := store.CheckpointTestSession(core.LatchRelaySession)
		child.HarnessKind = core.HarnessKindCodex
		child.LastProfile = "codex-a"
		child.ProjectDirectory = &root
		child.TargetTemplateID = "local-bare"
		placeParkSession(t, &child, root)
		relation := core.SubagentRecord{
			TaskType:         nil,
			SpawnWorktree:    nil,
			ResumeWithParent: false,
			Kind:             core.SubagentKindWorker,
			ReviewerLaunch:   nil,
			ChildSessionID:   core.LatchRelaySession,
			ParentSessionID:  parkParentID,
			TaskName:         "refresh test",
			ProfileID:        "codex-b",
			Model:            nil,
			Effort:           nil,
			WorkingDirectory: "",
			InitialPrompt:    "refresh test",
			RequestKey:       "request-refresh",
			CreatedAt:        "2026-09-25T00:00:00Z",
			NoticedTurn:      nil,
			ReportedFinish:   nil,
			HandbackTool:     true,
			Orchestrator:     false,
		}
		requireNoError(t, store.SaveSubagentSession(&child, &relation))

		state, err := store.LoadState()
		requireNoError(t, err)
		controller := Controller{Config: config, State: state}
		backend, _, err := controller.workerPlacement(ctx, core.LatchRelaySession)
		requireNoError(t, err)
		launch, err := controller.currentWorkerLaunchConfig(core.LatchRelaySession, &backend)
		requireNoError(t, err)
		// The staged home on this machine: itself on the local bare
		// placement, the container's copy of it in the other.
		stagedHome := parkHostPath(t, launch.HarnessHome)
		requireNoError(t, os.MkdirAll(stagedHome, 0o755))
		requireNoError(t, os.WriteFile(filepath.Join(stagedHome, "auth.json"), refreshedA, 0o644))

		channels := spawnLatchSessionManager(ctx, t)
		sendLatchTargets(t, channels, LatchRelayTarget(root, nil, ReleaseSupportSupported, false))
		waitForLatchSession(ctx, t, channels)
		stopRefresher := startTargetRefresher(t, channels, core.SessionStateParked)
		defer stopRefresher()

		executor := newRacingStop(t)
		admission := store.SessionAdmission(core.LatchRelaySession)
		outcome, err := controller.ParkSubagentWorker(ctx, &admission, core.LatchRelaySession, executor, &channels.Control, nil, nil)
		requireNoError(t, err)
		if outcome != ParkOutcomeParked {
			t.Fatalf("outcome = %v", outcome)
		}
		canonical, err := os.ReadFile(filepath.Join(canonicalA, "auth.json"))
		requireNoError(t, err)
		if string(canonical) != string(refreshedA) {
			t.Fatalf("refreshed login must be pulled into the staged profile's canonical store: %s", canonical)
		}
		unrelated, err := os.ReadFile(filepath.Join(canonicalB, "auth.json"))
		requireNoError(t, err)
		if string(unrelated) != string(staleB) {
			t.Fatalf("unrelated profile's canonical store must not be touched: %s", unrelated)
		}
		// The same stopped-home ownership path also harvests nested non-Codex grants.
		profile := controller.Config.Profiles["codex-a"]
		profile.Kind = core.HarnessKindKimi
		controller.Config.Profiles["codex-a"] = profile
		stopped := child
		stopped.HarnessKind = core.HarnessKindKimi
		controller.State.Sessions.GetMut(core.LatchRelaySession).HarnessKind = core.HarnessKindKimi
		canonicalKimi := filepath.Join(canonicalA, "credentials/kimi-code.json")
		stagedKimi := filepath.Join(stagedHome, "credentials/kimi-code.json")
		requireNoError(t, os.MkdirAll(filepath.Dir(canonicalKimi), 0o755))
		requireNoError(t, os.MkdirAll(filepath.Dir(stagedKimi), 0o755))
		requireNoError(t, os.WriteFile(canonicalKimi, []byte(`{"expires_at":100,"refresh_token":"old"}`), 0o644))
		refreshed := []byte(`{"expires_at":200,"refresh_token":"new"}`)
		requireNoError(t, os.WriteFile(stagedKimi, refreshed, 0o644))
		harvested, err := controller.harvestStoppedLogin(ctx, core.LatchRelaySession, &stopped, &backend, executor)
		requireNoError(t, err)
		if !harvested {
			t.Fatal("the stopped Kimi login was not harvested")
		}
		adopted, err := os.ReadFile(canonicalKimi)
		requireNoError(t, err)
		if string(adopted) != string(refreshed) {
			t.Fatalf("adopted = %s", adopted)
		}
		// A home staged for another profile (a Move half way through) is
		// skipped before its login is read or validated, even when that login
		// is not one this profile's harness could parse.
		workerRoot, err := core.WorkerRoot(&backend, core.LatchRelaySession)
		requireNoError(t, err)
		workerRoot = parkHostPath(t, workerRoot)
		requireNoError(t, os.MkdirAll(workerRoot, 0o755))
		requireNoError(t, os.WriteFile(filepath.Join(workerRoot, "ownership.json"), []byte(`{"profile_id":"codex-b"}`), 0o644))
		requireNoError(t, os.WriteFile(stagedKimi, []byte("not a login"), 0o644))
		log := core.NewCapturedLog()
		previousLogger := slog.Default()
		slog.SetDefault(slog.New(log))
		harvested, err = controller.harvestStoppedLogin(ctx, core.LatchRelaySession, &stopped, &backend, executor)
		slog.SetDefault(previousLogger)
		requireNoError(t, err)
		if harvested {
			t.Fatal("a home staged for another profile was harvested")
		}
		warnings := strings.Join(log.At(slog.LevelWarn), "\n")
		if !strings.Contains(warnings, "ownership.json names another profile") ||
			!strings.Contains(warnings, "codex-a") || !strings.Contains(warnings, "codex-b") {
			t.Fatalf("the skip names both profiles: %s", warnings)
		}
		adopted, err = os.ReadFile(canonicalKimi)
		requireNoError(t, err)
		if string(adopted) != string(refreshed) {
			t.Fatalf("adopted = %s", adopted)
		}
		stopRefresher()
		shutdownLatchSessionManager(ctx, t, channels)
	})
}
