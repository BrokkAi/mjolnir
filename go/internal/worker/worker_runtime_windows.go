// Port of the `cfg(windows)` stubs of mj-worker/src/worker_runtime.rs and
// mj-worker/src/worker_runtime/unix.rs: profile discovery and managed harness
// installation need a Unix worker host.

//go:build windows

package worker

import (
	"context"
	"errors"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// DiscoverProfileConfig needs a Unix worker host.
func DiscoverProfileConfig(ctx context.Context, spec core.ProfileProbeSpec) (core.ProfileConfig, error) {
	return core.ProfileConfig{}, errors.New("profile discovery requires a Unix worker host")
}
