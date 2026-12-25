// Port of mj-worker/src/worker_runtime/unix.rs: a Unix worker other than
// Linux or macOS has no suspend signal, so its wait never ends (Rust's
// pending future) and the finish is unreachable; it refuses a checkpoint
// capture's checkout quiescence.

//go:build !linux && !darwin && !windows

package worker

import (
	"context"
	"errors"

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

func planParkEnd(string, string) func() error {
	return func() error {
		return errors.New("ending the processes of a parked session requires Linux, macOS or Windows")
	}
}

// quiesceCheckpointCheckout refuses: only Linux and macOS can prove a
// checkout quiet.
func quiesceCheckpointCheckout(string, string, *core.SuspendCapture) error {
	return core.RefusalPrecondition("Managed checkout quiescence requires Linux or macOS")
}

// FencedSuspendRequest is the error context of a failed suspend publication;
// no publication happens on this platform.
type FencedSuspendRequest struct{ Request core.SuspendRequest }

func (*FencedSuspendRequest) Error() string { return "suspend request may have been published" }

// requestQuiescenceOnHost refuses: only Linux and macOS can quiesce a
// managed checkout.
func requestQuiescenceOnHost(string, core.RelayRequestRequestQuiesce, func(bool)) (*core.SuspendRequest, error) {
	return nil, errors.New("managed checkout quiescence requires Linux or macOS")
}

// RequestSuspend retains the unsupported-platform refusal.
func RequestSuspend(string, string, string, []string) error {
	return errors.New("managed checkout quiescence requires Linux or macOS")
}
