// Port of the tests in mj-tui/src/session_usage_report.rs.

package tui

import (
	"slices"
	"strings"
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

// Hard-won: review-group-3e97d4ef: daily balances were treated as weekly.
func TestUsageWeeklyProjectionRejectsDailyAndScopedLegacyWindows(t *testing.T) {
	weekly := false
	projection := core.ProfileQuotaProjection{
		ProfileID:        "p",
		WindowLabel:      "Daily",
		IsShortWindow:    false,
		IsWeeklyWindow:   &weekly,
		RemainingPercent: 20,
	}
	if isWeeklyProjection(&projection) {
		t.Fatal("a daily window flagged not weekly counted as weekly")
	}
	projection.IsWeeklyWindow = nil
	if isWeeklyProjection(&projection) {
		t.Fatal("a legacy daily window counted as weekly")
	}
	projection.WindowLabel = "Week (model)"
	if isWeeklyProjection(&projection) {
		t.Fatal("a legacy scoped weekly window counted as weekly")
	}
	projection.WindowLabel = "Week"
	if !isWeeklyProjection(&projection) {
		t.Fatal("a legacy weekly window did not count as weekly")
	}
	// Rust lowercases ASCII only, so a Kelvin sign is no K and this label
	// is not "week".
	projection.WindowLabel = "WEE\u212a"
	if isWeeklyProjection(&projection) {
		t.Fatal("a label lowercased beyond ASCII counted as weekly")
	}
}

func TestUsageForecastCountsUnusedInitialBalances(t *testing.T) {
	var staggered []usageForecastAccount
	for day := int64(1); day <= 6; day++ {
		reset := day * 86_400
		if day == 1 {
			reset = 112_320
		}
		staggered = append(staggered, usageForecastAccount{left: 11.0, reset: usageReset(reset), weight: 1.0})
	}
	for _, entry := range []struct {
		pace        uint64
		projections []usageForecastAccount
		want        string
	}{
		{54, staggered, "on pace · safe"},
		{54, []usageForecastAccount{{left: 11.0, reset: usageReset(86_400), weight: 1.0}}, "slack · ~3% unused"},
		{90, []usageForecastAccount{{left: 90.0, reset: usageReset(86_400), weight: 1.0}}, "slack · ~77% unused"},
		{60, []usageForecastAccount{{left: 100.0, reset: usageReset(604_800), weight: 1.0}}, "slack · ~40% unused"},
	} {
		if got, _ := forecast(entry.pace, entry.projections, 0); got != entry.want {
			t.Fatalf("forecast(%d, %v) = %q, want %q", entry.pace, entry.projections, got, entry.want)
		}
	}
}

func TestUsageStaggeredResetsChangePooledForecast(t *testing.T) {
	for _, entry := range []struct {
		pace        uint64
		projections []usageForecastAccount
		want        string
	}{
		{200, []usageForecastAccount{{left: 30.0, reset: usageReset(200_000), weight: 1.0}, {left: 30.0, reset: usageReset(200_000), weight: 1.0}}, "dry in 1d 1h"},
		{110, []usageForecastAccount{{left: 90.0, reset: usageReset(86_400), weight: 1.0}, {left: 90.0, reset: usageReset(345_600), weight: 1.0}}, "tight · safe 7d"},
		{120, nil, "over pace"},
	} {
		if got, _ := forecast(entry.pace, entry.projections, 0); got != entry.want {
			t.Fatalf("forecast(%d, %v) = %q, want %q", entry.pace, entry.projections, got, entry.want)
		}
	}
}

// A weekly pace inside the "safe" band still exhausts a nearly-empty tank
// long before its reset; the forecast must say so.
// Hard-won: review-group-e0d8539b: pace ≤ 105% short-circuited to "on pace · safe" without simulating exhaustion.
func TestUsageForecastReportsExhaustionAtASafePace(t *testing.T) {
	const now int64 = 1_700_000_000
	note, _ := forecast(100, []usageForecastAccount{{left: 10.0, reset: usageReset(now + 3*86_400), weight: 1.0}}, now)
	if !strings.HasPrefix(note, "dry in") {
		t.Fatalf("pace 100%% with 10%% left and a reset 3d away runs dry: %s", note)
	}
	if note, _ := forecast(100, []usageForecastAccount{{left: 0.0, reset: usageReset(now + 3*86_400), weight: 1.0}}, now); note != "dry now" {
		t.Fatalf("note = %q", note)
	}
	if note, _ := forecast(100, []usageForecastAccount{{left: 0.0, reset: usageReset(now + 86_400), weight: 1.0}, {left: 100.0, reset: nil, weight: 1.0}}, now); note == "dry now" {
		t.Fatalf("an account with no known reset still has balance: %q", note)
	}
}

func usageReset(at int64) *int64 { return &at }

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

func TestUsageMixedPlanPace(t *testing.T) {
	points, seconds := uint64(200), uint64(6048)
	mixed := core.ProfileQuotaUsage{ConsumedBasisPoints: &points, CoveredSeconds: &seconds, PlanWeights: &core.QuotaPlanWeights{PriceBasisPoints: 12000, PriceSeconds: 483840}}
	// The mixed profile has an $80 time-weighted price and 150% pace.
	got, _ := pace([]core.ProfileQuotaUsage{mixed}, seconds)
	if got == nil || *got != 150 {
		t.Fatalf("want 150%% pace, got %v", got)
	}
	otherPoints, price := uint64(100), uint32(100)
	peer := core.ProfileQuotaUsage{ConsumedBasisPoints: &otherPoints, MonthlyPriceUsd: &price}
	got, _ = pace([]core.ProfileQuotaUsage{mixed, peer, {Profile: "unmeasured"}}, seconds)
	if got == nil || *got != 122 {
		t.Fatalf("want 122%% pooled pace, got %v", got)
	}
}

func TestUsageClearsRemovedProfileOutsideSelection(t *testing.T) {
	d := dashboardWithSession(runningSession())
	name := "former"
	d.beginSessionUsageReport(&name)
	first, _, _ := d.SessionUsageRequest()
	d.ApplySessionUsageResult(first, core.SessionUsageReport{Profiles: []string{name}}, nil)
	dialog := d.mode.(ModeSessionUsageReport)
	if dialog.query.Profile == nil || !slices.Contains(dialog.profiles, name) {
		t.Fatal("removed profile with selected activity was lost")
	}
	d.ApplySessionUsageResult(first, core.SessionUsageReport{}, nil)
	next, query, _ := d.SessionUsageRequest()
	if next == first || query.Profile != nil || slices.Contains(dialog.profiles, name) {
		t.Fatal("stale selection did not reload without the removed profile")
	}
}

func TestUsageLiveBalanceDoesNotReclassifySelectedAPIHours(t *testing.T) {
	d := dashboardWithSession(runningSession())
	d.beginSessionUsageReport(nil)
	first, _, _ := d.SessionUsageRequest()
	d.ApplySessionUsageResult(first, core.SessionUsageReport{
		ProfileProviders: map[string]string{"p": "OpenAI"},
		QuotaUsage:       []core.ProfileQuotaUsage{{Profile: "p", NoAllowance: true}},
		QuotaProjections: []core.ProfileQuotaProjection{{ProfileID: "p", WindowLabel: "Weekly", RemainingPercent: 90}},
	}, nil)
	screen := strings.Join(drawn(d, 120, 36), "\n")
	if !strings.Contains(screen, "usage-billed") || strings.Contains(screen, "90% left") {
		t.Fatal(screen)
	}
}
