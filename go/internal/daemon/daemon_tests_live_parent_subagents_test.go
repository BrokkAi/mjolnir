// Port of the parent-suspension tests of mj-daemon/src/daemon/tests.rs lines
// 10702-10899, 11586-11640 (the Error-owned child skip), 12017-12750 and the
// close-refusal tests at 19476 and 19691 (dmn-t): they suspend, discard or
// close a parent whose sub-agent is working, against the stand-in relay of
// `live_parent_with_a_working_sub_agent` or against stored records only.

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// liveStoredState is `load_state().unwrap()`.
func liveStoredState(t *testing.T) core.StateState {
	t.Helper()
	state, err := store.LoadState()
	liveMust(t, err)
	return state
}

// liveSession is `state.sessions[id]`: the stored record, which must exist.
func liveSession(t *testing.T, state *core.StateState, id string) *core.SessionRecord {
	t.Helper()
	record := state.Sessions.GetShared(id)
	if record == nil {
		t.Fatalf("the store has no session %s", id)
	}
	return record
}

// liveWait is `tokio::time::timeout(duration, loop { ...; sleep(poll) })`: it
// polls condition until it holds and fails the test with expect once the
// bound passes.
func liveWait(t *testing.T, duration time.Duration, poll time.Duration, expect string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(duration)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal(expect)
		}
		time.Sleep(poll)
	}
}

// liveStoppedKey is the request key a stop of a sub-agent's tree carries:
// `(StopSubagent.label(), false, false)`.
func liveStoppedKey(t *testing.T) string {
	t.Helper()
	encoded, err := core.SerdeJSON([]any{lifecycleKindStopSubagent.label(), false, false})
	liveMust(t, err)
	return string(encoded)
}

// liveDropStarted is Rust dropping a `StartedLifecycle`: its receivers go.
func liveDropStarted(started *startedLifecycle) {
	started.acceptance.Close()
	started.result.Close()
	started.dropDestroyAdmission()
}

// liveWaitResult is `RuntimeState::wait_lifecycle_result(result).await`.
func liveWaitResult(t *testing.T, result lifecycleWatch) error {
	t.Helper()
	_, err := runtimeStateWaitLifecycleResult(liveTimeout(t, 60*time.Second), result)
	return err
}

// liveSuspendRequest is `SessionLifecycleRequest::Suspend` for the live
// parent, with the consent every one of these tests starts from.
func liveSuspendRequest(withoutCheckpoint bool) client.SessionLifecycleRequestSuspend {
	return client.SessionLifecycleRequestSuspend{
		Interrupt:           false,
		SessionID:           core.LatchRelaySession,
		DiscardUntracked:    false,
		AbortOperations:     false,
		WithoutCheckpoint:   withoutCheckpoint,
		ConfirmNoCheckpoint: false,
		HistoryOnly:         false,
	}
}

// Suspending a parent stops its sub-agents instead of suspending them, and
// checkpoints only the parent. Each child is removed the way a destroy
// removes one, after SessionWiki has taken its conversation, and the parent's
// record lists what was stopped for its model. A child that cannot be
// stopped retains its ownership and prevents shared-file retirement.
func TestSuspendingAParentStopsItsSubAgentsAndListsThemOnTheParent(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_SUSPEND_STOPS_SUBAGENTS"
	if _, isChild := os.LookupEnv(child); !isChild {
		directory := t.TempDir()
		// SessionWiki walks every harness store under the home directory, so
		// the child process gets an empty home and an index of its own.
		home := filepath.Join(directory, "home")
		liveMust(t, os.MkdirAll(home, 0o777))
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(directory).
			Env(core.SessionIndexEnv, filepath.Join(directory, "sessionwiki")).
			Env("HOME", home).
			Env("XDG_DATA_HOME", filepath.Join(home, ".local/share")).
			Env("XDG_CONFIG_HOME", filepath.Join(home, ".config")))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Parent suspension")
	liveMust(t, err)
	root := liveTestDirectory(t)
	parentID := "0123456789abcdef0123456789abcdef"
	finishedID := "11111111111111111111111111111111"
	stuckID := "22222222222222222222222222222222"
	oracleID := "33333333333333333333333333333333"
	// A parent with nothing to checkpoint yet, so its own suspend settles
	// without a worker to talk to.
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateProvisioning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
	liveMust(t, store.SaveSession(&parent))

	// A child that finished its task and handed back its report.
	finished := runtimeTestSession(finishedID, workspace.ID, core.SessionStateRunning)
	finished.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, finishedID)}
	finishedTitle := "Fix the parser"
	finished.SessionTitleOverride = &finishedTitle
	relation := runtimeTestSubagent(finishedID, parentID)
	relation.InitialPrompt = "Fix the off-by-one in the parser."
	relation.HandbackTool = true
	liveMust(t, store.SaveSubagentSession(&finished, &relation))
	conversation := core.MaterializedSessionEmpty(finishedID)
	conversation.AppliedEventOrdinal = 3
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", 3)
	lastActivity := int64(1_700_000_000_003)
	conversation.LastActivityAtMs = &lastActivity
	for position, body := range []core.TranscriptBody{
		core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"fix the parser"}`)}},
		core.TranscriptBodyAgent{Chunks: []json.RawMessage{json.RawMessage(`{"content":{"type":"text","text":"fixed"}}`)}, Streaming: false},
	} {
		ordinal := uint64(position) + 1
		_, streamed := body.(core.TranscriptBodyAgent)
		var latest *uint64
		if streamed {
			latest = &ordinal
		}
		conversation.Transcript = append(conversation.Transcript, &core.TranscriptItem{
			StableID:                  fmt.Sprintf("item-%d", ordinal),
			Position:                  ordinal,
			LatestContentEventOrdinal: latest,
			CreatedAtMs:               1_700_000_000_000 + int64(ordinal),
			LastChangedAtMs:           1_700_000_000_000 + int64(ordinal),
			Body:                      body,
		})
	}
	acceptedOrdinal, turnStart := uint64(1), uint64(1)
	conversation.LastTurnOutcome = &core.MaterializedTurnOutcome{
		WorkFacts:         nil,
		AnsweredThrough:   nil,
		Diagnostic:        nil,
		Usage:             nil,
		CommandID:         "task-1",
		AcceptedOrdinal:   &acceptedOrdinal,
		TurnStartPosition: &turnStart,
		CompletedOrdinal:  3,
		CompletedAtMs:     1_700_000_000_003,
		Outcome:           core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	liveMust(t, store.SaveMaterializedSession(&conversation))
	recorded, err := store.RecordSubagentHandback(finishedID, &core.SubagentHandback{
		CommandID:    "task-1",
		Message:      "Fixed the parser.",
		RecordedAtMs: 1_700_000_000_002,
	})
	liveMust(t, err)
	if !recorded {
		t.Fatal("the handback was not recorded")
	}

	// A child still at work on an SSH target whose settings are gone from
	// the configuration, so the ordinary stop cannot reach it.
	stuck := runtimeTestSession(stuckID, workspace.ID, core.SessionStateRunning)
	stuck.Title = "Review the docs"
	stuck.TargetTemplateID = "removed-target"
	stuckWorker := stuckID
	stuck.Target = core.TargetLocatorSshBare{
		Host:      "builder.invalid",
		Workspace: ".local/share/hel/workspaces/" + stuckID,
		WorkerID:  &stuckWorker,
	}
	stuckRelation := runtimeTestSubagent(stuckID, parentID)
	liveMust(t, store.SaveSubagentSession(&stuck, &stuckRelation))
	// The primary's oracle, working like the child above. It is stopped with
	// the rest but never named to the primary.
	oracle := runtimeTestSession(oracleID, workspace.ID, core.SessionStateRunning)
	oracle.Title = "oracle"
	oracle.TargetTemplateID = "removed-target"
	oracleWorker := oracleID
	oracle.Target = core.TargetLocatorSshBare{
		Host:      "builder.invalid",
		Workspace: ".local/share/hel/workspaces/" + oracleID,
		WorkerID:  &oracleWorker,
	}
	oracleRelation := runtimeTestSubagent(oracleID, parentID)
	oracleRelation.Kind = core.SubagentKindOracle
	liveMust(t, store.SaveSubagentSession(&oracle, &oracleRelation))

	state := testRuntimeStateLoadingTheStore(t)
	err = state.SuspendSession(liveTimeout(t, 60*time.Second), parentID)
	if err == nil {
		t.Fatal("the suspend succeeded although two children could not be stopped")
	}
	message := errorChainText(err)
	for _, want := range []string{"stop sub-agent", stuckID, oracleID} {
		if !strings.Contains(message, want) {
			t.Fatalf("error %q does not contain %q", message, want)
		}
	}

	stored := liveStoredState(t)
	if stored.Sessions.ContainsKey(finishedID) || stored.Subagents.ContainsKey(finishedID) {
		t.Fatal("a succeeded child stop still settles and removes the child when siblings fail")
	}
	if liveSession(t, &stored, parentID).State == core.SessionStateStopped {
		t.Fatal("the parent stopped although its children could not be")
	}
	for _, id := range []string{stuckID, oracleID} {
		if !stored.Sessions.ContainsKey(id) || !stored.Subagents.ContainsKey(id) {
			t.Fatalf("failed stops preserve retryable ownership: %s is gone", id)
		}
	}
	owner, err := store.SessionEnvironment(parentID)
	liveMust(t, err)
	if owner == nil {
		t.Fatal("the parent has no environment")
	}
	workers, err := store.EnvironmentWorkers(owner.ID)
	liveMust(t, err)
	holdsStuck := false
	for _, worker := range workers {
		holdsStuck = holdsStuck || worker.SessionID == stuckID
	}
	if !holdsStuck {
		t.Fatalf("the parent's environment lost the worker of %s: %+v", stuckID, workers)
	}
	stoppedList, err := store.LoadStoppedSubagents(parentID)
	liveMust(t, err)
	firstTask := "Fix the off-by-one in the parser."
	secondTask := "do the task"
	want := []core.StoppedSubagent{
		{
			ChildSessionID: finishedID,
			Title:          "Fix the parser",
			Task:           &firstTask,
			HandedBack:     true,
		},
		{
			ChildSessionID: stuckID,
			Title:          "Review the docs",
			Task:           &secondTask,
			HandedBack:     false,
		},
		// The oracle is told to the primary as one line, not by its ID.
		core.StoppedSubagentOracle(),
	}
	if !reflect.DeepEqual(stoppedList, want) {
		t.Fatalf("stopped sub-agents = %+v, want %+v", stoppedList, want)
	}
	// Child transcripts are deliberately excluded from SessionWiki.
	_, found, err := state.WikiSession(t.Context(), finishedID)
	liveMust(t, err)
	if found {
		t.Fatal("a child's transcript reached SessionWiki")
	}
}

// Hard-won: #1709: parent suspension could reconcile an ineligible Error child.
func TestParentSuspensionSkipsErrorOwnedChildWithoutReconcilingMove(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Parent skip")
	liveMust(t, err)
	parentID := "17090000000000000000000000000001"
	childID := "17090000000000000000000000000002"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	liveMust(t, store.SaveSession(&parent))
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateError)
	relation := runtimeTestSubagent(childID, parentID)
	liveMust(t, store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, true))
	operation := retainedStartupTestMove(&child)
	operation.InPlace = true
	operation.Phase = core.MovePhaseCancelled
	operation.CancellationRequested = true
	operation.QueueAdmissionStarted = false
	operation.RecoverySession = nil
	liveMust(t, store.SaveMoveOperation(&operation))
	loaded, err := controller.ControllerLoad()
	liveMust(t, err)
	if owns, known := loaded.State.OwnsEnvironment(childID); !known || !owns {
		t.Fatalf("OwnsEnvironment(%s) = (%v, %v), want the child to own its environment", childID, owns, known)
	}
	state := testRuntimeStateLoadingTheStore(t)
	started, err := state.startSuspendSessionOrigin(t.Context(), childID, core.SuspendConsent{}, NewLifecycleControl(), suspendInvocationParent)
	liveMust(t, err)
	liveMust(t, liveWaitResult(t, started.result))
	stored, err := store.LoadMoveOperation(childID)
	liveMust(t, err)
	if stored == nil || !reflect.DeepEqual(*stored, operation) {
		t.Fatalf("move operation = %+v, want %+v", stored, operation)
	}
	got, present, err := store.LoadSessionState(childID)
	liveMust(t, err)
	if !present || got != core.SessionStateError {
		t.Fatalf("child state = %v (present %v), want Error", got, present)
	}
}

// Borrowed children are stopped before capture and reported if capture fails.
func TestAFailedFinalSyncReportsTheStoppedBorrowedSubAgent(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "a_failed_final_sync_reports_the_stopped_borrowed_sub_agent") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryMissing)

	ownedID := "44444444444444444444444444444444"
	parentRecord, found := parent.state.SessionRecord(core.LatchRelaySession)
	if !found {
		t.Fatal("the daemon does not know the parent")
	}
	workspaceID := parentRecord.WorkspaceID
	owned := runtimeTestSession(ownedID, workspaceID, core.SessionStateRunning)
	ownedRelation := runtimeTestSubagent(ownedID, core.LatchRelaySession)
	liveMust(t, store.RegisterSubagentWithStartup(&owned, &ownedRelation, []store.StartupDelivery{}, nil, nil, true))
	liveMust(t, parent.state.ReloadController(t.Context()))

	closedID := "closed-borrower"
	closed := runtimeTestSession(closedID, workspaceID, core.SessionStateStopped)
	closedRelation := runtimeTestSubagent(closedID, core.LatchRelaySession)
	liveMust(t, store.SaveSubagentSession(&closed, &closedRelation))
	data := core.CurrentDataLayout().Root()
	_, err := store.AppendToolDetail(data, closedID, "detail", "{}")
	liveMust(t, err)

	err = parent.state.SuspendSession(liveTimeout(t, 60*time.Second), core.LatchRelaySession)
	if err == nil {
		t.Fatal("the suspend succeeded although the parent's export fails")
	}
	if !strings.Contains(errorChainText(err), "prepare_sync") {
		t.Fatalf("error = %s", errorChainText(err))
	}

	stored := liveStoredState(t)
	if !stored.Sessions.ContainsKey(closedID) {
		t.Fatal("the closed borrower was removed")
	}
	if _, err := os.Stat(filepath.Join(data, "tool-details/closed-borrower.mjtd")); err != nil {
		t.Fatalf("the closed borrower's tool details are gone: %v", err)
	}
	record := liveSession(t, &stored, core.LatchRelaySession)
	if record.State != core.SessionStateRunning {
		t.Fatalf("parent = %+v, want Running", record)
	}
	// Hard-won: 884920a1b: final sync failure suspended the independent child first.
	if liveSession(t, &stored, ownedID).State != core.SessionStateRunning {
		t.Fatalf("the independent child is %v, want Running", liveSession(t, &stored, ownedID).State)
	}
	subagent, err := store.LoadSubagent(ownedID)
	liveMust(t, err)
	if subagent == nil {
		t.Fatal("the independent child lost its relation")
	}
	if subagent.ResumeWithParent {
		t.Fatal("the independent child resumes with its parent")
	}
	if stored.Sessions.ContainsKey(workingChild) {
		t.Fatal("the working child is still a session")
	}
	if stored.Subagents.ContainsKey(workingChild) {
		t.Fatal("the working child is still a sub-agent")
	}
	// The relay accepts the notice before the daemon's projection of the
	// conversation catches up to it, so the line arrives after the suspend
	// has answered.
	liveWait(t, 30*time.Second, 5*time.Millisecond, "the conversation does not name the stopped sub-agent", func() bool {
		return strings.Contains(parent.transcript(t), "Review the docs")
	})
	liveMust(t, parent.channels.Shutdown.Shutdown(t.Context()))
}

func TestOldCheckpointWorkerUpgradeRefusalOffersWithoutCheckpoint(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "old_checkpoint_worker_upgrade_refusal_offers_without_checkpoint") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryMissing)
	err := parent.state.SuspendSessionWithConsent(liveTimeout(t, 60*time.Second), core.LatchRelaySession, core.SuspendConsent{Interrupt: true})
	if err == nil {
		t.Fatal("the suspend succeeded")
	}
	refusal, ok := core.RefusalOf(err)
	if !ok {
		t.Fatalf("old checkpoint worker refusal: %s", errorChainText(err))
	}
	if refusal.Message() != "Cannot save a checkpoint because the worker could not be upgraded for live sync. Resolve the worker upgrade failure, or pass --without-checkpoint to skip the checkpoint." {
		t.Fatalf("refusal = %q", refusal.Message())
	}
	liveMust(t, parent.channels.Shutdown.Shutdown(t.Context()))
}

func TestOldCheckpointWorkerUpgradeRefusalDuringMove(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "old_checkpoint_worker_upgrade_refusal_during_move") {
		return
	}
	installIsolatedWriter(t)
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["other"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	})
	liveMust(t, err)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryMissing)
	ctx := liveTimeout(t, 60*time.Second)
	liveMust(t, store.DeleteSession(workingChild))
	parent.state.profileCatalog.Set(profilecatalog.NewProfileCatalog(ctx))
	// The source template was removed, so this Move needs a checkpoint.
	dest := "other"
	prep, err := parent.state.PrepareMoveSession(ctx, core.MoveSelection{SessionID: core.LatchRelaySession, TargetTemplateID: &dest, Consent: core.SuspendConsent{Interrupt: true}})
	liveMust(t, err)
	outcome, err := parent.state.MoveSession(ctx, core.MoveSessionRequest{Preparation: prep, AcknowledgeInterruption: true})
	liveMust(t, err)
	// An accepted Move reports its failure chain in the outcome.
	if outcome.Outcome != "failed" || outcome.Error == nil {
		t.Fatalf("move outcome = %+v", outcome)
	}
	const want = "Cannot save a checkpoint because the worker could not be upgraded for live sync. Resolve the worker upgrade failure."
	// No sentence in the chain may send a Move to Suspend.
	if !strings.Contains(*outcome.Error, want) || strings.Contains(strings.ToLower(*outcome.Error), "suspen") || strings.Contains(*outcome.Error, "--without-checkpoint") {
		t.Fatalf("move failure = %q", *outcome.Error)
	}
	liveMust(t, parent.channels.Shutdown.Shutdown(t.Context()))
}

// Discarding the changes since a recovery copy stops the parent's sub-agents.
func TestDiscardingChangesSinceACheckpointStopsTheSubAgents(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "discarding_changes_since_a_checkpoint_stops_the_sub_agents") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryInstalled)
	before := liveStoredState(t)
	if liveSession(t, &before, core.LatchRelaySession).Checkpoint == nil {
		t.Fatal("the parent has no recovery copy")
	}
	checkpoint := *liveSession(t, &before, core.LatchRelaySession).Checkpoint

	bytes, err := os.ReadFile(checkpoint.ArchivePath)
	liveMust(t, err)
	liveMust(t, os.WriteFile(checkpoint.ArchivePath, []byte("corrupt recovery archive"), 0o666))
	_, rejected := parent.state.startSessionLifecycle(t.Context(), liveSuspendRequest(true))
	if rejected == nil {
		t.Fatal("a Discard against a corrupt recovery copy was accepted")
	}
	if !strings.Contains(errorChainText(rejected), "No verified checkpoint exists") {
		t.Fatalf("error = %s", errorChainText(rejected))
	}
	unchanged := liveStoredState(t)
	if got := liveSession(t, &unchanged, core.LatchRelaySession).State; got != core.SessionStateRunning {
		t.Fatalf("parent state = %v, want Running", got)
	}
	if !unchanged.Sessions.ContainsKey(workingChild) {
		t.Fatal("the rejected Discard stopped the working child")
	}
	liveMust(t, os.WriteFile(checkpoint.ArchivePath, bytes, 0o666))

	release := async.NewNotify()
	child, err := parent.state.startOrJoinLifecycle(t.Context(), workingChild, lifecycleKindStopSubagent,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			if err := release.Notified(ctx); err != nil {
				return nil, err
			}
			return daemonLifecycleResultDone{}, nil
		})
	liveMust(t, err)
	receipt, err := parent.state.startSessionLifecycle(liveTimeout(t, 30*time.Second), liveSuspendRequest(true))
	if err != nil {
		t.Fatalf("Discard acceptance waited for child teardown: %v", err)
	}
	accepted := liveStoredState(t)
	if got := liveSession(t, &accepted, core.LatchRelaySession).State; got != core.SessionStateClosing {
		t.Fatalf("parent state = %v, want Closing", got)
	}
	consent, err := store.LoadClosingConsent(core.LatchRelaySession)
	liveMust(t, err)
	if want := (core.SuspendConsent{WithoutCheckpoint: true}); consent == nil || !reflect.DeepEqual(*consent, want) {
		t.Fatalf("closing consent = %+v, want %+v", consent, want)
	}
	if got := liveSession(t, &accepted, core.LatchRelaySession).Checkpoint; !reflect.DeepEqual(got, &checkpoint) {
		t.Fatalf("checkpoint = %+v, want %+v", got, checkpoint)
	}
	if !accepted.Sessions.ContainsKey(workingChild) {
		t.Fatal("the working child was removed before its teardown was released")
	}
	liveWait(t, 30*time.Second, 5*time.Millisecond, "Suspend never committed to stopping the held child", func() bool {
		return withOwner(parent.state, func(owner *runtimeStateOwner) bool {
			return owner.lifecycle[core.LatchRelaySession].control.isCommitted()
		})
	})
	if err := parent.state.CancelLifecycleWithIntent(t.Context(), core.LatchRelaySession); err == nil {
		t.Fatal("a Discard committed to stopping its children was cancelled")
	}
	type waited struct {
		completion client.LifecycleCompletion
		err        error
	}
	completion := make(chan waited, 1)
	waitContext := liveTimeout(t, 60*time.Second)
	go func() {
		done, err := parent.state.waitSessionLifecycle(waitContext, receipt)
		completion <- waited{completion: done, err: err}
	}()
	// The held child keeps the Discard from finishing.
	select {
	case early := <-completion:
		t.Fatalf("the Discard finished while its child's stop was held: %+v", early)
	case <-time.After(200 * time.Millisecond):
	}
	release.NotifyOne()
	liveMust(t, liveWaitResult(t, child))
	finished := <-completion
	liveMust(t, finished.err)
	if _, done := finished.completion.(client.LifecycleCompletionDone); !done {
		t.Fatalf("completion = %#v, want Done", finished.completion)
	}

	stored := liveStoredState(t)
	if got := liveSession(t, &stored, core.LatchRelaySession).State; got != core.SessionStateStopped {
		t.Fatalf("parent state = %v, want Stopped", got)
	}
	if stored.Sessions.ContainsKey(workingChild) || stored.Subagents.ContainsKey(workingChild) {
		t.Fatal("the working child survived the Discard")
	}
	stoppedList, err := store.LoadStoppedSubagents(core.LatchRelaySession)
	liveMust(t, err)
	ids := []string{}
	for _, stopped := range stoppedList {
		ids = append(ids, stopped.ChildSessionID)
	}
	if !reflect.DeepEqual(ids, []string{workingChild}) {
		t.Fatalf("stopped sub-agents = %v, want [%s]", ids, workingChild)
	}
	liveMust(t, parent.channels.Shutdown.Shutdown(t.Context()))
}

// Hard-won: #1507: an accepted Discard failure disappeared when its observer left.
func TestAcceptedSuspendFailureIsPublishedWithoutAnObserver(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "accepted_suspend_failure_is_published_without_an_observer") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryInstalled)
	before := liveStoredState(t)
	checkpoint := *liveSession(t, &before, core.LatchRelaySession).Checkpoint
	release := async.NewNotify()
	acceptance, watch := async.NewWatch(&async.Result[struct{}]{})
	child, err := parent.state.admitPreparedLifecycle(t.Context(), workingChild, lifecycleKindStopSubagent,
		lifecycleStartRequest(liveStoppedKey(t), nil, nil), watch,
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			if err := release.Notified(ctx); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("held child teardown diagnostic")
		})
	liveMust(t, err)
	childResult := child.result.Clone()
	defer childResult.Close()
	liveDropStarted(&child)
	baseline := acceptance.ReceiverCount()
	started, err := parent.state.admitSessionLifecycle(t.Context(), liveSuspendRequest(false))
	liveMust(t, err)
	receipt, err := started.confirmAcceptance(liveTimeout(t, 30*time.Second))
	liveMust(t, err)
	acceptedState := liveStoredState(t)
	accepted := core.DeepClone(*liveSession(t, &acceptedState, core.LatchRelaySession))
	if accepted.State != core.SessionStateClosing {
		t.Fatalf("accepted state = %v, want Closing", accepted.State)
	}
	if !reflect.DeepEqual(accepted.Checkpoint, &checkpoint) {
		t.Fatalf("accepted checkpoint = %+v, want %+v", accepted.Checkpoint, checkpoint)
	}
	liveDropStarted(&started)
	liveWait(t, 30*time.Second, 5*time.Millisecond, "Suspend never joined the held child stop", func() bool {
		return acceptance.ReceiverCount() > baseline
	})
	// No initiating result or acceptance observer remains when teardown fails.
	release.NotifyOne()
	if err := liveWaitResult(t, childResult); err == nil {
		t.Fatal("the held child teardown did not fail")
	}
	var retained core.SessionRecord
	liveWait(t, 30*time.Second, 5*time.Millisecond, "Suspend failure was not persisted without an observer", func() bool {
		stored := liveStoredState(t)
		record := liveSession(t, &stored, core.LatchRelaySession)
		if _, has := record.PublicError(); has {
			retained = core.DeepClone(*record)
			return true
		}
		return false
	})
	public, _ := retained.PublicError()
	if !strings.HasPrefix(public, core.CloseFailurePrefix) {
		t.Fatalf("public error %q does not start with %q", public, core.CloseFailurePrefix)
	}
	if !strings.Contains(public, receipt.OperationID) {
		t.Fatalf("public error %q does not name operation %s", public, receipt.OperationID)
	}
	if strings.Contains(public, "held child teardown diagnostic") {
		t.Fatalf("public error %q leaks the private diagnostic", public)
	}
	if retained.State != core.SessionStateRunning {
		t.Fatalf("retained state = %v, want Running", retained.State)
	}
	if relaySealed(t, parent.relayRoot) {
		t.Fatal("the failed suspend left the relay sealed")
	}
	if !reflect.DeepEqual(retained.Checkpoint, &checkpoint) {
		t.Fatalf("retained checkpoint = %+v, want %+v", retained.Checkpoint, checkpoint)
	}
	if !reflect.DeepEqual(retained.Target, accepted.Target) {
		t.Fatalf("retained target = %+v, want %+v", retained.Target, accepted.Target)
	}
	// Stored timestamps have second precision; publication may share the ACK second.
	if retained.UpdatedAt < accepted.UpdatedAt {
		t.Fatalf("updated_at went back: %s < %s", retained.UpdatedAt, accepted.UpdatedAt)
	}
	loaded, err := controller.ControllerLoad()
	liveMust(t, err)
	if got := liveSession(t, &loaded.State, core.LatchRelaySession).LastError; !reflect.DeepEqual(got, retained.LastError) {
		t.Fatalf("loaded last_error = %v, want %v", got, retained.LastError)
	}
	outcome, err := parent.state.waitSessionLifecycle(t.Context(), receipt)
	liveMust(t, err)
	failed, isFailed := outcome.(client.LifecycleCompletionLifecycleFailed)
	if !isFailed || !strings.Contains(failed.Detail, "suspension did not finish") || strings.Contains(failed.Detail, "held child teardown diagnostic") {
		t.Fatalf("outcome = %#v, want a public suspension failure", outcome)
	}
	ownerError := withOwner(parent.state, func(owner *runtimeStateOwner) *string {
		current := owner.controller()
		return current.State.Sessions.GetShared(core.LatchRelaySession).LastError
	})
	if !reflect.DeepEqual(ownerError, retained.LastError) {
		t.Fatalf("the owner's last_error = %v, want %v", ownerError, retained.LastError)
	}
	// An accepted Restart failure is recorded once in the conversation, with
	// actionable relay guidance and without the private error chain.
	restart, err := parent.state.startOrJoinLifecycle(t.Context(), core.LatchRelaySession, lifecycleKindRestart,
		func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			reason := sessiontypes.LifecycleFailureReasonRestartCheckpoint
			rejected := &sessionruntime.RelayRejected{Err: core.RelayProtocolError{
				Code:      core.RelayErrorCodeInvalidState,
				Message:   core.PublicRefusalUncertainSteering,
				Retryable: false,
				Detail:    nil,
			}}
			withReason := &errorContext{message: reason.String(), cause: rejected, value: reason}
			return nil, &errorContext{message: "private path /secret", cause: withReason}
		})
	liveMust(t, err)
	if err := liveWaitResult(t, restart); err == nil {
		t.Fatal("the failing Restart succeeded")
	}
	var transcript string
	liveWait(t, 30*time.Second, 5*time.Millisecond, "Restart failure notice was not projected", func() bool {
		transcript = parent.transcript(t)
		return strings.Contains(transcript, core.PublicRefusalUncertainSteering)
	})
	// A notice keeps its words beside its English text, so count the lines
	// that carry the refusal rather than its occurrences in the encoding.
	materialized, err := store.LoadMaterializedSession(core.LatchRelaySession)
	liveMust(t, err)
	count := 0
	for _, item := range materialized.Transcript {
		if system, isSystem := item.Body.(core.TranscriptBodySystem); isSystem &&
			strings.Contains(system.Text, core.PublicRefusalUncertainSteering) {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the refusal appears in %d conversation lines, want 1: %s", count, transcript)
	}
	if !strings.Contains(transcript, "Restart failed: Environment kept") {
		t.Fatalf("the conversation lacks the Restart failure line: %s", transcript)
	}
	if strings.Contains(transcript, "/secret") {
		t.Fatalf("the conversation leaks the private path: %s", transcript)
	}
	liveMust(t, parent.channels.Shutdown.Shutdown(t.Context()))
}

// Hard-won: #1507: an accepted Discard had no durable teardown intent before target removal.
func TestDiscardIntentRecoversWithoutCheckpointingAndReconcilesChildren(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "discard_intent_recovers_without_checkpointing_and_reconciles_children") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryInstalled)
	handle, err := parent.channels.Control.Session(t.Context(), core.LatchRelaySession)
	liveMust(t, err)
	commandID, err := core.NewCommandID("after-selected-checkpoint")
	liveMust(t, err)
	_, err = handle.Submit(t.Context(), commandID, core.RelayCommandRecordNotice{Text: "New work after the selected recovery copy"})
	liveMust(t, err)
	record, err := store.LoadSessionRecord(core.LatchRelaySession)
	liveMust(t, err)
	if record == nil {
		t.Fatal("the parent has no record")
	}
	closing := *record
	if closing.Checkpoint == nil {
		t.Fatal("the parent has no recovery copy")
	}
	checkpoint := *closing.Checkpoint
	consent := core.SuspendConsent{WithoutCheckpoint: true}
	closing.State = core.SessionStateClosing
	liveMust(t, store.SaveSuspensionIntent(&closing, nil, &consent))
	durable, err := controller.ControllerLoad()
	liveMust(t, err)
	if got := liveSession(t, &durable.State, core.LatchRelaySession).State; got != core.SessionStateClosing {
		t.Fatalf("durable state = %v, want Closing", got)
	}
	stored, err := store.LoadClosingConsent(core.LatchRelaySession)
	liveMust(t, err)
	if stored == nil || !reflect.DeepEqual(*stored, consent) {
		t.Fatalf("closing consent = %+v, want %+v", stored, consent)
	}
	interrupted := false
	for _, id := range InterruptedSuspendSessionIDs(&durable) {
		interrupted = interrupted || id == core.LatchRelaySession
	}
	if !interrupted {
		t.Fatal("the accepted Discard is not an interrupted suspend")
	}
	if !durable.State.Sessions.ContainsKey(workingChild) {
		t.Fatal("the working child is not in the durable state")
	}
	recovery := parent.channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(parent.channels.Control, recovery)
	restarted := runtimeStateNewWithControllerLoader(parent.channels.Control, durable, recovery, upgrades.Observer(), nil, controller.ControllerLoad)
	_, recoveryErr := restarted.recoverSuspension(liveTimeout(t, 60*time.Second), core.LatchRelaySession, nil)
	liveMust(t, recoveryErr)
	restoredState := liveStoredState(t)
	restored := liveSession(t, &restoredState, core.LatchRelaySession)
	if restored.State != core.SessionStateStopped {
		t.Fatalf("restored state = %v, want Stopped", restored.State)
	}
	if !reflect.DeepEqual(restored.Checkpoint, &checkpoint) {
		t.Fatalf("restored checkpoint = %+v, want %+v", restored.Checkpoint, checkpoint)
	}
	if restored.Target != nil {
		t.Fatalf("restored target = %+v, want none", restored.Target)
	}
	if restoredState.Sessions.ContainsKey(workingChild) || restoredState.Subagents.ContainsKey(workingChild) {
		t.Fatal("the working child survived the recovery")
	}
	stoppedList, err := store.LoadStoppedSubagents(core.LatchRelaySession)
	liveMust(t, err)
	if len(stoppedList) != 1 {
		t.Fatalf("stopped sub-agents = %+v, want one", stoppedList)
	}
	liveMust(t, parent.channels.Shutdown.Shutdown(t.Context()))
}

// When a suspend fails with sub-agents already stopped and the parent still
// live, the parent is told at once: the relay holds the note for its next
// prompt and the conversation has the line, instead of both waiting for a
// later resume.
//
// Hard-won: d705260d: the failed-suspend path did not tell a live parent which children had stopped.
func TestAFailedSuspendTellsALiveParentAtOnceWhichSubAgentsWereStopped(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "a_failed_suspend_tells_a_live_parent_at_once_which_sub_agents_were_stopped") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryMissing)
	// What a stop that failed partway leaves behind: a child already gone.
	task := "Fix the off-by-one in the parser."
	liveMust(t, store.RecordStoppedSubagents(core.LatchRelaySession, []core.StoppedSubagent{{
		ChildSessionID: "44444444444444444444444444444444",
		Title:          "Fix the parser",
		Task:           &task,
		HandedBack:     false,
	}}))

	if err := parent.state.SuspendSession(liveTimeout(t, 60*time.Second), core.LatchRelaySession); err == nil {
		t.Fatal("the suspend succeeded although the parent's export fails")
	}

	relayState := parent.relayState(t)
	if !strings.Contains(relayState, "<mj-stopped-subagents>") || !strings.Contains(relayState, "Fix the parser") {
		t.Fatalf("the relay holds no note about the stopped sub-agents: %s", relayState)
	}
	// The projection catches up to the accepted notice after the suspend
	// has answered.
	liveWait(t, 30*time.Second, 5*time.Millisecond, "the conversation lacks the stopped-sub-agents line", func() bool {
		return strings.Contains(parent.transcript(t),
			"Suspend stopped 2 working sub-agents: \\\"Fix the parser\\\", \\\"Review the docs\\\".")
	})
	remaining, err := store.LoadStoppedSubagents(core.LatchRelaySession)
	liveMust(t, err)
	if len(remaining) != 0 {
		t.Fatalf("stopped sub-agents = %+v, want none once the parent was told", remaining)
	}
	liveMust(t, parent.channels.Shutdown.Shutdown(t.Context()))
}

// R15-2: while a parent's suspend stopped a child, the child's row and
// header said "Destroying", and the dialog and the docs said "stopped".
// The child's own operation is a stop, which surfaces show as "Stopping",
// and it cannot be cancelled apart from the suspend that owns it.
//
// Hard-won: 6bfe27a7: a child stopped by parent suspend appeared as Destroying and cancellable.
func TestASubAgentItsParentsSuspendStopsIsShownStoppingNotDestroying(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_SUSPEND_SHOWS_STOPPING"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Parent suspension")
	liveMust(t, err)
	root := liveTestDirectory(t)
	parentID := "0123456789abcdef0123456789abcdef"
	// A parent with nothing to checkpoint yet, so its suspend settles
	// without a worker to talk to.
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateProvisioning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
	liveMust(t, store.SaveSession(&parent))
	working := runtimeTestSession(workingChild, workspace.ID, core.SessionStateRunning)
	working.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, workingChild)}
	relation := runtimeTestSubagent(workingChild, parentID)
	liveMust(t, store.SaveSubagentSession(&working, &relation))

	state, recovery, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	// A recovery copy in flight holds the child's stop at its start, where
	// the operation is already visible.
	recoveryAttempt, refusal := recovery.TryStart(workingChild, core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatalf("the recovery gate refused the copy: %v", refusal)
	}
	suspended := make(chan error, 1)
	suspendContext := liveTimeout(t, 60*time.Second)
	go func() { suspended <- state.SuspendSession(suspendContext, parentID) }()
	var stopping wiretypes.RuntimeLifecycleView
	liveWait(t, 30*time.Second, 10*time.Millisecond, "the child's stop never became visible", func() bool {
		for _, view := range state.ActiveLifecycles() {
			if view.SessionID == workingChild {
				stopping = view
				return true
			}
		}
		return false
	})
	recoveryAttempt.Release()

	if string(stopping.Kind) != "stop_subagent" {
		t.Fatalf("kind = %q, want %q: %+v", stopping.Kind, "stop_subagent", stopping)
	}
	if stopping.Cancellable {
		t.Fatalf("the child's stop is cancellable: %+v", stopping)
	}
	select {
	case err := <-suspended:
		liveMust(t, err)
	case <-time.After(60 * time.Second):
		t.Fatal("the parent's suspend never finished")
	}
	if liveStoredState(t).Sessions.ContainsKey(workingChild) {
		t.Fatal("the stopped child is still a session")
	}
	recovery.Close()
}

func TestSuspendingAParentStopsSubAgentsConcurrentlyBeforeFinishingParentClose(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_SUSPEND_CONCURRENT_SUBAGENTS"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Concurrent sub-agent stop")
	liveMust(t, err)
	root := liveTestDirectory(t)
	parentID := "0123456789abcdef0123456789abcdef"
	childA := "44444444444444444444444444444444"
	childB := "55555555555555555555555555555555"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateProvisioning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
	liveMust(t, store.SaveSession(&parent))
	for _, childID := range []string{childA, childB} {
		working := runtimeTestSession(childID, workspace.ID, core.SessionStateRunning)
		working.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, childID)}
		relation := runtimeTestSubagent(childID, parentID)
		liveMust(t, store.SaveSubagentSession(&working, &relation))
	}

	state, recovery, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	attemptA, refusal := recovery.TryStart(childA, core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatalf("the recovery gate refused the copy of %s: %v", childA, refusal)
	}
	attemptB, refusal := recovery.TryStart(childB, core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatalf("the recovery gate refused the copy of %s: %v", childB, refusal)
	}

	suspended := make(chan error, 1)
	suspendContext := liveTimeout(t, 120*time.Second)
	go func() { suspended <- state.SuspendSession(suspendContext, parentID) }()

	// Both children must enter StopSubagent concurrently while each is held.
	liveWait(t, 30*time.Second, 10*time.Millisecond, "both sub-agent stops must be in flight concurrently", func() bool {
		hasA, hasB := false, false
		for _, view := range state.ActiveLifecycles() {
			hasA = hasA || view.SessionID == childA
			hasB = hasB || view.SessionID == childB
		}
		return hasA && hasB
	})

	attemptA.Release()
	liveWait(t, 30*time.Second, 10*time.Millisecond, "first child stop should settle while sibling is still held", func() bool {
		return !liveStoredState(t).Sessions.ContainsKey(childA)
	})

	// Parent suspend must not complete while child_b is still in flight.
	select {
	case err := <-suspended:
		t.Fatalf("parent suspend must wait for every in-flight sub-agent stop: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	midway := liveStoredState(t)
	if liveSession(t, &midway, parentID).State == core.SessionStateStopped {
		t.Fatal("the parent stopped while a child's stop was held")
	}

	attemptB.Release()
	select {
	case err := <-suspended:
		liveMust(t, err)
	case <-time.After(60 * time.Second):
		t.Fatal("the parent's suspend never finished")
	}
	stored := liveStoredState(t)
	if got := liveSession(t, &stored, parentID).State; got != core.SessionStateStopped {
		t.Fatalf("parent state = %v, want Stopped", got)
	}
	if stored.Sessions.ContainsKey(childB) {
		t.Fatal("the second child is still a session")
	}
	recovery.Close()
}

// Hard-won: #1765: queued worker prompts must prevent a destructive suspend.
func TestCloseRefusesWorkerPromptWithoutHoldingBarrier(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "close_refuses_worker_prompt_without_holding_barrier") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryInstalled)
	handle, err := parent.channels.Control.WaitForSession(t.Context(), core.LatchRelaySession, 5*time.Second)
	liveMust(t, err)
	_, err = handle.Submit(t.Context(), "queued-before-suspend", core.RelayCommandPrompt{
		Prompt: []acpschema.ContentBlock{{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: "still queued"}}},
	})
	liveMust(t, err)
	err = parent.state.SuspendSessionWithConsent(liveTimeout(t, 60*time.Second), core.LatchRelaySession, core.SuspendConsent{})
	if err == nil {
		t.Fatal("the suspend succeeded with a prompt queued")
	}
	message := errorChainText(err)
	if !strings.Contains(message, "queued prompt") && !strings.Contains(message, "prompt is active") {
		t.Fatalf("error = %s", message)
	}
	got, present, err := store.LoadSessionState(core.LatchRelaySession)
	liveMust(t, err)
	if !present || got != core.SessionStateRunning {
		t.Fatalf("session state = %v (present %v), want Running", got, present)
	}
	liveMust(t, handle.SyncNow(t.Context()))
	snapshot := handle.CurrentView().Snapshot
	if snapshot == nil {
		t.Fatal("the session has no snapshot")
	}
	if snapshot.Operational.Get().CheckpointBarrier != nil {
		t.Fatal("the refused suspend left a checkpoint barrier held")
	}
	liveMust(t, parent.channels.Shutdown.Shutdown(t.Context()))
}

// Hard-won: #1765: a legacy worker cannot provide atomic suspend admission.
func TestCloseRefusesLegacyWorkerWithoutDisconnectingIt(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedLiveParentTest(t, "close_refuses_legacy_worker_without_disconnecting_it") {
		return
	}
	installIsolatedWriter(t)
	parent := liveParentWithAWorkingSubAgent(t, parentRecoveryInstalled)
	err := parent.state.SuspendSessionWithConsent(liveTimeout(t, 60*time.Second), core.LatchRelaySession, core.SuspendConsent{})
	if err == nil {
		t.Fatal("the suspend succeeded against a legacy worker")
	}
	if !strings.Contains(errorChainText(err), "worker predates atomic suspend refusal") {
		t.Fatalf("error = %s", errorChainText(err))
	}
	got, present, err := store.LoadSessionState(core.LatchRelaySession)
	liveMust(t, err)
	if !present || got != core.SessionStateRunning {
		t.Fatalf("session state = %v (present %v), want Running", got, present)
	}
	if relaySealed(t, parent.relayRoot) {
		t.Fatal("the refused suspend sealed the relay")
	}
	handle, err := parent.channels.Control.WaitForSession(t.Context(), core.LatchRelaySession, 5*time.Second)
	liveMust(t, err)
	liveMust(t, handle.SyncNow(t.Context()))
	liveMust(t, parent.channels.Shutdown.Shutdown(t.Context()))
}
