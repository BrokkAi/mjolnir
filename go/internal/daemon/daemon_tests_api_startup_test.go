// Port of the API-startup follow-up tests of mj-daemon/src/daemon/tests.rs
// (tests.rs 14661-15456): the retained move destination a retry reserves, the
// durable follow-up an API startup saves before it acknowledges, the worker
// receipts a child's startup settles from, a child's startup failure, the
// cancelled API startups, and an uncertain startup input a retry keeps ahead
// of new input. The startup-prompt helpers they share are in
// daemon_tests_startup_prompts_test.go.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func TestRetryAdmissionReservesOnlyTheMatchingMoveDestination(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	operation := retainedStartupTestMove(&session)
	operation.OperationID = "retained-move"
	if err := store.SaveMoveOperation(&operation); err != nil {
		t.Fatal(err)
	}
	controller.RestoreMoveQueueHold(&operation)
	if _, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindResume,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			return daemonLifecycleResultDone{}, nil
		}); err == nil {
		t.Fatal("a Resume was admitted beside an unfinished Move queue")
	}
	for _, attempt := range []struct {
		id    string
		owned bool
	}{{"retained-move", true}, {"different-move", false}} {
		release := make(chan struct{})
		id := attempt.id
		watch, err := state.admitLifecycle(t.Context(), session.ID, lifecycleKindMove, lifecycleStart{
			origin:              core.LifecycleOriginAutomatic,
			resumeWorkspaceID:   nil,
			requestKey:          &id,
			control:             nil,
			phase:               lifecyclePhaseExecuting{},
			moveOperationID:     &id,
			deferrableAdmission: nil,
			holdsThroughDrain:   false,
		}, closeTestWaiter(release))
		if err != nil {
			t.Fatalf("admit the %s Move: %v", id, err)
		}
		owned := withOwner(state, func(owner *runtimeStateOwner) bool { return owner.workerIsOwned(session.ID) })
		if owned != attempt.owned {
			t.Fatalf("worker owned during the %s Move = %v, want %v", id, owned, attempt.owned)
		}
		close(release)
		if _, err := runtimeStateWaitLifecycleResult(t.Context(), watch); err != nil {
			t.Fatalf("the %s Move: %v", id, err)
		}
		state.removeCompletedLifecycle(watch)
	}
}

// Hard-won: 05d2c739: a wrong SQL column made vanished-session startup cleanup fail on every retry.
func TestAPIStartupOfAVanishedSessionIsMarkedFailed(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	model := "model-a"
	if err := state.queueAPIFollowup(t.Context(), "session-1", "api-test", store.StartFollowup{
		Model:    &model,
		Effort:   nil,
		FastMode: false,
		Prompt:   nil,
	}); err != nil {
		t.Fatal(err)
	}
	// While the session is still starting, its pending input is kept.
	if err := store.FailUnavailableStartupGroups("session-1", "gone"); err != nil {
		t.Fatal(err)
	}
	rows, err := store.LoadLatestStartupGroup("session-1")
	if err != nil {
		t.Fatal(err)
	}
	var phases []string
	for _, row := range rows {
		phases = append(phases, row.Phase)
	}
	if want := []string{"pending"}; !reflect.DeepEqual(phases, want) {
		t.Fatalf("phases = %q, want %q", phases, want)
	}
	// Once the session row is gone, the pending input fails with the reason.
	// DeleteSession now removes a session's startup rows with it (6ed81667a),
	// but a database written before that holds them for sessions that are
	// gone, so the row is deleted here the way that database got there.
	connection, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.Exec("DELETE FROM sessions WHERE session_id='session-1'"); err != nil {
		t.Fatal(err)
	}
	if err := store.FailUnavailableStartupGroups("session-1", "gone"); err != nil {
		t.Fatal(err)
	}
	rows, err = store.LoadLatestStartupGroup("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("the latest group has %d rows, want 1: %+v", len(rows), rows)
	}
	if rows[0].Phase != "failed" {
		t.Fatalf("phase = %q, want failed", rows[0].Phase)
	}
	if rows[0].Error == nil || *rows[0].Error != "gone" {
		t.Fatalf("error = %v, want gone", rows[0].Error)
	}
}

func TestAPIStartupPersistsTheEntireOrderedFollowupBeforeAcknowledging(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	model, effort, prompt := "model-a", "high", "accepted before readiness"
	followup := store.StartFollowup{
		Model:    &model,
		Effort:   &effort,
		FastMode: true,
		Prompt:   &prompt,
	}
	if err := state.queueAPIFollowup(t.Context(), "session-1", "api-test", followup); err != nil {
		t.Fatal(err)
	}
	if err := state.queueAPIFollowup(t.Context(), "session-1", "api-test", followup); err != nil {
		t.Fatal(err)
	}
	rows, err := store.LoadLatestStartupGroup("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("retry must reuse the entire existing request: %d rows: %+v", len(rows), rows)
	}
	var commands []string
	for _, row := range rows {
		commands = append(commands, row.CommandID)
	}
	if want := []string{"api-test-model", "api-test-effort", "api-test-fast-mode", "api-test-prompt"}; !reflect.DeepEqual(commands, want) {
		t.Fatalf("commands = %q, want %q", commands, want)
	}
	last, err := store.UnmarshalStartupStep([]byte(rows[len(rows)-1].StepJSON))
	if err != nil {
		t.Fatal(err)
	}
	if want := (store.StartupStepApiPrompt{Text: "accepted before readiness"}); !reflect.DeepEqual(last, store.StartupStep(want)) {
		t.Fatalf("the last step = %+v, want %+v", last, want)
	}
	changed := followup
	changed.Prompt = nil
	if err := state.queueAPIFollowup(t.Context(), "session-1", "api-test", changed); err == nil {
		t.Fatal("a request ID cannot change the saved workflow")
	}
	if !manager.noRequestWithin(10 * time.Millisecond) {
		t.Fatal("nothing is submitted before readiness")
	}
	for _, label := range core.UpgradeActiveLabels() {
		if strings.Contains(label, "API startup followup") {
			t.Fatalf("an API startup followup holds the upgrade admission: %q", label)
		}
	}
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err = store.LoadLatestStartupGroup("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("the saved group has %d rows after the drain stopped, want 4: %+v", len(rows), rows)
	}
}

// The Rust test pauses tokio's clock after the drain has started and advances
// it past the old receipt deadline. Here the part that waits runs in a
// synctest bubble: the store's writer and the startup drain are created
// inside it, so the drain's backoff timers run on the bubble's clock, which
// advances while the drain waits. The runtime state, the remote manager and
// the worker relay are created outside it and keep their own goroutines: the
// runtime state starts goroutines that only the process ending stops (the
// wiki indexer), and a bubble does not return while one is left. The writer
// that seeds the store is therefore replaced by one inside the bubble, over
// the same database, because a bubbled goroutine cannot receive a reply from
// a writer outside it.
func TestInitialWorkerReceiptsSettleAfterTheFirstTurnHasAlreadyParked(t *testing.T) {
	const childID = "child-initial"
	if os.Getenv("MJ_TEST_DURABLE_STARTUP") == "" {
		// The parent re-runs this test alone in an isolated child.
		startupPromptTestStore(t)
		return
	}
	seeding := store.InstallIsolatedTestWriter()
	seeded := false
	t.Cleanup(func() {
		if !seeded {
			if err := seeding.Shutdown(); err != nil {
				t.Errorf("shut the seeding writer down: %v", err)
			}
		}
	})
	parent := runtimeTestSession("parent-initial", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession(childID, core.DefaultWorkspaceID, core.SessionStateRunning)
	relation := runtimeTestSubagent(childID, parent.ID)
	chosenModel := "chosen-model"
	relation.Model = &chosenModel
	group := relation.StartupGroupID()
	prompt := relation.InitialPrompt
	var rows []store.StartupDelivery
	for _, entry := range store.APIFollowupSteps(group, store.StartFollowup{Model: relation.Model, Prompt: &prompt}) {
		stepJSON, err := core.SerdeJSON(entry.Step)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, store.StartupDelivery{
			SessionID:       childID,
			CommandID:       entry.CommandID,
			StepJSON:        string(stepJSON),
			Phase:           "pending",
			GroupID:         &group,
			AcceptedOrdinal: nil,
			Error:           nil,
		})
	}
	if err := store.RegisterSubagentWithStartup(&child, &relation, rows, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	modelID := group + "-model"
	promptID := group + "-prompt"
	input := []core.InitialWorkerCommand{
		{
			CommandID: modelID,
			Command:   core.RelayCommandSetConfig{Key: "model", Value: "chosen-model"},
			Optional:  false,
		},
		{
			CommandID: promptID,
			Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{
				Kind: acpschema.ContentBlockKindText,
				Text: &acpschema.TextContent{Text: relation.InitialPrompt},
			}}},
			Optional: false,
		},
	}
	relay, err := worker.DurableRelayOpenForHarness(t.TempDir(), childID, "test", core.HarnessKindCodex, input)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(relay.Shutdown)
	if _, err := relay.ClaimPendingCommands(true); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordCommandCompleted(modelID, core.RelayCommandOutcomeConfigured{}); err != nil {
		t.Fatal(err)
	}
	claimed, err := relay.ClaimPendingCommands(true)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) == 0 {
		t.Fatal("the worker claimed no prompt")
	}
	accepted := claimed[0]
	if _, err := relay.RecordCommandCompleted(promptID, core.RelayCommandOutcomePrompt{
		WorkFacts:  nil,
		StopReason: "end_turn",
		Usage:      nil,
		Diagnostic: nil,
	}); err != nil {
		t.Fatal(err)
	}
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	// The runtime state was created before the bubble, so it started the
	// review host's persistence lane here. That lane finishes its restart
	// sweep through the process-wide writer; the bubble replaces the writer
	// with one whose channels belong to the bubble, which a goroutine
	// outside it must not send on. Stop the lane while the seeding writer is
	// still installed. This test does not review anything.
	if err := state.ReviewHost().Shutdown(t.Context()); err != nil {
		t.Fatalf("shut the review host down before the bubble's writer: %v", err)
	}
	first, err := store.NextStartupDelivery(childID)
	if err != nil {
		t.Fatal(err)
	}
	if first == nil {
		t.Fatal("the child has no startup step")
	}
	// The seeded store stays on disk for the writer the bubble starts.
	seeded = true
	if err := seeding.Shutdown(); err != nil {
		t.Fatalf("shut the seeding writer down: %v", err)
	}

	synctest.Test(t, func(t *testing.T) {
		writer := store.InstallIsolatedTestWriter()
		t.Cleanup(func() {
			if err := writer.Shutdown(); err != nil {
				t.Errorf("shut the writer down: %v", err)
			}
		})
		committed, err := store.SubscribeCommittedState()
		if err != nil {
			t.Fatalf("subscribe to the committed state: %v", err)
		}
		withOwner(state, func(*runtimeStateOwner) struct{} {
			state.committed = committed
			return struct{}{}
		})
		phase := func() string {
			t.Helper()
			row, err := store.LoadStartupDelivery(modelID)
			if err != nil {
				t.Fatal(err)
			}
			if row == nil {
				t.Fatalf("the startup step %s is gone", modelID)
			}
			return row.Phase
		}
		state.startPersistedStartupDelivery(*first, startupCancellation(t))
		// Let the drain see a live child with no projected receipts, then
		// advance beyond the old deadline while those receipts are still absent.
		startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the drain never started delivering", func() bool {
			return phase() == "delivering"
		})
		for range 65 {
			time.Sleep(time.Second)
		}
		if got := phase(); got != "delivering" {
			t.Fatalf("phase after 65 s without receipts = %q, want delivering", got)
		}
		unclaimed, err := relay.ClaimPendingCommands(true)
		if err != nil {
			t.Fatal(err)
		}
		if len(unclaimed) != 0 {
			t.Fatalf("the relay still holds %d unclaimed commands", len(unclaimed))
		}
		child.State = core.SessionStateParked
		if err := store.SaveSession(&child); err != nil {
			t.Fatal(err)
		}
		// Replay the actual worker journal through the controller's storage
		// boundary after the child has parked.
		events, err := relay.EventsAfter(0, core.RelayEventGenesisDigest)
		if err != nil {
			t.Fatal(err)
		}
		generation, err := store.ReadProjectionGeneration(childID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyProjectionPage(childID, generation, func(page *store.ProjectionPage) (struct{}, error) {
			current := core.MaterializedSessionEmpty(childID)
			for index := range events {
				event := &events[index]
				projected, err := transcript.ProjectRelayEvent(&current, event)
				if err != nil {
					return struct{}{}, err
				}
				mutation := projected.Mutation
				if _, err := page.Apply(event.Ordinal, event.PreviousDigest, event.Digest, &mutation); err != nil {
					return struct{}{}, err
				}
				if err := transcript.ApplyCommittedProjectionEvent(&current, event, mutation); err != nil {
					return struct{}{}, err
				}
			}
			return struct{}{}, nil
		}); err != nil {
			t.Fatal(err)
		}
		startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "parked worker receipts must settle without reconnecting", func() bool {
			steps, err := store.LoadStartupGroup(childID, group)
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range steps {
				if step.Phase != "done" {
					return false
				}
			}
			return true
		})
		report, err := store.LoadSubagentReport(childID)
		if err != nil {
			t.Fatal(err)
		}
		if report.AwaitedOrdinal == nil || *report.AwaitedOrdinal != accepted.AcceptedOrdinal {
			t.Fatalf("awaited ordinal = %v, want %d", report.AwaitedOrdinal, accepted.AcceptedOrdinal)
		}
		// `timeout(10 ms, manager.requests.recv()).is_err()`: the manager is
		// outside the bubble, whose clock a wait on it would stop, so the
		// window runs on the bubble's clock and the queue is read after it.
		time.Sleep(10 * time.Millisecond)
		if _, arrived, _ := manager.requests.Requests.TryRecv(); arrived {
			t.Fatal("receipt monitoring must not contact or restart the parked worker")
		}
		if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestChildStartupFailureWaitsForConfirmedWorkerDeath(t *testing.T) {
	skipLocalBareOnWindows(t)
	const (
		parentID = "parent-startup"
		cause    = "provider refused required seeded model"
	)
	childID := core.LatchRelaySession
	if !startupPromptTestStore(t) {
		return
	}
	temp := t.TempDir()
	root := filepath.Join(temp, childID)
	seedLiveSession(t, temp, root)
	workspace := core.DefaultWorkspaceID
	parent := runtimeTestSession(parentID, workspace, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	target := core.TargetLocatorLocalBare{WorkerRoot: root}
	child := runtimeTestSession(childID, workspace, core.SessionStateRunning)
	child.Target = target
	relation := runtimeTestSubagent(childID, parentID)
	group := relation.StartupGroupID()
	requestedModel := "requested-model"
	first := store.APIFollowupSteps(group, store.StartFollowup{Model: &requestedModel})[0]
	commandID, step := first.CommandID, first.Step
	stepJSON, err := core.SerdeJSON(step)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{{
		SessionID:       childID,
		CommandID:       commandID,
		StepJSON:        string(stepJSON),
		Phase:           "pending",
		GroupID:         &group,
		AcceptedOrdinal: nil,
		Error:           nil,
	}}, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	channels, state := serveLiveSession(t, root, true)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	backend := NewApiBackend(channels.Control.Client(), func(id string) (core.SessionState, bool) {
		return state.SessionState(id)
	}, delegationExports{state})
	state.installReportBackend(&backend)
	row := func() store.StartupDelivery {
		t.Helper()
		loaded, err := store.LoadStartupDelivery(commandID)
		if err != nil {
			t.Fatal(err)
		}
		if loaded == nil {
			t.Fatalf("the startup step %s is gone", commandID)
		}
		return *loaded
	}
	reports := func() map[string]struct{} {
		t.Helper()
		finished, err := store.PendingSubagentFinishedChildren(parentID)
		if err != nil {
			t.Fatal(err)
		}
		return finished
	}

	started, err := state.failSubagentStart(t.Context(), childID, group, startupRefusalFrom(errors.New(cause)))
	if err != nil {
		t.Fatal(err)
	}
	if started {
		t.Fatal("a live worker's startup was failed")
	}
	if phase := row().Phase; phase != "pending" {
		t.Fatalf("phase = %q, want pending", phase)
	}
	if finished := reports(); len(finished) != 0 {
		t.Fatalf("finished child reports = %v, want none", finished)
	}

	// A legacy readiness failure can set Error with the worker still running.
	// This fixture implements its own accepted launch state.
	t.Setenv("MJ_TEST_FENCE_READ_WORKER", "")

	hel := filepath.Join(root, "hel")
	core.InstallScriptOnlyFake(filepath.Dir(hel), filepath.Base(hel), `#!/bin/sh
if [ "$3" = --help ]; then exit 0; fi
printf '%s\n' "$2" >> "$4/control.log"
case "$2" in
    liveness) if [ -e "$4/worker-live" ]; then echo alive; else echo dead; fi ;;
    stop) echo "stop refused by fixture" >&2; exit 1 ;;
    read-launch) echo '{"revision":1,"operation_id":"fixture-launch","state":"accepted"}' ;;
    revoke-launch) echo already-accepted ;;
    *) exit 2 ;;
esac
`)
	live := filepath.Join(root, "worker-live")
	if err := os.WriteFile(live, nil, 0o666); err != nil {
		t.Fatal(err)
	}

	const (
		followupGroup   = "later-followup"
		followupCommand = "later-followup-model"
		followupCause   = "provider refused the follow-up model"
	)
	followupGroupID := followupGroup
	if _, err := store.EnqueueStartupDeliveries([]store.StartupDelivery{{
		SessionID:       childID,
		CommandID:       followupCommand,
		StepJSON:        string(stepJSON),
		Phase:           "pending",
		GroupID:         &followupGroupID,
		AcceptedOrdinal: nil,
		Error:           nil,
	}}); err != nil {
		t.Fatal(err)
	}
	rejected, err := state.rejectStartup(t.Context(), childID, followupGroup, startupRefusalFrom(errors.New(followupCause)))
	if err != nil {
		t.Fatal(err)
	}
	if !rejected {
		t.Fatal("the later follow-up was not rejected")
	}
	followup, err := store.LoadStartupDelivery(followupCommand)
	if err != nil {
		t.Fatal(err)
	}
	if followup == nil {
		t.Fatal("the later follow-up row is gone")
	}
	if followup.Phase != "failed" {
		t.Fatalf("follow-up phase = %q, want failed", followup.Phase)
	}
	if followup.Error == nil || *followup.Error != followupCause {
		t.Fatalf("follow-up error = %v, want %q", followup.Error, followupCause)
	}
	if phase := row().Phase; phase != "pending" {
		t.Fatalf("phase = %q, want pending", phase)
	}
	if finished := reports(); len(finished) != 0 {
		t.Fatalf("finished child reports = %v, want none", finished)
	}
	if _, err := os.Stat(filepath.Join(root, "control.log")); !os.IsNotExist(err) {
		t.Fatalf("the worker was controlled by a rejected follow-up: %v", err)
	}

	durable, err := store.ReadDurableSessionRecord(childID)
	if err != nil {
		t.Fatal(err)
	}
	if durable == nil {
		t.Fatal("the child has no durable record")
	}
	if durable.State != core.SessionStateRunning {
		t.Fatalf("child state = %q, want Running", durable.State)
	}
	if durable.LastError != nil {
		t.Fatalf("child last error = %q, want none", *durable.LastError)
	}
	failed, err := store.FailUnreadySession(childID, cause, durable.State, durable.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	if failed == nil {
		t.Fatal("the unready child was not failed")
	}
	// A live sync already owns the worker when the startup rejection arrives.
	guard, turn, ok := state.sessionGate().ProjectMemorySyncSlot(childID).StartTurn()
	if !ok {
		t.Fatal("could not start live sync")
	}
	defer guard.Release()
	done := make(chan error, 1)
	go func() {
		_, err := state.failSubagentStart(t.Context(), childID, group, startupRefusalFrom(errors.New(cause)))
		done <- err
	}()
	// The stop waits for the sync to end on its own: it neither cancels it
	// nor gives up, and while it waits its lifecycle holds no daemon handoff
	// admission, so an upgrade does not wait for the sync.
	waiting := func() bool {
		running := withOwner(state, func(owner *runtimeStateOwner) bool {
			active, ok := owner.lifecycle[childID]
			return ok && active.kind == lifecycleKindPark && active.isRunning()
		})
		return running && !slices.ContainsFunc(core.UpgradeActiveLabels(), func(label string) bool {
			return strings.HasPrefix(label, "session lifecycle")
		})
	}
	wait := t.Context()
	if deadline, ok := t.Deadline(); ok {
		var cancelWait context.CancelFunc
		wait, cancelWait = context.WithDeadline(wait, deadline.Add(-5*time.Second))
		defer cancelWait()
	}
	for !waiting() {
		select {
		case err := <-done:
			t.Fatalf("startup rejection finished during a live sync: %v", err)
		case <-turn.Done():
			t.Fatal("startup rejection cancelled the live sync")
		case <-wait.Done():
			t.Fatalf("the stop held daemon handoff admission while it waited for the live sync: %v", core.UpgradeActiveLabels())
		case <-time.After(time.Millisecond):
		}
	}
	controls, readErr := os.ReadFile(filepath.Join(root, "control.log"))
	guard.Release()
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	if len(controls) != 0 {
		t.Fatalf("startup rejection controlled the worker during a live sync: %q", controls)
	}
	err = <-done
	if err == nil {
		t.Fatal("a startup failure was published while the worker's stop was refused")
	}
	if !strings.Contains(errorChainText(err), "stop refused by fixture") {
		t.Fatalf("error = %s", errorChainText(err))
	}
	if phase := row().Phase; phase != "pending" {
		t.Fatalf("phase = %q, want pending", phase)
	}
	if finished := reports(); len(finished) != 0 {
		t.Fatalf("finished child reports = %v, want none", finished)
	}

	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"operation_id":"fixture-launch","state":"accepted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	exitRecord := filepath.Join(root, core.FencedWorkerExitFile)
	if err := channels.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	// Restore Running so the typed-death recovery path can commit its own Error.
	if err := store.SaveLifecycleSession(durable); err != nil {
		t.Fatal(err)
	}
	exit, err := json.Marshal(map[string]any{
		"launch_id":               "fixture-launch",
		"reason":                  "worker exited",
		"harness_startup_failure": map[string]any{"message": cause},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exitRecord, exit, 0o666); err != nil {
		t.Fatal(err)
	}
	state.startPersistedStartupDelivery(row(), context.Background())
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the step never started delivering", func() bool {
		return row().Phase == "delivering"
	})
	exitCommand := core.NewCommandSpec("cat", []string{exitRecord})
	outcome, err := sessionruntime.RecoverWorkerControlled(t.Context(), sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  target,
		LaunchLocator: core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root},
		LaunchRoot:    root,
		Target:        nil,
		Workspace:     nil,
		LivenessProbe: targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("printf", []string{"dead"})),
		ExitRecord:    &targets.WorkerExitRecordRead{Command: &exitCommand},
		BinaryRefresh: nil,
		LaunchRefresh: nil,
		Restart:       targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("false", nil)),
	}, false, &childID, core.ProcessExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Kind != sessionruntime.WorkerRecoveryOutcomeKindHarnessStartupFailed {
		t.Fatalf("recovery outcome = %+v, want HarnessStartupFailed", outcome)
	}
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the child's startup failure was not published", func() bool {
		_, reported := reports()[childID]
		return row().Phase == "failed" && reported
	})
	if current, known := state.SessionState(childID); !known || current != core.SessionStateError {
		t.Fatalf("child state = %q (known %v), want Error", current, known)
	}
	if recorded := row().Error; recorded == nil || !strings.Contains(*recorded, cause) {
		t.Fatalf("step error = %v, want it to contain %q", recorded, cause)
	}
	log, err := os.ReadFile(filepath.Join(root, "control.log"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "liveness\nstop\nread-launch\nread-launch\nrevoke-launch\nliveness\n"; string(log) != want {
		t.Fatalf("control.log = %q, want %q", log, want)
	}
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestCancelledAPIStartupIsNotSubmittedAfterDaemonReconstruction(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	prompt := "must never start"
	if err := state.queueAPIFollowup(t.Context(), "session-1", "cancelled-api", store.StartFollowup{Prompt: &prompt}); err != nil {
		t.Fatal(err)
	}
	if err := state.cancelAPIFollowup(t.Context(), "session-1"); err != nil {
		t.Fatal(err)
	}
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
	recovered := durableRuntimeStateWithManager(t, manager)
	publishStartupView(t, manager, readyStartupView())
	if err := recovered.restoreStartupDeliveries(t.Context(), startupCancellation(t)); err != nil {
		t.Fatal(err)
	}
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "cancelled work should finish receipt cleanup", func() bool {
		next, err := store.NextStartupDelivery("session-1")
		if err != nil {
			t.Fatal(err)
		}
		return next == nil
	})
	if !manager.noRequestWithin(10 * time.Millisecond) {
		t.Fatal("cancelled initial input must not become a new prompt on restart")
	}
	// The first daemon may already have dismissed the group, and startup
	// prunes dismissed groups, so an empty group also passes.
	rows, err := store.LoadLatestStartupGroup("session-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Phase != "dismissed" {
			t.Fatalf("a cancelled step is %q, want dismissed: %+v", row.Phase, rows)
		}
	}
}

// Hard-won: 5165e5ba: cancelled missing-session steps retried and notified again after daemon restarts.
func TestCancelledAPIStartupSettlesWithoutAManagedSession(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	prompt := "must never start"
	if err := state.queueAPIFollowup(t.Context(), "session-1", "cancelled-api", store.StartFollowup{Prompt: &prompt}); err != nil {
		t.Fatal(err)
	}
	if err := state.cancelAPIFollowup(t.Context(), "session-1"); err != nil {
		t.Fatal(err)
	}
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Removing the session also removes it from the manager.
	manager.targets.SendReplace([]sessiontypes.RelaySessionTarget{})
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the manager should drop the removed session", func() bool {
		_, err := manager.control.Session(t.Context(), "session-1")
		return err != nil
	})
	recovered := durableRuntimeStateWithManager(t, manager)
	if err := recovered.restoreStartupDeliveries(t.Context(), startupCancellation(t)); err != nil {
		t.Fatal(err)
	}
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "cancelled work should settle without waiting for its session", func() bool {
		next, err := store.NextStartupDelivery("session-1")
		if err != nil {
			t.Fatal(err)
		}
		return next == nil
	})
	// The first daemon may already have dismissed the group, and startup
	// prunes dismissed groups, so an empty group also passes.
	rows, err := store.LoadLatestStartupGroup("session-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Phase != "dismissed" {
			t.Fatalf("a cancelled step is %q, want dismissed: %+v", row.Phase, rows)
		}
	}
}

func TestStartupRetryKeepsEarlierUncertainInputAheadOfNewInput(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	insertStartingSession(t, state, "")
	cancellation := startupCancellation(t)
	if err := queueStartupPromptStep(t.Context(), state, "session-1", "first", cancellation); err != nil {
		t.Fatal(err)
	}
	publishStartupView(t, manager, readyStartupView())
	text, reply := nextSubmit(t, manager)
	if text != "first" {
		t.Fatalf("first submission = %q, want %q", text, "first")
	}
	answerStartupSubmit(t, reply, replyFailed(unconfirmed("transient disconnect")))
	waitForStartupPause(t, state)
	if err := queueStartupPromptStep(t.Context(), state, "session-1", "second", cancellation); err != nil {
		t.Fatal(err)
	}
	text, reply = nextSubmit(t, manager)
	if text != "first" {
		t.Fatalf("new input overtook the uncertain earlier command: submission = %q, want %q", text, "first")
	}
	answerStartupSubmit(t, reply, replyAccepted(4))
	text, reply = nextSubmit(t, manager)
	if text != "second" {
		t.Fatalf("second submission = %q, want %q", text, "second")
	}
	answerStartupSubmit(t, reply, replyAccepted(8))
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Hard-won: #1895: a lost acknowledgement on a required startup setting failed its whole startup group.
func TestStartupConfigurationWithALostAcknowledgementSettlesFromTheWorkerResult(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	const command = "api-test-model"
	manager := newTestRemoteManager(t, "session-1")
	state := testRuntimeStateWithManager(t, manager)
	state.startupRetryBackoff = 50 * time.Millisecond
	insertStartingSession(t, state, "")
	var option acpschema.SessionConfigOption
	if err := json.Unmarshal([]byte(`{"id":"model","name":"Model","category":"model","type":"select","currentValue":"model-a","options":[{"value":"model-a","name":"model-a"}]}`), &option); err != nil {
		t.Fatal(err)
	}
	ready := readyStartupView()
	ready.Snapshot.Operational.Mut().ConfigOptions = []acpschema.SessionConfigOption{option}
	startupTestPublish(t, manager, "session-1", ready)
	model := "model-a"
	if err := state.queueAPIFollowup(t.Context(), "session-1", "api-test", store.StartFollowup{Model: &model}); err != nil {
		t.Fatal(err)
	}
	want := core.RelayCommand(core.RelayCommandSetConfig{Key: "model", Value: "model-a"})
	// The first round's setting is accepted and then the connection drops
	// before its result arrives; every later acknowledgement is lost, past the
	// retry budget. Each round resubmits the step's own command id, and the
	// group stays undecided.
	for attempt := uint32(0); attempt <= startupStepAttempts; attempt++ {
		for answered := false; !answered; {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			request, ok := manager.requests.Recv(ctx)
			cancel()
			if !ok {
				t.Fatalf("attempt %d: the startup setting was not retried", attempt)
			}
			switch typed := request.(type) {
			case sessionruntime.RemoteSessionRequestSync:
				typed.Reply.Send(nil)
			case sessionruntime.RemoteSessionRequestSubmit:
				if typed.CommandID != command || !reflect.DeepEqual(typed.Command, want) {
					t.Fatalf("attempt %d submitted %q %#v, want %q %#v", attempt, typed.CommandID, typed.Command, command, want)
				}
				if attempt == 0 {
					dropped := readyStartupView()
					dropped.Snapshot.Operational.Mut().ConfigOptions = []acpschema.SessionConfigOption{option}
					dropped.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "relay proxy disconnected"}
					startupTestPublish(t, manager, "session-1", dropped)
					startupTestAccept(typed.Reply, 41)
					waitForStartupPause(t, state)
					startupTestPublish(t, manager, "session-1", ready)
				} else {
					failure := unconfirmed("the acknowledgement was lost")
					typed.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &failure})
				}
				answered = true
			default:
				t.Fatalf("unexpected worker request %T", request)
			}
		}
		rows, err := store.LoadLatestStartupGroup("session-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || (rows[0].Phase != "pending" && rows[0].Phase != "delivering") {
			t.Fatalf("an unknown outcome failed the group: %#v", rows)
		}
	}
	// The worker had applied the setting; its receipt reaches the store only
	// now, through the same projection a live sync uses.
	relay, err := worker.DurableRelayOpen(t.TempDir(), "session-1", "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(relay.Shutdown)
	response := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "configure",
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         core.RelayRequestSubmit{CommandID: command, Command: want},
	})
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("the worker refused the setting: %#v", response)
	}
	if _, err := relay.ClaimPendingCommands(true); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordCommandCompleted(command, core.RelayCommandOutcomeConfigured{}); err != nil {
		t.Fatal(err)
	}
	events, err := relay.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := store.ReadProjectionGeneration("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyProjectionPage("session-1", generation, func(page *store.ProjectionPage) (struct{}, error) {
		current := core.MaterializedSessionEmpty("session-1")
		for index := range events {
			event := &events[index]
			projected, err := transcript.ProjectRelayEvent(&current, event)
			if err != nil {
				return struct{}{}, err
			}
			mutation := projected.Mutation
			if _, err := page.Apply(event.Ordinal, event.PreviousDigest, event.Digest, &mutation); err != nil {
				return struct{}{}, err
			}
			if err := transcript.ApplyCommittedProjectionEvent(&current, event, mutation); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	// The next round settles from that result without submitting again.
	deadline := time.Now().Add(20 * time.Second)
	for {
		rows, err := store.LoadLatestStartupGroup("session-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 1 && rows[0].Phase == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worker's result did not settle the startup setting: %#v", rows)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		request, ok := manager.requests.Recv(ctx)
		cancel()
		if !ok {
			continue
		}
		switch typed := request.(type) {
		case sessionruntime.RemoteSessionRequestSync:
			typed.Reply.Send(nil)
		case sessionruntime.RemoteSessionRequestSubmit:
			t.Fatalf("%s was resubmitted after the worker applied it", typed.CommandID)
		default:
			t.Fatalf("unexpected worker request %T", request)
		}
	}
	// A refusal is the worker's own answer, so it still fails the group.
	if err := state.queueAPIFollowup(t.Context(), "session-1", "api-refused", store.StartFollowup{Model: &model}); err != nil {
		t.Fatal(err)
	}
	for answered := false; !answered; {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		request, ok := manager.requests.Recv(ctx)
		cancel()
		if !ok {
			t.Fatal("the refused follow-up was not submitted")
		}
		switch typed := request.(type) {
		case sessionruntime.RemoteSessionRequestSync:
			typed.Reply.Send(nil)
		case sessionruntime.RemoteSessionRequestSubmit:
			if typed.CommandID != "api-refused-model" {
				t.Fatalf("submitted %q, want api-refused-model", typed.CommandID)
			}
			failure := refused("model-a is not available")
			typed.Reply.Send(sessionruntime.ClientSubmitReply{Failure: &failure})
			answered = true
		default:
			t.Fatalf("unexpected worker request %T", request)
		}
	}
	startupTestWaitUntil(t, 20*time.Second, "a refused startup setting to fail its group", func() bool {
		rows, err := store.LoadLatestStartupGroup("session-1")
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.Phase != "failed" {
				return false
			}
		}
		return len(rows) > 0
	})
	startupTestCancelAndJoin(t, state)
}
