package server

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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
	backend, err := dashboardBackend(state)
	if err != nil {
		return nil, err
	}
	out, err := backend.RespondDecision(ctx, store.RespondDecisionInput{SessionID: r.PathValue("session_id"), DecisionID: r.PathValue("decision_id"), Kind: request.Kind, OptionID: request.OptionID, Note: request.Note})
	if err != nil {
		return nil, decisionResponseError(ctx, err)
	}
	return JSONResponse(http.StatusOK, struct {
		Card      core.DecisionCard `json:"card"`
		Duplicate bool              `json:"duplicate"`
	}{out.Card, out.Duplicate}), nil
}

func decisionResponseError(ctx context.Context, err error) error {
	var conflict store.DecisionConflictError
	if errors.As(err, &conflict) {
		return newApiError(http.StatusConflict, err.Error())
	}
	if errors.Is(err, sql.ErrNoRows) {
		return newApiError(http.StatusNotFound, "decision not found")
	}
	if refusal, ok := core.RefusalOf(err); ok && refusal.Kind() == core.RefusalKindPrecondition {
		if code, ok := refusal.Code(); ok && code == DaemonHandoffCode {
			return apiErrorFromFailure(ApiFailureHandoff())
		}
		return newApiError(http.StatusConflict, refusal.Message())
	}
	if strings.HasPrefix(err.Error(), "invalid ") {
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
	return JSONResponse(http.StatusOK, struct {
		Card      core.DecisionCard `json:"card"`
		Duplicate bool              `json:"duplicate"`
	}{out.Card, out.Duplicate}), nil
}
