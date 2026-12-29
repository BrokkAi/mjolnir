package daemon

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// fetchedPNG is what a fetch of a small PNG returns.
func fetchedPNG(t *testing.T) *checkpoint.FetchedPath {
	t.Helper()
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "spool")
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	fetched, err := checkpoint.FetchedPathFromFile(checkpoint.FetchedKindFile, "a.png", file)
	if err != nil {
		t.Fatal(err)
	}
	return fetched
}

func decisionArtifactStatus(t *testing.T, sessionID, decisionID string) core.DecisionArtifact {
	t.Helper()
	card, err := store.LoadDecisionCard(sessionID, decisionID)
	if err != nil || len(card.Artifacts) != 1 {
		t.Fatalf("card %+v: %v", card.Artifacts, err)
	}
	return card.Artifacts[0]
}

// A card write answers as soon as it commits: the image is fetched from the
// target afterwards, under the daemon's lifetime and not the call's. An
// interrupted copy stays pending for the next daemon, a refused one is
// recorded as failed, and a copy of a card that closed first changes nothing.
func TestDecisionImagesAreCopiedAfterTheCardWriteReturns(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("images")
	if err != nil {
		t.Fatal(err)
	}
	lead := runtimeTestSession("image-lead", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&lead); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	state.shutdown = t.Context() // the daemon sets its lifetime context when it starts
	proposal := func(path string) core.DecisionProposalInput {
		return core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}, Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceImage{Path: path}}}
	}

	type fetchCall struct {
		session, path string
		mode          checkpoint.FetchMode
	}
	called := make(chan fetchCall, 1)
	release := make(chan struct{})
	previous := readDecisionImageFile
	t.Cleanup(func() { readDecisionImageFile = previous })
	readDecisionImageFile = func(ctx context.Context, session, path string, mode checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
		called <- fetchCall{session, path, mode}
		select {
		case <-release:
		case <-ctx.Done():
			return checkpoint.FetchedPath{}, ctx.Err()
		}
		return *fetchedPNG(t), nil
	}

	// The call returns while the fetch is still blocked.
	answered := make(chan error, 1)
	go func() {
		_, err := state.ProposeDecision(t.Context(), store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "ready", Proposal: proposal("a.png")})
		answered <- err
	}()
	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the card write waited for the image fetch")
	}
	if call := <-called; call.session != lead.ID || call.path != "a.png" || call.mode.MaxBytes != client.MaxImageInputBytes {
		t.Fatalf("fetch %+v", call)
	}
	if got := decisionArtifactStatus(t, lead.ID, "dec_ready"); got.Status != core.DecisionArtifactStatusPending {
		t.Fatalf("while fetching: %+v", got)
	}
	close(release)
	eventually(t, "the image is ready", func() bool {
		_, _, err := store.LoadDecisionArtifact(lead.ID, "dec_ready", "dec_ready-a1")
		return err == nil
	})
	if got := decisionArtifactStatus(t, lead.ID, "dec_ready"); got.Status != core.DecisionArtifactStatusReady || got.MimeType != "image/png" || got.Width != 3 || got.Height != 2 {
		t.Fatalf("copied: %+v", got)
	}

	// Each case below runs the copy itself, so what it wrote is settled when it returns.
	copyOf := func(request, path string, fetch func(context.Context) (checkpoint.FetchedPath, error), ctx context.Context) {
		t.Helper()
		out, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: lead.ID, RequestID: request, Proposal: proposal(path)})
		if err != nil || len(out.NewArtifacts) != 1 {
			t.Fatalf("%s: %+v %v", request, out, err)
		}
		readDecisionImageFile = func(ctx context.Context, _, _ string, _ checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
			return fetch(ctx)
		}
		state.copyDecisionArtifact(ctx, out.NewArtifacts[0])
	}
	copyOf("refused", "big.png", func(context.Context) (checkpoint.FetchedPath, error) {
		return checkpoint.FetchedPath{}, errors.New("big.png exceeds the limit")
	}, t.Context())
	if got := decisionArtifactStatus(t, lead.ID, "dec_refused"); got.Status != core.DecisionArtifactStatusFailed || got.Error != "big.png exceeds the limit" {
		t.Fatalf("refused: %+v", got)
	}
	copyOf("not-an-image", "notes.txt", func(context.Context) (checkpoint.FetchedPath, error) {
		notes := filepath.Join(t.TempDir(), "notes.txt")
		if err := os.WriteFile(notes, []byte("not an image"), 0o600); err != nil {
			t.Fatal(err)
		}
		file, err := os.Open(notes)
		if err != nil {
			t.Fatal(err)
		}
		fetched, err := checkpoint.FetchedPathFromFile(checkpoint.FetchedKindFile, "notes.txt", file)
		if err != nil {
			t.Fatal(err)
		}
		return *fetched, nil
	}, t.Context())
	if got := decisionArtifactStatus(t, lead.ID, "dec_not-an-image"); got.Status != core.DecisionArtifactStatusFailed {
		t.Fatalf("not an image: %+v", got)
	}

	ended, end := context.WithCancel(t.Context())
	copyOf("interrupted", "slow.png", func(ctx context.Context) (checkpoint.FetchedPath, error) {
		end()
		return checkpoint.FetchedPath{}, ctx.Err()
	}, ended)
	if got := decisionArtifactStatus(t, lead.ID, "dec_interrupted"); got.Status != core.DecisionArtifactStatusPending {
		t.Fatalf("interrupted: %+v", got)
	}
	jobs, err := store.RecoverDecisionArtifacts()
	if err != nil || len(jobs) != 1 || jobs[0].ArtifactID != "dec_interrupted-a1" {
		t.Fatalf("the next daemon starts %+v: %v", jobs, err)
	}

	// The card closes while its image is in flight.
	copyOf("closed", "c.png", func(context.Context) (checkpoint.FetchedPath, error) {
		if _, err := store.WithdrawDecision(lead.ID, "dec_closed"); err != nil {
			t.Fatal(err)
		}
		return *fetchedPNG(t), nil
	}, t.Context())
	if card, err := store.LoadDecisionCard(lead.ID, "dec_closed"); err != nil || len(card.Artifacts) != 0 {
		t.Fatalf("closed: %+v %v", card.Artifacts, err)
	}
}
