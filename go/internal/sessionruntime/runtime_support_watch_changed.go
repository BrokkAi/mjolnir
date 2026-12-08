// Go support for `tokio::sync::watch::Ref`; it has no Rust counterpart file.
//
// A Rust `Ref` holds the watch's value lock, so a reader that borrows several
// watches and a second source (the capacity projection reads two watches and
// the storage board) sees what one writer published under its own lock, and
// `borrow_and_update` answers `Ref::has_changed` for the same value it
// returns. These methods give a Go receiver the same two properties: the value
// is used while the lock is held, and "changed" is decided with the borrow.
// The callback must not touch the same watch.

package sessionruntime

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
