//go:build unix

package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// fifoBootHold holds a worker at its PID file, which it writes after it takes
// the root's lock and before it publishes its socket. Opening a FIFO that has
// no reader blocks the write.
type fifoBootHold struct {
	pidFile string
	// yieldedAt is when the daemon last gave up admission; nil while it holds it.
	yieldedAt atomic.Pointer[time.Time]
}

func holdBootAtPidFile(t *testing.T, root string) workerBootHold {
	t.Helper()
	hold := &fifoBootHold{pidFile: filepath.Join(root, core.WorkerPIDFile)}
	requireNoError(t, syscall.Mkfifo(hold.pidFile, 0o600))
	return hold
}

func (h *fifoBootHold) AdmissionYielded(yielded bool) {
	if !yielded {
		h.yieldedAt.Store(nil)
		return
	}
	now := time.Now()
	h.yieldedAt.Store(&now)
}

func (h *fifoBootHold) Release(ctx context.Context) error {
	// Only the wait for the held worker keeps admission yielded this long.
	for {
		if since := h.yieldedAt.Load(); since != nil && time.Since(*since) >= time.Second {
			break
		}
		select {
		case <-ctx.Done():
			return errors.New("the daemon never waited for the booting worker without its admission")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if slices.Contains(core.UpgradeActiveLabels(), startWorkerLabel) {
		return errors.New("the daemon took swap admission before the booting worker was ready")
	}
	pid, err := os.ReadFile(h.pidFile)
	if err != nil {
		return err
	}
	// Workers started later write an ordinary file.
	regular := h.pidFile + ".regular"
	if err := os.WriteFile(regular, pid, 0o600); err != nil {
		return err
	}
	return os.Rename(regular, h.pidFile)
}

// A daemon that restarts while a Move's source worker boots must wait for that
// worker, without delaying another handoff, before it captures from the source
// or restores the source's agent.
//
// Hard-won: #2435: a Move after a daemon restart refused a source worker that was still booting
func TestMoveWaitsForASourceWorkerThatIsStillBooting(t *testing.T) { //nolint:tparallel // the child runs serially with process-global state; only its parent runs subtests in parallel
	runCaptureScopeModes(t, []string{"booting_restart", "booting_rollback"}, holdBootAtPidFile)
}
