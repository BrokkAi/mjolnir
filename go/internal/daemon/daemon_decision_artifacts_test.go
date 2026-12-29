package daemon

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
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
		job, ok, err := store.NextPendingDecisionArtifactForSession(lead.ID)
		if err != nil || !ok {
			t.Fatalf("missing pending image: %v", err)
		}
		if err := state.copyDecisionArtifact(ctx, job, async.NewSemaphore(1)); err != nil {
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
	job, ok, err := store.NextPendingDecisionArtifactForSession(lead.ID)
	if err != nil || !ok || job.ArtifactID != "dec_interrupted-a1" {
		t.Fatalf("the next daemon starts %+v: %v", job, err)
	}
}

// Hold a drain after its empty query, so a wake for its next row arrives
// while the supervisor still considers it active.
func TestDecisionImagesFetchIndependentlyAndShareOneDecodePermit(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	workspace, err := store.CreateWorkspace("images")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"slow", "fast"} {
		session := runtimeTestSession(id, workspace.ID, core.SessionStateRunning)
		if err := store.SaveSession(&session); err != nil {
			t.Fatal(err)
		}
	}
	state := testRuntimeStateLoadingTheStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	state.shutdown = ctx
	wait := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		}
	}
	fetching := make(chan struct{}, 2)
	release := make(chan struct{})
	oldRead, oldOptimize := readDecisionImageFile, optimizeDecisionImage
	defer func() { readDecisionImageFile, optimizeDecisionImage = oldRead, oldOptimize }()
	readDecisionImageFile = func(ctx context.Context, _, path string, _ checkpoint.FetchMode) (checkpoint.FetchedPath, error) {
		f := fetchedPNG(t)
		if path != "first.png" {
			fetching <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return *f, nil
	}
	var shared atomic.Pointer[async.Semaphore]
	var decoding atomic.Int32
	optimizeDecisionImage = func(data []byte) (client.OptimizedImage, error) {
		if decoding.Add(1) != 1 || shared.Load().AvailablePermits() != 0 {
			t.Error("decode was not exclusive")
		}
		defer decoding.Add(-1)
		return oldOptimize(data)
	}
	propose := func(session, id string) {
		t.Helper()
		_, err := state.ProposeDecision(ctx, store.ProposeDecisionInput{SessionID: session, RequestID: id, Proposal: core.DecisionProposalInput{Headline: "Choose", Options: []core.DecisionOption{{ID: "a", Label: "A"}}, Evidence: []core.DecisionEvidenceBlock{core.DecisionEvidenceImage{Path: id + ".png"}}}})
		if err != nil {
			t.Fatal(err)
		}
	}
	exiting := make(chan struct{}, 3)
	finish := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		state.superviseDecisionArtifacts(func(ctx context.Context, id string, decode *async.Semaphore) {
			if !shared.CompareAndSwap(nil, decode) && shared.Load() != decode {
				t.Error("drains have different decode permits")
			}
			state.drainSessionDecisionArtifacts(ctx, id, decode)
			exiting <- struct{}{}
			select {
			case <-finish:
			case <-ctx.Done():
			}
		})
	}()
	defer func() { cancel(); <-stopped }()
	propose("slow", "blocked")
	wait(fetching, "slow fetch")
	revisions := state.Revisions()
	defer revisions.Close()
	before := revisions.Borrow()
	propose("fast", "first")
	wait(exiting, "fast drain exit")
	if got := decisionArtifactStatus(t, "fast", "dec_first"); got.Status != core.DecisionArtifactStatusReady || revisions.Borrow() < before+2 {
		t.Fatalf("fast image did not finish and publish while slow fetch was blocked: %+v", got)
	}
	propose("fast", "second")
	eventually(t, "wake consumed while drain still active", func() bool { return len(state.decisionArtifactsWake) == 0 })
	close(finish)
	wait(fetching, "second fast fetch after drain exit")
	close(release)
	wait(exiting, "one drain")
	wait(exiting, "both drains")
	for session, id := range map[string]string{"fast": "dec_second", "slow": "dec_blocked"} {
		if got := decisionArtifactStatus(t, session, id); got.Status != core.DecisionArtifactStatusReady {
			t.Fatalf("%s: %+v", id, got)
		}
	}
}

func TestDecisionArtifactBackoffLogsFailureAndRecoveryOnce(t *testing.T) {
	logs := captureLifecycleLogs(t)
	synctest.Test(t, func(t *testing.T) {
		var backoff decisionArtifactBackoff
		for _, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second} {
			start := time.Now()
			backoff.failed(t.Context(), "images", errors.New("store unavailable"))
			if got := time.Since(start); got != want {
				t.Fatalf("retry waited %v, want %v", got, want)
			}
		}
		backoff.succeeded("images")
		backoff.succeeded("images")
	})
	text := logs.String()
	if strings.Count(text, "level=WARN msg=\"decision image store") != 1 || strings.Contains(text, "level=ERROR msg=\"decision image store") || strings.Count(text, "level=INFO msg=\"decision image store operation recovered\"") != 1 {
		t.Fatalf("unexpected decision image retry logs:\n%s", text)
	}
}
