// Port of slow_quota_scheduling_finishes_and_yields_to_a_persons_move in
// mj-daemon/src/daemon/continuation/tests.rs.

package daemon

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

const continuationTestsModule = "mj_daemon::daemon::continuation::tests"

// inProcessLeasedRelay is the program name under which the leased relay is
// served inside this process.
const inProcessLeasedRelay = "in-process-leased-relay"

// serveInProcessLeasedRelay serves one leased-relay connection inside this
// process.
func serveInProcessLeasedRelay(lookup func(string) (string, bool), stdin io.Reader, stdout, _ io.Writer, killed <-chan struct{}) {
	worker.ServeLeasedRelayOn(lookup, stdin, stdout, killed)
}

// Rust drives a real leased relay subprocess and advances a paused tokio
// clock 16 s while the relay holds the quota submit. A synctest clock cannot
// move while a goroutine waits on a child's pipe, so here the same stand-in
// relay serves each connection inside the process
// (targets.RegisterInProcessProxy), and the session manager, its relay
// client and quota scheduling run in one bubble. As in Rust, the relay
// client's own 15 s exchange timeout fires during the hold, the session
// actor reconnects and resubmits the same command id, and a person's Move
// leases the connection.
// Hard-won: #1562: the outer quota deadline expired while the worker was still accepting a command.
func TestSlowQuotaSchedulingFinishesAndYieldsToAPersonsMove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Rust test is unix only")
	}
	const child = "MJ_TEST_SLOW_QUOTA_ADMISSION"
	mode, isChild := os.LookupEnv(child)
	if !isChild {
		for _, mode := range []string{"complete", "move"} {
			runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(continuationTestsModule, t.Name())).
				Env(child, mode).
				IsolatedStore(t.TempDir()))
		}
		return
	}
	relays := targets.RegisterInProcessProxy(inProcessLeasedRelay, serveInProcessLeasedRelay)
	defer relays.Unregister()
	synctest.Test(t, func(t *testing.T) {
		const id = core.LeasedRelaySession
		ctx := t.Context()
		writer := store.InstallIsolatedTestWriter()
		defer func() {
			if err := writer.Shutdown(); err != nil {
				t.Errorf("shut the isolated writer down: %v", err)
			}
		}()
		sessionruntime.RegisterLeasedRelaySession()
		root := t.TempDir()
		relay, err := worker.DurableRelayOpen(root, id, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := relay.RecordObservation(core.RelayObservationSessionOpened{NativeSessionID: "quota-fixture"}); err != nil {
			t.Fatal(err)
		}
		if _, err := relay.RecordObservation(core.RelayObservationSessionConfigured{ConfigOptions: []acpschema.SessionConfigOption{}}); err != nil {
			t.Fatal(err)
		}
		moveSessionSeedQuotaAssessment(t, relay, "quota-request")
		relay.Shutdown()

		manager, err := sessionruntime.SpawnSessionManager(ctx)
		if err != nil {
			t.Fatal(err)
		}
		target := sessionruntime.LeasedRelayTarget(root)
		target.Spec.Program = inProcessLeasedRelay
		target.Spec.Args = nil
		manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
		handle, err := manager.Control.WaitForSession(ctx, id, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if err := handle.SyncNow(ctx); err != nil {
			t.Fatal(err)
		}
		blocked := handle.CurrentView()
		sessionGate := core.NewRecoveryGate()
		environment := environment{
			log:         nil,
			control:     manager.Control,
			sessionGate: sessionGate,
			schedules:   async.NewMutex(map[string]schedule{}),
			claim:       func(string) claim { return claimAllowed },
			live:        func() liveSessions { return continuationLiveSessions(id) },
			review:      func(string, *client.ManagedSessionView) {},
			profile:     func(string) (string, bool) { return "test", true },
			quota: func(context.Context, string, client.ManagedSessionView) (plan, error) {
				return nil, errors.New("unused resolver")
			},
			startQuotaMove: func(context.Context, core.MoveSessionRequest, string, core.QuotaMoveContinuation, *core.UpgradeWork) (core.MoveOutcome, error) {
				return core.MoveOutcome{}, errors.New("unexpected automatic Move")
			},
		}
		hold := filepath.Join(root, "block-quota-submit")
		if err := os.WriteFile(hold, []byte("hold"), 0o666); err != nil {
			t.Fatal(err)
		}
		recovery := continuationRecoveryFor(&blocked, nil)
		type outcome struct {
			view *client.ManagedSessionView
			err  error
		}
		scheduling := make(chan outcome, 1)
		go func() {
			view, err := wait(ctx, &environment, id, &blocked, &recovery)
			scheduling <- outcome{view: view, err: err}
		}()
		reached := time.Now().Add(5 * time.Second)
		for _, err := os.Stat(filepath.Join(root, "quota-submit-waiting")); err != nil; _, err = os.Stat(filepath.Join(root, "quota-submit-waiting")) {
			if time.Now().After(reached) {
				t.Fatal("the relay never reached the held quota exchange")
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(16 * time.Second)
		synctest.Wait()
		select {
		case finished := <-scheduling:
			t.Fatalf("transport queue time must not expire the whole schedule: view %v, error %v", finished.view, finished.err)
		default:
		}
		var moving chan error
		if mode == "move" {
			moving = make(chan error, 1)
			go func() {
				admission, err := sessionGate.EnterForeground(ctx, id, "Move", core.LifecycleOriginPerson, new(atomic.Bool), core.ProcessExecutor{})
				if err != nil {
					moving <- err
					return
				}
				defer admission.Release()
				lease, err := handle.LeaseConnection(ctx, admission)
				if err != nil {
					moving <- err
					return
				}
				lease.Release()
				moving <- nil
			}()
			synctest.Wait()
		}
		if err := os.Remove(hold); err != nil {
			t.Fatal(err)
		}
		var result outcome
		select {
		case result = <-scheduling:
		case <-time.After(5 * time.Second):
			t.Fatal("quota scheduling did not finish once the relay answered")
		}
		if mode == "move" {
			if result.err == nil {
				t.Fatal("a person's foreground Move preempts scheduling")
			}
			select {
			case err := <-moving:
				if err != nil {
					t.Fatalf("the Move could not lease the connection: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the Move never leased the connection")
			}
		} else {
			if result.err != nil {
				t.Fatalf("quota scheduling failed: %v", result.err)
			}
			if result.view == nil || result.view.Snapshot == nil || result.view.Snapshot.Operational.Get().Continuation.QuotaRecovery == nil {
				t.Fatalf("the schedule finished without the recorded recovery: %+v", result.view)
			}
		}
		if err := manager.Shutdown.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		// The connections the client dropped end as their processes would:
		// on their own, or killed by the reaper once its grace for a dropped
		// proxy has passed. A bubble may not end before they and their
		// reapers do. A reaper polls its proxy, so it can still be between
		// two polls when the last connection has ended; the session runtime
		// owns the record of both.
		if err := sessionruntime.RelayProxiesEndedForTest(ctx); err != nil {
			t.Fatalf("relay proxies outlived the session manager: %v", err)
		}
		if running := relays.Running(); running > 0 {
			t.Fatalf("%d relay connections outlived the session manager", running)
		}
		synctest.Wait()
	})
}
