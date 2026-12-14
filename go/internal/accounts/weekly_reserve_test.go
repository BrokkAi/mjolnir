// Port of the tests in mj-accounts/src/weekly_reserve.rs.

package accounts

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func reservePrice(price uint32) *uint32 { return &price }

func reserveInput(provider string, price *uint32, consumedPct, pricedUsd float64, pricedTurns, unpricedTurns uint64) EmpiricalBudgetInput {
	return EmpiricalBudgetInput{
		ProviderName:    provider,
		MonthlyPriceUsd: price,
		ConsumedPct:     consumedPct,
		PricedUsd:       pricedUsd,
		PricedTurns:     pricedTurns,
		UnpricedTurns:   unpricedTurns,
	}
}

func reserveBucket(hourStartMs int64, pricedUsd float64, pricedTurns, unpricedTurns uint64) store.HourlyRoleDemandBucket {
	return store.HourlyRoleDemandBucket{
		HourStartMs:   hourStartMs,
		ProfileID:     schedulerText("codex"),
		Role:          "reviewer",
		Model:         schedulerText("gpt-6.2-sol"),
		PricedUsd:     pricedUsd,
		PricedTurns:   pricedTurns,
		UnpricedTurns: unpricedTurns,
	}
}

func TestEmpiricalBudgetsPoolAccountsAndEnforceFloors(t *testing.T) {
	// Two same-tier accounts pool: 20 pooled points at exactly the floor,
	// 190 of 200 turns priced (95% coverage) scales the priced sample.
	calibrations := CalibrateEmpiricalWeeklyBudgets([]EmpiricalBudgetInput{
		reserveInput("openai", reservePrice(200), 12.0, 540.0, 90, 10),
		reserveInput("openai", reservePrice(200), 8.0, 400.0, 100, 0),
		// A different plan price pools separately and misses the 20-point
		// floor, so it is omitted.
		reserveInput("openai", reservePrice(500), 19.9, 900.0, 100, 0),
		// Below 90% priced turns: omitted, falls back to power_ranking.
		reserveInput("google", nil, 50.0, 100.0, 50, 50),
		// No priced USD at all: omitted.
		reserveInput("xai", nil, 30.0, 0.0, 10, 0),
	})
	if len(calibrations) != 1 {
		t.Fatalf("calibrations = %+v", calibrations)
	}
	pooled := calibrations[NewEmpiricalBudgetKey("openai", reservePrice(200))]
	if pooled.Accounts != 2 {
		t.Fatalf("accounts = %d", pooled.Accounts)
	}
	if pooled.ConsumedPct != 20.0 {
		t.Fatalf("consumed = %v", pooled.ConsumedPct)
	}
	if pooled.PricedUsd != 940.0 {
		t.Fatalf("priced = %v", pooled.PricedUsd)
	}
	adjusted := 940.0 * (200.0 / 190.0)
	if math.Abs(pooled.AdjustedUsd-adjusted) >= 1e-9 {
		t.Fatalf("adjusted = %v, want %v", pooled.AdjustedUsd, adjusted)
	}
	if math.Abs(pooled.PricedTurnCoverage-0.95) >= 1e-9 {
		t.Fatalf("coverage = %v", pooled.PricedTurnCoverage)
	}
	if math.Abs(pooled.EmpiricalWeeklyBudgetUsd-adjusted/0.20) >= 1e-9 {
		t.Fatalf("budget = %v", pooled.EmpiricalWeeklyBudgetUsd)
	}
}

func TestEmpiricalBudgetsScaleAtExactlyNinetyPercentCoverage(t *testing.T) {
	// 9 of 10 turns priced is exactly the 90% floor: the priced sample
	// scales by total/priced rather than falling back.
	calibrations := CalibrateEmpiricalWeeklyBudgets([]EmpiricalBudgetInput{reserveInput("moonshot", nil, 25.0, 90.0, 9, 1)})
	pooled, ok := calibrations[NewEmpiricalBudgetKey("moonshot", nil)]
	if !ok {
		t.Fatalf("calibrations = %+v", calibrations)
	}
	if math.Abs(pooled.AdjustedUsd-100.0) >= 1e-9 {
		t.Fatalf("adjusted = %v", pooled.AdjustedUsd)
	}
	if math.Abs(pooled.EmpiricalWeeklyBudgetUsd-400.0) >= 1e-9 {
		t.Fatalf("budget = %v", pooled.EmpiricalWeeklyBudgetUsd)
	}
}

func TestUncensoredRatesExcludeStarvedHours(t *testing.T) {
	nowMs := core.HourMs * 500_000
	currentHour := core.HourStartMs(nowMs)
	var buckets []store.HourlyRoleDemandBucket
	censored := map[int64]bool{}
	// Last 24 hours: 10 live hours at $10, 14 starved hours at $100.
	for n := int64(0); n < 24; n++ {
		hour := currentHour - n*core.HourMs
		if n < 10 {
			buckets = append(buckets, reserveBucket(hour, 10.0, 1, 0))
		} else {
			buckets = append(buckets, reserveBucket(hour, 100.0, 1, 0))
			censored[hour] = true
		}
	}
	// Earlier in the week: $5 live hours, $50 starved hours.
	for n := int64(24); n < 168; n++ {
		hour := currentHour - n*core.HourMs
		if n%2 == 0 {
			buckets = append(buckets, reserveBucket(hour, 5.0, 1, 0))
		} else {
			buckets = append(buckets, reserveBucket(hour, 50.0, 1, 0))
			censored[hour] = true
		}
	}
	rates := ComputeUncensoredGroupRates(buckets, censored, nowMs, 1.0)
	if rates.UncensoredHours24h != 10 || rates.CensoredFallback24h {
		t.Fatalf("rates = %+v", rates)
	}
	// Starved hours neither add their $100 demand nor count in the
	// denominator, so the rate stays the true $10 per live hour.
	if math.Abs(rates.Rate24h-10.0) >= 1e-9 {
		t.Fatalf("rate 24h = %v", rates.Rate24h)
	}
	if rates.UncensoredHours7d != 10+72 || rates.CensoredFallback7d {
		t.Fatalf("rates = %+v", rates)
	}
	expected7d := (10.0*10.0 + 72.0*5.0) / 82.0
	if math.Abs(rates.Rate7d-expected7d) >= 1e-9 {
		t.Fatalf("rate 7d = %v, want %v", rates.Rate7d, expected7d)
	}
}

func TestUncensoredRatesFallBackToFullWindowWhenMostlyStarved(t *testing.T) {
	nowMs := core.HourMs * 500_000
	currentHour := core.HourStartMs(nowMs)
	var buckets []store.HourlyRoleDemandBucket
	censored := map[int64]bool{}
	for n := int64(0); n < 24; n++ {
		hour := currentHour - n*core.HourMs
		if n < 4 {
			// Only 4 live hours: below the 6-hour floor for the 24h rate.
			buckets = append(buckets, reserveBucket(hour, 12.0, 1, 0))
		} else {
			buckets = append(buckets, reserveBucket(hour, 60.0, 1, 0))
			censored[hour] = true
		}
	}
	rates := ComputeUncensoredGroupRates(buckets, censored, nowMs, 1.0)
	if rates.UncensoredHours24h != 4 || !rates.CensoredFallback24h {
		t.Fatalf("rates = %+v", rates)
	}
	expected := (4.0*12.0 + 20.0*60.0) / 24.0
	if math.Abs(rates.Rate24h-expected) >= 1e-9 {
		t.Fatalf("rate 24h = %v, want %v", rates.Rate24h, expected)
	}
}

func TestUncensoredRatesPriceUnpricedTurnsBelowNinetyPercent(t *testing.T) {
	nowMs := core.HourMs * 500_000
	currentHour := core.HourStartMs(nowMs)
	var buckets []store.HourlyRoleDemandBucket
	for n := int64(0); n < 10; n++ {
		buckets = append(buckets, reserveBucket(currentHour-n*core.HourMs, 5.0, 5, 45))
	}
	rates := ComputeUncensoredGroupRates(buckets, map[int64]bool{}, nowMs, 0.5)
	// 10% priced coverage: priced $5 + 45 unpriced turns at $0.50 each,
	// spread over the 24-hour and 168-hour windows.
	if math.Abs(rates.Rate24h-275.0/24.0) >= 1e-9 {
		t.Fatalf("rate 24h = %v", rates.Rate24h)
	}
	if math.Abs(rates.Rate7d-275.0/168.0) >= 1e-9 {
		t.Fatalf("rate 7d = %v", rates.Rate7d)
	}
}

func TestUncensoredRatesScalePricedSampleAtNinetyPercent(t *testing.T) {
	nowMs := core.HourMs * 500_000
	currentHour := core.HourStartMs(nowMs)
	var buckets []store.HourlyRoleDemandBucket
	for n := int64(0); n < 10; n++ {
		buckets = append(buckets, reserveBucket(currentHour-n*core.HourMs, 9.0, 9, 1))
	}
	rates := ComputeUncensoredGroupRates(buckets, map[int64]bool{}, nowMs, 0.5)
	// 90% coverage: the $9 priced sample scales to all 10 turns ($10),
	// spread over the 24-hour window.
	if math.Abs(rates.Rate24h-100.0/24.0) >= 1e-9 {
		t.Fatalf("rate 24h = %v", rates.Rate24h)
	}
}

func TestReserveAgainstSplitsCallerOwnership(t *testing.T) {
	poolA := PoolIdentity{AccountKey: "account-a"}
	poolB := PoolIdentity{AccountKey: "account-b"}
	group := NewProtectedGroupKey(poolA, poolB)
	otherGroup := NewProtectedGroupKey(PoolIdentity{AccountKey: "account-c"})
	plan := CrossRoleReservePlan{Pools: map[PoolIdentity]PoolReserveAllocation{}}
	allocation := PoolReserveAllocation{TotalReservedPct: 30.0}
	allocation.ByGroupPct.Insert(group, 12.0)
	plan.Pools[poolA] = allocation
	if got := plan.ReserveAgainst(poolA, RoleReserveFlexible); got != 30.0 {
		t.Fatalf("flexible = %v", got)
	}
	if got := plan.ReserveAgainst(poolA, RoleReserveProtected(group)); got != 18.0 {
		t.Fatalf("own group = %v", got)
	}
	if got := plan.ReserveAgainst(poolA, RoleReserveProtected(otherGroup)); got != 30.0 {
		t.Fatalf("other group = %v", got)
	}
	if got := plan.ReserveAgainst(poolB, RoleReserveFlexible); got != 0.0 {
		t.Fatalf("unreserved pool = %v", got)
	}
}

// The tests of Rust's `reserve_lp_tests` module.

func lpIdentity(name string) PoolIdentity {
	return PoolIdentity{AccountKey: name}
}

func lpPool(name string, resetHours, remainingPct, budgetUsd float64) ReserveLpPool {
	return ReserveLpPool{
		Identity:   lpIdentity(name),
		ResetHours: resetHours,
		CurrentCap: math.Max(remainingPct-ReserveFloorPct, 0.0),
		NextCap:    float64((100.0 - ReserveFloorPct) * (math.Max(HorizonHours-resetHours, 0.0) / HorizonHours)),
		PctPerUsd:  100.0 / budgetUsd,
	}
}

func lpGroup(t testing.TB, names []string, pools []ReserveLpPool, priorityWeight float64) ReserveLpGroup {
	t.Helper()
	var poolIndices []int
	var identities []PoolIdentity
	for _, name := range names {
		index := slices.IndexFunc(pools, func(pool ReserveLpPool) bool { return pool.Identity.AccountKey == name })
		if index < 0 {
			t.Fatalf("pool %s exists", name)
		}
		poolIndices = append(poolIndices, index)
		identities = append(identities, lpIdentity(name))
	}
	return ReserveLpGroup{Key: NewProtectedGroupKey(identities...), PriorityWeight: priorityWeight, PoolIndices: poolIndices}
}

func constantDemand(rates []float64) ReserveDemand {
	return func(group int, tStart, tEnd float64) float64 { return float64(rates[group] * (tEnd - tStart)) }
}

func TestStaggeredResetParityWithReferencePrototype(t *testing.T) {
	// The certified reference fixture from weekly_lp.py: A = 2% @ 12h,
	// B = 80% @ 100h, demand 1 USD/hour for the first 100 hours.
	poolA := lpPool("A", 12.0, 2.0, 100.0)
	poolA.CurrentCap, poolA.NextCap = 1.0, 99.0*88.0/168.0
	poolB := lpPool("B", 100.0, 80.0, 100.0)
	poolB.CurrentCap, poolB.NextCap = 79.0, 0.0
	pools := []ReserveLpPool{poolA, poolB}
	groups := []ReserveLpGroup{lpGroup(t, []string{"A", "B"}, pools, 1.0)}
	demand := func(_ int, tStart, tEnd float64) float64 {
		return schedulerMax(schedulerMin(100.0, tEnd)-schedulerMin(100.0, tStart), 0.0)
	}
	outcome := SolveWeeklyReserveLp(pools, groups, demand)
	if outcome.Status.Kind != ReserveSolveSolved {
		t.Fatalf("%+v", outcome.Status)
	}
	if outcome.CertificateResiduals == nil {
		t.Fatal("certificates")
	}
	stage1, stage2 := outcome.CertificateResiduals[0], outcome.CertificateResiduals[1]
	if stage1 >= 1e-7 {
		t.Fatalf("stage-1 residual %e", stage1)
	}
	if stage2 >= 1e-7 {
		t.Fatalf("stage-2 residual %e", stage2)
	}
	reservedA := outcome.Allocations[lpIdentity("A")].TotalReservedPct
	reservedB := outcome.Allocations[lpIdentity("B")].TotalReservedPct
	if math.Abs(reservedA-0.601786) >= 1e-5 {
		t.Fatalf("A reserves %v", reservedA)
	}
	if math.Abs(reservedB-47.541071) >= 1e-5 {
		t.Fatalf("B reserves %v", reservedB)
	}
}

func TestSeventeenPoolRealTopologyBenchmark(t *testing.T) {
	// The production shape from the plan: 6 Codex + 7 Claude + 2 Gemini +
	// 1 Grok + 1 Kimi pools with staggered resets and 4 overlapping groups.
	// Measured on this host (debug profile): see test output.
	var pools []ReserveLpPool
	codex := []float64{12.0, 36.0, 60.0, 84.0, 108.0, 132.0}
	claude := []float64{18.0, 36.0, 54.0, 72.0, 90.0, 120.0, 150.0}
	remaining := []float64{0.0, 10.0, 25.0, 51.0, 0.0, 80.0}
	for i := range codex {
		pools = append(pools, lpPool(fmt.Sprintf("codex%d", i), codex[i], remaining[i], 1545.7))
	}
	for i, reset := range claude {
		pools = append(pools, lpPool(fmt.Sprintf("claude%d", i), reset, 5.0+float64(12.0*float64(i)), 2145.2))
	}
	pools = append(pools,
		lpPool("gemini", 30.0, 62.0, 1097.8),
		lpPool("gemini2", 90.0, 41.0, 1097.8),
		lpPool("grok", 60.0, 94.0, 472.2),
		lpPool("kimi", 100.0, 67.0, 96.9))
	groups := []ReserveLpGroup{
		lpGroup(t, []string{"codex0", "codex1", "codex2", "codex3", "codex4", "codex5"}, pools, 1.0),
		lpGroup(t, []string{"claude0", "claude1", "claude2", "claude3", "claude4", "claude5", "claude6"}, pools, 1.0),
		lpGroup(t, []string{"gemini", "gemini2"}, pools, 1.0),
		lpGroup(t, []string{"codex0", "codex1", "grok", "kimi"}, pools, 0.95),
	}
	rates := []float64{12.0, 25.0, 8.0, 2.0}
	outcome := SolveWeeklyReserveLp(pools, groups, constantDemand(rates))
	if outcome.Status.Kind != ReserveSolveSolved {
		t.Fatalf("solve failed: %+v", outcome.Status)
	}
	if outcome.CertificateResiduals == nil {
		t.Fatal("certificates")
	}
	stage1, stage2 := outcome.CertificateResiduals[0], outcome.CertificateResiduals[1]
	if !(stage1 < 1e-7 && stage2 < 1e-7) {
		t.Fatalf("residuals %e/%e", stage1, stage2)
	}
	t.Logf("17-pool topology: pivots=%d solve_micros=%d residuals=%s/%s",
		outcome.Status.Pivots, outcome.Status.SolveMicros, reserveLowerExp(stage1), reserveLowerExp(stage2))
}

// reserveRng is a deterministic xorshift64* so the stress run is
// reproducible.
type reserveRng struct{ state uint64 }

func (r *reserveRng) next() uint64 {
	x := r.state
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	r.state = x
	return x * 0x2545_F491_4F6C_DD1D
}

func (r *reserveRng) f64() float64 {
	return float64(r.next()>>11) / float64(uint64(1)<<53)
}

func (r *reserveRng) rangeOf(low, high int) int {
	return low + int(r.next()%uint64(high-low+1))
}

func TestRandomizedStressBenchmark(t *testing.T) {
	rng := reserveRng{state: 0x5eed_5eed_5eed_5eed}
	maxPivots := 0
	maxMicros := uint64(0)
	maxResidual := 0.0
	for instance := 0; instance < 1000; instance++ {
		poolCount := rng.rangeOf(5, 17)
		pools := make([]ReserveLpPool, 0, poolCount)
		for p := 0; p < poolCount; p++ {
			reset := float64(rng.f64() * HorizonHours)
			remaining := float64(rng.f64() * 100.0)
			budget := 100.0 + float64(rng.f64()*2900.0)
			pools = append(pools, lpPool(fmt.Sprintf("p%d", p), reset, remaining, budget))
		}
		groupCount := rng.rangeOf(1, 5)
		groups := make([]ReserveLpGroup, 0, groupCount)
		for g := 0; g < groupCount; g++ {
			// A nonempty random subset of pools.
			var names []string
			for p := 0; p < poolCount; p++ {
				if rng.f64() < 0.55 {
					names = append(names, fmt.Sprintf("p%d", p))
				}
			}
			if len(names) == 0 {
				names = append(names, fmt.Sprintf("p%d", rng.rangeOf(0, poolCount-1)))
			}
			weight := 1.0
			if g == groupCount-1 && rng.f64() < 0.4 {
				weight = 0.95
			}
			groups = append(groups, lpGroup(t, names, pools, weight))
		}
		rates := make([]float64, 0, groupCount)
		for g := 0; g < groupCount; g++ {
			rates = append(rates, float64(rng.f64()*50.0))
		}
		outcome := SolveWeeklyReserveLp(pools, groups, constantDemand(rates))
		if outcome.Status.Kind != ReserveSolveSolved {
			t.Fatalf("instance %d failed to solve: %+v", instance, outcome.Status)
		}
		if outcome.CertificateResiduals == nil {
			t.Fatal("certificates")
		}
		residual := schedulerMax(outcome.CertificateResiduals[0], outcome.CertificateResiduals[1])
		if residual >= 1e-7 {
			t.Fatalf("instance %d residual %e", instance, residual)
		}
		maxPivots = max(maxPivots, outcome.Status.Pivots)
		maxMicros = max(maxMicros, outcome.Status.SolveMicros)
		maxResidual = schedulerMax(maxResidual, residual)
	}
	t.Logf("randomized stress (1000 instances): max_pivots=%d max_micros=%d max_residual=%s MAX_SIMPLEX_PIVOTS=%d",
		maxPivots, maxMicros, reserveLowerExp(maxResidual), MaxSimplexPivots)
	if maxPivots >= MaxSimplexPivots {
		t.Fatalf("max pivots %d", maxPivots)
	}
}

func TestAFailedCertificatePublishesEmptyReserves(t *testing.T) {
	pools := []ReserveLpPool{lpPool("a", 24.0, 80.0, 1000.0)}
	groups := []ReserveLpGroup{lpGroup(t, []string{"a"}, pools, 1.0)}
	outcome := solveWeeklyReserveLpInner(pools, groups, func(_ int, t0, t1 float64) float64 { return float64(10.0 * (t1 - t0)) }, true)
	if outcome.Status.Kind != ReserveSolveFailed {
		t.Fatalf("%+v", outcome.Status)
	}
	if len(outcome.Allocations) != 0 {
		t.Fatalf("allocations = %+v", outcome.Allocations)
	}
	if len(outcome.ConnectedShortfallsUsd) != 0 {
		t.Fatalf("shortfalls = %+v", outcome.ConnectedShortfallsUsd)
	}
}

func reserveU8(value uint8) *uint8 { return &value }

func reserveI64(value int64) *int64 { return &value }

func reserveWeekWindow(remaining *uint8, resetsAt *int64, scope *string) wiretypes.QuotaWindow {
	return wiretypes.QuotaWindow{
		Label:                "Week",
		RemainingPercent:     remaining,
		DurationSeconds:      reserveI64(7 * 86_400),
		ModelScope:           scope,
		ResetsAtEpochSeconds: resetsAt,
	}
}

func reserveMeasuredWindow(used, limit, resetsAt int64) wiretypes.QuotaWindow {
	window := reserveWeekWindow(nil, &resetsAt, nil)
	window.Used, window.Limit = &used, &limit
	return window
}

func reserveReport(profileID string, harness core.HarnessKind, windows []wiretypes.QuotaWindow, identityHash *string, price *uint32) wiretypes.ProfileQuota {
	return wiretypes.ProfileQuota{
		MonthlyPriceUsd:         price,
		ProfileID:               profileID,
		Harness:                 harness,
		Windows:                 windows,
		RefreshedAtEpochSeconds: 9_999_000,
		AccountIdentityHash:     identityHash,
	}
}

func reserveChoiceOf(value, name string) core.SessionConfigChoice {
	return core.SessionConfigChoice{Value: value, Name: name}
}

func subProfile(profileID string, harness core.HarnessKind, models []string, windows []wiretypes.QuotaWindow, identityHash *string, price *uint32) ReserveProfileInput {
	report := reserveReport(profileID, harness, windows, identityHash, price)
	choices := make([]core.SessionConfigChoice, 0, len(models))
	for _, model := range models {
		choices = append(choices, reserveChoiceOf(model, model))
	}
	return ReserveProfileInput{
		ProfileID: profileID,
		Harness:   harness,
		Models:    choices,
		Report:    &report,
	}
}

func apiProfile(profileID string, harness core.HarnessKind, models []string) ReserveProfileInput {
	priced := subProfile(profileID, harness, models, nil, nil, nil)
	label := wiretypes.APILabel
	priced.Report.Extra = &label
	return priced
}

type reserveChoiceSpec struct {
	model   string
	harness core.HarnessKind
}

func reserveRole(name string, choices ...reserveChoiceSpec) ReserveRoleInput {
	input := ReserveRoleInput{Role: name}
	for _, choice := range choices {
		harness := choice.harness
		input.Choices = append(input.Choices, ReserveRoleChoice{Harness: &harness, Model: choice.model})
	}
	return input
}

// reserveRoleAny is a role whose configured model may run on any harness
// offering it.
func reserveRoleAny(name string, models ...string) ReserveRoleInput {
	input := ReserveRoleInput{Role: name}
	for _, model := range models {
		input.Choices = append(input.Choices, ReserveRoleChoice{Model: model})
	}
	return input
}

func TestSharedLoginReportsCoalesceIntoOnePhysicalPool(t *testing.T) {
	now := int64(10_000_000)
	reset := now + 3*86_400
	var profiles []ReserveProfileInput
	for _, id := range []string{"codex", "codex-review_arms_rql", "codex-review_arms_rql-2"} {
		profiles = append(profiles, subProfile(id, core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(0), &reset, nil)}, schedulerText("deadbeef"), reservePrice(200)))
	}
	resolution := ResolvePhysicalPools(profiles, now)
	if len(resolution.Pools) != 1 {
		t.Fatalf("pools = %+v", resolution.Pools)
	}
	pool := resolution.Pools[0]
	if pool.Identity.AccountKey != "acct:deadbeef" {
		t.Fatalf("account key = %s", pool.Identity.AccountKey)
	}
	if len(pool.MemberProfiles) != 3 {
		t.Fatalf("members = %v", pool.MemberProfiles)
	}
	// One pool means the account's refill is credited exactly once.
	for _, id := range []string{"codex", "codex-review_arms_rql", "codex-review_arms_rql-2"} {
		if got := resolution.ProfileToPool[NewProfilePoolKey(id, nil)]; got != pool.Identity {
			t.Fatalf("%s maps to %+v", id, got)
		}
	}
}

func TestSameResetAndReadingCoalesceWithoutAnAccountID(t *testing.T) {
	now := int64(10_000_000)
	reset := now + 86_400
	profiles := []ReserveProfileInput{
		subProfile("codex-a", core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveMeasuredWindow(597, 1000, reset)}, nil, reservePrice(200)),
		// 40.0% remaining within 0.5 points and 60s of codex-a.
		subProfile("codex-b", core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(40), reserveI64(reset+60), nil)}, nil, reservePrice(200)),
		// Same harness but a reset hours away: a different account.
		subProfile("codex-c", core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(40), reserveI64(reset+3600), nil)}, nil, reservePrice(200)),
		// A different harness never coalesces with a Codex reading.
		subProfile("claude-a", core.HarnessKindClaude, []string{"claude-opus-5-5"},
			[]wiretypes.QuotaWindow{reserveMeasuredWindow(597, 1000, reset)}, nil, reservePrice(200)),
	}
	resolution := ResolvePhysicalPools(profiles, now)
	if len(resolution.Pools) != 3 {
		t.Fatalf("pools = %+v", resolution.Pools)
	}
	index := slices.IndexFunc(resolution.Pools, func(pool PhysicalPool) bool {
		return pool.Identity.AccountKey == "coalesced:Codex:codex-a"
	})
	if index < 0 {
		t.Fatalf("coalesced pool missing: %+v", resolution.Pools)
	}
	if got := resolution.Pools[index].MemberProfiles; !slices.Equal(got, []string{"codex-a", "codex-b"}) {
		t.Fatalf("members = %v", got)
	}
	for _, c := range []struct{ id, key string }{{"codex-c", "profile:codex-c"}, {"claude-a", "profile:claude-a"}} {
		if got := resolution.ProfileToPool[NewProfilePoolKey(c.id, nil)].AccountKey; got != c.key {
			t.Fatalf("%s maps to %s", c.id, got)
		}
	}
}

const reserveTestNow int64 = 86_400 * 100_000

func planDemandBucket(role, profile, model string, hourStart int64, usd float64, pinned *string) store.HourlyRoleDemandBucket {
	return store.HourlyRoleDemandBucket{
		HourStartMs:     hourStart,
		ProfileID:       &profile,
		Role:            role,
		Model:           &model,
		PinnedSessionID: pinned,
		PricedUsd:       usd,
		PricedTurns:     1,
		UnpricedTurns:   0,
	}
}

// spreadBuckets is hourly buckets of usdPerHour spread over the trailing
// hours.
func spreadBuckets(role, profile, model string, usdPerHour float64, hours int64, pinned *string) []store.HourlyRoleDemandBucket {
	currentHour := reserveTestNow * 1000
	buckets := make([]store.HourlyRoleDemandBucket, 0, hours)
	for n := int64(0); n < hours; n++ {
		buckets = append(buckets, planDemandBucket(role, profile, model, currentHour-n*core.HourMs, usdPerHour, pinned))
	}
	return buckets
}

type reserveBudgetSpec struct {
	provider string
	price    *uint32
	budget   float64
}

func reserveBudgets(entries ...reserveBudgetSpec) map[EmpiricalBudgetKey]float64 {
	budgets := map[EmpiricalBudgetKey]float64{}
	for _, entry := range entries {
		budgets[NewEmpiricalBudgetKey(entry.provider, entry.price)] = entry.budget
	}
	return budgets
}

func mustPoolOf(t testing.TB, plan *CrossRoleReservePlan, id string, scope *string) PoolIdentity {
	t.Helper()
	identity, ok := plan.PoolIdentityForProfile(id, scope)
	if !ok {
		t.Fatalf("%s has no pool", id)
	}
	return identity
}

func mustReserved(t testing.TB, plan *CrossRoleReservePlan, pool PoolIdentity) float64 {
	t.Helper()
	allocation, ok := plan.Pools[pool]
	if !ok {
		t.Fatalf("no allocation for %+v", pool)
	}
	return allocation.TotalReservedPct
}

func TestShortageWeekReservesOpenaiFullyForSubscriptionOnlyRoles(t *testing.T) {
	codex := []string{"codex", "codex2", "codex3", "codex4", "codex5", "codex6"}
	resets := []int64{12, 24, 48, 72, 144, 96}
	remaining := []uint8{0, 10, 0, 0, 51, 0}
	var profiles []ReserveProfileInput
	for i, id := range codex {
		profiles = append(profiles, subProfile(id, core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(remaining[i]), reserveI64(reserveTestNow+resets[i]*3600), nil)},
			schedulerText("hash-"+id), reservePrice(200)))
	}
	profiles = append(profiles,
		subProfile("kimi", core.HarnessKindKimi, []string{"kimi-k3.1-pro"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(67), reserveI64(reserveTestNow+120*3600), nil)}, nil, nil),
		apiProfile("dsh", core.HarnessKindDsh, []string{"deepseek-flash"}),
		subProfile("grok", core.HarnessKindGrok, []string{"grok-4.7"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), nil)}, nil, nil))
	roles := []ReserveRoleInput{
		reserveRole("primary", reserveChoiceSpec{"gpt-6.1-terra", core.HarnessKindCodex}),
		reserveRole("reviewer", reserveChoiceSpec{"gpt-6.1-terra", core.HarnessKindCodex}),
		reserveRole("straightforward",
			reserveChoiceSpec{"gpt-6.1-terra", core.HarnessKindCodex},
			reserveChoiceSpec{"grok-4.7", core.HarnessKindGrok}),
		reserveRole("subtle",
			reserveChoiceSpec{"kimi-k3.1-pro", core.HarnessKindKimi},
			reserveChoiceSpec{"deepseek-flash", core.HarnessKindDsh},
			reserveChoiceSpec{"gpt-6.1-terra", core.HarnessKindCodex}),
	}
	// Reviewer demand of $50/hour over the whole week: the pre-refill demand
	// (12h * $50 = $600) exceeds the $590 the two live accounts hold, so the
	// current cycles reserve fully.
	buckets := spreadBuckets("reviewer", "codex5", "gpt-6.1-terra", 50.0, 168, nil)
	plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
		map[ProfilePoolKey]map[int64]bool{},
		reserveBudgets(reserveBudgetSpec{"OpenAI", reservePrice(200), 1000.0}, reserveBudgetSpec{"xAI", nil, 500.0}),
		map[string]PinnedSession{}, 0.5, reserveTestNow)
	if plan.Status.Kind != ReserveSolveSolved {
		t.Fatalf("%+v", plan.Status)
	}
	var codexPools []PoolIdentity
	for _, id := range codex {
		codexPools = append(codexPools, PoolIdentity{AccountKey: "acct:hash-" + id})
	}
	codexGroup := NewProtectedGroupKey(codexPools...)
	if !requireMembership(t, plan.RoleMembership, "subtle").Equal(RoleReserveFlexible) {
		t.Fatalf("subtle = %+v", requireMembership(t, plan.RoleMembership, "subtle"))
	}
	for _, role := range []string{"primary", "orchestrator", "reviewer"} {
		if !requireMembership(t, plan.RoleMembership, role).Equal(RoleReserveProtected(codexGroup)) {
			t.Fatalf("%s = %+v", role, requireMembership(t, plan.RoleMembership, role))
		}
	}
	sfGroup := requireMembership(t, plan.RoleMembership, "straightforward")
	if !sfGroup.Protected {
		t.Fatal("straightforward must be protected")
	}
	for _, pool := range codexGroup {
		if !sfGroup.Group.Contains(pool) {
			t.Fatalf("straightforward lacks %+v", pool)
		}
	}
	if !sfGroup.Group.Contains(PoolIdentity{AccountKey: "profile:grok"}) {
		t.Fatal("straightforward lacks grok")
	}

	codex5 := mustPoolOf(t, &plan, "codex5", nil)
	codex2 := mustPoolOf(t, &plan, "codex2", nil)
	grok := mustPoolOf(t, &plan, "grok", nil)
	// The two live accounts reserve their full current cycles.
	reserved5 := mustReserved(t, &plan, codex5)
	reserved2 := mustReserved(t, &plan, codex2)
	if math.Abs(reserved5-50.0) >= 1e-6 {
		t.Fatalf("codex5 reserve %v", reserved5)
	}
	if math.Abs(reserved2-9.0) >= 1e-6 {
		t.Fatalf("codex2 reserve %v", reserved2)
	}
	// Flexible subtle sees every point of the OpenAI reserve; the protected
	// group sees none of its own.
	if got := plan.ReserveAgainst(codex5, RoleReserveFlexible); got != reserved5 {
		t.Fatalf("flexible codex5 = %v", got)
	}
	if got := plan.ReserveAgainst(codex2, RoleReserveFlexible); got != reserved2 {
		t.Fatalf("flexible codex2 = %v", got)
	}
	if got := plan.ReserveAgainst(codex5, RoleReserveProtected(codexGroup)); got != 0.0 {
		t.Fatalf("own group codex5 = %v", got)
	}
	// straightforward steers onto grok: no reserve there against its own
	// group, and the whole OpenAI reserve against it on codex pools.
	if got := plan.ReserveAgainst(grok, sfGroup); got != 0.0 {
		t.Fatalf("straightforward on grok = %v", got)
	}
	if got := plan.ReserveAgainst(codex5, sfGroup); got != reserved5 {
		t.Fatalf("straightforward on codex5 = %v", got)
	}
	// A shortage this deep reports a connected-component shortfall.
	if len(plan.ConnectedShortfallsUsd) == 0 {
		t.Fatal("no shortfall")
	}
}

func TestHealthyWeekReservesOnlyTheInflatedReviewerShare(t *testing.T) {
	codex := []string{"codex", "codex2", "codex3", "codex4", "codex5"}
	var profiles []ReserveProfileInput
	for _, id := range codex {
		profiles = append(profiles, subProfile(id, core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), nil)},
			schedulerText("hash-"+id), reservePrice(200)))
	}
	profiles = append(profiles,
		subProfile("kimi", core.HarnessKindKimi, []string{"kimi-k3.1-pro"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(67), reserveI64(reserveTestNow+120*3600), nil)}, nil, nil),
		apiProfile("dsh", core.HarnessKindDsh, []string{"deepseek-flash"}))
	roles := []ReserveRoleInput{
		reserveRole("primary", reserveChoiceSpec{"gpt-6.1-terra", core.HarnessKindCodex}),
		reserveRole("reviewer", reserveChoiceSpec{"gpt-6.1-terra", core.HarnessKindCodex}),
		reserveRole("subtle",
			reserveChoiceSpec{"kimi-k3.1-pro", core.HarnessKindKimi},
			reserveChoiceSpec{"deepseek-flash", core.HarnessKindDsh}),
	}
	// Reviewer at ~11% of the 5-account $5,000 pool: $550/week evenly.
	usdPerHour := 550.0 / 168.0
	buckets := spreadBuckets("reviewer", "codex5", "gpt-6.1-terra", usdPerHour, 168, nil)
	plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
		map[ProfilePoolKey]map[int64]bool{},
		reserveBudgets(reserveBudgetSpec{"OpenAI", reservePrice(200), 1000.0}),
		map[string]PinnedSession{}, 0.5, reserveTestNow)
	if plan.Status.Kind != ReserveSolveSolved {
		t.Fatalf("%+v", plan.Status)
	}
	if len(plan.ConnectedShortfallsUsd) != 0 {
		t.Fatalf("shortfalls = %+v", plan.ConnectedShortfallsUsd)
	}
	// k_eff = 1.5 at an 11% share: the pool reserves ~16.5% spread evenly
	// across the five equal accounts, leaving >60% surplus for subtle.
	for _, id := range codex {
		pool := mustPoolOf(t, &plan, id, nil)
		reserved := mustReserved(t, &plan, pool)
		if reserved < 13.0 || reserved > 17.0 {
			t.Fatalf("%s reserves %v%%", id, reserved)
		}
		if !(80.0-1.0-reserved > 60.0) {
			t.Fatalf("%s surplus", id)
		}
		if got := plan.ReserveAgainst(pool, RoleReserveFlexible); got != reserved {
			t.Fatalf("%s flexible = %v", id, got)
		}
	}
}

func TestPinnedLegacySessionReservesItsMovePeerSet(t *testing.T) {
	gemini := "gemini"
	profiles := []ReserveProfileInput{
		subProfile("gemini", core.HarnessKindAntigravity, []string{"gemini-4-neon"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), &gemini)}, schedulerText("hash-gemini"), nil),
		subProfile("gemini2", core.HarnessKindAntigravity, []string{"gemini-4-neon"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), &gemini)}, schedulerText("hash-gemini2"), nil),
		subProfile("codex5", core.HarnessKindCodex, []string{"gpt-6.1-sol"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), nil)}, schedulerText("hash-codex5"), reservePrice(200)),
	}
	roles := []ReserveRoleInput{
		reserveRole("primary", reserveChoiceSpec{"gpt-6.1-sol", core.HarnessKindCodex}),
		reserveRole("reviewer", reserveChoiceSpec{"gpt-6.1-sol", core.HarnessKindCodex}),
	}
	// The legacy orchestrator's turns stay out of Configured(primary): $200
	// pinned to gemini, $100 of ordinary primary demand on codex.
	buckets := spreadBuckets("orchestrator", "gemini", "gemini-4-neon", 200.0/168.0, 168, schedulerText("session-legacy"))
	buckets = append(buckets, spreadBuckets("primary", "codex5", "gpt-6.1-sol", 100.0/168.0, 168, nil)...)
	pinned := map[string]PinnedSession{"session-legacy": {ProfileID: "gemini", Model: schedulerText("gemini-4-neon")}}
	plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
		map[ProfilePoolKey]map[int64]bool{},
		reserveBudgets(reserveBudgetSpec{"Google", nil, 1000.0}, reserveBudgetSpec{"OpenAI", reservePrice(200), 1000.0}),
		pinned, 0.5, reserveTestNow)
	if plan.Status.Kind != ReserveSolveSolved {
		t.Fatalf("%+v", plan.Status)
	}
	// The pinned group covers the same-provider Move peer set.
	geminiPool := NewPoolIdentity("acct:hash-gemini", &gemini)
	gemini2Pool := NewPoolIdentity("acct:hash-gemini2", &gemini)
	pinnedGroup := NewProtectedGroupKey(geminiPool, gemini2Pool)
	// k_eff = 1.5 at a 10% share: $300 of demand, of which the pre-reset
	// 144/168 share ($257.14) reserves against the current cycles, split
	// evenly over the two equal Gemini accounts (12.857 points each).
	for _, pool := range []PoolIdentity{geminiPool, gemini2Pool} {
		reserved := mustReserved(t, &plan, pool)
		if math.Abs(reserved-12.857) >= 0.05 {
			t.Fatalf("%+v reserves %v", pool, reserved)
		}
		if got := plan.ReserveAgainst(pool, RoleReserveProtected(pinnedGroup)); got != 0.0 {
			t.Fatalf("%+v pinned = %v", pool, got)
		}
	}
	// Configured(primary) keeps only its own $100 -> $150 -> 12.857% of the
	// single codex pool's current cycle, unpolluted by the legacy session's
	// $200.
	codexPool := mustPoolOf(t, &plan, "codex5", nil)
	if reserved := mustReserved(t, &plan, codexPool); math.Abs(reserved-12.857) >= 0.05 {
		t.Fatalf("codex5 reserves %v", reserved)
	}
}

func TestAntigravityScopedPoolsAreIsolatedAndUnknownSupplyAddsNoCapacity(t *testing.T) {
	geminiScope, argonScope := "gemini,!argon", "argon"
	profiles := []ReserveProfileInput{
		subProfile("agy", core.HarnessKindAntigravity, []string{"gemini-4-neon", "argon-1"},
			[]wiretypes.QuotaWindow{
				reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), &geminiScope),
				reserveWeekWindow(reserveU8(50), reserveI64(reserveTestNow+144*3600), &argonScope),
			}, schedulerText("hash-agy"), nil),
		// A weekly reading with unknown remaining contributes no LP capacity
		// but still resolves to an identity.
		subProfile("kimi2", core.HarnessKindKimi, []string{"kimi-k3.1-pro"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(nil, nil, nil)}, nil, nil),
	}
	roles := []ReserveRoleInput{
		reserveRole("primary", reserveChoiceSpec{"argon-1", core.HarnessKindAntigravity}),
		reserveRole("reviewer", reserveChoiceSpec{"gemini-4-neon", core.HarnessKindAntigravity}),
	}
	buckets := spreadBuckets("primary", "agy", "argon-1", 100.0/168.0, 168, nil)
	buckets = append(buckets, spreadBuckets("reviewer", "agy", "gemini-4-neon", 200.0/168.0, 168, nil)...)
	plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
		map[ProfilePoolKey]map[int64]bool{},
		reserveBudgets(reserveBudgetSpec{"Google", nil, 1000.0}),
		map[string]PinnedSession{}, 0.5, reserveTestNow)
	if plan.Status.Kind != ReserveSolveSolved {
		t.Fatalf("%+v", plan.Status)
	}
	geminiPool := NewPoolIdentity("acct:hash-agy", &geminiScope)
	argonPool := NewPoolIdentity("acct:hash-agy", &argonScope)
	// The reviewer reserves only on the gemini scope (k=1.5, $300 of weekly
	// demand, of which the pre-reset 144/168 share reserves 25.7 points),
	// the primary only on the argon scope ($150 -> 12.86 points of the
	// 49-point cap).
	if reserved := mustReserved(t, &plan, geminiPool); math.Abs(reserved-25.714) >= 0.05 {
		t.Fatalf("gemini scope reserves %v", reserved)
	}
	if reserved := mustReserved(t, &plan, argonPool); math.Abs(reserved-12.857) >= 0.05 {
		t.Fatalf("argon scope reserves %v", reserved)
	}
	// The unknown kimi weekly window adds no LP pool and no reserve.
	kimiPool := mustPoolOf(t, &plan, "kimi2", nil)
	if _, ok := plan.Pools[kimiPool]; ok {
		t.Fatal("the unknown kimi window got an allocation")
	}
	if got := plan.ReserveAgainst(kimiPool, RoleReserveFlexible); got != 0.0 {
		t.Fatalf("kimi reserve = %v", got)
	}
}

// Hard-won: ac0842d: a configured model was pinned to one harness, so an
// alias offered by two harnesses left one of its pools unprotected and a
// paid fallback on another harness looked subscription-only.
func TestAliasesResolveAcrossHarnessesAndPaidFallbacksStayFlexible(t *testing.T) {
	reset := reserveTestNow + 144*3600
	claudeReport := reserveReport("claude", core.HarnessKindClaude,
		[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), &reset, nil)}, schedulerText("hash-claude"), reservePrice(200))
	agyReport := reserveReport("agy", core.HarnessKindAntigravity,
		[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), &reset, nil)}, schedulerText("hash-agy"), nil)
	profiles := []ReserveProfileInput{
		{
			ProfileID: "claude",
			Harness:   core.HarnessKindClaude,
			Models:    []core.SessionConfigChoice{reserveChoiceOf("opus", "Claude Opus 5.5")},
			Report:    &claudeReport,
		},
		{
			ProfileID: "agy",
			Harness:   core.HarnessKindAntigravity,
			Models:    []core.SessionConfigChoice{reserveChoiceOf("claude-opus-5-5", "Claude Opus 5.5")},
			Report:    &agyReport,
		},
		subProfile("codex", core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), &reset, nil)}, schedulerText("hash-codex"), reservePrice(200)),
		apiProfile("opencode", core.HarnessKindOpenCode, []string{"gpt-6.1-terra"}),
	}
	roles := []ReserveRoleInput{
		reserveRoleAny("subtle", "gpt-6.1-terra"),
		reserveRoleAny("oracle", "claude-opus-5-5"),
		{Role: "reviewer", Choices: []ReserveRoleChoice{{Model: "Claude Opus 5.5"}}},
	}
	plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), nil,
		map[ProfilePoolKey]map[int64]bool{}, map[EmpiricalBudgetKey]float64{}, map[string]PinnedSession{}, 0.5, reserveTestNow)
	both := NewProtectedGroupKey(PoolIdentity{AccountKey: "acct:hash-claude"}, PoolIdentity{AccountKey: "acct:hash-agy"})
	if !requireMembership(t, plan.RoleMembership, "oracle").Equal(RoleReserveProtected(both)) {
		t.Fatalf("oracle = %+v", requireMembership(t, plan.RoleMembership, "oracle"))
	}
	key := ReviewerLegKey{Model: "Claude Opus 5.5"}
	if membership, ok := plan.ReviewerLegMembership[key]; !ok || !membership.Equal(RoleReserveProtected(both)) {
		t.Fatalf("reviewer leg = %+v (%v)", membership, ok)
	}
	if !requireMembership(t, plan.RoleMembership, "subtle").Equal(RoleReserveFlexible) {
		t.Fatalf("an OpenCode paid fallback must make the role flexible: %+v", requireMembership(t, plan.RoleMembership, "subtle"))
	}
}

func TestDeepSeekValueCollisionDoesNotReserveKimiForSubtle(t *testing.T) {
	reset := reserveTestNow + 144*3600
	kimi := subProfile("kimi", core.HarnessKindKimi, []string{"kimi-code/k3.1-pro"},
		[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(100), reserveI64(reset), nil)},
		schedulerText("hash-kimi"), reservePrice(200))
	dsh := apiProfile("dsh", core.HarnessKindDsh, []string{"deepseek-flash"})
	dsh.Models = []core.SessionConfigChoice{reserveChoiceOf("deepseek-flash", "deepseek-flash")}
	minimax := subProfile("mcode", core.HarnessKindMcode, nil,
		[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(100), reserveI64(reset), nil)},
		schedulerText("hash-mcode"), reservePrice(200))
	minimax.Models = []core.SessionConfigChoice{reserveChoiceOf("m:minimax:deepseek-flash:v:thinking", "DeepSeek-Flash")}
	// Real config on master carries unqualified model strings (`Harness == nil`).
	roles := []ReserveRoleInput{reserveRoleAny("subtle", "kimi-code/k3.1-pro", "deepseek-flash")}
	buckets := spreadBuckets("subtle", "kimi", "kimi-code/k3.1-pro", 10.0, 168, nil)
	for _, profiles := range [][]ReserveProfileInput{
		{kimi, dsh, minimax},
		{kimi, minimax, dsh},
	} {
		plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
			map[ProfilePoolKey]map[int64]bool{}, map[EmpiricalBudgetKey]float64{},
			map[string]PinnedSession{}, 0.5, reserveTestNow)
		if got := requireMembership(t, plan.RoleMembership, "subtle"); !got.Equal(RoleReserveFlexible) {
			t.Fatalf("profiles=%v: subtle = %+v, want Flexible", profiles, got)
		}
		kimiPool := mustPoolOf(t, &plan, "kimi", nil)
		if got := plan.ReserveAgainst(kimiPool, RoleReserveFlexible); got != 0 {
			t.Fatalf("profiles=%v: Kimi reserve = %v, want 0", profiles, got)
		}
	}
}

// Hard-won: ac0842d: a usage-priced reviewer leg's turns were added to the
// only protected reviewer leg because that leg was the sole protected key.
func TestPaidReviewerLegsDoNotInflateProtectedReviewerReserves(t *testing.T) {
	profiles := []ReserveProfileInput{
		subProfile("codex", core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), nil)}, schedulerText("hash-codex"), reservePrice(200)),
		apiProfile("dsh", core.HarnessKindDsh, []string{"deepseek-flash"}),
	}
	roles := []ReserveRoleInput{reserveRole("reviewer",
		reserveChoiceSpec{"gpt-6.1-terra", core.HarnessKindCodex},
		reserveChoiceSpec{"deepseek-flash", core.HarnessKindDsh})}
	build := func(buckets []store.HourlyRoleDemandBucket) CrossRoleReservePlan {
		return BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
			map[ProfilePoolKey]map[int64]bool{},
			reserveBudgets(reserveBudgetSpec{"OpenAI", reservePrice(200), 1000.0}),
			map[string]PinnedSession{}, 0.5, reserveTestNow)
	}
	codexPool := PoolIdentity{AccountKey: "acct:hash-codex"}
	plan := build(spreadBuckets("reviewer", "dsh", "deepseek-flash", 100.0, 168, nil))
	if allocation, ok := plan.Pools[codexPool]; ok && allocation.TotalReservedPct != 0.0 {
		t.Fatalf("paid reviewer demand must not reserve the Codex reviewer pool: %+v", allocation)
	}
	plan = build(spreadBuckets("reviewer", "codex", "gpt-6.1-terra", 100.0, 168, nil))
	if !(plan.Pools[codexPool].TotalReservedPct > 0.0) {
		t.Fatalf("Codex reviewer demand must still reserve its own pool: %+v", plan.Pools[codexPool])
	}
}

// Hard-won: ac0842d: a pinned orchestrator was excluded whenever any pool
// of its profile overlapped the current primary, dropping its own reserve.
func TestPinnedSessionScopesSelectOnlyItsOwnModelPools(t *testing.T) {
	reset := reserveTestNow + 144*3600
	gptScope, geminiScope := "claude,gpt", "gemini,!argon"
	report := reserveReport("agy", core.HarnessKindAntigravity, []wiretypes.QuotaWindow{
		reserveWeekWindow(reserveU8(80), &reset, &gptScope),
		reserveWeekWindow(reserveU8(80), &reset, &geminiScope),
	}, schedulerText("hash-agy"), nil)
	profiles := []ReserveProfileInput{{
		ProfileID: "agy",
		Harness:   core.HarnessKindAntigravity,
		Models: []core.SessionConfigChoice{
			reserveChoiceOf("gpt-6.1-sol", "GPT-6.1 Sol"),
			reserveChoiceOf("gemini-4-neon", "Gemini 4 Neon"),
		},
		Report: &report,
	}}
	roles := []ReserveRoleInput{reserveRoleAny("primary", "gpt-6.1-sol")}
	pinned := map[string]PinnedSession{"session-gemini": {ProfileID: "agy", Model: schedulerText("gemini-4-neon")}}
	buckets := spreadBuckets("orchestrator", "agy", "gemini-4-neon", 200.0/168.0, 168, schedulerText("session-gemini"))
	buckets = append(buckets, spreadBuckets("primary", "agy", "gpt-6.1-sol", 100.0/168.0, 168, nil)...)
	build := func(buckets []store.HourlyRoleDemandBucket, pinned map[string]PinnedSession) CrossRoleReservePlan {
		return BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
			map[ProfilePoolKey]map[int64]bool{},
			reserveBudgets(reserveBudgetSpec{"Google", nil, 1000.0}),
			pinned, 0.5, reserveTestNow)
	}
	plan := build(buckets, pinned)
	gptPool := NewPoolIdentity("acct:hash-agy", &gptScope)
	geminiPool := NewPoolIdentity("acct:hash-agy", &geminiScope)
	if !requireMembership(t, plan.RoleMembership, "primary").Equal(RoleReserveProtected(NewProtectedGroupKey(gptPool))) {
		t.Fatalf("only the claude,gpt scope offers the configured primary model: %+v", requireMembership(t, plan.RoleMembership, "primary"))
	}
	if membership, ok := plan.PinnedSessionMembership["session-gemini"]; !ok || !membership.Equal(RoleReserveProtected(NewProtectedGroupKey(geminiPool))) {
		t.Fatalf("the pinned Gemini orchestrator reserves its own scoped pool: %+v", membership)
	}
	if !(mustReserved(t, &plan, geminiPool) > 0.0) {
		t.Fatal("the pinned session's Gemini turns reserve the Gemini scope")
	}
	baseline := build(spreadBuckets("primary", "agy", "gpt-6.1-sol", 100.0/168.0, 168, nil), map[string]PinnedSession{})
	if math.Abs(mustReserved(t, &plan, gptPool)-mustReserved(t, &baseline, gptPool)) >= 1e-9 {
		t.Fatalf("the pinned orchestrator's turns must not be folded into primary: %v vs %v",
			mustReserved(t, &plan, gptPool), mustReserved(t, &baseline, gptPool))
	}
}

// reserveRoleWithEffort is a role whose single model choice may run on any
// harness offering it.
func reserveRoleWithEffort(name, model string, effort *string) ReserveRoleInput {
	return ReserveRoleInput{Role: name, Choices: []ReserveRoleChoice{{Model: model, Effort: effort}}}
}

// Hard-won: a1d2df9: a paid fallback that cannot serve the configured
// effort still made a subscription-only role Flexible.
func TestAPaidFallbackWithoutTheConfiguredEffortKeepsTheRoleProtected(t *testing.T) {
	reset := reserveTestNow + 5*86_400
	dsh := apiProfile("dsh", core.HarnessKindDsh, []string{"gpt-6.1-terra"})
	dsh.ModelEfforts = map[string][]string{"gpt-6.1-terra": {"low", "medium"}}
	profiles := []ReserveProfileInput{
		subProfile("codex", core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(50), &reset, nil)}, schedulerText("hash-codex"), reservePrice(200)),
		dsh,
	}
	codexPool := PoolIdentity{AccountKey: "acct:hash-codex"}
	planFor := func(effort *string) CrossRoleReservePlan {
		return BuildCrossRoleReservePlan([]ReserveRoleInput{reserveRoleWithEffort("primary", "gpt-6.1-terra", effort)},
			profiles, PowerRankingSnapshotBaseline(), nil, map[ProfilePoolKey]map[int64]bool{},
			map[EmpiricalBudgetKey]float64{}, map[string]PinnedSession{}, 0.5, reserveTestNow)
	}
	if got := requireMembership(t, planFor(schedulerText("xhigh")).RoleMembership, "primary"); !got.Equal(RoleReserveProtected(NewProtectedGroupKey(codexPool))) {
		t.Fatalf("a paid fallback with no xhigh effort is not a paid fallback: %+v", got)
	}
	for _, effort := range []*string{schedulerText("medium"), nil} {
		if got := requireMembership(t, planFor(effort).RoleMembership, "primary"); !got.Equal(RoleReserveFlexible) {
			t.Fatalf("%v is served by the paid fallback: %+v", effort, got)
		}
	}
}

// Hard-won: a1d2df9: a pool's first advertised model with API-only pricing
// stopped the weekly-budget search, excluding the pool from LP supply.
func TestAPoolFindsAWeeklyBudgetPastAModelWithOnlyAPIPricing(t *testing.T) {
	reset := reserveTestNow + 5*86_400
	// `muse-ember-1.0` sorts first and has an API rate but no weekly
	// subscription budget; the `opus` alias sorts after it and resolves to a
	// model that does have one.
	report := reserveReport("claude", core.HarnessKindClaude,
		[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(100), &reset, nil)}, schedulerText("hash-claude"), reservePrice(200))
	profiles := []ReserveProfileInput{{
		ProfileID: "claude",
		Harness:   core.HarnessKindClaude,
		Models: []core.SessionConfigChoice{
			reserveChoiceOf("muse-ember-1.0", "Muse Ember 1.0"),
			reserveChoiceOf("opus", "Claude Opus 5.5"),
		},
		Report: &report,
	}}
	roles := []ReserveRoleInput{reserveRole("primary", reserveChoiceSpec{"Claude Opus 5.5", core.HarnessKindClaude})}
	buckets := spreadBuckets("primary", "claude", "claude-opus-5-5", 20.0, 168, nil)
	plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
		map[ProfilePoolKey]map[int64]bool{}, map[EmpiricalBudgetKey]float64{}, map[string]PinnedSession{}, 0.5, reserveTestNow)
	if plan.Status.Kind != ReserveSolveSolved {
		t.Fatalf("%+v", plan.Status)
	}
	pool := mustPoolOf(t, &plan, "claude", nil)
	if !(mustReserved(t, &plan, pool) > 0.0) {
		t.Fatal("the pool with a valid weekly budget must still be reserved")
	}
}

// Hard-won: d1711baa8: a subscription with included weekly windows was
// treated as a paid fallback, draining no subscription balance and
// stripping protection from a subscription-only role.
func TestIncludedSubscriptionWindowsKeepCreditsFromFlexingARole(t *testing.T) {
	reset := reserveTestNow + 144*3600
	codexPool := PoolIdentity{AccountKey: "acct:hash-codex"}
	creditProfile := func(profileID string, windows []wiretypes.QuotaWindow) ReserveProfileInput {
		profile := subProfile(profileID, core.HarnessKindCodex, []string{"gpt-6.1-terra"}, windows, schedulerText("hash-codex"), reservePrice(200))
		profile.MayConsumeCredits = true
		profile.Report.PaidCredits = &wiretypes.PaidCredits{Kind: wiretypes.PaidCreditsUnlimited}
		return profile
	}
	subscription := subProfile("codex-sub", core.HarnessKindCodex, []string{"gpt-6.1-terra"},
		[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), &reset, nil)}, schedulerText("hash-codex"), reservePrice(200))
	buckets := spreadBuckets("primary", "codex-sub", "gpt-6.1-terra", 50.0, 168, nil)
	planFor := func(profiles []ReserveProfileInput) CrossRoleReservePlan {
		return BuildCrossRoleReservePlan(
			[]ReserveRoleInput{reserveRole("primary", reserveChoiceSpec{"gpt-6.1-terra", core.HarnessKindCodex})},
			profiles, PowerRankingSnapshotBaseline(), buckets, map[ProfilePoolKey]map[int64]bool{},
			reserveBudgets(reserveBudgetSpec{"OpenAI", reservePrice(200), 1000.0}),
			map[string]PinnedSession{}, 0.5, reserveTestNow)
	}
	included := planFor([]ReserveProfileInput{creditProfile("codex-sub", []wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(40), &reset, nil)})})
	if got := requireMembership(t, included.RoleMembership, "primary"); !got.Equal(RoleReserveProtected(NewProtectedGroupKey(codexPool))) {
		t.Fatalf("a subscription with included windows stays protected despite usable credits: %+v", got)
	}
	if !(mustReserved(t, &included, codexPool) > 0.0) {
		t.Fatal("the protected role still reserves its own demand")
	}
	creditOnly := creditProfile("codex-credit", nil)
	if got := requireMembership(t, planFor([]ReserveProfileInput{subscription, creditOnly}).RoleMembership, "primary"); !got.Equal(RoleReserveFlexible) {
		t.Fatalf("a windowless credit-only profile is still a paid fallback: %+v", got)
	}
	usage := apiProfile("codex-api", core.HarnessKindCodex, []string{"gpt-6.1-terra"})
	if got := requireMembership(t, planFor([]ReserveProfileInput{subscription, usage}).RoleMembership, "primary"); !got.Equal(RoleReserveFlexible) {
		t.Fatalf("a usage-priced profile is still a paid fallback: %+v", got)
	}
}

// Hard-won: d1711baa8: `orchestrator` copied primary's membership
// wholesale, so a paid non-delegating choice made the orchestrator
// Flexible even though it can only run on the delegating subscription
// harness.
func TestOrchestratorResolvesOnlyOverDelegationCapableHarnesses(t *testing.T) {
	profiles := []ReserveProfileInput{
		apiProfile("kimi-paid", core.HarnessKindKimi, []string{"kimi-k3.1-pro"}),
		subProfile("agy", core.HarnessKindAntigravity, []string{"gemini-4-neon"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), nil)}, schedulerText("hash-agy"), nil),
	}
	roles := []ReserveRoleInput{reserveRole("primary",
		reserveChoiceSpec{"kimi-k3.1-pro", core.HarnessKindKimi},
		reserveChoiceSpec{"gemini-4-neon", core.HarnessKindAntigravity})}
	buckets := spreadBuckets("orchestrator", "agy", "gemini-4-neon", 200.0/168.0, 168, nil)
	plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
		map[ProfilePoolKey]map[int64]bool{}, reserveBudgets(reserveBudgetSpec{"Google", nil, 1000.0}),
		map[string]PinnedSession{}, 0.5, reserveTestNow)
	agyPool := PoolIdentity{AccountKey: "acct:hash-agy"}
	if got := requireMembership(t, plan.RoleMembership, "primary"); !got.Equal(RoleReserveFlexible) {
		t.Fatalf("the usage-priced Kimi choice makes primary paid-flexible: %+v", got)
	}
	if got := requireMembership(t, plan.RoleMembership, "orchestrator"); !got.Equal(RoleReserveProtected(NewProtectedGroupKey(agyPool))) {
		t.Fatalf("orchestrator can only run on the delegating Antigravity harness: %+v", got)
	}
	if !(mustReserved(t, &plan, agyPool) > 0.0) {
		t.Fatal("orchestrator turns reserve the Antigravity subscription")
	}
}

// Hard-won: d1711baa8: eligible primary pools came only from a Protected
// membership, so a flexible primary made every active primary session on a
// still-configured subscription pool look like a legacy pin.
func TestLegacyPinDetectionKeepsPoolsTheCurrentPrimaryStillOffers(t *testing.T) {
	reset := reserveTestNow + 144*3600
	profiles := []ReserveProfileInput{
		apiProfile("dsh", core.HarnessKindDsh, []string{"deepseek-flash"}),
		subProfile("codex", core.HarnessKindCodex, []string{"gpt-6.1-sol"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), &reset, nil)}, schedulerText("hash-codex"), reservePrice(200)),
		subProfile("agy", core.HarnessKindAntigravity, []string{"gemini-4-neon"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), &reset, nil)}, schedulerText("hash-agy"), nil),
	}
	roles := []ReserveRoleInput{reserveRole("primary",
		reserveChoiceSpec{"deepseek-flash", core.HarnessKindDsh},
		reserveChoiceSpec{"gpt-6.1-sol", core.HarnessKindCodex})}
	buckets := spreadBuckets("primary", "codex", "gpt-6.1-sol", 100.0/168.0, 168, schedulerText("session-primary"))
	buckets = append(buckets, spreadBuckets("orchestrator", "agy", "gemini-4-neon", 200.0/168.0, 168, schedulerText("session-legacy"))...)
	pinned := map[string]PinnedSession{
		"session-primary": {ProfileID: "codex", Model: schedulerText("gpt-6.1-sol")},
		"session-legacy":  {ProfileID: "agy", Model: schedulerText("gemini-4-neon")},
	}
	plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
		map[ProfilePoolKey]map[int64]bool{},
		reserveBudgets(reserveBudgetSpec{"OpenAI", reservePrice(200), 1000.0}, reserveBudgetSpec{"Google", nil, 1000.0}),
		pinned, 0.5, reserveTestNow)
	codexPool := PoolIdentity{AccountKey: "acct:hash-codex"}
	agyPool := PoolIdentity{AccountKey: "acct:hash-agy"}
	if got := requireMembership(t, plan.RoleMembership, "primary"); !got.Equal(RoleReserveFlexible) {
		t.Fatalf("primary = %+v", got)
	}
	if _, ok := plan.PinnedSessionMembership["session-primary"]; ok {
		t.Fatal("a primary session on a still-offered pool is not a legacy pin")
	}
	if allocation, ok := plan.Pools[codexPool]; ok && allocation.TotalReservedPct != 0.0 {
		t.Fatalf("the primary session on Codex must reserve none of its own pool: %+v", allocation)
	}
	if membership, ok := plan.PinnedSessionMembership["session-legacy"]; !ok || !membership.Equal(RoleReserveProtected(NewProtectedGroupKey(agyPool))) {
		t.Fatalf("a session on a pool the config no longer offers stays pinned: %+v", membership)
	}
	if !(mustReserved(t, &plan, agyPool) > 0.0) {
		t.Fatal("the legacy Antigravity session still reserves its own pool")
	}
}

// requireMembership is Rust's `role_membership[role]`, which panics when
// the role was never recorded; a plain Go index would return Flexible.
func requireMembership(t *testing.T, memberships map[string]RoleReserveMembership, role string) RoleReserveMembership {
	t.Helper()
	membership, ok := memberships[role]
	if !ok {
		t.Fatalf("no membership recorded for %s", role)
	}
	return membership
}

// Hard-won: live DSH/MiniMax DeepSeek-Flash catalogs made Kimi's subtle reserve look subscription-only.
func TestDeepSeekFlashHarnessCollisionDoesNotReserveKimi(t *testing.T) {
	kimi := subProfile("kimi", core.HarnessKindKimi, []string{"kimi-code/k3.1-pro"},
		[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(67), reserveI64(reserveTestNow+120*3600), nil)}, nil, nil)
	dsh := apiProfile("dsh", core.HarnessKindDsh, []string{"deepseek-flash"})
	dsh.Models[0].Name = "DeepSeek-Flash"
	mcode := apiProfile("mcode", core.HarnessKindMcode, []string{"m:minimax:deepseek-flash:v:thinking"})
	mcode.Models[0].Name = "DeepSeek-Flash"
	profiles := []ReserveProfileInput{kimi, dsh, mcode}
	dshHarness := core.HarnessKindDsh
	for _, tc := range []struct {
		name    string
		harness *core.HarnessKind
	}{
		{name: "dsh pinned", harness: &dshHarness},
		{name: "legacy unqualified", harness: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kimiHarness := core.HarnessKindKimi
			roles := []ReserveRoleInput{{Role: "subtle", Choices: []ReserveRoleChoice{
				{Harness: &kimiHarness, Model: "kimi-code/k3.1-pro"},
				{Harness: tc.harness, Model: "deepseek-flash"},
			}}}
			plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(),
				spreadBuckets("subtle", "kimi", "kimi-code/k3.1-pro", 100.0, 168, nil),
				map[ProfilePoolKey]map[int64]bool{}, map[EmpiricalBudgetKey]float64{}, map[string]PinnedSession{}, 0.5, reserveTestNow)
			if membership := requireMembership(t, plan.RoleMembership, "subtle"); membership.Protected {
				t.Fatalf("subtle = %+v", membership)
			}
			kimiPool := plan.ProfileToPool[NewProfilePoolKey("kimi", nil)]
			if got := plan.Pools[kimiPool].TotalReservedPct; got != 0 {
				t.Fatalf("Kimi weekly reserve = %v", got)
			}
		})
	}
}

func TestResolveCallerMembershipUsesRequestedHarnessAndEffortLeg(t *testing.T) {
	protectedPool := PoolIdentity{AccountKey: "protected"}
	highPool := PoolIdentity{AccountKey: "high"}
	maxPool := PoolIdentity{AccountKey: "max"}
	protected := RoleReserveProtected(NewProtectedGroupKey(protectedPool))
	high := RoleReserveProtected(NewProtectedGroupKey(highPool))
	max := RoleReserveProtected(NewProtectedGroupKey(maxPool))
	plan := CrossRoleReservePlan{ReviewerLegMembership: map[ReviewerLegKey]RoleReserveMembership{
		{Model: "claude-opus-5-5"}:                                                                   RoleReserveFlexible,
		{Harness: core.HarnessKindClaude, Model: "claude-opus-5-5"}:                                  protected,
		{Harness: core.HarnessKindClaude, Model: "claude-opus-5-5", Effort: "high", HasEffort: true}: high,
		{Harness: core.HarnessKindClaude, Model: "claude-opus-5-5", Effort: "max", HasEffort: true}:  max,
	}}
	snapshot := QuotaTelemetrySnapshot{WeeklyReserves: &plan}
	claude := core.HarnessKindClaude
	antigravity := core.HarnessKindAntigravity
	for _, tc := range []struct {
		name     string
		choice   core.SubagentChoice
		expected RoleReserveMembership
	}{
		{name: "unqualified flexible", choice: core.SubagentChoice{Model: "claude-opus-5-5"}, expected: RoleReserveFlexible},
		{name: "Claude protected", choice: core.SubagentChoice{Harness: &claude, Model: "claude-opus-5-5"}, expected: protected},
		{name: "high effort", choice: core.SubagentChoice{Harness: &claude, Model: "anthropic/claude-opus-5-5", Effort: schedulerText("high")}, expected: high},
		{name: "max effort", choice: core.SubagentChoice{Harness: &claude, Model: "claude-opus-5-5", Effort: schedulerText("max")}, expected: max},
		{name: "ad hoc Antigravity override", choice: core.SubagentChoice{Harness: &antigravity, Model: "claude-opus-5-5"}, expected: RoleReserveFlexible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := snapshot.ResolveCallerMembership("reviewer", &tc.choice, nil); !got.Equal(tc.expected) {
				t.Fatalf("membership = %+v, want %+v", got, tc.expected)
			}
		})
	}
}

func TestHistoricalReviewerDemandDoesNotCrossPinnedHarnesses(t *testing.T) {
	claude := subProfile("claude", core.HarnessKindClaude, []string{"claude-opus-5-5"},
		[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), nil)}, schedulerText("hash-claude"), reservePrice(200))
	profiles := []ReserveProfileInput{claude}
	roles := []ReserveRoleInput{reserveRole("reviewer", reserveChoiceSpec{"claude-opus-5-5", core.HarnessKindClaude})}
	build := func(model string, harness core.HarnessKind) CrossRoleReservePlan {
		buckets := spreadBuckets("reviewer", "claude", model, 100.0, 168, nil)
		for index := range buckets {
			buckets[index].Harness = core.CloneHarness(&harness)
		}
		return BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
			map[ProfilePoolKey]map[int64]bool{}, reserveBudgets(reserveBudgetSpec{"Anthropic", reservePrice(200), 1000.0}),
			map[string]PinnedSession{}, 0.5, reserveTestNow)
	}
	claudePool := PoolIdentity{AccountKey: "acct:hash-claude"}
	for _, model := range []string{"claude-opus-5-5", "unmatched-opus"} {
		plan := build(model, core.HarnessKindAntigravity)
		if got := plan.Pools[claudePool].TotalReservedPct; got != 0 {
			t.Fatalf("Antigravity %s charged Claude: %v", model, got)
		}
	}
	plan := build("claude-opus-5-5", core.HarnessKindClaude)
	if got := plan.Pools[claudePool].TotalReservedPct; !(got > 0) {
		t.Fatal("a matching Claude turn no longer reserves its own pool")
	}
}

func TestLegacyReviewerDemandIgnoresReusedProfileHarness(t *testing.T) {
	profiles := []ReserveProfileInput{
		subProfile("claude", core.HarnessKindClaude, []string{"claude-opus-5-5"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), nil)}, schedulerText("hash-claude"), reservePrice(200)),
		subProfile("reused", core.HarnessKindCodex, []string{"gpt-6.1-terra"},
			[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reserveTestNow+144*3600), nil)}, schedulerText("hash-codex"), reservePrice(200)),
	}
	roles := []ReserveRoleInput{reserveRole("reviewer", reserveChoiceSpec{"claude-opus-5-5", core.HarnessKindClaude}, reserveChoiceSpec{"gpt-6.1-terra", core.HarnessKindCodex})}
	buckets := spreadBuckets("reviewer", "reused", "claude-opus-5-5", 100.0, 168, nil)
	plan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), buckets,
		map[ProfilePoolKey]map[int64]bool{}, reserveBudgets(reserveBudgetSpec{"Anthropic", reservePrice(200), 1000}, reserveBudgetSpec{"OpenAI", reservePrice(200), 1000}),
		map[string]PinnedSession{}, 0.5, reserveTestNow)
	if got := plan.Pools[PoolIdentity{AccountKey: "acct:hash-claude"}].TotalReservedPct; got <= 0 {
		t.Fatalf("matching Claude reserve = %v", got)
	}
	if got := plan.Pools[PoolIdentity{AccountKey: "acct:hash-codex"}].TotalReservedPct; got != 0 {
		t.Fatalf("unrelated Codex reserve = %v", got)
	}
}

func TestReviewerSnapshotIdentityIsAuthoritativeAcrossDiscoveryRefresh(t *testing.T) {
	reset := reserveTestNow + 144*3600
	// Two separate reviewer legs: an unversioned "opus" leg backed by a paid
	// API profile, and a subscription "claude-opus-5-6" leg backed by Claude
	// whose live catalog now advertises {Value: "opus", Name: "Opus 5.6"}.
	paidOriginal := apiProfile("paid-opus", core.HarnessKindOpenCode, nil)
	paidOriginal.Models = []core.SessionConfigChoice{reserveChoiceOf("opus", "Opus")}
	claudeNew := subProfile("claude-new", core.HarnessKindClaude, nil,
		[]wiretypes.QuotaWindow{reserveWeekWindow(reserveU8(80), reserveI64(reset), nil)},
		schedulerText("hash-claude-new"), reservePrice(200))
	claudeNew.Models = []core.SessionConfigChoice{reserveChoiceOf("opus", "Opus 5.6")}
	profiles := []ReserveProfileInput{paidOriginal, claudeNew}
	roles := []ReserveRoleInput{reserveRole("reviewer",
		reserveChoiceSpec{"opus", core.HarnessKindOpenCode},
		reserveChoiceSpec{"claude-opus-5-6", core.HarnessKindClaude},
	)}

	// A turn whose turn-start snapshot recorded unversioned "opus" (without
	// a version in its label) must NOT be reinterpreted as "claude-opus-5-6"
	// by today's live catalog and must NOT inflate claude-new's reserve.
	snapshotBuckets := spreadBuckets("reviewer", "paid-opus", "opus", 100.0, 168, nil)
	for index := range snapshotBuckets {
		id := "opus"
		snapshotBuckets[index].ModelIdentity = &id
	}
	snapshotPlan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), snapshotBuckets,
		map[ProfilePoolKey]map[int64]bool{}, reserveBudgets(reserveBudgetSpec{"Anthropic", reservePrice(200), 1000}),
		map[string]PinnedSession{}, 0.5, reserveTestNow)
	claudeNewPool := PoolIdentity{AccountKey: "acct:hash-claude-new"}
	if got := snapshotPlan.Pools[claudeNewPool].TotalReservedPct; got != 0 {
		t.Fatalf("authoritative snapshot 'opus' shifted demand to claude-opus-5-6 leg: reserved=%v", got)
	}

	// By contrast, a pre-upgrade legacy bucket (ModelIdentity == nil) on Claude
	// still resolves through live catalog alias resolution onto claude-opus-5-6.
	claude := core.HarnessKindClaude
	legacyBuckets := spreadBuckets("reviewer", "claude-new", "opus", 100.0, 168, nil)
	for index := range legacyBuckets {
		legacyBuckets[index].Harness = &claude
	}
	legacyPlan := BuildCrossRoleReservePlan(roles, profiles, PowerRankingSnapshotBaseline(), legacyBuckets,
		map[ProfilePoolKey]map[int64]bool{}, reserveBudgets(reserveBudgetSpec{"Anthropic", reservePrice(200), 1000}),
		map[string]PinnedSession{}, 0.5, reserveTestNow)
	if got := legacyPlan.Pools[claudeNewPool].TotalReservedPct; got <= 0 {
		t.Fatalf("legacy pre-upgrade bucket should still resolve via live catalog: reserved=%v", got)
	}
}
