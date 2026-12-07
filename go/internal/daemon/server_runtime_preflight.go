// Port of mj-daemon/src/server_runtime/preflight.rs.

package daemon

import (
	"context"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

// Cancel the shared subprocess executor when its request owner goes away.
type processCancellationGuard struct {
	value *atomic.Bool
}

// Rust: `Drop::drop`.
func (p *processCancellationGuard) Drop() {
	panic("unported: mj-daemon/src/server_runtime/preflight.rs ProcessCancellationGuard::drop")
}

// The blocking work keeps its slot until a cancelled subprocess exits.
func cancellableBlocking[T any](ctx context.Context, slot *controller.SemaphorePermit, work func(*atomic.Bool) T) (T, error) {
	panic("unported: mj-daemon/src/server_runtime/preflight.rs cancellable_blocking")
}

// What resuming this session on this target does to its repository content.
//
// Anything but a local-checkout conversion is `Ready` and reads nothing:
// the compatibility gate is a pure function, so a browser may ask about
// every destination it offers. A conversion that cannot be planned reports
// the plan's own message, which is what tells a person to add a remote or
// commit a submodule.
func runResumePreflight(config core.Config, state core.StateState, sessionID string, targetID string, cancelled *atomic.Bool) server.PreflightResume {
	panic("unported: mj-daemon/src/server_runtime/preflight.rs run_resume_preflight")
}

func runNewPreflightWithExecutor(config core.Config, bundleID string, targetID string, projectDirectory *string, executor core.CommandExecutor) (client.PreflightNew, error) {
	panic("unported: mj-daemon/src/server_runtime/preflight.rs run_new_preflight_with_executor")
}

// Full launch interpretation for HTTP and authenticated control requests.
func preflightNewRequest(config core.Config, request client.NewSessionPreflightRequest, executor core.CancellableProcessExecutor) (client.PreflightNew, error) {
	panic("unported: mj-daemon/src/server_runtime/preflight.rs preflight_new_request")
}

func validateNewMounts(config *core.Config, targetID string, mounts []core.AdditionalMount, executor core.CommandExecutor) error {
	panic("unported: mj-daemon/src/server_runtime/preflight.rs validate_new_mounts")
}

type invalidNewMount struct{}

// Rust: `Display::fmt`.
func (i *invalidNewMount) Error() string {
	panic("unported: mj-daemon/src/server_runtime/preflight.rs InvalidNewMount::fmt")
}
