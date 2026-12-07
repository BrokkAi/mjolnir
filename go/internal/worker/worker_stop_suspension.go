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

// pollRequest is the durable request addressed to this worker whose scope
// matches the acceptance; nil when there is none.
func (s *SuspendSignal) pollRequest() (*core.SuspendRequest, error) {
	request, found, err := core.WorkerSuspendRead[core.SuspendRequest](s.root, core.WorkerSuspendRequest)
	if err != nil {
		return nil, err
	}
	if !found {
		s.lastRejected = nil
		return nil, nil
	}
	if request.Worker != s.worker {
		s.lastRejected = nil
		return nil, nil
	}
	if err := core.ValidateAcceptedScope(s.root, request.Operation, request.Checkout, request.ChildSessions, false); err != nil {
		if s.lastRejected == nil || !suspendRequestEqual(*s.lastRejected, request) {
			slog.Warn("ignoring persisted suspend request whose scope does not match acceptance",
				"operation", request.Operation, "error", err)
			rejected := request
			s.lastRejected = &rejected
		}
		return nil, nil
	}
	s.lastRejected = nil
	return &request, nil
}

// suspendRequestEqual is Rust's derived PartialEq of SuspendRequest.
func suspendRequestEqual(a, b core.SuspendRequest) bool {
	return a.Operation == b.Operation && a.Worker == b.Worker && a.Checkout == b.Checkout &&
		slices.Equal(a.ChildSessions, b.ChildSessions)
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

// RequestSuspend starts (or redelivers) a request for this exact worker
// process. The worker's capability is published only after installing the
// signal receiver.
func RequestSuspend(root string, operation string, checkout string, childSessions []string) error {
	_, err := requestWithGate(root, operation, checkout, childSessions, false, true, func(bool) {})
	return err
}

// requestWithGate is RequestSuspend that also reports the request it left
// durable (nil when a completed receipt already answers it). setQuiesced is
// called with true before the request is published, so the caller's
// admission closes first, and with false if the publication failed and left
// no request behind. wake is whether to signal the worker.
func requestWithGate(root string, operation string, checkout string, childSessions []string, requireAcceptedScope bool, wake bool, setQuiesced func(bool)) (*core.SuspendRequest, error) {
	expected := core.SuspendCapture{
		Operation:     operation,
		Checkout:      checkout,
		ChildSessions: childSessions,
	}
	if err := core.ValidateAcceptedScope(root, expected.Operation, expected.Checkout, expected.ChildSessions, requireAcceptedScope); err != nil {
		return nil, err
	}
	receipt, found, err := core.WorkerSuspendRead[core.SuspendReceipt](root, core.WorkerSuspendReceipt)
	if err != nil {
		return nil, err
	}
	if found && receipt.Operation == expected.Operation {
		return nil, nil
	}
	identity, found, err := core.WorkerSuspendRead[core.WorkerIdentity](root, core.WorkerSuspendCapability)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("this worker does not support managed checkout quiescence")
	}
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
	existing, found, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
	if err != nil {
		return nil, err
	}
	wakeWorker := func() {
		if wake {
			if err := signalVerified(&worker, syscall.SIGUSR1, func(*processEntry) bool { return true }); err != nil {
				slog.Warn("could not wake worker for its durable suspend request", "error", err)
			}
		}
	}
	if found && existing.Operation == expected.Operation && existing.Worker == identity {
		// Fail closed rather than overwriting a conflicting same-worker request.
		if !existing.MatchesCapture(&expected) {
			return nil, errors.New("persisted suspend request scope does not match accepted suspend")
		}
		setQuiesced(true)
		wakeWorker()
		return &existing, nil
	}
	request := core.SuspendRequest{
		Operation:     expected.Operation,
		Worker:        identity,
		Checkout:      expected.Checkout,
		ChildSessions: expected.ChildSessions,
	}
	if err := publishAndWake(root, &request, setQuiesced, writeSuspendRequest, wakeWorker); err != nil {
		return nil, err
	}
	return &request, nil
}

// requestQuiescenceOnHost is the managed checkout quiescence a
// request_quiesce asks for: the suspend request is published without waking
// the worker, which the caller does once its admission is closed.
func requestQuiescenceOnHost(root, operation, checkout string, childSessions []string, setQuiesced func(bool)) (*core.SuspendRequest, error) {
	return requestWithGate(root, operation, checkout, childSessions, true, false, setQuiesced)
}

// suspendPublicationAfterWrite runs after the request is written; tests
// replace it to fail the publication after the request is durable (Rust:
// cfg(test) code that fails when `test-fail-after-suspend-publication`
// exists under the root).
var suspendPublicationAfterWrite = func(root string) error { return nil }

// writeSuspendRequest publishes the durable request.
func writeSuspendRequest(root string, request *core.SuspendRequest) error {
	if err := core.WorkerSuspendWrite(root, core.WorkerSuspendRequest, *request); err != nil {
		return err
	}
	return suspendPublicationAfterWrite(root)
}

// publishAndWake publishes request with write, closing admission first, and
// wakes the worker when admission is closed, even if the write failed: a
// request that is visible after a failed write still stops the worker. An
// error that may have left the request durable carries it as a
// FencedSuspendRequest.
func publishAndWake(root string, request *core.SuspendRequest, setQuiesced func(bool), write func(root string, request *core.SuspendRequest) error, wake func()) error {
	fenced := false
	var durableRequest *core.SuspendRequest
	err := publishRequest(root, request, &durableRequest, func(closed bool) {
		fenced = closed
		setQuiesced(closed)
	}, write)
	if fenced {
		wake()
	}
	if err != nil && durableRequest != nil {
		return &FencedSuspendRequest{Request: *durableRequest, cause: err}
	}
	return err
}

// FencedSuspendRequest is the error context of a failed publication that left
// a matching request durable: the worker will stop for it.
type FencedSuspendRequest struct {
	Request core.SuspendRequest
	cause   error
}

func (e *FencedSuspendRequest) Error() string {
	return "suspend request may have been published: " + e.cause.Error()
}

func (e *FencedSuspendRequest) Unwrap() error { return e.cause }

func publishRequest(root string, request *core.SuspendRequest, durableRequest **core.SuspendRequest, setQuiesced func(bool), write func(root string, request *core.SuspendRequest) error) error {
	setQuiesced(true)
	if err := write(root, request); err != nil {
		durable, found, readErr := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
		switch {
		case readErr != nil:
		case !found:
			setQuiesced(false)
		case durable.Worker != request.Worker:
			setQuiesced(false)
		default:
			scope := core.SuspendCapture{
				Operation:     durable.Operation,
				Checkout:      durable.Checkout,
				ChildSessions: durable.ChildSessions,
			}
			if durable.Operation == request.Operation && scope.MatchesScope(request.Checkout, request.ChildSessions) {
				*durableRequest = &durable
			}
		}
		return err
	}
	return nil
}

// disappeared treats a process that is already gone as signalled.
func disappeared(err error) error {
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func terminateSessionProcesses(root string, sessionID string, capture *core.SuspendCapture, cooperative bool) error {
	if !cooperative {
		if err := core.ValidateCaptureAcceptance(root, capture); err != nil {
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
			(cooperative && treeContains(entry))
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
		if cooperative && !slices.Equal(waitingFor, survivors) {
			progress := core.SuspendProgress{Operation: capture.Operation, RemainingPids: survivors}
			if err := core.WorkerSuspendWrite(root, core.WorkerSuspendProgress, progress); err != nil {
				return err
			}
			waitingFor = progress.RemainingPids
		}
		time.Sleep(workerStopPollInterval)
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

// quiesceCheckpointCheckout drains the writers of an accepted suspend
// before the checkpoint-only worker opens the journal, under the same
// worker-root lock as the journal capture.
func quiesceCheckpointCheckout(root string, sessionID string, capture *core.SuspendCapture) error {
	RecordStartupStep(root, "checkout-quiescence")
	quiesced, err := core.SpawnBlocking(func() error {
		return terminateSessionProcesses(root, sessionID, capture, false)
	}).Join(context.Background())
	if err != nil {
		return fmt.Errorf("join checkpoint checkout quiescence: %w", err)
	}
	return quiesced
}

// waitForSuspend waits for a suspend request; it never returns without one
// (or ctx ending) when signal is nil.
func waitForSuspend(ctx context.Context, signal *SuspendSignal) (core.SuspendRequest, error) {
	if signal == nil {
		<-ctx.Done()
		return core.SuspendRequest{}, ctx.Err()
	}
	return signal.wait(ctx)
}

// finishSuspend stops every process of the session and its child sessions,
// then publishes the receipt. relayFlushError is the failure to journal the
// relay's in-memory state first, which the receipt reports with any failure
// to stop the processes.
func finishSuspend(ctx context.Context, root string, sessionID string, request core.SuspendRequest, relayFlushError *string) error {
	sealSuspendSpawns()
	written, joinErr := core.SpawnBlocking(func() error {
		capture := core.SuspendCapture{
			Operation:     request.Operation,
			Checkout:      request.Checkout,
			ChildSessions: request.ChildSessions,
		}
		outcome := core.ValidateAcceptedScope(root, capture.Operation, capture.Checkout, capture.ChildSessions, false)
		if outcome == nil {
			outcome = terminateSessionProcesses(root, sessionID, &capture, true)
		}
		receipt := core.SuspendReceipt{Operation: capture.Operation}
		var terminate *string
		if outcome != nil {
			message := outcome.Error()
			terminate = &message
		}
		switch {
		case relayFlushError != nil && terminate != nil:
			message := *relayFlushError + "; " + *terminate
			receipt.Error = &message
		case relayFlushError != nil:
			receipt.Error = relayFlushError
		default:
			receipt.Error = terminate
		}
		return core.WorkerSuspendWrite(root, core.WorkerSuspendReceipt, receipt)
	}).Join(ctx)
	if joinErr != nil {
		return fmt.Errorf("join worker quiescence: %w", joinErr)
	}
	return written
}
