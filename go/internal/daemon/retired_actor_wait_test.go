package daemon

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// notCancelled is an executor nobody cancels.
type notCancelled struct{ core.CommandExecutor }

func (notCancelled) CancellationRequested() bool { return false }

// A wait for a started worker holds the handle of one actor. When that actor is
// retired the wait goes on with its replacement. It must neither keep watching
// the old view until the deadline nor spin on the closed one; in the synctest
// bubble a spin never lets the clock move.
func TestAWaitForAStartedWorkerFollowsTheReplacementActor(t *testing.T) {
	waits := map[string]func(t *testing.T, control sessionruntime.SessionManagerControl) error{
		"woken session": func(t *testing.T, control sessionruntime.SessionManagerControl) error {
			return waitForStartedWorker(t.Context(), control.Client(), "session-1")
		},
		"restarted container": func(t *testing.T, control sessionruntime.SessionManagerControl) error {
			// The empty controller answers the first ready view with "unknown
			// session", which shows that the wait saw the replacement's.
			err := (&RuntimeState{sessionManager: control}).reconnectRestartReplacement(t.Context(), "session-1", &controller.Controller{State: core.NewStateState()}, notCancelled{})
			if err != nil && strings.Contains(err.Error(), "unknown session") {
				return nil
			}
			return err
		},
	}
	for name, wait := range waits {
		for _, replaced := range []bool{true, false} {
			t.Run(name+map[bool]string{true: " replaced", false: " not replaced"}[replaced], func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					channels, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					defer channels.Shutdown.Close()
					publish := func(view client.ManagedSessionView) {
						t.Helper()
						if err := channels.Targets.Send([]sessiontypes.RelaySessionTarget{{SessionID: "session-1"}}); err != nil {
							t.Fatal(err)
						}
						if err := channels.Publisher.Publish(t.Context(), "session-1", view); err != nil {
							t.Fatal(err)
						}
						synctest.Wait()
					}
					publish(client.ManagedSessionView{})
					started := time.Now()
					ended := make(chan error, 1)
					go func() { ended <- wait(t, channels.Control) }()
					synctest.Wait()
					if err := channels.Targets.Send(nil); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if replaced {
						publish(readyStartupView())
					}
					err = <-ended
					if replaced && (err != nil || time.Since(started) > time.Second) {
						t.Fatalf("the wait ended after %v: %v", time.Since(started), err)
					}
					if !replaced && (err == nil || time.Since(started) > unparkAttachTimeout) {
						t.Fatalf("a wait without a replacement ended after %v: %v", time.Since(started), err)
					}
				})
			})
		}
	}
}
