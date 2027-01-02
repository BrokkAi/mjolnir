// Port of mj-accounts/src/quota_telemetry.rs.

// Trailing-60-minute quota burn velocity, durable placement reservations,
// and category burn statistics for the unified runway gate.

package accounts

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// resetShiftToleranceSeconds is the tolerance for reset-deadline jitter
// before an interval is treated as a shifted deadline (Codex / Antigravity)
// and dropped from velocity.
const resetShiftToleranceSeconds int64 = 120

// velocityWindowSeconds is the trailing window over which clean
// `quota_history` intervals are integrated.
const velocityWindowSeconds int64 = 60 * 60

// HistoryLookbackSeconds is the lookback window loaded from `quota_history`
// so the first clean reading before the 60-minute boundary is included.
const HistoryLookbackSeconds uint64 = 90 * 60

// RatioLookbackSeconds: ratio history spans seven days. Re-logins that
// change the cache identity isolate immediately. Plan-tier changes with the
// same identity blend until the older readings age out.
const RatioLookbackSeconds uint64 = 7 * 24 * 60 * 60

const ratioRehydrateIntervalSeconds int64 = 60 * 60

// singleReadingReservationLookbackSeconds is the default reservation
// lookback when only a single clean reading exists.
const singleReadingReservationLookbackSeconds int64 = 10 * 60

// LocalCategorySwitchoverMinSamples is the minimum completed sessions with
// `category` populated before replacing the measured default burn/duration
// constants with local SQLite observations.
const LocalCategorySwitchoverMinSamples = 200

// LocalCategoryMaxSamples is the maximum recent completed sessions
// inspected per category during the hourly background refresh.
const LocalCategoryMaxSamples = 1000

// LocalCellMaxSamples is the maximum priced terminal sessions retained per
// category, model and effort.
const LocalCellMaxSamples = 500

// WindowKind is a quota window's length class. Short5h orders before Long.
type WindowKind int

const (
	WindowKindShort5h WindowKind = iota
	WindowKindLong
)

func WindowKindFromWindow(window *wiretypes.QuotaWindow) WindowKind {
	if window.IsFiveHour() {
		return WindowKindShort5h
	}
	return WindowKindLong
}

// WindowKey identifies one telemetry series. It is comparable so it can key
// a Go map; ModelScope with HasModelScope false is Rust's `None`.
type WindowKey struct {
	ProfileID     string
	CacheIdentity string
	WindowKind    WindowKind
	ModelScope    string
	HasModelScope bool
}

// NewWindowKey builds a key from an optional model scope.
func NewWindowKey(profileID, cacheIdentity string, windowKind WindowKind, modelScope *string) WindowKey {
	key := WindowKey{ProfileID: profileID, CacheIdentity: cacheIdentity, WindowKind: windowKind}
	if modelScope != nil {
		key.ModelScope, key.HasModelScope = *modelScope, true
	}
	return key
}

// Scope is the key's model scope, nil when it has none.
func (k WindowKey) Scope() *string {
	if !k.HasModelScope {
		return nil
	}
	scope := k.ModelScope
	return &scope
}

// Compare orders keys as Rust's derived Ord does (a missing scope first).
func (k WindowKey) Compare(other WindowKey) int {
	return cmp.Or(
		cmp.Compare(k.ProfileID, other.ProfileID),
		cmp.Compare(k.CacheIdentity, other.CacheIdentity),
		cmp.Compare(k.WindowKind, other.WindowKind),
		telemetryCompareBool(k.HasModelScope, other.HasModelScope),
		cmp.Compare(k.ModelScope, other.ModelScope),
	)
}

func telemetryCompareBool(left, right bool) int {
	switch {
	case left == right:
		return 0
	case !left:
		return -1
	}
	return 1
}

type WindowTelemetry struct {
	Trailing60mPctPerHour float64
	SecondToLastCleanTs   *int64
	FiveHourToWeeklyRatio *float64
	// HasTrailingInterval: some interval ending in the trailing 60 minutes
	// was measured, so Trailing60mPctPerHour is a reading rather than a
	// default.
	HasTrailingInterval bool
}

type RecentPlacement struct {
	Category              string
	Harness               *core.HarnessKind
	Model                 *string
	Effort                *string
	CreatedAtEpochSeconds int64
}

type CategoryBurnStats struct {
	MeanAPIUsd          float64
	RunwayDurationHours float64
	LocalSampleCount    int
}

// DefaultCategoryBurnStats is the measured category burn defaults from the
// 2026-11-21 live-store empirical analysis (180,417 turns / 50,192
// children; `c4ecd0f90d14c80a4f0d25104e36eebe/report.md`), with conservative
// initial defaults for unmeasured categories (`oracle`, `orchestrator`,
// `primary`). Replaced per category once `N >= 200` local completed
// sessions accumulate.
func DefaultCategoryBurnStats(category string) CategoryBurnStats {
	switch category {
	case "straightforward":
		return CategoryBurnStats{MeanAPIUsd: 0.12, RunwayDurationHours: 71.0 / 60.0}
	case "subtle":
		return CategoryBurnStats{MeanAPIUsd: 3.47, RunwayDurationHours: 166.0 / 60.0}
	case "reviewer", "brief_writer":
		return CategoryBurnStats{MeanAPIUsd: 0.22, RunwayDurationHours: 6.0 / 60.0}
	case "oracle":
		return CategoryBurnStats{MeanAPIUsd: 0.50, RunwayDurationHours: 15.0 / 60.0}
	case "supervisor", "orchestrator", "primary":
		return CategoryBurnStats{MeanAPIUsd: 5.00, RunwayDurationHours: 180.0 / 60.0}
	}
	return CategoryBurnStats{MeanAPIUsd: 0.50, RunwayDurationHours: 1.0}
}

// EffectiveWeeklyBudgetUsd scales the benchmark weekly budget to the
// profile's monthly plan price.
func EffectiveWeeklyBudgetUsd(weeklyBudgetUsd *float64, pEff float64, planUsdPerMonth *float64) *float64 {
	usable := func(value *float64) bool {
		return value != nil && !math.IsInf(*value, 0) && !math.IsNaN(*value) && *value > 0
	}
	if !usable(weeklyBudgetUsd) {
		return nil
	}
	planPrice := 200.0
	if usable(planUsdPerMonth) {
		planPrice = *planUsdPerMonth
	}
	scale := 1.0
	if usable(&pEff) {
		scale = pEff / planPrice
	}
	effectiveBudget := float64(*weeklyBudgetUsd * scale)
	if !usable(&effectiveBudget) {
		return nil
	}
	return &effectiveBudget
}

// MeanBurnWeeklyPct converts a task's USD cost into weekly quota percentage
// points.
func MeanBurnWeeklyPct(meanAPIUsd float64, weeklyBudgetUsd *float64, pEff float64, planUsdPerMonth *float64) float64 {
	budget := EffectiveWeeklyBudgetUsd(weeklyBudgetUsd, pEff, planUsdPerMonth)
	if budget == nil {
		return 0
	}
	return schedulerMax(float64(100*meanAPIUsd) / *budget, 0)
}

// MeanBurnForWindowPct converts a weekly percentage burn into a 5-hour
// percentage burn when the profile has an observed
// `five_hour_to_weekly_ratio`. When no paired ratio is observed, returns 0
// so the 5h runway gate relies on `v_5h * min(d_category, t_5h_left)`.
func MeanBurnForWindowPct(meanAPIUsd float64, windowKind WindowKind, weeklyBudgetUsd *float64, pEff float64, planUsdPerMonth *float64, fiveHourToWeeklyRatio *float64) float64 {
	weeklyPct := MeanBurnWeeklyPct(meanAPIUsd, weeklyBudgetUsd, pEff, planUsdPerMonth)
	if windowKind == WindowKindLong {
		return weeklyPct
	}
	if ratio := fiveHourToWeeklyRatio; ratio != nil && !math.IsInf(*ratio, 0) && !math.IsNaN(*ratio) && *ratio > 0 {
		return float64(weeklyPct * *ratio)
	}
	return 0
}

// PaidSpillCounters count how draws placed work: on paid use, on an unsafe
// subscription, or nowhere.
type PaidSpillCounters struct {
	TotalDraws                  uint64
	EmptyDraws                  uint64
	EmptyDrawsByCategory        map[string]uint64
	UnsafeSubFallback           uint64
	UnsafeSubFallbackByCategory map[string]uint64
	// PaidSpillExhaustedOrAbsent counts paid placements. Paid use ranks
	// after every subscription with quota left, so each one means the
	// subscriptions were exhausted or absent.
	PaidSpillExhaustedOrAbsent uint64
}

// clone is Rust's derived Clone: the maps are copied, not shared.
func (c PaidSpillCounters) clone() PaidSpillCounters {
	c.EmptyDrawsByCategory = maps.Clone(c.EmptyDrawsByCategory)
	c.UnsafeSubFallbackByCategory = maps.Clone(c.UnsafeSubFallbackByCategory)
	return c
}

type QuotaTelemetrySnapshot struct {
	PreferredProfiles map[string]struct{}
	Projections       []core.ProfileQuotaProjection
	PaidSpillCounters PaidSpillCounters
	Windows           map[WindowKey]WindowTelemetry
	RecentPlacements  map[string][]RecentPlacement
	CategoryStats     map[string]CategoryBurnStats
	CellCosts         map[store.CellCostKey]store.CellCostObservation
	// WeeklyReserves is the refresh-time cross-role weekly reserve plan,
	// shared like Rust's Arc. Nil (an empty plan) until the first refresh,
	// which leaves every draw with zero reserve.
	WeeklyReserves *CrossRoleReservePlan
}

// weeklyReservePlan is the snapshot's plan, an empty one before the first
// refresh (Rust's default Arc).
func (s *QuotaTelemetrySnapshot) weeklyReservePlan() *CrossRoleReservePlan {
	if s.WeeklyReserves == nil {
		return &CrossRoleReservePlan{}
	}
	return s.WeeklyReserves
}

// ResolveCallerMembership is the caller role's protection status, decided
// at refresh time and looked up by pinned session, then role (and
// configured model for split reviewer legs). Never derived from the
// candidates that survived this draw: a cooled peer must not make a
// flexible role look protected or a protected reviewer look flexible.
func (s *QuotaTelemetrySnapshot) ResolveCallerMembership(category string, reviewerChoice *core.SubagentChoice, sessionID *string) RoleReserveMembership {
	plan := s.weeklyReservePlan()
	if sessionID != nil {
		if membership, ok := plan.PinnedSessionMembership[*sessionID]; ok {
			return membership
		}
	}
	canonical, ok := store.CanonicalObservedCategory(category)
	if !ok {
		canonical = category
	}
	if canonical == "reviewer" {
		if reviewerChoice == nil {
			if membership, ok := plan.RoleMembership["reviewer"]; ok {
				return membership
			}
			return RoleReserveFlexible
		}
		requested := NewReviewerLegKey(reviewerChoice)
		if membership, ok := plan.ReviewerLegMembership[requested]; ok {
			return membership
		}
		wanted := core.NormalizeModel(requested.Model)
		for _, leg := range slices.SortedFunc(maps.Keys(plan.ReviewerLegMembership), ReviewerLegKey.Compare) {
			if leg.Harness == requested.Harness && leg.Effort == requested.Effort && leg.HasEffort == requested.HasEffort && core.NormalizeModel(leg.Model) == wanted {
				return plan.ReviewerLegMembership[leg]
			}
		}
		return RoleReserveFlexible
	}
	if membership, ok := plan.RoleMembership[canonical]; ok {
		return membership
	}
	return RoleReserveFlexible
}

// CrossRoleReservePct is the weekly percentage points the caller must leave
// untouched on the physical pool behind `(profile_id, model_scope)`. Zero
// when the plan does not map the profile or reserves nothing there.
func (s *QuotaTelemetrySnapshot) CrossRoleReservePct(profileID string, modelScope *string, caller RoleReserveMembership) float64 {
	plan := s.weeklyReservePlan()
	pool, ok := plan.ProfileToPool[NewProfilePoolKey(profileID, modelScope)]
	if !ok {
		return 0.0
	}
	return plan.ReserveAgainst(pool, caller)
}

// ReserveSolverError is why the cross-role reserve solver produced no
// protection, when it failed. Surfaced by `mj quota` so a solver failure is
// never silent.
func (s *QuotaTelemetrySnapshot) ReserveSolverError() *string {
	if status := s.weeklyReservePlan().Status; status.Kind == ReserveSolveFailed {
		reason := status.Reason
		return &reason
	}
	return nil
}

// CategoryStatsFor is the category's local statistics, else its defaults
// (Rust: `QuotaTelemetrySnapshot::category_stats`, renamed because Go
// cannot give a method its field's name).
func (s *QuotaTelemetrySnapshot) CategoryStatsFor(category string) CategoryBurnStats {
	if stats, ok := s.CategoryStats[category]; ok {
		return stats
	}
	return DefaultCategoryBurnStats(category)
}

// CellCostObservation sums the observed cells of a category, harness, and
// model. With an effort it adds the cell with that effort to the cell with no
// recorded effort; without one it adds every effort's cell. It never falls
// back to another harness's samples.
func (s *QuotaTelemetrySnapshot) CellCostObservation(category string, harness core.HarnessKind, model string, effort *string) *store.CellCostObservation {
	canonical, ok := store.CanonicalObservedCategory(category)
	if !ok {
		canonical = category
	}
	key := store.NewHarnessCellCostKey(canonical, harness, core.UsagePricingNormalizeModel(strings.TrimSpace(model)), nil)
	var total store.CellCostObservation
	add := func(observation store.CellCostObservation) {
		total.TotalAPIUsd += observation.TotalAPIUsd
		total.SampleCount += observation.SampleCount
	}
	if normalized := normalizedCellEffort(effort); normalized != nil {
		if observation, ok := s.CellCosts[key]; ok {
			add(observation)
		}
		key = store.NewHarnessCellCostKey(key.Category, key.Harness, key.Model, normalized)
		if observation, ok := s.CellCosts[key]; ok {
			add(observation)
		}
	} else {
		// Rust's BTreeMap range: every effort of the cell, in key order.
		var cells []store.CellCostKey
		for cell := range s.CellCosts {
			if cell.Category == key.Category && cell.Harness == key.Harness && cell.Model == key.Model {
				cells = append(cells, cell)
			}
		}
		slices.SortFunc(cells, store.CellCostKey.Compare)
		for _, cell := range cells {
			add(s.CellCosts[cell])
		}
	}
	if total.SampleCount == 0 {
		return nil
	}
	return &total
}

// WindowTelemetry is the telemetry of one window. With a cache identity
// only that exact login's series matches; without one, the first series of
// the profile, kind and scope in key order.
func (s *QuotaTelemetrySnapshot) WindowTelemetry(profileID string, cacheIdentity *string, windowKind WindowKind, modelScope *string) *WindowTelemetry {
	if cacheIdentity != nil {
		// Exact match on `(profile_id, cache_identity)`: never mix history
		// from a superseded login identity.
		telemetry, ok := s.Windows[NewWindowKey(profileID, *cacheIdentity, windowKind, modelScope)]
		if !ok {
			return nil
		}
		return &telemetry
	}
	// Fallback match by `(profile_id, window_kind, model_scope)` only when
	// callers do not carry `cache_identity`: the first in key order.
	var (
		best  WindowKey
		found bool
	)
	for key := range s.Windows {
		if key.ProfileID != profileID || key.WindowKind != windowKind || key.HasModelScope != (modelScope != nil) ||
			(modelScope != nil && key.ModelScope != *modelScope) {
			continue
		}
		if !found || key.Compare(best) < 0 {
			best, found = key, true
		}
	}
	if !found {
		return nil
	}
	telemetry := s.Windows[best]
	return &telemetry
}

// QualifyingPlacements is the placements on profileID created strictly
// after secondToLastCleanTs, or within the history lookback before
// nowSeconds when there is no such probe, and at or after
// minInclusiveTs when it is set.
func (s *QuotaTelemetrySnapshot) QualifyingPlacements(profileID string, secondToLastCleanTs, minInclusiveTs *int64, nowSeconds int64) []*RecentPlacement {
	placements := s.RecentPlacements[profileID]
	qualifying := make([]*RecentPlacement, 0, len(placements))
	for index := range placements {
		created := placements[index].CreatedAtEpochSeconds
		if secondToLastCleanTs != nil {
			if created <= *secondToLastCleanTs {
				continue
			}
		} else if created < core.SaturatingSubInt64(nowSeconds, int64(HistoryLookbackSeconds)) {
			continue
		}
		if minInclusiveTs != nil && created < *minInclusiveTs {
			continue
		}
		qualifying = append(qualifying, &placements[index])
	}
	return qualifying
}

// ReservedPct sums `mean_burn_pct(placement.category, window_kind)` over
// placements on profileID created strictly after secondToLastCleanTs (or
// all recent placements if secondToLastCleanTs is nil).
func (s *QuotaTelemetrySnapshot) ReservedPct(profileID string, windowKind WindowKind, secondToLastCleanTs *int64, weeklyBudgetUsd *float64, pEff float64, planUsdPerMonth *float64, fiveHourToWeeklyRatio *float64, nowSeconds int64) float64 {
	sum := 0.0
	for _, placement := range s.QualifyingPlacements(profileID, secondToLastCleanTs, nil, nowSeconds) {
		stats := s.CategoryStatsFor(placement.Category)
		sum += MeanBurnForWindowPct(stats.MeanAPIUsd, windowKind, weeklyBudgetUsd, pEff, planUsdPerMonth, fiveHourToWeeklyRatio)
	}
	return sum
}

// telemetryDebugWindowKind is Rust's Debug of an `Option<WindowKind>`.
func telemetryDebugWindowKind(kind *WindowKind) string {
	switch {
	case kind == nil:
		return "None"
	case *kind == WindowKindShort5h:
		return "Some(Short5h)"
	}
	return "Some(Long)"
}

// telemetryDebugOptionalFloat is Rust's Debug of an `Option<f64>`.
func telemetryDebugOptionalFloat(value *float64) string {
	if value == nil {
		return "None"
	}
	return "Some(" + telemetryDebugFloat(*value) + ")"
}

// telemetryDebugFloat is Rust's Debug of an f64: always a decimal point or
// an exponent.
func telemetryDebugFloat(value float64) string {
	switch {
	case math.IsNaN(value):
		return "NaN"
	case math.IsInf(value, 1):
		return "inf"
	case math.IsInf(value, -1):
		return "-inf"
	}
	if abs := math.Abs(value); abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(value, 'e', -1, 64), "e")
		exponent = strings.TrimPrefix(exponent, "+")
		if strings.HasPrefix(exponent, "-") {
			exponent = "-" + strings.TrimLeft(exponent[1:], "0")
		} else {
			exponent = strings.TrimLeft(exponent, "0")
		}
		return mantissa + "e" + exponent
	}
	text := strconv.FormatFloat(value, 'f', -1, 64)
	if !strings.Contains(text, ".") {
		text += ".0"
	}
	return text
}

// telemetryDebugOption is Rust's Debug of an `Option<String>`.
func telemetryDebugOption(value *string) string {
	if value == nil {
		return "None"
	}
	return fmt.Sprintf("Some(%q)", *value)
}

func normalizedCellEffort(effort *string) *string {
	if effort == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*effort)
	if trimmed == "" {
		return nil
	}
	normalized := core.ASCIILowercase(trimmed)
	return &normalized
}

// windowUsedPct extracts usage percentage in `[0.0, 100.0]` from a
// QuotaWindow: `100.0 * used / limit` when both `used` and `limit > 0`, else
// `100.0 - remaining_percent`.
func windowUsedPct(window *wiretypes.QuotaWindow) (float64, bool) {
	if window.Used != nil && window.Limit != nil && *window.Limit > 0 {
		return min(max(float64(100*float64(*window.Used))/float64(*window.Limit), 0), 100), true
	}
	if window.RemainingPercent != nil {
		return min(max(100-float64(*window.RemainingPercent), 0), 100), true
	}
	return 0, false
}

type samplePoint struct {
	missingWeekly bool
	noAllowance   bool
	price         *uint32
	identity      quotaLogin
	ts            int64
	usedPct       float64
	resetsAt      *int64
}

// ComputeWindowTelemetry computes WindowTelemetry entries for one
// `(profile_id, cache_identity)` from raw `quota_history` rows (in any
// order).
func ComputeWindowTelemetry(profileID, cacheIdentity string, history []wiretypes.ProfileQuota, nowSeconds int64) map[WindowKey]WindowTelemetry {
	clean := cleanHistory(history)

	cutoff := core.SaturatingSubInt64(nowSeconds, velocityWindowSeconds)

	// Group clean samples by (window_kind, model_scope).
	type seriesKey struct {
		kind  WindowKind
		scope telemetryScope
	}
	series := map[seriesKey][]samplePoint{}
	seriesOrder := []seriesKey{}
	for _, row := range clean {
		ts := quotaRowTimestamp(row)
		for index := range row.Windows {
			window := &row.Windows[index]
			usedPct, ok := windowUsedPct(window)
			if !ok {
				continue
			}
			key := seriesKey{kind: WindowKindFromWindow(window), scope: telemetryScopeOf(window.ModelScope)}
			if _, seen := series[key]; !seen {
				seriesOrder = append(seriesOrder, key)
			}
			series[key] = append(series[key], samplePoint{ts: ts, usedPct: usedPct, resetsAt: window.ResetsAtEpochSeconds})
		}
	}

	sumsByScope := ratioSums{}
	accumulateRatioDeltas(clean, nil, sumsByScope)

	out := map[WindowKey]WindowTelemetry{}
	for _, key := range seriesOrder {
		points := series[key]
		var secondToLastCleanTs *int64
		switch len(points) {
		case 0:
		case 1:
			value := core.SaturatingSubInt64(points[0].ts, singleReadingReservationLookbackSeconds)
			secondToLastCleanTs = &value
		default:
			value := points[len(points)-2].ts
			secondToLastCleanTs = &value
		}

		sumDeltaUsed, sumDeltaHours := 0.0, 0.0
		for index := 0; index+1 < len(points); index++ {
			prev, cur := &points[index], &points[index+1]
			// Only integrate intervals whose end lies within the trailing 60
			// minutes.
			if cur.ts < cutoff {
				continue
			}
			if isCorruptedInterval(prev.ts, cur.ts, prev.usedPct, cur.usedPct, prev.resetsAt, cur.resetsAt) {
				continue
			}
			sumDeltaUsed += cur.usedPct - prev.usedPct
			sumDeltaHours += float64(cur.ts-prev.ts) / 3600.0
		}
		trailing := 0.0
		if sumDeltaHours > 0 {
			trailing = max(sumDeltaUsed/sumDeltaHours, 0)
		}

		fiveHourToWeeklyRatio := ratioForScope(sumsByScope, key.scope)

		out[NewWindowKey(profileID, cacheIdentity, key.kind, key.scope.pointer())] = WindowTelemetry{
			Trailing60mPctPerHour: trailing,
			HasTrailingInterval:   sumDeltaHours > 0,
			SecondToLastCleanTs:   secondToLastCleanTs,
			FiveHourToWeeklyRatio: fiveHourToWeeklyRatio,
		}
	}
	return out
}

func cleanHistory(history []wiretypes.ProfileQuota) []*wiretypes.ProfileQuota {
	clean := []*wiretypes.ProfileQuota{}
	for index := range history {
		if history[index].Error == nil && len(history[index].Windows) > 0 {
			clean = append(clean, &history[index])
		}
	}
	sort.SliceStable(clean, func(left, right int) bool {
		return clean[left].RefreshedAtEpochSeconds < clean[right].RefreshedAtEpochSeconds
	})
	return clean
}

// quotaRowTimestamp is a row's refresh time as i64, saturating.
func quotaRowTimestamp(row *wiretypes.ProfileQuota) int64 {
	if row.RefreshedAtEpochSeconds > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(row.RefreshedAtEpochSeconds)
}

// ratioSums holds the summed (5h delta, long delta) per model scope.
type ratioSums = map[telemetryScope][2]float64

// accumulateRatioDeltas adds the paired 5h and long deltas of consecutive
// clean rows to sumsByScope, skipping pairs that end at or before
// minCurTsExclusive. It returns the latest clean row's timestamp.
func accumulateRatioDeltas(clean []*wiretypes.ProfileQuota, minCurTsExclusive *int64, sumsByScope ratioSums) *int64 {
	for pairIndex := 0; pairIndex+1 < len(clean); pairIndex++ {
		prev, cur := clean[pairIndex], clean[pairIndex+1]
		prevTs, curTs := quotaRowTimestamp(prev), quotaRowTimestamp(cur)
		if curTs <= prevTs || (minCurTsExclusive != nil && curTs <= *minCurTsExclusive) {
			continue
		}
		// Match windows by (kind, model_scope) between prev and cur.
		shortDeltas := map[telemetryScope]float64{}
		longDeltas := map[telemetryScope]float64{}
		for curIndex := range cur.Windows {
			curWindow := &cur.Windows[curIndex]
			curUsed, ok := windowUsedPct(curWindow)
			if !ok {
				continue
			}
			kind := WindowKindFromWindow(curWindow)
			curScope := telemetryScopeOf(curWindow.ModelScope)
			var prevWindow *wiretypes.QuotaWindow
			for prevIndex := range prev.Windows {
				candidate := &prev.Windows[prevIndex]
				if WindowKindFromWindow(candidate) == kind && telemetryScopeOf(candidate.ModelScope) == curScope {
					prevWindow = candidate
					break
				}
			}
			if prevWindow == nil {
				continue
			}
			prevUsed, ok := windowUsedPct(prevWindow)
			if !ok {
				continue
			}
			if isCorruptedInterval(prevTs, curTs, prevUsed, curUsed, prevWindow.ResetsAtEpochSeconds, curWindow.ResetsAtEpochSeconds) {
				continue
			}
			delta := curUsed - prevUsed
			switch kind {
			case WindowKindShort5h:
				shortDeltas[curScope] = delta
			case WindowKindLong:
				longDeltas[curScope] = delta
			}
		}
		for scope, delta5h := range shortDeltas {
			deltaLong, ok := longDeltas[scope]
			if !ok {
				deltaLong, ok = longDeltas[telemetryScope{}]
			}
			if ok && (delta5h > 0 || deltaLong > 0) {
				entry := sumsByScope[scope]
				entry[0] += delta5h
				entry[1] += deltaLong
				sumsByScope[scope] = entry
			}
		}
	}
	if len(clean) == 0 {
		return nil
	}
	last := quotaRowTimestamp(clean[len(clean)-1])
	return &last
}

func ratioForScope(sumsByScope ratioSums, scope telemetryScope) *float64 {
	sums, ok := sumsByScope[scope]
	if !ok {
		sums, ok = sumsByScope[telemetryScope{}]
	}
	if !ok || !(sums[1] > 0 && sums[0] > 0) {
		return nil
	}
	ratio := sums[0] / sums[1]
	return &ratio
}

// telemetryScope is an optional model scope usable as a map key; the zero
// value is Rust's `None`.
type telemetryScope struct {
	scope   string
	present bool
}

func telemetryScopeOf(scope *string) telemetryScope {
	if scope == nil {
		return telemetryScope{}
	}
	return telemetryScope{scope: *scope, present: true}
}

func (s telemetryScope) pointer() *string {
	if !s.present {
		return nil
	}
	scope := s.scope
	return &scope
}

func isCorruptedInterval(prevTs, curTs int64, prevUsed, curUsed float64, prevReset, curReset *int64) bool {
	if curTs <= prevTs || curUsed < prevUsed {
		return true
	}
	if prevReset != nil && curReset != nil {
		shift := *curReset - *prevReset
		if shift > resetShiftToleranceSeconds || shift < -resetShiftToleranceSeconds {
			return true
		}
	}
	return false
}

// A cache key identifies the configured source, which can be reused
// after signing in to another account in the same directory.
type quotaLogin struct {
	source  string
	account string
}

func (p *QuotaUsageProfile) loginForReading(source string, reading *wiretypes.ProfileQuota) quotaLogin {
	login := quotaLogin{source: source}
	if hash := QuotaAccountIdentity(nil, reading); hash != nil {
		login.account = *hash
	}
	if login == p.legacyMuseHome {
		login.account = ""
	}
	return login
}

func sameQuotaPlan(a, b *uint32) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

// QuotaUsageProfile groups successive logins by recorded profile name.
// Current is set only for an enabled profile with a poller publication.
type QuotaUsageProfile struct {
	ProfileID       string
	CacheIdentities []string
	Current         *QuotaReportPublication
	KeepUnmeasured  bool
	legacyMuseHome  quotaLogin
}

// NewQuotaUsageProfile recognizes older Muse probes that recorded a home
// hash when Meta omitted the email. Only the configured source can verify
// that hash. The same profile name may have used other homes in the past.
func NewQuotaUsageProfile(id string, profile *core.HarnessProfile, identities []string) QuotaUsageProfile {
	usage := QuotaUsageProfile{ProfileID: id, CacheIdentities: identities}
	if home := QuotaAccountIdentity(profile, nil); home != nil {
		request := QuotaRefreshRequestForProfile(id, profile, "")
		usage.legacyMuseHome = quotaLogin{source: request.CacheIdentity(), account: *home}
	}
	return usage
}

// WeeklyQuotaUsage measures the selected hours once. The first result is
// historical usage by profile, the second is restricted to the current
// login for use with its live balance.
func WeeklyQuotaUsage(profiles []QuotaUsageProfile, intervals [][2]int64, hours []core.HourlyUsage) ([]core.ProfileQuotaUsage, map[string]core.ProfileQuotaUsage) {
	return weeklyQuotaUsageWithLoader(profiles, intervals, func(identity, profile string, start, end uint64) ([]wiretypes.ProfileQuota, error) {
		// Identify sources over the same chart before clipping to selected
		// hours. Zooming into a gap must not turn it into measured usage.
		if len(hours) > 0 && hours[0].StartMs >= 0 {
			start = min(start, uint64(hours[0].StartMs)/1000)
			end = max(end, uint64(hours[len(hours)-1].StartMs)/1000+uint64(core.HourMs/1000))
		}
		return store.LoadQuotaHistoryBracketing(identity, profile, start, end, uint64(wiretypes.WeeklyPeriodSeconds), func(q *wiretypes.ProfileQuota) bool { return q.Error == nil })
	})
}

func weeklyQuotaUsageWithLoader(profiles []QuotaUsageProfile, intervals [][2]int64, load func(identity, profile string, start, end uint64) ([]wiretypes.ProfileQuota, error)) ([]core.ProfileQuotaUsage, map[string]core.ProfileQuotaUsage) {
	spans := make([][2]int64, 0, len(intervals))
	for _, interval := range intervals {
		since, until := weeklyUsageSpan(interval[0], interval[1])
		spans = append(spans, [2]int64{since, until})
	}
	usage := make([]core.ProfileQuotaUsage, 0, len(profiles))
	live := map[string]core.ProfileQuotaUsage{}
	for _, profile := range profiles {
		var readings []samplePoint
		var observed bool
		var price *uint32
		for _, identity := range profile.CacheIdentities {
			if len(spans) == 0 || spans[0][0] < 0 {
				continue
			}
			history, err := load(identity, profile.ProfileID, uint64(spans[0][0]), uint64(spans[len(spans)-1][1]))
			if err != nil {
				slog.Warn("could not read the stored quota probes for the usage report", "profile_id", profile.ProfileID, "error", err)
				continue
			}
			for i := range history {
				if history[i].Error != nil {
					continue
				}
				// A successful probe can reveal a login switch even if the
				// allowance is missing. Keep it in chronological order.
				point, ok := weeklyReading(&history[i])
				if !ok {
					point = samplePoint{ts: quotaRowTimestamp(&history[i]), missingWeekly: true}
				}
				point.identity = profile.loginForReading(identity, &history[i])
				point.price = history[i].MonthlyPriceUsd
				point.noAllowance = history[i].IsUsagePriced() || history[i].IsNotReported()
				readings = append(readings, point)
			}
		}
		// Bracketing probes can measure an interval even when neither
		// probe falls inside it. A lone probe only counts inside a span.
		measured := intervalsBetweenReadings(readings, spans)
		// Billing labels need direct evidence in every selected span.
		// Bracketing readings only contribute to measured consumption.
		noAllowance := len(spans) > 0
		for _, span := range spans {
			seen := false
			for _, point := range readings {
				if point.ts < span[0] || point.ts >= span[1] {
					continue
				}
				seen = true
				if !point.noAllowance {
					noAllowance, price = false, point.price
				}
			}
			observed = observed || seen
			noAllowance = noAllowance && seen
		}
		if len(measured) == 0 {
			if !observed && !profile.KeepUnmeasured {
				continue
			}
			if noAllowance {
				usage = append(usage, core.ProfileQuotaUsage{Profile: profile.ProfileID, NoAllowance: true})
				continue
			}
		}
		row := func(samples []measuredInterval, price *uint32) core.ProfileQuotaUsage {
			q := core.ProfileQuotaUsage{Profile: profile.ProfileID, MonthlyPriceUsd: price}
			if len(spans) == 0 {
				q.ConsumedBasisPoints, q.CoveredSeconds = new(uint64), new(uint64)
			} else if consumption, covered, ok := summarizeConsumption(samples, spans); ok {
				seconds := uint64(covered)
				q.ConsumedBasisPoints, q.CoveredSeconds = &consumption.BasisPoints, &seconds
				q.Partial = consumption.Partial
			}
			return q
		}
		historical := row(measured, price)
		if len(measured) > 0 {
			historical.MonthlyPriceUsd, historical.PlanWeights = quotaPlanWeights(measured)
		}
		usage = append(usage, historical)
		if pub := profile.Current; pub != nil {
			reading := pub.Report
			if reading == nil {
				reading = pub.LastGood
			}
			if reading == nil {
				continue
			}
			login := profile.loginForReading(pub.CacheIdentity, reading)
			current := slices.DeleteFunc(measured, func(m measuredInterval) bool {
				return m.identity != login || !sameQuotaPlan(m.price, reading.MonthlyPriceUsd)
			})
			live[profile.ProfileID] = row(current, reading.MonthlyPriceUsd)
		}
	}
	return usage, live
}

// quotaPlanWeights uses the ending observation's price for each clipped
// interval. A missing price leaves the profile eligible for equal weighting.
func quotaPlanWeights(samples []measuredInterval) (*uint32, *core.QuotaPlanWeights) {
	first := samples[0].price
	var totals core.QuotaPlanWeights
	mixed := false
	for _, sample := range samples {
		if sample.price == nil || *sample.price == 0 {
			return nil, nil
		}
		mixed = mixed || *sample.price != *first
		price := float64(*sample.price)
		totals.PriceBasisPoints += float64(float64(price*sample.usedPct) * 100)
		totals.PriceSeconds += float64(price * float64(sample.end-sample.start))
	}
	if mixed {
		return nil, &totals
	}
	return first, nil
}

// weeklyUsageSpan is a report span in whole seconds, since inclusive and
// until exclusive, from the report's millisecond bounds, whose untilMs is
// inclusive: a completed hour ends at HH:59:59.999, and its last second must
// count.
func weeklyUsageSpan(sinceMs, untilMs int64) (int64, int64) {
	until := telemetryDivEuclid(untilMs, 1000)
	if until < math.MaxInt64 {
		until++
	}
	return telemetryDivEuclid(sinceMs, 1000), until
}

// telemetryDivEuclid is Rust's i64::div_euclid for a positive divisor.
func telemetryDivEuclid(value, divisor int64) int64 {
	quotient := value / divisor
	if value%divisor < 0 {
		quotient--
	}
	return quotient
}

// weeklyReading is the primary weekly reading of a successful probe: the
// one interpretation both the history reader's edge search and the
// measurement use. A reading whose own reset time has passed describes no
// live weekly window (the provider has not yet reported the next one), so it
// is not a reading.
func weeklyReading(probe *wiretypes.ProfileQuota) (samplePoint, bool) {
	if probe.Error != nil {
		return samplePoint{}, false
	}
	window := probe.PrimaryWeeklyWindow()
	if window == nil {
		return samplePoint{}, false
	}
	return sampleForWindow(probe, window)
}

// sampleForWindow is a successful probe's reading of one window; a window
// whose own reset time has passed is no reading.
func sampleForWindow(probe *wiretypes.ProfileQuota, window *wiretypes.QuotaWindow) (samplePoint, bool) {
	if probe.Error != nil {
		return samplePoint{}, false
	}
	ts := quotaRowTimestamp(probe)
	if window.ResetsAtEpochSeconds != nil && *window.ResetsAtEpochSeconds <= ts {
		return samplePoint{}, false
	}
	used, ok := windowUsedPct(window)
	if !ok {
		return samplePoint{}, false
	}
	return samplePoint{ts: ts, usedPct: used, resetsAt: window.ResetsAtEpochSeconds}, true
}

// HasWeeklyReading reports whether the probe carries a weekly reading the
// measurement can use.
func HasWeeklyReading(probe *wiretypes.ProfileQuota) bool {
	_, ok := weeklyReading(probe)
	return ok
}

// WeeklyConsumption is the weekly quota consumed over a span and whether
// the probes covered all of it.
type WeeklyConsumption struct {
	// BasisPoints: 10,000 is all of one weekly allowance.
	BasisPoints uint64
	// Partial: some of the span could not be measured: it lies before the
	// first reading or after the last, or it is an interval that could not
	// be read.
	Partial bool
}

// WeeklyConsumptionOver is the weekly quota consumed over since..until
// (epoch seconds, until exclusive), estimated from the probes around and
// inside the span (Rust's weekly_consumption).
//   - Consecutive probes that both read the unscoped weekly window give the
//     used-percent growth between them; an interval crossing a span edge
//     counts in proportion to the part inside, as if use were even, which
//     can over- or under-count that edge.
//   - A probe whose own reset time has passed is no reading (weeklyReading),
//     so a counter left standing after its deadline is never an endpoint.
//   - When the weekly deadline fell inside the interval (the old deadline is
//     at or before the later probe) and the next deadline is later, only the
//     later reading counts, spread from the old deadline to that probe. What
//     was used before the reset is lost, so that part of the span is not
//     covered.
//   - Intervals that cannot be read as use count for nothing and are not
//     covered: a deadline that moved without elapsing (provider jitter), a
//     fall in use with no reset, and probes more than one weekly period
//     apart, which hide whole allowance cycles.
//   - Nothing is extrapolated before the first reading or past the last, so
//     a span ending now is partial.
//
// Partial is true unless every second of the span lies in a measured
// interval. False when no interval overlapping the span could be measured,
// which is not the same as measuring zero use.
func WeeklyConsumptionOver(history []wiretypes.ProfileQuota, since, until int64) (WeeklyConsumption, bool) {
	return weeklyConsumptionInSpans(history, [][2]int64{{since, until}})
}

// weeklyConsumptionInSpans is WeeklyConsumptionOver for several spans
// (each since inclusive, until exclusive).
func weeklyConsumptionInSpans(history []wiretypes.ProfileQuota, spans [][2]int64) (WeeklyConsumption, bool) {
	consumption, _, ok := weeklyConsumptionWithCoverage(history, spans)
	return consumption, ok
}

// weeklyConsumptionWithCoverage is weeklyConsumptionInSpans with the seconds
// of the spans it measured.
func weeklyConsumptionWithCoverage(history []wiretypes.ProfileQuota, spans [][2]int64) (WeeklyConsumption, int64, bool) {
	return consumptionWithCoverage(history, spans, weeklyReading)
}

// consumptionWithCoverage is weeklyConsumptionInSpans over the readings
// reading takes from each probe, with the seconds of the spans it measured.
// weeklyIntervalCoverage is `(consumed percentage points, covered seconds,
// measured intervals)`, where each interval is in epoch seconds.
type weeklyIntervalCoverage struct {
	consumedPct float64
	covered     int64
	intervals   [][2]int64
}

// weeklyConsumptionWithIntervals is the 7-day weekly percentage points
// consumed over spans, with the intervals whose probes actually measured
// them. Each interval is the probe pair's `(from, to)` clipped to the span,
// so a caller can pair demand booked in an hour with the time the account
// was observed.
func weeklyConsumptionWithIntervals(history []wiretypes.ProfileQuota, scope *string, spans [][2]int64) (weeklyIntervalCoverage, bool) {
	intervals := measuredIntervals(history, spans, func(report *wiretypes.ProfileQuota) (samplePoint, bool) {
		window := weeklyWindowForScope(report, scope)
		if window == nil {
			return samplePoint{}, false
		}
		return sampleForWindow(report, window)
	})
	coverage := weeklyIntervalCoverage{}
	for _, interval := range intervals {
		coverage.covered += interval.end - interval.start
	}
	if coverage.covered <= 0 {
		return weeklyIntervalCoverage{}, false
	}
	for _, interval := range intervals {
		coverage.consumedPct += interval.usedPct
		coverage.intervals = append(coverage.intervals, [2]int64{interval.start, interval.end})
	}
	return coverage, true
}

// measuredInterval is one probe pair's measured interval, clipped to the
// measured spans, and the share of that pair's use falling inside it.
type measuredInterval struct {
	identity quotaLogin
	price    *uint32
	start    int64
	end      int64
	usedPct  float64
}

// measuredIntervals is every interval between consecutive probes whose use
// can be measured, clipped to spans. This is the only implementation of the
// interval validation both the weekly measurement and the empirical
// calibration use: a deadline that moved without elapsing, a fall in use
// with no reset, probes more than one weekly period apart, and an
// unreadable reset split all reject an interval here.
func measuredIntervals(history []wiretypes.ProfileQuota, spans [][2]int64, reading func(*wiretypes.ProfileQuota) (samplePoint, bool)) []measuredInterval {
	var readings []samplePoint
	for index := range history {
		if point, ok := reading(&history[index]); ok {
			readings = append(readings, point)
		}
	}
	return intervalsBetweenReadings(readings, spans)
}

func intervalsBetweenReadings(readings []samplePoint, spans [][2]int64) []measuredInterval {
	slices.SortStableFunc(readings, func(a, b samplePoint) int { return cmp.Compare(a.ts, b.ts) })
	// Use the configured source alone only when it supplies no account
	// IDs. Otherwise require two matching IDs and never infer a missing one.
	identified := map[string]bool{}
	for _, point := range readings {
		if point.identity.account != "" {
			identified[point.identity.source] = true
		}
	}
	var intervals []measuredInterval
	for index := 1; index < len(readings); index++ {
		prev, cur := &readings[index-1], &readings[index]
		// A reset tells us when the window changed, not when a plan changed.
		if cur.missingWeekly || prev.missingWeekly || !sameQuotaPlan(prev.price, cur.price) {
			continue
		}
		if cur.identity != prev.identity || (cur.identity.account == "" && identified[cur.identity.source]) {
			continue
		}
		if cur.ts <= prev.ts || cur.ts-prev.ts > wiretypes.WeeklyPeriodSeconds {
			continue
		}
		var from int64
		var used float64
		switch {
		case prev.resetsAt != nil && cur.resetsAt != nil &&
			(*cur.resetsAt-*prev.resetsAt > resetShiftToleranceSeconds || *cur.resetsAt-*prev.resetsAt < -resetShiftToleranceSeconds):
			old := *prev.resetsAt
			// A reset happened between the probes only if the old deadline
			// (after the earlier probe, which weeklyReading ensures) fell by
			// the later one; otherwise the use cannot be split.
			if old > cur.ts {
				continue
			}
			from, used = old, cur.usedPct
		case cur.usedPct < prev.usedPct:
			continue
		default:
			from, used = prev.ts, cur.usedPct-prev.usedPct
		}
		if cur.ts <= from {
			continue
		}
		for _, span := range spans {
			start := max(from, span[0])
			end := min(cur.ts, span[1])
			if end <= start {
				continue
			}
			intervals = append(intervals, measuredInterval{
				identity: cur.identity, price: cur.price,
				start:   start,
				end:     end,
				usedPct: float64(used*float64(end-start)) / float64(cur.ts-from),
			})
		}
	}
	return intervals
}

func consumptionWithCoverage(history []wiretypes.ProfileQuota, spans [][2]int64, reading func(*wiretypes.ProfileQuota) (samplePoint, bool)) (WeeklyConsumption, int64, bool) {
	return summarizeConsumption(measuredIntervals(history, spans, reading), spans)
}

func summarizeConsumption(intervals []measuredInterval, spans [][2]int64) (WeeklyConsumption, int64, bool) {
	duration := int64(0)
	for _, span := range spans {
		duration += max(core.SaturatingSubInt64(span[1], span[0]), 0)
	}
	if duration == 0 {
		return WeeklyConsumption{}, 0, false
	}
	covered := int64(0)
	for _, interval := range intervals {
		covered += interval.end - interval.start
	}
	consumedPct := 0.0
	for _, interval := range intervals {
		consumedPct += interval.usedPct
	}
	if covered <= 0 {
		return WeeklyConsumption{}, 0, false
	}
	return WeeklyConsumption{
		BasisPoints: uint64(math.Round(float64(consumedPct * 100))),
		Partial:     covered < duration,
	}, covered, true
}

// measuredOverlapSeconds is the seconds of `[start, end)` covered by
// intervals, which measuredIntervals emits in ascending start order.
// Overlaps are merged defensively and the result is clamped to the
// requested span.
func measuredOverlapSeconds(intervals [][2]int64, start, end int64) int64 {
	covered := int64(0)
	cursor := start
	for _, interval := range intervals {
		from := max(interval[0], cursor)
		until := min(interval[1], end)
		if until > from {
			covered += until - from
			cursor = until
		}
	}
	return min(max(covered, 0), max(core.SaturatingSubInt64(end, start), 0))
}

// catalogFingerprint is the advertised catalog shapes that decide how a
// turn prices, keyed by profile: each choice's launch value and resolved
// identity, sorted and deduplicated. A change to any of them can reprice
// demand already cached.
func catalogFingerprint(catalogs core.ModelCatalogs) map[string][][2]string {
	fingerprint := make(map[string][][2]string, len(catalogs))
	for profileID, choices := range catalogs {
		pairs := make([][2]string, 0, len(choices))
		for index := range choices {
			pairs = append(pairs, [2]string{choices[index].Value, core.ChoiceModelID(&choices[index])})
		}
		slices.SortFunc(pairs, func(a, b [2]string) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
		fingerprint[profileID] = slices.Compact(pairs)
	}
	return fingerprint
}

// profilePlacement is a placement on a profile: Rust's `(String,
// RecentPlacement)`.
type profilePlacement struct {
	profileID string
	placement RecentPlacement
}

// committedPlacementKey is `(session_id, profile_id)`.
type committedPlacementKey struct {
	sessionID string
	profileID string
}

// RoleDemandCache is the rolling 168-hour in-memory cache of hourly
// role-demand buckets, refreshed incrementally off the telemetry write lock.
// The first refresh loads the trailing seven days; later refreshes reload
// from the previous clock hour through now, which also backfills any missed
// refresh gap, and replace those hour keys.
type RoleDemandCache struct {
	Hours                    map[int64][]store.HourlyRoleDemandBucket
	LastFullLoadEpochSeconds *int64
	// LastRefreshEpochSeconds is when the last successful refresh finished;
	// nil until the first one.
	LastRefreshEpochSeconds *int64
	// LastCatalogFingerprint is the catalog fingerprint the cached hours
	// were priced with. A different fingerprint relights aliases, so the
	// whole window must be reloaded.
	LastCatalogFingerprint map[string][][2]string
}

// clone is Rust's derived Clone: no slice or map is shared.
func (c *RoleDemandCache) clone() RoleDemandCache {
	cloned := RoleDemandCache{Hours: make(map[int64][]store.HourlyRoleDemandBucket, len(c.Hours))}
	for hour, buckets := range c.Hours {
		cloned.Hours[hour] = slices.Clone(buckets)
	}
	if c.LastFullLoadEpochSeconds != nil {
		loaded := *c.LastFullLoadEpochSeconds
		cloned.LastFullLoadEpochSeconds = &loaded
	}
	if c.LastRefreshEpochSeconds != nil {
		refreshed := *c.LastRefreshEpochSeconds
		cloned.LastRefreshEpochSeconds = &refreshed
	}
	if c.LastCatalogFingerprint != nil {
		cloned.LastCatalogFingerprint = make(map[string][][2]string, len(c.LastCatalogFingerprint))
		for profileID, pairs := range c.LastCatalogFingerprint {
			cloned.LastCatalogFingerprint[profileID] = slices.Clone(pairs)
		}
	}
	return cloned
}

type ratioLedger struct {
	sumsByScope ratioSums
	lastCleanTs *int64
	hydratedAt  int64
}

func (l *ratioLedger) accumulate(history []wiretypes.ProfileQuota) {
	if l.sumsByScope == nil {
		l.sumsByScope = ratioSums{}
	}
	observedMaxTs := accumulateRatioDeltas(cleanHistory(history), l.lastCleanTs, l.sumsByScope)
	// Option::max: any reading beats none.
	if observedMaxTs != nil && (l.lastCleanTs == nil || *observedMaxTs > *l.lastCleanTs) {
		l.lastCleanTs = observedMaxTs
	}
}

func (l *ratioLedger) ratioForScope(scope telemetryScope) *float64 {
	return ratioForScope(l.sumsByScope, scope)
}

// clone is Rust's derived Clone: the sums are copied, not shared.
func (l *ratioLedger) clone() ratioLedger {
	return ratioLedger{sumsByScope: maps.Clone(l.sumsByScope), lastCleanTs: l.lastCleanTs, hydratedAt: l.hydratedAt}
}

// ReserveRefreshInputs are the daemon inputs the off-lock cross-role
// reserve refresh needs besides the per-profile `quota_history` it loads
// itself.
type ReserveRefreshInputs struct {
	Config *core.Config
	// AdvertisedModels is each profile's newest advertised model list.
	AdvertisedModels map[string][]core.SessionConfigChoice
	// AdvertisedEfforts is the known effort values per profile and model
	// launch value; an absent model or profile means efforts are unknown, an
	// empty list that none exist.
	AdvertisedEfforts map[string]map[string][]string
	PowerRanking      *PowerRankingSnapshot
	// PinnedSessions maps active top-level and orchestrator sessions to
	// `(profile_id, current model)`.
	PinnedSessions map[string]PinnedSession
	// ReserveReports are the reports used for reserve planning. Unlike the
	// projection reports, these keep a schedulable `last_good` during a
	// transient probe error and keep profiles whose windows are empty
	// (API-billed), so neither disappears from the plan while the scheduler
	// can still draw it.
	ReserveReports []QuotaProjectionInput
}

// maxCensoredReadingAgeSeconds: a weekly reading older than this no longer
// describes a censored hour: the account may have reset in the gap, so the
// hour stays uncensored.
const maxCensoredReadingAgeSeconds int64 = 6 * 3600

// loadReportHistories loads each profile's 7-day `quota_history` exactly
// once, shared by the projection forecast and the empirical weekly-budget
// calibration. Reserve reports can name profiles the projections have no
// report for, so the union of both report sets is loaded.
func loadReportHistories(reports, reserveReports []QuotaProjectionInput, now int64, loadHistory func(identity, profileID string, since uint64) ([]wiretypes.ProfileQuota, error)) (map[string][]wiretypes.ProfileQuota, error) {
	nowSeconds := uint64(0)
	if now > 0 {
		nowSeconds = uint64(now)
	}
	since := quotaSaturatingSubUint64(nowSeconds, RatioLookbackSeconds)
	histories := map[string][]wiretypes.ProfileQuota{}
	for _, input := range slices.Concat(reports, reserveReports) {
		if _, ok := histories[input.ProfileID]; ok {
			continue
		}
		history, err := loadHistory(input.Identity, input.ProfileID, since)
		if err != nil {
			return nil, err
		}
		histories[input.ProfileID] = history
	}
	return histories, nil
}

// weeklyWindowForScope is the weekly window a `(profile, model_scope)` pool
// reads its balance from.
func weeklyWindowForScope(report *wiretypes.ProfileQuota, scope *string) *wiretypes.QuotaWindow {
	for index := range report.Windows {
		window := &report.Windows[index]
		if WindowKindFromWindow(window) == WindowKindLong && reserveOptionalEqual(window.ModelScope, scope) && window.IsWeeklyOrLonger() {
			return window
		}
	}
	return nil
}

// checkCensoredHours is the hours in the trailing week whose end had a
// fresh weekly reading at 0% remaining, keyed by `(profile_id,
// model_scope)`.
func checkCensoredHours(resolution *PhysicalPoolResolution, histories map[string][]wiretypes.ProfileQuota, now int64) map[ProfilePoolKey]map[int64]bool {
	currentHour := core.HourStartMs(core.SaturatingMulInt64(now, 1000))
	censored := map[ProfilePoolKey]map[int64]bool{}
	for key := range resolution.ProfileToPool {
		history, ok := histories[key.ProfileID]
		if !ok {
			continue
		}
		type reading struct {
			ts        int64
			remaining float64
			reset     *int64
		}
		var readings []reading
		for index := range history {
			probe := &history[index]
			window := weeklyWindowForScope(probe, reserveScopeOf(key))
			if window == nil {
				continue
			}
			sample, ok := sampleForWindow(probe, window)
			if !ok {
				continue
			}
			readings = append(readings, reading{sample.ts, schedulerClamp(100.0-sample.usedPct, 0.0, 100.0), sample.resetsAt})
		}
		slices.SortStableFunc(readings, func(left, right reading) int { return cmp.Compare(left.ts, right.ts) })
		if len(readings) == 0 {
			continue
		}
		hours := map[int64]bool{}
		for back := int64(0); back < 168; back++ {
			hour := core.SaturatingSubInt64(currentHour, back*core.HourMs)
			hourEnd := (hour + core.HourMs - 1) / 1000
			for index := len(readings) - 1; index >= 0; index-- {
				latest := readings[index]
				if latest.ts <= hourEnd && hourEnd-latest.ts <= maxCensoredReadingAgeSeconds &&
					(latest.reset == nil || *latest.reset > hourEnd) {
					if latest.remaining <= 0.0 {
						hours[hour] = true
					}
					break
				}
			}
		}
		if len(hours) > 0 {
			censored[key] = hours
		}
	}
	return censored
}

// reserveScopeOf is the key's model scope, nil when it has none.
func reserveScopeOf(key ProfilePoolKey) *string {
	if !key.HasModelScope {
		return nil
	}
	scope := key.ModelScope
	return &scope
}

// reserveRoles is the configured roles the reserve planner classifies. A
// configured model choice carries no harness: every harness offering that
// model participates, so classification sees all eligible pools and paid
// fallbacks.
func reserveRoles(config *core.Config) []ReserveRoleInput {
	var roles []ReserveRoleInput
	push := func(role string, choices []core.SubagentChoice) {
		var resolved []ReserveRoleChoice
		for _, choice := range choices {
			model := strings.TrimSpace(choice.Model)
			if model == "" {
				continue
			}
			var effort *string
			if choice.Effort != nil {
				if trimmed := strings.TrimSpace(*choice.Effort); trimmed != "" {
					effort = &trimmed
				}
			}
			resolved = append(resolved, ReserveRoleChoice{Harness: core.CloneHarness(choice.Harness), Model: model, Effort: effort})
		}
		if len(resolved) > 0 {
			roles = append(roles, ReserveRoleInput{Role: role, Choices: resolved})
		}
	}
	push("primary", config.Subagents.Primary)
	push("straightforward", config.Subagents.Straightforward)
	push("subtle", config.Subagents.Subtle)
	push("oracle", config.Subagents.Oracle)
	push("reviewer", config.Review.Reviewers)
	if writer := config.Review.BriefWriter; writer != nil {
		if choice := writer.Choice(); choice != nil {
			push("brief_writer", []core.SubagentChoice{*choice})
		}
	}
	return roles
}

// reserveProfiles is the enabled profiles with the model lists and live
// reports the planner reads.
func reserveProfiles(config *core.Config, advertisedModels map[string][]core.SessionConfigChoice, advertisedEfforts map[string]map[string][]string, reports []QuotaProjectionInput) []ReserveProfileInput {
	reportByProfile := map[string]*wiretypes.ProfileQuota{}
	for index := range reports {
		reportByProfile[reports[index].ProfileID] = &reports[index].Report
	}
	var profiles []ReserveProfileInput
	for _, profileID := range slices.Sorted(maps.Keys(config.Profiles)) {
		profile := config.Profiles[profileID]
		if !profile.Enabled {
			continue
		}
		// Discovery is authoritative once it exists; before that the
		// profile's configured allow-list stands in. Both honor the
		// profile's own offer restrictions (Antigravity's third-party
		// toggle and model scope exclusions). Preserve the advertised choice
		// so aliases resolve through the shared model catalog.
		offer := profile.ModelOffer()
		var models []core.SessionConfigChoice
		if choices, ok := advertisedModels[profileID]; ok {
			for _, choice := range choices {
				if offer.Allows(choice.Value) {
					models = append(models, choice)
				}
			}
		} else {
			for _, model := range profile.Models {
				if offer.Allows(model) {
					models = append(models, core.SessionConfigChoice{Value: model, Name: model})
				}
			}
		}
		slices.SortStableFunc(models, func(a, b core.SessionConfigChoice) int {
			return cmp.Or(cmp.Compare(a.Value, b.Value), cmp.Compare(a.Name, b.Name))
		})
		models = slices.CompactFunc(models, func(a, b core.SessionConfigChoice) bool {
			return a.Value == b.Value && a.Name == b.Name
		})
		input := ReserveProfileInput{
			ProfileID:         profileID,
			Harness:           profile.Kind,
			Home:              profile.Home,
			MayConsumeCredits: profile.LoadBalancingMayConsumeCredits,
			Models:            models,
			ModelEfforts:      map[string][]string{},
		}
		for model, efforts := range advertisedEfforts[profileID] {
			input.ModelEfforts[model] = slices.Clone(efforts)
		}
		if report, ok := reportByProfile[profileID]; ok {
			cloned := *report
			input.Report = &cloned
		}
		profiles = append(profiles, input)
	}
	return profiles
}

// empiricalBudgetInputs is one EmpiricalBudgetInput per physical pool: the
// account's measured 7-day consumption (deduplicated across the profiles
// sharing the login) and the API-USD of the turns booked while those probes
// were measuring it.
func empiricalBudgetInputs(resolution *PhysicalPoolResolution, histories map[string][]wiretypes.ProfileQuota, demandBuckets []store.HourlyRoleDemandBucket, now int64) []EmpiricalBudgetInput {
	span := [][2]int64{{core.SaturatingSubInt64(now, 7*24*3600), now}}
	var inputs []EmpiricalBudgetInput
	for index := range resolution.Pools {
		pool := &resolution.Pools[index]
		providerName, ok := providerNameForHarness(pool.Harness)
		if !ok {
			continue
		}
		// Members of one physical account report the same allowance, so the
		// best-covered member measures it once instead of double counting.
		// That member's measured intervals also decide which hours of demand
		// priced against it: a late-starting profile's earlier turns were
		// never observed by its probes.
		var best *weeklyIntervalCoverage
		for _, profileID := range pool.MemberProfiles {
			history, ok := histories[profileID]
			if !ok {
				continue
			}
			coverage, ok := weeklyConsumptionWithIntervals(history, pool.Identity.Scope(), span)
			if !ok {
				continue
			}
			// Iterator::max_by keeps the last of equal maxima.
			if best == nil || cmp.Or(cmp.Compare(coverage.covered, best.covered), schedulerTotalCmp(coverage.consumedPct, best.consumedPct)) >= 0 {
				best = &coverage
			}
		}
		if best == nil {
			continue
		}
		consumedPct, intervals := best.consumedPct, best.intervals
		// Attribute each turn to at most the one scoped pool its model
		// belongs to. Summing by profile alone would count one Antigravity
		// profile's USD on every scoped pool. Partial hours at a measured
		// edge count pro rata, and turn ratios stay fractional until the
		// pool is summed so a partial hour never rounds to zero.
		pricedUsd, pricedTurns, unpricedTurns := 0.0, 0.0, 0.0
		for _, bucket := range demandBuckets {
			if bucket.ProfileID == nil || !slices.Contains(pool.MemberProfiles, *bucket.ProfileID) {
				continue
			}
			if bucket.Harness != nil && *bucket.Harness != pool.Harness {
				continue
			}
			if pool.Identity.HasModelScope && (bucket.Model == nil || !core.ModelMatchesScope(*bucket.Model, pool.Identity.ModelScope)) {
				continue
			}
			hourStart := telemetryDivEuclid(bucket.HourStartMs, 1000)
			overlap := measuredOverlapSeconds(intervals, hourStart, core.SaturatingAddInt64(hourStart, 3600))
			if overlap == 0 {
				continue
			}
			fraction := float64(overlap) / 3600.0
			pricedUsd += float64(bucket.PricedUsd * fraction)
			pricedTurns += float64(float64(bucket.PricedTurns) * fraction)
			unpricedTurns += float64(float64(bucket.UnpricedTurns) * fraction)
		}
		inputs = append(inputs, EmpiricalBudgetInput{
			ProviderName:    providerName,
			MonthlyPriceUsd: pool.MonthlyPriceUsd,
			ConsumedPct:     consumedPct,
			PricedUsd:       pricedUsd,
			PricedTurns:     core.RustF64ToU64(math.Round(pricedTurns)),
			UnpricedTurns:   core.RustF64ToU64(math.Round(unpricedTurns)),
		})
	}
	return inputs
}

// fallbackMeanTurnUsd is a category fallback for turns the catalog cannot
// price: the mean of the observed category means, else the primary
// default.
func fallbackMeanTurnUsd(snapshot *QuotaTelemetrySnapshot) float64 {
	sum := 0.0
	count := 0
	for _, category := range slices.Sorted(maps.Keys(snapshot.CategoryStats)) {
		stats := snapshot.CategoryStats[category]
		if reserveFinite(stats.MeanAPIUsd) && stats.MeanAPIUsd > 0.0 {
			sum += stats.MeanAPIUsd
			count++
		}
	}
	if count > 0 {
		return sum / float64(count)
	}
	return DefaultCategoryBurnStats("primary").MeanAPIUsd
}

// computeCrossRoleReservePlan solves the cross-role reserve plan from the
// histories and demand buckets the caller already loaded. Purely functional
// and entirely off the write lock.
func computeCrossRoleReservePlan(reserveReports []QuotaProjectionInput, histories map[string][]wiretypes.ProfileQuota, demandBuckets []store.HourlyRoleDemandBucket, request ReserveRefreshInputs, snapshot *QuotaTelemetrySnapshot, now int64) CrossRoleReservePlan {
	profiles := reserveProfiles(request.Config, request.AdvertisedModels, request.AdvertisedEfforts, reserveReports)
	resolution := ResolvePhysicalPools(profiles, now)
	empiricalInputs := empiricalBudgetInputs(&resolution, histories, demandBuckets, now)
	empiricalBudgets := map[EmpiricalBudgetKey]float64{}
	for key, calibration := range CalibrateEmpiricalWeeklyBudgets(empiricalInputs) {
		empiricalBudgets[key] = calibration.EmpiricalWeeklyBudgetUsd
	}
	censoredHours := checkCensoredHours(&resolution, histories, now)
	roles := reserveRoles(request.Config)
	return BuildCrossRoleReservePlan(roles, profiles, request.PowerRanking, demandBuckets, censoredHours,
		empiricalBudgets, request.PinnedSessions, fallbackMeanTurnUsd(snapshot), now)
}

// stampedQuotaProjection is a projection with the balance reading it was
// computed from.
type stampedQuotaProjection struct {
	cacheIdentity           string
	refreshedAtEpochSeconds uint64
	projection              core.ProfileQuotaProjection
}

// pendingReservation is an in-flight placement and the draw decision that
// chose it, counted only when the placement commits.
type pendingReservation struct {
	profileID string
	placement RecentPlacement
	decision  *PlacementDecision
}

type quotaTelemetryStoreInner struct {
	preferredProfiles map[string]struct{}
	projections       []stampedQuotaProjection
	paidSpillCounters PaidSpillCounters
	windows           map[WindowKey]WindowTelemetry
	ratioLedgers      map[[2]string]ratioLedger
	durablePlacements map[string][]RecentPlacement
	categoryStats     map[string]CategoryBurnStats
	cellCosts         map[store.CellCostKey]store.CellCostObservation
	roleDemand        RoleDemandCache
	weeklyReserves    *CrossRoleReservePlan
	nextReservationID uint64
	inFlight          map[uint64]pendingReservation
	committedPending  map[committedPlacementKey]profilePlacement
}

func (i *quotaTelemetryStoreInner) buildSnapshot() QuotaTelemetrySnapshot {
	projections := make([]core.ProfileQuotaProjection, 0, len(i.projections))
	for _, entry := range i.projections {
		projections = append(projections, entry.projection)
	}
	recentPlacements := make(map[string][]RecentPlacement, len(i.durablePlacements))
	for profileID, placements := range i.durablePlacements {
		recentPlacements[profileID] = slices.Clone(placements)
	}
	// Rust's BTreeMaps add the pending and in-flight placements in key
	// order.
	pendingKeys := make([]committedPlacementKey, 0, len(i.committedPending))
	for key := range i.committedPending {
		pendingKeys = append(pendingKeys, key)
	}
	slices.SortFunc(pendingKeys, func(left, right committedPlacementKey) int {
		return cmp.Or(cmp.Compare(left.sessionID, right.sessionID), cmp.Compare(left.profileID, right.profileID))
	})
	for _, key := range pendingKeys {
		entry := i.committedPending[key]
		recentPlacements[entry.profileID] = append(recentPlacements[entry.profileID], entry.placement)
	}
	inFlightKeys := make([]uint64, 0, len(i.inFlight))
	for key := range i.inFlight {
		inFlightKeys = append(inFlightKeys, key)
	}
	slices.Sort(inFlightKeys)
	for _, key := range inFlightKeys {
		pending := i.inFlight[key]
		recentPlacements[pending.profileID] = append(recentPlacements[pending.profileID], pending.placement)
	}
	windows := make(map[WindowKey]WindowTelemetry, len(i.windows))
	for key, value := range i.windows {
		windows[key] = value
	}
	categoryStats := make(map[string]CategoryBurnStats, len(i.categoryStats))
	for key, value := range i.categoryStats {
		categoryStats[key] = value
	}
	return QuotaTelemetrySnapshot{
		PreferredProfiles: maps.Clone(i.preferredProfiles),
		Projections:       projections,
		PaidSpillCounters: i.paidSpillCounters.clone(),
		Windows:           windows,
		RecentPlacements:  recentPlacements,
		CategoryStats:     categoryStats,
		CellCosts:         maps.Clone(i.cellCosts),
		WeeklyReserves:    i.weeklyReserves,
	}
}

// PlacementReservation is the handle for a tentative in-flight placement
// reservation created atomically during DrawAndReserve.
//
// Releasing it without calling Commit releases the reservation immediately
// so failed spawns/switches never leak reserved burn. Rust releases on
// drop; Go callers `defer reservation.Release()`.
type PlacementReservation struct {
	store         *QuotaTelemetryStore
	reservationID uint64
	committed     atomic.Bool
}

// String is Rust's Debug: the reservation id and whether it was committed.
func (r *PlacementReservation) String() string {
	return fmt.Sprintf("PlacementReservation { reservation_id: %d, committed: %t }", r.reservationID, r.committed.Load())
}

// Commit promotes this tentative reservation to a committed placement.
// Passing a session id enables exact deduplication on RefreshFromStore.
func (r *PlacementReservation) Commit(sessionID *string) {
	if r.committed.Swap(true) {
		return
	}
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	pending, ok := r.store.inner.inFlight[r.reservationID]
	if !ok {
		return
	}
	delete(r.store.inner.inFlight, r.reservationID)
	// Count the draw only when its placement is accepted, so dropped
	// reservations do not skew the spill counters.
	counters := &r.store.inner.paidSpillCounters
	counters.TotalDraws++
	if decision := pending.decision; decision != nil {
		switch reason := decision.Reason; reason.Kind {
		case PlacementDecisionPaidSpill:
			counters.PaidSpillExhaustedOrAbsent++
		case PlacementDecisionUnsafeSubscriptionFallback:
			counters.UnsafeSubFallback++
			if counters.UnsafeSubFallbackByCategory == nil {
				counters.UnsafeSubFallbackByCategory = map[string]uint64{}
			}
			counters.UnsafeSubFallbackByCategory[pending.placement.Category]++
		case PlacementDecisionSafeSubscription, PlacementDecisionUnknownQuota:
		}
	}
	entry := profilePlacement{profileID: pending.profileID, placement: pending.placement}
	key := committedPlacementKey{profileID: entry.profileID}
	if sessionID != nil {
		key.sessionID = *sessionID
	} else {
		key.sessionID = fmt.Sprintf("__unkeyed-%d", r.reservationID)
	}
	if r.store.inner.committedPending == nil {
		r.store.inner.committedPending = map[committedPlacementKey]profilePlacement{}
	}
	r.store.inner.committedPending[key] = entry
}

// Release drops an uncommitted reservation (Rust's Drop).
func (r *PlacementReservation) Release() {
	if r == nil || r.committed.Load() {
		return
	}
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	delete(r.store.inner.inFlight, r.reservationID)
}

// QuotaTelemetryStore is the shared handle to the daemon's current
// QuotaTelemetrySnapshot. Share it by pointer.
type QuotaTelemetryStore struct {
	mu    sync.RWMutex
	inner quotaTelemetryStoreInner
}

func NewQuotaTelemetryStore() *QuotaTelemetryStore {
	return &QuotaTelemetryStore{inner: quotaTelemetryStoreInner{
		preferredProfiles: map[string]struct{}{},
		windows:           map[WindowKey]WindowTelemetry{},
		ratioLedgers:      map[[2]string]ratioLedger{},
		durablePlacements: map[string][]RecentPlacement{},
		categoryStats:     map[string]CategoryBurnStats{},
		cellCosts:         map[store.CellCostKey]store.CellCostObservation{},
		inFlight:          map[uint64]pendingReservation{},
		committedPending:  map[committedPlacementKey]profilePlacement{},
		weeklyReserves:    &CrossRoleReservePlan{},
	}}
}

func (s *QuotaTelemetryStore) ReplacePreferredProfiles(profiles map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner.preferredProfiles = maps.Clone(profiles)
	if s.inner.preferredProfiles == nil {
		s.inner.preferredProfiles = map[string]struct{}{}
	}
}

// SetPreferredProfile pins or unpins profileID, reporting whether the set
// changed (Rust's BTreeSet insert or remove).
func (s *QuotaTelemetryStore) SetPreferredProfile(profileID string, preferred bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, present := s.inner.preferredProfiles[profileID]
	if preferred {
		if s.inner.preferredProfiles == nil {
			s.inner.preferredProfiles = map[string]struct{}{}
		}
		s.inner.preferredProfiles[profileID] = struct{}{}
		return !present
	}
	delete(s.inner.preferredProfiles, profileID)
	return present
}

func (s *QuotaTelemetryStore) PreferredProfiles() map[string]struct{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.inner.preferredProfiles)
}

func (s *QuotaTelemetryStore) IsPreferred(profileID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, preferred := s.inner.preferredProfiles[profileID]
	return preferred
}

func (s *QuotaTelemetryStore) Snapshot() QuotaTelemetrySnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.inner.buildSnapshot()
}

// ReserveSolverError is the current weekly cross-role reserve solver
// failure, when protection is inactive. A cheap read for the quota status
// feed.
func (s *QuotaTelemetryStore) ReserveSolverError() *string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if plan := s.inner.weeklyReserves; plan != nil && plan.Status.Kind == ReserveSolveFailed {
		reason := plan.Status.Reason
		return &reason
	}
	return nil
}

// ProjectionStamp is the balance reading a profile's published quota
// report shows: its login identity and refresh time.
type ProjectionStamp struct {
	CacheIdentity           string
	RefreshedAtEpochSeconds uint64
}

// ProjectionsMatching returns only projections whose (cache identity,
// refresh time) matches the caller's currently published balance reading
// for that profile.
func (s *QuotaTelemetryStore) ProjectionsMatching(stamps map[string]ProjectionStamp) []core.ProfileQuotaProjection {
	s.mu.RLock()
	defer s.mu.RUnlock()
	matching := []core.ProfileQuotaProjection{}
	for _, entry := range s.inner.projections {
		if stamp, ok := stamps[entry.projection.ProfileID]; ok &&
			stamp.CacheIdentity == entry.cacheIdentity && stamp.RefreshedAtEpochSeconds == entry.refreshedAtEpochSeconds {
			matching = append(matching, entry.projection)
		}
	}
	return matching
}

// DrawAndReserve atomically snapshots telemetry, draws/orders candidates,
// and reserves `candidates[0]` in-flight under a single short synchronous
// lock. Rust's `QuotaTelemetryStore::draw_and_reserve`: a function because
// Go methods cannot take type parameters. A nil reservation means no
// candidate survived.
func DrawAndReserve[T ScheduledCandidateRef](s *QuotaTelemetryStore, candidates *[]T, placement Placement, category *string, rankingAnchor *string, powerRanking *PowerRankingSnapshot, nowSeconds int64) (*PlacementReservation, error) {
	return drawAndReserveInner(s, candidates, placement, category, rankingAnchor, powerRanking, nowSeconds, nil, nil)
}

// DrawAndReserveForReviewer reserves against the requested reviewer leg's
// membership, even when cooling removed other candidates for that leg.
func DrawAndReserveForReviewer[T ScheduledCandidateRef](s *QuotaTelemetryStore, candidates *[]T, placement Placement, category *string, rankingAnchor *string, powerRanking *PowerRankingSnapshot, nowSeconds int64, reviewerChoice *core.SubagentChoice) (*PlacementReservation, error) {
	return drawAndReserveInner(s, candidates, placement, category, rankingAnchor, powerRanking, nowSeconds, nil, reviewerChoice)
}

// DrawAndReserveForSession draws and reserves for a known session, so a
// pinned session's own synthetic reserve group applies to its quota Move.
func DrawAndReserveForSession[T ScheduledCandidateRef](s *QuotaTelemetryStore, candidates *[]T, placement Placement, category *string, rankingAnchor *string, powerRanking *PowerRankingSnapshot, nowSeconds int64, sessionID string, reviewerChoice *core.SubagentChoice) (*PlacementReservation, error) {
	return drawAndReserveInner(s, candidates, placement, category, rankingAnchor, powerRanking, nowSeconds, &sessionID, reviewerChoice)
}

func drawAndReserveInner[T ScheduledCandidateRef](s *QuotaTelemetryStore, candidates *[]T, placement Placement, category *string, rankingAnchor *string, powerRanking *PowerRankingSnapshot, nowSeconds int64, sessionID *string, reviewerChoice *core.SubagentChoice) (*PlacementReservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot := s.inner.buildSnapshot()
	ctx := SchedulingContext{
		Placement:      placement,
		Category:       category,
		RankingAnchor:  rankingAnchor,
		Telemetry:      &snapshot,
		PowerRanking:   powerRanking,
		NowSeconds:     nowSeconds,
		ReviewerChoice: reviewerChoice,
		SessionID:      sessionID,
	}
	decision, err := DrawScheduledCandidatesWithDecision(candidates, &ctx)
	if err != nil {
		return nil, err
	}
	catKey := "primary"
	if category != nil {
		catKey = *category
	}
	counters := &s.inner.paidSpillCounters
	if decision != nil {
		logDecision := func(level slog.Level) {
			slog.Log(context.Background(), level, "quota placement decision",
				"category", catKey,
				"chosen_profile", decision.ChosenProfile,
				"chosen_tier", decision.ChosenTier,
				"reason", decision.Reason.String(),
				"estimated_cost_usd", telemetryDebugOptionalFloat(decision.EstimatedCostUsd),
				"binding_profile", telemetryDebugOption(decision.BindingProfile),
				"binding_window", telemetryDebugWindowKind(decision.BindingWindow),
				"binding_remaining_pct", telemetryDebugOptionalFloat(decision.BindingRemainingPct))
		}
		switch decision.Reason.Kind {
		case PlacementDecisionPaidSpill, PlacementDecisionUnsafeSubscriptionFallback:
			logDecision(slog.LevelInfo)
		default:
			logDecision(slog.LevelDebug)
		}
	} else {
		counters.TotalDraws++
		counters.EmptyDraws++
		if counters.EmptyDrawsByCategory == nil {
			counters.EmptyDrawsByCategory = map[string]uint64{}
		}
		counters.EmptyDrawsByCategory[catKey]++
		slog.Info("quota placement decision: no eligible candidate", "category", catKey)
	}
	if len(*candidates) == 0 {
		return nil, nil
	}
	first := (*candidates)[0].AsScheduledCandidate()
	reservationID := s.inner.nextReservationID
	if s.inner.nextReservationID != math.MaxUint64 {
		s.inner.nextReservationID++
	}
	if s.inner.inFlight == nil {
		s.inner.inFlight = map[uint64]pendingReservation{}
	}
	s.inner.inFlight[reservationID] = pendingReservation{
		profileID: first.ProfileID,
		placement: RecentPlacement{
			Category:              catKey,
			Harness:               core.CloneHarness(&first.Harness),
			Model:                 cloneOptionalString(&first.Model),
			Effort:                cloneOptionalString(first.Effort),
			CreatedAtEpochSeconds: nowSeconds,
		},
		decision: decision,
	}
	return &PlacementReservation{store: s, reservationID: reservationID}, nil
}

func (s *QuotaTelemetryStore) ReplaceWindows(windows map[WindowKey]WindowTelemetry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner.windows = windows
}

func (s *QuotaTelemetryStore) ReplaceRecentPlacements(placements map[string][]RecentPlacement) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner.durablePlacements = placements
}

func (s *QuotaTelemetryStore) RecordPlacement(profileID, category string, createdAtEpochSeconds int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.inner.nextReservationID
	if s.inner.nextReservationID != math.MaxUint64 {
		s.inner.nextReservationID++
	}
	recorded := fmt.Sprintf("__recorded-%d", id)
	if s.inner.committedPending == nil {
		s.inner.committedPending = map[committedPlacementKey]profilePlacement{}
	}
	s.inner.committedPending[committedPlacementKey{sessionID: recorded, profileID: recorded}] = profilePlacement{
		profileID: profileID,
		placement: RecentPlacement{Category: category, CreatedAtEpochSeconds: createdAtEpochSeconds},
	}
}

func (s *QuotaTelemetryStore) RecordCommittedPlacement(sessionID, profileID, category string, createdAtEpochSeconds int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inner.committedPending == nil {
		s.inner.committedPending = map[committedPlacementKey]profilePlacement{}
	}
	s.inner.committedPending[committedPlacementKey{sessionID: sessionID, profileID: profileID}] = profilePlacement{
		profileID: profileID,
		placement: RecentPlacement{Category: category, CreatedAtEpochSeconds: createdAtEpochSeconds},
	}
}

func (s *QuotaTelemetryStore) ReplaceCellCosts(cellCosts map[store.CellCostKey]store.CellCostObservation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner.cellCosts = cellCosts
}

func (s *QuotaTelemetryStore) ReplaceCategoryStats(stats map[string]CategoryBurnStats) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner.categoryStats = stats
}

// RefreshProjections recomputes the burn-rate projection of every window in
// reports, which are `(profile_id, cache_identity, report)`.
func (s *QuotaTelemetryStore) RefreshProjections(reports []QuotaProjectionInput, now int64) error {
	return s.RefreshProjectionsWithLoader(reports, now, store.LoadQuotaHistorySince)
}

// QuotaProjectionInput is one profile's latest report and the login
// identity its history is stored under.
type QuotaProjectionInput struct {
	ProfileID string
	Identity  string
	Report    wiretypes.ProfileQuota
}

// RefreshProjectionsWithLoader is RefreshProjections reading each
// profile's quota history through loadHistory.
func (s *QuotaTelemetryStore) RefreshProjectionsWithLoader(reports []QuotaProjectionInput, now int64, loadHistory func(identity, profileID string, since uint64) ([]wiretypes.ProfileQuota, error)) error {
	snapshot := s.Snapshot()
	histories, err := loadReportHistories(reports, nil, now, loadHistory)
	if err != nil {
		return err
	}
	projections := buildStampedProjections(&snapshot, reports, histories, now, nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner.projections = projections
	return nil
}

// buildStampedProjections rebuilds the stamped projections from
// already-loaded histories, attaching the plan's per-pool weekly reserve
// when a pool has one.
func buildStampedProjections(snapshot *QuotaTelemetrySnapshot, reports []QuotaProjectionInput, histories map[string][]wiretypes.ProfileQuota, now int64, reserves *CrossRoleReservePlan) []stampedQuotaProjection {
	projections := []stampedQuotaProjection{}
	for index := range reports {
		profileID, identity, report := reports[index].ProfileID, reports[index].Identity, &reports[index].Report
		history := histories[profileID]
		primaryWeekly := report.PrimaryWeeklyWindow()
		for windowIndex := range report.Windows {
			window := &report.Windows[windowIndex]
			used, ok := windowUsedPct(window)
			if !ok {
				continue
			}
			// Keep fractional headroom for the forecast math; round only the
			// displayed percentage.
			remaining := schedulerClamp(100-used, 0, 100)
			remainingPercent := saturatingU8(math.Round(remaining))
			kind := WindowKindFromWindow(window)
			observedAt := now
			if report.RefreshedAtEpochSeconds <= math.MaxInt64 {
				observedAt = min(int64(report.RefreshedAtEpochSeconds), now)
			}
			maxReadingAge := int64(HistoryLookbackSeconds)
			if kind == WindowKindLong {
				maxReadingAge = 6 * 3600
			}
			staleReading := core.SaturatingSubInt64(now, observedAt) > maxReadingAge
			var observed *float64
			switch {
			case staleReading:
			case kind == WindowKindShort5h:
				identity := identity
				if telemetry := snapshot.WindowTelemetry(profileID, &identity, kind, window.ModelScope); telemetry != nil && telemetry.HasTrailingInterval {
					value := telemetry.Trailing60mPctPerHour
					observed = &value
				}
			default:
				reading := func(probe *wiretypes.ProfileQuota) (samplePoint, bool) {
					for candidate := range probe.Windows {
						matching := &probe.Windows[candidate]
						if WindowKindFromWindow(matching) == WindowKindLong &&
							schedulerCompareOptional(matching.ModelScope, window.ModelScope) == 0 &&
							matching.Label == window.Label {
							return sampleForWindow(probe, matching)
						}
					}
					return samplePoint{}, false
				}
				rate := func(seconds, minCoverage int64) *float64 {
					value, covered, ok := consumptionWithCoverage(history, [][2]int64{{core.SaturatingSubInt64(now, seconds), now}}, reading)
					if !ok || covered < minCoverage {
						return nil
					}
					perHour := float64(value.BasisPoints) / 100.0 / (float64(covered) / 3600.0)
					return &perHour
				}
				day, week := rate(24*3600, 6*3600), rate(7*86400, 12*3600)
				switch {
				case day != nil && week != nil:
					value := schedulerMax(*day, *week)
					observed = &value
				case day != nil:
					observed = day
				default:
					observed = week
				}
			}
			// Anchor sustainable pace and projected exhaustion to the
			// balance observation time so a reused last_good reading never
			// drifts its predicted exhaustion forward on later ticks.
			var sustainable *float64
			if reset := window.ResetsAtEpochSeconds; !staleReading && reset != nil && *reset > now && *reset > observedAt {
				value := remaining / (float64(*reset-observedAt) / 3600.0)
				sustainable = &value
			}
			var pace *float64
			if observed != nil && sustainable != nil && *sustainable > 0 {
				value := *observed / *sustainable
				pace = &value
			}
			var exhaustion *int64
			if observed != nil && *observed > 0 && pace != nil && *pace > 1 {
				value := core.SaturatingAddInt64(observedAt, quotaF64ToInt64(math.Round(float64(remaining / *observed * 3600.0))))
				exhaustion = &value
			}
			if exhaustion != nil && *exhaustion <= now {
				pace, exhaustion = nil, nil
			}
			var reservedPercent *uint8
			if kind == WindowKindLong && window.IsWeeklyOrLonger() && reserves != nil {
				if pool, ok := reserves.ProfileToPool[NewProfilePoolKey(profileID, window.ModelScope)]; ok {
					if allocation, ok := reserves.Pools[pool]; ok {
						if percent := saturatingU8(schedulerClamp(math.Round(allocation.TotalReservedPct), 0.0, 100.0)); percent > 0 {
							reservedPercent = &percent
						}
					}
				}
			}
			// Rust's std::ptr::eq(primary, window).
			weeklyWindow := primaryWeekly == window
			projections = append(projections, stampedQuotaProjection{
				cacheIdentity:           identity,
				refreshedAtEpochSeconds: report.RefreshedAtEpochSeconds,
				projection: core.ProfileQuotaProjection{
					ProfileID:                       profileID,
					WindowLabel:                     report.WindowLabel(window),
					IsShortWindow:                   kind == WindowKindShort5h,
					IsWeeklyWindow:                  &weeklyWindow,
					RemainingPercent:                remainingPercent,
					ResetsAtEpochSeconds:            window.ResetsAtEpochSeconds,
					ObservedPctPerHour:              observed,
					SustainablePctPerHour:           sustainable,
					PaceRatio:                       pace,
					ProjectedExhaustionEpochSeconds: exhaustion,
					ReservedPercent:                 reservedPercent,
				},
			})
		}
	}
	return projections
}

// RefreshProjectionsAndReserves refreshes quota projections and the
// cross-role weekly reserve plan from one 7-day `quota_history` load per
// profile. The SQLite reads, empirical calibration, censored-hour
// detection, and LP solve all run before the write lock; only the final
// pointer swap of both results takes it.
//
// reports drives the published projections (the same input
// RefreshProjections takes). request.ReserveReports drives pool/reserve
// planning and may include schedulable `last_good` readings and API-billed
// profiles with empty windows.
func (s *QuotaTelemetryStore) RefreshProjectionsAndReserves(reports []QuotaProjectionInput, now int64, request ReserveRefreshInputs) error {
	return s.refreshProjectionsAndReservesWithLoaders(reports, now, request, store.LoadQuotaHistorySince, store.LoadHourlyRoleDemandBuckets)
}

func (s *QuotaTelemetryStore) refreshProjectionsAndReservesWithLoaders(
	reports []QuotaProjectionInput,
	now int64,
	request ReserveRefreshInputs,
	loadHistory func(identity, profileID string, since uint64) ([]wiretypes.ProfileQuota, error),
	loadDemand func(int64, int64, core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error),
) error {
	s.mu.RLock()
	previous := s.inner.weeklyReserves
	s.mu.RUnlock()
	if previous == nil {
		previous = &CrossRoleReservePlan{}
	}
	snapshot := s.Snapshot()
	histories, err := loadReportHistories(reports, request.ReserveReports, now, loadHistory)
	if err != nil {
		return err
	}

	// Hourly role demand: an incremental 2-hour tail reload after the first
	// full 168-hour load. A failed read keeps the cached buckets.
	catalogs := core.ModelCatalogs(maps.Clone(request.AdvertisedModels))
	if err := s.RefreshRoleDemandBucketsWithLoader(catalogs, now, loadDemand); err != nil {
		slog.Warn("role demand refresh failed; keeping the cached hourly buckets", "error", err.Error())
	}
	cache := s.RoleDemandCache()
	var demandBuckets []store.HourlyRoleDemandBucket
	for _, hour := range slices.Sorted(maps.Keys(cache.Hours)) {
		demandBuckets = append(demandBuckets, cache.Hours[hour]...)
	}

	plan := computeCrossRoleReservePlan(request.ReserveReports, histories, demandBuckets, request, &snapshot, now)
	projections := buildStampedProjections(&snapshot, reports, histories, now, &plan)

	if plan.Status.Kind == ReserveSolveFailed {
		slog.Warn("weekly cross-role reserve solver failed; no weekly reserve is enforced (fail-open)", "reason", plan.Status.Reason)
	}
	// The union of both plans: a reserve that drops to zero or disappears
	// entirely is a change worth logging too.
	maxDelta := 0.0
	reservedPct := func(pools map[PoolIdentity]PoolReserveAllocation, pool PoolIdentity) float64 {
		if allocation, ok := pools[pool]; ok {
			return allocation.TotalReservedPct
		}
		return 0.0
	}
	for _, pools := range []map[PoolIdentity]PoolReserveAllocation{plan.Pools, previous.Pools} {
		for _, pool := range slices.SortedFunc(maps.Keys(pools), PoolIdentity.Compare) {
			maxDelta = schedulerMax(maxDelta, math.Abs(reservedPct(plan.Pools, pool)-reservedPct(previous.Pools, pool)))
		}
	}
	// Build the record only when its level is logged: a quiet refresh runs
	// on every quota update.
	if level := reserveRefreshLevel(maxDelta, plan.ConnectedShortfallsUsd, previous.ConnectedShortfallsUsd); slog.Default().Enabled(context.Background(), level) {
		var reserved []string
		for _, pool := range slices.SortedFunc(maps.Keys(plan.Pools), PoolIdentity.Compare) {
			if allocation := plan.Pools[pool]; allocation.TotalReservedPct > 0.0 {
				reserved = append(reserved, fmt.Sprintf("(%q, %v, %v)", pool.AccountKey, reserveScopeDebug(pool.Scope()), allocation.TotalReservedPct))
			}
		}
		slog.Log(context.Background(), level, "weekly cross-role reserve refreshed",
			"status", fmt.Sprintf("%+v", plan.Status),
			"safety_factor_k", plan.SafetyFactorK,
			"changed_by_pct", maxDelta,
			"pools_with_reserve", len(reserved),
			"reserved", "["+strings.Join(reserved, ", ")+"]",
			"connected_shortfalls_usd", fmt.Sprintf("%+v", plan.ConnectedShortfallsUsd),
			"empirical_budgets", fmt.Sprintf("%+v", plan.EmpiricalBudgets),
			"paid_spill_counters", fmt.Sprintf("%+v", snapshot.PaidSpillCounters))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner.projections = projections
	s.inner.weeklyReserves = &plan
	return nil
}

// shortfallGroups is the groups in shortfall, without their amounts; nil
// when there is none.
func shortfallGroups(shortfalls []ConnectedShortfall) [][]ProtectedGroupKey {
	var groups [][]ProtectedGroupKey
	for _, shortfall := range shortfalls {
		groups = append(groups, shortfall.Groups)
	}
	return groups
}

// reserveRefreshLevel reports a refresh at INFO only when its state changed:
// a reserve moved by the 2.0 points the refresh has always treated as a
// meaningful change, or the set of groups in a shortfall changed. The
// shortfall amounts move on every refresh and are not a change on their own.
func reserveRefreshLevel(delta float64, current, previous []ConnectedShortfall) slog.Level {
	if delta >= 2.0 || !reflect.DeepEqual(shortfallGroups(current), shortfallGroups(previous)) {
		return slog.LevelInfo
	}
	return slog.LevelDebug
}

// reserveScopeDebug is Rust's Debug of an Option<String> scope.
func reserveScopeDebug(scope *string) string {
	if scope == nil {
		return "None"
	}
	return "Some(" + core.RustDebugString(*scope) + ")"
}

// RefreshFromStore recomputes `windows` and `durable_placements` from
// SQLite for the given `(profile_id, cache_identity)` pairs. Safe to call
// on the 10-minute quota poller background task (never on the spawn hot
// path).
//
// Deduplicates `committed_pending` by `(session_id, profile_id)` against
// the loaded SQLite rows so a placement committed concurrently with a
// refresh is never double-counted.
func (s *QuotaTelemetryStore) RefreshFromStore(profiles [][2]string, nowSeconds int64) error {
	return s.refreshFromStoreWithLoaders(profiles, nowSeconds, store.LoadQuotaHistorySince, store.LoadRecentPlacementsSince)
}

func (s *QuotaTelemetryStore) refreshFromStoreWithLoaders(
	profiles [][2]string,
	nowSeconds int64,
	loadHistory func(cacheIdentity, profileID string, since uint64) ([]wiretypes.ProfileQuota, error),
	loadPlacements func(since int64) ([]store.RecentPlacementRow, error),
) error {
	// Rust's BTreeMap plan: each profile once, in key order, with a copy of
	// its ledger when that ledger is still fresh enough to extend.
	type plannedRefresh struct {
		key         [2]string
		incremental *ratioLedger
	}
	var refreshPlan []plannedRefresh
	func() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		keys := slices.Clone(profiles)
		slices.SortFunc(keys, func(left, right [2]string) int {
			return cmp.Or(cmp.Compare(left[0], right[0]), cmp.Compare(left[1], right[1]))
		})
		keys = slices.Compact(keys)
		for _, key := range keys {
			planned := plannedRefresh{key: key}
			if ledger, ok := s.inner.ratioLedgers[key]; ok && nowSeconds >= ledger.hydratedAt &&
				core.SaturatingSubInt64(nowSeconds, ledger.hydratedAt) < ratioRehydrateIntervalSeconds {
				incremental := ledger.clone()
				planned.incremental = &incremental
			}
			refreshPlan = append(refreshPlan, planned)
		}
	}()

	now := uint64(0)
	if nowSeconds > 0 {
		now = uint64(nowSeconds)
	}
	saturatingSub := func(a, b uint64) uint64 {
		if a < b {
			return 0
		}
		return a - b
	}
	since90m := saturatingSub(now, HistoryLookbackSeconds)
	since7d := saturatingSub(now, RatioLookbackSeconds)
	allWindows := map[WindowKey]WindowTelemetry{}
	ratioLedgers := map[[2]string]ratioLedger{}
	for _, planned := range refreshPlan {
		profileID, cacheIdentity := planned.key[0], planned.key[1]
		var ledger ratioLedger
		var history90m []wiretypes.ProfileQuota
		if planned.incremental != nil {
			ledger = *planned.incremental
			history, err := loadHistory(cacheIdentity, profileID, since90m)
			if err != nil {
				return err
			}
			ledger.accumulate(history)
			history90m = history
		} else {
			history, err := loadHistory(cacheIdentity, profileID, since7d)
			if err != nil {
				return err
			}
			ledger = ratioLedger{sumsByScope: ratioSums{}, hydratedAt: nowSeconds}
			ledger.accumulate(history)
			history90m = slices.DeleteFunc(history, func(row wiretypes.ProfileQuota) bool {
				return row.RefreshedAtEpochSeconds < since90m
			})
		}
		computed := ComputeWindowTelemetry(profileID, cacheIdentity, history90m, nowSeconds)
		for key, telemetry := range computed {
			telemetry.FiveHourToWeeklyRatio = ledger.ratioForScope(telemetryScopeOf(key.Scope()))
			computed[key] = telemetry
		}
		for scope := range ledger.sumsByScope {
			if ratio := ledger.ratioForScope(scope); ratio != nil {
				key := NewWindowKey(profileID, cacheIdentity, WindowKindShort5h, scope.pointer())
				if _, ok := computed[key]; !ok {
					computed[key] = WindowTelemetry{FiveHourToWeeklyRatio: ratio}
				}
			}
		}
		maps.Copy(allWindows, computed)
		ratioLedgers[planned.key] = ledger
	}
	placementsSince := core.SaturatingSubInt64(nowSeconds, int64(HistoryLookbackSeconds))
	rows, err := loadPlacements(placementsSince)
	if err != nil {
		return err
	}
	s.publishStoreRefresh(allWindows, rows, placementsSince, ratioLedgers)
	return nil
}

func (s *QuotaTelemetryStore) ApplyStoreRefresh(allWindows map[WindowKey]WindowTelemetry, rows []store.RecentPlacementRow, placementsSince int64) {
	s.publishStoreRefresh(allWindows, rows, placementsSince, nil)
}

// publishStoreRefresh replaces the ratio ledgers only when ratioLedgers is
// non-nil (Rust's Some).
func (s *QuotaTelemetryStore) publishStoreRefresh(
	allWindows map[WindowKey]WindowTelemetry,
	rows []store.RecentPlacementRow,
	placementsSince int64,
	ratioLedgers map[[2]string]ratioLedger,
) {
	seen := map[committedPlacementKey]int64{}
	durablePlacements := map[string][]RecentPlacement{}
	for _, row := range rows {
		key := committedPlacementKey{sessionID: row.SessionID, profileID: row.ProfileID}
		if timestamp, ok := seen[key]; !ok || row.CreatedAtEpochSeconds > timestamp {
			seen[key] = row.CreatedAtEpochSeconds
		}
		model := cloneOptionalString(row.Model)
		durablePlacements[row.ProfileID] = append(durablePlacements[row.ProfileID], RecentPlacement{
			Category:              row.Category,
			Harness:               core.CloneHarness(row.Harness),
			Model:                 model,
			Effort:                cloneOptionalString(row.Effort),
			CreatedAtEpochSeconds: row.CreatedAtEpochSeconds,
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, entry := range s.inner.committedPending {
		created := entry.placement.CreatedAtEpochSeconds
		rowTs, recorded := seen[key]
		if created >= placementsSince && (!recorded || rowTs < core.SaturatingSubInt64(created, 60)) {
			continue
		}
		delete(s.inner.committedPending, key)
	}
	s.inner.windows = allWindows
	s.inner.durablePlacements = durablePlacements
	if ratioLedgers != nil {
		s.inner.ratioLedgers = ratioLedgers
	}
}

// RefreshCategoryStatsFromStore lazily refreshes local category burn
// observations from SQLite (startup + hourly background task; never on the
// 10-minute poll or spawn hot path).
func (s *QuotaTelemetryStore) RefreshCategoryStatsFromStore() error {
	observed, err := store.LoadCategoryBurnObservations(LocalCategorySwitchoverMinSamples, LocalCategoryMaxSamples)
	if err != nil {
		return err
	}
	stats := make(map[string]CategoryBurnStats, len(observed))
	for category, observation := range observed {
		stats[category] = CategoryBurnStats{
			MeanAPIUsd:          observation.MeanAPIUsd,
			RunwayDurationHours: observation.P90DurationHours,
			LocalSampleCount:    observation.SampleCount,
		}
	}
	cellCosts, err := store.LoadCellCostObservations(LocalCellMaxSamples)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inner.categoryStats = stats
	s.inner.cellCosts = cellCosts
	return nil
}

// RoleDemandCache is a snapshot of the rolling hourly role-demand cache.
func (s *QuotaTelemetryStore) RoleDemandCache() RoleDemandCache {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.inner.roleDemand.clone()
}

// RefreshRoleDemandBuckets refreshes the rolling 168-hour role-demand cache
// from SQLite. The SQLite load runs outside the telemetry write lock; only
// the hour-key swap takes it. The first refresh loads `[now - 168h, now]`;
// later refreshes reload from the previous successful refresh's clock hour
// through now, replacing those hour keys and so backfilling a failed-refresh
// gap.
func (s *QuotaTelemetryStore) RefreshRoleDemandBuckets(catalogs core.ModelCatalogs, nowSeconds int64) error {
	return s.RefreshRoleDemandBucketsWithLoader(catalogs, nowSeconds, store.LoadHourlyRoleDemandBuckets)
}

func (s *QuotaTelemetryStore) RefreshRoleDemandBucketsWithLoader(catalogs core.ModelCatalogs, nowSeconds int64, load func(int64, int64, core.ModelCatalogs) ([]store.HourlyRoleDemandBucket, error)) error {
	s.mu.RLock()
	lastRefresh := s.inner.roleDemand.LastRefreshEpochSeconds
	lastFingerprint := s.inner.roleDemand.LastCatalogFingerprint
	s.mu.RUnlock()
	fingerprint := catalogFingerprint(catalogs)
	nowMs := core.SaturatingMulInt64(nowSeconds, 1000)
	currentHour := core.HourStartMs(nowMs)
	horizonStart := core.SaturatingSubInt64(currentHour, 168*core.HourMs)
	// A missing clock (first run), a clock that stepped backwards, a gap
	// reaching the 168-hour horizon, or a changed catalog cannot be repaired
	// by a tail reload; reload the whole window instead. A relit alias
	// reprices turns cached hours earlier.
	fullLoad := lastFingerprint == nil || !maps.EqualFunc(lastFingerprint, fingerprint, slices.Equal[[][2]string]) ||
		lastRefresh == nil || nowSeconds < *lastRefresh ||
		core.SaturatingSubInt64(core.HourStartMs(core.SaturatingMulInt64(*lastRefresh, 1000)), core.HourMs) <= horizonStart
	var tailStart *int64
	if lastRefresh != nil {
		start := min(core.SaturatingSubInt64(core.HourStartMs(core.SaturatingMulInt64(*lastRefresh, 1000)), core.HourMs),
			core.SaturatingSubInt64(currentHour, core.HourMs))
		tailStart = &start
	}
	tailOrPrevious := func() int64 {
		if tailStart != nil {
			return *tailStart
		}
		return core.SaturatingSubInt64(currentHour, core.HourMs)
	}
	sinceMs := tailOrPrevious()
	if fullLoad {
		sinceMs = core.SaturatingSubInt64(nowMs, 168*core.HourMs)
	}
	buckets, err := load(sinceMs, nowMs, catalogs)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cache := &s.inner.roleDemand
	if cache.Hours == nil {
		cache.Hours = map[int64][]store.HourlyRoleDemandBucket{}
	}
	if fullLoad {
		clear(cache.Hours)
		loaded := nowSeconds
		cache.LastFullLoadEpochSeconds = &loaded
	} else {
		// Replace every reloaded hour wholesale so a retracted or repriced
		// turn never lingers beside its correction, and insert the gap
		// hours a failed refresh missed.
		start := tailOrPrevious()
		for hour := range cache.Hours {
			if !(hour < start || hour > currentHour) {
				delete(cache.Hours, hour)
			}
		}
	}
	for _, bucket := range buckets {
		cache.Hours[bucket.HourStartMs] = append(cache.Hours[bucket.HourStartMs], bucket)
	}
	for hour := range cache.Hours {
		if hour < horizonStart {
			delete(cache.Hours, hour)
		}
	}
	refreshed := nowSeconds
	cache.LastRefreshEpochSeconds = &refreshed
	cache.LastCatalogFingerprint = fingerprint
	return nil
}

func (s *QuotaTelemetryStore) LogCellCostEstimates(powerRanking *PowerRankingSnapshot) {
	var (
		cellCosts     map[store.CellCostKey]store.CellCostObservation
		categoryStats map[string]CategoryBurnStats
	)
	func() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		cellCosts, categoryStats = maps.Clone(s.inner.cellCosts), maps.Clone(s.inner.categoryStats)
	}()
	type loggedCell struct {
		key         store.CellCostKey
		observation store.CellCostObservation
		bench       *float64
	}
	categories := map[string][]loggedCell{}
	for _, key := range slices.SortedFunc(maps.Keys(cellCosts), store.CellCostKey.Compare) {
		observation := cellCosts[key]
		if observation.SampleCount == 0 {
			continue
		}
		var bench *float64
		if key.Harness != "" {
			if lookup := powerRanking.Lookup(key.Model, key.EffortOption(), key.Harness); lookup != nil {
				bench = benchmarkTaskUsd(lookup)
			}
		} else {
			for _, harness := range core.HarnessKindAll {
				if lookup := powerRanking.Lookup(key.Model, key.EffortOption(), harness); lookup != nil {
					if bench = benchmarkTaskUsd(lookup); bench != nil {
						break
					}
				}
			}
		}
		categories[key.Category] = append(categories[key.Category], loggedCell{key: key, observation: observation, bench: bench})
	}
	for _, category := range slices.Sorted(maps.Keys(categories)) {
		cells := categories[category]
		defaultUsd := DefaultCategoryBurnStats(category).MeanAPIUsd
		if stats, ok := categoryStats[category]; ok {
			defaultUsd = stats.MeanAPIUsd
		}
		var benched []priorCell
		for _, cell := range cells {
			if cell.bench != nil {
				benched = append(benched, priorCell{bench: *cell.bench, observation: &cell.observation})
			}
		}
		priorScale := calibratedPriorScale(defaultUsd, benched)
		for _, cell := range cells {
			priorUsd := cellPriorUsd(cell.bench, priorScale, defaultUsd)
			slog.Debug("local empirical cell cost",
				"category", category,
				"harness", cell.key.Harness,
				"model", cell.key.Model,
				"effort", telemetryDebugOption(cell.key.EffortOption()),
				"n", cell.observation.SampleCount,
				"observed_mean_usd", cell.observation.TotalAPIUsd/float64(cell.observation.SampleCount),
				"prior_usd", priorUsd,
				"estimate_usd", shrinkCellCostUsd(&cell.observation, priorUsd))
		}
	}
}
