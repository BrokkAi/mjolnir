// Port of mj-daemon/src/daemon/tests.rs, lines 9655-9732 (dmn-t): a
// suspension intent that survives a restart, and a worker that cannot be
// contacted.

package daemon

import (
	"context"
	"errors"
	"log/slog"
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
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// recordFailedClose is `RuntimeState::record_failed_close`, a `cfg(test)`
// item of state.rs: it records why a suspension did not finish, as a close
// lifecycle's failure is recorded.
func (r *RuntimeState) recordFailedClose(ctx context.Context, sessionID string, reference string, failure *lifecycleFailure) {
	r.recordLifecycleFailure(ctx, sessionID, reference, failure, core.SessionFailureClose)
}

// recordSuspensionIntent leaves what a Suspend interrupted after its intent was
// saved leaves: the record Closing, with its close intent durable. It runs the
// step the suspend lifecycle runs, under the same session admission.
func (r *RuntimeState) recordSuspensionIntent(ctx context.Context, sessionID string) error {
	foreground, err := r.sessionGate().EnterForeground(ctx, sessionID, "suspend preparation", core.LifecycleOriginPerson, new(atomic.Bool), core.ProcessExecutor{})
	if err != nil {
		return err
	}
	defer foreground.Release()
	control := NewLifecycleControl()
	_, err = r.persistSuspensionIntent(ctx, sessionID, nil, nil, false, nil, core.CloseKindSuspend, &control)
	return err
}

func TestSuspensionIntentSurvivesRestartAndMissingWorkerReportsFailure(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_SUSPENSION_RESTART_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	log := core.NewCapturedLog()
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	ctx := t.Context()
	workspace, err := store.CreateWorkspace("Suspend restart")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	session := runtimeTestSession("restart-suspend", workspace.ID, core.SessionStateRunning)
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, session.ID)}
	oldFailure := "old connection failure"
	session.LastError = &oldFailure
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if err := state.recordSuspensionIntent(ctx, session.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if record := stored.Sessions.GetShared(session.ID); record == nil || record.State != core.SessionStateClosing {
		t.Fatalf("a prepared suspension leaves %+v, want closing", record)
	}
	reason := sessiontypes.LifecycleFailureReasonSuspendPending
	pending := lifecycleFailureOf(&errorContext{message: reason.String(), cause: errors.New("private SSH diagnostic"), value: reason})
	state.recordFailedClose(ctx, session.ID, "lifecycle-pending-stop", &pending)
	retained, err := store.ReadDurableSessionRecord(session.ID)
	if err != nil || retained == nil {
		t.Fatalf("the durable record: %v, %v", retained, err)
	}
	if retained.State != core.SessionStateClosing {
		t.Fatalf("state = %v, want closing", retained.State)
	}
	notice, ok := retained.PublicError()
	if !ok {
		t.Fatal("the retained record has no public error")
	}
	if !strings.Contains(notice, "Try again to continue") {
		t.Fatalf("%s", notice)
	}
	if !strings.Contains(notice, "lifecycle-pending-stop") {
		t.Fatalf("%s", notice)
	}
	if strings.Contains(notice, "private SSH diagnostic") {
		t.Fatalf("%s", notice)
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(InterruptedSuspendSessionIDs(&loaded), session.ID) {
		t.Fatal("the interrupted suspension is not listed for recovery")
	}
	// A new runtime has no in-memory requests from the earlier daemon.
	restarted := testRuntimeStateLoadingTheStore(t)
	suspendCtx, cancelSuspend := context.WithTimeout(ctx, 15*time.Second)
	defer cancelSuspend()
	failure := restarted.SuspendSession(suspendCtx, session.ID)
	if suspendCtx.Err() != nil {
		t.Fatalf("the restarted suspension did not end in time: %v", failure)
	}
	if failure == nil {
		t.Fatal("suspending a session whose worker is missing must fail")
	}
	restored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	record := restored.Sessions.GetShared(session.ID)
	if record == nil {
		t.Fatal("the session was dropped")
	}
	if !reflect.DeepEqual(record.Target, session.Target) {
		t.Fatalf("target = %+v, want %+v", record.Target, session.Target)
	}
	if record.State != core.SessionStateError {
		t.Fatalf("state = %v, want error", record.State)
	}
	message, ok := record.PublicError()
	if !ok {
		t.Fatal("the failed suspension recorded no public error")
	}
	if !strings.Contains(message, "could not contact the worker") {
		t.Fatalf("%s", message)
	}
	if !strings.Contains(message, "Resume the session") {
		t.Fatalf("%s", message)
	}
	if !strings.Contains(message, "Reference ") {
		t.Fatalf("%s", message)
	}
	if !strings.HasPrefix(message, core.CloseFailurePrefix) {
		t.Fatalf("%s", message)
	}
	if restarted.CloseIsRequested(session.ID) {
		t.Fatal("a failed suspension leaves its close requested")
	}
	diagnostic := log.At(slog.LevelWarn)
	if !slices.ContainsFunc(diagnostic, func(line string) bool {
		return strings.Contains(line, "suspension failure worker diagnostic") &&
			strings.Contains(line, "worker_pids=[]") &&
			strings.Contains(line, "recorded no startup step")
	}) {
		t.Fatalf("%q", diagnostic)
	}
	if !slices.ContainsFunc(diagnostic, func(line string) bool {
		return strings.Contains(line, `phase="lease worker connection"`) ||
			strings.Contains(line, `phase="wait for session actor"`)
	}) {
		t.Fatalf("%q", diagnostic)
	}
	if _, err := os.Stat(filepath.Join(root, session.ID)); err == nil {
		t.Fatal("diagnosis must not create worker state")
	}
}
