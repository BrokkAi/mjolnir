package daemon

import (
	"context"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"testing"
	"time"
)

func parityRuntimeState(t *testing.T, loaded controller.Controller) *RuntimeState {
	t.Helper()
	remote, err := sessionruntime.SpawnRemoteSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remote.Shutdown.Close)
	recovery := remote.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(remote.Control, recovery)
	t.Cleanup(func() {
		recovery.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := upgrades.Shutdown(ctx); err != nil {
			t.Errorf("shut down worker upgrades: %v", err)
		}
	})
	return runtimeStateNewWithControllerLoader(remote.Control, loaded, recovery, upgrades.Observer(), nil, testControllerLoader)
}
