// Port of the suspend and close tests of mj-daemon/src/daemon/tests.rs from
// `close_refuses_real_worker_starting_without_holding_barrier` through
// `close_of_parked_owning_child_rolls_back_after_checkpoint_only_start_fails`
// (Rust lines 19527-21065), `suspend_error_owner_refuses_live_monitor` (22851)
// and `suspend_dead_error_owner` (22855; dmn-t). `suspend_real_worker_proxy_child`
// and `atomic_suspend_stand_in_case` are in daemon_tests_atomic_suspend_test.go.
// Tests that Rust runs in a child of the test binary run here in a child of
// the Go test binary (`isolatedTestStore`, `inIsolatedParkedTest`).

package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	schema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// suspendTestBound bounds every wait of these tests, so a suspend that never
// answers fails the test instead of hanging it. It is not the production
// timeout under test.
const suspendTestBound = 60 * time.Second

// suspendRuntimeOverManager is `Arc::new(RuntimeState::new_with_controller_loader(
// channels.control.clone(), Controller::load().unwrap(), gate,
// upgrades.observer(), Vec::new(), Controller::load))` over a real session
// manager.
func suspendRuntimeOverManager(t *testing.T, channels *sessionruntime.SessionManagerChannels) *RuntimeState {
	t.Helper()
	gate := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, gate)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatalf("load the controller: %v", err)
	}
	return runtimeStateNewWithControllerLoader(channels.Control, loaded, gate, upgrades.Observer(), nil, controller.ControllerLoad)
}

// suspendProxyTarget is the relay target of a worker the real worker proxy
// (`TestSuspendRealWorkerProxyChild`, in daemon_tests_atomic_suspend_test.go)
// carries: `sh -c '"$0" --exact suspend_real_worker_proxy_child --nocapture |
// grep --line-buffered "^{"'` run on this test binary, with the worker root
// in the environment.
func suspendProxyTarget(t *testing.T, id string, root string) sessiontypes.RelaySessionTarget {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The relay client parses every stdout line as JSON, so the test
	// framework's own progress lines are dropped before they reach it.
	script := "\"$0\" -test.run '^TestSuspendRealWorkerProxyChild$' -test.v | grep --line-buffered '^{'"
	spec := core.NewCommandSpec("sh", []string{"-c", script, executable}).WithPurpose("test suspend proxy")
	spec.Env[suspendProxyRootEnv] = root
	return sessiontypes.RelaySessionTarget{SessionID: id, Spec: spec}
}

// Hard-won: #1765: a worker starting a turn must not be interrupted by suspend.
func TestCloseRefusesRealWorkerStartingWithoutHoldingBarrier(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	const id = "suspend-real-worker"
	ctx, cancel := context.WithTimeout(t.Context(), 2*suspendTestBound)
	defer cancel()
	directory := t.TempDir()
	root := filepath.Join(directory, id)
	relay, err := worker.DurableRelayOpen(root, id, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationSessionOpened{
		NativeSessionID:               "native",
		Resumed:                       true,
		NativeContinuityLost:          false,
		ReplacedUnusedNativeSessionID: nil,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []schema.SessionConfigOption{}}); err != nil {
		t.Fatal(err)
	}
	submitted := relay.Handle(core.RelayRequestEnvelope{
		RequestID:       "seed-prompt",
		ProtocolVersion: core.RelayProtocolVersion,
		Request: core.RelayRequestSubmit{
			CommandID: "queued-before-suspend",
			Command: core.RelayCommandPrompt{Prompt: []schema.ContentBlock{
				{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: "still queued"}},
			}},
		},
	})
	if _, ok := submitted.Body.(core.RelayResponseBodyOk); !ok {
		t.Fatalf("the seed prompt was not accepted: %+v", submitted)
	}
	// Rust's `drop(relay)`: the real worker opens the journal next.
	relay.Shutdown()
	launch, err := core.SerdeJSON(map[string]any{
		"session_id": id, "run_mode": core.WorkerRunModeCheckpointOnly, "harness": "codex",
		"harness_home": directory, "bridge_command": "/usr/bin/false", "bridge_args": []string{},
		"environment": map[string]string{}, "cwd": directory,
		"execution_policy": core.ExecutionPolicyUnconstrained,
	})
	if err != nil {
		t.Fatal(err)
	}
	var config core.WorkerLaunchConfig
	if err := json.Unmarshal(launch, &config); err != nil {
		t.Fatal(err)
	}
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan error, 1)
	go func() { workerDone <- worker.RunDaemon(workerCtx, root, config) }()
	workerFinished := false
	defer func() {
		stopWorker()
		if !workerFinished {
			<-workerDone //nolint:errcheck // the stop this asked for
		}
	}()
	for deadline := time.Now().Add(suspendTestBound); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(root, "control.sock")); err == nil {
			break
		}
		select {
		case result := <-workerDone:
			workerFinished = true
			t.Fatalf("worker failed to start: %v", result)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker never accepted")
		}
	}
	record := runtimeTestSession(id, "default", core.SessionStateRunning)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	record.Checkpoint = nil
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	channels, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatalf("spawn the session manager: %v", err)
	}
	t.Cleanup(channels.Shutdown.Close)
	if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{suspendProxyTarget(t, id, root)}); err != nil {
		t.Fatalf("send the relay target: %v", err)
	}
	handle, err := channels.Control.WaitForSession(ctx, id, suspendTestBound)
	if err != nil {
		t.Fatalf("the real worker's session: %v", err)
	}
	state := suspendRuntimeOverManager(t, channels)
	err = state.SuspendSessionWithConsent(ctx, id, core.SuspendConsent{WithoutCheckpoint: true})
	if err == nil {
		t.Fatal("suspend over a queued prompt was accepted")
	}
	if message := errorChainText(err); !strings.Contains(message, "queued prompt") && !strings.Contains(message, "prompt is active") {
		t.Fatalf("suspend error = %q, want the active prompt refusal", message)
	}
	if got, found := resumeDurableState(t, id); !found || got != core.SessionStateRunning {
		t.Fatalf("session state = %v (found %v), want Running", got, found)
	}
	for deadline := time.Now().Add(suspendTestBound); ; time.Sleep(10 * time.Millisecond) {
		if handle.SyncNow(ctx) == nil {
			if snapshot := handle.CurrentView().Snapshot; snapshot != nil && snapshot.Operational.Get().CheckpointBarrier == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("refused reservation must not hold a barrier")
		}
	}
	select {
	case result := <-workerDone:
		workerFinished = true
		t.Fatalf("the worker ended: %v", result)
	default:
	}
	if err := channels.Shutdown.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestCloseWithoutCheckpointRefusalLeavesSessionRunning(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	const sessionID = "daemon-without-checkpoint-refusal"
	record := runtimeTestSession(sessionID, "default", core.SessionStateRunning)
	record.Checkpoint = nil
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}

	state := testRuntimeStateLoadingTheStore(t)
	preflight, err := state.TerminalSuspendPreflight(ctx, sessionID, client.SuspendPreflightRequest{
		DryRun:            false,
		WithoutCheckpoint: true,
		HistoryOnly:       false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if preflight.ExistingCheckpoint != nil {
		t.Fatalf("the preflight reports a checkpoint: %+v", preflight.ExistingCheckpoint)
	}

	consent := core.SuspendConsent{
		WithoutCheckpoint:   true,
		ConfirmNoCheckpoint: false,
		HistoryOnly:         false,
	}
	err = state.SuspendSessionWithConsent(ctx, sessionID, consent)
	if err == nil || !strings.Contains(errorChainText(err), "No verified checkpoint exists") {
		t.Fatalf("expected refusal, got: %v", err)
	}
	// `suspend_session_with_consent` awaited `started.result`, which only
	// resolves after lifecycle completion (and any failure recording).
	running := withOwner(state, func(owner *runtimeStateOwner) bool {
		active := owner.lifecycle[sessionID]
		return active != nil && active.isRunning()
	})
	if running {
		t.Fatal("refused suspend lifecycle must be finished once wait_lifecycle_result returns")
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	stored := loaded.State.Sessions.GetShared(sessionID)
	if stored == nil {
		t.Fatalf("session %s is not in the store", sessionID)
	}
	if stored.State != core.SessionStateRunning {
		t.Fatalf("refused without_checkpoint must not transition session to Closing: state = %v", stored.State)
	}
	if stored.LastError != nil {
		t.Fatalf("pre-acceptance suspend refusal must not stamp last_error onto a live session: %q", *stored.LastError)
	}
}

func TestTerminalSuspendPreflightRunsDuringDrainWithoutAdmission(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	const sessionID = "daemon-suspend-preflight-machine"
	record := runtimeTestSession(sessionID, "default", core.SessionStateRunning)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}

	state := testRuntimeStateLoadingTheStore(t)
	api := startTestDashboardHTTPAPI(t, state)
	core.UpgradeGate().BeginDraining()
	preflight, err := api.HTTP.SuspendPreflight(ctx, sessionID, client.SuspendPreflightRequest{
		DryRun:            false,
		WithoutCheckpoint: false,
		HistoryOnly:       false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if labels := core.UpgradeGate().ActiveLabels(); len(labels) != 0 {
		t.Fatalf("the preflight held upgrade admission: %v", labels)
	}
	if preflight.SessionID != sessionID {
		t.Fatalf("preflight session = %q, want %q", preflight.SessionID, sessionID)
	}
	api.Stop(t)
}

// Hard-won: #1679: an idle child made its parent's suspend ask for confirmation.
func TestSuspendPreflightRoutesWarnOnlyAboutUnfinishedBorrowedChildren(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	const (
		parent                 = "preflight-parent"
		cleanParent            = "preflight-clean"
		activeChild            = "preflight-working"
		idleChildWithDescendat = "preflight-branch"
		activeDescendant       = "preflight-grandchild"
	)
	for _, id := range []string{parent, cleanParent} {
		session := runtimeTestSession(id, "default", core.SessionStateRunning)
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range []struct {
		id               string
		parent           string
		status           core.SessionState
		ownsEnvironment  bool
		orchestratorFlag bool
	}{
		{"preflight-parked", cleanParent, core.SessionStateParked, false, false},
		{"preflight-idle", cleanParent, core.SessionStateRunning, false, false},
		{activeChild, parent, core.SessionStateRunning, false, false},
		{idleChildWithDescendat, parent, core.SessionStateRunning, false, true},
		{activeDescendant, idleChildWithDescendat, core.SessionStateRunning, false, false},
		{"preflight-owned", parent, core.SessionStateProvisioning, true, false},
	} {
		relation := runtimeTestSubagent(entry.id, entry.parent)
		relation.Orchestrator = entry.orchestratorFlag
		session := runtimeTestSession(entry.id, "default", entry.status)
		resumeRegisterSubagent(t, &session, relation, entry.ownsEnvironment)
	}

	state := testRuntimeStateLoadingTheStore(t)
	for _, entry := range []struct {
		id      string
		working bool
	}{
		{parent, true},
		{cleanParent, false},
		{activeChild, true},
		{idleChildWithDescendat, false},
		{activeDescendant, true},
		{"preflight-idle", false},
		{"preflight-owned", true},
	} {
		view := readyStartupView()
		if entry.working {
			view.Snapshot.Operational.Mut().HarnessTurn = &core.HarnessTurn{StartedAtMs: 1}
		}
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.publishView(entry.id, view)
			return struct{}{}
		})
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	api := startTestDashboardHTTPAPIOn(t, state, listener)
	public, err := client.NewHttpDaemonClient("http://"+address, "public-test-token")
	if err != nil {
		t.Fatal(err)
	}
	clean, err := api.HTTP.SuspendPreflight(ctx, cleanParent, client.SuspendPreflightRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if clean.HasBlockers() {
		t.Fatalf("the clean parent has blockers: %+v", clean)
	}
	if clean.HasWarnings() {
		t.Fatalf("the clean parent has warnings: %+v", clean)
	}
	fromTerminal, err := api.HTTP.SuspendPreflight(ctx, parent, client.SuspendPreflightRequest{})
	if err != nil {
		t.Fatal(err)
	}
	fromPublic, err := client.HttpGetJSON[core.SuspendPreflight](ctx, public, "/api/v1/sessions/"+parent+"/suspend-preflight")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromTerminal, fromPublic) {
		t.Fatalf("the terminal and public preflights differ:\n%+v\n%+v", fromTerminal, fromPublic)
	}
	if want := []string{activeDescendant, activeChild}; !reflect.DeepEqual(fromTerminal.ChildrenNotHandedBack, want) {
		t.Fatalf("children not handed back = %v, want %v", fromTerminal.ChildrenNotHandedBack, want)
	}
	if !fromTerminal.Interrupting {
		t.Fatal("a parent with a working child is not interrupting")
	}
	if fromTerminal.OwningChildrenToSuspend != 1 {
		t.Fatalf("owning children to suspend = %d, want 1", fromTerminal.OwningChildrenToSuspend)
	}
	api.Stop(t)
}

// A borrower that is not idle must block checkout edits, not be repaired under.
func TestResolveSuspendBlockersRefusesNonIdleBorrower(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	const (
		parent   = "resolve-parent"
		borrower = "resolve-borrower"
	)
	parentSession := runtimeTestSession(parent, "default", core.SessionStateParked)
	resumeSaveSession(t, &parentSession)
	borrowerSession := runtimeTestSession(borrower, "default", core.SessionStateProvisioning)
	resumeRegisterSubagent(t, &borrowerSession, runtimeTestSubagent(borrower, parent), false)

	// Keep the upgrade coordinator: dropping it closes the session gate.
	state, _, _ := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	_, err := state.ResolveSuspendBlockers(ctx, parent)
	if err == nil {
		t.Fatal("a provisioning borrower must refuse remediation")
	}
	message := errorChainText(err)
	want := fmt.Sprintf("Cannot fix suspend blockers while sub-agent %s (%s) is Provisioning.", borrower, borrower)
	if !strings.Contains(message, want) {
		t.Fatalf("error = %q, want it to contain %q", message, want)
	}
	stored, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got := stored.Sessions.GetShared(parent); got == nil || got.State != core.SessionStateParked {
		t.Fatalf("the parent after the refusal = %+v, want Parked", got)
	}
	if got := stored.Sessions.GetShared(borrower); got == nil || got.State != core.SessionStateProvisioning {
		t.Fatalf("the borrower after the refusal = %+v, want Provisioning", got)
	}
}

func TestParentInvokedSuspendLeavesOwnedGrandchildrenRunning(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	workspace, err := store.CreateWorkspace("Cascade scope")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("parent", workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	for _, entry := range [][2]string{{"child", "parent"}, {"grandchild", "child"}} {
		child := runtimeTestSession(entry[0], workspace.ID, core.SessionStateRunning)
		child.Target = nil
		relation := runtimeTestSubagent(entry[0], entry[1])
		relation.Orchestrator = entry[0] == "child"
		resumeRegisterSubagent(t, &child, relation, true)
	}
	state := testRuntimeStateLoadingTheStore(t)
	started, err := state.startSuspendSessionOrigin(ctx, "child", core.SuspendConsent{}, NewLifecycleControl(), suspendInvocationParent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitStartedLifecycle(ctx, started); err != nil {
		t.Fatal(err)
	}
	if got, found := resumeDurableState(t, "child"); !found || got != core.SessionStateStopped {
		t.Fatalf("child state = %v (found %v), want Stopped", got, found)
	}
	if got, found := resumeDurableState(t, "grandchild"); !found || got != core.SessionStateRunning {
		t.Fatalf("grandchild state = %v (found %v), want Running", got, found)
	}
}

// deadBorrowerSuspendCase is `dead_borrower_suspend_case`. name is the Rust
// test's name.
func deadBorrowerSuspendCase(t *testing.T, name string, initial core.SessionState, recovery bool) {
	t.Helper()
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	root := t.TempDir()
	const (
		parentID = "11111111111111111111111111111111"
		id       = "22222222222222222222222222222222"
	)
	workerRoot := filepath.Join(root, id)
	if err := os.MkdirAll(workerRoot, 0o777); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf 'dead\\n'\n"
	if name == "suspend_disconnected_alive_borrower" {
		script = "#!/bin/sh\nprintf 'alive\\n'\n"
	}
	core.InstallScriptOnlyFake(workerRoot, "hel", script)
	workspace, err := store.CreateWorkspace("Dead borrower")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, parentID)}
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(id, workspace.ID, initial)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, id)}
	if name == "suspend_dead_error_owner" {
		resumeSaveSession(t, &child)
	} else {
		relation := runtimeTestSubagent(id, parentID)
		if err := store.SaveSubagentSession(&child, &relation); err != nil {
			t.Fatal(err)
		}
	}
	if name == "suspend_recovery_preserves_durable_suspend" {
		connection, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
		if err != nil {
			t.Fatal(err)
		}
		_, execErr := connection.Exec("UPDATE sessions SET close_kind='suspend' WHERE session_id=?1", id)
		if closeErr := connection.Close(); execErr == nil {
			execErr = closeErr
		}
		if execErr != nil {
			t.Fatal(execErr)
		}
	}
	channels, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatalf("spawn the session manager: %v", err)
	}
	t.Cleanup(channels.Shutdown.Close)
	if initial != core.SessionStateDisconnected && name != "suspend_dead_error_owner" {
		if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{{
			SessionID: id,
			Spec:      core.NewCommandSpec("sh", []string{"-c", "exit 1"}),
		}}); err != nil {
			t.Fatalf("send the relay target: %v", err)
		}
		if _, err := channels.Control.WaitForSession(ctx, id, suspendTestBound); err != nil {
			t.Fatalf("the borrower's session: %v", err)
		}
	}
	state := suspendRuntimeOverManager(t, channels)
	var result error
	switch {
	case recovery:
		_, result = state.recoverSuspension(ctx, id, nil)
	case name == "suspend_dead_error_owner":
		result = state.SuspendSessionWithConsent(ctx, id, core.SuspendConsent{WithoutCheckpoint: true, ConfirmNoCheckpoint: true})
	default:
		result = state.SuspendSession(ctx, id)
	}
	if ctx.Err() != nil {
		t.Fatalf("dead borrower suspend must finish: %v", ctx.Err())
	}
	if name == "suspend_disconnected_alive_borrower" {
		if result == nil {
			t.Fatal("suspend of an alive disconnected borrower succeeded")
		}
		if got, found := resumeDurableState(t, id); !found || got != core.SessionStateDisconnected {
			t.Fatalf("borrower state = %v (found %v), want Disconnected", got, found)
		}
		return
	}
	if result != nil {
		t.Fatalf("suspend of a dead borrower failed: %v", errorChainText(result))
	}
	if got, found := resumeDurableState(t, id); !found || got != core.SessionStateStopped {
		t.Fatalf("borrower state = %v (found %v), want Stopped", got, found)
	}
	if name == "suspend_dead_borrower_standalone" || recovery {
		snapshot, err := store.ActorSubmissionCheck(id, nil)
		if err != nil {
			t.Fatal(err)
		}
		expected := core.CloseKindClose
		if name == "suspend_recovery_preserves_durable_suspend" {
			expected = core.CloseKindSuspend
		}
		if snapshot.CloseKind == nil || *snapshot.CloseKind != expected {
			t.Fatalf("close kind = %v, want %v", snapshot.CloseKind, expected)
		}
		wantDisposition := core.RecipientDispositionClosedForGood
		if expected == core.CloseKindSuspend {
			wantDisposition = core.RecipientDispositionResumable
		}
		if got := core.RecipientDispositionOf(snapshot.State, snapshot.CloseKind, nil, snapshot.Archived, snapshot.IsSubagent, snapshot.ResumeWithParent); got != wantDisposition {
			t.Fatalf("disposition = %v, want %v", got, wantDisposition)
		}
	}
}

// Hard-won: #1765: fresh disconnected suspend proceeds only when the worker is confirmed dead.
func TestSuspendDisconnectedDeadBorrower(t *testing.T) {
	skipLocalBareOnWindows(t)
	deadBorrowerSuspendCase(t, "suspend_disconnected_dead_borrower", core.SessionStateDisconnected, false)
}

// Hard-won: #1765: fresh disconnected suspend must not guess that an alive worker is dead.
func TestSuspendDisconnectedAliveBorrower(t *testing.T) {
	skipLocalBareOnWindows(t)
	deadBorrowerSuspendCase(t, "suspend_disconnected_alive_borrower", core.SessionStateDisconnected, false)
}

// Hard-won: #1765: interrupted borrower Closing must recover a dead worker.
func TestSuspendDeadBorrowerRecovery(t *testing.T) {
	skipLocalBareOnWindows(t)
	deadBorrowerSuspendCase(t, "suspend_dead_borrower_recovery", core.SessionStateClosing, true)
}

func TestSuspendRecoveryPreservesDurableSuspend(t *testing.T) {
	skipLocalBareOnWindows(t)
	deadBorrowerSuspendCase(t, "suspend_recovery_preserves_durable_suspend", core.SessionStateDestroying, true)
}

// Hard-won: #1765: a standalone retry of Closing must recover a dead borrower.
func TestSuspendDeadBorrowerStandalone(t *testing.T) {
	skipLocalBareOnWindows(t)
	deadBorrowerSuspendCase(t, "suspend_dead_borrower_standalone", core.SessionStateClosing, false)
}

// Hard-won: #1765: an Error borrower with a dead worker must still suspend.
func TestSuspendDeadErrorBorrower(t *testing.T) {
	skipLocalBareOnWindows(t)
	deadBorrowerSuspendCase(t, "suspend_dead_error_borrower", core.SessionStateError, false)
}

// Hard-won: #1765: an Error owner with a confirmed-dead worker can suspend.
func TestSuspendDeadErrorOwner(t *testing.T) {
	skipLocalBareOnWindows(t)
	deadBorrowerSuspendCase(t, "suspend_dead_error_owner", core.SessionStateError, false)
}

// A close interrupted before a Move installs its target is recovered
// through the exact request persisted with the operation.
func seedTargetlessMoveClose(t *testing.T, session *core.SessionRecord) {
	t.Helper()
	op := retainedStartupTestMove(session)
	op.OperationID = "move-" + session.ID
	parkedMust(t, store.SaveMoveOperation(&op))
	parkedMust(t, store.SaveSuspensionIntent(session, nil, &core.SuspendConsent{}))
}

// Hard-won: #1765: mail queued after the suspend cut must survive recovery.
func TestCloseRecoveryWithPublishedGenerationPreservesPendingMail(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	workspace, err := store.CreateWorkspace("Recovery mail")
	if err != nil {
		t.Fatal(err)
	}
	const id = "11111111111111111111111111111111"
	session := runtimeTestSession(id, workspace.ID, core.SessionStateClosing)
	session.Target = nil
	resumeSaveSession(t, &session)
	seedTargetlessMoveClose(t, &session)
	connection, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := connection.Close(); err != nil {
			t.Errorf("close the store database: %v", err)
		}
	}()
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{"INSERT INTO session_suspend_generations(session_id,generation) VALUES (?1,1)", []any{id}},
		{"INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,created_at) VALUES ('pending',?1,'{}',0,'now')", []any{id}},
	} {
		if _, err := connection.Exec(statement.query, statement.args...); err != nil {
			t.Fatalf("%s: %v", statement.query, err)
		}
	}
	state := testRuntimeStateLoadingTheStore(t)
	if _, err := state.recoverSuspension(ctx, id, nil); err != nil {
		t.Fatal(errorChainText(err))
	}
	if got, found := resumeDurableState(t, id); !found || got != core.SessionStateStopped {
		t.Fatalf("session state = %v (found %v), want Stopped", got, found)
	}
	var count int64
	if err := connection.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE event_key='pending' AND accepted_at IS NULL").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("pending mail rows = %d, want 1", count)
	}
}

func TestInterruptedParentSuspendRecoveryCascadesToOwnedChildrenAndKeepsResumeFlag(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	workspace, err := store.CreateWorkspace("Recovery cascade")
	if err != nil {
		t.Fatal(err)
	}
	const (
		parentID       = "11111111111111111111111111111111"
		pendingChildID = "22222222222222222222222222222222"
		closingChildID = "33333333333333333333333333333333"
	)
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	parent.Target = nil
	resumeSaveSession(t, &parent)
	for _, entry := range []struct {
		id         string
		state      core.SessionState
		resumeFlag bool
	}{
		{pendingChildID, core.SessionStateProvisioning, false},
		{closingChildID, core.SessionStateClosing, true},
	} {
		child := runtimeTestSession(entry.id, workspace.ID, entry.state)
		child.Target = nil
		relation := runtimeTestSubagent(entry.id, parentID)
		relation.ResumeWithParent = entry.resumeFlag
		resumeRegisterSubagent(t, &child, relation, true)
		if entry.id == closingChildID {
			seedTargetlessMoveClose(t, &child)
		}
	}
	parent.State = core.SessionStateClosing
	resumeSaveLifecycleSession(t, &parent)
	seedTargetlessMoveClose(t, &parent)

	state := testRuntimeStateLoadingTheStore(t)
	if _, err := state.recoverSuspension(ctx, closingChildID, nil); err != nil {
		t.Fatal(errorChainText(err))
	}
	if _, err := state.recoverSuspension(ctx, parentID, nil); err != nil {
		t.Fatal(errorChainText(err))
	}

	for _, id := range []string{parentID, pendingChildID, closingChildID} {
		if got, found := resumeDurableState(t, id); !found || got != core.SessionStateStopped {
			t.Fatalf("%s should finish stopping during recovery: state = %v (found %v)", id, got, found)
		}
	}
	for _, id := range []string{pendingChildID, closingChildID} {
		relation, err := store.LoadSubagent(id)
		if err != nil {
			t.Fatal(err)
		}
		if relation == nil || !relation.ResumeWithParent {
			t.Fatalf("%s should preserve resume_with_parent after recovery: %+v", id, relation)
		}
	}
}

func TestSpawnOrchestratorChecksDestinationAndPersistsOnlyExplicitRepositoryBundles(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "linux.test", Os: core.SshHostOsPosix}, Permissions: core.PermissionModeGuardian, WorkspacePrefix: ".local/share/hel/workspaces"}
	for _, id := range []string{"container", "disabled"} {
		template, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind": "local-podman"}`))
		if err != nil {
			t.Fatal(err)
		}
		config.Targets[id] = template
	}
	config.DisabledTargets["disabled"] = struct{}{}
	// Loading adds the default local targets, and on macOS `apple-container`
	// sorts before "container". Save them turned off so the refusal below
	// names the container target this test configures on every platform.
	config = config.WithLocalTargets()
	for id := range config.DefaultTargets {
		config.DisabledTargets[id] = struct{}{}
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Orchestrator placement")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "11111111111111111111111111111111"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	parent.Subagents = &policy
	resumeSaveSession(t, &parent)
	runtime := testRuntimeStateLoadingTheStore(t)
	str := func(value string) *string { return &value }
	repos := func(values ...string) *[]string {
		list := append([]string{}, values...)
		return &list
	}
	urls := []string{"https://github.com/example/p1.git"}
	for _, entry := range []struct {
		target *string
		repos  *[]string
		err    string
	}{
		{str("unknown"), nil, "unknown runtime"},
		{str("disabled"), nil, "turned off"},
		{nil, repos(urls...), "use container target \"container\""},
		{str("container"), nil, "no cloneable project bundle"},
		{str("container"), repos(), "at least one repository URL"},
		// Reaching selection with no attached backend proves both project
		// creation and duplicate resolution ran on the explicit container.
		{str("container"), repos(urls...), "placement backend is unavailable"},
		{str("container"), repos(urls...), "placement backend is unavailable"},
	} {
		request := core.SubagentToolRequest{
			RequestID:            "spawn-orchestrator-preflight",
			OriginatingCommandID: nil,
			CreatedAtMs:          0,
			Action: core.SubagentToolActionSpawnOrchestrator{
				TaskName:            "orchestrate",
				Instructions:        "coordinate",
				Target:              entry.target,
				Repos:               entry.repos,
				NoGithubCredentials: false,
			},
		}
		_, failure := runtime.startOrchestratorSession(ctx, parentID, request, nil)
		if failure == nil {
			t.Fatalf("the spawn (target %v, repos %v) was accepted, want %q", entry.target, entry.repos, entry.err)
		}
		if !strings.Contains(errorChainText(failure), entry.err) {
			t.Fatalf("the spawn failed with %q, want it to contain %q", errorChainText(failure), entry.err)
		}
	}
	catalog, err := store.ReadProjectCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Projects) != 1 {
		t.Fatalf("project catalog = %+v, want exactly one project", catalog.Projects)
	}
}

// The orchestrator a parent spawns is sized from the bundle it is created
// with, ahead of the destination target's default and the host's remembered
// row -- the same resolution list_targets reports for that target. Bundle
// sizes below the useful minimum are refused by config validation now, so
// the spawn probe uses a plain (sizeless) bundle on a target configured
// below the minimum: a spawn sized from the baseline or the remembered row
// instead would pass the minimum check and fail later at placement.
func TestSpawnOrchestratorSizesTheChildFromTheParentBundleDefault(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	template, err := core.UnmarshalTargetTemplateJSON([]byte(`{"kind": "local-podman", "cpus": "1", "memory": "2g"}`))
	if err != nil {
		t.Fatal(err)
	}
	config.Targets["container"] = template
	bundleCPUs, bundleMemory := "20", "64g"
	github := "https://github.com/example/p1.git"
	config.Bundles["sized"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		CPUs:         &bundleCPUs,
		Memory:       &bundleMemory,
	}
	config.Bundles["plain"] = core.ProjectBundle{
		PrimaryRepo:  "app",
		Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
	}
	config = config.WithLocalTargets()
	for id := range config.DefaultTargets {
		config.DisabledTargets[id] = struct{}{}
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("Sized orchestrator")
	if err != nil {
		t.Fatal(err)
	}
	const parentID = "11111111111111111111111111111111"
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	parent.Subagents = &policy
	parent.BundleID = "plain"
	parent.Project = &core.ProjectBundleSnapshot{
		Bundle: core.ProjectBundle{
			PrimaryRepo:  "app",
			Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}},
		},
		Identities:     map[string]core.RepositoryIdentity{"app": core.RepositoryIdentityFromRemote(github)},
		NetworkSources: map[string]core.NetworkGitSource{},
	}
	resumeSaveSession(t, &parent)
	runtime := testRuntimeStateLoadingTheStore(t)

	// The sizing the spawn uses for this target resolves to the bundle
	// default even with a remembered row on the host.
	metadata := wiretypes.RuntimeMetadata{}
	metadata.ContainerSizes.Insert("local", core.HostContainerSize{Cpus: 6, MemoryBytes: 64 << 30})
	sizing, sized := snapshotTargetContainerSizing(template, &metadata, nil, config.BundleContainerSize("sized"))
	if !sized {
		t.Fatal("the container target has no sizing")
	}
	if want := (core.HostContainerSize{Cpus: 20, MemoryBytes: 64 << 30}); sizing.def != want || sizing.source != core.ContainerSizeSourceBundle {
		t.Fatalf("sizing = %+v (%s), want the bundle default %+v (bundle)", sizing.def, sizing.source, want)
	}

	target := "container"
	request := core.SubagentToolRequest{
		RequestID:            "spawn-orchestrator-sized",
		OriginatingCommandID: nil,
		CreatedAtMs:          0,
		Action: core.SubagentToolActionSpawnOrchestrator{
			TaskName:     "orchestrate",
			Instructions: "coordinate",
			Target:       &target,
		},
	}
	_, failure := runtime.startOrchestratorSession(ctx, parentID, request, nil)
	if failure == nil {
		t.Fatal("the spawn was accepted, want the bundle-sized minimum refusal")
	}
	if text := errorChainText(failure); !strings.Contains(text, "at least 2 CPUs") || strings.Contains(text, "placement backend") {
		t.Fatalf("the spawn failed with %q, want the minimum-size refusal from the resolved default", text)
	}
}

func TestSpawnOrchestratorCloseClearsResumeForAnAlreadyStoppedOwner(t *testing.T) {
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	workspace, err := store.CreateWorkspace("Explicit child close")
	if err != nil {
		t.Fatal(err)
	}
	const (
		parentID = "11111111111111111111111111111111"
		childID  = "22222222222222222222222222222222"
	)
	parent := runtimeTestSession(parentID, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parent)
	child := runtimeTestSession(childID, workspace.ID, core.SessionStateStopped)
	relation := runtimeTestSubagent(childID, parentID)
	relation.Orchestrator = true
	relation.ResumeWithParent = true
	resumeRegisterSubagent(t, &child, relation, true)
	runtime := testRuntimeStateLoadingTheStore(t)
	response, err := runtime.closeOrchestrator(ctx, childID)
	if err != nil {
		t.Fatal(errorChainText(err))
	}
	fields, ok := response.(map[string]any)
	if !ok {
		t.Fatalf("the close response is %T, want a JSON object", response)
	}
	if fields["closed"] != true {
		t.Fatalf("closed = %v, want true", fields["closed"])
	}
	if fields["status"] != "already_stopped" {
		t.Fatalf("status = %v, want already_stopped", fields["status"])
	}
	stored, err := store.LoadSubagent(childID)
	if err != nil {
		t.Fatal(err)
	}
	if stored == nil || stored.ResumeWithParent {
		t.Fatalf("the closed orchestrator keeps its resume flag: %+v", stored)
	}
}

func TestCloseOfParkedOwningChildRollsBackAfterCheckpointOnlyStartFails(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	workspace, err := store.CreateWorkspace("Already quiescent")
	if err != nil {
		t.Fatal(err)
	}
	const (
		parent = "77777777777777777777777777777777"
		child  = "88888888888888888888888888888888"
	)
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	config.Profiles["codex"] = core.NewHarnessProfile(
		core.HarnessKindCodex, filepath.Join(core.CurrentDataLayout().Root(), "profile"))
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	parentSession := runtimeTestSession(parent, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parentSession)
	record := runtimeTestSession(child, workspace.ID, core.SessionStateParked)
	root := core.ShortTempDir(t)
	workerRoot := filepath.Join(root, child)
	if err := os.Mkdir(workerRoot, 0o777); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o777); err != nil {
		t.Fatal(err)
	}
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	record.ProjectDirectory = &project
	startMarker := filepath.Join(root, "started")
	core.InstallScriptOnlyFake(workerRoot, "hel",
		fmt.Sprintf("#!/bin/sh\n[ \"$2\" = stop ] && exit 0\nprintf '%%s\\n' \"$*\" >> %s\n", startMarker))
	resumeRegisterSubagent(t, &record, runtimeTestSubagent(child, parent), true)
	// Fail before spawning any worker, while attempting to read the installed launch.
	if err := os.WriteFile(filepath.Join(workerRoot, "launch.json"), []byte("{"), 0o666); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if err := state.SuspendSession(ctx, child); err == nil {
		t.Fatal("suspending a parked child with an unreadable launch succeeded")
	}
	saved := resumeDurableRecord(t, child)
	if saved == nil {
		t.Fatalf("session %s is not in the store", child)
	}
	if saved.State != core.SessionStateParked {
		t.Fatalf("the child state after the failed start = %v, want Parked", saved.State)
	}
	if !reflect.DeepEqual(saved.Target, record.Target) {
		t.Fatalf("the child's target changed: %+v, want %+v", saved.Target, record.Target)
	}
	calls, err := os.ReadFile(startMarker)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, call := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(call, "worker run") {
			t.Fatalf("checkpoint-only start should fail before launching a worker: %s", calls)
		}
	}
}

// A close that fails inside its lifecycle answers the MCP caller with the
// reference the persisted public failure carries, so the caller can find
// the daemon-log entry for the same operation.
func TestCloseOrchestratorFailureCarriesTheLifecycleReference(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	ctx, cancel := context.WithTimeout(t.Context(), suspendTestBound)
	defer cancel()
	workspace, err := store.CreateWorkspace("Already quiescent")
	if err != nil {
		t.Fatal(err)
	}
	const (
		parent = "55555555555555555555555555555555"
		child  = "66666666666666666666666666666666"
	)
	parentSession := runtimeTestSession(parent, workspace.ID, core.SessionStateRunning)
	resumeSaveSession(t, &parentSession)
	record := runtimeTestSession(child, workspace.ID, core.SessionStateParked)
	root := core.ShortTempDir(t)
	workerRoot := filepath.Join(root, child)
	if err := os.Mkdir(workerRoot, 0o777); err != nil {
		t.Fatal(err)
	}
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	project := filepath.Join(root, "project")
	if err := os.Mkdir(project, 0o777); err != nil {
		t.Fatal(err)
	}
	record.ProjectDirectory = &project
	resumeRegisterSubagent(t, &record, runtimeTestSubagent(child, parent), true)
	// Fail before spawning any worker, while attempting to read the installed launch.
	if err := os.WriteFile(filepath.Join(workerRoot, "launch.json"), []byte("{"), 0o666); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	if _, err := state.closeOrchestrator(ctx, child); err == nil {
		t.Fatal("closing a parked child with an unreadable launch succeeded")
	} else {
		text := errorChainText(err)
		if !strings.Contains(text, core.CloseFailurePrefix) {
			t.Fatalf("the close failure %q lacks the public prefix %q", text, core.CloseFailurePrefix)
		}
		if !strings.Contains(text, "Reference lifecycle-") {
			t.Fatalf("the close failure %q lacks the lifecycle reference", text)
		}
		if strings.Count(text, "Reference lifecycle-") != 1 {
			t.Fatalf("the close failure %q repeats the lifecycle reference", text)
		}
	}
}

// Hard-won: #1765: an owning Error session must reserve its live worker before suspension.
func TestSuspendErrorOwnerRefusesLiveMonitor(t *testing.T) {
	skipLocalBareOnWindows(t)
	atomicSuspendStandInCase(t, "error-monitor")
}

func TestOrchestratorRegistrationHoldsAdmissionUntilScheduled(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	profileDir := t.TempDir()
	config.Profiles["codex"] = loggedInCodexProfile(t, profileDir)
	github := "https://github.com/example/project.git"
	bundle := core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: &github, Destination: "app"}}}
	config.Bundles["project"] = bundle
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	workspace, err := store.CreateWorkspace("orchestrator handoff")
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("0123456789abcdef0123456789abcdef", workspace.ID, core.SessionStateRunning)
	parent.TargetTemplateID = "local"
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), parent.ID)}
	directory := t.TempDir()
	parent.ProjectDirectory = &directory
	parent.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Orchestrators: true}
	parent.Project = &core.ProjectBundleSnapshot{Bundle: bundle, Identities: map[string]core.RepositoryIdentity{"app": core.RepositoryIdentityFromRemote(github)}, NetworkSources: map[string]core.NetworkGitSource{}}
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	reached, resume, remove := hookPair(&orchestratorRegisteredTestHook)
	defer remove()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	type outcome struct {
		relation core.SubagentRecord
		err      error
	}
	done := make(chan outcome, 1)
	finished := make(chan struct{})
	t.Cleanup(func() {
		select {
		case resume <- struct{}{}:
		default:
		}
		cancel()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Error("orchestrator request did not stop")
		}
	})
	request := core.SubagentToolRequest{RequestID: "handoff", Action: core.SubagentToolActionSpawnOrchestrator{TaskName: "orchestrator", Instructions: "work"}}
	selection := &store.PreparedDelegation{Spawn: &store.PreparedSpawn{ProfileID: "codex", Model: "test", Prompt: "work"}}
	go func() {
		defer close(finished)
		relation, err := state.startOrchestratorSession(ctx, parent.ID, request, selection)
		done <- outcome{relation, err}
	}()
	select {
	case <-reached:
	case result := <-done:
		t.Fatalf("spawn ended before registration: %v", result.err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for orchestrator registration")
	}
	children, err := store.ListSubagentIDs(parent.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("children at commit = %v, %v", children, err)
	}
	core.UpgradeGate().BeginDraining()
	defer core.UpgradeGate().ExpireDrainForTest()
	if core.UpgradeGate().TryClose() {
		t.Fatal("handoff passed a registered orchestrator before its lifecycle was scheduled")
	}
	resume <- struct{}{}
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatalf("spawn failed during handoff: %v", result.err)
		}
		if result.relation.ChildSessionID != children[0] {
			t.Fatalf("spawn = %+v, child = %s", result.relation, children[0])
		}
	case <-time.After(10 * time.Second):
		t.Fatal("orchestrator scheduling did not finish")
	}
	children, err = store.ListSubagentIDs(parent.ID)
	if err != nil || len(children) != 1 {
		t.Fatalf("children after scheduling = %v, %v", children, err)
	}
	saved, err := store.LookupSubagentRequest(parent.ID, core.SubagentKindWorker.RequestKey("handoff"))
	if err != nil || saved == nil || saved.ChildSessionID != children[0] {
		t.Fatalf("durable spawn answer = %+v, %v", saved, err)
	}
	deliveries, err := store.LoadLatestStartupGroup(children[0])
	if err != nil || len(deliveries) == 0 {
		t.Fatalf("startup deliveries = %v, %v", deliveries, err)
	}
	for _, delivery := range deliveries {
		if delivery.Error != nil && strings.Contains(*delivery.Error, "handoff") {
			t.Fatalf("handoff refusal saved in delivery: %+v", delivery)
		}
	}
	record, err := store.ReadDurableSessionRecord(children[0])
	if err != nil || record == nil {
		t.Fatalf("registered child = %+v, %v", record, err)
	}
	if record.LastError != nil && strings.Contains(*record.LastError, "handoff") {
		t.Fatalf("handoff refusal saved on child: %s", *record.LastError)
	}
	lifecycle := withOwner(state, func(owner *runtimeStateOwner) lifecycleWatch {
		active := owner.lifecycle[children[0]]
		if active == nil || active.kind != lifecycleKindCreate {
			return nil
		}
		active.control.RequestCancel("test complete")
		return active.result.Clone()
	})
	if lifecycle == nil {
		t.Fatal("registered child has no scheduled create lifecycle")
	}
	defer lifecycle.Close()
	core.UpgradeGate().ExpireDrainForTest()
	waitCtx, stopWait := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopWait()
	_, waitErr := runtimeStateWaitLifecycleResult(waitCtx, lifecycle)
	if errors.Is(waitErr, context.DeadlineExceeded) {
		t.Fatalf("create lifecycle did not stop: %v", waitErr)
	}
}
