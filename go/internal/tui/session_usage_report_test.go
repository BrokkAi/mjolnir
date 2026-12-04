// Port of the tests in mj-tui/src/session_usage_report.rs.

package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestShortTerminalKeepsQuotaForecastWarningsVisibleWhenProviderRowsOverflow(t *testing.T) {
	providers := []string{
		"Codex $40 · ~20%",
		"Claude $30 · ~15%",
		"Kimi $10 · ~50%",
		"Gemini $5 · ~10%",
		"Weekly quota consumed in window · all account use",
	}
	const now int64 = 1_000_000
	projection := func(profile, label string, remaining uint8, resets int64, observed, sustainable, pace float64, exhausts int64) core.ProfileQuotaProjection {
		return core.ProfileQuotaProjection{
			ProfileID:                       profile,
			WindowLabel:                     label,
			RemainingPercent:                remaining,
			ResetsAtEpochSeconds:            &resets,
			ObservedPctPerHour:              &observed,
			SustainablePctPerHour:           &sustainable,
			PaceRatio:                       &pace,
			ProjectedExhaustionEpochSeconds: &exhausts,
		}
	}
	report := core.SessionUsageReport{
		QuotaProjections: []core.ProfileQuotaProjection{
			projection("codex2", "Week", 30, now+48*3600, 0.9, 0.625, 1.44, now+33*3600),
			projection("kimi", "5h", 12, now+3*3600, 10.0, 4.0, 2.5, now+4320),
		},
	}
	forecasts := quotaForecastLines(&report, now)
	// A tight budget (4 rows) cannot fit 5 provider lines and 3 forecast
	// lines; forecasts must stay visible with the worst pace first.
	lines := assembleSummaryLines(slices.Clone(providers), slices.Clone(forecasts), 4)
	if len(lines) != 4 {
		t.Fatalf("lines = %q", lines)
	}
	if !slices.Contains(lines, "Quota Pace & Forecast") {
		t.Fatalf("no forecast title: %q", lines)
	}
	kimi := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "kimi  5h") })
	codex := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "codex2  Week") })
	if kimi < 0 || codex < 0 || kimi >= codex {
		t.Fatalf("kimi at %d, codex2 at %d: %q", kimi, codex, lines)
	}

	// An even tighter budget (2 rows) still surfaces the worst warning.
	tight := assembleSummaryLines(providers, forecasts, 2)
	if len(tight) != 2 || !strings.HasPrefix(tight[0], "Quota Pace & Forecast") || !strings.HasPrefix(tight[1], "kimi  5h") {
		t.Fatalf("tight = %q", tight)
	}
}
