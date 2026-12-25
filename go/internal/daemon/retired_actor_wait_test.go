package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// observedLookups reports every handle a lookup finds before the caller gets it.
type observedLookups struct {
	client.SessionControl
	found func()
}

func (o observedLookups) Session(ctx context.Context, sessionID string) (client.SessionHandle, error) {
	handle, err := o.SessionControl.Session(ctx, sessionID)
	if err == nil {
		o.found()
	}
	return handle, err
}

// A wait for a started worker holds the handle of one actor. When that actor is
// retired the wait goes on with its replacement. It must neither keep watching
// the old view until the deadline nor spin on the closed one; in the synctest
// bubble a spin never lets the clock move. An actor that was ready but is
// retired before the wait reads its view does not count.
func TestAWaitForAStartedWorkerFollowsTheReplacementActor(t *testing.T) {
	for name, test := range map[string]struct {
		// replacements is how many ready actors follow the first one, a second
		// apart. All but the last are retired as soon as the wait finds them.
		replacements int
		retireLast   bool
		wantReady    bool
	}{
		"replaced":                           {replacements: 1, wantReady: true},
		"not replaced":                       {},
		"replaced by a retired actor":        {replacements: 1, retireLast: true},
		"replaced by a retired actor, again": {replacements: 2, wantReady: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				channels, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer channels.Shutdown.Close()
				retarget := func(targets ...sessiontypes.RelaySessionTarget) {
					if err := channels.Targets.Send(targets); err != nil {
						t.Error(err)
					}
					synctest.Wait()
				}
				publish := func(view client.ManagedSessionView) {
					retarget(sessiontypes.RelaySessionTarget{SessionID: "session-1"})
					if err := channels.Publisher.Publish(t.Context(), "session-1", view); err != nil {
						t.Error(err)
					}
					synctest.Wait()
				}
				var retireOnLookup atomic.Bool
				sessions := client.NewSessionControl(observedLookups{SessionControl: channels.Control.Client(), found: func() {
					if retireOnLookup.Load() {
						retarget()
					}
				}})
				publish(client.ManagedSessionView{})
				started := time.Now()
				ended := make(chan error, 1)
				go func() { ended <- waitForStartedWorker(t.Context(), sessions, "session-1") }()
				synctest.Wait()
				retarget()
				for i := range test.replacements {
					// Between two of the wait's lookups, which come every 25 ms.
					time.Sleep(1010 * time.Millisecond)
					select {
					case err := <-ended:
						t.Fatalf("the wait ended before replacement %d: %v", i+1, err)
					default:
					}
					retireOnLookup.Store(test.retireLast || i+1 < test.replacements)
					publish(readyStartupView())
				}
				err = <-ended
				elapsed := time.Since(started)
				if test.wantReady && (err != nil || elapsed > time.Duration(test.replacements+1)*time.Second) {
					t.Fatalf("the wait ended after %v: %v", elapsed, err)
				}
				if !test.wantReady && (err == nil || elapsed > unparkAttachTimeout) {
					t.Fatalf("a wait without a running replacement ended after %v: %v", elapsed, err)
				}
			})
		})
	}
}
