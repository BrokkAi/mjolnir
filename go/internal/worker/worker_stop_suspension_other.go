// Port of mj-worker/src/worker_runtime/unix.rs: a Unix worker other than
// Linux or macOS has no suspend signal, so its wait never ends (Rust's
// pending future) and the finish is unreachable; it refuses a checkpoint
// capture's checkout quiescence.

//go:build unix && !linux && !darwin

package worker

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type SuspendSignal struct{}

func InstallSuspendSignal(string) (*SuspendSignal, error) { return nil, nil }

func waitForSuspend(ctx context.Context, _ *SuspendSignal) (core.SuspendRequest, error) {
	<-ctx.Done()
	return core.SuspendRequest{}, ctx.Err()
}

func finishSuspend(context.Context, string, string, core.SuspendRequest, *string) error {
	panic("unreachable: an unsupported suspend signal is always pending")
}

// quiesceCheckpointCheckout refuses: only Linux and macOS can prove a
// checkout quiet.
func quiesceCheckpointCheckout(string, string, *core.SuspendCapture) error {
	return core.RefusalPrecondition("Managed checkout quiescence requires Linux or macOS")
}
