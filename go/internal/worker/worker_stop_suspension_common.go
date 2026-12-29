// Shared suspend request publication and completion.

//go:build linux || darwin || windows

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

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
	if _, err := core.ValidateAcceptedScope(s.root, request.Operation, request.Checkout, request.ChildSessions, false); err != nil {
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
	return a.Operation == b.Operation && a.Worker == b.Worker && a.ParentFirst == b.ParentFirst && a.Checkout == b.Checkout &&
		slices.Equal(a.ChildSessions, b.ChildSessions)
}

type suspendDelivery uint8

const (
	hostSuspend suspendDelivery = iota
	checkedMove
	checkedIdleMove
	checkedIdleSuspend
)

// RequestSuspend delivers the stop through the durable record.
func RequestSuspend(root, operation, checkout string, childSessions []string) error {
	_, err := requestWithGate(root, operation, checkout, childSessions, hostSuspend, func(bool) {})
	return err
}

// Relay admission is fenced before publication. The coordinator initiates
// shutdown itself, so there is no separate host wakeup.
func requestQuiescenceOnHost(root string, request core.RelayRequestRequestQuiesce, setQuiesced func(bool)) (*core.SuspendRequest, error) {
	delivery := checkedMove
	if request.IdleSuspend {
		delivery = checkedIdleSuspend
	} else if request.IdleFor != "" {
		delivery = checkedIdleMove
	}
	return requestWithGate(root, request.Operation, request.Checkout, request.ChildSessions, delivery, setQuiesced)
}

// requestWithGate is RequestSuspend that also reports the request it left
// durable (nil when a completed receipt already answers it). setQuiesced is
// called with true before the request is published, so the caller's
// admission closes first, and with false if the publication failed and left
// no request behind. Only host delivery needs to signal the worker.
func requestWithGate(root string, operation string, checkout string, childSessions []string, delivery suspendDelivery, setQuiesced func(bool)) (*core.SuspendRequest, error) {
	expected := core.SuspendCapture{
		Operation:     operation,
		Checkout:      checkout,
		ChildSessions: childSessions,
	}
	// Move always requires exclusive checkout access, even when the
	// checkpoint worker performs the final check after the parent exits.
	exclusive := delivery == checkedMove || delivery == checkedIdleMove
	parentFirst := delivery == checkedIdleSuspend || delivery == checkedIdleMove
	if _, err := core.ValidateAcceptedScope(root, expected.Operation, expected.Checkout, expected.ChildSessions, exclusive); err != nil {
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
	wakeWorker, err := suspendWorkerWake(root, identity)
	if err != nil {
		return nil, err
	}
	if delivery != hostSuspend {
		wakeWorker = func() {}
	}
	existing, found, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
	if err != nil {
		return nil, err
	}
	if found && existing.Operation == expected.Operation && existing.Worker == identity {
		// Fail closed rather than overwriting a conflicting same-worker request.
		if !existing.MatchesCapture(&expected) || existing.ParentFirst != parentFirst {
			return nil, errors.New("persisted suspend request scope does not match accepted suspend")
		}
		setQuiesced(true)
		wakeWorker()
		return &existing, nil
	}
	request := core.SuspendRequest{
		ParentFirst:   parentFirst,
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

// One publisher owns the progress file for the live worker. A slow write
// cannot hold up a writer join, the process drain, or the relay flush.
// Only the latest snapshot matters, including the final clear.
type suspendProgressPublisher struct {
	signal *SuspendSignal
	latest *async.WatchCell[core.SuspendProgress]
	done   chan struct{}
}

func newSuspendProgressPublisher(root string, signal *SuspendSignal) *suspendProgressPublisher {
	p := &suspendProgressPublisher{signal: signal, latest: async.NewWatchCell(core.SuspendProgress{}), done: make(chan struct{})}
	reader := p.latest.Reader()
	go func() {
		defer close(p.done)
		var last core.SuspendProgress
		var reported, warned bool
		write := func(next core.SuspendProgress) error {
			return core.WorkerSuspendWrite(root, core.WorkerSuspendProgress, next)
		}
		for reader.Changed(context.Background()) == nil {
			err := publishSuspendProgress(&last, &reported, reader.BorrowAndUpdate(), write)
			if err != nil && !warned {
				slog.Warn("could not report suspend progress", "error", err)
			}
			warned = err != nil
		}
	}()
	return p
}

func (p *suspendProgressPublisher) close() {
	p.latest.Close()
	<-p.done
}

// The checkpoint-only drain has no live worker progress to publish.
func (p *suspendProgressPublisher) send(next core.SuspendProgress) {
	if p != nil {
		p.latest.SendReplace(next)
	}
}

// A writer can outlast the normal post-stop allowance. Use it only as
// the reporting interval. Stop the sampler before the next phase starts.
func (p *suspendProgressPublisher) watchWriters(snapshot func(context.Context) (core.SuspendProgress, error)) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(workerStopKillWait)
		defer tick.Stop()
		var operation string
		defer func() {
			if operation != "" {
				p.send(core.SuspendProgress{Operation: operation})
			}
		}()
		var warned bool
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			progress, err := snapshot(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil && !warned {
				slog.Warn("could not read suspend request, will retry", "error", err)
			}
			warned = err != nil
			if err == nil && progress.Operation != "" {
				operation = progress.Operation
				progress.WaitingForWriters = true
				p.send(progress)
			}
		}
	}()
	return func() { cancel(); <-done }
}

// Both signal and relay requests are durable. A request can arrive while
// ordinary teardown is already blocked. A late read owns only its private
// poller and cannot publish into a subsequent phase.
func (p *suspendProgressPublisher) watchHarness(install *backgroundInstall) func() {
	poller := SuspendSignal{root: p.signal.root, worker: p.signal.worker}
	return p.watchWriters(func(ctx context.Context) (core.SuspendProgress, error) {
		return core.FileReadOffRuntime(ctx, "suspend writer progress", func() (core.SuspendProgress, error) {
			request, err := poller.pollRequest()
			if request == nil {
				return core.SuspendProgress{}, err
			}
			progress := install.progress()
			progress.Operation = request.Operation
			return progress, nil
		})
	})
}

func suspendProgressActive(p core.SuspendProgress) bool {
	return p.WaitingForWriters || len(p.RemainingPids) != 0 || len(p.KernelWaitPids) != 0 || p.InstallRoot != ""
}

// Do not rewrite the file on every poll of the same processes.
func publishSuspendProgress(last *core.SuspendProgress, reported *bool, next core.SuspendProgress, write func(core.SuspendProgress) error) error {
	// A quick drain has nothing to clear. Once a report is attempted,
	// even a failed write may have made it visible.
	if !*reported {
		if !suspendProgressActive(next) {
			return nil
		}
		*reported = true
	}
	slices.Sort(next.RemainingPids)
	slices.Sort(next.KernelWaitPids)
	if last.Operation == next.Operation && last.WaitingForWriters == next.WaitingForWriters && last.InstallRoot == next.InstallRoot &&
		slices.Equal(last.RemainingPids, next.RemainingPids) && slices.Equal(last.KernelWaitPids, next.KernelWaitPids) {
		return nil
	}
	if err := write(next); err != nil {
		// The rename may have succeeded before directory sync failed.
		// Neither the old nor the new value is safe to suppress.
		*last = core.SuspendProgress{}
		return err
	}
	*last = next
	return nil
}

type suspendDrain uint8

const (
	drainCheckpoint suspendDrain = iota
	drainLiveCheckout
	drainLiveParent
)

// quiesceCheckpointCheckout drains the writers of an accepted suspend
// before the checkpoint-only worker opens the journal, under the same
// worker-root lock as the journal capture.
func quiesceCheckpointCheckout(root string, sessionID string, capture *core.SuspendCapture) error {
	RecordStartupStep(root, "checkout-quiescence")
	quiesced, err := core.SpawnBlocking(func() error {
		return terminateSessionProcesses(root, sessionID, capture, drainCheckpoint, nil, nil)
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
// to stop the processes. sessionTree is passed to the drain.
func finishSuspend(ctx context.Context, root string, sessionID string, request core.SuspendRequest, relayFlushError *string, publisher *suspendProgressPublisher, sessionTree *stopTree) error {
	sealSuspendSpawns()
	written, joinErr := core.SpawnBlocking(func() error {
		capture := core.SuspendCapture{
			Operation:     request.Operation,
			Checkout:      request.Checkout,
			ChildSessions: request.ChildSessions,
		}
		accepted, outcome := core.ValidateAcceptedScope(root, capture.Operation, capture.Checkout, capture.ChildSessions, false)
		if outcome == nil {
			capture.SkipCheckoutHolders = accepted.SkipsCheckoutHolders()
			mode := drainLiveCheckout
			if request.ParentFirst && len(capture.ChildSessions) > 0 {
				// The daemon cannot stop borrowers until the parent has
				// accepted the idle cut. Leave their jobs and the outside
				// holder check to the scoped checkpoint worker.
				mode = drainLiveParent
				capture.ChildSessions = nil
			}
			outcome = terminateSessionProcesses(root, sessionID, &capture, mode, publisher, sessionTree)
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
