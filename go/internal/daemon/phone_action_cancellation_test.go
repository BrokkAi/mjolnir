package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestPhoneDestroyCancelledAfterAcceptanceDoesNotStart(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Cancelled phone destroy")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("phone-cancelled-destroy", workspace.ID, core.SessionStateRunning)
	root := filepath.Join(t.TempDir(), session.ID)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	owned := filepath.Join(root, "owned")
	if err := os.WriteFile(owned, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	hold, err := core.UpgradeDestroyActivity(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	action := server.ControllerActionDestroy{SessionID: session.ID}
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	var replies pendingActionReplies
	replies.accept(1, action, reply, nil)
	outcome, err := answer.Recv(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := outcome.(server.ActionOutcomeAccepted); !ok {
		t.Fatalf("acceptance = %#v", outcome)
	}
	control := phoneActionControlForAction(action)
	if !control.requestCancel("cancel before start") {
		t.Fatal("phone cancellation was refused")
	}
	done := async.NewUnbounded[phoneActionDone]()
	spawnPhoneAction(t.Context(), phoneActionSpawn{action: action, actionID: 1, control: control, sessionID: &session.ID, upgradeWork: hold, sessions: state.sessionManager, daemonRuntime: state, done: done})
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	result, ok := done.Recv(ctx)
	if !ok || result.failure == nil || result.failure.detail != "phone action cancelled" || !errors.Is(result.failure.cause, core.ErrOperationCancelled) {
		t.Fatalf("cancelled outcome: %+v", result)
	}
	current, err := store.LoadSessionRecord(session.ID)
	if err != nil || current == nil || current.State != core.SessionStateRunning {
		t.Fatalf("session after cancellation: %+v, %v", current, err)
	}
	if data, err := os.ReadFile(owned); err != nil || string(data) != "keep" {
		t.Fatalf("session files after cancellation: %q, %v", data, err)
	}
}

// The accepted destroy already holds its "session destroy" admission, so a
// server shutdown must let it run to completion instead of cancelling the
// phone action before dispatch.
func TestServerShutdownDoesNotCancelAcceptedPhoneDestroy(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("Shutdown phone destroy")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("phone-shutdown-destroy", workspace.ID, core.SessionStateRunning)
	root := filepath.Join(t.TempDir(), session.ID)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	hold, err := core.UpgradeDestroyActivity(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	action := server.ControllerActionDestroy{SessionID: session.ID}
	control := phoneActionControlForAction(action)
	control.stopForServerShutdown()
	if control.cancelled.Load() {
		t.Fatal("server shutdown cancelled an accepted phone destroy")
	}
	done := async.NewUnbounded[phoneActionDone]()
	spawnPhoneAction(t.Context(), phoneActionSpawn{action: action, actionID: 1, control: control, sessionID: &session.ID, upgradeWork: hold, sessions: state.sessionManager, daemonRuntime: state, done: done})
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	result, ok := done.Recv(ctx)
	if !ok || result.failure != nil {
		t.Fatalf("destroy outcome after shutdown: %+v (received %v)", result.failure, ok)
	}
	current, err := store.LoadSessionRecord(session.ID)
	if err != nil || current != nil {
		t.Fatalf("session after destroy: %+v, %v", current, err)
	}
}

func TestCancelledPhoneActionRefusesPendingAdmission(t *testing.T) {
	action := server.ControllerActionSuspend{SessionID: "session"}
	control := phoneActionControlForAction(action)
	if !control.requestCancel("before dispatch") {
		t.Fatal("phone cancellation was refused")
	}
	reply, answer := async.NewOneshot[server.ActionOutcome]()
	defer answer.Drop()
	done := async.NewUnbounded[phoneActionDone]()
	spawnPhoneAction(t.Context(), phoneActionSpawn{action: action, control: control, admissionReply: reply, done: done})
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	outcome, err := answer.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := done.Recv(ctx); !ok {
		t.Fatal("cancelled phone action did not finish")
	}
	if refused, ok := outcome.(server.ActionOutcomeRefused); !ok || refused.Refusal.Message() != "operation cancelled" {
		t.Fatalf("cancelled admission: %#v", outcome)
	}
}

func TestCancelledPhoneActionsStopBeforeDispatch(t *testing.T) {
	actions := []server.ControllerAction{
		server.ControllerActionDestroy{SessionID: "session"},
		server.ControllerActionMove{},
		server.ControllerActionResume{},
		server.ControllerActionSuspend{},
		server.ControllerActionNew{},
		server.ControllerActionPrompt{SessionID: "session"},
	}
	for _, action := range actions {
		control := phoneActionControlForAction(action)
		if !control.requestCancel("before dispatch") {
			t.Fatalf("%T refused cancellation", action)
		}
		spawn := phoneActionSpawn{action: action, control: control}
		var reply *async.OneshotSender[server.ActionOutcome]
		if err := runPhoneAction(t.Context(), &spawn, &reply); err == nil || err.Error() != "phone action cancelled" {
			t.Fatalf("%T: %v", action, err)
		}
	}
}

// A cancelled phone Resume must stop waiting while the park or host fence continues.
func TestCancelledPhoneResumeStopsWaitingForParkOrFence(t *testing.T) {
	for name, kind := range map[string]lifecycleKind{"park": lifecycleKindPark, "fence": lifecycleKindFence} {
		t.Run(name, func(t *testing.T) {
			isolateTestStore(t)
			state := testRuntimeState(t)
			action := server.ControllerActionResume{SessionID: "waiting-resume", WorkspaceID: "workspace", ProfileID: "profile", TargetID: "target"}
			finish, result := async.NewWatch[*lifecycleResult](nil)
			defer finish.Close()
			defer result.Close()
			holder := &activeLifecycle{kind: kind, phase: lifecyclePhaseExecuting{}, control: NewLifecycleControl(), result: result}
			withOwner(state, func(owner *runtimeStateOwner) struct{} {
				owner.lifecycle[action.SessionID] = holder
				return struct{}{}
			})

			logs, captured := captureFailureEvents(t)
			spawn := phoneActionSpawn{action: action, control: phoneActionControlForAction(action), daemonRuntime: state}
			done := make(chan error, 1)
			go func() {
				var reply *async.OneshotSender[server.ActionOutcome]
				done <- runPhoneAction(t.Context(), &spawn, &reply)
			}()
			pollDaemonTest(t, daemonTestWait, "Resume to subscribe to the "+name, func() bool {
				return finish.ReceiverCount() > 1 || len(done) != 0
			})
			if len(done) != 0 {
				t.Fatalf("Resume ended before cancellation: %v", <-done)
			}
			if !spawn.control.requestCancel("phone cancellation") {
				t.Fatal("phone cancellation was refused")
			}
			select {
			case err := <-done:
				if !errors.Is(err, core.ErrOperationCancelled) {
					t.Fatalf("Resume returned %v, want cancellation", err)
				}
				failure := phoneActionFailureOf(err)
				failure.log(71, &action.SessionID)
				cancelled := core.RefusalPrecondition("operation cancelled")
				checkViewerActionFailure(t, failure.outcome(actionReference(71)), &cancelled)
				if notice := failure.conversationNotice(phoneNoticeCancellation, 71).English(); notice != "Cancellation failed: operation cancelled" {
					t.Fatalf("cancelled Resume notice = %q", notice)
				}
				if events := captured(); logs.String() != "" || len(events) != 0 {
					t.Fatalf("cancelled Resume logged: %s %+v", logs, events)
				}
			case <-time.After(5 * time.Second):
				finish.SendReplace(&lifecycleResult{Value: daemonLifecycleResultDone{}})
				t.Fatalf("cancelled Resume still waiting after 5s, returned after %s finished: %v", name, waitForResult(t, done, "Resume"))
			}
			active := withOwner(state, func(owner *runtimeStateOwner) bool {
				return owner.lifecycle[action.SessionID] == holder && holder.isRunning() && !holder.control.Cancelled.Load()
			})
			if !active || finish.ReceiverCount() != 1 {
				t.Fatalf("after cancellation: %s active = %t, receivers = %d", name, active, finish.ReceiverCount())
			}
		})
	}
}

func TestPhoneActionFailureLogReference(t *testing.T) {
	logs := captureLifecycleLogs(t)
	session := "published-session"
	failure := phoneActionFailureOf(errors.New("connection lost"))
	outcome := failure.outcome(actionReference(71)).(server.ActionOutcomeFailed)
	failure.log(71, &session)
	got := logs.String()
	if strings.Count(got, "phone action failed") != 1 {
		t.Fatalf("expected one failure log, got %q", got)
	}
	for _, field := range []string{"level=ERROR", "action_id=71", "reference=" + outcome.Reference, "session_id=" + session, `error="connection lost"`} {
		if !strings.Contains(got, field) {
			t.Errorf("missing %q in %q", field, got)
		}
	}
}

func TestPhoneActionCancellationDoesNotLogFailure(t *testing.T) {
	logs := captureLifecycleLogs(t)
	recovery := "Resume"
	err := finishPhoneLifecycle(client.LifecycleCompletionMoveOutcome{Outcome: core.MoveOutcome{Outcome: "cancelled", Recovery: &recovery}}, "move-reference")
	if !errors.Is(err, core.ErrOperationCancelled) || err.Error() != "Move cancelled: Resume" {
		t.Fatalf("Move cancellation = %v", err)
	}
	move := phoneActionFailureOf(err)
	move.log(1, nil)
	for _, cause := range []error{context.Canceled, core.RetryScheduled(errors.New("retrying"))} {
		failed := lifecycleFailureOf(cause)
		failed.loggedReference = "lifecycle-reference"
		phone := phoneActionFailureOf(failed.intoError())
		phone.log(1, nil)
	}
	if strings.Contains(logs.String(), "phone action failed") {
		t.Fatalf("logged cancellation: %s", logs)
	}
}

func TestPhoneActionLogsPermissionFailureDespiteCancellationOrRebuild(t *testing.T) {
	logs, captured := captureFailureEvents(t)
	cancelled := phoneActionFailureOf(context.Canceled)
	cancelled.log(70, nil)
	if logs.String() != "" || len(captured()) != 0 {
		t.Fatalf("pure cancellation logged: %s %+v", logs, captured())
	}
	rebuilt := lifecycleFailureOf(fs.ErrPermission)
	for name, cause := range map[string]error{"mixed": errors.Join(context.Canceled, fs.ErrPermission), "unlogged rebuilt": rebuilt.intoError()} {
		t.Run(name, func(t *testing.T) {
			logs, captured := captureFailureEvents(t)
			failure := phoneActionFailureOf(cause)
			failure.log(71, nil)
			events := captured()
			if strings.Count(logs.String(), "level=ERROR") != 1 || !strings.Contains(logs.String(), "reference="+actionReference(71)) || len(events) != 1 || !slices.Contains(events[0].Contexts.Mj.ErrorClasses, "permission") {
				t.Fatalf("want one phone ERROR and permission event: %s %+v", logs, events)
			}
		})
	}
}

func TestPhoneActionReusesLifecycleLogReference(t *testing.T) {
	logs, captured := captureFailureEvents(t)
	failed := lifecycleFailureOf(fs.ErrPermission)
	failed.loggedReference = "lifecycle-reference"
	phone := phoneActionFailureOf(failed.intoError())
	phone.log(71, nil)
	if ref := checkViewerActionFailure(t, phone.outcome(actionReference(71)), nil); ref != failed.loggedReference {
		t.Fatalf("phone reference = %q, want %q", ref, failed.loggedReference)
	}
	if notice := phone.conversationNotice(phoneNoticeAnswer, 71).English(); notice != "Answer failed: see daemon log reference "+failed.loggedReference {
		t.Fatalf("phone notice = %q", notice)
	}
	if events := captured(); logs.String() != "" || len(events) != 0 {
		t.Fatalf("duplicate lifecycle failure: %s %+v", logs, events)
	}
}
