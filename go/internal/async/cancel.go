package async

import "context"

// CancellationToken is tokio-util's CancellationToken: cancelled once, seen by
// every holder. Holders share the pointer (Rust's Clone).
type CancellationToken struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// NewCancellationToken is a token that is not cancelled.
func NewCancellationToken() *CancellationToken {
	ctx, cancel := context.WithCancel(context.Background())
	return &CancellationToken{ctx: ctx, cancel: cancel}
}

// Cancel cancels the token; cancelling twice does nothing.
func (t *CancellationToken) Cancel() { t.cancel() }

// IsCancelled reports whether the token was cancelled.
func (t *CancellationToken) IsCancelled() bool { return t.ctx.Err() != nil }

// Done is closed once the token is cancelled (`cancelled().await`).
func (t *CancellationToken) Done() <-chan struct{} { return t.ctx.Done() }

// Context is a context cancelled with the token: the futures a select on the
// token drops are the calls that take it.
func (t *CancellationToken) Context() context.Context { return t.ctx }
