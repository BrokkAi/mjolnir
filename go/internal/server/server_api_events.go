// Port of mj-server/src/server/api/events.rs.

package server

import (
	"context"
	"net/http"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// eventsQuery is the query of `GET /api/v1/events`.
type eventsQuery struct {
	SessionID   *string `json:"session_id"`
	WorkspaceID *string `json:"workspace_id"`
	AfterSeq    *uint64 `json:"after_seq"`
}

// events is `GET /api/v1/events`: the durable event stream as server-sent
// events, replayed after `after_seq` (or the `Last-Event-ID` header) and then
// live. Extractors: Query<EventsQuery>, HeaderMap.
func events(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	panic("unported: mj-server/src/server/api/events.rs events")
}

func matchesActivity(session *ViewerSession, filter *core.ApiEventFilter) bool {
	panic("unported: mj-server/src/server/api/events.rs matches_activity")
}

// eventStop is why an event stream stopped before its client went away.
type eventStop int

const (
	eventStopShutdown eventStop = iota
	eventStopFailed
)

// loadEvents is the default backend's read of bounded durable pages away from
// the request goroutine.
func loadEvents(ctx context.Context, filter core.ApiEventFilter, afterSeq *uint64) (core.ApiEventPage, error) {
	panic("unported: mj-server/src/server/api/events.rs load_events")
}
