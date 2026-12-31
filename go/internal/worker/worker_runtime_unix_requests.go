// Port of mj-worker/src/worker_runtime/unix/requests.rs.
//
// Relay requests answered on the connection: durable relay requests, review
// capture, elicitation answers, background-task stops, credentials, skills
// and project memory, and the framing of every response.

package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// liveSyncResponse answers PrepareSync, ReadSyncRange and ReleaseSync, the
// requests of a bulk connection's live checkpoint sync. The connection owns
// the one prepared sync (active) until it releases it or disconnects. The
// worker fields and their ordinal are captured under the relay lock; staging
// and range reads run off it.
//
// The blocking task exclusively borrows active until it is joined, including
// on disconnect. The connection remains the only writer.
func liveSyncResponse(ctx context.Context, relay *RelayCell, envelope core.RelayRequestEnvelope, active **preparedSync, frames <-chan connectionFrame, stream net.Conn, sessionID string) (core.RelayResponseEnvelope, *connectionFrame) {
	response := core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion}
	response.Body = RelayReadValue(relay, func(observer *DurableRelay) core.RelayResponseBody {
		return observer.envelopeRejection(&envelope)
	})
	if response.Body != nil {
		return response, nil
	}
	payload, interrupted, err := runLiveSync(ctx, response, frames, stream, sessionID, core.RelayRequestMethodName(envelope.Request), func(ctx context.Context) (core.RelayResponsePayload, error) {
		switch request := envelope.Request.(type) {
		case core.RelayRequestPrepareSync:
			return prepareLiveSyncRequest(ctx, relay, request, active)
		case core.RelayRequestReadSyncRange:
			if *active == nil {
				return nil, errors.New("unknown prepare id")
			}
			return readLiveSync(ctx, *active, request.PrepareID, request.File, request.Offset, request.Len)
		case core.RelayRequestReleaseSync:
			if *active == nil {
				return nil, errors.New("unknown prepare id")
			}
			// The permit stays until the removal finishes. A cancelled or
			// failed release keeps the sync for the connection's deferred drop.
			payload, err := releaseLiveSync(ctx, *active, request.PrepareID)
			if err == nil {
				(*active).permit.release()
				*active = nil
			}
			return payload, err
		case core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestWorkerLogReports, core.RelayRequestCrashReports, core.RelayRequestAbortLiveBaseline, core.RelayRequestRetireFinishedKeys, core.RelayRequestListPinnedFinishedKeys, core.RelayRequestAckMailbox, core.RelayRequestAckRetiredLogin, core.RelayRequestAcknowledge, core.RelayRequestAntigravityStop, core.RelayRequestAttach, core.RelayRequestAttachmentPresent, core.RelayRequestAwsCredentialsScope, core.RelayRequestAwsCredentialsState, core.RelayRequestBeginLiveBaseline, core.RelayRequestClaimSubagentRequests, core.RelayRequestCommandRetentionStatus, core.RelayRequestCompleteGuardianRequest, core.RelayRequestCompleteHistoryRequest, core.RelayRequestCompleteSubagentRequest, core.RelayRequestCpuUsage, core.RelayRequestCredentialState, core.RelayRequestDiscardHeldMoveCommands, core.RelayRequestDrainMailbox, core.RelayRequestFileAttachmentPresent, core.RelayRequestGithubTokenState, core.RelayRequestGuardianRequests, core.RelayRequestHello, core.RelayRequestHistoryQuery, core.RelayRequestHistoryRequests, core.RelayRequestHoldInPlaceMoveDispatch, core.RelayRequestInstallAttachment, core.RelayRequestInstallAwsCredentials, core.RelayRequestInstallCredentials, core.RelayRequestInstallFileAttachment, core.RelayRequestInstallGithubToken, core.RelayRequestInstallProjectMemorySnapshot, core.RelayRequestInstallPromptContext, core.RelayRequestInstallSkills, core.RelayRequestInstallSlopcopLogin, core.RelayRequestPollSubagentQueue, core.RelayRequestProjectMemorySnapshot, core.RelayRequestProjectMemoryTransfer, core.RelayRequestReadAttachment, core.RelayRequestReadCheckpointMailbox, core.RelayRequestReadCheckpointMailboxPage, core.RelayRequestReadCheckpointNativeUse, core.RelayRequestReadCheckpointQuotaInput, core.RelayRequestReadCredentials, core.RelayRequestReadFileAttachment, core.RelayRequestReadLiveBaselinePage, core.RelayRequestReadPendingElicitation, core.RelayRequestReadQueuedCommand, core.RelayRequestReadRetiredLogins, core.RelayRequestReleaseInPlaceMoveDispatch, core.RelayRequestRemoveAwsCredentials, core.RelayRequestRemoveGithubToken, core.RelayRequestRemoveSlopcopLogin, core.RelayRequestReplaceProjectMemoryTree, core.RelayRequestRequestQuiesce, core.RelayRequestReserveIdle, core.RelayRequestReserveSuspendIdle, core.RelayRequestRespondElicitation, core.RelayRequestRestartHarnessInPlace, core.RelayRequestReviewer, core.RelayRequestSessionTerminal, core.RelayRequestSetOperatorAway, core.RelayRequestSetSubagentAdmission, core.RelayRequestSkillsState, core.RelayRequestSlopcopLoginState, core.RelayRequestStatus, core.RelayRequestStopBackgroundTask, core.RelayRequestSubagentRequests, core.RelayRequestSubmit, core.RelayRequestSubmitFront, core.RelayRequestSubmitPeerMailbox, core.RelayRequestUpdateCommandRetention, core.RelayRequestWaitForChange:
			panic("a live sync response was asked for another request")
		}
		panic("unknown live sync request")
	})
	if err != nil {
		code := core.RelayErrorCodeInvalidRequest
		if _, prepare := envelope.Request.(core.RelayRequestPrepareSync); prepare {
			code = core.RelayErrorCodeInvalidState
		}
		response.Body = compactionError(code, err.Error())
	} else {
		response.Body = core.RelayResponseBodyOk{Payload: payload}
	}
	return response, interrupted
}

// runLiveSync runs work off the connection's loop and waits for it, however it
// ends. While it runs, a progress frame goes out every interval in which the
// work advanced. The write never waits for the peer: a full socket buffer
// ends the connection like any other write failure, so the frames channel
// still decides the disconnect.
func runLiveSync(ctx context.Context, response core.RelayResponseEnvelope, frames <-chan connectionFrame, stream net.Conn, sessionID, operation string, work func(context.Context) (core.RelayResponsePayload, error)) (core.RelayResponsePayload, *connectionFrame, error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// Genuine work increments completed; the ticker only reads it.
	var completed atomic.Uint64
	var tick <-chan time.Time
	if response.ProtocolVersion >= core.RelayLiveSyncProgressProtocol {
		ctx = core.WithLiveSyncProgress(ctx, func() { completed.Add(1) })
		ticker := time.NewTicker(core.LiveSyncProgressInterval)
		defer ticker.Stop()
		tick = ticker.C
	}
	type result struct {
		payload core.RelayResponsePayload
		err     error
	}
	task := core.SpawnBlocking(func() result {
		if err := ctx.Err(); err != nil {
			return result{err: err}
		}
		payload, err := work(ctx)
		return result{payload, err}
	})
	var interrupted *connectionFrame
	var sent uint64
waiting:
	for {
		select {
		case <-task.Done():
			break waiting
		case frame := <-frames:
			interrupted = &frame
			break waiting
		case <-ctx.Done():
			break waiting
		case <-tick:
			sequence := completed.Load()
			if sequence == sent {
				continue
			}
			progress := response
			progress.Body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadLiveSyncProgress{Sequence: sequence}}
			delivered, err := tryWriteLoggedResponse(stream, &progress, sessionID, operation)
			if err == nil && !delivered {
				err = fmt.Errorf("peer did not read %s progress", operation)
			}
			if err != nil {
				interrupted = &connectionFrame{err: err}
				break waiting
			}
			sent = sequence
		}
	}
	// Never detach staging or cleanup. A successful prepare racing a disconnect
	// is released by the connection's deferred drop once this join returns.
	stop()
	got, err := task.Join(context.Background())
	if err != nil {
		return nil, interrupted, err
	}
	return got.payload, interrupted, got.err
}

func prepareLiveSyncRequest(ctx context.Context, relay *RelayCell, request core.RelayRequestPrepareSync, active **preparedSync) (core.RelayResponsePayload, error) {
	if !relay.liveSync.TryLock() {
		return nil, errors.New("a live sync is already prepared")
	}
	permit := newLiveSyncPermit(&relay.liveSync)
	defer func() {
		if *active == nil {
			permit.release()
		}
	}()
	type capture struct {
		fields   core.SyncWorkerFields
		root     string
		nativeID *string
	}
	captured, err := RelayReadResult(relay, func(observer *DurableRelay) (capture, error) {
		fields, err := observer.liveSyncFields()
		if err != nil {
			return capture{}, err
		}
		return capture{fields, observer.Root(), observer.OperationalState().NativeSessionID}, nil
	})
	if err != nil {
		return nil, err
	}
	prepared, payload, err := prepareLiveSync(ctx, captured.root, request.Known, request.Repositories, request.ReportDirectories, captured.fields, captured.nativeID, permit)
	*active = prepared
	return payload, err
}

// isEmptyDrain is whether the request is a well-formed mailbox drain the
// published drain gate answers empty without the relay lock.
func isEmptyDrain(relay *RelayCell, envelope *core.RelayRequestEnvelope) bool {
	if envelope.ProtocolVersion != core.RelayProtocolVersion ||
		strings.TrimSpace(envelope.RequestID) == "" ||
		len(envelope.RequestID) > 256 {
		return false
	}
	if drain, ok := envelope.Request.(core.RelayRequestDrainMailbox); ok {
		return !drainNeedsLock(relay.publishedDrainGate(), drain.HookEvent, drain.ConversationID)
	}
	return false
}

// internalRelayError is the answer to a request that failed for a reason the
// controller cannot fix: retryable, with the whole error chain as its message.
func internalRelayError(err error) core.RelayProtocolError {
	return core.RelayProtocolError{
		Code:      core.RelayErrorCodeInternal,
		Message:   err.Error(),
		Retryable: true,
	}
}

// attachFailure is the protocol error an attach that failed is answered with:
// when the outbox is unreadable past its cursor, the Desynchronized refusal
// naming where to resume, which desynchronized builds, and an internal error
// otherwise or when that cannot be built.
func attachFailure(err error, envelope *core.RelayRequestEnvelope, desynchronized func(afterOrdinal uint64, afterDigest string, corrupt *unreadableRelayOutbox) (core.RelayProtocolError, error)) core.RelayProtocolError {
	var corrupt *unreadableRelayOutbox
	attach, isAttach := envelope.Request.(core.RelayRequestAttach)
	if !isAttach || !errors.As(err, &corrupt) {
		return internalRelayError(err)
	}
	refusal, refusalErr := desynchronized(attach.AfterOrdinal, attach.AfterDigest, corrupt)
	if refusalErr != nil {
		return internalRelayError(refusalErr)
	}
	return refusal
}

// handleRequestWithGate answers one relay request, keeping the relay's
// writer for exactly as long as the request needs it. emptyDrain says the
// drain gate already decided the request is a drain that answers empty; it is
// answered without the writer.
//
// Every request but attach is a bounded mutation of durable state and is
// served on the writer. Attach is not: the reply carries up to a
// core.RelayReplayByteBudget page of events, and a controller catching up
// over a long offline history asks for page after page. Decoding and
// validating that page on the writer stalls the coordinator's
// recordRuntimeEvent, and once its bounded event channel fills the agent's
// turn stalls with it. So attach reads the raw outbox rows on the writer and
// decodes them on a blocking goroutine with the writer released.
//
// The connection holds mutation admission through this call. RelayWriteValue
// waits for the writer, so neither path needs a second guard.
func handleRequestWithGate(ctx context.Context, relay *RelayCell, envelope core.RelayRequestEnvelope, harnessPreparation core.HarnessPreparation, emptyDrain bool) (core.RelayResponseEnvelope, error) {
	started := time.Now()
	method := core.RelayRequestMethodName(envelope.Request)
	if emptyDrain {
		// Read the published gate: a relay write can be stalled for the whole
		// sync, and an empty hook drain must still answer without the writer.
		if relay.publishedDrainGate().quiesced {
			return core.RelayResponseEnvelope{
				RequestID:       envelope.RequestID,
				ProtocolVersion: envelope.ProtocolVersion,
				Body:            compactionError(core.RelayErrorCodeInvalidState, "relay session is quiescing"),
			}, nil
		}
		slog.Debug("relay request timing",
			"method", method,
			"lock_wait_us", uint64(0),
			"total_us", uint64(time.Since(started).Microseconds()),
		)
		return core.RelayResponseEnvelope{
			RequestID:       envelope.RequestID,
			ProtocolVersion: envelope.ProtocolVersion,
			Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadMailboxDrained{
				LeaseID:  nil,
				Text:     nil,
				Count:    0,
				Contexts: []core.MailboxHookContext{},
			}},
		}, nil
	}
	// The wait is sampled where the writer starts the operation, so queue
	// wait is reported apart from execution and persistence sync.
	type admitted struct {
		raw           *rawRelayAttach
		response      core.RelayResponseEnvelope
		before, after relayTiming
		waitedUs      uint64
	}
	attachEnvelope := envelope
	lockStarted := time.Now()
	taken := RelayWriteValue(relay, func(guard *DurableRelay) admitted {
		waitedUs := uint64(time.Since(lockStarted).Microseconds())
		before := guard.timing
		raw, err := guard.takeRawAttach(&envelope, harnessPreparation)
		switch {
		case err != nil:
			protocolError := attachFailure(err, &attachEnvelope, func(afterOrdinal uint64, afterDigest string, corrupt *unreadableRelayOutbox) (core.RelayProtocolError, error) {
				return guard.desynchronizedAfterUnreadableOutbox(afterOrdinal, afterDigest, corrupt)
			})
			return admitted{
				response: core.RelayResponseEnvelope{
					RequestID:       envelope.RequestID,
					ProtocolVersion: envelope.ProtocolVersion,
					Body:            core.RelayResponseBodyError{Error: protocolError},
				},
				before: before, after: guard.timing, waitedUs: waitedUs,
			}
		case raw != nil:
			return admitted{raw: raw, before: before, after: guard.timing, waitedUs: waitedUs}
		}
		response := guard.handleWithPreparation(envelope, nil, harnessPreparation)
		return admitted{response: response, before: before, after: guard.timing, waitedUs: waitedUs}
	})
	lockWaitUs := taken.waitedUs
	response := taken.response
	if taken.raw != nil {
		raw := taken.raw
		type finishedAttach struct {
			response core.RelayResponseEnvelope
			err      error
		}
		finished, err := core.SpawnBlocking(func() finishedAttach {
			response, err := raw.finish()
			return finishedAttach{response, err}
		}).Join(ctx)
		if err != nil {
			return core.RelayResponseEnvelope{}, fmt.Errorf("assemble relay replay page: %w", err)
		}
		response = finished.response
		if finished.err != nil {
			protocolError := attachFailure(finished.err, &attachEnvelope, func(afterOrdinal uint64, afterDigest string, corrupt *unreadableRelayOutbox) (core.RelayProtocolError, error) {
				return RelayReadResult(relay, func(guard *DurableRelay) (core.RelayProtocolError, error) {
					return guard.desynchronizedAfterUnreadableOutbox(afterOrdinal, afterDigest, corrupt)
				})
			})
			response = core.RelayResponseEnvelope{
				RequestID:       attachEnvelope.RequestID,
				ProtocolVersion: attachEnvelope.ProtocolVersion,
				Body:            core.RelayResponseBodyError{Error: protocolError},
			}
		}
	}
	before, after := taken.before, taken.after
	totalUs := uint64(time.Since(started).Microseconds())
	_, failed := response.Body.(core.RelayResponseBodyError)
	attributes := []any{
		"method", method,
		"total_us", totalUs,
		"lock_wait_us", lockWaitUs,
		"stage_clone_us", after.stageCloneUs - before.stageCloneUs,
		"budget_serialize_us", after.budgetSerializeUs - before.budgetSerializeUs,
		"journal_sync_us", after.journalSyncUs - before.journalSyncUs,
		"snapshot_persist_us", after.snapshotPersistUs - before.snapshotPersistUs,
		"journal_appends", after.journalAppends,
		"snapshot_persists", after.snapshotPersists,
		"acknowledge_snapshot_persists", after.acknowledgeSnapshotPersists,
		"drain_mailbox_persists", after.drainMailboxPersists,
		"ack_mailbox_persists", after.ackMailboxPersists,
		"agent_message_chunk_appends", after.agentMessageChunkAppends,
		"error", failed,
	}
	if totalUs >= 100_000 || failed {
		slog.Info("relay request timing", attributes...)
	} else {
		slog.Debug("relay request timing", attributes...)
	}
	return response, nil
}

func reviewCaptureResponse(ctx context.Context, envelope core.RelayRequestEnvelope, capture *reviewCapture) core.RelayResponseEnvelope {
	var body core.RelayResponseBody
	if capture == nil {
		body = compactionError(core.RelayErrorCodeInvalidState, "review capture is unavailable")
	} else {
		reviewer, ok := envelope.Request.(core.RelayRequestReviewer)
		if !ok {
			panic("reviewCaptureResponse only serves capture requests")
		}
		request := reviewer.Request
		if envelope.ProtocolVersion < core.RelayStackedReviewProtocol {
			if delta, ok := request.(core.ReviewerRequestCaptureDelta); ok {
				delta.DefaultBase = true
				request = delta
			}
		}
		answered, err := capture.Handle(ctx, request)
		if err != nil {
			body = compactionError(core.RelayErrorCodeInvalidState, err.Error())
		} else {
			body = answered
		}
	}
	return core.RelayResponseEnvelope{
		RequestID:       envelope.RequestID,
		ProtocolVersion: envelope.ProtocolVersion,
		Body:            body,
	}
}

// compactionError is a non-retryable relay error body.
func compactionError(code core.RelayErrorCode, message string) core.RelayResponseBody {
	return core.RelayResponseBodyError{Error: core.RelayProtocolError{Code: code, Message: message}}
}

// awaitCommandResolution waits for the ACP runtime to resolve a command sent
// with a oneshot reply. stopped is true when the runtime went away first,
// which is when Rust's oneshot receiver sees its sender dropped.
func awaitCommandResolution(ctx context.Context, commands *commandChannel, resolution <-chan error) (err error, stopped bool) {
	select {
	case err := <-resolution:
		return err, false
	case <-commands.Closed():
		// A runtime that resolved before it stopped still answered.
		select {
		case err := <-resolution:
			return err, false
		default:
			return nil, true
		}
	case <-ctx.Done():
		return nil, true
	}
}

// retainRequestMutation is another handle on a request's mutation admission
// (Rust: Option<Arc<RequestMutationGuard>>::clone).
func retainRequestMutation(guard *requestMutationGuard) *requestMutationGuard {
	if guard == nil {
		return nil
	}
	return guard.clone()
}

// releaseRequestMutation drops one handle on a request's mutation admission.
func releaseRequestMutation(guard *requestMutationGuard) {
	if guard != nil {
		guard.release()
	}
}

// elicitationResponse hands a form answer to the ACP runtime and waits for
// its resolution. The runtime's command slot is reserved first and the
// answer is sent on the relay writer, after the checkpoint cut is spoiled,
// so a quiescence either sees the answer sent or refuses it.
func elicitationResponse(ctx context.Context, envelope core.RelayRequestEnvelope, commands *commandChannel, relay *RelayCell) core.RelayResponseEnvelope {
	request, ok := envelope.Request.(core.RelayRequestRespondElicitation)
	if !ok {
		panic("elicitationResponse only serves form answers")
	}
	respond := func(body core.RelayResponseBody) core.RelayResponseEnvelope {
		return core.RelayResponseEnvelope{
			RequestID:       envelope.RequestID,
			ProtocolVersion: envelope.ProtocolVersion,
			Body:            body,
		}
	}
	if RelayReadValue(relay, func(guard *DurableRelay) bool { return guard.isQuiesced() }) {
		return respond(compactionError(core.RelayErrorCodeInvalidState, "relay session is quiescing"))
	}
	var body core.RelayResponseBody
	if commands == nil {
		body = compactionError(core.RelayErrorCodeInvalidState,
			"session is closed; no ACP runtime can answer the elicitation")
	} else {
		resolution := make(chan error, 1)
		type admission struct {
			code    core.RelayErrorCode
			message string
		}
		var refused *admission
		permit, err := commands.Reserve(ctx)
		if err != nil {
			refused = &admission{core.RelayErrorCodeInternal, "ACP runtime stopped before accepting the elicitation answer"}
		} else {
			sent := false
			refused = RelayWriteValue(relay, func(guard *DurableRelay) *admission {
				if guard.isQuiesced() {
					return &admission{core.RelayErrorCodeInvalidState, "relay session is quiescing"}
				}
				if err := guard.spoilCheckpointCut(); err != nil {
					return &admission{core.RelayErrorCodeInternal, err.Error()}
				}
				permit.Send(CommandRequestResolveElicitation{
					ElicitationID: request.ElicitationID,
					Response:      request.Response,
					Resolved:      resolution,
				})
				sent = true
				return nil
			})
			if !sent {
				permit.Drop()
			}
		}
		if refused != nil {
			body = compactionError(refused.code, refused.message)
		} else {
			refusal, stopped := awaitCommandResolution(ctx, commands, resolution)
			switch {
			case stopped:
				body = compactionError(core.RelayErrorCodeInternal,
					"ACP runtime stopped before resolving the elicitation")
			case refusal != nil:
				body = compactionError(core.RelayErrorCodeInvalidState, refusal.Error())
				var ended core.ElicitationNotPending
				if errors.As(refusal, &ended) {
					body = core.RelayError(core.RelayErrorCodeInvalidState, refusal.Error(), false,
						core.RelayErrorDetailElicitationNotPending{ElicitationID: ended.ElicitationID})
				}
				var changed core.TurnChanged
				if errors.As(refusal, &changed) {
					body = core.RelayError(core.RelayErrorCodeInvalidState, refusal.Error(), false,
						core.RelayErrorDetailTurnChanged(changed))
				}
			default:
				body = core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadElicitationResolved{
					ElicitationID: request.ElicitationID,
				}}
			}
		}
	}
	return respond(body)
}

// Check on the relay writer before resolving a target or spoiling a cut.
func (r *DurableRelay) stopBackgroundTaskIdleBlocker(ifIdle *core.StopBackgroundTaskIfIdle, preparation core.HarnessPreparation) string {
	if ifIdle == nil {
		return ""
	}
	if r.snapshot.AcceptedInputAfter(ifIdle.ExpectedCompletedOrdinal) || r.snapshot.HarnessTurn != nil || r.snapshot.Goal.Running() {
		return "session has work or has accepted newer input"
	}
	if ifIdle.RequireUnneeded && (r.verdictHarness == nil || r.sessionTerminals != 0 || !r.workerIdleVerdict(false, preparation, nil).IsIdle() || !core.BackgroundUnneeded(r.ActivityFacts().BackgroundNeeded)) {
		return "session is busy or background work may still be needed"
	}
	return ""
}

// backgroundTaskStopResponse asks the ACP runtime to stop a background task
// and waits for it to accept the stop. The runtime's command slot is reserved
// first and the stop is sent on the relay writer, after the checkpoint cut is
// spoiled, so a quiescence either sees the stop sent or refuses it.
//
// A utility monitor is the exception: it is stopped here, on the request
// goroutine, because its stop waits for a supervisor behind the service-wide
// monitor lock and must never occupy the ACP command loop ahead of turn
// cancellation and steering.
func backgroundTaskStopResponse(ctx context.Context, envelope core.RelayRequestEnvelope, commands *commandChannel, relay *RelayCell, stopMonitor func(context.Context, string) error, preparation core.HarnessPreparation) core.RelayResponseEnvelope {
	request, ok := envelope.Request.(core.RelayRequestStopBackgroundTask)
	if !ok {
		panic("backgroundTaskStopResponse only serves task stops")
	}
	respond := func(body core.RelayResponseBody) core.RelayResponseEnvelope {
		return core.RelayResponseEnvelope{
			RequestID:       envelope.RequestID,
			ProtocolVersion: envelope.ProtocolVersion,
			Body:            body,
		}
	}
	if RelayReadValue(relay, func(guard *DurableRelay) bool { return guard.isQuiesced() }) {
		return respond(compactionError(core.RelayErrorCodeInvalidState, "relay session is quiescing"))
	}
	if strings.HasPrefix(request.BackgroundTaskID, backgroundTaskID("monitor", "")) {
		return monitorStopResponse(ctx, envelope, relay, stopMonitor, preparation, respond)
	}
	if commands == nil {
		return respond(compactionError(core.RelayErrorCodeInvalidState,
			"session is closed; no ACP runtime can stop the background task"))
	}
	permit, err := commands.Reserve(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// Aborted: Rust drops the request at this await. The caller
			// returns ctx.Err().
			return respond(nil)
		}
		return respond(compactionError(core.RelayErrorCodeInternal,
			"ACP runtime stopped before accepting the background task stop"))
	}
	taskID := request.BackgroundTaskID
	resolution := make(chan error, 1)
	type admission struct {
		// claudeTask is the Claude task the stop targets, whose
		// acknowledgement the relay now expects.
		claudeTask *core.BackgroundTaskStopTargetAirAsyncTask
	}
	sent := false
	admitted, admitErr := RelayWriteResult(relay, func(guard *DurableRelay) (admission, error) {
		if guard.isQuiesced() {
			return admission{}, errors.New("relay session is quiescing")
		}
		if reason := guard.stopBackgroundTaskIdleBlocker(request.IfIdle, preparation); reason != "" {
			return admission{}, errors.New(reason)
		}
		target, err := guard.BackgroundTaskStopTarget(taskID)
		if err != nil {
			return admission{}, err
		}
		var claude *core.BackgroundTaskStopTargetAirAsyncTask
		if task, ok := target.(core.BackgroundTaskStopTargetAirAsyncTask); ok {
			claude = &task
		}
		if err := guard.spoilCheckpointCut(); err != nil {
			if claude != nil {
				guard.ClaudeStopNotSent(claude.SessionID, claude.TaskID)
			}
			return admission{}, err
		}
		permit.Send(CommandRequestStopBackgroundTask{Target: target, Resolved: resolution})
		sent = true
		return admission{claudeTask: claude}, nil
	})
	if !sent {
		permit.Drop()
	}
	if admitErr != nil {
		return respond(compactionError(core.RelayErrorCodeInvalidState, admitErr.Error()))
	}
	// The relay expects the adapter's acknowledgement once a Claude stop is
	// requested; forget it if the stop never gets there.
	stopNotSent := func() {
		if task := admitted.claudeTask; task != nil {
			relay.Write(func(guard *DurableRelay) {
				guard.ClaudeStopNotSent(task.SessionID, task.TaskID)
			})
		}
	}
	refusal, stopped := awaitCommandResolution(ctx, commands, resolution)
	switch {
	case stopped && ctx.Err() != nil:
		// Aborted, as above: awaitCommandResolution reports a cancelled ctx
		// as a stopped runtime.
		return respond(nil)
	case stopped:
		stopNotSent()
		return respond(compactionError(core.RelayErrorCodeInternal,
			"ACP runtime stopped before resolving the background task stop"))
	case refusal != nil:
		stopNotSent()
		return respond(compactionError(core.RelayErrorCodeInvalidState, refusal.Error()))
	}
	return respond(core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadBackgroundTaskStopRequested{
		BackgroundTaskID: request.BackgroundTaskID,
	}})
}

// monitorStopResponse stops one utility monitor on the request goroutine.
// The caller has matched the monitor: id prefix; only monitors carry it, so
// a resolved non-monitor target is an internal error, never an ACP stop.
func monitorStopResponse(ctx context.Context, envelope core.RelayRequestEnvelope, relay *RelayCell, stopMonitor func(context.Context, string) error, preparation core.HarnessPreparation, respond func(core.RelayResponseBody) core.RelayResponseEnvelope) core.RelayResponseEnvelope {
	request := envelope.Request.(core.RelayRequestStopBackgroundTask)
	target, admitErr := RelayWriteResult(relay, func(guard *DurableRelay) (core.BackgroundTaskStopTarget, error) {
		if guard.isQuiesced() {
			return nil, errors.New("relay session is quiescing")
		}
		if reason := guard.stopBackgroundTaskIdleBlocker(request.IfIdle, preparation); reason != "" {
			return nil, errors.New(reason)
		}
		resolved, err := guard.BackgroundTaskStopTarget(request.BackgroundTaskID)
		if err != nil {
			return nil, err
		}
		if err := guard.spoilCheckpointCut(); err != nil {
			return nil, err
		}
		return resolved, nil
	})
	if admitErr != nil {
		return respond(compactionError(core.RelayErrorCodeInvalidState, admitErr.Error()))
	}
	monitor, ok := target.(core.BackgroundTaskStopTargetUtilMonitor)
	if !ok {
		return respond(compactionError(core.RelayErrorCodeInternal,
			fmt.Sprintf("monitor stop for %s resolved a non-monitor target %T", request.BackgroundTaskID, target)))
	}
	if stopMonitor == nil {
		return respond(compactionError(core.RelayErrorCodeInvalidState, "unknown monitor"))
	}
	if err := stopMonitor(ctx, monitor.TaskID); err != nil {
		if ctx.Err() != nil {
			return respond(nil)
		}
		return respond(compactionError(core.RelayErrorCodeInvalidState, err.Error()))
	}
	return respond(core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadBackgroundTaskStopRequested{BackgroundTaskID: request.BackgroundTaskID}})
}

// credentialResponse serves a credential or skills request against this
// relay's own harness home. File work runs on a blocking goroutine so
// neither the socket task nor the ACP coordinator is stalled by filesystem
// I/O.
func credentialResponse(ctx context.Context, envelope core.RelayRequestEnvelope, credentials credentialEndpointResult, relayRoot string, loginIdentity *ClaudeLoginIdentity) core.RelayResponseEnvelope {
	var body core.RelayResponseBody
	if credentials.err != nil {
		body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code:    core.RelayErrorCodeInvalidState,
			Message: credentials.err.Error(),
		}}
	} else {
		endpoint := credentials.endpoint
		githubTokenPath := filepath.Join(relayRoot, "github-token")
		var payload core.RelayResponsePayload
		var err, joinErr error
		switch request := envelope.Request.(type) {
		case core.RelayRequestCredentialState:
			release := loginIdentity.installation()
			var snapshot core.CredentialSnapshot
			snapshot, err = readHeldLogin(ctx, &endpoint, loginIdentity)
			release()
			if err == nil {
				payload = credentialStatePayload(&snapshot)
			}
		case core.RelayRequestInstallCredentials:
			payload, err = applyInstallCredentials(ctx, &endpoint, request.Data, loginIdentity)
		default:
			type applied struct {
				payload core.RelayResponsePayload
				err     error
			}
			var result applied
			result, joinErr = core.SpawnBlocking(func() applied {
				payload, err := applyCredentialRequestAt(&endpoint, githubTokenPath, request)
				return applied{payload, err}
			}).Join(ctx)
			payload, err = result.payload, result.err
		}
		switch {
		case joinErr != nil:
			body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
				Code:      core.RelayErrorCodeInternal,
				Message:   "credential task stopped: " + joinErr.Error(),
				Retryable: true,
			}}
		case err != nil:
			body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
				Code:    core.RelayErrorCodeInvalidRequest,
				Message: err.Error(),
			}}
		default:
			body = core.RelayResponseBodyOk{Payload: payload}
		}
	}
	return core.RelayResponseEnvelope{
		RequestID:       envelope.RequestID,
		ProtocolVersion: envelope.ProtocolVersion,
		Body:            body,
	}
}

func applyInstallCredentials(ctx context.Context, endpoint *CredentialEndpoint, data string, loginIdentity *ClaudeLoginIdentity) (core.RelayResponsePayload, error) {
	if len(data) > core.MaxCredentialBytes*2 {
		return nil, fmt.Errorf("credential payload is above the %d byte limit", core.MaxCredentialBytes)
	}
	decoded, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, fmt.Errorf("decode credential payload: %w", err)
	}
	if err := core.ValidateCredentialPayload(endpoint.Harness, decoded); err != nil {
		return nil, err
	}
	// File commit and identity publication have the same owner and order,
	// including when several clients install credentials concurrently.
	release := loginIdentity.installation()
	defer release()
	var written error
	if endpoint.Harness.KeepsLoginsInDatabase() {
		marker, harness := endpoint.Marker, endpoint.Harness
		result, joinErr := core.SpawnBlocking(func() error {
			return core.WriteCredentialFile(harness, marker, decoded)
		}).Join(ctx)
		if joinErr != nil {
			written = fmt.Errorf("credential write task stopped: %w", joinErr)
		} else {
			written = result
		}
	} else {
		_, written = core.InstallSessionCredentials(ctx, endpoint.Harness, endpoint.Marker, decoded)
	}
	snapshot, readErr := readHeldLogin(ctx, endpoint, loginIdentity)
	if written != nil {
		return nil, fmt.Errorf("install credentials at %s: %w", endpoint.Marker, written)
	}
	if readErr != nil {
		return nil, readErr
	}
	return credentialStatePayload(&snapshot), nil
}

// readHeldLogin reads what the harness holds under the same worker lock as
// installation. A failed read clears the observation so a previously held
// login cannot masquerade as evidence about the result of this install.
func readHeldLogin(ctx context.Context, endpoint *CredentialEndpoint, loginIdentity *ClaudeLoginIdentity) (core.CredentialSnapshot, error) {
	marker, kind := endpoint.Marker, endpoint.Harness
	type held struct {
		snapshot core.CredentialSnapshot
		bytes    []byte
	}
	read, err := fileReadOffRuntime(ctx, "credential read-back", func() (held, error) {
		snapshot, bytes, err := core.ReadCredentialFile(kind, marker)
		return held{snapshot, bytes}, err
	})
	var fingerprint *string
	if kind == core.HarnessKindClaude {
		if err == nil {
			if value, ok := core.ClaudeAccessTokenFingerprint(read.bytes); ok {
				fingerprint = &value
			}
		}
		loginIdentity.installed(fingerprint)
	} else {
		if err == nil && read.snapshot.Present {
			value := read.snapshot.Fingerprint
			fingerprint = &value
		}
		loginIdentity.observeFile(fingerprint)
		var token *string
		if err == nil && kind == core.HarnessKindCodex {
			if value, ok := core.CodexAccessTokenFingerprint(read.bytes); ok {
				token = &value
			}
		}
		loginIdentity.installed(token)
	}
	if err != nil {
		return core.CredentialSnapshot{}, err
	}
	return read.snapshot, nil
}

func observeInitialLogin(ctx context.Context, endpoint *CredentialEndpoint, loginIdentity *ClaudeLoginIdentity) error {
	release := loginIdentity.installation()
	defer release()
	_, err := readHeldLogin(ctx, endpoint, loginIdentity)
	return err
}

// requestIOOutcome separates operation errors from task failures.
type requestIOOutcome[T any] struct {
	value   T
	err     error
	joinErr error
}

// runRequestIO joins mutations even after disconnect. A read owns everything
// it needs until it finishes, so neither the caller nor worker shutdown waits
// for a stalled read. A nil outcome means the caller stopped waiting.
func runRequestIO[T any](ctx context.Context, frames <-chan connectionFrame, name string, mutates bool, operation func(context.Context) (T, error)) (*requestIOOutcome[T], *connectionFrame) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	spawn := core.Spawn[requestIOOutcome[T]]
	if mutates {
		spawn = core.SpawnBlocking[requestIOOutcome[T]]
	}
	task := spawn(func() requestIOOutcome[T] {
		value, err := operation(ctx)
		return requestIOOutcome[T]{value: value, err: err}
	})
	join := func() *requestIOOutcome[T] {
		out, err := task.Join(context.Background())
		out.joinErr = err
		return &out
	}
	var interrupted *connectionFrame
	if ctx.Err() == nil {
		select {
		case <-task.Done():
			return join(), nil
		case frame := <-frames:
			interrupted = &frame
		case <-ctx.Done():
		}
	}
	cancel()
	if mutates {
		return join(), interrupted
	}
	go func() {
		out := join()
		if err := errors.Join(out.joinErr, out.err); err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("read failed after caller stopped", "operation", name, "error", err)
		}
	}()
	return nil, interrupted
}

// runSerializedProjectMemoryIO snapshots and installs project memory off the
// socket task. These payloads are connection-only and are never journaled as
// conversation history. projectMemoryIO is the endpoint's one-permit
// semaphore; ctx cancels the wait for it, and a read (but not a mutating
// write) once admitted. False (Rust's None) when cancelled.
func runSerializedProjectMemoryIO[T any](ctx context.Context, projectMemoryIO *projectMemoryPermit, mutatesMemory bool, operation func() (T, error)) (requestIOOutcome[T], bool) {
	// Cancellation is checked first, as Rust's biased select does.
	if ctx.Err() != nil {
		return requestIOOutcome[T]{}, false
	}
	if projectMemoryIO.acquire(ctx, nil) != nil {
		return requestIOOutcome[T]{}, false
	}
	out, _ := runRequestIO(ctx, nil, "project memory", mutatesMemory, func(context.Context) (T, error) {
		defer projectMemoryIO.release()
		return operation()
	})
	if out == nil {
		return requestIOOutcome[T]{}, false
	}
	return *out, true
}

// unixNotifyOne is tokio's Notify::notify_one on a one-slot channel: at most one
// pending signal is kept.
func unixNotifyOne(signal chan struct{}) {
	if signal == nil {
		return
	}
	select {
	case signal <- struct{}{}:
	default:
	}
}

// projectMemoryResponse answers a project memory request; nil when ctx
// cancelled it before it was admitted (the connection went away).
//
// mutationGuard is the connection's admission of a mutating request. The I/O
// closure holds it until its filesystem work ends; it is released here when
// the request is never admitted.
func projectMemoryResponse(ctx context.Context, envelope core.RelayRequestEnvelope, endpoint *projectMemoryEndpoint, transfer *connectionProjectMemoryTransfer, sessionID string, tools *core.ToolsInFlight, mutationGuard *requestMutationGuard) *core.RelayResponseEnvelope {
	releaseMutation := sync.OnceFunc(func() { releaseRequestMutation(mutationGuard) })
	var body core.RelayResponseBody
	request := envelope.Request
	requestID := envelope.RequestID
	protocolVersion := envelope.ProtocolVersion
	connectionTransfer := *transfer
	*transfer = connectionProjectMemoryTransfer{}
	mutatesMemory := false
	switch request := request.(type) {
	case core.RelayRequestInstallProjectMemorySnapshot, core.RelayRequestReplaceProjectMemoryTree:
		mutatesMemory = true
	case core.RelayRequestProjectMemoryTransfer:
		mutatesMemory = projectMemoryTransferMutates(request.Action)
	default:
	}
	unixNotifyOne(endpoint.ioRequested)
	ioBlock := endpoint.ioBlock
	config := endpoint.config
	type answered struct {
		// configured is false when the session has no project memory
		// endpoint (Rust's None result).
		configured bool
		payload    core.RelayResponsePayload
		err        error
		transfer   connectionProjectMemoryTransfer
	}
	outcome, admitted := runSerializedProjectMemoryIO(ctx, endpoint.io, mutatesMemory, func() (answered, error) {
		defer releaseMutation()
		if ioBlock != nil {
			unixNotifyOne(ioBlock.started)
			released, open := <-ioBlock.release
			if !open {
				return answered{}, errors.New("test I/O gate closed: receiving on a closed channel")
			}
			if released != nil {
				return answered{}, released
			}
			if ioBlock.panicAfterRelease {
				panic("controlled read panic")
			}
		}
		// The configuration is read under the I/O permit, so a live reload
		// that holds it publishes before any request sees it.
		memory := config.get()
		if memory == nil {
			return answered{transfer: connectionTransfer}, nil
		}
		var payload core.RelayResponsePayload
		var err error
		if transferRequest, ok := request.(core.RelayRequestProjectMemoryTransfer); ok {
			payload, err = applyProjectMemoryTransferRequest(memory, &connectionTransfer, transferRequest.Action, requestID, protocolVersion, tools)
		} else {
			payload, err = applyProjectMemoryRequest(memory, request)
		}
		if err != nil {
			slog.Warn("project-memory request failed",
				"error", err.Error(),
				"session_id", sessionID,
				"operation", core.RelayRequestMethodName(request))
		}
		return answered{configured: true, payload: payload, err: err, transfer: connectionTransfer}, nil
	})
	if !admitted {
		releaseMutation()
		return nil
	}
	switch {
	case outcome.joinErr != nil:
		body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code:      core.RelayErrorCodeInternal,
			Message:   "project memory task stopped: " + outcome.joinErr.Error(),
			Retryable: true,
		}}
	case outcome.err != nil:
		body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code:      core.RelayErrorCodeInternal,
			Message:   outcome.err.Error(),
			Retryable: true,
		}}
	default:
		*transfer = outcome.value.transfer
		switch {
		case !outcome.value.configured:
			body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
				Code:    core.RelayErrorCodeInvalidState,
				Message: "this session has no project memory endpoint",
			}}
		case outcome.value.err != nil:
			body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
				Code:    core.RelayErrorCodeInvalidRequest,
				Message: outcome.value.err.Error(),
			}}
		default:
			body = core.RelayResponseBodyOk{Payload: outcome.value.payload}
		}
	}
	return &core.RelayResponseEnvelope{
		RequestID:       envelope.RequestID,
		ProtocolVersion: envelope.ProtocolVersion,
		Body:            body,
	}
}

// connectionProjectMemoryTransfer is the project memory transfer one
// connection owns.
type connectionProjectMemoryTransfer struct {
	nextTransferID uint64
	// active is nil (Rust's ActiveProjectMemoryTransfer::None) when the
	// connection owns no transfer.
	active activeProjectMemoryTransfer
	// frozenTurn is the turn snapshot a protocol-111 manifest described,
	// kept so the daemon can read its file contents and the delivered tree
	// can reuse them. It lives only on this connection; the worker's durable
	// record stays the one authority across a reconnect.
	frozenTurn *frozenTurnMemory
}

// frozenTurnMemory is the contents of the frozen base and replica trees, by
// digest.
type frozenTurnMemory struct {
	id      string
	replica projectMemoryReplicaIdentity
	blobs   map[string]string
}

// checkFrozenTurn verifies the frozen snapshot is the one id names and the
// replica it was taken from is still this connection's. A swapped replica
// drops it.
func (t *connectionProjectMemoryTransfer) checkFrozenTurn(memory *core.ProjectMemoryLaunchConfig, id string) error {
	if t.frozenTurn == nil {
		return errors.New("this connection has no frozen project-memory turn snapshot")
	}
	if t.frozenTurn.replica != projectMemoryReplicaIdentityFromConfig(memory) {
		t.frozenTurn = nil
		return errors.New("project-memory replica changed after snapshot started; restart the transfer")
	}
	if t.frozenTurn.id != id {
		return errors.New("project-memory handout ID does not match this connection's frozen snapshot")
	}
	return nil
}

// startDownload makes bytes the connection's download and answers with its
// announcement.
func (t *connectionProjectMemoryTransfer) startDownload(bytes []byte) (core.RelayResponsePayload, error) {
	totalBytes := uint64(len(bytes))
	transferID, err := t.allocateID()
	if err != nil {
		return nil, err
	}
	t.active = &activeProjectMemoryTransferDownload{
		transferID: transferID,
		download:   core.NewFrozenSnapshotDownload(bytes),
	}
	return core.RelayResponsePayloadProjectMemoryTransfer{Result: core.ProjectMemoryTransferResultSnapshotStarted{
		TransferID: transferID,
		TotalBytes: totalBytes,
	}}, nil
}

// activeProjectMemoryTransfer is a connection's transfer in progress; nil is
// Rust's None variant, the default. Variants are held as pointers, so a page
// read or an appended chunk updates the active transfer in place.
//
//sumtype:decl
type activeProjectMemoryTransfer interface{ isActiveProjectMemoryTransfer() }

type activeProjectMemoryTransferDownload struct {
	transferID uint64
	download   *core.FrozenSnapshotDownload
}

type activeProjectMemoryTransferUpload struct {
	transferID uint64
	kind       core.ProjectMemoryUploadKind
	totalBytes uint64
	bytes      []byte
	// replica is the replica the upload was started against. Commit and
	// append refuse to apply buffered bytes after an in-place reload swaps
	// the endpoint.
	replica projectMemoryReplicaIdentity
}

// projectMemoryReplicaIdentity is the identity of the project-memory
// replica an upload is bound to.
//
// Other launch fields (history socket, MCP delivery, repository roots) can
// change without making a buffered snapshot belong to a different tree.
type projectMemoryReplicaIdentity struct {
	projectKey   string
	root         string
	baselineRoot string
}

func projectMemoryReplicaIdentityFromConfig(memory *core.ProjectMemoryLaunchConfig) projectMemoryReplicaIdentity {
	return projectMemoryReplicaIdentity{
		projectKey:   memory.ProjectKey,
		root:         memory.Root,
		baselineRoot: memory.BaselineRoot,
	}
}

// uploadReplicaChanged reports whether active is an upload started against
// a replica other than memory's.
func uploadReplicaChanged(active activeProjectMemoryTransfer, memory *core.ProjectMemoryLaunchConfig) bool {
	upload, ok := active.(*activeProjectMemoryTransferUpload)
	return ok && upload.replica != projectMemoryReplicaIdentityFromConfig(memory)
}

func (*activeProjectMemoryTransferDownload) isActiveProjectMemoryTransfer() {}
func (*activeProjectMemoryTransferUpload) isActiveProjectMemoryTransfer()   {}

func (t *connectionProjectMemoryTransfer) allocateID() (uint64, error) {
	if t.nextTransferID == math.MaxUint64 {
		return 0, errors.New("project-memory transfer ID space exhausted for this connection")
	}
	t.nextTransferID++
	return t.nextTransferID, nil
}

func applyProjectMemoryTransferRequest(memory *core.ProjectMemoryLaunchConfig, transfer *connectionProjectMemoryTransfer, action core.ProjectMemoryTransferAction, requestID string, protocolVersion uint32, tools *core.ToolsInFlight) (core.RelayResponsePayload, error) {
	transferPayload := func(result core.ProjectMemoryTransferResult) core.RelayResponsePayload {
		return core.RelayResponsePayloadProjectMemoryTransfer{Result: result}
	}
	switch action := action.(type) {
	case core.ProjectMemoryTransferActionBeginTurnSnapshot:
		if transfer.active != nil {
			return nil, errors.New("this connection already owns a project-memory transfer; abort it first")
		}
		if !tools.IsEmpty() {
			return transferPayload(core.ProjectMemoryTransferResultBusy{}), nil
		}
		transfer.frozenTurn = nil
		snapshot, err := projectMemorySnapshot(memory, action.Absorbed, action.HeadVersion)
		if err != nil {
			return nil, err
		}
		if snapshot == nil {
			return transferPayload(core.ProjectMemoryTransferResultInSync{}), nil
		}
		base, err := core.ProjectMemoryWireTreeEncode(snapshot.base, protocolVersion)
		if err != nil {
			return nil, err
		}
		tree, err := core.ProjectMemoryWireTreeEncode(snapshot.tree, protocolVersion)
		if err != nil {
			return nil, err
		}
		encoded, err := core.SerdeJSON(core.ProjectMemoryTurnSnapshot{Base: base, ID: snapshot.id, Tree: tree})
		if err != nil {
			return nil, err
		}
		totalBytes := uint64(len(encoded))
		transferID, err := transfer.allocateID()
		if err != nil {
			return nil, err
		}
		transfer.active = &activeProjectMemoryTransferDownload{
			transferID: transferID,
			download:   core.NewFrozenSnapshotDownload(encoded),
		}
		return transferPayload(core.ProjectMemoryTransferResultSnapshotStarted{
			TransferID: transferID,
			TotalBytes: totalBytes,
		}), nil
	case core.ProjectMemoryTransferActionBeginTurnManifest:
		if transfer.active != nil {
			return nil, errors.New("this connection already owns a project-memory transfer; abort it first")
		}
		if !tools.IsEmpty() {
			return transferPayload(core.ProjectMemoryTransferResultBusy{}), nil
		}
		transfer.frozenTurn = nil
		snapshot, err := projectMemorySnapshot(memory, action.Absorbed, action.HeadVersion)
		if err != nil {
			return nil, err
		}
		if snapshot == nil {
			return transferPayload(core.ProjectMemoryTransferResultInSync{}), nil
		}
		dirty := !maps.Equal(snapshot.tree.Files, snapshot.base.Files)
		blobs := snapshot.base.ContentBlobs()
		if dirty {
			maps.Copy(blobs, snapshot.tree.ContentBlobs())
		}
		manifest := core.ProjectMemoryTurnManifest{ID: snapshot.id, Base: snapshot.base.Manifest()}
		if dirty {
			treeManifest := snapshot.tree.Manifest()
			manifest.Tree = &treeManifest
		}
		encoded, err := core.EncodeGzipJSON(manifest)
		if err != nil {
			return nil, err
		}
		transfer.frozenTurn = &frozenTurnMemory{
			id:      snapshot.id,
			replica: projectMemoryReplicaIdentityFromConfig(memory),
			blobs:   blobs,
		}
		return transfer.startDownload(encoded)
	case core.ProjectMemoryTransferActionReadTurnBlobs:
		if transfer.active != nil {
			return nil, errors.New("this connection already owns a project-memory transfer; abort it first")
		}
		if err := transfer.checkFrozenTurn(memory, action.ID); err != nil {
			return nil, err
		}
		blobs := map[string]string{}
		for _, digest := range action.Digests {
			if err := core.ValidateFileDigest(digest); err != nil {
				return nil, err
			}
			content, ok := transfer.frozenTurn.blobs[digest]
			if !ok {
				return nil, fmt.Errorf("project-memory content %s is not in the frozen snapshot", digest)
			}
			blobs[digest] = content
		}
		encoded, err := core.EncodeGzipJSON(core.ProjectMemoryBlobBatch{Blobs: blobs})
		if err != nil {
			return nil, err
		}
		return transfer.startDownload(encoded)
	case core.ProjectMemoryTransferActionBeginSnapshot:
		if transfer.active != nil {
			return nil, errors.New("this connection already owns a project-memory transfer; abort it first")
		}
		transfer.frozenTurn = nil
		baselineStore := core.NewProjectMemoryStore(memory.BaselineRoot)
		baseline, err := baselineStore.Snapshot()
		if err != nil {
			return nil, err
		}
		replicaStore := core.NewProjectMemoryStore(memory.Root)
		replica, err := replicaStore.Snapshot()
		if err != nil {
			return nil, err
		}
		encoded, err := core.ProjectMemoryWireSnapshotEncode(baseline, replica, protocolVersion)
		if err != nil {
			return nil, err
		}
		totalBytes := uint64(len(encoded))
		transferID, err := transfer.allocateID()
		if err != nil {
			return nil, err
		}
		transfer.active = &activeProjectMemoryTransferDownload{
			transferID: transferID,
			download:   core.NewFrozenSnapshotDownload(encoded),
		}
		return transferPayload(core.ProjectMemoryTransferResultSnapshotStarted{
			TransferID: transferID,
			TotalBytes: totalBytes,
		}), nil
	case core.ProjectMemoryTransferActionReadSnapshotPage:
		download, ok := transfer.active.(*activeProjectMemoryTransferDownload)
		if !ok {
			return nil, errors.New("this connection has no project-memory snapshot transfer")
		}
		if action.TransferID != download.transferID {
			return nil, errors.New("project-memory snapshot transfer ID does not match this connection")
		}
		capacity, err := core.ProjectMemoryTransferResponseChunkBytes(protocolVersion, requestID)
		if err != nil {
			return nil, err
		}
		page, err := download.download.Read(action.Offset, capacity)
		if err != nil {
			return nil, err
		}
		id := download.transferID
		if page.Complete {
			transfer.active = nil
		}
		return transferPayload(core.ProjectMemoryTransferResultSnapshotPage{
			TransferID: id,
			Offset:     page.Offset,
			NextOffset: page.NextOffset,
			Complete:   page.Complete,
			Chunk:      page.Chunk,
		}), nil
	case core.ProjectMemoryTransferActionBeginUpload:
		if transfer.active != nil {
			return nil, errors.New("this connection already owns a project-memory transfer; abort it first")
		}
		if action.TotalBytes > uint64(math.MaxInt) {
			return nil, errors.New("project-memory upload exceeds addressable memory: out of range integral type conversion attempted")
		}
		if kind, ok := action.Kind.(core.ProjectMemoryUploadKindDeliverDelta); ok {
			if err := transfer.checkFrozenTurn(memory, kind.ID); err != nil {
				return nil, err
			}
		}
		transferID, err := transfer.allocateID()
		if err != nil {
			return nil, err
		}
		transfer.active = &activeProjectMemoryTransferUpload{
			transferID: transferID,
			kind:       action.Kind,
			totalBytes: action.TotalBytes,
			bytes:      []byte{},
			replica:    projectMemoryReplicaIdentityFromConfig(memory),
		}
		return transferPayload(core.ProjectMemoryTransferResultUploadStarted{TransferID: transferID}), nil
	case core.ProjectMemoryTransferActionAppendUpload:
		if uploadReplicaChanged(transfer.active, memory) {
			transfer.active = nil
			transfer.frozenTurn = nil
			return nil, errors.New("project-memory replica changed after upload started; restart the transfer")
		}
		upload, ok := transfer.active.(*activeProjectMemoryTransferUpload)
		if !ok {
			return nil, errors.New("this connection has no project-memory upload transfer")
		}
		if action.TransferID != upload.transferID {
			return nil, errors.New("project-memory upload transfer ID does not match this connection")
		}
		expectedOffset := uint64(len(upload.bytes))
		if action.Offset != expectedOffset {
			return nil, fmt.Errorf("project-memory upload offset mismatch: expected %d, got %d", expectedOffset, action.Offset)
		}
		decoded, err := base64.StdEncoding.DecodeString(action.Chunk)
		if err != nil {
			return nil, fmt.Errorf("decode project-memory upload chunk: %w", err)
		}
		if len(decoded) == 0 {
			return nil, errors.New("project-memory upload chunk is empty")
		}
		newLen := len(upload.bytes) + len(decoded)
		if uint64(newLen) > upload.totalBytes {
			return nil, errors.New("project-memory upload exceeds its declared byte length")
		}
		upload.bytes = append(upload.bytes, decoded...)
		return transferPayload(core.ProjectMemoryTransferResultUploadProgress{
			TransferID: upload.transferID,
			NextOffset: uint64(newLen),
		}), nil
	case core.ProjectMemoryTransferActionCommitUpload:
		upload, ok := transfer.active.(*activeProjectMemoryTransferUpload)
		if !ok {
			// Rust takes the active transfer before matching it, so a
			// download is dropped here.
			transfer.active = nil
			return nil, errors.New("this connection has no project-memory upload transfer")
		}
		if upload.replica != projectMemoryReplicaIdentityFromConfig(memory) {
			// Rust has already taken the upload out of the connection.
			transfer.active = nil
			transfer.frozenTurn = nil
			return nil, errors.New("project-memory replica changed after upload started; restart the transfer")
		}
		if action.TransferID != upload.transferID {
			return nil, errors.New("project-memory upload transfer ID does not match this connection")
		}
		if uint64(len(upload.bytes)) != upload.totalBytes {
			return nil, errors.New("project-memory upload is incomplete")
		}
		transfer.active = nil
		if kind, ok := upload.kind.(core.ProjectMemoryUploadKindDeliverDelta); ok {
			// Whatever the outcome, this snapshot is spent: a retry starts
			// from a fresh manifest.
			frozen := transfer.frozenTurn
			transfer.frozenTurn = nil
			var delta core.ProjectMemoryDeliverDelta
			if err := core.DecodeGzipJSON(upload.bytes, &delta); err != nil {
				return nil, fmt.Errorf("parse uploaded project-memory delta: %w", err)
			}
			if frozen == nil {
				return nil, errors.New("this connection has no frozen project-memory turn snapshot")
			}
			if frozen.id != kind.ID {
				return nil, errors.New("project-memory handout ID does not match this connection's frozen snapshot")
			}
			if frozen.replica != projectMemoryReplicaIdentityFromConfig(memory) {
				return nil, errors.New("project-memory replica changed after snapshot started; restart the transfer")
			}
			if err := core.VerifyBlobBatch(delta.Blobs); err != nil {
				return nil, err
			}
			tree, err := core.ReconstructSnapshot(delta.Manifest, func(digest string) (string, bool) {
				if content, ok := frozen.blobs[digest]; ok {
					return content, true
				}
				content, ok := delta.Blobs[digest]
				return content, ok
			})
			if err != nil {
				return nil, err
			}
			if tree.Version() != kind.Version {
				return nil, errors.New("delivered project-memory tree does not match its declared version")
			}
			outcome, err := projectMemoryDeliver(memory, kind.ID, tree, kind.Version, tools)
			if err != nil {
				return nil, err
			}
			return transferPayload(core.ProjectMemoryTransferResultDelivered{Outcome: outcome}), nil
		}
		tree, err := core.UnmarshalProjectMemoryWireTreeJSON(upload.bytes)
		if err != nil {
			return nil, fmt.Errorf("parse uploaded project-memory tree: %w", err)
		}
		switch kind := upload.kind.(type) {
		case core.ProjectMemoryUploadKindDeliver:
			decoded, err := core.ProjectMemoryWireTreeDecode(tree)
			if err != nil {
				return nil, err
			}
			outcome, err := projectMemoryDeliver(memory, kind.ID, decoded, kind.Version, tools)
			if err != nil {
				return nil, err
			}
			return transferPayload(core.ProjectMemoryTransferResultDelivered{Outcome: outcome}), nil
		case core.ProjectMemoryUploadKindReplaceTree:
			payload, err := applyProjectMemoryRequest(memory, core.RelayRequestReplaceProjectMemoryTree{
				ExpectedReplica: kind.ExpectedReplica,
				Tree:            tree,
			})
			if err != nil {
				return nil, err
			}
			replaced, ok := payload.(core.RelayResponsePayloadProjectMemoryTreeReplaced)
			if !ok {
				return nil, errors.New("project-memory replacement returned an unexpected result")
			}
			return transferPayload(core.ProjectMemoryTransferResultReplaced{Outcome: replaced.Outcome}), nil
		default:
			if _, err := applyProjectMemoryRequest(memory, core.RelayRequestInstallProjectMemorySnapshot{Snapshot: tree}); err != nil {
				return nil, err
			}
			return transferPayload(core.ProjectMemoryTransferResultInstalled{}), nil
		}
	case core.ProjectMemoryTransferActionAbort:
		var activeID uint64
		switch active := transfer.active.(type) {
		case *activeProjectMemoryTransferDownload:
			activeID = active.transferID
		case *activeProjectMemoryTransferUpload:
			activeID = active.transferID
		default:
			return nil, errors.New("this connection has no project-memory transfer to abort")
		}
		if action.TransferID != activeID {
			return nil, errors.New("project-memory transfer ID does not match this connection")
		}
		transfer.active = nil
		transfer.frozenTurn = nil
		return transferPayload(core.ProjectMemoryTransferResultAborted{TransferID: activeID}), nil
	}
	return nil, fmt.Errorf("unknown project-memory transfer action %T", action)
}

// turnMemoryMutationKind classifies an automatic turn-memory mutation on a
// connection before admission so it can serialize against an idle-suspend
// reservation on the relay writer.
type turnMemoryMutationKind int

const (
	turnMemoryMutationNone turnMemoryMutationKind = iota
	turnMemoryMutationStart
	turnMemoryMutationDeliver
)

func classifyTurnMemoryMutation(request core.RelayRequest, transfer *connectionProjectMemoryTransfer) turnMemoryMutationKind {
	transferRequest, ok := request.(core.RelayRequestProjectMemoryTransfer)
	if !ok {
		return turnMemoryMutationNone
	}
	switch action := transferRequest.Action.(type) {
	case core.ProjectMemoryTransferActionBeginTurnSnapshot,
		core.ProjectMemoryTransferActionBeginTurnManifest:
		if transfer.active != nil {
			return turnMemoryMutationNone
		}
		return turnMemoryMutationStart
	case core.ProjectMemoryTransferActionCommitUpload:
		upload, ok := transfer.active.(*activeProjectMemoryTransferUpload)
		if !ok || upload.transferID != action.TransferID || uint64(len(upload.bytes)) != upload.totalBytes {
			return turnMemoryMutationNone
		}
		switch kind := upload.kind.(type) {
		case core.ProjectMemoryUploadKindDeliver:
			return turnMemoryMutationDeliver
		case core.ProjectMemoryUploadKindDeliverDelta:
			if transfer.frozenTurn == nil || transfer.frozenTurn.id != kind.ID {
				return turnMemoryMutationNone
			}
			return turnMemoryMutationDeliver
		case core.ProjectMemoryUploadKindInstallSnapshot,
			core.ProjectMemoryUploadKindReplaceTree:
			return turnMemoryMutationNone
		}
	case core.ProjectMemoryTransferActionBeginSnapshot,
		core.ProjectMemoryTransferActionReadTurnBlobs,
		core.ProjectMemoryTransferActionReadSnapshotPage,
		core.ProjectMemoryTransferActionBeginUpload,
		core.ProjectMemoryTransferActionAppendUpload,
		core.ProjectMemoryTransferActionAbort:
		return turnMemoryMutationNone
	}
	return turnMemoryMutationNone
}

// turnMemoryBusyForSuspend consumes a declined turn-memory delivery upload
// (and its spent delta snapshot) and returns the protocol's Busy answer
// without touching disk or spoiling the live idle-suspend reservation.
func turnMemoryBusyForSuspend(kind turnMemoryMutationKind, transfer *connectionProjectMemoryTransfer) core.RelayResponseBody {
	switch kind {
	case turnMemoryMutationNone:
		// The caller declines only a turn-memory mutation.
	case turnMemoryMutationStart:
		return core.RelayResponseBodyOk{
			Payload: core.RelayResponsePayloadProjectMemoryTransfer{
				Result: core.ProjectMemoryTransferResultBusy{},
			},
		}
	case turnMemoryMutationDeliver:
		if upload, ok := transfer.active.(*activeProjectMemoryTransferUpload); ok {
			transfer.active = nil
			if _, delta := upload.kind.(core.ProjectMemoryUploadKindDeliverDelta); delta {
				transfer.frozenTurn = nil
			}
		}
		return core.RelayResponseBodyOk{
			Payload: core.RelayResponsePayloadProjectMemoryTransfer{
				Result: core.ProjectMemoryTransferResultDelivered{
					Outcome: core.ProjectMemoryDeliveryOutcomeBusy,
				},
			},
		}
	}
	panic(fmt.Sprintf("unexpected turn-memory mutation kind %d", kind))
}

func applyProjectMemoryRequest(memory *core.ProjectMemoryLaunchConfig, request core.RelayRequest) (core.RelayResponsePayload, error) {
	replica := core.NewProjectMemoryStore(memory.Root)
	baseline := core.NewProjectMemoryStore(memory.BaselineRoot)
	switch request := request.(type) {
	case core.RelayRequestProjectMemorySnapshot:
		baselineSnapshot, err := baseline.Snapshot()
		if err != nil {
			return nil, err
		}
		baselineTree, err := core.ProjectMemoryWireTreeEncode(baselineSnapshot, core.RelayProtocolVersion)
		if err != nil {
			return nil, err
		}
		replicaSnapshot, err := replica.Snapshot()
		if err != nil {
			return nil, err
		}
		replicaTree, err := core.ProjectMemoryWireTreeEncode(replicaSnapshot, core.RelayProtocolVersion)
		if err != nil {
			return nil, err
		}
		return core.RelayResponsePayloadProjectMemorySnapshot{Baseline: baselineTree, Replica: replicaTree}, nil
	case core.RelayRequestInstallProjectMemorySnapshot:
		snapshot, err := core.ProjectMemoryWireTreeDecode(request.Snapshot)
		if err != nil {
			return nil, err
		}
		if _, err := replica.InstallSnapshot(&snapshot); err != nil {
			return nil, err
		}
		if _, err := baseline.InstallSnapshot(&snapshot); err != nil {
			return nil, err
		}
		return core.RelayResponsePayloadProjectMemorySnapshotInstalled{}, nil
	case core.RelayRequestReplaceProjectMemoryTree:
		currentReplica, err := replica.Snapshot()
		if err != nil {
			return nil, err
		}
		if currentReplica.Version() != request.ExpectedReplica {
			return core.RelayResponsePayloadProjectMemoryTreeReplaced{
				Outcome: core.ReplicaReplaceOutcomeReplicaChanged,
			}, nil
		}
		tree, err := core.ProjectMemoryWireTreeDecode(request.Tree)
		if err != nil {
			return nil, err
		}
		if _, err := replica.ReplaceTree(&tree); err != nil {
			return nil, err
		}
		if _, err := baseline.ReplaceTree(&tree); err != nil {
			return nil, err
		}
		return core.RelayResponsePayloadProjectMemoryTreeReplaced{
			Outcome: core.ReplicaReplaceOutcomeReplaced,
		}, nil
	default:
		return nil, fmt.Errorf("%s is not a project memory request", core.RelayRequestMethodName(request))
	}
}

// applyCredentialRequest applies request with the GitHub token in the
// harness home (Rust: cfg(test)).
func applyCredentialRequest(endpoint *CredentialEndpoint, request core.RelayRequest) (core.RelayResponsePayload, error) {
	return applyCredentialRequestAt(endpoint, filepath.Join(endpoint.Home, "github-token"), request)
}

func applyCredentialRequestAt(endpoint *CredentialEndpoint, githubTokenPath string, request core.RelayRequest) (core.RelayResponsePayload, error) {
	slopcopLoginPath := filepath.Join(endpoint.Home, core.LoginFile)
	stateOf := func(snapshot core.CredentialSnapshot, err error) (core.RelayResponsePayload, error) {
		if err != nil {
			return nil, err
		}
		return credentialStatePayload(&snapshot), nil
	}
	switch request := request.(type) {
	case core.RelayRequestAwsCredentialsState:
		return stateOf(core.AwsCredentialsState(endpoint.Home))
	case core.RelayRequestAwsCredentialsScope:
		scope, err := core.AwsCredentialsScope(endpoint.Home)
		if err != nil {
			return nil, err
		}
		profile, staged, err := core.AwsCredentialsStagedProfile(endpoint.Home)
		if err != nil {
			return nil, err
		}
		payload := core.RelayResponsePayloadAwsCredentialsScope{Scope: scope}
		if staged {
			payload.Profile = &profile
		}
		return payload, nil
	case core.RelayRequestRemoveAwsCredentials:
		return stateOf(core.AwsCredentialsRemove(endpoint.Home))
	case core.RelayRequestSlopcopLoginState:
		snapshot, _, err := core.ReadLogin(slopcopLoginPath)
		return stateOf(snapshot, err)
	case core.RelayRequestInstallSlopcopLogin:
		if len(request.Data) > core.MaxLoginBytes*2 {
			return nil, fmt.Errorf("slopcop login is above the %d byte limit", core.MaxLoginBytes)
		}
		decoded, err := base64.StdEncoding.DecodeString(request.Data)
		if err != nil {
			return nil, fmt.Errorf("decode slopcop login payload: %w", err)
		}
		return stateOf(core.WriteLogin(slopcopLoginPath, decoded))
	case core.RelayRequestRemoveSlopcopLogin:
		if err := core.RemoveLogin(slopcopLoginPath); err != nil {
			return nil, err
		}
		return stateOf(core.CredentialSnapshotAbsent(), nil)
	case core.RelayRequestInstallAwsCredentials:
		if len(request.Data) > core.MaxCredentialBytes*2 {
			return nil, fmt.Errorf("AWS credential payload is above the %d byte limit", core.MaxCredentialBytes)
		}
		decoded, err := base64.StdEncoding.DecodeString(request.Data)
		if err != nil {
			return nil, fmt.Errorf("decode AWS credential payload: %w", err)
		}
		credentials, err := core.AwsCredentialsDecode(decoded)
		if err != nil {
			return nil, err
		}
		return stateOf(credentials.WithScope(request.Scope).Install(endpoint.Home, endpoint.Home))
	case core.RelayRequestCredentialState:
		snapshot, _, err := core.ReadCredentialFile(endpoint.Harness, endpoint.Marker)
		return stateOf(snapshot, err)
	case core.RelayRequestReadCredentials:
		snapshot, data, err := core.ReadCredentialFile(endpoint.Harness, endpoint.Marker)
		if err != nil {
			return nil, err
		}
		if !snapshot.Present {
			return nil, fmt.Errorf("session has no %s credentials", endpoint.Marker)
		}
		return core.RelayResponsePayloadCredentials{Data: base64.StdEncoding.EncodeToString(data)}, nil
	case core.RelayRequestInstallCredentials:
		if !endpoint.Harness.KeepsLoginsInDatabase() {
			return nil, errors.New("file credential installs must use the async destination-owned install path")
		}
		if len(request.Data) > core.MaxCredentialBytes*2 {
			return nil, fmt.Errorf("credential payload is above the %d byte limit", core.MaxCredentialBytes)
		}
		decoded, err := base64.StdEncoding.DecodeString(request.Data)
		if err != nil {
			return nil, fmt.Errorf("decode credential payload: %w", err)
		}
		if err := core.WriteCredentialFile(endpoint.Harness, endpoint.Marker, decoded); err != nil {
			return nil, err
		}
		return stateOf(core.CredentialSnapshotOf(endpoint.Harness, decoded), nil)
	case core.RelayRequestSkillsState:
		archive, err := core.CollectSkills(endpoint.Harness, endpoint.Home)
		if err != nil {
			return nil, err
		}
		state := archive.State()
		return skillsStatePayload(&state), nil
	case core.RelayRequestInstallSkills:
		// Base64 inflates by a third; rejecting early keeps a hostile
		// controller from making the worker buffer an endless frame.
		if len(request.Data) > core.MaxSkillsArchiveBytes*2 {
			return nil, fmt.Errorf("skills payload is above the %d byte archive limit", core.MaxSkillsArchiveBytes)
		}
		decoded, err := base64.StdEncoding.DecodeString(request.Data)
		if err != nil {
			return nil, fmt.Errorf("decode skills payload: %w", err)
		}
		archive, err := core.DecodeSkillsArchive(decoded)
		if err != nil {
			return nil, err
		}
		if err := core.InstallSkills(endpoint.Harness, endpoint.Home, &archive); err != nil {
			return nil, err
		}
		installed, err := core.CollectSkills(endpoint.Harness, endpoint.Home)
		if err != nil {
			return nil, err
		}
		state := installed.State()
		return skillsStatePayload(&state), nil
	case core.RelayRequestGithubTokenState:
		snapshot, _, err := core.ReadGithubToken(githubTokenPath)
		if err != nil {
			return nil, err
		}
		return githubTokenStatePayload(&snapshot), nil
	case core.RelayRequestInstallGithubToken:
		if endpoint.NoGithubCredentials {
			return nil, errors.New("GitHub credentials are disabled for this session")
		}
		if len(request.Data) > core.MaxGithubTokenBytes*2 {
			return nil, fmt.Errorf("GitHub token is above the %d byte limit", core.MaxGithubTokenBytes)
		}
		decoded, err := base64.StdEncoding.DecodeString(request.Data)
		if err != nil {
			return nil, fmt.Errorf("decode GitHub token payload: %w", err)
		}
		snapshot, err := core.WriteGithubToken(githubTokenPath, decoded)
		if err != nil {
			return nil, err
		}
		return githubTokenStatePayload(&snapshot), nil
	case core.RelayRequestRemoveGithubToken:
		if err := core.RemoveGithubToken(githubTokenPath); err != nil {
			return nil, err
		}
		absent := core.GithubTokenSnapshotAbsent()
		return githubTokenStatePayload(&absent), nil
	default:
		return nil, fmt.Errorf("%s is not a credential, GitHub token, or skills request", core.RelayRequestMethodName(request))
	}
}

func skillsStatePayload(state *core.SkillsSyncState) core.RelayResponsePayload {
	return core.RelayResponsePayloadSkillsState{Present: state.Present, Fingerprint: state.Fingerprint}
}

func credentialStatePayload(snapshot *core.CredentialSnapshot) core.RelayResponsePayload {
	return core.RelayResponsePayloadCredentialState{
		Present:          snapshot.Present,
		Fingerprint:      snapshot.Fingerprint,
		FreshnessEpochMs: snapshot.FreshnessEpochMs,
	}
}

func githubTokenStatePayload(snapshot *core.GithubTokenSnapshot) core.RelayResponsePayload {
	return core.RelayResponsePayloadGithubTokenState{Present: snapshot.Present, Fingerprint: snapshot.Fingerprint}
}

// encodeResponse is one response frame: its JSON, as serde_json writes it,
// and a newline.
func encodeResponse(response *core.RelayResponseEnvelope) ([]byte, error) {
	data, err := encodeFrame(response)
	if len(data) > core.MaxFrameBytes {
		return nil, errors.New("relay response frame is too large")
	}
	return data, err
}

func encodeFrame(value any) ([]byte, error) {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	// Encode ends the frame with its newline.
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

// writeResponse writes one response frame.
func writeResponse(writer io.Writer, response *core.RelayResponseEnvelope) error {
	encoded, err := encodeResponse(response)
	if err != nil {
		return err
	}
	_, err = writer.Write(encoded)
	return err
}

// writeLoggedResponse writes a response, logging it when it is an error.
// Protocol rejections are ordinary responses rather than Go errors, so the
// socket loop must log them explicitly. Keep this next to the write boundary
// so every request route (including credentials and old protocol methods)
// gets the same session and operation context.
func writeLoggedResponse(writer io.Writer, response *core.RelayResponseEnvelope, sessionID, operation string) error {
	logResponseError(response, sessionID, operation)
	return writeResponse(writer, response)
}

// tryWriteLoggedResponse writes a response without waiting for the peer:
// false when the socket's buffer filled before the frame was written, which
// the peer's backpressure causes (Rust: LocalWriteHalf::try_write).
func tryWriteLoggedResponse(stream net.Conn, response *core.RelayResponseEnvelope, sessionID, operation string) (bool, error) {
	logResponseError(response, sessionID, operation)
	encoded, err := encodeResponse(response)
	if err != nil {
		return false, err
	}
	written := 0
	for written < len(encoded) {
		count, err := tryWriteStream(stream, encoded[written:])
		switch {
		case err == nil && count == 0:
			return false, fmt.Errorf("peer closed relay connection before accepting %s reply", operation)
		case err == nil:
			written += count
		case errors.Is(err, errStreamWouldBlock):
			slog.Warn("relay reply blocked by peer", "session_id", sessionID, "operation", operation,
				"request_id", response.RequestID, "written", written, "total", len(encoded))
			return false, nil
		default:
			return false, err
		}
	}
	return true, nil
}

func logResponseError(response *core.RelayResponseEnvelope, sessionID, operation string) {
	if failure, ok := response.Body.(core.RelayResponseBodyError); ok {
		slog.Warn("relay request returned an error",
			"session_id", sessionID,
			"operation", operation,
			"request_id", response.RequestID,
			"protocol_version", response.ProtocolVersion,
			"relay_error_code", string(failure.Error.Code),
			"relay_retryable", failure.Error.Retryable,
			"error_message", failure.Error.Message)
	}
}
