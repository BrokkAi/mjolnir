// Port of mj-worker/src/worker_runtime/root_owner.rs: Rust's File::try_lock,
// try_lock_shared and unlock on Windows (LockFileEx and UnlockFileEx over the
// whole file).

//go:build windows

package worker

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

// LegacyControlSocketLive checks for workers that predate worker.lock.
// Dormant cleanup must skip the instance if liveness is uncertain.
func LegacyControlSocketLive(root string) (bool, error) {
	path := filepath.Join(root, "control.sock")
	if legacyControlOwnerExited(path) {
		return false, nil
	}
	err := probeLegacyControlSocket(path)
	if legacyControlSocketStale(err) {
		return false, nil
	}
	return err == nil, err
}

// An unrelated listener can reuse a dead worker's loopback port. Only
// conclusive evidence of exit lets us skip the authenticated probe.
func legacyControlOwnerExited(path string) bool {
	pid, birth, ok := core.DescriptorOwner(path)
	if !ok {
		return false
	}
	identity, err := core.WindowsWorkerIdentity(pid, birth)
	if err != nil {
		return false
	}
	alive, err := identity.IsAlive()
	return err == nil && !alive
}

func legacyControlSocketStale(err error) bool {
	var pathErr *os.PathError
	return errors.Is(err, windows.WSAECONNREFUSED) ||
		(errors.As(err, &pathErr) && pathErr.Op == "open" && errors.Is(err, os.ErrNotExist))
}

// rootOwnerTryLock takes file's lock without waiting; false when another
// owner holds a conflicting one.
func rootOwnerTryLock(file *os.File, shared bool) (bool, error) {
	flags := uint32(windows.LOCKFILE_FAIL_IMMEDIATELY)
	if !shared {
		flags |= windows.LOCKFILE_EXCLUSIVE_LOCK
	}
	var overlapped windows.Overlapped
	err := windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, ^uint32(0), ^uint32(0), &overlapped)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

// rootOwnerUnlock is Rust's File::unlock.
func rootOwnerUnlock(file *os.File) error {
	return windows.UnlockFileEx(windows.Handle(file.Fd()), 0, ^uint32(0), ^uint32(0), new(windows.Overlapped))
}
