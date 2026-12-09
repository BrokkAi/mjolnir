package async

import (
	"context"
	"sync"
)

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

// Go support for `tokio::sync::watch::Ref`. A Rust `Ref` holds the watch's
// value lock, so a reader that borrows several watches and a second source
// sees what one writer published under its own lock, and `borrow_and_update`
// answers `Ref::has_changed` for the same value it returns. These methods give
// a Go receiver the same two properties: the value is used while the lock is
// held, and "changed" is decided with the borrow. The callback must not touch
// the same watch.

// BorrowWith uses the current value with the watch locked (`borrow()` held for
// the callback's duration).
func (r *WatchReceiver[T]) BorrowWith(use func(value T)) {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	use(r.state.value)
}

// BorrowAndUpdateWith uses the current value with the watch locked, marks it
// seen, and says whether it had not been seen before this call
// (`borrow_and_update()` with `Ref::has_changed()`).
func (r *WatchReceiver[T]) BorrowAndUpdateWith(use func(value T, changed bool)) {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	changed := r.seen != r.state.version
	r.seen = r.state.version
	use(r.state.value, changed)
}
