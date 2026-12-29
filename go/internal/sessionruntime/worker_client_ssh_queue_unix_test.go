//go:build unix

package sessionruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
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

// Another opener of the actor's SSH master queues the final sync's worker wait
// instead of spending it, whether the queue starts before the actor accepts the
// final sync or partway through the wait. The remaining budget resumes at the
// release, and later actor passes do not renew it.
func TestFinalLiveSyncSSHQueueDoesNotSpendWorkerWait(t *testing.T) {
	if runSSHQueueChild(t, "MJ_TEST_FINAL_SYNC_SSH_QUEUE") {
		return
	}
	for _, mode := range []string{"before_dispatch", "before_accept", "during_wait"} {
		t.Run(mode, func(t *testing.T) {
			relay, held := queuedSSHRelay(t, "final-"+mode)
			synctest.Test(t, func(t *testing.T) {
				target := smTarget("ssh")
				target.Spec = relay
				send, commands := async.NewMpsc[ActorCommand](1)
				_, retirement := async.NewWatch(false)
				_, recovery := async.NewWatch(target.WorkerRecovery)
				updates, _ := CoalescedUpdateChannel()
				updates.controlSSH = &actorSSHQueue{}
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
				}()
				executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
				queue := func() <-chan time.Time {
					spec, leased := actor.controlTarget().Spec, make(chan time.Time, 1)
					openers.Go(func() {
						if _, err := spec.OpenSSHSession(executor, &core.SshWalk{}); err != nil && ctx.Err() == nil {
							t.Errorf("open SSH session: %v", err)
						}
						leased <- time.Now()
					})
					synctest.Wait()
					return leased
				}
				var leased <-chan time.Time
				if mode == "before_dispatch" {
					leased = queue()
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
				find.(ManagerCommandSession).Reply.Send(&ManagedSessionHandle{Commands: send, controlSSH: updates.controlSSH})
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
				if mode == "before_dispatch" {
					time.Sleep(relayHandshakeTimeout + time.Second)
					assertWaiting("before the actor accepted the command")
				} else if mode == "before_accept" {
					leased = queue()
				}
				actor.handleCommand(command)
				actor.beginPass()
				if mode == "during_wait" {
					spent = relayHandshakeTimeout / 3
					time.Sleep(spent)
					leased = queue()
				}
				for range 2 {
					time.Sleep(relayHandshakeTimeout)
					actor.beginPass()
					assertWaiting("while queued behind the SSH master lock")
				}
				if err := held.Release(); err != nil {
					t.Fatal(err)
				}
				released := <-leased
				remaining := relayHandshakeTimeout - spent
				time.Sleep(remaining / 2)
				actor.beginPass()
				assertWaiting("before the remaining worker wait ran out")
				if err := <-done; !errors.Is(err, context.DeadlineExceeded) || time.Since(released) != remaining {
					t.Fatalf("worker wait ended %s after the queue, want %s: %v", time.Since(released), remaining, err)
				}
			})
		})
	}
}
