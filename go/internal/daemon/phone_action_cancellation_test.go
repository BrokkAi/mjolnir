package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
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
	if !ok || result.failure == nil || !strings.Contains(result.failure.detail, "phone action cancelled") {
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
