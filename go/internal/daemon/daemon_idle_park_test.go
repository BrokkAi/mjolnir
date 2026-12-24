package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// saveTopLevel stores a top-level session whose worker was never started.
func saveTopLevel(t *testing.T, id string, state core.SessionState) core.SessionRecord {
	t.Helper()
	record := runtimeTestSession(id, core.DefaultWorkspaceID, state)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(id)}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	return record
}

// configureTopLevel writes the configuration saveTopLevel's sessions name.
func configureTopLevel(t *testing.T, harness core.HarnessKind) {
	t.Helper()
	repo, home := t.TempDir(), t.TempDir()
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Profiles["codex"] = core.NewHarnessProfile(harness, home)
		config.Bundles["project"] = core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Local: &repo, Destination: "app"}}}
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// heldUnpark runs an unpark that waits for the test: finish ends it, with the
// record Running when err is nil.
func heldUnpark(t *testing.T, state *RuntimeState, record core.SessionRecord) (watch lifecycleWatch, finish func(err error)) {
	t.Helper()
	started, result := make(chan struct{}), make(chan error, 1)
	watch, err := state.startOrJoinLifecycle(t.Context(), record.ID, lifecycleKindUnpark, func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
		close(started)
		select {
		case err := <-result:
			if err != nil {
				return nil, err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		record.State = core.SessionStateRunning
		return daemonLifecycleResultDone{}, store.SaveLifecycleSession(&record)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(watch.Close)
	parkTestWait(t, started, "the unpark")
	return watch, func(err error) { result <- err }
}

func stillWaiting(t *testing.T, result <-chan error, what string) {
	t.Helper()
	select {
	case err := <-result:
		t.Fatalf("%s did not wait for the session to start: %v", what, err)
	case <-time.After(100 * time.Millisecond):
	}
}

func waitForResult(t *testing.T, result <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(parkTestTimeout):
		t.Fatalf("%s did not finish", what)
		return nil
	}
}

// Everything that hands input to a worker waits for the one start of a parked
// session, before it looks for the worker. Reattaching a terminal does not.
func TestInputToAParkedSessionJoinsItsOneStart(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	record := saveTopLevel(t, "input-parked", core.SessionStateParked)
	id := record.ID
	state := testRuntimeStateLoadingTheStore(t)
	watch, finish := heldUnpark(t, state, record)
	phone := func(ctx context.Context, action server.ControllerAction) error {
		return applyPhoneAction(ctx, nil, phoneActionServices{sessions: &state.sessionManager, daemonRuntime: state}, action, 0, nil, nil)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	inputs := map[string]func() error{
		"dashboard prompt": func() error {
			_, err := state.TerminalSubmitSessionCommand(ctx, id, client.SessionCommandRequest{CommandID: "prompt", Command: core.RelayCommandPrompt{}})
			return err
		},
		"dashboard shell command": func() error {
			_, err := state.TerminalSubmitSessionCommand(ctx, id, client.SessionCommandRequest{CommandID: "shell", Command: core.RelayCommandRunUserShell{Command: "true"}})
			return err
		},
		"web prompt":        func() error { return phone(ctx, server.ControllerActionPrompt{SessionID: id, Text: "hello"}) },
		"web shell command": func() error { return phone(ctx, server.ControllerActionRunShell{SessionID: id, Command: "true"}) },
		"review":            func() error { return phone(ctx, server.ControllerActionStartReview{SessionID: id}) },
		"new terminal": func() error {
			_, _, err := state.ViewerAttachSessionTerminal(ctx, id, server.SessionTerminalAttach{}, ctx)
			return err
		},
		"unpark": func() error { return state.UnparkSession(ctx, id) },
	}
	results := map[string]chan error{}
	for name, input := range inputs {
		result := make(chan error, 1)
		results[name] = result
		go func() { result <- input() }()
	}
	resumed, err := state.startResumeSession(ctx, client.ResumeSessionRequest{SessionID: id, WorkspaceID: record.WorkspaceID, ProfileID: record.LastProfile, TargetTemplateID: record.TargetTemplateID}, NewLifecycleControl())
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.acceptance.Close()
	defer resumed.result.Close()
	if !resumed.result.SameChannel(watch) {
		t.Fatal("resume with unchanged placement did not join the start")
	}

	stale := "stale-terminal"
	reattached := make(chan error, 1)
	go func() {
		_, _, err := state.ViewerAttachSessionTerminal(ctx, id, server.SessionTerminalAttach{TerminalID: &stale}, ctx)
		reattached <- err
	}()
	if err := waitForResult(t, reattached, "reattaching a terminal"); err == nil {
		t.Fatal("a terminal that no longer exists was attached")
	}
	for name, result := range results {
		stillWaiting(t, result, name)
	}
	// The record says Running before the start has succeeded; a caller that
	// arrives then still waits for the start.
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
			sessions.GetMut(id).State = core.SessionStateRunning
			return nil
		})
		return struct{}{}
	})
	late := make(chan error, 1)
	go func() { late <- state.UnparkSession(ctx, id) }()
	stillWaiting(t, late, "a late caller")
	finish(errors.New("its machine is off"))
	for name, result := range results {
		if err := waitForResult(t, result, name); err == nil || !strings.Contains(err.Error(), "its machine is off") {
			t.Errorf("%s: %v, want the failure of the start", name, err)
		}
	}
	if err := waitForResult(t, late, "a late caller"); err == nil {
		t.Error("a late caller took a failed start for success")
	}
	pollDaemonTest(t, daemonTestWait, "every hold is released", func() bool { return !state.sessionInputRouting(id) })
}

// What a person types reaches a running sub-agent, and does not start a parked
// one: its parent decides that.
func TestAPersonsInputDoesNotStartAParkedSubagent(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	parent := saveTopLevel(t, "input-parent", core.SessionStateParked)
	child := runtimeTestSession("input-child", core.DefaultWorkspaceID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(child.ID)}
	relation := runtimeTestSubagent(child.ID, parent.ID)
	if err := store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	phone := func(ctx context.Context, action server.ControllerAction) error {
		return applyPhoneAction(ctx, nil, phoneActionServices{sessions: &state.sessionManager, daemonRuntime: state}, action, 0, nil, nil)
	}
	inputs := map[string]func(context.Context) error{
		"dashboard prompt": func(ctx context.Context) error {
			_, err := state.TerminalSubmitSessionCommand(ctx, child.ID, client.SessionCommandRequest{CommandID: "prompt", Command: core.RelayCommandPrompt{}})
			return err
		},
		"web prompt": func(ctx context.Context) error {
			return phone(ctx, server.ControllerActionPrompt{SessionID: child.ID, Text: "hello"})
		},
		"web shell command": func(ctx context.Context) error {
			return phone(ctx, server.ControllerActionRunShell{SessionID: child.ID, Command: "true"})
		},
		"review": func(ctx context.Context) error {
			return phone(ctx, server.ControllerActionStartReview{SessionID: child.ID})
		},
		"new terminal": func(ctx context.Context) error {
			_, _, err := state.ViewerAttachSessionTerminal(ctx, child.ID, server.SessionTerminalAttach{}, ctx)
			return err
		},
	}
	// Its parent is waking it, and that fails. Input that joined the wake would
	// fail with it.
	_, finish := heldUnpark(t, state, child)
	// Without a worker the dashboard and the web would wait five seconds.
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	results := map[string]chan error{}
	for name, input := range inputs {
		result := make(chan error, 1)
		results[name] = result
		go func() { result <- input(ctx) }()
	}
	time.Sleep(200 * time.Millisecond)
	finish(errors.New("the parent's wake failed"))
	for name, result := range results {
		if err := waitForResult(t, result, name); err == nil || strings.Contains(err.Error(), "the parent's wake failed") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Resume may start a parked session where it is, and changes nothing else.
func TestResumeOfAParkedSessionRefusesAnotherPlacement(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := saveTopLevel(t, "resume-parked", core.SessionStateParked)
	state := testRuntimeStateLoadingTheStore(t)
	for name, change := range map[string]func(*client.ResumeSessionRequest){
		"workspace": func(r *client.ResumeSessionRequest) { r.WorkspaceID = "other" },
		"profile":   func(r *client.ResumeSessionRequest) { r.ProfileID = "other" },
		"target":    func(r *client.ResumeSessionRequest) { r.TargetTemplateID = "other" },
	} {
		request := client.ResumeSessionRequest{SessionID: record.ID, WorkspaceID: record.WorkspaceID, ProfileID: record.LastProfile, TargetTemplateID: record.TargetTemplateID}
		change(&request)
		if _, err := state.startResumeSession(t.Context(), request, NewLifecycleControl()); err == nil || !strings.Contains(err.Error(), "mj move") {
			t.Errorf("another %s: %v", name, err)
		}
	}
	if got, _ := state.SessionState(record.ID); got != core.SessionStateParked {
		t.Fatalf("a refused resume left the session %s", got)
	}
}

// A prompt that is queued while the session is being parked starts the session
// again and reaches its worker once. While it waits, the delivery gate is free,
// which the start itself may need.
func TestAPromptQueuedDuringAParkIsDeliveredOnce(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	manager := newTestRemoteManager(t, "session-1")
	state := durableRuntimeStateWithManager(t, manager)
	record := saveTopLevel(t, "session-1", core.SessionStateRunning)
	parking, stop := make(chan struct{}), make(chan struct{})
	parked := make(chan error, 1)
	go func() {
		_, err := state.runHousekeepingPark(t.Context(), record.ID, func(context.Context, *RuntimeState, string, LifecycleControl, core.SessionAdmission) (daemonLifecycleResult, error) {
			close(parking)
			<-stop
			stopped := record
			stopped.State = core.SessionStateParked
			return daemonLifecycleResultPark{value: core.ParkOutcomeParked}, store.SaveLifecycleSession(&stopped)
		})
		parked <- err
	}()
	parkTestWait(t, parking, "the park")
	// Holding the delivery gate keeps the prompt from asking for a start until
	// the one of this test is running.
	gate := state.startupDeliveryGate(record.ID)
	gate.Lock()
	request := queuedPromptAction("parked-once")
	if err := state.TerminalQueueStartupPrompt(t.Context(), record.ID, request, startupCancellation(t)); err != nil {
		t.Fatal(err)
	}
	close(stop)
	if err := waitForResult(t, parked, "the park"); err != nil {
		t.Fatal(err)
	}
	_, finish := heldUnpark(t, state, record)
	gate.Unlock()
	locked := make(chan error, 1)
	go func() {
		gate.Lock()
		gate.Unlock()
		locked <- nil
	}()
	_ = waitForResult(t, locked, "taking the delivery gate")
	publishStartupView(t, manager, readyStartupView())
	finish(nil)
	submit := nextRawSubmit(t, manager)
	if submit.CommandID != request.CommandID {
		t.Fatalf("command ID = %s", submit.CommandID)
	}
	answerStartupSubmit(t, submit.Reply, replyAccepted(7))
	startupPollUntil(t, 10*time.Second, 10*time.Millisecond, "prompt not settled", func() bool { return len(loadedStartupDeliveries(t)) == 0 })
	if !manager.noRequestWithin(300 * time.Millisecond) {
		t.Fatal("the prompt was delivered twice")
	}
}

// A session that cannot be started gives a queued prompt back to the person. A
// daemon handoff is not such a failure: the next daemon delivers the prompt.
func TestAQueuedPromptReturnsToTheDraftWhenTheSessionCannotStart(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	queue := func(t *testing.T, id string) (*RuntimeState, client.StartupPromptRequest) {
		// The start fails: the configuration has no profile for the session.
		saveTopLevel(t, id, core.SessionStateParked)
		state := testRuntimeStateLoadingTheStore(t)
		request := queuedPromptAction("return to draft")
		request.CommandID = "queued-" + id
		if err := state.TerminalQueueStartupPrompt(t.Context(), id, request, startupCancellation(t)); err != nil {
			t.Fatal(err)
		}
		return state, request
	}
	t.Run("failure", func(t *testing.T) {
		_, request := queue(t, "cannot-start")
		pollDaemonTest(t, daemonTestWait, "the prompt returns to the draft", func() bool {
			outcomes, err := store.StartupPromptOutcomes("cannot-start", []string{request.CommandID})
			if err != nil {
				t.Fatal(err)
			}
			_, refused := outcomes[request.CommandID].(wiretypes.StartupPromptOutcomeRefused)
			return refused
		})
	})
	t.Run("handoff", func(t *testing.T) {
		core.UpgradeGate().BeginDraining()
		defer core.UpgradeGate().ExpireDrainForTest()
		state, request := queue(t, "handed-over")
		pollDaemonTest(t, daemonTestWait, "the refused start is recorded", func() bool {
			queues := state.startupPrompts.Lock()
			defer state.startupPrompts.Unlock()
			return (*queues)["handed-over"].lastError != nil
		})
		if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
			t.Fatal(err)
		}
		if pending, err := store.NextStartupDelivery("handed-over"); err != nil || pending == nil || pending.CommandID != request.CommandID {
			t.Fatalf("the queued prompt = %+v, %v; want it kept", pending, err)
		}
	})
}

// Input to a parked session reaches its worker once it runs, also when the start
// ends before the session's new actor is installed, and no park of it begins
// before the worker has the input. Whether the agent takes images is known only
// then; a prompt it cannot take is refused.
func TestInputReachesAParkedSessionOnceItsNewActorIsThere(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	image := server.ViewerPromptImage{DataBase64: "aGk=", MimeType: "image/png", Width: 1, Height: 1}
	web := func(action server.ControllerAction) func(context.Context, *RuntimeState) error {
		return func(ctx context.Context, state *RuntimeState) error {
			return applyPhoneAction(ctx, nil, phoneActionServices{sessions: &state.sessionManager, daemonRuntime: state}, action, 0, nil, nil)
		}
	}
	webImage := web(server.ControllerActionPrompt{SessionID: "session-1", Text: "look", Images: []server.ViewerPromptImage{image}})
	terminalImage := func(ctx context.Context, state *RuntimeState) error {
		_, err := state.TerminalSubmitSessionCommand(ctx, "session-1", client.SessionCommandRequest{CommandID: "image",
			Command: core.RelayCommandPrompt{Prompt: server.PhonePromptBlocks("look", []server.ViewerPromptImage{image}, nil)}})
		return err
	}
	for _, test := range []struct {
		name         string
		input        func(context.Context, *RuntimeState) error
		takesImages  bool
		wantsRefusal bool
	}{
		{name: "web prompt", input: web(server.ControllerActionPrompt{SessionID: "session-1", Text: "hello"})},
		{name: "web shell command", input: web(server.ControllerActionRunShell{SessionID: "session-1", Command: "true"})},
		{name: "web image", input: webImage, takesImages: true},
		{name: "web image the agent cannot take", input: webImage, wantsRefusal: true},
		{name: "terminal image", input: terminalImage, takesImages: true},
		{name: "terminal image the agent cannot take", input: terminalImage, wantsRefusal: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := newTestRemoteManager(t)
			state := durableRuntimeStateWithManager(t, manager)
			record := saveTopLevel(t, "session-1", core.SessionStateParked)
			_, finish := heldUnpark(t, state, record)
			awake, done := make(chan error, 1), make(chan error, 1)
			go func() {
				release, err := state.EnsureSessionAwakeForInput(t.Context(), record.ID)
				if err == nil {
					release()
				}
				awake <- err
			}()
			go func() { done <- test.input(t.Context(), state) }()
			stillWaiting(t, done, test.name)
			finish(nil)
			stillWaiting(t, awake, "a wake whose actor is missing")
			stillWaiting(t, done, test.name)
			view := readyStartupView()
			operational := *view.Snapshot.Operational.Get()
			operational.AgentCapabilities = &schema.AgentCapabilities{PromptCapabilities: &schema.PromptCapabilities{Image: &test.takesImages}}
			view.Snapshot.Operational = core.NewSharedSnapshot(operational)
			manager.targets.SendReplace([]sessiontypes.RelaySessionTarget{{SessionID: record.ID, Spec: core.NewCommandSpec("true", nil)}})
			publishStartupView(t, manager, view)
			if err := waitForResult(t, awake, "the wake"); err != nil {
				t.Fatal(err)
			}
			if test.wantsRefusal {
				if err := waitForResult(t, done, test.name); err == nil || !strings.Contains(err.Error(), "does not support image prompts") {
					t.Fatalf("refusal = %v", err)
				}
				// The same prompt from a composer that opened before the wake.
				if err := test.input(t.Context(), state); err == nil || !strings.Contains(err.Error(), "does not support image prompts") {
					t.Fatalf("refusal once the session runs = %v", err)
				}
			} else {
				submit := nextRawSubmit(t, manager)
				if !state.sessionInputRouting(record.ID) {
					t.Fatal("the session could be parked before its worker had the input")
				}
				answerStartupSubmit(t, submit.Reply, replyAccepted(7))
				if err := waitForResult(t, done, test.name); err != nil {
					t.Fatal(err)
				}
			}
			if state.sessionInputRouting(record.ID) {
				t.Fatal("settled input still keeps the session from being parked")
			}
			if !manager.noRequestWithin(100 * time.Millisecond) {
				t.Fatal("the input was delivered twice, or despite its refusal")
			}
		})
	}
}

// The step before the stop waits for the daemon to have the worker's last view,
// then stores what it says: no worker is left to say it again.
func TestAParkStoresWorkCompleteAndItsNoticeBeforeTheWorkerStops(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindClaude)
	record := saveTopLevel(t, "session-1", core.SessionStateRunning)
	record.HarnessKind = core.HarnessKindClaude
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	activity, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	if err := state.initActivity(activity); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReconcileWorkComplete(func(map[string]store.WorkCompleteRow, map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
		return []store.WorkCompleteMutation{{SessionID: record.ID, Row: store.WorkCompleteRow{SessionID: record.ID, State: store.WorkCompleteStateArmed}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	settling := make(chan struct{})
	settled := make(chan error, 1)
	go func() {
		_, err := state.runHousekeepingPark(t.Context(), record.ID, func(ctx context.Context, state *RuntimeState, id string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			close(settling)
			return daemonLifecycleResultPark{value: core.ParkOutcomeParked}, state.settlePublishedSession(ctx, id, 9)
		})
		settled <- err
	}()
	parkTestWait(t, settling, "the settle step")
	select {
	case err := <-settled:
		t.Fatalf("the settle step did not wait for the view: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	view := readyStartupView()
	view.Snapshot.Materialized.AppliedEventOrdinal = 9
	view.Snapshot.Materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{CompletedOrdinal: 8, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
	view.Snapshot.Window = core.ProjectionWindowOf(&view.Snapshot.Materialized)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.publishView(record.ID, view)
		return struct{}{}
	})
	state.publishRevision()
	if err := waitForResult(t, settled, "the settle step"); err != nil {
		t.Fatal(err)
	}
	rows, err := store.LoadWorkCompleteStates()
	if err != nil {
		t.Fatal(err)
	}
	if rows[record.ID].State != store.WorkCompleteStateOpen {
		t.Fatalf("work complete = %+v", rows[record.ID])
	}
	stored, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range stored.Rows {
		if row.SessionID == record.ID && row.Kind == core.ActivityWorkComplete {
			return
		}
	}
	t.Fatalf("the Activity feed has no notice of the finished work: %+v", stored.Rows)
}

func TestDestroyingAParkedTopLevelSessionDoesNotStartItsWorker(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !inIsolatedParkedTest(t) {
		return
	}
	installIsolatedWriter(t)
	workspace, err := store.CreateWorkspace("Parked destroy")
	parkedMust(t, err)
	root := t.TempDir()
	topLevel := runtimeTestSession("66666666666666666666666666666666", workspace.ID, core.SessionStateParked)
	workerRoot := filepath.Join(root, topLevel.ID)
	parkedMust(t, os.MkdirAll(workerRoot, 0o777))
	core.InstallScriptOnlyFake(workerRoot, "hel",
		"#!/bin/sh\n[ \"$2\" = stop ] && exit 0\necho started >> "+filepath.Join(root, "started")+"\n")
	topLevel.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	parkedMust(t, store.SaveSession(&topLevel))

	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	parkedMust(t, state.ForceDestroySession(ctx, topLevel.ID, controller.BranchDispositionKeep))
	if parkedFileExists(workerRoot) {
		t.Fatalf("the worker root %s survived", workerRoot)
	}
	if parkedFileExists(filepath.Join(root, "started")) {
		t.Fatal("destroying the session started its worker")
	}
}
