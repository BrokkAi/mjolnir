// Locks on the Git clone cache: one per mirror and cutoff, and one for
// cleanup. How a lock is held, and how an abandoned one is recognized,
// depends on the operating system (git_cache_lock_unix.go and
// git_cache_lock_windows.go).

package buildcache

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// cacheLockPoll is how often a waiter looks at a held lock.
const cacheLockPoll = 200 * time.Millisecond

// cacheLock is one held lock.
type cacheLock struct {
	unlock func() error
}

// release releases the lock once.
func (l *cacheLock) release() error {
	if l == nil || l.unlock == nil {
		return nil
	}
	unlock := l.unlock
	l.unlock = nil
	return unlock()
}

// releaseAtExit is release on a path that already has its own result.
func (l *cacheLock) releaseAtExit() {
	if err := l.release(); err != nil {
		slog.Warn("could not release a clone-cache lock; cleanup removes it after a day", "error", err.Error())
	}
}

// acquireCacheLock waits, without a time limit, while the lock's owner is
// running: a large refresh may take long, and cancelling the operation ends
// the wait. Only polls that find an abandoned or unrecorded lock count toward
// staleCap (5 minutes of polls in use).
func acquireCacheLock(executor core.CommandExecutor, file string, staleCap int) (*cacheLock, error) {
	stale := 0
	for {
		lock, held, err := tryCacheLock(executor, file)
		if err != nil {
			return nil, err
		}
		if held {
			return lock, nil
		}
		running, err := cacheLockOwnerRunning(executor, file)
		if err != nil {
			return nil, err
		}
		if running {
			stale = 0
		} else {
			stale++
		}
		if stale >= staleCap {
			return nil, fmt.Errorf("timed out waiting for clone-cache lock %s", file)
		}
		if executor.CancellationRequested() {
			return nil, core.OperationCancelled("clone-cache lock wait cancelled")
		}
		time.Sleep(cacheLockPoll)
	}
}
