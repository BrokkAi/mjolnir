// Port of mj-server/src/server/api/events.rs.

package server

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// eventsQuery is the query of `GET /api/v1/events`.
type eventsQuery struct {
	SessionID   *string `json:"session_id"`
	WorkspaceID *string `json:"workspace_id"`
	AfterSeq    *uint64 `json:"after_seq"`
}

// eventPollInterval is how often the stream reads the durable events again
// when nothing woke it sooner. Activity does not poll SQLite: this is the
// independent durable tick that keeps a busy snapshot feed from starving it.
const eventPollInterval = 250 * time.Millisecond

// eventStreamKeepAliveSeconds is axum's `KeepAlive::default()` interval.
const eventStreamKeepAliveSeconds = 15

// events is `GET /api/v1/events`: the durable event stream as server-sent
// events, replayed after `after_seq` (or the `Last-Event-ID` header) and then
// live. Extractors: Query<EventsQuery>, HeaderMap.
func events(ctx context.Context, state *serverState, r *http.Request) (*Response, error) {
	query, err := ExtractQuery[eventsQuery](r, false)
	if err != nil {
		return nil, err
	}
	var headerCursor *uint64
	if values := r.Header.Values("Last-Event-ID"); len(values) > 0 {
		cursor, ok := parseRustU64(values[0])
		if !ok {
			return nil, ApiFailureBadRequest("Last-Event-ID must be an unsigned integer")
		}
		headerCursor = &cursor
	}
	if query.AfterSeq != nil && headerCursor != nil && *query.AfterSeq != *headerCursor {
		return nil, ApiFailureBadRequest("after_seq and Last-Event-ID disagree")
	}
	filter := core.ApiEventFilter{SessionID: query.SessionID, WorkspaceID: query.WorkspaceID}
	if filter.SessionID != nil {
		snapshot := state.snapshotRx.Borrow()
		if _, err := requireSessionRecord(&snapshot, *filter.SessionID); err != nil {
			return nil, err
		}
	}
	afterSeq := query.AfterSeq
	if afterSeq == nil {
		afterSeq = headerCursor
	}
	if afterSeq != nil && *afterSeq > math.MaxInt64 {
		return nil, ApiFailureBadRequest("event cursor exceeds the supported range")
	}
	// Subscribe before reading history. Catch-up then reads the latest activity
	// snapshot, so changes during that read cannot fall between two owners.
	snapshots := state.snapshotRx.Clone()
	backend, err := backend(state)
	if err != nil {
		snapshots.Close()
		return nil, err
	}
	first, err := backend.Events(ctx, filter, afterSeq)
	if err != nil {
		snapshots.Close()
		return nil, ApiFailureFromError(ctx, err)
	}
	if afterSeq != nil && *afterSeq > first.LatestSeq {
		snapshots.Close()
		return nil, ApiFailureBadRequest("event cursor is ahead of this database")
	}
	tx := make(chan SSEEvent, 32)
	go streamEvents(ctx, state, backend, snapshots, filter, afterSeq, first, tx)
	return SSEResponse(ctx, tx, eventStreamKeepAliveSeconds), nil
}

// streamEvents feeds one client's stream: the page already read, then each
// durable page as it grows, with the activity changes of the session
// snapshot between them. It ends when the client goes away (ctx), when the
// server shuts down, or when the backend fails; closing tx ends the stream.
func streamEvents(
	ctx context.Context,
	state *serverState,
	backend SubagentBackend,
	snapshots *sessionruntime.WatchReceiver[ViewerSnapshot],
	filter core.ApiEventFilter,
	afterSeq *uint64,
	first core.ApiEventPage,
	tx chan<- SSEEvent,
) {
	defer close(tx)
	defer snapshots.Close()
	shutdown := state.shutdown
	// The cursor through which events are queued to this client. A page read
	// without a cursor starts at the frontier it read.
	delivered := first.LatestSeq
	if afterSeq != nil {
		delivered = *afterSeq
	}
	stopped := runEventStream(ctx, shutdown, backend, snapshots, filter, first, &delivered, tx)
	switch {
	case stopped == eventStopGone:
		return
	case (stopped == eventStopShutdown || stopped == eventStopFailed) && state.handingOff():
		// The daemon is being replaced: name the cursor to resume from, so
		// the client follows the stream onto the next daemon without losing
		// or repeating an event. Shutdown never waits on a reader that
		// stopped reading, so this is sent only if it fits. A read that
		// failed during the handoff is part of the same teardown.
		select {
		case tx <- SSEEvent{
			Event: DaemonHandoffCode,
			ID:    strconv.FormatUint(delivered, 10),
			Data:  "the daemon is being replaced; reconnect from the last event ID",
		}:
		default:
		}
	case stopped == eventStopShutdown:
	case stopped == eventStopFailed:
		select {
		case <-shutdown.Done():
		case <-ctx.Done():
		case tx <- SSEEvent{Event: "stream_error", Data: "event stream unavailable; reconnect from the last event ID"}:
		}
	}
}

// sendOutcome is what became of one event offered to a client's stream.
type sendOutcome int

const (
	eventSent sendOutcome = iota
	eventSendShutdown
	eventSendGone
)

func sendStreamEvent(ctx, shutdown context.Context, tx chan<- SSEEvent, event SSEEvent) sendOutcome {
	select {
	case <-shutdown.Done():
		return eventSendShutdown
	case <-ctx.Done():
		return eventSendGone
	case tx <- event:
		return eventSent
	}
}

// runEventStream is the stream's loop. delivered is the cursor through which
// events are queued to this client.
func runEventStream(
	ctx, shutdown context.Context,
	backend SubagentBackend,
	snapshots *sessionruntime.WatchReceiver[ViewerSnapshot],
	filter core.ApiEventFilter,
	page core.ApiEventPage,
	delivered *uint64,
	tx chan<- SSEEvent,
) eventStop {
	var previousActivity ViewerSessions
	snapshotsOpen := true
	// tokio's interval ticks at once, then every period after the tick was
	// taken (MissedTickBehavior::Delay).
	poll := time.NewTimer(0)
	defer poll.Stop()
	for {
		next := page.NextAfterSeq
		caughtUp := next >= page.LatestSeq
		pending := page.Events
		page.Events = nil
	drain:
		for _, event := range pending {
			seq := event.Seq
			if data, ok := event.Event.(core.ApiEventDataInputRequired); ok && data.Request != nil {
				request := *data.Request
				toV1Elicitation(&request)
				data.Request = &request
				event.Event = data
			}
			encoded, err := SSEJSONData(event)
			if err != nil {
				slog.Error("encode native API event", "error", err)
				return eventStopGone
			}
			switch sendStreamEvent(ctx, shutdown, tx, SSEEvent{
				ID:      strconv.FormatUint(seq, 10),
				Event:   event.Event.Kind(),
				Data:    encoded,
				IDFirst: true,
			}) {
			case eventSendGone:
				return eventStopGone
			case eventSendShutdown:
				break drain
			case eventSent:
			}
			*delivered = seq
		}
		if shutdown.Err() != nil {
			return eventStopShutdown
		}
		*delivered = max(*delivered, next)
		if caughtUp {
			current := snapshots.BorrowAndUpdate().Sessions
			var activity []core.ApiEvent
			for id, row := range previousActivity.Rows.Changes(current.Rows, (*ViewerSession).Equal) {
				if row == nil || !matchesActivity(row, &filter) {
					continue
				}
				now := row.ApiActivity()
				var previous *core.ApiActivityState
				if prior, ok := previousActivity.Get(id); ok && matchesActivity(prior, &filter) {
					before := prior.ApiActivity()
					previous = &before
				}
				if previous != nil && reflect.DeepEqual(*previous, now) {
					continue
				}
				activity = append(activity, core.ApiEvent{
					// A transient frame's seq is its durable resume position,
					// not a new identity. Only durable frames receive SSE IDs.
					Seq:          *delivered,
					SessionID:    id,
					RecordedAtMs: time.Now().UnixMilli(),
					Event:        core.ApiEventDataActivityChanged{Activity: now},
				})
			}
			for _, event := range activity {
				encoded, err := SSEJSONData(event)
				if err != nil {
					slog.Error("encode transient API activity", "error", err)
					return eventStopFailed
				}
				switch sendStreamEvent(ctx, shutdown, tx, SSEEvent{Event: event.Event.Kind(), Data: encoded}) {
				case eventSendGone:
					return eventStopGone
				case eventSendShutdown:
					return eventStopShutdown
				case eventSent:
				}
			}
			previousActivity = current
			var changed <-chan struct{}
			if snapshotsOpen {
				changed = snapshots.ChangedReady()
			}
			select {
			case <-shutdown.Done():
				return eventStopShutdown
			case <-ctx.Done():
				return eventStopGone
			case <-changed:
				// Activity does not poll SQLite. Keep the independent durable
				// tick so a busy snapshot feed cannot starve it.
				snapshotsOpen = snapshots.Changed(ctx) == nil
				continue
			case <-poll.C:
				poll.Reset(eventPollInterval)
			}
		}
		// The read is abandoned when the server shuts down or the client goes
		// away, as dropping Rust's future abandons it.
		readCtx, cancel := context.WithCancel(ctx)
		stopWatching := context.AfterFunc(shutdown, cancel)
		result, err := backend.Events(readCtx, filter, &next)
		stopWatching()
		cancel()
		switch {
		case shutdown.Err() != nil:
			return eventStopShutdown
		case ctx.Err() != nil:
			return eventStopGone
		case err != nil:
			slog.Warn("read native API event stream", "error", err)
			return eventStopFailed
		}
		page = result
	}
}

// matchesActivity is whether a session row belongs to the stream's filter.
func matchesActivity(session *ViewerSession, filter *core.ApiEventFilter) bool {
	return (filter.SessionID == nil || *filter.SessionID == session.ID) &&
		(filter.WorkspaceID == nil || *filter.WorkspaceID == session.WorkspaceID)
}

// eventStop is why an event stream stopped before its client went away.
// eventStopGone is the client going away (or an event that cannot be
// encoded): the stream ends without a closing frame.
type eventStop int

const (
	eventStopShutdown eventStop = iota
	eventStopFailed
	eventStopGone
)

// loadEvents is the default backend's read of bounded durable pages away from
// the request goroutine.
func loadEvents(ctx context.Context, filter core.ApiEventFilter, afterSeq *uint64) (core.ApiEventPage, error) {
	return store.LoadAPIEvents(&filter, afterSeq, 200)
}
