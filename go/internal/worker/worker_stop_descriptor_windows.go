// Port of the `cfg(windows)` control socket check of
// mj-worker/src/worker_stop.rs.

//go:build windows

package worker

import "github.com/BrokkAi/mjolnir/go/internal/core"

// socketDescriptorOwnedBy is whether the control socket descriptor at path
// records the worker with this pid and process birth.
func socketDescriptorOwnedBy(path string, pid uint32, birth string) bool {
	owner, ownerBirth, ok := core.DescriptorOwner(path)
	return ok && owner == pid && ownerBirth == birth
}
