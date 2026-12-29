package core

import (
	"context"
	"io"
	"time"
)

// Coalesce progress at the relay's slow-operation reporting cadence.
// Elapsed time alone never produces a progress frame.
const LiveSyncProgressInterval = 5 * time.Second

type liveSyncProgressKey struct{}

// WithLiveSyncProgress observes completed work in the capture, including
// nested Git and native scans. Parallel capture steps may report concurrently.
func WithLiveSyncProgress(ctx context.Context, report func()) context.Context {
	return context.WithValue(ctx, liveSyncProgressKey{}, report)
}

func HasLiveSyncProgress(ctx context.Context) bool {
	return ctx != nil && ctx.Value(liveSyncProgressKey{}) != nil
}

// LiveSyncProgress checks for cancellation at a completed unit of work.
// A standalone SystemGit can have a nil context.
func LiveSyncProgress(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if report, ok := ctx.Value(liveSyncProgressKey{}).(func()); ok {
		report()
	}
	return nil
}

type liveSyncReader struct {
	ctx   context.Context
	input io.Reader
}

// LiveSyncReader observes bytes even within one large file or record.
func LiveSyncReader(ctx context.Context, input io.Reader) io.Reader {
	if ctx == nil || (ctx.Done() == nil && !HasLiveSyncProgress(ctx)) {
		return input
	}
	return liveSyncReader{ctx, input}
}

func (r liveSyncReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.input.Read(p)
	if n > 0 {
		if stopped := LiveSyncProgress(r.ctx); stopped != nil && err == nil {
			err = stopped
		}
	}
	return n, err
}
