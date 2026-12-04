// Port of the tests in mj-tui/src/session_usage_report.rs.

package tui

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestUsageWeightedWeeklyPaceAndPartialCoverage(t *testing.T) {
	u64 := func(value uint64) *uint64 { return &value }
	u32 := func(value uint32) *uint32 { return &value }
	a := core.ProfileQuotaUsage{
		Profile:             "a",
		ConsumedBasisPoints: u64(10_000),
		CoveredSeconds:      u64(604_800),
		Partial:             false,
		MonthlyPriceUsd:     u32(100),
	}
	b := core.ProfileQuotaUsage{
		Profile:             "b",
		ConsumedBasisPoints: u64(10_000),
		CoveredSeconds:      u64(302_400),
		Partial:             false,
		MonthlyPriceUsd:     u32(300),
	}
	expect := func(quota []core.ProfileQuotaUsage, want uint64) {
		t.Helper()
		got, partial := pace(quota, 604_800)
		if got == nil || *got != want || !partial {
			t.Fatalf("pace = %v, %v; want %d, true", got, partial, want)
		}
	}
	expect([]core.ProfileQuotaUsage{a, b}, 175)
	b.MonthlyPriceUsd = nil
	expect([]core.ProfileQuotaUsage{a, b}, 150)
	b.CoveredSeconds = u64(59)
	expect([]core.ProfileQuotaUsage{a, b}, 100)
}

func TestUsageStaggeredResetsChangePooledForecast(t *testing.T) {
	for _, entry := range []struct {
		pace        uint64
		projections []usageForecastAccount
		want        string
	}{
		{200, []usageForecastAccount{{30.0, 200_000, 1.0}, {30.0, 200_000, 1.0}}, "dry in 1d 1h"},
		{110, []usageForecastAccount{{90.0, 86_400, 1.0}, {90.0, 345_600, 1.0}}, "tight · safe 7d"},
		{120, nil, "over pace"},
	} {
		if got := forecast(entry.pace, entry.projections, 0); got != entry.want {
			t.Fatalf("forecast(%d, %v) = %q, want %q", entry.pace, entry.projections, got, entry.want)
		}
	}
}

func TestUsageLargestRemainderKeepsRoleTotalsAndMeridianScale(t *testing.T) {
	if got := allocations([]uint64{1, 1, 1}, 100); !slices.Equal(got, []uint64{34, 33, 33}) {
		t.Fatalf("allocations = %v", got)
	}
	sum := uint64(0)
	for _, part := range allocations([]uint64{1, 2, 3}, 145) {
		sum += part
	}
	if sum != 145 {
		t.Fatalf("sum = %d", sum)
	}
	hundred := uint64(100)
	if got := []rune(meridian(&hundred, 25, false)); len(got) <= 12 || got[12] != '│' {
		t.Fatalf("meridian = %q", string(got))
	}
	if got := []rune(meridian(&hundred, 25, true)); len(got) <= 12 || got[12] != '┆' {
		t.Fatalf("thin meridian = %q", string(got))
	}
	ten := uint64(10)
	if got := meridian(&ten, 0, false); got != "" {
		t.Fatalf("empty meridian = %q", got)
	}
}
