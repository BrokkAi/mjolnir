// Port of mj-session-runtime/src/worker_client/exchange.rs.

package sessionruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	case core.RelayRequestPrepareSync, core.RelayRequestReadSyncRange, core.RelayRequestReleaseSync:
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

// relayFrameRead is one frame, or why there is none.
type relayFrameRead struct {
	line string
	ok   bool
	err  error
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
func (c *RelayClient) CallMany(ctx context.Context, requests []core.RelayRequest) ([]async.Result[core.RelayResponsePayload], error) {
	if len(requests) == 0 {
		return []async.Result[core.RelayResponsePayload]{}, nil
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
	sessionID := c.sessionID
	protocolVersion := c.protocolVersion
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
			reads <- relayFrameRead{line: line, ok: ok, err: err}
			if err != nil || !ok {
				return
			}
		}
	}()
	replies, err := collectPipelineReplies(ctx, slots, sessionID, protocolVersion, reads, written)
	if err != nil {
		c.abandoned = relayAbandoned("relay connection abandoned after pipeline failure: " + err.Error())
		return nil, err
	}
	return replies, nil
}

func relayAbandoned(reason string) *string { return &reason }

// collectPipelineReplies is the read half of CallMany: one reply per slot, in
// order, each within its own budget.
func collectPipelineReplies(ctx context.Context, slots []relayPipelineSlot, sessionID string, protocolVersion uint32, reads <-chan relayFrameRead, written <-chan error) ([]async.Result[core.RelayResponsePayload], error) {
	replies := make([]async.Result[core.RelayResponsePayload], 0, len(slots))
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
				slog.Warn("relay pipeline slot is still waiting for its response", "session_id", sessionID, "operation", slot.operation, "request_id", slot.id)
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
			slog.Warn("slow relay pipeline slot finished", "session_id", sessionID, "operation", slot.operation, "request_id", slot.id, "elapsed_seconds", time.Since(started).Seconds())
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
		replies = append(replies, async.Result[core.RelayResponsePayload]{Value: payload, Err: err})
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
	// has a measured deadline. An in-place reload is answered only after the
	// replacement harness opens its session, which first launches take
	// minutes on a remote target (a 15 s deadline abandoned a reload the
	// worker then committed). The worker owns that expiry
	// (`NATIVE_SESSION_STARTUP_TIMEOUT`) and reports its failure or exits,
	// which ends the wait. RequestQuiesce can drain an admitted mutation
	// while its cut stays valid; CallUntil or transport EOF ends that wait.
	var timeout *time.Duration
	switch request.(type) {
	case core.RelayRequestRestartHarnessInPlace,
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
	return c.callWithDeadlineMode(ctx, request, timeout, liveSyncWindow(request, c.protocolVersion))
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

// liveSyncWindow is whether request is bounded by inactivity rather than
// by a fixed deadline: a live-sync bulk call to a protocol-117 worker.
func liveSyncWindow(request core.RelayRequest, version uint32) bool {
	return version >= core.RelayLiveSyncProgressProtocol && isLiveSyncBulk(request)
}

func isLiveSyncBulk(request core.RelayRequest) bool {
	switch request.(type) {
	case core.RelayRequestPrepareSync, core.RelayRequestReadSyncRange, core.RelayRequestReleaseSync:
		return true
	default:
		return false
	}
}

// callWithDeadline is Call with an optional deadline; nil means no deadline.
func (c *RelayClient) callWithDeadline(ctx context.Context, request core.RelayRequest, timeout *time.Duration) (core.RelayResponsePayload, error) {
	return c.callWithDeadlineMode(ctx, request, timeout, false)
}

func (c *RelayClient) callWithDeadlineMode(ctx context.Context, request core.RelayRequest, timeout *time.Duration, inactivity bool) (core.RelayResponsePayload, error) {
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
	line, err := c.exchange(ctx, &envelope, operation, timeout, ExchangeKindCall, inactivity)
	if err != nil {
		logRelayClientFailure(c, operation, requestID, err)
		return nil, err
	}
	payload, err := DecodeRelayResponse(line, requestID, c.protocolVersion)
	if err != nil {
		err = fmt.Errorf("relay %s could not perform %s: %w", c.relayVersion, operation, err)
		logRelayClientFailure(c, operation, requestID, err)
		return nil, err
	}
	return payload, nil
}

func (c *RelayClient) callHello(ctx context.Context, request core.RelayRequest, timeout time.Duration) (core.RelayResponsePayload, error) {
	operation := core.RelayRequestMethodName(request)
	requestID := c.requestID()
	envelope := core.RelayRequestEnvelope{
		RequestID:       requestID,
		ProtocolVersion: core.RelayProtocolVersion,
		Request:         request,
	}
	// Not logged here: a proxy the SSH server turned away also fails hello,
	// and only the connect that classifies it knows which it was.
	line, err := c.exchange(ctx, &envelope, operation, &timeout, ExchangeKindHandshake, false)
	if err != nil {
		return nil, err
	}
	return DecodeRelayHelloResponse(line, requestID)
}

// relayExchangeOutcome is what an exchange's goroutine ends with.
type relayExchangeOutcome struct {
	line string
	err  error
}

// exchange writes one request frame and reads the reply that belongs to it.
//
// The connection is strictly sequential, so giving up on a reply does not
// cancel it: the relay may still answer, and that answer would be read as the
// next call's response. Timeouts therefore abandon the connection rather than
// the single call. Every later call fails immediately with the true cause, so
// callers reconnect deliberately instead of chasing a mismatched response ID.
// This matters most where a short bookkeeping deadline and a long compaction
// deadline share one connection. A nil timeout is the client's own.
//
// The exchange runs on a goroutine of its own, which a timeout or a
// cancelled ctx leaves running, as Rust leaves the abandoned reply in
// flight; Close closes the pipes, which ends it. That goroutine touches only
// the pipes.
func (c *RelayClient) exchange(ctx context.Context, envelope *core.RelayRequestEnvelope, operation string, timeout *time.Duration, kind ExchangeKind, inactivity bool) (string, error) {
	if c.abandoned != nil {
		return "", errors.New(*c.abandoned)
	}
	frame, err := core.SerdeJSON(envelope)
	if err != nil {
		return "", err
	}
	if len(frame) > core.MaxFrameBytes {
		return "", fmt.Errorf("relay %s request frame is too large", operation)
	}
	frame = append(frame, '\n')
	sessionID := c.sessionID
	warningAfter, hasWarning := slowOperationWarningAfter(envelope.Request)
	action, hasAction := transferAction(envelope.Request)
	started := time.Now()
	progress := c.adoptionWaitProgress
	input, output := c.input, c.output
	if input == nil {
		return "", errors.New("relay proxy stdin is closed")
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("relay %s cancelled: %w", operation, err)
	}
	// An inactivity-bounded call restarts its window on validated progress
	// frames, and on reply bytes up to the reply size the worker announced
	// in its last progress frame: moving one large reply over a slow
	// transport is progress, bytes beyond it are not.
	validated := make(chan struct{}, 1)
	var progressBytes, replyBudget atomic.Uint64
	var replyBytes <-chan struct{}
	var readBefore uint64
	if inactivity && c.readActivity != nil {
		select {
		case <-c.readActivity.signal:
		default:
		}
		readBefore, replyBytes = c.readActivity.received.Load(), c.readActivity.signal
	}
	outcome := make(chan relayExchangeOutcome, 1)
	c.inflight.Add(1)
	go func() {
		defer c.inflight.Done()
		line, err := runExchange(ctx, input, output, frame, envelope, operation, timeout, kind, sessionID, warningAfter, hasWarning, action, hasAction, started, progress, validated, &progressBytes, &replyBudget)
		outcome <- relayExchangeOutcome{line: line, err: err}
	}()
	var expired <-chan time.Time
	var timer *time.Timer
	if timeout != nil {
		timer = time.NewTimer(*timeout)
		defer timer.Stop()
		expired = timer.C
	}
	var result relayExchangeOutcome
	var progressed <-chan struct{}
	if inactivity {
		progressed = validated
	}
	for {
		select {
		case <-progressed:
			// relayRPCTimeout is the default 15-second inactivity window.
			timer.Reset(*timeout)
		case <-replyBytes:
			// Progress frames are exempt from the reply's budget.
			moved := c.readActivity.received.Load() - readBefore
			if exempt := progressBytes.Load(); moved > exempt {
				moved -= exempt
			} else {
				moved = 0
			}
			if budget := replyBudget.Load(); budget > 0 && moved <= budget {
				timer.Reset(*timeout)
			}

		case result = <-outcome:
			slog.Debug("relay exchange completed", "target", "mj_controller::latency", "session_id", sessionID, "operation", operation,
				"request_id", envelope.RequestID, "elapsed_ms", float64(time.Since(started))/float64(time.Millisecond))
			if result.err != nil {
				var protocolErr *relayProgressError
				if errors.As(result.err, &protocolErr) {
					c.abandoned = relayAbandoned("relay connection abandoned after protocol error: " + result.err.Error())
				}
			}
			return result.line, result.err
		case <-expired:
			if inactivity {
				reason := fmt.Sprintf("relay %s made no progress for %s seconds", operation, relaySeconds(*timeout))
				slog.Warn("relay live sync made no progress; abandoning its sequential connection", "session_id", sessionID, "operation", operation,
					"window_seconds", relaySeconds(*timeout), "elapsed_seconds", time.Since(started).Seconds())
				c.abandoned = relayAbandoned("relay connection abandoned: " + reason)
				// The worker learns of the abandonment from EOF and then stops
				// the staging and releases its sync permit, so the pipes close
				// now rather than when the owner closes the client.
				c.closePipes()
				return "", errors.New(reason)
			}
			slog.Debug("relay exchange completed", "target", "mj_controller::latency", "session_id", sessionID, "operation", operation,
				"request_id", envelope.RequestID, "elapsed_ms", float64(time.Since(started))/float64(time.Millisecond))
			slog.Warn("relay operation timed out; abandoning its sequential connection", "session_id", sessionID, "operation", operation, "timeout_seconds", relaySeconds(*timeout))
			c.abandoned = relayAbandoned(fmt.Sprintf("relay connection abandoned after %s timed out after %s seconds", operation, relaySeconds(*timeout)))
			return "", fmt.Errorf("relay %s timed out after %s seconds", operation, relaySeconds(*timeout))
		case <-ctx.Done():
			slog.Debug("relay exchange completed", "target", "mj_controller::latency", "session_id", sessionID, "operation", operation,
				"request_id", envelope.RequestID, "elapsed_ms", float64(time.Since(started))/float64(time.Millisecond))
			// The request may be in flight: its reply would be read as the next
			// call's response, so the connection is abandoned as for a timeout.
			c.abandoned = relayAbandoned(fmt.Sprintf("relay connection abandoned after %s was cancelled", operation))
			if inactivity {
				// As for a stall: a cancelled live sync frees the worker now.
				c.closePipes()
			}
			return "", fmt.Errorf("relay %s cancelled: %w", operation, ctx.Err())
		}
	}
}

// relayRequestWriteChunk is PIPE_BUF on Linux (4096, pipe(7)), the unit in
// which a pipe accepts a write atomically.
const relayRequestWriteChunk = 4096

// mayCarryLiveSyncProgress is whether a worker may answer request with
// live_sync_progress frames before its reply (protocol 117).
func mayCarryLiveSyncProgress(request core.RelayRequest) bool {
	switch request.(type) {
	case core.RelayRequestPrepareSync, core.RelayRequestReadSyncRange:
		return true
	default:
		return false
	}
}

type relayProgressError struct{ message string }

func (e *relayProgressError) Error() string { return e.message }

// runExchange is the body of an exchange: write the frame, then read frames
// until the reply that belongs to the request.
func runExchange(ctx context.Context, input io.Writer, output *bufio.Reader, frame []byte, envelope *core.RelayRequestEnvelope, operation string, timeout *time.Duration, kind ExchangeKind, sessionID string, warningAfter time.Duration, hasWarning bool, action string, hasAction bool, started time.Time, progress *async.WatchSender[*[]string], validated chan<- struct{}, progressBytes *atomic.Uint64, replyBudget *atomic.Uint64) (string, error) {
	// The request goes out in PIPE_BUF-sized pieces, each a sign of
	// progress: a PrepareSync can carry megabytes of known page hashes, and
	// on a slow link uploading them is the work an inactivity-bounded call
	// is doing. A piece this small returns as soon as the proxy has drained
	// that much of a full pipe.
	for written := 0; written < len(frame); {
		end := min(written+relayRequestWriteChunk, len(frame))
		if _, err := input.Write(frame[written:end]); err != nil {
			return "", fmt.Errorf("write relay %s request: %w", operation, RelayTransportDeadFromIO(err, kind))
		}
		written = end
		select {
		case validated <- struct{}{}:
		default:
		}
	}
	if flusher, ok := input.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil {
			return "", fmt.Errorf("flush relay %s request: %w", operation, RelayTransportDeadFromIO(err, kind))
		}
	}
	var lastStep uint64
	var seenStep bool
	for {
		warned := make(chan struct{})
		var timer *time.Timer
		if hasWarning {
			warning := relayWarningAttributes(sessionID, operation, envelope.RequestID, action, hasAction, warningAfter, timeout)
			timer = time.AfterFunc(warningAfter, func() {
				defer close(warned)
				slog.Warn("relay operation is still waiting for its response", warning...)
			})
		}
		line, ok, err := ReadBoundedFrame(ctx, output, kind)
		if timer != nil && !timer.Stop() {
			<-warned
			// The warning above says an operation is slow; this says for how
			// long, so a stall can be sized per target.
			finished := []any{"session_id", sessionID, "operation", operation, "request_id", envelope.RequestID}
			if hasAction {
				finished = append(finished, "action", action)
			}
			finished = append(finished, "elapsed_seconds", time.Since(started).Seconds(), "answered", err == nil)
			slog.Warn("slow relay operation finished", finished...)
		}
		if err != nil {
			return "", fmt.Errorf("read relay %s response: %w", operation, err)
		}
		if !ok {
			return "", RelayTransportDeadDuringExchange(fmt.Sprintf("relay proxy disconnected during %s", operation), kind)
		}
		// Only live-sync replies are inspected for progress frames, so every
		// other reply is decoded once, by the caller. ReleaseSync is inspected
		// only to refuse a progress frame; its reply is small.
		var response core.RelayResponseEnvelope
		if isLiveSyncBulk(envelope.Request) && json.Unmarshal([]byte(line), &response) == nil {
			if body, ok := response.Body.(core.RelayResponseBodyOk); ok {
				if p, ok := body.Payload.(core.RelayResponsePayloadLiveSyncProgress); ok {
					valid := envelope.ProtocolVersion >= core.RelayLiveSyncProgressProtocol && mayCarryLiveSyncProgress(envelope.Request)
					// The reply-size announcement is the last progress frame.
					if !valid || response.RequestID != envelope.RequestID || response.ProtocolVersion != envelope.ProtocolVersion || (seenStep && p.Step <= lastStep) || replyBudget.Load() > 0 {
						return "", &relayProgressError{"invalid relay live_sync_progress frame"}
					}
					lastStep, seenStep = p.Step, true
					// The frame and its newline are not the reply's bytes.
					progressBytes.Add(uint64(len(line)) + 1)
					if p.ReplyBytes > 0 {
						replyBudget.Store(p.ReplyBytes)
					}
					select {
					case validated <- struct{}{}:
					default:
					}
					continue
				}
			}
		}
		if _, begin := envelope.Request.(core.RelayRequestBeginLiveBaseline); begin {
			payload, err := DecodeRelayResponse(line, envelope.RequestID, envelope.ProtocolVersion)
			if err != nil {
				return "", err
			}
			if waiting, isWaiting := payload.(core.RelayResponsePayloadLiveBaselineWaiting); isWaiting {
				if progress != nil {
					blockers := waiting.Blockers
					progress.SendReplace(&blockers)
				}
				continue
			}
		}
		return line, nil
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
