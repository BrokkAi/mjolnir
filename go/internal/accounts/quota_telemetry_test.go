// Port of the tests in mj-accounts/src/quota_telemetry.rs.

package accounts

import (
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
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
		snapshot.CellCosts[store.NewCellCostKey("orchestrator", "grok-4.7", c.effort)] = store.CellCostObservation{
			TotalAPIUsd: c.totalAPIUsd,
			SampleCount: c.sampleCount,
		}
	}
	got := snapshot.CellCostObservation(" Supervisor ", " x-ai/grok-4.7 ", schedulerText(" HIGH "))
	if want := (store.CellCostObservation{TotalAPIUsd: 8.0, SampleCount: 4}); got == nil || *got != want {
		t.Fatalf("supervisor high = %+v", got)
	}
	got = snapshot.CellCostObservation("orchestrator", "grok-4.7", nil)
	if want := (store.CellCostObservation{TotalAPIUsd: 18.0, SampleCount: 9}); got == nil || *got != want {
		t.Fatalf("orchestrator any effort = %+v", got)
	}
}

// telemetryRemaining is an optional `(remaining, reset)` reading.
type telemetryRemaining struct {
	remaining uint8
	reset     *int64
}

func telemetrySampleReport(profileID string, ts uint64, remaining5h, remainingWeek *telemetryRemaining) client.ProfileQuota {
	windows := []client.QuotaWindow{}
	if remaining5h != nil {
		windows = append(windows, client.QuotaWindow{
			Label:                "5-hour",
			RemainingPercent:     schedulerU8(remaining5h.remaining),
			DurationSeconds:      schedulerI64(5 * 3600),
			ResetsAtEpochSeconds: remaining5h.reset,
		})
	}
	if remainingWeek != nil {
		windows = append(windows, client.QuotaWindow{
			Label:                "Week",
			RemainingPercent:     schedulerU8(remainingWeek.remaining),
			DurationSeconds:      schedulerI64(7 * 86_400),
			ResetsAtEpochSeconds: remainingWeek.reset,
		})
	}
	return client.ProfileQuota{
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
	history := []client.ProfileQuota{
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
	history := []client.ProfileQuota{}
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
	report := func(ts uint64, short, week uint8) client.ProfileQuota {
		return telemetrySampleReport("p1", ts, &telemetryRemaining{short, nil}, &telemetryRemaining{week, nil})
	}
	history := []client.ProfileQuota{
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
			func(identity, profileID string, since uint64) ([]client.ProfileQuota, error) {
				loads++
				if profileID != profiles[0][0] || identity != profiles[0][1] {
					t.Fatalf("loaded (%s, %s), want %v", profileID, identity, profiles[0])
				}
				if since != now-lookback {
					t.Fatalf("since = %d, want %d", since, now-lookback)
				}
				rows := []client.ProfileQuota{}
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
				Windows: []client.QuotaWindow{{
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
	row := func(at int64, remaining uint8) client.ProfileQuota {
		return telemetrySampleReport("p", uint64(at), nil, &telemetryRemaining{remaining, schedulerI64(now + 86400)})
	}
	current := row(now, 20)
	telemetryStore := NewQuotaTelemetryStore()
	reports := []QuotaProjectionInput{{ProfileID: "p", Identity: "id", Report: current}}
	loader := func(history []client.ProfileQuota) func(string, string, uint64) ([]client.ProfileQuota, error) {
		return func(string, string, uint64) ([]client.ProfileQuota, error) { return slices.Clone(history), nil }
	}
	// Two readings over one hour cannot establish either weekly rate.
	sparse := []client.ProfileQuota{row(now-3600, 30), row(now, 20)}
	if err := telemetryStore.RefreshProjectionsWithLoader(reports, now, loader(sparse)); err != nil {
		t.Fatal(err)
	}
	if observed := telemetryStore.Snapshot().Projections[0].ObservedPctPerHour; observed != nil {
		t.Fatalf("observed = %v", *observed)
	}
	// A high final-hour rate must not be extrapolated across the week.
	covered := []client.ProfileQuota{row(now-24*3600, 44), row(now-3600, 30), row(now, 20)}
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
	scopedRow := func(at int64, shared, scoped uint8) client.ProfileQuota {
		report := row(at, shared)
		window := report.Windows[0]
		window.Label = "Week (scoped)"
		window.ModelScope = schedulerText("opus")
		window.RemainingPercent = schedulerU8(scoped)
		report.Windows = append(report.Windows, window)
		return report
	}
	history := []client.ProfileQuota{scopedRow(now-24*3600, 44, 80), scopedRow(now, 20, 68)}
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
	row := func(at int64, remaining uint8) client.ProfileQuota {
		return telemetrySampleReport("p", uint64(at), nil, &telemetryRemaining{remaining, schedulerI64(reset)})
	}
	// 10% left at observedAt with 5%/hr over the prior 10h: exhausts at
	// observedAt + 2h.
	history := []client.ProfileQuota{row(observedAt-10*3600, 60), row(observedAt, 10)}
	staleReport := []QuotaProjectionInput{{ProfileID: "p", Identity: "acct-a", Report: history[1]}}
	telemetryStore := NewQuotaTelemetryStore()
	loader := func(string, string, uint64) ([]client.ProfileQuota, error) { return slices.Clone(history), nil }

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
	countRow := func(at int64, used int64) client.ProfileQuota {
		report := telemetrySampleReport("p", uint64(at), nil, &telemetryRemaining{0, schedulerI64(reset)})
		report.Windows[0].RemainingPercent = nil
		report.Windows[0].Used = &used
		limit := int64(1000)
		report.Windows[0].Limit = &limit
		return report
	}
	countHistory := []client.ProfileQuota{countRow(observedAt-10*3600, 900), countRow(observedAt, 998)}
	countLoader := func(string, string, uint64) ([]client.ProfileQuota, error) { return slices.Clone(countHistory), nil }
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
	agyLoader := func(string, string, uint64) ([]client.ProfileQuota, error) { return []client.ProfileQuota{agy}, nil }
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
	week := func(at int64, used uint8, reset *int64) client.ProfileQuota {
		return telemetrySampleReport("p1", uint64(T+at), nil, &telemetryRemaining{remaining: 100 - used, reset: reset})
	}
	at := func(value int64) *int64 { return &value }
	steady := at(T + 500_000)
	history := []client.ProfileQuota{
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
	expect := func(history []client.ProfileQuota, since, until int64, want *measured) {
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
	gaps := []client.ProfileQuota{
		week(0, 10, steady),
		week(3600, 20, steady),
		week(7200, 30, steady),
		week(10_800, 40, steady),
	}
	expectSpans := func(history []client.ProfileQuota, spans [][2]int64, want measured) {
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
	crossingBoundary := []client.ProfileQuota{week(0, 10, steady), week(7200, 30, steady)}
	expectSpans(crossingBoundary, [][2]int64{{T, T + 3600}, {T + 3600, T + 7200}}, measured{2000, false})
	expectSpans(crossingBoundary, [][2]int64{{T, T + 3600}, {T + 7200, T + 10_800}}, measured{1000, true})
	empty := WeeklyQuotaUsage([]QuotaUsageProfile{{ProfileID: "p1", CacheIdentity: nil, MonthlyPriceUsd: nil}}, nil)
	if empty[0].ConsumedBasisPoints == nil || *empty[0].ConsumedBasisPoints != 0 {
		t.Fatalf("an empty selection consumed %v", empty[0].ConsumedBasisPoints)
	}
	if empty[0].CoveredSeconds == nil || *empty[0].CoveredSeconds != 0 {
		t.Fatalf("an empty selection covered %v", empty[0].CoveredSeconds)
	}
	identity := "id"
	get := func(spans [][2]int64) []core.ProfileQuotaUsage {
		profiles := []QuotaUsageProfile{{ProfileID: "p1", CacheIdentity: &identity, MonthlyPriceUsd: nil}}
		return weeklyQuotaUsageWithLoader(profiles, spans, func(string, string, uint64, uint64) ([]client.ProfileQuota, error) {
			return slices.Clone(history), nil
		})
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
	bridged := []client.ProfileQuota{week(0, 10, steady), failed, week(3600, 20, steady)}
	expect(bridged, 0, 3600, some(1000, false))

	// The weekly window reset at T+3000: the 5-point reading at T+4000 was
	// used after it, and the 90 before it is not attributable to any span.
	reset := at(T + 3000)
	afterReset := at(T + 3000 + 604_800)
	crossing := []client.ProfileQuota{week(0, 90, reset), week(4000, 5, afterReset)}
	expect(crossing, 0, 4000, some(500, true))
	expect(crossing, 3500, 4000, some(250, false))
	expect(crossing, 0, 3000, nil)
	// A counter left standing after its own deadline is no reading: it
	// cannot end an interval, so only the use before it is measured and the
	// elapsed part of the span is partial; with nothing before it, nothing is
	// measurable.
	stale := []client.ProfileQuota{week(4000, 40, reset), week(8000, 5, afterReset)}
	expect(stale, 4000, 8000, nil)
	standing := []client.ProfileQuota{
		week(0, 10, reset),
		week(2000, 15, reset),
		week(4000, 20, reset),
	}
	expect(standing, 0, 4000, some(500, true))
	expect(standing, 3000, 4000, nil)
	// Probes more than one weekly period apart hide whole cycles, so the
	// interval between them is not interpolated.
	weekS := client.WeeklyPeriodSeconds
	far := at(T + 3*weekS)
	apart := []client.ProfileQuota{week(0, 10, far), week(weekS+1, 40, far)}
	expect(apart, 0, weekS+1, nil)
	exactly := []client.ProfileQuota{week(0, 10, far), week(weekS, 40, far)}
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
	lastSecond := []client.ProfileQuota{
		telemetrySampleReport("p1", uint64(until-1), nil, &telemetryRemaining{remaining: 90, reset: steady}),
		telemetrySampleReport("p1", uint64(until), nil, &telemetryRemaining{remaining: 80, reset: steady}),
	}
	if got, ok := WeeklyConsumptionOver(lastSecond, since, until); !ok || got.BasisPoints != 1000 || !got.Partial {
		t.Fatalf("last second = (%+v, %v)", got, ok)
	}

	// A deadline that moved before it elapsed is provider jitter, and a fall
	// in use with the same deadline is a top-up: neither is use.
	jitter := []client.ProfileQuota{week(0, 10, steady), week(3600, 20, at(T+500_900))}
	expect(jitter, 0, 3600, nil)
	topUp := []client.ProfileQuota{week(0, 20, steady), week(3600, 10, steady)}
	expect(topUp, 0, 3600, nil)
	// An unreadable interval beside a readable one leaves the span partial
	// and keeps the readable part's use.
	mixed := []client.ProfileQuota{
		week(0, 10, steady),
		week(3600, 20, at(T+500_900)),
		week(7200, 25, at(T+500_900)),
	}
	expect(mixed, 0, 7200, some(500, true))

	// Only the unscoped weekly allowance counts: a 5-hour window, a
	// model-scoped weekly window or a month window is another allowance, and
	// a probe carrying only those is no reading at the span's edge.
	fiveHour := []client.ProfileQuota{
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
	expect([]client.ProfileQuota{scoped, week(3600, 20, steady)}, 0, 3600, nil)
	monthly := []client.ProfileQuota{week(0, 10, steady), week(3600, 20, steady)}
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
	antigravityProbe := func(ts uint64, geminiScope string, geminiRemaining, claudeRemaining uint8) client.ProfileQuota {
		return client.ProfileQuota{
			ProfileID: "gemini",
			Harness:   core.HarnessKindAntigravity,
			Windows: []client.QuotaWindow{
				{
					Label:                "Week",
					RemainingPercent:     schedulerU8(claudeRemaining),
					DurationSeconds:      schedulerI64(client.WeeklyPeriodSeconds),
					ModelScope:           schedulerText("claude"),
					ResetsAtEpochSeconds: schedulerI64(reset),
				},
				{
					Label:                "Week",
					RemainingPercent:     schedulerU8(geminiRemaining),
					DurationSeconds:      schedulerI64(client.WeeklyPeriodSeconds),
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
		history := []client.ProfileQuota{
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
			func(string, string, uint64) ([]client.ProfileQuota, error) { return slices.Clone(history), nil }); err != nil {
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
