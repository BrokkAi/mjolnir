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
	"strconv"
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
	_, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindResume,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			return daemonLifecycleResultDone{}, nil
		})
	requireMoveRefusal(t, err, core.MoveQueueHeldRefusal())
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

func projectStartupRelay(t *testing.T, childID string, relay *worker.DurableRelay) {
	t.Helper()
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
}

// A child's worker takes its seeded prompt, and the prompt's step is cancelled
// and dismissed before the worker's receipt is projected. The projected
// receipt still records the turn the parent waits for, also when startup
// pruned the dismissed step first. A receipt projected while the step is
// unfinished records nothing until the step is accepted, and another prompt
// the child took records nothing, whatever its own unfinished step holds
// (#2351).
func TestALateReceiptOfACancelledChildPromptRecordsItsTurn(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	movesMust(t, store.SaveSession(&parent))
	type seededChild struct {
		relay           *worker.DurableRelay
		model, prompt   string
		acceptedOrdinal uint64
	}
	// start registers a child whose worker took its seeded prompt and then
	// queued a prompt typed into the child. Nothing is projected yet.
	start := func(childID string) seededChild {
		t.Helper()
		child := runtimeTestSession(childID, core.DefaultWorkspaceID, core.SessionStateRunning)
		relation := runtimeTestSubagent(childID, parent.ID)
		model := "chosen-model"
		relation.Model = &model
		rows, input := registerSeededStartup(t, &child, &relation)
		relay, err := worker.DurableRelayOpenForHarness(t.TempDir(), childID, "test", core.HarnessKindCodex, input)
		movesMust(t, err)
		t.Cleanup(relay.Shutdown)
		_, err = relay.ClaimPendingCommands(true)
		movesMust(t, err)
		_, err = relay.RecordCommandCompleted(rows[0].CommandID, core.RelayCommandOutcomeConfigured{})
		movesMust(t, err)
		claimed, err := relay.ClaimPendingCommands(true)
		movesMust(t, err)
		if len(claimed) == 0 || claimed[0].CommandID != rows[1].CommandID {
			t.Fatalf("the worker claimed %+v, want the seeded prompt %s", claimed, rows[1].CommandID)
		}
		_, err = relay.RecordObservation(core.RelayObservationCommandQueued{CommandID: "typed-prompt", Command: core.RelayCommandPrompt{
			Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "typed"}}},
		}})
		movesMust(t, err)
		return seededChild{relay: relay, model: rows[0].CommandID, prompt: rows[1].CommandID, acceptedOrdinal: claimed[0].AcceptedOrdinal}
	}
	phase := func(commandID string) string {
		t.Helper()
		row, err := store.LoadStartupDelivery(commandID)
		movesMust(t, err)
		if row == nil {
			return "gone"
		}
		return row.Phase
	}
	// awaited is the turn the parent waits for, 0 when none is recorded.
	awaited := func(childID string) uint64 {
		t.Helper()
		report, err := store.LoadSubagentReport(childID)
		movesMust(t, err)
		if report.AwaitedOrdinal == nil {
			return 0
		}
		return *report.AwaitedOrdinal
	}
	cancel := func(childID string, child seededChild) {
		t.Helper()
		state.startPersistedStartupDelivery(childID)
		startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the drain to watch the model setting", func() bool {
			return phase(child.model) == "delivering"
		})
		movesMust(t, state.cancelAPIFollowup(t.Context(), childID))
		startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the cancelled steps to be dismissed", func() bool {
			return phase(child.prompt) == "dismissed"
		})
		if got := awaited(childID); got != 0 {
			t.Fatalf("awaited turn of %s = %d before any receipt was projected", childID, got)
		}
	}
	project := func(childID string, child seededChild) {
		t.Helper()
		projectStartupRelay(t, childID, child.relay)
		typed, accepted, err := store.LoadPromptAcceptance(childID, "typed-prompt")
		movesMust(t, err)
		if !accepted || typed <= child.acceptedOrdinal {
			t.Fatalf("the typed prompt was projected at %d (accepted %v), want after %d", typed, accepted, child.acceptedOrdinal)
		}
		if got := awaited(childID); got != child.acceptedOrdinal {
			t.Errorf("awaited turn of %s = %d, want %d", childID, got, child.acceptedOrdinal)
		}
	}

	dismissed := start("dismissed-child")
	cancel("dismissed-child", dismissed)
	project("dismissed-child", dismissed)

	pruned := start("pruned-child")
	cancel("pruned-child", pruned)
	if _, err := store.PruneSettledStartupDeliveries(); err != nil {
		t.Fatal(err)
	}
	if got := phase(pruned.prompt); got != "gone" {
		t.Fatalf("the dismissed prompt step is %s after pruning, want it gone", got)
	}
	project("pruned-child", pruned)

	// No drain runs yet, so the projected receipt finds the step pending.
	delivered := start("delivered-child")
	projectStartupRelay(t, "delivered-child", delivered.relay)
	if got := phase(delivered.prompt); got != "pending" {
		t.Fatalf("the seeded prompt step is %s, want pending", got)
	}
	if got := awaited("delivered-child"); got != 0 {
		t.Fatalf("awaited turn = %d while the step is still pending", got)
	}
	state.startPersistedStartupDelivery("delivered-child")
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the seeded prompt to be accepted", func() bool {
		return phase(delivered.prompt) == "done"
	})
	if got := awaited("delivered-child"); got != delivered.acceptedOrdinal {
		t.Errorf("awaited turn after acceptance = %d, want %d", got, delivered.acceptedOrdinal)
	}

	// Receipts for prompts whose unfinished steps are not API prompts, or
	// cannot be read, are projected and record nothing.
	others := start("other-steps-child")
	for _, step := range []struct{ commandID, body string }{
		{"queued-message", `{"SessionMessage":{"sender_id":"parent","sender_title":"parent","text":"hi","created_at_ms":1}}`},
		{"terminal-prompt", `{"Prompt":{"text":"typed at the terminal"}}`},
		{"unreadable-step", `not json`},
	} {
		startupRetryExec(t, `INSERT INTO startup_steps(session_id,command_id,step_json) VALUES('other-steps-child',?1,?2)`, step.commandID, step.body)
		_, err := others.relay.RecordObservation(core.RelayObservationCommandQueued{CommandID: step.commandID, Command: core.RelayCommandPrompt{
			Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: step.commandID}}},
		}})
		movesMust(t, err)
	}
	projectStartupRelay(t, "other-steps-child", others.relay)
	for _, commandID := range []string{"queued-message", "terminal-prompt", "unreadable-step"} {
		if _, accepted, err := store.LoadPromptAcceptance("other-steps-child", commandID); err != nil || !accepted {
			t.Errorf("the receipt of %s was not projected: accepted %v, %v", commandID, accepted, err)
		}
		if got := phase(commandID); got != "pending" {
			t.Errorf("the step %s is %s, want pending", commandID, got)
		}
	}
	if got := awaited("other-steps-child"); got != 0 {
		t.Errorf("awaited turn = %d from prompts that are not the child's startup prompt", got)
	}
	movesMust(t, state.cancelAndJoinStartupPrompts(t.Context()))
}

func TestInitialWorkerReceiptsWinOverTerminalError(t *testing.T) {
	initialWorkerReceipts(t, core.SessionStateError)
}

func TestInitialWorkerReceiptsSettleAfterTheFirstTurnHasAlreadyParked(t *testing.T) {
	initialWorkerReceipts(t, core.SessionStateParked)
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
func initialWorkerReceipts(t *testing.T, terminal core.SessionState) {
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
	rows, input := registerSeededStartup(t, &child, &relation)
	modelID, promptID := rows[0].CommandID, rows[1].CommandID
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
		state.startPersistedStartupDelivery(first.SessionID)
		// The drain runs in the bubble, so it stops there too.
		t.Cleanup(state.stopStartupQueues)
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
		if terminal == core.SessionStateError {
			projectStartupRelay(t, childID, relay)
		}
		child.State = terminal
		if err := store.SaveSession(&child); err != nil {
			t.Fatal(err)
		}
		if terminal == core.SessionStateParked {
			projectStartupRelay(t, childID, relay)
		}
		startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "worker receipts must settle without reconnecting", func() bool {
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
			t.Fatal("receipt monitoring must not contact or restart the worker")
		}
		if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func registerSeededStartup(t *testing.T, child *core.SessionRecord, relation *core.SubagentRecord) ([]store.StartupDelivery, []core.InitialWorkerCommand) {
	t.Helper()
	group := relation.StartupGroupID()
	var rows []store.StartupDelivery
	for _, entry := range store.APIFollowupSteps(group, store.StartFollowup{Model: relation.Model, Prompt: &relation.InitialPrompt}) {
		body, err := core.SerdeJSON(entry.Step)
		movesMust(t, err)
		rows = append(rows, store.StartupDelivery{SessionID: child.ID, CommandID: entry.CommandID, StepJSON: string(body), Phase: "pending", GroupID: &group})
	}
	movesMust(t, store.RegisterSubagentWithStartup(child, relation, rows, nil, nil, false))
	input := []core.InitialWorkerCommand{
		{CommandID: rows[0].CommandID, Command: core.RelayCommandSetConfig{Key: "model", Value: *relation.Model}},
		{CommandID: rows[1].CommandID, Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: relation.InitialPrompt}}}}},
	}
	return rows, input
}

func TestLegacyReadinessExpiryKeepsSeededWorkAttached(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx := t.Context()
	id := core.LeasedRelaySession
	root := sessionruntime.RelayRootForTest(t)
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	movesMust(t, store.SaveSession(&parent))
	child := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	relation := runtimeTestSubagent(id, parent.ID)
	model := "chosen-model"
	relation.Model = &model
	rows, input := registerSeededStartup(t, &child, &relation)
	movesMust(t, os.WriteFile(filepath.Join(root, "memory-sync-protocol"), []byte(strconv.Itoa(int(core.RelayWorkerStartupDeadlineProtocol)-1)), 0600))
	channels, err := sessionruntime.SpawnSessionManager(ctx)
	movesMust(t, err)
	t.Cleanup(channels.Shutdown.Close)
	loaded, err := controller.ControllerLoad()
	movesMust(t, err)
	gate := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, gate)
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, gate, upgrades.Observer(), controller.ControllerLoad)
	channels.Control.InstallHarnessFailureHandler(state.failUnreadySession)
	before := state.nextNoticeID.Load()
	movesMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{sessionruntime.LeasedRelayTarget(root)}))
	handle, err := channels.Control.WaitForSession(ctx, id, 10*time.Second)
	movesMust(t, err)
	pollDaemonTest(t, 10*time.Second, "legacy worker connection", func() bool { return handle.CurrentView().Connected })
	restore := sessionruntime.AdvanceActorClockForTest(sessionruntime.HarnessReadinessTimeout + time.Second)
	defer restore()
	pollDaemonTest(t, 10*time.Second, "the readiness notice", func() bool { return state.nextNoticeID.Load() > before })
	syncs := func() int {
		log, err := os.ReadFile(filepath.Join(root, core.RelayRequestLog))
		movesMust(t, err)
		return strings.Count("\n"+string(log), "\nattach\n")
	}
	reported := syncs()
	pollDaemonTest(t, 10*time.Second, "continued sync after expiry", func() bool { return syncs() >= reported+3 })
	current, err := store.ReadDurableSessionRecord(id)
	movesMust(t, err)
	if current.State != core.SessionStateRunning || current.LastError != nil || state.nextNoticeID.Load() != before+1 {
		t.Fatalf("after expiry: %s, error %v, notices %d", current.State, current.LastError, state.nextNoticeID.Load()-before)
	}
	// Return the stand-in's journal to the test harness to supply late receipts.
	movesMust(t, channels.Shutdown.Shutdown(ctx))
	sessionruntime.WaitForRelayProxiesForTest(t)
	relay, err := worker.DurableRelayOpenForHarness(root, id, "test", core.HarnessKindCodex, input)
	movesMust(t, err)
	defer relay.Shutdown()
	_, err = relay.ClaimPendingCommands(true)
	movesMust(t, err)
	_, err = relay.RecordCommandCompleted(rows[0].CommandID, core.RelayCommandOutcomeConfigured{})
	movesMust(t, err)
	_, err = relay.ClaimPendingCommands(true)
	movesMust(t, err)
	_, err = relay.RecordCommandCompleted(rows[1].CommandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
	movesMust(t, err)
	projectStartupRelay(t, id, relay)
	for i := range rows {
		movesMust(t, state.drainStartupStep(ctx, id, relation.ProfileID, ctx, &rows[i], &startupRetry{}))
		saved, err := store.LoadStartupDelivery(rows[i].CommandID)
		movesMust(t, err)
		if saved.Phase != "done" {
			t.Fatalf("late receipt: %+v", saved)
		}
	}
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
	root := filepath.Join(t.TempDir(), childID)
	workspace := core.DefaultWorkspaceID
	parent := runtimeTestSession(parentID, workspace, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	target := core.TargetLocatorLocalBare{WorkerRoot: root}
	child := runtimeTestSession(childID, workspace, core.SessionStateRunning)
	child.Target = target
	relation := runtimeTestSubagent(childID, parentID)
	requestedModel := "requested-model"
	relation.Model = &requestedModel
	rows, commands := registerSeededStartup(t, &child, &relation)
	commandID, stepJSON := rows[0].CommandID, rows[0].StepJSON
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	backend := NewApiBackend(state.sessionManager.Client(), func(id string) (core.SessionState, bool) {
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

	open := func() (*worker.DurableRelay, error) {
		return worker.DurableRelayOpenForHarness(root, childID, "test", core.HarnessKindCodex, commands)
	}
	relay, err := open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relay.ClaimPendingCommands(true); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordCommandRejected(commandID, core.OutcomeReasonCommandFailed, cause); err == nil {
		t.Fatal("required configuration rejection succeeded")
	}
	projectStartupRelay(t, childID, relay)
	if reason, done, err := store.LoadConfigResult(childID, commandID); err != nil || !done || reason == nil || !strings.Contains(reason.English(), cause) {
		t.Fatalf("missing projected rejection: %v %v %v", reason, done, err)
	}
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
		StepJSON:        stepJSON,
		Phase:           "pending",
		GroupID:         &followupGroupID,
		AcceptedOrdinal: nil,
		Error:           nil,
	}}); err != nil {
		t.Fatal(err)
	}
	err = state.rejectStartup(t.Context(), childID, followupGroup, startupRefusalFrom(errors.New(followupCause)))
	if err != nil {
		t.Fatal(err)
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

	state.startPersistedStartupDelivery(childID)
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "the step never started delivering", func() bool { return row().Phase == "delivering" })
	// Let the drain poll the refusal while the relay remains open.
	time.Sleep(250 * time.Millisecond)
	if row().Phase != "delivering" || len(reports()) != 0 {
		t.Fatal("live worker's startup was settled")
	}
	if _, err := os.Stat(filepath.Join(root, "control.log")); !os.IsNotExist(err) {
		t.Fatalf("worker controlled before exit: %v", err)
	}
	relay.Shutdown()
	if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"operation_id":"fixture-launch","state":"accepted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(live); err != nil {
		t.Fatal(err)
	}
	worker.SetFencedLaunch("fixture-launch")
	reopened, startErr := open()
	if startErr == nil {
		reopened.Shutdown()
		t.Fatal("reopened worker ignored required rejection")
	}
	worker.RecordWorkerError(root, startErr)
	outcome, err := sessionruntime.RecoverWorkerControlled(t.Context(), sessiontypes.WorkerRecoveryPlan{
		SourceTarget:     target,
		LaunchLocator:    core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root},
		LaunchRoot:       root,
		Target:           nil,
		Workspace:        nil,
		LivenessProbe:    targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("printf", []string{"dead"})),
		ReadExitFromRoot: true,
		BinaryRefresh:    nil,
		LaunchRefresh:    nil,
		Restart:          targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("false", nil)),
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
	brief, err := store.LoadStartupDelivery(rows[1].CommandID)
	movesMust(t, err)
	if brief.Phase != "failed" {
		t.Fatalf("queued brief after required refusal: %+v", brief)
	}
	log, err := os.ReadFile(filepath.Join(root, "control.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), "stop") {
		t.Fatalf("startup failure stopped the worker: %q", log)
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
	if err := recovered.restoreStartupDeliveries(t.Context()); err != nil {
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
	if err := recovered.restoreStartupDeliveries(t.Context()); err != nil {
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
	if err := queueStartupPromptStep(t.Context(), state, "session-1", "first"); err != nil {
		t.Fatal(err)
	}
	publishStartupView(t, manager, readyStartupView())
	text, reply := nextSubmit(t, manager)
	if text != "first" {
		t.Fatalf("first submission = %q, want %q", text, "first")
	}
	answerStartupSubmit(t, reply, replyFailed(unconfirmed("transient disconnect")))
	waitForStartupPause(t, state)
	if err := queueStartupPromptStep(t.Context(), state, "session-1", "second"); err != nil {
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
	projectStartupRelay(t, "session-1", relay)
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

func TestSeededBriefReceiptOverridesLegacyRejection(t *testing.T) {
	legacySeededBrief(t, core.SessionStateRunning)
}

func TestClosedChildRetiresLegacyRejectionWithoutStartupNotice(t *testing.T) {
	legacySeededBrief(t, core.SessionStateStopped)
}

func TestInheritedChildErrorWaitsForWorkerDeath(t *testing.T) {
	legacySeededBrief(t, core.SessionStateError)
}

func legacySeededBrief(t *testing.T, childState core.SessionState) {
	t.Helper()
	if os.Getenv("MJ_TEST_DURABLE_STARTUP") == "" {
		startupPromptTestStore(t)
		return
	}
	seeding := store.InstallIsolatedTestWriter()
	id := core.LatchRelaySession
	dir := t.TempDir()
	root := filepath.Join(dir, id)
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	movesMust(t, store.SaveSession(&parent))
	child := runtimeTestSession(id, core.DefaultWorkspaceID, childState)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if childState == core.SessionStateError {
		child.TargetTemplateID = "podman"
		child.Target = core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("a", 64), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
	}
	relation := runtimeTestSubagent(id, parent.ID)
	group := relation.StartupGroupID()
	entry := store.APIFollowupSteps(group, store.StartFollowup{Prompt: &relation.InitialPrompt})[0]
	payload, err := core.SerdeJSON(entry.Step)
	movesMust(t, err)
	movesMust(t, store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{{
		SessionID: id, CommandID: entry.CommandID, StepJSON: string(payload), Phase: "pending", GroupID: &group,
	}}, nil, nil, false))

	db, err := openTestStoreDB("rw")
	movesMust(t, err)
	_, err = db.Exec("UPDATE startup_steps SET phase='rejecting',error='legacy rejection' WHERE command_id=?", entry.CommandID)
	movesMust(t, db.Close())
	movesMust(t, err)

	// Restart the writer so its committed snapshot includes the legacy SQL.
	movesMust(t, seeding.Shutdown())
	writer := store.InstallIsolatedTestWriter()
	t.Cleanup(func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	status, err := store.LoadLatestStartupStatus(id)
	movesMust(t, err)
	if status == nil || !status.Pending || status.Failure != nil {
		t.Fatalf("legacy status: %+v", status)
	}
	committed, err := store.WriterCommittedState()
	movesMust(t, err)
	if cached, known := committed.StartupStatus(id); childState == core.SessionStateRunning && (!known || cached == nil || !cached.Pending || cached.Failure != nil) {
		t.Fatalf("legacy committed status: %+v", cached)
	}
	if childState == core.SessionStateError {
		movesMust(t, os.MkdirAll(root, 0700))
		t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("MJ_TEST_PROBE_ROOT", root)
		core.InstallFakeCommand(root, "podman", `
case "$*" in
 "system connection list"*) echo "[]" ;;
 *liveness*) echo liveness >> "$MJ_TEST_PROBE_ROOT/control.log"; cat "$MJ_TEST_PROBE_ROOT/liveness" ;;
 *) echo unexpected >> "$MJ_TEST_PROBE_ROOT/control.log"; exit 1 ;;
esac
`)
		state := testRuntimeStateLoadingTheStore(t)
		retry := startupRetry{}
		for _, live := range []string{"alive", "starting", "unknown", "dead"} {
			movesMust(t, os.WriteFile(filepath.Join(root, "liveness"), []byte(live), 0600))
			step, err := store.NextStartupDelivery(id)
			movesMust(t, err)
			err = state.drainStartupStep(t.Context(), id, relation.ProfileID, t.Context(), step, &retry)
			if live == "dead" {
				movesMust(t, err)
			} else if err == nil || !retry.uncertain {
				t.Fatalf("%s: expected retry, got %v", live, err)
			}
			saved, err := store.LoadStartupDelivery(entry.CommandID)
			movesMust(t, err)
			if (live == "dead") != (saved.Phase == "failed") {
				t.Fatalf("%s: %+v", live, saved)
			}
		}
		log, err := os.ReadFile(filepath.Join(root, "control.log"))
		movesMust(t, err)
		if string(log) != strings.Repeat("liveness\n", 4) {
			t.Fatalf("worker controls: %q", log)
		}
		return
	}
	if childState == core.SessionStateStopped {
		state := testRuntimeStateLoadingTheStore(t)
		before := state.nextNoticeID.Load()
		step, err := store.NextStartupDelivery(id)
		movesMust(t, err)
		movesMust(t, state.drainStartupStep(t.Context(), id, relation.ProfileID, t.Context(), step, &startupRetry{}))
		row, err := store.LoadStartupDelivery(entry.CommandID)
		movesMust(t, err)
		if row.Phase != "failed" || row.Error == nil || !strings.Contains(*row.Error, "Stopped") {
			t.Fatalf("closed child startup = %+v", row)
		}
		if state.nextNoticeID.Load() != before {
			t.Fatal("closed child received a startup failure notice")
		}
		return
	}

	relay, err := worker.DurableRelayOpenForHarness(root, id, "1.0.0", core.HarnessKindCodex, []core.InitialWorkerCommand{{
		CommandID: entry.CommandID, Command: core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: relation.InitialPrompt}}}},
	}})
	movesMust(t, err)
	_, err = relay.ClaimPendingCommands(true)
	movesMust(t, err)
	_, err = relay.RecordCommandCompleted(entry.CommandID, core.RelayCommandOutcomePrompt{StopReason: "end_turn"})
	relay.Shutdown()
	movesMust(t, err)
	seedLiveSession(t, dir, root)
	_, state := serveLiveSession(t, root, true)
	state.committed, err = store.SubscribeCommittedState()
	movesMust(t, err)
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "missing prompt receipt", func() bool {
		_, ok, err := store.LoadPromptAcceptance(id, entry.CommandID)
		movesMust(t, err)
		return ok
	})
	step, err := store.NextStartupDelivery(id)
	movesMust(t, err)
	if step == nil || step.Phase != "rejecting" || !state.isSeededChildStartup(id, step) {
		t.Fatalf("expected legacy seeded rejection, got %+v", step)
	}
	if err := state.drainStartupStep(t.Context(), id, relation.ProfileID, t.Context(), step, &startupRetry{}); err != nil {
		t.Errorf("drain: %v", err)
	}
	row, err := store.LoadStartupDelivery(entry.CommandID)
	movesMust(t, err)
	if row.Phase != "done" {
		t.Errorf("accepted brief phase = %q, want done", row.Phase)
	}
	record, err := store.ReadDurableSessionRecord(id)
	movesMust(t, err)
	if record.State != core.SessionStateRunning {
		t.Errorf("child state = %v, want running", record.State)
	}
	if relaySealed(t, root) {
		t.Error("accepted worker relay was stopped")
	}
}

// Registration committed but the daemon died before starting the delivery task.
func TestCreateCommandRestoresFirstPromptOnce(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateProvisioning)
	group, prompt := "api-startup-test", "read the brief"
	rows, err := store.EncodeStartupDeliveries(session.ID, &group, store.APIFollowupSteps(group, store.StartFollowup{Prompt: &prompt}))
	if err != nil {
		t.Fatal(err)
	}
	command := store.CreateCommand{ID: "job-1", Digest: "digest"}
	if _, err := store.SaveNewSessionWithPreferences(&session, nil, store.NewSessionPreferences{CreateCommand: &command, Startup: rows}); err != nil {
		t.Fatal(err)
	}
	receipt, err := store.LookupCreateCommand(command.ID)
	if err != nil || receipt == nil || receipt.SessionID != session.ID {
		t.Fatalf("replay: %+v %v", receipt, err)
	}
	state := durableRuntimeStateWithManager(t, manager)
	publishStartupView(t, manager, readyStartupView())
	if err := state.restoreStartupDeliveries(t.Context()); err != nil {
		t.Fatal(err)
	}
	submit := nextRawSubmit(t, manager)
	if submit.CommandID != rows[0].CommandID || submittedPromptText(t, submit.Command) != prompt {
		t.Fatalf("unexpected submission: %+v", submit)
	}
	answerStartupSubmit(t, submit.Reply, replyAccepted(1))
	startupPollUntil(t, 5*time.Second, 10*time.Millisecond, "first prompt should settle", func() bool {
		steps, err := store.LoadLatestStartupGroup(session.ID)
		if err != nil {
			t.Fatal(err)
		}
		return len(steps) == 1 && steps[0].Phase == "done"
	})
	if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
		t.Fatal(err)
	}
	again := durableRuntimeStateWithManager(t, manager)
	if err := again.restoreStartupDeliveries(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !manager.noRequestWithin(10 * time.Millisecond) {
		t.Fatal("settled prompt sent twice")
	}
}
