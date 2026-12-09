// Port of mj-session-runtime/src/session_manager/delegation.rs.

// Direct control observations. Dashboard backpressure cannot delay this feed.

package sessionruntime

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// DelegationObservation is what the delegation feed reads off one session's
// view.
type DelegationObservation struct {
	Requests core.SharedSnapshot[[]core.SubagentToolRequest]
	// PeerAccepted are the requests a colocated target worker already
	// accepted. The daemon keeps their mailbox route even if the target
	// protocol is not published yet.
	PeerAccepted map[string]struct{}
	Completed    []string
	// Outcome is present only once the worker has resolved this ending,
	// including its assessment and retries. Completion cannot observe an
	// intermediate stop.
	Outcome          *core.MaterializedTurnOutcome
	InFlight         []string
	CredentialSignal *core.CredentialSyncSignal
	// Whether the processes the last turn left running are still alive, as
	// the worker published it. A change re-evaluates a held child.
	WorkLiveness *core.WorkLiveness
	// Mailbox events the worker accepted and has not handed to the agent. A
	// child's park waits for its report to leave this list, so its change is
	// an observation of the parent.
	UndeliveredMailboxEventKeys []string
	// When a background task settled and a harness turn of the session's own
	// may be about to open (see `mj_core::activity::turn_imminent`). While
	// this is in the future, a held child's "processes exited" wake waits for
	// that turn instead of racing it with a prompt. `None` when no such turn
	// is expected.
	TurnImminentUntilMs *int64
}

// TurnImminentUntilMs is when a harness turn of the session's own may be
// about to open, from the worker's published facts: one millisecond past
// `core.ImminentTurnWindowMs`, so a recheck at that time sees the window as
// over. ok is false when no such turn is expected.
//
// The worker owns the fact (see `core.TurnImminent`); the daemon reads the
// same derivation from the observation that decided a hold, and from the live
// view when a submitted wake is refused on it.
func TurnImminentUntilMs(operational *core.RelayOperationalState, nowMs int64) (int64, bool) {
	facts := operational.Facts()
	imminent := core.TurnImminent(&facts, nowMs)
	if operational.TaskSettledAtMs == nil || !imminent {
		return 0, false
	}
	return core.SaturatingAddInt64(core.SaturatingAddInt64(*operational.TaskSettledAtMs, core.ImminentTurnWindowMs), 1), true
}

// QueuedHandbacks are the handback requests this session's worker queue holds
// that the worker has not completed. The queue owns a request until the
// daemon executes it.
func (o *DelegationObservation) QueuedHandbacks() []string {
	queued := []string{}
	for _, request := range *o.Requests.Get() {
		if _, handback := request.Action.(core.SubagentToolActionHandback); handback && !slices.Contains(o.Completed, request.RequestID) {
			queued = append(queued, request.RequestID)
		}
	}
	return queued
}

// executionIsIdle is whether the execution state is Idle, Rust's default
// (what a zero MaterializedSession carries).
func executionIsIdle(execution core.MaterializedExecutionState) bool {
	if execution == nil {
		return true
	}
	_, idle := execution.(core.MaterializedExecutionStateIdle)
	return idle
}

// DelegationObservationFromView reads the observation off a view; ok is false
// for a view with no snapshot, which is not evidence that durable requests
// disappeared.
func DelegationObservationFromView(view *client.ManagedSessionView) (*DelegationObservation, bool) {
	snapshot := view.Snapshot
	if snapshot == nil {
		return nil, false
	}
	operational := snapshot.Operational.Get()
	completed := make([]string, 0, len(*snapshot.SubagentCompletions.Get()))
	for _, completion := range *snapshot.SubagentCompletions.Get() {
		completed = append(completed, completion.RequestID)
	}
	var outcome *core.MaterializedTurnOutcome
	if last := snapshot.Materialized.LastTurnOutcome; last != nil &&
		view.Connected && executionIsIdle(snapshot.Materialized.Execution) && !ChildTurnPending(snapshot) {
		copied := *last
		outcome = &copied
	}
	inFlight := []string{}
	if turn := snapshot.Materialized.ActiveTurn; turn != nil {
		inFlight = append(inFlight, turn.CommandID)
	}
	for _, prompt := range snapshot.Materialized.QueuedPrompts {
		inFlight = append(inFlight, prompt.CommandID)
	}
	var signal *core.CredentialSyncSignal
	if snapshot.LatestCredentialSyncSignal != nil {
		copied := *snapshot.LatestCredentialSyncSignal
		signal = &copied
	}
	var liveness *core.WorkLiveness
	if operational.WorkLiveness != nil {
		copied := *operational.WorkLiveness
		liveness = &copied
	}
	var imminent *int64
	if until, ok := TurnImminentUntilMs(operational, core.EpochMillis()); ok {
		imminent = &until
	}
	return &DelegationObservation{
		Requests:                    snapshot.SubagentRequests,
		PeerAccepted:                maps.Clone(*snapshot.SubagentPeerAcceptedRequests.Get()),
		Completed:                   completed,
		Outcome:                     outcome,
		InFlight:                    inFlight,
		CredentialSignal:            signal,
		WorkLiveness:                liveness,
		UndeliveredMailboxEventKeys: append([]string{}, operational.UndeliveredMailboxEventKeys...),
		TurnImminentUntilMs:         imminent,
	}, true
}

// equal is Rust's derived PartialEq.
func (o *DelegationObservation) equal(other *DelegationObservation) bool {
	return core.ValueEqual(o, other)
}

// delegationMailbox is the shared mailbox behind the sender, the publishers
// and the one reader; mu guards every field.
type delegationMailbox struct {
	mu             sync.Mutex
	nextGeneration uint64
	current        map[string]delegationCurrent
	pending        map[string]*DelegationObservation
	ready          []string
	// closed is set by the sender side's Close: the feed has ended (Rust
	// drops the last sender), so once ready drains the reader sees it closed.
	closed bool
}

// delegationCurrent is the latest generation and observation per session.
type delegationCurrent struct {
	generation  uint64
	observation *DelegationObservation
}

// enqueue sets the session's pending observation (nil revokes it), queueing
// the session behind the others when it was not pending. The caller holds mu.
func (m *delegationMailbox) enqueue(id string, value *DelegationObservation) {
	if _, pending := m.pending[id]; !pending {
		m.ready = append(m.ready, id)
	}
	m.pending[id] = value
}

// DelegationSender registers publishers on the delegation feed. It is copied
// freely.
type DelegationSender struct {
	mailbox *delegationMailbox
	wake    async.MpscSender[struct{}]
}

// DelegationUpdates is the feed's one reader.
type DelegationUpdates struct {
	mailbox *delegationMailbox
	wake    *async.MpscReceiver[struct{}]
}

// DelegationPublisher publishes one session's observations under a
// generation; closing it (Rust's Drop) publishes the session's end.
type DelegationPublisher struct {
	sender     DelegationSender
	session    string
	generation uint64
}

// wakeReader tells the reader a mailbox entry is pending. A full wake channel
// already holds a wake, which covers this one.
func (s DelegationSender) wakeReader() {
	_ = s.wake.TrySend(struct{}{})
}

// Close ends the feed, as dropping the last Rust sender does: the reader
// takes what is queued, then sees the feed closed. Closing again does
// nothing.
func (s DelegationSender) Close() {
	s.mailbox.mu.Lock()
	s.mailbox.closed = true
	s.mailbox.mu.Unlock()
	s.wakeReader()
}

func (s DelegationSender) Register(session string) *DelegationPublisher {
	s.mailbox.mu.Lock()
	s.mailbox.nextGeneration++
	generation := s.mailbox.nextGeneration
	s.mailbox.current[session] = delegationCurrent{generation: generation}
	// A replacement revokes both queued and already-consumed observations
	// until its own durable queue is available.
	s.mailbox.enqueue(session, nil)
	s.mailbox.mu.Unlock()
	s.wakeReader()
	return &DelegationPublisher{sender: s, session: session, generation: generation}
}

func (p *DelegationPublisher) Publish(view *client.ManagedSessionView) {
	// A disconnected view is not evidence that durable requests disappeared.
	value, ok := DelegationObservationFromView(view)
	if !ok {
		return
	}
	mailbox := p.sender.mailbox
	mailbox.mu.Lock()
	current, registered := mailbox.current[p.session]
	if !registered || current.generation != p.generation || (current.observation != nil && current.observation.equal(value)) {
		mailbox.mu.Unlock()
		return
	}
	current.observation = value
	mailbox.current[p.session] = current
	mailbox.enqueue(p.session, value)
	mailbox.mu.Unlock()
	p.sender.wakeReader()
}

// Close is Rust's Drop.
func (p *DelegationPublisher) Close() {
	mailbox := p.sender.mailbox
	mailbox.mu.Lock()
	current, registered := mailbox.current[p.session]
	if !registered || current.generation != p.generation {
		mailbox.mu.Unlock()
		return
	}
	delete(mailbox.current, p.session)
	mailbox.enqueue(p.session, nil)
	mailbox.mu.Unlock()
	p.sender.wakeReader()
}

// Recv waits for the next session's observation; nil observation means the
// session ended; false when the feed is closed or ctx ended.
func (u *DelegationUpdates) Recv(ctx context.Context) (sessionID string, observation *DelegationObservation, ok bool) {
	for {
		u.mailbox.mu.Lock()
		if len(u.mailbox.ready) > 0 {
			id := u.mailbox.ready[0]
			u.mailbox.ready = u.mailbox.ready[1:]
			value, queued := u.mailbox.pending[id]
			if !queued {
				u.mailbox.mu.Unlock()
				panic("queued delegation observation")
			}
			delete(u.mailbox.pending, id)
			u.mailbox.mu.Unlock()
			return id, value, true
		}
		closed := u.mailbox.closed
		u.mailbox.mu.Unlock()
		if closed {
			return "", nil, false
		}
		if _, woken := u.wake.Recv(ctx); !woken {
			return "", nil, false
		}
	}
}

func DelegationChannel() (DelegationSender, *DelegationUpdates) {
	mailbox := &delegationMailbox{
		current: map[string]delegationCurrent{},
		pending: map[string]*DelegationObservation{},
	}
	wake, wakes := async.NewMpsc[struct{}](1)
	return DelegationSender{mailbox: mailbox, wake: wake}, &DelegationUpdates{mailbox: mailbox, wake: wakes}
}
