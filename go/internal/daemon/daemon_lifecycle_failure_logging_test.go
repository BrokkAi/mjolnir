package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type lifecycleLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lifecycleLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *lifecycleLogBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

// Hard-won: #1989: lifecycle cancellation and cleanup failures shared a WARN line.
func TestLifecycleFailureLevelFollowsCancellationAndCleanup(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	tests := []struct {
		name                   string
		kind                   lifecycleKind
		cancellation           int
		workErr                error
		wantLevel, wantMessage string
	}{
		{"person suspend", lifecycleKindSuspend, 1, context.Canceled, "DEBUG", "lifecycle operation cancelled"},
		{"person resume", lifecycleKindResume, 1, context.Canceled, "DEBUG", "lifecycle operation cancelled"},
		{"person move", lifecycleKindMove, 1, context.Canceled, "DEBUG", "lifecycle operation cancelled"},
		{"failure driven", lifecycleKindSuspend, 2, context.Canceled, "ERROR", "lifecycle operation failed"},
		{"person before phone failure", lifecycleKindSuspend, 3, context.Canceled, "DEBUG", "lifecycle operation cancelled"},
		{"mixed cancellation", lifecycleKindSuspend, 1, errors.Join(context.Canceled, errors.New("cleanup failed")), "INFO", "lifecycle operation cancelled"},
		{"pending suspension after cancel", lifecycleKindSuspend, 1, sessiontypes.LifecycleFailureReasonSuspendPending, "WARN", "lifecycle operation left a suspension pending"},
		{"pending suspension without cancel", lifecycleKindSuspend, 0, sessiontypes.LifecycleFailureReasonSuspendPending, "WARN", "lifecycle operation left a suspension pending"},
		{"committed move shutdown", lifecycleKindMove, 4, context.Canceled, "INFO", "lifecycle operation yielded to the replacement daemon"},
		{"plain failure", lifecycleKindSuspend, 0, errors.New("target refused connection"), "ERROR", "lifecycle operation failed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLifecycleLogs(t)
			id := strings.ReplaceAll(tc.name, " ", "-")
			session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
			if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			state := testRuntimeState(t)
			control := NewLifecycleControl()
			started, release := make(chan struct{}), make(chan struct{})
			result, err := state.startOrJoinLifecycleControlled(t.Context(), id, tc.kind, nil, nil, &control,
				func(_ context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
					close(started)
					<-release
					return nil, tc.workErr
				})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(30 * time.Second):
				t.Fatal("lifecycle did not start")
			}
			switch tc.cancellation {
			case 1:
				if !control.RequestCancel("person") {
					t.Fatal("cancel refused")
				}
			case 2:
				phone := phoneActionControl{lifecycle: &control, cancelled: control.Cancelled}
				if !phone.requestCancelForFailure("phone action publication failed") {
					t.Fatal("failure cancel refused")
				}
			case 3:
				if !control.RequestCancel("person") {
					t.Fatal("person cancel refused")
				}
				phone := phoneActionControl{lifecycle: &control, cancelled: control.Cancelled}
				if phone.requestCancelForFailure("phone action publication failed") {
					t.Fatal("late phone failure won")
				}
			case 4:
				if !control.GrantCommit() {
					t.Fatal("commit refused")
				}
				control.interrupt()
			}
			close(release)
			_, err = runtimeStateWaitLifecycleResult(t.Context(), result)
			if err == nil || !strings.Contains(err.Error(), tc.workErr.Error()) {
				t.Fatalf("caller error = %v, want %v", err, tc.workErr)
			}
			rebuilt, ok := errors.AsType[*rebuiltLifecycleFailure](err)
			if !ok {
				t.Fatalf("expected rebuilt lifecycle failure, got %T", err)
			}
			failure := phoneActionFailureOf(err)
			failure.log(71, &id)
			outcome := failure.outcome(actionReference(71))
			wantErrors := 0
			if tc.wantLevel == "ERROR" {
				wantErrors = 1
				if rebuilt.loggedReference == "" || outcome != (server.ActionOutcomeFailed{Reference: rebuilt.loggedReference}) {
					t.Errorf("lifecycle reference %q, phone outcome %#v", rebuilt.loggedReference, outcome)
				}
			} else if _, refused := outcome.(server.ActionOutcomeRefused); !refused || rebuilt.loggedReference != "" || (rebuilt.viewerRefusal == nil && rebuilt.refusal == nil) {
				t.Errorf("want refusal without reference, got %+v and %#v", rebuilt, outcome)
			}
			if got := strings.Count(logs.String(), "level=ERROR"); got != wantErrors {
				t.Errorf("got %d ERROR lines, want %d:\n%s", got, wantErrors, logs.String())
			}
			found := false
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "session_id="+id) && strings.Contains(line, "msg=\""+tc.wantMessage+"\"") && strings.Contains(line, "level="+tc.wantLevel) {
					found = true
					if tc.wantLevel == "ERROR" && !slices.Contains(strings.Fields(line), "reference="+rebuilt.loggedReference) {
						t.Errorf("missing lifecycle reference %q in %s", rebuilt.loggedReference, line)
					}
				}
				if tc.wantLevel == "DEBUG" && strings.Contains(line, "session_id="+id) && (strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR")) {
					t.Errorf("unexpected warning or error: %s", line)
				}
			}
			if !found {
				t.Fatalf("missing %s %s for %s in logs:\n%s", tc.wantLevel, tc.wantMessage, id, logs.String())
			}
		})
	}
}

func TestFailureCancelAndPersonCancelKeepTheFirstCause(t *testing.T) {
	for _, personFirst := range []bool{true, false} {
		control := NewLifecycleControl()
		if personFirst {
			if !control.RequestCancel("person") || control.RequestCancelForFailure("publication") {
				t.Fatal("person cancel did not win")
			}
		} else {
			if !control.RequestCancelForFailure("publication") || control.RequestCancel("person") {
				t.Fatal("failure cancel did not win")
			}
		}
		if got := control.cancelledForFailure(); got == personFirst {
			t.Fatalf("failure cancel = %v, personFirst = %v", got, personFirst)
		}
	}
}

func TestUnpublishedCreateCancellationLogsAtDebug(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	config.Bundles["project"] = store.LocalBundle(t.TempDir())
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Unpublished cancellation")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("unpublished-cancel", workspace.ID, core.SessionStateProvisioning)
	if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	control := NewLifecycleControl()
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	defer publisher.Drop()
	if err := state.startCreateLifecycle(t.Context(), session.ID, control, createInputs{publication: publication}, nil); err != nil {
		t.Fatal(err)
	}
	// The pending publication keeps the admitted lifecycle registered until we capture its result.
	result := withOwner(state, func(owner *runtimeStateOwner) lifecycleWatch { return owner.lifecycle[session.ID].result.Clone() })
	defer result.Close()
	if !control.RequestCancel("person") {
		t.Fatal("cancel refused")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	outcome := state.waitCreateOutcome(ctx, session.ID)
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	if _, ok := outcome.(createWaitFailed); !ok {
		t.Fatalf("outcome = %#v, want cancellation failure", outcome)
	}
	// The stored create outcome can precede the lifecycle outcome log.
	if _, err := runtimeStateWaitLifecycleResult(ctx, result); err == nil || ctx.Err() != nil {
		t.Fatalf("lifecycle result error = %v, context error = %v", err, ctx.Err())
	}
	found := false
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "session_id="+session.ID) && strings.Contains(line, "msg=\"lifecycle operation cancelled\"") && strings.Contains(line, "level=DEBUG") {
			found = true
		}
		if strings.Contains(line, "session_id="+session.ID) && (strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR")) {
			t.Errorf("unexpected warning or error: %s", line)
		}
	}
	if !found {
		t.Fatalf("missing cancellation log:\n%s", logs.String())
	}
}

func TestChildCreateKeepsProvisionFailureWhenParentReloadFails(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	workspace, err := store.CreateWorkspace("Child create reload failure")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("create-parent", workspace.ID, core.SessionStateRunning)
	child := runtimeTestSession("create-child", workspace.ID, core.SessionStateProvisioning)
	relation := runtimeTestSubagent(child.ID, parent.ID)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	if err := store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{}, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	var reloads atomic.Int32
	state.controllerLoader = func() (controller.Controller, error) {
		if reloads.Add(1) == 1 {
			return controller.Controller{}, errors.New("fixture parent reload failure")
		}
		return controller.ControllerLoad()
	}
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	defer publisher.Drop()
	if err := state.startCreateLifecycle(t.Context(), child.ID, NewLifecycleControl(), createInputs{child: &relation, publication: publication}, nil); err != nil {
		t.Fatal(err)
	}
	// The pending publication keeps the admitted lifecycle registered until we capture its result.
	lifecycle := withOwner(state, func(owner *runtimeStateOwner) lifecycleWatch { return owner.lifecycle[child.ID].result.Clone() })
	defer lifecycle.Close()
	if !publisher.Send(async.Result[struct{}]{}) {
		t.Fatal("publication receiver dropped")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	result := state.waitCreateOutcome(ctx, child.ID)
	// The stored create outcome can precede the lifecycle outcome log.
	if _, err := runtimeStateWaitLifecycleResult(ctx, lifecycle); err == nil || ctx.Err() != nil {
		t.Fatalf("lifecycle result error = %v, context error = %v", err, ctx.Err())
	}
	failed, ok := result.(createWaitFailed)
	if !ok || failed.value == nil || !strings.Contains(failed.value.Error(), "session target is missing") || strings.Contains(failed.value.Error(), "fixture parent reload failure") {
		t.Fatalf("caller outcome = %#v, want the provisioning failure", result)
	}
	if reloads.Load() < 2 {
		t.Fatalf("reloads = %d, want parent and final reload", reloads.Load())
	}
	var found bool
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, "msg=\"lifecycle operation failed\"") && strings.Contains(line, "session target is missing") {
			found = true
		}
	}
	if !found || !strings.Contains(logs.String(), "could not reload the controller to reconcile the parent's child reports") {
		t.Fatalf("missing provisioning error or parent reload warning (caller %v):\n%s", failed.value, logs.String())
	}
}

func TestUnpublishedCreatePublicationFailureLogsAtError(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	config.Bundles["project"] = store.LocalBundle(t.TempDir())
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Unpublished publication failure")
	if err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("unpublished-failure", workspace.ID, core.SessionStateProvisioning)
	if err := store.SaveNewSession(&session, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	control := NewLifecycleControl()
	publisher, publication := async.NewOneshot[async.Result[struct{}]]()
	defer publisher.Drop()
	if err := state.startCreateLifecycle(t.Context(), session.ID, control, createInputs{publication: publication}, nil); err != nil {
		t.Fatal(err)
	}
	// The pending publication keeps the admitted lifecycle registered until we capture its result.
	result := withOwner(state, func(owner *runtimeStateOwner) lifecycleWatch { return owner.lifecycle[session.ID].result.Clone() })
	defer result.Close()
	if !publisher.Send(async.Result[struct{}]{Err: errors.New("fixture publication failure")}) {
		t.Fatal("publication receiver dropped")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	outcome := state.waitCreateOutcome(ctx, session.ID)
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	if _, ok := outcome.(createWaitFailed); !ok {
		t.Fatalf("outcome = %#v, want cancellation failure", outcome)
	}
	// The stored create outcome can precede the lifecycle outcome log.
	if _, err := runtimeStateWaitLifecycleResult(ctx, result); err == nil || ctx.Err() != nil {
		t.Fatalf("lifecycle result error = %v, context error = %v", err, ctx.Err())
	}
	found := false
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "session_id="+session.ID) && strings.Contains(line, "level=ERROR msg=\"lifecycle operation failed\"") && strings.Contains(line, "fixture publication failure") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing publication failure log:\n%s", logs.String())
	}
}

// Only an operational failure gives the viewer a lifecycle ERROR to look up.
func TestFailedMoveValueLogsErrorAndReachesCaller(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	message := "move destination failed"
	raw := "private worker diagnostic"
	cancel := func(control *LifecycleControl) {
		if !control.RequestCancel("person cancelled") {
			t.Error("cancel was refused")
		}
	}
	tests := []struct {
		name        string
		outcome     string
		stop        func(*LifecycleControl)
		wantLevel   string
		wantMessage string
		// wantRefusal is the viewer's sentence; empty means the failure is an
		// ERROR whose operation ID is the reference.
		wantRefusal string
	}{
		{"operational failure", "failed", nil, "ERROR", "lifecycle operation failed", ""},
		{"daemon shutdown", "failed", (*LifecycleControl).interrupt, "INFO", "lifecycle operation stopped by daemon exit", "the server is shutting down"},
		{"person cancel of a failed outcome", "failed", cancel, "INFO", "lifecycle operation cancelled", "operation cancelled"},
		{"person cancel of a cancelled outcome", "cancelled", cancel, "INFO", "lifecycle operation cancelled", "operation cancelled"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs, captured := captureFailureEventsAt(t, slog.LevelInfo)
			session := runtimeTestSession("failed-move-"+strings.ReplaceAll(tc.name, " ", "-"), core.DefaultWorkspaceID, core.SessionStateRunning)
			if err := store.SaveSession(&session); err != nil {
				t.Fatal(err)
			}
			state := testRuntimeState(t)
			want := core.MoveOutcome{OperationID: "move-op-1", SessionID: session.ID, Outcome: tc.outcome, Error: &raw, PublicError: &message}
			control := phoneActionControlForAction(server.ControllerActionMove{})
			started, err := state.admitPreparedLifecycle(t.Context(), session.ID, lifecycleKindMove, lifecycleStartRequest("move", nil, control.lifecycle), nil, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				if tc.stop != nil {
					tc.stop(&control)
				}
				return daemonLifecycleResultMove{value: want}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer started.result.Close()
			got, err := started.waitResult(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			moved, ok := got.(daemonLifecycleResultMove)
			if !ok || moved.value.Outcome != want.Outcome || moved.value.PublicError == nil || *moved.value.PublicError != message {
				t.Fatalf("move result = %#v", got)
			}
			failure := phoneActionFailureOf(finishPhoneLifecycleResult(got))
			if tc.outcome == "failed" && !strings.Contains(failure.detail, "Move failed: ") {
				t.Fatalf("missing recovery guidance in %q", failure.detail)
			}
			failure.log(71, &session.ID)
			outcome := failure.outcome(actionReference(71))
			events := captured()
			wantErrors := 0
			if tc.wantRefusal == "" {
				wantErrors = 1
				reference := started.receipt.OperationID
				if reference == "" || moved.loggedReference != reference || moved.viewerRefusal != nil {
					t.Fatalf("reference %q, result %+v", reference, moved)
				}
				if outcome != (server.ActionOutcomeFailed{Reference: reference}) {
					t.Fatalf("Move outcome = %#v, want lifecycle reference %q", outcome, reference)
				}
				if len(events) != 1 || events[0].Contexts.Mj.File != "daemon_lifecycle.go" {
					t.Fatalf("want one lifecycle telemetry event: %+v", events)
				}
			} else {
				refused, isRefused := outcome.(server.ActionOutcomeRefused)
				if moved.loggedReference != "" || moved.viewerRefusal == nil || !isRefused || refused.Refusal.Message() != tc.wantRefusal {
					t.Fatalf("want refusal %q without a reference, got %+v and %#v", tc.wantRefusal, moved, outcome)
				}
				if len(events) != 0 {
					t.Fatalf("unexpected telemetry: %+v", events)
				}
			}
			if got := strings.Count(logs.String(), "level=ERROR"); got != wantErrors {
				t.Fatalf("got %d ERROR lines, want %d:\n%s", got, wantErrors, logs)
			}
			found := false
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "level=ERROR") && strings.Contains(line, raw) {
					t.Fatalf("raw worker diagnostic in log: %s", line)
				}
				if strings.Contains(line, "msg=\"phone action failed\"") {
					t.Fatalf("phone action repeated the lifecycle log: %s", line)
				}
				// The public sentence sends users to the Move's operation ID.
				if strings.Contains(line, "level="+tc.wantLevel) && strings.Contains(line, "msg=\""+tc.wantMessage+"\"") && strings.Contains(line, "session_id="+session.ID) && strings.Contains(line, "move_operation_id=move-op-1") {
					found = true
					if tc.wantLevel == "ERROR" && (!strings.Contains(line, message) || !slices.Contains(strings.Fields(line), "reference="+moved.loggedReference)) {
						t.Errorf("failed Move ERROR lacks its sentence or reference %q: %s", moved.loggedReference, line)
					}
				}
			}
			if !found {
				t.Fatalf("missing %s %q for the Move:\n%s", tc.wantLevel, tc.wantMessage, logs)
			}
		})
	}
}

// Today a Move hands off with a work error. Exercise the value case
// directly so it cannot repeat the lifecycle's handoff notice.
func TestHandedOffMoveRefusesWithoutLoggingOrReference(t *testing.T) {
	logs, captured := captureFailureEventsAt(t, slog.LevelInfo)
	raw := "private worker diagnostic"
	task := &lifecycleTask{sessionID: "handed-off-move", kind: lifecycleKindMove, operationReference: "handoff-reference"}
	value := daemonLifecycleResultMove{value: core.MoveOutcome{OperationID: "move-op-1", SessionID: task.sessionID, Outcome: "failed", Error: &raw}}
	moved := task.reportMoveOutcome(value, true, true, false, false, nil)
	failure := phoneActionFailureOf(finishPhoneLifecycleResult(moved))
	failure.log(71, &task.sessionID)
	outcome := failure.outcome(actionReference(71))
	refused, ok := outcome.(server.ActionOutcomeRefused)
	code, hasCode := refused.Refusal.Code()
	if moved.loggedReference != "" || !ok || !hasCode || code != core.HandoffRefusalCode {
		t.Fatalf("want a handoff refusal without a reference, got %+v and %#v", moved, outcome)
	}
	if logs.String() != "" || len(captured()) != 0 {
		t.Fatalf("handoff logged or reported telemetry: %q %+v", logs, captured())
	}
}

// A failed Move with neither a lifecycle reference nor a refusal was not
// reported by the lifecycle, so the phone action owns the one ERROR.
func TestUnreportedFailedMoveFallsBackToPhoneError(t *testing.T) {
	logs, captured := captureFailureEvents(t)
	session := "unreported-move"
	failure := phoneActionFailureOf(finishPhoneLifecycleResult(daemonLifecycleResultMove{value: core.MoveOutcome{SessionID: session, Outcome: "failed"}}))
	failure.log(71, &session)
	if outcome := failure.outcome(actionReference(71)); outcome != (server.ActionOutcomeFailed{Reference: actionReference(71)}) {
		t.Fatalf("outcome = %#v, want the phone action's reference", outcome)
	}
	events := captured()
	if strings.Count(logs.String(), "level=ERROR") != 1 || !strings.Contains(logs.String(), "msg=\"phone action failed\"") || !strings.Contains(logs.String(), "reference="+actionReference(71)) || len(events) != 1 {
		t.Fatalf("want one phone ERROR and event: %s %+v", logs, events)
	}
}

func TestCancelledLifecycleReportsReloadFailureSeparately(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	session := runtimeTestSession("reload-failure", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	state.controllerLoader = func() (controller.Controller, error) {
		return controller.Controller{}, errors.New("fixture reload failure")
	}
	control := NewLifecycleControl()
	started, release := make(chan struct{}), make(chan struct{})
	result, err := state.startOrJoinLifecycleControlled(t.Context(), session.ID, lifecycleKindSuspend, nil, nil, &control, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		close(started)
		<-release
		return nil, context.Canceled
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if !control.RequestCancel("person") {
		t.Fatal("cancel refused")
	}
	close(release)
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("caller error = %v", err)
	}
	logText := logs.String()
	if !strings.Contains(logText, "level=DEBUG msg=\"lifecycle operation cancelled\"") || !strings.Contains(logText, "level=ERROR msg=\"could not reload the controller after a lifecycle operation\"") || !strings.Contains(logText, "fixture reload failure") {
		t.Fatalf("missing cancellation or reload failure:\n%s", logText)
	}
}

func TestSuccessfulLifecycleReportsReloadFailure(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	session := runtimeTestSession("reload-after-success", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	state.controllerLoader = func() (controller.Controller, error) {
		return controller.Controller{}, errors.New("fixture reload failure")
	}
	result, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindMove, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		return daemonLifecycleResultDone{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err == nil {
		t.Fatal("reload failure not returned")
	}
	// One fault, one ERROR, from the reload itself.
	logText := logs.String()
	if got := strings.Count(logText, "level=ERROR"); got != 1 || !strings.Contains(logText, "level=ERROR msg=\"could not reload the controller after a lifecycle operation\"") || !strings.Contains(logText, "fixture reload failure") {
		t.Fatalf("want exactly one reload ERROR, got %d:\n%s", got, logText)
	}
}

func TestReloadFailureAfterCancelledSuccessLogsError(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	session := runtimeTestSession("reload-after-cancel", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	state.controllerLoader = func() (controller.Controller, error) {
		return controller.Controller{}, errors.New("fixture reload failure")
	}
	result, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindMove, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		if !control.RequestCancel("person cancelled") {
			t.Error("cancel was refused")
		}
		// The work finished anyway; only the reload fails.
		return daemonLifecycleResultDone{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err == nil {
		t.Fatal("reload failure not returned")
	}
	logText := logs.String()
	if got := strings.Count(logText, "level=ERROR"); got != 1 || !strings.Contains(logText, "level=ERROR msg=\"could not reload the controller after a lifecycle operation\"") {
		t.Fatalf("want exactly one reload ERROR despite the cancel, got %d:\n%s", got, logText)
	}
}

func TestDaemonExitStoppedResumeWithTextRollbackLogsInfo(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	session := runtimeTestSession("stopped-resume", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	result, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindResume, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		if !control.cancelForShutdown() {
			t.Error("shutdown cancellation was refused")
		}
		// A rollback that reports the interrupted resume as text, as
		// applyFailedResumeRollbackWithOwnership does.
		return nil, errors.New("resume interrupted during destination provisioning; rolled back")
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err == nil {
		t.Fatal("the interrupted resume did not report its error")
	}
	logText := logs.String()
	if strings.Contains(logText, "level=ERROR") || strings.Contains(logText, "level=WARN") || !strings.Contains(logText, "level=INFO msg=\"lifecycle operation stopped by daemon exit\"") {
		t.Fatalf("want the daemon-exit INFO line and no WARN or ERROR:\n%s", logText)
	}
}

func TestPhonePublicationFailureLogsCauseInBothOrderings(t *testing.T) {
	isolateTestStore(t)
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, cancelFirst := range []bool{false, true} {
		name := "publication-first"
		if cancelFirst {
			name = "cancellation-first"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				state := bubbleEmptyRuntimeState(t)
				id := "phone-" + name
				control := NewLifecycleControl()
				phone := phoneActionControl{lifecycle: &control, cancelled: control.Cancelled}
				publisher, publication := async.NewOneshot[async.Result[struct{}]]()
				defer publication.Drop()
				ready, release := make(chan struct{}), make(chan struct{})
				observed := make(chan error, 1)
				result, err := state.startOrJoinLifecycleControlled(t.Context(), id, lifecycleKindCreate, nil, nil, &control,
					func(ctx context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
						close(ready)
						err := awaitCreatePublication(ctx, publication, &control)
						observed <- err
						<-release
						return nil, err
					})
				if err != nil {
					t.Fatal(err)
				}
				<-ready
				synctest.Wait()
				const cause = "another operation is already running for the new session"
				if cancelFirst {
					if !phone.requestCancelForFailure(cause) {
						t.Fatal("failure cancellation refused")
					}
					got := <-observed
					if !errors.Is(got, core.ErrOperationCancelled) {
						t.Fatalf("cancellation observation = %v", got)
					}
				}
				active := map[string]struct{}{id: {}}
				actions := map[uint64]string{}
				cancellations := map[uint64]phoneActionControl{7: phone}
				replies := pendingActionReplies{}
				publishPhoneActionStart(phoneActionStarted{actionID: 7, sessionID: id, published: publisher}, active, actions, cancellations, &replies, state)
				if !cancelFirst {
					// The publisher asks for cancellation before it sends its
					// error, so the waiter may see either one; what must not
					// vary is the logged level and cause, checked below.
					if got := <-observed; got == nil {
						t.Fatal("the create observed no publication outcome")
					}
				}
				close(release)
				if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err == nil {
					t.Fatal("failed create reported success")
				}
				found := false
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.Contains(line, "session_id="+id) && strings.Contains(line, "level=ERROR msg=\"lifecycle operation failed\"") && strings.Contains(line, "cancel_cause=\""+cause+"\"") {
						found = true
					}
				}
				if !found {
					t.Fatalf("missing phone publication cause:\n%s", logs.String())
				}
			})
		})
	}
}

func savePendingMoveCleanup(t *testing.T, session core.SessionRecord) string {
	t.Helper()
	operation := controller.SourceRecoveryOperation(&session)
	operation.OperationID = session.ID
	operation.Phase = core.MovePhaseCancelled
	instance := "i-0123456789abcdef0"
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "fixture", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePublicDNS})
	operation.PreparedDestination = &core.PreparedMoveDestination{Runtime: runtime, State: core.PreparedDestinationStateCleanupPending{InstanceID: &instance}}
	if err := store.SaveMoveOperation(&operation); err != nil {
		t.Fatal(err)
	}
	return instance
}

func captureLifecycleLogs(t *testing.T) *lifecycleLogBuffer {
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func TestMoveDestinationCleanupSkipsFailedDestroy(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	session := runtimeTestSession("move-failed-destroy", core.DefaultWorkspaceID, core.SessionStateStopped)
	resumeMust(t, store.SaveSession(&session))
	instance := savePendingMoveCleanup(t, session)
	_, err := store.BeginSessionDestroy(session.ID)
	resumeMust(t, err)
	session.State = core.SessionStateError
	session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
	resumeMust(t, store.SaveLifecycleSession(&session))

	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	resumeMust(t, err)
	state.committed = committed
	checkPending := func() {
		t.Helper()
		snapshot := withOwner(state, (*runtimeStateOwner).committed)
		if hold, _ := snapshot.RecoveryHolds.Get(session.ID); hold != core.RecoveryHoldFailedDestroy {
			t.Fatalf("recovery hold = %v", hold)
		}
		move, ok := snapshot.Moves.Get(session.ID)
		if !ok || move.PreparedDestination == nil {
			t.Fatal("missing Move destination")
		}
		pending, ok := move.PreparedDestination.State.(core.PreparedDestinationStateCleanupPending)
		if !ok || pending.InstanceID == nil || *pending.InstanceID != instance {
			t.Fatalf("destination state = %#v", move.PreparedDestination.State)
		}
	}
	checkPending()
	logs := captureLifecycleLogs(t)
	state.resumeMoveDestinationCleanups(t.Context(), true)
	if withOwner(state, func(owner *runtimeStateOwner) bool {
		retry := owner.moveCleanups[session.ID]
		return retry != nil && !retry.tried.IsZero()
	}) {
		t.Error("attempted Move destination cleanup after failed Destroy")
	}
	if text := logs.String(); strings.Contains(text, "EC2 Move destination cleanup could not start") {
		t.Errorf("unexpected cleanup refusal: %s", text)
	}
	checkPending()
}

func TestMoveDestinationCleanupClosedGate(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := captureLifecycleLogs(t)
	session := runtimeTestSession("move-closed", core.DefaultWorkspaceID, core.SessionStateStopped)
	resumeMust(t, store.SaveSession(&session))
	savePendingMoveCleanup(t, session)
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	resumeMust(t, err)
	state.committed = committed
	state.sessionGate().Close()
	state.resumeMoveDestinationCleanups(t.Context(), true)
	if text := logs.String(); strings.Contains(text, "EC2 Move destination cleanup could not start") || !strings.Contains(text, `level=DEBUG msg="EC2 Move destination cleanup left to the replacement daemon"`) {
		t.Fatalf("unexpected admission diagnostics:\n%s", text)
	}
}

func TestCleanupHandoffReloadFailureDoesNotReportRetry(t *testing.T) {
	for _, kind := range []string{"startup", "move"} {
		t.Run(kind, func(t *testing.T) {
			if !startupPromptTestStore(t) {
				return
			}
			logs := captureLifecycleLogs(t)
			session := runtimeTestSession("cleanup-"+kind, core.DefaultWorkspaceID, core.SessionStateStartupCleanup)
			if kind == "move" {
				session.State = core.SessionStateStopped
			}
			resumeMust(t, store.SaveSession(&session))
			if kind == "move" {
				savePendingMoveCleanup(t, session)
			}
			state := testRuntimeStateLoadingTheStore(t)
			committed, err := store.SubscribeCommittedState()
			resumeMust(t, err)
			state.committed = committed
			// With a committed store subscription, reload reads config from disk.
			config := core.DefaultConfig()
			resumeMust(t, config.Save())
			resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("invalid = ["), 0o600))
			// Hold the task before it can touch either durable cleanup record.
			hold, refusal := state.sessionGate().TryEnterForeground(session.ID, "test hold", core.LifecycleOriginPerson)
			if refusal != nil {
				t.Fatal(refusal)
			}
			defer hold.Release()
			state.resumeStartupCleanups(t.Context(), t.Context(), true)
			if !withOwner(state, func(owner *runtimeStateOwner) bool {
				active := owner.lifecycle[session.ID]
				return active != nil && active.interruptForShutdown()
			}) {
				t.Fatal("cleanup did not yield")
			}
			pollDaemonTest(t, 30*time.Second, "cleanup waiter removal", func() bool {
				return withOwner(state, func(owner *runtimeStateOwner) bool { return owner.lifecycle[session.ID] == nil })
			})
			text := logs.String()
			if !strings.Contains(text, `level=INFO msg="lifecycle operation yielded to the replacement daemon"`) || !strings.Contains(text, `level=ERROR msg="could not reload the controller after a lifecycle operation"`) || strings.Contains(text, "cleanup remains pending") {
				t.Fatalf("unexpected handoff diagnostics:\n%s", text)
			}
		})
	}
}

func TestMoveDestinationCleanupRetryLogsWarningWithoutError(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	aws := newMoveAWSFixture(t, true)
	session := runtimeTestSession("move-cleanup-retry", core.DefaultWorkspaceID, core.SessionStateStopped)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	instance := savePendingMoveCleanup(t, session)
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	const message = "EC2 Move destination cleanup remains pending; retry in 30s"
	for i, want := range []string{"WARN", "DEBUG", "WARN"} {
		if i == 2 {
			aws.mu.Lock()
			aws.code = "AuthFailure"
			aws.mu.Unlock()
		}
		state.resumeMoveDestinationCleanups(t.Context(), true)
		checkCleanupNotices(t, state, session.ID, 0)
		pollDaemonTest(t, 30*time.Second, "Move cleanup retry diagnostic", func() bool { return strings.Count(logs.String(), message) >= i+1 })
		var lines []string
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, message) {
				lines = append(lines, line)
			}
		}
		if len(lines) != i+1 || !strings.Contains(lines[i], "level="+want) || !strings.Contains(lines[i], fmt.Sprintf("req-%d", i+1)) {
			t.Errorf("attempt %d want %s, got %v", i+1, want, lines)
		}
	}
	text := logs.String()
	if !aws.saw("TerminateInstances", instance) || !strings.Contains(text, "retry-fixture-denied") {
		t.Fatalf("missing EC2 denial in cleanup retry: %s", text)
	}
	if !strings.Contains(text, "level=DEBUG msg=\"lifecycle cleanup will retry\"") {
		t.Fatalf("missing retry lifecycle diagnostic:\n%s", text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "session_id="+session.ID) && strings.Contains(line, "level=ERROR") {
			t.Errorf("retry logged at ERROR: %s", line)
		}
	}
	saved, err := store.LoadMoveOperation(session.ID)
	if err != nil || saved == nil || saved.PreparedDestination == nil {
		t.Fatalf("durable retry missing: %#v (%v)", saved, err)
	}
	if _, ok := saved.PreparedDestination.State.(core.PreparedDestinationStateCleanupPending); !ok {
		t.Fatalf("destination retry state = %#v", saved.PreparedDestination.State)
	}
}

func TestStartupCleanupReloadFailureRemainsPendingForRetry(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	config := core.DefaultConfig()
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("startup-cleanup-retry", core.DefaultWorkspaceID, core.SessionStateStartupCleanup)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	// The work's controller load fails, while the lifecycle's subsequent
	// state reload succeeds so its separate error path cannot mask the retry.
	state.controllerLoader = func() (controller.Controller, error) { return loaded, nil }
	if err := os.WriteFile(core.ConfigPath(), []byte("invalid = ["), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		state.resumeStartupCleanups(t.Context(), t.Context(), true)
		checkCleanupNotices(t, state, session.ID, 0)
	}
	pollDaemonTest(t, 30*time.Second, "startup cleanup retry warning", func() bool {
		return strings.Contains(logs.String(), "failed startup cleanup remains pending; retry in 30s")
	})
	text := logs.String()
	if !strings.Contains(text, "level=WARN msg=\"failed startup cleanup remains pending; retry in 30s\"") || !strings.Contains(text, "level=DEBUG msg=\"lifecycle cleanup will retry\"") {
		t.Fatalf("missing retry diagnostics:\n%s", text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "level=ERROR") {
			t.Errorf("retry logged at ERROR: %s", line)
		}
	}
	saved, err := store.LoadSessionRecord(session.ID)
	if err != nil || saved == nil || saved.State != core.SessionStateStartupCleanup {
		t.Fatalf("startup cleanup record = %#v (%v), want pending", saved, err)
	}
}

func TestStartupCleanupReloadFailureAfterSuccessDoesNotReportPendingRetry(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	config := core.DefaultConfig()
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("startup-cleanup-parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	child := runtimeTestSession("startup-cleanup-success", core.DefaultWorkspaceID, core.SessionStateStartupCleanup)
	relation := runtimeTestSubagent(child.ID, parent.ID)
	if err := store.RegisterSubagentWithStartup(&child, &relation, []store.StartupDelivery{}, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	state.controllerLoader = func() (controller.Controller, error) {
		return controller.Controller{}, errors.New("fixture reload failure")
	}
	state.resumeStartupCleanups(t.Context(), t.Context(), true)
	pollDaemonTest(t, 30*time.Second, "startup cleanup completion after reload failure", func() bool {
		saved, err := store.LoadSessionRecord(child.ID)
		if err != nil || saved == nil || saved.State != core.SessionStateError {
			return false
		}
		removed := withOwner(state, func(owner *runtimeStateOwner) bool {
			return owner.lifecycle[child.ID] == nil
		})
		return removed && strings.Contains(logs.String(), "could not reload the controller after a lifecycle operation")
	})
	text := logs.String()
	if !strings.Contains(text, "level=ERROR msg=\"could not reload the controller after a lifecycle operation\"") {
		t.Fatalf("missing reload failure:\n%s", text)
	}
	if strings.Contains(text, "failed startup cleanup remains pending") {
		t.Fatalf("cleanup succeeded before the reload failed, but the waiter reported a pending retry:\n%s", text)
	}
}

func TestMoveDestinationCleanupReloadFailureAfterSuccessDoesNotReportPendingRetry(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	aws := newMoveAWSFixture(t, false)
	config := core.DefaultConfig()
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("move-cleanup-reload", core.DefaultWorkspaceID, core.SessionStateStopped)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	operation := controller.SourceRecoveryOperation(&session)
	operation.OperationID = "move-cleanup-reload"
	operation.Phase = core.MovePhaseCancelled
	instance := "i-0123456789abcdef0"
	runtime := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateAwsEc2{Region: "us-east-1", LaunchTemplate: "fixture", SSHUser: "ubuntu", AddressSource: core.AwsAddressSourcePublicDNS})
	operation.PreparedDestination = &core.PreparedMoveDestination{Runtime: runtime, State: core.PreparedDestinationStateCleanupPending{InstanceID: &instance}}
	if err := store.SaveMoveOperation(&operation); err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	state.controllerLoader = func() (controller.Controller, error) { return loaded, nil }
	if err := os.WriteFile(core.ConfigPath(), []byte("invalid = ["), 0o600); err != nil {
		t.Fatal(err)
	}
	state.resumeMoveDestinationCleanups(t.Context(), true)
	pollDaemonTest(t, 30*time.Second, "Move cleanup completion after reload failure", func() bool {
		saved, err := store.LoadMoveOperation(session.ID)
		if err != nil || saved == nil || saved.PreparedDestination == nil {
			return false
		}
		if _, released := saved.PreparedDestination.State.(core.PreparedDestinationStateReleased); !released {
			return false
		}
		removed := withOwner(state, func(owner *runtimeStateOwner) bool {
			return owner.lifecycle[session.ID] == nil
		})
		return removed && strings.Contains(logs.String(), "could not reload the controller after a lifecycle operation")
	})
	if !aws.saw("TerminateInstances", instance) || !aws.saw("DescribeInstances", instance) {
		t.Fatal("cleanup did not terminate and wait for the destination instance")
	}
	text := logs.String()
	if !strings.Contains(text, "level=ERROR msg=\"could not reload the controller after a lifecycle operation\"") {
		t.Fatalf("missing reload failure:\n%s", text)
	}
	if strings.Contains(text, "EC2 Move destination cleanup remains pending") {
		t.Fatalf("cleanup succeeded before the reload failed, but the waiter reported a pending retry:\n%s", text)
	}
	for _, notice := range noticeTexts(state) {
		if strings.Contains(notice, "EC2 destination cleanup will retry automatically") {
			t.Fatalf("cleanup succeeded before the reload failed, but the user was told it would retry: %q", notice)
		}
	}
}

func TestCancelledRestartIntentReleaseFailureLogsInfo(t *testing.T) {
	const marker = "MJ_TEST_CANCELLED_RESTART_RELEASE_FAILURE"
	if _, child := os.LookupEnv(marker); !child {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).Env(marker, "1").IsolatedStore(t.TempDir()))
		return
	}
	writer := store.InstallIsolatedTestWriter()
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	session := runtimeTestSession("restart-release", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	control := NewLifecycleControl()
	intent, err := store.BeginSessionRestart(session.ID, "release-test", control.Cancelled, true)
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	started, release := make(chan struct{}), make(chan struct{})
	result, err := state.startOrJoinLifecycleControlled(t.Context(), session.ID, lifecycleKindRestart, nil, nil, &control, func(_ context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		if err := state.bindRestartIntent(id, intent.OperationID); err != nil {
			return nil, err
		}
		close(started)
		<-release
		return nil, context.Canceled
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("restart did not start")
	}
	if err := state.CancelLifecycleWithIntent(t.Context(), session.ID); err != nil {
		t.Fatal(err)
	}
	if err := writer.Shutdown(); err != nil {
		t.Fatal(err)
	}
	close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	_, err = runtimeStateWaitLifecycleResult(ctx, result)
	if err == nil || !strings.Contains(err.Error(), "database writer") {
		t.Fatalf("caller error = %v", err)
	}
	foundError := false
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "session_id="+session.ID) && strings.Contains(line, "level=INFO msg=\"lifecycle operation cancelled\"") && strings.Contains(line, "database writer") {
			foundError = true
		}
	}
	if !foundError {
		t.Fatalf("missing cancelled intent-release log:\n%s", logs.String())
	}
}

func TestCancelledMoveValueKeepsItsErrorAtInfo(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	session := runtimeTestSession("cancelled-move", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	// A cancel that also met a real failure: the outcome says cancelled
	// and keeps only the failure's text.
	text := "destination cleanup failed: permission denied"
	result, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindMove, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		if !control.RequestCancel("person cancelled") {
			t.Error("cancel was refused")
		}
		return daemonLifecycleResultMove{value: core.MoveOutcome{SessionID: session.ID, Outcome: "cancelled", Error: &text}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err != nil {
		t.Fatal(err)
	}
	logText := logs.String()
	if strings.Contains(logText, "level=ERROR") || strings.Contains(logText, "level=WARN") {
		t.Fatalf("a cancelled Move logged WARN or ERROR:\n%s", logText)
	}
	found := false
	for _, line := range strings.Split(logText, "\n") {
		if strings.Contains(line, "level=INFO") && strings.Contains(line, "msg=\"lifecycle operation cancelled\"") && strings.Contains(line, "permission denied") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing INFO cancellation line with the error text:\n%s", logText)
	}
}

func TestFailedMoveAndFailedReloadAreBothReported(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	session := runtimeTestSession("failed-move-and-reload", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	state.controllerLoader = func() (controller.Controller, error) {
		return controller.Controller{}, errors.New("fixture reload failure")
	}
	message := "move destination failed"
	result, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindMove, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		return daemonLifecycleResultMove{value: core.MoveOutcome{SessionID: session.ID, Outcome: "failed", PublicError: &message}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The caller learns about the reload, as before this change.
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err == nil || !strings.Contains(err.Error(), "fixture reload failure") {
		t.Fatalf("want the reload failure returned, got %v", err)
	}
	moveLogged, reloadLogged := false, false
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, "msg=\"lifecycle operation failed\"") && strings.Contains(line, message) {
			moveLogged = true
		}
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, "msg=\"could not reload the controller after a lifecycle operation\"") {
			reloadLogged = true
		}
	}
	if !moveLogged || !reloadLogged {
		t.Fatalf("want both the Move failure and the reload failure at ERROR (move %v, reload %v):\n%s", moveLogged, reloadLogged, logs.String())
	}
}

func TestMoveInterruptedByDaemonExitLogsInfo(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	session := runtimeTestSession("move-yields-to-exit", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	result, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindMove, func(_ context.Context, _ *RuntimeState, _ string, control LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		control.interrupt()
		return daemonLifecycleResultMove{value: core.MoveOutcome{SessionID: session.ID, Outcome: "interrupted"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err != nil {
		t.Fatal(err)
	}
	logText := logs.String()
	if strings.Contains(logText, "level=ERROR") || strings.Contains(logText, "level=WARN") || !strings.Contains(logText, "level=INFO msg=\"lifecycle operation stopped by daemon exit\"") {
		t.Fatalf("want the daemon-exit INFO line for a Move that yielded:\n%s", logText)
	}
}

func TestFailedMoveWithoutPublicSentenceLogsItsStoredError(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	previous := slog.Default()
	logs := &lifecycleLogBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	session := runtimeTestSession("failed-move-reload", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	// An in-place Move that committed and whose replacement harness then
	// failed to reload has no public sentence, only its stored error.
	stored := "replacement harness failed to reload"
	result, err := state.startOrJoinLifecycle(t.Context(), session.ID, lifecycleKindMove, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		return daemonLifecycleResultMove{value: core.MoveOutcome{SessionID: session.ID, Outcome: "failed", Error: &stored}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=ERROR") && strings.Contains(line, "msg=\"lifecycle operation failed\"") && strings.Contains(line, stored) {
			found = true
		}
	}
	if !found {
		t.Fatalf("want the failed Move's ERROR line to carry its stored error:\n%s", logs.String())
	}
}

// A failure before the cleanup saves its release leaves the durable cleanup
// pending. The attempt writes no notice and logs one warning per cause, and
// the next attempt waits for the retry delay from the end of a slow attempt,
// although nothing advanced the Move's own time.
func TestMoveDestinationCleanupFailureBeforeReleaseRetriesPacedAndQuietly(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := captureLifecycleLogs(t)
	config := core.DefaultConfig()
	resumeMust(t, config.Save())
	session := runtimeTestSession("move-cleanup-load", core.DefaultWorkspaceID, core.SessionStateStopped)
	resumeMust(t, store.SaveSession(&session))
	savePendingMoveCleanup(t, session)
	operation, err := store.LoadMoveOperation(session.ID)
	resumeMust(t, err)
	// Old enough that only the retry's own clock can pace the next attempt.
	operation.UpdatedAt = core.FormatChronoRFC3339(time.Now().Add(-time.Hour))
	resumeMust(t, store.SaveMoveOperation(operation))
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	resumeMust(t, err)
	state.committed = committed
	// With a committed store subscription, the lifecycle's own reload reads
	// the valid config from disk; only the work's controller load fails.
	var loads atomic.Int32
	state.controllerLoader = func() (controller.Controller, error) {
		if loads.Add(1) == 1 {
			// A slow attempt: by its end, its start is an hour old.
			withOwner(state, func(owner *runtimeStateOwner) struct{} {
				owner.moveCleanups[session.ID].tried = time.Now().Add(-time.Hour)
				return struct{}{}
			})
		}
		return controller.Controller{}, errors.New("fixture controller load failure")
	}
	state.resumeMoveDestinationCleanups(t.Context(), true)
	checkCleanupNotices(t, state, session.ID, 0)
	state.resumeMoveDestinationCleanups(t.Context(), false)
	checkCleanupNotices(t, state, session.ID, 0)
	if got := loads.Load(); got != 1 {
		t.Errorf("attempts within the retry delay = %d, want 1", got)
	}
	state.resumeMoveDestinationCleanups(t.Context(), true)
	checkCleanupNotices(t, state, session.ID, 0)
	if got := loads.Load(); got != 2 {
		t.Errorf("attempts after an immediate retry = %d, want 2", got)
	}
	levels := map[string]int{}
	for _, line := range strings.Split(logs.String(), "\n") {
		if !strings.Contains(line, "session_id="+session.ID) {
			continue
		}
		if strings.Contains(line, "level=ERROR") {
			t.Errorf("retry logged at ERROR: %s", line)
		}
		if strings.Contains(line, `msg="EC2 Move destination cleanup remains pending; retry in 30s"`) {
			level, _, _ := strings.Cut(strings.SplitN(line, "level=", 2)[1], " ")
			levels[level]++
		}
	}
	if levels["WARN"] != 1 || levels["DEBUG"] != 1 {
		t.Errorf("pending retry lines by level = %v, want one WARN and one DEBUG:\n%s", levels, logs.String())
	}
	saved, err := store.LoadMoveOperation(session.ID)
	resumeMust(t, err)
	if _, ok := saved.PreparedDestination.State.(core.PreparedDestinationStateCleanupPending); !ok {
		t.Fatalf("destination retry state = %#v", saved.PreparedDestination.State)
	}
}

// A Move whose intent is gone leaves nothing to retry, so its failure is an
// ordinary one: the conversation is told and no retry is logged.
func TestMoveDestinationCleanupMissingIntentIsNotRetried(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := captureLifecycleLogs(t)
	config := core.DefaultConfig()
	resumeMust(t, config.Save())
	session := runtimeTestSession("move-cleanup-missing", core.DefaultWorkspaceID, core.SessionStateStopped)
	resumeMust(t, store.SaveSession(&session))
	savePendingMoveCleanup(t, session)
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	resumeMust(t, err)
	// The daemon's view still holds the cleanup that the store no longer has.
	stale := committed.Borrow()
	resumeMust(t, store.DeleteMoveOperation(session.ID))
	state.committed = async.NewWatchCell(stale)
	state.resumeMoveDestinationCleanups(t.Context(), true)
	checkCleanupNotices(t, state, session.ID, 1)
	text := logs.String()
	if !strings.Contains(text, `level=ERROR msg="lifecycle operation failed"`) || !strings.Contains(text, "Move cleanup intent missing") || strings.Contains(text, "cleanup remains pending") {
		t.Fatalf("unexpected missing-intent diagnostics:\n%s", text)
	}
}

// A startup cleanup that fails without saving is paced from the end of the
// attempt, so a slow attempt is not retried at the next tick.
func TestStartupCleanupRetryIsPacedFromTheEndOfTheAttempt(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	logs := captureLifecycleLogs(t)
	config := core.DefaultConfig()
	resumeMust(t, config.Save())
	session := runtimeTestSession("startup-cleanup-slow", core.DefaultWorkspaceID, core.SessionStateStartupCleanup)
	session.UpdatedAt = "2000-01-01T00:00:00Z"
	resumeMust(t, store.SaveSession(&session))
	state := testRuntimeStateLoadingTheStore(t)
	loaded, err := controller.ControllerLoad()
	resumeMust(t, err)
	// The work's controller load fails; the lifecycle's own reload succeeds.
	state.controllerLoader = func() (controller.Controller, error) { return loaded, nil }
	resumeMust(t, os.WriteFile(core.ConfigPath(), []byte("invalid = ["), 0o600))
	hold, refusal := state.sessionGate().TryEnterForeground(session.ID, "test hold", core.LifecycleOriginPerson)
	if refusal != nil {
		t.Fatal(refusal)
	}
	state.resumeStartupCleanups(t.Context(), t.Context(), true)
	// While the attempt waits, its start falls an hour behind.
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.startupCleanups[session.ID].tried = time.Now().Add(-time.Hour)
		return struct{}{}
	})
	hold.Release()
	checkCleanupNotices(t, state, session.ID, 0)
	state.resumeStartupCleanups(t.Context(), t.Context(), false)
	checkCleanupNotices(t, state, session.ID, 0)
	if attempts := strings.Count(logs.String(), `msg="lifecycle cleanup will retry"`); attempts != 1 {
		t.Fatalf("attempts within the retry delay = %d, want 1:\n%s", attempts, logs.String())
	}
}

func TestPhoneLifecycleFailureBeforeAcceptanceKeepsReferenceAndCause(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	state := testRuntimeState(t)
	logs, captured := captureFailureEvents(t)
	prepared, preparation := async.NewWatch[*async.Result[struct{}]](nil)
	defer prepared.Close()
	const id = "phone-preparation"
	session := runtimeTestSession(id, core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	started, err := state.admitPreparedLifecycle(t.Context(), id, lifecycleKindSuspend, lifecycleStartRequest("suspend", nil, nil), preparation, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
		return nil, fmt.Errorf("open checkout: %w", fs.ErrPermission)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer started.result.Close()
	_, err = started.accepted(t.Context())
	if err == nil || errors.Is(err, fs.ErrPermission) || errorChainText(err) != "open checkout: "+fs.ErrPermission.Error() {
		t.Fatalf("rebuilt failure = %v", err)
	}
	failure := phoneActionFailureOf(err)
	failure.log(71, nil)
	reference := started.receipt.OperationID
	if outcome := failure.outcome(actionReference(71)); reference == "" || outcome != (server.ActionOutcomeFailed{Reference: reference}) {
		t.Fatalf("outcome = %#v, want lifecycle reference %q", outcome, reference)
	}
	events := captured()
	if strings.Count(logs.String(), "level=ERROR") != 1 || !strings.Contains(logs.String(), "reference="+reference) || len(events) != 1 || events[0].Contexts.Mj.File != "daemon_lifecycle.go" || !slices.Contains(events[0].Contexts.Mj.ErrorClasses, "permission") {
		t.Fatalf("want one lifecycle ERROR and permission event: %s %+v", logs, events)
	}
}
