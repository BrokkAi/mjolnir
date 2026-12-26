// Port of mj-daemon/src/server_runtime/project_discovery.rs.

package daemon

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
)

// Rust's `discover` is an `async fn`, so a call whose future is dropped before
// it is first polled does nothing and releases `slot`. ctx stands for that
// future: a call under a context that has already ended does the same here.
// A failure is mjimport's refusal, the gate's handoff refusal, or an error
// controllerAnswer keeps out of the browser.
func discover(ctx context.Context, slot *async.SemaphorePermit, request core.ProjectDiscoveryRequest) (core.ProjectDiscovery, error) {
	return discoverWith(ctx, slot, request, core.UpgradeGate(), func(request core.ProjectDiscoveryRequest, cancelled *atomic.Bool) (core.ProjectDiscovery, error) {
		executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(15 * time.Second)
		return mjimport.Discover(request, executor)
	})
}

func discoverWith(ctx context.Context, slot *async.SemaphorePermit, request core.ProjectDiscoveryRequest, gate *core.Gate, discover func(core.ProjectDiscoveryRequest, *atomic.Bool) (core.ProjectDiscovery, error)) (core.ProjectDiscovery, error) {
	if ctx.Err() != nil {
		slot.Release()
		return core.ProjectDiscovery{}, ctx.Err()
	}
	admission, err := gate.Enter("project discovery")
	if err != nil {
		slot.Release()
		return core.ProjectDiscovery{}, err
	}
	result, err := cancellableBlocking(ctx, slot, func(cancelled *atomic.Bool) discoveryOutcome {
		defer admission.Release()
		discovery, err := discover(request, cancelled)
		return discoveryOutcome{discovery: discovery, err: err}
	})
	if err != nil {
		return core.ProjectDiscovery{}, err
	}
	return result.discovery, result.err
}

// discoveryOutcome is what the blocking discovery work hands back.
type discoveryOutcome struct {
	discovery core.ProjectDiscovery
	err       error
}
