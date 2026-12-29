//go:build unix

package sessionruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The legacy observer dials a second relay while the bulk worker is silent.
// Neither its hello nor the SSH master check can start behind the file lock.
func TestLegacyObserverSSHQueue(t *testing.T) {
	const child = "MJ_TEST_LEGACY_SSH_QUEUE"
	if os.Getenv(child) == "" {
		// Keep the control socket path short even on macOS.
		dir, err := os.MkdirTemp("/tmp", "mj-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		runIsolatedChild(t, t.Name(), map[string]string{child: "1", "XDG_RUNTIME_DIR": dir, core.ControlMasterEnv: "on"})
		return
	}
	for _, mode := range []string{"release", "cancel"} {
		t.Run(mode, func(t *testing.T) {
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
			target := core.SshTarget{Destination: "legacy-" + mode}
			socket, ok := core.SshSessionsLeaseProbe(&target, &core.SshWalk{}).ControlPath()
			if !ok {
				t.Fatal("expected shared SSH control socket")
			}
			held, err := core.AcquireFileLockBlocking(socket + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			defer held.Drop()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				queued, finished := make(chan struct{}), make(chan struct{})
				spec := core.NewCommandSpec("ssh", []string{target.Destination, "worker-proxy"}).
					WithSSHSession(&target, core.SshTrafficClassControl).
					WithPurpose("starting legacy observer relay").
					Observe(func(event core.CommandActivity) {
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
