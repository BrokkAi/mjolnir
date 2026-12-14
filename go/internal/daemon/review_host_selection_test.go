// Tests of the quota placements `resolveReviewers` reserves for reviewers.
// Rust gives a placement back when its reservation drops; Go has no
// destructor, so a reviewer that is not registered, and the reviewers
// resolved before one that fails, must be released explicitly.

package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// reviewerSelectionBackend is the selection fixture over one telemetry store
// that outlives each call, so a test reads the placements the reviewer
// selection reserved.
func reviewerSelectionBackend(t *testing.T) (*ApiBackend, *accounts.QuotaTelemetryStore) {
	t.Helper()
	backend, exports := selectionBackend(t, sameModels)
	telemetry := accounts.NewQuotaTelemetryStore()
	backend.exports = &reservingExports{recordingExports: exports, telemetry: telemetry}
	return backend, telemetry
}

// A reviewer that is resolved but never registered, because registering it
// failed, gives its placement back when its reservation is released.
func TestAReleasedReviewerReservationGivesItsQuotaPlacementBack(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, telemetry := reviewerSelectionBackend(t)

	reviewers, err := resolveReviewers(t.Context(), backend, []core.SubagentChoice{{Model: "luna"}}, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reviewers) != 1 {
		t.Fatalf("%d reviewers were resolved, want 1", len(reviewers))
	}
	if got := heldPlacements(telemetry); got != 1 {
		t.Fatalf("%d placements are held for the resolved reviewer, want 1", got)
	}

	reviewers[0].Reservation.Release()

	if got := heldPlacements(telemetry); got != 0 {
		t.Errorf("%d placements are still held after the reviewer was released", got)
	}
}

// Choosing reviewers is all or nothing: when a later choice cannot be
// resolved, the reviewers chosen before it are not registered either.
func TestAReviewerThatCannotBeResolvedReleasesTheReservationsChosenBeforeIt(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, telemetry := reviewerSelectionBackend(t)

	_, err := resolveReviewers(t.Context(), backend, []core.SubagentChoice{{Model: "luna"}, {Model: "no-such-model"}}, nil, "", false)

	if err == nil {
		t.Fatal("a model no profile offers was resolved")
	}
	if got := heldPlacements(telemetry); got != 0 {
		t.Errorf("%d placements are still held after the resolution failed", got)
	}
}

func TestReviewChoicesRetainSelectedHarness(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, _ := reviewerSelectionBackend(t)
	choice := core.SubagentChoice{Model: "luna"}
	reviewers, err := resolveReviewers(t.Context(), backend, []core.SubagentChoice{choice}, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer reviewers[0].Reservation.Release()
	brief, err := resolveChoice(t.Context(), backend, choice)
	if err != nil {
		t.Fatal(err)
	}
	defer brief.Reservation.Release()
	for _, selection := range []core.ResolvedReviewSettings{reviewers[0], brief} {
		if selection.Harness == nil || *selection.Harness != core.HarnessKindCodex {
			t.Fatalf("selection %s harness = %v, want Codex", selection.Profile, selection.Harness)
		}
	}
}

func TestReviewPinnedSelectionRetainsHarness(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	backend, _ := reviewerSelectionBackend(t)
	profile := "codex-healthy"
	// Use the actual enabled profile offered by this fixture.
	candidates, err := backend.SessionProfileCandidates(t.Context(), nil)
	if err != nil || len(candidates.Offered) == 0 {
		t.Fatalf("candidates: %v %v", candidates, err)
	}
	profile = candidates.Offered[0].ProfileID
	harness := candidates.Offered[0].Harness
	reviewers, err := resolveReviewers(t.Context(), backend, []core.SubagentChoice{{Model: "luna"}}, &profile, harness, true)
	if err != nil {
		t.Fatal(err)
	}
	defer reviewers[0].Reservation.Release()
	if reviewers[0].Harness == nil || *reviewers[0].Harness != harness {
		t.Fatalf("harness = %v, want %v", reviewers[0].Harness, harness)
	}
}
