// Port of mj-worker/src/worker_stop/suspension.rs (the shared part).

// Process quiescence for the live worker's cooperative stop and for the
// checkpoint-only worker before it opens the journal.

//go:build linux || darwin

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SuspendSignal receives a durable suspend request addressed to this worker
// process.
type SuspendSignal struct {
	root    string
	worker  core.WorkerIdentity
	signals chan os.Signal
	// lastRejected is the last persisted request refused for a scope that does
	// not match the acceptance, so one request is logged once.
	lastRejected *core.SuspendRequest
}

// InstallSuspendSignal installs the receiver and then publishes this
// worker's capability. It returns nil where checkout quiescence cannot be
// supported (a Linux worker that is not a subreaper).
func InstallSuspendSignal(root string) (*SuspendSignal, error) {
	if !suspendSupported() {
		return nil, nil
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1)
	pid := uint32(os.Getpid())
	entry, found, err := processTableLookup(pid)
	if err != nil {
		signal.Stop(signals)
		return nil, err
	}
	if !found {
		signal.Stop(signals)
		return nil, errors.New("read this worker's process identity")
	}
	worker := core.WorkerIdentity{Pid: pid, Start: entry.start}
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendCapability, worker); err != nil {
		signal.Stop(signals)
		return nil, err
	}
	return &SuspendSignal{root: root, worker: worker, signals: signals}, nil
}

func (s *SuspendSignal) wait(ctx context.Context) (core.SuspendRequest, error) {
	for {
		request, err := s.pollRequest()
		if err != nil {
			return core.SuspendRequest{}, err
		}
		if request != nil {
			return *request, nil
		}
		// The request is durable before the sender wakes us. Poll its
		// record too so a killed sender cannot leave the worker waiting.
		timer := time.NewTimer(time.Second)
		select {
		case <-s.signals:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return core.SuspendRequest{}, ctx.Err()
		}
		timer.Stop()
	}
}

// disappeared treats a process that is already gone as signalled.
func disappeared(err error) error {
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// planParkEnd records the session's processes and answers what ends them before
// a worker that agreed to a park and was not stopped exits. A stop finds a
// process that left the worker's group through the running worker only, so
// after this worker nobody could name it. On macOS the worker itself could not
// either once the harness has ended: the process has another parent then, and
// the system can hide its session marker. A child session has a worker of its
// own, which ends its processes. No suspend is under way: nothing is recorded
// for one.
func planParkEnd(root, sessionID string) func() error {
	table, listErr := processTableList()
	if listErr != nil {
		listErr = fmt.Errorf("list the processes before the shutdown: %w", listErr)
	}
	known := stopTreeOfThisProcess(table)
	return func() error {
		sealSuspendSpawns()
		return errors.Join(listErr, drainSessionProcesses(root, sessionID, &core.SuspendCapture{}, drainLiveParent, known))
	}
}

func terminateSessionProcesses(root string, sessionID string, capture *core.SuspendCapture, mode suspendDrain) error {
	return drainSessionProcesses(root, sessionID, capture, mode, stopTree{})
}

// drainSessionProcesses ends the processes that carry the session's marker,
// those of known that are still the same processes with what descends from them
// and, for a live worker, its descendants.
func drainSessionProcesses(root string, sessionID string, capture *core.SuspendCapture, mode suspendDrain, known stopTree) error {
	cooperative := mode != drainCheckpoint
	if !cooperative {
		if _, err := core.ValidateCaptureAcceptance(root, capture); err != nil {
			return err
		}
	}
	workerPID := uint32(os.Getpid())
	excluded := []uint32{workerPID}
	if !cooperative {
		// A launcher can pass its session marker to the capture worker.
		// Protect its ancestry from signals, but still check checkout
		// holders.
		pid := workerPID
		for {
			entry, found, err := processTableLookup(pid)
			if err != nil {
				return err
			}
			if !found || entry.ppid == 0 || slices.Contains(excluded, entry.ppid) {
				break
			}
			pid = entry.ppid
			excluded = append(excluded, pid)
		}
	}
	sessionIDs := append([]string{sessionID}, capture.ChildSessions...)
	treeContains := func(process *processEntry) bool {
		// Walk to this worker while validating each live parent. A
		// descendant reparented mid-scan is found on the next pass.
		parent := process.ppid
		for parent > 1 {
			if parent == workerPID {
				return true
			}
			entry, found, err := processTableLookup(parent)
			if err != nil || !found {
				return false
			}
			if entry.start > process.start || entry.ppid == parent {
				return false
			}
			parent = entry.ppid
		}
		return false
	}
	owns := func(entry *processEntry) bool {
		return slices.ContainsFunc(sessionIDs, func(id string) bool { return markedProcess(entry.pid, id) }) ||
			(cooperative && treeContains(entry)) || known.holds(entry)
	}

	var waitingFor []uint32
	for {
		noChildren := true
		if cooperative {
			var err error
			if noChildren, err = suspendNoChildren(); err != nil {
				return err
			}
		}
		table, err := processTableList()
		if err != nil {
			return err
		}
		known = known.refreshed(table)
		var survivors []uint32
		for i := range table {
			entry := &table[i]
			if slices.Contains(excluded, entry.pid) || entry.zombie || !owns(entry) {
				continue
			}
			if err := signalVerified(entry, syscall.SIGKILL, owns); err != nil {
				return fmt.Errorf("terminate session process %d: %w", entry.pid, err)
			}
			survivors = append(survivors, entry.pid)
		}
		if noChildren && len(survivors) == 0 {
			break
		}
		slices.Sort(survivors)
		if mode.reportsProgress(capture) && !slices.Equal(waitingFor, survivors) {
			progress := core.SuspendProgress{Operation: capture.Operation, RemainingPids: survivors}
			if err := core.WorkerSuspendWrite(root, core.WorkerSuspendProgress, progress); err != nil {
				return err
			}
			waitingFor = progress.RemainingPids
		}
		time.Sleep(workerStopPollInterval)
	}
	if mode == drainLiveParent || capture.SkipCheckoutHolders {
		return nil
	}
	holders, err := checkoutHolders(capture.Checkout)
	if err != nil {
		return err
	}
	if len(holders) != 0 {
		return core.RefusalPrecondition(fmt.Sprintf("Mjolnir cannot prove these processes belong to this session; stop them, then retry: %s",
			strings.Join(holders, "; ")))
	}
	return nil
}

// suspendWorkerWake validates the root owner and wakes the verified worker.
func suspendWorkerWake(root string, identity core.WorkerIdentity) (func(), error) {
	worker, found, err := processTableLookup(identity.Pid)
	if err != nil {
		return nil, err
	}
	if !found || worker.start != identity.Start || worker.zombie {
		return nil, errors.New("worker exited before confirming checkout quiescence")
	}
	holder, held, err := Holder(root)
	if err != nil {
		return nil, err
	}
	if !held || holder != worker.pid {
		return nil, errors.New("worker no longer owns the requested checkout")
	}

	return func() {
		if err := signalVerified(&worker, syscall.SIGUSR1, func(*processEntry) bool { return true }); err != nil {
			slog.Warn("could not wake worker for its durable suspend request", "error", err)
		}
	}, nil
}
