// Port of mj-daemon/src/daemon/tests.rs, lines 8399-8838 (dmn-t): a create
// stopped for shutdown, a reviewer create that fails while its review is
// open, and the create wait answered from durable state.

package daemon

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"

	schema "github.com/BrokkAi/acp-go/schema"
)

// pollDaemonTest runs condition every 10 ms until it holds, and fails the
// test with what when it still does not after bound. The bound only keeps a
// test from hanging; it is not the production timeout under test.
func pollDaemonTest(t *testing.T, bound time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A create stopped by shutdown before the phone was told it exists is rolled
// back and leaves no intent, so the next daemon provisions nothing for it. One
// stopped after publication keeps its intent (see the restart end-to-end test).
func TestACreateStoppedForShutdownBeforePublicationLeavesNothingToResume(t *testing.T) {
	const child = "MJ_TEST_CREATE_STOPPED_UNPUBLISHED"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Unpublished")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("unpublished-create", workspace.ID, core.SessionStateProvisioning)
	if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil {
		t.Fatal(err)
	}
	if len(intents) != 1 {
		t.Fatalf("create intents = %d, want 1", len(intents))
	}
	state := testRuntimeStateLoadingTheStore(t)
	control := NewLifecycleControl()
	// The phone never publishes: the sender stays alive and silent.
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	defer publisher.Drop()
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	if err := state.startCreateLifecycle(ctx, session.ID, control, createInputs{
		child:                 nil,
		publication:           publication,
		rememberLaunchChoices: false,
	}, nil); err != nil {
		t.Fatal(err)
	}
	// Rust yields once, so the spawned create runs to its first await: it
	// already holds its session. Go has no such point; the session gate says
	// when the create holds the session, and shutdown then stops it before
	// its publication arrives.
	pollDaemonTest(t, 10*time.Second, "the create to take its session", func() bool {
		return len(state.sessionGate().ForegroundReservationLabels(session.ID)) > 0
	})
	control.cancelForShutdown()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelWait()
	state.waitCreateOutcome(waitCtx, session.ID)
	if waitCtx.Err() != nil {
		t.Fatal("the stopped create ends")
	}
	intents, err = store.LoadSessionCreateIntents()
	if err != nil {
		t.Fatal(err)
	}
	if len(intents) != 0 {
		t.Fatal("an unpublished create must not be left for the next daemon")
	}
	record, err := store.LoadSessionRecord(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if record == nil {
		t.Fatal("the session record is gone")
	}
	if record.State != core.SessionStateError {
		t.Fatalf("state = %v, want error", record.State)
	}
}

func TestAReviewerCreateFailureSettlesItsOpenReview(t *testing.T) {
	const child = "MJ_TEST_REVIEWER_CREATE_FAILURE"
	failure, isChild := os.LookupEnv(child)
	if !isChild {
		for _, failure := range []string{"create", "configure", "rejecting"} {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
				Env(child, failure).
				Env("MJ_INSTANCE", "slice-b-reviewer-failure").
				IsolatedStore(t.TempDir()))
		}
		return
	}
	directory := t.TempDir()
	createFailed := failure == "create"
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Reviewer create failure")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("review-parent", workspace.ID, core.SessionStateRunning)
	childState := core.SessionStateDisconnected
	if createFailed {
		childState = core.SessionStateProvisioning
	}
	reviewChild := runtimeTestSession("review-child", workspace.ID, childState)
	relation := runtimeTestSubagent(reviewChild.ID, parent.ID)
	relation.Kind = core.SubagentKindReviewer
	chosenModel := "chosen-model"
	relation.Model = &chosenModel
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	// A missing target makes Create fail before launching a worker.
	if err := store.RegisterSubagentWithStartup(&reviewChild, &relation, []store.StartupDelivery{}, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	const reviewID = "review-create-failed"
	driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{
		Task:         "review the changes",
		UserMessages: []core.UserMessage{},
		Declined:     []core.ReviewOverride{},
		Brief:        nil,
	}, reviewID, 1)
	driver.DeltaCaptured([]core.RepoDelta{{
		Root:         directory,
		CurrentTree:  "newtree",
		Patch:        "+change",
		ChangedLines: 1,
	}})
	activeReview := reviewID
	if err := store.SaveTurnReviewState(parent.ID, &core.TurnReviewState{
		OpenReviews: []core.OpenReview{{
			Active: &activeReview,
			ActiveGroup: &core.ActiveReviewGroup{
				BriefWriter: nil,
				Driver:      driver.Snapshot(),
				Reviewers:   []core.ResolvedReviewSettings{{}},
				Registrations: []core.ReviewerRegistration{{
					Role:           "reviewer-1",
					RequestKey:     relation.RequestKey,
					ChildSessionID: &reviewChild.ID,
				}},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	state := testRuntimeStateLoadingTheStore(t)
	pollDaemonTest(t, 10*time.Second, "the open review to be restored", func() bool {
		_, restored := state.ReviewHost().View(parent.ID)
		return restored
	})
	ctx := t.Context()
	finished := func() *store.FinishedReview {
		t.Helper()
		found, err := store.FinishedReviewOf(parent.ID, &activeReview)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	failTheChild := func() {
		t.Helper()
		reviewChild.State = core.SessionStateError
		message := "provider refused the selected model"
		reviewChild.LastError = &message
		if err := store.SaveSession(&reviewChild); err != nil {
			t.Fatal(err)
		}
		if err := state.ReloadController(ctx); err != nil {
			t.Fatal(err)
		}
	}
	switch {
	case createFailed:
		if err := state.startCreateLifecycle(ctx, reviewChild.ID, NewLifecycleControl(), createInputs{
			child:                 &relation,
			publication:           nil,
			rememberLaunchChoices: false,
		}, nil); err != nil {
			t.Fatal(err)
		}
	case failure == "rejecting":
		if err := controller.RecoverRegisteredSubagentStartup(&relation, false); err != nil {
			t.Fatal(err)
		}
		configure, err := store.NextStartupDelivery(reviewChild.ID)
		if err != nil || configure == nil {
			t.Fatalf("the configure step: %v, %v", configure, err)
		}
		database, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
		if err != nil {
			t.Fatal(err)
		}
		_, err = database.Exec(
			"UPDATE startup_steps SET phase='rejecting',error='provider refused the selected model' WHERE command_id=?1",
			configure.CommandID)
		if closeErr := database.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		rejecting, err := store.NextStartupDelivery(reviewChild.ID)
		if err != nil || rejecting == nil {
			t.Fatalf("the rejecting step: %v, %v", rejecting, err)
		}
		if rejecting.Phase != "rejecting" {
			t.Fatalf("phase = %q, want rejecting", rejecting.Phase)
		}
		state.startPersistedStartupDelivery(rejecting.SessionID)
		pollDaemonTest(t, 10*time.Second, "the legacy rejection to resume observation", func() bool {
			step, err := store.LoadStartupDelivery(configure.CommandID)
			if err != nil {
				t.Fatal(err)
			}
			return step != nil && step.Phase == "delivering"
		})
		if finished() != nil {
			t.Fatal("persisted rejecting row must not settle a reviewer before worker exit is confirmed")
		}
		failTheChild()
	default:
		if err := controller.RecoverRegisteredSubagentStartup(&relation, false); err != nil {
			t.Fatal(err)
		}
		configure, err := store.NextStartupDelivery(reviewChild.ID)
		if err != nil || configure == nil {
			t.Fatalf("the configure step: %v, %v", configure, err)
		}
		func() {
			relay, err := worker.DurableRelayOpenForHarness(directory, reviewChild.ID, "test", core.HarnessKindCodex,
				[]core.InitialWorkerCommand{
					{
						CommandID: configure.CommandID,
						Command:   core.RelayCommandSetConfig{Key: "model", Value: "chosen-model"},
						Optional:  false,
					},
					{
						CommandID: store.StartupStepID(*configure.GroupID, "prompt"),
						Command: core.RelayCommandPrompt{Prompt: []schema.ContentBlock{
							{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: relation.InitialPrompt}},
						}},
						Optional: false,
					},
				})
			if err != nil {
				t.Fatal(err)
			}
			defer relay.Shutdown()
			if _, err := relay.ClaimPendingCommands(true); err != nil {
				t.Fatal(err)
			}
			if _, err := relay.RecordCommandRejected(configure.CommandID, core.OutcomeReasonCommandFailed,
				"provider refused the selected model"); err == nil {
				t.Fatal("rejecting the configure command reports a failure")
			}
			projectStartupRelay(t, reviewChild.ID, relay)
			state.startPersistedStartupDelivery(configure.SessionID)
			// While the reviewer worker is disconnected and not confirmed stopped,
			// startup rejection stays pending instead of settling the open review.
			time.Sleep(250 * time.Millisecond)
			if finished() != nil {
				t.Fatal("disconnected reviewer must not settle its review before worker exit is confirmed")
			}
			failTheChild()
		}()
	}
	settled := func() bool {
		found := finished()
		if found == nil {
			return false
		}
		if found.Resolution != core.FinishedReviewResolutionFailed {
			t.Fatalf("resolution = %v, want failed", found.Resolution)
		}
		if len(found.Roles) != 1 {
			t.Fatalf("roles = %d, want 1", len(found.Roles))
		}
		if found.Roles[0].Handback != nil {
			t.Fatalf("a failed reviewer handed back %q", *found.Roles[0].Handback)
		}
		return true
	}
	deadline := time.Now().Add(10 * time.Second)
	for !settled() {
		if time.Now().After(deadline) {
			steps, stepsErr := store.LoadLatestStartupGroup(reviewChild.ID)
			record, recordErr := store.LoadSessionRecord(reviewChild.ID)
			t.Fatalf("%s failure must reach the review host and settle its role; steps=%+v (%v); record=%+v (%v)",
				failure, steps, stepsErr, record, recordErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	record, err := store.LoadSessionRecord(reviewChild.ID)
	if err != nil || record == nil {
		t.Fatalf("the reviewer record: %v, %v", record, err)
	}
	if createFailed {
		if record.State != core.SessionStateError {
			t.Fatalf("state = %v, want error", record.State)
		}
		if record.LastError == nil {
			t.Fatal("a failed create records why")
		}
	} else {
		pollDaemonTest(t, 5*time.Second, "review settlement to fail every startup step", func() bool {
			steps, err := store.LoadLatestStartupGroup(reviewChild.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, step := range steps {
				if step.Phase != "failed" {
					return false
				}
			}
			return true
		})
		if err := state.cancelAndJoinStartupPrompts(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.ReviewHost().Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// A create wait reads durable state alone: with an intent row and no
// lifecycle entry (what a new daemon sees before it has re-admitted the
// create, and what a waiter on the old daemon sees), it keeps waiting; it
// ends when the record leaves the creating states and the intent settles,
// with the real failure for `Error`. A launch refused finally answers as a
// final refusal, read from the same record, so the dashboard advises no
// retry; any other failure stays open to one.
func TestACreateWaitIsAnsweredFromTheIntentRowAndTheRecord(t *testing.T) {
	const child = "MJ_TEST_WAIT_CREATE_FROM_RECORD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Wait create")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"wait-finishes", "wait-fails", "wait-fails-finally"} {
		creating := runtimeTestSession(id, workspace.ID, core.SessionStateProvisioning)
		if err := store.SaveNewSession(&creating, nil, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	// A finished session whose worker dropped holds no create intent.
	dropped := runtimeTestSession("wait-dropped", workspace.ID, core.SessionStateDisconnected)
	if err := store.SaveSession(&dropped); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	if outcome := state.waitCreateOutcome(ctx, "wait-dropped"); outcome != (createWaitFinished{}) {
		t.Fatalf("a finished session's wait = %#v", outcome)
	}
	removed, isRemoved := state.waitCreateOutcome(ctx, "no-such-session").(createWaitFailed)
	if !isRemoved {
		t.Fatalf("a missing session's wait = %#v", removed)
	}
	// A record that is gone says nothing about how the create ended (a
	// failed create keeps its record), so neither the dashboard's route nor
	// the phone's error carries a create code.
	terminalAnswer := func(id string) *server.ApiFailure {
		t.Helper()
		err := state.TerminalWaitCreateSession(ctx, id)
		if err == nil {
			t.Fatalf("the dashboard's wait for %s answered success", id)
		}
		return server.ApiFailureFromError(ctx, err)
	}
	if answer := terminalAnswer("no-such-session"); answer.Code != nil || answer.Final {
		t.Fatalf("a missing session's wait answers the dashboard %#v, want no create code", answer)
	}
	if answer := server.ApiFailureFromError(ctx, removed.value); answer.Code != nil {
		t.Fatalf("a missing session's wait gives the phone the code %q", *answer.Code)
	}
	waiting := func(id string) *core.JoinHandle[createWait] {
		return core.Spawn(func() createWait { return state.waitCreateOutcome(ctx, id) })
	}
	finishes := waiting("wait-finishes")
	fails := waiting("wait-fails")
	failsFinally := waiting("wait-fails-finally")
	time.Sleep(200 * time.Millisecond)
	for _, task := range []*core.JoinHandle[createWait]{finishes, fails, failsFinally} {
		select {
		case <-task.Done():
			t.Fatal("an unfinished create keeps its waiters waiting")
		default:
		}
	}
	record := runtimeTestSession("wait-finishes", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	record = runtimeTestSession("wait-fails", workspace.ID, core.SessionStateError)
	cloneRefused := "clone refused"
	record.LastError = &cloneRefused
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	const finalRefusal = "worker bootstrap failed: Start a new session in the folder instead."
	record = runtimeTestSession("wait-fails-finally", workspace.ID, core.SessionStateError)
	record.SetLastFailure(core.SessionFailureFinalLaunch, finalRefusal)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state.publishRevision()
	finishedWait, err := finishes.Join(ctx)
	if err != nil {
		t.Fatalf("the wait wakes on the daemon's change notification: %v", err)
	}
	if finishedWait != (createWaitFinished{}) {
		t.Fatalf("the finished create's wait = %#v", finishedWait)
	}
	failedWait, err := fails.Join(ctx)
	if err != nil {
		t.Fatalf("the wait wakes on the daemon's change notification: %v", err)
	}
	failed, isFailed := failedWait.(createWaitFailed)
	if !isFailed {
		t.Fatalf("a failed create answers with its reason, got %#v", failedWait)
	}
	if !strings.Contains(failed.value.Error(), "clone refused") {
		t.Fatalf("%v", failed.value)
	}
	// What the HTTP route answers is what the dashboard reads.
	if answer := server.ApiFailureFromError(ctx, failed.value); client.IsFinalRefusal(failed.value) || answer.Final || answer.Code != nil {
		t.Fatalf("a failure that is not final answers the phone %#v (HTTP %#v)", failed.value, answer)
	}
	if answer := terminalAnswer("wait-fails"); answer.Code == nil || *answer.Code != core.CreateRecordKeptCode || answer.Final || !strings.Contains(answer.Message, "clone refused") {
		t.Fatalf("a failed create with its record kept answers the dashboard %#v, want the kept record's code", answer)
	}
	finalWait, err := failsFinally.Join(ctx)
	if err != nil {
		t.Fatalf("the wait wakes on the daemon's change notification: %v", err)
	}
	finallyFailed, isFailed := finalWait.(createWaitFailed)
	if !isFailed {
		t.Fatalf("a finally refused create answers with its reason, got %#v", finalWait)
	}
	answer := server.ApiFailureFromError(ctx, finallyFailed.value)
	if !client.IsFinalRefusal(finallyFailed.value) || !answer.Final || answer.Message != finalRefusal || answer.Code != nil {
		t.Fatalf("a finally refused create answers %#v (HTTP %#v), want the final refusal %q", finallyFailed.value, answer, finalRefusal)
	}
	if answer := terminalAnswer("wait-fails-finally"); answer.Code == nil || *answer.Code != core.CreateRecordKeptCode || !answer.Final || answer.Message != finalRefusal {
		t.Fatalf("a finally refused create answers the dashboard %#v, want the kept record's code and the final refusal", answer)
	}

	// The record says how the session stands, not how its create ended: only
	// a create that failed before it launched (the row that offers to retry
	// or remove it) answers the dashboard with the kept record's code. A
	// session that launched and then was lost or failed answers its failure
	// without the code.
	nativeID := "native"
	for _, settled := range []struct {
		id    string
		state core.SessionState
		kind  core.SessionFailureKind
		ran   bool
	}{
		{id: "cleanup-fails", state: core.SessionStateStartupCleanup},
		{id: "cleanup-fails-finally", state: core.SessionStateStartupCleanup, kind: core.SessionFailureFinalLaunch},
		{id: "ran-then-lost", state: core.SessionStateLost, kind: core.SessionFailureHostRemoved, ran: true},
		{id: "ran-then-failed", state: core.SessionStateError, ran: true},
	} {
		record := runtimeTestSession(settled.id, workspace.ID, settled.state)
		record.SetLastFailure(settled.kind, settled.id+" failure")
		if settled.ran {
			record.NativeSessionID = &nativeID
			record.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), settled.id)}
		}
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
		answer := terminalAnswer(settled.id)
		if !strings.Contains(answer.Message, settled.id+" failure") {
			t.Fatalf("%s answers the dashboard %#v, want its failure", settled.id, answer)
		}
		if settled.ran {
			if answer.Code != nil {
				t.Fatalf("%s launched before it failed, yet answers the dashboard the code %q", settled.id, *answer.Code)
			}
			continue
		}
		final := settled.kind == core.SessionFailureFinalLaunch
		if answer.Code == nil || *answer.Code != core.CreateRecordKeptCode || answer.Final != final {
			t.Fatalf("%s answers the dashboard %#v, want the kept record's code with final %v", settled.id, answer, final)
		}
	}

	phoneFailure := func(id string) phoneActionFailure {
		t.Helper()
		outcome := state.waitCreateOutcome(ctx, id)
		wait, ok := outcome.(createWaitFailed)
		if !ok {
			t.Fatalf("expected failed wait for %s, got %#v", id, outcome)
		}
		return phoneActionFailureOf(wait.value)
	}
	logs, captured := captureFailureEvents(t)
	couldNotStart := core.RefusalPrecondition("The session could not start.")
	for _, tc := range []struct {
		id     string
		detail string
		want   core.Refusal
	}{
		{"no-such-session", "no-such-session", core.RefusalPrecondition("That session no longer exists.")},
		{"wait-fails", cloneRefused, couldNotStart.WithCode(core.CreateRecordKeptCode)},
		{"ran-then-failed", "ran-then-failed failure", couldNotStart},
	} {
		failure := phoneFailure(tc.id)
		if !strings.Contains(failure.detail, tc.detail) {
			t.Fatalf("%s lost the original detail: %q", tc.id, failure.detail)
		}
		failure.log(71, &tc.id)
		done := failure.outcome(actionReference(71))
		start := server.ActionOutcomeAccepted{ID: &tc.id}
		for _, startFirst := range []bool{false, true} {
			var replies pendingActionReplies
			reply, answer := async.NewOneshot[server.ActionOutcome]()
			replies.accept(71, newAction(), reply, nil)
			first, second := done, server.ActionOutcome(start)
			if startFirst {
				first, second = second, first
			}
			replies.resolve(71, first)
			if len(replies.value) != 0 {
				t.Fatal("first resolution left a pending reply")
			}
			replies.resolve(71, second)
			got, pending, err := answer.TryRecv()
			if pending || err != nil {
				t.Fatalf("%s phone reply pending=%v, err=%v", tc.id, pending, err)
			}
			if startFirst {
				if accepted, ok := got.(server.ActionOutcomeAccepted); !ok || accepted.ID == nil || *accepted.ID != tc.id {
					t.Fatalf("completion changed acceptance for %s: %#v", tc.id, got)
				}
			} else {
				checkViewerActionFailure(t, got, &tc.want)
			}
		}
	}
	if logs.String() != "" || len(captured()) != 0 {
		t.Fatalf("stored outcomes reached ERROR or telemetry: %s %+v", logs.String(), captured())
	}

	// A broken read of the isolated store is a new daemon failure.
	movesRawExec(t, "ALTER TABLE session_create_intents RENAME TO unavailable_intents")
	failure := phoneFailure(dropped.ID)
	failure.log(72, &dropped.ID)
	ref := checkViewerActionFailure(t, failure.outcome(actionReference(72)), nil)
	log := logs.String()
	if ref != actionReference(72) || strings.Count(log, "level=ERROR") != 1 || !strings.Contains(log, "reference="+ref) ||
		!strings.Contains(log, "session_create_intents") || len(captured()) != 1 {
		t.Fatalf("store read failure reference %q, log %q, events %+v", ref, log, captured())
	}
}
