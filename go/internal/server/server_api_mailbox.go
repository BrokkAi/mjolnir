// Port of mj-server/src/server/api/mailbox.rs.

package server

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const (
	maxEventKeyBytes  = 512
	maxEventTextBytes = 64 * 1024
)

// enqueueEvent is `POST /api/v1/sessions/{session_id}/events`: it accepts a
// mailbox event and answers 202 with a MailboxEventResponse. Extractors:
// Path<String>, Json<MailboxEventRequest> (deny_unknown_fields).
func enqueueEvent(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[MailboxEventRequest](r, true)
	if err != nil {
		return nil, err
	}
	{
		snapshot := state.snapshotRx.Borrow()
		if _, err := requireSessionRecord(&snapshot, sessionID); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(request.Key) == "" || len(request.Key) > maxEventKeyBytes {
		return nil, ApiFailureBadRequestf("event key must contain 1 to %d bytes", maxEventKeyBytes)
	}
	if strings.TrimSpace(request.Text) == "" || len(request.Text) > maxEventTextBytes {
		return nil, ApiFailureBadRequestf("event text must contain 1 to %d bytes", maxEventTextBytes)
	}
	if request.Wake && state.subagent != nil {
		release := state.subagent.HoldSessionInput(sessionID)
		defer release()
	}
	eventKey := fmt.Sprintf("api:%s:%s", sessionID, request.Key)
	event := core.MailboxEvent{
		Key:         eventKey,
		Source:      "api",
		Wake:        request.Wake,
		CreatedAtMs: uint64(max(core.EpochMillis(), 0)),
		Body:        core.MailboxEventBodyPlainText{Text: request.Text},
	}
	eventJSON, err := core.SerdeJSON(event)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	// The admission stays with the write, so an upgrade handoff waits for it.
	admission, err := state.upgradeGate.Enter("API mailbox event")
	if err != nil {
		return nil, apiFailureShutdown(state)
	}
	defer admission.Release()
	enqueued, err := store.EnqueueMailboxEvent(eventKey, sessionID, string(eventJSON), request.Wake, request.Wake)
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	if _, gone := enqueued.(store.EnqueuedTargetGone); gone {
		return nil, ApiFailureNotFoundf("session %s no longer exists", sessionID)
	}
	return JSONResponse(http.StatusAccepted, MailboxEventResponse{Key: request.Key, Inserted: enqueued.Inserted()}), nil
}

// sendMessage is `POST /api/v1/sessions/{session_id}/message`: it delivers a
// message to a session and answers with a SessionMessageResponse. Extractors:
// Path<String>, Json<SessionMessageRequest> (deny_unknown_fields).
func sendMessage(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	sessionID := r.PathValue("session_id")
	request, err := ExtractJSON[SessionMessageRequest](r, true)
	if err != nil {
		return nil, err
	}
	if err := validatePublicID(request.RequestID); err != nil {
		return nil, err
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	if request.SenderSessionID == nil {
		// No sender means the user's own shell, so this is the user's
		// prompt: it takes the prompt endpoint's path, steered into a
		// running turn or queued, with the request id as its command id so
		// a retry names the same turn.
		target, err := backend.ResolveMessageTarget(ctx, sessionID)
		if err != nil {
			return nil, ApiFailureFromError(ctx, err)
		}
		requestID := request.RequestID
		turnID, err := submitPrompt(ctx, state, target, request.Text, &requestID)
		if err != nil {
			return nil, err
		}
		return JSONResponse(http.StatusAccepted, SessionMessageResponse{
			SessionID: target,
			Via:       "turn",
			TurnID:    &turnID,
		}), nil
	}
	if strings.TrimSpace(request.Text) == "" || len(request.Text) > maxEventTextBytes {
		return nil, ApiFailureBadRequestf("message text must contain 1 to %d bytes", maxEventTextBytes)
	}
	response, err := backend.DeliverMessage(ctx, *request.SenderSessionID, sessionID, request.Text, request.RequestID, core.EpochMillis())
	if err != nil {
		return nil, ApiFailureFromError(ctx, err)
	}
	return JSONResponse(http.StatusAccepted, response), nil
}
