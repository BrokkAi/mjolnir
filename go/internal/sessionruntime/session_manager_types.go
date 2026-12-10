// Port of mj-session-runtime/src/session_manager/types.rs.

package sessionruntime

import (
	"errors"
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// ProjectionAdvancedError says the durable projection is ahead of what a
// connection could apply: the cursor it needs is Required.
type ProjectionAdvancedError struct {
	Required core.RelayCursor
}

// Error is Rust's Display.
func (e *ProjectionAdvancedError) Error() string {
	return fmt.Sprintf("relay projection advanced to at least %d:%s", e.Required.Ordinal, e.Required.Digest)
}

// ReconnectDelay is the delay before the next reconnect attempt after
// `failures` consecutive failures. Doubles from `reconnectInterval` up to the
// ceiling.
func ReconnectDelay(failures uint32) time.Duration {
	return reconnectDelay(reconnectInterval, failures)
}

func reconnectDelay(interval time.Duration, failures uint32) time.Duration {
	doubling := uint32(0)
	if failures > 0 {
		doubling = min(failures-1, 31)
	}
	// One second shifted at most 31 places is 2.1e18 ns, inside int64, so the
	// product never overflows before the ceiling applies.
	return min(interval*(time.Duration(1)<<doubling), reconnectBackoffCeiling)
}

// StartingSessions are the sessions whose create the manager guards before
// their record is durable. One owner (the manager task) holds it.
type StartingSessions struct {
	phases map[string]startingSessionPhase
}

type startingSessionPhase int

const (
	startingSessionPhaseGuarded startingSessionPhase = iota
	startingSessionPhaseAwaitingTarget
)

// NewStartingSessions is an empty set (Rust's Default).
func NewStartingSessions() *StartingSessions {
	return &StartingSessions{phases: map[string]startingSessionPhase{}}
}

// ReconcileAttached drops the starting sessions whose target is attached.
// protocol answers the negotiated relay protocol of an attached session.
func (s *StartingSessions) ReconcileAttached(protocol func(sessionID string) (uint32, bool)) {
	for id, phase := range s.phases {
		if phase == startingSessionPhaseGuarded {
			continue
		}
		if _, attached := protocol(id); attached {
			delete(s.phases, id)
		}
	}
}

// ReconcileCommitted drops the starting sessions whose durable record is gone
// or archived.
func (s *StartingSessions) ReconcileCommitted(state *core.StateState) {
	for id, phase := range s.phases {
		if phase == startingSessionPhaseGuarded {
			continue
		}
		if record := state.Sessions.GetShared(id); record == nil || record.Archived {
			delete(s.phases, id)
		}
	}
}

// Event handles one launch registration message. view is the session's
// published view, when it has one; committed is the durable state feed, nil
// when the manager has none.
func (s *StartingSessions) Event(event StartingEvent, view *client.ManagedSessionView, committed *store.CommittedState) {
	if committed != nil {
		s.ReconcileCommitted(&committed.State)
	}
	switch event := event.(type) {
	case StartingEventRestore:
		var result error
		if committed != nil {
			if _, present := s.phases[event.SessionID]; !present {
				s.phases[event.SessionID] = startingSessionPhaseAwaitingTarget
			}
			s.ReconcileCommitted(&committed.State)
		} else {
			result = errors.New("launch restoration requires the durable state feed")
		}
		event.Reply.Send(result)
	case StartingEventRegister:
		var result async.Result[*StartingSessionRegistration]
		if committed == nil {
			result.Err = errors.New("launch registration requires the durable state feed")
		} else if _, present := s.phases[event.SessionID]; !present {
			s.phases[event.SessionID] = startingSessionPhaseGuarded
			// The reply owns the guard until the creator receives it.
			// Dropping either side releases an uncommitted entry.
			sessionID := event.SessionID
			result.Value = &StartingSessionRegistration{SessionID: &sessionID, Launches: event.Launches}
		} else {
			result.Err = errors.New("session launch is already registered")
		}
		if !event.Reply.Send(result) && result.Value != nil {
			// The creator is gone: the registration's drop releases the entry.
			result.Value.Close()
		}
	case StartingEventPublished:
		var result error
		if _, present := s.phases[event.SessionID]; present && committed != nil {
			s.phases[event.SessionID] = startingSessionPhaseAwaitingTarget
			// The writer publishes before replying to the commit. Read
			// its latest state here even if its watch coalesced failure
			// and removal before this handover reached the manager.
			s.ReconcileCommitted(&committed.State)
		} else {
			result = errors.New("session launch registration is unavailable")
		}
		event.Reply.Send(result)
	case StartingEventAborted:
		if phase, present := s.phases[event.SessionID]; present && phase == startingSessionPhaseGuarded {
			delete(s.phases, event.SessionID)
		}
	case StartingEventRoute:
		var protocol *uint32
		if view != nil && view.Snapshot != nil {
			protocol = view.Snapshot.Operational.Get().RelayProtocolVersion
		}
		var route client.ParentMessageRoute
		switch {
		case protocol != nil:
			delete(s.phases, event.SessionID)
			version := *protocol
			route = client.ParentMessageRoutePublished{RelayProtocolVersion: &version}
		case s.has(event.SessionID):
			route = client.ParentMessageRouteStarting{}
		case view != nil:
			route = client.ParentMessageRoutePublished{}
		default:
			route = client.ParentMessageRouteUnmanaged{}
		}
		event.Reply.Send(route)
	}
}

func (s *StartingSessions) has(sessionID string) bool {
	_, present := s.phases[sessionID]
	return present
}
