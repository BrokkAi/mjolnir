package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
)

func historySearch(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return historyPost(ctx, state, r, "search_history")
}

func historyRead(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return historyPost(ctx, state, r, "read_session")
}

func historyActions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return historyPost(ctx, state, r, "query_actions")
}

func historyPost(ctx context.Context, state *serverState, r *http.Request, tool string) (*Response, error) {
	body, err := ExtractBytes(r)
	if err != nil {
		return nil, err
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		body = []byte("{}")
	}
	envelope, err := json.Marshal(struct {
		Tool      string          `json:"tool"`
		Arguments json.RawMessage `json:"arguments"`
	}{Tool: tool, Arguments: body})
	if err != nil {
		return nil, ApiFailureBadRequest(err.Error())
	}
	query, err := core.DecodeHistoryQuery(envelope)
	if err != nil {
		return nil, ApiFailureBadRequest(err.Error())
	}
	if actions, ok := query.(core.HistoryQueryQueryActions); ok && actions.ActionID != nil {
		return nil, ApiFailureBadRequestf("action_id belongs to GET /api/v1/history/actions/{action_id}, not the collection endpoint")
	}
	return historyAnswer(ctx, state, query)
}

func historyAction(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	actionID := r.PathValue("action_id")
	query := core.HistoryQueryQueryActions{ActionID: &actionID}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, ApiFailureBadRequest(err.Error())
	}
	for key, entries := range values {
		if len(entries) != 1 || entries[0] == "" {
			return nil, ApiFailureBadRequestf("history action parameter %s must appear once with a value", key)
		}
		value := entries[0]
		switch key {
		case "include_input", "include_output":
			if value != "true" && value != "false" {
				return nil, ApiFailureBadRequestf("%s must be true or false", key)
			}
			if key == "include_input" {
				query.IncludeInput = value == "true"
			} else {
				query.IncludeOutput = value == "true"
			}
		case "output_limit":
			limit, err := strconv.ParseUint(value, 10, 64)
			if err != nil {
				return nil, ApiFailureBadRequestf("output_limit must be an unsigned integer")
			}
			query.OutputLimit = &limit
		default:
			return nil, ApiFailureBadRequestf("unknown history action parameter %s", key)
		}
	}
	return historyAnswer(ctx, state, query)
}

func historyAnswer(ctx context.Context, state *serverState, query core.HistoryQuery) (*Response, error) {
	if err := core.ValidateHistoryRequest(query, core.RelayProtocolVersion); err != nil {
		return nil, ApiFailureBadRequest(err.Error())
	}
	backend, err := backend(state)
	if err != nil {
		return nil, err
	}
	result, err := backend.HistoryQuery(ctx, query)
	if err != nil {
		if data := history.ReadFailure(err); data != nil {
			return JSONResponse(http.StatusBadRequest, data), nil
		}
		return nil, err
	}
	return JSONResponse(http.StatusOK, result), nil
}
