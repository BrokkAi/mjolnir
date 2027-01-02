// Port of the test helpers of mj-daemon/src/daemon/tests.rs that tests in
// several parts of that file share (dmn-t): the test HTTP APIs, the runtime
// states over the store, the startup-prompt fixtures, and the isolated-child
// launchers. The helpers only one group of tests uses sit beside those tests,
// in the daemon_tests_*_test.go file of the group. Earlier units ported
// `runtime_test_session` and `runtime_test_subagent` (daemon_close_workspace_test.go),
// `ready_startup_view` (daemon_delegation_test.go), the first runtime-state
// builders and `TestRemoteManager` (daemon_tests_support_test.go).

package daemon

import (
	"context"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"

	schema "github.com/BrokkAi/acp-go/schema"
)

// testHTTPAPI is what Rust's `start_test_http_api` and
// `start_test_dashboard_http_api` return: the loopback client of the started
// HTTP API, the token that stops it, and the server task's result.
type testHTTPAPI struct {
	HTTP *client.HttpDaemonClient
	// URL is the base URL of the listener, for a client with another token.
	URL string
	// Shutdown ends the server (Rust: `CancellationToken::cancel`).
	Shutdown context.CancelFunc
	// stopped yields once what the server task returned.
	stopped <-chan error
	// actions is the queue the server's handlers send their actions through,
	// as startAPI returned it; zero for a fixture that runs no control loop.
	actions async.MpscSender[server.ControllerRequest]
}

// Wait is `server.await.unwrap().unwrap()`: it waits for the server to end,
// which the caller asked for with Shutdown, and fails the test when it ended
// with an error.
func (a testHTTPAPI) Wait(t *testing.T) {
	t.Helper()
	select {
	case err := <-a.stopped:
		if err != nil {
			t.Fatalf("the test HTTP API ended with an error: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the test HTTP API did not stop")
	}
}

// Stop shuts the server down and waits for it.
func (a testHTTPAPI) Stop(t *testing.T) {
	t.Helper()
	a.Shutdown()
	a.Wait(t)
}

const testHTTPAPIToken = "direct-test-token"

// startTestHTTPAPI is `start_test_http_api`: the daemon's real HTTP API with
// its delegation services, over state.
func startTestHTTPAPI(t *testing.T, state *RuntimeState) testHTTPAPI {
	t.Helper()
	return startTestHTTPAPIWithRevisions(t, state, state.revisions)
}

func startTestHTTPAPIWithRevisions(t *testing.T, state *RuntimeState, revisions runtimeRevisions) testHTTPAPI {
	t.Helper()
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatalf("remote manager: %v", err)
	}
	t.Cleanup(remote.Shutdown.Close)
	updates, delegationUpdates := sessionruntime.DelegationChannel()
	shutdown, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// Hard-won: #2258: a quota check of a test profile ran a real `npm install`
	// or the host's Codex, and the wait for it below outlasted Stop's. No test
	// of this fixture reads quota, so the refresher gets no profile to check.
	services, delegation := spawnWithQuotaSourceReader(state, remote.Control, *delegationUpdates, shutdown,
		func(controller.Controller) []accounts.QuotaRefreshRequest { return nil })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	options, task, err := startAPI(t.Context(), listener, testHTTPAPIToken, shutdown, remote.Control, state, services, revisions)
	if err != nil {
		_ = listener.Close()
		t.Fatalf("start the API: %v", err)
	}
	stopped := make(chan error, 1)
	go func() {
		// The manager and the delegation sender live as long as the server.
		_ = remote
		_ = updates
		result, err := task.Join(context.Background())
		if err == nil {
			err = result.Err
		}
		if err == nil {
			delegationResult, delegationErr := delegation.Join(context.Background())
			err = delegationErr
			if err == nil {
				err = delegationResult.Err
			}
			// The delegation coordinator ended its quota refresher; a test
			// must not remove a profile home under a check still running.
			<-services.quotaRefresherStopped
		}
		stopped <- err
	}()
	http, err := client.NewHttpDaemonClient("http://"+address, testHTTPAPIToken)
	if err != nil {
		t.Fatal(err)
	}
	return testHTTPAPI{HTTP: http, URL: "http://" + address, Shutdown: cancel, stopped: stopped, actions: options.ActionTx}
}

// startTestDashboardHTTPAPI is `start_test_dashboard_http_api`: it exercises
// the HTTP routes and the real runtime without starting unrelated viewer
// maintenance jobs that also publish runtime revisions.
func startTestDashboardHTTPAPI(t *testing.T, state *RuntimeState) testHTTPAPI {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return startTestDashboardHTTPAPIOn(t, state, listener)
}

// startTestDashboardHTTPAPIOn is `start_test_dashboard_http_api_on`.
func startTestDashboardHTTPAPIOn(t *testing.T, state *RuntimeState, listener net.Listener) testHTTPAPI {
	t.Helper()
	address := netip.MustParseAddrPort(listener.Addr().String())
	snapshots, err := state.subscribeBrowserViews()
	if err != nil {
		t.Fatal(err)
	}
	actionTx, _ := async.NewMpsc[server.ControllerRequest](1)
	options, err := server.NewServerOptions(
		address,
		snapshots,
		state.browserConversations(),
		server.ServerRequests{ActionTx: actionTx},
		server.BrowserSource{
			Revisions: state.revisions.subscribe(),
			Views: func(cursor *wiretypes.RuntimeCursor) (server.BrowserViews, error) {
				return state.browserViews(cursor)
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	shutdown := options.ShutdownCancel
	t.Cleanup(shutdown)
	options.SetLoopbackToken(testHTTPAPIToken)
	options.SetAPIToken("public-test-token")
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	options.SetSubagentBackend(&backend)
	stopped := make(chan error, 1)
	go func() {
		stopped <- server.RunServerOnListener(context.Background(), options, listener)
	}()
	http, err := client.NewHttpDaemonClient("http://"+address.String(), testHTTPAPIToken)
	if err != nil {
		t.Fatal(err)
	}
	return testHTTPAPI{HTTP: http, URL: "http://" + address.String(), Shutdown: shutdown, stopped: stopped}
}

// testRuntimeStateLoadingTheStore is `test_runtime_state_loading_the_store`: a
// runtime whose controller comes from the real store, for the tests that
// exercise a daemon operation end to end in an isolated data directory.
func testRuntimeStateLoadingTheStore(t *testing.T) *RuntimeState {
	t.Helper()
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := runtimeStateNewWithControllerLoader(remote.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)
	t.Cleanup(state.stopStartupQueues)
	return state
}

// testRuntimeStateLoadingTheStoreWithLiveRecovery is
// `test_runtime_state_loading_the_store_with_live_recovery`: the runtime over
// the real store, with the recovery gate and the worker upgrade coordinator
// it was built with.
func testRuntimeStateLoadingTheStoreWithLiveRecovery(t *testing.T) (*RuntimeState, *core.RecoveryGate, *WorkerUpgradeCoordinator) {
	t.Helper()
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatalf("remote manager: %v", err)
	}
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatalf("load the controller: %v", err)
	}
	state := runtimeStateNewWithControllerLoader(remote.Control, loaded, recovery, upgrades.Observer(), controller.ControllerLoad)
	t.Cleanup(state.stopStartupQueues)
	return state, recovery, upgrades
}

// storeRuntimeWithManager is `store_runtime_with_manager`: a runtime whose
// controller is the store's, over a test remote manager of ids.
func storeRuntimeWithManager(t *testing.T, ids ...string) (*RuntimeState, *testRemoteManager, *WorkerUpgradeCoordinator) {
	t.Helper()
	manager := newTestRemoteManager(t, ids...)
	gate := manager.control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(manager.control, gate)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatalf("load the controller: %v", err)
	}
	state := runtimeStateNewWithControllerLoader(manager.control, loaded, gate, upgrades.Observer(), controller.ControllerLoad)
	// The startup queues stop when the test ends, before its store closes.
	t.Cleanup(state.stopStartupQueues)
	return state, manager, upgrades
}

// testMetadata is `test_metadata`.
func testMetadata(address netip.AddrPort) client.DaemonMetadata {
	return client.DaemonMetadata{
		ProtocolVersion: client.ProtocolVersion,
		Pid:             1,
		Address:         address,
		Token:           "right-token",
		StartedAt:       "now",
		BuildVersion:    "test",
		InstanceID:      "",
		Placement:       client.DaemonPlacement{Kind: client.DaemonPlacementKindHost},
	}
}

// nextSubmit is the free `next_submit`: the text of the next prompt the
// daemon submits, and the reply to answer it with.
func nextSubmit(t *testing.T, manager *testRemoteManager) (string, *async.OneshotSender[sessionruntime.ClientSubmitReply]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request, ok := manager.requests.Recv(ctx)
	if !ok {
		t.Fatal("a queued prompt did not reach the session manager")
	}
	submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit)
	if !isSubmit {
		t.Fatalf("expected a submitted prompt, got %T", request)
	}
	return submittedPromptText(t, submit.Command), submit.Reply
}

// submittedPromptText is `submitted_prompt_text`.
func submittedPromptText(t *testing.T, command core.RelayCommand) string {
	t.Helper()
	prompt, ok := command.(core.RelayCommandPrompt)
	if !ok {
		t.Fatalf("expected a prompt command, got %T", command)
	}
	var text string
	for _, block := range prompt.Prompt {
		if block.Kind != schema.ContentBlockKindText || block.Text == nil {
			t.Fatalf("expected text content, got %+v", block)
		}
		text += block.Text.Text
	}
	return text
}

// noRequestWithin is `timeout(d, manager.requests.recv()).await.is_err()`:
// whether no request reaches the manager within d.
func (m *testRemoteManager) noRequestWithin(d time.Duration) bool {
	ctx, cancel := context.WithTimeout(m.t.Context(), d)
	defer cancel()
	_, ok := m.requests.Recv(ctx)
	return !ok
}

// insertStartingSession is `insert_starting_session`: `session-1` as a
// session that is still coming up, which is when a startup prompt can be
// queued.
func insertStartingSession(t *testing.T, state *RuntimeState, draft string) {
	t.Helper()
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateProvisioning)
	session.DraftInput = draft
	if err := store.SaveSession(&session); err != nil {
		t.Fatalf("save the starting session: %v", err)
	}
	if _, found := state.SessionRecord(session.ID); !found {
		t.Fatal("the starting session is not in the daemon's controller")
	}
}

// emptyArchiveSnapshot is `empty_archive_snapshot`: the smallest archived
// snapshot a hand-off step can carry.
func emptyArchiveSnapshot() core.CanonicalSessionSnapshot {
	return core.CanonicalSessionSnapshot{
		EventFrontier:       0,
		EventFrontierDigest: core.RelayEventGenesisDigest,
		Session: core.CanonicalSessionState{
			Execution: core.CanonicalExecutionState{State: core.CanonicalExecutionStateIdle},
		},
		Transcript:    []core.CanonicalTranscriptItem{},
		QueuedPrompts: []core.CanonicalQueuedPrompt{},
	}
}

// queuedPromptAction is `queued_prompt_action`.
func queuedPromptAction(text string) client.StartupPromptRequest {
	return client.StartupPromptRequest{
		MoveOperationID: nil,
		CommandID:       "startup-" + text,
		Text:            text,
		Prompt:          []schema.ContentBlock{{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}}},
		EncodedDraft:    text,
		InheritedDraft:  nil,
	}
}

// queuedMovePromptAction is `queued_move_prompt_action`.
func queuedMovePromptAction(text string, origin string) client.StartupPromptRequest {
	action := queuedPromptAction(text)
	action.MoveOperationID = &origin
	return action
}

// sessionDraftInput is `session_draft_input`.
func sessionDraftInput(t *testing.T, state *RuntimeState) string {
	t.Helper()
	record, found := state.SessionRecord("session-1")
	if !found {
		t.Fatal("the test session is no longer in memory")
	}
	return record.DraftInput
}

// unconfirmed is `unconfirmed`: a failure whose delivery is unknown, as the
// session actor reports a lost reply or a broken connection. A bare string
// is a definite refusal instead.
func unconfirmed(message string) client.SubmitFailure {
	return client.SubmitFailure{Message: message, Unconfirmed: true, Refused: false}
}

// refused is `refused`: a failure the worker itself returned after reading
// the command.
func refused(message string) client.SubmitFailure {
	return client.SubmitFailure{Message: message, Unconfirmed: false, Refused: true}
}

// noticeTexts is `notice_texts`.
func noticeTexts(state *RuntimeState) []string {
	notices := state.notices.Lock()
	defer state.notices.Unlock()
	texts := make([]string, 0, len(*notices))
	for _, entry := range *notices {
		texts = append(texts, entry.notice.Text)
	}
	return texts
}

// waitForStartupPause is `wait_for_startup_pause`: it waits for the notice
// that startup delivery paused with the prompts still saved.
func waitForStartupPause(t *testing.T, state *RuntimeState) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, text := range noticeTexts(state) {
			if strings.Contains(text, "remains saved") {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("startup delivery did not report its saved work")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// inIsolatedParkedTest is `in_isolated_parked_test`: it runs the calling test
// alone in a child with its own store, session index and home, and reports
// whether the caller is that child (the caller returns when it is not).
func inIsolatedParkedTest(t *testing.T) bool {
	t.Helper()
	return resumeInIsolatedParkedTest(t)
}

// parkedChild is `parked_child`: a parked child on a bare target under root,
// whose worker root holds a `hel` that records any attempt to start it in
// `root/started`.
func parkedChild(t *testing.T, root string, childID string, parentID string, workspaceID string) core.SessionRecord {
	t.Helper()
	workerRoot := filepath.Join(root, childID)
	if err := os.MkdirAll(workerRoot, 0o777); err != nil {
		t.Fatal(err)
	}
	core.InstallScriptOnlyFake(workerRoot, "hel",
		"#!/bin/sh\n[ \"$2\" = stop ] && exit 0\necho started >> "+filepath.Join(root, "started")+"\n")
	child := runtimeTestSession(childID, workspaceID, core.SessionStateParked)
	child.Target = core.TargetLocatorLocalBare{WorkerRoot: workerRoot}
	title := "Map the parser"
	child.SessionTitleOverride = &title
	subagent := runtimeTestSubagent(childID, parentID)
	if err := store.SaveSubagentSession(&child, &subagent); err != nil {
		t.Fatal(err)
	}
	return child
}

// inHeldCloseChild is `in_held_close_child`: it runs the calling test alone
// with its own store, behind the scripted relay, holding the first request
// that submits held, and reports whether the caller is that child (the caller
// returns when it is not).
func inHeldCloseChild(t *testing.T, held string) bool {
	t.Helper()
	const child = "MJ_TEST_HELD_CLOSE_CHILD"
	if _, isChild := os.LookupEnv(child); isChild {
		return true
	}
	directory := t.TempDir()
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
		Env(child, "1").
		Env(core.LatchRelayJournalsBeforeClose, core.LateHarnessNotification).
		Env(core.LatchRelayHoldCommand, held).
		Env(core.LatchRelayHoldPath, filepath.Join(directory, "relay-hold")).
		IsolatedStore(directory))
	return false
}
