package cli

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
)

type DaemonHooks struct {
	RunDaemonProcess                 func(context.Context, *string, *string) error
	SpawnRemoteDashboardWorkerPoller func(string, client.RuntimeReplica) (daemonfeed.RemoteDashboardWorkerPoller, error)
}
