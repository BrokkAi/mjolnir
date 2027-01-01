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
// When requested, attach the actor while the probe's Status is answered. Only the actor may sync.
func checkBootRelayOwner(t *testing.T, ctx context.Context, program string, target sessiontypes.RelaySessionTarget, attach *sessionruntime.SessionManagerChannels) {
	t.Helper()
	var dials atomic.Int32
	var requests atomic.Int32
	proxy := targets.RegisterInProcessProxy(program, func(_ func(string) (string, bool), stdin io.Reader, stdout, stderr io.Writer, killed <-chan struct{}) {
		dials.Add(1)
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
		// Each stand-in connection is its own process, and the process that
		// serves a session request first owns the journal until it exits
		// (ServeLeasedRelayOn). Status is the probe's first such request, so
		// once its response exists the probe's process owns the journal and the
		// actor's process cannot take it first. Attach the actor before the
		// probe sees that response, so the actor is there when the probe's
		// startup finishes. The real worker is one process and serves both
		// connections at once.
		go func() {
			responses := bufio.NewReader(inner.Stdout)
			for answered := 1; answered <= 2; answered++ {
				line, err := responses.ReadBytes('\n')
				if err != nil {
					done <- err
					return
				}
				if answered == 2 && attach != nil {
					attach.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
					if _, err := attach.Control.WaitForSession(ctx, target.SessionID, 5*time.Second); err != nil {
						t.Errorf("attach actor: %v", err)
						done <- err
						return
					}
				}
				if _, err := stdout.Write(line); err != nil {
					done <- err
					return
				}
			}
			_, err := io.Copy(stdout, responses)
			done <- err
		}()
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
			n := requests.Add(1)
			_, hello := frame.Request.(core.RelayRequestHello)
			_, status := frame.Request.(core.RelayRequestStatus)
			if !(n == 1 && hello || n == 2 && status) {
				t.Errorf("direct request %d was %T, want only Hello then Status", n, frame.Request)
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
		if dials.Load() != 1 || requests.Load() != 2 {
			t.Errorf("got %d direct connections and %d requests, want one Hello + Status probe", dials.Load(), requests.Load())
		}
	})
}
