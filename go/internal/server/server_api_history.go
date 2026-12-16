package server

import (
	"bytes"
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
)

func historySessions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return historyPost(ctx, state, r, "list_sessions")
}
func historySummary(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return historyPost(ctx, state, r, "summarize_actions")
}
func historySearch(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return historyPost(ctx, state, r, "search_history")
}

func historyRead(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return historyPost(ctx, state, r, "read_session")
}

func historyActions(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	return historyPost(ctx, state, r, "list_actions")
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
	query, err := core.DecodePublicHistoryQuery(tool, body)
	if err != nil {
		return nil, err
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
