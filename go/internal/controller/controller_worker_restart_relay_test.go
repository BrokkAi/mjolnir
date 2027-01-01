package controller

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Observe only the controller's direct proxy. The actor uses target unchanged.
// When requested, attach the actor during the first hello, before recovery can
// decide who owns projection sync.
func checkBootRelayOwner(t *testing.T, ctx context.Context, admission *core.SessionAdmission, program string, target sessiontypes.RelaySessionTarget, attach *sessionruntime.SessionManagerChannels) {
	t.Helper()
	var dials atomic.Int32
	var synced atomic.Bool
	proxy := targets.RegisterInProcessProxy(program, func(_ func(string) (string, bool), stdin io.Reader, stdout, stderr io.Writer, killed <-chan struct{}) {
		dial := dials.Add(1)
		inner, err := targets.SpawnProxy(&target.Spec)
		if err != nil {
			t.Errorf("start stand-in relay: %v", err)
			return
		}
		defer func() {
			if err := inner.Child.Terminate(); err != nil {
				t.Errorf("stop stand-in relay: %v", err)
			}
		}()
		done := make(chan error, 2)
		forward := func(dst io.Writer, src io.Reader) {
			_, err := io.Copy(dst, src)
			done <- err
		}
		go forward(stdout, inner.Stdout)
		go forward(stderr, inner.Stderr)
		reader := bufio.NewReader(stdin)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				break
			}
			frame, err := core.ReadRelayFrame(bufio.NewReader(bytes.NewReader(line)))
			if err != nil || frame == nil {
				t.Errorf("read boot request: %v", err)
				return
			}
			if dial == 1 {
				if _, ok := frame.Request.(core.RelayRequestHello); !ok {
					t.Errorf("startup probe sent %T before reserving the relay", frame.Request)
				} else if attach != nil {
					attach.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
					if _, err := attach.Control.WaitForSession(ctx, target.SessionID, 5*time.Second); err != nil {
						t.Errorf("attach actor: %v", err)
						return
					}
				}
			} else {
				// Lease attempts acquisition before checking cancellation.
				// A competing reservation must fail immediately.
				check, cancel := context.WithCancel(ctx)
				cancel()
				lease, err := admission.Lease(check, target.SessionID)
				lease.Release()
				if !errors.Is(err, context.Canceled) {
					t.Errorf("standalone %T without relay reservation: %v", frame.Request, err)
				}
				if _, ok := frame.Request.(core.RelayRequestAttach); ok {
					synced.Store(true)
				}
			}
			if _, err := inner.Stdin.Write(line); err != nil {
				return
			}
		}
		_ = inner.Stdin.Close()
		for range 2 {
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, io.ErrClosedPipe) {
					t.Errorf("forward stand-in relay response: %v", err)
				}
			case <-killed:
				return
			}
		}
	})
	t.Cleanup(proxy.Unregister)
	t.Cleanup(func() {
		if attach != nil {
			if got := dials.Load(); got != 1 {
				t.Errorf("with an actor, got %d direct connections, want only the startup probe", got)
			}
		} else if !synced.Load() {
			t.Error("no standalone attachment after the startup probe")
		}
	})
}
