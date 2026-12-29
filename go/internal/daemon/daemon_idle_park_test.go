package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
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

func seedCodexLogin(t *testing.T, home string) {
	t.Helper()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"OPENAI_API_KEY":"test-key"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func loggedInCodexProfile(t *testing.T, home string) core.HarnessProfile {
	t.Helper()
	seedCodexLogin(t, home)
	return core.NewHarnessProfile(core.HarnessKindCodex, home)
}

// configureTopLevel writes the configuration saveTopLevel's sessions name.
func configureTopLevel(t *testing.T, harness core.HarnessKind) {
	t.Helper()
	repo, home := t.TempDir(), t.TempDir()
	if harness == core.HarnessKindCodex {
		seedCodexLogin(t, home)
	}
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
	// A person's Restart arrives with the input and the Resume.
	type admission struct {
		started startedLifecycle
		err     error
	}
	restarting := make(chan admission, 1)
	go func() {
		started, err := state.startRestartSession(ctx, id, false, nil)
		restarting <- admission{started, err}
	}()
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

	restart := <-restarting
	restarted, err := restart.started, restart.err
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.acceptance.Close()
	defer restarted.result.Close()
	if !restarted.result.SameChannel(watch) {
		t.Fatal("restart did not join the start")
	}
	// Hard-won: #2678: a person's Restart that had joined the start stayed
	// queued, and input that found it there was refused instead of joining.
	if queued := withOwner(state, func(owner *runtimeStateOwner) int { return len(owner.lifecycleIntents[id]) }); queued != 0 {
		t.Fatalf("%d lifecycle requests are queued, though every one joined the start", queued)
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
	// Input, Restart and Resume share this wake. Restart and Resume ask for its
	// outcome in a second request, which can come after input has seen it.
	state.acceptWake(id)
	receipts := map[string]client.LifecycleReceipt{}
	for name, started := range map[string]startedLifecycle{"restart": restarted, "resume": resumed} {
		receipt, err := started.accepted(ctx)
		if err != nil {
			t.Fatalf("%s was not accepted: %v", name, err)
		}
		receipts[name] = receipt
	}
	finish(errors.New("its machine is off"))
	for name, result := range results {
		if err := waitForResult(t, result, name); err == nil || !strings.Contains(err.Error(), "its machine is off") {
			t.Errorf("%s: %v, want the failure of the start", name, err)
		}
	}
	if err := waitForResult(t, late, "a late caller"); err == nil {
		t.Error("a late caller took a failed start for success")
	}
	for name, receipt := range receipts {
		completion, err := state.waitSessionLifecycle(ctx, receipt)
		if failed, ok := completion.(client.LifecycleCompletionLifecycleFailed); err != nil || !ok || !strings.Contains(failed.Detail, "restart failed") {
			t.Errorf("%s asked for the outcome of its wake: %#v, %v", name, completion, err)
		}
	}
	if cancelled, err := state.CancelLifecycleIfActive(ctx, id); cancelled || err != nil {
		t.Errorf("cancelling after the wake ended: %v, %v", cancelled, err)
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
// A Restart that arrives while the session is being parked waits for the park
// and then wakes the session: it is never admitted as a worker replacement.
func TestRestartDuringAParkWakesTheSession(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	record := saveTopLevel(t, "restart-parking", core.SessionStateRunning)
	state := testRuntimeStateLoadingTheStore(t)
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
	var started startedLifecycle
	admitted := make(chan error, 1)
	go func() {
		var err error
		started, err = state.startRestartSession(t.Context(), record.ID, false, nil)
		admitted <- err
	}()
	stillWaiting(t, admitted, "a restart during the park")
	close(stop)
	if err := waitForResult(t, parked, "the park"); err != nil {
		t.Fatal(err)
	}
	if err := waitForResult(t, admitted, "the restart"); err != nil {
		t.Fatal(err)
	}
	defer started.acceptance.Close()
	defer started.result.Close()
	if kind, ok := activeLifecycleKind(state, record.ID); !ok || kind != lifecycleKindUnpark {
		t.Fatalf("the restart of a session parked meanwhile runs as %v (%v), want a wake", kind, ok)
	}
	// This fixture has no harness to start, so only the end of the wake matters.
	ended := make(chan error, 1)
	go func() {
		_, _ = runtimeStateWaitLifecycleResult(t.Context(), started.result)
		ended <- nil
	}()
	_ = waitForResult(t, ended, "the wake")
}

func requireMoveRefusal(t *testing.T, err error, want core.Refusal) {
	t.Helper()
	if err == nil {
		t.Fatal("the operation was admitted during Move")
	}
	got, ok := core.RefusalOf(err)
	failure := server.ApiFailureFromError(t.Context(), err)
	if !ok || !got.Equal(want) || failure.Status != http.StatusConflict || !failure.Final {
		t.Fatalf("got %v (HTTP %d, final %t), want a final 409 for %q", err, failure.Status, failure.Final, want)
	}
	fr := l10n.For("fr")
	if text := failure.Words.In(fr); text == "" || text == failure.Message || text != want.MessageIn(fr) {
		t.Fatalf("French Move refusal = %q, want %q", text, want.MessageIn(fr))
	}
}

// A failed Move that holds a parked source needs it as it is for a retry, so
// Restart starts nothing there.
func TestRestartLeavesTheParkedSourceOfAFailedMove(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	record := saveTopLevel(t, "restart-move-source", core.SessionStateParked)
	operation := retainedStartupTestMove(&record)
	operation.SourceTarget = record.Target
	operation.Phase, operation.QueueAdmissionStarted = core.MovePhaseFailed, false
	if !operation.HoldsSourceEnvironment() {
		t.Fatal("the fixture's Move does not hold its source")
	}
	if err := store.SaveMoveOperation(&operation); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	requireMoveRefusal(t, state.RestartSession(t.Context(), record.ID, false), core.MoveEnvironmentHeldRefusal())
	if kind, ok := activeLifecycleKind(state, record.ID); ok {
		t.Fatalf("the refused restart ran as %v, which can start the parked target", kind)
	}
	stored, err := store.ReadDurableSessionRecord(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := store.LoadWorkerRestart(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != core.SessionStateParked || intent != nil {
		t.Fatalf("the refused restart left state %v and boot intent %+v", stored.State, intent)
	}
}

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
	if err := state.TerminalQueueStartupPrompt(t.Context(), record.ID, request); err != nil {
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
func TestAQueuedPromptBecomesADetachedDraftWhenTheSessionCannotStart(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	queue := func(t *testing.T, id string) (*RuntimeState, client.StartupPromptRequest) {
		// The start fails: the configuration has no profile for the session.
		saveTopLevel(t, id, core.SessionStateParked)
		state := testRuntimeStateLoadingTheStore(t)
		request := queuedPromptAction("return to draft")
		request.CommandID = "queued-" + id
		if err := state.TerminalQueueStartupPrompt(t.Context(), id, request); err != nil {
			t.Fatal(err)
		}
		return state, request
	}
	t.Run("failure", func(t *testing.T) {
		_, request := queue(t, "cannot-start")
		pollDaemonTest(t, daemonTestWait, "the prompt to become a detached draft", func() bool {
			outcomes, err := store.StartupPromptOutcomes("cannot-start", []string{request.CommandID})
			if err != nil {
				t.Fatal(err)
			}
			receipt, refused := outcomes[request.CommandID].(wiretypes.StartupPromptOutcomeRefused)
			if refused && (receipt.EncodedDraft != "" || receipt.Reason == "") {
				t.Fatalf("unexpected refusal receipt: %+v", receipt)
			}
			return refused
		})
		checkDetachedStartupDrafts(t, "cannot-start", request.EncodedDraft)
	})
	t.Run("handoff", func(t *testing.T) {
		logs := startupRetryLogs(t)
		core.UpgradeGate().BeginDraining()
		defer core.UpgradeGate().ExpireDrainForTest()
		state, request := queue(t, "handed-over")
		pollDaemonTest(t, daemonTestWait, "the queue to wait for the handoff", func() bool {
			return startupLogLines(logs, "DEBUG", "startup delivery waits for a daemon upgrade handoff") > 0
		})
		if err := state.cancelAndJoinStartupPrompts(t.Context()); err != nil {
			t.Fatal(err)
		}
		if pending, err := store.NextStartupDelivery("handed-over"); err != nil || pending == nil || pending.CommandID != request.CommandID {
			t.Fatalf("the queued prompt = %+v, %v; want it kept", pending, err)
		}
		if texts := noticeTexts(state); len(texts) != 0 {
			t.Errorf("notices = %q, want none", texts)
		}
	})
}

// Input to a parked session reaches its worker once it runs, also when the start
// ends before the session's new actor is installed, and no park of it begins
// before the worker has the input.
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
	for _, test := range []struct {
		name  string
		input func(context.Context, *RuntimeState) error
	}{
		{name: "web prompt", input: web(server.ControllerActionPrompt{SessionID: "session-1", Text: "hello"})},
		{name: "web shell command", input: web(server.ControllerActionRunShell{SessionID: "session-1", Command: "true"})},
		{name: "web image", input: web(server.ControllerActionPrompt{SessionID: "session-1", Text: "look", Images: []server.ViewerPromptImage{image}})},
		{name: "terminal image", input: func(ctx context.Context, state *RuntimeState) error {
			_, err := state.TerminalSubmitSessionCommand(ctx, "session-1", client.SessionCommandRequest{CommandID: "image",
				Command: core.RelayCommandPrompt{Prompt: server.PhonePromptBlocks("look", []server.ViewerPromptImage{image}, nil)}})
			return err
		}},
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
			manager.targets.SendReplace([]sessiontypes.RelaySessionTarget{{SessionID: record.ID, Spec: core.NewCommandSpec("true", nil)}})
			publishStartupView(t, manager, readyStartupView())
			if err := waitForResult(t, awake, "the wake"); err != nil {
				t.Fatal(err)
			}
			submit := nextRawSubmit(t, manager)
			if !state.sessionInputRouting(record.ID) {
				t.Fatal("the session could be parked before its worker had the input")
			}
			answerStartupSubmit(t, submit.Reply, replyAccepted(7))
			if err := waitForResult(t, done, test.name); err != nil {
				t.Fatal(err)
			}
			if state.sessionInputRouting(record.ID) {
				t.Fatal("settled input still keeps the session from being parked")
			}
			if !manager.noRequestWithin(100 * time.Millisecond) {
				t.Fatal("the input was delivered twice")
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
	if err := state.initActivity("", activity); err != nil {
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

// decideWorkComplete stores that a session's completion at ordinal was judged
// this long ago, as the daemon does: only an open row keeps the start of the
// idle time apart from the decision.
func decideWorkComplete(t *testing.T, id string, state store.WorkCompleteState, ordinal uint64, ago time.Duration) {
	t.Helper()
	row := store.WorkCompleteRow{SessionID: id, State: state, EpisodeID: "finished", CompletedOrdinal: ordinal, UpdatedAtMs: time.Now().Add(-ago).UnixMilli()}
	if state == store.WorkCompleteStateOpen {
		row.IdleSinceMs = row.UpdatedAtMs
	}
	if _, err := store.ReconcileWorkComplete(func(map[string]store.WorkCompleteRow, map[string]store.WorkCompleteSessionFact) ([]store.WorkCompleteMutation, error) {
		return []store.WorkCompleteMutation{{SessionID: id, Row: row}}, nil
	}); err != nil {
		t.Fatal(err)
	}
}

// feedCompletion lets the Activity feed take in a session's completion as an
// unread alert.
func feedCompletion(t *testing.T, state *RuntimeState, id string, ordinal uint64) {
	t.Helper()
	rows, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	if err := state.initActivity("", rows); err != nil {
		t.Fatal(err)
	}
	live, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	cards := core.NewSnapshotMap[string, wiretypes.NotificationCard]()
	cards.Insert(id, wiretypes.NotificationCard{Entries: []core.NotificationStackEntry{{CompletedOrdinal: ordinal, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "unread"}}}})
	live.Metadata.NotificationCards = &cards
	if _, err := state.updateActivity(&live, nil, 0); err != nil {
		t.Fatal(err)
	}
}

func TestDeadWorkerParkRechecksPendingWorkAndInput(t *testing.T) {
	skipLocalBareOnWindows(t)
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	const id = "session-1"
	record := saveTopLevel(t, id, core.SessionStateRunning)
	root := filepath.Join(t.TempDir(), id)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	// The worker recorded every time on a clock two hours ahead of this one.
	workerNow := time.Now().Add(2 * time.Hour)
	ended := workerNow.Add(-2 * time.Hour).UnixMilli()
	// The dead worker's journal ends where the stored projection does.
	journal := (&core.RelaySnapshot{Execution: core.RelayExecutionStateIdle, LatestOrdinal: 9, LatestDigest: strings.Repeat("1", 64), IdleSinceMs: &ended,
		NotificationStack: core.NotificationStack{Revision: 8, Entries: []core.NotificationStackEntry{{CompletedOrdinal: 7, Kind: core.NotificationKindImportant, Message: core.EntryMessageFound{Value: "unread"}}}}}).OperationalState()
	summary, err := json.Marshal(map[string]any{"operational": journal, "worker_time_ms": workerNow.UnixMilli(), "unfinished_tool_requests": 0})
	if err != nil {
		t.Fatal(err)
	}
	core.InstallFakeWorker(root, "hel", "cat <<'EOF'\n"+string(summary)+"\nEOF\n")
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
	native := "native-conversation"
	record.NativeSessionID = &native
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	projection := core.MaterializedSessionEmpty(id)
	projection.AppliedEventOrdinal = 9
	projection.AppliedEventDigest = strings.Repeat("1", 64)
	projection.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "first", CompletedOrdinal: 7, CompletedAtMs: ended, Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
	save := func() {
		t.Helper()
		if err := store.SaveMaterializedSession(&projection); err != nil {
			t.Fatal(err)
		}
	}
	limit := func(minutes uint32) {
		t.Helper()
		if _, _, err := core.ConfigUpdate(func(c *core.Config) (struct{}, error) {
			c.Advanced.IdleParkAfterMinutes = &minutes
			return struct{}{}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	offer := func() func(context.Context) bool {
		return state.offerDeadWorkerPark(t.Context(), id, record.Target, core.ProcessExecutor{})
	}
	save()
	limit(0)
	if offer() != nil {
		t.Fatal("parking offered with the limit off")
	}
	limit(50)
	// The daemon stored the completion but ended before it judged it.
	for _, work := range []struct {
		state   store.WorkCompleteState
		ordinal uint64
	}{{store.WorkCompleteStateDismissed, 6}, {store.WorkCompleteStateArmed, 7}} {
		decideWorkComplete(t, id, work.state, work.ordinal, 2*time.Hour)
		if offer() != nil {
			t.Fatalf("offered a park that would lose the finished work: %+v", work)
		}
	}
	decideWorkComplete(t, id, store.WorkCompleteStateOpen, 7, 2*time.Hour)
	park := offer()
	if park == nil {
		t.Fatal("old normal completion did not offer a park")
	}
	// It ended before its feed took in the worker's notice.
	if !park(t.Context()) {
		t.Fatal("parked and lost the unread alert")
	}
	feedCompletion(t, state, id, 7)
	release := state.HoldSessionInput(id)
	if !park(t.Context()) {
		t.Fatal("parked while input was being routed")
	}
	// The upgrade supervisor also hands off to the registered park. An
	// input held through the handoff sends it back to normal replacement.
	config, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}
	upgradeRefusesPark := func() (refused bool) {
		t.Helper()
		attempt, refusal := state.sessionGate().TryStart(id, core.BackgroundWorkWorkerPreparation)
		if refusal != nil {
			t.Fatal(refusal)
		}
		observation := WorkerUpgradeObservation{runtime: state, Session: record, Config: core.NewSharedSnapshot(config), WorkerBuild: buildOf("old"), Quiet: true}
		done := runWorkerUpgradeAttempt(attemptWorkerUpgrade(state.sessionManager), observation, attempt)
		done.admission.Release()
		if _, deferred := done.result.Outcome.Value.(controller.WorkerUpgradeOutcomeDeferred); !deferred || done.result.Outcome.Err != nil {
			t.Fatalf("upgrade did not hand off: %+v", done)
		}
		return done.parkRefused
	}
	if !upgradeRefusesPark() {
		t.Fatal("upgrade parks a session whose input is being routed")
	}
	release()
	// A daemon that just started copies every session's project memory.
	memory, free := state.sessionGate().ProjectMemorySyncSlot(id).TryExclusive()
	if !free {
		t.Fatal("the session is busy already")
	}
	if upgradeRefusesPark() {
		t.Fatal("a session that is busy for a moment is upgraded instead of offered again")
	}
	memory.Release()
	projection.QueuedPrompts = []core.MaterializedQueuedPrompt{{CommandID: "next", Content: []any{}, QueuedAtMs: core.EpochMillis()}}
	save()
	if offer() != nil || !park(t.Context()) {
		t.Fatal("missed a prompt queued after the first check")
	}
	projection.QueuedPrompts = nil
	projection.ActiveTurn = &core.MaterializedTurn{CommandID: "next"}
	save()
	if offer() != nil {
		t.Fatal("parked with a newer unfinished turn")
	}
	projection.ActiveTurn = nil
	save()
	// The worker accepted a message that starts a turn, and died before that.
	const message = "accepted-message"
	event, err := json.Marshal(core.MailboxEvent{Key: message, Source: "mjolnir", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodyPlainText{Text: "continue"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnqueueTurnMailboxEvent(message, id, string(event), true); err != nil {
		t.Fatal(err)
	}
	if begun, err := store.BeginMailboxAttempt(message, "deliver", "attempt"); err != nil || !begun {
		t.Fatalf("attempt = %v, %v", begun, err)
	}
	if err := store.MarkMailboxEventAcceptedForAttempt(message, "deliver", 9, "attempt"); err != nil {
		t.Fatal(err)
	}
	deliver := func(delivery core.MaterializedMailboxDeliveryEvent) {
		t.Helper()
		from, digest, _, err := store.MaterializedEventFrontier(id)
		if err != nil {
			t.Fatal(err)
		}
		generation, err := store.ReadProjectionGeneration(id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyProjectionEvent(id, generation, from+1, digest, strings.Repeat("2", 64), &core.MaterializedSessionMutation{MailboxDeliveries: []core.MaterializedMailboxDeliveryEvent{delivery}}); err != nil {
			t.Fatal(err)
		}
	}
	deliver(core.MaterializedMailboxDeliveryEventAccepted{EventKey: message, Ordinal: 9})
	if offer() != nil {
		t.Fatal("offered a park that would leave an accepted message waiting")
	}
	deliver(core.MaterializedMailboxDeliveryEventClaimedByCommand{EventKeys: []string{message}, CarrierCommandID: "wake", Path: core.ProjectedMailboxPathWake, Ordinal: 9})
	save()
	if offer() == nil {
		t.Fatal("a delivered message still forbids the park")
	}
	if why, err := state.parkIdleSession(t.Context(), id, controller.IdlePark{Mode: controller.IdleParkDeadWorker}, record.Target); why != "" || err != nil {
		t.Fatalf("dead worker park: %s %v", why, err)
	}
	stored, err := store.LoadActivityState()
	if err != nil {
		t.Fatal(err)
	}
	unread := false
	for _, row := range stored.Rows {
		if row.SessionID == id && row.Completion != nil && row.Completion.CompletedOrdinal == 7 && row.State == store.ActivityRetained && row.Seq > stored.ReadThroughSeq {
			unread = true
		}
	}
	if !unread {
		t.Fatalf("missing unread alert: %+v", stored.Rows)
	}
	parked, err := store.ReadDurableSessionRecord(id)
	if err != nil || parked.State != core.SessionStateParked || parked.NativeSessionID == nil || *parked.NativeSessionID != native {
		t.Fatalf("stored record %+v, %v", parked, err)
	}
}

// The idle limit counts from when the daemon saw the work end, whatever the
// clock of the worker says, and whether or not that worker still runs.
func TestReplacementParkCountsTheIdleLimitOnTheDaemonsClock(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	const id = "session-1"
	record := saveTopLevel(t, id, core.SessionStateRunning)
	state := testRuntimeStateLoadingTheStore(t)
	minutes := uint32(50)
	if _, _, err := core.ConfigUpdate(func(c *core.Config) (struct{}, error) {
		c.Advanced.IdleParkAfterMinutes = &minutes
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	projection := core.MaterializedSessionEmpty(id)
	projection.AppliedEventOrdinal = 9
	projection.AppliedEventDigest = strings.Repeat("1", 64)
	offered := func() map[string]bool {
		t.Helper()
		loaded, err := controller.ControllerLoad()
		if err != nil {
			t.Fatal(err)
		}
		return map[string]bool{
			"live": state.offerReplacementPark(t.Context(), &loaded, id, record.Target, controller.IdleParkInsteadOfUpgrade, core.ProcessExecutor{}) != nil,
			"dead": state.offerDeadWorkerPark(t.Context(), id, record.Target, core.ProcessExecutor{}) != nil,
		}
	}
	endedAt := func(skew, ago time.Duration) {
		t.Helper()
		projection.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "first", CompletedOrdinal: 7, CompletedAtMs: time.Now().Add(skew - ago).UnixMilli(), Outcome: core.TurnOutcomeKindCompleted{StopReason: "end_turn"}}
		if err := store.SaveMaterializedSession(&projection); err != nil {
			t.Fatal(err)
		}
	}
	for _, skew := range []time.Duration{0, time.Hour, -time.Hour} {
		for _, ago := range []time.Duration{40 * time.Minute, time.Hour} {
			endedAt(skew, ago)
			for _, work := range []store.WorkCompleteState{store.WorkCompleteStateOpen, store.WorkCompleteStateDismissed} {
				decideWorkComplete(t, id, work, 7, ago)
				for worker, got := range offered() {
					if want := ago > 50*time.Minute; got != want {
						t.Errorf("%s worker's clock ahead by %v, work %s ended %v ago: park offered = %v", worker, skew, work, ago, got)
					}
				}
			}
		}
	}
	// The daemon has not judged the last turn, so it does not know since when
	// the work is complete.
	endedAt(-time.Hour, 0)
	decideWorkComplete(t, id, store.WorkCompleteStateOpen, 6, 2*time.Hour)
	for worker, got := range offered() {
		if got {
			t.Errorf("%s worker: offered a park from the end of an earlier turn", worker)
		}
	}
}

// A Resume can leave once its wake is accepted. A store failure, before or
// after that, is not reported: every joined waiter gets it as the store's, and
// after acceptance the session's actor finishes the boot. Only a refusal is
// reported, once for all waiters.
func TestAStoreFailureOfAWakeIsReportedOnlyWithARefusal(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	logs := startupRetryLogs(t)
	state := testRuntimeStateLoadingTheStore(t)
	unreadable := &store.LocalFailure{Cause: errors.New("disk I/O error")}
	for _, wake := range []struct {
		name     string
		accepted bool
		failure  error
		reports  int
	}{
		{"waiting", false, unreadable, 0},
		{"accepted", true, unreadable, 0},
		{"refused", false, errors.Join(core.RefusalPrecondition("the container is gone"), unreadable), 1},
	} {
		t.Run(wake.name, func(t *testing.T) {
			record := saveTopLevel(t, wake.name, core.SessionStateParked)
			if err := state.ReloadController(t.Context()); err != nil {
				t.Fatal(err)
			}
			watch, finish := heldUnpark(t, state, record)
			resumed, err := state.startResumeSession(t.Context(), client.ResumeSessionRequest{SessionID: record.ID, WorkspaceID: record.WorkspaceID, ProfileID: record.LastProfile, TargetTemplateID: record.TargetTemplateID}, NewLifecycleControl())
			if err != nil {
				t.Fatal(err)
			}
			queued := make(chan error, 1)
			go func() { queued <- state.UnparkSession(t.Context(), record.ID) }()
			stillWaiting(t, queued, "queued input")
			if wake.accepted {
				state.acceptWake(record.ID)
				if _, err := resumed.accepted(t.Context()); err != nil {
					t.Fatal(err)
				}
				resumed.acceptance.Close()
				resumed.result.Close()
			}
			finish(wake.failure)
			if _, err := startupTestWaitResult(t, watch, parkTestTimeout); err == nil || store.IsLocalFailure(err) != (wake.reports == 0) {
				t.Errorf("the wake ended with %v, local = %v", err, store.IsLocalFailure(err))
			}
			if !wake.accepted {
				if _, err := resumed.accepted(t.Context()); err == nil || !strings.Contains(err.Error(), "disk I/O error") {
					t.Errorf("the waiting Resume got %v, want the store failure", err)
				}
			}
			if err := waitForResult(t, queued, "queued input"); err == nil || store.IsLocalFailure(err) != (wake.reports == 0) {
				t.Errorf("queued input got %v", err)
			}
			notices, err := store.LoadSessionNotices(record.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(notices) != wake.reports {
				t.Errorf("the conversation has %d notices, want %d", len(notices), wake.reports)
			}
			if count := startupLogLines(logs, "ERROR", "session_id="+record.ID+" "); count != wake.reports {
				t.Errorf("the log has %d errors, want %d", count, wake.reports)
			}
		})
	}
}
