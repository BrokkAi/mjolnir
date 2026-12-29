package sessionruntime

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestRelayHandshakeBudgetIncludesLaunch(t *testing.T) {
	// The global work counter must belong to the bubble while we wait
	// for the dropped proxy's reaper.
	const child = "MJ_TEST_RELAY_HANDSHAKE_BUDGET"
	if !smIsChild(child) {
		runIsolatedChild(t, t.Name(), map[string]string{child: "1"})
		return
	}
	for _, tc := range []struct {
		name                           string
		launchDelay, cancelAfter, want time.Duration
	}{
		{"late launch", 2 * time.Second, 0, time.Second},
		{"caller cancels during launch", 2 * time.Second, time.Second / 4, time.Second / 4},
		{"slow launch and silent hello", time.Second / 2, 0, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				spec := core.NewCommandSpec("test-handshake-budget", nil)
				stopped := make(chan struct{})
				proxies := targets.RegisterInProcessProxy(spec.Program, func(_ func(string) (string, bool), _ io.Reader, _, _ io.Writer, killed <-chan struct{}) {
					<-killed
					close(stopped)
				})
				defer proxies.Unregister()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancelAfter != 0 {
					time.AfterFunc(tc.cancelAfter, cancel)
				}
				launch := func(ctx context.Context, command *core.CommandSpec, lease *core.SshSessionLease) (*targets.ProxyStdio, error) {
					// Simulate a blocking Start that succeeds even after cancellation.
					time.Sleep(tc.launchDelay)
					return targets.SpawnSessionProxy(ctx, command, lease)
				}
				start := time.Now()
				client, failure := handshakeWithLaunch(ctx, &spec, SessionID, relayRPCTimeout, time.Second, nil, launch)
				if client != nil {
					client.Close()
					t.Fatal("silent proxy answered hello")
				}
				if got := time.Since(start); got != tc.want {
					t.Errorf("connect took %s, want %s", got, tc.want)
				}
				if tc.cancelAfter != 0 {
					if !errors.Is(failure.Err, context.Canceled) {
						t.Errorf("lost cancellation: %v", failure.Err)
					}
				} else if !strings.Contains(failure.Err.Error(), "relay hello timed out") || RelayTransportDeadMarks(failure.Err) {
					t.Errorf("unexpected timeout classification: %v", failure.Err)
				}
				spec.Program = "caller-reused-command"
				select {
				case <-stopped:
				case <-time.After(3 * time.Second):
					t.Fatal("abandoned proxy was not stopped")
				}
				if err := RelayProxiesEndedForTest(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestRelayHandshakeBudgetEndsAtSuccessfulHello(t *testing.T) {
	target := LeasedRelayTarget(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	client, err := ConnectRelayClient(ctx, &target.Spec, target.SessionID)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := client.Detach(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	if _, err := client.Status(t.Context()); err != nil {
		t.Fatalf("connected proxy lost when handshake context ended: %v", err)
	}
}
