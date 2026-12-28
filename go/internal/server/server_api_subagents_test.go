// Port of the `tests` module of mj-server/src/server/api/subagents.rs and the
// sub-agent tests of mj-server/src/server/api/tests.rs.
//
// A Rust `#[tokio::test(start_paused = true)]` test runs in a testing/synctest
// bubble, as in server_api_prompts_test.go.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// wrappedCandidate is the test's `Wrapped`: a candidate with its schedule.
type wrappedCandidate struct {
	candidate accounts.SubagentCandidate
	scheduled accounts.ScheduledCandidate
}

func (w *wrappedCandidate) AsScheduledCandidate() *accounts.ScheduledCandidate { return &w.scheduled }

func wrapTestCandidates(candidates []accounts.SubagentCandidate, model string) []*wrappedCandidate {
	wrapped := make([]*wrappedCandidate, len(candidates))
	for index := range candidates {
		candidate := candidates[index]
		wrapped[index] = &wrappedCandidate{candidate: candidate, scheduled: scheduledCandidate(&candidate, model, nil)}
	}
	return wrapped
}

func testSchedulingContext(rankingAnchor *string, nowSeconds int64, placement accounts.Placement) accounts.SchedulingContext {
	telemetry := accounts.QuotaTelemetrySnapshot{}
	return accounts.SchedulingContext{
		Placement:     placement,
		Category:      ptr("straightforward"),
		RankingAnchor: rankingAnchor,
		Telemetry:     &telemetry,
		PowerRanking:  accounts.PowerRankingSnapshotBaseline(),
		NowSeconds:    nowSeconds,
		SessionID:     nil,
	}
}

// rankTestCandidates is `rank_test_candidates`.
func rankTestCandidates(candidates *[]accounts.SubagentCandidate, rankingAnchor *string, model string, nowSeconds int64, placement accounts.Placement) {
	ctx := testSchedulingContext(rankingAnchor, nowSeconds, placement)
	wrapped := wrapTestCandidates(*candidates, model)
	*candidates = nil
	accounts.RankScheduledCandidates(&wrapped, &ctx)
	for _, entry := range wrapped {
		*candidates = append(*candidates, entry.candidate)
	}
}

// drawTestCandidates is `draw_test_candidates`.
func drawTestCandidates(candidates *[]accounts.SubagentCandidate, rankingAnchor *string, units []float64, model string, nowSeconds int64, placement accounts.Placement) {
	ctx := testSchedulingContext(rankingAnchor, nowSeconds, placement)
	wrapped := wrapTestCandidates(*candidates, model)
	*candidates = nil
	accounts.OrderScheduledCandidatesByDraw(&wrapped, units, &ctx)
	for _, entry := range wrapped {
		*candidates = append(*candidates, entry.candidate)
	}
}

// mergeSameModels is the candidates `list_profiles` shows: ranked, with
// profiles of one harness that offer exactly the same models merged into the
// best-ranked of them. Several logins of one account type become one entry,
// and a profile that offers different models is never hidden behind another
// (Rust: `#[cfg(test)]`).
func mergeSameModels(candidates []accounts.SubagentCandidate, parentProfile, model string, nowSeconds int64) []accounts.SubagentCandidate {
	ranked := slices.Clone(candidates)
	rankTestCandidates(&ranked, &parentProfile, model, nowSeconds, accounts.PlacementChild)
	type group struct {
		harness core.HarnessKind
		models  string
	}
	seen := map[group]struct{}{}
	return slices.DeleteFunc(ranked, func(candidate accounts.SubagentCandidate) bool {
		models := make([]string, len(candidate.Choices.Models))
		for index, choice := range candidate.Choices.Models {
			models[index] = choice.Value
		}
		slices.Sort(models)
		key := group{harness: candidate.Harness, models: strings.Join(models, "\x00")}
		if _, ok := seen[key]; ok {
			return true
		}
		seen[key] = struct{}{}
		return false
	})
}

// stagedCandidates is a profile set that becomes ready the given seconds in.
type stagedCandidates struct {
	at         uint64
	candidates accounts.SubagentCandidates
}

// fakeSelectionBackend is `FakeSelectionBackend`: just enough of a backend to
// drive `resolve_subagent_selection`: one profile's candidates, and no live
// parent session (so effort inherits nothing and the parent's real model is
// never consulted).
type fakeSelectionBackend struct {
	SubagentBackendDefaults
	readyFirst bool
	// staged are profiles that become ready one by one, each after the given
	// seconds, for the cold-start fallback; none is ready before that. nil
	// is none.
	staged         []stagedCandidates
	discoveryErr   error
	telemetryStore *accounts.QuotaTelemetryStore
	config         core.SubagentConfig
	candidates     accounts.SubagentCandidates
	// candidatesErr, when set, is the error of SessionProfileCandidates and
	// SubagentCandidates.
	candidatesErr error
}

var _ SubagentBackend = (*fakeSelectionBackend)(nil)

// pending is `std::future::pending()`: it answers once its context ends.
func pendingUntilDone[T any](ctx context.Context) (T, error) {
	<-ctx.Done()
	var zero T
	return zero, ctx.Err()
}

func (b *fakeSelectionBackend) SessionProfileCandidates(ctx context.Context, host CandidateHost, filter SessionProfileFilter) (accounts.SubagentCandidates, error) {
	if b.candidatesErr != nil {
		return accounts.SubagentCandidates{}, b.candidatesErr
	}
	return b.candidates, nil
}

func (b *fakeSelectionBackend) CachedModelEfforts(profile, model string) *[]core.SessionConfigChoice {
	switch profile {
	case "cached-low":
		return &[]core.SessionConfigChoice{{Value: "low", Name: "Low"}}
	case "cached-none":
		// A completed discovery that found no effort choices.
		return &[]core.SessionConfigChoice{}
	}
	for index := range b.candidates.Offered {
		candidate := &b.candidates.Offered[index]
		if candidate.ProfileID != profile {
			continue
		}
		choices := &candidate.Choices
		if choices.Model != nil && *choices.Model == model && len(choices.Efforts) > 0 {
			efforts := slices.Clone(choices.Efforts)
			return &efforts
		}
		return nil
	}
	return nil
}

func (b *fakeSelectionBackend) QuotaTelemetryStore() *accounts.QuotaTelemetryStore {
	if b.telemetryStore != nil {
		return b.telemetryStore
	}
	return accounts.NewQuotaTelemetryStore()
}

func (b *fakeSelectionBackend) SubagentConfig(ctx context.Context) (core.SubagentConfig, error) {
	return b.config, nil
}

func (b *fakeSelectionBackend) ProfileConfig(ctx context.Context, profile string, model *string, refresh bool) (core.ProfileConfig, error) {
	if strings.HasPrefix(profile, "stalled-") {
		return pendingUntilDone[core.ProfileConfig](ctx)
	}
	if strings.HasPrefix(profile, "delayed-") {
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return core.ProfileConfig{}, ctx.Err()
		}
	}
	if strings.HasPrefix(profile, "probe-fails-") {
		if b.telemetryStore != nil {
			now := nowEpochSeconds()
			for index := range 30 {
				b.telemetryStore.RecordCommittedPlacement(fmt.Sprintf("concurrent-%d", index), "runway-one", "subtle", now)
			}
		}
		return core.ProfileConfig{}, errors.New("model-specific probe failed for this profile")
	}
	if b.discoveryErr != nil {
		return core.ProfileConfig{}, b.discoveryErr
	}
	var choices core.ProfileConfig
	found := false
	for index := range b.candidates.Offered {
		if b.candidates.Offered[index].ProfileID == profile {
			choices, found = b.candidates.Offered[index].Choices, true
			break
		}
	}
	if !found {
		panic(fmt.Sprintf("the fake backend holds no candidate %q", profile))
	}
	if model != nil && !slices.ContainsFunc(choices.Models, func(choice core.SessionConfigChoice) bool { return choice.Value == *model }) {
		return core.ProfileConfig{}, errors.New("probe received an unadvertised model value")
	}
	// Like Claude Haiku: the profile's default model has efforts, this model
	// has none.
	if model != nil && *model == "no-effort" {
		choices.Efforts = []core.SessionConfigChoice{}
	}
	// Only the model-specific discovery exposes high effort.
	if model != nil && *model == "fixed" && profile != "full-but-wrong-effort" {
		choices.Efforts = []core.SessionConfigChoice{{Value: "high", Name: "High"}}
	}
	return choices, nil
}

func (b *fakeSelectionBackend) UnrestrictedProfileConfig(ctx context.Context, profile string) (core.ProfileConfig, error) {
	return DefaultUnrestrictedProfileConfig(ctx, b, profile)
}

func (b *fakeSelectionBackend) SubagentCandidates(ctx context.Context, host CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	if b.candidatesErr != nil {
		return accounts.SubagentCandidates{}, b.candidatesErr
	}
	return b.candidates, nil
}

func (b *fakeSelectionBackend) ReviewerCandidates(ctx context.Context, host CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	if b.readyFirst {
		return pendingUntilDone[accounts.SubagentCandidates](ctx)
	}
	return b.candidates, nil
}

func (b *fakeSelectionBackend) ReviewerCandidatesForModel(ctx context.Context, host CandidateHost, model string, tried []string, choice *core.SubagentChoice) (accounts.SubagentCandidates, error) {
	if b.staged == nil {
		return b.ReviewerCandidates(ctx, host, nil)
	}
	var elapsed uint64
	for _, stage := range b.staged {
		var wait uint64
		if stage.at > elapsed {
			wait = stage.at - elapsed
		}
		if wait > 0 {
			select {
			case <-time.After(time.Duration(wait) * time.Second):
			case <-ctx.Done():
				return accounts.SubagentCandidates{}, ctx.Err()
			}
		}
		elapsed = stage.at
		fresh := false
		for index := range stage.candidates.Offered {
			if !slices.Contains(tried, stage.candidates.Offered[index].ProfileID) {
				fresh = true
			}
		}
		for _, entry := range stage.candidates.Unavailable {
			if !slices.Contains(tried, entry.ProfileID) {
				fresh = true
			}
		}
		if fresh {
			return stage.candidates, nil
		}
	}
	return accounts.SubagentCandidates{}, errors.New("no further profile offers the model")
}

func (b *fakeSelectionBackend) ReviewerAutoconfigureCandidates(ctx context.Context, host CandidateHost) (accounts.SubagentCandidates, error) {
	return DefaultReviewerAutoconfigureCandidates(ctx, host, b)
}

func (b *fakeSelectionBackend) ReviewerReadyCandidates(ctx context.Context, host CandidateHost, model string, harness *core.HarnessKind) (accounts.SubagentCandidates, error) {
	if b.staged != nil {
		return accounts.SubagentCandidates{}, nil
	}
	return b.candidates, nil
}

func (b *fakeSelectionBackend) SessionHandle(ctx context.Context, sessionID string) (*client.SessionHandle, error) {
	return nil, nil
}

func (b *fakeSelectionBackend) Prompt(ctx context.Context, sessionID, text string) (uint64, error) {
	return 0, errors.New("not used in this test")
}

func (b *fakeSelectionBackend) PromptWithID(ctx context.Context, sessionID, text string, commandID *string) (uint64, error) {
	return DefaultPromptWithID(ctx, b, sessionID, text, commandID)
}

func (b *fakeSelectionBackend) SubmitHumanPromptWithID(ctx context.Context, sessionID, text string, commandID *string) (uint64, error) {
	return DefaultSubmitHumanPromptWithID(ctx, b, sessionID, text, commandID)
}

func (b *fakeSelectionBackend) SetConfig(ctx context.Context, sessionID, key, value string) error {
	return DefaultSetConfig(ctx, b, sessionID, key, value)
}

func (b *fakeSelectionBackend) SubagentHandedBack(ctx context.Context, childSessionID string) (bool, error) {
	return DefaultSubagentHandedBack(ctx, b, childSessionID)
}

func (b *fakeSelectionBackend) TurnState(ctx context.Context, sessionID string) (*TurnState, error) {
	return nil, nil
}

func (b *fakeSelectionBackend) TurnSummary(ctx context.Context, sessionID string, turn sessionruntime.TurnSpan) (core.TurnSummary, error) {
	return core.TurnSummary{}, errors.New("not used in this test")
}

func (b *fakeSelectionBackend) StartFollowup(ctx context.Context, sessionID string, followup store.StartFollowup) error {
	return errors.New("not used in this test")
}

func (b *fakeSelectionBackend) StartStatus(ctx context.Context, sessionID string) (sessionruntime.StartStatus, error) {
	return nil, nil
}

func (b *fakeSelectionBackend) Transcript(ctx context.Context, sessionID string, afterSeq uint64, limit int, roles []core.TranscriptRole, finishedOnly bool) (*core.TranscriptPage, error) {
	return nil, nil
}

func (b *fakeSelectionBackend) Diff(ctx context.Context, sessionID string, options DiffOptions, direct bool) (InnerResult[string, PreflightFailureController], error) {
	return InnerResult[string, PreflightFailureController]{}, core.RefusalPrecondition("not used in this test")
}

func (b *fakeSelectionBackend) ReadContextFile(ctx context.Context, sessionID, path string) ([]byte, error) {
	if sessionID != "parent" || path != "legacy.rs" {
		return nil, ExportErrorFailed{Err: fmt.Errorf("unexpected read of %q in session %q", path, sessionID)}
	}
	return []byte("unselected\nselected\nevidence\nunselected\n"), nil
}

func (b *fakeSelectionBackend) ReadFile(ctx context.Context, sessionID, path string, mode checkpoint.FetchMode, direct bool) (InnerResult[checkpoint.FetchedPath, PreflightFailureController], error) {
	return InnerResult[checkpoint.FetchedPath, PreflightFailureController]{}, core.RefusalPrecondition("not used in this test")
}

func (b *fakeSelectionBackend) PushBranch(ctx context.Context, sessionID, branch string, direct bool) (InnerResult[PushedBranch, PreflightFailureController], error) {
	return InnerResult[PushedBranch, PreflightFailureController]{}, core.RefusalPrecondition("not used in this test")
}

func (b *fakeSelectionBackend) ExportPatch(ctx context.Context, sessionID string, direct bool) (InnerResult[ExportPatch, PreflightFailureController], error) {
	return InnerResult[ExportPatch, PreflightFailureController]{}, core.RefusalPrecondition("not used in this test")
}

func (b *fakeSelectionBackend) Bundle(ctx context.Context, sessionID string, direct bool) (InnerResult[BundleExport, PreflightFailureController], error) {
	return InnerResult[BundleExport, PreflightFailureController]{}, core.RefusalPrecondition("not used in this test")
}

// pct is `Some(remaining)`.
func percentLeft(remaining uint8) *uint8 { return &remaining }

// candidate is the test's `candidate`.
func profileCandidate(profileID string, remaining *uint8, models ...string) accounts.SubagentCandidate {
	choices := make([]core.SessionConfigChoice, len(models))
	for index, model := range models {
		choices[index] = core.SessionConfigChoice{Value: model, Name: model}
	}
	var firstModel *string
	if len(models) > 0 {
		firstModel = ptr(models[0])
	}
	quota := accounts.CandidateQuota{Kind: accounts.CandidateQuotaUnknown}
	if remaining != nil {
		quota = accounts.CandidateQuota{
			Kind:                    accounts.CandidateQuotaSubscription,
			MonthlyPriceUsd:         nil,
			RefreshedAtEpochSeconds: 0,
			PaidCredits:             nil,
			Windows: []wiretypes.QuotaWindow{{
				Label:                "Week",
				RemainingPercent:     remaining,
				DurationSeconds:      nil,
				ModelScope:           nil,
				Used:                 nil,
				Limit:                nil,
				Resets:               nil,
				ResetsAtEpochSeconds: nil,
			}},
		}
	}
	return accounts.SubagentCandidate{
		ProfileID: profileID,
		Harness:   core.HarnessKindCodex,
		Choices: core.ProfileConfig{
			Model:      firstModel,
			Models:     choices,
			Efforts:    []core.SessionConfigChoice{},
			ObservedAt: 1,
		},
		Quota:             quota,
		MayConsumeCredits: false,
		Unhealthy:         nil,
		CacheIdentity:     nil,
	}
}

// ids is the test's `ids`.
func candidateIDs(candidates []accounts.SubagentCandidate) []string {
	out := make([]string, len(candidates))
	for index := range candidates {
		out[index] = candidates[index].ProfileID
	}
	return out
}

// efforts is the test's `efforts`.
func effortChoices(values ...string) []core.SessionConfigChoice {
	out := make([]core.SessionConfigChoice, len(values))
	for index, value := range values {
		out[index] = core.SessionConfigChoice{Value: value, Name: value}
	}
	return out
}

// failureOf is the ApiFailure an error is (Rust's `unwrap_err`).
func selectionFailure(t testing.TB, err error) *ApiFailure {
	t.Helper()
	if err == nil {
		t.Fatal("expected a failure, got none")
	}
	var failure *ApiFailure
	if !errors.As(err, &failure) {
		t.Fatalf("error %v is not an ApiFailure", err)
	}
	return failure
}

// selectionRefusal is `unwrap_err().message`.
func selectionRefusal(t testing.TB, err error) string {
	t.Helper()
	return selectionFailure(t, err).Message
}

// requireSelected is `.unwrap()` of a selection.
func requireSelected(t testing.TB, selected SubagentSelection, err error) SubagentSelection {
	t.Helper()
	if err != nil {
		t.Fatalf("selection failed: %v", err)
	}
	return selected
}

// mjolnirPolicy is `SubagentPolicy::Mjolnir { orchestrators: false,
// straightforward: None, subtle: None }`.
func mjolnirPolicy() *core.SubagentPolicy {
	return &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
}

func TestNewSpawnAssignmentsUseOnlyValidatedInstructions(t *testing.T) {
	prompt, err := buildSubagentPrompt(context.Background(), "  Read src/lib.rs:1-20 and report.\n")
	if err != nil || prompt != "Read src/lib.rs:1-20 and report." {
		t.Fatalf("prompt = %q, %v", prompt, err)
	}
	for _, text := range []string{"   ", " !shell"} {
		if _, err := buildSubagentPrompt(context.Background(), text); err == nil {
			t.Fatalf("%q was accepted", text)
		}
	}
	if _, err := buildSubagentPrompt(context.Background(), strings.Repeat("🦀", maxSubagentContextBytes/4)); err != nil {
		t.Fatalf("a handoff at the limit was refused: %v", err)
	}
	if _, err := buildSubagentPrompt(context.Background(), strings.Repeat("🦀", maxSubagentContextBytes/4+1)); err == nil {
		t.Fatal("a handoff over the limit was accepted")
	}
	for _, member := range []struct{ key, value string }{
		{"files", `[]`},
		{"context", `"do not lose me"`},
	} {
		request := fmt.Sprintf(`{"task_name":"task", "instructions":"read src/lib.rs", %q:%s}`, member.key, member.value)
		var decoded SpawnSubagentRequest
		err := core.SerdeDecodeStruct([]byte(request), &decoded, true)
		if err == nil {
			t.Fatalf("a request with %s was accepted", member.key)
		}
		requireContains(t, err.Error(), "unknown field")
		requireContains(t, err.Error(), "instructions")
	}
}

func TestAcceptedLegacySpawnPreservesContextAndSourceRanges(t *testing.T) {
	decoded, err := core.DecodeSubagentToolAction(json.RawMessage(`{
		"action":"spawn", "params":{"task_name":"legacy", "instructions":"inspect", "context":"prior findings",
		"files":[{"file":"legacy.rs", "ranges":[{"start":2,"end":3}]}]}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	spawn, ok := decoded.(core.SubagentToolActionSpawn)
	if !ok {
		t.Fatalf("spawn expected, got %T", decoded)
	}
	var ranges []LegacySubagentSourceRange
	for _, file := range spawn.Files {
		for _, sourceRange := range file.Ranges {
			ranges = append(ranges, LegacySubagentSourceRange{File: file.File, Start: sourceRange.Start, End: sourceRange.End})
		}
	}
	backend := &fakeSelectionBackend{}
	prompt, err := BuildLegacySubagentPrompt(context.Background(), backend, "parent", spawn.Instructions, spawn.Context, ranges)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(prompt, "inspect\n\n<parent_context>\nprior findings") {
		t.Fatalf("prompt = %q", prompt)
	}
	if !strings.Contains(prompt, "     2  selected\n     3  evidence") {
		t.Fatalf("%s", prompt)
	}
	if strings.Contains(prompt, "unselected") {
		t.Fatalf("the prompt holds lines outside the range: %s", prompt)
	}
	longInstructions := strings.Repeat("x", 65_537)
	got, err := BuildLegacySubagentPrompt(context.Background(), backend, "parent", longInstructions, nil, nil)
	if err != nil || got != longInstructions {
		t.Fatalf("long instructions answered %d bytes, %v", len(got), err)
	}
}

// Hard-won: 435b4ed9: children used the parent's nearly depleted profile over one with quota
func TestRankingPutsMostQuotaFirstThenUnknownApiAndEmptyAndTiesToTheParent(t *testing.T) {
	api := profileCandidate("api", nil, "luna")
	api.Quota = accounts.CandidateQuota{Kind: accounts.CandidateQuotaUsagePriced}
	candidates := []accounts.SubagentCandidate{
		api,
		profileCandidate("unknown", nil, "luna"),
		profileCandidate("b-other", percentLeft(40), "luna"),
		profileCandidate("parent", percentLeft(40), "luna"),
		profileCandidate("a-other", percentLeft(40), "luna"),
		profileCandidate("high", percentLeft(90), "luna"),
		profileCandidate("empty", percentLeft(0), "luna"),
	}
	rankTestCandidates(&candidates, ptr("parent"), "luna", 0, accounts.PlacementChild)
	want := []string{"high", "parent", "a-other", "b-other", "unknown", "api"}
	if got := candidateIDs(candidates); !slices.Equal(got, want) {
		t.Fatalf("ranking = %v, want %v", got, want)
	}
}

// A top-level launch ranks a profile inside a five-hour window below
// unwindowed and unknown quota but above paid credits and usage-priced
// profiles, which bill per request; a five-hour window that has already
// reset, or an idle one with no reset time, is not in force. Child placements keep the plain quota order.

func TestScopedExhaustionRanksOnlyTheScopedModelLast(t *testing.T) {
	fable := profileCandidate("fable-profile", percentLeft(80), "claude-fable-5-1", "claude-opus-5")
	if fable.Quota.Kind != accounts.CandidateQuotaSubscription {
		t.Fatal("the fixture has a reading")
	}
	fable.Quota.PaidCredits = wiretypes.NewPaidCreditsLimited(1e12)
	fable.Quota.Windows = append(fable.Quota.Windows, wiretypes.QuotaWindow{
		Label:            "Week (Fable)",
		RemainingPercent: percentLeft(0),
		DurationSeconds:  ptr(int64(604_800)),
		ModelScope:       ptr("fable"),
	})
	other := profileCandidate("other", percentLeft(40), "claude-fable-5-1", "claude-opus-5")

	forFable := []accounts.SubagentCandidate{fable, other}
	rankTestCandidates(&forFable, nil, "claude-fable-5-1", 1_000, accounts.PlacementChild)
	if got := candidateIDs(forFable); !slices.Equal(got, []string{"other"}) {
		t.Fatalf("for fable = %v, want [other]", got)
	}

	forOpus := []accounts.SubagentCandidate{fable, other}
	rankTestCandidates(&forOpus, nil, "claude-opus-5", 1_000, accounts.PlacementChild)
	if got := candidateIDs(forOpus); !slices.Equal(got, []string{"fable-profile", "other"}) {
		t.Fatalf("for opus = %v, want [fable-profile other]", got)
	}
}

func TestDrawingPicksInProportionToSubscriptionDollarsAndQuotaThenPaidBalances(t *testing.T) {
	// A fixed stream proves the distribution and prevents one large paid
	// wallet from jumping ahead of included subscription usage.
	state := uint64(0x2545_f491_4f6c_dd1d)
	unit := func() float64 {
		state = state*6_364_136_223_846_793_005 + 1_442_695_040_888_963_407
		return float64((state>>11)+1) / float64(uint64(1)<<53)
	}
	for _, mode := range []struct{ included, priceWeighted bool }{{true, false}, {true, true}, {false, true}} {
		included, priceWeighted := mode.included, mode.priceWeighted
		api := profileCandidate("api", nil, "luna")
		api.Quota = accounts.CandidateQuota{Kind: accounts.CandidateQuotaUsagePriced}
		profiles := []accounts.SubagentCandidate{
			api,
			profileCandidate("unknown", nil, "luna"),
			profileCandidate("empty", percentLeft(0), "luna"),
		}
		for _, entry := range []struct {
			id     string
			amount int
		}{{"sixty", 60}, {"thirty-a", 30}, {"thirty-b", 30}} {
			var remaining uint8
			switch {
			case !included:
				remaining = 0
			case priceWeighted:
				remaining = 90
			default:
				remaining = uint8(entry.amount)
			}
			profile := profileCandidate(entry.id, percentLeft(remaining), "luna")
			if priceWeighted {
				price := uint32(100)
				if entry.amount == 60 {
					price = 200
				}
				profile.Quota.MonthlyPriceUsd = &price
			}
			// Opposite paid weights while quota remains must have no effect.
			var balance float64
			if included {
				if entry.amount == 60 {
					balance = 0.01
				} else {
					balance = 1e12
				}
			} else {
				balance = float64(entry.amount)
			}
			profile.Quota.PaidCredits = wiretypes.NewPaidCreditsLimited(balance)
			profile.MayConsumeCredits = !included
			profiles = append(profiles, profile)
		}
		const draws = 40_000
		first := map[string]uint32{}
		for range draws {
			candidates := slices.Clone(profiles)
			units := make([]float64, len(candidates))
			for index := range units {
				units[index] = unit()
			}
			drawTestCandidates(&candidates, ptr("thirty-b"), units, "luna", 0, accounts.PlacementChild)
			var chosen *accounts.SubagentCandidate
			if included {
				if got := candidateIDs(candidates)[3:]; !slices.Equal(got, []string{"unknown", "api"}) {
					t.Fatalf("tail = %v, want [unknown api]", got)
				}
				chosen = &candidates[0]
			} else {
				if candidates[0].ProfileID != "unknown" {
					t.Fatalf("first = %s, want unknown", candidates[0].ProfileID)
				}
				if !slices.Contains(candidateIDs(candidates)[1:], "api") {
					t.Fatalf("api is not among %v", candidateIDs(candidates)[1:])
				}
				chosen = &candidates[1]
			}
			first[chosen.ProfileID]++
		}
		share := func(id string) float64 {
			count, ok := first[id]
			if !ok {
				t.Fatalf("%s was never drawn first: %v", id, first)
			}
			return float64(count) / float64(draws)
		}
		if included && !priceWeighted {
			// Included subscriptions with equal prices and 60% vs 30% vs 30% remaining
			// use 1% reserve floor and pace exponent alpha = 2.0:
			// 59^2 : 29^2 : 29^2 => 0.6742 : 0.1629 : 0.1629.
			w60 := math.Pow(59.0, 2)
			w30 := math.Pow(29.0, 2)
			total := w60 + float64(2.0*w30)
			for id, want := range map[string]float64{"sixty": w60 / total, "thirty-a": w30 / total, "thirty-b": w30 / total} {
				if math.Abs(share(id)-want) >= 0.01 {
					t.Fatalf("%s share %v, want %v: %v", id, share(id), want, first)
				}
			}
		} else {
			for id, want := range map[string]float64{"sixty": 0.5, "thirty-a": 0.25, "thirty-b": 0.25} {
				if math.Abs(share(id)-want) >= 0.01 {
					t.Fatalf("%s share %v, want %v: %v", id, share(id), want, first)
				}
			}
		}
	}
}

func TestAPinnedProfileMustBeEligibleAndOfferTheModel(t *testing.T) {
	candidates := func() accounts.SubagentCandidates {
		return accounts.SubagentCandidates{
			Offered:     []accounts.SubagentCandidate{profileCandidate("codex", percentLeft(5), "luna")},
			Unavailable: []accounts.UnavailableProfile{{ProfileID: "glm", Reason: l10n.Msg("%s", "not signed in")}},
		}
	}
	backend := &fakeSelectionBackend{candidates: candidates()}
	choose := func(profile, model string) (SubagentSelection, error) {
		return resolveModelProfileSelectionFrom(context.Background(), backend, candidates(), &profile, model,
			effortRequirement{kind: effortRequirementAny}, nil,
			modelProfileCandidateSource{kind: candidateSourceSubagents, parentProfile: "codex"}, nil, nil)
	}
	selected, err := choose("codex", "luna")
	if got := requireSelected(t, selected, err).ProfileID; got != "codex" {
		t.Fatalf("profile = %s, want codex", got)
	}
	_, err = choose("codex", "sol")
	requireContains(t, selectionRefusal(t, err), `does not offer "sol"`)
	_, err = choose("kimi", "luna")
	requireContains(t, selectionRefusal(t, err), "unavailable")
	_, err = choose("glm", "luna")
	requireContains(t, selectionRefusal(t, err), "not signed in")
}

// Hard-won: 435b4ed9: same-harness profiles hid models needed by sub-agents
func TestMergingKeepsTheBestOfEachSameModelGroup(t *testing.T) {
	merged := mergeSameModels([]accounts.SubagentCandidate{
		profileCandidate("codex2", percentLeft(3), "nova", "luna"),
		profileCandidate("codex4", percentLeft(60), "luna", "nova"),
		profileCandidate("deepseek", percentLeft(100), "flash"),
		profileCandidate("codex3", percentLeft(20), "luna"),
	}, "codex2", "nova", 0)
	if got, want := candidateIDs(merged), []string{"deepseek", "codex4", "codex3"}; !slices.Equal(got, want) {
		t.Fatalf("merged = %v, want %v", got, want)
	}
}

// I1-2: a parent at `high` spawned Claude Haiku, which offers no efforts.
// The child inherited `high`, and every explicit effort the parent tried
// passed because it was checked against the profile's default model; the
// child's first prompt then never ran ("this agent does not offer high as
// a effort"). Efforts are the child model's own.
// Hard-won: f67ed023: Haiku inherited an invalid effort from a sibling model and never ran its first prompt
func TestAChildEffortComesFromTheEffortsItsOwnModelOffers(t *testing.T) {
	got, err := childEffort("haiku", nil, nil, ptr("high"))
	if err != nil || got != nil {
		t.Fatalf("haiku inherited %v, %v", got, err)
	}
	got, err = childEffort("sonnet", effortChoices("low", "high"), nil, ptr("high"))
	if err != nil || got == nil || *got != "high" {
		t.Fatalf("sonnet took %v, %v", got, err)
	}
	got, err = childEffort("sonnet", effortChoices("low"), nil, ptr("high"))
	if err != nil || got != nil {
		t.Fatalf("sonnet without high took %v, %v", got, err)
	}
	_, err = childEffort("haiku", nil, ptr("low"), nil)
	requireContains(t, selectionRefusal(t, err), "offers no effort choices")
	_, err = childEffort("sonnet", effortChoices("low"), ptr("high"), nil)
	requireContains(t, selectionRefusal(t, err), "choices: low")
}

// Hard-won: discovery failures with omitted effort panicked instead of refusing the spawn.
func TestDefaultEffortSpawnReportsAllFailedModelDiscoveries(t *testing.T) {
	choice := core.SubagentChoice{Model: "no-effort"}
	backend := &fakeSelectionBackend{
		discoveryErr: errors.New("model-specific probe failed: expired login"),
		config: core.SubagentConfig{
			Straightforward: []core.SubagentChoice{choice},
			Subtle:          []core.SubagentChoice{choice},
		},
		candidates: accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				profileCandidate("expired-first", percentLeft(90), "no-effort"),
				profileCandidate("expired-second", percentLeft(50), "no-effort"),
			},
		},
	}
	_, err := ResolveSubagentPolicySelection(context.Background(), CandidateHost{}, backend, "parent", mjolnirPolicy(), core.SubagentTaskTypeStraightforward)
	message := selectionRefusal(t, err)
	for _, detail := range []string{
		"[subagents.straightforward]",
		"harness default effort",
		"no-effort",
		"expired-first",
		"expired-second",
		"expired login",
	} {
		requireContains(t, message, detail)
	}
}

func TestRedrawAfterFailedDiscoveryRechecksRunwayAgainstConcurrentReservations(t *testing.T) {
	now := nowEpochSeconds()
	reset := now + 3*86_400
	offered := []accounts.SubagentCandidate{
		profileCandidate("probe-fails-zero", percentLeft(99), "gpt-6.1-sol"),
		profileCandidate("runway-one", percentLeft(10), "gpt-6.1-sol"),
		profileCandidate("healthy-two", percentLeft(60), "gpt-6.1-sol"),
	}
	for index := range offered {
		window := &offered[index].Quota.Windows[0]
		window.DurationSeconds = ptr(int64(604_800))
		// Put `probe-fails-zero` strongly behind weekly pace so it wins the
		// first weighted draw reliably without needing `[quota] prefer`.
		resetsAt := reset
		if index == 0 {
			resetsAt = now + 3_600
		}
		window.ResetsAtEpochSeconds = &resetsAt
		if index > 0 {
			offered[index].Choices.Efforts = effortChoices("high")
		}
	}
	telemetryStore := accounts.NewQuotaTelemetryStore()
	backend := &fakeSelectionBackend{
		telemetryStore: telemetryStore,
		candidates:     accounts.SubagentCandidates{Offered: slices.Clone(offered), Unavailable: []accounts.UnavailableProfile{}},
	}
	// The first draw is weighted; repeat within a small bound until the
	// failing probe is drawn, then verify the redraw observes the placements
	// made during that probe.
	verified := false
	for range 64 {
		selected, err := resolveModelProfileSelectionFrom(context.Background(), backend,
			accounts.SubagentCandidates{Offered: slices.Clone(offered), Unavailable: []accounts.UnavailableProfile{}},
			nil, "gpt-6.1-sol", effortRequirement{kind: effortRequirementExact, exact: "high"}, nil,
			modelProfileCandidateSource{kind: candidateSourceSubagents, parentProfile: "probe-fails-zero"}, ptr("subtle"), nil)
		selected = requireSelected(t, selected, err)
		placed := len(telemetryStore.Snapshot().RecentPlacements["runway-one"])
		// The selection is dropped at the end of its iteration.
		selected.Reservation.Release()
		if placed == 30 {
			if selected.ProfileID != "healthy-two" {
				t.Fatalf("profile = %s, want healthy-two", selected.ProfileID)
			}
			verified = true
			break
		}
	}
	if !verified {
		t.Fatal("expected probe-fails-zero to be drawn first")
	}
}

func TestReviewerUsesReadyProfileWithoutWaitingForPendingDiscovery(t *testing.T) {
	backend := &fakeSelectionBackend{
		readyFirst: true,
		candidates: accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{profileCandidate("ready", percentLeft(70), "fixed")},
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	selected, err := ResolveReviewerModelProfileSelection(ctx, CandidateHost{}, backend, "fixed", ptr("high"), "reviewer")
	if got := requireSelected(t, selected, err).ProfileID; got != "ready" {
		t.Fatalf("profile = %s, want ready", got)
	}
}

// A profile refused for the model must not hide another profile whose
// capabilities could not be checked.
func TestReviewerRefusalStillListsProfilesThatCouldNotBeChecked(t *testing.T) {
	rateLimited := profileCandidate("rate-limited", percentLeft(70), "fixed")
	rateLimited.Unhealthy = map[string]accounts.Unhealthy{
		"fixed": {
			Fault:   accounts.ProfileFaultRateLimited,
			Until:   time.Unix(1_792_937_100, 0),
			Message: "exceeded retry limit, last status: 429",
		},
	}
	backend := &fakeSelectionBackend{
		staged: []stagedCandidates{
			{at: 0, candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{rateLimited}}},
			{at: 0, candidates: accounts.SubagentCandidates{Unavailable: []accounts.UnavailableProfile{{ProfileID: "signed-out", Reason: l10n.Msg("%s", "capability probe failed")}}}},
		},
	}
	_, err := ResolveReviewerModelProfileSelection(context.Background(), CandidateHost{}, backend, "fixed", nil, "reviewer")
	message := selectionRefusal(t, err)
	requireContains(t, message, "rate-limited until 2026-10-25 14:05:00 UTC")
	requireContains(t, message, "Could not check: signed-out (capability probe failed)")
}

// A profile whose ID is the tail of an already listed one is still listed.
func TestReviewerRefusalListsAnUncheckedProfileNamedLikeAListedOne(t *testing.T) {
	stage := func(offered []accounts.SubagentCandidate, unavailable ...accounts.UnavailableProfile) stagedCandidates {
		return stagedCandidates{at: 0, candidates: accounts.SubagentCandidates{Offered: offered, Unavailable: unavailable}}
	}
	backend := &fakeSelectionBackend{
		staged: []stagedCandidates{
			stage([]accounts.SubagentCandidate{profileCandidate("other", percentLeft(70), "flash")}, accounts.UnavailableProfile{ProfileID: "team-terra", Reason: l10n.Msg("%s", "probe failed")}),
			stage(nil, accounts.UnavailableProfile{ProfileID: "terra", Reason: l10n.Msg("%s", "login expired")}),
		},
	}
	_, err := ResolveReviewerModelProfileSelection(context.Background(), CandidateHost{}, backend, "fixed", nil, "reviewer")
	message := selectionRefusal(t, err)
	if !strings.Contains(message, "team-terra (probe failed)") || !strings.Contains(message, "terra (login expired)") {
		t.Fatalf("%s", message)
	}
}

func TestLegacyPinnedReviewerKeepsItsProfileWhenAnotherOffersTheModel(t *testing.T) {
	backend := &fakeSelectionBackend{
		candidates: accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				profileCandidate("pinned", percentLeft(0), "fixed"),
				profileCandidate("other", percentLeft(90), "fixed"),
			},
		},
	}
	selected, err := ResolvePinnedReviewerModelProfileSelection(context.Background(), backend, "pinned", core.HarnessKindCodex, "fixed", ptr("high"))
	if got := requireSelected(t, selected, err).ProfileID; got != "pinned" {
		t.Fatalf("profile = %s, want pinned", got)
	}
}

func TestReviewerDrawKeepsQuotaAheadOfCachedPaidEfforts(t *testing.T) {
	paid := profileCandidate("paid", percentLeft(0), "fixed")
	paid.Choices.Efforts = []core.SessionConfigChoice{{Value: "high", Name: "High"}}
	backend := &fakeSelectionBackend{
		candidates: accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{paid, profileCandidate("subscription", percentLeft(80), "fixed")},
		},
	}
	selected, err := resolveModelProfileSelectionMatching(context.Background(), backend, nil, "fixed",
		effortRequirement{kind: effortRequirementExact, exact: "high"}, nil,
		modelProfileCandidateSource{kind: candidateSourceReviewersReady}, nil, nil)
	if got := requireSelected(t, selected, err).ProfileID; got != "subscription" {
		t.Fatalf("profile = %s, want subscription", got)
	}
}

// Hard-won: a stalled effort probe refused a reviewer whose effort was configured.
func TestReviewerConfiguredOrDefaultEffortSkipsStalledModelEffortProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &fakeSelectionBackend{
			candidates: accounts.SubagentCandidates{
				Offered: []accounts.SubagentCandidate{profileCandidate("stalled-default", percentLeft(80), "fixed")},
			},
		}
		for _, entry := range []struct {
			requirement effortRequirement
			effort      *string
		}{
			{effortRequirement{kind: effortRequirementDefault}, nil},
			{effortRequirement{kind: effortRequirementExact, exact: "high"}, ptr("high")},
		} {
			start := time.Now()
			selected, err := resolveModelProfileSelectionMatching(context.Background(), backend, nil, "fixed",
				entry.requirement, nil, modelProfileCandidateSource{kind: candidateSourceReviewersReady}, nil, nil)
			selected = requireSelected(t, selected, err)
			if selected.ProfileID != "stalled-default" {
				t.Fatalf("profile = %s, want stalled-default", selected.ProfileID)
			}
			if !equalOptionalString(selected.Effort, entry.effort) {
				t.Fatalf("effort = %v, want %v", selected.Effort, entry.effort)
			}
			if !time.Now().Equal(start) {
				t.Fatalf("the selection waited %v", time.Since(start))
			}
		}

		// A preferred profile known not to offer the configured effort yields
		// the slot to one whose efforts are unknown, still without probing,
		// whether the efforts are known from its default model or from a
		// completed discovery of this model.
		lowOnly := profileCandidate("low-only", percentLeft(90), "fixed")
		lowOnly.Choices.Efforts = []core.SessionConfigChoice{{Value: "low", Name: "Low"}}
		cachedLow := profileCandidate("cached-low", percentLeft(80), "other", "fixed")
		cachedNone := profileCandidate("cached-none", percentLeft(80), "other", "fixed")
		backend = &fakeSelectionBackend{
			candidates: accounts.SubagentCandidates{
				Offered: []accounts.SubagentCandidate{lowOnly, cachedLow, cachedNone, profileCandidate("unknown", percentLeft(10), "fixed")},
			},
		}
		// The draw is random; repeat so a profile wrongly kept is drawn.
		for range 24 {
			start := time.Now()
			selected, err := resolveModelProfileSelectionMatching(context.Background(), backend, nil, "fixed",
				effortRequirement{kind: effortRequirementExact, exact: "high"}, nil,
				modelProfileCandidateSource{kind: candidateSourceReviewersReady}, nil, nil)
			selected = requireSelected(t, selected, err)
			if selected.ProfileID != "unknown" {
				t.Fatalf("profile = %s, want unknown", selected.ProfileID)
			}
			if !time.Now().Equal(start) {
				t.Fatalf("the selection waited %v", time.Since(start))
			}
		}
	})
}

func TestReviewerSelectionSharesSpawnEffortHealthAndDrawRules(t *testing.T) {
	backend := &fakeSelectionBackend{
		candidates: accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				profileCandidate("first", percentLeft(70), "no-effort", "fixed"),
				profileCandidate("second", percentLeft(70), "no-effort", "fixed"),
			},
		},
	}
	ctx := context.Background()
	selected, err := ResolveReviewerModelProfileSelection(ctx, CandidateHost{}, backend, "fixed", ptr("high"), "reviewer")
	selected = requireSelected(t, selected, err)
	if !equalOptionalString(selected.Effort, ptr("high")) {
		t.Fatalf("effort = %v, want high", selected.Effort)
	}
	_, err = ResolveReviewerModelProfileSelection(ctx, CandidateHost{}, backend, "missing", nil, "reviewer")
	requireContains(t, selectionRefusal(t, err), "no enabled profile")
	sawDifferentProfiles := false
	for range 48 {
		first, err := ResolveReviewerModelProfileSelection(ctx, CandidateHost{}, backend, "no-effort", nil, "reviewer")
		first = requireSelected(t, first, err)
		second, err := ResolveReviewerModelProfileSelection(ctx, CandidateHost{}, backend, "no-effort", nil, "reviewer")
		second = requireSelected(t, second, err)
		if first.Effort != nil || second.Effort != nil {
			t.Fatalf("efforts = %v and %v, want none", first.Effort, second.Effort)
		}
		sawDifferentProfiles = sawDifferentProfiles || first.ProfileID != second.ProfileID
	}
	if !sawDifferentProfiles {
		t.Fatal("same-model reviewer slots never drew different profiles")
	}
}

// Hard-won: #1534: exact alias matching stranded Antigravity's Claude quota.
func TestSonnetAliasBalancesScopedQuotaAndLaunchesEachHarnessValue(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "fixtures", "claude-antigravity-models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string][]core.SessionConfigChoice
	if err := json.Unmarshal(data, &recorded); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		claudeLeft, geminiLeft uint8
		expected, value        string
	}{
		{0, 100, "gemini", "claude-sonnet-5-5"},
		{100, 0, "claude", "sonnet"},
	} {
		claude := profileCandidate("claude", percentLeft(scenario.claudeLeft), "sonnet")
		claude.Harness = core.HarnessKindClaude
		claude.Choices.Models = slices.Clone(recorded["claude"])
		claude.Choices.Model = ptr("opus")
		gemini := profileCandidate("gemini", percentLeft(scenario.geminiLeft), "claude-sonnet-5-5")
		gemini.Harness = core.HarnessKindAntigravity
		gemini.Choices.Models = slices.Clone(recorded["antigravity"])
		gemini.Choices.Model = ptr("gemini-4-carbon")
		if gemini.Quota.Kind == accounts.CandidateQuotaSubscription {
			gemini.Quota.Windows[0].ModelScope = ptr("claude,gpt")
			unrelated := gemini.Quota.Windows[0]
			unrelated.ModelScope = ptr("gemini")
			unrelated.RemainingPercent = percentLeft(0)
			gemini.Quota.Windows = append(gemini.Quota.Windows, unrelated)
		}
		for _, entry := range []*accounts.SubagentCandidate{&claude, &gemini} {
			entry.Choices.Efforts = []core.SessionConfigChoice{{Value: "high", Name: "High"}}
		}
		// An always-full account running an older Sonnet must never join this draw.
		stale := profileCandidate("stale", percentLeft(100), "sonnet")
		stale.Choices.Models[0].Name = "Sonnet 5"
		backend := &fakeSelectionBackend{
			config: core.SubagentConfig{
				Straightforward: []core.SubagentChoice{{Model: "sonnet", Effort: ptr("high")}},
			},
			candidates: accounts.SubagentCandidates{
				Offered: []accounts.SubagentCandidate{stale, gemini, claude},
			},
		}
		for _, request := range []string{"sonnet", "claude-sonnet-5-5"} {
			selected, err := ResolveOracleSelection(context.Background(), CandidateHost{}, backend, "parent",
				[]core.SubagentChoice{{Model: request, Effort: ptr("high")}})
			selected = requireSelected(t, selected, err)
			if selected.ProfileID != scenario.expected || selected.Model != scenario.value || !equalOptionalString(selected.Effort, ptr("high")) {
				t.Fatalf("%s selected (%s, %s, %v), want (%s, %s, high)", request,
					selected.ProfileID, selected.Model, selected.Effort, scenario.expected, scenario.value)
			}
			reviewer, err := ResolveReviewerModelProfileSelection(context.Background(), CandidateHost{}, backend, request, ptr("high"), "reviewer")
			reviewer = requireSelected(t, reviewer, err)
			if reviewer.ProfileID != selected.ProfileID || reviewer.Model != selected.Model ||
				!equalOptionalString(reviewer.Effort, selected.Effort) || reviewer.FastMode != selected.FastMode {
				t.Fatalf("%s: reviewer %+v differs from the oracle's %+v", request, reviewer, selected)
			}
		}
		selected, err := ResolveSubagentPolicySelection(context.Background(), CandidateHost{}, backend, "parent", mjolnirPolicy(), core.SubagentTaskTypeStraightforward)
		selected = requireSelected(t, selected, err)
		if selected.ProfileID != scenario.expected || selected.Model != scenario.value {
			t.Fatalf("policy selected (%s, %s), want (%s, %s)", selected.ProfileID, selected.Model, scenario.expected, scenario.value)
		}
	}
}

func TestPrimaryPrefersEligibleDelegationProfilesBeforeFallingBack(t *testing.T) {
	unsupported := profileCandidate("kimi", percentLeft(100), "fixed")
	unsupported.Harness = core.HarnessKindKimi
	capable := profileCandidate("codex", percentLeft(40), "fixed")
	oracle := &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, NoWorkers: true}
	single := []core.SubagentChoice{{Model: "fixed", Effort: ptr("high")}}
	for _, tc := range []struct {
		name      string
		choices   []core.SubagentChoice
		candidate accounts.SubagentCandidate
		policy    *core.SubagentPolicy
		want      string
		fallback  bool
	}{
		{"same model", single, capable, oracle, "codex", false},
		{"separate models", []core.SubagentChoice{{Model: "fixed"}, {Model: "other"}}, profileCandidate("codex", percentLeft(40), "other"), mjolnirPolicy(), "codex", false},
		{"wrong effort", single, profileCandidate("full-but-wrong-effort", percentLeft(80), "fixed"), oracle, "kimi", true},
		{"out of quota", single, profileCandidate("codex", percentLeft(0), "fixed"), mjolnirPolicy(), "kimi", true},
		{"pinned unsupported harness", []core.SubagentChoice{{Model: "fixed", Harness: &unsupported.Harness}}, capable, oracle, "kimi", true},
		{"no grants", single, profileCandidate("codex", percentLeft(0), "fixed"), &core.SubagentPolicy{Mode: core.SubagentPolicyNone}, "kimi", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &fakeSelectionBackend{candidates: accounts.SubagentCandidates{
				Offered: []accounts.SubagentCandidate{unsupported, tc.candidate},
			}}
			selected, err := ResolvePrimarySessionSelection(t.Context(), CandidateHost{}, backend, nil, tc.choices, tc.policy)
			if err != nil {
				t.Fatal(err)
			}
			defer selected.Reservation.Release()
			if selected.ProfileID != tc.want || selected.DelegationFallback != tc.fallback {
				t.Fatalf("selected %s with fallback %t, want %s with fallback %t", selected.ProfileID, selected.DelegationFallback, tc.want, tc.fallback)
			}
		})
	}
}

func TestMultiChoiceCategoryExpandsAcrossConfiguredPeers(t *testing.T) {
	choice := func(model string) core.SubagentChoice { return core.SubagentChoice{Model: model} }
	backend := &fakeSelectionBackend{
		config: core.SubagentConfig{
			Straightforward: []core.SubagentChoice{choice("claude-sonnet-4-6"), choice("gpt-5.4-mini")},
		},
		candidates: accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				profileCandidate("claude-exhausted", percentLeft(0), "claude-sonnet-4-6"),
				profileCandidate("codex-ready", percentLeft(80), "gpt-5.4-mini"),
			},
		},
	}
	selected, err := ResolveSubagentPolicySelection(context.Background(), CandidateHost{}, backend, "claude-exhausted", mjolnirPolicy(), core.SubagentTaskTypeStraightforward)
	selected = requireSelected(t, selected, err)
	if selected.ProfileID != "codex-ready" || selected.Model != "gpt-5.4-mini" {
		t.Fatalf("selected (%s, %s), want (codex-ready, gpt-5.4-mini)", selected.ProfileID, selected.Model)
	}
}

func TestTaskTypeSpawnUsesGlobalChoicesAndQuotaRankedEnabledProfiles(t *testing.T) {
	candidates := accounts.SubagentCandidates{
		Offered: []accounts.SubagentCandidate{
			// No quota left, so the weighted draw never puts it first.
			profileCandidate("parent", nil, "fixed", "no-effort"),
			profileCandidate("best", percentLeft(70), "fixed", "no-effort"),
			profileCandidate("full-but-wrong-effort", percentLeft(100), "fixed"),
		},
	}
	config := core.SubagentConfig{
		Straightforward: []core.SubagentChoice{{Model: "no-effort"}},
		Subtle:          []core.SubagentChoice{{Model: "fixed", Effort: ptr("high")}},
	}
	backend := &fakeSelectionBackend{config: config, candidates: candidates}
	ctx := context.Background()
	for _, entry := range []struct {
		taskType core.SubagentTaskType
		model    string
		effort   *string
	}{
		{core.SubagentTaskTypeStraightforward, "no-effort", nil},
		{core.SubagentTaskTypeSubtle, "fixed", ptr("high")},
	} {
		selected, err := ResolveSubagentPolicySelection(ctx, CandidateHost{}, backend, "parent", mjolnirPolicy(), entry.taskType)
		selected = requireSelected(t, selected, err)
		if selected.ProfileID != "best" || selected.Model != entry.model || !equalOptionalString(selected.Effort, entry.effort) {
			t.Fatalf("%s selected (%s, %s, %v), want (best, %s, %v)", entry.taskType,
				selected.ProfileID, selected.Model, selected.Effort, entry.model, entry.effort)
		}
	}

	// A profile whose sessions just failed at the provider is skipped for
	// that model despite its quota; with none left, the refusal says until
	// when (#1361).
	marked := func(profiles ...string) SubagentBackend {
		marked := accounts.SubagentCandidates{Offered: slices.Clone(candidates.Offered)}
		for index := range marked.Offered {
			if slices.Contains(profiles, marked.Offered[index].ProfileID) {
				marked.Offered[index].Unhealthy = map[string]accounts.Unhealthy{
					"fixed": {
						Fault:   accounts.ProfileFaultRateLimited,
						Until:   time.Unix(1_792_937_100, 0),
						Message: "exceeded retry limit, last status: 429",
					},
				}
			}
		}
		return &fakeSelectionBackend{config: config, candidates: marked}
	}
	selected, err := ResolveSubagentPolicySelection(ctx, CandidateHost{}, marked("best"), "parent", mjolnirPolicy(), core.SubagentTaskTypeSubtle)
	if got := requireSelected(t, selected, err).ProfileID; got != "parent" {
		t.Fatalf("profile = %s, want parent", got)
	}
	_, err = ResolveSubagentPolicySelection(ctx, CandidateHost{}, marked("best", "parent"), "parent", mjolnirPolicy(), core.SubagentTaskTypeSubtle)
	requireContains(t, selectionRefusal(t, err),
		"profile best is rate-limited until 2026-10-25 14:05:00 UTC (exceeded retry limit, last status: 429)")
	unconfigured := &fakeSelectionBackend{candidates: candidates}
	mixedPolicy := &core.SubagentPolicy{
		Mode:   core.SubagentPolicyMjolnir,
		Subtle: &core.SubagentChoice{Model: "fixed", Effort: ptr("high")},
	}
	for _, entry := range []struct {
		taskType core.SubagentTaskType
		model    string
		effort   *string
	}{
		{core.SubagentTaskTypeStraightforward, "no-effort", nil},
		{core.SubagentTaskTypeSubtle, "fixed", ptr("high")},
	} {
		selected, err := ResolveSubagentPolicySelection(ctx, CandidateHost{}, backend, "parent", mixedPolicy, entry.taskType)
		selected = requireSelected(t, selected, err)
		if selected.ProfileID != "best" || selected.Model != entry.model || !equalOptionalString(selected.Effort, entry.effort) {
			t.Fatalf("%s selected (%s, %s, %v), want (best, %s, %v)", entry.taskType,
				selected.ProfileID, selected.Model, selected.Effort, entry.model, entry.effort)
		}
	}
	_, err = ResolveSubagentPolicySelection(ctx, CandidateHost{}, unconfigured, "parent", mjolnirPolicy(), core.SubagentTaskTypeSubtle)
	message := selectionRefusal(t, err)
	requireContains(t, message, "[subagents.subtle]")
	requireContains(t, message, "--subagent-subtle")

	// With only straightforward configured, a subtle request names the
	// type the parent can use.
	straightforwardOnly := &fakeSelectionBackend{
		config: core.SubagentConfig{Straightforward: []core.SubagentChoice{{Model: "no-effort"}}},
		candidates: accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{profileCandidate("best", percentLeft(70), "no-effort")},
		},
	}
	policy := mjolnirPolicy()
	_, err = ResolveSubagentPolicySelection(ctx, CandidateHost{}, straightforwardOnly, "parent", policy, core.SubagentTaskTypeSubtle)
	requireContains(t, selectionRefusal(t, err), "task_type `straightforward`")
	selected, err = ResolveSubagentPolicySelection(ctx, CandidateHost{}, straightforwardOnly, "parent", policy, core.SubagentTaskTypeStraightforward)
	if got := requireSelected(t, selected, err).Model; got != "no-effort" {
		t.Fatalf("model = %s, want no-effort", got)
	}
}

func TestUnhealthyHigherValueModelOnSharedPoolFallsBackToHealthySibling(t *testing.T) {
	sharedProfile := profileCandidate("codex1", percentLeft(80), "gpt-6.1-luna", "gpt-6.1-sol")
	sharedProfile.Unhealthy = map[string]accounts.Unhealthy{
		"gpt-6.1-luna": {
			Fault:   accounts.ProfileFaultRateLimited,
			Message: "rate limited",
			Until:   time.Now().Add(300 * time.Second),
		},
	}
	backend := &fakeSelectionBackend{
		config: core.SubagentConfig{
			Straightforward: []core.SubagentChoice{{Model: "gpt-6.1-luna"}, {Model: "gpt-6.1-sol"}},
		},
		candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{sharedProfile}},
	}
	selected, err := ResolveSubagentPolicySelection(context.Background(), CandidateHost{}, backend, "parent", mjolnirPolicy(), core.SubagentTaskTypeStraightforward)
	if err != nil {
		t.Fatalf("healthy sibling model on the same pool must still be selected: %v", err)
	}
	if selected.ProfileID != "codex1" || selected.Model != "gpt-6.1-sol" {
		t.Fatalf("selected (%s, %s), want (codex1, gpt-6.1-sol)", selected.ProfileID, selected.Model)
	}
}

func TestResolveProviderSessionSelectionFiltersToProviderAndLoadBalances(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles["claude-low"] = core.NewHarnessProfile(core.HarnessKindClaude, "/profiles/claude-low")
	config.Profiles["claude-high"] = core.NewHarnessProfile(core.HarnessKindClaude, "/profiles/claude-high")
	config.Profiles["kimi-full"] = core.NewHarnessProfile(core.HarnessKindKimi, "/profiles/kimi-full")

	makeCandidate := func(id string, harness core.HarnessKind, remaining uint8) accounts.SubagentCandidate {
		entry := profileCandidate(id, percentLeft(remaining), "default-model")
		entry.Harness = harness
		return entry
	}
	backend := &fakeSelectionBackend{
		candidates: accounts.SubagentCandidates{
			Offered: []accounts.SubagentCandidate{
				makeCandidate("claude-low", core.HarnessKindClaude, 0),
				makeCandidate("claude-high", core.HarnessKindClaude, 80),
				makeCandidate("kimi-full", core.HarnessKindKimi, 100),
			},
		},
	}

	selected, err := ResolveProviderSessionSelection(context.Background(), backend, &config, core.QuotaProviderAnthropic{}, nil, CandidateHost{})
	if err != nil {
		t.Fatalf("Anthropic should pick the non-exhausted Claude profile: %v", err)
	}
	if selected.ProfileID != "claude-high" {
		t.Fatalf("profile = %s, want claude-high", selected.ProfileID)
	}
	selected.Reservation.Release()

	_, err = ResolveProviderSessionSelection(context.Background(), backend, &config, core.QuotaProviderGoogle{}, nil, CandidateHost{})
	if err == nil {
		t.Fatal("provider with no enabled profiles must fail")
	}
	if message := selectionRefusal(t, err); !strings.Contains(message, "Google") {
		t.Fatalf("unexpected error: %s", message)
	}
}

func TestSpawnSubagentRetryKey(t *testing.T) {
	backend := &FakeBackend{}
	app, server := apiApp(t, backend, func(snapshot *ViewerSnapshot) {
		parent := firstSession(snapshot)
		parent.HarnessKind = "codex"
		parent.Subagents = core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
		child := *parent
		child.ID = spawnedChild
		snapshot.Sessions.Push(child)
	})
	snapshot := server.snapshotTx.Borrow()
	path := fmt.Sprintf("/api/v1/sessions/%s/subagents", firstSession(&snapshot).ID)
	spawn := func(extra string, want int) {
		t.Helper()
		response := postJSON(app, path, apiBearer, `{"task_name":"probe","instructions":"say ready"`+extra+`}`)
		if response.Code != want {
			t.Fatalf("spawn with %q returned %d, want %d: %s", extra, response.Code, want, response.Body.String())
		}
	}

	spawn(`,"request_key":"retry.123"`, http.StatusCreated)

	// The original profile is no longer available when the caller retries.
	reads := backend.subagentCandidateReads.Load()
	backend.subagentModelCandidates = &accounts.SubagentCandidates{}
	retry := postJSON(app, path, apiBearer, `{"task_name":"changed","instructions":"say ready","request_key":"retry.123"}`)
	if backend.subagentCandidateReads.Load() != reads || len(backend.spawns.All()) != 1 {
		t.Fatal("retry queried placement candidates or started another child")
	}
	if retry.Code != http.StatusCreated {
		t.Fatalf("retry returned %d: %s", retry.Code, retry.Body.String())
	}
	body := jsonBody(t, retry)
	if body["task_name"] != "probe" || body["session"].(map[string]any)["id"] != spawnedChild {
		t.Fatalf("retry did not return original task and child: %v", body)
	}
	backend.subagentModelCandidates = nil
	spawn(`,"request_key":"`+strings.Repeat("x", 64)+`"`, http.StatusCreated)
	spawn("", http.StatusCreated)
	spawn("", http.StatusCreated)
	for _, invalid := range []string{"", "   ", ".", "..", "a/b", strings.Repeat("x", 65)} {
		spawn(fmt.Sprintf(`,"request_key":%q`, invalid), http.StatusBadRequest)
	}

	spawns := backend.spawns.All()
	if len(spawns) != 4 {
		t.Fatalf("got %d starts, want four distinct spawns", len(spawns))
	}
	seen := make(map[string]bool)
	for _, child := range spawns {
		key := child.RequestKey
		if key == "" || seen[key] {
			t.Fatalf("empty or repeated registration key %q", key)
		}
		seen[key] = true
		if !core.ValidCommandID(store.StartupStepID(child.StartupGroupID(), "fast-mode")) {
			t.Fatalf("registration key %q produces an invalid startup command", key)
		}
	}
}

// Keep placement simulated, but use the real registration and startup indexes.
type storedSpawnBackend struct{ *FakeBackend }

func (b storedSpawnBackend) ReplaySubagent(_ context.Context, parent string, kind core.SubagentKind, key string) (*core.SubagentRecord, error) {
	return store.LookupSubagentRequest(parent, kind.RequestKey(key))
}

func (b storedSpawnBackend) StartSubagent(_ context.Context, request sessiontypes.RegisterSubagentRequest) (core.SubagentRecord, error) {
	child := store.CheckpointTestSession("child-" + request.ParentSessionID)
	relation := core.SubagentRecord{
		Kind: request.Kind, ParentSessionID: request.ParentSessionID, ChildSessionID: child.ID,
		RequestKey: request.RequestKey, TaskName: request.TaskName, ProfileID: request.ProfileID,
		InitialPrompt: request.InitialPrompt, CreatedAt: child.CreatedAt,
	}
	group := relation.StartupGroupID()
	prompt, err := core.SerdeJSON(store.StartupStepApiPrompt{Text: request.InitialPrompt})
	if err != nil {
		return core.SubagentRecord{}, err
	}
	steps := []store.StartupDelivery{{
		SessionID: child.ID, GroupID: &group, CommandID: store.StartupStepID(group, "prompt"),
		StepJSON: string(prompt), Phase: "pending",
	}}
	registered, _, err := store.RegisterSubagentWithStartupAdmitted(&child, &relation, steps, nil, nil, false, nil, "")
	return registered, err
}

func TestSpawnSubagentRequestKeyIsScopedToParent(t *testing.T) {
	if !inIsolatedStore(t, t.Name()) {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	parents := []string{"parent-a", "parent-b"}
	backend := storedSpawnBackend{&FakeBackend{}}
	server := apiOptionsWithClientState(t, backend.FakeBackend, func(snapshot *ViewerSnapshot) {
		session := *firstSession(snapshot)
		session.HarnessKind = "codex"
		session.Subagents = core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
		for _, id := range parents {
			parent := store.CheckpointTestSession(id)
			if err := store.SaveSession(&parent); err != nil {
				t.Fatal(err)
			}
			session.ID = id
			snapshot.Sessions.Push(session)
			session.ID = "child-" + id
			snapshot.Sessions.Push(session)
		}
	}, absentPreferencesPath(t), nil)
	server.options.SetSubagentBackend(backend)
	app := serve(server.options)
	body := `{"task_name":"probe","instructions":"say ready","request_key":"` + strings.Repeat("a.", 32) + `"}`
	spawn := func(id string) {
		t.Helper()
		response := postJSON(app, "/api/v1/sessions/"+id+"/subagents", apiBearer, body)
		if response.Code != http.StatusCreated {
			t.Fatalf("spawn under %s returned %d: %s", id, response.Code, response.Body.String())
		}
		if child := jsonBody(t, response)["session"].(map[string]any)["id"]; child != "child-"+id {
			t.Fatalf("wrong child for %s: %v", id, child)
		}
	}
	var previous string
	for _, id := range parents {
		spawn(id)
		relation, err := store.LoadSubagent("child-" + id)
		if err != nil || relation == nil {
			t.Fatalf("registration for %s: %v, %v", id, relation, err)
		}
		group := relation.StartupGroupID()
		if group == previous || !core.ValidCommandID(store.StartupStepID(group, "fast-mode")) {
			t.Fatalf("reused or invalid startup group %q", group)
		}
		previous = group
		steps, err := store.LoadStartupGroup(relation.ChildSessionID, group)
		if err != nil || len(steps) != 1 || steps[0].CommandID != store.StartupStepID(group, "prompt") {
			t.Fatalf("startup for %s: %+v, %v", id, steps, err)
		}
	}
	reads := backend.subagentCandidateReads.Load()
	backend.subagentModelCandidates = &accounts.SubagentCandidates{}
	for _, id := range parents {
		spawn(id)
	}
	if backend.subagentCandidateReads.Load() != reads {
		t.Fatal("replay queried placement candidates")
	}
}

func TestASpawnWaitsForItsChildToAppearInsteadOfReportingItUnknown(t *testing.T) {
	app, server := apiApp(t, &FakeBackend{}, func(snapshot *ViewerSnapshot) {
		session := firstSession(snapshot)
		session.HarnessKind = "codex"
		session.Subagents = core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	})
	snapshot := server.snapshotTx.Borrow()
	parent := firstSession(&snapshot).ID

	// The child reaches the snapshot a moment after the spawn returns from the
	// controller, which is what happens in a live daemon.
	var publisher sync.WaitGroup
	publisher.Add(1)
	go func() {
		defer publisher.Done()
		time.Sleep(150 * time.Millisecond)
		server.snapshotTx.SendModify(func(snapshot *ViewerSnapshot) {
			child := *firstSession(snapshot)
			child.ID = spawnedChild
			child.Title = "spawned child"
			snapshot.Sessions.Push(child)
		})
	}()

	response := postJSON(app, fmt.Sprintf("/api/v1/sessions/%s/subagents", parent), apiBearer,
		`{"task_name":"probe","instructions":"say ready"}`)
	publisher.Wait()

	if response.Code != 201 {
		t.Fatalf("status = %d, want 201: %s", response.Code, response.Body.String())
	}
	body := jsonBody(t, response)
	if got := body["session"].(map[string]any)["id"]; got != spawnedChild {
		t.Fatalf("session id = %v, want %s: %v", got, spawnedChild, body)
	}
	if body["task_name"] != "probe" {
		t.Fatalf("task_name = %v", body["task_name"])
	}
	if _, present := body["request_key"]; present {
		t.Fatalf("the response carries a request_key: %v", body)
	}
}

func TestTheSubagentListApiExcludesReviewerChildren(t *testing.T) {
	if !inIsolatedStore(t, "TestTheSubagentListApiExcludesReviewerChildren") {
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() {
		if err := writer.Shutdown(); err != nil {
			t.Error(err)
		}
	}()
	parent := store.CheckpointTestSession("session-1")
	child := store.CheckpointTestSession("review-child")
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	relation := core.SubagentRecord{
		TaskType:         nil,
		SpawnWorktree:    nil,
		ResumeWithParent: false,
		Kind:             core.SubagentKindReviewer,
		ReviewerLaunch:   nil,
		ChildSessionID:   child.ID,
		ParentSessionID:  parent.ID,
		TaskName:         "review",
		ProfileID:        "codex",
		Model:            nil,
		Effort:           nil,
		WorkingDirectory: "",
		InitialPrompt:    "review",
		RequestKey:       "review-child-request",
		CreatedAt:        parent.CreatedAt,
		NoticedTurn:      nil,
		ReportedFinish:   nil,
		HandbackTool:     true,
		Orchestrator:     false,
	}
	if err := store.SaveSubagentSession(&child, &relation); err != nil {
		t.Fatal(err)
	}
	app, _ := apiApp(t, &FakeBackend{}, nil)
	response := getWith(app, "/api/v1/sessions/session-1/subagents", apiBearer)
	if response.Code != 200 {
		t.Fatalf("status = %d, want 200: %s", response.Code, response.Body.String())
	}
	requireJSONEqual(t, mustMarshal(t, jsonBody(t, response)["subagents"]), `[]`)
}

type copiedFailBackend struct{ *fakeSelectionBackend }

func (b copiedFailBackend) SessionProfileCandidates(context.Context, CandidateHost, SessionProfileFilter) (accounts.SubagentCandidates, error) {
	return accounts.SubagentCandidates{}, errors.New("discovery failed")
}

func TestCopiedPlacementUsesCurrentProviderAndFallsBack(t *testing.T) {
	config := core.DefaultConfig()
	home := t.TempDir()
	source := core.NewHarnessProfile(core.HarnessKindOpenCode, home)
	source.Enabled = false
	config.Profiles["source"] = source
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	config.Profiles["kimi"] = core.NewHarnessProfile(core.HarnessKindKimi, t.TempDir())
	candidate := func(id string, kind core.HarnessKind) accounts.SubagentCandidate {
		c := profileCandidate(id, percentLeft(80), "model")
		c.Harness = kind
		return c
	}
	backend := &fakeSelectionBackend{candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{candidate("claude", core.HarnessKindClaude), candidate("kimi", core.HarnessKindKimi)}}}
	write := func(model string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "opencode.json"), []byte(fmt.Sprintf(`{"model":%q}`, model)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ model, want string }{{"anthropic/a", "claude"}, {"moonshot/a", "kimi"}} {
		write(tc.model)
		selected, notice, err := ResolveCopiedSessionPlacement(t.Context(), backend, &config, "source", nil, CandidateHost{})
		if err != nil || notice != nil || selected.ProfileID != tc.want {
			t.Fatalf("%s: selection=%+v notice=%v err=%v", tc.model, selected, notice, err)
		}
		selected.Reservation.Release()
	}
	write("google/a")
	selected, notice, err := ResolveCopiedSessionPlacement(t.Context(), backend, &config, "source", nil, CandidateHost{})
	if err != nil || notice == nil || !strings.Contains(notice.English(), "Google") {
		t.Fatalf("fallback: %v %v", notice, err)
	}
	selected.Reservation.Release()
	selected, notice, err = ResolveCopiedSessionPlacement(t.Context(), backend, &config, "missing", nil, CandidateHost{})
	if err != nil || notice == nil || !strings.Contains(notice.English(), "no longer configured") {
		t.Fatalf("missing: %v %v", notice, err)
	}
	selected.Reservation.Release()
	backend.candidates.Offered = nil
	_, _, err = ResolveCopiedSessionPlacement(t.Context(), backend, &config, "source", nil, CandidateHost{})
	if err == nil || !strings.Contains(err.Error(), "Enable a profile") {
		t.Fatalf("unactionable refusal: %v", err)
	}
	_, _, err = ResolveCopiedSessionPlacement(t.Context(), copiedFailBackend{backend}, &config, "source", nil, CandidateHost{})
	if err == nil || !strings.Contains(err.Error(), "discovery failed") {
		t.Fatalf("infrastructure failure lost: %v", err)
	}
}

func TestCopiedPlacementKeepsProviderWhenDelegationUnavailable(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles["kimi"] = core.NewHarnessProfile(core.HarnessKindKimi, t.TempDir())
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	kimi := profileCandidate("kimi", percentLeft(80), "model")
	kimi.Harness = core.HarnessKindKimi
	claude := profileCandidate("claude", percentLeft(100), "model")
	claude.Harness = core.HarnessKindClaude
	backend := &fakeSelectionBackend{candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{kimi, claude}}}
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	selected, notice, err := ResolveCopiedSessionPlacement(t.Context(), backend, &config, "kimi", &policy, CandidateHost{})
	if err != nil || selected.ProfileID != "kimi" || notice != nil {
		t.Fatalf("selection=%+v notice=%v err=%v", selected, notice, err)
	}
	selected.Reservation.Release()
}

// Native prefers native sub-agents, but a pool whose native-capable profiles
// are out of quota still starts on a profile without them (creation then
// downgrades to None) instead of refusing.
func TestCopiedPlacementWidensPastExhaustedNativeProfiles(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	config.Profiles["antigravity"] = core.NewHarnessProfile(core.HarnessKindAntigravity, t.TempDir())
	claude := profileCandidate("claude", percentLeft(0), "model")
	claude.Harness = core.HarnessKindClaude
	antigravity := profileCandidate("antigravity", percentLeft(90), "model")
	antigravity.Harness = core.HarnessKindAntigravity
	backend := &fakeSelectionBackend{candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{claude, antigravity}}}
	for _, mode := range []core.SubagentPolicyMode{core.SubagentPolicyNative, core.SubagentPolicyMjolnir} {
		policy := core.SubagentPolicy{Mode: mode}
		selected, notice, err := ResolveCopiedSessionPlacement(t.Context(), backend, &config, "claude", &policy, CandidateHost{})
		if err != nil || selected.ProfileID != "antigravity" || notice == nil {
			t.Fatalf("%s: selection=%+v notice=%v err=%v", mode, selected, notice, err)
		}
		selected.Reservation.Release()
	}
}

// The production candidate source answers with an error, not an empty offer,
// when every profile is unavailable; a copied launch still reaches its
// actionable refusal rather than the bare discovery diagnostic.
func TestCopiedPlacementRefusesActionablyWhenEveryProfileIsUnavailable(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	backend := &fakeSelectionBackend{candidatesErr: &NoAvailableProfilesError{
		Unavailable: []accounts.UnavailableProfile{{ProfileID: "claude", Reason: l10n.Msg("%s", "its login file is missing")}},
		Message:     l10n.Msg("%s", "no configured profile is available: claude (its login file is missing)"),
	}}
	policy := core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	_, _, err := ResolveCopiedSessionPlacement(t.Context(), backend, &config, "claude", &policy, CandidateHost{})
	var failure *ApiFailure
	if !errors.As(err, &failure) || failure.Status != http.StatusConflict ||
		!strings.Contains(failure.Message, "No profile can start the session now") ||
		!strings.Contains(failure.Message, "its login file is missing") {
		t.Fatalf("err=%v", err)
	}
}

// Profiles whose provider configuration cannot be read all report the same
// placeholder provider; a copy of one of them is not a same-provider launch
// with the others, so it draws from every enabled profile and says why.
func TestCopiedPlacementTreatsAnUnreadableProviderAsUnresolved(t *testing.T) {
	config := core.DefaultConfig()
	for _, id := range []string{"codex-broken", "codex-also-broken"} {
		home := t.TempDir()
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("model_provider = [unterminated"), 0o600); err != nil {
			t.Fatal(err)
		}
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindCodex, home)
	}
	if _, resolvable := config.Profiles["codex-broken"].QuotaProvider().LaunchPreferenceKey(); resolvable {
		t.Fatal("fixture's Codex provider resolved")
	}
	sibling := profileCandidate("codex-also-broken", percentLeft(100), "model")
	sibling.Harness = core.HarnessKindCodex
	backend := &fakeSelectionBackend{candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{sibling}}}
	selected, notice, err := ResolveCopiedSessionPlacement(t.Context(), backend, &config, "codex-broken", nil, CandidateHost{})
	if err != nil || notice == nil || !strings.Contains(notice.English(), "provider of profile codex-broken could not be determined") {
		t.Fatalf("selection=%+v notice=%v err=%v", selected, notice, err)
	}
	selected.Reservation.Release()
}

func TestCopiedOpenCodePlacementTreatsUnreadableProviderAsUnresolved(t *testing.T) {
	config := core.DefaultConfig()
	for _, id := range []string{"source", "sibling"} {
		home := t.TempDir()
		if err := os.Mkdir(filepath.Join(home, "opencode.json"), 0o700); err != nil {
			t.Fatal(err)
		}
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindOpenCode, home)
	}
	if config.Profiles["sibling"].QuotaProvider() == core.NewHarnessProfile(core.HarnessKindOpenCode, t.TempDir()).QuotaProvider() {
		t.Fatal("unreadable provider matched the named OpenCode pool")
	}
	candidate := profileCandidate("sibling", percentLeft(100), "model")
	candidate.Harness = core.HarnessKindOpenCode
	backend := &fakeSelectionBackend{candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{candidate}}}
	selected, notice, err := ResolveCopiedSessionPlacement(t.Context(), backend, &config, "source", nil, CandidateHost{})
	if err != nil || selected.ProfileID != "sibling" || notice == nil || !strings.Contains(notice.English(), "provider of profile source could not be determined") {
		t.Fatalf("selection=%+v notice=%v err=%v", selected, notice, err)
	}
	selected.Reservation.Release()
}

type countingCandidatesBackend struct {
	*fakeSelectionBackend
	pools []map[string]struct{}
}

func (b *countingCandidatesBackend) SessionProfileCandidates(ctx context.Context, host CandidateHost, filter SessionProfileFilter) (accounts.SubagentCandidates, error) {
	b.pools = append(b.pools, filter.ProfileIDs)
	none := &NoAvailableProfilesError{Message: l10n.Msg("%s", "no configured profile is available")}
	for id := range filter.ProfileIDs {
		none.Unavailable = append(none.Unavailable, accounts.UnavailableProfile{ProfileID: id, Reason: l10n.Msg("%s", "not logged in")})
	}
	return accounts.SubagentCandidates{}, none
}

func TestCopiedPlacementLoadsCandidatesOncePerPoolAcrossWidening(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles["source"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	config.Profiles["other"] = core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
	backend := &countingCandidatesBackend{fakeSelectionBackend: &fakeSelectionBackend{}}
	policy := &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
	_, _, err := ResolveCopiedSessionPlacement(t.Context(), backend, &config, "source", policy, CandidateHost{})
	if err == nil || !strings.Contains(err.Error(), "source: not logged in") || !strings.Contains(err.Error(), "other: not logged in") {
		t.Fatalf("expected both profiles' refusals, got %v", err)
	}
	if len(backend.pools) != 2 || !maps.Equal(backend.pools[0], map[string]struct{}{"source": {}}) || !maps.Equal(backend.pools[1], map[string]struct{}{"other": {}}) {
		t.Fatalf("discovery pools = %v, want source then only other", backend.pools)
	}
}

func TestHarnessScopedSelectionFiltersBeforeModelIdentity(t *testing.T) {
	dsh := profileCandidate("dsh", nil, "deepseek-flash")
	dsh.Harness = core.HarnessKindDsh
	mcode := profileCandidate("mcode", nil, "m:minimax:deepseek-flash:v:thinking")
	mcode.Harness = core.HarnessKindMcode
	mcode.Choices.Models[0].Name = "DeepSeek-Flash"
	backend := &fakeSelectionBackend{candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{mcode, dsh}}}
	source := modelProfileCandidateSource{kind: candidateSourceSession}
	for _, tt := range []struct {
		harness *core.HarnessKind
		want    string
	}{
		{nil, "dsh"}, {&dsh.Harness, "dsh"}, {&mcode.Harness, "mcode"},
	} {
		selected, err := resolveChoicesSelection(context.Background(), backend, []core.SubagentChoice{{Model: "deepseek-flash", Harness: tt.harness}}, source, nil)
		if err != nil {
			t.Fatal(err)
		}
		selected.Reservation.Release()
		if selected.ProfileID != tt.want {
			t.Errorf("harness %v: got %s, want %s", tt.harness, selected.ProfileID, tt.want)
		}
	}
}

func TestHarnessScopedSelectionDistinguishesSharedModel(t *testing.T) {
	anti := profileCandidate("anti", nil, "claude-opus-5-5")
	anti.Harness = core.HarnessKindAntigravity
	claude := profileCandidate("claude", nil, "claude-opus-5-5")
	claude.Harness = core.HarnessKindClaude
	backend := &fakeSelectionBackend{candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{anti, claude}}}
	for _, candidate := range []accounts.SubagentCandidate{anti, claude} {
		choice := core.SubagentChoice{Model: "claude-opus-5-5", Harness: &candidate.Harness}
		selected, err := resolveChoicesSelection(context.Background(), backend, []core.SubagentChoice{choice}, modelProfileCandidateSource{kind: candidateSourceSession}, nil)
		if err != nil {
			t.Fatal(err)
		}
		selected.Reservation.Release()
		if selected.ProfileID != candidate.ProfileID {
			t.Errorf("%s selected %s", candidate.Harness, selected.ProfileID)
		}
	}
}

func TestOrchestratorFiltersUnsupportedHarnessBeforeModelIdentity(t *testing.T) {
	unsupported := profileCandidate("kimi", nil, "deepseek-flash")
	unsupported.Harness = core.HarnessKindKimi
	dsh := profileCandidate("dsh", nil, "m:deepseek:v:thinking")
	dsh.Harness = core.HarnessKindDsh
	dsh.Choices.Models[0].Name = "deepseek-flash"
	backend := &fakeSelectionBackend{candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{unsupported, dsh}}}
	category := "orchestrator"
	selected, err := resolveChoicesSelection(context.Background(), backend, []core.SubagentChoice{{Model: "deepseek-flash"}}, modelProfileCandidateSource{kind: candidateSourceSession}, &category)
	if err != nil {
		t.Fatal(err)
	}
	selected.Reservation.Release()
	if selected.ProfileID != "dsh" {
		t.Fatalf("selected %q, want dsh", selected.ProfileID)
	}
}

type reviewerRetryHarnessBackend struct {
	*fakeSelectionBackend
	calls []core.SubagentChoice
}

func (b *reviewerRetryHarnessBackend) ReviewerCandidatesForModel(_ context.Context, _ CandidateHost, _ string, tried []string, choice *core.SubagentChoice) (accounts.SubagentCandidates, error) {
	if choice == nil {
		return accounts.SubagentCandidates{}, errors.New("missing reviewer choice")
	}
	b.calls = append(b.calls, *choice)
	if len(tried) == 0 {
		return accounts.SubagentCandidates{Offered: b.candidates.Offered[:2]}, nil
	}
	return accounts.SubagentCandidates{Offered: b.candidates.Offered[2:]}, nil
}

func (b *reviewerRetryHarnessBackend) ReviewerReadyCandidates(context.Context, CandidateHost, string, *core.HarnessKind) (accounts.SubagentCandidates, error) {
	return accounts.SubagentCandidates{}, nil
}

func TestReviewerRetryPreservesHarnessChoice(t *testing.T) {
	unrelated := profileCandidate("unrelated", nil, "fixed")
	unrelated.Harness = core.HarnessKindClaude
	first := profileCandidate("full-but-wrong-effort", nil, "fixed")
	first.Harness = core.HarnessKindAntigravity
	first.Choices.Efforts = effortChoices("low")
	second := profileCandidate("second", nil, "fixed")
	second.Harness = core.HarnessKindAntigravity
	backend := &reviewerRetryHarnessBackend{fakeSelectionBackend: &fakeSelectionBackend{candidates: accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{unrelated, first, second}}}}
	harness, high := core.HarnessKindAntigravity, "high"
	selected, err := ResolveReviewerChoiceProfileSelection(context.Background(), CandidateHost{}, backend, core.SubagentChoice{Model: "fixed", Harness: &harness, Effort: &high}, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	selected.Reservation.Release()
	if selected.ProfileID != "second" || len(backend.calls) != 2 {
		t.Fatalf("selected %s after %d calls", selected.ProfileID, len(backend.calls))
	}
	for _, choice := range backend.calls {
		if choice.Harness == nil || *choice.Harness != harness || choice.Effort == nil || *choice.Effort != high {
			t.Fatalf("lost choice: %+v", choice)
		}
	}
}

type recordingFilterBackend struct {
	*fakeSelectionBackend
	calls  int
	filter []core.HarnessKind
}

func (b *recordingFilterBackend) SessionProfileCandidates(_ context.Context, _ CandidateHost, filter SessionProfileFilter) (accounts.SubagentCandidates, error) {
	b.calls++
	b.filter = slices.Clone(filter.Harnesses)
	return b.candidates, nil
}

func (b *recordingFilterBackend) SubagentCandidates(_ context.Context, _ CandidateHost, harnesses []core.HarnessKind) (accounts.SubagentCandidates, error) {
	b.calls++
	b.filter = slices.Clone(harnesses)
	return b.candidates, nil
}

func TestSelectionDiscoveryHarnessFilter(t *testing.T) {
	codex, kimi := core.HarnessKindCodex, core.HarnessKindKimi
	for _, tc := range []struct {
		name     string
		source   candidateSourceKind
		choices  []core.SubagentChoice
		category string
		want     []core.HarnessKind
		calls    int
	}{
		{"session pinned", candidateSourceSession, []core.SubagentChoice{{Model: "luna", Harness: &codex}}, "primary", []core.HarnessKind{codex}, 1},
		{"child pinned", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna", Harness: &codex}}, "worker", []core.HarnessKind{codex}, 1},
		{"unconstrained union", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna", Harness: &codex}, {Model: "nova"}}, "worker", nil, 1},
		{"unqualified orchestrator", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna"}}, "orchestrator", delegationCapableHarnesses(), 1},
		{"unqualified supervisor", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna"}}, "supervisor", delegationCapableHarnesses(), 1},
		{"mixed kimi orchestrator", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna", Harness: &kimi}, {Model: "luna"}}, "orchestrator", delegationCapableHarnesses(), 1},
		{"mixed codex supervisor", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna", Harness: &codex}, {Model: "luna"}}, "supervisor", delegationCapableHarnesses(), 1},
		{"mixed kimi supervisor", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna", Harness: &kimi}, {Model: "luna"}}, "supervisor", delegationCapableHarnesses(), 1},
		{"mixed codex orchestrator", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna", Harness: &codex}, {Model: "luna"}}, "orchestrator", delegationCapableHarnesses(), 1},
		{"incapable supervisor", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna", Harness: &kimi}}, "supervisor", nil, 0},
		{"incapable orchestrator", candidateSourceSubagents, []core.SubagentChoice{{Model: "luna", Harness: &kimi}}, "orchestrator", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &recordingFilterBackend{fakeSelectionBackend: &fakeSelectionBackend{}}
			_, err := resolveChoicesSelection(t.Context(), backend, tc.choices, modelProfileCandidateSource{kind: tc.source}, &tc.category)
			if err == nil {
				t.Fatal("expected refusal from empty candidate set")
			}
			if backend.calls != tc.calls || !slices.Equal(backend.filter, tc.want) {
				t.Fatalf("discovery calls=%d filter=%v, want %d %v", backend.calls, backend.filter, tc.calls, tc.want)
			}
		})
	}
}

func TestResumeRequestRejectsHarness(t *testing.T) {
	if _, err := DecodeJSONBody[ResumeSessionRequest]([]byte(`{"harness":"codex"}`), true); err == nil {
		t.Fatal("resume accepted an unknown harness field")
	}
}

func TestCandidateLanguages(t *testing.T) {
	offered := []accounts.SubagentCandidate{profileCandidate("a", nil, "flash")}
	unavailable := []accounts.UnavailableProfile{{ProfileID: "b", Reason: l10n.Msg("its discovery returned nothing")}}
	failure := noProfileOffers("x", offered, unavailable, modelProfileCandidateSource{kind: candidateSourceSubagents}).failure()
	for lang, want := range map[string]string{
		"en": `no enabled profile offers model "x". Offered: a (flash). Could not check: b (its discovery returned nothing).`,
		"es": `ningún perfil habilitado ofrece el modelo "x". Ofrecidos: a (flash). No se pudo comprobar: b (la detección no devolvió nada).`,
		"fr": `aucun profil activé ne propose le modèle "x". Proposés : a (flash). Impossible de vérifier : b (la détection n'a rien renvoyé).`,
	} {
		if got := failure.wordedIn(l10n.For(l10n.Language(lang))).Message; got != want {
			t.Errorf("%s: %s", lang, got)
		}
	}
	const noEfforts = `model "flash" offers no effort choices; requested effort "high" is unavailable. `
	const noEffortsFR = `le modèle "flash" ne propose aucun choix d'effort ; l'effort demandé "high" n'est pas disponible. `
	for _, tc := range []struct {
		name            string
		efforts         []core.SessionConfigChoice
		discoveryErr    error
		english, french string
	}{
		{
			name: "mismatch", efforts: effortChoices("low", "medium"),
			english: `no enabled profile offers model "flash" with effort "high". a offers efforts: low, medium`,
			french:  `aucun profil activé ne propose le modèle "flash" avec effort "high". a propose les efforts suivants : low, medium`,
		},
		{
			name:    "none",
			english: noEfforts + "a offers efforts: none",
			french:  noEffortsFR + "a ne propose aucun effort",
		},
		{
			name: "discovery", discoveryErr: l10n.NewError("Settings"),
			english: noEfforts + `a: 503 Service Unavailable: could not read the efforts profile "a" offers for model "flash": Settings`,
			french:  noEffortsFR + `a : 503 Service Unavailable : impossible de lire les efforts que le profil "a" propose pour le modèle "flash" : Paramètres`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := profileCandidate("a", percentLeft(80), "flash")
			candidate.Choices.Efforts = tc.efforts
			backend := &fakeSelectionBackend{
				discoveryErr: tc.discoveryErr,
				candidates:   accounts.SubagentCandidates{Offered: []accounts.SubagentCandidate{candidate}, Unavailable: unavailable},
			}
			_, err := resolveModelProfileSelectionFrom(t.Context(), backend, backend.candidates, nil, "flash",
				effortRequirement{kind: effortRequirementExact, exact: "high"}, nil,
				modelProfileCandidateSource{kind: candidateSourceSubagents}, nil, nil)
			rejected := selectionFailure(t, err)
			for lang, want := range map[l10n.Language]string{
				"en": tc.english + "; b: its discovery returned nothing",
				"fr": tc.french + " ; b : la détection n'a rien renvoyé",
			} {
				if got := rejected.wordedIn(l10n.For(lang)).Message; got != want {
					t.Errorf("%s: got %q, want %q", lang, got, want)
				}
			}
		})
	}
}

// drawRefusalCandidates are profiles that a draw for "flash" refuses: out of
// quota, out of quota with paid credits it may not spend, and marked
// unhealthy for each fault.
func drawRefusalCandidates() (exhausted, creditsOnly []accounts.SubagentCandidate, unhealthy []accounts.SubagentCandidate) {
	credits := candidateOffering("c", 0, "flash")
	credits.Quota.PaidCredits = wiretypes.NewPaidCreditsLimited(5)
	marked := func(profileID string, fault accounts.ProfileFault) accounts.SubagentCandidate {
		candidate := candidateOffering(profileID, 70, "flash")
		candidate.Unhealthy = map[string]accounts.Unhealthy{"flash": {Fault: fault, Until: time.Unix(1_792_937_100, 0), Message: "last status: 429"}}
		return candidate
	}
	return []accounts.SubagentCandidate{candidateOffering("q", 0, "flash")},
		[]accounts.SubagentCandidate{credits},
		[]accounts.SubagentCandidate{
			marked("r", accounts.ProfileFaultRateLimited),
			marked("o", accounts.ProfileFaultQuotaExhausted),
			marked("f", accounts.ProfileFaultProviderError),
		}
}

// The refusals of the draws a request makes (a session that names a model, a
// sub-agent spawn) are worded for that request, with why each profile was
// refused, in every reader's language.
func TestDrawRefusalsAreWordedForTheRequest(t *testing.T) {
	exhausted, creditsOnly, unhealthy := drawRefusalCandidates()
	outOfQuota := append(slices.Clone(exhausted), creditsOnly...)
	var rendered strings.Builder
	for _, tc := range []struct {
		name       string
		candidates []accounts.SubagentCandidate
		spawn      bool
	}{
		{name: "session, out of quota", candidates: outOfQuota},
		{name: "session, unhealthy", candidates: unhealthy},
		{name: "spawn, out of quota", candidates: outOfQuota, spawn: true},
		{name: "spawn, unhealthy", candidates: unhealthy, spawn: true},
	} {
		candidates := &accounts.SubagentCandidates{Offered: tc.candidates}
		backend := &FakeBackend{
			sessionModelCandidates:  candidates,
			subagentModelCandidates: candidates,
			subagentConfiguration: &core.SubagentConfig{
				Straightforward: []core.SubagentChoice{{Model: "flash"}, {Model: "other"}},
			},
		}
		preferences := filepath.Join(t.TempDir(), "go.json")
		saveGlobalDefault(t, preferences, "codex-1", "podman")
		app, server := apiAppWithPreferences(t, backend, func(snapshot *ViewerSnapshot) {
			session := firstSession(snapshot)
			session.HarnessKind = "codex"
			session.Subagents = core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir}
		}, preferences)
		snapshot := server.snapshotTx.Borrow()
		target, body := "/api/v1/sessions", `{"bundle_id":"hel","model":"flash"}`
		if tc.spawn {
			target, body = fmt.Sprintf("/api/v1/sessions/%s/subagents", firstSession(&snapshot).ID), `{"task_name":"probe","instructions":"say ready"}`
		}
		for _, language := range []string{"en", "es", "fr", "pt-BR"} {
			headers := map[string]string{"Authorization": apiBearer["Authorization"], "Accept-Language": language}
			response := postJSON(app, target, headers, body)
			pretty, err := core.SerdeJSONPretty(jsonBody(t, response))
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&rendered, "== %s, Accept-Language: %s\nHTTP %d\n%s\n", tc.name, language, response.Code, pretty)
		}
		if !noAction(server.actions) {
			t.Fatalf("%s: a refused draw must not reach the controller", tc.name)
		}
	}
	core.AssertGolden(t, "testdata", "draw-refusals-per-request", rendered.String())
}

// The draws no request of this package makes (a provider's pool and a pinned
// reviewer, which the daemon resolves, and a pinned profile, which no caller
// passes yet) word their details in the reader's language too.
func TestDrawRefusalDetailsAreWordedPerReader(t *testing.T) {
	exhausted, creditsOnly, unhealthy := drawRefusalCandidates()
	kimi := candidateOfferingForHarness("k", 80, "flash", core.HarnessKindKimi)
	pool := func(candidates ...accounts.SubagentCandidate) error {
		matching := map[string]struct{}{}
		for _, candidate := range candidates {
			matching[candidate.ProfileID] = struct{}{}
		}
		backend := &fakeSelectionBackend{}
		_, err := drawSessionProfilePool(t.Context(), backend, accounts.SubagentCandidates{Offered: candidates}, matching, enabledPoolName, mjolnirPolicy())
		if refusal, ok := err.(poolRefusal); ok {
			return refusal.failure
		}
		return err
	}
	pinnedProfile := func() error {
		candidates := accounts.SubagentCandidates{Offered: exhausted}
		_, err := resolveModelProfileSelectionFrom(t.Context(), &fakeSelectionBackend{candidates: candidates}, candidates, ptr("z"), "flash",
			effortRequirement{kind: effortRequirementDefault}, nil, modelProfileCandidateSource{kind: candidateSourceSession}, nil, nil)
		return err
	}
	pinnedReviewer := func(discovery error) error {
		_, err := ResolvePinnedReviewerModelProfileSelection(t.Context(), &fakeSelectionBackend{discoveryErr: discovery}, "a", core.HarnessKindCodex, "flash", nil)
		return err
	}
	const until = "2026-10-25 14:05:00 UTC"
	for _, tc := range []struct {
		name    string
		err     error
		english string
		// worded is the refusal in each language other than English.
		worded map[l10n.Language]string
	}{
		{
			name:    "pool ineligible",
			err:     pool(append(append([]accounts.SubagentCandidate{kimi}, exhausted...), creditsOnly...)...),
			english: `every enabled profile is ineligible: profile k (Kimi Code) does not support Mjolnir sub-agent delegation; profile q is out of subscription quota for model "flash"; profile c is out of subscription quota for model "flash"; enabling "Load balancing may consume credits" on the profile would let it use its paid credits`,
			worded: map[l10n.Language]string{
				"es":    `todos los perfiles activados son inelegibles: el perfil k (Kimi Code) no admite la delegación a subagentes de Mjolnir; el perfil q se ha quedado sin cuota de suscripción para el modelo "flash"; el perfil c se ha quedado sin cuota de suscripción para el modelo "flash"; activar "El balanceo de carga puede consumir créditos" en el perfil le permitiría usar sus créditos de pago`,
				"fr":    `tous les profils activés sont inéligibles : le profil k (Kimi Code) ne prend pas en charge la délégation aux sous-agents Mjolnir ; le profil q a épuisé son quota d'abonnement pour le modèle "flash" ; le profil c a épuisé son quota d'abonnement pour le modèle "flash" ; activer "L'équilibrage de charge peut consommer des crédits" sur le profil lui permettrait d'utiliser ses crédits payants`,
				"pt-BR": `todos os perfis ativados são inelegíveis: o perfil k (Kimi Code) não oferece suporte à delegação para subagentes do Mjolnir; o perfil q está sem cota de assinatura para o modelo "flash"; o perfil c está sem cota de assinatura para o modelo "flash"; ativar "O balanceamento de carga pode consumir créditos" no perfil permitiria que ele usasse os créditos pagos dele`,
			},
		},
		{
			name:    "pool unhealthy",
			err:     pool(unhealthy...),
			english: "every eligible enabled profile is marked unhealthy: profile r is rate-limited until " + until + " (last status: 429); profile o is out of quota until " + until + " (last status: 429); profile f is failing at the provider until " + until + " (last status: 429)",
			worded: map[l10n.Language]string{
				"fr": "tous les profils activés éligibles sont marqués comme défaillants : le profil r est limité en débit jusqu'au " + until + " (last status: 429) ; le profil o a épuisé son quota jusqu'au " + until + " (last status: 429) ; le profil f échoue chez le fournisseur jusqu'au " + until + " (last status: 429)",
			},
		},
		{
			name:    "pinned profile not offered",
			err:     pinnedProfile(),
			english: `profile "z" is not available for a new session`,
			worded: map[l10n.Language]string{
				"es":    `el perfil "z" no está disponible para una sesión nueva`,
				"fr":    `le profil "z" n'est pas disponible pour une nouvelle session`,
				"pt-BR": `o perfil "z" não está disponível para uma nova sessão`,
			},
		},
		{
			name:    "pinned reviewer refusal",
			err:     pinnedReviewer(core.RefusalPreconditionf("Settings")),
			english: `review profile "a" is unavailable: Settings`,
			worded:  map[l10n.Language]string{"fr": `le profil de relecture "a" est indisponible : Paramètres`},
		},
		{
			name:    "pinned reviewer worded error",
			err:     pinnedReviewer(l10n.NewError("Settings")),
			english: `review profile "a" is unavailable: Settings`,
			worded:  map[l10n.Language]string{"fr": `le profil de relecture "a" est indisponible : Paramètres`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := selectionFailure(t, tc.err)
			if failure.Message != tc.english {
				t.Errorf("English:\n got %q\nwant %q", failure.Message, tc.english)
			}
			for lang, want := range tc.worded {
				if got := failure.wordedIn(l10n.For(lang)).Message; got != want {
					t.Errorf("%s:\n got %q\nwant %q", lang, got, want)
				}
			}
		})
	}
}
