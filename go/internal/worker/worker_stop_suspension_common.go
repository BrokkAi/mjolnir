// Shared suspend request publication and completion.

//go:build linux || darwin || windows

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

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
	return a.Operation == b.Operation && a.Worker == b.Worker && a.Checkout == b.Checkout &&
		slices.Equal(a.ChildSessions, b.ChildSessions)
}

// Relay admission is fenced before publication. The coordinator initiates
// shutdown itself, so there is no separate host wakeup.
func requestQuiescenceOnHost(root string, request core.RelayRequestRequestQuiesce, setQuiesced func(bool)) (*core.SuspendRequest, error) {
	return requestWithGate(root, request.Operation, request.Checkout, request.ChildSessions, !request.IdleSuspend, false, setQuiesced)
}

// requestWithGate is RequestSuspend that also reports the request it left
// durable (nil when a completed receipt already answers it). setQuiesced is
// called with true before the request is published, so the caller's
// admission closes first, and with false if the publication failed and left
// no request behind. wake is whether to signal the worker.
func requestWithGate(root string, operation string, checkout string, childSessions []string, requireExclusive bool, wake bool, setQuiesced func(bool)) (*core.SuspendRequest, error) {
	expected := core.SuspendCapture{
		Operation:     operation,
		Checkout:      checkout,
		ChildSessions: childSessions,
	}
	if _, err := core.ValidateAcceptedScope(root, expected.Operation, expected.Checkout, expected.ChildSessions, requireExclusive); err != nil {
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
	if !wake {
		wakeWorker = func() {}
	}
	existing, found, err := core.WorkerSuspendRead[core.SuspendRequest](root, core.WorkerSuspendRequest)
	if err != nil {
		return nil, err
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
		accepted, outcome := core.ValidateAcceptedScope(root, capture.Operation, capture.Checkout, capture.ChildSessions, false)
		if outcome == nil {
			capture.SkipCheckoutHolders = accepted.SkipsCheckoutHolders()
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
