// Port of mj-daemon/src/daemon/tests.rs, the atomic-suspend stand-in
// (dmn-t): `atomic_suspend_stand_in_case` (22138-22757), the three suspend
// hooks (13-53) it drives, and the `suspend_real_worker_proxy_child` test the
// session manager runs as the relay's stdio proxy (19520). The hooks are the
// atomic pointers of daemon_close.go (`suspendReservationTestHook`,
// `suspendBeforeEnqueueTestHook`, `suspendAfterClosingTestHook`). The tests
// that use the helper are in daemon_tests_atomic_suspend_cases_test.go and
// in the files of the units that own the other `suspend_*` tests.

package daemon

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

const (
	// atomicSuspendChild is `CHILD` of `atomic_suspend_stand_in_case`: it
	// marks the isolated child the case runs in.
	atomicSuspendChild = "MJ_TEST_ATOMIC_SUSPEND_STAND_IN"
	// atomicSuspendSessionID is `ID` of `atomic_suspend_stand_in_case`.
	atomicSuspendSessionID = "atomic-suspend-stand-in"
	// suspendProxyRootEnv is the variable `suspend_real_worker_proxy_child`
	// reads the relay root from.
	suspendProxyRootEnv = "MJ_TEST_SUSPEND_PROXY_ROOT"
	// atomicSuspendWait bounds every wait of the case; it is not a production
	// timeout (Rust waits 10 s).
	atomicSuspendWait = 30 * time.Second
)

// suspendHookPair is the `(reached, resume)` pair of `Notify`s a test installs
// in one suspend hook: the hook signals reached and waits for resume. Like
// `Notify::notify_one`, a signal nobody waits for yet is kept, once.
type suspendHookPair struct {
	reached chan struct{}
	resume  chan struct{}
}

func newSuspendHookPair() *suspendHookPair {
	return &suspendHookPair{reached: make(chan struct{}, 1), resume: make(chan struct{}, 1)}
}

func notifyOne(signal chan struct{}) {
	select {
	case signal <- struct{}{}:
	default:
	}
}

// install is `*HOOK.lock().unwrap() = Some((reached, resume))`; the hook goes
// when the test ends.
func (p *suspendHookPair) install(t *testing.T, hook *atomic.Pointer[func(context.Context)]) {
	t.Helper()
	pause := func(ctx context.Context) {
		notifyOne(p.reached)
		// An aborted suspend (Rust drops the future at this await) goes on
		// with a cancelled context, which it refuses.
		select {
		case <-p.resume:
		case <-ctx.Done():
		}
	}
	hook.Store(&pause)
	t.Cleanup(func() { hook.Store(nil) })
}

// waitReached is `timeout(10 s, reached.notified()).await.unwrap()`.
func (p *suspendHookPair) waitReached(t *testing.T) {
	t.Helper()
	select {
	case <-p.reached:
	case <-time.After(atomicSuspendWait):
		t.Fatal("the suspend never reached its hook")
	}
}

// TestSuspendRealWorkerProxyChild is `suspend_real_worker_proxy_child`: the relay's
// stdio proxy the stand-in case's session manager starts as this test binary
// run again. Without the root variable it does nothing.
func TestSuspendRealWorkerProxyChild(t *testing.T) {
	root, set := os.LookupEnv(suspendProxyRootEnv)
	if !set {
		return
	}
	if err := worker.Proxy(t.Context(), root); err != nil {
		t.Fatal(err)
	}
}

// atomicSuspendStandIn is the stand-in relay `atomic_suspend_stand_in_case`
// serves over the worker's control socket: a durable relay behind a socket
// that answers suspend reservations the way a scenario needs.
type atomicSuspendStandIn struct {
	t        *testing.T
	listener *core.LocalListener
	socket   *core.SocketGuard
	relayMu  sync.Mutex
	relay    *worker.DurableRelay
	root     string
	// monitor refuses every reservation for a live monitor.
	monitor bool
	// teardownReleased is set once a test lets an aborted suspend's lifecycle
	// run on to its teardown, which removes the worker's root under the
	// stand-in.
	teardownReleased atomic.Bool

	held    atomic.Bool
	spoiled atomic.Bool
	// reserves counts the connections that reserved.
	reserves                    atomic.Int64
	connections                 atomic.Int64
	reservationConnectionClosed atomic.Bool
	reservationConnection       atomic.Int64
	syncConnection              atomic.Int64

	acceptor sync.WaitGroup
	serving  sync.WaitGroup
	mu       sync.Mutex
	open     map[net.Conn]struct{}
	stopOnce sync.Once
}

func rootIsGone(root string) bool {
	_, err := os.Stat(root)
	return errors.Is(err, os.ErrNotExist)
}

func (s *atomicSuspendStandIn) accept() {
	defer s.acceptor.Done()
	for {
		pending, err := s.listener.AcceptPending()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				s.t.Errorf("accept a stand-in connection: %v", err)
			}
			return
		}
		conn, err := pending.Finish()
		if err != nil {
			s.t.Errorf("authenticate a stand-in connection: %v", err)
			continue
		}
		connectionID := s.connections.Add(1)
		s.mu.Lock()
		s.open[conn] = struct{}{}
		s.serving.Add(1)
		s.mu.Unlock()
		go s.serve(conn, connectionID)
	}
}

// stop is `server.abort()` and its await: no new connection, and the
// connections still open are closed (Rust leaves them to their clients) so
// every task ends before the relay goes.
func (s *atomicSuspendStandIn) stop() {
	s.stopOnce.Do(func() {
		if err := s.listener.Close(); err != nil {
			s.t.Errorf("close the stand-in listener: %v", err)
		}
		s.socket.Drop()
		s.acceptor.Wait()
		s.mu.Lock()
		for conn := range s.open {
			_ = conn.Close()
		}
		s.mu.Unlock()
		finished := make(chan struct{})
		go func() {
			s.serving.Wait()
			close(finished)
		}()
		select {
		case <-finished:
		case <-time.After(atomicSuspendWait):
			s.t.Errorf("the stand-in connections did not end")
		}
	})
}

func (s *atomicSuspendStandIn) reservation(request *core.RelayRequestEnvelope, commandID string, ownsBarrier **string) core.RelayResponseEnvelope {
	var refused core.SuspendBusyReason
	switch {
	case s.monitor:
		description := "fixture monitor"
		refused = core.SuspendBusyReasonLiveMonitor{Count: 1, Description: &description}
	case s.spoiled.Load():
		detail := "relay state changed while suspend was checking the session"
		refused = core.SuspendBusyReasonRunningOrStartingTurn{Detail: &detail}
	}
	if refused == nil {
		if *ownsBarrier == nil {
			s.relayMu.Lock()
			if s.relay.OperationalState().Execution != core.RelayExecutionStateClosed {
				reason := "atomic suspend reservation"
				submit := *request
				submit.Request = core.RelayRequestSubmit{
					CommandID: commandID,
					Command: core.RelayCommandBeginCheckpoint{
						Reason:                     &reason,
						PreservesUncertainSteering: true,
					},
				}
				response := s.relay.Handle(submit)
				if body, ok := response.Body.(core.RelayResponseBodyOk); !ok {
					s.t.Errorf("the barrier request was refused: %#v", response)
				} else if _, ok := body.Payload.(core.RelayResponsePayloadAccepted); !ok {
					s.t.Errorf("the barrier request was not accepted: %#v", response)
				}
				claimed, err := s.relay.ClaimPendingCommands(true)
				if err != nil {
					s.t.Errorf("claim the barrier command: %v", err)
				}
				found := false
				for _, item := range claimed {
					found = found || item.CommandID == commandID
				}
				if !found {
					s.t.Errorf("the barrier command %s was not claimed: %#v", commandID, claimed)
				}
				if _, err := s.relay.RecordCheckpointReady(commandID); err != nil {
					s.t.Errorf("record the barrier ready: %v", err)
				}
			}
			s.relayMu.Unlock()
			*ownsBarrier = &commandID
		}
		s.held.Store(true)
	}
	var ordinal *uint64
	if refused == nil {
		one := uint64(1)
		ordinal = &one
	}
	return core.RelayResponseEnvelope{
		RequestID:       request.RequestID,
		ProtocolVersion: core.RelayProtocolVersion,
		Body: core.RelayResponseBodyOk{
			Payload: core.RelayResponsePayloadSuspendReservation{Ordinal: ordinal, Refused: refused},
		},
	}
}

func (s *atomicSuspendStandIn) serve(conn net.Conn, connectionID int64) {
	defer s.serving.Done()
	defer conn.Close()
	reader := bufio.NewReader(conn)
	var ownsBarrier *string
	reserved := false
	for {
		request, err := core.ReadRelayFrame(reader)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, net.ErrClosed) &&
				!errors.Is(err, syscall.ECONNRESET) {
				s.t.Errorf("read a stand-in relay request: %v", err)
			}
			break
		}
		if request == nil {
			break
		}
		if _, ok := request.Request.(core.RelayRequestAttach); ok {
			s.syncConnection.Store(connectionID)
		}
		var response core.RelayResponseEnvelope
		switch typed := request.Request.(type) {
		case core.RelayRequestReserveSuspendIdle:
			s.reservationConnection.Store(connectionID)
			if !reserved {
				s.reserves.Add(1)
			}
			reserved = true
			response = s.reservation(request, typed.CommandID, &ownsBarrier)
		case core.RelayRequestSetOperatorAway:
			s.relayMu.Lock()
			state := s.relay.OperationalState()
			s.relayMu.Unlock()
			response = core.RelayResponseEnvelope{
				RequestID:       request.RequestID,
				ProtocolVersion: core.RelayProtocolVersion,
				Body:            core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadStatus{State: state}},
			}
		case core.RelayRequestSetSubagentAdmission:
			response = core.RelayResponseEnvelope{
				RequestID:       request.RequestID,
				ProtocolVersion: core.RelayProtocolVersion,
				Body: core.RelayResponseBodyOk{
					Payload: core.RelayResponsePayloadSubagentAdmissionChanged{Open: typed.Open},
				},
			}
		case core.RelayRequestReadRetiredLogins:
			response = core.RelayResponseEnvelope{
				RequestID:       request.RequestID,
				ProtocolVersion: core.RelayProtocolVersion,
				Body: core.RelayResponseBodyOk{
					Payload: core.RelayResponsePayloadRetiredLogins{
						Logins:   []core.RetiredLoginSnapshot{},
						HasMore:  false,
						Deferred: false,
					},
				},
			}
		default:
			s.relayMu.Lock()
			response = s.relay.Handle(*request)
			s.relayMu.Unlock()
		}
		if err := core.WriteRelayFrame(conn, response); err != nil {
			break
		}
	}
	if reserved {
		s.reservationConnectionClosed.Store(true)
	}
	if ownsBarrier != nil {
		s.relayMu.Lock()
		_, _, err := s.relay.CancelCheckpointBarrierOnDisconnect(*ownsBarrier)
		s.relayMu.Unlock()
		switch {
		case err == nil:
		case s.teardownReleased.Load() && rootIsGone(s.root):
			// Rust's `unwrap` panics here in a detached task that nobody
			// joins; the released teardown has removed the relay under it.
			s.t.Logf("the released teardown removed the stand-in relay: %v", err)
		default:
			s.t.Errorf("cancel the stand-in barrier on disconnect: %v", err)
		}
		s.held.Store(false)
	}
}

// atomicSuspendStandInCase is `atomic_suspend_stand_in_case`: it runs the
// calling test alone in a child process with its own store, and there serves
// a stand-in relay that reserves the suspend, while the daemon suspends the
// session the scenario names. The scenarios are "spoiled", "borrow-sealed",
// "closing", "startup", "late-mail", "mail", "untracked", "borrow-monitor",
// "monitor", "interrupt", "error-monitor" and "unreadable". The session is on
// a local bare target; "unreadable" runs on every placement this host has.
func atomicSuspendStandInCase(t *testing.T, scenario string) {
	t.Helper()
	if _, isChild := os.LookupEnv(atomicSuspendChild); !isChild {
		placements := []fencedPlacement{fencedOnLocalBare}
		if scenario == "unreadable" {
			placements = fencedPlacements()
		}
		for _, placement := range placements {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
				Env(atomicSuspendChild, "1").
				Env(fencedPlacementKey, string(placement)).
				IsolatedStore(t.TempDir()))
		}
		return
	}
	inContainer := currentFencedPlacement(t) == fencedInContainer
	id := atomicSuspendSessionID
	if inContainer {
		// The stand-in container is this session's.
		id = core.LatchRelaySession
	}
	installIsolatedWriter(t)
	directory := core.ShortTempDir(t)
	root := filepath.Join(directory, id)
	if err := os.MkdirAll(root, 0o777); err != nil {
		t.Fatal(err)
	}
	stopMarker := filepath.Join(root, standInWorkerStopMarker)
	core.InstallScriptOnlyFake(root, "hel", "#!/bin/sh\ntouch '"+stopMarker+"'\nexit 1\n")
	relay, err := worker.DurableRelayOpen(root, id, "1.0.0")
	if err != nil {
		t.Fatalf("open the stand-in relay: %v", err)
	}
	// Rust drops the relay with the server task; it goes after every task
	// that holds it.
	t.Cleanup(relay.Shutdown)
	if _, err := relay.RecordObservation(core.RelayObservationSessionOpened{
		NativeSessionID:               "native",
		Resumed:                       true,
		NativeContinuityLost:          false,
		ReplacedUnusedNativeSessionID: nil,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
		t.Fatal(err)
	}
	if scenario == "borrow-sealed" {
		if _, err := relay.RecordObservation(core.RelayObservationClosed{}); err != nil {
			t.Fatal(err)
		}
		if got := relay.OperationalState().Execution; got != core.RelayExecutionStateClosed {
			t.Fatalf("execution = %v, want Closed", got)
		}
	}
	listener, socket, err := core.BindOwnedLocalListener(filepath.Join(root, "control.sock"))
	if err != nil {
		t.Fatalf("bind the stand-in control socket: %v", err)
	}
	standIn := &atomicSuspendStandIn{
		t:        t,
		listener: listener,
		socket:   socket,
		relay:    relay,
		root:     root,
		monitor:  scenario == "monitor" || scenario == "borrow-monitor" || scenario == "error-monitor",
		open:     map[net.Conn]struct{}{},
	}
	standIn.acceptor.Add(1)
	go standIn.accept()
	t.Cleanup(standIn.stop)
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Targets["local"] = core.TargetTemplateLocalBare{}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	repository := controller.CommittedRepository(t)
	remoteParent, remote := controller.NetworkRemoteFor(t, repository)
	record := store.CheckpointTestSession(id)
	clone := filepath.Join(remote, ".mj", "clones", id)
	if inContainer {
		if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			workerRoot := placeInStandInContainer(t, config, &record)
			installStandInContainerWorker(t, workerRoot)
			stopMarker = filepath.Join(workerRoot, standInWorkerStopMarker)
			bundle := store.LocalBundle(repository)
			config.Bundles[record.BundleID] = bundle
			clone = filepath.Join(os.Getenv(standInContainerRootKey),
				filepath.FromSlash(core.ContainerWorkspace), bundle.Repositories[0].Destination)
			return struct{}{}, nil
		}); err != nil {
			t.Fatal(err)
		}
	} else {
		record.TargetTemplateID = "local"
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: root}
		record.ProjectDirectory = &clone
		record.ManagedWorktree = &core.ManagedWorktree{
			SourceRepository:       remote,
			SourceProjectDirectory: remote,
			WorktreeRoot:           clone,
			Branch:                 "master",
			BaseCommit:             nil,
			Kind:                   core.ManagedCheckoutKindClone,
			Target:                 core.ManagedWorktreeTargetLocal{},
		}
	}
	if err := os.MkdirAll(filepath.Dir(clone), 0o777); err != nil {
		t.Fatal(err)
	}
	store.TestGit(remoteParent, []string{"clone", remote, clone})
	unconsented := filepath.Join(clone, "not-consented.txt")
	if err := os.WriteFile(unconsented, []byte("local work"), 0o666); err != nil {
		t.Fatal(err)
	}
	if scenario == "unreadable" {
		makeUnreadable(t, unconsented)
	}
	record.NoProjectMemory = true
	if scenario == "borrow-monitor" || scenario == "borrow-sealed" || scenario == "child-closing" {
		parent := record
		parent.ID = "borrow-parent"
		parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(filepath.Dir(root), parent.ID)}
		parent.ManagedWorktree = nil
		if err := store.SaveSession(&parent); err != nil {
			t.Fatal(err)
		}
		record.ManagedWorktree = nil
		if scenario == "borrow-sealed" {
			record.State = core.SessionStateClosing
		} else if scenario == "child-closing" {
			record.State = core.SessionStateRunning
		} else {
			record.State = core.SessionStateError
		}
		relation := runtimeTestSubagent(id, parent.ID)
		if err := store.SaveSubagentSession(&record, &relation); err != nil {
			t.Fatal(err)
		}
	} else {
		if scenario == "error-monitor" {
			record.State = core.SessionStateError
		}
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatalf("locate the test binary: %v", err)
	}
	// The relay client parses every stdout line as JSON, so the test
	// framework's own progress lines are dropped before they reach it.
	script := "\"$0\" -test.run '^TestSuspendRealWorkerProxyChild$' -test.v | grep --line-buffered '^{'"
	spec := core.NewCommandSpec("sh", []string{"-c", script, executable}).WithPurpose("test suspend proxy")
	spec.Env[suspendProxyRootEnv] = root
	channels, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatalf("spawn the session manager: %v", err)
	}
	t.Cleanup(channels.Shutdown.Close)
	if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{{
		SessionID:      id,
		Spec:           spec,
		WorkerRecovery: nil,
		ProjectMemory:  nil,
	}}); err != nil {
		t.Fatalf("send the relay target: %v", err)
	}
	handle, err := channels.Control.WaitForSession(t.Context(), id, atomicSuspendWait)
	if err != nil {
		t.Fatalf("the stand-in relay session: %v", err)
	}
	if err := handle.SyncNow(t.Context()); err != nil {
		t.Fatalf("sync the stand-in relay session: %v", err)
	}
	gate := channels.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(channels.Control, gate)
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatalf("load the controller: %v", err)
	}
	state := runtimeStateNewWithControllerLoader(channels.Control, loaded, gate, upgrades.Observer(), nil, controller.ControllerLoad)
	shutdown := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), atomicSuspendWait)
		defer cancel()
		if err := channels.Shutdown.Shutdown(ctx); err != nil {
			t.Fatalf("shut the session manager down: %v", err)
		}
		standIn.stop()
	}
	if scenario == "borrow-sealed" {
		recoverCtx, cancel := context.WithTimeout(t.Context(), atomicSuspendWait)
		defer cancel()
		if err := state.recoverSuspension(recoverCtx, id); err != nil {
			t.Fatalf("recover the sealed borrower's suspension: %v", err)
		}
		if got, found, err := store.LoadSessionState(id); err != nil || !found || got != core.SessionStateStopped {
			t.Fatalf("session state = %v (found %v, err %v), want Stopped", got, found, err)
		}
		if got := standIn.reserves.Load(); got != 0 {
			t.Fatalf("reserves = %d, want 0", got)
		}
		shutdown()
		return
	}
	pair := newSuspendHookPair()
	if scenario == "mail" {
		pair.install(t, &suspendReservationTestHook)
	}
	if scenario == "closing" || scenario == "child-closing" {
		pair.install(t, &suspendAfterClosingTestHook)
	}
	if scenario == "startup" || scenario == "late-mail" || scenario == "spoiled" {
		pair.install(t, &suspendBeforeEnqueueTestHook)
	}

	if scenario == "unreadable" {
		preflight, err := loaded.SuspendPreflight(id, false, false, false, core.ProcessExecutor{})
		if err != nil {
			t.Fatalf("suspend preflight: %v", err)
		}
		if len(preflight.Untracked) != 1 {
			t.Fatalf("untracked: %+v", preflight.Untracked)
		}
		keep := filepath.Join(clone, ".mj", "keep", id)
		if err := os.MkdirAll(keep, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(keep, "late"), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	withoutCheckpoint := scenario == "spoiled" || scenario == "startup" || scenario == "closing" ||
		scenario == "child-closing" || scenario == "late-mail" || scenario == "error-monitor"
	consent := core.SuspendConsent{

		WithoutCheckpoint:   withoutCheckpoint,
		ConfirmNoCheckpoint: withoutCheckpoint,
		Interrupt:           scenario == "interrupt",
	}
	suspendCtx, abortSuspend := context.WithCancel(t.Context())
	defer abortSuspend()
	pendingResult := make(chan error, 1)
	pendingEnded := make(chan struct{})
	go func() {
		defer close(pendingEnded)
		pendingResult <- state.SuspendSessionWithConsent(suspendCtx, id, consent)
	}()
	t.Cleanup(func() {
		abortSuspend()
		select {
		case <-pendingEnded:
		case <-time.After(atomicSuspendWait):
			t.Errorf("the suspend did not end")
		}
	})
	if scenario == "mail" || scenario == "late-mail" {
		pair.waitReached(t)
		if !standIn.held.Load() {
			t.Fatal("the stand-in barrier is not held")
		}
		event := core.MailboxEvent{
			Key:         "race-event",
			Source:      "parent",
			Wake:        true,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyParentMessage{Text: "hello"},
		}
		encoded, err := core.SerdeJSON(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(event.Key, id, string(encoded), true, false); err != nil {
			t.Fatalf("enqueue the racing mailbox event: %v", err)
		}
		notifyOne(pair.resume)
	}
	if scenario == "spoiled" {
		pair.waitReached(t)
		if !standIn.held.Load() {
			t.Fatal("the stand-in barrier is not held")
		}
		state.startupEnqueue.Lock()
		notifyOne(pair.resume)
		runtime.Gosched()
		runtime.Gosched()
		standIn.spoiled.Store(true)
		state.startupEnqueue.Unlock()
	}
	if scenario == "child-closing" {
		pair.waitReached(t)
		if got, found, err := store.LoadSessionState(id); err != nil || !found || got != core.SessionStateClosing {
			t.Fatalf("stored state = %v (found %v, err %v), want Closing", got, found, err)
		}
		if kind, held := state.InProgressCloseKind(id); !held || kind != core.CloseKindClose {
			t.Fatalf("in-progress close = %v (held %v), want Close", kind, held)
		}
		activeClose, held := state.sessionGate().CloseKind(id)
		if !held || activeClose != core.CloseKindClose {
			t.Fatalf("gate close = %v (held %v), want Close", activeClose, held)
		}
		decision := core.SubmissionFence(core.RecipientDispositionResumable, &activeClose, core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{}})
		if !decision.Refuse || decision.Reason != core.SubmissionFenceReasonClosingForGood {
			t.Fatalf("the fence answers %+v, want a refusal of a close for good", decision)
		}
		abortSuspend()
		notifyOne(pair.resume)
		suspendAfterClosingTestHook.Store(nil)
		shutdown()
		return
	}
	if scenario == "closing" {
		pair.waitReached(t)
		if got, known := state.SessionState(id); !known || got != core.SessionStateClosing {
			t.Fatalf("session state = %v (known %v), want Closing", got, known)
		}
		if !state.CloseIsRequested(id) {
			t.Fatal("the accepted suspend registered no close")
		}
		if _, held := state.sessionGate().CloseKind(id); held {
			t.Fatal("a plain suspend holds the gate")
		}
		if stored, err := store.LoadState(); err != nil {
			t.Fatal(err)
		} else if stored.CloseKinds.ContainsKey(id) {
			t.Fatal("a plain suspend persisted a close kind")
		}
		for _, late := range []struct {
			key  string
			body core.MailboxEventBody
		}{
			{"late-parent", core.MailboxEventBodyParentMessage{Text: "late"}},
			{"late-session", core.MailboxEventBodySessionMessage{
				From: core.Sender{Type: core.SenderSession, ID: "sender", Title: "sender"},
				Text: "late",
			}},
		} {
			event := core.MailboxEvent{Key: late.key, Source: "sender", Wake: true, CreatedAtMs: 1, Body: late.body}
			encoded, err := core.SerdeJSON(event)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.EnqueueMailboxEvent(late.key, id, string(encoded), true, false); err == nil {
				t.Fatalf("mail %s was admitted to a Closing session", late.key)
			}
			if exists, err := store.MailboxEventExists(late.key); err != nil || exists {
				t.Fatalf("mail %s exists = %v (err %v) after its refusal", late.key, exists, err)
			}
		}
		queueErr := state.queueStartupStepsWithIDs(t.Context(), id, []struct {
			V0 string
			V1 store.StartupStep
		}{{"late-prompt", store.StartupStepPrompt{Text: "late"}}}, nil, context.Background())
		if queueErr == nil {
			t.Fatal("a startup prompt was admitted to a Closing session")
		}
		if text := errorChainText(queueErr); !strings.Contains(text, "Closing") {
			t.Fatalf("startup prompt refusal = %q, want it to name Closing", text)
		}
		if delivery, err := store.LoadStartupDelivery("late-prompt"); err != nil || delivery != nil {
			t.Fatalf("startup delivery = %+v (err %v), want none", delivery, err)
		}
		// `pending.abort()` drops only the wait on the suspend; its
		// lifecycle is the daemon's and, once resumed, tears the session
		// down. The aborted wait's outcome is not observed.
		abortSuspend()
		standIn.teardownReleased.Store(true)
		notifyOne(pair.resume)
		select {
		case <-pendingEnded:
		case <-time.After(atomicSuspendWait):
			t.Fatal("the aborted suspend did not end")
		}
		// Rust's test goes on to shut down while the released lifecycle runs
		// out unobserved; wait for it to settle so it cannot race the
		// cleanup.
		settled := time.Now().Add(atomicSuspendWait)
		for {
			current, found, err := store.LoadSessionState(id)
			if err != nil {
				t.Fatal(err)
			}
			if found && current != core.SessionStateClosing {
				break
			}
			if !time.Now().Before(settled) {
				t.Fatal("the released suspend lifecycle never left Closing")
			}
			time.Sleep(10 * time.Millisecond)
		}
		suspendAfterClosingTestHook.Store(nil)
		shutdown()
		return
	}
	releaseStartupGate := func() {}
	if scenario == "startup" {
		startupGate := state.startupDeliveryGate(id)
		startupGate.Lock()
		releaseStartupGate = sync.OnceFunc(startupGate.Unlock)
		t.Cleanup(releaseStartupGate)
		pair.waitReached(t)
		if !standIn.held.Load() {
			t.Fatal("the stand-in barrier is not held")
		}
		if err := state.queueStartupStepsWithIDs(t.Context(), id, []struct {
			V0 string
			V1 store.StartupStep
		}{{"race-prompt", store.StartupStepPrompt{Text: "queued"}}}, nil, context.Background()); err != nil {
			t.Fatalf("queue the racing startup prompt: %v", err)
		}
		notifyOne(pair.resume)
	}
	var suspendErr error
	select {
	case suspendErr = <-pendingResult:
	case <-time.After(atomicSuspendWait):
		t.Fatal("the suspend did not return")
	}
	if suspendErr == nil {
		t.Fatal("the suspend succeeded")
	}
	message := errorChainText(suspendErr)
	// Clients offer to suspend with interrupt by the refusal's code alone,
	// so a refusal that interrupting clears must carry it and a blocker
	// refusal, whatever paths it names, must not.
	refusal, refused := core.RefusalOf(suspendErr)
	code, _ := refusal.Code()
	interruptClears := refused && code == core.InterruptSuspendRefusalCode
	switch scenario {
	case "mail", "late-mail", "spoiled", "startup", "monitor", "borrow-monitor", "error-monitor":
		if !interruptClears {
			t.Fatalf("suspend = %q (refusal %v, code %q), want the code %q", message, refused, code, core.InterruptSuspendRefusalCode)
		}
	default:
		if interruptClears {
			t.Fatalf("suspend = %q carries the code %q, which interrupting does not clear", message, core.InterruptSuspendRefusalCode)
		}
	}
	switch scenario {
	case "unreadable":
		if !strings.Contains(message, ".mj/keep/") || !strings.Contains(message, "not-consented.txt") {
			t.Fatalf("expected unreadable file and late keep refusal, got %s", message)
		}
	case "mail", "late-mail":
		if !strings.Contains(message, "undelivered mailbox events") {
			t.Fatalf("suspend = %q, want the undelivered-mail refusal", message)
		}
		if state.CloseIsRequested(id) {
			t.Fatal("the refused suspend left a close requested")
		}
		if exists, err := store.MailboxEventExists("race-event"); err != nil || !exists {
			t.Fatalf("racing mailbox event exists = %v (err %v)", exists, err)
		}
	case "spoiled":
		if !strings.Contains(message, "--interrupt") {
			t.Fatalf("suspend = %q, want it to name --interrupt", message)
		}
	case "startup":
		if !strings.Contains(message, "queued startup prompts") || !strings.Contains(message, "--interrupt") {
			t.Fatalf("suspend = %q, want the queued startup prompts refusal naming --interrupt", message)
		}
		if got, known := state.SessionState(id); !known || got != core.SessionStateRunning {
			t.Fatalf("session state = %v (known %v), want Running", got, known)
		}
		if delivery, err := store.LoadStartupDelivery("race-prompt"); err != nil || delivery == nil {
			t.Fatalf("startup delivery = %+v (err %v), want the queued prompt", delivery, err)
		}
	case "monitor", "borrow-monitor", "error-monitor":
		if !strings.Contains(message, "fixture monitor") || !strings.Contains(message, "--interrupt") {
			t.Fatalf("suspend = %q, want the live monitor refusal naming --interrupt", message)
		}
	default:
		if !strings.Contains(message, "not-consented.txt") {
			t.Fatalf("suspend = %q, want it to name not-consented.txt", message)
		}
	}
	wantState := core.SessionStateRunning
	if scenario == "borrow-monitor" || scenario == "error-monitor" {
		wantState = core.SessionStateError
	}
	if got, found, err := store.LoadSessionState(id); err != nil || !found || got != wantState {
		t.Fatalf("session state = %v (found %v, err %v), want %v", got, found, err, wantState)
	}
	if _, err := os.Stat(stopMarker); err == nil {
		t.Fatal("pre-acceptance refusal must never stop the worker")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat the stop marker: %v", err)
	}
	if scenario == "interrupt" {
		if got := standIn.reserves.Load(); got != 0 {
			t.Fatalf("reserves = %d, want 0", got)
		}
	} else if got := standIn.reserves.Load(); got != 1 {
		t.Fatalf("reserves = %d, want 1", got)
	}
	if scenario == "monitor" || scenario == "borrow-monitor" || scenario == "error-monitor" {
		if err := handle.SyncNow(t.Context()); err != nil {
			t.Fatalf("sync the session after the refusal: %v", err)
		}
		reservedOn := standIn.reservationConnection.Load()
		if reservedOn == 0 {
			t.Fatal("no connection reserved")
		}
		if got := standIn.syncConnection.Load(); got != reservedOn {
			t.Fatalf("sync connection = %d, reservation connection = %d", got, reservedOn)
		}
		if standIn.reservationConnectionClosed.Load() {
			t.Fatal("the reservation connection was disconnected")
		}
	} else if scenario != "interrupt" {
		deadline := time.Now().Add(atomicSuspendWait)
		for standIn.held.Load() {
			if !time.Now().Before(deadline) {
				t.Fatal("disconnect must cancel the stand-in barrier")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	releaseStartupGate()
	suspendReservationTestHook.Store(nil)
	suspendBeforeEnqueueTestHook.Store(nil)
	shutdown()
}
