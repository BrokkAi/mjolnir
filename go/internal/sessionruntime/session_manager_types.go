// Port of mj-session-runtime/src/session_manager/types.rs.

package sessionruntime

import (
	"time"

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
	panic("unported: mj-session-runtime/src/session_manager/types.rs ProjectionAdvancedError::fmt")
}

// ReconnectDelay is the delay before the next reconnect attempt after
// `failures` consecutive failures. Doubles from `reconnectInterval` up to the
// ceiling.
func ReconnectDelay(failures uint32) time.Duration {
	panic("unported: mj-session-runtime/src/session_manager/types.rs reconnect_delay")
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
	panic("unported: mj-session-runtime/src/session_manager/types.rs StartingSessions::reconcile_attached")
}

func (s *StartingSessions) ReconcileCommitted(state *core.State) {
	panic("unported: mj-session-runtime/src/session_manager/types.rs StartingSessions::reconcile_committed")
}

func (s *StartingSessions) Event(event StartingEvent, view *client.ManagedSessionView, committed *store.CommittedState) {
	panic("unported: mj-session-runtime/src/session_manager/types.rs StartingSessions::event")
}
