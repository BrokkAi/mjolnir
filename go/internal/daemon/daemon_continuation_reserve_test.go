package daemon

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/review"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func continuationReserveCandidates(kind core.HarnessKind, model string, specs map[string]accounts.CandidateQuota) (*core.Config, []accounts.SubagentCandidate) {
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"source": core.NewHarnessProfile(kind, "/home/source")}
	var candidates []accounts.SubagentCandidate
	for id, quota := range specs {
		config.Profiles[id] = core.NewHarnessProfile(kind, "/home/"+id)
		candidates = append(candidates, accounts.SubagentCandidate{ProfileID: id, Harness: kind, Choices: core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: 1}, Quota: quota})
	}
	return &config, candidates
}

func continuationReserveSubscription(now int64, pct uint8, reset int64) accounts.CandidateQuota {
	price := uint32(200)
	duration := int64(7 * 86400)
	return accounts.CandidateQuota{Kind: accounts.CandidateQuotaSubscription, MonthlyPriceUsd: &price, RefreshedAtEpochSeconds: uint64(now), Windows: []wiretypes.QuotaWindow{{Label: "Week", RemainingPercent: &pct, DurationSeconds: &duration, ResetsAtEpochSeconds: &reset}}}
}

func continuationReserveOrder(t *testing.T, config *core.Config, candidates []accounts.SubagentCandidate, kind core.HarnessKind, model string, telemetry *accounts.QuotaTelemetrySnapshot, placement accounts.Placement, category string, session *string) ([]string, uint8) {
	t.Helper()
	ordered := wrapDestinations(eligibleDestinations(config, "source", kind, model, candidates, 1_000_000), model)
	decision, err := accounts.DrawScheduledCandidatesWithDecision(&ordered, &accounts.SchedulingContext{Placement: placement, Category: &category, Telemetry: telemetry, PowerRanking: accounts.PowerRankingSnapshotBaseline(), NowSeconds: 1_000_000, SessionID: session})
	if err != nil {
		t.Fatal(err)
	}
	if decision == nil {
		t.Fatal("a destination is drawable")
	}
	ids := make([]string, 0, len(ordered))
	for _, c := range ordered {
		ids = append(ids, c.candidate.ProfileID)
	}
	return ids, decision.ChosenTier
}

func TestQuotaMovePrefersUnreservedPeersAndKeepsReservedPeersDrawable(t *testing.T) {
	const now = int64(1_000_000)
	const model = "gpt-6.1-terra"
	pool := func(profile string) accounts.PoolIdentity { return accounts.NewPoolIdentity("profile:"+profile, nil) }
	a, b := pool("destination-a"), pool("destination-b")
	group := accounts.NewProtectedGroupKey(a, b)
	planFor := func(bReserved float64) *accounts.QuotaTelemetrySnapshot {
		plan := accounts.CrossRoleReservePlan{ProfileToPool: map[accounts.ProfilePoolKey]accounts.PoolIdentity{}, RoleMembership: map[string]accounts.RoleReserveMembership{"subtle": accounts.RoleReserveFlexible, "straightforward": accounts.RoleReserveProtected(group)}, Pools: map[accounts.PoolIdentity]accounts.PoolReserveAllocation{}}
		for _, spec := range []struct {
			id   string
			pool accounts.PoolIdentity
			pct  float64
		}{{"destination-a", a, 100}, {"destination-b", b, bReserved}} {
			plan.ProfileToPool[accounts.NewProfilePoolKey(spec.id, nil)] = spec.pool
			allocation := accounts.PoolReserveAllocation{TotalReservedPct: spec.pct}
			allocation.ByGroupPct.Insert(group, spec.pct)
			plan.Pools[spec.pool] = allocation
		}
		return &accounts.QuotaTelemetrySnapshot{WeeklyReserves: &plan}
	}
	candidates := func() (*core.Config, []accounts.SubagentCandidate) {
		q := continuationReserveSubscription(now, 100, now+6*86400)
		return continuationReserveCandidates(core.HarnessKindCodex, model, map[string]accounts.CandidateQuota{"destination-a": q, "destination-b": q})
	}
	config, cs := candidates()
	ids, _ := continuationReserveOrder(t, config, cs, core.HarnessKindCodex, model, planFor(0), accounts.PlacementChild, "subtle", nil)
	if !slices.Equal(ids, []string{"destination-b", "destination-a"}) {
		t.Fatalf("order = %v", ids)
	}
	config, cs = candidates()
	ids, _ = continuationReserveOrder(t, config, cs, core.HarnessKindCodex, model, planFor(100), accounts.PlacementChild, "subtle", nil)
	if len(ids) != 2 {
		t.Fatalf("reserved-only order = %v", ids)
	}
}

func TestQuotaMoveUsesAPinnedSessionsOwnReserve(t *testing.T) {
	const now = int64(1_000_000)
	const model = "gemini-4-neon"
	pinned := accounts.NewPoolIdentity("profile:gemini-pinned", nil)
	primary := accounts.NewPoolIdentity("profile:codex", nil)
	group := accounts.NewProtectedGroupKey(pinned)
	allocation := accounts.PoolReserveAllocation{TotalReservedPct: 100}
	allocation.ByGroupPct.Insert(group, 100)
	plan := accounts.CrossRoleReservePlan{RoleMembership: map[string]accounts.RoleReserveMembership{"orchestrator": accounts.RoleReserveProtected(accounts.NewProtectedGroupKey(primary))}, PinnedSessionMembership: map[string]accounts.RoleReserveMembership{"pinned-gemini": accounts.RoleReserveProtected(group)}, ProfileToPool: map[accounts.ProfilePoolKey]accounts.PoolIdentity{accounts.NewProfilePoolKey("gemini-pinned", nil): pinned}, Pools: map[accounts.PoolIdentity]accounts.PoolReserveAllocation{pinned: allocation}}
	telemetry := &accounts.QuotaTelemetrySnapshot{WeeklyReserves: &plan}
	candidates := func() (*core.Config, []accounts.SubagentCandidate) {
		return continuationReserveCandidates(core.HarnessKindAntigravity, model, map[string]accounts.CandidateQuota{"gemini-pinned": continuationReserveSubscription(now, 80, now+5*86400), "gemini-paid": {Kind: accounts.CandidateQuotaUsagePriced}})
	}
	config, cs := candidates()
	session := "pinned-gemini"
	ids, tier := continuationReserveOrder(t, config, cs, core.HarnessKindAntigravity, model, telemetry, accounts.PlacementOrchestrator, "orchestrator", &session)
	if !slices.Equal(ids, []string{"gemini-pinned", "gemini-paid"}) || tier != 0 {
		t.Fatalf("pinned order = %v, tier %d", ids, tier)
	}
	// Another session meets the pinned session's reserve: the pool is
	// demoted to the last subscription tier, yet with quota left it still
	// ranks before paid use.
	config, cs = candidates()
	ids, tier = continuationReserveOrder(t, config, cs, core.HarnessKindAntigravity, model, telemetry, accounts.PlacementOrchestrator, "orchestrator", nil)
	if !slices.Equal(ids, []string{"gemini-pinned", "gemini-paid"}) || tier != 4 {
		t.Fatalf("ordinary order = %v, tier %d", ids, tier)
	}
}

func TestQuotaMoveReviewerChoiceLegacyInference(t *testing.T) {
	h := core.HarnessKindClaude
	candidates := []accounts.SubagentCandidate{{Harness: h, Choices: core.ProfileConfig{Models: []core.SessionConfigChoice{{Value: "opus", Name: "Claude Opus 5.5"}}}}}
	pinned := core.SubagentChoice{Harness: &h, Model: "Claude Opus 5.5"}
	if got := inferQuotaMoveReviewerChoice([]core.SubagentChoice{pinned}, h, "opus", nil, candidates); got == nil || got.Model != pinned.Model {
		t.Fatalf("unambiguous = %+v", got)
	}
	flexible := core.SubagentChoice{Model: "opus"}
	if got := inferQuotaMoveReviewerChoice([]core.SubagentChoice{pinned, flexible}, h, "opus", nil, candidates); got != nil {
		t.Fatalf("ambiguous = %+v", got)
	}
}

func TestQuotaMoveReviewRegistrationRecoversRequestedChoice(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	parent := runtimeTestSession("quota-parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	h := core.HarnessKindClaude
	protected := core.SubagentChoice{Harness: &h, Model: "Claude Opus 5.5"}
	flexible := core.SubagentChoice{Model: "opus"}
	id := "child"
	driver, _ := review.TurnReviewDriverStart(core.TurnReviewSeed{Task: "review", UserMessages: []core.UserMessage{}, Declined: []core.ReviewOverride{}}, "review-id", 2)
	driver.DeltaCaptured([]core.RepoDelta{{Root: t.TempDir(), CurrentTree: "new", Patch: "+change", ChangedLines: 1}})
	state := core.TurnReviewState{OpenReviews: []core.OpenReview{{ActiveGroup: &core.ActiveReviewGroup{Driver: driver.Snapshot(), Reviewers: []core.ResolvedReviewSettings{{RequestedChoice: &flexible}, {RequestedChoice: &protected}}, Registrations: []core.ReviewerRegistration{{Role: "reviewer-1", RequestKey: "first"}, {Role: core.BriefWriterRole, RequestKey: "brief"}, {Role: "reviewer-2", RequestKey: "second", ChildSessionID: &id}}}}}}
	if err := store.SaveTurnReviewState(parent.ID, &state); err != nil {
		t.Fatal(err)
	}
	settings, brief := quotaMoveReviewSettings(t.Context(), id, &core.SubagentRecord{ParentSessionID: parent.ID})
	if brief || settings == nil || settings.RequestedChoice == nil || settings.RequestedChoice.Harness == nil || settings.RequestedChoice.Model != protected.Model {
		t.Fatalf("settings=%+v brief=%v", settings, brief)
	}
	pool := accounts.NewPoolIdentity("profile:destination", nil)
	group := accounts.NewProtectedGroupKey(pool)
	allocation := accounts.PoolReserveAllocation{TotalReservedPct: 100}
	allocation.ByGroupPct.Insert(group, 100)
	reservePlan := accounts.CrossRoleReservePlan{
		ReviewerLegMembership: map[accounts.ReviewerLegKey]accounts.RoleReserveMembership{accounts.NewReviewerLegKey(&protected): accounts.RoleReserveProtected(group), accounts.NewReviewerLegKey(&flexible): accounts.RoleReserveFlexible},
		ProfileToPool:         map[accounts.ProfilePoolKey]accounts.PoolIdentity{accounts.NewProfilePoolKey("destination", nil): pool},
		Pools:                 map[accounts.PoolIdentity]accounts.PoolReserveAllocation{pool: allocation},
	}
	telemetry := &accounts.QuotaTelemetrySnapshot{WeeklyReserves: &reservePlan}
	checkTier := func(choice *core.SubagentChoice, want uint8) {
		t.Helper()
		config, candidates := continuationReserveCandidates(h, "claude-opus-5-5", map[string]accounts.CandidateQuota{"destination": continuationReserveSubscription(1_000_000, 50, 1_000_000+86400)})
		wrapped := wrapDestinations(eligibleDestinations(config, "source", h, "claude-opus-5-5", candidates, 1_000_000), "claude-opus-5-5")
		category := "reviewer"
		decision, err := accounts.DrawScheduledCandidatesWithDecision(&wrapped, &accounts.SchedulingContext{Placement: accounts.PlacementChild, Category: &category, ReviewerChoice: choice, Telemetry: telemetry, PowerRanking: accounts.PowerRankingSnapshotBaseline(), NowSeconds: 1_000_000})
		if err != nil || decision == nil || decision.ChosenTier != want {
			t.Fatalf("choice=%+v decision=%+v err=%v want tier %d", choice, decision, err, want)
		}
	}
	checkTier(settings.RequestedChoice, 0)
	flexibleSettings, _ := quotaMoveReviewSettings(t.Context(), "other", &core.SubagentRecord{ParentSessionID: parent.ID, RequestKey: "first"})
	if flexibleSettings == nil {
		t.Fatal("flexible reviewer missing")
	}
	checkTier(flexibleSettings.RequestedChoice, 4)
	// Old groups recover the leg only when the model/harness match is unique.
	advertised := []accounts.SubagentCandidate{{Harness: h, Choices: core.ProfileConfig{Models: []core.SessionConfigChoice{{Value: "opus", Name: "Claude Opus 5.5"}}}}}
	checkTier(inferQuotaMoveReviewerChoice([]core.SubagentChoice{protected}, h, "opus", nil, advertised), 0)
	checkTier(inferQuotaMoveReviewerChoice([]core.SubagentChoice{protected, flexible}, h, "opus", nil, advertised), 4)
	high := "high"
	flexibleHigh := core.SubagentChoice{Model: "opus", Effort: &high}
	if got := inferQuotaMoveReviewerChoice([]core.SubagentChoice{protected, flexibleHigh}, h, "opus", nil, advertised); got != nil {
		t.Fatalf("unknown effort must stay ambiguous when explicit-effort leg also matches: %+v", got)
	}
	_, brief = quotaMoveReviewSettings(t.Context(), "other", &core.SubagentRecord{ParentSessionID: parent.ID, RequestKey: "brief"})
	if !brief {
		t.Fatal("brief writer registration not recognized")
	}
}
