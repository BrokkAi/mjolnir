package daemon

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// readDecisionImageFile reads one file from a session's working directory.
// Tests replace it.
var readDecisionImageFile = read

// The store owns the queue. A buffered wake covers a commit between the
// copier finding no work and going to sleep, even when other wakes coalesce.
func (r *RuntimeState) wakeDecisionArtifacts() {
	select {
	case r.decisionArtifactsWake <- struct{}{}:
	default:
	}
}

// One copier bounds memory to one fetch and decode across all cards.
// Interrupted copies stay pending for the next daemon.
func (r *RuntimeState) runDecisionArtifacts() {
	ctx := r.shutdown
	r.wakeDecisionArtifacts() // drain copies inherited at startup
	delay := time.Second
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.decisionArtifactsWake:
		}
		for ctx.Err() == nil {
			job, ok, err := store.NextPendingDecisionArtifact()
			if err == nil && ok {
				err = r.copyDecisionArtifact(ctx, job)
			}
			if err != nil {
				slog.Error("decision image store operation failed, retrying", "artifact_id", job.ArtifactID, "error", err, "delay", delay)
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				delay = min(delay*2, 30*time.Second)
				continue
			}
			delay = time.Second
			if !ok {
				break
			}
		}
	}
}

// copyDecisionArtifact fetches an image the agent named, re-encodes it with
// the same bound as an image a person pastes, and records the result or the
// reason it could not. One attempt: a failed copy shows as failed on the card.
func (r *RuntimeState) copyDecisionArtifact(ctx context.Context, job store.DecisionArtifactJob) error {
	started := time.Now()
	image, err := fetchDecisionImage(ctx, job)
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

func fetchDecisionImage(ctx context.Context, job store.DecisionArtifactJob) (client.OptimizedImage, error) {
	fetched, err := readDecisionImageFile(ctx, job.SessionID, job.SourcePath, checkpoint.FetchMode{MaxBytes: client.MaxImageInputBytes})
	if err != nil {
		return client.OptimizedImage{}, err
	}
	defer fetched.Close() //nolint:errcheck // read-only spool
	if fetched.Kind != checkpoint.FetchedKindFile || fetched.Len() > client.MaxImageInputBytes {
		return client.OptimizedImage{}, fmt.Errorf("%s is not an image file within the %d-byte limit", job.SourcePath, client.MaxImageInputBytes)
	}
	data, err := io.ReadAll(fetched.Reader())
	if err != nil {
		return client.OptimizedImage{}, err
	}
	return client.OptimizeDecisionImage(data)
}
