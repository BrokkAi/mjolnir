// Port of mj-worker/src/relay/requests.rs.
//
// Answers relay request envelopes.

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// quiescedRequest is how a wire request is admitted by a relay that has
// quiesced.
type quiescedRequest int

const (
	// quiescedRequestInspect reads and is answered as usual.
	quiescedRequestInspect quiescedRequest = iota
	// quiescedRequestRetry may repeat an answer already given.
	quiescedRequestRetry
	// quiescedRequestMutateHousekeeping changes state outside the journal.
	quiescedRequestMutateHousekeeping
	// quiescedRequestMutateArchivedState changes state a checkpoint archives.
	quiescedRequestMutateArchivedState
)

// projectMemoryTransferMutates is whether a transfer action changes the
// shared project-memory tree.
func projectMemoryTransferMutates(action core.ProjectMemoryTransferAction) bool {
	switch action.(type) {
	case core.ProjectMemoryTransferActionCommitUpload, core.ProjectMemoryTransferActionBeginTurnSnapshot,
		core.ProjectMemoryTransferActionBeginTurnManifest:
		return true
	case core.ProjectMemoryTransferActionBeginSnapshot,
		core.ProjectMemoryTransferActionReadTurnBlobs,
		core.ProjectMemoryTransferActionReadSnapshotPage,
		core.ProjectMemoryTransferActionBeginUpload,
		core.ProjectMemoryTransferActionAppendUpload,
		core.ProjectMemoryTransferActionAbort:
		return false
	}
	panic(fmt.Sprintf("unclassified project memory transfer action %T", action))
}

// quiescedRequestClass classifies every wire request so a new variant must
// choose an admission rule.
func quiescedRequestClass(request core.RelayRequest) quiescedRequest {
	switch request := request.(type) {
	case core.RelayRequestProjectMemoryTransfer:
		if projectMemoryTransferMutates(request.Action) {
			return quiescedRequestMutateArchivedState
		}
		return quiescedRequestInspect
	case core.RelayRequestRequestQuiesce,
		core.RelayRequestSubmit,
		core.RelayRequestSubmitPeerMailbox:
		return quiescedRequestRetry
	case core.RelayRequestWorkerLogReports, core.RelayRequestCrashReports,
		core.RelayRequestHello,
		core.RelayRequestStatus,
		core.RelayRequestAttach,
		core.RelayRequestAcknowledge,
		core.RelayRequestReadSyncRange,
		core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync,
		core.RelayRequestReleaseSync,
		core.RelayRequestCommandRetentionStatus,
		core.RelayRequestBeginLiveBaseline,
		core.RelayRequestReadLiveBaselinePage,
		core.RelayRequestAbortLiveBaseline,
		core.RelayRequestReadQueuedCommand,
		core.RelayRequestReadCheckpointMailbox,
		core.RelayRequestReadCheckpointQuotaInput,
		core.RelayRequestReadCheckpointMailboxPage,
		core.RelayRequestReadCheckpointNativeUse,
		core.RelayRequestReadPendingElicitation,
		core.RelayRequestAttachmentPresent,
		core.RelayRequestReadAttachment,
		core.RelayRequestFileAttachmentPresent,
		core.RelayRequestReadFileAttachment,
		core.RelayRequestProjectMemorySnapshot,
		core.RelayRequestCpuUsage,
		// The terminal registry admits new shells and input on the
		// relay writer. Output remains readable during quiescence.
		core.RelayRequestSessionTerminal,
		core.RelayRequestCredentialState,
		core.RelayRequestReadCredentials,
		core.RelayRequestReadRetiredLogins,
		core.RelayRequestListPinnedFinishedKeys,
		core.RelayRequestSkillsState,
		core.RelayRequestGithubTokenState,
		core.RelayRequestAwsCredentialsState,
		core.RelayRequestAwsCredentialsScope,
		core.RelayRequestSlopcopLoginState,
		core.RelayRequestSubagentRequests,
		core.RelayRequestWaitForChange,
		core.RelayRequestHistoryQuery,
		core.RelayRequestHistoryRequests,
		core.RelayRequestGuardianRequests:
		return quiescedRequestInspect
	case core.RelayRequestPollSubagentQueue:
		if request.Acknowledged == nil {
			return quiescedRequestInspect
		}
		return quiescedRequestMutateHousekeeping
	case core.RelayRequestClaimSubagentRequests,
		core.RelayRequestAntigravityStop,
		core.RelayRequestHoldInPlaceMoveDispatch,
		core.RelayRequestDiscardHeldMoveCommands,
		core.RelayRequestSubmitFront,
		core.RelayRequestReleaseInPlaceMoveDispatch,
		core.RelayRequestRestartHarnessInPlace,
		core.RelayRequestUpdateCommandRetention,
		core.RelayRequestDrainMailbox,
		core.RelayRequestAckMailbox,
		core.RelayRequestRetireFinishedKeys,
		core.RelayRequestReserveIdle,
		core.RelayRequestReserveSuspendIdle,
		core.RelayRequestAckRetiredLogin,
		core.RelayRequestInstallCredentials,
		core.RelayRequestInstallSkills,
		core.RelayRequestInstallGithubToken,
		core.RelayRequestRemoveGithubToken,
		core.RelayRequestInstallAwsCredentials,
		core.RelayRequestRemoveAwsCredentials,
		core.RelayRequestInstallSlopcopLogin,
		core.RelayRequestRemoveSlopcopLogin,
		core.RelayRequestRespondElicitation,
		core.RelayRequestStopBackgroundTask,
		core.RelayRequestSetOperatorAway,
		core.RelayRequestSetSubagentAdmission:
		return quiescedRequestMutateHousekeeping
	case core.RelayRequestInstallAttachment,
		core.RelayRequestInstallFileAttachment,
		core.RelayRequestInstallPromptContext,
		core.RelayRequestInstallProjectMemorySnapshot,
		core.RelayRequestReplaceProjectMemoryTree,
		core.RelayRequestCompleteHistoryRequest,
		core.RelayRequestCompleteGuardianRequest,
		core.RelayRequestCompleteSubagentRequest:
		return quiescedRequestMutateArchivedState
	case core.RelayRequestReviewer:
		switch request.Request.(type) {
		case core.ReviewerRequestResolveRepositories:
			return quiescedRequestInspect
		case core.ReviewerRequestCaptureDelta,
			core.ReviewerRequestRecordReviewed,
			core.ReviewerRequestRecordOverridden,
			core.ReviewerRequestSetReviewBase:
			return quiescedRequestMutateArchivedState
		}
		panic(fmt.Sprintf("unclassified reviewer request %T", request.Request))
	}
	panic(fmt.Sprintf("unclassified relay request %T", request))
}

// requestMutationAdmission controls how a wire mutation interacts with the
// quiescence gate and a live checkpoint cut.
type requestMutationAdmission int

const (
	requestMutationHousekeeping requestMutationAdmission = iota
	requestMutationArchivedState
	requestMutationTurnMemory
)

// requestMutationGuard is Rust's Arc<requestMutationGuard>: an admitted
// mutation of state outside the relay. Every holder calls release once; the
// last release invalidates the live checkpoint cut when the mutation spoils
// it, then leaves the gate.
type requestMutationGuard struct {
	mu   sync.Mutex
	refs int
	// guard is the admission under the cell's mutation gate.
	guard *quiesceMutationGuard
	// spoilOnDrop is the cell whose cut the last release spoils.
	spoilOnDrop *RelayCell
	// preserveSuspendReservation keeps an earlier admitted turn-memory
	// mutation's completion from spoiling a live idle-suspend reservation.
	preserveSuspendReservation bool
}

// clone is Arc::clone: another holder of the same admission.
func (g *requestMutationGuard) clone() *requestMutationGuard {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refs++
	return g
}

// release is dropping one Arc. The last one spoils the checkpoint cut, when
// the mutation asked for that, on the relay writer before it releases the
// gate.
func (g *requestMutationGuard) release() {
	g.mu.Lock()
	g.refs--
	last := g.refs == 0
	relay, guard, preserveSuspend := g.spoilOnDrop, g.guard, g.preserveSuspendReservation
	if last {
		g.spoilOnDrop, g.guard, g.preserveSuspendReservation = nil, nil, false
	}
	g.mu.Unlock()
	if !last || guard == nil {
		return
	}
	if relay == nil {
		guard.release()
		return
	}
	relay.WriteDetached(func(state *DurableRelay) {
		defer guard.release()
		if preserveSuspend && state.readyBarrierIsSuspendReservation() {
			return
		}
		if err := state.spoilCheckpointCut(); err != nil {
			slog.Warn("could not invalidate checkpoint cut after archived-state mutation", "error", err)
		}
	})
}

// spoilOnRelease marks a reservation as an archived-state mutation.
func (g *requestMutationGuard) spoilOnRelease(c *RelayCell) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.spoilOnDrop = c
}

// admitRequestMutation admits a mutation under the gate. For archived-state
// mutations it first checks quiescence and invalidates any live checkpoint cut
// on the relay writer; the cut is invalidated again when the guard is released.
// For turn-memory mutations it declines with busyForSuspend when an
// idle-suspend reservation is already live, and otherwise preserves a later
// idle-suspend reservation on final release so RequestQuiesce can drain the
// in-flight write cleanly. ctx ends the wait for the writer, not the write,
// which still releases its hold on the gate.
func (c *RelayCell) admitRequestMutation(ctx context.Context, admission requestMutationAdmission) (*requestMutationGuard, *core.RelayResponseBody, bool) {
	errorBody := func(code core.RelayErrorCode, message string) *core.RelayResponseBody {
		var body core.RelayResponseBody = core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code:    code,
			Message: message,
		}}
		return &body
	}
	guard := c.mutationGate.tryEnter()
	if guard == nil {
		return nil, errorBody(core.RelayErrorCodeInvalidState, "relay session is quiescing"), false
	}
	spoilCut := admission != requestMutationHousekeeping
	if spoilCut {
		type writerOutcome struct {
			refusal        *core.RelayResponseBody
			busyForSuspend bool
		}
		held := guard.clone()
		var reply *relayReply[writerOutcome]
		if c.writer != nil {
			reply = newRelayReply[writerOutcome](c.writer)
		}
		submitErr := c.submit(&relayWrite{op: func(relay *DurableRelay) func() {
			defer held.release()
			var outcome writerOutcome
			switch {
			case relay.isQuiesced():
				outcome.refusal = errorBody(core.RelayErrorCodeInvalidState, "relay session is quiescing")
			case admission == requestMutationTurnMemory && relay.hasLiveSuspendReservation():
				outcome.busyForSuspend = true
			default:
				if err := relay.spoilCheckpointCut(); err != nil {
					outcome.refusal = errorBody(core.RelayErrorCodeInternal, err.Error())
				}
			}
			return func() { reply.value <- outcome }
		}})
		if submitErr != nil {
			held.release()
			guard.release()
			return nil, errorBody(core.RelayErrorCodeInternal, submitErr.Error()), false
		}
		var outcome writerOutcome
		select {
		case outcome = <-reply.value:
		case <-reply.exited:
			select {
			case outcome = <-reply.value:
			default:
				guard.release()
				return nil, errorBody(core.RelayErrorCodeInternal, RelayWriterClosed{}.Error()), false
			}
		case <-ctx.Done():
			guard.release()
			return nil, errorBody(core.RelayErrorCodeInternal, ctx.Err().Error()), false
		}
		if outcome.busyForSuspend {
			guard.release()
			return nil, nil, true
		}
		if outcome.refusal != nil {
			guard.release()
			return nil, outcome.refusal, false
		}
	}
	result := &requestMutationGuard{
		refs:                       1,
		guard:                      guard,
		preserveSuspendReservation: admission == requestMutationTurnMemory,
	}
	if spoilCut {
		result.spoilOnDrop = c
	}
	return result, nil, false
}

// reserveIdleAfterAntigravityRefresh validates the authoritative scan and
// reserves its idle state under one lock: a reservation not already
// answered is refused unless a scan synchronized to the current hook epoch
// was accepted. syncedEpoch is that scan's epoch, or nil.
func (r *DurableRelay) reserveIdleAfterAntigravityRefresh(envelope core.RelayRequestEnvelope, syncedEpoch *uint64, preparation core.HarnessPreparation) core.RelayResponseEnvelope {
	if body := r.envelopeRejection(&envelope); body != nil {
		return core.RelayResponseEnvelope{
			RequestID:       envelope.RequestID,
			ProtocolVersion: envelope.ProtocolVersion,
			Body:            body,
		}
	}
	var commandID string
	switch reserve := envelope.Request.(type) {
	case core.RelayRequestReserveIdle:
		commandID = reserve.CommandID
	case core.RelayRequestReserveSuspendIdle:
		commandID = reserve.CommandID
	case core.RelayRequestWorkerLogReports, core.RelayRequestCrashReports, core.RelayRequestAbortLiveBaseline, core.RelayRequestRetireFinishedKeys, core.RelayRequestListPinnedFinishedKeys, core.RelayRequestAckMailbox, core.RelayRequestAckRetiredLogin, core.RelayRequestAcknowledge, core.RelayRequestAntigravityStop, core.RelayRequestAttach, core.RelayRequestAttachmentPresent, core.RelayRequestAwsCredentialsScope, core.RelayRequestAwsCredentialsState, core.RelayRequestBeginLiveBaseline, core.RelayRequestClaimSubagentRequests, core.RelayRequestCommandRetentionStatus, core.RelayRequestCompleteGuardianRequest, core.RelayRequestCompleteHistoryRequest, core.RelayRequestCompleteSubagentRequest, core.RelayRequestCpuUsage, core.RelayRequestCredentialState, core.RelayRequestDiscardHeldMoveCommands, core.RelayRequestDrainMailbox, core.RelayRequestFileAttachmentPresent, core.RelayRequestGithubTokenState, core.RelayRequestGuardianRequests, core.RelayRequestHello, core.RelayRequestHistoryQuery, core.RelayRequestHistoryRequests, core.RelayRequestHoldInPlaceMoveDispatch, core.RelayRequestInstallAttachment, core.RelayRequestInstallAwsCredentials, core.RelayRequestInstallCredentials, core.RelayRequestInstallFileAttachment, core.RelayRequestInstallGithubToken, core.RelayRequestInstallProjectMemorySnapshot, core.RelayRequestInstallPromptContext, core.RelayRequestInstallSkills, core.RelayRequestInstallSlopcopLogin, core.RelayRequestPollSubagentQueue, core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync, core.RelayRequestProjectMemorySnapshot, core.RelayRequestProjectMemoryTransfer, core.RelayRequestReadAttachment, core.RelayRequestReadCheckpointMailbox, core.RelayRequestReadCheckpointMailboxPage, core.RelayRequestReadCheckpointNativeUse, core.RelayRequestReadCheckpointQuotaInput, core.RelayRequestReadCredentials, core.RelayRequestReadFileAttachment, core.RelayRequestReadLiveBaselinePage, core.RelayRequestReadPendingElicitation, core.RelayRequestReadQueuedCommand, core.RelayRequestReadRetiredLogins, core.RelayRequestReadSyncRange, core.RelayRequestReleaseInPlaceMoveDispatch, core.RelayRequestReleaseSync, core.RelayRequestRemoveAwsCredentials, core.RelayRequestRemoveGithubToken, core.RelayRequestRemoveSlopcopLogin, core.RelayRequestReplaceProjectMemoryTree, core.RelayRequestRequestQuiesce, core.RelayRequestRespondElicitation, core.RelayRequestRestartHarnessInPlace, core.RelayRequestReviewer, core.RelayRequestSessionTerminal, core.RelayRequestSetOperatorAway, core.RelayRequestSetSubagentAdmission, core.RelayRequestSkillsState, core.RelayRequestSlopcopLoginState, core.RelayRequestStatus, core.RelayRequestStopBackgroundTask, core.RelayRequestSubagentRequests, core.RelayRequestSubmit, core.RelayRequestSubmitFront, core.RelayRequestSubmitPeerMailbox, core.RelayRequestUpdateCommandRetention, core.RelayRequestWaitForChange:
		panic("unreachable: idle reservation only")
	}
	if r.isQuiesced() {
		return r.Handle(envelope)
	}
	if !r.hasHandledCommand(commandID) &&
		(syncedEpoch == nil ||
			(r.backgroundWork == BackgroundWorkPolicyAntigravityTasks && *syncedEpoch != r.AntigravityHookEpoch())) {
		var payload core.RelayResponsePayload = core.RelayResponsePayloadIdleReservation{}
		if _, suspend := envelope.Request.(core.RelayRequestReserveSuspendIdle); suspend {
			detail := "the Antigravity task inventory changed while suspend was checking it"
			if syncedEpoch == nil {
				detail = "the Antigravity task inventory refresh returned no result"
			}
			payload = core.RelayResponsePayloadSuspendReservation{Refused: core.SuspendBusyReasonUnknownBackgroundWork{Detail: &detail}}
		}
		return core.RelayResponseEnvelope{
			RequestID:       envelope.RequestID,
			ProtocolVersion: envelope.ProtocolVersion,
			Body:            core.RelayResponseBodyOk{Payload: payload},
		}
	}
	return r.handleWithPreparation(envelope, nil, preparation)
}

func (r *DurableRelay) Handle(envelope core.RelayRequestEnvelope) core.RelayResponseEnvelope {
	return r.handleWithAntigravityStopBaseline(envelope, nil)
}

// handleWithAntigravityStopBaseline answers envelope. observedBaselineDigest
// is nil unless the live worker read SQLite before an Antigravity Stop; a
// completed read can report that the row did not exist (a nil inner
// pointer).
func (r *DurableRelay) handleWithAntigravityStopBaseline(envelope core.RelayRequestEnvelope, observedBaselineDigest **[32]byte) core.RelayResponseEnvelope {
	return r.handleWithPreparation(envelope, observedBaselineDigest, nil)
}

// handleWithPreparation answers envelope; an attach it answers reports
// harnessPreparation, which lives outside the relay.
func (r *DurableRelay) handleWithPreparation(envelope core.RelayRequestEnvelope, observedBaselineDigest **[32]byte, harnessPreparation core.HarnessPreparation) core.RelayResponseEnvelope {
	before := r.timing
	method := core.RelayRequestMethodName(envelope.Request)
	requestID := envelope.RequestID
	body, err := r.handleInner(&envelope, observedBaselineDigest, harnessPreparation)
	if err != nil {
		body = core.RelayResponseBodyError{Error: core.RelayProtocolError{
			Code:      core.RelayErrorCodeInternal,
			Message:   err.Error(),
			Retryable: true,
		}}
	}
	// A completed or released barrier ends the hold on the worker's own
	// writes. The request itself already succeeded, so a journal failure here
	// is reported rather than turned into its answer.
	if err := r.settleHeldWrites(); err != nil {
		slog.Error("could not journal writes held behind a checkpoint barrier", "error", err,
			"session_id", r.snapshot.SessionID)
	}
	persists := r.timing.journalAppends - before.journalAppends +
		r.timing.snapshotPersists - before.snapshotPersists
	switch method {
	case "drain_mailbox":
		r.timing.drainMailboxPersists += persists
	case "ack_mailbox":
		r.timing.ackMailboxPersists += persists
	case "acknowledge":
		r.timing.acknowledgeSnapshotPersists += r.timing.snapshotPersists - before.snapshotPersists
	}
	protocolVersion := envelope.ProtocolVersion
	if ok, isOk := body.(core.RelayResponseBodyOk); isOk {
		if hello, isHello := ok.Payload.(core.RelayResponsePayloadHello); isHello {
			protocolVersion = hello.Negotiated
		}
	}
	return core.RelayResponseEnvelope{
		RequestID:       requestID,
		ProtocolVersion: protocolVersion,
		Body:            body,
	}
}

// envelopeRejection is the answer to an envelope the relay refuses before
// handling it, or nil: a usable request ID, protocol negotiation, and a
// method this peer's protocol version admits. takeRawAttach consults the
// same checks so an attach it defers is one the normal path would have
// accepted.
func (r *DurableRelay) envelopeRejection(envelope *core.RelayRequestEnvelope) core.RelayResponseBody {
	if strings.TrimSpace(envelope.RequestID) == "" || len(envelope.RequestID) > 256 {
		return core.RelayError(core.RelayErrorCodeInvalidRequest, "request_id is required", false, nil)
	}
	if hello, ok := envelope.Request.(core.RelayRequestHello); ok {
		writerRange := core.RelayVersionRange{Min: core.RelayProtocolVersion, Max: core.RelayProtocolVersion}
		negotiated, ok := writerRange.Negotiate(hello.Supported)
		if !ok {
			return core.RelayError(
				core.RelayErrorCodeIncompatibleProtocol,
				fmt.Sprintf("controller supports %d-%d, relay supports protocol %d-%d",
					hello.Supported.Min, hello.Supported.Max, writerRange.Min, writerRange.Max),
				false,
				nil,
			)
		}
		var workerBuild *string
		if r.workerBuild != nil {
			build := *r.workerBuild
			workerBuild = &build
		}
		return core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadHello{
			Negotiated:   negotiated,
			RelayVersion: r.relayVersion,
			SessionID:    r.snapshot.SessionID,
			WorkerBuild:  workerBuild,
		}}
	}
	return core.RelayProtocolRejection(envelope)
}

func (r *DurableRelay) handleInner(envelope *core.RelayRequestEnvelope, observedBaselineDigest **[32]byte, harnessPreparation core.HarnessPreparation) (core.RelayResponseBody, error) {
	if body := r.envelopeRejection(envelope); body != nil {
		return body, nil
	}
	if r.isQuiesced() {
		switch quiescedRequestClass(envelope.Request) {
		case quiescedRequestMutateHousekeeping, quiescedRequestMutateArchivedState:
			return core.RelayError(core.RelayErrorCodeInvalidState, "relay session is quiescing", false, nil), nil
		default:
		}
	}
	refused := func(refusal *core.RelayProtocolError) (core.RelayResponseBody, error) {
		return core.RelayResponseBodyError{Error: *refusal}, nil
	}

	var payload core.RelayResponsePayload
	switch request := envelope.Request.(type) {
	case core.RelayRequestHello:
		panic("unreachable: hello is answered by envelopeRejection")
	case core.RelayRequestAntigravityStop:
		if err := r.antigravityStop(request.ConversationID, request.FullyIdle, request.TerminationReason, observedBaselineDigest); err != nil {
			return nil, err
		}
		payload = core.RelayResponsePayloadAntigravityStopObserved{}
	case core.RelayRequestAttach:
		answer, refusal, err := r.attach(request.AfterOrdinal, request.AfterDigest, request.KnownStateDigest, harnessPreparation)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refused(refusal)
		}
		payload = answer
	case core.RelayRequestAcknowledge:
		answer, refusal, err := r.acknowledge(request.ThroughOrdinal, request.ThroughDigest)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refused(refusal)
		}
		payload = answer
	case core.RelayRequestSubmitPeerMailbox:
		answer, refusal, err := r.submitPeerMailbox(request.CommandID, request.Event, request.AfterEventKeys)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refused(refusal)
		}
		payload = answer
	case core.RelayRequestClaimSubagentRequests:
		// Claims are durable queue state, not relay state; the worker socket
		// dispatcher serves them through SubagentEndpoint.
		return core.RelayError(core.RelayErrorCodeInvalidState,
			"sub-agent request claims are served by the sub-agent endpoint", false, nil), nil
	case core.RelayRequestSubmit:
		answer, refusal, err := r.submitCommand(request.CommandID, request.Command)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refused(refusal)
		}
		payload = answer
	case core.RelayRequestHoldInPlaceMoveDispatch:
		answer, refusal, err := r.holdInPlaceMoveDispatch(request.OperationID, request.ExpectedStoreID)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refused(refusal)
		}
		payload = answer
	case core.RelayRequestDiscardHeldMoveCommands:
		answer, refusal, err := r.discardHeldMoveCommands(request.OperationID, request.ExpectedStoreID, request.CommandIDs)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refused(refusal)
		}
		payload = answer
	case core.RelayRequestSubmitFront:
		answer, refusal, err := r.submitFrontCommand(request.OperationID, request.ExpectedStoreID, request.CommandID, request.Command)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refused(refusal)
		}
		payload = answer
	case core.RelayRequestReleaseInPlaceMoveDispatch:
		answer, refusal, err := r.releaseInPlaceMoveDispatch(request.OperationID, request.ExpectedStoreID, request.ExpectedHarnessRestarted)
		if err != nil {
			return nil, err
		}
		if refusal != nil {
			return refused(refusal)
		}
		payload = answer
	case core.RelayRequestRestartHarnessInPlace:
		return core.RelayError(core.RelayErrorCodeInvalidRequest,
			"restart_harness_in_place is handled by the worker runtime", false, nil), nil
	case core.RelayRequestReadQueuedCommand:
		// One admitted command is bounded by RelayCommandByteBudget,
		// independently of the total size of the durable queue.
		queued := core.RelayResponsePayloadQueuedCommand{}
		if dispatch, ok := r.snapshot.Dispatches[request.CommandID]; ok && core.RelayCommandIsQueueEntry(dispatch.Command) {
			queued.Command = dispatch.Command
		}
		if handled, ok := r.snapshot.HandledCommands[request.CommandID]; ok {
			accepted := handled.AcceptedOrdinal
			queued.AcceptedOrdinal = &accepted
		}
		payload = queued
	case core.RelayRequestReadCheckpointMailbox:
		mailbox, refusal, err := r.checkpointMailbox(request.BarrierCommandID, &request.Cut)
		if err != nil {
			return nil, err
		}
		if refusal != "" {
			return core.RelayError(core.RelayErrorCodeInvalidState, refusal, false, nil), nil
		}
		if envelope.ProtocolVersion < core.RelayCheckpointQuotaInputProtocol &&
			(len(r.snapshot.QuotaInterruptedInput) > 0 || len(r.snapshot.QuotaPromptContexts) > 0 ||
				len(r.snapshot.FrozenPromptContexts) > 0 || len(r.snapshot.SteeredPromptContexts) > 0) {
			return core.RelayError(core.RelayErrorCodeInvalidState,
				"controller cannot preserve quota-interrupted input at this checkpoint", false, nil), nil
		}
		payload = core.RelayResponsePayloadCheckpointMailbox{Mailbox: mailbox}
	case core.RelayRequestReadCheckpointQuotaInput:
		if _, _, refusal := r.checkpointNativeUse(request.BarrierCommandID, &request.Cut); refusal != "" {
			return core.RelayError(core.RelayErrorCodeInvalidState,
				"the relay is no longer at this checkpoint cut", false, nil), nil
		}
		answer, failure, err := r.checkpointQuotaInputPage(envelope, request.Offset)
		if err != nil {
			return nil, err
		}
		if failure != nil {
			return failure, nil
		}
		payload = answer
	case core.RelayRequestReadCheckpointMailboxPage:
		text, refusal, err := r.checkpointMailboxReadText(request.BarrierCommandID, &request.Cut)
		if err != nil {
			return nil, err
		}
		if refusal != "" {
			return core.RelayError(core.RelayErrorCodeInvalidState, refusal, false, nil), nil
		}
		if request.Offset > uint64(len(text)) || !relayIsCharBoundary(text, int(request.Offset)) {
			return core.RelayError(core.RelayErrorCodeInvalidRequest, "invalid checkpoint mailbox offset", false, nil), nil
		}
		answer, refusal, err := checkpointMailboxPage(text, int(request.Offset), envelope.RequestID, envelope.ProtocolVersion)
		if err != nil {
			return nil, err
		}
		if refusal != "" {
			return core.RelayError(core.RelayErrorCodeInvalidState, refusal, false, nil), nil
		}
		payload = answer
	case core.RelayRequestReadCheckpointNativeUse:
		evidence, pendingContext, refusal := r.checkpointNativeUse(request.BarrierCommandID, &request.Cut)
		if refusal != "" {
			return core.RelayError(core.RelayErrorCodeInvalidState, refusal, false, nil), nil
		}
		answer, failure, err := checkpointNativeUsePage(envelope, request.PendingContextOffset, evidence, pendingContext)
		if err != nil {
			return nil, err
		}
		if failure != nil {
			return failure, nil
		}
		payload = answer
	case core.RelayRequestReadPendingElicitation:
		pending := core.RelayResponsePayloadPendingElicitation{}
		if body := r.snapshot.PendingElicitations[request.ElicitationID]; body != nil {
			question := *body
			pending.Request = &question
		}
		payload = pending
	case core.RelayRequestBeginLiveBaseline, core.RelayRequestReadLiveBaselinePage, core.RelayRequestAbortLiveBaseline:
		return nil, errors.New("live baseline download requires its owning connection")
	case core.RelayRequestCommandRetentionStatus:
		payload = core.RelayResponsePayloadCommandRetentionState{
			LegacyPending: r.snapshot.LegacyCommandRetention,
			OperationIds:  slices.Sorted(maps.Keys(r.snapshot.CommandRetention)),
		}
	case core.RelayRequestUpdateCommandRetention:
		if !request.ReconcileLegacy || r.snapshot.LegacyCommandRetention {
			next := relayStagedSnapshot(&r.snapshot)
			if operationID := request.OperationID; operationID != nil {
				if err := validateIdentifier(*operationID, "retention operation id"); err != nil {
					return nil, err
				}
				if len(request.CommandIds) == 0 {
					delete(next.CommandRetention, *operationID)
				} else {
					if next.CommandRetention == nil {
						next.CommandRetention = map[string][]string{}
					}
					next.CommandRetention[*operationID] = slices.Clone(request.CommandIds)
				}
			} else if !request.ReconcileLegacy || len(request.CommandIds) != 0 {
				return nil, errors.New("retention requires an operation identity")
			}
			// This publication precedes any following Submit on the
			// connection. A stale upgrade reconciliation becomes a no-op after
			// this point. Operation pin updates do not own the upgrade hold: a
			// different pending Move may still need reconciliation.
			if request.ReconcileLegacy {
				next.LegacyCommandRetention = false
			}
			if err := r.commitSnapshot(next); err != nil {
				return nil, err
			}
		}
		payload = core.RelayResponsePayloadCommandRetentionUpdated{}
	case core.RelayRequestCrashReports:
		if request.After != "" && core.ValidateSessionID(request.After) != nil {
			return core.RelayError(core.RelayErrorCodeInvalidRequest, "invalid crash reports cursor", false, nil), nil
		}
		answer, err := r.crashReports(envelope, request)
		if err != nil {
			return nil, err
		}
		payload = answer
	case core.RelayRequestStatus:
		state := r.OperationalState()
		if err := core.EnsureSerializedBudget(state, core.RelayStateByteBudget, "relay operational state"); err != nil {
			return nil, err
		}
		payload = core.RelayResponsePayloadStatus{State: state}
	case core.RelayRequestDrainMailbox:
		answer, err := r.drainMailboxWithInitialSteps(request.HookEvent, request.ConversationID, request.InitialNumSteps)
		if err != nil {
			return nil, err
		}
		payload = answer
	case core.RelayRequestAckMailbox:
		answer, err := r.ackMailbox(request.LeaseID)
		if err != nil {
			return nil, err
		}
		payload = answer
	case core.RelayRequestListPinnedFinishedKeys:
		pins, next, err := r.snapshot.FinishedKeyPage(request.AfterKey)
		if err != nil {
			return nil, err
		}
		payload = core.RelayResponsePayloadPinnedFinishedKeys{Pins: pins, NextAfter: next}
	case core.RelayRequestRetireFinishedKeys:
		keys := r.snapshot.FinishedKeysToRetire(request.Pins, r.holdEndedFor, r.cutSpoiledFor)
		if len(keys) > 0 {
			batches, err := core.FinishedKeysRetiredBatches(keys)
			if err != nil {
				return nil, err
			}
			for _, batch := range batches {
				if _, err := r.appendRelayEvent(nil, core.RelayObservationFinishedKeysRetired{EventKeys: batch}); err != nil {
					return nil, err
				}
			}
		}
		payload = core.RelayResponsePayloadFinishedKeysRetired{}
	case core.RelayRequestReserveSuspendIdle:
		_, alreadyAccepted := r.snapshot.HandledCommands[request.CommandID]
		var priorCommand core.RelayCommand
		if dispatch, ok := r.snapshot.Dispatches[request.CommandID]; ok {
			if _, isBarrier := dispatch.Command.(core.RelayCommandBeginCheckpoint); isBarrier {
				priorCommand = dispatch.Command
			}
		}
		barrierLive := r.reservationBarrierLive(request.CommandID) ||
			r.snapshot.Execution == core.RelayExecutionStateClosed
		var ignoreBarrier *string
		if alreadyAccepted && barrierLive {
			ignoreBarrier = &request.CommandID
		}
		busy := r.suspendBusyReasonIgnoringBarrier(harnessPreparation, ignoreBarrier)
		if busy == nil && alreadyAccepted && !barrierLive {
			detail := "this suspend reservation was already cancelled or released; a new mj suspend starts a fresh request"
			busy = core.SuspendBusyReasonActiveCheckpointBarrier{Detail: &detail}
		}
		if busy != nil {
			slog.Info("refusing suspend reservation", "command_id", request.CommandID, "reason", busy.String())
			payload = core.RelayResponsePayloadSuspendReservation{Refused: busy}
		} else {
			barrier := priorCommand
			if barrier == nil {
				reason := "atomic suspend reservation"
				barrier = core.RelayCommandBeginCheckpoint{Reason: &reason, PreservesUncertainSteering: true}
			}
			answer, refusal, err := r.submitCommand(request.CommandID, barrier)
			if err != nil {
				return nil, err
			}
			if refusal != nil {
				return refused(refusal)
			}
			accepted, ok := answer.(core.RelayResponsePayloadAccepted)
			if !ok {
				panic("barrier submission returns accepted ordinal")
			}
			if !alreadyAccepted {
				barrierID := request.CommandID
				r.suspendReservationFor = &barrierID
			}
			ordinal := accepted.Ordinal
			payload = core.RelayResponsePayloadSuspendReservation{Ordinal: &ordinal}
		}
	case core.RelayRequestReserveIdle:
		if request.Park != nil {
			// decidePark takes the park terms out once they are met.
			// Here nobody has looked at the worker's processes.
			payload = core.RelayResponsePayloadIdleReservation{Refused: stringPointer("this worker did not look at its processes")}
			break
		}
		_, alreadyAccepted := r.snapshot.HandledCommands[request.CommandID]
		if r.reserveIdleRefused(request.CommandID, request.Unrequested, harnessPreparation) {
			payload = core.RelayResponsePayloadIdleReservation{}
		} else if request.Unrequested && !alreadyAccepted && !r.hasNoLiveHarness(harnessPreparation) &&
			!r.isQuiesced() && r.parkGranted != request.CommandID {
			// A quiesced relay admits no new command, and says so below.
			// Otherwise nobody has looked at the worker's processes.
			payload = core.RelayResponsePayloadIdleReservation{Refused: stringPointer("this worker did not look at its processes")}
		} else {
			var priorCommand core.RelayCommand
			if dispatch, ok := r.snapshot.Dispatches[request.CommandID]; ok && alreadyAccepted {
				priorCommand = dispatch.Command
			}
			barrier := core.ReservationBarrier(priorCommand, envelope.ProtocolVersion)
			answer, refusal, err := r.submitCommand(request.CommandID, barrier)
			if err != nil {
				return nil, err
			}
			if refusal != nil {
				return refused(refusal)
			}
			accepted, ok := answer.(core.RelayResponsePayloadAccepted)
			if !ok {
				panic("barrier submission returns its accepted ordinal")
			}
			ordinal := accepted.Ordinal
			payload = core.RelayResponsePayloadIdleReservation{Ordinal: &ordinal}
		}
	case core.RelayRequestInstallPromptContext:
		if err := r.InstallPromptContext(request.Text); err != nil {
			return nil, err
		}
		payload = core.RelayResponsePayloadPromptContextInstalled{}
	case core.RelayRequestWorkerLogReports, core.RelayRequestRequestQuiesce, core.RelayRequestKeepS3Scan, core.RelayRequestKeepS3Upload, core.RelayRequestPrepareSync, core.RelayRequestReadSyncRange, core.RelayRequestReleaseSync,
		core.RelayRequestAttachmentPresent, core.RelayRequestInstallAttachment, core.RelayRequestReadAttachment,
		core.RelayRequestFileAttachmentPresent, core.RelayRequestInstallFileAttachment, core.RelayRequestReadFileAttachment,
		core.RelayRequestCpuUsage, core.RelayRequestCredentialState, core.RelayRequestAwsCredentialsState,
		core.RelayRequestInstallAwsCredentials, core.RelayRequestRemoveAwsCredentials, core.RelayRequestAwsCredentialsScope,
		core.RelayRequestSlopcopLoginState, core.RelayRequestInstallSlopcopLogin, core.RelayRequestRemoveSlopcopLogin,
		core.RelayRequestReadRetiredLogins, core.RelayRequestAckRetiredLogin,
		core.RelayRequestReadCredentials, core.RelayRequestInstallCredentials, core.RelayRequestSkillsState,
		core.RelayRequestInstallSkills, core.RelayRequestGithubTokenState, core.RelayRequestInstallGithubToken,
		core.RelayRequestRemoveGithubToken, core.RelayRequestProjectMemorySnapshot, core.RelayRequestProjectMemoryTransfer,
		core.RelayRequestHistoryQuery, core.RelayRequestCompleteHistoryRequest, core.RelayRequestCompleteGuardianRequest,
		core.RelayRequestInstallProjectMemorySnapshot,
		core.RelayRequestReplaceProjectMemoryTree, core.RelayRequestCompleteSubagentRequest, core.RelayRequestPollSubagentQueue,
		core.RelayRequestWaitForChange, core.RelayRequestSetSubagentAdmission, core.RelayRequestSetOperatorAway,
		core.RelayRequestSessionTerminal:
		return core.RelayError(core.RelayErrorCodeInvalidState,
			"connection-only requests must be handled by the live relay transport", false, nil), nil
	case core.RelayRequestSubagentRequests:
		payload = core.RelayResponsePayloadSubagentRequests{
			Requests: []core.SubagentToolRequest{},
			Results:  []core.SubagentToolResult{},
		}
	case core.RelayRequestHistoryRequests:
		// A durable-only relay has no live history broker. The worker's
		// connection transport intercepts this when a broker is present.
		payload = core.RelayResponsePayloadHistoryRequests{Requests: []core.HistoryRequest{}}
	// The live connection owns the worker's pending reviews. A sealed relay
	// serving only the journal has none.
	case core.RelayRequestGuardianRequests:
		payload = core.RelayResponsePayloadGuardianRequests{Requests: []core.GuardianReviewRequest{}}
	case core.RelayRequestRespondElicitation:
		return core.RelayError(core.RelayErrorCodeInvalidState,
			"elicitation responses must be handled by the live relay transport", false, nil), nil
	case core.RelayRequestStopBackgroundTask:
		return core.RelayError(core.RelayErrorCodeInvalidState,
			"background task stops must be handled by the live relay transport", false, nil), nil
	case core.RelayRequestReviewer:
		// The reviewer has its own relay and its own harness process. Only
		// the live worker transport owns both, so this relay never answers
		// for it.
		return core.RelayError(core.RelayErrorCodeInvalidState,
			"reviewer requests must be handled by the live relay transport", false, nil), nil
	default:
		return nil, fmt.Errorf("unhandled relay request %T", request)
	}
	return core.RelayResponseBodyOk{Payload: payload}, nil
}

func (r *DurableRelay) InstallPromptContext(text string) error {
	if r.isQuiesced() {
		return errors.New("relay session is quiescing")
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("pending prompt context is empty")
	}
	if r.snapshot.ActivePrompt != nil ||
		(r.snapshot.PendingPromptContext != nil && r.snapshot.PendingPromptContext.AttachedCommandID != nil) {
		return errors.New("cannot replace prompt context while its prompt is active")
	}
	next := relayStagedSnapshot(&r.snapshot)
	switch context := next.PendingPromptContext; {
	case context != nil && context.Text != text:
		context.Text += "\n\n" + text
	case context != nil:
	default:
		next.PendingPromptContext = &core.PendingPromptContext{Text: text}
	}
	return r.commitSnapshot(next)
}

func (r *DurableRelay) attach(afterOrdinal uint64, afterDigest string, knownStateDigest *string, harnessPreparation core.HarnessPreparation) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
	if err := r.validateDBCursor(afterOrdinal, afterDigest); err != nil {
		refusal := core.NewRelayProtocolError(
			core.RelayErrorCodeDesynchronized,
			relayErrorDisplay(err),
			false,
			r.dbDesynchronizedDetail(afterOrdinal, afterDigest),
		)
		return nil, &refusal, nil
	}
	raw, err := r.prepareRawAttach("", 0, afterOrdinal, afterDigest, knownStateDigest, harnessPreparation)
	var payload core.RelayResponsePayload
	if err == nil {
		payload, err = raw.finishPayload()
	}
	if err != nil {
		var corrupt *unreadableRelayOutbox
		if errors.As(err, &corrupt) {
			refusal, err := r.desynchronizedAfterUnreadableOutbox(afterOrdinal, afterDigest, corrupt)
			if err != nil {
				return nil, nil, err
			}
			return nil, &refusal, nil
		}
		return nil, nil, err
	}
	return payload, nil, nil
}

func (r *DurableRelay) acknowledge(throughOrdinal uint64, throughDigest string) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
	if err := r.validateDBCursor(throughOrdinal, throughDigest); err != nil {
		refusal := core.NewRelayProtocolError(
			core.RelayErrorCodeDesynchronized,
			relayErrorDisplay(err),
			false,
			r.dbDesynchronizedDetail(throughOrdinal, throughDigest),
		)
		return nil, &refusal, nil
	}
	if throughOrdinal > r.snapshot.AcknowledgedThrough {
		r.snapshot.AcknowledgedThrough = throughOrdinal
		r.snapshot.AcknowledgedDigest = throughDigest
	}
	return core.RelayResponsePayloadAcknowledged{
		ThroughOrdinal: r.snapshot.AcknowledgedThrough,
		ThroughDigest:  r.snapshot.AcknowledgedDigest,
	}, nil, nil
}

// relayContextError is an error with an outer context message over a cause, the
// way anyhow's Context attaches one. Display (relayErrorDisplay) shows only the
// outer message, as anyhow's `to_string` does; Error shows the whole chain,
// as anyhow's `{:#}` does.
type relayContextError struct {
	context string
	cause   error
}

func (e *relayContextError) Error() string { return e.context + ": " + e.cause.Error() }

func (e *relayContextError) Unwrap() error { return e.cause }

// relayWithContext attaches context to err, as anyhow's Context does.
func relayWithContext(err error, context string) error {
	return &relayContextError{context: context, cause: err}
}

// relayErrorDisplay is the outermost message of err, as anyhow's Display shows
// it without the alternate flag: the context of a relayContextError, or the whole
// message of any other error.
func relayErrorDisplay(err error) string {
	switch err := err.(type) {
	case *relayContextError:
		return err.context
	}
	return err.Error()
}

// checkpointQuotaInputPage is one page of the quota-interrupted input at
// the checkpoint cut, serialized as UTF-8 JSON, starting at offset: the
// longest page whose response fits one relay frame.
func (r *DurableRelay) checkpointQuotaInputPage(envelope *core.RelayRequestEnvelope, offset uint64) (core.RelayResponsePayloadCheckpointQuotaInput, core.RelayResponseBody, error) {
	// Members in the order Rust's json! writes them (serde_json keeps
	// insertion order in this workspace); `steered` is added last, and only
	// when there is any.
	encoded, err := core.SerdeJSON(struct {
		Pending              []acpschema.ContentBlock            `json:"pending"`
		Claimed              map[string][]acpschema.ContentBlock `json:"claimed"`
		FrozenPromptContexts map[string]string                   `json:"frozen_prompt_contexts"`
		Steered              map[string][]acpschema.ContentBlock `json:"steered,omitempty"`
	}{r.snapshot.QuotaInterruptedInput, r.snapshot.QuotaPromptContexts, r.snapshot.FrozenPromptContexts,
		r.snapshot.SteeredPromptContexts})
	if err != nil {
		return core.RelayResponsePayloadCheckpointQuotaInput{}, nil, err
	}
	text := string(encoded)
	if offset > uint64(len(text)) || !relayIsCharBoundary(text, int(offset)) {
		return core.RelayResponsePayloadCheckpointQuotaInput{}, core.RelayError(core.RelayErrorCodeInvalidRequest,
			"invalid checkpoint quota input offset", false, nil), nil
	}
	start := int(offset)
	page := func(end int) core.RelayResponsePayloadCheckpointQuotaInput {
		answer := core.RelayResponsePayloadCheckpointQuotaInput{Page: text[start:end]}
		if end < len(text) {
			next := uint64(end)
			answer.NextOffset = &next
		}
		return answer
	}
	fits := func(answer core.RelayResponsePayloadCheckpointQuotaInput) (bool, error) {
		encoded, err := core.SerdeJSON(core.RelayResponseEnvelope{
			RequestID:       envelope.RequestID,
			ProtocolVersion: envelope.ProtocolVersion,
			Body:            core.RelayResponseBodyOk{Payload: answer},
		})
		if err != nil {
			return false, err
		}
		return len(encoded)+1 <= core.MaxFrameBytes, nil
	}
	low, high, best := start, min(start+core.MaxFrameBytes, len(text)), start
	for low < high {
		mid := low + (high-low+1)/2
		boundary := mid
		for !relayIsCharBoundary(text, boundary) {
			boundary--
		}
		fit, err := fits(page(boundary))
		if err != nil {
			return core.RelayResponsePayloadCheckpointQuotaInput{}, nil, err
		}
		if fit {
			low = mid
			best = boundary
		} else {
			high = mid - 1
		}
	}
	if best == start && start != len(text) {
		return core.RelayResponsePayloadCheckpointQuotaInput{}, core.RelayError(core.RelayErrorCodeInvalidState,
			"checkpoint quota input page cannot fit in a relay response frame", false, nil), nil
	}
	return page(best), nil, nil
}

// checkpointNativeUsePage is the native-use answer at a checkpoint cut, with
// the page of pending context that starts at offset: the whole rest when its
// response fits one relay frame, otherwise the longest prefix ending at a
// character boundary that does, with the offset of the next page. failure is
// the protocol error to answer instead.
func checkpointNativeUsePage(envelope *core.RelayRequestEnvelope, requested *uint64, evidence *core.NativeSessionUseEvidence, pendingContext *string) (core.RelayResponsePayloadCheckpointNativeUse, core.RelayResponseBody, error) {
	var text *string
	if envelope.ProtocolVersion >= core.RelayCheckpointPromptContextProtocol {
		text = pendingContext
	}
	var start uint64
	if requested != nil {
		start = *requested
	}
	valid := start == 0
	if text != nil {
		valid = start <= uint64(len(*text)) && relayIsCharBoundary(*text, int(start))
	}
	if !valid {
		return core.RelayResponsePayloadCheckpointNativeUse{}, core.RelayError(core.RelayErrorCodeInvalidRequest,
			"invalid checkpoint prompt context offset", false, nil), nil
	}
	offset := int(start)
	page := func(end int, next *uint64) core.RelayResponsePayloadCheckpointNativeUse {
		answer := core.RelayResponsePayloadCheckpointNativeUse{NativeUseEvidence: evidence, NextContextOffset: next}
		if text != nil {
			slice := (*text)[offset:end]
			answer.PendingPromptContext = &slice
		}
		return answer
	}
	// The response, including JSON escaping, the request ID and newline,
	// must fit the transport's actual frame limit.
	frameLen := func(answer core.RelayResponsePayloadCheckpointNativeUse) (int, error) {
		encoded, err := core.SerdeJSON(core.RelayResponseEnvelope{
			RequestID:       envelope.RequestID,
			ProtocolVersion: envelope.ProtocolVersion,
			Body:            core.RelayResponseBodyOk{Payload: answer},
		})
		return len(encoded) + 1, err
	}
	end := 0
	if text != nil {
		end = len(*text)
	}
	if end-offset <= core.MaxFrameBytes {
		whole := page(end, nil)
		size, err := frameLen(whole)
		if err != nil {
			return core.RelayResponsePayloadCheckpointNativeUse{}, nil, err
		}
		if size <= core.MaxFrameBytes {
			return whole, nil, nil
		}
	}
	if text == nil {
		return core.RelayResponsePayloadCheckpointNativeUse{}, core.RelayError(core.RelayErrorCodeInvalidState,
			"checkpoint native-use evidence cannot fit in a relay response frame", false, nil), nil
	}
	// The page is the longest prefix, ending at a character boundary, whose
	// frame fits. A frame is a fixed part, the digits of the next offset and
	// the escaped prefix, and escaping one character does not depend on the
	// others, so the escaped prefix is measured in chunks: one pass over the
	// page instead of a serialization of the whole page per probe.
	zero := uint64(0)
	fixedLen, err := frameLen(page(offset, &zero))
	if err != nil {
		return core.RelayResponsePayloadCheckpointNativeUse{}, nil, err
	}
	fixedLen-- // the digit of the zero offset
	high := min(offset+core.MaxFrameBytes, end)
	boundaryAtOrBefore := func(index int) int {
		for !relayIsCharBoundary(*text, index) {
			index--
		}
		return index
	}
	// fitsAt is whether a page ending at boundary, whose text escapes to
	// escaped bytes, fits.
	fitsAt := func(boundary, escaped int) bool {
		return fixedLen+len(strconv.FormatUint(uint64(boundary), 10))+escaped <= core.MaxFrameBytes
	}
	best, escapedBest := offset, 0
	for best < high {
		chunkEnd := boundaryAtOrBefore(min(best+checkpointPageChunkBytes, high))
		if chunkEnd == best {
			break
		}
		chunk, err := serdeEscapedLen((*text)[best:chunkEnd])
		if err != nil {
			return core.RelayResponsePayloadCheckpointNativeUse{}, nil, err
		}
		if fitsAt(chunkEnd, escapedBest+chunk) {
			best, escapedBest = chunkEnd, escapedBest+chunk
			continue
		}
		// The limit falls inside this chunk.
		low, upper := best, chunkEnd-1
		for low < upper {
			mid := low + (upper-low+1)/2
			boundary := boundaryAtOrBefore(mid)
			if boundary == low {
				upper = mid - 1
				continue
			}
			escaped, err := serdeEscapedLen((*text)[best:boundary])
			if err != nil {
				return core.RelayResponsePayloadCheckpointNativeUse{}, nil, err
			}
			if fitsAt(boundary, escapedBest+escaped) {
				low = boundary
			} else {
				upper = mid - 1
			}
		}
		best = low
		break
	}
	if best == offset {
		return core.RelayResponsePayloadCheckpointNativeUse{}, core.RelayError(core.RelayErrorCodeInvalidState,
			"checkpoint prompt context cannot fit in a relay response frame", false, nil), nil
	}
	next := uint64(best)
	answer := page(best, &next)
	size, err := frameLen(answer)
	if err != nil {
		return core.RelayResponsePayloadCheckpointNativeUse{}, nil, err
	}
	if size > core.MaxFrameBytes {
		return core.RelayResponsePayloadCheckpointNativeUse{}, nil,
			fmt.Errorf("checkpoint page of %d bytes exceeds the %d-byte frame it was sized for", size, core.MaxFrameBytes)
	}
	return answer, nil, nil
}

// checkpointPageChunkBytes is how much prompt context a checkpoint page
// measures at a time; it only sets the granularity of the measurement.
const checkpointPageChunkBytes = 64 * 1024

// serdeEscapedLen is the length of text as SerdeJSON writes it inside a
// string, without the quotes.
func serdeEscapedLen(text string) (int, error) {
	encoded, err := core.SerdeJSON(text)
	return len(encoded) - 2, err
}

// relayIsCharBoundary is Rust's str::is_char_boundary: index starts a
// character, or is the end of text.
func relayIsCharBoundary(text string, index int) bool {
	if index == 0 || index == len(text) {
		return true
	}
	if index < 0 || index > len(text) {
		return false
	}
	return utf8.RuneStart(text[index])
}

// hasNoLiveHarness is whether this relay serves recovered state or a worker
// whose harness can never start, so no harness readiness is to wait for.
func (r *DurableRelay) hasNoLiveHarness(preparation core.HarnessPreparation) bool {
	_, failed := preparation.(core.HarnessPreparationFailed)
	return r.checkpointOnly || failed
}

// reserveIdleRefused is whether the relay's own state refuses an idle
// reservation: the session is not idle, or holds work a replacement nobody
// asked for must not end.
func (r *DurableRelay) reserveIdleRefused(commandID string, unrequested bool, preparation core.HarnessPreparation) bool {
	// A shell a person holds open is work a replacement nobody asked for
	// must not end because it cannot be started again.
	if unrequested && r.sessionTerminals > 0 {
		return true
	}
	// Monitors and reviewer work are part of the one idle verdict. A
	// repeated command id confirms a barrier already accepted without
	// asking again whether the session is idle, but live monitors and
	// reviewer work still refuse it.
	if r.hasHandledCommand(commandID) {
		context := core.IdleContext{}.WithWorkerAdmissions(len(r.activeMonitors), len(r.reviewerAdmissions))
		return context.WorkerAdmissionsBlock()
	}
	// Without a harness there is no replacement verdict.
	return r.verdictHarness == nil || !r.workerIdleVerdict(false, preparation, nil).IsIdle()
}

// reservationBarrierLive is whether the barrier of an accepted reservation is
// held or still on its way, and so neither cancelled nor released.
func (r *DurableRelay) reservationBarrierLive(commandID string) bool {
	if r.snapshot.CheckpointBarrier != nil && *r.snapshot.CheckpointBarrier == commandID {
		return true
	}
	dispatch, ok := r.snapshot.Dispatches[commandID]
	if !ok {
		return false
	}
	_, isBarrier := dispatch.Command.(core.RelayCommandBeginCheckpoint)
	return isBarrier && (dispatch.State == core.RelayDispatchStateQueued ||
		dispatch.State == core.RelayDispatchStatePending ||
		dispatch.State == core.RelayDispatchStateInFlight)
}

// hasLiveSuspendReservation is whether an idle-suspend reservation barrier is
// currently queued, pending, in flight, or held ready.
func (r *DurableRelay) hasLiveSuspendReservation() bool {
	return r.suspendReservationFor != nil && r.reservationBarrierLive(*r.suspendReservationFor)
}

// readyBarrierIsSuspendReservation is whether the currently ready checkpoint
// barrier is the active idle-suspend reservation.
func (r *DurableRelay) readyBarrierIsSuspendReservation() bool {
	return r.suspendReservationFor != nil &&
		r.snapshot.CheckpointReadyThrough != nil &&
		r.snapshot.CheckpointBarrier != nil &&
		*r.snapshot.CheckpointBarrier == *r.suspendReservationFor
}

func (r *DurableRelay) idleHarness() core.HarnessKind {
	if r.verdictHarness != nil {
		return *r.verdictHarness
	}
	return ""
}

// workerIdleVerdict decides from worker-owned facts under the relay owner.
func (r *DurableRelay) workerIdleVerdict(suspend bool, preparation core.HarnessPreparation, ignoreBarrier *string) core.IdleVerdict {
	harness := r.idleHarness()
	context := core.NewIdleContext(harness, core.WorkerReplacementOther)
	if suspend {
		context = core.NewSuspendIdleContext(harness)
		context.HarnessRestart = r.inPlaceHarnessRestartInFlight != nil
	}
	context = r.workerIdleContext(context, ignoreBarrier)
	state := r.OperationalState()
	state.HarnessPreparation = preparation
	return state.IdleFor(&context)
}

// Both kinds of Move use the same private worker observations. A source
// stop holds a barrier. Only a bridge retiring itself may ignore its restart.
func (r *DurableRelay) safeToMove(harness core.HarnessKind, purpose core.MovePurpose, barrier *string, preparation core.HarnessPreparation) bool {
	ctx := r.workerIdleContext(core.NewMoveIdleContext(harness, purpose), barrier)
	if barrier != nil {
		ctx.HarnessRestart = r.inPlaceHarnessRestartInFlight != nil
		if r.holdEndedFor != nil && *r.holdEndedFor == *barrier {
			return false
		}
	}
	state := r.OperationalState()
	state.HarnessPreparation = preparation
	return state.SafeToMoveIn(ctx)
}

func (r *DurableRelay) workerIdleContext(context core.IdleContext, ignoreBarrier *string) core.IdleContext {
	context = context.WithWorkerAdmissions(len(r.activeMonitors), len(r.reviewerAdmissions))
	if r.unfinishedToolRequests != nil {
		context.UnfinishedToolRequests = r.unfinishedToolRequests()
	}
	// Non-waking notices travel in the checkpoint. A wake owns the next
	// turn, and a hook is already delivering every event in its lease.
	if lease := r.hookLease(); lease != nil {
		context.BusyMailboxEvents = len(lease.Events)
	}
	for _, event := range r.unleasedPendingMailboxEvents() {
		if event.Wake {
			context.BusyMailboxEvents++
		}
	}
	if context.Suspend {
		if len(r.activeMonitors) > 0 {
			first := slices.Min(slices.Collect(maps.Keys(r.activeMonitors)))
			description := r.activeMonitors[first].description
			context.MonitorDescription = &description
		}
		var work []string
		for _, id := range slices.Sorted(maps.Keys(r.reviewerAdmissions)) {
			work = append(work, r.reviewerAdmissions[id])
		}
		context.ReviewerWork = strings.Join(work, ", ")
		if r.sessionTerminalJobs != nil {
			context.SessionTerminalJobs = r.sessionTerminalJobs()
		}
		context.PendingBarrier = r.pendingCheckpointBarrierOtherThan(ignoreBarrier)
		context.SessionSetup = r.sessionSetup
		context.KimiSettlements = len(r.kimiTaskSettlementsPending) != 0
		if ignoreBarrier != nil && r.snapshot.CheckpointBarrier != nil && *r.snapshot.CheckpointBarrier == *ignoreBarrier {
			context = context.HoldingBarrier()
		}
	}
	return context
}

// suspendBusyReason is the work that keeps a worker from suspending now.
func (r *DurableRelay) suspendBusyReason(preparation core.HarnessPreparation) core.SuspendBusyReason {
	return r.suspendBusyReasonIgnoringBarrier(preparation, nil)
}

func (r *DurableRelay) suspendBusyReasonIgnoringBarrier(preparation core.HarnessPreparation, ignoreBarrier *string) core.SuspendBusyReason {
	if busy := r.workerIdleVerdict(true, preparation, ignoreBarrier).FirstBlocker(); busy != nil {
		return busy
	}
	if ignoreBarrier != nil && r.cutSpoiledFor != nil && *r.cutSpoiledFor == *ignoreBarrier {
		return core.SuspendBusyReasonBackgroundTask{Detail: "background work started after suspend reservation"}
	}
	if ignoreBarrier != nil && r.holdEndedFor != nil && *r.holdEndedFor == *ignoreBarrier {
		return core.SuspendBusyReasonRunningOrStartingTurn{Detail: stringPointer("relay state changed while suspend was checking the session")}
	}
	return nil
}

// stringPointer is a pointer to a copy of text, for an optional detail.
func stringPointer(text string) *string { return &text }
