// Port of the child-close tests of mj-daemon/src/daemon/tests.rs (dmn-t, slice
// D8): `exercise_child_close_with_a_nested_workspace` and the three tests that
// call it (13000-13033), `child_close_yields_handoff_and_replays_its_durable_request_with_the_final_journal`
// (13033), and `unreachable_child_keeps_its_private_journal_until_worker_death_is_proven`
// (13560). The two tests that need a built worker are in
// daemon_tests_child_close_worker_test.go.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// childCloseWait polls until done reports true, and fails the test after the
// bound: Rust's `tokio::time::timeout(.., loop { .. }).await.expect(what)`.
func childCloseWait(t *testing.T, bound time.Duration, interval time.Duration, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(interval)
	}
}

// childCloseResult runs work on a goroutine and delivers its error on the
// returned channel, which the test joins with childCloseJoin.
func childCloseResult(work func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- work() }()
	return done
}

// childCloseJoin waits for a result of childCloseResult, and fails the test
// after the bound.
func childCloseJoin(t *testing.T, done <-chan error, bound time.Duration, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(bound):
		t.Fatalf("%s did not finish within %v", what, bound)
		panic("unreachable")
	}
}

// childCloseWithExtension is `Path::with_extension` for a path without one.
func childCloseWithExtension(path string, extension string) string {
	return path + "." + extension
}

// exerciseChildCloseWithANestedWorkspace is
// `exercise_child_close_with_a_nested_workspace`.
func exerciseChildCloseWithANestedWorkspace(t *testing.T, cancelBeforeCommit bool, failedReviewer bool) {
	t.Helper()
	ctx := t.Context()
	installIsolatedWriter(t)
	repository := controller.CommittedRepository(t)
	nested := ".mj/csharp-parity/bin-src"
	store.TestGit(repository, []string{"worktree", "add", "--detach", nested, "HEAD"})
	scratchFile := filepath.Join(repository, nested, "unfinished.txt")
	parkedMust(t, os.WriteFile(scratchFile, []byte("scratch work must survive child close"), 0o666))
	root := t.TempDir()
	relayRoot := filepath.Join(root, "relay")
	seedLiveSession(t, root, relayRoot)
	conversation := strings.Repeat("child conversation ", 8192)
	relay, err := worker.DurableRelayOpen(relayRoot, core.LatchRelaySession, "1.0.0")
	parkedMust(t, err)
	_, err = relay.RecordObservation(core.RelayObservationWarning{Message: conversation})
	parkedMust(t, err)
	// Rust's end of the block drops the relay.
	relay.Shutdown()
	workspace, err := store.CreateWorkspace("Child close ownership")
	parkedMust(t, err)
	parentID := "0123456789abcdef0123456789abcdef"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parentProject := repository
	parent.ProjectDirectory = &parentProject
	parentRoot := filepath.Join(root, parentID)
	parkedMust(t, os.MkdirAll(parentRoot, 0o777))
	parkedMust(t, os.WriteFile(filepath.Join(parentRoot, "private"), []byte("parent worker"), 0o666))
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: parentRoot}
	parkedMust(t, store.SaveSession(&parent))
	workerRoot := filepath.Join(root, core.LatchRelaySession)
	parkedMust(t, os.MkdirAll(workerRoot, 0o777))
	parkedMust(t, os.WriteFile(filepath.Join(workerRoot, "private"), []byte("child worker"), 0o666))
	child := runtimeTestSession(core.LatchRelaySession, workspace.ID, core.SessionStateRunning)
	relation := runtimeTestSubagent(core.LatchRelaySession, parentID)
	if failedReviewer {
		child.State = core.SessionStateError
		relation.Kind = core.SubagentKindReviewer
	}
	childProject := *parent.ProjectDirectory
	child.ProjectDirectory = &childProject
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	parkedMust(t, store.SaveSubagentSession(&child, &relation))
	profile := targets.LocalNestedProfileRoot(core.LatchRelaySession)
	parkedMust(t, os.MkdirAll(profile, 0o777))
	detailData := core.CurrentDataLayout().Root()
	detailBody := core.TranscriptBodySystem{Text: "spilled child detail"}
	encodedDetail, err := core.SerdeJSON(detailBody)
	parkedMust(t, err)
	frame, err := store.AppendToolDetail(detailData, core.LatchRelaySession, "detail", string(encodedDetail))
	parkedMust(t, err)
	reports := filepath.Join(repository, ".mj/agents", core.LatchRelaySession)
	parkedMust(t, os.MkdirAll(reports, 0o777))
	parkedMust(t, os.WriteFile(filepath.Join(reports, "result.txt"), []byte("child report"), 0o666))
	parkedMust(t, store.RecordSubagentReportDir(core.LatchRelaySession, reports))
	if failedReviewer {
		driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{
			Task:         "review the changes",
			UserMessages: []core.UserMessage{},
			Declined:     []core.ReviewOverride{},
			Brief:        nil,
		}, "failed-start", 1)
		driver.DeltaCaptured([]core.RepoDelta{{
			Root:         repository,
			CurrentTree:  "unreviewed",
			Patch:        "+unfinished",
			ChangedLines: 1,
		}})
		childID := core.LatchRelaySession
		driver.RoleFailed("reviewer-1", &childID, l10n.Msg("startup failed"))
		parkedMust(t, store.SaveTurnReviewState(parentID, &core.TurnReviewState{
			OpenReviews: []core.OpenReview{{
				ActiveGroup: &core.ActiveReviewGroup{
					BriefWriter: nil,
					Driver:      driver.Snapshot(),
					Reviewers:   []core.ResolvedReviewSettings{{}},
					Registrations: []core.ReviewerRegistration{{
						Role:           "reviewer-1",
						RequestKey:     relation.RequestKey,
						ChildSessionID: &childID,
					}},
				},
			}},
		}))
		_, err := store.BeginContainerUpgrade(parentID, "upgrade-after-failed-review", new(atomic.Bool),
			targets.ContainerUpgradeTestPlan(parentID), nil)
		parkedMust(t, err)
		commit, err := store.TryCommitContainerUpgrade(parentID, "upgrade-after-failed-review", nil)
		parkedMust(t, err)
		want := fmt.Sprintf("reviewer session %s (Error)", core.LatchRelaySession)
		waiting, ok := commit.(store.ContainerUpgradeCommitWaiting)
		if !ok || len(waiting.Value) != 1 || waiting.Value[0].English() != want {
			t.Fatalf("an Error reviewer with a retained target still blocks replacement: commit = %+v, want %+v", commit, want)
		}
	}
	channels, state := serveLiveSession(t, relayRoot, !cancelBeforeCommit)
	if failedReviewer {
		if !state.reviewerRuntime.Set(state) {
			t.Fatal("the reviewer runtime was already installed")
		}
	}
	if cancelBeforeCommit {
		closing := childCloseResult(func() error {
			return state.SuspendSessionWithConsent(ctx, core.LatchRelaySession, core.SuspendConsent{Interrupt: true})
		})
		hold, ok := os.LookupEnv(core.LatchRelayHoldPath)
		if !ok {
			t.Fatalf("%s is not set", core.LatchRelayHoldPath)
		}
		childCloseWait(t, 30*time.Second, 10*time.Millisecond, "the child close did not reach its barrier", func() bool {
			return parkedFileExists(childCloseWithExtension(hold, "reached"))
		})
		parkedMust(t, state.CancelLifecycleWithIntent(ctx, core.LatchRelaySession))
		parkedMust(t, os.WriteFile(childCloseWithExtension(hold, "release"), []byte("go"), 0o666))
		err := childCloseJoin(t, closing, 30*time.Second, "the cancelled child close")
		if err == nil {
			t.Fatal("the cancelled child close succeeded")
		}
		if !strings.Contains(errorChainText(err), "cancelled") {
			t.Fatalf("%s", errorChainText(err))
		}
		stored := parkedLoadState(t)
		if got := parkedStored(t, &stored, core.LatchRelaySession).State; got != core.SessionStateRunning {
			t.Fatalf("child state = %v, want Running", got)
		}
		if !parkedFileExists(filepath.Join(workerRoot, "private")) {
			t.Fatal("the cancelled close removed the child's worker root")
		}
	}
	if failedReviewer {
		childCloseWait(t, 60*time.Second, 20*time.Millisecond, "startup destroys a failed reviewer without any manual suspension", func() bool {
			// A failed reviewer is destroyed once its role has failed.
			record, err := store.LoadSessionRecord(core.LatchRelaySession)
			parkedMust(t, err)
			return record == nil
		})
		commit, err := store.TryCommitContainerUpgrade(parentID, "upgrade-after-failed-review", nil)
		parkedMust(t, err)
		if !commit.IsCommitted() {
			t.Fatalf("the container upgrade is not committed: %+v", commit)
		}
		reviews, err := store.TurnReviewState(parentID)
		parkedMust(t, err)
		if len(reviews.PushFindings) != 0 {
			t.Fatalf("push findings = %+v, want none", reviews.PushFindings)
		}
		parkedMust(t, state.ReviewHost().Shutdown(ctx))
		// The reviewer row disappears before its destroy lifecycle returns.
		// Join that owner before shutting down the manager and store.
		parkedMust(t, state.cancelAndWaitLifecycles(ctx))
	} else {
		foreground := state.sessionGate().Reserve(core.LatchRelaySession)
		closeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- state.CloseSubagentRequest(closeCtx, core.LatchRelaySession, parentID, "close-child")
		}()
		registered := time.Now().Add(10 * time.Second)
		for !state.CloseIsRequested(core.LatchRelaySession) {
			if time.Now().After(registered) {
				t.Fatal("the close was never registered")
			}
			time.Sleep(time.Millisecond)
		}
		if current, found, err := store.LoadSessionState(core.LatchRelaySession); err != nil || !found || current != core.SessionStateRunning {
			t.Fatalf("stored state = %v (found %v, err %v), want Running", current, found, err)
		}
		kind, held := state.sessionGate().CloseKind(core.LatchRelaySession)
		if !held || kind != core.CloseKindClose {
			t.Fatalf("gate close = %v (held %v), want Close", kind, held)
		}
		if !core.SubmissionFence(core.RecipientDispositionLive, &kind, core.RelayCommandClearContext{}).Refuse {
			t.Fatal("a live child under a close takes no command")
		}
		foreground.Release()
		parkedMust(t, <-closeDone)
		if _, held := state.sessionGate().CloseKind(core.LatchRelaySession); held {
			t.Fatal("the completed close still holds the gate")
		}
	}
	parkedMust(t, channels.Shutdown.Shutdown(ctx))
	stored := parkedLoadState(t)
	if !failedReviewer {
		closed := parkedStored(t, &stored, core.LatchRelaySession)
		if closed.State != core.SessionStateStopped {
			t.Fatalf("child state = %v, want Stopped", closed.State)
		}
		if closed.Target != nil || closed.Checkpoint != nil {
			t.Fatalf("the closed child kept target %+v or checkpoint %+v", closed.Target, closed.Checkpoint)
		}
		if parkedFileExists(workerRoot) {
			t.Fatal("the child's worker root survived the close")
		}
		if parkedFileExists(profile) {
			t.Fatal("the child's profile root survived the close")
		}
		spilled, err := store.ReadToolDetail(detailData, core.LatchRelaySession, "detail", frame.Offset, frame.Len)
		parkedMust(t, err)
		if !reflect.DeepEqual(spilled, core.TranscriptBody(detailBody)) {
			t.Fatalf("spilled detail = %+v, want %+v", spilled, detailBody)
		}
	}
	if !reflect.DeepEqual(*parkedStored(t, &stored, parentID), parent) {
		t.Fatalf("parent = %+v, want %+v", *parkedStored(t, &stored, parentID), parent)
	}
	assertFileText := func(path string, want string) {
		t.Helper()
		got, err := os.ReadFile(path)
		parkedMust(t, err)
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", path, got, want)
		}
	}
	assertFileText(filepath.Join(parentRoot, "private"), "parent worker")
	assertFileText(scratchFile, "scratch work must survive child close")
	assertFileText(filepath.Join(reports, "result.txt"), "child report")
	if failedReviewer {
		if stored.Subagents.ContainsKey(core.LatchRelaySession) {
			t.Fatal("the failed reviewer's relation survived")
		}
		return
	}
	history, err := store.LoadMaterializedSession(core.LatchRelaySession)
	parkedMust(t, err)
	if history == nil {
		t.Fatal("the closed child has no materialized session")
	}
	encoded, err := core.SerdeJSON(history)
	parkedMust(t, err)
	if !strings.Contains(string(encoded), conversation) {
		t.Fatal("the closed child's history lost its conversation")
	}
	if _, closed := history.Execution.(core.MaterializedExecutionStateClosed); !closed {
		t.Fatalf("execution = %+v, want Closed", history.Execution)
	}
	if !stored.Subagents.ContainsKey(core.LatchRelaySession) {
		t.Fatal("the closed child's relation was removed")
	}
}

// Hard-won: #1384: closing a live child exported unrelated nested worktrees in its parent's workspace.
func TestChildClosePreservesHistoryAndReportsWithoutExportingTheWorkspace(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inHeldCloseChild(t, "unused") {
		return
	}
	exerciseChildCloseWithANestedWorkspace(t, false, false)
}

func TestChildCloseCancelBeforeCommitLeavesItRunningAndAllowsAFreshClose(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inHeldCloseChild(t, "begin_checkpoint") {
		return
	}
	exerciseChildCloseWithANestedWorkspace(t, true, false)
}

// Hard-won: #1448: failed reviewer starts left borrowed targets blocking parent replacement.
func TestFailedReviewerRecoveryReleasesParentUpgradeAfterSavingItsJournal(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inHeldCloseChild(t, "unused") {
		return
	}
	exerciseChildCloseWithANestedWorkspace(t, false, true)
}

// Hard-won: 413864386: a child close held daemon handoff for a nonanswering worker's five-minute hello.
func TestChildCloseYieldsHandoffAndReplaysItsDurableRequestWithTheFinalJournal(t *testing.T) {
	skipLocalBareOnWindows(t)
	const (
		phaseKey = "MJ_TEST_CHILD_CLOSE_HANDOFF_PHASE"
		rootKey  = "MJ_TEST_CHILD_CLOSE_HANDOFF_ROOT"
	)
	phase, isChild := os.LookupEnv(phaseKey)
	if !isChild {
		directory := t.TempDir()
		for _, phase := range []string{"blocked", "recovery"} {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
				Env(phaseKey, phase).
				Env(rootKey, directory).
				Env(core.LatchRelayHoldCommand, "begin_checkpoint").
				Env(core.LatchRelayHoldPath, filepath.Join(directory, "recovery-hold")).
				Env(core.LatchRelayJournalsBeforeClose, core.LateHarnessNotification).
				Env("MJ_INSTANCE", "child-close-handoff").
				IsolatedStore(directory))
		}
		return
	}
	ctx := t.Context()
	installIsolatedWriter(t)
	root := os.Getenv(rootKey)
	workerRoot := filepath.Join(root, core.LatchRelaySession)
	parentID := "0123456789abcdef0123456789abcdef"
	finalOutput := strings.Repeat("journal output retained across daemon handoff ", 4096)
	request := core.SubagentToolRequest{
		RequestID:            "same-child-close-across-handoff",
		OriginatingCommandID: nil,
		CreatedAtMs:          1234,
		Action:               core.SubagentToolActionCloseAgent{ChildSessionID: core.LatchRelaySession},
	}
	if phase == "blocked" {
		seedLiveSession(t, root, workerRoot)
		journal, err := worker.DurableRelayOpen(workerRoot, core.LatchRelaySession, "1.0.0")
		parkedMust(t, err)
		_, err = journal.RecordObservation(core.RelayObservationWarning{Message: finalOutput})
		parkedMust(t, err)
		journal.Shutdown()
		workspace, err := store.CreateWorkspace("Child close handoff")
		parkedMust(t, err)
		parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
		parkedMust(t, store.SaveSession(&parent))
		child := runtimeTestSession(core.LatchRelaySession, workspace.ID, core.SessionStateRunning)
		child.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
		relation := runtimeTestSubagent(core.LatchRelaySession, parentID)
		parkedMust(t, store.SaveSubagentSession(&child, &relation))
		channels, err := sessionruntime.SpawnSessionManager(ctx)
		parkedMust(t, err)
		t.Cleanup(channels.Shutdown.Close)
		parkedMust(t, channels.Targets.Send([]sessiontypes.RelaySessionTarget{{
			SessionID:      core.LatchRelaySession,
			Spec:           core.NewCommandSpec("sleep", []string{"600"}),
			WorkerRecovery: nil,
			ProjectMemory:  nil,
		}}))
		recovery := channels.Control.SessionGate
		upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, recovery)
		loaded, err := controller.ControllerLoad()
		parkedMust(t, err)
		state := runtimeStateNewWithControllerLoader(channels.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)
		backendValue := NewApiBackend(channels.Control.Client(), func(id string) (core.SessionState, bool) {
			return state.SessionState(id)
		}, delegationExports{state})
		backend := &backendValue
		pendingCtx, abort := context.WithCancel(ctx)
		defer abort()
		pending := childCloseResult(func() error {
			_, err := backend.executeSubagentToolDurableWithPeer(pendingCtx, parentID, request, core.PeerEvidenceFromMailbox(false), nil)
			return err
		})
		childCloseWait(t, 10*time.Second, 10*time.Millisecond, "the durable child close must release upgrade admission", func() bool {
			// Private worker preparation also yields. Interrupt the relay
			// wait only after this close has actually committed.
			session, err := store.LoadSessionRecord(core.LatchRelaySession)
			parkedMust(t, err)
			yielded := session != nil && session.State == core.SessionStateClosing && withOwner(state, func(owner *runtimeStateOwner) bool {
				active, ok := owner.lifecycle[core.LatchRelaySession]
				if !ok || !active.isRunning() {
					return false
				}
				slot := active.upgradeWork.Lock()
				defer active.upgradeWork.Unlock()
				return *slot == nil
			})
			if yielded {
				return true
			}
			select {
			case err := <-pending:
				t.Fatalf("the unavailable worker must still be waiting: %v", err)
			default:
			}
			return false
		})
		if !core.UpgradeGate().TryClose() {
			t.Fatalf("the upgrade gate is held by %v", core.UpgradeActiveLabels())
		}
		// The daemon stops delegation delivery before interrupting lifecycles.
		abort()
		if err := childCloseJoin(t, pending, 30*time.Second, "the aborted durable child close"); !errors.Is(err, context.Canceled) {
			t.Fatalf("the aborted durable child close ended with %v, want a cancellation", err)
		}
		interruptCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := state.cancelAndWaitLifecycles(interruptCtx); err != nil {
			t.Fatalf("shutdown must interrupt the pending relay lease: %s", errorChainText(err))
		}
		parkedMust(t, channels.Shutdown.Shutdown(ctx))
		stored := parkedLoadState(t)
		closing := parkedStored(t, &stored, core.LatchRelaySession)
		if closing.State != core.SessionStateClosing {
			t.Fatalf("child state = %v, want Closing", closing.State)
		}
		if !reflect.DeepEqual(closing.Target, child.Target) {
			t.Fatalf("child target = %+v, want %+v", closing.Target, child.Target)
		}
		if _, public := closing.PublicError(); public {
			t.Fatal("handoff is not a failed close")
		}
		if !parkedFileExists(workerRoot) {
			t.Fatal("the final journal must survive handoff")
		}
		prepared, result, err := store.LoadDelegation(parentID, "same-child-close-across-handoff")
		parkedMust(t, err)
		if prepared == nil {
			t.Fatal("the durable close request has no stored effect")
		}
		if result != nil {
			t.Fatalf("the interrupted close stored a result: %+v", result)
		}
		return
	}

	controllerValue, err := controller.ControllerLoad()
	parkedMust(t, err)
	if !slices.Contains(InterruptedSuspendSessionIDs(&controllerValue), core.LatchRelaySession) {
		t.Fatal("the interrupted close is not among the interrupted suspends")
	}
	channels, state := serveLiveSession(t, workerRoot, false)
	// Startup recovery and replay can arrive in either order. The
	// lifecycle owner must coalesce the unkeyed recovery and keyed replay.
	recovering := childCloseResult(func() error {
		return state.SuspendSessionWithConsent(ctx, core.LatchRelaySession, core.SuspendConsent{Interrupt: true})
	})
	hold := filepath.Join(root, "recovery-hold")
	childCloseWait(t, 10*time.Second, 10*time.Millisecond, "recovery must reach the worker barrier", func() bool {
		return parkedFileExists(childCloseWithExtension(hold, "reached"))
	})
	backendValue := NewApiBackend(channels.Control.Client(), func(id string) (core.SessionState, bool) {
		return state.SessionState(id)
	}, delegationExports{state})
	backend := &backendValue
	type replayed struct {
		result delegationResult
		err    error
	}
	replaying := make(chan replayed, 1)
	go func() {
		result, err := backend.executeSubagentToolDurableWithPeer(ctx, parentID, request, core.PeerEvidenceFromMailbox(false), nil)
		replaying <- replayed{result, err}
	}()
	time.Sleep(100 * time.Millisecond)
	select {
	case early := <-replaying:
		t.Fatalf("replay must join recovery rather than refuse it: %+v", early)
	default:
	}
	parkedMust(t, os.WriteFile(childCloseWithExtension(hold, "release"), []byte("go"), 0o666))
	var closed replayed
	select {
	case closed = <-replaying:
	case <-time.After(30 * time.Second):
		t.Fatal("the replayed close did not finish within 30 seconds")
	}
	parkedMust(t, closed.err)
	parkedMust(t, childCloseJoin(t, recovering, 30*time.Second, "the recovery"))
	if closed.result.result.IsError {
		t.Fatalf("%s", closed.result.result.Message)
	}
	repeated, err := backend.executeSubagentToolDurableWithPeer(ctx, parentID, request, core.PeerEvidenceFromMailbox(false), nil)
	parkedMust(t, err)
	if !reflect.DeepEqual(closed.result.result, repeated.result) {
		t.Fatalf("repeated result = %+v, want %+v", repeated.result, closed.result.result)
	}
	parkedMust(t, channels.Shutdown.Shutdown(ctx))
	stored := parkedLoadState(t)
	if got := parkedStored(t, &stored, core.LatchRelaySession).State; got != core.SessionStateStopped {
		t.Fatalf("child state = %v, want Stopped", got)
	}
	if parkedFileExists(workerRoot) {
		t.Fatal("the worker root survived the close")
	}
	history, err := store.LoadMaterializedSession(core.LatchRelaySession)
	parkedMust(t, err)
	if history == nil {
		t.Fatal("the closed child has no materialized session")
	}
	encoded, err := core.SerdeJSON(history)
	parkedMust(t, err)
	if !strings.Contains(string(encoded), finalOutput) {
		t.Fatal("the closed child's history lost its final output")
	}
}

// childCloseAliveWorker is `AliveWorker`: an executor whose worker root exists
// (its journal is there) and whose worker daemon answers `alive`, but which
// cannot be reached.
type childCloseAliveWorker struct {
	core.CommandExecutorDefaults
}

// Rust: `CommandExecutor::pause_deadline`.
func (childCloseAliveWorker) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (a childCloseAliveWorker) CancellationRequestedWithoutDeadline() bool {
	return a.CancellationRequested()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (a childCloseAliveWorker) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return a.Execute(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (a childCloseAliveWorker) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return a.ExecuteWithStdin(command, input)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup`.
func (a childCloseAliveWorker) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return a.Execute(command)
}

// Rust: the trait default of `CommandExecutor::execute_cleanup_with_timeout`.
func (a childCloseAliveWorker) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return a.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::execute`.
func (childCloseAliveWorker) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	// The root exists (its journal is there); only the worker is unreachable.
	var stdout []byte
	switch command.Purpose {
	case "probe Mjolnir worker root":
		stdout = []byte("recoverable\n")
	case "probe Mjolnir worker daemon liveness":
		stdout = []byte("alive\n")
	default:
		panic(fmt.Sprintf("unexpected command: %s", command.Purpose))
	}
	return core.CommandOutput{Status: 0, Stdout: stdout, Stderr: nil}, nil
}

// Hard-won: #1444: an unreachable Closing child could lose its final journal when cleanup skipped relay recovery.
func TestUnreachableChildKeepsItsPrivateJournalUntilWorkerDeathIsProven(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inHeldCloseChild(t, "unused") {
		return
	}
	ctx := t.Context()
	installIsolatedWriter(t)
	root := t.TempDir()
	childRoot := filepath.Join(root, core.LatchRelaySession)
	seedLiveSession(t, root, childRoot)
	core.InstallScriptOnlyFake(childRoot, "hel", "#!/bin/sh\n[ \"$2\" = stop ] && exit 0\nexit 1\n")
	lastEvent := strings.Repeat("journal-only child output ", 4096)
	journal, err := worker.DurableRelayOpen(childRoot, core.LatchRelaySession, "1.0.0")
	parkedMust(t, err)
	_, err = journal.RecordObservation(core.RelayObservationWarning{Message: lastEvent})
	parkedMust(t, err)
	journal.Shutdown()

	workspace, err := store.CreateWorkspace("Dead child close")
	parkedMust(t, err)
	parentID := "0123456789abcdef0123456789abcdef"
	parentDir := filepath.Join(root, "parent-workspace")
	parkedMust(t, os.Mkdir(parentDir, 0o777))
	parkedMust(t, os.WriteFile(filepath.Join(parentDir, "parent-work"), []byte("keep"), 0o666))
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.ProjectDirectory = &parentDir
	parkedMust(t, store.SaveSession(&parent))
	child := runtimeTestSession(core.LatchRelaySession, workspace.ID, core.SessionStateClosing)
	child.ProjectDirectory = &parentDir
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: childRoot}
	relation := runtimeTestSubagent(core.LatchRelaySession, parentID)
	relation.WorkingDirectory = "deleted-child-cwd"
	parkedMust(t, store.SaveSubagentSession(&child, &relation))
	if parkedFileExists(filepath.Join(parentDir, relation.WorkingDirectory)) {
		t.Fatal("the child's working directory exists")
	}

	loaded, err := controller.ControllerLoad()
	parkedMust(t, err)
	admission := store.SessionAdmission(core.LatchRelaySession)
	defer admission.Release()
	_, err = loaded.SuspendSubagentControlled(ctx, &admission, core.LatchRelaySession, childCloseAliveWorker{}, nil, nil)
	if err == nil {
		t.Fatal("closing an unreachable child succeeded")
	}
	if !strings.Contains(errorChainText(err), "worker is not confirmed dead") {
		t.Fatalf("%s", errorChainText(err))
	}
	stored := parkedLoadState(t)
	kept := parkedStored(t, &stored, core.LatchRelaySession)
	if kept.State != core.SessionStateClosing {
		t.Fatalf("child state = %v, want Closing", kept.State)
	}
	if !reflect.DeepEqual(kept.Target, child.Target) {
		t.Fatalf("child target = %+v, want %+v", kept.Target, child.Target)
	}
	if !parkedFileExists(filepath.Join(childRoot, core.RelayStateFile)) {
		t.Fatal("the relay state is gone")
	}
	if !parkedFileExists(filepath.Join(childRoot, "relay.db")) {
		t.Fatal("the relay journal is gone")
	}
	if !reflect.DeepEqual(*parkedStored(t, &stored, parentID), parent) {
		t.Fatalf("parent = %+v, want %+v", *parkedStored(t, &stored, parentID), parent)
	}
	work, err := os.ReadFile(filepath.Join(parentDir, "parent-work"))
	parkedMust(t, err)
	if string(work) != "keep" {
		t.Fatalf("parent work file = %q", work)
	}
}
