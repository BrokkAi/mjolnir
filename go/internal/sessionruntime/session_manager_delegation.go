// Port of mj-session-runtime/src/session_manager/delegation.rs.

// Direct control observations. Dashboard backpressure cannot delay this feed.

package sessionruntime

import (
	"context"
	"sync"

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
	panic("unported: mj-session-runtime/src/session_manager/delegation.rs turn_imminent_until_ms")
}

// QueuedHandbacks are the handback requests this session's worker queue holds
// that the worker has not completed. The queue owns a request until the
// daemon executes it.
func (o *DelegationObservation) QueuedHandbacks() []string {
	panic("unported: mj-session-runtime/src/session_manager/delegation.rs DelegationObservation::queued_handbacks")
}

func DelegationObservationFromView(view *client.ManagedSessionView) (*DelegationObservation, bool) {
	panic("unported: mj-session-runtime/src/session_manager/delegation.rs DelegationObservation::from_view")
}

// delegationMailbox is the shared mailbox behind the sender, the publishers
// and the one reader; mu guards every field.
type delegationMailbox struct {
	mu             sync.Mutex
	nextGeneration uint64
	current        map[string]delegationCurrent
	pending        map[string]*DelegationObservation
	ready          []string
}

// delegationCurrent is the latest generation and observation per session.
type delegationCurrent struct {
	generation  uint64
	observation *DelegationObservation
}

func (m *delegationMailbox) enqueue(id string, value *DelegationObservation) {
	panic("unported: mj-session-runtime/src/session_manager/delegation.rs Mailbox::enqueue")
}

// DelegationSender registers publishers on the delegation feed. It is copied
// freely.
type DelegationSender struct {
	mailbox *delegationMailbox
	wake    MpscSender[struct{}]
}

// DelegationUpdates is the feed's one reader.
type DelegationUpdates struct {
	mailbox *delegationMailbox
	wake    *MpscReceiver[struct{}]
}

// DelegationPublisher publishes one session's observations under a
// generation; closing it (Rust's Drop) publishes the session's end.
type DelegationPublisher struct {
	sender     DelegationSender
	session    string
	generation uint64
}

func (s DelegationSender) Register(session string) *DelegationPublisher {
	panic("unported: mj-session-runtime/src/session_manager/delegation.rs DelegationSender::register")
}

func (p *DelegationPublisher) Publish(view *client.ManagedSessionView) {
	panic("unported: mj-session-runtime/src/session_manager/delegation.rs DelegationPublisher::publish")
}

// Close is Rust's Drop.
func (p *DelegationPublisher) Close() {
	panic("unported: mj-session-runtime/src/session_manager/delegation.rs DelegationPublisher::drop")
}

// Recv waits for the next session's observation; nil observation means the
// session ended; false when the feed is closed or ctx ended.
func (u *DelegationUpdates) Recv(ctx context.Context) (sessionID string, observation *DelegationObservation, ok bool) {
	panic("unported: mj-session-runtime/src/session_manager/delegation.rs DelegationUpdates::recv")
}

func DelegationChannel() (DelegationSender, *DelegationUpdates) {
	panic("unported: mj-session-runtime/src/session_manager/delegation.rs delegation_channel")
}
