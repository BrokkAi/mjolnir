package daemon

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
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
