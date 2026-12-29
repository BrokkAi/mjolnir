package daemon

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"sync/atomic"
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
	ctx, cancel := context.WithCancel(t.Context())
	state.shutdown = ctx
	defer cancel()
	proposal := func(path string) core.DecisionProposalInput {
		return core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}, Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceImage{Path: path}}}
	}

	type fetchCall struct {
		session, path string
		mode          checkpoint.FetchMode
	}
	called := make(chan fetchCall, 5)
	var active, peak atomic.Int32
	release := make(chan struct{})
	previous := readDecisionImageFile
	t.Cleanup(func() { readDecisionImageFile = previous })
	readDecisionImageFile = func(ctx context.Context, session, path string, mode checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		called <- fetchCall{session, path, mode}
		select {
		case <-release:
		case <-ctx.Done():
			return checkpoint.FetchedPath{}, ctx.Err()
		}
		return *fetchedPNG(t), nil
	}

	// A previous daemon committed this row but never started the fetch.
	if _, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "ready", Proposal: proposal("a.png")}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); state.runDecisionArtifacts() }()
	defer func() { cancel(); <-done }()
	var call fetchCall
	select {
	case call = <-called:
	case <-time.After(30 * time.Second):
		t.Fatal("startup did not drain pending copies")
	}
	if call.session != lead.ID || call.path != "a.png" || call.mode.MaxBytes != client.MaxImageInputBytes {
		t.Fatalf("fetch %+v", call)
	}
	multiple := proposal("b.png")
	multiple.Evidence = append(multiple.Evidence, core.DecisionEvidenceImage{Path: "c.png"})
	// The call returns while the fetch is still blocked.
	answered := make(chan error, 1)
	go func() {
		_, err := state.ProposeDecision(t.Context(), store.ProposeDecisionInput{SessionID: lead.ID, RequestID: "multi", Proposal: multiple})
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
	if _, err := state.AppendDecisionContext(t.Context(), store.AppendDecisionContextInput{SessionID: lead.ID, DecisionID: "dec_multi", RequestID: "append", Append: core.DecisionAppendInput{Evidence: multiple.Evidence}}); err != nil {
		t.Fatal(err)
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

	eventually(t, "proposal and append copied", func() bool {
		_, _, err := store.LoadDecisionArtifact(lead.ID, "dec_multi", "dec_multi-a4")
		return err == nil
	})
	cancel()
	<-done
	if peak.Load() != 1 || len(called) != 4 {
		t.Fatalf("peak %d, remaining calls %d", peak.Load(), len(called))
	}
	for _, want := range []string{"b.png", "c.png", "b.png", "c.png"} {
		if got := (<-called).path; got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}

	// Each case below runs the copy itself, so what it wrote is settled when it returns.
	copyOf := func(request, path string, fetch func(context.Context) (checkpoint.FetchedPath, error), ctx context.Context) {
		t.Helper()
		out, err := store.ProposeDecision(store.ProposeDecisionInput{SessionID: lead.ID, RequestID: request, Proposal: proposal(path)})
		if err != nil || !out.NewArtifacts {
			t.Fatalf("%s: %+v %v", request, out, err)
		}
		readDecisionImageFile = func(ctx context.Context, _, _ string, _ checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
			return fetch(ctx)
		}
		job, ok, err := store.NextPendingDecisionArtifact()
		if err != nil || !ok {
			t.Fatalf("missing pending image: %v", err)
		}
		if err := state.copyDecisionArtifact(ctx, job); err != nil {
			t.Fatal(err)
		}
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
	ended, end := context.WithCancel(t.Context())
	copyOf("interrupted", "slow.png", func(ctx context.Context) (checkpoint.FetchedPath, error) {
		end()
		return checkpoint.FetchedPath{}, ctx.Err()
	}, ended)
	if got := decisionArtifactStatus(t, lead.ID, "dec_interrupted"); got.Status != core.DecisionArtifactStatusPending {
		t.Fatalf("interrupted: %+v", got)
	}
	job, ok, err := store.NextPendingDecisionArtifact()
	if err != nil || !ok || job.ArtifactID != "dec_interrupted-a1" {
		t.Fatalf("the next daemon starts %+v: %v", job, err)
	}
}
