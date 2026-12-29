//go:build unix

package sessionruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runSSHQueueChild reruns the calling test in an isolated child that shares
// SSH connections, and reports whether this process is the parent.
func runSSHQueueChild(t *testing.T, child string) bool {
	t.Helper()
	if os.Getenv(child) != "" {
		return false
	}
	// Keep the control socket path short even on macOS.
	dir, err := os.MkdirTemp("/tmp", "mj-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	runIsolatedChild(t, t.Name(), map[string]string{child: "1", "XDG_RUNTIME_DIR": dir, core.ControlMasterEnv: "on"})
	return true
}

func queuedSSHRelay(t *testing.T, destination string) (core.CommandSpec, *core.FileLock) {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "-O" ]; then exit 0; fi
done
` + workerBindsAfterScript(dir, misses(0))
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	target := core.SshTarget{Destination: destination}
	socket, ok := core.SshSessionsLeaseProbe(&target, &core.SshWalk{}).ControlPath()
	if !ok {
		t.Fatal("expected shared SSH control socket")
	}
	held, err := core.AcquireFileLockBlocking(socket + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(held.Drop)
	return core.NewCommandSpec("ssh", []string{destination, "worker-proxy"}).
		WithSSHSession(&target, core.SshTrafficClassControl).
		WithPurpose("opening the worker relay"), held
}

func observeMasterWait(relay core.CommandSpec) (core.CommandSpec, <-chan struct{}, <-chan struct{}) {
	queued, finished := make(chan struct{}), make(chan struct{})
	spec := relay.Observe(func(event core.CommandActivity) {
		if event.Stage.Kind != core.ProvisionStageWaitingForSshConnection {
			return
		}
		if event.Kind == core.CommandActivityStageStarted {
			close(queued)
		} else if event.Kind == core.CommandActivityStageFinished {
			close(finished)
		}
	})
	return spec, queued, finished
}

// The legacy observer dials a second relay while the bulk worker is silent.
// Neither its hello nor the SSH master check can start behind the file lock.
func TestLegacyObserverSSHQueue(t *testing.T) {
	if runSSHQueueChild(t, "MJ_TEST_LEGACY_SSH_QUEUE") {
		return
	}
	for _, mode := range []string{"release", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			relay, held := queuedSSHRelay(t, "legacy-"+mode)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				spec, queued, finished := observeMasterWait(relay)
				var observer legacySyncObserver
				observer.start(ctx, func(probe context.Context) (*RelayClient, error) {
					return ConnectRelayClient(probe, &spec, SessionID)
				})
				defer func() {
					observer.close()
					if err := RelayProxiesEndedForTest(t.Context()); err != nil {
						t.Error(err)
					}
				}()
				select {
				case <-queued:
				case err := <-observer.result:
					observer.result = nil
					t.Fatalf("dial finished before queuing: %v", err)
				}
				if mode == "cancel" {
					cancel()
				} else {
					time.Sleep(relayHandshakeTimeout + time.Second)
					if err := held.Release(); err != nil {
						t.Fatal(err)
					}
				}
				err := <-observer.result
				observer.result = nil
				if mode == "cancel" {
					// The dial can return before its SSH preparation goroutine leaves the queue.
					<-finished
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("cancel queued dial: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("dial after SSH queue: %v", err)
				}
				if got := observer.control.RelayVersion(); got != "retry-fixture" {
					t.Fatalf("relay version %q", got)
				}
			})
		})
	}
}

// Only the actor's control dial pauses the worker wait. Once it returns,
// later actor passes must not renew the remaining budget.
func TestFinalLiveSyncSSHQueueDoesNotSpendWorkerWait(t *testing.T) {
	if runSSHQueueChild(t, "MJ_TEST_FINAL_SYNC_SSH_QUEUE") {
		return
	}
	for _, mode := range []string{"before_dispatch", "before_accept", "during_wait", "open_before_accept", "open_during_wait", "observer"} {
		t.Run(mode, func(t *testing.T) {
			relay, held := queuedSSHRelay(t, "final-"+mode)
			synctest.Test(t, func(t *testing.T) {
				target := smTarget("ssh")
				target.Spec = relay
				send, commands := async.NewMpsc[ActorCommand](1)
				_, retirement := async.NewWatch(false)
				_, recovery := async.NewWatch(target.WorkerRecovery)
				updates, _ := CoalescedUpdateChannel()
				updates.controlWait = &actorControlWait{}
				actor := newSessionActor(t.Context(), target, NewActorCommandQueue(commands, target.SessionID),
					async.NewUnbounded[ReturnedConnection](), retirement, async.NewWatchCell(client.ManagedSessionView{}), updates, recovery)
				defer actor.stopStorage()
				lookup, manager := async.NewMpsc[ManagerCommand](1)
				control := SessionManagerControl{Commands: lookup}
				ctx, cancel := context.WithCancel(t.Context())
				var openers sync.WaitGroup
				defer func() {
					// A failed run must still end the queued opener inside the bubble.
					cancel()
					openers.Wait()
					if err := RelayProxiesEndedForTest(t.Context()); err != nil {
						t.Error(err)
					}
				}()
				dialed := make(chan struct{})
				queue := func() {
					openers.Go(func() {
						relay, err := ConnectRelayClient(actor.controlContext(ctx), &actor.target.Spec, SessionID)
						close(dialed)
						if err == nil {
							relay.Close()
						} else if ctx.Err() == nil {
							t.Errorf("control dial: %v", err)
						}
					})
					synctest.Wait()
				}
				slowDial := func() {
					defer enterActorControlWait(actor.controlContext(ctx))()
					time.Sleep(45 * time.Second) // SSH master open
					time.Sleep(20 * time.Second) // relay hello
				}
				if mode == "before_dispatch" {
					queue()
				}
				guard, err := actor.memorySlot.Checkpoint(ctx)
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					_, err := control.FinalLiveSync(ctx, target.SessionID, "final", nil, false, &FinalSyncSelection{Exclusion: guard})
					done <- err
				}()
				find, _ := manager.Recv(ctx)
				find.(ManagerCommandSession).Reply.Send(&ManagedSessionHandle{Commands: send, controlWait: updates.controlWait})
				command, _ := commands.Recv(ctx)

				assertWaiting := func(when string) {
					t.Helper()
					synctest.Wait()
					select {
					case err := <-done:
						t.Fatalf("final sync ended %s: %v", when, err)
					default:
					}
				}
				var spent time.Duration
				switch mode {
				case "before_dispatch":
					time.Sleep(relayHandshakeTimeout + time.Second)
					assertWaiting("before the actor accepted the command")
				case "before_accept":
					queue()
				case "open_before_accept":
					slowDial()
					assertWaiting("during the control dial before acceptance")
				}
				actor.handleCommand(command)
				actor.beginPass()
				if mode == "during_wait" || mode == "open_during_wait" || mode == "observer" {
					spent = relayHandshakeTimeout / 3
					time.Sleep(spent)
				}
				remaining := relayHandshakeTimeout - spent
				switch mode {
				case "observer":
					fresh := StandaloneSession{
						lifetime:     ctx,
						Operational:  core.NewSharedSnapshot(core.RelayOperationalState{Execution: core.RelayExecutionStateIdle}),
						guardianJobs: async.NewJoinSet[core.GuardianReviewResult](),
					}
					observed := actor.target
					spec, queued, finished := observeMasterWait(observed.Spec)
					observed.Spec = spec
					fresh.StartObserving(actor.controlContext(ctx), &observed)
					defer func() {
						fresh.StopObserving(ctx)
						// The cancelled dial can leave its master lock wait unwinding.
						<-finished
					}()
					<-queued
				case "open_before_accept":
					// The dial already returned before acceptance.
				case "open_during_wait":
					slowDial()
				default:
					if mode == "during_wait" {
						queue()
					}
					for range 2 {
						time.Sleep(relayHandshakeTimeout)
						actor.beginPass()
						assertWaiting("while queued behind the SSH master lock")
					}
					if err := held.Release(); err != nil {
						t.Fatal(err)
					}
					<-dialed
				}

				time.Sleep(remaining - time.Nanosecond)
				actor.beginPass()
				assertWaiting("before the remaining worker wait ran out")
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				select {
				case err := <-done:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("worker wait: %v", err)
					}
				default:
					t.Fatalf("worker wait still running after %s", remaining)
				}
			})
		})
	}
}
