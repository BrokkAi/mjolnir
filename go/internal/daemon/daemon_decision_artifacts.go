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

// startDecisionArtifacts begins the copy of each image a card write asked
// for. The write has committed and its caller is answered without waiting:
// fetching from a target can take as long as the target takes, so it does not
// hold the call, the delegation lane or an upgrade admission. A copy the
// daemon's end interrupts stays pending in the store, and the next daemon
// starts it again (RecoverDecisionArtifacts).
func (r *RuntimeState) startDecisionArtifacts(jobs []store.DecisionArtifactJob) {
	for _, job := range jobs {
		goLogged("decision artifact copy", func() { r.copyDecisionArtifact(r.shutdown, job) })
	}
}

// copyDecisionArtifact fetches an image the agent named, re-encodes it with
// the same bound as an image a person pastes, and records the result or the
// reason it could not. One attempt: a failed copy shows as failed on the card.
func (r *RuntimeState) copyDecisionArtifact(ctx context.Context, job store.DecisionArtifactJob) {
	started := time.Now()
	image, err := fetchDecisionImage(ctx, job)
	if ctx.Err() != nil {
		return
	}
	var changed bool
	var writeErr error
	if err != nil {
		changed, writeErr = store.FailDecisionArtifact(job.ArtifactID, err.Error())
	} else {
		changed, writeErr = store.CompleteDecisionArtifact(job.ArtifactID, image.MimeType, int(image.Width), int(image.Height), image.Bytes)
	}
	if writeErr != nil {
		slog.Error("could not record a decision card image", "session_id", job.SessionID, "decision_id", job.DecisionID, "artifact_id", job.ArtifactID, "error", writeErr)
		return
	}
	if !changed {
		return // the card closed first, and its close deleted the row
	}
	outcome := "ready"
	if err != nil {
		outcome = "failed"
	}
	slog.Info("decision card image copied", "session_id", job.SessionID, "decision_id", job.DecisionID, "artifact_id", job.ArtifactID, "outcome", outcome, "elapsed_ms", time.Since(started).Milliseconds())
	r.publishRevision()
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
