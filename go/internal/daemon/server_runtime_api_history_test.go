package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

func TestAPIHistoryQueryUsesNoCallerSessionAndMapsFailures(t *testing.T) {
	var caller *string
	called := false
	backend := ApiBackend{historyExecutor: func(_ context.Context, request core.HistoryRequest, callerSessionID *string) core.HistoryResult {
		called = true
		caller = callerSessionID
		return core.HistoryResult{RequestID: request.RequestID, Value: json.RawMessage(`{"ok":true}`)}
	}}
	result, err := backend.HistoryQuery(context.Background(), core.HistoryQuerySearchHistory{Query: "q"})
	if err != nil || !called || caller != nil {
		t.Fatalf("result %#v, called %v, caller %#v, error %v", result, called, caller, err)
	}
	raw, ok := result.(json.RawMessage)
	if !ok || string(raw) != `{"ok":true}` {
		t.Fatalf("result %#v", result)
	}
	for _, test := range []struct {
		message string
		status  int
	}{
		{"action not found or not authorized", http.StatusNotFound},
		{"invalid or mismatched actions cursor", http.StatusBadRequest},
		{"malformed search_history cursor", http.StatusBadRequest},
		{"malformed search_history cursor mode", http.StatusBadRequest},
		{"search_history cursor query/scope/role/order/caller changed", http.StatusBadRequest},
		{"search query contains no searchable terms", http.StatusBadRequest},
	} {
		backend.historyExecutor = func(_ context.Context, request core.HistoryRequest, _ *string) core.HistoryResult {
			return core.HistoryResultFailed(request.RequestID, errors.New(test.message))
		}
		_, err := backend.HistoryQuery(context.Background(), core.HistoryQuerySearchHistory{Query: "q"})
		var failure *server.ApiFailure
		if !errors.As(err, &failure) || failure.Status != test.status {
			t.Errorf("%q: error %#v, want status %d", test.message, err, test.status)
		}
	}
}
