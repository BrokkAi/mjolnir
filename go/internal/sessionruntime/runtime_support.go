// Go support for the Rust channel, task and lock idioms mj-session-runtime
// uses (tokio oneshot, mpsc and watch channels, OnceLock, JoinSet). It has no
// Rust counterpart: the ported files use these types where the Rust source
// names the tokio ones, so every body agent reads the same semantics.
//
// Ownership rules the bodies follow (AGENTS.md "Concurrency"): one goroutine
// owns each piece of state (the session actor owns its connection and view;
// the manager task owns its actor table) and everything else asks it through
// a command channel; no state is shared through locks except the explicit
// Arc<Mutex<..>> fields of the Rust source, which stay a sync.Mutex next to
// the data they guard.

package sessionruntime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Result is Rust's `Result<T>` where it travels through a channel: the value
// or the error that stands for the failure.
type Result[T any] struct {
	Value T
	Err   error
}

// ErrChannelClosed is the error of a send to a channel whose receiver is gone
// (tokio's SendError) and of a receive from a oneshot whose sender was dropped
// (RecvError).
var ErrChannelClosed = errors.New("channel closed")

// ErrChannelFull is the error of TrySend on a full bounded channel.
var ErrChannelFull = errors.New("no available capacity")

// OneshotSender is the sending half of tokio's oneshot channel. It sends at
// most one value; Drop (or garbage) without a send closes the receiver.
type OneshotSender[T any] struct{ state *oneshotState[T] }

// OneshotReceiver is the receiving half of a oneshot channel.
type OneshotReceiver[T any] struct{ state *oneshotState[T] }

type oneshotState[T any] struct {
	mu    sync.Mutex
	value T
	sent  bool
	// ready is closed once the sender sent or was dropped.
	ready chan struct{}
	// gone is closed once the receiver was dropped.
	gone chan struct{}
	// finished is set when ready has been closed.
	finished bool
	// goneSet is set when gone has been closed.
	goneSet bool
}

// NewOneshot is `oneshot::channel()`.
func NewOneshot[T any]() (*OneshotSender[T], *OneshotReceiver[T]) {
	state := &oneshotState[T]{ready: make(chan struct{}), gone: make(chan struct{})}
	return &OneshotSender[T]{state: state}, &OneshotReceiver[T]{state: state}
}

// Send delivers value; it reports false when the receiver is gone or a value
// was already sent or the sender dropped, and value is then not delivered.
func (s *OneshotSender[T]) Send(value T) bool {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.finished || st.goneSet {
		return false
	}
	st.value = value
	st.sent = true
	st.finished = true
	close(st.ready)
	return true
}

// Drop is Rust dropping the sender unsent: the receiver sees the channel
// closed. It is a no-op after Send.
func (s *OneshotSender[T]) Drop() {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.finished {
		st.finished = true
		close(st.ready)
	}
}

// Closed is closed once the receiver is gone (`Sender::closed`).
func (s *OneshotSender[T]) Closed() <-chan struct{} { return s.state.gone }

// IsClosed reports whether the receiver is gone.
func (s *OneshotSender[T]) IsClosed() bool {
	select {
	case <-s.state.gone:
		return true
	default:
		return false
	}
}

// Recv waits for the value. It fails with ErrChannelClosed when the sender
// was dropped unsent, and with ctx's error when ctx ends first.
func (r *OneshotReceiver[T]) Recv(ctx context.Context) (T, error) {
	st := r.state
	select {
	case <-st.ready:
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.sent {
		var zero T
		return zero, ErrChannelClosed
	}
	return st.value, nil
}

// TryRecv takes the value if it has arrived. pending is true while the sender
// is still alive and has not sent.
func (r *OneshotReceiver[T]) TryRecv() (value T, pending bool, err error) {
	st := r.state
	select {
	case <-st.ready:
	default:
		return value, true, nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.sent {
		return value, false, ErrChannelClosed
	}
	return st.value, false, nil
}

// Drop is Rust dropping the receiver: the sender's Closed channel closes.
func (r *OneshotReceiver[T]) Drop() {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.goneSet {
		st.goneSet = true
		close(st.gone)
	}
}

// MpscSender is the sending half of tokio's bounded mpsc channel. It is
// copied freely (Rust's Clone).
type MpscSender[T any] struct{ state *mpscState[T] }

// MpscReceiver is the receiving half of a bounded mpsc channel; one goroutine
// owns it.
type MpscReceiver[T any] struct{ state *mpscState[T] }

type mpscState[T any] struct {
	mu       sync.Mutex
	capacity int
	queue    []T
	// reserved is the slots Reserve set aside and not yet used or dropped.
	reserved int
	// closed is set by the receiver's Close or Drop: no further sends.
	closed bool
	// readable is closed and replaced when a value arrives or the channel
	// closes; writable is closed and replaced when room frees or it closes.
	readable chan struct{}
	writable chan struct{}
	gone     chan struct{}
}

// NewMpsc is `mpsc::channel(capacity)`.
func NewMpsc[T any](capacity int) (MpscSender[T], *MpscReceiver[T]) {
	state := &mpscState[T]{
		capacity: capacity,
		readable: make(chan struct{}),
		writable: make(chan struct{}),
		gone:     make(chan struct{}),
	}
	return MpscSender[T]{state: state}, &MpscReceiver[T]{state: state}
}

// Send waits for room and queues value. It fails with ErrChannelClosed once
// the receiver is gone, and with ctx's error when ctx ends first.
func (s MpscSender[T]) Send(ctx context.Context, value T) error {
	st := s.state
	for {
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			return ErrChannelClosed
		}
		if len(st.queue)+st.reserved < st.capacity {
			st.queue = append(st.queue, value)
			close(st.readable)
			st.readable = make(chan struct{})
			st.mu.Unlock()
			return nil
		}
		writable := st.writable
		st.mu.Unlock()
		select {
		case <-writable:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// TrySend queues value without waiting: ErrChannelFull when there is no room,
// ErrChannelClosed when the receiver is gone.
func (s MpscSender[T]) TrySend(value T) error {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return ErrChannelClosed
	}
	if len(st.queue)+st.reserved >= st.capacity {
		return ErrChannelFull
	}
	st.queue = append(st.queue, value)
	close(st.readable)
	st.readable = make(chan struct{})
	return nil
}

// MpscPermit is one slot of a bounded channel set aside by Reserve (tokio's
// mpsc::Permit): its Send neither waits nor fails, and Drop gives the slot
// back unused.
type MpscPermit[T any] struct {
	state *mpscState[T]
	used  bool
}

// Reserve waits for room and sets one slot aside (`Sender::reserve`). It
// fails with ErrChannelClosed once the receiver is gone, and with ctx's
// error when ctx ends first.
func (s MpscSender[T]) Reserve(ctx context.Context) (*MpscPermit[T], error) {
	st := s.state
	for {
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			return nil, ErrChannelClosed
		}
		if len(st.queue)+st.reserved < st.capacity {
			st.reserved++
			st.mu.Unlock()
			return &MpscPermit[T]{state: st}, nil
		}
		writable := st.writable
		st.mu.Unlock()
		select {
		case <-writable:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Send queues value in the reserved slot. A receiver that went away since
// the reservation drops the value, as tokio does.
func (p *MpscPermit[T]) Send(value T) {
	st := p.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if p.used {
		return
	}
	p.used = true
	st.reserved--
	if st.closed {
		return
	}
	st.queue = append(st.queue, value)
	close(st.readable)
	st.readable = make(chan struct{})
}

// Drop gives the slot back unused. It is a no-op after Send.
func (p *MpscPermit[T]) Drop() {
	st := p.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if p.used {
		return
	}
	p.used = true
	st.reserved--
	close(st.writable)
	st.writable = make(chan struct{})
}

// IsClosed reports whether the receiver is gone.
func (s MpscSender[T]) IsClosed() bool {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.closed
}

// Closed is closed once the receiver is gone (`Sender::closed`).
func (s MpscSender[T]) Closed() <-chan struct{} { return s.state.gone }

// Recv waits for the next value; false when the channel is closed and
// drained, or ctx ended.
func (r *MpscReceiver[T]) Recv(ctx context.Context) (T, bool) {
	st := r.state
	for {
		st.mu.Lock()
		if len(st.queue) > 0 {
			value := st.queue[0]
			var zero T
			st.queue[0] = zero
			st.queue = st.queue[1:]
			close(st.writable)
			st.writable = make(chan struct{})
			st.mu.Unlock()
			return value, true
		}
		if st.closed {
			st.mu.Unlock()
			var zero T
			return zero, false
		}
		readable := st.readable
		st.mu.Unlock()
		select {
		case <-readable:
		case <-ctx.Done():
			var zero T
			return zero, false
		}
	}
}

// TryRecv takes a queued value without waiting. ok is false when none is
// queued; closed then tells a closed, drained channel from an empty one.
func (r *MpscReceiver[T]) TryRecv() (value T, ok bool, closed bool) {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.queue) > 0 {
		value = st.queue[0]
		var zero T
		st.queue[0] = zero
		st.queue = st.queue[1:]
		close(st.writable)
		st.writable = make(chan struct{})
		return value, true, false
	}
	return value, false, st.closed
}

// Len is the number of queued values (`Receiver::len`).
func (r *MpscReceiver[T]) Len() int {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	return len(r.state.queue)
}

// Close stops further sends; values already queued stay receivable
// (`Receiver::close`). Dropping the receiver is Close.
func (r *MpscReceiver[T]) Close() {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.closed {
		st.closed = true
		close(st.gone)
		close(st.readable)
		st.readable = make(chan struct{})
		close(st.writable)
		st.writable = make(chan struct{})
	}
}

// WatchSender is the sending half of tokio's watch channel: one current value
// and a version that each receiver compares with the one it last saw.
type WatchSender[T any] struct{ state *watchState[T] }

// WatchReceiver is one receiver of a watch channel, with its own seen
// version.
type WatchReceiver[T any] struct {
	state *watchState[T]
	seen  uint64
	// dropped is set by Close.
	dropped bool
}

type watchState[T any] struct {
	mu      sync.Mutex
	value   T
	version uint64
	// changed is closed and replaced on every send and when the sender
	// closes.
	changed chan struct{}
	// senderClosed is set by WatchSender.Close.
	senderClosed bool
	receivers    int
	// noReceivers is closed when the last receiver is dropped, and made anew
	// when a receiver subscribes after that.
	noReceivers       chan struct{}
	noReceiversClosed bool
}

// receiverAdded counts a new receiver. Call it with the state locked.
func (st *watchState[T]) receiverAdded() {
	if st.receivers == 0 && st.noReceiversClosed {
		st.noReceivers = make(chan struct{})
		st.noReceiversClosed = false
	}
	st.receivers++
}

// NewWatch is `watch::channel(initial)`.
func NewWatch[T any](initial T) (*WatchSender[T], *WatchReceiver[T]) {
	state := &watchState[T]{value: initial, changed: make(chan struct{}), noReceivers: make(chan struct{})}
	sender := &WatchSender[T]{state: state}
	return sender, sender.Subscribe()
}

// Subscribe is a new receiver that has seen the current value.
func (s *WatchSender[T]) Subscribe() *WatchReceiver[T] {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	st.receiverAdded()
	return &WatchReceiver[T]{state: st, seen: st.version}
}

// Borrow is the current value.
func (s *WatchSender[T]) Borrow() T {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.value
}

// SendReplace stores value for every receiver and returns the old one,
// whether or not receivers remain.
func (s *WatchSender[T]) SendReplace(value T) T {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	old := st.value
	st.value = value
	st.version++
	close(st.changed)
	st.changed = make(chan struct{})
	return old
}

// Send is SendReplace that fails with ErrChannelClosed when no receiver
// remains, as `watch::Sender::send` does.
func (s *WatchSender[T]) Send(value T) error {
	st := s.state
	st.mu.Lock()
	if st.receivers == 0 {
		st.mu.Unlock()
		return ErrChannelClosed
	}
	st.mu.Unlock()
	s.SendReplace(value)
	return nil
}

// SendModify changes the value in place and notifies receivers, whether or
// not modify changed anything.
func (s *WatchSender[T]) SendModify(modify func(*T)) {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	modify(&st.value)
	st.version++
	close(st.changed)
	st.changed = make(chan struct{})
}

// SendIfModified changes the value in place and notifies receivers only when
// modify reports true (`send_if_modified`); it returns that report.
func (s *WatchSender[T]) SendIfModified(modify func(*T) bool) bool {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if !modify(&st.value) {
		return false
	}
	st.version++
	close(st.changed)
	st.changed = make(chan struct{})
	return true
}

// IsClosed reports whether every receiver was dropped.
func (s *WatchSender[T]) IsClosed() bool {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.receivers == 0
}

// ReceiverCount is `Sender::receiver_count`: how many receivers of the
// channel are alive.
func (s *WatchSender[T]) ReceiverCount() int {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.receivers
}

// Closed is closed once every receiver was dropped (`Sender::closed`). A
// sender with no receiver yet reports closed immediately.
func (s *WatchSender[T]) Closed() <-chan struct{} {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.noReceivers
}

// Close is Rust dropping the sender: receivers' Changed fails once they have
// seen the last value.
func (s *WatchSender[T]) Close() {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.senderClosed {
		st.senderClosed = true
		close(st.changed)
		st.changed = make(chan struct{})
	}
}

// Borrow is the current value.
func (r *WatchReceiver[T]) Borrow() T {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	return r.state.value
}

// BorrowAndUpdate is the current value, marked as seen.
func (r *WatchReceiver[T]) BorrowAndUpdate() T {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	r.seen = r.state.version
	return r.state.value
}

// MarkChanged makes the next Changed return at once (`mark_changed`).
func (r *WatchReceiver[T]) MarkChanged() {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	if r.seen == r.state.version {
		r.seen = r.state.version - 1
	}
}

// HasChanged reports whether a value arrived since this receiver last saw
// one; it fails with ErrChannelClosed when the sender is gone.
func (r *WatchReceiver[T]) HasChanged() (bool, error) {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	if r.state.senderClosed && r.seen == r.state.version {
		return false, ErrChannelClosed
	}
	return r.seen != r.state.version, nil
}

// Changed waits for a value this receiver has not seen and marks it seen. It
// fails with ErrChannelClosed when the sender is gone, and with ctx's error
// when ctx ends first.
func (r *WatchReceiver[T]) Changed(ctx context.Context) error {
	for {
		r.state.mu.Lock()
		if r.seen != r.state.version {
			r.seen = r.state.version
			r.state.mu.Unlock()
			return nil
		}
		if r.state.senderClosed {
			r.state.mu.Unlock()
			return ErrChannelClosed
		}
		changed := r.state.changed
		r.state.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// SameChannel reports whether both receivers belong to one channel (tokio's
// `Receiver::same_channel`).
func (r *WatchReceiver[T]) SameChannel(other *WatchReceiver[T]) bool {
	return r.state == other.state
}

// Clone is another receiver at the same seen version.
func (r *WatchReceiver[T]) Clone() *WatchReceiver[T] {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	r.state.receiverAdded()
	return &WatchReceiver[T]{state: r.state, seen: r.seen}
}

// Close is Rust dropping the receiver.
func (r *WatchReceiver[T]) Close() {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if r.dropped {
		return
	}
	r.dropped = true
	st.receivers--
	if st.receivers == 0 && !st.noReceiversClosed {
		st.noReceiversClosed = true
		close(st.noReceivers)
	}
}

// OnceLock is `std::sync::OnceLock`: set once, read by many.
type OnceLock[T any] struct{ value atomic.Pointer[T] }

// Set stores value if none is set; false when one was already set.
func (o *OnceLock[T]) Set(value T) bool { return o.value.CompareAndSwap(nil, &value) }

// Get is the value, if set.
func (o *OnceLock[T]) Get() (T, bool) {
	if p := o.value.Load(); p != nil {
		return *p, true
	}
	var zero T
	return zero, false
}

// JoinResult is what one task of a JoinSet finished with: its value, or the
// error of a panic (Err) or an abort (ErrAborted).
type JoinResult[T any] struct {
	ID    uint64
	Value T
	Err   error
}

// ErrAborted is the Err of a JoinResult whose task was aborted.
var ErrAborted = errors.New("task aborted")

// AbortHandle aborts one task of a JoinSet (tokio's AbortHandle): the task's
// context is cancelled and its result reports ErrAborted.
type AbortHandle struct {
	id     uint64
	cancel context.CancelFunc
}

// ID is the task's id within its JoinSet (tokio's task::Id).
func (h AbortHandle) ID() uint64 { return h.id }

// Abort cancels the task's context.
func (h AbortHandle) Abort() {
	if h.cancel != nil {
		h.cancel()
	}
}

// JoinSet is tokio's JoinSet: tasks started on it finish in any order and are
// collected one at a time; dropping the set (Close) aborts what is left.
type JoinSet[T any] struct {
	mu      sync.Mutex
	next    uint64
	running map[uint64]context.CancelFunc
	results *core.Unbounded[JoinResult[T]]
}

// NewJoinSet is an empty set.
func NewJoinSet[T any]() *JoinSet[T] {
	return &JoinSet[T]{running: map[uint64]context.CancelFunc{}, results: core.NewUnbounded[JoinResult[T]]()}
}

// Spawn starts work on its own goroutine under a context derived from parent;
// the returned handle aborts it.
func (s *JoinSet[T]) Spawn(parent context.Context, work func(ctx context.Context) T) AbortHandle {
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	id := s.next
	s.next++
	s.running[id] = cancel
	s.mu.Unlock()
	go func() {
		result := JoinResult[T]{ID: id}
		defer func() {
			if recovered := recover(); recovered != nil {
				result.Err = fmt.Errorf("task panicked: %v", recovered)
			}
			if result.Err == nil && ctx.Err() != nil {
				result.Err = ErrAborted
			}
			_ = s.results.Send(result)
		}()
		result.Value = work(ctx)
	}()
	return AbortHandle{id: id, cancel: cancel}
}

// Len is the number of tasks not yet collected.
func (s *JoinSet[T]) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.running)
}

// IsEmpty reports whether no task is left to collect.
func (s *JoinSet[T]) IsEmpty() bool { return s.Len() == 0 }

// JoinNext waits for the next task to finish; false when the set is empty or
// ctx ended.
func (s *JoinSet[T]) JoinNext(ctx context.Context) (JoinResult[T], bool) {
	if s.IsEmpty() {
		return JoinResult[T]{}, false
	}
	result, ok := s.results.Recv(ctx)
	if !ok {
		return JoinResult[T]{}, false
	}
	s.mu.Lock()
	if cancel, found := s.running[result.ID]; found {
		cancel()
		delete(s.running, result.ID)
	}
	s.mu.Unlock()
	return result, true
}

// AbortAll cancels every task still running; their results still arrive
// through JoinNext.
func (s *JoinSet[T]) AbortAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cancel := range s.running {
		cancel()
	}
}
