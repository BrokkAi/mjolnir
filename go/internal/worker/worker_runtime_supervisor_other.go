// Port of the `cfg(not(any(unix, windows)))` ACP supervision of
// mj-worker/src/worker_runtime.rs.

//go:build !unix && !windows

package worker

import (
	"context"
	"errors"
)

// RunACPSupervisor needs Unix or Windows.
func RunACPSupervisor(ctx context.Context, spec AcpSupervisorSpec) error {
	return errors.New("ACP supervision requires Unix or Windows")
}
