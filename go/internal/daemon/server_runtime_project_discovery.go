// Port of mj-daemon/src/server_runtime/project_discovery.rs.

package daemon

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
)

// discoveryFailure is one of the fixed sentences Rust returns as a
// `&'static str`; the caller shows `Error()` to the person who asked.
type discoveryFailure string

func (d discoveryFailure) Error() string { return string(d) }

// Rust's `discover` is an `async fn`, so a call whose future is dropped before
// it is first polled does nothing and releases `slot`. ctx stands for that
// future: a call under a context that has already ended does the same here.
func discover(ctx context.Context, slot *controller.SemaphorePermit, request core.ProjectDiscoveryRequest) (core.ProjectDiscovery, error) {
	return discoverWith(ctx, slot, request, core.UpgradeGate(), func(request core.ProjectDiscoveryRequest, cancelled *atomic.Bool) (core.ProjectDiscovery, error) {
		executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(15 * time.Second)
		discovery, err := mjimport.Discover(request, executor)
		if err != nil {
			return core.ProjectDiscovery{}, discoveryFailure(mjimport.ErrorMessage(err))
		}
		return discovery, nil
	})
}

func discoverWith(ctx context.Context, slot *controller.SemaphorePermit, request core.ProjectDiscoveryRequest, gate *core.Gate, discover func(core.ProjectDiscoveryRequest, *atomic.Bool) (core.ProjectDiscovery, error)) (core.ProjectDiscovery, error) {
	if ctx.Err() != nil {
		slot.Release()
		return core.ProjectDiscovery{}, ctx.Err()
	}
	admission, err := gate.Enter("project discovery")
	if err != nil {
		slot.Release()
		return core.ProjectDiscovery{}, discoveryFailure("Mjolnir is completing an upgrade. Retry shortly.")
	}
	result, err := cancellableBlocking(ctx, slot, func(cancelled *atomic.Bool) discoveryOutcome {
		defer admission.Release()
		discovery, err := discover(request, cancelled)
		return discoveryOutcome{discovery: discovery, err: err}
	})
	if err != nil {
		if ctx.Err() != nil {
			return core.ProjectDiscovery{}, err
		}
		slog.Warn("project discovery task failed", "error", err)
		return core.ProjectDiscovery{}, discoveryFailure("Project discovery failed. Retry the request.")
	}
	return result.discovery, result.err
}

// discoveryOutcome is what the blocking discovery work hands back.
type discoveryOutcome struct {
	discovery core.ProjectDiscovery
	err       error
}
