package server

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type decisionResponseRequest struct {
	Kind     core.DecisionResponseKind `json:"kind"`
	OptionID string                    `json:"option_id,omitempty"`
	Note     string                    `json:"note,omitempty"`
}

func respondDecision(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[decisionResponseRequest](r, true)
	if err != nil {
		return nil, err
	}
	return respondDecisionAction(ctx, state, ControllerActionRespondDecision{SessionID: r.PathValue("session_id"), DecisionID: r.PathValue("decision_id"), Kind: request.Kind, OptionID: request.OptionID, Note: request.Note})
}

func askDecisionQuestion(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[struct {
		RequestID string `json:"request_id"`
		Question  string `json:"question"`
	}](r, true)
	if err != nil {
		return nil, err
	}
	return askDecisionQuestionAction(ctx, state, ControllerActionAskDecisionQuestion{SessionID: r.PathValue("session_id"), DecisionID: r.PathValue("decision_id"), RequestID: request.RequestID, Question: request.Question})
}
func askDecisionQuestionAction(ctx context.Context, state *serverState, action ControllerActionAskDecisionQuestion) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	out, err := backend.AskDecisionQuestion(ctx, store.AskDecisionQuestionInput(action))
	if err != nil {
		return nil, decisionResponseError(ctx, err)
	}
	return JSONResponse(http.StatusOK, client.DecisionResponse(out)), nil
}

func decisionResponseError(ctx context.Context, err error) error {
	var conflict store.DecisionConflictError
	if errors.As(err, &conflict) {
		return newApiError(http.StatusConflict, err.Error())
	}
	if errors.Is(err, sql.ErrNoRows) {
		return newApiErrorf(http.StatusNotFound, "decision not found")
	}
	var budget *core.RelayBudgetExceeded
	if errors.As(err, &budget) {
		return newApiError(http.StatusBadRequest, budget.Error())
	}
	if refusal, ok := core.RefusalOf(err); ok && refusal.Kind() == core.RefusalKindPrecondition {
		return apiErrorWording(http.StatusConflict, refusal)
	}
	var invalid core.InvalidDecisionResponse
	if errors.As(err, &invalid) {
		return newApiError(http.StatusBadRequest, err.Error())
	}
	return apiErrorFromFailure(ApiFailureFromError(ctx, err))
}

func respondDecisionAction(ctx context.Context, state *serverState, action ControllerActionRespondDecision) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	out, err := backend.RespondDecision(ctx, store.RespondDecisionInput{SessionID: action.SessionID, DecisionID: action.DecisionID, Kind: action.Kind, OptionID: action.OptionID, Note: action.Note})
	if err != nil {
		return nil, decisionResponseError(ctx, err)
	}
	return JSONResponse(http.StatusOK, client.DecisionResponse(out)), nil
}

// decisionArtifact answers with the stored copy of an image on a Decision
// Card. The bytes are the daemon's own re-encoding, served under the stored
// MIME type; the shared response layer adds nosniff, no-store and the
// content security policy.
func decisionArtifact(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	data, mimeType, err := backend.DecisionArtifact(ctx, r.PathValue("session_id"), r.PathValue("decision_id"), r.PathValue("artifact_id"))
	if errors.Is(err, store.ErrDecisionArtifactNotFound) {
		return nil, newApiErrorf(http.StatusNotFound, "decision artifact not found")
	}
	if err != nil {
		return nil, apiErrorFromFailure(ApiFailureFromError(ctx, err))
	}
	return BytesResponse(http.StatusOK, mimeType, data), nil
}

// decisionCardsStreamRequest is the body of the Decision Card stream.
type decisionCardsStreamRequest struct {
	// From, when given, asks for the changes since it, not every card.
	From   *wiretypes.RuntimeCursor `json:"from,omitempty"`
	Cursor wiretypes.RuntimeCursor  `json:"cursor"`
}

// streamDecisionCards answers with the open Decision Cards at a feed cursor,
// one card per line and then a done line, so only one card at a time has to
// fit in a frame however many are open. With a from cursor it answers with
// the cards that changed (a card line) or closed (a removed line) since it.
// A cursor the daemon no longer holds is answered with a reset_required line.
func streamDecisionCards(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	request, err := ExtractJSON[decisionCardsStreamRequest](r, false)
	if err != nil {
		return nil, err
	}
	if err := requireTerminal(state, r.Header); err != nil {
		return nil, err
	}
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	changes, ok, err := backend.DecisionCardsAt(ctx, request.From, request.Cursor)
	if err != nil {
		return nil, err
	}
	// Compression can buffer progress, so a stream cut short would look whole.
	response := NewResponse(http.StatusOK)
	response.Header.Set("Content-Type", "application/x-ndjson")
	response.Header.Set("Content-Encoding", "identity")
	response.Header.Set("Cache-Control", "no-cache")
	response.Body = &decisionCardLines{ctx: ctx, changes: changes, reset: !ok}
	response.Stream = true
	response.AbortOnReadError = true
	return response, nil
}

// decisionCardLines encodes one line of the stream per Read, so a card is
// marshaled only when the connection can take it.
type decisionCardLines struct {
	ctx     context.Context
	changes wiretypes.KeyChanges[core.DecisionCard]
	reset   bool
	next    int
	done    bool
	pending []byte
}

func (b *decisionCardLines) Read(p []byte) (int, error) {
	for len(b.pending) == 0 {
		if err := b.ctx.Err(); err != nil {
			return 0, err
		}
		if b.done {
			return 0, io.EOF
		}
		var event client.DecisionCardStreamEvent
		switch {
		case b.reset:
			event.ResetRequired = true
			b.done = true
		case b.next < len(b.changes):
			if change := b.changes[b.next]; change.Value != nil {
				event.Card = change.Value
			} else {
				event.Removed = change.ID
			}
			b.next++
		default:
			event.Done = true
			b.done = true
		}
		line, err := core.SerdeJSON(event)
		if err != nil {
			return 0, err
		}
		b.pending = append(line, '\n')
	}
	count := copy(p, b.pending)
	b.pending = b.pending[count:]
	return count, nil
}

func (b *decisionCardLines) Close() error { return nil }
