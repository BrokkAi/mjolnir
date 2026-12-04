// Port of the tests in mj-accounts/src/profile_scheduler.rs.

package accounts

import (
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func schedulerCandidate(quota CandidateQuota, mayConsumeCredits bool) SubagentCandidate {
	return SubagentCandidate{
		ProfileID:         "p",
		Harness:           core.HarnessKindCodex,
		Choices:           core.ProfileConfig{ObservedAt: 1},
		Quota:             quota,
		MayConsumeCredits: mayConsumeCredits,
		Unhealthy:         map[string]Unhealthy{},
	}
}

func schedulerU8(value uint8) *uint8 { return &value }

func schedulerI64(value int64) *int64 { return &value }

func schedulerU32(value uint32) *uint32 { return &value }

func schedulerSubscription(remaining uint8, credits *client.PaidCredits) CandidateQuota {
	return CandidateQuota{
		Kind:        CandidateQuotaSubscription,
		Windows:     []client.QuotaWindow{{Label: "Week", RemainingPercent: schedulerU8(remaining)}},
		PaidCredits: credits,
	}
}

func TestLoadBalancingExcludesSubscriptionsWithoutQuotaUnlessCreditsAreAllowed(t *testing.T) {
	ask := func(quota CandidateQuota, option bool) *Ineligible {
		candidate := schedulerCandidate(quota, option)
		ineligible, ok := Ineligibility(&candidate, "m", 0)
		if !ok {
			return nil
		}
		return &ineligible
	}
	is := func(got *Ineligible, want Ineligible) bool { return got != nil && *got == want }
	credits := client.NewPaidCreditsLimited(5.0)
	if credits == nil {
		t.Fatal("finite credits")
	}
	for _, option := range []bool{false, true} {
		if got := ask(schedulerSubscription(0, nil), option); !is(got, IneligibleOutOfQuota) {
			t.Fatalf("exhausted, option %v: %v", option, got)
		}
		if got := ask(schedulerSubscription(50, nil), option); got != nil {
			t.Fatalf("half full, option %v: %v", option, *got)
		}
		if got := ask(CandidateQuota{Kind: CandidateQuotaUsagePriced}, option); got != nil {
			t.Fatalf("usage priced, option %v: %v", option, *got)
		}
		if got := ask(CandidateQuota{Kind: CandidateQuotaUnknown}, option); got != nil {
			t.Fatalf("unknown, option %v: %v", option, *got)
		}
	}
	if got := ask(schedulerSubscription(0, credits), false); !is(got, IneligibleCreditsNotAllowed) {
		t.Fatalf("credits not allowed: %v", got)
	}
	if got := ask(schedulerSubscription(0, credits), true); got != nil {
		t.Fatalf("credits allowed: %v", *got)
	}
}

func schedulerClaudeWindow(remaining uint8, resetsAt *int64, failure *string) client.ProfileQuota {
	return client.ProfileQuota{
		ProfileID:       "claude",
		Harness:         core.HarnessKindClaude,
		MonthlyPriceUsd: schedulerU32(200),
		Windows: []client.QuotaWindow{{
			Label:                "5-hour",
			RemainingPercent:     schedulerU8(remaining),
			DurationSeconds:      schedulerI64(5 * 60 * 60),
			ResetsAtEpochSeconds: resetsAt,
		}},
		Error:                   failure,
		RefreshedAtEpochSeconds: 1,
	}
}

func schedulerPublication(report, lastGood *client.ProfileQuota) *QuotaReportPublication {
	return &QuotaReportPublication{CacheIdentity: "claude-account", Report: report, LastGood: lastGood}
}

func schedulerText(value string) *string { return &value }

// A non-429 failure after a 0% Claude reading must stay exhausted.
// Treating the failure as unknown would schedule it ahead of paid and API.
func TestFailedProbeAfterExhaustedReadingStaysExhausted(t *testing.T) {
	now := int64(1_000_000)
	lastGood := schedulerClaudeWindow(0, schedulerI64(now+3_600), nil)
	failed := lastGood
	failed.Windows = nil
	failed.Error = schedulerText("connection reset by peer")
	failed.RefreshedAtEpochSeconds = 2
	quota := CandidateQuotaFromPublication(schedulerPublication(&failed, &lastGood), core.HarnessKindClaude, now)
	if quota.Kind != CandidateQuotaSubscription {
		t.Fatalf("%+v", quota)
	}
	candidate := schedulerCandidate(quota, false)
	candidate.Harness = core.HarnessKindClaude
	if got, ok := Ineligibility(&candidate, "claude-opus-5-5", now); !ok || got != IneligibleOutOfQuota {
		t.Fatalf("%v %v", got, ok)
	}
}

// Once the stale 0% window's reset has passed, it no longer blocks.
func TestExpiredLastGoodWindowStopsBlocking(t *testing.T) {
	resetAt := int64(1_000_000)
	lastGood := schedulerClaudeWindow(0, schedulerI64(resetAt), nil)
	failed := lastGood
	failed.Windows = nil
	failed.Error = schedulerText("timed out")
	quota := CandidateQuotaFromPublication(schedulerPublication(&failed, &lastGood), core.HarnessKindClaude, resetAt)
	if quota.Kind != CandidateQuotaSubscription {
		t.Fatal("an expired window is still the last good reading, scored as reset")
	}
	candidate := schedulerCandidate(quota, false)
	candidate.Harness = core.HarnessKindClaude
	if got, ok := Ineligibility(&candidate, "claude-opus-5-5", resetAt); ok {
		t.Fatalf("%v", got)
	}
}

// Usage-priced harnesses stay on the API tier when the probe never landed.
func TestUsagePricedHarnessWithoutAReportIsNotUnknown(t *testing.T) {
	if got := CandidateQuotaFromPublication(nil, core.HarnessKindDsh, 0); got.Kind != CandidateQuotaUsagePriced {
		t.Fatalf("%+v", got)
	}
	failed := schedulerClaudeWindow(0, nil, schedulerText("dns failure"))
	failed.Harness = core.HarnessKindDsh
	failed.ProfileID = "deepseek"
	failed.Windows = nil
	if got := CandidateQuotaFromPublication(schedulerPublication(&failed, nil), core.HarnessKindDsh, 0); got.Kind != CandidateQuotaUsagePriced {
		t.Fatalf("%+v", got)
	}
	claudeFailed := schedulerClaudeWindow(0, nil, schedulerText("dns failure"))
	claudeFailed.Windows = nil
	if got := CandidateQuotaFromPublication(schedulerPublication(&claudeFailed, nil), core.HarnessKindClaude, 0); got.Kind != CandidateQuotaUnknown {
		t.Fatalf("%+v", got)
	}
}

// Paid credits with no windows are still a last-good subscription reading.
func TestPaidCreditsWithoutWindowsStaySchedulable(t *testing.T) {
	lastGood := schedulerClaudeWindow(0, nil, nil)
	lastGood.Windows = nil
	lastGood.PaidCredits = client.NewPaidCreditsLimited(5.0)
	failed := lastGood
	failed.PaidCredits = nil
	failed.Error = schedulerText("connection reset by peer")
	quota := CandidateQuotaFromPublication(schedulerPublication(&failed, &lastGood), core.HarnessKindClaude, 0)
	if quota.Kind != CandidateQuotaSubscription || quota.PaidCredits == nil || len(quota.Windows) != 0 {
		t.Fatalf("%+v", quota)
	}
}

func TestUndatedExhaustedLastGoodExpiresAfterWindowDuration(t *testing.T) {
	lastGood := schedulerClaudeWindow(0, nil, nil)
	lastGood.Windows[0].DurationSeconds = schedulerI64(5 * 3600)
	lastGood.RefreshedAtEpochSeconds = 1_000
	failed := lastGood
	failed.Windows = nil
	failed.Error = schedulerText("connection reset by peer")
	record := schedulerPublication(&failed, &lastGood)
	// Still within the 5-hour window duration: keep the exhausted reading.
	if before := CandidateQuotaFromPublication(record, core.HarnessKindClaude, 1_000+5*3600-1); before.Kind != CandidateQuotaSubscription {
		t.Fatalf("%+v", before)
	}
	// Once the window duration elapses, undated last_good expires to
	// Unknown.
	if after := CandidateQuotaFromPublication(record, core.HarnessKindClaude, 1_000+5*3600); after.Kind != CandidateQuotaUnknown {
		t.Fatalf("%+v", after)
	}
}

func scheduledSub(profileID string, harness core.HarnessKind, model string, effort *string, monthlyPriceUsd *uint32, windows []client.QuotaWindow, paidCredits *client.PaidCredits, mayConsumeCredits bool) *ScheduledCandidate {
	return &ScheduledCandidate{
		ProfileID: profileID,
		Harness:   harness,
		Model:     model,
		Effort:    effort,
		Quota: CandidateQuota{
			Kind:                    CandidateQuotaSubscription,
			MonthlyPriceUsd:         monthlyPriceUsd,
			Windows:                 windows,
			PaidCredits:             paidCredits,
			RefreshedAtEpochSeconds: 1_000_000,
		},
		MayConsumeCredits: mayConsumeCredits,
		CacheIdentity:     schedulerText(fmt.Sprintf("id-%s", profileID)),
	}
}

func weekWindow(remaining uint8, resetsAt int64) client.QuotaWindow {
	return client.QuotaWindow{
		Label:                "Week",
		RemainingPercent:     schedulerU8(remaining),
		DurationSeconds:      schedulerI64(7 * 86_400),
		ResetsAtEpochSeconds: schedulerI64(resetsAt),
	}
}

func scheduledIDs(candidates []*ScheduledCandidate) []string {
	ids := []string{}
	for _, candidate := range candidates {
		ids = append(ids, candidate.ProfileID)
	}
	return ids
}

// schedulerScore finds a profile's scored pool.
func schedulerScore(t *testing.T, scores []scoredPool[*ScheduledCandidate], profileID string) scoredPool[*ScheduledCandidate] {
	t.Helper()
	for _, score := range scores {
		if score.item.ProfileID == profileID {
			return score
		}
	}
	t.Fatalf("no scored pool for %s", profileID)
	return scoredPool[*ScheduledCandidate]{}
}

// schedulerLookup is the baseline ranking's lookup of a candidate, which
// must exist.
func schedulerLookup(t *testing.T, ranking *PowerRankingSnapshot, candidate *ScheduledCandidate) *PowerRankingLookup {
	t.Helper()
	lookup := ranking.Lookup(candidate.Model, candidate.Effort, candidate.Harness)
	if lookup == nil {
		t.Fatalf("no ranking for %s", candidate.Model)
	}
	return lookup
}

// schedulerValue unwraps a value that must be present.
func schedulerValue(t *testing.T, value *float64) float64 {
	t.Helper()
	if value == nil {
		t.Fatal("missing value")
	}
	return *value
}

// schedulerCloneCandidates is Rust's Vec::clone of the candidates.
func schedulerCloneCandidates(candidates []*ScheduledCandidate) []*ScheduledCandidate {
	cloned := make([]*ScheduledCandidate, len(candidates))
	for index, candidate := range candidates {
		copied := *candidate
		copied.Quota.Windows = slices.Clone(candidate.Quota.Windows)
		cloned[index] = &copied
	}
	return cloned
}

func TestPreferredProfilesRankWithinTiersAndShareWeightedDraws(t *testing.T) {
	now := int64(1_000_000)
	telemetryStore := NewQuotaTelemetryStore()
	telemetryStore.ReplacePreferredProfiles(map[string]struct{}{"pin": {}})
	if telemetryStore.SetPreferredProfile("pin", true) {
		t.Fatal("pinning a pinned profile changes nothing")
	}
	if !telemetryStore.SetPreferredProfile("second", true) {
		t.Fatal("pinning a new profile changes the set")
	}
	if !telemetryStore.IsPreferred("second") {
		t.Fatal("second is pinned")
	}
	if !reflect.DeepEqual(telemetryStore.PreferredProfiles(), telemetryStore.Snapshot().PreferredProfiles) {
		t.Fatal("the snapshot publishes the store's preferences")
	}
	if !telemetryStore.SetPreferredProfile("second", false) {
		t.Fatal("unpinning a pinned profile changes the set")
	}
	telemetry := telemetryStore.Snapshot()
	candidateOf := func(id string, price uint32, short, weekly uint8) *ScheduledCandidate {
		return scheduledSub(id, core.HarnessKindCodex, "gpt-6.1-terra", nil, schedulerU32(price),
			[]client.QuotaWindow{
				schedulerClaudeWindow(short, schedulerI64(now+3600), nil).Windows[0],
				weekWindow(weekly, now+6*86_400),
			}, nil, false)
	}
	pinned := candidateOf("pin", 20, 100, 100)
	peer := candidateOf("peer", 200, 100, 100)
	category := "subtle"
	context := func(telemetry *QuotaTelemetrySnapshot) *SchedulingContext {
		return &SchedulingContext{
			Placement:    PlacementChild,
			Category:     &category,
			Telemetry:    telemetry,
			PowerRanking: PowerRankingSnapshotBaseline(),
			NowSeconds:   1_000_000,
		}
	}
	scores := prepareScoredPools([]*ScheduledCandidate{cloneScheduled(peer), cloneScheduled(pinned)}, context(&telemetry))
	if scores[0].item.ProfileID != "pin" || scores[0].tier != 0 || !(scores[0].weight < scores[1].weight) {
		t.Fatalf("%+v", scores)
	}
	drawn := []*ScheduledCandidate{cloneScheduled(peer), cloneScheduled(pinned)}
	OrderScheduledCandidatesByDraw(&drawn, []float64{0.00001, 1.0}, context(&telemetry))
	if drawn[0].ProfileID != "pin" {
		t.Fatalf("%v", scheduledIDs(drawn))
	}

	// A pin cannot bypass either reserve floor or exhaustion.
	for _, entry := range []struct {
		short, weekly uint8
		expected      *uint8
	}{
		{1, 100, schedulerU8(4)},
		{100, 1, schedulerU8(4)},
		{0, 100, nil},
		{100, 0, nil},
	} {
		bad := candidateOf("pin", 20, entry.short, entry.weekly)
		scores := prepareScoredPools([]*ScheduledCandidate{cloneScheduled(bad), cloneScheduled(peer)}, context(&telemetry))
		var tier *uint8
		for _, score := range scores {
			if score.item.ProfileID == "pin" {
				found := score.tier
				tier = &found
				break
			}
		}
		if !reflect.DeepEqual(tier, entry.expected) {
			t.Fatalf("short %d weekly %d: tier %v, want %v", entry.short, entry.weekly, tier, entry.expected)
		}
		drawn := []*ScheduledCandidate{bad, cloneScheduled(peer)}
		OrderScheduledCandidatesByDraw(&drawn, []float64{0.5, 0.5}, context(&telemetry))
		if drawn[0].ProfileID != "peer" {
			t.Fatalf("%v", scheduledIDs(drawn))
		}
	}
	// Measured short-window burn makes the pin runway-unsafe.
	telemetry.Windows[WindowKey{ProfileID: "pin", CacheIdentity: "id-pin", WindowKind: WindowKindShort5h}] =
		WindowTelemetry{Trailing60mPctPerHour: 1000.0}
	drawn = []*ScheduledCandidate{cloneScheduled(pinned), cloneScheduled(peer)}
	scores = prepareScoredPools(schedulerCloneCandidates(drawn), context(&telemetry))
	if tier := schedulerScore(t, scores, "pin").tier; tier != 3 {
		t.Fatalf("tier %d", tier)
	}
	OrderScheduledCandidatesByDraw(&drawn, []float64{0.5, 0.5}, context(&telemetry))
	if drawn[0].ProfileID != "peer" {
		t.Fatalf("%v", scheduledIDs(drawn))
	}
	clear(telemetry.Windows)
	telemetry.PreferredProfiles["second"] = struct{}{}
	second := candidateOf("second", 200, 100, 100)
	scores = prepareScoredPools([]*ScheduledCandidate{cloneScheduled(peer), cloneScheduled(pinned), cloneScheduled(second)}, context(&telemetry))
	if !scores[0].isPreferred || !scores[1].isPreferred || scores[2].isPreferred {
		t.Fatalf("%+v", scores)
	}
	// Equal uniforms preserve weight ordering; opposing uniforms let the
	// lighter pin win.
	for _, entry := range []struct {
		units  []float64
		winner string
	}{{[]float64{0.5, 0.5, 1.0}, "second"}, {[]float64{0.00001, 1.0, 1.0}, "pin"}} {
		drawn := []*ScheduledCandidate{cloneScheduled(peer), cloneScheduled(pinned), cloneScheduled(second)}
		OrderScheduledCandidatesByDraw(&drawn, entry.units, context(&telemetry))
		if drawn[0].ProfileID != entry.winner {
			t.Fatalf("%v", scheduledIDs(drawn))
		}
		if _, preferred := telemetry.PreferredProfiles[drawn[1].ProfileID]; !preferred {
			t.Fatalf("%v", scheduledIDs(drawn))
		}
	}
}

func TestPreferredBypassesWeeklyPacingAndCrossRoleReserve(t *testing.T) {
	now := int64(1_000_000)
	pool := reservePoolID("acct:pin", nil)
	group := reserveGroupOf(pool)
	telemetry := reserveSnapshot(
		[]reserveRoleEntry{{"subtle", RoleReserveFlexible}},
		nil,
		[]reserveProfilePool{{"pin", nil, pool}},
		[]reservePoolAllocation{{pool, reserveAllocationOf(50.0, group)}},
	)
	ranking := PowerRankingSnapshotBaseline()
	candidate := scheduledSub("pin", core.HarnessKindCodex, "gpt-6.1-terra", nil, schedulerU32(200),
		[]client.QuotaWindow{
			schedulerClaudeWindow(100, schedulerI64(now+3600), nil).Windows[0],
			weekWindow(51, now+6*86_400),
		}, nil, false)
	category := "subtle"
	score := func(telemetry *QuotaTelemetrySnapshot) scoredPool[*ScheduledCandidate] {
		return prepareScoredPools([]*ScheduledCandidate{cloneScheduled(candidate)}, &SchedulingContext{
			Placement:    PlacementChild,
			Category:     &category,
			Telemetry:    telemetry,
			PowerRanking: ranking,
			NowSeconds:   now,
		})[0]
	}
	if tier := score(telemetry).tier; tier != 4 {
		t.Fatalf("tier %d", tier)
	}
	telemetry.PreferredProfiles = map[string]struct{}{"pin": {}}
	if tier := score(telemetry).tier; tier != 0 {
		t.Fatalf("tier %d", tier)
	}
	if score(telemetry).crossRoleReserved {
		t.Fatal("a pin is not cross-role reserved")
	}
	// Isolate ordinary weekly runway failure from the cross-role reserve.
	telemetry.WeeklyReserves = &CrossRoleReservePlan{}
	telemetry.Windows = map[WindowKey]WindowTelemetry{
		{ProfileID: "pin", CacheIdentity: "id-pin", WindowKind: WindowKindLong}: {Trailing60mPctPerHour: 1000.0},
	}
	if tier := score(telemetry).tier; tier != 0 {
		t.Fatalf("tier %d", tier)
	}
	clear(telemetry.PreferredProfiles)
	if tier := score(telemetry).tier; tier != 4 {
		t.Fatalf("tier %d", tier)
	}
}

func TestPreferredGoogleAccountAndAliasOverrideLatchedProfile(t *testing.T) {
	now := int64(1_000_000)
	scope := schedulerText("gemini,!argon")
	pool := reservePoolID("shared", scope)
	telemetry := reserveSnapshot(nil, nil,
		[]reserveProfilePool{{"alias", scope, pool}, {"pin", scope, pool}},
		nil,
	)
	telemetry.ActiveGoogleProfile = schedulerText("latched")
	telemetry.PreferredProfiles = map[string]struct{}{"pin": {}}
	var candidates []*ScheduledCandidate
	for _, id := range []string{"latched", "alias", "pin"} {
		candidates = append(candidates, scheduledSub(id, core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(80, now+6*86_400, scope)}, nil, false))
	}
	category := "subtle"
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     &category,
		Telemetry:    telemetry,
		PowerRanking: PowerRankingSnapshotBaseline(),
		NowSeconds:   now,
	}
	OrderScheduledCandidatesByDraw(&candidates, []float64{0.5, 0.5, 0.5}, &ctx)
	if candidates[0].ProfileID != "pin" {
		t.Fatalf("%v", scheduledIDs(candidates))
	}

	// A tier-1 (unknown quota) or tier-3 (5h-unsafe) preferred Google
	// account must not displace a healthy tier-0 Google account.
	healthy := scheduledSub("healthy", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
		[]client.QuotaWindow{scopedWeekWindow(80, now+6*86_400, scope)}, nil, false)
	unknownPin := cloneScheduled(healthy)
	unknownPin.ProfileID = "pin"
	unknownPin.Quota = CandidateQuota{Kind: CandidateQuotaUnknown}
	drawn := []*ScheduledCandidate{cloneScheduled(healthy), unknownPin}
	OrderScheduledCandidatesByDraw(&drawn, []float64{0.5, 0.5}, &ctx)
	if drawn[0].ProfileID != "healthy" {
		t.Fatalf("%v", scheduledIDs(drawn))
	}

	fiveHourUnsafePin := scheduledSub("pin", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
		[]client.QuotaWindow{
			scopedWeekWindow(80, now+6*86_400, scope),
			shortWindow(5, now+3_600),
		}, nil, false)
	velocityTelemetry := *telemetry
	velocityTelemetry.ActiveGoogleProfile = schedulerText("healthy")
	velocityTelemetry.Windows = maps.Clone(telemetry.Windows)
	if velocityTelemetry.Windows == nil {
		velocityTelemetry.Windows = map[WindowKey]WindowTelemetry{}
	}
	secondToLast := now - 600
	velocityTelemetry.Windows[WindowKey{ProfileID: "pin", CacheIdentity: "id-pin", WindowKind: WindowKindShort5h}] = WindowTelemetry{
		Trailing60mPctPerHour: 10.0,
		HasTrailingInterval:   true,
		SecondToLastCleanTs:   &secondToLast,
	}
	velocityCtx := ctx
	velocityCtx.Telemetry = &velocityTelemetry
	drawn = []*ScheduledCandidate{healthy, fiveHourUnsafePin}
	OrderScheduledCandidatesByDraw(&drawn, []float64{0.5, 0.5}, &velocityCtx)
	if drawn[0].ProfileID != "healthy" {
		t.Fatalf("%v", scheduledIDs(drawn))
	}
}

func TestPrimaryWeeklyFloorRespectsResetAndAntigravityPool(t *testing.T) {
	now := int64(1_000_000)
	report := schedulerClaudeWindow(0, schedulerI64(now+3600), nil)
	if PrimaryWeeklyAtFloor(&report, now) {
		t.Fatal("a five-hour window is no weekly floor")
	}
	for _, entry := range []struct {
		remaining uint8
		reset     *int64
		expected  bool
	}{
		{0, schedulerI64(now + 1), true},
		{1, nil, true},
		{2, nil, false},
		{1, schedulerI64(now), false},
	} {
		report.Windows = []client.QuotaWindow{weekWindow(entry.remaining, now+1)}
		report.Windows[0].ResetsAtEpochSeconds = entry.reset
		if got := PrimaryWeeklyAtFloor(&report, now); got != entry.expected {
			t.Fatalf("remaining %d reset %v: %v", entry.remaining, entry.reset, got)
		}
	}
	report.Harness = core.HarnessKindAntigravity
	// Multi-pool Antigravity report stays above floor while another
	// configured weekly pool still has quota.
	report.Windows = []client.QuotaWindow{
		scopedWeekWindow(90, now+1, schedulerText("claude,gpt")),
		scopedWeekWindow(1, now+1, schedulerText("gemini,!argon")),
	}
	if PrimaryWeeklyAtFloor(&report, now) {
		t.Fatal("the Claude/GPT pool still has quota")
	}
	// Expires once every configured weekly pool is at the floor.
	report.Windows[0].RemainingPercent = schedulerU8(1)
	if !PrimaryWeeklyAtFloor(&report, now) {
		t.Fatal("every pool is at its floor")
	}
	// A Claude/GPT-only surfaced report expires on its own pool alone.
	report.Windows = report.Windows[:1]
	if !PrimaryWeeklyAtFloor(&report, now) {
		t.Fatal("the Claude/GPT pool is at its floor")
	}
	report.Windows[0].RemainingPercent = schedulerU8(2)
	if PrimaryWeeklyAtFloor(&report, now) {
		t.Fatal("the Claude/GPT pool is above its floor")
	}
}

func TestColdStartPreservesRelativeWeightsAndCentersReservationsOnCategoryDefault(t *testing.T) {
	now := int64(1_000_000)
	ranking := PowerRankingSnapshotBaseline()
	telemetry := QuotaTelemetrySnapshot{}
	var candidates []*ScheduledCandidate
	for _, c := range []struct {
		id, model, effort string
		price             uint32
	}{
		{"cheap", "gpt-6.2-sol", "medium", 100},
		{"pricey", "gpt-6-astra", "medium", 200},
	} {
		candidates = append(candidates, scheduledSub(c.id, core.HarnessKindCodex, c.model, schedulerText(c.effort), schedulerU32(c.price), []client.QuotaWindow{weekWindow(100, now)}, nil, false))
	}
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("subtle"),
		Telemetry:    &telemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	defaultUsd := telemetry.CategoryStatsFor("subtle").MeanAPIUsd
	sol := schedulerLookup(t, ranking, candidates[0])
	astra := schedulerLookup(t, ranking, candidates[1])
	solBudget := schedulerValue(t, sol.WeeklyBudgetUsd) / 2.0
	astraBudget := schedulerValue(t, astra.WeeklyBudgetUsd)
	masterRatio := schedulerValue(t, sol.TasksPer200Sub) / (float64(2.0 * schedulerValue(t, astra.TasksPer200Sub)))
	scores := prepareScoredPools(schedulerCloneCandidates(candidates), &ctx)
	weight := func(id string) float64 { return schedulerScore(t, scores, id).weight }
	if !(math.Abs(weight("cheap")/weight("pricey")-masterRatio) < 1e-6) {
		t.Fatalf("weight ratio %v, master %v", weight("cheap")/weight("pricey"), masterRatio)
	}
	cheapUsd := solBudget / weight("cheap")
	priceyUsd := astraBudget / weight("pricey")
	if !(cheapUsd < defaultUsd && defaultUsd < priceyUsd) {
		t.Fatalf("cheap %v, default %v, pricey %v", cheapUsd, defaultUsd, priceyUsd)
	}
	if !(math.Abs(math.Sqrt(float64(cheapUsd*priceyUsd))-defaultUsd) < 1e-6) {
		t.Fatalf("geometric mean %v, default %v", math.Sqrt(float64(cheapUsd*priceyUsd)), defaultUsd)
	}
	single := prepareScoredPools(schedulerCloneCandidates(candidates[:1]), &ctx)
	if !(math.Abs(solBudget/single[0].weight-defaultUsd) < 1e-6) {
		t.Fatalf("single estimate %v, default %v", solBudget/single[0].weight, defaultUsd)
	}

	// With one prior placement and enough 5h headroom for two category
	// defaults, only the cheaper cell fits when both models are offered.
	telemetry.Windows = map[WindowKey]WindowTelemetry{}
	telemetry.RecentPlacements = map[string][]RecentPlacement{}
	for index, budget := range []float64{solBudget, astraBudget} {
		candidate := candidates[index]
		candidate.Quota.Windows = schedulerClaudeWindow(11, schedulerI64(now+3600), nil).Windows
		ratio := float64(10.05*budget) / (float64(200.0 * defaultUsd))
		telemetry.Windows[NewWindowKey(candidate.ProfileID, *candidate.CacheIdentity, WindowKindShort5h, nil)] = WindowTelemetry{
			FiveHourToWeeklyRatio: &ratio,
		}
		telemetry.RecentPlacements[candidate.ProfileID] = []RecentPlacement{{
			Category:              "subtle",
			Model:                 schedulerText(candidate.Model),
			Effort:                cloneOptionalString(candidate.Effort),
			CreatedAtEpochSeconds: now,
		}}
	}
	scores = prepareScoredPools(schedulerCloneCandidates(candidates), &ctx)
	if scores[0].item.ProfileID != "cheap" || scores[0].tier != 0 {
		t.Fatalf("first = (%s, %d)", scores[0].item.ProfileID, scores[0].tier)
	}
	if scores[1].item.ProfileID != "pricey" || scores[1].tier != 3 {
		t.Fatalf("second = (%s, %d)", scores[1].item.ProfileID, scores[1].tier)
	}
	if tier := prepareScoredPools(schedulerCloneCandidates(candidates[:1]), &ctx)[0].tier; tier != 3 {
		t.Fatalf("cheap alone: tier %d", tier)
	}
}

func TestCalibrationWeightsCheapAndExpensiveSamplesEqually(t *testing.T) {
	cheap := store.CellCostObservation{TotalAPIUsd: 45.6, SampleCount: 100}
	expensive := store.CellCostObservation{TotalAPIUsd: 97.0, SampleCount: 2}
	scale := calibratedPriorScale(1.0, []priorCell{{bench: 0.456, observation: &cheap}, {bench: 24.25, observation: &expensive}})
	if !(math.Abs(scale-104.0/102.0) < 1e-10) {
		t.Fatalf("scale = %v", scale)
	}
}

func TestLearnedCellCostUnifiesCapacityAndReservationsAndIsolatesCrossCategoryScale(t *testing.T) {
	now := int64(1_000_000)
	ranking := PowerRankingSnapshotBaseline()
	telemetry := QuotaTelemetrySnapshot{
		Windows:          map[WindowKey]WindowTelemetry{},
		RecentPlacements: map[string][]RecentPlacement{},
		CellCosts:        map[store.CellCostKey]store.CellCostObservation{},
	}
	var candidates []*ScheduledCandidate
	for _, c := range []struct {
		id      string
		harness core.HarnessKind
		model   string
		effort  string
	}{
		{"sol", core.HarnessKindCodex, "gpt-6.2-sol", "medium"},
		{"kimi", core.HarnessKindKimi, "kimi-code/k3", "high"},
	} {
		candidates = append(candidates, scheduledSub(c.id, c.harness, c.model, schedulerText(c.effort), schedulerU32(200), []client.QuotaWindow{weekWindow(100, now)}, nil, false))
	}
	for _, c := range []struct {
		category  string
		candidate *ScheduledCandidate
		mean      float64
		count     int
	}{
		{"subtle", candidates[0], 1.41, 100},
		{"subtle", candidates[1], 16.0, 100},
		{"straightforward", candidates[0], 0.20, 3},
	} {
		telemetry.CellCosts[store.NewCellCostKey(c.category, c.candidate.Model, c.candidate.Effort)] = store.CellCostObservation{
			TotalAPIUsd: float64(c.mean * float64(c.count)),
			SampleCount: c.count,
		}
	}
	benchmarks := make([]float64, len(candidates))
	for index, candidate := range candidates {
		benchmarks[index] = schedulerValue(t, benchmarkTaskUsd(schedulerLookup(t, ranking, candidate)))
	}
	scale := (1.41/benchmarks[0] + 16.0/benchmarks[1]) / 2.0
	expected := []float64{
		(float64(float64(3.0*scale)*benchmarks[0]) + 141.0) / 103.0,
		(float64(float64(3.0*scale)*benchmarks[1]) + 1600.0) / 103.0,
	}
	score := func(candidates []*ScheduledCandidate, powerRanking *PowerRankingSnapshot) []scoredPool[*ScheduledCandidate] {
		return prepareScoredPools(schedulerCloneCandidates(candidates), &SchedulingContext{
			Placement:    PlacementChild,
			Category:     schedulerText("subtle"),
			Telemetry:    &telemetry,
			PowerRanking: powerRanking,
			NowSeconds:   now,
		})
	}
	scores := score(candidates, ranking)
	for index, candidate := range candidates {
		weight := schedulerScore(t, scores, candidate.ProfileID).weight
		want := schedulerValue(t, schedulerLookup(t, ranking, candidate).WeeklyBudgetUsd) / expected[index]
		if !(math.Abs(weight-want) < 1e-6) {
			t.Fatalf("%s: weight %v, want %v", candidate.ProfileID, weight, want)
		}
	}

	// Exercise subscriptions with a ranked task count and no weekly USD
	// budget. Both observed cells move away from their calibrated priors.
	rankingWithoutBudgets := *ranking
	rankingWithoutBudgets.Entries = slices.Clone(ranking.Entries)
	for index := range rankingWithoutBudgets.Entries {
		rankingWithoutBudgets.Entries[index].WeeklyBudgetUsd = nil
	}
	fallbackScores := score(candidates, &rankingWithoutBudgets)
	fallbackLookups := make([]*PowerRankingLookup, len(candidates))
	apiBenchmarks := make([]float64, len(candidates))
	for index, candidate := range candidates {
		fallbackLookups[index] = schedulerLookup(t, &rankingWithoutBudgets, candidate)
		apiBenchmarks[index] = 200.0 / schedulerValue(t, fallbackLookups[index].TasksPer200API)
	}
	fallbackScale := (1.41/apiBenchmarks[0] + 16.0/apiBenchmarks[1]) / 2.0
	for index, observedMean := range []float64{1.41, 16.0} {
		prior := float64(fallbackScale * apiBenchmarks[index])
		estimate := (float64(3.0*prior) + float64(100.0*observedMean)) / 103.0
		coldWeekly := schedulerValue(t, fallbackLookups[index].TasksPer200Sub) / (float64(fallbackScale * weeksPerMonth))
		weight := schedulerScore(t, fallbackScores, candidates[index].ProfileID).weight
		if !(math.Abs(weight/coldWeekly-prior/estimate) < 1e-6) {
			t.Fatalf("%s: weight / cold %v, prior / estimate %v", candidates[index].ProfileID, weight/coldWeekly, prior/estimate)
		}
		if (weight > coldWeekly) != (index == 0) {
			t.Fatalf("%s: weight %v, cold weekly %v", candidates[index].ProfileID, weight, coldWeekly)
		}
	}

	for _, candidate := range candidates {
		candidate.Quota.Windows = schedulerClaudeWindow(11, schedulerI64(now+3600), nil).Windows
	}
	windowKey := func(candidate *ScheduledCandidate) WindowKey {
		return NewWindowKey(candidate.ProfileID, *candidate.CacheIdentity, WindowKindShort5h, nil)
	}
	kimiBudget := schedulerValue(t, schedulerLookup(t, ranking, candidates[1]).WeeklyBudgetUsd)
	kimiWindow := windowKey(candidates[1])
	for _, c := range []struct {
		headroomUsd  float64
		placement    bool
		expectedTier uint8
	}{
		{float64(0.99 * expected[1]), false, 3},
		{float64(1.01 * expected[1]), false, 0},
		{float64(1.99 * expected[1]), true, 3},
		{float64(2.01 * expected[1]), true, 0},
	} {
		ratio := float64(0.10*kimiBudget) / c.headroomUsd
		telemetry.Windows[kimiWindow] = WindowTelemetry{FiveHourToWeeklyRatio: &ratio}
		if c.placement {
			telemetry.RecentPlacements["kimi"] = []RecentPlacement{{
				Category:              "subtle",
				Model:                 schedulerText(candidates[1].Model),
				Effort:                cloneOptionalString(candidates[1].Effort),
				CreatedAtEpochSeconds: now,
			}}
		} else {
			telemetry.RecentPlacements["kimi"] = []RecentPlacement{}
		}
		if tier := schedulerScore(t, score(candidates, ranking), "kimi").tier; tier != c.expectedTier {
			t.Fatalf("headroom %v, placement %v: tier %d, want %d", c.headroomUsd, c.placement, tier, c.expectedTier)
		}
	}

	telemetry.RecentPlacements["sol"] = []RecentPlacement{{
		Category:              "straightforward",
		Model:                 schedulerText(candidates[0].Model),
		Effort:                cloneOptionalString(candidates[0].Effort),
		CreatedAtEpochSeconds: now,
	}}
	crossCategoryUsd := (0.12 + 0.20) / 2.0
	solBudget := schedulerValue(t, schedulerLookup(t, ranking, candidates[0]).WeeklyBudgetUsd)
	for _, c := range []struct {
		headroomUsd  float64
		expectedTier uint8
	}{
		{expected[0] + crossCategoryUsd - 0.01, 3},
		{expected[0] + crossCategoryUsd + 0.01, 0},
	} {
		ratio := float64(0.10*solBudget) / c.headroomUsd
		telemetry.Windows[windowKey(candidates[0])] = WindowTelemetry{FiveHourToWeeklyRatio: &ratio}
		if tier := schedulerScore(t, score(candidates, ranking), "sol").tier; tier != c.expectedTier {
			t.Fatalf("headroom %v: tier %d, want %d", c.headroomUsd, tier, c.expectedTier)
		}
	}
}

func TestPoolFirstDrawInvarianceDeduplicatesModelsSharingOnePool(t *testing.T) {
	now := int64(1_000_000)
	reset := now + 3*86_400
	telemetry := QuotaTelemetrySnapshot{}
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("straightforward"),
		Telemetry:    &telemetry,
		PowerRanking: PowerRankingSnapshotBaseline(),
		NowSeconds:   now,
	}
	candidates := []*ScheduledCandidate{
		scheduledSub("codex1", core.HarnessKindCodex, "gpt-6.1-sol", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{weekWindow(80, reset)}, nil, false),
		scheduledSub("codex1", core.HarnessKindCodex, "gpt-6.1-luna", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{weekWindow(80, reset)}, nil, false),
		scheduledSub("codex1", core.HarnessKindCodex, "gpt-5.4", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{weekWindow(80, reset)}, nil, false),
		scheduledSub("claude1", core.HarnessKindClaude, "claude-opus-5-5", schedulerText("xhigh"), schedulerU32(200), []client.QuotaWindow{weekWindow(80, reset)}, nil, false),
	}
	RankScheduledCandidates(&candidates, &ctx)
	// Three Codex models share one unscoped pool on `codex1`, so only 2
	// pools survive.
	ids := scheduledIDs(candidates)
	if len(ids) != 2 || !slices.Contains(ids, "codex1") || !slices.Contains(ids, "claude1") {
		t.Fatalf("%v", ids)
	}
}

func TestBurstPlacementsOnStaleReadingTripRunwayGateAndDivertToPeer(t *testing.T) {
	now := int64(1_000_000)
	reset := now + 3*86_400
	telemetry := QuotaTelemetrySnapshot{
		Windows:          map[WindowKey]WindowTelemetry{},
		RecentPlacements: map[string][]RecentPlacement{},
		CategoryStats:    map[string]CategoryBurnStats{},
	}
	// `codex-hot` has a stale reading (second_to_last_clean_ts = now - 600)
	// and 30 burst `subtle` placements since then.
	telemetry.Windows[NewWindowKey("codex-hot", "id-codex-hot", WindowKindLong, nil)] = WindowTelemetry{
		Trailing60mPctPerHour: 1.0,
		HasTrailingInterval:   true,
		SecondToLastCleanTs:   schedulerI64(now - 600),
	}
	burst := []RecentPlacement{}
	for i := int64(0); i < 30; i++ {
		burst = append(burst, RecentPlacement{Category: "subtle", Model: nil, Effort: nil, CreatedAtEpochSeconds: now - 500 + i})
	}
	telemetry.RecentPlacements["codex-hot"] = burst

	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("subtle"),
		Telemetry:    &telemetry,
		PowerRanking: PowerRankingSnapshotBaseline(),
		NowSeconds:   now,
	}
	candidates := []*ScheduledCandidate{
		// 10% remaining is enough without reservations, but 30 * subtle
		// (~11.7%) trips the gate.
		scheduledSub("codex-hot", core.HarnessKindCodex, "gpt-6.1-sol", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{weekWindow(10, reset)}, nil, false),
		scheduledSub("codex-cool", core.HarnessKindCodex, "gpt-6.1-sol", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{weekWindow(10, reset)}, nil, false),
	}
	RankScheduledCandidates(&candidates, &ctx)
	if candidates[0].ProfileID != "codex-cool" || candidates[1].ProfileID != "codex-hot" {
		t.Fatalf("%v", scheduledIDs(candidates))
	}
}

func TestElapsedResetExcludesPriorPlacementsAndRetainsBurstAcrossStaleWindow(t *testing.T) {
	now := int64(1_000_000)
	reset := now - 300
	window := weekWindow(0, reset)
	window.Label = "5h"
	window.DurationSeconds = schedulerI64(5 * 3600)
	eval := evaluateApplyingWindows([]client.QuotaWindow{window}, "gpt-6.1-sol", now)
	if eval[0].cycleStart == nil || *eval[0].cycleStart != reset {
		t.Fatalf("cycle start = %v", eval[0].cycleStart)
	}
	if !(math.Abs(eval[0].tLeftHours-(5.0-300.0/3600.0)) < 1e-9) {
		t.Fatalf("t_left_hours = %v", eval[0].tLeftHours)
	}
	ranking := PowerRankingSnapshotBaseline()
	ratio := 1.0
	telemetry := QuotaTelemetrySnapshot{
		Windows: map[WindowKey]WindowTelemetry{
			NewWindowKey("codex", "id-codex", WindowKindShort5h, nil): {
				FiveHourToWeeklyRatio: &ratio,
				SecondToLastCleanTs:   schedulerI64(reset - 100),
			},
		},
		RecentPlacements: map[string][]RecentPlacement{},
	}
	placement := func(ts int64) RecentPlacement {
		return RecentPlacement{Category: "subtle", CreatedAtEpochSeconds: ts}
	}
	placements := func(ts int64) []RecentPlacement {
		burst := make([]RecentPlacement, 500)
		for index := range burst {
			burst[index] = placement(ts)
		}
		return burst
	}
	telemetry.RecentPlacements["codex"] = placements(reset - 1)
	candidate := scheduledSub("codex", core.HarnessKindCodex, "gpt-6.1-sol", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{window}, nil, false)
	tier := func(candidate *ScheduledCandidate, telemetry *QuotaTelemetrySnapshot) uint8 {
		return prepareScoredPools(schedulerCloneCandidates([]*ScheduledCandidate{candidate}), &SchedulingContext{
			Placement:    PlacementChild,
			Category:     schedulerText("subtle"),
			Telemetry:    telemetry,
			PowerRanking: ranking,
			NowSeconds:   now,
		})[0].tier
	}
	if got := tier(candidate, &telemetry); got != 0 {
		t.Fatalf("tier before the reset-second burst = %d", got)
	}
	telemetry.RecentPlacements["codex"] = append(telemetry.RecentPlacements["codex"], placements(reset)...)
	if got := tier(candidate, &telemetry); got != 3 {
		t.Fatalf("tier after the reset-second burst = %d", got)
	}
	paid := schedulerCloneCandidates([]*ScheduledCandidate{candidate})[0]
	paid.ProfileID = "paid"
	paid.Quota = CandidateQuota{Kind: CandidateQuotaUsagePriced}
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("subtle"),
		Telemetry:    &telemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	candidates := schedulerCloneCandidates([]*ScheduledCandidate{candidate, paid})
	decision := OrderScheduledCandidatesByDrawWithDecision(&candidates, []float64{0.1, 1.0}, &ctx)
	if decision == nil {
		t.Fatal("no decision")
	}
	if candidates[0].ProfileID != "paid" {
		t.Fatalf("%v", scheduledIDs(candidates))
	}
	if decision.BindingWindow == nil || *decision.BindingWindow != WindowKindShort5h {
		t.Fatalf("binding window = %v", decision.BindingWindow)
	}

	// When probes fail for longer than one full 5h window, never
	// extrapolate an unobserved reset that would discard placements made
	// shortly before the invented boundary.
	staleReset := now - 5*3600 - 300
	staleWindow := weekWindow(0, staleReset)
	staleWindow.Label = "5h"
	staleWindow.DurationSeconds = schedulerI64(5 * 3600)
	staleEval := evaluateApplyingWindows([]client.QuotaWindow{staleWindow}, "gpt-6.1-sol", now)
	if staleEval[0].cycleStart == nil || *staleEval[0].cycleStart != staleReset {
		t.Fatalf("stale cycle start = %v", staleEval[0].cycleStart)
	}
	if !(math.Abs(staleEval[0].tLeftHours-5.0) < 1e-9) {
		t.Fatalf("stale t_left_hours = %v", staleEval[0].tLeftHours)
	}
	staleTelemetry := QuotaTelemetrySnapshot{
		Windows: map[WindowKey]WindowTelemetry{
			NewWindowKey("codex", "id-codex", WindowKindShort5h, nil): {
				FiveHourToWeeklyRatio: &ratio,
				SecondToLastCleanTs:   nil,
			},
		},
		// Placed 10m ago (before an extrapolated staleReset + 5h = now -
		// 300).
		RecentPlacements: map[string][]RecentPlacement{"codex": placements(now - 600)},
	}
	staleCandidate := scheduledSub("codex", core.HarnessKindCodex, "gpt-6.1-sol", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{staleWindow}, nil, false)
	if got := tier(staleCandidate, &staleTelemetry); got != 3 {
		t.Fatalf("stale tier = %d", got)
	}
}

func TestPaidSpillReportsFailing5hWindowInsteadOfLowerSafeWeeklyWindow(t *testing.T) {
	now := int64(1_000_000)
	ranking := PowerRankingSnapshotBaseline()
	telemetry := QuotaTelemetrySnapshot{
		Windows: map[WindowKey]WindowTelemetry{
			NewWindowKey("sub", "id-sub", WindowKindShort5h, nil): {Trailing60mPctPerHour: 120.0},
		},
	}
	fiveHour := client.QuotaWindow{
		Label:                "5h",
		RemainingPercent:     schedulerU8(60),
		ResetsAtEpochSeconds: schedulerI64(now + 4*3600),
		DurationSeconds:      schedulerI64(5 * 3600),
	}
	weekly := weekWindow(20, now+5*86_400)
	sub := scheduledSub("sub", core.HarnessKindCodex, "gpt-6.1-sol", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{fiveHour, weekly}, nil, false)
	paid := schedulerCloneCandidates([]*ScheduledCandidate{sub})[0]
	paid.ProfileID = "dsf"
	paid.Quota = CandidateQuota{Kind: CandidateQuotaUsagePriced}
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("subtle"),
		Telemetry:    &telemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	candidates := []*ScheduledCandidate{sub, paid}
	decision := OrderScheduledCandidatesByDrawWithDecision(&candidates, []float64{0.5, 0.5}, &ctx)
	if decision == nil {
		t.Fatal("no decision")
	}
	if decision.ChosenProfile != "dsf" {
		t.Fatalf("chosen = %s", decision.ChosenProfile)
	}
	if decision.BindingProfile == nil || *decision.BindingProfile != "sub" {
		t.Fatalf("binding profile = %v", decision.BindingProfile)
	}
	if decision.BindingWindow == nil || *decision.BindingWindow != WindowKindShort5h {
		t.Fatalf("binding window = %v", decision.BindingWindow)
	}
	if decision.BindingRemainingPct == nil || *decision.BindingRemainingPct != 60.0 {
		t.Fatalf("binding remaining = %v", decision.BindingRemainingPct)
	}
}

func TestPaidAndAPITiersOrderByTasksPer200AndCreditBalance(t *testing.T) {
	now := int64(1_000_000)
	float := func(value float64) *float64 { return &value }
	ranking := PowerRankingSnapshot{
		SchemaVersion: 1,
		Entries: []PowerRankingEntry{
			{
				Config:          "cheap/high",
				Model:           "cheap-model",
				Effort:          schedulerText("high"),
				TasksPer200Sub:  float(100.0),
				TasksPer200API:  float(200.0 / 0.12),
				PlanUsdPerMonth: float(200.0),
				Basis:           "test",
			},
			{
				Config:          "expensive/high",
				Model:           "expensive-model",
				Effort:          schedulerText("high"),
				TasksPer200Sub:  float(20.0),
				TasksPer200API:  float(200.0 / 15.0),
				PlanUsdPerMonth: float(200.0),
				Basis:           "test",
			},
		},
	}
	telemetry := QuotaTelemetrySnapshot{}
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("straightforward"),
		Telemetry:    &telemetry,
		PowerRanking: &ranking,
		NowSeconds:   now,
	}
	candidates := []*ScheduledCandidate{
		{
			ProfileID: "api-expensive",
			Harness:   core.HarnessKindDsh,
			Model:     "expensive-model",
			Effort:    schedulerText("high"),
			Quota:     CandidateQuota{Kind: CandidateQuotaUsagePriced},
		},
		{
			ProfileID: "api-cheap",
			Harness:   core.HarnessKindDsh,
			Model:     "cheap-model",
			Effort:    schedulerText("high"),
			Quota:     CandidateQuota{Kind: CandidateQuotaUsagePriced},
		},
		scheduledSub("paid-small", core.HarnessKindClaude, "expensive-model", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{weekWindow(0, now+3600)}, client.NewPaidCreditsLimited(5.0), true),
		scheduledSub("paid-large", core.HarnessKindClaude, "cheap-model", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{weekWindow(0, now+3600)}, client.NewPaidCreditsLimited(50.0), true),
	}
	for _, units := range [][]float64{
		{schedulerMinPositive, 1.0, 1.0, 1.0},
		{1.0, 1.0, schedulerMinPositive, 1.0},
		{1.0, 1.0, 1.0, 1.0},
	} {
		drawn := schedulerCloneCandidates(candidates)
		OrderScheduledCandidatesByDraw(&drawn, units, &ctx)
		ids := scheduledIDs(drawn)
		cheap, small := slices.Index(ids, "api-cheap"), slices.Index(ids, "paid-small")
		if cheap < 0 || small < 0 || cheap >= small {
			t.Fatalf("units %v: %v", units, ids)
		}
	}
	RankScheduledCandidates(&candidates, &ctx)
	if ids := scheduledIDs(candidates); !slices.Equal(ids, []string{"paid-large", "api-cheap", "paid-small", "api-expensive"}) {
		t.Fatalf("%v", ids)
	}
	unknown := schedulerCloneCandidates(candidates[:1])[0]
	unknown.ProfileID = "unknown"
	unknown.Quota = CandidateQuota{Kind: CandidateQuotaUnknown}
	candidates = append(candidates, unknown)
	OrderScheduledCandidatesByDraw(&candidates, []float64{1.0, 1.0, 1.0, 1.0, 1.0}, &ctx)
	if candidates[0].ProfileID != "unknown" {
		t.Fatalf("%v", scheduledIDs(candidates))
	}

	// The same paid profile offering two models where live cost
	// observations reverse benchmark throughput must keep the empirically
	// cheaper model.
	learnedTelemetry := QuotaTelemetrySnapshot{
		CellCosts: map[store.CellCostKey]store.CellCostObservation{
			{Category: "subtle", Model: "cheap-model", Effort: "high", HasEffort: true}:     {TotalAPIUsd: 500.0 * 2.0, SampleCount: 500},
			{Category: "subtle", Model: "expensive-model", Effort: "high", HasEffort: true}: {TotalAPIUsd: 500.0 * 0.05, SampleCount: 500},
		},
	}
	learnedCtx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("subtle"),
		Telemetry:    &learnedTelemetry,
		PowerRanking: &ranking,
		NowSeconds:   now,
	}
	paidEntry := func(model string) *ScheduledCandidate {
		return &ScheduledCandidate{
			ProfileID: "dsh",
			Harness:   core.HarnessKindDsh,
			Model:     model,
			Effort:    schedulerText("high"),
			Quota:     CandidateQuota{Kind: CandidateQuotaUsagePriced},
		}
	}
	sameProfile := []*ScheduledCandidate{paidEntry("cheap-model"), paidEntry("expensive-model")}
	OrderScheduledCandidatesByDraw(&sameProfile, []float64{0.5, 0.5}, &learnedCtx)
	if len(sameProfile) != 1 || sameProfile[0].Model != "expensive-model" {
		t.Fatalf("same paid profile = %+v", sameProfile)
	}
}

func TestOrchestratorPlacementExcludesHarnessesWithoutDelegationTools(t *testing.T) {
	now := int64(1_700_000_000)
	telemetry := QuotaTelemetrySnapshot{}
	ctx := SchedulingContext{
		Placement:    PlacementOrchestrator,
		Category:     schedulerText("orchestrator"),
		Telemetry:    &telemetry,
		PowerRanking: PowerRankingSnapshotBaseline(),
		NowSeconds:   now,
	}
	candidates := []*ScheduledCandidate{
		scheduledSub("kimi-1", core.HarnessKindKimi, "k2", nil, nil, []client.QuotaWindow{weekWindow(90, now+3600)}, nil, false),
		scheduledSub("grok-1", core.HarnessKindGrok, "grok-4", nil, nil, []client.QuotaWindow{weekWindow(90, now+3600)}, nil, false),
		scheduledSub("muse-1", core.HarnessKindMuse, "muse", nil, nil, []client.QuotaWindow{weekWindow(90, now+3600)}, nil, false),
		scheduledSub("codex-1", core.HarnessKindCodex, "gpt-5.4", schedulerText("high"), schedulerU32(200), []client.QuotaWindow{weekWindow(80, now+3600)}, nil, false),
	}
	RankScheduledCandidates(&candidates, &ctx)
	if ids := scheduledIDs(candidates); !slices.Equal(ids, []string{"codex-1"}) {
		t.Fatalf("%v", ids)
	}
}

func scopedWeekWindow(remaining uint8, resetsAt int64, scope *string) client.QuotaWindow {
	window := weekWindow(remaining, resetsAt)
	window.ModelScope = scope
	return window
}

func shortWindow(remaining uint8, resetsAt int64) client.QuotaWindow {
	return client.QuotaWindow{
		Label:                "5h",
		RemainingPercent:     schedulerU8(remaining),
		DurationSeconds:      schedulerI64(5 * 3600),
		ResetsAtEpochSeconds: schedulerI64(resetsAt),
	}
}

func reservePoolID(account string, scope *string) PoolIdentity {
	return NewPoolIdentity(account, scope)
}

func reserveGroupOf(pools ...PoolIdentity) ProtectedGroupKey {
	return NewProtectedGroupKey(pools...)
}

func reserveAllocationOf(totalReservedPct float64, group ProtectedGroupKey) PoolReserveAllocation {
	allocation := PoolReserveAllocation{TotalReservedPct: totalReservedPct}
	allocation.ByGroupPct.Insert(group, totalReservedPct)
	return allocation
}

type reserveRoleEntry struct {
	name       string
	membership RoleReserveMembership
}

type reserveProfilePool struct {
	profile string
	scope   *string
	pool    PoolIdentity
}

type reservePoolAllocation struct {
	pool       PoolIdentity
	allocation PoolReserveAllocation
}

func reserveSnapshot(roles, legs []reserveRoleEntry, profilePools []reserveProfilePool, pools []reservePoolAllocation) *QuotaTelemetrySnapshot {
	plan := CrossRoleReservePlan{
		ProfileToPool:         map[ProfilePoolKey]PoolIdentity{},
		RoleMembership:        map[string]RoleReserveMembership{},
		ReviewerLegMembership: map[string]RoleReserveMembership{},
		Pools:                 map[PoolIdentity]PoolReserveAllocation{},
	}
	for _, entry := range profilePools {
		plan.ProfileToPool[NewProfilePoolKey(entry.profile, entry.scope)] = entry.pool
	}
	for _, role := range roles {
		plan.RoleMembership[role.name] = role.membership
	}
	for _, leg := range legs {
		plan.ReviewerLegMembership[leg.name] = leg.membership
	}
	for _, entry := range pools {
		plan.Pools[entry.pool] = entry.allocation
	}
	return &QuotaTelemetrySnapshot{WeeklyReserves: &plan}
}

func usagePricedCandidate(profile string, harness core.HarnessKind, model string) *ScheduledCandidate {
	return &ScheduledCandidate{
		ProfileID: profile,
		Harness:   harness,
		Model:     model,
		Quota:     CandidateQuota{Kind: CandidateQuotaUsagePriced},
	}
}

func drawFor(t *testing.T, telemetry *QuotaTelemetrySnapshot, ranking *PowerRankingSnapshot, category string, placement Placement, candidates []*ScheduledCandidate, now int64) PlacementDecision {
	t.Helper()
	ctx := SchedulingContext{
		Placement:    placement,
		Category:     &category,
		Telemetry:    telemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	decision, err := DrawScheduledCandidatesWithDecision(&candidates, &ctx)
	if err != nil {
		t.Fatal(err)
	}
	if decision == nil {
		t.Fatal("a candidate is drawable")
	}
	return *decision
}

func cloneScheduled(candidate *ScheduledCandidate) *ScheduledCandidate {
	cloned := *candidate
	cloned.Quota.Windows = slices.Clone(candidate.Quota.Windows)
	return &cloned
}

func TestCrossRoleReserveSteersFlexibleSubtleToUnreservedThenPaid(t *testing.T) {
	now := int64(1_000_000)
	codexPool := reservePoolID("acct:codex", nil)
	group := reserveGroupOf(codexPool)
	protected := RoleReserveProtected(group)
	telemetry := reserveSnapshot(
		[]reserveRoleEntry{
			{"subtle", RoleReserveFlexible},
			{"primary", protected},
			{"orchestrator", protected},
			{"reviewer", protected},
		},
		[]reserveRoleEntry{{"gpt-6.1-terra", protected}},
		[]reserveProfilePool{{"codex5", nil, codexPool}},
		[]reservePoolAllocation{{codexPool, reserveAllocationOf(50.0, group)}},
	)
	ranking := PowerRankingSnapshotBaseline()
	codex := scheduledSub("codex5", core.HarnessKindCodex, "gpt-6.1-terra", nil, schedulerU32(200),
		[]client.QuotaWindow{weekWindow(51, now+6*86_400)}, nil, false)
	kimi := scheduledSub("kimi", core.HarnessKindKimi, "kimi-k3", nil, schedulerU32(200),
		[]client.QuotaWindow{weekWindow(67, now+3*86_400)}, nil, false)
	dsh := usagePricedCandidate("dsh", core.HarnessKindDsh, "deepseek-flash")

	// OpenAI sits behind the reserve in Tier 4; Moonshot is the unreserved
	// subscription winner and dsh is the paid fallback.
	decision := drawFor(t, telemetry, ranking, "subtle", PlacementChild,
		[]*ScheduledCandidate{cloneScheduled(codex), cloneScheduled(kimi), cloneScheduled(dsh)}, now)
	if decision.ChosenProfile != "kimi" || decision.ChosenTier != 0 {
		t.Fatalf("decision = %+v", decision)
	}

	// A 5h-unsafe Moonshot drops to Tier 3, so the paid API spills first and
	// the reserve is reported as the binding reason.
	unsafeKimi := cloneScheduled(kimi)
	unsafeKimi.Quota.Windows = append(unsafeKimi.Quota.Windows, shortWindow(5, now+3600))
	telemetry.Windows = map[WindowKey]WindowTelemetry{
		NewWindowKey("kimi", "id-kimi", WindowKindShort5h, nil): {Trailing60mPctPerHour: 100.0},
	}
	decision = drawFor(t, telemetry, ranking, "subtle", PlacementChild,
		[]*ScheduledCandidate{cloneScheduled(codex), unsafeKimi, cloneScheduled(dsh)}, now)
	if decision.ChosenProfile != "dsh" || decision.ChosenTier != 2 {
		t.Fatalf("decision = %+v", decision)
	}
	if decision.Reason.Kind != PlacementDecisionPaidSpill {
		t.Fatalf("expected a paid spill, got %s", decision.Reason)
	}
	if decision.Reason.Sub5hUnsafe == 0 {
		t.Fatal("Moonshot is 5h-unsafe")
	}
	if decision.Reason.SubWeeklyUnsafe != 0 {
		t.Fatal("the reserve is not the pool's own runway")
	}
	if decision.Reason.SubCrossRoleReserved == 0 {
		t.Fatal("OpenAI is reserve-blocked")
	}

	// Subscription-only roles may draw against their own reserved share.
	for _, c := range []struct {
		category  string
		placement Placement
	}{
		{"primary", PlacementTopLevel},
		{"orchestrator", PlacementOrchestrator},
		{"reviewer", PlacementChild},
	} {
		decision := drawFor(t, telemetry, ranking, c.category, c.placement, []*ScheduledCandidate{cloneScheduled(codex)}, now)
		if decision.ChosenProfile != "codex5" || decision.ChosenTier != 0 {
			t.Fatalf("%s owns the reserve: %+v", c.category, decision)
		}
	}
}

func TestCrossRoleReserveMembershipSurvivesCooledPeers(t *testing.T) {
	now := int64(1_000_000)
	codex5Pool := reservePoolID("acct:codex5", nil)
	codex2Pool := reservePoolID("acct:codex2", nil)
	group := reserveGroupOf(codex5Pool, codex2Pool)
	protected := RoleReserveProtected(group)
	telemetry := reserveSnapshot(
		[]reserveRoleEntry{{"subtle", RoleReserveFlexible}, {"reviewer", protected}},
		[]reserveRoleEntry{{"gpt-6.1-terra", protected}},
		[]reserveProfilePool{{"codex5", nil, codex5Pool}, {"codex2", nil, codex2Pool}},
		[]reservePoolAllocation{
			{codex5Pool, reserveAllocationOf(50.0, group)},
			{codex2Pool, reserveAllocationOf(50.0, group)},
		},
	)
	ranking := PowerRankingSnapshotBaseline()
	codex5 := scheduledSub("codex5", core.HarnessKindCodex, "gpt-6.1-terra", nil, schedulerU32(200),
		[]client.QuotaWindow{weekWindow(51, now+6*86_400)}, nil, false)
	codex2 := scheduledSub("codex2", core.HarnessKindCodex, "gpt-6.1-terra", nil, schedulerU32(200),
		[]client.QuotaWindow{weekWindow(51, now+6*86_400)}, nil, false)

	// dsh and kimi are temporarily absent: subtle must still resolve
	// Flexible from the refresh-time plan and keep OpenAI in Tier 4.
	decision := drawFor(t, telemetry, ranking, "subtle", PlacementChild, []*ScheduledCandidate{codex5}, now)
	if decision.ChosenTier != 4 {
		t.Fatalf("cooled peers do not relax protection: %+v", decision)
	}

	// One cooled Codex peer must not drop the reviewer leg to Flexible: the
	// remaining account still belongs to the protected group.
	decision = drawFor(t, telemetry, ranking, "reviewer", PlacementChild, []*ScheduledCandidate{codex2}, now)
	if decision.ChosenProfile != "codex2" || decision.ChosenTier != 0 {
		t.Fatalf("the protected reviewer group still owns this pool: %+v", decision)
	}
}

func TestCrossRoleReserveTapersTierZeroWeightQuadratically(t *testing.T) {
	now := int64(1_000_000)
	reservedPool := reservePoolID("acct:reserved", nil)
	freePool := reservePoolID("acct:free", nil)
	telemetry := reserveSnapshot(
		[]reserveRoleEntry{{"subtle", RoleReserveFlexible}},
		nil,
		[]reserveProfilePool{{"reserved", nil, reservedPool}, {"free", nil, freePool}},
		[]reservePoolAllocation{{reservedPool, PoolReserveAllocation{TotalReservedPct: 25.0}}},
	)
	ranking := PowerRankingSnapshotBaseline()
	reset := now + 3*86_400 + 12*3600
	candidates := []*ScheduledCandidate{
		scheduledSub("reserved", core.HarnessKindCodex, "gpt-6.1-terra", nil, schedulerU32(200),
			[]client.QuotaWindow{weekWindow(31, reset)}, nil, false),
		scheduledSub("free", core.HarnessKindCodex, "gpt-6.1-terra", nil, schedulerU32(200),
			[]client.QuotaWindow{weekWindow(55, reset)}, nil, false),
	}
	subtle := "subtle"
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     &subtle,
		Telemetry:    telemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	scores := prepareScoredPools(candidates, &ctx)
	maxTier := uint8(0)
	for _, score := range scores {
		maxTier = max(maxTier, score.tier)
	}
	if len(scores) == 0 || maxTier != 0 {
		t.Fatalf("scores = %+v", scores)
	}
	reservedWeight := schedulerScore(t, scores, "reserved").weight
	freeWeight := schedulerScore(t, scores, "free").weight
	if !(reservedWeight < freeWeight*0.05) {
		t.Fatalf("5%% surplus above the reserve must taper far below an unreserved 55%% peer: %v vs %v", reservedWeight, freeWeight)
	}
}

func TestProtectedRolesStayDrawableInTierFourDuringShortage(t *testing.T) {
	now := int64(1_000_000)
	codexPool := reservePoolID("acct:codex", nil)
	group := reserveGroupOf(codexPool)
	telemetry := reserveSnapshot(
		[]reserveRoleEntry{{"primary", RoleReserveProtected(group)}},
		nil,
		[]reserveProfilePool{{"codex5", nil, codexPool}},
		[]reservePoolAllocation{{codexPool, reserveAllocationOf(50.0, group)}},
	)
	telemetry.Windows = map[WindowKey]WindowTelemetry{
		NewWindowKey("codex5", "id-codex5", WindowKindLong, nil): {Trailing60mPctPerHour: 100.0},
	}
	ranking := PowerRankingSnapshotBaseline()
	decision := drawFor(t, telemetry, ranking, "primary", PlacementTopLevel, []*ScheduledCandidate{
		scheduledSub("codex5", core.HarnessKindCodex, "gpt-6.1-terra", nil, schedulerU32(200),
			[]client.QuotaWindow{weekWindow(10, now+6*86_400)}, nil, false),
	}, now)
	if decision.ChosenTier != 4 {
		t.Fatalf("shortage demotes, never drops: %+v", decision)
	}
	if decision.Reason != (PlacementDecisionReason{Kind: PlacementDecisionUnsafeSubscriptionFallback}) {
		t.Fatalf("reason = %s", decision.Reason)
	}
}

func TestScopedAntigravityReserveDoesNotGateArgon(t *testing.T) {
	now := int64(1_000_000)
	geminiScope, argonScope := "gemini,!argon", "argon,g1-pro"
	geminiPool := reservePoolID("acct:agy", &geminiScope)
	argonPool := reservePoolID("acct:agy", &argonScope)
	group := reserveGroupOf(geminiPool)
	telemetry := reserveSnapshot(
		[]reserveRoleEntry{{"subtle", RoleReserveFlexible}},
		nil,
		[]reserveProfilePool{{"agy", &geminiScope, geminiPool}, {"agy", &argonScope, argonPool}},
		[]reservePoolAllocation{
			{geminiPool, reserveAllocationOf(40.0, group)},
			{argonPool, PoolReserveAllocation{TotalReservedPct: 0.0}},
		},
	)
	ranking := PowerRankingSnapshotBaseline()
	reset := now + 3*86_400
	candidates := []*ScheduledCandidate{
		scheduledSub("agy", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(40, reset, &geminiScope)}, nil, false),
		scheduledSub("agy", core.HarnessKindAntigravity, "gemini-pro-orchestrator-g1-pro", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(40, reset, &argonScope)}, nil, false),
	}
	subtle := "subtle"
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     &subtle,
		Telemetry:    telemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	scores := prepareScoredPools(candidates, &ctx)
	tier := func(model string) uint8 {
		t.Helper()
		for _, score := range scores {
			if score.item.Model == model {
				return score.tier
			}
		}
		t.Fatalf("no score for %s", model)
		return 0
	}
	if got := tier("gemini-4-neon"); got != 4 {
		t.Fatalf("the Gemini-scoped reserve gates Gemini: tier %d", got)
	}
	if got := tier("gemini-pro-orchestrator-g1-pro"); got != 0 {
		t.Fatalf("the Argon scope carries no reserve: tier %d", got)
	}
}

// Hard-won: d1711baa8: a peer profile's placement was charged against
// every scoped window of the shared login, not only the window whose scope
// its model belongs to.
func TestPeerPlacementsOnlyChargeTheScopeTheirModelBelongsTo(t *testing.T) {
	now := int64(1_000_000)
	reset := now + 6*86_400
	geminiScope, gptScope := "gemini,!argon", "claude,gpt"
	geminiPool := reservePoolID("acct:agy", &geminiScope)
	gptPool := reservePoolID("acct:agy", &gptScope)
	telemetry := reserveSnapshot(
		[]reserveRoleEntry{{"straightforward", RoleReserveFlexible}},
		nil,
		[]reserveProfilePool{
			{"agy-a", &geminiScope, geminiPool},
			{"agy-b", &geminiScope, geminiPool},
			{"agy-a", &gptScope, gptPool},
			{"agy-b", &gptScope, gptPool},
		},
		[]reservePoolAllocation{{geminiPool, PoolReserveAllocation{}}, {gptPool, PoolReserveAllocation{}}},
	)
	// A run-away observed Gemini cost makes the peer placement dominate each
	// window's headroom when it is charged there.
	telemetry.CellCosts = map[store.CellCostKey]store.CellCostObservation{
		store.NewCellCostKey("subtle", "gemini-4-neon", nil): {TotalAPIUsd: 1_000_000.0, SampleCount: 1_000},
	}
	telemetry.RecentPlacements = map[string][]RecentPlacement{
		"agy-a": {{Category: "subtle", Model: schedulerText("gemini-4-neon"), CreatedAtEpochSeconds: now}},
	}
	ranking := PowerRankingSnapshotBaseline()
	candidates := []*ScheduledCandidate{
		scheduledSub("agy-b", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(20, reset, &geminiScope)}, nil, false),
		scheduledSub("agy-b", core.HarnessKindAntigravity, "gpt-6.1-sol", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(20, reset, &gptScope)}, nil, false),
	}
	straightforward := "straightforward"
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     &straightforward,
		Telemetry:    telemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	scores := prepareScoredPools(candidates, &ctx)
	tier := func(model string) uint8 {
		t.Helper()
		for _, score := range scores {
			if score.item.Model == model {
				return score.tier
			}
		}
		t.Fatalf("no score for %s", model)
		return 0
	}
	if got := tier("gemini-4-neon"); got != 4 {
		t.Fatalf("the peer's Gemini placement spends the shared Gemini window: tier %d", got)
	}
	if got := tier("gpt-6.1-sol"); got != 0 {
		t.Fatalf("the Gemini placement must not charge the peer's GPT window: tier %d", got)
	}
}

func TestGoogleConsumesOneSubAtATimeWhileKeepingTotalPoolWeight(t *testing.T) {
	now := int64(1_000_000)
	reset := now + 6*86_400
	ranking := PowerRankingSnapshotBaseline()
	telemetry := QuotaTelemetrySnapshot{}
	ctx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("subtle"),
		Telemetry:    &telemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	makeAgy := func(id string, rem uint8, resetAt int64) *ScheduledCandidate {
		return scheduledSub(id, core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(rem, resetAt, schedulerText("gemini,!argon"))}, nil, false)
	}
	makeCodex := func(rem uint8) *ScheduledCandidate {
		return scheduledSub("codex-1", core.HarnessKindCodex, "gpt-6.1-terra", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(rem, reset, nil)}, nil, false)
	}

	// Combined Google weight (agy-1 at 60% + agy-2 at 100%) outranks codex-1
	// (at 40%), while only drawing from the more-drained agy-1 and keeping
	// agy-2 in the standby tail for launch-retry fallbacks.
	ranked := []*ScheduledCandidate{makeAgy("agy-1", 60, reset), makeAgy("agy-2", 100, reset), makeCodex(40)}
	RankScheduledCandidates(&ranked, &ctx)
	if got := scheduledIDs(ranked); !slices.Equal(got, []string{"agy-1", "codex-1", "agy-2"}) {
		t.Fatalf("ranked %v", got)
	}

	// Across a grid of Efraimidis-Spirakis draws, agy-2 is never drawn ahead
	// of agy-1, and Google wins according to combined weight.
	googleWins, total := 0, 0
	for i := 1; i <= 9; i++ {
		for j := 1; j <= 9; j++ {
			u0 := float64(i) / 10.0
			u1 := float64(j) / 10.0
			drawn := []*ScheduledCandidate{makeAgy("agy-1", 60, reset), makeAgy("agy-2", 100, reset), makeCodex(40)}
			OrderScheduledCandidatesByDraw(&drawn, []float64{u0, u1}, &ctx)
			if drawn[0].ProfileID == "agy-2" {
				t.Fatal("standby Google sub must never be drawn while agy-1 is live")
			}
			if len(drawn) == 0 || drawn[len(drawn)-1].ProfileID != "agy-2" {
				t.Fatalf("standby Google sub stays available as launch-retry fallback: %v", scheduledIDs(drawn))
			}
			if drawn[0].ProfileID == "agy-1" {
				googleWins++
			}
			total++
		}
	}
	if !(googleWins > total/2) {
		t.Fatalf("combined Google weight should beat codex-1 more than half the time (got %d/%d)", googleWins, total)
	}

	// Shared-login aliases on the same Google account must not double-count
	// weight against peers.
	pool1 := reservePoolID("id:acct-1", schedulerText("gemini,!argon"))
	sharedTelemetry := reserveSnapshot(
		[]reserveRoleEntry{{"subtle", RoleReserveFlexible}},
		nil,
		[]reserveProfilePool{
			{"agy-a", schedulerText("gemini,!argon"), pool1},
			{"agy-b", schedulerText("gemini,!argon"), pool1},
		},
		[]reservePoolAllocation{{pool1, PoolReserveAllocation{}}},
	)
	sharedCtx := ctx
	sharedCtx.Telemetry = sharedTelemetry
	collapsedShared, standbyShared := collapseGooglePools(
		prepareScoredPools([]*ScheduledCandidate{makeAgy("agy-a", 50, reset), makeAgy("agy-b", 50, reset)}, &sharedCtx),
		&sharedCtx,
	)
	singleWeight := prepareScoredPools([]*ScheduledCandidate{makeAgy("agy-a", 50, reset)}, &sharedCtx)[0].weight
	if len(collapsedShared) != 1 || len(standbyShared) != 1 {
		t.Fatalf("collapsed %d, standby %d", len(collapsedShared), len(standbyShared))
	}
	if math.Abs(collapsedShared[0].weight-singleWeight) >= 1e-9 {
		t.Fatalf("shared-login alias must not double-count account weight: %v vs %v", collapsedShared[0].weight, singleWeight)
	}

	// Once agy-1 drops to the 1% reserve floor (spent), agy-2 takes over.
	afterFloor := []*ScheduledCandidate{makeAgy("agy-1", 1, reset), makeAgy("agy-2", 100, reset)}
	OrderScheduledCandidatesByDraw(&afterFloor, []float64{0.5}, &ctx)
	if afterFloor[0].ProfileID != "agy-2" {
		t.Fatalf("after floor %v", scheduledIDs(afterFloor))
	}
}

func TestGoogleActiveAccountHoldsStandbyAcrossTiersWhenReserved(t *testing.T) {
	now := int64(1_000_000)
	reset := now + 6*86_400
	ranking := PowerRankingSnapshotBaseline()
	pool1 := reservePoolID("acct:agy-1", schedulerText("gemini,!argon"))
	pool2 := reservePoolID("acct:agy-2", schedulerText("gemini,!argon"))
	reviewerGroup := reserveGroupOf(pool1, pool2)
	telemetry := reserveSnapshot(
		[]reserveRoleEntry{{"subtle", RoleReserveFlexible}},
		[]reserveRoleEntry{{"gemini-4-neon", RoleReserveMembership{Protected: true, Group: reviewerGroup}}},
		[]reserveProfilePool{
			{"agy-1", schedulerText("gemini,!argon"), pool1},
			{"agy-2", schedulerText("gemini,!argon"), pool2},
		},
		[]reservePoolAllocation{
			{pool1, reserveAllocationOf(40.0, reviewerGroup)},
			{pool2, PoolReserveAllocation{}},
		},
	)
	telemetry.ActiveGoogleProfile = schedulerText("agy-1")

	makeCandidates := func() []*ScheduledCandidate {
		return []*ScheduledCandidate{
			scheduledSub("agy-1", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
				[]client.QuotaWindow{scopedWeekWindow(35, reset, schedulerText("gemini,!argon"))}, nil, false),
			scheduledSub("agy-2", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
				[]client.QuotaWindow{scopedWeekWindow(100, reset, schedulerText("gemini,!argon"))}, nil, false),
			{
				ProfileID:         "dsh",
				Harness:           core.HarnessKindDsh,
				Model:             "gemini-4-neon",
				Quota:             CandidateQuota{Kind: CandidateQuotaUsagePriced},
				MayConsumeCredits: true,
			},
		}
	}

	// Subtle sees active agy-1 in Tier 4 (cross-role reserved) and must
	// spill to paid dsh rather than opening untouched agy-2 in Tier 0.
	subtleCtx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("subtle"),
		Telemetry:    telemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	subtleCandidates := makeCandidates()
	decision := OrderScheduledCandidatesByDrawWithDecision(&subtleCandidates, []float64{0.5, 0.5}, &subtleCtx)
	if decision == nil {
		t.Fatal("decision")
	}
	if subtleCandidates[0].ProfileID != "dsh" {
		t.Fatalf("subtle %v", scheduledIDs(subtleCandidates))
	}
	if decision.Reason.Kind != PlacementDecisionPaidSpill {
		t.Fatalf("expected paid spill over reserved active sub, got %v", decision.Reason)
	}
	if decision.Reason.SubCrossRoleReserved != 1 {
		t.Fatalf("cross-role reserved %d", decision.Reason.SubCrossRoleReserved)
	}
	if decision.Reason.SubExhaustedOrAbsent != 0 {
		t.Fatalf("standby agy-2 is available, not exhausted: %d", decision.Reason.SubExhaustedOrAbsent)
	}

	// Meanwhile reviewer still draws from active agy-1 in Tier 0.
	reviewerCtx := subtleCtx
	reviewerCtx.Category = schedulerText("reviewer")
	reviewerCandidates := makeCandidates()
	OrderScheduledCandidatesByDraw(&reviewerCandidates, []float64{0.5, 0.5}, &reviewerCtx)
	if reviewerCandidates[0].ProfileID != "agy-1" {
		t.Fatalf("reviewer %v", scheduledIDs(reviewerCandidates))
	}

	// When active agy-1 enters Tier 4 because of weekly runway velocity
	// (still 25% remaining > 1% floor), it is NOT gone: agy-2 stays in
	// standby and subtle spills to paid dsh rather than opening agy-2.
	pacingTelemetry := QuotaTelemetrySnapshot{
		ActiveGoogleProfile: schedulerText("agy-1"),
		Windows: map[WindowKey]WindowTelemetry{
			NewWindowKey("agy-1", "id-agy-1", WindowKindLong, schedulerText("gemini,!argon")): {
				Trailing60mPctPerHour: 40.0,
				HasTrailingInterval:   true,
			},
		},
	}
	pacingCtx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("subtle"),
		Telemetry:    &pacingTelemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	agy1Hot := scheduledSub("agy-1", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
		[]client.QuotaWindow{scopedWeekWindow(25, reset, schedulerText("gemini,!argon"))}, nil, false)
	agy1Hot.CacheIdentity = schedulerText("id-agy-1")
	pacingCandidates := []*ScheduledCandidate{
		agy1Hot,
		scheduledSub("agy-2", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(100, reset, schedulerText("gemini,!argon"))}, nil, false),
		{
			ProfileID:         "dsh",
			Harness:           core.HarnessKindDsh,
			Model:             "gemini-4-neon",
			Quota:             CandidateQuota{Kind: CandidateQuotaUsagePriced},
			MayConsumeCredits: true,
		},
	}
	OrderScheduledCandidatesByDraw(&pacingCandidates, []float64{0.5, 0.5}, &pacingCtx)
	if pacingCandidates[0].ProfileID != "dsh" {
		t.Fatalf("weekly-runway Tier 4 on agy-1 (25%% left) must spill to paid instead of opening agy-2: %v", scheduledIDs(pacingCandidates))
	}

	// Paid spill attribution must blame active agy-1, never a standby
	// Google sub with a lower margin.
	standbyLower := scheduledSub("agy-2", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
		[]client.QuotaWindow{scopedWeekWindow(1, reset, schedulerText("gemini,!argon"))}, nil, false)
	standbyLower.CacheIdentity = schedulerText("id-agy-2")
	agy1HotAgain := scheduledSub("agy-1", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
		[]client.QuotaWindow{scopedWeekWindow(25, reset, schedulerText("gemini,!argon"))}, nil, false)
	agy1HotAgain.CacheIdentity = schedulerText("id-agy-1")
	spillCandidates := []*ScheduledCandidate{
		agy1HotAgain,
		standbyLower,
		{
			ProfileID:         "dsh",
			Harness:           core.HarnessKindDsh,
			Model:             "gemini-4-neon",
			Quota:             CandidateQuota{Kind: CandidateQuotaUsagePriced},
			MayConsumeCredits: true,
		},
	}
	spillDecision := OrderScheduledCandidatesByDrawWithDecision(&spillCandidates, []float64{0.5, 0.5}, &pacingCtx)
	if spillDecision == nil {
		t.Fatal("decision")
	}
	if spillCandidates[0].ProfileID != "dsh" {
		t.Fatalf("spill %v", scheduledIDs(spillCandidates))
	}
	if spillDecision.BindingProfile == nil || *spillDecision.BindingProfile != "agy-1" {
		t.Fatalf("paid spill must report the active Google sub, not a standby sub: %v", spillDecision.BindingProfile)
	}

	// Across a daemon restart (`active_google_profile == None`), the active
	// Google subscription is reconstructed from durable recent placements
	// even when another subscription has a lower quota reading.
	restartTelemetry := QuotaTelemetrySnapshot{RecentPlacements: map[string][]RecentPlacement{
		"agy-2": {{Category: "reviewer", Model: schedulerText("gemini-4-neon"), CreatedAtEpochSeconds: now - 120}},
		"agy-1": {{Category: "reviewer", Model: schedulerText("gemini-4-neon"), CreatedAtEpochSeconds: now - 600}},
	}}
	restartCtx := SchedulingContext{
		Placement:    PlacementChild,
		Category:     schedulerText("reviewer"),
		Telemetry:    &restartTelemetry,
		PowerRanking: ranking,
		NowSeconds:   now,
	}
	restartCandidates := []*ScheduledCandidate{
		scheduledSub("agy-1", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(40, reset, schedulerText("gemini,!argon"))}, nil, false),
		scheduledSub("agy-2", core.HarnessKindAntigravity, "gemini-4-neon", nil, schedulerU32(200),
			[]client.QuotaWindow{scopedWeekWindow(80, reset, schedulerText("gemini,!argon"))}, nil, false),
	}
	OrderScheduledCandidatesByDraw(&restartCandidates, []float64{0.5}, &restartCtx)
	if restartCandidates[0].ProfileID != "agy-2" {
		t.Fatalf("post-restart draw must reconstruct the most recently placed Google sub: %v", scheduledIDs(restartCandidates))
	}
}
