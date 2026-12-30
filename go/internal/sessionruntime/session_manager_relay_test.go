// Port of mj-session-runtime/src/session_manager/tests.rs: the tests that run
// a session actor against a stand-in relay (this test binary, run again by
// LeasedRelayTarget) or a program that never answers.
//
// MJ_DATA_DIR is process-global, so every test that reaches the controller
// database runs in an exact child with its own data directory, as Rust's
// `run_in_isolated_child` does.

package sessionruntime

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

func openTestStoreDB(mode string) (*sql.DB, error) {
	return sql.Open("sqlite", core.SQLiteFileURI(store.DatabasePath(), "mode="+mode+"&_pragma=busy_timeout(5000)"))
}

// smRunInIsolatedChild runs the test alone, in a child of this binary with
// its own data and configuration directories.
func smRunInIsolatedChild(t *testing.T, marker string, test string) {
	t.Helper()
	targets.NewIsolatedTest(targets.TestName("session_manager::tests", test)).
		Env(marker, "1").
		IsolatedStore(t.TempDir()).
		Run(t)
}

// smRelayRoot is a relay root for a test that drops or detaches its own
// connections: the root is removed only after every relay proxy started in
// it has ended.
//
// Dropping a connection only begins to stop its proxies. A sync also starts
// the sub-agent queue observer, whose own proxy can still be starting when
// the test ends, and a stand-in relay logs every request into its root
// (requests.log), so a root removed under it is not empty when the removal
// finishes and `t.TempDir()` fails the test.
func smRelayRoot(t *testing.T) string {
	t.Helper()
	return RelayRootForTest(t)
}

// smRemoveTempDirsAfterRelayProxies holds the removal of every temporary
// directory this test registered up to now until each relay proxy this
// process started has ended, for a test whose stand-in relay writes into one
// of them. Call it after the last such t.TempDir() and before it starts an
// actor, whose own cleanup must run first.
func smRemoveTempDirsAfterRelayProxies(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { WaitForRelayProxiesForTest(t) })
}

// smIsChild is whether this process is the isolated child for marker.
func smIsChild(marker string) bool {
	_, isChild := os.LookupEnv(marker)
	return isChild
}

// smFailIfTheActorStalls turns a hang into a hard error: a deferred
// submission that is never answered would hang the suite instead of failing
// it.
func smFailIfTheActorStalls(t *testing.T, reason string) {
	t.Helper()
	smFailIfTheActorStallsAfter(t, 60*time.Second, reason)
}

// smFailIfTheActorStallsAfter is smFailIfTheActorStalls for a test whose own
// waits add up to more than a minute.
func smFailIfTheActorStallsAfter(t *testing.T, limit time.Duration, reason string) {
	t.Helper()
	timer := time.AfterFunc(limit, func() {
		fmt.Fprintln(os.Stderr, reason)
		os.Exit(101)
	})
	t.Cleanup(func() { timer.Stop() })
}

// smActorChannels are the ends a test holds on a running session actor.
type smActorChannels struct {
	commands   async.MpscSender[ActorCommand]
	releases   *async.Unbounded[ReturnedConnection]
	retirement *async.WatchSender[bool]
	view       *async.WatchCellReader[client.ManagedSessionView]
	updates    *SessionManagerUpdates
	sender     CoalescedUpdateSender
	// done is closed when the actor has returned.
	done <-chan struct{}
}

// smStartActor is Rust's `run_session_actor` test wrapper: the actor of
// target on fresh channels, with a recovery watch holding the target's plan.
func smStartActor(t *testing.T, target sessiontypes.RelaySessionTarget) *smActorChannels {
	return smStartActorWithReconnect(t, target, 0)
}

func smStartActorWithReconnect(t *testing.T, target sessiontypes.RelaySessionTarget, interval time.Duration) *smActorChannels {
	t.Helper()
	commandsTx, commandsRx := async.NewMpsc[ActorCommand](4)
	releases := async.NewUnbounded[ReturnedConnection]()
	retirementTx, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	viewRx := viewTx.Reader()
	updatesTx, updatesRx := CoalescedUpdateChannel()
	_, recoveryRx := async.NewWatch(target.WorkerRecovery)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		<-done
		WaitForRelayProxiesForTest(t)
	})
	go func() {
		defer close(done)
		queue := NewActorCommandQueue(commandsRx, target.SessionID)
		actor := newSessionActor(ctx, target, queue, releases, retirementRx, viewTx, updatesTx, recoveryRx)
		actor.reconnectInterval = interval
		defer queue.Close()
		defer updatesTx.Release()
		actor.run()
	}()
	return &smActorChannels{
		commands:   commandsTx,
		releases:   releases,
		retirement: retirementTx,
		view:       viewRx,
		updates:    updatesRx,
		sender:     updatesTx,
		done:       done,
	}
}

func smPrompt(text string) core.RelayCommand {
	return core.RelayCommandPrompt{Prompt: []schema.ContentBlock{
		{Kind: schema.ContentBlockKindText, Text: &schema.TextContent{Text: text}},
	}}
}

func smNewCommandID(t *testing.T, prefix string) string {
	t.Helper()
	id, err := client.NewCommandID(prefix)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// smSubmit queues a submission on the actor and returns its reply.
func smSubmit(t *testing.T, commands async.MpscSender[ActorCommand], command core.RelayCommand) *async.OneshotReceiver[SubmitReply] {
	t.Helper()
	reply, response := async.NewOneshot[SubmitReply]()
	err := commands.Send(context.Background(), ActorCommandSubmit{
		QueuedAt:  time.Now(),
		CommandID: smNewCommandID(t, "prompt"),
		Command:   command,
		Reply:     reply,
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// Hard-won: e8138769, #2020: An unreachable relay must publish its error instead of self-deadlocking the dashboard.
func TestUnreachableRelayPublishesErrorView(t *testing.T) {
	const child = "MJ_TEST_UNREACHABLE_RELAY_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestUnreachableRelayPublishesErrorView")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	// The actor's reconnect backoff runs on the bubble's clock, as it did on
	// tokio's paused one.
	synctest.Test(t, func(t *testing.T) {
		// A regression in the publish path deadlocks the actor instead of
		// returning an error, so convert a hang into a hard failure.
		smFailIfTheActorStalls(t, "unreachable relay error view was never published")
		target := smTarget("hel-relay-program-that-does-not-exist")
		target.SessionID = core.LeasedRelaySession
		actor := smStartActor(t, target)
		ctx := context.Background()
		for {
			if err := actor.view.Changed(ctx); err != nil {
				t.Fatal(err)
			}
			view := actor.view.BorrowAndUpdate()
			if view.Connected {
				continue
			}
			if view.Error == nil || view.Error.Kind != wiretypes.ViewErrorKindUnreachable {
				t.Fatalf("expected unreachable view, got %+v", view.Error)
			}
			if view.Error.Detail() != "The relay worker is unreachable. Retrying the connection." ||
				!strings.Contains(view.Error.In(l10n.For("fr")).Detail(), "injoignable") {
				t.Fatalf("unexpected error: %+v", view.Error)
			}
			break
		}
		update, ok := actor.updates.Recv(ctx)
		if !ok {
			t.Fatal("dashboard feed received the error view")
		}
		if update.SessionID != core.LeasedRelaySession {
			t.Fatalf("session = %s", update.SessionID)
		}
		if update.View.Connected {
			t.Fatal("the dashboard feed carried a connected view")
		}
		actor.retirement.SendReplace(true)
		synctest.Wait()
	})
}

// A relay actor for a session that has ended must stop, not keep reconnecting
// to a socket that will never exist again. Without this the daemon logs a
// failure for a dead worker every backoff period for as long as it runs,
// which is what #1078 reported alongside #1065.
//
// Hard-won: #1078: An ended session must stop retrying its dead worker and logging every backoff.
func TestATerminalSessionRetiresItsRelayActor(t *testing.T) {
	const child = "MJ_TEST_TERMINAL_ACTOR_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestATerminalSessionRetiresItsRelayActor")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	record, _ := state.Sessions.Get(core.LeasedRelaySession)
	record.State = core.SessionStateError
	lastError := "sub-agent startup failed: the worker process is gone"
	record.LastError = &lastError
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}

	// A worker that is never coming back: every connection attempt fails.
	spec := core.NewCommandSpec("sh", []string{"-c", "exit 1"}).WithPurpose("unreachable test relay worker")
	actor := smStartActor(t, sessiontypes.RelaySessionTarget{SessionID: core.LeasedRelaySession, Spec: spec})
	select {
	case <-actor.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the actor of a terminal session must stop reconnecting")
	}

	view := actor.view.Borrow()
	if view.Error == nil {
		t.Fatal("no terminal error")
	}
	reported := view.Error.Detail()
	if !strings.Contains(reported, "ended as error") || strings.Contains(reported, "the worker process is gone") {
		t.Fatalf("the last view must name the terminal state without the raw error: %s", reported)
	}
}

// The controller discards the record of a session whose managed target is
// gone. Its relay actor must read the missing record as the end of the
// session, not as an unanswered question, or it reconnects forever to a
// socket that no longer exists.
func TestADiscardedSessionRetiresItsRelayActor(t *testing.T) {
	const child = "MJ_TEST_DISCARDED_ACTOR_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestADiscardedSessionRetiresItsRelayActor")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	if err := store.DeleteSession(core.LeasedRelaySession); err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if state.Sessions.ContainsKey(core.LeasedRelaySession) {
		t.Fatal("the test needs a session the store no longer holds")
	}

	// A worker that is never coming back: every connection attempt fails.
	spec := core.NewCommandSpec("sh", []string{"-c", "exit 1"}).WithPurpose("unreachable test relay worker")
	actor := smStartActor(t, sessiontypes.RelaySessionTarget{SessionID: core.LeasedRelaySession, Spec: spec})
	select {
	case <-actor.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the actor of a discarded session must stop reconnecting")
	}
}

// A remote connect or catch-up can outlast the session manager's shutdown
// grace by minutes. Retirement has to end it, so the actor stops and answers
// the submissions it was holding; an abort after the grace would drop their
// replies, which a caller must read as possibly delivered.
//
// Hard-won: 8a895681: Daemon retirement must end an unanswered relay connect before shutdown aborts queued replies.
func TestRetirementEndsAConnectThatNeverAnswers(t *testing.T) {
	const child = "MJ_TEST_HUNG_CONNECT_RETIREMENT_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestRetirementEndsAConnectThatNeverAnswers")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	// A proxy that starts and never says hello, as an SSH relay to a busy host
	// can for the whole handshake timeout. It reports when it has started.
	root := smRelayRoot(t)
	neverAnswers := filepath.Join(root, "never-answers")
	if err := os.WriteFile(neverAnswers, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	hung := sessiontypes.RelaySessionTarget{SessionID: "session-1", Spec: LeasedRelayTarget(root).Spec}
	hung.Spec.Env[core.StandInRelayStartHold] = neverAnswers
	actor := smStartActor(t, hung)
	// Once the proxy has started, the actor's first sync is waiting on it.
	for {
		if _, err := os.Stat(neverAnswers + ".reached"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	response := smSubmit(t, actor.commands, smPrompt("hello"))
	job, jobResult := smRelayJobPair(true)
	if err := actor.commands.Send(context.Background(), ActorCommandRelayJob{Job: job}); err != nil {
		t.Fatal(err)
	}

	// Only retirement can end this connect before relayHandshakeTimeout: the
	// proxy never answers. A guard armed now, well inside that timeout, fails
	// an actor that sat the connect out; nothing here bets on how quickly a
	// correct actor stops.
	smFailIfTheActorStallsAfter(t, relayHandshakeTimeout/2, "a retired actor stayed in a connect that never answers")
	actor.retirement.SendReplace(true)
	<-actor.done
	// Both were answered by the time the actor stopped, so an abort after the
	// shutdown grace would have had nothing left to drop.
	answer, pending, err := response.TryRecv()
	if pending || err != nil {
		t.Fatalf("the queued submission was not answered when the actor stopped: pending %v, error %v", pending, err)
	}
	if answer.Failure == nil {
		t.Fatal("a retired actor must not deliver the prompt")
	}
	if !strings.Contains(answer.Failure.Failure.Message, "session manager stopped") {
		t.Fatalf("unexpected rejection: %+v", answer.Failure)
	}
	jobErr, pending, err := jobResult.TryRecv()
	if pending || err != nil {
		t.Fatalf("the queued job was not answered when the actor stopped: pending %v, error %v", pending, err)
	}
	if jobErr == nil || !RelayJobDeferredMarks(jobErr) {
		t.Fatalf("job error = %v, want a deferred job", jobErr)
	}
	if jobErr.Error() != RelayJobActorStopped {
		t.Fatalf("error = %q, want %q", jobErr, RelayJobActorStopped)
	}
}

// smLeasedActor is Rust's LeasedActor: an actor whose connection a test holds.
type smLeasedActor struct {
	*smActorChannels
	relayRoot       string
	credentialWakes *CredentialWakes
}

// smLeaseALiveActor starts an actor against a live relay and takes its
// connection under lease.
func smLeaseALiveActor(t *testing.T) (*smLeasedActor, uint64, *StandaloneSession) {
	return smLeaseALiveActorWithReconnect(t, 0)
}

func smLeaseALiveActorWithReconnect(t *testing.T, interval time.Duration) (*smLeasedActor, uint64, *StandaloneSession) {
	t.Helper()
	RegisterLeasedRelaySession()
	relayRoot := smRelayRoot(t)
	actor := smStartActorWithReconnect(t, LeasedRelayTarget(relayRoot), interval)
	reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
	err := actor.commands.Send(context.Background(), ActorCommandLease{
		Returns:   actor.releases,
		Admission: store.RelayAdmission(core.LeasedRelaySession),
		Reply:     reply,
		Mode:      LeaseModeNormal{},
	})
	if err != nil {
		t.Fatal(err)
	}
	granted := smMustRecv(t, response, 30*time.Second, "the actor answered the lease request")
	if granted.Err != nil {
		t.Fatalf("the actor leased its relay connection: %v", granted.Err)
	}
	lease := granted.Value
	leaseID := *lease.LeaseID
	lease.LeaseID = nil
	connection := lease.Connection
	lease.Connection = nil
	return &smLeasedActor{smActorChannels: actor, relayRoot: relayRoot, credentialWakes: actor.sender.CredentialWakes}, leaseID, connection
}

func smReturn(t *testing.T, actor *smLeasedActor, leaseID uint64, connection *StandaloneSession) {
	t.Helper()
	if err := actor.releases.Send(ReturnedConnection{LeaseID: leaseID, Connection: connection}); err != nil {
		t.Fatal(err)
	}
}

// smLease asks the actor for a normal lease on the test's own return channel.
func smLease(t *testing.T, actor *smLeasedActor) *async.OneshotReceiver[async.Result[*ManagedSessionLease]] {
	t.Helper()
	reply, response := async.NewOneshot[async.Result[*ManagedSessionLease]]()
	err := actor.commands.TrySend(ActorCommandLease{
		Returns:   actor.releases,
		Admission: store.RelayAdmission(core.LeasedRelaySession),
		Reply:     reply,
		Mode:      LeaseModeNormal{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// Hard-won: post-create credential sync: a cancelled retirement lost a refused credential wake.
func TestRetiringLeasedActorDefersJobAndWakesAfterRetirementIsCancelled(t *testing.T) {
	const child = "MJ_TEST_RETIRED_LEASE_CREDENTIALS"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestRetiringLeasedActorDefersJobAndWakesAfterRetirementIsCancelled")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "retiring leased actor failed to wake credentials")
	actor, leaseID, connection := smLeaseALiveActor(t)
	actor.credentialWakes.Take()
	wakes := actor.credentialWakes.Subscribe()
	wakes.BorrowAndUpdate()
	actor.retirement.SendReplace(true)
	job, result := smRelayJobPair(true)
	if err := actor.commands.Send(context.Background(), ActorCommandRelayJob{Job: job}); err != nil {
		t.Fatal(err)
	}
	err := smMustRecv(t, result, 30*time.Second, "the retiring actor answered the job")
	if err == nil || !RelayJobDeferredMarks(err) {
		t.Fatalf("job error = %v, want a deferred job", err)
	}
	if err.Error() != RelayJobTargetChanging {
		t.Fatalf("error = %q, want %q", err, RelayJobTargetChanging)
	}
	if woken := actor.credentialWakes.Take(); len(woken) != 0 {
		t.Fatalf("wakes = %v, want none", woken)
	}
	actor.retirement.SendReplace(false)
	smReturn(t, actor, leaseID, connection)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wakes.Changed(ctx); err != nil {
		t.Fatal(err)
	}
	if _, woken := actor.credentialWakes.Take()[core.LeasedRelaySession]; !woken {
		t.Fatal("the returned lease did not wake the session's credentials")
	}
	actor.retirement.SendReplace(true)
}

func TestReleasedConnectionCanBeLeasedAgainImmediately(t *testing.T) {
	const child = "MJ_TEST_DEFERRED_SUBMIT_CHILD"
	if !smIsChild(child) {
		t.Parallel()
		smRunInIsolatedChild(t, child, "TestReleasedConnectionCanBeLeasedAgainImmediately")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "actor did not process the returned connection")
	actor, leaseID, connection := smLeaseALiveActor(t)
	response := smLease(t, actor)
	if granted := smMustRecv(t, response, 30*time.Second, "the second lease was answered"); granted.Err == nil {
		t.Fatal("an active lease stays exclusive")
	}
	for iteration := range 32 {
		if iteration == 2 {
			// Exercise the real observer in the first cycles, then leave the
			// worker preparing so the remaining lease race does not repeatedly
			// spawn and join an unrelated delegation relay subprocess.
			preparation, err := json.Marshal(core.HarnessPreparationPreparing{Step: "prepare"})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(actor.relayRoot, "preparation.json"), preparation, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// Both channels are ready when the actor next looks: the return is
		// applied before the next lease is admitted.
		smReturn(t, actor, leaseID, connection)
		response := smLease(t, actor)
		granted := smMustRecv(t, response, 30*time.Second, "the lease was answered")
		if granted.Err != nil {
			t.Fatalf("a returned lease must not reject the next lifecycle operation: %v", granted.Err)
		}
		if iteration >= 2 {
			if _, ok := granted.Value.Connection.Operational.Get().HarnessPreparation.(core.HarnessPreparationPreparing); !ok {
				t.Fatal("the worker did not report its preparation state")
			}
		}
		leaseID = *granted.Value.LeaseID
		granted.Value.LeaseID = nil
		connection = granted.Value.Connection
		granted.Value.Connection = nil
	}
	actor.retirement.SendReplace(true)
	smReturn(t, actor, leaseID, connection)
}

// Hard-won: ec2-m8id16-b move stall: abandoned lease requests must not add relay syncs.
func TestCancelledLeaseRequestIsSkippedBeforeSync(t *testing.T) {
	const child = "MJ_TEST_DEFERRED_SUBMIT_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestCancelledLeaseRequestIsSkippedBeforeSync")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "cancelled lease blocked the actor")
	relayRoot := smRelayRoot(t)
	actor, _ := smActorWithoutLoop(t.Context(), t, relayRoot)
	syncs := func() int {
		text, err := os.ReadFile(filepath.Join(relayRoot, core.RelayRequestLog))
		if err != nil {
			t.Fatal(err)
		}
		attached := 0
		for _, line := range strings.Split(string(text), "\n") {
			if line == "attach" {
				attached++
			}
		}
		return attached
	}
	requestLease := func(reply *async.OneshotSender[async.Result[*ManagedSessionLease]]) {
		actor.handleCommand(ActorCommandLease{
			Returns:   actor.releases,
			Admission: store.RelayAdmission(core.LeasedRelaySession),
			Reply:     reply,
			Mode:      LeaseModeNormal{},
		})
	}
	sync := func() error {
		reply, response := async.NewOneshot[error]()
		actor.handleCommand(ActorCommandSync{Reply: reply})
		return smMustRecv(t, response, 30*time.Second, "the sync was answered")
	}
	before := syncs()
	reply, abandoned := async.NewOneshot[async.Result[*ManagedSessionLease]]()
	abandoned.Drop()
	requestLease(reply)
	if got := syncs(); got != before {
		t.Fatalf("syncs = %d, want %d: an abandoned request may not contact the worker", got, before)
	}
	if err := sync(); err != nil {
		t.Fatal(err)
	}
	// Also cancel after the actor has sent a successful grant but before the
	// receiver consumes it. A lease that nobody takes returns itself.
	reply, granted := async.NewOneshot[async.Result[*ManagedSessionLease]]()
	requestLease(reply)
	if err := sync(); err == nil {
		t.Fatal("the grant must be active before its receiver is dropped")
	}
	smMustRecv(t, granted, 30*time.Second, "the grant").Value.Close()
	returned, ok, _ := actor.releases.TryRecv()
	if !ok {
		t.Fatal("the dropped grant did not return its connection")
	}
	actor.handleReturned(returned)
	if err := sync(); err != nil {
		t.Fatal(err)
	}
}

func TestFullLeasedQueueRefusesExcessAndStillProcessesRelease(t *testing.T) {
	const child = "MJ_TEST_DEFERRED_SUBMIT_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFullLeasedQueueRefusesExcessAndStillProcessesRelease")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	actor, leaseID, connection := smLeaseALiveActor(t)
	var pending []*async.OneshotReceiver[SubmitReply]
	for range 33 {
		pending = append(pending, smSubmit(t, actor.commands, core.RelayCommandCancelTurn{}))
	}
	last := pending[len(pending)-1]
	pending = pending[:len(pending)-1]
	refused := smMustRecv(t, last, 5*time.Second, "the excess submission was answered")
	if refused.Failure == nil {
		t.Fatal("the excess submission was accepted")
	}
	if refused.Failure.Failure.Unconfirmed {
		t.Fatal("a refusal is not unconfirmed")
	}
	if !strings.Contains(refused.Failure.Failure.Message, "queue is full") {
		t.Fatalf("message = %q", refused.Failure.Failure.Message)
	}
	// Retirement and lease return still pass the saturated command queue.
	actor.retirement.SendReplace(true)
	smReturn(t, actor, leaseID, connection)
	for _, response := range pending {
		refused := smMustRecv(t, response, 5*time.Second, "a held submission was answered")
		if refused.Failure == nil {
			t.Fatal("a held submission was accepted by a retiring actor")
		}
		if refused.Failure.Failure.Unconfirmed {
			t.Fatal("a refusal is not unconfirmed")
		}
	}
}

// smSubmitADeferredPrompt submits a prompt to a leased actor, which must hold
// it rather than answer.
func smSubmitADeferredPrompt(t *testing.T, actor *smLeasedActor) *async.OneshotReceiver[SubmitReply] {
	t.Helper()
	response := smSubmit(t, actor.commands, smPrompt("hello"))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := response.Recv(ctx); err == nil {
		t.Fatal("a leased actor must hold the prompt instead of answering it")
	}
	return response
}

func TestPromptSubmittedDuringLeaseIsDeliveredAfterRelease(t *testing.T) {
	const child = "MJ_TEST_DEFERRED_SUBMIT_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestPromptSubmittedDuringLeaseIsDeliveredAfterRelease")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "prompt deferred during a lease was never delivered")

	actor, leaseID, connection := smLeaseALiveActor(t)
	response := smSubmitADeferredPrompt(t, actor)
	smReturn(t, actor, leaseID, connection)

	answer := smMustRecv(t, response, 30*time.Second, "the actor answered the deferred prompt")
	if answer.Failure != nil {
		t.Fatalf("deferred prompt reached the relay: %+v", answer.Failure)
	}
	if answer.Ordinal == 0 {
		t.Fatal("the relay accepted the prompt at ordinal 0")
	}
}

func TestReturnedLeasePublishesWhatItLearnedWhileItHeldTheConnection(t *testing.T) {
	const child = "MJ_TEST_RETURNED_LEASE_VIEW_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestReturnedLeasePublishesWhatItLearnedWhileItHeldTheConnection")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "a returned lease never republished its session")

	actor, leaseID, connection := smLeaseALiveActor(t)
	views := actor.view.Clone()
	// The lease applies these events itself, so the actor's own next sync has
	// nothing left to catch up on.
	ordinal, err := connection.Submit(context.Background(), smNewCommandID(t, "prompt"), smPrompt("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if views.BorrowAndUpdate().Snapshot != nil {
		t.Fatal("the actor published a snapshot while its connection was leased")
	}
	smReturn(t, actor, leaseID, connection)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := views.Changed(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot := views.BorrowAndUpdate().Snapshot
	if snapshot == nil {
		t.Fatal("the returned connection republished its session")
	}
	if snapshot.Materialized.AppliedEventOrdinal < ordinal {
		t.Fatalf("published frontier %d is behind the leased submission at %d", snapshot.Materialized.AppliedEventOrdinal, ordinal)
	}
}

// smActorWithoutLoop is an actor connected to a live relay in relayRoot. The
// test is the actor's loop: it calls the handlers itself, so no scheduled
// sync can come between them. ctx bounds the actor's relay requests.
func smActorWithoutLoop(ctx context.Context, t *testing.T, relayRoot string) (*sessionActor, *async.WatchCellReader[client.ManagedSessionView]) {
	t.Helper()
	RegisterLeasedRelaySession()
	target := LeasedRelayTarget(relayRoot)
	_, commands := async.NewMpsc[ActorCommand](1)
	_, retirement := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	views := viewTx.Reader()
	updates, _ := CoalescedUpdateChannel()
	_, recovery := async.NewWatch(target.WorkerRecovery)
	actor := newSessionActor(ctx, target, NewActorCommandQueue(commands, target.SessionID), async.NewUnbounded[ReturnedConnection](), retirement, viewTx, updates, recovery)
	t.Cleanup(func() {
		actor.shutdown()
		WaitForRelayProxiesForTest(t)
	})
	actor.handleTick()
	if actor.connection == nil || views.Borrow().Snapshot == nil {
		t.Fatal("the first tick did not connect and publish")
	}
	return actor, views
}

// Hard-won: 0dcc357a49: a turn that ended while a live sync caught the
// projection up stayed "in flight" for every reader, and its quota stop was
// never recovered, until some later event arrived.
func TestATickPublishesWhatALiveSyncCatchUpApplied(t *testing.T) {
	const child = "MJ_TEST_LIVE_SYNC_CATCH_UP_VIEW_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestATickPublishesWhatALiveSyncCatchUpApplied")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	actor, views := smActorWithoutLoop(ctx, t, smRelayRoot(t))

	ordinal, err := actor.connection.SubmitAccepted(ctx, smNewCommandID(t, "prompt"), smPrompt("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if err := actor.catchUpForLiveSync(ProjectionRequest{Ordinal: ordinal}); err != nil {
		t.Fatal(err)
	}
	applied := actor.connection.Materialized.AppliedEventOrdinal
	actor.handleTick()
	if published := views.Borrow().Snapshot.Materialized.AppliedEventOrdinal; published < applied {
		t.Fatalf("published frontier %d is behind the %d the live sync applied", published, applied)
	}
}

func TestFinalLiveSyncDispatchDuringProjection(t *testing.T) {
	const child = "MJ_TEST_FINAL_SYNC_PROJECTION_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestFinalLiveSyncDispatchDuringProjection")
		return
	}
	synctest.Test(t, func(t *testing.T) {
		writer := store.InstallIsolatedTestWriter()
		defer writer.Shutdown()
		proxy := targets.RegisterInProcessProxy(LeasedRelayTarget("").Spec.Program, func(lookup func(string) (string, bool), stdin io.Reader, stdout, _ io.Writer, killed <-chan struct{}) {
			worker.ServeLeasedRelayOn(lookup, stdin, stdout, killed)
		})
		t.Cleanup(proxy.Unregister)
		actor, _ := smActorWithoutLoop(t.Context(), t, smRelayRoot(t))
		ordinal, err := actor.connection.SubmitAccepted(t.Context(), smNewCommandID(t, "prompt"), smPrompt("hello"))
		if err != nil {
			t.Fatal(err)
		}
		actor.updates.controlWait = &actorControlWait{}
		// Forward the history reply, then hold back Attach while the final
		// request is dispatched to the actor busy catching up the projection.
		client := actor.connection.Client
		replies := client.output
		reader, hold := io.Pipe()
		defer reader.Close()
		client.output = bufio.NewReader(io.MultiReader(reader, replies))
		caughtUp := make(chan error, 1)
		go func() {
			caughtUp <- actor.catchUpForLiveSync(ProjectionRequest{ctx: t.Context(), Ordinal: ordinal})
		}()
		history, err := replies.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		if _, err := hold.Write(history); err != nil {
			t.Fatal(err)
		}

		lookup, manager := async.NewMpsc[ManagerCommand](1)
		control := SessionManagerControl{Commands: lookup}
		send, commands := async.NewMpsc[ActorCommand](1)
		done := make(chan error, 1)
		go func() {
			_, err := control.FinalLiveSync(t.Context(), core.LeasedRelaySession, "final", nil, false, &FinalSyncSelection{})
			done <- err
		}()
		find, _ := manager.Recv(t.Context())
		find.(ManagerCommandSession).Reply.Send(&ManagedSessionHandle{Commands: send, controlWait: actor.updates.controlWait})
		time.Sleep(relayHandshakeTimeout + time.Second)
		hold.Close()
		if err := <-caughtUp; err != nil {
			t.Fatal(err)
		}
		command, _ := commands.Recv(t.Context())
		final := command.(ActorCommandFinalLiveSync)
		final.Reply.Send(async.Result[FinalSyncReceipt]{})
		if err := <-done; err != nil {
			t.Fatalf("dispatch expired during projection catch-up: %v", err)
		}
	})
}

func smRelayRequestsLogged(relayRoot string) int {
	text, err := os.ReadFile(filepath.Join(relayRoot, core.RelayRequestLog))
	if err != nil {
		return 0
	}
	return len(strings.Split(strings.TrimSuffix(string(text), "\n"), "\n"))
}

// T-5: a quiet session must not cost its worker a sync round trip every
// 150 ms. Fifty idle sessions on remote hosts paid that over SSH all day.
// Once work is in flight, the actor follows it at the fast cadence again.
//
// Hard-won: 159fbf19: Quiet sessions must not issue four relay round trips every 150 milliseconds.
func TestAQuietSessionStopsPollingItsWorkerUntilWorkIsInFlight(t *testing.T) {
	const child = "MJ_TEST_SYNC_CADENCE_CHILD"
	if !smIsChild(child) {
		t.Parallel()
		smRunInIsolatedChild(t, child, "TestAQuietSessionStopsPollingItsWorkerUntilWorkIsInFlight")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "the sync cadence test stalled")
	RegisterLeasedRelaySession()
	relayRoot := smRelayRoot(t)
	target := LeasedRelayTarget(relayRoot)
	target.Spec.Env[core.RelaySessionConfigured] = "1"
	actor := smStartActor(t, target)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	views := actor.view
	if _, err := views.WaitFor(ctx, func(view client.ManagedSessionView) bool { return view.Connected && view.Snapshot != nil }); err != nil {
		t.Fatal(err)
	}
	quiet := views.Borrow().Snapshot.Operational.Get().Quiet()
	if quiet.WorkInFlight() {
		t.Fatalf("the fixture relay must start quiet: %s", quiet.Reason())
	}

	// Connecting costs a burst of requests, which a loaded runner is still
	// sending seconds later. It ends with both connections, the session's and
	// the delegation queue's, waiting for changes; count what the quiet session
	// costs after that.
	for {
		log, _ := os.ReadFile(filepath.Join(relayRoot, core.RelayRequestLog))
		if strings.Count(string(log), "wait_for_change") >= 2 {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("the session never settled into its change waits:\n%s", log)
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := smRelayRequestsLogged(relayRoot)
	time.Sleep(3 * time.Second)
	if idle := smRelayRequestsLogged(relayRoot) - before; idle > 6 {
		t.Fatalf("a quiet session made %d relay requests in 3 s; it should make at most one sync", idle)
	}

	response := smSubmit(t, actor.commands, smPrompt("hello"))
	if answer := smMustRecv(t, response, 30*time.Second, "the prompt was answered"); answer.Failure != nil {
		t.Fatalf("the relay accepted the prompt: %+v", answer.Failure)
	}
	// The submit answers before it catches the projection up.
	waiting, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if _, err := views.WaitFor(waiting, func(view client.ManagedSessionView) bool {
		return view.Snapshot != nil && view.Snapshot.Operational.Get().HasWorkInFlight()
	}); err != nil {
		t.Fatalf("an accepted prompt with no harness to run it is work in flight: %v", err)
	}
	before = smRelayRequestsLogged(relayRoot)
	// A loaded runner may be late with every tick, so this waits for the
	// requests. At the quiet session's rate they would take 15 s.
	busy := time.Now().Add(10 * time.Second)
	for smRelayRequestsLogged(relayRoot)-before < 30 {
		if time.Now().After(busy) {
			t.Fatalf("a session with work in flight made only %d relay requests in 10 s", smRelayRequestsLogged(relayRoot)-before)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A verdict lands a moment after its turn went quiet. Waiting for it must not
// poll the worker, and the change wait must bring it in well before the next
// sweep, which is up to changeWaitSyncInterval away.
func TestAVerdictReachesAQuietSessionWithoutPolling(t *testing.T) {
	const child = "MJ_TEST_VERDICT_LATENCY_CHILD"
	if !smIsChild(child) {
		t.Parallel()
		smRunInIsolatedChild(t, child, "TestAVerdictReachesAQuietSessionWithoutPolling")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "the verdict test stalled")
	RegisterLeasedRelaySession()
	relayRoot := smRelayRoot(t)
	assessment := core.TurnAssessmentPending("turn", 1, core.EpochMillis(), core.CompletionEvidence{})
	if err := worker.MutateRelaySnapshot(relayRoot, core.LeasedRelaySession, func(snapshot *core.RelaySnapshot) {
		pending := assessment
		snapshot.Assessment = &pending
	}); err != nil {
		t.Fatal(err)
	}
	target := LeasedRelayTarget(relayRoot)
	target.Spec.Env[core.RelaySessionConfigured] = "1"
	actor := smStartActor(t, target)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	waitForStatus := func(status core.Status) {
		t.Helper()
		if _, err := actor.view.WaitFor(ctx, func(view client.ManagedSessionView) bool {
			if view.Snapshot == nil {
				return false
			}
			held := view.Snapshot.Operational.Get().Assessment
			return held != nil && held.Status == status
		}); err != nil {
			t.Fatalf("the session never showed a %s assessment: %v", status, err)
		}
	}
	waitForStatus(core.StatusPending)
	for {
		log, _ := os.ReadFile(filepath.Join(relayRoot, core.RelayRequestLog))
		if strings.Count(string(log), "wait_for_change") >= 2 {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("the session never settled into its change waits:\n%s", log)
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := smRelayRequestsLogged(relayRoot)
	time.Sleep(3 * time.Second)
	if waiting := smRelayRequestsLogged(relayRoot) - before; waiting > 6 {
		t.Fatalf("a session waiting for a verdict made %d relay requests in 3 s; it should make at most one sync", waiting)
	}

	assessment.Status = core.StatusAssessed
	verdict, err := json.Marshal(assessment)
	if err != nil {
		t.Fatal(err)
	}
	written := time.Now()
	if err := core.AtomicWrite(filepath.Join(relayRoot, "turn-assessment.json"), verdict); err != nil {
		t.Fatal(err)
	}
	waitForStatus(core.StatusAssessed)
	if took := time.Since(written); took > changeWaitSyncInterval/2 {
		t.Fatalf("the verdict took %v to arrive; the change wait should bring it in at once", took)
	}
}

func TestRetirementRejectsPromptsDeferredDuringLease(t *testing.T) {
	const child = "MJ_TEST_RETIRED_SUBMIT_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestRetirementRejectsPromptsDeferredDuringLease")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	smFailIfTheActorStalls(t, "prompt deferred during a lease was never answered")

	actor, leaseID, connection := smLeaseALiveActor(t)
	response := smSubmitADeferredPrompt(t, actor)

	actor.retirement.SendReplace(true)
	smReturn(t, actor, leaseID, connection)

	answer := smMustRecv(t, response, 30*time.Second, "the actor answered the deferred prompt")
	if answer.Failure == nil {
		t.Fatal("a retiring actor must not deliver the prompt")
	}
	if !strings.Contains(answer.Failure.Failure.Message, "session target is changing") {
		t.Fatalf("unexpected rejection: %+v", answer.Failure)
	}
}

func TestActorPublishesWorkerCpuAndRemovesItOnRetirement(t *testing.T) {
	const child = "MJ_TEST_CPU_ACTOR_CHILD"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestActorPublishesWorkerCpuAndRemovesItOnRetirement")
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	root := t.TempDir()
	usage := core.SessionCpuUsage{Scope: core.CpuSampleScopeProcessTree, RecentPermille: 230, HourlyPermille: 100, HourlyCoveredSecs: 20, OnlineCpus: 4}
	encoded, err := core.SerdeJSON(usage)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "cpu-usage.json"), encoded, 0o644); err != nil {
		t.Fatal(err)
	}
	manager := SpawnSessionManagerForTest(t, context.Background(), nil, nil)
	// The CPU is published by the actor's first sync, which starts the
	// stand-in relay process and has it create its relay journal before it
	// answers `status`. On a loaded runner that filesystem work alone took
	// over ten seconds (the client allows it relayObservationTimeout), so
	// the waits below follow the state itself, and only this guard turns a
	// stuck actor into a failure. It is armed after the manager's cleanup,
	// which reports its own failures, so it bounds this body alone.
	smFailIfTheActorStalls(t, "the session's CPU was never published or never removed")
	if err := manager.Targets.Send([]sessiontypes.RelaySessionTarget{LeasedRelayTarget(root)}); err != nil {
		t.Fatal(err)
	}
	// Judge the table that satisfied the wait: by a later read, a failed
	// sync could already have withdrawn the entry.
	table, err := manager.SessionCPU.WaitFor(context.Background(), func(table SessionCpuTable) bool {
		return table.ContainsKey(core.LeasedRelaySession)
	})
	if err != nil {
		t.Fatalf("wait for the session's CPU: %v", err)
	}
	got, _ := table.Get(core.LeasedRelaySession)
	if want := (wiretypes.SessionCpuView{State: wiretypes.SessionCpuViewMeasured, Usage: usage}); got != want {
		t.Fatalf("cpu = %+v, want %+v", got, want)
	}
	// The sub-agent queue observer opens its own relay connection as the CPU
	// is published, so retiring now can kill its proxy while it starts. The
	// manager's cleanup then checks that the kill ended the whole proxy
	// (#2175).
	manager.Targets.SendReplace(nil)
	if _, err := manager.SessionCPU.WaitFor(context.Background(), func(table SessionCpuTable) bool {
		return table.IsEmpty()
	}); err != nil {
		t.Fatalf("wait for the session's CPU to be removed: %v", err)
	}
	if err := manager.Shutdown.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Each leaf runs a fresh projection. Keep only the history in the model
// key so the store's generation counter cannot split equivalent schedules.
type projectionTrace struct {
	steps [3]string
	err   error
}

func (s projectionTrace) Clone() projectionTrace { return s }
func (s projectionTrace) Key() string            { return strings.Join(s.steps[:], "/") }

type projectionPeer struct{ mutant string }

func (projectionPeer) Name() string { return "daemon" }

func (p projectionPeer) Moves(s projectionTrace) iter.Seq2[string, projectionTrace] {
	return func(yield func(string, projectionTrace) bool) {
		for i, choices := range [][]string{
			{"carry", "unconfirmed"},
			{"clean", "abort", "supersede", "wrong-ordinal", "wrong-digest"},
			{"reply", "lose-reply"},
		} {
			if s.steps[i] != "" {
				continue
			}
			for _, action := range choices {
				next := s.Clone()
				next.steps[i] = action
				if i == len(s.steps)-1 {
					next.err = p.replay(next.steps)
				}
				if !yield(action, next) {
					return
				}
			}
			return
		}
	}
}

// Observe the durable queue and steering row at the instant the peer
// receives a request, before releasing the next page or answering the ACK.
func (p projectionPeer) checkProjection(want core.RelayCursor, hold core.SteeringOperation) error {
	m, err := store.LoadMaterializedSession(core.LeasedRelaySession)
	if err != nil {
		return err
	}
	if m == nil || m.AppliedEventOrdinal != want.Ordinal || m.AppliedEventDigest != want.Digest {
		return fmt.Errorf("projection missing at %v", want)
	}
	if len(m.QueuedPrompts) != 1 || m.QueuedPrompts[0].CommandID != hold.QueuedPromptID {
		return fmt.Errorf("queue at %d: %+v", want.Ordinal, m.QueuedPrompts)
	}
	row, err := store.LoadSessionSteering(core.LeasedRelaySession)
	if err != nil {
		return err
	}
	if row == nil {
		return fmt.Errorf("missing steering row at %d", want.Ordinal)
	}
	switch p.mutant {
	case "stale-ordinal":
		row.ThroughOrdinal--
	case "stale-digest":
		row.ThroughDigest = core.RelayEventGenesisDigest
	case "lose-hold":
		row.Steering = nil
	}
	if row.ThroughOrdinal != want.Ordinal || row.ThroughDigest != want.Digest {
		return fmt.Errorf("steering frontier %d:%s, want %v", row.ThroughOrdinal, row.ThroughDigest, want)
	}
	if row.Steering == nil || !core.ValueEqual(*row.Steering, hold) {
		return fmt.Errorf("steering hold at %d: %+v, want %+v", want.Ordinal, row.Steering, hold)
	}
	return nil
}

func projectionHistory(unconfirmed bool) ([]core.RelayEvent, core.SteeringOperation, core.SteeringOperation, error) {
	pending := core.SteeringOperation{CommandID: "steer", ActivePromptID: "active", QueuedPromptID: "held", Status: core.SteeringStatusPending}
	final := pending
	var last core.RelayObservation = core.RelayObservationNotice{Message: "ordinary"}
	if unconfirmed {
		message := "lost delivery"
		last = core.RelayObservationSteeringUnconfirmed{CommandID: "steer", Message: message}
		final.Status, final.Message = core.SteeringStatusUnconfirmed, &message
	}
	var events []core.RelayEvent
	prev := core.RelayEventGenesisDigest
	for i, obs := range []core.RelayObservation{
		core.RelayObservationCommandQueued{CommandID: "held", Command: core.RelayCommandPrompt{Prompt: []schema.ContentBlock{}}, CreatedAtMs: 1},
		core.RelayObservationCommandQueued{CommandID: "steer", Command: core.RelayCommandSteer{ActivePromptID: "active", QueuedPromptID: "held"}, CreatedAtMs: 1},
		last,
	} {
		e := core.RelayEvent{Format: core.RelayEventFormatV1, Ordinal: uint64(i + 1), PreviousDigest: prev, RecordedAtMs: 100, Observation: obs}
		digest, err := core.RelayEventDigest(&e)
		if err != nil {
			return nil, pending, final, err
		}
		e.Digest, prev = digest, digest
		events = append(events, e)
	}
	return events, pending, final, nil
}

func (p projectionPeer) replay(steps [3]string) error {
	const id = core.LeasedRelaySession
	initial := core.MaterializedSessionEmpty(id)
	if err := store.SaveRestoredMaterializedSession(&initial, false, nil, nil); err != nil {
		return err
	}
	events, pending, final, err := projectionHistory(steps[0] == "unconfirmed")
	if err != nil {
		return err
	}
	first := core.RelayCursor{Ordinal: 2, Digest: events[1].Digest}
	end := core.RelayCursor{Ordinal: 3, Digest: events[2].Digest}
	snapshot := core.NewRelaySnapshot(id)
	state := snapshot.OperationalState()
	state.LatestOrdinal, state.LatestDigest, state.Steering = end.Ordinal, end.Digest, &final
	catch := RelayCatchUp{
		State: core.NewSharedSnapshot(state), Frontier: end,
		FirstPage: RelayEventPage{Events: events[:2], ThroughOrdinal: first.Ordinal, ThroughDigest: first.Digest},
	}
	var abortDB *sql.DB
	fault, lose := steps[1], steps[2] == "lose-reply"
	switch fault {
	case "abort":
		// Flush has written steering inside the transaction by the time
		// this frontier update runs. Abort both writes together.
		abortDB, err = openTestStoreDB("rw")
		if err != nil {
			return err
		}
		defer abortDB.Close()
		if _, err := abortDB.Exec(`CREATE TRIGGER abort_projection BEFORE UPDATE OF applied_event_ordinal ON materialized_sessions
			WHEN NEW.applied_event_ordinal = 3 BEGIN SELECT RAISE(ABORT,'injected projection abort'); END`); err != nil {
			return err
		}
		defer func() { _, _ = abortDB.Exec("DROP TRIGGER IF EXISTS abort_projection") }()
	case "wrong-ordinal":
		// Give applyCatchUp a valid page but an inconsistent capture.
		// Isolate each half of its final cursor comparison.
		catch.Frontier = core.RelayCursor{Ordinal: 1, Digest: first.Digest}
	case "wrong-digest":
		catch.Frontier = core.RelayCursor{Ordinal: first.Ordinal, Digest: end.Digest}
	}
	// A failed page restarts from the durable first page. Losing the ACK
	// reply instead restarts at the final frontier with no events to apply.
	for {
		m, generation, err := store.LoadMaterializedSessionWithGeneration(id)
		if err != nil {
			return err
		}
		s := &StandaloneSession{Materialized: *m, projectionGeneration: generation, Operational: core.NewSharedSnapshot(snapshot.OperationalState())}
		acks := 0
		projectionErr, peerErr := projectOverPipe(s, catch, func(request core.RelayRequest) (core.RelayResponsePayload, error) {
			if attach, ok := request.(core.RelayRequestAttach); ok {
				if attach.AfterOrdinal != first.Ordinal || attach.AfterDigest != first.Digest {
					return nil, fmt.Errorf("attach after %+v, want %v", attach, first)
				}
				if err := p.checkProjection(first, pending); err != nil {
					return nil, err
				}
				if fault == "supersede" && p.mutant != "unfenced" {
					advanced, err := store.AdvanceProjectionGenerationIfFrontierWithMirror(id, first.Ordinal, first.Digest, nil, nil, &pending)
					if err != nil || !advanced {
						return nil, fmt.Errorf("advance projection generation: %v, %v", advanced, err)
					}
				}
				return core.RelayResponsePayloadAttached{State: state, Events: events[2:], ThroughOrdinal: end.Ordinal, ThroughDigest: end.Digest}, nil
			}
			ack, ok := request.(core.RelayRequestAcknowledge)
			if !ok {
				return nil, fmt.Errorf("unexpected request %T", request)
			}
			acks++
			if p.mutant == "wrong-ack" {
				ack.ThroughDigest = first.Digest
			}
			if fault != "clean" || ack.ThroughOrdinal != end.Ordinal || ack.ThroughDigest != end.Digest {
				return nil, fmt.Errorf("unexpected ACK %+v during %s", ack, fault)
			}
			if err := p.checkProjection(end, final); err != nil {
				return nil, err
			}
			if lose {
				return nil, nil
			}
			return core.RelayResponsePayloadAcknowledged{ThroughOrdinal: end.Ordinal, ThroughDigest: end.Digest}, nil
		})
		if fault == "abort" {
			if p.mutant == "publish-abort" {
				s.Materialized.AppliedEventOrdinal = end.Ordinal
			}
			if _, err := abortDB.Exec("DROP TRIGGER abort_projection"); err != nil {
				return err
			}
		}
		if peerErr != nil {
			return peerErr
		}
		if lose && acks == 1 && p.mutant == "publish-lost" {
			s.lastAckSent = new(time.Time)
		}
		op := s.Operational.Get()
		if projectionErr != nil && (s.lastAckSent != nil || op.AcknowledgedThrough != 0 || op.AcknowledgedDigest != core.RelayEventGenesisDigest) {
			return fmt.Errorf("published ACK on failure: %w", projectionErr)
		}
		if fault != "clean" {
			var superseded *store.ProjectionSupersededError
			var expected bool
			switch fault {
			case "abort":
				expected = projectionErr != nil && strings.Contains(projectionErr.Error(), "injected projection abort")
			case "supersede":
				expected = errors.As(projectionErr, &superseded)
			default:
				expected = projectionErr != nil && strings.Contains(projectionErr.Error(), "did not reach the captured relay frontier")
			}
			if !expected || s.Materialized.AppliedEventOrdinal != first.Ordinal || s.Materialized.AppliedEventDigest != first.Digest {
				return fmt.Errorf("failed projection during %s: %v", fault, projectionErr)
			}
			if err := p.checkProjection(first, pending); err != nil {
				return err
			}
			fault = "clean"
			catch.Frontier = end
			catch.FirstPage = RelayEventPage{Events: events[2:], ThroughOrdinal: end.Ordinal, ThroughDigest: end.Digest}
			continue
		}
		if acks != 1 {
			return fmt.Errorf("got %d ACKs, want one: %v", acks, projectionErr)
		}
		if lose {
			if projectionErr == nil {
				return errors.New("accepted lost ACK reply")
			}
			lose = false
			state.AcknowledgedThrough, state.AcknowledgedDigest = end.Ordinal, end.Digest
			catch.State = core.NewSharedSnapshot(state)
			catch.FirstPage = RelayEventPage{ThroughOrdinal: end.Ordinal, ThroughDigest: end.Digest}
			continue
		}
		if projectionErr != nil {
			return projectionErr
		}
		if s.lastAckSent == nil || op.AcknowledgedThrough != end.Ordinal || op.AcknowledgedDigest != end.Digest {
			return fmt.Errorf("missing published ACK for %v", end)
		}
		return nil
	}
}

func TestAcknowledgementFollowsProjection(t *testing.T) {
	const child = "MJ_TEST_PROJECTION_ACK_MODEL"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, t.Name())
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	RegisterLeasedRelaySession()
	const property = "ack_follows_projection"
	system := func(start projectionTrace, mutant string) *modelcheck.System[projectionTrace] {
		return modelcheck.New(start).Actor(projectionPeer{mutant}).
			Invariant(property, func(s projectionTrace) error { return s.err })
	}
	// Replays share this child's isolated database.
	res := system(projectionTrace{}, "").Acyclic("finite").Check(t, modelcheck.Options{Workers: 1, StopOnProperty: property})
	if t.Failed() {
		return
	}
	for _, action := range []string{"reply", "lose-reply"} {
		if res.Truncated || res.Coverage["daemon/"+action] != 10 {
			t.Fatalf("incomplete projection exploration: %+v", res.Coverage)
		}
	}
	for _, tc := range []struct{ mutant, fault, want string }{
		{"stale-ordinal", "clean", "steering frontier"},
		{"stale-digest", "clean", "steering frontier"},
		{"lose-hold", "clean", "steering hold"},
		{"unfenced", "supersede", "unexpected ACK"},
		{"wrong-ack", "clean", "unexpected ACK"},
		{"publish-abort", "abort", "failed projection during abort"},
		{"publish-lost", "clean", "published ACK on failure"},
	} {
		t.Run(tc.mutant, func(t *testing.T) {
			start := projectionTrace{steps: [3]string{"unconfirmed", tc.fault}}
			res := system(start, tc.mutant).Explore(modelcheck.Options{Workers: 1, StopOnProperty: property})
			v, ok := res.Violation(property)
			if !ok || !strings.HasPrefix(v.Err.Error(), tc.want) {
				t.Fatalf("want violation of %q, got %v", tc.want, v.Err)
			}
			t.Log(modelcheck.FormatViolation(v))
		})
	}
}
