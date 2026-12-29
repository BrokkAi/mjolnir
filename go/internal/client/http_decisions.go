package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

type DecisionResponse struct {
	Card      core.DecisionCard `json:"card"`
	Duplicate bool              `json:"duplicate"`
}

func (c *HttpDaemonClient) RespondDecision(ctx context.Context, sessionID, decisionID string, kind core.DecisionResponseKind, optionID, note string) (DecisionResponse, error) {
	return c.postDecision(ctx, sessionID, decisionID, "respond", map[string]any{"kind": kind, "option_id": optionID, "note": note})
}
func (c *HttpDaemonClient) AskDecisionQuestion(ctx context.Context, sessionID, decisionID, requestID, question string) (DecisionResponse, error) {
	return c.postDecision(ctx, sessionID, decisionID, "ask", map[string]string{"request_id": requestID, "question": question})
}
func (c *HttpDaemonClient) postDecision(ctx context.Context, sessionID, decisionID, operation string, body any) (DecisionResponse, error) {
	segment, err := encodeSegment(decisionID)
	if err != nil {
		return DecisionResponse{}, err
	}
	path, err := sessionPath(sessionID, "/decisions/"+segment+"/"+operation)
	if err != nil {
		return DecisionResponse{}, err
	}
	return HttpPostJSON[DecisionResponse](ctx, c, path, body)
}

// DecisionArtifact reads the daemon's copy of an image on a Decision Card:
// its bytes and MIME type.
func (c *HttpDaemonClient) DecisionArtifact(ctx context.Context, sessionID, decisionID, artifactID string) ([]byte, string, error) {
	decision, err := encodeSegment(decisionID)
	if err != nil {
		return nil, "", err
	}
	artifact, err := encodeSegment(artifactID)
	if err != nil {
		return nil, "", err
	}
	path, err := sessionPath(sessionID, "/decisions/"+decision+"/artifacts/"+artifact)
	if err != nil {
		return nil, "", err
	}
	response, err := c.GetStream(ctx, path)
	if err != nil {
		return nil, "", err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, "", err
	}
	return data, response.Header.Get("Content-Type"), nil
}

// DecisionCardStreamEvent is one line of the Decision Card stream: a card
// (new or changed), a card no longer open, or how the stream ended.
type DecisionCardStreamEvent struct {
	Card          *core.DecisionCard `json:"card,omitempty"`
	Removed       string             `json:"removed,omitempty"`
	Done          bool               `json:"done,omitempty"`
	ResetRequired bool               `json:"reset_required,omitempty"`
}

func decodeDecisionCardStreamEvent(line []byte) (DecisionCardStreamEvent, error) {
	var event DecisionCardStreamEvent
	err := json.Unmarshal(line, &event)
	return event, err
}

// StreamDecisionCards reads the daemon's open Decision Cards at cursor,
// passing each to onChange as it arrives: every card when from is nil, and
// when from is a cursor the cards that changed or closed between it and
// cursor. It reports whether the daemon no longer holds a cursor it was
// asked about. A stream that ends before its done line is a lost transport,
// and nothing is replayed: the caller starts again.
func (c *HttpDaemonClient) StreamDecisionCards(ctx context.Context, from *wiretypes.RuntimeCursor, cursor wiretypes.RuntimeCursor, onChange func(wiretypes.KeyChange[core.DecisionCard]) error) (bool, error) {
	spec, err := jsonBody(http.MethodPost, "/api/v1/decision-cards/stream", struct {
		From   *wiretypes.RuntimeCursor `json:"from,omitempty"`
		Cursor wiretypes.RuntimeCursor  `json:"cursor"`
	}{from, cursor})
	if err != nil {
		return false, err
	}
	response, lease, err := c.send(ctx, spec, false)
	if err != nil {
		var failure *HttpApiError
		var sent *url.Error
		if errors.As(err, &failure) && failure.Status == http.StatusServiceUnavailable || errors.As(err, &sent) {
			return false, fmt.Errorf("%w: %w", DaemonTransportLost{}, err)
		}
		return false, err
	}
	defer runtime.KeepAlive(lease)
	events := newNdjson(response)
	defer events.body.Close()
	for {
		event, err := ndjsonNext(events, decodeDecisionCardStreamEvent)
		if err != nil {
			return false, err
		}
		switch {
		case event.ResetRequired:
			return true, nil
		case event.Done:
			return false, nil
		case event.Card != nil && event.Removed != "":
			return false, errors.New("a decision card stream line has both a card and a removal")
		case event.Card != nil:
			if err := onChange(wiretypes.KeyChange[core.DecisionCard]{ID: event.Card.DecisionID, Value: event.Card}); err != nil {
				return false, err
			}
		case event.Removed != "":
			if err := onChange(wiretypes.KeyChange[core.DecisionCard]{ID: event.Removed}); err != nil {
				return false, err
			}
		default:
			return false, errors.New("a decision card stream line is empty")
		}
	}
}
