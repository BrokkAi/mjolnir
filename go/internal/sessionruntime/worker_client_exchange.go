// Port of mj-session-runtime/src/worker_client/exchange.rs.

package sessionruntime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// seconds is Rust's `Duration::as_secs_f64` printed with `{}`.
func relaySeconds(duration time.Duration) string {
	return strconv.FormatFloat(duration.Seconds(), 'f', -1, 64)
}

// slowOperationWarningAfter: finished-warning samples in relay-slow-triage.md
// (2026-12-04): memory p95 38s, hello 24s, acknowledge 18s. These samples
// exclude calls faster than the old threshold.
//
// Live-sync bulk calls have no threshold. A sync is a long transfer by design
// (a 1 MiB range read took 8-12 s on an EC2 target, and Git capture 5-15 s on
// loaded hosts, in daemon logs 2026-12-05..08), so a per-call warning only
// repeats once per range. The sync reports its own failure once. The false
// result is Rust's `None`.
func slowOperationWarningAfter(request core.RelayRequest) (time.Duration, bool) {
	switch request.(type) {
	case core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync, core.RelayRequestReadSyncRange, core.RelayRequestReleaseSync:
		return 0, false
	case core.RelayRequestProjectMemoryTransfer:
		return 40 * time.Second, true
	case core.RelayRequestHello:
		return 25 * time.Second, true
	case core.RelayRequestAcknowledge:
		return 20 * time.Second, true
	case core.RelayRequestWaitForChange:
		return relaySlowOperationWarning + core.RelayChangeWaitBound, true
	default:
		return relaySlowOperationWarning, true
	}
}

func transferAction(request core.RelayRequest) (string, bool) {
	transfer, ok := request.(core.RelayRequestProjectMemoryTransfer)
	if !ok {
		return "", false
	}
	switch transfer.Action.(type) {
	case core.ProjectMemoryTransferActionBeginSnapshot:
		return "begin_snapshot", true
	case core.ProjectMemoryTransferActionBeginTurnSnapshot:
		return "begin_turn_snapshot", true
	case core.ProjectMemoryTransferActionBeginTurnManifest:
		return "begin_turn_manifest", true
	case core.ProjectMemoryTransferActionReadTurnBlobs:
		return "read_turn_blobs", true
	case core.ProjectMemoryTransferActionReadSnapshotPage:
		return "read_snapshot_page", true
	case core.ProjectMemoryTransferActionBeginUpload:
		return "begin_upload", true
	case core.ProjectMemoryTransferActionAppendUpload:
		return "append_upload", true
	case core.ProjectMemoryTransferActionCommitUpload:
		return "commit_upload", true
	case core.ProjectMemoryTransferActionAbort:
		return "abort", true
	}
	return "", false
}

// relayPipelineSlot is one request of a pipeline: its ID, its own wait budget and
// its method name.
type relayPipelineSlot struct {
	id        string
	timeout   time.Duration
	operation string
}

// relayFrameRead is one frame, or why there is none, and when it was read.
type relayFrameRead struct {
	line       string
	ok         bool
	err        error
	receivedMs int64
}

// RelayReply is one reply of a pipeline. The worker made it between sentMs,
// just before the pipeline was written, and receivedMs, when this reply had
// been read. Both are this host's clock. How long the replies after it take
// does not count.
type RelayReply struct {
	async.Result[core.RelayResponsePayload]
	sentMs, receivedMs int64
}

// workerClock is the clock of a worker that read workerMs while it made this
// reply.
func (r *RelayReply) workerClock(workerMs *int64) core.WorkerClock {
	if workerMs == nil {
		return core.WorkerClock{}
	}
	return core.NewWorkerClock(r.sentMs, *workerMs, r.receivedMs)
}

// relayWriteFrames writes frames to a relay proxy's stdin. A failed write is a
// transport death, as is a failed flush (a pipe has nothing to flush).
func relayWriteFrames(input io.Writer, frames []byte, kind ExchangeKind) error {
	if _, err := input.Write(frames); err != nil {
		return RelayTransportDeadFromIO(err, kind)
	}
	if flusher, ok := input.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil {
			return RelayTransportDeadFromIO(err, kind)
		}
	}
	return nil
}

// CallMany pipelines independent observations over the existing ordered wire
// format. A framed rejection belongs to its slot; transport or framing
// failure invalidates the entire connection, including all outstanding
// replies.
func (c *RelayClient) CallMany(ctx context.Context, requests []core.RelayRequest) ([]RelayReply, error) {
	if len(requests) == 0 {
		return []RelayReply{}, nil
	}
	if c.abandoned != nil {
		return nil, errors.New(*c.abandoned)
	}
	for _, request := range requests {
		if !isPipelineableRead(request) {
			return nil, fmt.Errorf("relay %s is not a pipelineable read", core.RelayRequestMethodName(request))
		}
		if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
			return nil, fmt.Errorf("relay %s requires protocol %d (worker speaks %d)",
				core.RelayRequestMethodName(request), core.RelayRequestMinimumProtocol(request), c.protocolVersion)
		}
	}
	var frames []byte
	slots := make([]relayPipelineSlot, 0, len(requests))
	for _, request := range requests {
		timeout := c.requestTimeout
		switch request.(type) {
		case core.RelayRequestAttach:
			timeout = relayHistoryTimeout
		case core.RelayRequestStatus, core.RelayRequestHistoryRequests:
			timeout = relayObservationTimeout
		default:
		}
		operation := core.RelayRequestMethodName(request)
		requestID := c.requestID()
		envelope := core.RelayRequestEnvelope{
			RequestID:       requestID,
			ProtocolVersion: c.protocolVersion,
			Request:         request,
		}
		frame, err := core.SerdeJSON(envelope)
		if err != nil {
			return nil, err
		}
		if len(frame) > core.MaxFrameBytes {
			return nil, errors.New("relay pipeline request frame is too large")
		}
		frames = append(frames, frame...)
		frames = append(frames, '\n')
		slots = append(slots, relayPipelineSlot{id: requestID, timeout: timeout, operation: operation})
	}
	input, output := c.input, c.output
	if input == nil {
		return nil, errors.New("relay proxy stdin is closed")
	}
	// Nothing is on the wire yet, so the connection stays usable.
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("relay pipeline cancelled: %w", err)
	}
	defer enterActorControlWait(ctx)()
	sessionID := c.sessionID
	protocolVersion := c.protocolVersion
	sentMs := core.EpochMillis()
	// The sequential worker writes each reply before reading the next
	// request. Drain concurrently so bounded pipes cannot block both ends.
	written := make(chan error, 1)
	reads := make(chan relayFrameRead, len(slots))
	c.inflight.Add(2)
	go func() {
		defer c.inflight.Done()
		written <- relayWriteFrames(input, frames, ExchangeKindCall)
	}()
	go func() {
		defer c.inflight.Done()
		for range slots {
			line, ok, err := ReadBoundedFrame(context.Background(), output, ExchangeKindCall)
			reads <- relayFrameRead{line: line, ok: ok, err: err, receivedMs: core.EpochMillis()}
			if err != nil || !ok {
				return
			}
		}
	}()
	replies, err := collectPipelineReplies(ctx, slots, sessionID, protocolVersion, sentMs, reads, written)
	if err != nil {
		c.abandoned = relayAbandoned("relay connection abandoned after pipeline failure: " + err.Error())
		return nil, err
	}
	return replies, nil
}

func relayAbandoned(reason string) *string { return &reason }

// collectPipelineReplies is the read half of CallMany: one reply per slot, in
// order, each within its own budget.
func collectPipelineReplies(ctx context.Context, slots []relayPipelineSlot, sessionID string, protocolVersion uint32, sentMs int64, reads <-chan relayFrameRead, written <-chan error) ([]RelayReply, error) {
	replies := make([]RelayReply, 0, len(slots))
	writing := written
	for _, slot := range slots {
		// Only this slot's wait counts against its budget. An earlier cold
		// Attach must not consume the next observation's deadline.
		started := time.Now()
		timeout := time.NewTimer(slot.timeout)
		warning := time.NewTimer(relaySlowOperationWarning)
		warned := false
		var got relayFrameRead
		var failure error
	wait:
		for {
			var warn <-chan time.Time
			if !warned {
				warn = warning.C
			}
			select {
			case got = <-reads:
				break wait
			case err := <-writing:
				if err != nil {
					failure = err
					break wait
				}
				writing = nil
			case <-warn:
				warned = true
				slog.Info("relay pipeline slot is still waiting for its response", "session_id", sessionID, "operation", slot.operation, "request_id", slot.id)
			case <-timeout.C:
				failure = fmt.Errorf("relay pipeline %s timed out after %s seconds: deadline has elapsed", slot.operation, relaySeconds(slot.timeout))
				break wait
			case <-ctx.Done():
				failure = fmt.Errorf("relay pipeline %s cancelled: %w", slot.operation, ctx.Err())
				break wait
			}
		}
		timeout.Stop()
		warning.Stop()
		if failure != nil {
			return nil, failure
		}
		if warned {
			slog.Info("slow relay pipeline slot finished", "session_id", sessionID, "operation", slot.operation, "request_id", slot.id, "elapsed_seconds", time.Since(started).Seconds())
		}
		if got.err != nil {
			return nil, got.err
		}
		if !got.ok {
			return nil, RelayTransportDeadDuringExchange("relay proxy disconnected during pipeline "+slot.operation, ExchangeKindCall)
		}
		payload, err := DecodeRelayResponse(got.line, slot.id, protocolVersion)
		var rejected *RelayRejected
		if err != nil && !errors.As(err, &rejected) {
			return nil, fmt.Errorf("invalid relay pipeline response: %s", err.Error())
		}
		if core.HasLiveSyncProgress(ctx) {
			// A final sync can require multiple pages of projection catch-up.
			_ = core.LiveSyncProgress(ctx)
		}
		replies = append(replies, RelayReply{
			Result: async.Result[core.RelayResponsePayload]{Value: payload, Err: err},
			sentMs: sentMs, receivedMs: got.receivedMs,
		})
	}
	if writing != nil {
		select {
		case err := <-writing:
			if err != nil {
				return nil, err
			}
		case <-ctx.Done():
			return nil, fmt.Errorf("relay pipeline cancelled: %w", ctx.Err())
		}
	}
	return replies, nil
}

func (c *RelayClient) Call(ctx context.Context, request core.RelayRequest) (core.RelayResponsePayload, error) {
	// Memory RPCs include filesystem work and worker-side queueing. Neither
	// has a measured deadline. The three bulk sync requests have an
	// inactivity bound in exchange instead of a total deadline.
	// An in-place reload is answered only after the
	// replacement harness opens its session, which first launches take
	// minutes on a remote target (a 15 s deadline abandoned a reload the
	// worker then committed). The worker owns that expiry
	// (`NATIVE_SESSION_STARTUP_TIMEOUT`) and reports its failure or exits,
	// which ends the wait. RequestQuiesce can drain an admitted mutation
	// while its cut stays valid; CallUntil or transport EOF ends that wait.
	var timeout *time.Duration
	switch request := request.(type) {
	case core.RelayRequestWorkerLogReports:
		// A page moves up to a frame at the link's speed, like a sync range
		// read; the reporting task's cancellation ends its wait. An
		// acknowledgement is small and keeps the request deadline.
		if len(request.Acknowledge) > 0 {
			own := c.requestTimeout
			timeout = &own
		}
	case core.RelayRequestRestartHarnessInPlace,
		core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync,
		core.RelayRequestReadSyncRange, core.RelayRequestReleaseSync,
		core.RelayRequestRequestQuiesce,
		core.RelayRequestProjectMemoryTransfer,
		core.RelayRequestProjectMemorySnapshot,
		core.RelayRequestInstallProjectMemorySnapshot,
		core.RelayRequestReplaceProjectMemoryTree,
		core.RelayRequestBeginLiveBaseline:
	case core.RelayRequestStatus,
		core.RelayRequestHistoryRequests,
		core.RelayRequestPollSubagentQueue,
		core.RelayRequestSubagentRequests,
		core.RelayRequestCompleteSubagentRequest,
		core.RelayRequestSetSubagentAdmission,
		core.RelayRequestClaimSubagentRequests:
		observation := relayObservationTimeout
		timeout = &observation
	default:
		own := c.requestTimeout
		timeout = &own
	}
	return c.callWithDeadline(ctx, request, timeout)
}

// CallUntil runs call unless interrupted closes first, for a request the
// caller must be able to leave while the worker is still answering it.
//
// Leaving an exchange abandons the connection, as a timeout does: the worker
// may still send the reply, and it would be read as the next call's response.
// Later calls on this client fail with that cause, so the caller reconnects
// deliberately. The request itself is not cancelled; whatever the worker
// already did stays durable on its side. completed is false when interrupted.
func CallUntil[T any](ctx context.Context, c *RelayClient, interrupted <-chan struct{}, call func(ctx context.Context, c *RelayClient) (T, error)) (value T, completed bool, err error) {
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var fired atomic.Bool
	stop := make(chan struct{})
	var watcher sync.WaitGroup
	watcher.Add(1)
	go func() {
		defer watcher.Done()
		select {
		case <-interrupted:
			fired.Store(true)
			cancel()
		case <-stop:
		}
	}()
	value, err = call(callCtx, c)
	close(stop)
	watcher.Wait()
	if fired.Load() && err != nil && callCtx.Err() != nil && ctx.Err() == nil {
		c.abandoned = relayAbandoned("relay connection abandoned after its operation was interrupted while a request was in flight")
		var zero T
		return zero, false, nil
	}
	if err != nil {
		var zero T
		return zero, true, err
	}
	return value, true, nil
}

func (c *RelayClient) CallWithTimeout(ctx context.Context, request core.RelayRequest, timeout time.Duration) (core.RelayResponsePayload, error) {
	return c.callWithDeadline(ctx, request, &timeout)
}

// callWithDeadline is Call with an optional deadline; nil means no deadline.
func (c *RelayClient) callWithDeadline(ctx context.Context, request core.RelayRequest, timeout *time.Duration) (core.RelayResponsePayload, error) {
	operation := core.RelayRequestMethodName(request)
	if !core.RelayRequestSupportedAt(request, c.protocolVersion) {
		// An older worker cannot decode this request. It is refused here,
		// with the same code the worker would use, and the worker is replaced
		// with the current build once the session is quiet.
		return nil, &RelayRejected{Err: core.NewRelayProtocolError(
			core.RelayErrorCodeIncompatibleProtocol,
			fmt.Sprintf("%s requires relay protocol %d; this session's worker speaks protocol %d and is replaced with the current worker when the session is idle",
				operation, core.RelayRequestMinimumProtocol(request), c.protocolVersion),
			false,
			nil,
		)}
	}
	requestID := c.requestID()
	envelope := core.RelayRequestEnvelope{
		RequestID:       requestID,
		ProtocolVersion: c.protocolVersion,
		Request:         request,
	}
	// Check the encoded envelope, including JSON escaping and relay
	// metadata. Older stored answers can also exceed the relay's
	// documented limit.
	if complete, isComplete := envelope.Request.(core.RelayRequestCompleteSubagentRequest); isComplete {
		encoded, err := core.SerdeJSON(envelope)
		if err != nil {
			return nil, err
		}
		if len(encoded) > core.MaxFrameBytes {
			complete.Result.IsError = true
			complete.Result.Message = "The tool completed, but its answer exceeded the relay frame limit. The operation may have taken effect; inspect its state before retrying."
			envelope.Request = complete
		}
	}
	if timeout != nil {
		defer enterActorControlWait(ctx)()
	}
	payload, err := c.exchange(ctx, &envelope, operation, timeout, ExchangeKindCall)
	if err != nil {
		logRelayClientFailure(c, operation, requestID, err)
	}
	return payload, err
}

func (c *RelayClient) callHello(ctx context.Context, request core.RelayRequest) (core.RelayResponsePayload, error) {
	operation := core.RelayRequestMethodName(request)
	requestID := c.requestID()
	envelope := core.RelayRequestEnvelope{
		RequestID:       requestID,
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         request,
	}
	// Not logged here: a proxy the SSH server turned away also fails hello,
	// and only the connect that classifies it knows which it was.
	return c.exchange(ctx, &envelope, operation, nil, ExchangeKindHandshake)
}

// Allow the existing review capture budget between observable steps of
// PrepareSync. Git diff, write-tree, pack delta search and OpenCode VACUUM
// can be silent for longer than the worker observation window. Progress
// frames renew the budget across files, repositories and pack writes.
func syncIdleWindow(request core.RelayRequest, protocol uint32) time.Duration {
	switch request.(type) {
	case core.RelayRequestPrepareSync:
		return reviewCaptureTimeout
	case core.RelayRequestReadSyncRange, core.RelayRequestReleaseSync:
		// Legacy workers send no progress frames during staging cleanup.
		if protocol < core.RelayLiveSyncProgressProtocol {
			return reviewCaptureTimeout
		}
		return relayObservationTimeout
	default:
		return 0
	}
}

type relayExchangeOutcome struct {
	payload core.RelayResponsePayload
	err     error
}

// exchange writes one request frame and reads the reply that belongs to it.
//
// The connection is strictly sequential, so giving up on a reply does not
// cancel it: the relay may still answer, and that answer would be read as the
// next call's response. Timeouts therefore abandon the connection rather than
// the single call. Every later call fails immediately with the true cause, so
// callers reconnect deliberately instead of chasing a mismatched response ID.
// This matters most where a short bookkeeping deadline and a long compaction
// deadline share one connection.
//
// Close interrupts the exchange goroutine by closing its pipes. Bulk sync
// does this immediately so the worker can reclaim its staging permit.
func (c *RelayClient) exchange(ctx context.Context, envelope *core.RelayRequestEnvelope, operation string, timeout *time.Duration, kind ExchangeKind) (core.RelayResponsePayload, error) {
	if c.abandoned != nil {
		return nil, errors.New(*c.abandoned)
	}
	frame, err := core.SerdeJSON(envelope)
	if err != nil {
		return nil, err
	}
	if len(frame) > core.MaxFrameBytes {
		return nil, fmt.Errorf("relay %s request frame is too large", operation)
	}
	frame = append(frame, '\n')
	sessionID := c.sessionID
	version := c.relayVersion
	started := time.Now()
	progress := c.adoptionWaitProgress
	input, output := c.input, c.output
	if input == nil {
		return nil, errors.New("relay proxy stdin is closed")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("relay %s cancelled: %w", operation, err)
	}
	idle := syncIdleWindow(envelope.Request, envelope.ProtocolVersion)
	var expired <-chan time.Time
	var timer *time.Timer
	var activity chan bool
	var done chan struct{}
	var moved func()
	var flushed func()
	if timeout != nil || idle != 0 {
		window := idle
		if timeout != nil {
			window = *timeout
		}
		timer = time.NewTimer(window)
		defer timer.Stop()
		expired = timer.C
		if timeout == nil {
			// Keep the timer and the decision to probe on the same goroutine.
			// The pipe goroutine can finish after cancellation.
			activity = make(chan bool)
			done = make(chan struct{})
			report := func(waiting bool) {
				select {
				case activity <- waiting:
				case <-done:
				}
			}
			moved = func() { report(false) }
			if envelope.ProtocolVersion < core.RelayLiveSyncProgressProtocol && c.dialObservation != nil {
				flushed = func() { report(true) }
			}
		}
	}
	outcome := make(chan relayExchangeOutcome, 1)
	c.inflight.Add(1)
	go func() {
		defer c.inflight.Done()
		payload, err := runExchange(ctx, input, output, frame, envelope, operation, timeout, kind, sessionID, version, started, progress, moved, flushed)
		outcome <- relayExchangeOutcome{payload: payload, err: err}
	}()
	defer func() {
		slog.Debug("relay exchange completed", "target", "mj_controller::latency", "session_id", sessionID, "operation", operation,
			"request_id", envelope.RequestID, "elapsed_ms", float64(time.Since(started))/float64(time.Millisecond))
	}()
	var observer legacySyncObserver
	defer observer.close()
	waiting := false

	for {
		select {
		case waiting = <-activity:
			// After flush only the first response byte can end the silent phase.
			if !waiting && observer.result != nil {
				observer.cancel()
			}
			timer.Reset(idle)
			_ = core.LiveSyncProgress(ctx)
			continue
		case probeErr := <-observer.result:
			observer.result = nil
			if !waiting {
				continue
			}
			if probeErr == nil {
				timer.Reset(idle)
				_ = core.LiveSyncProgress(ctx)
				continue
			}
			err = fmt.Errorf("relay %s worker observation failed: %w", operation, probeErr)
		case result := <-outcome:
			var rejected *RelayRejected
			if result.err == nil || errors.As(result.err, &rejected) || (idle == 0 && !errors.Is(result.err, errUnexpectedSyncProgress)) {
				return result.payload, result.err
			}
			err = result.err
		case <-expired:
			if waiting {
				observer.start(ctx, c.dialObservation)
				continue
			}
			if timeout == nil {
				err = fmt.Errorf("relay %s made no progress for %s seconds", operation, relaySeconds(idle))
			} else {
				slog.Warn("relay operation timed out; abandoning its sequential connection", "session_id", sessionID, "operation", operation, "timeout_seconds", relaySeconds(*timeout))
				err = fmt.Errorf("relay %s timed out after %s seconds", operation, relaySeconds(*timeout))
			}
		case <-ctx.Done():
			err = fmt.Errorf("relay %s cancelled: %w", operation, ctx.Err())
		}
		break
	}
	c.abandoned = relayAbandoned("relay connection abandoned after " + strings.TrimPrefix(err.Error(), "relay "))
	if done != nil {
		// Release a concurrent progress report before closePipes joins the reader.
		close(done)
	}
	if idle != 0 {
		c.closePipes()
	}
	return nil, err
}

var errUnexpectedSyncProgress = errors.New("unexpected live sync progress")

// runExchange is the body of an exchange: write the frame, then read frames
// until the reply that belongs to the request.
func runExchange(ctx context.Context, input io.Writer, output *bufio.Reader, frame []byte, envelope *core.RelayRequestEnvelope, operation string, timeout *time.Duration, kind ExchangeKind, sessionID string, version string, started time.Time, progress *async.WatchSender[AdoptionWait], moved, flushed func()) (core.RelayResponsePayload, error) {
	warningAfter, hasWarning := slowOperationWarningAfter(envelope.Request)
	action, hasAction := transferAction(envelope.Request)
	// PrepareSync can send an entire inventory. Observe writes in chunks
	// as well as reads, without changing the JSON-lines framing.
	for len(frame) > 0 {
		size := len(frame)
		if moved != nil {
			size = min(size, 32<<10) // io.Copy's buffer size
		}
		n, err := input.Write(frame[:size])
		if err == nil && n != size {
			err = io.ErrShortWrite
		}
		if err != nil {
			return nil, fmt.Errorf("write relay %s request: %w", operation, RelayTransportDeadFromIO(err, kind))
		}
		frame = frame[n:]
		if moved != nil {
			moved()
		}
	}
	if flusher, ok := input.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil {
			return nil, fmt.Errorf("flush relay %s request: %w", operation, RelayTransportDeadFromIO(err, kind))
		}
	}
	if flushed != nil {
		flushed()
	}
	var lastProgress uint64
	for {
		warned := make(chan struct{})
		var timer *time.Timer
		if hasWarning {
			warning := relayWarningAttributes(sessionID, operation, envelope.RequestID, action, hasAction, warningAfter, timeout)
			timer = time.AfterFunc(warningAfter, func() {
				defer close(warned)
				slog.Info("relay operation is still waiting for its response", warning...)
			})
		}
		line, ok, err := readRelayFrame(ctx, output, core.MaxFrameBytes, kind, moved)
		if timer != nil && !timer.Stop() {
			<-warned
			// The warning above says an operation is slow; this says for how
			// long, so a stall can be sized per target.
			finished := []any{"session_id", sessionID, "operation", operation, "request_id", envelope.RequestID}
			if hasAction {
				finished = append(finished, "action", action)
			}
			finished = append(finished, "elapsed_seconds", time.Since(started).Seconds(), "answered", err == nil)
			slog.Info("slow relay operation finished", finished...)
		}
		if err != nil {
			return nil, fmt.Errorf("read relay %s response: %w", operation, err)
		}
		if !ok {
			return nil, RelayTransportDeadDuringExchange(fmt.Sprintf("relay proxy disconnected during %s", operation), kind)
		}
		if kind == ExchangeKindHandshake {
			return DecodeRelayHelloResponse(line, envelope.RequestID)
		}
		payload, err := DecodeRelayResponse(line, envelope.RequestID, envelope.ProtocolVersion)
		if err != nil {
			return nil, fmt.Errorf("relay %s could not perform %s: %w", version, operation, err)
		}
		if advance, ok := payload.(core.RelayResponsePayloadLiveSyncProgress); ok {
			if envelope.ProtocolVersion < core.RelayLiveSyncProgressProtocol || syncIdleWindow(envelope.Request, envelope.ProtocolVersion) == 0 {
				return nil, fmt.Errorf("%w during %s", errUnexpectedSyncProgress, operation)
			}
			if advance.Sequence <= lastProgress {
				return nil, fmt.Errorf("non-advancing live sync progress during %s", operation)
			}
			lastProgress = advance.Sequence
			continue
		}
		if _, begin := envelope.Request.(core.RelayRequestBeginLiveBaseline); begin {
			if waiting, isWaiting := payload.(core.RelayResponsePayloadLiveBaselineWaiting); isWaiting {
				if progress != nil {
					blockers := waiting.Words
					if len(blockers) != len(waiting.Blockers) {
						// Older workers send only the English blockers.
						blockers = make([]l10n.Message, len(waiting.Blockers))
						for i, b := range waiting.Blockers {
							blockers[i] = l10n.Msg("%s", b)
						}
					}
					progress.SendReplace(AdoptionWait{Blockers: blockers, WorkerIdle: true})
				}
				continue
			}
		}
		return payload, nil
	}
}

func relayWarningAttributes(sessionID string, operation string, requestID string, action string, hasAction bool, warningAfter time.Duration, timeout *time.Duration) []any {
	attributes := []any{"session_id", sessionID, "operation", operation, "request_id", requestID}
	if hasAction {
		attributes = append(attributes, "action", action)
	}
	attributes = append(attributes, "warning_after_seconds", warningAfter.Seconds())
	if timeout != nil {
		attributes = append(attributes, "timeout_seconds", timeout.Seconds())
	}
	return attributes
}

func (c *RelayClient) requestIDFor(sequence uint64) string {
	return fmt.Sprintf("relay-%016x-%d", c.connectionNonce, sequence)
}

func (c *RelayClient) requestID() string {
	id := c.requestIDFor(c.nextRequest)
	c.nextRequest++
	return id
}

func isPipelineableRead(request core.RelayRequest) bool {
	switch request.(type) {
	case core.RelayRequestStatus,
		core.RelayRequestAttach,
		core.RelayRequestHistoryRequests,
		core.RelayRequestGuardianRequests,
		core.RelayRequestCpuUsage,
		core.RelayRequestCredentialState,
		core.RelayRequestSkillsState,
		core.RelayRequestGithubTokenState,
		core.RelayRequestSlopcopLoginState,
		core.RelayRequestAwsCredentialsScope,
		core.RelayRequestAwsCredentialsState,
		core.RelayRequestAttachmentPresent,
		core.RelayRequestFileAttachmentPresent:
		return true
	default:
		return false
	}
}
