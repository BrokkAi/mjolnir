package cli

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type DaemonHooks struct {
	RunDaemonProcess                 func(context.Context, *string, *string) error
	SpawnRemoteDashboardWorkerPoller func(string, wiretypes.RuntimeReplica) (daemonfeed.RemoteDashboardWorkerPoller, error)
}
