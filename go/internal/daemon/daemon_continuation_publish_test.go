package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// Await the actor's view, not just publication to the manager's queue.
func publishAndAwaitView(t *testing.T, remote *sessionruntime.RemoteSessionManagerChannels, id string, view client.ManagedSessionView, matches func(client.ManagedSessionView) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := remote.Publisher.Publish(ctx, id, view); err != nil {
		t.Fatal(err)
	}
	handle, err := remote.Control.Client().WaitForSession(ctx, id, 5*time.Second)
	if err != nil {
		t.Fatalf("wait for %s actor: %v", id, err)
	}
	for {
		current := handle.View()
		if matches(current) {
			return
		}
		if _, err := handle.Changed(ctx); err != nil {
			t.Fatalf("wait for %s published view: %v; last view: %#v", id, err, current)
		}
	}
}
