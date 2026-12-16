// Port of mj-worker/src/worker_runtime/history.rs.

// Transient history requests. No history payload is written to worker
// state.

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// historyPending is one history query waiting for the controller's answer.
type historyPending struct {
	request core.HistoryRequest
	expires time.Time
	// reply is the oneshot sender (buffered for one result); closed is
	// closed once the waiting caller has gone (the receiver dropped).
	reply  chan core.HistoryResult
	closed <-chan struct{}
}

// replyClosed is Rust's oneshot::Sender::is_closed.
func (p *historyPending) replyClosed() bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}

// historyEndpoint holds the history queries waiting for the controller.
// Copies of the pointer share it, as Rust's Clone of the Arcs does.
type historyEndpoint struct {
	mu      sync.Mutex
	pending map[string]*historyPending
	// permits is a semaphore of core.MaxPending tokens.
	permits chan struct{}
	// queryTimeout is core.QueryTimeout. A field only so the test that Rust
	// runs on tokio's paused clock can shorten it.
	queryTimeout time.Duration
	// presence is set by the worker startup once daemon connections are
	// tracked. Tests that drive history directly leave it nil.
	presence *DaemonPresence
}

// defaultHistoryEndpoint is Rust's Default.
func defaultHistoryEndpoint() *historyEndpoint {
	return &historyEndpoint{
		pending:      map[string]*historyPending{},
		permits:      make(chan struct{}, core.MaxPending),
		queryTimeout: core.QueryTimeout,
	}
}

func (e *historyEndpoint) setPresence(presence *DaemonPresence) {
	e.presence = presence
}

// retainLive drops expired and abandoned queries. The caller holds mu.
func (e *historyEndpoint) retainLive() {
	now := time.Now()
	for id, entry := range e.pending {
		if !entry.expires.After(now) || entry.replyClosed() {
			delete(e.pending, id)
		}
	}
}

// RequestsForProtocol are the live queries a controller speaking
// protocolVersion can parse, after dropping expired and abandoned ones. A
// controller older than a request's feature would fail to deserialize the
// whole `HistoryRequests` reply or answer with a misleading error, so such
// requests are failed here and never listed.
func (e *historyEndpoint) RequestsForProtocol(protocolVersion uint32) []core.HistoryRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.retainLive()
	for _, id := range slices.Sorted(maps.Keys(e.pending)) {
		entry := e.pending[id]
		required, feature := core.HistoryQueryProtocolRequirement(entry.request.Query)
		if protocolVersion >= required {
			continue
		}
		delete(e.pending, id)
		message := fmt.Sprintf("%s requires controller relay protocol %d (connected controller uses %d); upgrade or restart the daemon",
			feature, required, protocolVersion)
		if required == core.RelayHistoryV4Protocol {
			message += "; list_sessions, list_actions, summarize_actions, role-filtered read_session and search_history with include_self or tool/event roles require history v4"
		} else if required == core.RelayHistoryV3Protocol {
			message += `; query_actions, read_session slices or aggregate, and search_history listing or project/since/until filters require a newer daemon`
		} else if required == core.RelayReadSessionV2Protocol {
			message += `, or retry without tail, before, max_message_chars, role="dialogue", or "self"`
		}
		result := core.HistoryResultFailed(id, errors.New(message))
		delivered := false
		if !entry.replyClosed() {
			select {
			case entry.reply <- result:
				delivered = true
			default:
			}
		}
		if !delivered {
			slog.Debug("history caller disconnected before its response")
		}
	}
	requests := make([]core.HistoryRequest, 0, len(e.pending))
	for _, id := range slices.Sorted(maps.Keys(e.pending)) {
		requests = append(requests, e.pending[id].request)
	}
	return requests
}

// Complete delivers the controller's answer to its waiting query.
func (e *historyEndpoint) Complete(result core.HistoryResult) {
	e.mu.Lock()
	entry, ok := e.pending[result.RequestID]
	delete(e.pending, result.RequestID)
	e.mu.Unlock()
	if !ok {
		return
	}
	if entry.replyClosed() {
		slog.Debug("history caller disconnected before its response")
		return
	}
	select {
	case entry.reply <- result:
	default:
		slog.Debug("history caller disconnected before its response")
	}
}

// Query queues a history query for the controller and waits for its answer.
func (e *historyEndpoint) Query(ctx context.Context, query core.HistoryQuery) (core.HistoryResult, error) {
	if err := core.ValidateHistoryRequest(query, core.RelayProtocolVersion); err != nil {
		return core.HistoryResult{}, err
	}
	tool := core.HistoryQueryToolName(query)
	// Answer in 0 ms once the daemon has been silent for the grace period;
	// the durable return notice wakes the model after reconnect.
	if e.presence != nil {
		if seconds, unavailable := e.presence.checkOrArmHistoryUnavailable(tool); unavailable {
			return core.HistoryResult{}, core.NewHistoryDaemonUnavailable(tool, seconds)
		}
	}
	select {
	case e.permits <- struct{}{}:
	default:
		return core.HistoryResult{}, errors.New("too many pending history queries; retry shortly")
	}
	defer func() { <-e.permits }()
	id, err := core.NewSessionID()
	if err != nil {
		return core.HistoryResult{}, err
	}
	deadline := time.Now().Add(e.queryTimeout)
	reply := make(chan core.HistoryResult, 1)
	closed := make(chan struct{})
	e.mu.Lock()
	e.retainLive()
	if len(e.pending) >= core.MaxPending {
		e.mu.Unlock()
		return core.HistoryResult{}, errors.New("too many pending history queries; retry shortly")
	}
	e.pending[id] = &historyPending{
		request: core.HistoryRequest{RequestID: id, Query: query},
		expires: deadline,
		reply:   reply,
		closed:  closed,
	}
	e.mu.Unlock()
	// The caller leaving, by answer, timeout or cancellation, drops its
	// pending entry (Rust's Cleanup guard and the receiver's drop).
	defer func() {
		close(closed)
		e.mu.Lock()
		delete(e.pending, id)
		e.mu.Unlock()
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	timedOut := errors.New("history query timed out; controller may be disconnected")
	if e.presence == nil {
		select {
		case result := <-reply:
			return result, nil
		case <-timer.C:
			return core.HistoryResult{}, timedOut
		case <-ctx.Done():
			return core.HistoryResult{}, ctx.Err()
		}
	}
	for {
		unavailable, stopWaiting := e.presence.whenUnavailable(ctx, presenceHistory)
		select {
		case result := <-reply:
			stopWaiting()
			return result, nil
		case <-timer.C:
			stopWaiting()
			return core.HistoryResult{}, timedOut
		case <-ctx.Done():
			stopWaiting()
			return core.HistoryResult{}, ctx.Err()
		case <-unavailable:
			stopWaiting()
		}
		// Rust's select is biased: an answer or the timeout that is already
		// there wins over the outage.
		select {
		case result := <-reply:
			return result, nil
		case <-timer.C:
			return core.HistoryResult{}, timedOut
		default:
		}
		// A reconnect during the wait keeps the query pending; only a link
		// still silent may refuse.
		if !e.presence.isHistoryUnavailableNow() {
			continue
		}
		// Dropping the pending query on return releases its capacity; a read
		// has no side effect to undo.
		seconds := e.presence.historyUnavailableSeconds()
		e.presence.armBlockedTool(tool, false, true)
		return core.HistoryResult{}, core.NewHistoryDaemonUnavailable(tool, seconds)
	}
}
