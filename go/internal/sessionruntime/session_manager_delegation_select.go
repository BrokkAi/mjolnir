// Go support for the delegation coordinator's `tokio::select!` loop
// (mj-daemon/src/daemon/delegation.rs `run`). It has no Rust counterpart: Go
// has no select over a blocking receive, so the feed offers a Ready channel
// and a non-blocking take, as the channel types of package async do (async/select.go).

package sessionruntime

// Ready is closed once Recv would return at once: an observation waits in the
// mailbox, the feed is closed, or the wake channel holds a token (which
// TryRecv takes, and which may be stale, left by an observation Recv already
// took).
func (u *DelegationUpdates) Ready() <-chan struct{} {
	u.mailbox.mu.Lock()
	pending := len(u.mailbox.ready) > 0 || u.mailbox.closed
	u.mailbox.mu.Unlock()
	if pending {
		return signalClosed
	}
	return u.wake.Ready()
}

// TryRecv takes the next session's observation without waiting; a nil
// observation means the session ended. ok is false when none waits; closed
// then tells a closed, drained feed from an empty one. An empty open feed
// also takes a stale wake token so the next Ready waits for a new one.
func (u *DelegationUpdates) TryRecv() (sessionID string, observation *DelegationObservation, ok bool, closed bool) {
	u.mailbox.mu.Lock()
	if len(u.mailbox.ready) == 0 {
		closed = u.mailbox.closed
		u.mailbox.mu.Unlock()
		if !closed {
			u.wake.TryRecv()
		}
		return "", nil, false, closed
	}
	id := u.mailbox.ready[0]
	u.mailbox.ready = u.mailbox.ready[1:]
	value, queued := u.mailbox.pending[id]
	if !queued {
		u.mailbox.mu.Unlock()
		panic("queued delegation observation")
	}
	delete(u.mailbox.pending, id)
	u.mailbox.mu.Unlock()
	return id, value, true, false
}
