package client

import (
	"context"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type DecisionResponse struct {
	Card      core.DecisionCard `json:"card"`
	Duplicate bool              `json:"duplicate"`
}

func (c *HttpDaemonClient) RespondDecision(ctx context.Context, sessionID, decisionID string, kind core.DecisionResponseKind, optionID, note string) (DecisionResponse, error) {
	segment, err := encodeSegment(decisionID)
	if err != nil {
		return DecisionResponse{}, err
	}
	path, err := sessionPath(sessionID, "/decisions/"+segment+"/respond")
	if err != nil {
		return DecisionResponse{}, err
	}
	return HttpPostJSON[DecisionResponse](ctx, c, path, map[string]any{"kind": kind, "option_id": optionID, "note": note})
}
