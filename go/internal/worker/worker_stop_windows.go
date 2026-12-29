// Port of the `cfg(windows)` stop in mj-worker/src/worker_stop.rs.

//go:build windows

package worker

import (
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// drainRecordedWorkerAfterUnlock terminates what is left of the worker a
// startup record names once its lock is free. The birth-qualified job avoids
// probing a recycled PID from a stale record. Once its last handle closes,
// KILL_ON_JOB_CLOSE tears down the tree asynchronously (#1804).
func drainRecordedWorkerAfterUnlock(record *rawWorkerRecord, timeout time.Duration) error {
	if record == nil {
		return nil
	}
	_, err := core.TerminateAndWaitNamedJob(core.WorkerJobName(record.pid, record.birth), timeout)
	return err
}

// rawWorkerRecord is a worker's startup record: the pid and process birth it
// names.
type rawWorkerRecord struct {
	pid   uint32
	birth string
}

func rawWorkerStartupRecord(root string) *rawWorkerRecord {
	pid, birth, ok := rawStartupRecord(root)
	if !ok {
		return nil
	}
	return &rawWorkerRecord{pid: pid, birth: birth}
}

// stopThisWorker leaves the end to the worker. Every worker run is in a job of
// its own that allows no breakaway and ends with the worker, so the session's
// processes end with it. A stop would end in that job too.
func stopThisWorker(string) error { return nil }

// WorkerStopStop is worker_stop::stop: stop the worker for root and
// everything it started, then return. grace is how long the worker may take
// to stop on its own after its stop event is set, as Unix gives it after
// TERM; zero, or a worker without a stop event, terminates its named job at
// once. The stop returns once the lock is free and the job is gone.
func WorkerStopStop(root string, grace time.Duration) error {
	recordDeadline := time.Now().Add(workerStopRecordWait)
	var pid uint32
	var birth string
	for {
		probe, err := WorkerRootOwnerProbeUnlocked(root, func() *rawWorkerRecord { return rawWorkerStartupRecord(root) })
		if err != nil {
			return err
		}
		switch probe.Kind {
		case RootLockMissing:
			return nil
		case RootLockUnlocked:
			return drainRecordedWorkerAfterUnlock(probe.Value, workerStopKillWait)
		case RootLockHeld:
			// As on Unix, stop terminates the worker holding this root.
		}
		if found, foundBirth, ok := recordedWorkerWithBirth(root); ok {
			pid, birth = found, foundBirth
			break
		}
		if !time.Now().Before(recordDeadline) {
			return fmt.Errorf("a process holds the worker lock in %s but no startup record identifies it", root)
		}
		time.Sleep(workerStopPollInterval)
	}
	jobName := core.WorkerJobName(pid, birth)
	if grace > 0 {
		released, err := stopWorkerGracefully(root, pid, birth, grace)
		if err != nil {
			return err
		}
		if released {
			// What the worker left in its job ends as Unix kills what
			// outlived it in its tree.
			_, err := core.TerminateAndWaitNamedJob(jobName, workerStopKillWait)
			return err
		}
	}
	deadline := time.Now().Add(workerStopKillWait)
	found, err := core.TerminateAndWaitNamedJob(jobName, max(time.Until(deadline), 0))
	if err != nil {
		return err
	}
	if !found {
		held, err := WorkerRootOwnerIsHeld(root)
		if err != nil {
			return err
		}
		if held {
			return fmt.Errorf("worker lock in %s still held for pid %d, but named job %s is missing or in another Windows session", root, pid, jobName)
		}
	}
	for {
		held, err := WorkerRootOwnerIsHeld(root)
		if err != nil {
			return err
		}
		if !held {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("worker lock in %s still held after terminating job %s", root, jobName)
		}
		time.Sleep(workerStopPollInterval)
	}
}

// stopWorkerGracefully sets the stop event of the worker with this pid and
// birth and waits up to grace for it to release root's lock. False when the
// worker has no stop event, because it predates it or runs in another Windows
// session, and when it still holds the lock after grace; the caller then
// terminates its job.
func stopWorkerGracefully(root string, pid uint32, birth string, grace time.Duration) (bool, error) {
	signalled, err := core.SignalNamedEvent(core.WorkerStopEventName(pid, birth))
	if err != nil || !signalled {
		return false, err
	}
	deadline := time.Now().Add(grace)
	for {
		held, err := WorkerRootOwnerIsHeld(root)
		if err != nil {
			return false, err
		}
		if !held {
			return true, nil
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
		time.Sleep(workerStopPollInterval)
	}
}
