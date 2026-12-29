// Port of the `cfg(windows)` stop in mj-worker/src/worker_stop.rs.

//go:build windows

package worker

import (
	"errors"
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
		stopped, err := stopWorkerGracefully(pid, birth, grace)
		if err != nil || stopped {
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
// birth, waits up to grace for that process to exit, and then terminates its
// job and waits for every process in it. It holds the job open throughout, so
// the worker's exit cannot start the job's teardown unawaited, and it waits
// on the worker's own process, so a successor taking the root's lock cannot
// change the result. A worker without a stop event, built before it, has its
// job terminated at once. False when the job is already gone; the caller
// then checks the lock.
func stopWorkerGracefully(pid uint32, birth string, grace time.Duration) (bool, error) {
	identity, err := core.WindowsWorkerIdentity(pid, birth)
	if err != nil {
		return false, err
	}
	job, found, err := core.OpenNamedJob(core.WorkerJobName(pid, birth))
	if err != nil || !found {
		return false, err
	}
	defer job.Close()
	signalled, err := core.SignalNamedEvent(core.WorkerStopEventName(pid, birth))
	if err != nil {
		return false, err
	}
	var waitErr error
	if signalled {
		waitErr = core.WaitWorkerExit(identity, grace)
	}
	// What the worker left in its job ends as Unix kills what outlived it in
	// its tree. Once the job is empty, no process of this worker holds the
	// root's lock.
	if err := errors.Join(waitErr, job.TerminateAndWait(1, workerStopKillWait)); err != nil {
		return false, err
	}
	return true, nil
}
