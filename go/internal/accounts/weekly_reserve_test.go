// Port of the tests in mj-accounts/src/weekly_reserve.rs.

package accounts

import (
	"math"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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
