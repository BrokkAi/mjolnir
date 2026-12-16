// Port of mj-worker/src/runtime_event_channel.rs.
//
// Serialize runtime-event admission with a worker's quiescence decision.
//
// Rust's tokio Notify (notify_waiters wakes the tasks already registered by
// notified().enable()) becomes a broadcast channel: a waiter takes the
// channel before it reads the state it waits on, and every notify closes it
// and installs the next one, so a change after the read is never missed.

package worker

import (
	"context"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// notifyBroadcast is a Notify for waiters that registered before notify ran.
// The zero value is ready to use.
type notifyBroadcast struct {
	lock    sync.Mutex
	changed chan struct{}
}

// changedCh is the channel closed by the next notify: take it before reading
// the state to wait on.
func (n *notifyBroadcast) changedCh() <-chan struct{} {
	n.lock.Lock()
	defer n.lock.Unlock()
	if n.changed == nil {
		n.changed = make(chan struct{})
	}
	return n.changed
}

// notifyLocked is notify for a caller that holds the owner's lock.
func (n *notifyBroadcast) notifyLocked() { n.notify() }

// notify wakes every waiter that took the channel before it.
func (n *notifyBroadcast) notify() {
	n.lock.Lock()
	defer n.lock.Unlock()
	if n.changed != nil {
		close(n.changed)
		n.changed = nil
	}
}

// quiesceMutationGate admits mutations of state outside the relay until the
// worker quiesces; quiescence waits for the admitted ones to finish.
type quiesceMutationGate struct {
	mu       sync.Mutex
	inFlight int
	quiesced bool
	notifyBroadcast
}

// quiesceMutationGuard is Rust's Arc<QuiesceMutationGuard>: every holder
// calls release once, and the last release leaves the gate.
type quiesceMutationGuard struct {
	gate *quiesceMutationGate
	// refs is guarded by gate.mu.
	refs int
}

// tryEnter admits one mutation; nil once the worker quiesced.
func (g *quiesceMutationGate) tryEnter() *quiesceMutationGuard {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.quiesced {
		return nil
	}
	g.inFlight++
	return &quiesceMutationGuard{gate: g, refs: 1}
}

// clone is Arc::clone: another holder of the same admission.
func (g *quiesceMutationGuard) clone() *quiesceMutationGuard {
	g.gate.mu.Lock()
	defer g.gate.mu.Unlock()
	g.refs++
	return g
}

// release is dropping one Arc; the last one ends the admission.
func (g *quiesceMutationGuard) release() {
	gate := g.gate
	gate.mu.Lock()
	defer gate.mu.Unlock()
	g.refs--
	if g.refs > 0 {
		return
	}
	gate.inFlight--
	if gate.inFlight == 0 {
		gate.notify()
	}
}

// runtimeEventGate counts the runtime events admitted but not yet applied,
// and pauses admission while the relay drains them.
type runtimeEventGate struct {
	mu       sync.Mutex
	queued   int
	draining bool
	quiesced bool
	notifyBroadcast
}

// runtimeEventDrainGuard is the drain of the gate's events; releasing it
// resumes admission.
type runtimeEventDrainGuard struct {
	gateRef *runtimeEventGate
}

func newRuntimeEventDrainGuard(gate *runtimeEventGate) *runtimeEventDrainGuard {
	return &runtimeEventDrainGuard{gateRef: gate}
}

func (g *runtimeEventDrainGuard) gate() *runtimeEventGate { return g.gateRef }

func (g *runtimeEventDrainGuard) release() {
	gate := g.gateRef
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.draining {
		gate.draining = false
		gate.notify()
	}
}

// RuntimeEventSender sends runtime events to the relay coordinator, through
// the gate when the channel has one.
type RuntimeEventSender struct {
	queue *runtimeEventQueue
	gate  *runtimeEventGate
	// Guarded by gate.mu. Only the retiring bridge loses admission.
	retired bool
}

// Each bridge shares the worker's queue and admission count, but has its
// own lifetime. Terminal cleanup and the next bridge keep the worker sender.
func (s *RuntimeEventSender) forBridge() *RuntimeEventSender {
	return &RuntimeEventSender{queue: s.queue, gate: s.gate}
}

// retireIfDrained runs on the relay writer after checking the applied work.
// Either an earlier reservation blocks retirement or this sender is sealed
// before a later callback can reserve a slot.
func (s *RuntimeEventSender) retireIfDrained() bool {
	gate := s.gate
	if gate == nil {
		return false
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.queued != 0 || gate.quiesced || gate.draining || s.retired {
		return false
	}
	s.retired = true
	return true
}

// runtimeEventReceiver is the coordinator's side of the channel.
type runtimeEventReceiver struct {
	queue *runtimeEventQueue
	gate  *runtimeEventGate
}

// RuntimeEventPermit is one reserved slot of the channel. Exactly one of
// Send or Release must be called.
type RuntimeEventPermit struct {
	permit *async.MpscPermit[core.RuntimeEvent]
	// gate is the gate that counted this reservation; nil once sent, when
	// the receiver's applied takes over the count.
	gate *runtimeEventGate
}

// newRuntimeEventChannel is a gated channel with room for capacity events.
func newRuntimeEventChannel(capacity int) (*RuntimeEventSender, *runtimeEventReceiver) {
	queue := newRuntimeEventQueue(capacity)
	gate := &runtimeEventGate{}
	return &RuntimeEventSender{queue: queue, gate: gate}, &runtimeEventReceiver{queue: queue, gate: gate}
}

// RuntimeEventSenderFrom is Rust's From<mpsc::Sender>: a sender with no gate.
func RuntimeEventSenderFrom(queue *runtimeEventQueue) *RuntimeEventSender {
	return &RuntimeEventSender{queue: queue}
}

// runtimeEventReceiverFrom is Rust's From<mpsc::Receiver>: a receiver with no
// gate.
func runtimeEventReceiverFrom(queue *runtimeEventQueue) *runtimeEventReceiver {
	return &runtimeEventReceiver{queue: queue}
}

// Reserve waits for room and for the gate to admit an event;
// async.ErrChannelClosed once the receiver is gone or the worker quiesced,
// ctx.Err() once ctx ends.
func (s *RuntimeEventSender) Reserve(ctx context.Context) (*RuntimeEventPermit, error) {
	gate := s.gate
	if gate == nil {
		permit, err := s.queue.Reserve(ctx)
		if err != nil {
			return nil, err
		}
		return &RuntimeEventPermit{permit: permit}, nil
	}
	for {
		changed := gate.changedCh()
		gate.mu.Lock()
		if gate.quiesced || s.retired {
			gate.mu.Unlock()
			return nil, async.ErrChannelClosed
		}
		paused := gate.draining
		gate.mu.Unlock()
		if paused {
			select {
			case <-changed:
				continue
			case <-s.queue.Closed():
				return nil, async.ErrChannelClosed
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		permit, err := s.queue.Reserve(ctx)
		if err != nil {
			return nil, err
		}
		gate.mu.Lock()
		if gate.quiesced || s.retired {
			gate.mu.Unlock()
			permit.Drop()
			return nil, async.ErrChannelClosed
		}
		paused = gate.draining
		if !paused {
			gate.queued++
		}
		gate.mu.Unlock()
		if paused {
			permit.Drop()
			continue
		}
		return &RuntimeEventPermit{permit: permit, gate: gate}, nil
	}
}

// closed is Rust's Sender::closed: the channel that is closed once the
// receiver is gone.
func (s *RuntimeEventSender) closed() <-chan struct{} { return s.queue.Closed() }

// Send waits for room and sends event; the error is Reserve's.
func (s *RuntimeEventSender) Send(ctx context.Context, event core.RuntimeEvent) error {
	permit, err := s.Reserve(ctx)
	if err != nil {
		return err
	}
	permit.Send(event)
	return nil
}

// TrySend sends without waiting: async.ErrChannelFull or
// async.ErrChannelClosed when it cannot.
func (s *RuntimeEventSender) TrySend(event core.RuntimeEvent) error {
	permit, ok := s.queue.TryReserve()
	if !ok {
		if s.queue.IsClosed() {
			return async.ErrChannelClosed
		}
		return async.ErrChannelFull
	}
	if gate := s.gate; gate != nil {
		gate.mu.Lock()
		if gate.quiesced || s.retired {
			gate.mu.Unlock()
			permit.Drop()
			return async.ErrChannelClosed
		}
		if gate.draining {
			gate.mu.Unlock()
			permit.Drop()
			return async.ErrChannelFull
		}
		gate.queued++
		gate.mu.Unlock()
	}
	permit.Send(event)
	return nil
}

// Send fills the reserved slot; the receiver's applied ends the gate's count.
func (p *RuntimeEventPermit) Send(event core.RuntimeEvent) {
	p.permit.Send(event)
	p.gate = nil
}

// Release gives the slot back unused (Rust's Drop of an unsent permit) and
// wakes whoever waits for the gate's count to fall.
func (p *RuntimeEventPermit) Release() {
	if gate := p.gate; gate != nil {
		gate.mu.Lock()
		gate.queued--
		gate.mu.Unlock()
		gate.notify()
		p.gate = nil
	}
	p.permit.Drop()
}

// receiver is the queue the coordinator reads events from.
func (r *runtimeEventReceiver) receiver() *async.MpscReceiver[core.RuntimeEvent] { return r.queue.rx }

// tryRecv takes an event if one is queued.
func (r *runtimeEventReceiver) tryRecv() (core.RuntimeEvent, bool) {
	event, ok, _ := r.queue.rx.TryRecv()
	return event, ok
}

// len is the number of queued events.
func (r *runtimeEventReceiver) len() int { return r.queue.rx.Len() }

// closeReceiver drops the receiver: later sends fail.
func (r *runtimeEventReceiver) closeReceiver() { r.queue.rx.Drop() }

// applied tells the gate one admitted event has been applied.
func (r *runtimeEventReceiver) applied() {
	if gate := r.gate; gate != nil {
		gate.mu.Lock()
		gate.queued--
		gate.mu.Unlock()
		gate.notify()
	}
}

// quiesceShutdown seals the replies a quiescing worker still owes and holds
// the suspend request it accepted.
type quiesceShutdown struct {
	mu             sync.Mutex
	closed         bool
	pendingReplies int
	accepted       *core.SuspendRequest
	notifyBroadcast
}

// quiesceReplyGuard is one reply admitted before the seal; release it once
// the reply is delivered.
type quiesceReplyGuard struct {
	shutdown *quiesceShutdown
}

func (g *quiesceReplyGuard) release() {
	shutdown := g.shutdown
	shutdown.mu.Lock()
	shutdown.pendingReplies--
	done := shutdown.pendingReplies == 0
	shutdown.mu.Unlock()
	if done {
		shutdown.notify()
	}
}

// tryBeginReply admits a reply; nil once the shutdown is sealed.
func (s *quiesceShutdown) tryBeginReply() *quiesceReplyGuard {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.pendingReplies++
	return &quiesceReplyGuard{shutdown: s}
}

// close seals admission.
func (s *quiesceShutdown) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.notify()
}

// closeAndWait seals admission and waits for the admitted replies to be
// delivered; it returns the accepted request, nil when there is none or ctx
// ended first.
func (s *quiesceShutdown) closeAndWait(ctx context.Context) *core.SuspendRequest {
	s.close()
	for {
		changed := s.changedCh()
		s.mu.Lock()
		if s.pendingReplies == 0 {
			accepted := s.acceptedLocked()
			s.mu.Unlock()
			return accepted
		}
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil
		}
	}
}

// acceptedLocked is a copy of the accepted request.
func (s *quiesceShutdown) acceptedLocked() *core.SuspendRequest {
	if s.accepted == nil {
		return nil
	}
	accepted := core.DeepClone(*s.accepted)
	return &accepted
}

// recordAccepted keeps the first request accepted.
func (s *quiesceShutdown) recordAccepted(request core.SuspendRequest) {
	s.mu.Lock()
	if s.accepted == nil {
		accepted := core.DeepClone(request)
		s.accepted = &accepted
	}
	s.mu.Unlock()
	s.notify()
}

func (s *quiesceShutdown) acceptedRequest() *core.SuspendRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acceptedLocked()
}

// ownsRequest is whether request is the one this shutdown accepted: the same
// operation by the same worker.
func (s *quiesceShutdown) ownsRequest(request core.SuspendRequest) bool {
	accepted := s.acceptedRequest()
	return accepted != nil && accepted.Operation == request.Operation && accepted.Worker == request.Worker
}

// waitUntilRepliesDelivered waits until no admitted reply is pending; it
// returns early when ctx ends.
func (s *quiesceShutdown) waitUntilRepliesDelivered(ctx context.Context) {
	for {
		changed := s.changedCh()
		s.mu.Lock()
		pending := s.pendingReplies
		s.mu.Unlock()
		if pending == 0 {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// waitForAccepted waits until a request was accepted and no admitted reply is
// pending; the zero request when ctx ended first.
func (s *quiesceShutdown) waitForAccepted(ctx context.Context) core.SuspendRequest {
	for {
		changed := s.changedCh()
		s.mu.Lock()
		if s.pendingReplies == 0 && s.accepted != nil {
			accepted := *s.acceptedLocked()
			s.mu.Unlock()
			return accepted
		}
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return core.SuspendRequest{}
		}
	}
}
