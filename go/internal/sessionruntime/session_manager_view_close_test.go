package sessionruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// awaitClosedView reads every view of handle until its actor is retired. A
// reader that wakes on the closed view must already find the handle stopped, or
// a caller that looks the session up again would get the same actor back.
func awaitClosedView(t *testing.T, handle *ManagedSessionHandle) (last client.ManagedSessionView) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		view, err := handle.Changed(ctx)
		if err == nil {
			last = view
			continue
		}
		if !errors.Is(err, async.ErrChannelClosed) {
			t.Fatalf("Changed on a retired actor = %v, want the closed view", err)
		}
		if !handle.IsStopped() {
			t.Fatal("the view closed before the handle was stopped")
		}
		return last
	}
}

// Every way an actor ends must close its view, or a wait on the view hangs until
// its own deadline (#2642).
func TestEveryWayAnActorEndsClosesItsView(t *testing.T) {
	target := reconcileTestTarget("sh")
	changed := reconcileTestTarget("true")
	ends := map[string]func(t *testing.T, targets *async.WatchSender[[]sessiontypes.RelaySessionTarget], shutdown *SessionManagerShutdown, cancel context.CancelFunc){
		"removed": func(t *testing.T, targets *async.WatchSender[[]sessiontypes.RelaySessionTarget], _ *SessionManagerShutdown, _ context.CancelFunc) {
			if err := targets.Send(nil); err != nil {
				t.Fatal(err)
			}
		},
		"shutdown": func(t *testing.T, _ *async.WatchSender[[]sessiontypes.RelaySessionTarget], shutdown *SessionManagerShutdown, _ context.CancelFunc) {
			if err := shutdown.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
		},
		"cancelled": func(_ *testing.T, _ *async.WatchSender[[]sessiontypes.RelaySessionTarget], _ *SessionManagerShutdown, cancel context.CancelFunc) {
			cancel()
		},
	}
	for name, end := range ends {
		t.Run("remote "+name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			channels, err := SpawnRemoteSessionManager(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer channels.Shutdown.Close()
			if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{target}); err != nil {
				t.Fatal(err)
			}
			if err := channels.Publisher.Publish(ctx, target.SessionID, client.ManagedSessionView{}); err != nil {
				t.Fatal(err)
			}
			handle, err := channels.Control.WaitForSession(ctx, target.SessionID, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if err := channels.Publisher.Publish(ctx, target.SessionID, client.ManagedSessionView{ConnectionGeneration: 7, Connected: true}); err != nil {
				t.Fatal(err)
			}
			reader := handle.Clone()
			if _, err := handle.Changed(ctx); err != nil {
				t.Fatal(err)
			}
			end(t, channels.Targets, channels.Shutdown, cancel)
			awaitClosedView(t, handle)
			// A reader that had not looked yet still gets the last view.
			if last := awaitClosedView(t, reader); last.ConnectionGeneration != 7 {
				t.Fatalf("the last view was lost: %+v", last)
			}
		})
	}
	ends["replaced"] = func(t *testing.T, targets *async.WatchSender[[]sessiontypes.RelaySessionTarget], _ *SessionManagerShutdown, _ context.CancelFunc) {
		if err := targets.Send([]sessiontypes.RelaySessionTarget{changed}); err != nil {
			t.Fatal(err)
		}
	}
	for name, end := range ends {
		t.Run("local "+name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			channels, err := SpawnSessionManager(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer channels.Shutdown.Close()
			if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{target}); err != nil {
				t.Fatal(err)
			}
			handle, err := channels.Control.WaitForSession(ctx, target.SessionID, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			end(t, channels.Targets, channels.Shutdown, cancel)
			awaitClosedView(t, handle)
			if name != "replaced" {
				return
			}
			replacement, err := channels.Control.WaitForSession(ctx, target.SessionID, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if replacement.IsStopped() {
				t.Fatal("the lookup returned a stopped actor")
			}
		})
	}
}
