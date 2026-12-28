// Tests of the quota placements `resolveReviewers` reserves for reviewers.
// Rust gives a placement back when its reservation drops; Go has no
// destructor, so a reviewer that is not registered, and the reviewers
// resolved before one that fails, must be released explicitly.

package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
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

	reviewers, err := resolveReviewers(t.Context(), server.CandidateHost{}, backend, []core.SubagentChoice{{Model: "luna"}}, nil, "", false)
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

	_, err := resolveReviewers(t.Context(), server.CandidateHost{}, backend, []core.SubagentChoice{{Model: "luna"}, {Model: "no-such-model"}}, nil, "", false)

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
	reviewers, err := resolveReviewers(t.Context(), server.CandidateHost{}, backend, []core.SubagentChoice{choice}, nil, "", false)
	if err != nil {
		t.Fatal(err)
	}
	defer reviewers[0].Reservation.Release()
	brief, err := resolveChoice(t.Context(), server.CandidateHost{}, backend, choice)
	if err != nil {
		t.Fatal(err)
	}
	defer brief.Reservation.Release()
	for _, selection := range []core.ResolvedReviewSettings{reviewers[0], brief} {
		if selection.RequestedChoice == nil || selection.RequestedChoice.Model != choice.Model || selection.RequestedChoice.Effort != nil {
			t.Fatalf("requested choice = %+v", selection.RequestedChoice)
		}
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
	candidates, err := backend.SessionProfileCandidates(t.Context(), server.CandidateHost{}, server.SessionProfileFilter{})
	if err != nil || len(candidates.Offered) == 0 {
		t.Fatalf("candidates: %v %v", candidates, err)
	}
	profile = candidates.Offered[0].ProfileID
	harness := candidates.Offered[0].Harness
	reviewers, err := resolveReviewers(t.Context(), server.CandidateHost{}, backend, []core.SubagentChoice{{Model: "luna"}}, &profile, harness, true)
	if err != nil {
		t.Fatal(err)
	}
	defer reviewers[0].Reservation.Release()
	if reviewers[0].Harness == nil || *reviewers[0].Harness != harness {
		t.Fatalf("harness = %v, want %v", reviewers[0].Harness, harness)
	}
}

type pinnedLegacyBackend struct {
	server.SubagentBackend
	readyCalls int
	profile    string
	choices    core.ProfileConfig
}

func (b *pinnedLegacyBackend) ReviewerReadyCandidates(context.Context, server.CandidateHost, string, *core.HarnessKind) (accounts.SubagentCandidates, error) {
	b.readyCalls++
	return accounts.SubagentCandidates{}, errors.New("unrelated harness login check must not run")
}

func (b *pinnedLegacyBackend) ProfileConfig(_ context.Context, profile string, _ *string, _ bool) (core.ProfileConfig, error) {
	if profile != b.profile {
		return core.ProfileConfig{}, errors.New("unexpected profile lookup")
	}
	return b.choices, nil
}

func TestConfiguredChoicesPinnedLegacyProfileSkipsUnrelatedLoginChecks(t *testing.T) {
	model := "gpt-6.1-terra"
	profileID := "codex-pinned"
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{
		profileID: core.NewHarnessProfile(core.HarnessKindCodex, "/home/codex"),
		"claude":  core.NewHarnessProfile(core.HarnessKindClaude, "/home/claude"),
	}
	backend := &pinnedLegacyBackend{
		profile: profileID,
		choices: core.ProfileConfig{
			Model:      &model,
			Models:     []core.SessionConfigChoice{{Value: model, Name: model}},
			ObservedAt: 1,
		},
	}
	settings := core.ReviewConfig{Legacy: &core.LegacyReview{Profile: &profileID}}
	choices, autoconfigured, err := configuredChoices(t.Context(), server.CandidateHost{}, settings, &config, backend)
	if err != nil {
		t.Fatalf("configuredChoices: %v", err)
	}
	if !autoconfigured || len(choices) == 0 {
		t.Fatalf("choices = %+v autoconfigured=%v", choices, autoconfigured)
	}
	if backend.readyCalls != 0 {
		t.Fatalf("ReviewerReadyCandidates called %d times for pinned legacy profile, want 0", backend.readyCalls)
	}
}

// failingReviewerBackend refuses every reviewer candidate lookup with err.
type failingReviewerBackend struct {
	server.SubagentBackend
	err error
}

func (b failingReviewerBackend) ReviewerReadyCandidates(context.Context, server.CandidateHost, string, *core.HarnessKind) (accounts.SubagentCandidates, error) {
	return accounts.SubagentCandidates{}, b.err
}

func (b failingReviewerBackend) ReviewerCandidatesForModel(context.Context, server.CandidateHost, string, []string, *core.SubagentChoice) (accounts.SubagentCandidates, error) {
	return accounts.SubagentCandidates{}, b.err
}

// A reviewer or brief writer that cannot be chosen fails with the selection's
// refusal: its words, which a French reader reads in French, and its code.
// A handoff stays a handoff, to the daemon's retries and over HTTP (#3004).
func TestAFailedReviewerSelectionKeepsTheRefusalsWordsCodeAndHandoff(t *testing.T) {
	code := "test_refusal"
	choice := core.SubagentChoice{Model: "luna"}
	french := l10n.For("fr")
	for _, test := range []struct {
		name, french string
		resolve      func(server.SubagentBackend) error
	}{
		{"reviewer", `modèle de relecteur "luna" : cette session`, func(backend server.SubagentBackend) error {
			_, err := resolveReviewers(t.Context(), server.CandidateHost{}, backend, []core.SubagentChoice{choice}, nil, "", false)
			return err
		}},
		{"brief writer", `modèle "luna" : cette session`, func(backend server.SubagentBackend) error {
			_, err := resolveChoice(t.Context(), server.CandidateHost{}, backend, choice)
			return err
		}},
	} {
		err := test.resolve(failingReviewerBackend{err: server.ApiFailureConflictf("this session does not allow Mjolnir sub-agents").WithCode(&code)})
		failure := server.ApiFailureFromError(t.Context(), err)
		if failure.Status != 409 || failure.Code == nil || *failure.Code != code {
			t.Errorf("%s: a refused selection answers %d %v, want 409 %s", test.name, failure.Status, failure.Code, code)
		}
		if words, ok := server.CallerFailureWords(err); !ok || !strings.Contains(words.In(french), test.french) {
			t.Errorf("%s: a French reader reads %q, want %q", test.name, words.In(french), test.french)
		}
		err = test.resolve(failingReviewerBackend{err: core.UpgradeHandoffWaitingRefusal()})
		failure = server.ApiFailureFromError(t.Context(), err)
		if !isUpgradeHandoffRefusal(err) || failure.Status != 503 || failure.Code == nil || *failure.Code != server.DaemonHandoffCode {
			t.Errorf("%s: a handoff during selection is %q, answering %d %v", test.name, err, failure.Status, failure.Code)
		}
	}
}
