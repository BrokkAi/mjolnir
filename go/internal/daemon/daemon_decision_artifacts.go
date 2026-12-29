package daemon

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// readDecisionImageFile reads one file from a session's working directory.
// Tests replace it.
var readDecisionImageFile = read
var optimizeDecisionImage = client.OptimizeDecisionImage

// The store owns the queue. A buffered wake covers a commit between the
// copier finding no work and going to sleep, even when other wakes coalesce.
func (r *RuntimeState) wakeDecisionArtifacts() {
	select {
	case r.decisionArtifactsWake <- struct{}{}:
	default:
	}
}

func (r *RuntimeState) runDecisionArtifacts() {
	r.superviseDecisionArtifacts(r.drainSessionDecisionArtifacts)
}

// Fetch independently per session, sharing one permit for the memory-heavy
// read and decode. Only the supervisor changes active.
func (r *RuntimeState) superviseDecisionArtifacts(drain func(context.Context, string, *async.Semaphore)) {
	ctx := r.shutdown
	active := make(map[string]struct{})
	done := make(chan string)
	decode := async.NewSemaphore(1)
	var backoff decisionArtifactBackoff
	r.wakeDecisionArtifacts() // drain copies inherited at startup
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-r.decisionArtifactsWake:
		case id := <-done:
			// Rescan even if a wake for a new image arrived just before this
			// drain exited, while the session was still marked active.
			delete(active, id)
		}
		for ctx.Err() == nil {
			sessions, err := store.PendingDecisionArtifactSessions()
			if err != nil {
				backoff.failed(ctx, "", err)
				continue
			}
			backoff.succeeded("")
			for _, id := range sessions {
				if _, ok := active[id]; ok {
					continue
				}
				active[id] = struct{}{}
				goLogged("decision artifact copy", func() {
					defer func() {
						select {
						case done <- id:
						case <-ctx.Done():
						}
					}()
					drain(ctx, id, decode)
				})
			}
			break
		}
	}
}

func (r *RuntimeState) drainSessionDecisionArtifacts(ctx context.Context, sessionID string, decode *async.Semaphore) {
	var backoff decisionArtifactBackoff
	for ctx.Err() == nil {
		job, ok, err := store.NextPendingDecisionArtifactForSession(sessionID)
		if err == nil && ok {
			err = r.copyDecisionArtifact(ctx, job, decode)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			backoff.failed(ctx, sessionID, err)
			continue
		}
		backoff.succeeded(sessionID)
		if !ok {
			return
		}
	}
}

// A zero delay means no retry is in progress.
type decisionArtifactBackoff struct{ delay time.Duration }

func (b *decisionArtifactBackoff) failed(ctx context.Context, sessionID string, err error) {
	if b.delay == 0 {
		b.delay = time.Second
		slog.Warn("decision image store operation failed, retrying with backoff", "session_id", sessionID, "error", err, "delay", b.delay)
	} else {
		slog.Debug("decision image store retry failed", "session_id", sessionID, "error", err, "delay", b.delay)
	}
	select {
	case <-ctx.Done():
	case <-time.After(b.delay):
	}
	b.delay = min(b.delay*2, 30*time.Second)
}

func (b *decisionArtifactBackoff) succeeded(sessionID string) {
	if b.delay != 0 {
		slog.Info("decision image store operation recovered", "session_id", sessionID)
		b.delay = 0
	}
}

// copyDecisionArtifact fetches an image the agent named, re-encodes it with
// the same bound as an image a person pastes, and records the result or the
// reason it could not. One attempt: a failed copy shows as failed on the card.
func (r *RuntimeState) copyDecisionArtifact(ctx context.Context, job store.DecisionArtifactJob, decode *async.Semaphore) error {
	started := time.Now()
	image, err := fetchDecisionImage(ctx, job, decode)
	if ctx.Err() != nil {
		return nil
	}
	var changed bool
	var writeErr error
	if err != nil {
		changed, writeErr = store.FailDecisionArtifact(job.ArtifactID, err.Error())
	} else {
		changed, writeErr = store.CompleteDecisionArtifact(job.ArtifactID, image.MimeType, int(image.Width), int(image.Height), image.Bytes)
	}
	if writeErr != nil {
		return writeErr
	}
	if !changed {
		return nil // the card closed first, and its close deleted the row
	}
	outcome := "ready"
	if err != nil {
		outcome = "failed"
	}
	slog.Info("decision card image copied", "session_id", job.SessionID, "decision_id", job.DecisionID, "artifact_id", job.ArtifactID, "outcome", outcome, "elapsed_ms", time.Since(started).Milliseconds())
	r.publishRevision()
	return nil
}

func fetchDecisionImage(ctx context.Context, job store.DecisionArtifactJob, decode *async.Semaphore) (client.OptimizedImage, error) {
	fetched, err := readDecisionImageFile(ctx, job.SessionID, job.SourcePath, checkpoint.FetchMode{MaxBytes: client.MaxImageInputBytes})
	if err != nil {
		return client.OptimizedImage{}, err
	}
	defer fetched.Close() //nolint:errcheck // read-only spool
	if fetched.Kind != checkpoint.FetchedKindFile || fetched.Len() > client.MaxImageInputBytes {
		return client.OptimizedImage{}, fmt.Errorf("%s is not an image file within the %d-byte limit", job.SourcePath, client.MaxImageInputBytes)
	}
	permit, err := decode.Acquire(ctx)
	if err != nil {
		return client.OptimizedImage{}, err
	}
	defer permit.Release()
	if err := ctx.Err(); err != nil {
		return client.OptimizedImage{}, err
	}
	data := make([]byte, fetched.Len())
	if _, err := io.ReadFull(fetched.Reader(), data); err != nil {
		return client.OptimizedImage{}, err
	}
	return optimizeDecisionImage(data)
}
