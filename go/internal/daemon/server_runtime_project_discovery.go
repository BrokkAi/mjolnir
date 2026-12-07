// Port of mj-daemon/src/server_runtime/project_discovery.rs.

package daemon

import (
	"context"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func discover(ctx context.Context, slot *controller.SemaphorePermit, request core.ProjectDiscoveryRequest) (core.ProjectDiscovery, error) {
	panic("unported: mj-daemon/src/server_runtime/project_discovery.rs discover")
}

func discoverWith(ctx context.Context, slot *controller.SemaphorePermit, request core.ProjectDiscoveryRequest, gate *core.Gate, discover func(core.ProjectDiscoveryRequest, *atomic.Bool) (core.ProjectDiscovery, error)) (core.ProjectDiscovery, error) {
	panic("unported: mj-daemon/src/server_runtime/project_discovery.rs discover_with")
}
