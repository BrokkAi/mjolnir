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
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/async"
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
	if err := store.DeleteSession("session-1"); err != nil {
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

	started, err := state.failSubagentStart(t.Context(), childID, group, cause)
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
	hel := filepath.Join(root, "hel")
	core.InstallScriptOnlyFake(filepath.Dir(hel), filepath.Base(hel), `#!/bin/sh
if [ "$3" = --help ]; then exit 0; fi
printf '%s\n' "$2" >> "$4/control.log"
case "$2" in
    liveness) if [ -e "$4/worker-live" ]; then echo alive; else echo dead; fi ;;
    stop) echo "stop refused by fixture" >&2; exit 1 ;;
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
	rejected, err := state.rejectStartup(t.Context(), childID, followupGroup, followupCause)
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
	_, err = state.failSubagentStart(t.Context(), childID, group, cause)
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

	exitRecord := filepath.Join(root, core.WorkerExitFile)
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
		Target:        nil,
		Workspace:     nil,
		LivenessProbe: targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("printf", []string{"dead"})),
		ExitRecord:    &exitCommand,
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
	// Settlement confirms death again before publishing the failure.
	if want := "liveness\nstop\nliveness\n"; string(log) != want {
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

// A previous daemon could persist a rejection before the worker settled its
// initial input. Recovery must use the worker's durable terminal state.
func TestSeededStartupRejectingRecoversFromWorkerState(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !startupPromptTestStore(t) {
		return
	}
	for _, tc := range []struct {
		name     string
		initial  core.SessionState
		end      core.SessionState
		phase    string
		reports  int
		refused  bool
		protocol uint32
		// bare: the persisted rejection carries no error, as an earlier
		// build could leave it; the cause must come from the receipt.
		bare bool
	}{
		{"error", core.SessionStateError, core.SessionStateError, "failed", 1, false, 0, false},
		{"closed", core.SessionStateStopped, core.SessionStateStopped, "dismissed", 0, false, 0, false},
		{"close-before-commit", core.SessionStateRunning, core.SessionStateStopped, "dismissed", 0, false, 0, false},
		{"closed-after-refusal", core.SessionStateStopped, core.SessionStateStopped, "failed", 0, true, 0, false},
		{"modern-negotiated", core.SessionStateError, core.SessionStateError, "failed", 1, false, core.RelayStartupFailureExitProtocol, false},
		{"modern-live", core.SessionStateError, core.SessionStateError, "failed", 1, false, core.RelayStartupFailureExitProtocol, false},
		// 87: a Go worker built before the Go port of #1431 advertised it.
		// A readiness watchdog may record Error while the worker is live.
		{"legacy", core.SessionStateError, core.SessionStateError, "failed", 1, false, 87, false},
		// A legacy worker whose child a close already stopped is settled
		// from the record, not by the daemon's failed-start stop.
		{"legacy-closed", core.SessionStateStopped, core.SessionStateStopped, "dismissed", 0, false, 84, false},
		// A close running before its durable Closing makes the legacy stop
		// defer; the settlement reads the record again instead of pausing
		// or publishing a stale failure.
		{"legacy-close-before-commit", core.SessionStateRunning, core.SessionStateStopped, "dismissed", 0, false, 87, false},
		// A lost target is a failure to start the parent must see.
		{"lost", core.SessionStateLost, core.SessionStateLost, "failed", 1, false, 0, false},
		// The refusal receipt, not the bare rejection, names the cause.
		{"bare-rejection-refused", core.SessionStateError, core.SessionStateError, "failed", 1, true, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parentID := "parent-" + tc.name
			childID := "child-" + tc.name
			parent := runtimeTestSession(parentID, core.DefaultWorkspaceID, core.SessionStateRunning)
			if err := store.SaveSession(&parent); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(t.TempDir(), childID)
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			// Only the live legacy Error case should invoke worker control;
			// a close holds the undecided legacy case.
			script := "#!/bin/sh\necho invoked >> " + filepath.Join(root, "control.log") + "\nexit 1\n"
			if tc.initial == core.SessionStateError && tc.name != "legacy" {
				script = `#!/bin/sh
if [ "$3" = --help ]; then exit 0; fi
case "$2" in
liveness) echo liveness >> "$4/control.log"; if [ -f "$4/worker-live" ]; then echo alive; else echo dead; fi ;;
*) echo "$2" >> "$4/control.log"; exit 1 ;;
esac
`
				if tc.name == "modern-live" {
					if err := os.WriteFile(filepath.Join(root, "worker-live"), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tc.name == "legacy" {
				script = `#!/bin/sh
if [ "$3" = --help ]; then exit 0; fi
case "$2" in
liveness) echo alive ;;
stop) touch "$4/stop-entered"; while [ ! -f "$4/release-stop" ]; do sleep 0.05; done ;;
*) exit 1 ;;
esac
`
				t.Cleanup(func() { _ = os.WriteFile(filepath.Join(root, "release-stop"), nil, 0o600) })
			}
			core.InstallScriptOnlyFake(root, "hel", script)
			child := runtimeTestSession(childID, core.DefaultWorkspaceID, tc.initial)
			child.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
			relation := runtimeTestSubagent(childID, parentID)
			group := relation.StartupGroupID()
			model := "chosen-model"
			entry := store.APIFollowupSteps(group, store.StartFollowup{Model: &model})[0]
			data, err := core.SerdeJSON(entry.Step)
			if err != nil {
				t.Fatal(err)
			}
			reason := "model chosen-model refused"
			row := store.StartupDelivery{SessionID: childID, CommandID: entry.CommandID, StepJSON: string(data), Phase: "rejecting", GroupID: &group, Error: &reason}
			if err := store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{row}, nil, nil, false); err != nil {
				t.Fatal(err)
			}
			if tc.protocol != 0 {
				generation, err := store.ReadProjectionGeneration(childID)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.RecordOperatorAwayWorkerProtocol(childID, generation, tc.protocol); err != nil {
					t.Fatal(err)
				}
			}
			db, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
			if err != nil {
				t.Fatal(err)
			}
			var rowError any = reason
			if tc.bare {
				rowError = nil
			}
			if _, err := db.Exec("UPDATE startup_steps SET phase='rejecting', error=? WHERE command_id=?", rowError, entry.CommandID); err != nil {
				t.Fatal(err)
			}
			if tc.refused {
				if _, err := db.Exec("INSERT INTO api_config_results(session_id,command_id,error) VALUES(?,?,?)", childID, entry.CommandID, reason); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			// Error recovery uses target control without a relay handle. A
			// stand-in relay would keep writing after the manager shut down.
			channels, err := sessionruntime.SpawnSessionManager(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(channels.Shutdown.Close)
			loaded, err := controller.ControllerLoad()
			if err != nil {
				t.Fatal(err)
			}
			recovery := channels.Control.SessionGate
			upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
			state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), nil, controller.ControllerLoad)
			committed, err := store.SubscribeCommittedState()
			if err != nil {
				t.Fatal(err)
			}
			state.committed = committed
			backend := NewApiBackend(channels.Control.Client(), func(id string) (core.SessionState, bool) { return state.SessionState(id) }, delegationExports{state})
			state.installReportBackend(&backend)
			done := make(chan bool, 1)
			wait, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.initial == core.SessionStateRunning {
				hold := state.sessionGate().AcquireCloseKind(childID, core.CloseKindClose)
				go func() { done <- state.drainStartupStep(t.Context(), childID, wait) }()
				if !state.CloseIsRequested(childID) {
					t.Fatal("close not requested")
				}
				// Close admission is held before the durable state changes.
				before, err := store.ReadDurableSessionRecord(childID)
				if err != nil || before == nil || before.State != core.SessionStateRunning {
					t.Fatalf("before close: %#v, %v", before, err)
				}
				legacy := tc.protocol != 0 && tc.protocol < core.RelayStartupFailureExitProtocol
				if legacy {
					// The close's lifecycle is running too, so a stop
					// admitted as an ordinary lifecycle would be refused
					// outright instead of deferring.
					_, result := async.NewWatch[*lifecycleResult](nil)
					_, acceptance := async.NewWatch(&async.Result[struct{}]{})
					withOwner(state, func(owner *runtimeStateOwner) struct{} {
						owner.lifecycle[childID] = &activeLifecycle{
							origin:                core.LifecycleOriginPerson,
							acceptance:            acceptance,
							upgradeWork:           async.NewMutex[*core.UpgradeWork](nil),
							phase:                 lifecyclePhaseExecuting{},
							operationID:           "close-" + childID,
							control:               NewLifecycleControl(),
							kind:                  lifecycleKindSuspend,
							startedAtEpochSeconds: 1,
							activeStages: map[core.ProvisionStage]struct {
								V0 int
								V1 uint64
							}{},
							progress: newLifecycleProgress(),
							result:   result,
						}
						return struct{}{}
					})
					// Several settlement rounds run against the close.
					deadline := time.Now().Add(300 * time.Millisecond)
					for time.Now().Before(deadline) {
						select {
						case advanced := <-done:
							t.Fatalf("drain returned while the close ran: %v", advanced)
						case <-time.After(10 * time.Millisecond):
						}
					}
				}
				select {
				case advanced := <-done:
					t.Fatalf("drain returned before close commit: %v", advanced)
				default:
				}
				child.State = tc.end
				if err := store.SaveLifecycleSession(&child); err != nil {
					t.Fatal(err)
				}
				if legacy {
					withOwner(state, func(owner *runtimeStateOwner) struct{} {
						delete(owner.lifecycle, childID)
						return struct{}{}
					})
				}
				hold.Release()
			} else {
				go func() { done <- state.drainStartupStep(t.Context(), childID, wait) }()
			}
			if tc.name == "modern-live" {
				startupPollUntil(t, 10*time.Second, 10*time.Millisecond, "modern liveness was not probed", func() bool {
					_, err := os.Stat(filepath.Join(root, "control.log"))
					return err == nil
				})
				select {
				case <-done:
					t.Fatal("modern live worker settled before exit")
				default:
				}
				pending, err := store.LoadStartupDelivery(entry.CommandID)
				if err != nil || pending == nil || pending.Phase != "rejecting" {
					t.Fatalf("before exit: %#v, %v", pending, err)
				}
				finished, err := store.PendingSubagentFinishedChildren(parentID)
				if err != nil || len(finished) != 0 {
					t.Fatalf("reported before exit: %v, %v", finished, err)
				}
				if err := os.Remove(filepath.Join(root, "worker-live")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "legacy" {
				startupPollUntil(t, 10*time.Second, 10*time.Millisecond, "legacy worker stop did not start", func() bool {
					_, err := os.Stat(filepath.Join(root, "stop-entered"))
					return err == nil
				})
				select {
				case <-done:
					t.Fatal("startup settled before worker stop completed")
				default:
				}
				pending, err := store.LoadStartupDelivery(entry.CommandID)
				if err != nil || pending == nil || pending.Phase != "rejecting" {
					t.Fatalf("before stop: %#v, %v", pending, err)
				}
				finished, err := store.PendingSubagentFinishedChildren(parentID)
				if err != nil || len(finished) != 0 {
					t.Fatalf("reported before stop: %v, %v", finished, err)
				}
				if err := os.WriteFile(filepath.Join(root, "release-stop"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if !<-done {
				t.Fatal("drain did not settle")
			}
			got, err := store.LoadStartupDelivery(entry.CommandID)
			if err != nil || got == nil || got.Phase != tc.phase {
				t.Fatalf("row = %#v, %v; want %s", got, err, tc.phase)
			}
			if tc.phase == "failed" && (got.Error == nil || !strings.Contains(*got.Error, reason)) {
				t.Fatalf("failure cause = %v", got.Error)
			}
			if tc.refused && !strings.Contains(*got.Error, "startup configuration model=chosen-model") {
				t.Fatalf("failure cause %q does not name the refused setting", *got.Error)
			}
			if state.drainStartupStep(t.Context(), childID, t.Context()) {
				t.Fatal("settled queue still has work")
			}
			reports := func() map[string]struct{} {
				t.Helper()
				finished, err := store.PendingSubagentFinishedChildren(parentID)
				if err != nil {
					t.Fatal(err)
				}
				return finished
			}
			// The report follows the committed state, as in the tests above;
			// a second reconcile must not add another.
			if tc.reports > 0 {
				startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the parent was not told", func() bool {
					return len(reports()) >= tc.reports
				})
			}
			if err := state.reconcileParentReports(t.Context(), parentID); err != nil {
				t.Fatal(err)
			}
			if finished := reports(); len(finished) != tc.reports {
				t.Fatalf("reports = %v, want %d", finished, tc.reports)
			}
			if tc.initial == core.SessionStateError && tc.name != "legacy" {
				log, err := os.ReadFile(filepath.Join(root, "control.log"))
				if err != nil || strings.Trim(strings.ReplaceAll(string(log), "liveness", ""), "\n") != "" {
					t.Fatalf("unexpected worker control: %q, %v", log, err)
				}
			} else if _, err := os.Stat(filepath.Join(root, "control.log")); tc.name != "legacy" && !os.IsNotExist(err) {
				t.Fatalf("worker control invoked: %v", err)
			}
			count := 0
			for _, notice := range noticeTexts(state) {
				if strings.Contains(notice, "Session startup failed:") {
					count++
				}
			}
			want := 0
			if tc.phase == "failed" {
				want = 1
			}
			if count != want {
				t.Fatalf("failure notices = %d, want %d", count, want)
			}
			if err := channels.Shutdown.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSeededStartupPersistedRejectionResumesOnBriefAcceptance(t *testing.T) {
	seededStartupAcceptanceRace(t, true)
}

func TestSeededStartupRefusalRacesBriefAcceptance(t *testing.T) {
	seededStartupAcceptanceRace(t, false)
}

func seededStartupAcceptanceRace(t *testing.T, persistedRejection bool) {
	t.Helper()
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
	db, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if persistedRejection {
		if _, err := db.Exec("UPDATE startup_steps SET phase='rejecting', error='model refused' WHERE command_id=?", modelID); err != nil {
			t.Fatal(err)
		}
		first.Phase = "rejecting"
	} else {
		if _, err := db.Exec("INSERT INTO api_config_results(session_id,command_id,error) VALUES(?,?,?)", childID, modelID, "model refused"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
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
		expectedPhase := "delivering"
		if persistedRejection {
			expectedPhase = "rejecting"
		}
		startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the drain never started observing rejection", func() bool {
			return phase() == expectedPhase
		})
		for range 65 {
			time.Sleep(time.Second)
		}
		if got := phase(); got != expectedPhase {
			t.Fatalf("phase after 65 s without receipts = %q, want %q", got, expectedPhase)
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
		if notices := noticeTexts(state); len(notices) != 0 {
			t.Fatalf("unexpected notices: %v", notices)
		}
		finished, err := store.PendingSubagentFinishedChildren(parent.ID)
		if err != nil || len(finished) != 0 {
			t.Fatalf("finished reports = %v, %v", finished, err)
		}
		if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSeededStartupRefusalSettlesFromTypedWorkerExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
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
	core.InstallScriptOnlyFake(root, "hel", `#!/bin/sh
printf '%s\n' "$2" >> "$4/control.log"
case "$2" in liveness) echo dead ;; *) exit 1 ;; esac
`)
	briefID := store.StartupStepID(group, "prompt")
	relay, err := worker.DurableRelayOpenForHarness(t.TempDir(), childID, "test", core.HarnessKindCodex, []core.InitialWorkerCommand{
		{CommandID: commandID, Command: core.RelayCommandSetConfig{Key: "model", Value: requestedModel}},
		{CommandID: briefID, Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "brief"}}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Shutdown()
	if _, err := relay.ClaimPendingCommands(true); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordCommandRejected(commandID, core.OutcomeReasonCommandFailed, cause); err == nil {
		t.Fatal("required setting rejection must fail startup")
	}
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
		for i := range events {
			event := &events[i]
			projected, err := transcript.ProjectRelayEvent(&current, event)
			if err != nil {
				return struct{}{}, err
			}
			if _, err := page.Apply(event.Ordinal, event.PreviousDigest, event.Digest, &projected.Mutation); err != nil {
				return struct{}{}, err
			}
			if err := transcript.ApplyCommittedProjectionEvent(&current, event, projected.Mutation); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, queued, err := store.LoadPromptAcceptance(childID, briefID); err != nil || !queued {
		t.Fatalf("queued brief: accepted=%v err=%v", queued, err)
	}
	facts, err := seededStartupFacts(t.Context(), childID, group)
	if err != nil {
		t.Fatal(err)
	}
	if facts.input.BriefAccepted || !facts.input.RequiredSettingRefused {
		t.Fatalf("incorrect projected startup facts: %+v", facts.input)
	}
	terminal := core.SessionStateError
	facts.input.Record = &terminal
	if got := core.SeededStartupOutcomeOf(&facts.input); got != core.SeededStartupFailed {
		t.Fatalf("startup outcome = %v, want failed", got)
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

	exitRecord := filepath.Join(root, core.WorkerExitFile)
	if err := channels.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
	exit, err := json.Marshal(map[string]any{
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
		Target:        nil,
		Workspace:     nil,
		LivenessProbe: targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("printf", []string{"dead"})),
		ExitRecord:    &exitCommand,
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
	if recorded := row().Error; recorded == nil || (!strings.Contains(*recorded, cause) || !strings.Contains(*recorded, "model=requested-model")) {
		t.Fatalf("step error = %v, want it to contain %q", recorded, cause)
	}
	if log, err := os.ReadFile(filepath.Join(root, "control.log")); err != nil || string(log) != "liveness\n" {
		t.Fatalf("worker control = %q, %v; want one liveness probe", log, err)
	}
	if len(reports()) != 1 {
		t.Fatalf("reports = %v, want one", reports())
	}
	if err := state.reconcileParentReports(t.Context(), parentID); err != nil {
		t.Fatal(err)
	}
	if len(reports()) != 1 {
		t.Fatalf("reports after reconcile = %v", reports())
	}
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "startup drain did not retire", func() bool {
		queues := state.startupPrompts.Lock()
		defer state.startupPrompts.Unlock()
		_, exists := (*queues)[childID]
		return !exists
	})
	if notices := noticeTexts(state); len(notices) != 1 || !strings.Contains(notices[0], "Session startup failed:") {
		t.Fatalf("failure notices = %v", notices)
	}

	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestAbandonedSeededRejectionObservesPromotedBrief(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	const childID = "abandoned-seeded-child"
	parent := runtimeTestSession("abandoned-seeded-parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession(childID, core.DefaultWorkspaceID, core.SessionStateRunning)
	relation := runtimeTestSubagent(childID, parent.ID)
	group := relation.StartupGroupID()
	model := "chosen-model"
	entry := store.APIFollowupSteps(group, store.StartFollowup{Model: &model})[0]
	encoded, err := core.SerdeJSON(entry.Step)
	if err != nil {
		t.Fatal(err)
	}
	reason := "model refused"
	row := store.StartupDelivery{SessionID: childID, CommandID: entry.CommandID, StepJSON: string(encoded), Phase: "rejecting", GroupID: &group, Error: &reason}
	if err := store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{row}, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	brief := store.StartupStepID(group, "prompt")
	body := `{"command_id":"` + brief + `","accepted_ordinal":1,"completed_ordinal":2}`
	if _, err := db.Exec(`INSERT INTO session_turn_usage VALUES (?1,?2,?3,?4,?5)`, childID, brief, 2, nil, body); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE startup_steps SET phase='rejecting', error=? WHERE command_id=?`, reason, entry.CommandID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	channels, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(channels.Shutdown.Close)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	recovery := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), nil, controller.ControllerLoad)
	state.abandonStartupStep(t.Context(), t.Context(), childID)
	got, err := store.LoadStartupDelivery(entry.CommandID)
	if err != nil || got == nil || got.Phase != "delivering" {
		t.Fatalf("startup step = %#v, %v; want receipt observation", got, err)
	}
	record, err := store.LoadSessionRecord(childID)
	if err != nil || record == nil || record.State != core.SessionStateRunning {
		t.Fatalf("child = %#v, %v; want running", record, err)
	}
	finished, err := store.PendingSubagentFinishedChildren(parent.ID)
	if err != nil || len(finished) != 0 {
		t.Fatalf("finished reports = %v, %v", finished, err)
	}
	for _, notice := range noticeTexts(state) {
		if strings.Contains(notice, "Session startup failed:") {
			t.Fatalf("false startup failure: %s", notice)
		}
	}
	// Exhaustion alone is not a refusal: an undecided legacy worker must
	// not be stopped just because its receipt could not be read.
	generation, err := store.ReadProjectionGeneration(childID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOperatorAwayWorkerProtocol(childID, generation, 87); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM session_turn_usage WHERE session_id=?", childID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := state.settleSeededStartup(t.Context(), wait, childID, group, "retry exhausted", false); !errors.Is(err, context.Canceled) {
		t.Fatalf("undecided legacy worker: expected cancellation while observing, got %v", err)
	}
	state.abandonStartupStep(t.Context(), wait, childID)
	got, err = store.LoadStartupDelivery(entry.CommandID)
	if err != nil || got == nil || got.Phase != "delivering" {
		t.Fatalf("undecided startup step = %#v, %v", got, err)
	}
	record, err = store.LoadSessionRecord(childID)
	if err != nil || record == nil || record.State != core.SessionStateRunning {
		t.Fatalf("undecided child = %#v, %v", record, err)
	}
	if err := channels.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestLegacySeededRefusalIsRecordedOnStoppedChild(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !startupPromptTestStore(t) {
		return
	}
	t.Setenv(core.LatchRelayMaxProtocol, "87")
	const cause = "provider refused the required model"
	childID := core.LatchRelaySession
	temp := t.TempDir()
	root := filepath.Join(temp, childID)
	seedLiveSession(t, temp, root)
	parent := runtimeTestSession("legacy-refusal-parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession(childID, core.DefaultWorkspaceID, core.SessionStateRunning)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	relation := runtimeTestSubagent(childID, parent.ID)
	group := relation.StartupGroupID()
	model := "required-model"
	entry := store.APIFollowupSteps(group, store.StartFollowup{Model: &model})[0]
	data, err := core.SerdeJSON(entry.Step)
	if err != nil {
		t.Fatal(err)
	}
	row := store.StartupDelivery{SessionID: childID, CommandID: entry.CommandID, StepJSON: string(data), Phase: "pending", GroupID: &group}
	if err := store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{row}, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	relay, err := worker.DurableRelayOpen(root, childID, "test")
	if err != nil {
		t.Fatal(err)
	}
	response := relay.Handle(core.RelayRequestEnvelope{RequestID: "configure", ProtocolVersion: core.RelayProtocolVersion, Request: core.RelayRequestSubmit{CommandID: entry.CommandID, Command: core.RelayCommandSetConfig{Key: "model", Value: model}}})
	if _, ok := response.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("submit = %#v", response)
	}
	if _, err := relay.ClaimPendingCommands(true); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordCommandRejected(entry.CommandID, core.OutcomeReasonCommandFailed, cause); err != nil {
		t.Fatal(err)
	}
	events, err := relay.EventsAfter(0, core.RelayEventGenesisDigest)
	if err != nil {
		t.Fatal(err)
	}
	relay.Shutdown()
	generation, err := store.ReadProjectionGeneration(childID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyProjectionPage(childID, generation, func(page *store.ProjectionPage) (struct{}, error) {
		current := core.MaterializedSessionEmpty(childID)
		for i := range events {
			event := &events[i]
			projected, err := transcript.ProjectRelayEvent(&current, event)
			if err != nil {
				return struct{}{}, err
			}
			if _, err := page.Apply(event.Ordinal, event.PreviousDigest, event.Digest, &projected.Mutation); err != nil {
				return struct{}{}, err
			}
			if err := transcript.ApplyCommittedProjectionEvent(&current, event, projected.Mutation); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordOperatorAwayWorkerProtocol(childID, generation, 87); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE startup_steps SET phase='rejecting', error=NULL WHERE command_id=?", entry.CommandID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(root, "hel", `#!/bin/sh
if [ "$3" = --help ]; then exit 0; fi
case "$2" in liveness) echo alive ;; stop) echo stop >> "$4/control.log" ;; *) exit 1 ;; esac
`)
	channels, state := serveLiveSession(t, root, false)
	settled, err := state.settleSeededStartup(t.Context(), t.Context(), childID, group, "session startup failed", true)
	if err != nil || !settled {
		t.Fatalf("settled = %v, %v", settled, err)
	}
	record, err := store.ReadDurableSessionRecord(childID)
	if err != nil || record == nil || record.LastError == nil || !strings.Contains(*record.LastError, cause) {
		t.Fatalf("child failure = %#v, %v", record, err)
	}
	got, err := store.LoadStartupDelivery(entry.CommandID)
	if err != nil || got == nil || got.Error == nil || *got.Error != *record.LastError {
		t.Fatalf("group failure = %#v, child = %#v, %v", got, record, err)
	}
	if log, err := os.ReadFile(filepath.Join(root, "control.log")); err != nil || !strings.Contains(string(log), "stop") {
		t.Fatalf("worker stop = %q, %v", log, err)
	}
	if err := channels.Shutdown.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}
