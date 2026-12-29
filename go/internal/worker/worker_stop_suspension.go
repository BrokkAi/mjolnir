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

func processInKernelWait(pid uint32) bool {
	entry, found, err := processTableLookup(pid)
	return err == nil && found && entry.kernelWait
}

// disappeared treats a process that is already gone as signalled.
func disappeared(err error) error {
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// recordSessionTree is this worker's descendants as they are now, by pid and
// start: what stopTreeCollect reaches from its children. The worker records
// it just before it ends the harness, because on macOS, which has no
// subreaper, ending a detached writer's parent hands the writer to launchd,
// and the system can hide its session marker (#2161). The record is nil
// when the process table cannot be read.
func recordSessionTree() *stopTree {
	table, err := processTableList()
	if err != nil {
		slog.Warn("could not record the session's processes before ending the harness; the suspend can miss one that it detached", "error", err)
		return nil
	}
	self := uint32(os.Getpid())
	tree := stopTreeCollect(table, self, false, 0, func(entry *processEntry) bool { return entry.ppid == self })
	return &tree
}

// terminateSessionProcesses stops the session's processes. A cooperative
// drain also owns sessionTree's members while each is the same process, and
// what they have started since; sessionTree is nil for the checkpoint drain.
func terminateSessionProcesses(root string, sessionID string, capture *core.SuspendCapture, mode suspendDrain, publisher *suspendProgressPublisher, sessionTree *stopTree) error {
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
	// The record is carried from pass to pass, so a process started by a
	// member that has since exited stays in it.
	var recorded stopTree
	if sessionTree != nil {
		recorded = *sessionTree
	}
	owns := func(entry *processEntry) bool {
		return slices.ContainsFunc(sessionIDs, func(id string) bool { return markedProcess(entry.pid, id) }) ||
			(cooperative && treeContains(entry)) ||
			slices.ContainsFunc(recorded.members, func(member processEntry) bool { return entry.isLiveInstanceOf(&member) })
	}

	// The drain waits for each process it killed by that process's pid and
	// start, never by finding it again by its marker: once the kernel has
	// released a killed process's memory its environment cannot be read,
	// yet the process can still hold files open until it finishes exiting
	// (#2662).
	var killed []processEntry
	isKilled := func(entry *processEntry) bool {
		return slices.ContainsFunc(killed, func(earlier processEntry) bool {
			return earlier.pid == entry.pid && earlier.start == entry.start
		})
	}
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
		if sessionTree != nil {
			recorded = recorded.refreshed(table)
		}
		progress := core.SuspendProgress{Operation: capture.Operation}
		for i := range table {
			entry := &table[i]
			if slices.Contains(excluded, entry.pid) || entry.zombie {
				continue
			}
			if !isKilled(entry) {
				if !owns(entry) {
					continue
				}
				signalled, err := signalVerified(entry, syscall.SIGKILL, owns)
				if err != nil {
					return fmt.Errorf("terminate session process %d: %w", entry.pid, err)
				}
				if signalled {
					killed = append(killed, *entry)
				}
			}
			progress.RemainingPids = append(progress.RemainingPids, entry.pid)
			if entry.kernelWait {
				progress.KernelWaitPids = append(progress.KernelWaitPids, entry.pid)
			}
		}
		publisher.send(progress)
		if noChildren && len(progress.RemainingPids) == 0 {
			break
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
		if _, err := signalVerified(&worker, syscall.SIGUSR1, func(*processEntry) bool { return true }); err != nil {
			slog.Warn("could not wake worker for its durable suspend request", "error", err)
		}
	}, nil
}
