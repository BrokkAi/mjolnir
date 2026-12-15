//go:build windows

package buildcache

import "github.com/BrokkAi/mjolnir/go/internal/core"

// A lock is an operating-system lock on the file, which Windows releases when
// its owner's process ends: a held lock always has a running owner, and there
// is nothing to reap but the empty files.

func tryCacheLock(_ core.CommandExecutor, file string) (*cacheLock, bool, error) {
	lock, held, err := core.TryAcquireFileLock(file)
	if err != nil || !held {
		return nil, false, err
	}
	return &cacheLock{unlock: lock.Release}, true, nil
}

func cacheLockOwnerRunning(core.CommandExecutor, string) (bool, error) { return true, nil }
