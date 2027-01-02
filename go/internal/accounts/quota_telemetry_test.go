// Port of the tests in mj-accounts/src/quota_telemetry.rs.

package accounts

import (
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestCellCostObservationMatchesUnknownEffortAndAggregatesNoneEffort(t *testing.T) {
	snapshot := QuotaTelemetrySnapshot{CellCosts: map[store.CellCostKey]store.CellCostObservation{}}
	for _, c := range []struct {
		effort      *string
		totalAPIUsd float64
		sampleCount int
	}{
		{nil, 2.0, 1},
		{schedulerText("high"), 6.0, 3},
		{schedulerText("low"), 10.0, 5},
	} {
		snapshot.CellCosts[store.NewHarnessCellCostKey("orchestrator", core.HarnessKindGrok, "grok-4.7", c.effort)] = store.CellCostObservation{
			TotalAPIUsd: c.totalAPIUsd,
			SampleCount: c.sampleCount,
		}
	}
	got := snapshot.CellCostObservation(" Supervisor ", core.HarnessKindGrok, " x-ai/grok-4.7 ", schedulerText(" HIGH "))
	if want := (store.CellCostObservation{TotalAPIUsd: 8.0, SampleCount: 4}); got == nil || *got != want {
		t.Fatalf("supervisor high = %+v", got)
	}
	got = snapshot.CellCostObservation("orchestrator", core.HarnessKindGrok, "grok-4.7", nil)
	if want := (store.CellCostObservation{TotalAPIUsd: 18.0, SampleCount: 9}); got == nil || *got != want {
		t.Fatalf("orchestrator any effort = %+v", got)
	}
}

// telemetryRemaining is an optional `(remaining, reset)` reading.
type telemetryRemaining struct {
	remaining uint8
	reset     *int64
}

func telemetrySampleReport(profileID string, ts uint64, remaining5h, remainingWeek *telemetryRemaining) wiretypes.ProfileQuota {
	windows := []wiretypes.QuotaWindow{}
	if remaining5h != nil {
		windows = append(windows, wiretypes.QuotaWindow{
			Label:                "5-hour",
			RemainingPercent:     schedulerU8(remaining5h.remaining),
			DurationSeconds:      schedulerI64(5 * 3600),
			ResetsAtEpochSeconds: remaining5h.reset,
		})
	}
	if remainingWeek != nil {
		windows = append(windows, wiretypes.QuotaWindow{
			Label:                "Week",
			RemainingPercent:     schedulerU8(remainingWeek.remaining),
			DurationSeconds:      schedulerI64(7 * 86_400),
			ResetsAtEpochSeconds: remainingWeek.reset,
		})
	}
	return wiretypes.ProfileQuota{
		ProfileID:               profileID,
		Harness:                 core.HarnessKindClaude,
		MonthlyPriceUsd:         schedulerU32(200),
		Windows:                 windows,
		RefreshedAtEpochSeconds: ts,
	}
}

func TestCorruptedIntervalsDoNotProduceNegativeOrInflatedVelocity(t *testing.T) {
	now := int64(1_000_000)
	reset := now + 4*3600
	history := []wiretypes.ProfileQuota{
		// Valid step: 10% -> 16% (+6% in 30 min = 12 %/hr)
		telemetrySampleReport("p1", uint64(now-3600), nil, &telemetryRemaining{90, schedulerI64(reset)}),
		telemetrySampleReport("p1", uint64(now-1800), nil, &telemetryRemaining{84, schedulerI64(reset)}),
		// Corrupted top-up: used drops 16% -> 4% (remaining jumps 84% -> 96%)
		telemetrySampleReport("p1", uint64(now-1200), nil, &telemetryRemaining{96, schedulerI64(reset)}),
		// Corrupted shifted deadline (> 120s shift): reset jumps by +600s
		telemetrySampleReport("p1", uint64(now-600), nil, &telemetryRemaining{80, schedulerI64(reset + 600)}),
		// Valid step after shift: 20% -> 22% (+2% in 10 min = 12 %/hr)
		telemetrySampleReport("p1", uint64(now), nil, &telemetryRemaining{78, schedulerI64(reset + 600)}),
	}
	telemetry := ComputeWindowTelemetry("p1", "id1", history, now)
	wt, ok := telemetry[NewWindowKey("p1", "id1", WindowKindLong, nil)]
	if !ok {
		t.Fatal("long window telemetry")
	}
	// Sum of valid deltas: 6% + 2% = 8% over 0.5h + (1/6)h = 2/3h => 12.0 %/hr
	if math.Abs(wt.Trailing60mPctPerHour-12.0) >= 1e-6 {
		t.Fatalf("expected 12.0 %%/hr, got %v", wt.Trailing60mPctPerHour)
	}
	if wt.SecondToLastCleanTs == nil || *wt.SecondToLastCleanTs != now-600 {
		t.Fatalf("second to last clean ts %v", wt.SecondToLastCleanTs)
	}
}

func TestFiveHourToWeeklyRatioIncludesZeroWeeklyDeltaPairsAndExcludesResets(t *testing.T) {
	start := uint64(1_000_000)
	readings := [][2]uint8{
		{100, 100},
		{95, 100},
		{90, 100},
		{86, 99},
		{100, 97},
		{94, 100},
	}
	history := []wiretypes.ProfileQuota{}
	for i, reading := range readings {
		history = append(history, telemetrySampleReport(
			"p1",
			start+uint64(i)*600,
			&telemetryRemaining{reading[0], nil},
			&telemetryRemaining{reading[1], nil},
		))
	}
	telemetry := ComputeWindowTelemetry("p1", "id1", history, int64(start)+3000)
	key := NewWindowKey("p1", "id1", WindowKindShort5h, nil)
	window, ok := telemetry[key]
	if !ok {
		t.Fatal("no short window telemetry")
	}
	if window.FiveHourToWeeklyRatio == nil {
		t.Fatal("called unwrap on a None ratio")
	}
	ratio := *window.FiveHourToWeeklyRatio
	if math.Abs(ratio-14.0) >= 1e-6 {
		t.Fatalf("got %v", ratio)
	}
}

func TestRatioLedgerPersistsAcrossIdleWindowAvoidsDoubleCountingAndRehydratesHourly(t *testing.T) {
	telemetryStore := NewQuotaTelemetryStore()
	t0 := uint64(1_000_000)
	sevenDaysAgo := t0 - RatioLookbackSeconds
	twoDaysAgo := t0 - 2*86_400
	key := NewWindowKey("p1", "id1", WindowKindShort5h, nil)
	profile := [2]string{key.ProfileID, key.CacheIdentity}
	report := func(ts uint64, short, week uint8) wiretypes.ProfileQuota {
		return telemetrySampleReport("p1", ts, &telemetryRemaining{short, nil}, &telemetryRemaining{week, nil})
	}
	history := []wiretypes.ProfileQuota{
		report(sevenDaysAgo, 100, 100),
		report(sevenDaysAgo+600, 85, 99),
		report(twoDaysAgo, 100, 100),
		report(twoDaysAgo+600, 95, 99),
		report(t0+100, 100, 100),
		report(t0+300, 95, 100),
		report(t0+900, 90, 99),
		report(t0+1500, 90, 98),
	}

	refresh := func(elapsed, lookback uint64, profiles [][2]string) QuotaTelemetrySnapshot {
		t.Helper()
		now := t0 + elapsed
		loads := 0
		err := telemetryStore.refreshFromStoreWithLoaders(
			profiles,
			int64(now),
			func(identity, profileID string, since uint64) ([]wiretypes.ProfileQuota, error) {
				loads++
				if profileID != profiles[0][0] || identity != profiles[0][1] {
					t.Fatalf("loaded (%s, %s), want %v", profileID, identity, profiles[0])
				}
				if since != now-lookback {
					t.Fatalf("since = %d, want %d", since, now-lookback)
				}
				rows := []wiretypes.ProfileQuota{}
				for _, row := range history {
					ts := row.RefreshedAtEpochSeconds
					if identity == "id1" && since <= ts && ts <= now {
						rows = append(rows, row)
					}
				}
				return rows, nil
			},
			func(int64) ([]store.RecentPlacementRow, error) { return []store.RecentPlacementRow{}, nil },
		)
		if err != nil {
			t.Fatalf("called unwrap on an error: %v", err)
		}
		if loads != 1 {
			t.Fatalf("duplicate profiles must share a single refresh: %d loads", loads)
		}
		return telemetryStore.Snapshot()
	}
	ratioOf := func(snapshot QuotaTelemetrySnapshot) *float64 {
		t.Helper()
		window, ok := snapshot.Windows[key]
		if !ok {
			t.Fatal("no short window telemetry")
		}
		return window.FiveHourToWeeklyRatio
	}
	expectRatio := func(got *float64, want float64) {
		t.Helper()
		if got == nil || *got != want {
			t.Fatalf("ratio = %v, want Some(%v)", got, want)
		}
	}

	profiles := [][2]string{profile}
	snapshot := refresh(0, RatioLookbackSeconds, profiles)
	short, ok := snapshot.Windows[key]
	if !ok {
		t.Fatal("no short window telemetry")
	}
	expectRatio(short.FiveHourToWeeklyRatio, 10.0)
	if short.Trailing60mPctPerHour != 0.0 {
		t.Fatalf("trailing = %v", short.Trailing60mPctPerHour)
	}
	if short.SecondToLastCleanTs != nil {
		t.Fatalf("second to last clean ts = %v", *short.SecondToLastCleanTs)
	}

	snapshot = refresh(600, HistoryLookbackSeconds, [][2]string{profile, profile})
	expectRatio(ratioOf(snapshot), 12.5)

	snapshot = refresh(1200, HistoryLookbackSeconds, profiles)
	expectRatio(ratioOf(snapshot), 10.0)

	// The oldest pair has aged out. The latest step advanced only the week.
	snapshot = refresh(3600, RatioLookbackSeconds, profiles)
	expectRatio(ratioOf(snapshot), 5.0)

	newProfile := [2]string{"p1", "id2"}
	snapshot = refresh(3610, RatioLookbackSeconds, [][2]string{newProfile})
	if len(snapshot.Windows) != 0 {
		t.Fatalf("windows = %+v", snapshot.Windows)
	}
	telemetryStore.mu.RLock()
	defer telemetryStore.mu.RUnlock()
	ledgerKeys := slices.Collect(maps.Keys(telemetryStore.inner.ratioLedgers))
	if !reflect.DeepEqual(ledgerKeys, [][2]string{newProfile}) {
		t.Fatalf("ratio ledgers = %v", ledgerKeys)
	}
}

func TestDrawAndReserveSerializesConcurrentDrawsReleasesOnDropAndDedupsRefresh(t *testing.T) {
	telemetryStore := NewQuotaTelemetryStore()
	now := int64(1_700_000_000)
	ranking := PowerRankingSnapshotBaseline()

	makeCandidate := func(id string, pct uint8) *ScheduledCandidate {
		return &ScheduledCandidate{
			ProfileID: id,
			Harness:   core.HarnessKindCodex,
			Model:     "gpt-5.4",
			Effort:    schedulerText("high"),
			Quota: CandidateQuota{
				Kind:            CandidateQuotaSubscription,
				MonthlyPriceUsd: schedulerU32(200),
				Windows: []wiretypes.QuotaWindow{{
					Label:                "weekly",
					RemainingPercent:     schedulerU8(pct),
					ResetsAtEpochSeconds: schedulerI64(now + 7*86400),
					DurationSeconds:      schedulerI64(7 * 86400),
				}},
				RefreshedAtEpochSeconds: uint64(now - 60),
			},
			CacheIdentity: schedulerText(id),
		}
	}
	subtle := schedulerText("subtle")

	// 1. Uncommitted reservation is released immediately on Drop.
	{
		candidates := []*ScheduledCandidate{makeCandidate("p1", 80)}
		reservation, err := DrawAndReserve(telemetryStore, &candidates, PlacementChild, subtle, nil, ranking, now)
		if err != nil || reservation == nil {
			t.Fatalf("reservation: %v %v", reservation, err)
		}
		if got := len(telemetryStore.Snapshot().RecentPlacements["p1"]); got != 1 {
			t.Fatalf("placements %d", got)
		}
		reservation.Release()
	}
	if got := len(telemetryStore.Snapshot().RecentPlacements["p1"]); got != 0 {
		t.Fatal("dropped reservation must be released immediately")
	}

	// 2. Concurrent draws serialize atomically and spill to peer once p1 is
	//    saturated.
	type drawn struct {
		profile     string
		reservation *PlacementReservation
	}
	var barrier sync.WaitGroup
	barrier.Add(2)
	results := make([]drawn, 2)
	var done sync.WaitGroup
	for index := range 2 {
		done.Go(func() {
			candidates := []*ScheduledCandidate{makeCandidate("p1", 3), makeCandidate("p2", 80)}
			barrier.Done()
			barrier.Wait()
			reservation, err := DrawAndReserve(telemetryStore, &candidates, PlacementChild, subtle, nil, PowerRankingSnapshotBaseline(), now)
			if err != nil || reservation == nil {
				t.Errorf("reservation: %v %v", reservation, err)
				return
			}
			results[index] = drawn{profile: candidates[0].ProfileID, reservation: reservation}
		})
	}
	done.Wait()
	if t.Failed() {
		t.FailNow()
	}
	// Commit one with a real session_id and verify refresh deduplicates it.
	// Rust takes the first result out of the vector and drops the rest,
	// which releases the other reservation.
	first := results[0]
	results[1].reservation.Release()
	first.reservation.Commit(schedulerText("sess-dedup-1"))
	if got := len(telemetryStore.Snapshot().RecentPlacements[first.profile]); got != 1 {
		t.Fatalf("placements %d", got)
	}

	// 3. ApplyStoreRefresh with the same session_id never double-counts.
	telemetryStore.ApplyStoreRefresh(map[WindowKey]WindowTelemetry{}, []store.RecentPlacementRow{{
		SessionID:             "sess-dedup-1",
		ProfileID:             first.profile,
		Category:              "subtle",
		CreatedAtEpochSeconds: now,
	}}, now-3600)
	if got := len(telemetryStore.Snapshot().RecentPlacements[first.profile]); got != 1 {
		t.Fatalf("committed_pending entry must be deduplicated by session_id on refresh: %d", got)
	}

	// A Move's destination reservation survives rows that still describe its
	// source, and rows with an older session creation timestamp.
	moved := NewQuotaTelemetryStore()
	candidates := []*ScheduledCandidate{makeCandidate("profile-b", 80)}
	reservation, err := DrawAndReserve(moved, &candidates, PlacementChild, schedulerText("primary"), nil, ranking, now)
	if err != nil || reservation == nil {
		t.Fatalf("reservation: %v %v", reservation, err)
	}
	reservation.Commit(schedulerText("moved-session"))
	for _, row := range []struct {
		profileID string
		createdAt int64
	}{{"profile-a", now - 30}, {"profile-b", now - 3600}} {
		moved.ApplyStoreRefresh(map[WindowKey]WindowTelemetry{}, []store.RecentPlacementRow{{
			SessionID:             "moved-session",
			ProfileID:             row.profileID,
			Category:              "primary",
			CreatedAtEpochSeconds: row.createdAt,
		}}, now-7200)
		want := 1
		if row.profileID == "profile-b" {
			want = 2
		}
		if got := len(moved.Snapshot().RecentPlacements["profile-b"]); got != want {
			t.Fatalf("destination reservation must survive source or older destination history: %s %d", row.profileID, got)
		}
	}
	moved.ApplyStoreRefresh(map[WindowKey]WindowTelemetry{}, []store.RecentPlacementRow{{
		SessionID:             "moved-session",
		ProfileID:             "profile-b",
		Category:              "primary",
		CreatedAtEpochSeconds: now,
	}}, now-7200)
	if got := len(moved.Snapshot().RecentPlacements["profile-b"]); got != 1 {
		t.Fatalf("placements %d", got)
	}
}

func TestWeeklyProjectionRequiresMeasuredCoverageAndUsesSevenDayRate(t *testing.T) {
	const now int64 = 1_000_000
	row := func(at int64, remaining uint8) wiretypes.ProfileQuota {
		return telemetrySampleReport("p", uint64(at), nil, &telemetryRemaining{remaining, schedulerI64(now + 86400)})
	}
	current := row(now, 20)
	telemetryStore := NewQuotaTelemetryStore()
	reports := []QuotaProjectionInput{{ProfileID: "p", Identity: "id", Report: current}}
	loader := func(history []wiretypes.ProfileQuota) func(string, string, uint64) ([]wiretypes.ProfileQuota, error) {
		return func(string, string, uint64) ([]wiretypes.ProfileQuota, error) { return slices.Clone(history), nil }
	}
	// Two readings over one hour cannot establish either weekly rate.
	sparse := []wiretypes.ProfileQuota{row(now-3600, 30), row(now, 20)}
	if err := telemetryStore.RefreshProjectionsWithLoader(reports, now, loader(sparse)); err != nil {
		t.Fatal(err)
	}
	if observed := telemetryStore.Snapshot().Projections[0].ObservedPctPerHour; observed != nil {
		t.Fatalf("observed = %v", *observed)
	}
	// A high final-hour rate must not be extrapolated across the week.
	covered := []wiretypes.ProfileQuota{row(now-24*3600, 44), row(now-3600, 30), row(now, 20)}
	if err := telemetryStore.RefreshProjectionsWithLoader(reports, now, loader(covered)); err != nil {
		t.Fatal(err)
	}
	projection := telemetryStore.Snapshot().Projections[0]
	if projection.IsShortWindow {
		t.Fatal("a weekly projection is marked short")
	}
	if projection.IsWeeklyWindow == nil || !*projection.IsWeeklyWindow {
		t.Fatalf("is_weekly_window = %v, want Some(true)", projection.IsWeeklyWindow)
	}
	if projection.ObservedPctPerHour == nil || !(math.Abs(*projection.ObservedPctPerHour-1.0) < 1e-9) {
		t.Fatalf("observed = %v", projection.ObservedPctPerHour)
	}
	if projection.PaceRatio == nil || !(math.Abs(*projection.PaceRatio-1.2) < 1e-9) {
		t.Fatalf("pace = %v", projection.PaceRatio)
	}

	// A scoped window must use its own rate, not the shared week's rate.
	scopedRow := func(at int64, shared, scoped uint8) wiretypes.ProfileQuota {
		report := row(at, shared)
		window := report.Windows[0]
		window.Label = "Week (scoped)"
		window.ModelScope = schedulerText("opus")
		window.RemainingPercent = schedulerU8(scoped)
		report.Windows = append(report.Windows, window)
		return report
	}
	history := []wiretypes.ProfileQuota{scopedRow(now-24*3600, 44, 80), scopedRow(now, 20, 68)}
	reports = []QuotaProjectionInput{{ProfileID: "p", Identity: "id", Report: history[1]}}
	if err := telemetryStore.RefreshProjectionsWithLoader(reports, now, loader(history)); err != nil {
		t.Fatal(err)
	}
	both := telemetrySampleReport("p", uint64(now),
		&telemetryRemaining{70, schedulerI64(now + 3600)},
		&telemetryRemaining{50, schedulerI64(now + 86400)})
	if err := telemetryStore.RefreshProjectionsWithLoader(
		[]QuotaProjectionInput{{ProfileID: "p", Identity: "id", Report: both}}, now, loader(nil)); err != nil {
		t.Fatal(err)
	}
	var kinds []bool
	for _, projection := range telemetryStore.Snapshot().Projections {
		kinds = append(kinds, projection.IsShortWindow)
	}
	if !slices.Equal(kinds, []bool{true, false}) {
		t.Fatalf("kinds = %v", kinds)
	}
	weeklyFlag := func(projection core.ProfileQuotaProjection) string {
		if projection.IsWeeklyWindow == nil {
			return "None"
		}
		return fmt.Sprintf("Some(%v)", *projection.IsWeeklyWindow)
	}
	var weeklyKinds []string
	for _, projection := range telemetryStore.Snapshot().Projections {
		weeklyKinds = append(weeklyKinds, weeklyFlag(projection))
	}
	if !slices.Equal(weeklyKinds, []string{"Some(false)", "Some(true)"}) {
		t.Fatalf("weekly kinds = %v", weeklyKinds)
	}
	daily := telemetrySampleReport("p", uint64(now), nil, &telemetryRemaining{50, nil})
	dailySeconds := int64(86_400)
	daily.Windows[0].DurationSeconds = &dailySeconds
	daily.Windows[0].Label = "Daily"
	if err := telemetryStore.RefreshProjectionsWithLoader(
		[]QuotaProjectionInput{{ProfileID: "p", Identity: "id", Report: daily}}, now, loader(nil)); err != nil {
		t.Fatal(err)
	}
	if got := weeklyFlag(telemetryStore.Snapshot().Projections[0]); got != "Some(false)" {
		t.Fatalf("daily is_weekly_window = %s", got)
	}
	if err := telemetryStore.RefreshProjectionsWithLoader(reports, now, loader(history)); err != nil {
		t.Fatal(err)
	}
	projections := telemetryStore.Snapshot().Projections
	if got := weeklyFlag(projections[1]); got != "Some(false)" {
		t.Fatalf("scoped is_weekly_window = %s", got)
	}
	if projections[0].ObservedPctPerHour == nil || !(math.Abs(*projections[0].ObservedPctPerHour-1.0) < 1e-9) {
		t.Fatalf("shared observed = %v", projections[0].ObservedPctPerHour)
	}
	if projections[1].ObservedPctPerHour == nil || !(math.Abs(*projections[1].ObservedPctPerHour-0.5) < 1e-9) {
		t.Fatalf("scoped observed = %v", projections[1].ObservedPctPerHour)
	}
}

func TestStaleLastGoodAnchorsExhaustionAndStampMatchingDropsMismatchedReadings(t *testing.T) {
	const observedAt int64 = 1_000_000
	reset := observedAt + 10*3600
	row := func(at int64, remaining uint8) wiretypes.ProfileQuota {
		return telemetrySampleReport("p", uint64(at), nil, &telemetryRemaining{remaining, schedulerI64(reset)})
	}
	// 10% left at observedAt with 5%/hr over the prior 10h: exhausts at
	// observedAt + 2h.
	history := []wiretypes.ProfileQuota{row(observedAt-10*3600, 60), row(observedAt, 10)}
	staleReport := []QuotaProjectionInput{{ProfileID: "p", Identity: "acct-a", Report: history[1]}}
	telemetryStore := NewQuotaTelemetryStore()
	loader := func(string, string, uint64) ([]wiretypes.ProfileQuota, error) { return slices.Clone(history), nil }

	// 30m later, exhaustion stays anchored to observedAt + 2h (never
	// pushed to now + 2h).
	if err := telemetryStore.RefreshProjectionsWithLoader(staleReport, observedAt+1800, loader); err != nil {
		t.Fatal(err)
	}
	projection := telemetryStore.Snapshot().Projections[0]
	if projection.ProjectedExhaustionEpochSeconds == nil || *projection.ProjectedExhaustionEpochSeconds != observedAt+2*3600 {
		t.Fatalf("exhaustion = %v", projection.ProjectedExhaustionEpochSeconds)
	}
	// Only the exact (cache_identity, refreshed_at) stamp matches.
	if got := telemetryStore.ProjectionsMatching(map[string]ProjectionStamp{"p": {"acct-a", uint64(observedAt)}}); len(got) != 1 {
		t.Fatalf("matching = %v", got)
	}
	if got := telemetryStore.ProjectionsMatching(map[string]ProjectionStamp{"p": {"acct-a", uint64(observedAt + 600)}}); len(got) != 0 {
		t.Fatalf("a later refresh matched: %v", got)
	}
	if got := telemetryStore.ProjectionsMatching(map[string]ProjectionStamp{"p": {"acct-b", uint64(observedAt)}}); len(got) != 0 {
		t.Fatalf("another identity matched: %v", got)
	}

	// 3h later (past observedAt + 2h), the stale forecast is suppressed
	// rather than drifted.
	if err := telemetryStore.RefreshProjectionsWithLoader(staleReport, observedAt+3*3600, loader); err != nil {
		t.Fatal(err)
	}
	stale := telemetryStore.Snapshot().Projections[0]
	if stale.ProjectedExhaustionEpochSeconds != nil || stale.PaceRatio != nil {
		t.Fatalf("stale forecast = %+v", stale)
	}

	// Count-based headroom below 0.5% (rounds to 0% for display) must keep
	// fractional headroom in forecast math instead of dropping the warning.
	countRow := func(at int64, used int64) wiretypes.ProfileQuota {
		report := telemetrySampleReport("p", uint64(at), nil, &telemetryRemaining{0, schedulerI64(reset)})
		report.Windows[0].RemainingPercent = nil
		report.Windows[0].Used = &used
		limit := int64(1000)
		report.Windows[0].Limit = &limit
		return report
	}
	countHistory := []wiretypes.ProfileQuota{countRow(observedAt-10*3600, 900), countRow(observedAt, 998)}
	countLoader := func(string, string, uint64) ([]wiretypes.ProfileQuota, error) { return slices.Clone(countHistory), nil }
	if err := telemetryStore.RefreshProjectionsWithLoader([]QuotaProjectionInput{{ProfileID: "p", Identity: "acct-a", Report: countHistory[1]}}, observedAt, countLoader); err != nil {
		t.Fatal(err)
	}
	fractional := telemetryStore.Snapshot().Projections[0]
	if fractional.RemainingPercent != 0 {
		t.Fatalf("remaining percent = %d", fractional.RemainingPercent)
	}
	if fractional.SustainablePctPerHour == nil || !(*fractional.SustainablePctPerHour > 0) {
		t.Fatalf("sustainable = %v", fractional.SustainablePctPerHour)
	}
	if fractional.PaceRatio == nil || !(*fractional.PaceRatio > 1.0) {
		t.Fatalf("pace = %v", fractional.PaceRatio)
	}
	if fractional.ProjectedExhaustionEpochSeconds == nil {
		t.Fatal("no projected exhaustion")
	}

	// Antigravity forecasts include the pool name from
	// ProfileQuota.WindowLabel.
	agy := telemetrySampleReport("agy", uint64(observedAt), nil, &telemetryRemaining{20, schedulerI64(reset)})
	agy.Harness = core.HarnessKindAntigravity
	agy.Windows[0].ModelScope = schedulerText("gemini")
	agyLoader := func(string, string, uint64) ([]wiretypes.ProfileQuota, error) {
		return []wiretypes.ProfileQuota{agy}, nil
	}
	if err := telemetryStore.RefreshProjectionsWithLoader([]QuotaProjectionInput{{ProfileID: "agy", Identity: "acct-agy", Report: agy}}, observedAt, agyLoader); err != nil {
		t.Fatal(err)
	}
	if label := telemetryStore.Snapshot().Projections[0].WindowLabel; label != "Week (Ge)" {
		t.Fatalf("label = %q", label)
	}
}

func TestDroppedPaidReservationDoesNotIncrementPaidSpillCounters(t *testing.T) {
	telemetryStore := NewQuotaTelemetryStore()
	ranking := PowerRankingSnapshotBaseline()
	paid := ScheduledCandidate{
		ProfileID: "dsf",
		Harness:   core.HarnessKindDsh,
		Model:     "deepseek-v4",
		Quota:     CandidateQuota{Kind: CandidateQuotaUsagePriced},
	}
	subtle := schedulerText("subtle")

	first := paid
	candidates := []*ScheduledCandidate{&first}
	dropped, err := DrawAndReserve(telemetryStore, &candidates, PlacementChild, subtle, nil, ranking, 1_000)
	if err != nil || dropped == nil {
		t.Fatalf("reservation = %v, %v", dropped, err)
	}
	dropped.Release()
	afterDrop := telemetryStore.Snapshot().PaidSpillCounters
	if afterDrop.TotalDraws != 0 || afterDrop.PaidSpillExhaustedOrAbsent != 0 {
		t.Fatalf("after drop = %+v", afterDrop)
	}

	second := paid
	candidates = []*ScheduledCandidate{&second}
	accepted, err := DrawAndReserve(telemetryStore, &candidates, PlacementChild, subtle, nil, ranking, 1_001)
	if err != nil || accepted == nil {
		t.Fatalf("reservation = %v, %v", accepted, err)
	}
	session := "sess-1"
	accepted.Commit(&session)
	// Repeated commits stay idempotent.
	accepted.Commit(&session)
	afterCommit := telemetryStore.Snapshot().PaidSpillCounters
	if afterCommit.TotalDraws != 1 || afterCommit.PaidSpillExhaustedOrAbsent != 1 {
		t.Fatalf("after commit = %+v", afterCommit)
	}
}

func TestWeeklyConsumptionClipsSpansAndNeverTurnsUnmeasurableIntoZero(t *testing.T) {
	const T = int64(1_000_000)
	week := func(at int64, used uint8, reset *int64) wiretypes.ProfileQuota {
		return telemetrySampleReport("p1", uint64(T+at), nil, &telemetryRemaining{remaining: 100 - used, reset: reset})
	}
	at := func(value int64) *int64 { return &value }
	steady := at(T + 500_000)
	history := []wiretypes.ProfileQuota{
		week(0, 10, steady),
		week(3600, 20, steady),
		week(7200, 20, steady),
		week(10_800, 30, steady),
	}
	type measured struct {
		basisPoints uint64
		partial     bool
	}
	// (basis points, partial), or nil
	expect := func(history []wiretypes.ProfileQuota, since, until int64, want *measured) {
		t.Helper()
		got, ok := WeeklyConsumptionOver(history, T+since, T+until)
		switch {
		case want == nil && ok:
			t.Fatalf("%d..%d measured %+v, want None", since, until, got)
		case want != nil && (!ok || got.BasisPoints != want.basisPoints || got.Partial != want.partial):
			t.Fatalf("%d..%d = (%+v, %v), want %+v", since, until, got, ok, *want)
		}
	}
	some := func(points uint64, partial bool) *measured { return &measured{points, partial} }
	// Half of the first 10-point step and half of the last: 10%, with every
	// second of the span inside a measured interval.
	expect(history, 1800, 9000, some(1000, false))
	// A selected hour inside an idle interval measured no growth, not an
	// unknown.
	expect(history, 3600, 7200, some(0, false))
	gaps := []wiretypes.ProfileQuota{
		week(0, 10, steady),
		week(3600, 20, steady),
		week(7200, 30, steady),
		week(10_800, 40, steady),
	}
	expectSpans := func(history []wiretypes.ProfileQuota, spans [][2]int64, want measured) {
		t.Helper()
		got, ok := weeklyConsumptionInSpans(history, spans)
		if !ok || got.BasisPoints != want.basisPoints || got.Partial != want.partial {
			t.Fatalf("%v = (%+v, %v), want %+v", spans, got, ok, want)
		}
	}
	expectSpans(gaps, [][2]int64{{T, T + 3600}, {T + 7200, T + 10_800}}, measured{2000, false})
	expect(gaps, 0, 10_800, some(3000, false))
	// A probe interval crossing the artificial boundary between adjacent
	// selected hours covers both; it must not create a partial marker.
	crossingBoundary := []wiretypes.ProfileQuota{week(0, 10, steady), week(7200, 30, steady)}
	expectSpans(crossingBoundary, [][2]int64{{T, T + 3600}, {T + 3600, T + 7200}}, measured{2000, false})
	expectSpans(crossingBoundary, [][2]int64{{T, T + 3600}, {T + 7200, T + 10_800}}, measured{1000, true})
	empty, _ := WeeklyQuotaUsage([]QuotaUsageProfile{{ProfileID: "p1", KeepUnmeasured: true}}, nil, nil)
	if empty[0].ConsumedBasisPoints == nil || *empty[0].ConsumedBasisPoints != 0 {
		t.Fatalf("an empty selection consumed %v", empty[0].ConsumedBasisPoints)
	}
	if empty[0].CoveredSeconds == nil || *empty[0].CoveredSeconds != 0 {
		t.Fatalf("an empty selection covered %v", empty[0].CoveredSeconds)
	}
	identity := "id"
	get := func(spans [][2]int64) []core.ProfileQuotaUsage {
		profiles := []QuotaUsageProfile{{ProfileID: "p1", KeepUnmeasured: true, CacheIdentities: []string{identity}}}
		result, _ := weeklyQuotaUsageWithLoader(profiles, spans, func(string, string, uint64, uint64) ([]wiretypes.ProfileQuota, error) {
			return slices.Clone(history), nil
		})
		return result
	}
	for _, entry := range []struct {
		spans [][2]int64
		want  *uint64
	}{
		{[][2]int64{{(T + 1800) * 1000, (T+9000)*1000 - 1}}, telemetryU64(7200)},
		{[][2]int64{{(T - 1800) * 1000, (T+3600)*1000 - 1}}, telemetryU64(3600)},
		{[][2]int64{{(T - 10000) * 1000, (T-5000)*1000 - 1}}, nil},
	} {
		got := get(entry.spans)[0].CoveredSeconds
		if (got == nil) != (entry.want == nil) || (got != nil && *got != *entry.want) {
			t.Fatalf("%v: covered %v, want %v", entry.spans, got, entry.want)
		}
	}
	for _, entry := range []struct {
		since, until, want int64
	}{
		{T + 1800, T + 9000, 7200},
		{T - 1800, T + 3600, 3600},
	} {
		_, covered, ok := weeklyConsumptionWithCoverage(history, [][2]int64{{entry.since, entry.until}})
		if !ok || covered != entry.want {
			t.Fatalf("%d..%d: covered %d (%v), want %d", entry.since, entry.until, covered, ok, entry.want)
		}
	}
	if _, _, ok := weeklyConsumptionWithCoverage(history, [][2]int64{{T - 10000, T - 5000}}); ok {
		t.Fatal("a span before every reading measured coverage")
	}
	if empty[0].Partial {
		t.Fatal("an empty selection is not partial")
	}
	// Spans no probe pair covers are unknown, whichever side they fall on.
	expect(history, -10_000, -5_000, nil)
	expect(history, 20_000, 30_000, nil)
	// A span running past either end of the readings measures what they
	// cover and says it is partial: here the first and the last interval.
	expect(history, -1800, 3600, some(1000, true))
	expect(history, 9000, 20_000, some(500, true))
	// A failed probe inside an interval carries no reading, so the interval
	// spans it.
	failed := telemetrySampleReport("p1", uint64(T+1800), nil, nil)
	message := "provider down"
	failed.Error = &message
	failed.Windows = nil
	bridged := []wiretypes.ProfileQuota{week(0, 10, steady), failed, week(3600, 20, steady)}
	expect(bridged, 0, 3600, some(1000, false))

	// The weekly window reset at T+3000: the 5-point reading at T+4000 was
	// used after it, and the 90 before it is not attributable to any span.
	reset := at(T + 3000)
	afterReset := at(T + 3000 + 604_800)
	crossing := []wiretypes.ProfileQuota{week(0, 90, reset), week(4000, 5, afterReset)}
	expect(crossing, 0, 4000, some(500, true))
	expect(crossing, 3500, 4000, some(250, false))
	expect(crossing, 0, 3000, nil)
	// A counter left standing after its own deadline is no reading: it
	// cannot end an interval, so only the use before it is measured and the
	// elapsed part of the span is partial; with nothing before it, nothing is
	// measurable.
	stale := []wiretypes.ProfileQuota{week(4000, 40, reset), week(8000, 5, afterReset)}
	expect(stale, 4000, 8000, nil)
	standing := []wiretypes.ProfileQuota{
		week(0, 10, reset),
		week(2000, 15, reset),
		week(4000, 20, reset),
	}
	expect(standing, 0, 4000, some(500, true))
	expect(standing, 3000, 4000, nil)
	// Probes more than one weekly period apart hide whole cycles, so the
	// interval between them is not interpolated.
	weekS := wiretypes.WeeklyPeriodSeconds
	far := at(T + 3*weekS)
	apart := []wiretypes.ProfileQuota{week(0, 10, far), week(weekS+1, 40, far)}
	expect(apart, 0, weekS+1, nil)
	exactly := []wiretypes.ProfileQuota{week(0, 10, far), week(weekS, 40, far)}
	expect(exactly, 0, weekS, some(3000, false))
	// The report's span ends at an inclusive millisecond: a completed hour's
	// last second counts, so a probe pair across the next hour's start still
	// measures it.
	hourMs := int64(3_600_000)
	hourStartMs := telemetryDivEuclid(T*1000, hourMs)*hourMs + hourMs
	since, until := weeklyUsageSpan(hourStartMs, hourStartMs+hourMs-1)
	if since != hourStartMs/1000 || until != hourStartMs/1000+3600 {
		t.Fatalf("span (%d, %d)", since, until)
	}
	lastSecond := []wiretypes.ProfileQuota{
		telemetrySampleReport("p1", uint64(until-1), nil, &telemetryRemaining{remaining: 90, reset: steady}),
		telemetrySampleReport("p1", uint64(until), nil, &telemetryRemaining{remaining: 80, reset: steady}),
	}
	if got, ok := WeeklyConsumptionOver(lastSecond, since, until); !ok || got.BasisPoints != 1000 || !got.Partial {
		t.Fatalf("last second = (%+v, %v)", got, ok)
	}

	// A deadline that moved before it elapsed is provider jitter, and a fall
	// in use with the same deadline is a top-up: neither is use.
	jitter := []wiretypes.ProfileQuota{week(0, 10, steady), week(3600, 20, at(T+500_900))}
	expect(jitter, 0, 3600, nil)
	topUp := []wiretypes.ProfileQuota{week(0, 20, steady), week(3600, 10, steady)}
	expect(topUp, 0, 3600, nil)
	// An unreadable interval beside a readable one leaves the span partial
	// and keeps the readable part's use.
	mixed := []wiretypes.ProfileQuota{
		week(0, 10, steady),
		week(3600, 20, at(T+500_900)),
		week(7200, 25, at(T+500_900)),
	}
	expect(mixed, 0, 7200, some(500, true))

	// Only the unscoped weekly allowance counts: a 5-hour window, a
	// model-scoped weekly window or a month window is another allowance, and
	// a probe carrying only those is no reading at the span's edge.
	fiveHour := []wiretypes.ProfileQuota{
		telemetrySampleReport("p1", uint64(T), &telemetryRemaining{remaining: 90, reset: steady}, nil),
		telemetrySampleReport("p1", uint64(T+3600), &telemetryRemaining{remaining: 80, reset: steady}, nil),
	}
	expect(fiveHour, 0, 3600, nil)
	for index := range fiveHour {
		if HasWeeklyReading(&fiveHour[index]) {
			t.Fatal("a 5-hour window read as weekly")
		}
	}
	scoped := week(0, 10, steady)
	fable := "fable"
	scoped.Windows[0].ModelScope = &fable
	if HasWeeklyReading(&scoped) {
		t.Fatal("a model-scoped window read as weekly")
	}
	expect([]wiretypes.ProfileQuota{scoped, week(3600, 20, steady)}, 0, 3600, nil)
	monthly := []wiretypes.ProfileQuota{week(0, 10, steady), week(3600, 20, steady)}
	for index := range monthly {
		monthly[index].Windows[0].Label = "Month"
		monthly[index].Windows[0].DurationSeconds = nil
	}
	expect(monthly, 0, 3600, nil)
	weekly := week(0, 10, steady)
	if !HasWeeklyReading(&weekly) {
		t.Fatal("a weekly window did not read as weekly")
	}
}

func telemetryU64(value uint64) *uint64 { return &value }

func TestAntigravityPrimaryWeeklyWindowPrefersGeminiScope(t *testing.T) {
	now := int64(1_795_860_635)
	reset := now + 4*86_400
	antigravityProbe := func(ts uint64, geminiScope string, geminiRemaining, claudeRemaining uint8) wiretypes.ProfileQuota {
		return wiretypes.ProfileQuota{
			ProfileID: "gemini",
			Harness:   core.HarnessKindAntigravity,
			Windows: []wiretypes.QuotaWindow{
				{
					Label:                "Week",
					RemainingPercent:     schedulerU8(claudeRemaining),
					DurationSeconds:      schedulerI64(wiretypes.WeeklyPeriodSeconds),
					ModelScope:           schedulerText("claude"),
					ResetsAtEpochSeconds: schedulerI64(reset),
				},
				{
					Label:                "Week",
					RemainingPercent:     schedulerU8(geminiRemaining),
					DurationSeconds:      schedulerI64(wiretypes.WeeklyPeriodSeconds),
					ModelScope:           schedulerText(geminiScope),
					ResetsAtEpochSeconds: schedulerI64(reset),
				},
				{
					Label:                "5H",
					RemainingPercent:     schedulerU8(95),
					DurationSeconds:      schedulerI64(18_000),
					ModelScope:           schedulerText(geminiScope),
					ResetsAtEpochSeconds: schedulerI64(now + 3*3600),
				},
			},
			RefreshedAtEpochSeconds: ts,
		}
	}
	for _, scope := range []string{"gemini", "gemini,!argon"} {
		history := []wiretypes.ProfileQuota{
			antigravityProbe(uint64(now-3600), scope, 80, 90),
			antigravityProbe(uint64(now), scope, 70, 50),
		}
		if !HasWeeklyReading(&history[0]) {
			t.Fatal("the gemini-scoped week is no weekly reading")
		}
		usage, covered, ok := weeklyConsumptionWithCoverage(history, [][2]int64{{now - 3600, now}})
		if !ok || usage.BasisPoints != 1_000 || covered != 3600 {
			t.Fatalf("usage %+v, covered %d, %v", usage, covered, ok)
		}

		telemetryStore := NewQuotaTelemetryStore()
		if err := telemetryStore.RefreshProjectionsWithLoader(
			[]QuotaProjectionInput{{ProfileID: "gemini", Identity: "id-gemini", Report: history[1]}}, now,
			func(string, string, uint64) ([]wiretypes.ProfileQuota, error) { return slices.Clone(history), nil }); err != nil {
			t.Fatal(err)
		}
		projections := telemetryStore.Snapshot().Projections
		find := func(name string, match func(core.ProfileQuotaProjection) bool) core.ProfileQuotaProjection {
			t.Helper()
			index := slices.IndexFunc(projections, match)
			if index < 0 {
				t.Fatalf("%s projection missing: %+v", name, projections)
			}
			return projections[index]
		}
		geminiWeek := find("Week (Ge)", func(p core.ProfileQuotaProjection) bool { return p.WindowLabel == "Week (Ge)" })
		claudeWeek := find("claude weekly", func(p core.ProfileQuotaProjection) bool {
			return strings.HasPrefix(p.WindowLabel, "Week") && p.WindowLabel != "Week (Ge)"
		})
		gemini5h := find("5H (Ge)", func(p core.ProfileQuotaProjection) bool { return p.WindowLabel == "5H (Ge)" })
		for _, entry := range []struct {
			name       string
			projection core.ProfileQuotaProjection
			want       bool
		}{{"Week (Ge)", geminiWeek, true}, {"claude week", claudeWeek, false}, {"5H (Ge)", gemini5h, false}} {
			if entry.projection.IsWeeklyWindow == nil || *entry.projection.IsWeeklyWindow != entry.want {
				t.Fatalf("%s is_weekly_window = %v, want Some(%v)", entry.name, entry.projection.IsWeeklyWindow, entry.want)
			}
		}
	}
}

func telemetryDemandBucket(hourStartMs int64, role string, pricedUsd float64, pricedTurns uint64) store.HourlyRoleDemandBucket {
	return store.HourlyRoleDemandBucket{
		HourStartMs:   hourStartMs,
		ProfileID:     schedulerText("codex"),
		Role:          role,
		Model:         schedulerText("gpt-6.2-sol"),
		PricedUsd:     pricedUsd,
		PricedTurns:   pricedTurns,
		UnpricedTurns: 0,
	}
}

func TestRoleDemandCacheFullLoadTailRefreshAndEviction(t *testing.T) {
	catalogs := core.ModelCatalogs{}
	hour := core.HourMs * 500_000 // an exact clock-hour boundary, in ms
	nowSeconds := hour/1000 + 600 // ten minutes into the hour
	telemetry := NewQuotaTelemetryStore()
	var calls [][2]int64

	// The first refresh loads the whole trailing 168 hours.
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(catalogs, nowSeconds, func(since, until int64, _ core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error) {
		calls = append(calls, [2]int64{since, until})
		return []store.HourlyRoleDemandBucket{
			telemetryDemandBucket(hour-200*core.HourMs, "subtle", 5.0, 1), // too old: evicted
			telemetryDemandBucket(hour-167*core.HourMs, "subtle", 3.0, 1),
			telemetryDemandBucket(hour-core.HourMs, "subtle", 2.0, 1),
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if want := [][2]int64{{nowSeconds*1000 - 168*core.HourMs, nowSeconds * 1000}}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	cache := telemetry.RoleDemandCache()
	if cache.LastFullLoadEpochSeconds == nil {
		t.Fatal("the full load was not recorded")
	}
	if keys, want := slices.Sorted(maps.Keys(cache.Hours)), []int64{hour - 167*core.HourMs, hour - core.HourMs}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("hours = %v, want %v", keys, want)
	}

	// A later refresh reloads only the trailing two hours, replacing the
	// previous hour when a late turn lands in it.
	laterSeconds := nowSeconds + 600
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(catalogs, laterSeconds, func(since, until int64, _ core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error) {
		calls = append(calls, [2]int64{since, until})
		return []store.HourlyRoleDemandBucket{
			telemetryDemandBucket(hour-core.HourMs, "subtle", 2.0, 1),
			telemetryDemandBucket(hour-core.HourMs, "reviewer", 1.0, 1), // the late turn
			telemetryDemandBucket(hour, "subtle", 0.5, 1),
		}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if want := [2]int64{hour - core.HourMs, laterSeconds * 1000}; calls[1] != want {
		t.Fatalf("second call = %v, want %v", calls[1], want)
	}
	cache = telemetry.RoleDemandCache()
	if keys, want := slices.Sorted(maps.Keys(cache.Hours)), []int64{hour - 167*core.HourMs, hour - core.HourMs, hour}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("hours = %v, want %v", keys, want)
	}
	previousHour := cache.Hours[hour-core.HourMs]
	if len(previousHour) != 2 {
		t.Fatalf("previous hour = %+v", previousHour)
	}
	if !slices.ContainsFunc(previousHour, func(bucket store.HourlyRoleDemandBucket) bool {
		return bucket.Role == "reviewer" && bucket.PricedTurns == 1
	}) {
		t.Fatalf("the late reviewer turn is missing: %+v", previousHour)
	}

	// Once the hour 167 hours back ages past the 168-hour cutoff, it is
	// evicted while newer hours stay.
	evictSeconds := (hour-167*core.HourMs)/1000 + 169*3600
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(catalogs, evictSeconds, func(int64, int64, core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error) {
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	cache = telemetry.RoleDemandCache()
	if _, ok := cache.Hours[hour-167*core.HourMs]; ok {
		t.Fatal("the hour 167 hours back was not evicted")
	}
	for key := range cache.Hours {
		if key < core.HourStartMs(evictSeconds*1000)-168*core.HourMs {
			t.Fatalf("hour %d is older than the cutoff", key)
		}
	}
}

func reserveRefreshReport(profile string, harness core.HarnessKind, remaining uint8, reset int64, price *uint32, identity *string, now int64) wiretypes.ProfileQuota {
	return wiretypes.ProfileQuota{
		AccountIdentityHash: identity,
		MonthlyPriceUsd:     price,
		ProfileID:           profile,
		Harness:             harness,
		Windows: []wiretypes.QuotaWindow{{
			Label:                "Week",
			RemainingPercent:     schedulerU8(remaining),
			DurationSeconds:      schedulerI64(7 * 86_400),
			ResetsAtEpochSeconds: schedulerI64(reset),
		}},
		RefreshedAtEpochSeconds: uint64(now),
	}
}

func reserveProbe(ts int64, remaining uint8, reset int64) wiretypes.ProfileQuota {
	if ts < 0 {
		panic("a probe time is never negative")
	}
	return wiretypes.ProfileQuota{
		ProfileID: "probe",
		Harness:   core.HarnessKindCodex,
		Windows: []wiretypes.QuotaWindow{{
			Label:                "Week",
			RemainingPercent:     schedulerU8(remaining),
			DurationSeconds:      schedulerI64(7 * 86_400),
			ResetsAtEpochSeconds: schedulerI64(reset),
		}},
		RefreshedAtEpochSeconds: uint64(ts),
	}
}

func reserveDemandBucket(hourStartMs int64, profile string, pricedUsd float64, pricedTurns, unpricedTurns uint64) store.HourlyRoleDemandBucket {
	return store.HourlyRoleDemandBucket{
		HourStartMs:   hourStartMs,
		ProfileID:     &profile,
		Role:          "primary",
		Model:         schedulerText("gpt-6.1-terra"),
		PricedUsd:     pricedUsd,
		PricedTurns:   pricedTurns,
		UnpricedTurns: unpricedTurns,
	}
}

func demandLoader(buckets []store.HourlyRoleDemandBucket) func(int64, int64, core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error) {
	return func(since, until int64, _ core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error) {
		var loaded []store.HourlyRoleDemandBucket
		for _, bucket := range buckets {
			if since <= bucket.HourStartMs && bucket.HourStartMs <= until {
				loaded = append(loaded, bucket)
			}
		}
		return loaded, nil
	}
}

func reserveChoice(model string) core.SessionConfigChoice {
	return core.SessionConfigChoice{Value: model, Name: model}
}

func reserveTestConfig(t *testing.T) core.Config {
	t.Helper()
	config := core.DefaultConfig()
	if config.Profiles == nil {
		config.Profiles = map[string]core.HarnessProfile{}
	}
	return config
}

func TestMuseAdaptersShareOneReservePoolWithoutAnEmail(t *testing.T) {
	now := int64(1_700_000_000)
	config := reserveTestConfig(t)
	home := t.TempDir()
	var reports []QuotaProjectionInput
	for _, kind := range []core.HarnessKind{core.HarnessKindMuse, core.HarnessKindMuseNative} {
		id := kind.ID()
		config.Profiles[id] = core.NewHarnessProfile(kind, home)
		report := reserveRefreshReport(id, kind, 50, now+86_400, nil, nil, now)
		reports = append(reports, QuotaProjectionInput{ProfileID: id, Report: report})
	}
	profiles := reserveProfiles(&config, nil, nil, reports)
	resolution := ResolvePhysicalPools(profiles, now)
	if len(resolution.Pools) != 1 || len(resolution.Pools[0].MemberProfiles) != 2 {
		t.Fatalf("adapters with the same home used separate pools: %+v", resolution.Pools)
	}
}

func TestRefreshProjectionsAndReservesPoolsSharedLoginsAndExcludesCensoredHours(t *testing.T) {
	now := int64(1_700_000_000)
	currentHour := core.HourStartMs(now * 1000)
	reset := now + 5*86_400
	config := reserveTestConfig(t)
	for _, entry := range []struct {
		id      string
		kind    core.HarnessKind
		enabled bool
	}{
		{"codex", core.HarnessKindCodex, true},
		{"codex-review", core.HarnessKindCodex, true},
		{"kimi", core.HarnessKindKimi, true},
		{"dsh", core.HarnessKindDsh, true},
	} {
		profile := core.NewHarnessProfile(entry.kind, "/home/"+entry.id)
		profile.Enabled = entry.enabled
		config.Profiles[entry.id] = profile
	}
	config.Subagents.Primary = []core.SubagentChoice{{Model: "gpt-6.1-terra"}}
	config.Subagents.Subtle = []core.SubagentChoice{{Model: "kimi-k3"}, {Model: "deepseek-flash"}}
	advertised := map[string][]core.SessionConfigChoice{
		"codex":        {reserveChoice("gpt-6.1-terra")},
		"codex-review": {reserveChoice("gpt-6.1-terra")},
		"kimi":         {reserveChoice("kimi-k3")},
		"dsh":          {reserveChoice("deepseek-flash")},
	}
	reports := []QuotaProjectionInput{
		{"codex", "identity-codex", reserveRefreshReport("codex", core.HarnessKindCodex, 50, reset, schedulerU32(200), schedulerText("shared-login"), now)},
		{"codex-review", "identity-codex-review", reserveRefreshReport("codex-review", core.HarnessKindCodex, 50, reset, schedulerU32(200), schedulerText("shared-login"), now)},
		{"kimi", "identity-kimi", reserveRefreshReport("kimi", core.HarnessKindKimi, 70, now+3*86_400, nil, nil, now)},
	}
	// Both profiles sharing the login report the same 40 points of weekly
	// consumption over the trailing week.
	cleanHistory := func() []wiretypes.ProfileQuota {
		return []wiretypes.ProfileQuota{reserveProbe(now-7*86_400, 90, reset), reserveProbe(now, 50, reset)}
	}
	kimiHistory := func() []wiretypes.ProfileQuota {
		return []wiretypes.ProfileQuota{reserveProbe(now-7*86_400, 100, now+3*86_400), reserveProbe(now, 70, now+3*86_400)}
	}
	// $400 booked on `codex` and $200 on `codex-review` over the 24
	// completed hours, all against one shared login: the summed USD pairs
	// with ONE 40-point weekly consumption. 600 / 0.40 = 1500 USD per 100%.
	// The current, still-running hour is outside the measured interval.
	var uniformDemand []store.HourlyRoleDemandBucket
	for back := int64(1); back <= 24; back++ {
		hour := currentHour - back*core.HourMs
		uniformDemand = append(uniformDemand,
			reserveDemandBucket(hour, "codex", 400.0/24.0, 1, 0),
			reserveDemandBucket(hour, "codex-review", 200.0/24.0, 1, 0))
	}
	loaderCalls := 0
	telemetryStore := NewQuotaTelemetryStore()
	powerRanking := PowerRankingSnapshotBaseline()
	pinned := map[string]PinnedSession{}
	request := ReserveRefreshInputs{
		Config:           &config,
		AdvertisedModels: advertised,
		PowerRanking:     powerRanking,
		PinnedSessions:   pinned,
		ReserveReports:   reports,
	}
	if err := telemetryStore.refreshProjectionsAndReservesWithLoaders(reports, now, request,
		func(_, profile string, _ uint64) ([]wiretypes.ProfileQuota, error) {
			loaderCalls++
			if profile == "codex" || profile == "codex-review" {
				return cleanHistory(), nil
			}
			return kimiHistory(), nil
		}, demandLoader(uniformDemand)); err != nil {
		t.Fatal(err)
	}
	if loaderCalls != 3 {
		t.Fatalf("one shared 7-day load per profile, never double-loaded: %d", loaderCalls)
	}
	snapshot := telemetryStore.Snapshot()
	plan := snapshot.WeeklyReserves
	empiricalBudget, ok := plan.EmpiricalBudgets[NewEmpiricalBudgetKey("OpenAI", schedulerU32(200))]
	if !ok {
		t.Fatal("OpenAI empirical budget")
	}
	if math.Abs(empiricalBudget-1500.0) >= 0.01 {
		t.Fatalf("the shared login contributes one 40-point consumption and the summed USD: %v", empiricalBudget)
	}
	codexPool, ok := plan.ProfileToPool[NewProfilePoolKey("codex", nil)]
	if !ok {
		t.Fatal("codex pool")
	}
	if shared, ok := plan.ProfileToPool[NewProfilePoolKey("codex-review", nil)]; !ok || shared != codexPool {
		t.Fatalf("shared pool = %+v", shared)
	}
	reservedPct := plan.Pools[codexPool].TotalReservedPct
	if reservedPct < 40.0 {
		t.Fatalf("protected demand fills the pool: %v", reservedPct)
	}
	index := slices.IndexFunc(snapshot.Projections, func(projection core.ProfileQuotaProjection) bool {
		return projection.ProfileID == "codex" && projection.IsWeeklyWindow != nil && *projection.IsWeeklyWindow
	})
	if index < 0 {
		t.Fatal("codex weekly projection")
	}
	if got := snapshot.Projections[index].ReservedPercent; got == nil || *got != uint8(math.Round(reservedPct)) {
		t.Fatalf("reserved percent = %v, want %v", got, math.Round(reservedPct))
	}

	// The reserve demotes the Codex pool, but it still has quota, so it is
	// drawn as an unsafe subscription before the paid API.
	candidates := []*ScheduledCandidate{
		{
			ProfileID: "codex",
			Harness:   core.HarnessKindCodex,
			Model:     "gpt-6.1-terra",
			Quota: CandidateQuota{
				Kind:            CandidateQuotaSubscription,
				MonthlyPriceUsd: schedulerU32(200),
				Windows: []wiretypes.QuotaWindow{{
					Label:                "Week",
					RemainingPercent:     schedulerU8(50),
					DurationSeconds:      schedulerI64(7 * 86_400),
					ResetsAtEpochSeconds: schedulerI64(reset),
				}},
				RefreshedAtEpochSeconds: uint64(now),
			},
			CacheIdentity: schedulerText("identity-codex"),
		},
		{
			ProfileID: "dsh",
			Harness:   core.HarnessKindDsh,
			Model:     "deepseek-flash",
			Quota:     CandidateQuota{Kind: CandidateQuotaUsagePriced},
		},
	}
	reservation, err := DrawAndReserve(telemetryStore, &candidates, PlacementChild, schedulerText("subtle"), nil, powerRanking, now)
	if err != nil {
		t.Fatal(err)
	}
	if reservation == nil {
		t.Fatal("a candidate is drawable")
	}
	if candidates[0].ProfileID != "codex" {
		t.Fatalf("the reserved subscription ranks before paid use: %s", candidates[0].ProfileID)
	}
	reservation.Commit(nil)
	counters := telemetryStore.Snapshot().PaidSpillCounters
	if counters.UnsafeSubFallback != 1 || counters.PaidSpillExhaustedOrAbsent != 0 {
		t.Fatalf("counters = %+v", counters)
	}

	// A censored trailing window: the account read 0% for five hours and
	// then 20% after a reset. Demand booked in the 0% hours must not inflate
	// the protected rate. Low priced-turn coverage skips empirical
	// calibration here, so the reserve stays far below the pool's cap and a
	// censoring failure would be visible.
	censoredHistory := func() []wiretypes.ProfileQuota {
		probes := []wiretypes.ProfileQuota{reserveProbe(now-7*86_400, 10, reset)}
		for back := int64(6); back >= 2; back-- {
			probes = append(probes, reserveProbe(currentHour/1000-back*3600+60, 0, reset))
		}
		return append(probes, reserveProbe(currentHour/1000-3600+60, 10, reset))
	}
	var quietDemand, spikeDemand []store.HourlyRoleDemandBucket
	for back := int64(0); back < 24; back++ {
		quietDemand = append(quietDemand, reserveDemandBucket(currentHour-back*core.HourMs, "codex", 0.1, 1, 0))
		usd := 0.1
		if back >= 2 && back <= 6 {
			usd = 5_000.0
		}
		spikeDemand = append(spikeDemand, reserveDemandBucket(currentHour-back*core.HourMs, "codex", usd, 1, 0))
	}
	var quietReserved *float64
	for _, run := range []struct {
		demand []store.HourlyRoleDemandBucket
		label  string
	}{{quietDemand, "quiet"}, {spikeDemand, "censored spike"}} {
		// A fresh store forces a full 168-hour demand load so the two runs
		// share no cached hourly buckets.
		fresh := NewQuotaTelemetryStore()
		if err := fresh.refreshProjectionsAndReservesWithLoaders(reports, now, request,
			func(string, string, uint64) ([]wiretypes.ProfileQuota, error) { return censoredHistory(), nil },
			demandLoader(run.demand)); err != nil {
			t.Fatal(err)
		}
		reserved := fresh.Snapshot().WeeklyReserves.Pools[codexPool].TotalReservedPct
		if quietReserved == nil {
			if !(reserved < 10.0) {
				t.Fatalf("the quiet reserve must stay below the cap, got %v", reserved)
			}
			quietReserved = &reserved
		} else if math.Abs(reserved-*quietReserved) >= 1.0 {
			t.Fatalf("%s: 5,000 USD booked in censored hours must not inflate the reserve (quiet %v, spike %v)", run.label, *quietReserved, reserved)
		}
	}
}

func scopedWeeklyProbe(profile string, harness core.HarnessKind, remaining uint8, reset int64, scope string, ts int64) wiretypes.ProfileQuota {
	if ts < 0 {
		panic("a probe time is never negative")
	}
	return wiretypes.ProfileQuota{
		MonthlyPriceUsd: schedulerU32(200),
		ProfileID:       profile,
		Harness:         harness,
		Windows: []wiretypes.QuotaWindow{{
			Label:                "Week",
			RemainingPercent:     schedulerU8(remaining),
			DurationSeconds:      schedulerI64(7 * 86_400),
			ModelScope:           &scope,
			ResetsAtEpochSeconds: schedulerI64(reset),
		}},
		RefreshedAtEpochSeconds: uint64(ts),
	}
}

func TestEmpiricalBudgetInputsAttributeUsdToExactlyOneScopedPool(t *testing.T) {
	now := int64(1_700_000_000)
	reset := now + 5*86_400
	config := reserveTestConfig(t)
	profile := core.NewHarnessProfile(core.HarnessKindAntigravity, "/home/agy")
	profile.Enabled = true
	config.Profiles["agy"] = profile
	advertised := map[string][]core.SessionConfigChoice{
		"agy": {reserveChoice("gemini-4-neon"), reserveChoice("gemini-4-argon")},
	}
	combined := func(remaining uint8, ts int64) wiretypes.ProfileQuota {
		probe := scopedWeeklyProbe("agy", core.HarnessKindAntigravity, remaining, reset, "gemini,!argon", ts)
		argon := probe.Windows[0]
		argon.ModelScope = schedulerText("argon,g1-pro")
		probe.Windows = append(probe.Windows, argon)
		return probe
	}
	histories := map[string][]wiretypes.ProfileQuota{"agy": {combined(90, now-7*86_400), combined(50, now)}}
	reports := []QuotaProjectionInput{{"agy", "identity-agy", combined(50, now)}}
	// The 24 completed hours lie inside the measured week; the current hour
	// is still running and was never measured.
	var demandBuckets []store.HourlyRoleDemandBucket
	for back := int64(1); back <= 24; back++ {
		hour := core.HourStartMs(now*1000) - back*core.HourMs
		neon := reserveDemandBucket(hour, "agy", 10.0, 1, 0)
		neon.Model = schedulerText("gemini-4-neon")
		argon := reserveDemandBucket(hour, "agy", 5.0, 1, 0)
		argon.Model = schedulerText("gemini-4-argon")
		demandBuckets = append(demandBuckets, neon, argon)
	}
	profiles := reserveProfiles(&config, advertised, map[string]map[string][]string{}, reports)
	resolution := ResolvePhysicalPools(profiles, now)
	if len(resolution.Pools) != 2 {
		t.Fatalf("one pool per scoped window: %+v", resolution.Pools)
	}
	inputs := empiricalBudgetInputs(&resolution, histories, demandBuckets, now)
	usdByScope := map[string]float64{}
	for index := 0; index < min(len(resolution.Pools), len(inputs)); index++ {
		usdByScope[resolution.Pools[index].Identity.ModelScope] = inputs[index].PricedUsd
	}
	if got := usdByScope["gemini,!argon"]; got != 240.0 {
		t.Fatalf("Gemini turns price only on the Gemini-scoped pool: %v", got)
	}
	if got := usdByScope["argon,g1-pro"]; got != 120.0 {
		t.Fatalf("Argon turns price only on the Argon-scoped pool: %v", got)
	}
	total := 0.0
	for _, input := range inputs {
		total += input.PricedUsd
	}
	if total != 360.0 {
		t.Fatalf("the profile's USD is counted once, never once per pool: %v", total)
	}
}

func TestReserveReportsKeepTransientLastGoodAndAPIEmptyWindows(t *testing.T) {
	now := int64(1_700_000_000)
	reset := now + 5*86_400
	config := reserveTestConfig(t)
	for _, entry := range []struct {
		id   string
		kind core.HarnessKind
	}{
		{"claude", core.HarnessKindClaude},
		{"codex", core.HarnessKindCodex},
		{"codex-api", core.HarnessKindCodex},
	} {
		profile := core.NewHarnessProfile(entry.kind, "/home/"+entry.id)
		profile.Enabled = true
		config.Profiles[entry.id] = profile
	}
	config.Subagents.Primary = []core.SubagentChoice{{Model: "claude-opus-5-5"}}
	config.Subagents.Subtle = []core.SubagentChoice{{Model: "gpt-6.1-terra"}}
	advertised := map[string][]core.SessionConfigChoice{
		"claude":    {reserveChoice("claude-opus-5-5")},
		"codex":     {reserveChoice("gpt-6.1-terra")},
		"codex-api": {reserveChoice("gpt-6.1-terra")},
	}
	// The projection reports are empty: every pool below comes from a
	// reserve report alone (a transient-error `last_good` and an API profile
	// whose windows are empty).
	apiReport := reserveRefreshReport("codex-api", core.HarnessKindCodex, 0, reset, nil, nil, now)
	apiReport.Windows = nil
	apiReport.Extra = schedulerText(wiretypes.APILabel)
	reserveReports := []QuotaProjectionInput{
		{"claude", "identity-claude", reserveRefreshReport("claude", core.HarnessKindClaude, 50, reset, schedulerU32(200), nil, now)},
		{"codex", "identity-codex", reserveRefreshReport("codex", core.HarnessKindCodex, 50, reset, schedulerU32(200), nil, now)},
		{"codex-api", "identity-codex-api", apiReport},
	}
	var demandBuckets []store.HourlyRoleDemandBucket
	for back := int64(0); back < 24; back++ {
		bucket := reserveDemandBucket(core.HourStartMs(now*1000)-back*core.HourMs, "claude", 20.0, 1, 0)
		bucket.Model = schedulerText("claude-opus-5-5")
		demandBuckets = append(demandBuckets, bucket)
	}
	plan := computeCrossRoleReservePlan(reserveReports, map[string][]wiretypes.ProfileQuota{}, demandBuckets, ReserveRefreshInputs{
		Config:           &config,
		AdvertisedModels: advertised,
		PowerRanking:     PowerRankingSnapshotBaseline(),
		PinnedSessions:   map[string]PinnedSession{},
		ReserveReports:   reserveReports,
	}, &QuotaTelemetrySnapshot{}, now)
	claudePool, ok := plan.ProfileToPool[NewProfilePoolKey("claude", nil)]
	if !ok {
		t.Fatal("a reserve-only report still forms a physical pool")
	}
	if !(plan.Pools[claudePool].TotalReservedPct > 0.0) {
		t.Fatalf("its protected demand still reserves quota: %+v", plan.Pools[claudePool])
	}
	if _, ok := plan.ProfileToPool[NewProfilePoolKey("codex", nil)]; !ok {
		t.Fatal("the shared Codex subscription stays in the plan")
	}
	if membership, ok := plan.RoleMembership["subtle"]; !ok || !membership.Equal(RoleReserveFlexible) {
		t.Fatalf("an API-billed profile with empty windows is still a paid fallback: %+v", membership)
	}
}

// Hard-won: ac0842d: a reviewer configured by display name or identity
// resolved for planning but not for the draw's membership lookup.
func TestReviewerAliasMembershipUsesRequestedLegRatherThanCandidateAliases(t *testing.T) {
	now := int64(1_700_000_000)
	reset := now + 5*86_400
	config := reserveTestConfig(t)
	for _, entry := range []struct {
		id   string
		kind core.HarnessKind
	}{{"claude", core.HarnessKindClaude}, {"agy", core.HarnessKindAntigravity}} {
		profile := core.NewHarnessProfile(entry.kind, "/home/"+entry.id)
		profile.Enabled = true
		config.Profiles[entry.id] = profile
	}
	config.Review.Reviewers = []core.SubagentChoice{{Model: "Claude Opus 5.5"}}
	advertised := map[string][]core.SessionConfigChoice{
		"claude": {{Value: "opus", Name: "Claude Opus 5.5"}},
		"agy":    {{Value: "claude-opus-5-5", Name: "Claude Opus 5.5"}},
	}
	reports := []QuotaProjectionInput{
		{"claude", "identity-claude", reserveRefreshReport("claude", core.HarnessKindClaude, 80, reset, schedulerU32(200), nil, now)},
		{"agy", "identity-agy", reserveRefreshReport("agy", core.HarnessKindAntigravity, 80, reset, nil, nil, now)},
	}
	plan := computeCrossRoleReservePlan(reports, map[string][]wiretypes.ProfileQuota{}, nil, ReserveRefreshInputs{
		Config:           &config,
		AdvertisedModels: advertised,
		PowerRanking:     PowerRankingSnapshotBaseline(),
		PinnedSessions:   map[string]PinnedSession{},
		ReserveReports:   reports,
	}, &QuotaTelemetrySnapshot{}, now)
	claudePool, ok := plan.ProfileToPool[NewProfilePoolKey("claude", nil)]
	if !ok {
		t.Fatal("claude pool")
	}
	agyPool, ok := plan.ProfileToPool[NewProfilePoolKey("agy", nil)]
	if !ok {
		t.Fatal("agy pool")
	}
	both := NewProtectedGroupKey(claudePool, agyPool)
	if membership, ok := plan.ReviewerLegMembership[ReviewerLegKey{Model: "Claude Opus 5.5"}]; !ok || !membership.Equal(RoleReserveProtected(both)) {
		t.Fatalf("leg = %+v (%v)", membership, ok)
	}
	snapshot := QuotaTelemetrySnapshot{WeeklyReserves: &plan}
	for _, model := range []string{"opus", "claude-opus-5-5"} {
		if got := snapshot.ResolveCallerMembership("reviewer", &core.SubagentChoice{Model: model}, nil); !got.Equal(RoleReserveFlexible) {
			t.Fatalf("unrequested alias %s = %+v", model, got)
		}
	}
	if got := snapshot.ResolveCallerMembership("reviewer", &core.SubagentChoice{Model: "Claude Opus 5.5"}, nil); !got.Equal(RoleReserveProtected(both)) {
		t.Fatalf("requested leg = %+v", got)
	}
}

// Hard-won: ac0842d: a failed demand refresh left a permanent hole because
// the next refresh reloaded only the trailing two hours.
func TestRoleDemandCacheBackfillsAFailedRefreshGap(t *testing.T) {
	catalogs := core.ModelCatalogs{}
	hour := core.HourMs * 500_000
	firstSeconds := hour/1000 + 600
	telemetry := NewQuotaTelemetryStore()
	var calls [][2]int64
	fail := false
	load := func(since, until int64, _ core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error) {
		calls = append(calls, [2]int64{since, until})
		if fail {
			return nil, fmt.Errorf("simulated SQLite failure")
		}
		var buckets []store.HourlyRoleDemandBucket
		for current := core.HourStartMs(since); current <= until; current = core.SaturatingAddInt64(current, core.HourMs) {
			buckets = append(buckets, telemetryDemandBucket(current, "subtle", 5.0, 1))
		}
		return buckets, nil
	}
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(catalogs, firstSeconds, load); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("calls = %v", calls)
	}
	if got := telemetry.RoleDemandCache().LastRefreshEpochSeconds; got == nil || *got != firstSeconds {
		t.Fatalf("last refresh = %v", got)
	}

	failedSeconds := firstSeconds + 2*3600
	fail = true
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(catalogs, failedSeconds, load); err == nil {
		t.Fatal("the simulated load must fail")
	}
	if got := telemetry.RoleDemandCache().LastRefreshEpochSeconds; got == nil || *got != firstSeconds {
		t.Fatalf("a failed refresh must not advance the clock: %v", got)
	}

	recoveredSeconds := firstSeconds + 6*3600
	fail = false
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(catalogs, recoveredSeconds, load); err != nil {
		t.Fatal(err)
	}
	if want := [2]int64{core.SaturatingSubInt64(core.HourStartMs(firstSeconds*1000), core.HourMs), recoveredSeconds * 1000}; calls[len(calls)-1] != want {
		t.Fatalf("recovery reloads from the last successful hour through now: %v, want %v", calls[len(calls)-1], want)
	}
	cache := telemetry.RoleDemandCache()
	if got := cache.LastRefreshEpochSeconds; got == nil || *got != recoveredSeconds {
		t.Fatalf("last refresh = %v", got)
	}
	recoveredHour := core.HourStartMs(recoveredSeconds * 1000)
	for back := int64(0); back <= 6; back++ {
		expected := core.SaturatingSubInt64(recoveredHour, back*core.HourMs)
		if _, ok := cache.Hours[expected]; !ok {
			t.Fatalf("missing backfilled hour %d: %d", back, expected)
		}
	}

	// A steady-state poll only reloads the previous hour and now.
	steadySeconds := recoveredSeconds + 600
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(catalogs, steadySeconds, load); err != nil {
		t.Fatal(err)
	}
	if want := [2]int64{core.SaturatingSubInt64(recoveredHour, core.HourMs), steadySeconds * 1000}; calls[len(calls)-1] != want {
		t.Fatalf("steady poll = %v, want %v", calls[len(calls)-1], want)
	}
}

// Hard-won: a1d2df9: a refreshed catalog relit an alias, but cached hours
// kept the unpriced demand they were priced with before discovery.
func TestRoleDemandCacheReloadsFullyWhenTheCatalogChanges(t *testing.T) {
	telemetry := NewQuotaTelemetryStore()
	hour := core.HourMs * 500_000
	firstSeconds := hour/1000 + 600
	var calls [][2]int64
	empty := core.ModelCatalogs{}
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(empty, firstSeconds, func(since, until int64, _ core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error) {
		calls = append(calls, [2]int64{since, until})
		// The alias is unknown to the empty catalog, so the turn is cached
		// with no price.
		return []store.HourlyRoleDemandBucket{telemetryDemandBucket(hour-167*core.HourMs, "reviewer", 0.0, 1)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if calls[0][0] != firstSeconds*1000-168*core.HourMs {
		t.Fatalf("first load = %v", calls[0])
	}
	if got := telemetry.RoleDemandCache().Hours[hour-167*core.HourMs][0].PricedUsd; got != 0.0 {
		t.Fatalf("cached price = %v", got)
	}

	// Discovery now advertises `opus` -> "Claude Opus 5.5". The cached
	// window must be reloaded whole, not just its trailing two hours.
	populated := core.ModelCatalogs{"claude": {{Value: "opus", Name: "Claude Opus 5.5"}}}
	laterSeconds := firstSeconds + 600
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(populated, laterSeconds, func(since, until int64, _ core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error) {
		calls = append(calls, [2]int64{since, until})
		return []store.HourlyRoleDemandBucket{telemetryDemandBucket(hour-167*core.HourMs, "reviewer", 12.5, 1)}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if want := [2]int64{laterSeconds*1000 - 168*core.HourMs, laterSeconds * 1000}; calls[1] != want {
		t.Fatalf("a catalog change reloads the full 168-hour window: %v, want %v", calls[1], want)
	}
	if got := telemetry.RoleDemandCache().Hours[hour-167*core.HourMs][0].PricedUsd; got != 12.5 {
		t.Fatalf("the repriced hour replaces the cached one: %v", got)
	}

	// An unchanged catalog is an ordinary tail refresh again.
	steadySeconds := laterSeconds + 600
	if err := telemetry.RefreshRoleDemandBucketsWithLoader(populated, steadySeconds, func(since, until int64, _ core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error) {
		calls = append(calls, [2]int64{since, until})
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if want := [2]int64{core.SaturatingSubInt64(core.HourStartMs(laterSeconds*1000), core.HourMs), steadySeconds * 1000}; calls[2] != want {
		t.Fatalf("steady refresh = %v, want %v", calls[2], want)
	}
}

func TestEmpiricalBudgetInputsPairDemandOnlyWithMeasuredIntervals(t *testing.T) {
	now := core.HourStartMs(1_700_000_000_000) / 1000
	reset := now + 5*86_400
	config := reserveTestConfig(t)
	profile := core.NewHarnessProfile(core.HarnessKindCodex, "/home/late")
	profile.Enabled = true
	config.Profiles["late"] = profile
	advertised := map[string][]core.SessionConfigChoice{"late": {reserveChoice("gpt-6.1-terra")}}
	reports := []QuotaProjectionInput{
		{"late", "identity-late", reserveRefreshReport("late", core.HarnessKindCodex, 75, reset, schedulerU32(200), nil, now)},
	}
	// The account's probes only start two days ago and measured 25 points
	// of use there.
	histories := map[string][]wiretypes.ProfileQuota{
		"late": {reserveProbe(now-2*86_400, 100, reset), reserveProbe(now, 75, reset)},
	}
	// The 7 completed days: the newest 48 hourly buckets lie inside the
	// measured intervals, the older 120 lie before the first probe.
	var demandBuckets []store.HourlyRoleDemandBucket
	for back := int64(1); back <= 48; back++ {
		demandBuckets = append(demandBuckets, reserveDemandBucket(now*1000-back*core.HourMs, "late", 400.0/48.0, 1, 0))
	}
	for back := int64(49); back <= 168; back++ {
		demandBuckets = append(demandBuckets, reserveDemandBucket(now*1000-back*core.HourMs, "late", 1000.0/120.0, 1, 0))
	}
	profiles := reserveProfiles(&config, advertised, map[string]map[string][]string{}, reports)
	resolution := ResolvePhysicalPools(profiles, now)
	if len(resolution.Pools) != 1 {
		t.Fatalf("pools = %+v", resolution.Pools)
	}
	inputs := empiricalBudgetInputs(&resolution, histories, demandBuckets, now)
	if len(inputs) != 1 {
		t.Fatalf("inputs = %+v", inputs)
	}
	if math.Abs(inputs[0].ConsumedPct-25.0) >= 1e-9 {
		t.Fatalf("measured consumption: %v", inputs[0].ConsumedPct)
	}
	if math.Abs(inputs[0].PricedUsd-400.0) >= 1e-6 {
		t.Fatalf("only the demand inside the measured intervals pairs with the 25 points: %v", inputs[0].PricedUsd)
	}
	calibration := CalibrateEmpiricalWeeklyBudgets(inputs)
	budget := calibration[NewEmpiricalBudgetKey("OpenAI", schedulerU32(200))].EmpiricalWeeklyBudgetUsd
	if math.Abs(budget-1600.0) >= 1e-6 {
		t.Fatalf("400 USD over 25 measured points buys 1600, never 5600: %v", budget)
	}
}

// installReservePlan installs the refresh-time reserve plan the LP produces
// in production.
func installReservePlan(telemetry *QuotaTelemetryStore, plan CrossRoleReservePlan) {
	telemetry.mu.Lock()
	defer telemetry.mu.Unlock()
	telemetry.inner.weeklyReserves = &plan
}

func reservePlanForSharedPool(profiles []string, pool PoolIdentity, reservedPct float64) CrossRoleReservePlan {
	group := NewProtectedGroupKey(pool)
	plan := CrossRoleReservePlan{
		ProfileToPool:  map[ProfilePoolKey]PoolIdentity{},
		RoleMembership: map[string]RoleReserveMembership{"subtle": RoleReserveFlexible},
		Pools:          map[PoolIdentity]PoolReserveAllocation{},
	}
	for _, profile := range profiles {
		plan.ProfileToPool[NewProfilePoolKey(profile, nil)] = pool
	}
	allocation := PoolReserveAllocation{TotalReservedPct: reservedPct}
	allocation.ByGroupPct.Insert(group, reservedPct)
	plan.Pools[pool] = allocation
	return plan
}

func drawCandidate(profileID string, harness core.HarnessKind, model string, quota CandidateQuota) *ScheduledCandidate {
	return &ScheduledCandidate{
		ProfileID:     profileID,
		Harness:       harness,
		Model:         model,
		Quota:         quota,
		CacheIdentity: schedulerText("identity-" + profileID),
	}
}

func subscriptionWeek(remaining uint8, resetsAt *int64) wiretypes.QuotaWindow {
	return wiretypes.QuotaWindow{
		Label:                "Week",
		RemainingPercent:     schedulerU8(remaining),
		DurationSeconds:      schedulerI64(7 * 86_400),
		ResetsAtEpochSeconds: resetsAt,
	}
}

// Hard-won: a1d2df9: profiles sharing one physical account kept separate
// placement ledgers, so a peer's in-flight draw did not stop the next draw
// from spending into the account's cross-role reserve.
func TestAnInFlightDrawCountsAgainstAPeerProfilesSharedPoolReserve(t *testing.T) {
	now := int64(1_700_000_000)
	reset := now + 6*86_400
	pool := PoolIdentity{AccountKey: "acct:codex"}
	telemetry := NewQuotaTelemetryStore()
	installReservePlan(telemetry, reservePlanForSharedPool([]string{"codex", "codex-alias"}, pool, 10.0))
	ranking := PowerRankingSnapshotBaseline()
	codexSubscription := func(profile string) *ScheduledCandidate {
		return drawCandidate(profile, core.HarnessKindCodex, "gpt-6.1-terra", CandidateQuota{
			Kind:                    CandidateQuotaSubscription,
			MonthlyPriceUsd:         schedulerU32(100),
			Windows:                 []wiretypes.QuotaWindow{subscriptionWeek(12, &reset)},
			RefreshedAtEpochSeconds: uint64(now),
		})
	}
	// OpenCode has no benchmark row for DeepSeek Flash, so it contributes
	// no cell to the prior scale: one `subtle` turn stays a ~0.78% burn.
	paid := drawCandidate("opencode", core.HarnessKindOpenCode, "deepseek-flash", CandidateQuota{Kind: CandidateQuotaUsagePriced})

	// 12% remaining, a 10% reserve and the 1% floor leave 1% unreserved:
	// the first draw fits at Tier 0 and is held in flight.
	first := []*ScheduledCandidate{codexSubscription("codex")}
	held, err := DrawAndReserve(telemetry, &first, PlacementChild, schedulerText("subtle"), nil, ranking, now)
	if err != nil {
		t.Fatal(err)
	}
	if held == nil {
		t.Fatal("a reservable candidate")
	}
	defer held.Release()
	if first[0].ProfileID != "codex" {
		t.Fatalf("the shared pool is a safe subscription draw: %s", first[0].ProfileID)
	}

	// The held draw belongs to `codex` and spends the same physical
	// account, so scoring `codex-alias` must charge it and leave the
	// reserve short instead of drawing into it.
	second := []*ScheduledCandidate{codexSubscription("codex-alias"), paid}
	reservation, err := DrawAndReserve(telemetry, &second, PlacementChild, schedulerText("subtle"), nil, ranking, now)
	if err != nil {
		t.Fatal(err)
	}
	if reservation == nil {
		t.Fatal("a reservable candidate")
	}
	// The pool still has quota, so it ranks before paid use, but only as
	// an unsafe subscription.
	if second[0].ProfileID != "codex-alias" {
		t.Fatalf("a subscription with quota left ranks before paid use: %s", second[0].ProfileID)
	}
	reservation.Commit(nil)
	if counters := telemetry.Snapshot().PaidSpillCounters; counters.UnsafeSubFallback != 1 {
		t.Fatalf("the peer's in-flight draw blocks the reserve: %+v", counters)
	}
}

// Hard-won: a1d2df9: an undated weekly window skipped the pending-burn
// accounting entirely, so it enforced no cross-role reserve at all.
func TestAnUndatedWeeklyWindowStillEnforcesTheReserveAfterPendingBurn(t *testing.T) {
	now := int64(1_700_000_000)
	pool := PoolIdentity{AccountKey: "acct:codex"}
	telemetry := NewQuotaTelemetryStore()
	installReservePlan(telemetry, reservePlanForSharedPool([]string{"codex"}, pool, 10.0))
	// One `subtle` turn is estimated at ~5% of the weekly budget, above the
	// 4% left unreserved by 15% remaining, a 10% reserve and the 1% floor.
	telemetry.ReplaceCategoryStats(map[string]CategoryBurnStats{
		"subtle": {MeanAPIUsd: 22.2, RunwayDurationHours: 1.0, LocalSampleCount: 200},
	})
	ranking := PowerRankingSnapshotBaseline()
	candidates := []*ScheduledCandidate{
		drawCandidate("codex", core.HarnessKindCodex, "gpt-6.1-terra", CandidateQuota{
			Kind:                    CandidateQuotaSubscription,
			MonthlyPriceUsd:         schedulerU32(100),
			Windows:                 []wiretypes.QuotaWindow{subscriptionWeek(15, nil)},
			RefreshedAtEpochSeconds: uint64(now),
		}),
		drawCandidate("opencode", core.HarnessKindOpenCode, "deepseek-flash", CandidateQuota{Kind: CandidateQuotaUsagePriced}),
	}
	reservation, err := DrawAndReserve(telemetry, &candidates, PlacementChild, schedulerText("subtle"), nil, ranking, now)
	if err != nil {
		t.Fatal(err)
	}
	if reservation == nil {
		t.Fatal("a reservable candidate")
	}
	if candidates[0].ProfileID != "codex" {
		t.Fatalf("a subscription with quota left ranks before paid use: %s", candidates[0].ProfileID)
	}
	reservation.Commit(nil)
	if counters := telemetry.Snapshot().PaidSpillCounters; counters.UnsafeSubFallback != 1 {
		t.Fatalf("the incoming burn exceeds the unreserved surplus: %+v", counters)
	}
}

func TestCellCostObservationNeverFallsBackAcrossHarnesses(t *testing.T) {
	high := schedulerText("high")
	snapshot := QuotaTelemetrySnapshot{CellCosts: map[store.CellCostKey]store.CellCostObservation{
		store.NewHarnessCellCostKey("reviewer", core.HarnessKindClaude, "claude-opus-5-5", high):      {TotalAPIUsd: 1, SampleCount: 1},
		store.NewHarnessCellCostKey("reviewer", core.HarnessKindAntigravity, "claude-opus-5-5", high): {TotalAPIUsd: 2, SampleCount: 1},
	}}
	for _, tc := range []struct {
		harness core.HarnessKind
		want    float64
	}{{core.HarnessKindClaude, 1}, {core.HarnessKindAntigravity, 2}} {
		got := snapshot.CellCostObservation("reviewer", tc.harness, "claude-opus-5-5", high)
		if got == nil || got.TotalAPIUsd != tc.want || got.SampleCount != 1 {
			t.Fatalf("%s observation = %+v", tc.harness, got)
		}
	}
	if got := snapshot.CellCostObservation("reviewer", core.HarnessKindDsh, "claude-opus-5-5", high); got != nil {
		t.Fatalf("cross-harness fallback = %+v", got)
	}
}

func TestDurablePlacementMatchesPendingReservationAndCellCosts(t *testing.T) {
	const now int64 = 1_700_000_000
	const reset int64 = now + 7*86_400

	claude := core.HarnessKindClaude
	high := schedulerText("high")
	subtle := schedulerText("subtle")

	telemetryStore := NewQuotaTelemetryStore()
	telemetryStore.ReplaceCellCosts(map[store.CellCostKey]store.CellCostObservation{
		// Learned empirical cost under the resolved Claude identity, large
		// enough to exhaust a 20% weekly window's headroom while a miss falls
		// back to the subtle category mean and stays in tier 0.
		store.NewHarnessCellCostKey("subtle", core.HarnessKindClaude, "claude-opus-5-5", high): {
			TotalAPIUsd: 100_000.0,
			SampleCount: 100,
		},
		// Decoy Antigravity cost to confirm harness isolation.
		store.NewHarnessCellCostKey("subtle", core.HarnessKindAntigravity, "claude-opus-5-5", high): {
			TotalAPIUsd: 1.0,
			SampleCount: 100,
		},
	})

	ranking := PowerRankingSnapshotBaseline()
	straightforward := schedulerText("straightforward")
	candidate := func() *ScheduledCandidate {
		return scheduledSub(
			"claude-1",
			core.HarnessKindClaude,
			"claude-opus-5-5",
			high,
			schedulerU32(200),
			[]wiretypes.QuotaWindow{weekWindow(20, reset)},
			nil,
			false,
		)
	}
	score := func() scoredPool[*ScheduledCandidate] {
		t.Helper()
		snap := telemetryStore.Snapshot()
		scores := prepareScoredPools([]*ScheduledCandidate{candidate()}, &SchedulingContext{
			Placement:    PlacementChild,
			Category:     straightforward,
			Telemetry:    &snap,
			PowerRanking: ranking,
			NowSeconds:   now,
		})
		return schedulerScore(t, scores, "claude-1")
	}

	baselineScore := score()
	if baselineScore.tier != 0 || baselineScore.bindingFailure != nil {
		t.Fatalf("baseline without placement should be safe tier 0: %+v", baselineScore)
	}

	// Draw and commit a pending reservation (carries resolved identity "claude-opus-5-5").
	drawCandidates := []*ScheduledCandidate{candidate()}
	reservation, err := DrawAndReserve(telemetryStore, &drawCandidates, PlacementChild, subtle, nil, ranking, now)
	if err != nil || reservation == nil {
		t.Fatalf("DrawAndReserve: %v %v", reservation, err)
	}
	reservation.Commit(schedulerText("sess-claude-opus"))
	pendingScore := score()
	if pendingScore.tier != 4 || pendingScore.bindingFailure == nil {
		t.Fatalf("expected empirical subtle placement burn to exhaust headroom (tier 4): %+v", pendingScore)
	}

	// Replace the pending reservation with a durable SQLite row that carries
	// the identity snapshotted when Claude Code selected "opus".
	telemetryStore.ApplyStoreRefresh(map[WindowKey]WindowTelemetry{}, []store.RecentPlacementRow{{
		SessionID:             "sess-claude-opus",
		ProfileID:             "claude-1",
		Category:              "subtle",
		Harness:               &claude,
		Model:                 schedulerText("claude-opus-5-5"),
		Effort:                high,
		CreatedAtEpochSeconds: now,
	}}, now-3600)

	placements := telemetryStore.Snapshot().RecentPlacements["claude-1"]
	if len(placements) != 1 || placements[0].Model == nil || *placements[0].Model != "claude-opus-5-5" {
		t.Fatalf("durable placements = %+v, want single canonical claude-opus-5-5", placements)
	}
	durableScore := score()
	if durableScore.tier != pendingScore.tier || durableScore.bindingFailure == nil || durableScore.bindingFailure.marginPct != pendingScore.bindingFailure.marginPct {
		t.Fatalf("score shifted when pending reservation became durable: pending=(tier=%d failure=%+v) durable=(tier=%d failure=%+v)",
			pendingScore.tier, pendingScore.bindingFailure, durableScore.tier, durableScore.bindingFailure)
	}

}

func TestSameCategoryPendingAndStoredIdentityHaveTheSameMargins(t *testing.T) {
	const now int64 = 1_700_000_000
	path := filepath.Join(t.TempDir(), "placement.sqlite")
	record := store.TestSession("stored-identity", "project")
	record.HarnessKind = core.HarnessKindClaude
	record.LastProfile = "claude-1"
	if err := store.SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	parent := store.TestSession("parent", "project")
	if err := store.SaveSessionTo(path, &parent); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenConnection(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`UPDATE sessions SET state='stopped', last_profile='claude-1' WHERE session_id='stored-identity'`,
		`UPDATE session_contexts SET created_at='2023-11-14T22:13:20Z', profile_id='claude-1' WHERE session_id='stored-identity'`,
		`INSERT INTO subagent_accounting(child_session_id,parent_session_id,task_name,category) VALUES ('stored-identity','parent','task','subtle')`,
		`INSERT INTO session_turn_selections(session_id,command_id,model,model_identity,effort,profile,harness_kind,category) VALUES ('stored-identity','turn','opus','claude-opus-5-5','high','claude-1','claude','subtle')`,
		`INSERT INTO session_turn_usage(session_id,command_id,completed_ordinal,turn_start_position,body) VALUES ('stored-identity','turn',1,0,'{"command_id":"turn","completed_ordinal":1,"completed_at_ms":1700000000000,"outcome":{"kind":"completed","stop_reason":"EndTurn"},"usage":{"scope":"turn","total_tokens":1,"input_tokens":1,"output_tokens":0,"provider_details":{"cost":{"usd_ticks":10000000000,"usd":"1.0000000000","is_partial":false}}}}')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	rows, err := store.LoadRecentPlacementsSinceFrom(path, now-3600)
	if err != nil {
		t.Fatal(err)
	}
	cells, err := store.LoadCellCostObservationsFrom(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	key := store.NewHarnessCellCostKey("subtle", core.HarnessKindClaude, "claude-opus-5-5", schedulerText("high"))
	if cells[key].SampleCount != 1 {
		t.Fatalf("SQLite cells = %+v", cells)
	}
	catalogs := core.ModelCatalogs{"claude-1": {{Value: "opus", Name: "Opus 5.6"}}}
	if got := core.ModelID(catalogs["claude-1"], "opus"); got != "claude-opus-5-6" {
		t.Fatalf("catalog = %s", got)
	}
	ranking := PowerRankingSnapshotBaseline()
	candidates := func() []*ScheduledCandidate {
		return []*ScheduledCandidate{
			scheduledSub("claude-1", core.HarnessKindClaude, "claude-opus-5-5", schedulerText("high"), schedulerU32(200), []wiretypes.QuotaWindow{weekWindow(1, now+7*86400)}, nil, false),
			scheduledSub("codex-1", core.HarnessKindCodex, "gpt-6.2-sol", schedulerText("medium"), schedulerU32(200), []wiretypes.QuotaWindow{weekWindow(1, now+7*86400)}, nil, false),
		}
	}
	choices := candidates()
	firstBenchmark := schedulerValue(t, benchmarkTaskUsd(schedulerLookup(t, ranking, choices[0])))
	secondBenchmark := schedulerValue(t, benchmarkTaskUsd(schedulerLookup(t, ranking, choices[1])))
	if firstBenchmark == secondBenchmark {
		t.Fatalf("candidate benchmarks are equal: %v", firstBenchmark)
	}
	for _, empirical := range []bool{false, true} {
		t.Run(fmt.Sprint(empirical), func(t *testing.T) {
			telemetry := NewQuotaTelemetryStore()
			if empirical {
				telemetry.ReplaceCellCosts(cells)
			}
			draw := candidates()[:1]
			reservation, err := DrawAndReserve(telemetry, &draw, PlacementChild, schedulerText("subtle"), nil, ranking, now)
			if err != nil || reservation == nil {
				t.Fatalf("reservation: %v %v", reservation, err)
			}
			reservation.Commit(schedulerText("stored-identity"))
			score := func() []scoredPool[*ScheduledCandidate] {
				snapshot := telemetry.Snapshot()
				return prepareScoredPools(candidates(), &SchedulingContext{Placement: PlacementChild, Category: schedulerText("subtle"), Telemetry: &snapshot, PowerRanking: ranking, NowSeconds: now})
			}
			pending := score()
			if schedulerScore(t, pending, "claude-1").bindingFailure == nil {
				t.Fatal("test did not exercise a binding margin")
			}
			telemetry.ApplyStoreRefresh(map[WindowKey]WindowTelemetry{}, rows, now-3600)
			durable := score()
			for _, id := range []string{"claude-1", "codex-1"} {
				a, b := schedulerScore(t, pending, id), schedulerScore(t, durable, id)
				if a.tier != b.tier || a.weight != b.weight || !reflect.DeepEqual(a.bindingFailure, b.bindingFailure) || !reflect.DeepEqual(a.estimatedCostUsd, b.estimatedCostUsd) {
					t.Fatalf("%s pending=%+v durable=%+v", id, a, b)
				}
			}
		})
	}
}

func TestDrawAndReserveForSessionReviewerLegAndPinnedPrecedence(t *testing.T) {
	now := int64(1_700_000_000)
	pool := PoolIdentity{AccountKey: "acct:codex"}
	group := NewProtectedGroupKey(pool)
	h := core.HarnessKindCodex
	protected := core.SubagentChoice{Harness: &h, Model: "gpt-6.1-terra"}
	flexible := core.SubagentChoice{Model: "gpt-6.1-terra"}
	for _, tc := range []struct {
		name         string
		choice       *core.SubagentChoice
		pinned       RoleReserveMembership
		hasPinned    bool
		expectUnsafe uint64
	}{
		{"protected leg", &protected, RoleReserveProtected(group), false, 0},
		{"pinned overrides protected leg", &protected, RoleReserveFlexible, true, 1},
		{"pinned overrides flexible leg", &flexible, RoleReserveProtected(group), true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			telemetry := NewQuotaTelemetryStore()
			plan := reservePlanForSharedPool([]string{"codex"}, pool, 100)
			plan.ReviewerLegMembership = map[ReviewerLegKey]RoleReserveMembership{NewReviewerLegKey(&protected): RoleReserveProtected(group), NewReviewerLegKey(&flexible): RoleReserveFlexible}
			if tc.hasPinned {
				plan.PinnedSessionMembership = map[string]RoleReserveMembership{"child": tc.pinned}
			}
			installReservePlan(telemetry, plan)
			reset := now + 86400
			candidates := []*ScheduledCandidate{drawCandidate("codex", h, protected.Model, CandidateQuota{Kind: CandidateQuotaSubscription, MonthlyPriceUsd: schedulerU32(100), Windows: []wiretypes.QuotaWindow{subscriptionWeek(30, &reset)}, RefreshedAtEpochSeconds: uint64(now)})}
			reservation, err := DrawAndReserveForSession(telemetry, &candidates, PlacementChild, schedulerText("reviewer"), nil, PowerRankingSnapshotBaseline(), now, "child", tc.choice)
			if err != nil || reservation == nil {
				t.Fatalf("reservation=%v err=%v", reservation, err)
			}
			reservation.Commit(nil)
			if got := telemetry.Snapshot().PaidSpillCounters.UnsafeSubFallback; got != tc.expectUnsafe {
				t.Fatalf("unsafe=%v want %v", got, tc.expectUnsafe)
			}
		})
	}
}

// A short $20 plan interval and a longer $100 interval each use 1%.
// The two intervals must contribute the same totals in either order.
func TestWeeklyUsageWeightsEachLoginWithinSelectedHours(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		start := uint64(1_000_000)
		histories := map[string][]wiretypes.ProfileQuota{}
		names := []string{"short", "long"}
		if reverse {
			slices.Reverse(names)
		}
		for _, name := range names {
			price, seconds := uint32(20), uint64(1512)
			if name == "long" {
				price, seconds = 100, 4536
			}
			for i, remaining := range []uint8{100, 99} {
				q := telemetrySampleReport("p", start+uint64(i)*seconds, nil, &telemetryRemaining{remaining: remaining})
				q.MonthlyPriceUsd = &price
				histories[name] = append(histories[name], q)
			}
			start += seconds + 1
		}
		rows, _ := weeklyQuotaUsageWithLoader([]QuotaUsageProfile{{ProfileID: "p", CacheIdentities: names}},
			[][2]int64{{1_000_000_000, 1_006_050_000}}, func(identity, _ string, _, _ uint64) ([]wiretypes.ProfileQuota, error) {
				return histories[identity], nil
			})
		want := core.QuotaPlanWeights{PriceBasisPoints: 12000, PriceSeconds: 483840}
		if len(rows) != 1 || rows[0].PlanWeights == nil || *rows[0].PlanWeights != want || rows[0].MonthlyPriceUsd != nil || *rows[0].CoveredSeconds != 6048 || *rows[0].ConsumedBasisPoints != 200 {
			t.Fatalf("reverse=%t: want %+v for 200 basis points in 6048 seconds, got %+v", reverse, want, rows)
		}
	}
}

// A successful weekly reading can outlive a failed account lookup.
// A plan downgrade can also raise usage without any actual consumption.
func TestWeeklyUsageExcludesUnidentifiedIntervalsAndPlanJumps(t *testing.T) {
	account := wiretypes.HashAccountIdentity(core.HarnessKindClaude, "same")
	var history []wiretypes.ProfileQuota
	for i, left := range []uint8{90, 88, 85, 80, 40, 39} {
		q := telemetrySampleReport("p", uint64(1000+i*300), nil, &telemetryRemaining{remaining: left, reset: schedulerI64(9000)})
		if i != 1 && i != 2 {
			q.AccountIdentityHash = &account
		}
		if i >= 4 {
			q.MonthlyPriceUsd = schedulerU32(20)
		}
		history = append(history, q)
	}
	profile := QuotaUsageProfile{ProfileID: "p", CacheIdentities: []string{"home"}, Current: &QuotaReportPublication{CacheIdentity: "home", Report: &history[5]}}
	rows, live := weeklyQuotaUsageWithLoader([]QuotaUsageProfile{profile}, [][2]int64{{1000000, 2499999}}, func(string, string, uint64, uint64) ([]wiretypes.ProfileQuota, error) {
		return history, nil
	})
	if len(rows) != 1 {
		t.Fatalf("want one profile, got %+v", rows)
	}
	for _, row := range []core.ProfileQuotaUsage{rows[0], live["p"]} {
		if row.ConsumedBasisPoints == nil || *row.ConsumedBasisPoints != 100 || row.CoveredSeconds == nil || *row.CoveredSeconds != 300 || !row.Partial {
			t.Fatalf("want 1%% measured across 300 seconds, got %+v", row)
		}
	}
}

func TestWeeklyUsageMuseLegacyHome(t *testing.T) {
	for _, kind := range []core.HarnessKind{core.HarnessKindMuse, core.HarnessKindMuseNative} {
		config := core.NewHarnessProfile(kind, t.TempDir())
		request := QuotaRefreshRequestForProfile("p", &config, "")
		source := request.CacheIdentity()
		home := quotaSourceIdentity(kind, config.Home)
		a, b := wiretypes.HashAccountIdentity(core.HarnessKindMuse, "a"), wiretypes.HashAccountIdentity(core.HarnessKindMuse, "b")
		for _, tc := range []struct {
			name, source string
			hashes       []*string
			start        int64
			want         uint64
		}{
			{"transition", source, []*string{home, nil, nil}, 1000, 600},
			{"bracketing", source, []*string{home, nil, nil}, 1300, 300},
			{"direct switch", source, []*string{&a, &b}, 1000, 0},
			{"missing account", source, []*string{&a, nil}, 1000, 0},
			{"account switch", source, []*string{&a, nil, nil, &b}, 1000, 0},
			{"retired source", "retired", []*string{home, nil, nil}, 1000, 0},
		} {
			t.Run(kind.ID()+"/"+tc.name, func(t *testing.T) {
				var history []wiretypes.ProfileQuota
				for i, hash := range tc.hashes {
					q := telemetrySampleReport("p", uint64(1000+i*300), nil, &telemetryRemaining{remaining: uint8(90 - 3*i), reset: schedulerI64(9000)})
					q.Harness, q.AccountIdentityHash = kind, hash
					history = append(history, q)
				}
				profile := NewQuotaUsageProfile("p", &config, []string{tc.source})
				for _, current := range []QuotaReportPublication{
					{CacheIdentity: tc.source, Report: &history[len(history)-1]},
					{CacheIdentity: tc.source, Report: &history[0]},
					{CacheIdentity: tc.source, LastGood: &history[0]},
				} {
					profile.Current = &current
					rows, live := weeklyQuotaUsageWithLoader([]QuotaUsageProfile{profile}, [][2]int64{{tc.start * 1000, 1899999}}, func(string, string, uint64, uint64) ([]wiretypes.ProfileQuota, error) {
						return history, nil
					})
					if len(rows) != 1 {
						t.Fatalf("want one profile, got %+v", rows)
					}
					for _, row := range []core.ProfileQuotaUsage{rows[0], live["p"]} {
						if tc.want == 0 && row.ConsumedBasisPoints == nil {
							continue
						}
						if tc.want == 0 || row.ConsumedBasisPoints == nil || *row.ConsumedBasisPoints != tc.want || row.CoveredSeconds == nil || *row.CoveredSeconds != tc.want {
							t.Fatalf("want %d seconds at one basis point per second, got %+v", tc.want, row)
						}
					}
				}
			})
		}
	}
}

func TestWeeklyUsageRequiresContinuousAllowance(t *testing.T) {
	// A's $200 plan, a login switch with no weekly reading, A's return,
	// then a reset and A's new $20 plan between the same two probes.
	// Only the first and last pairs are measurable.
	a, b := schedulerText("a"), schedulerText("b")
	var history []wiretypes.ProfileQuota
	for i, left := range []uint8{95, 90, 0, 80, 70, 68} {
		q := telemetrySampleReport("p", uint64(1000+i*300), nil, &telemetryRemaining{remaining: left})
		q.AccountIdentityHash = a
		q.Windows[0].ResetsAtEpochSeconds = schedulerI64(2050)
		if i == 2 {
			q.AccountIdentityHash = b
			q.Windows = nil
		}
		if i >= 4 {
			q.Windows[0].ResetsAtEpochSeconds = schedulerI64(2050 + 604800)
			q.MonthlyPriceUsd = schedulerU32(20)
		}
		history = append(history, q)
	}
	profile := QuotaUsageProfile{ProfileID: "p", CacheIdentities: []string{"home"}, Current: &QuotaReportPublication{CacheIdentity: "home", Report: &history[5]}}
	load := func(string, string, uint64, uint64) ([]wiretypes.ProfileQuota, error) { return history, nil }
	rows, live := weeklyQuotaUsageWithLoader([]QuotaUsageProfile{profile}, [][2]int64{{1000000, 2499999}}, load)
	if len(rows) != 1 || rows[0].ConsumedBasisPoints == nil || *rows[0].ConsumedBasisPoints != 700 || *rows[0].CoveredSeconds != 600 {
		t.Fatalf("want 7%% across two plans in 600 seconds, got %+v", rows)
	}
	if q := live["p"]; q.ConsumedBasisPoints == nil || *q.ConsumedBasisPoints != 200 || *q.CoveredSeconds != 300 {
		t.Fatalf("want only the current plan in forecast, got %+v", q)
	}
	_, live = weeklyQuotaUsageWithLoader([]QuotaUsageProfile{profile}, [][2]int64{{1000000, 1299999}}, load)
	if live["p"].ConsumedBasisPoints != nil {
		t.Fatal("old plan supplied a live rate")
	}
}

func TestWeeklyUsageLaterAPILoginDoesNotRewriteEarlierGap(t *testing.T) {
	a := telemetrySampleReport("p", 1000, nil, &telemetryRemaining{remaining: 90})
	b := telemetrySampleReport("p", 2000, nil, &telemetryRemaining{remaining: 80})
	a.MonthlyPriceUsd, b.MonthlyPriceUsd = schedulerU32(100), schedulerU32(20)
	api := wiretypes.ProfileQuota{ProfileID: "p", RefreshedAtEpochSeconds: 3000, Extra: schedulerText(wiretypes.APILabel)}
	load := func(string, string, uint64, uint64) ([]wiretypes.ProfileQuota, error) {
		return []wiretypes.ProfileQuota{a, b, api}, nil
	}
	profiles := []QuotaUsageProfile{{ProfileID: "p", CacheIdentities: []string{"home"}, KeepUnmeasured: true, Current: &QuotaReportPublication{Report: &api}}}
	for _, test := range []struct {
		name        string
		spans       [][2]int64
		noAllowance bool
	}{
		{"plan change", [][2]int64{{1200000, 1800000}}, false},
		{"subscription before API span", [][2]int64{{2500000, 3200000}}, true},
		{"both billing types selected", [][2]int64{{2000000, 3200000}}, false},
		{"API before empty span", [][2]int64{{3200000, 3600000}}, false},
		{"API then empty selection", [][2]int64{{3000000, 3100000}, {3200000, 3600000}}, false},
	} {
		rows, _ := weeklyQuotaUsageWithLoader(profiles, test.spans, load)
		if len(rows) != 1 || rows[0].ConsumedBasisPoints != nil || rows[0].NoAllowance != test.noAllowance {
			t.Errorf("%s: want unmeasured with no allowance=%t, got %+v", test.name, test.noAllowance, rows)
		}
	}
}
