// Port of mj-accounts/src/profile_scheduler.rs.

// Shared capacity ranking and weighted assignment for profiles.

package accounts

import (
	"cmp"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// CandidateQuotaKind is which reading a CandidateQuota holds.
type CandidateQuotaKind int

const (
	// CandidateQuotaUnknown: no report, a failed one, or one with no usable
	// capacity information. The zero value.
	CandidateQuotaUnknown CandidateQuotaKind = iota
	// CandidateQuotaUsagePriced: billed per use, with no allowance to run out
	// of.
	CandidateQuotaUsagePriced
	// CandidateQuotaSubscription: a subscription with the windows below.
	CandidateQuotaSubscription
)

// CandidateQuota is a candidate's last quota reading, scored for the
// requested model when candidates are ranked. Rust's enum with data; the
// subscription fields are set only when Kind is CandidateQuotaSubscription,
// and the zero value is Unknown.
type CandidateQuota struct {
	Kind CandidateQuotaKind
	// MonthlyPriceUsd is the monthly list price as a capacity proxy, when
	// the plan is recognized.
	MonthlyPriceUsd *uint32
	Windows         []client.QuotaWindow
	PaidCredits     *client.PaidCredits
	// RefreshedAtEpochSeconds is when the windows were read, which is when
	// their usage was measured.
	RefreshedAtEpochSeconds uint64
}

// CandidateQuotaFromReport is the candidate quota a report shows.
func CandidateQuotaFromReport(report *client.ProfileQuota) CandidateQuota {
	if report == nil {
		return CandidateQuota{Kind: CandidateQuotaUnknown}
	}
	switch report.BillingClass() {
	case client.QuotaBillingUsage:
		return CandidateQuota{Kind: CandidateQuotaUsagePriced}
	case client.QuotaBillingSubscription:
		return CandidateQuota{
			Kind:                    CandidateQuotaSubscription,
			MonthlyPriceUsd:         report.MonthlyPriceUsd,
			Windows:                 append([]client.QuotaWindow(nil), report.Windows...),
			PaidCredits:             report.PaidCredits,
			RefreshedAtEpochSeconds: report.RefreshedAtEpochSeconds,
		}
	}
	return CandidateQuota{Kind: CandidateQuotaUnknown}
}

// CandidateQuotaFromPublication is the reading selection should trust.
//
// A probe with no error wins. A failed probe falls back to `last_good`
// when that reading is usage-priced, still has subscription windows, or
// records paid credits. quotaScore treats a window whose reset is at or
// before nowSeconds as already reset, so an exhausted window stops blocking
// once its reset passes. When the reading's billing class is still unknown,
// a harness that is billed per use (`dsh`, API-only OpenCode) is
// usage-priced rather than unknown.
func CandidateQuotaFromPublication(publication *QuotaReportPublication, harness core.HarnessKind, nowSeconds int64) CandidateQuota {
	var report *client.ProfileQuota
	if publication != nil {
		report = SchedulingReport(publication, nowSeconds)
	}
	quota := CandidateQuotaFromReport(report)
	if quota.Kind == CandidateQuotaUnknown && quota.Billing(harness) == client.QuotaBillingUsage {
		return CandidateQuota{Kind: CandidateQuotaUsagePriced}
	}
	return quota
}

// SchedulingReport is the report scheduling trusts for one publication: a
// clean latest probe, else a schedulable `last_good` during a transient
// failure.
func SchedulingReport(publication *QuotaReportPublication, nowSeconds int64) *client.ProfileQuota {
	if publication.Report != nil && publication.Report.Error == nil {
		return publication.Report
	}
	if publication.LastGood != nil && lastGoodSchedulable(publication.LastGood, nowSeconds) {
		return publication.LastGood
	}
	return nil
}

// lastGoodSchedulable: a failed probe may reuse `last_good` when it is
// usage-priced, it still carries subscription windows, or it records paid
// credits. An expired window is still evidence: scoring treats
// `resets_at_epoch_seconds <= now_seconds` as a reset. A windowless
// non-usage reading with no paid credits is not.
func lastGoodSchedulable(report *client.ProfileQuota, nowSeconds int64) bool {
	if report.BillingClass() == client.QuotaBillingUsage || report.PaidCredits != nil {
		return true
	}
	refreshedAt := int64(math.MaxInt64)
	if report.RefreshedAtEpochSeconds <= math.MaxInt64 {
		refreshedAt = int64(report.RefreshedAtEpochSeconds)
	}
	age := core.SaturatingSubInt64(nowSeconds, refreshedAt)
	for index := range report.Windows {
		window := &report.Windows[index]
		hasReading := window.RemainingPercent != nil || (window.Used != nil && window.Limit != nil)
		if window.ResetsAtEpochSeconds != nil {
			if hasReading || *window.ResetsAtEpochSeconds <= nowSeconds {
				return true
			}
			continue
		}
		var maxAge int64
		switch {
		case window.DurationSeconds != nil:
			maxAge = *window.DurationSeconds
		case window.IsFiveHour():
			maxAge = 5 * 3600
		default:
			maxAge = 7 * 86_400
		}
		if hasReading && age < maxAge {
			return true
		}
	}
	return false
}

// Billing is the candidate's billing: its report decides, then what the
// harness implies (see client.HarnessBilling).
func (q CandidateQuota) Billing(harness core.HarnessKind) client.QuotaBilling {
	switch q.Kind {
	case CandidateQuotaUsagePriced:
		return client.QuotaBillingUsage
	case CandidateQuotaSubscription:
		return client.QuotaBillingSubscription
	}
	return client.HarnessBilling(harness)
}

// SubagentCandidate is a candidate profile with its discovered choices and
// last quota reading.
type SubagentCandidate struct {
	ProfileID string
	Harness   core.HarnessKind
	Choices   core.ProfileConfig
	Quota     CandidateQuota
	// MayConsumeCredits is the profile's "Load balancing may consume
	// credits" option. See Ineligibility.
	MayConsumeCredits bool
	// Unhealthy is the models this profile should not run now, by model id,
	// from provider failures its sessions just had (#1361).
	Unhealthy map[string]Unhealthy
	// CacheIdentity is the quota cache identity for the profile's current
	// login, matching `quota_history.identity` so velocity telemetry never
	// mixes superseded logins.
	CacheIdentity *string
}

// SubagentCandidateRef is Rust's `AsRef<SubagentCandidate>`: a value that
// carries a subagent candidate.
type SubagentCandidateRef interface {
	AsSubagentCandidate() *SubagentCandidate
}

func (c *SubagentCandidate) AsSubagentCandidate() *SubagentCandidate { return c }

// Placement is which spawn the ranking serves.
type Placement int

const (
	PlacementTopLevel Placement = iota
	PlacementOrchestrator
	PlacementChild
)

type quotaRankKind int

const (
	quotaRankAvailable quotaRankKind = iota
	quotaRankUnknown
	quotaRankPaid
	quotaRankUsagePriced
	quotaRankExhausted
)

// quotaRank is Rust's QuotaRank: value is the weight of Available and Paid.
type quotaRank struct {
	kind  quotaRankKind
	value float64
}

func quotaRankOf(candidate *SubagentCandidate, model string, nowSeconds int64) quotaRank {
	quota := &candidate.Quota
	switch quota.Kind {
	case CandidateQuotaUnknown:
		return quotaRank{kind: quotaRankUnknown}
	case CandidateQuotaUsagePriced:
		return quotaRank{kind: quotaRankUsagePriced}
	}
	score, scored := QuotaScore(quota.Windows, model, nowSeconds)
	if scored && score > 0 {
		price := 1.0
		if quota.MonthlyPriceUsd != nil && *quota.MonthlyPriceUsd > 0 {
			price = float64(*quota.MonthlyPriceUsd) / 100.0
		}
		return quotaRank{kind: quotaRankAvailable, value: score * price}
	}
	if weight, ok := paidWeight(quota.PaidCredits); ok {
		return quotaRank{kind: quotaRankPaid, value: weight}
	}
	if scored || (len(quota.Windows) == 0 && quota.PaidCredits != nil) {
		return quotaRank{kind: quotaRankExhausted}
	}
	return quotaRank{kind: quotaRankUnknown}
}

func paidWeight(credits *client.PaidCredits) (float64, bool) {
	if credits == nil {
		return 0, false
	}
	switch credits.Kind {
	case client.PaidCreditsLimited:
		balance, ok := jvF64(credits.Balance, true)
		if !ok || math.IsNaN(balance) || math.IsInf(balance, 0) || balance <= 0 {
			return 0, false
		}
		return balance, true
	}
	// No finite balance to compare: give known usable accounts equal
	// weight.
	return 1.0, true
}

// Ineligible is why load balancing must not offer a candidate for a model.
type Ineligible int

const (
	// IneligibleOutOfQuota: the subscription is out of quota for the model
	// and has no paid credits.
	IneligibleOutOfQuota Ineligible = iota
	// IneligibleCreditsNotAllowed: the subscription is out of quota; only
	// paid credits remain, and the profile's option forbids load balancing
	// from spending them.
	IneligibleCreditsNotAllowed
)

// Describe is "profile codex2 is out of subscription quota for model ..."
// with what the user can do about it.
func (i Ineligible) Describe(profileID, model string) string {
	if i == IneligibleOutOfQuota {
		return fmt.Sprintf("profile %s is out of subscription quota for model %s", profileID, core.RustDebugString(model))
	}
	return fmt.Sprintf("profile %s is out of subscription quota for model %s; "+
		"enabling \"Load balancing may consume credits\" on the profile would let it "+
		"use its paid credits", profileID, core.RustDebugString(model))
}

// Ineligibility is the one decision whether load balancing may offer a
// candidate. A subscription out of quota for the model is excluded; one with
// only paid credits left is excluded unless its profile allows spending
// them. Usage-priced profiles bill per use by nature, and unknown quota is
// not evidence of exhaustion, so both stay eligible. A session pinned to a
// named profile is not load balancing and does not ask.
func Ineligibility(candidate *SubagentCandidate, model string, nowSeconds int64) (Ineligible, bool) {
	rank := quotaRankOf(candidate, model, nowSeconds)
	switch {
	case rank.kind == quotaRankExhausted:
		return IneligibleOutOfQuota, true
	case rank.kind == quotaRankPaid && candidate.Quota.Kind == CandidateQuotaSubscription && !candidate.MayConsumeCredits:
		return IneligibleCreditsNotAllowed, true
	}
	return 0, false
}

// SubagentCandidates is candidate profiles split into those whose choices
// are known and those whose discovery failed, with the reason.
type SubagentCandidates struct {
	Offered []SubagentCandidate
	// Unavailable is (profile id, reason) pairs.
	Unavailable [][2]string
}

// ReserveFloorPct is the reserve floor in percentage points: usable
// remaining fraction `H_w` is `(remaining_pct - RESERVE_FLOOR_PCT).max(0.0)
// / 100.0`.
const ReserveFloorPct float64 = 1.0

// PaceExponentAlpha is the pace exponent locked from the 2026-11-21 20-seed
// offline simulation.
const PaceExponentAlpha float64 = 2.0

// minPaceRemainingSeconds: minimum fraction `f_w` for a window with reset
// ahead (30 minutes / D_w).
const minPaceRemainingSeconds float64 = 1800.0

// ScheduledCandidate is one `(profile, model, effort)` candidate for
// generalized value- and velocity-based load balancing.
type ScheduledCandidate struct {
	ProfileID         string
	Harness           core.HarnessKind
	Model             string
	Effort            *string
	Quota             CandidateQuota
	MayConsumeCredits bool
	CacheIdentity     *string
}

// ScheduledCandidateRef is Rust's `AsRef<ScheduledCandidate>`: a value that
// carries a scheduled candidate.
type ScheduledCandidateRef interface {
	AsScheduledCandidate() *ScheduledCandidate
}

func (c *ScheduledCandidate) AsScheduledCandidate() *ScheduledCandidate { return c }

// SchedulingContext is shared context for a single automatic scheduling
// draw.
type SchedulingContext struct {
	Placement     Placement
	Category      *string
	RankingAnchor *string
	Telemetry     *QuotaTelemetrySnapshot
	PowerRanking  *PowerRankingSnapshot
	NowSeconds    int64
	// SessionID is the session this draw is for, when known. Pinned
	// sessions resolve their own synthetic reserve group instead of their
	// role's.
	SessionID *string
}

// PlacementDecisionReasonKind is why a draw chose its first candidate.
type PlacementDecisionReasonKind int

const (
	PlacementDecisionSafeSubscription PlacementDecisionReasonKind = iota
	PlacementDecisionUnknownQuota
	PlacementDecisionPaidSpill
	PlacementDecisionUnsafeSubscriptionFallback
)

// PlacementDecisionReason is Rust's PlacementDecisionReason; the counts are
// set only for PlacementDecisionPaidSpill.
type PlacementDecisionReason struct {
	Kind                 PlacementDecisionReasonKind
	Sub5hUnsafe          int
	SubWeeklyUnsafe      int
	SubCrossRoleReserved int
	SubExhaustedOrAbsent int
}

// String is the reason as Rust's Debug writes it in the decision log.
func (r PlacementDecisionReason) String() string {
	switch r.Kind {
	case PlacementDecisionSafeSubscription:
		return "SafeSubscription"
	case PlacementDecisionUnknownQuota:
		return "UnknownQuota"
	case PlacementDecisionPaidSpill:
		return fmt.Sprintf("PaidSpill { sub_5h_unsafe: %d, sub_weekly_unsafe: %d, sub_cross_role_reserved: %d, sub_exhausted_or_absent: %d }",
			r.Sub5hUnsafe, r.SubWeeklyUnsafe, r.SubCrossRoleReserved, r.SubExhaustedOrAbsent)
	}
	return "UnsafeSubscriptionFallback"
}

// PlacementDecision describes the candidate a draw placed first.
type PlacementDecision struct {
	ChosenProfile       string
	ChosenTier          uint8
	Reason              PlacementDecisionReason
	EstimatedCostUsd    *float64
	BindingProfile      *string
	BindingWindow       *WindowKind
	BindingRemainingPct *float64
}

// DrawScheduledCandidates is the generalized pool-first, velocity- and
// value-weighted draw across candidates. Filters out exhausted and
// disallowed paid-credit candidates, deduplicates to one
// entry per quota pool `(profile_id, binding_window_scope)`, and orders the
// surviving pools by tier, Efraimidis–Spirakis weighted
// sample, `ranking_anchor`, and `profile_id`.
func DrawScheduledCandidates[T ScheduledCandidateRef](candidates *[]T, ctx *SchedulingContext) error {
	_, err := DrawScheduledCandidatesWithDecision(candidates, ctx)
	return err
}

// DrawScheduledCandidatesWithDecision is DrawScheduledCandidates that also
// describes the first candidate's placement; nil when none survived.
func DrawScheduledCandidatesWithDecision[T ScheduledCandidateRef](candidates *[]T, ctx *SchedulingContext) (*PlacementDecision, error) {
	units := make([]float64, 0, len(*candidates))
	for range *candidates {
		var bytes [8]byte
		if _, err := rand.Read(bytes[:]); err != nil {
			return nil, fmt.Errorf("draw a profile: %v", err)
		}
		bits := binary.LittleEndian.Uint64(bytes[:])
		units = append(units, float64((bits>>11)+1)/float64(uint64(1)<<53))
	}
	return OrderScheduledCandidatesByDrawWithDecision(candidates, units, ctx), nil
}

// OrderScheduledCandidatesByDraw is the deterministic counterpart to
// DrawScheduledCandidates taking one uniform `(0, 1]` sample per surviving
// pool in deterministic pre-draw order.
func OrderScheduledCandidatesByDraw[T ScheduledCandidateRef](candidates *[]T, units []float64, ctx *SchedulingContext) {
	OrderScheduledCandidatesByDrawWithDecision(candidates, units, ctx)
}

// OrderScheduledCandidatesByDrawWithDecision is
// OrderScheduledCandidatesByDraw that also describes the first candidate's
// placement; nil when none survived.
func OrderScheduledCandidatesByDrawWithDecision[T ScheduledCandidateRef](candidates *[]T, units []float64, ctx *SchedulingContext) *PlacementDecision {
	subscriptionProfiles := map[string]bool{}
	for _, item := range *candidates {
		if candidate := item.AsScheduledCandidate(); candidate.Quota.Kind == CandidateQuotaSubscription {
			subscriptionProfiles[candidate.ProfileID] = true
		}
	}
	scored := prepareScoredPools(*candidates, ctx)
	sub5h, subWeekly, availableSubs := map[string]bool{}, map[string]bool{}, map[string]bool{}
	subCrossRoleReserved := map[string]bool{}
	for _, pool := range scored {
		candidate := pool.item.AsScheduledCandidate()
		switch {
		case pool.tier == 3:
			sub5h[candidate.ProfileID] = true
		case pool.tier == 4 && !pool.crossRoleReserved:
			subWeekly[candidate.ProfileID] = true
		case pool.tier == 4:
			subCrossRoleReserved[candidate.ProfileID] = true
		}
		if pool.tier != 2 && candidate.Quota.Kind == CandidateQuotaSubscription {
			availableSubs[candidate.ProfileID] = true
		}
	}
	exhausted := 0
	for profile := range subscriptionProfiles {
		if !availableSubs[profile] {
			exhausted++
		}
	}
	// The failing window with the least margin among the unsafe
	// subscriptions; the first minimum wins, as Iterator::min_by keeps it.
	type profileFailure struct {
		profile string
		failure bindingWindowFailure
	}
	var spillBinding *profileFailure
	for _, pool := range scored {
		if (pool.tier != 3 && pool.tier != 4) || pool.bindingFailure == nil {
			continue
		}
		candidate := profileFailure{pool.item.AsScheduledCandidate().ProfileID, *pool.bindingFailure}
		if spillBinding == nil || cmp.Or(
			schedulerTotalCmp(candidate.failure.marginPct, spillBinding.failure.marginPct),
			schedulerTotalCmp(candidate.failure.remainingPct, spillBinding.failure.remainingPct),
			strings.Compare(candidate.profile, spillBinding.profile),
		) < 0 {
			spillBinding = &candidate
		}
	}
	type keyedPool struct {
		key  float64
		pool scoredPool[T]
	}
	// Active pools each draw one Efraimidis-Spirakis key. Standby Google
	// subscriptions (see consolidateGoogleSubscriptions) inherit their
	// active leader's key instead of rolling an independent draw, so Google
	// competes against other providers at its combined pool weight while
	// every Google draw lands on the single active subscription until it is
	// gone.
	type activeKey struct {
		tier    uint8
		profile string
		scope   telemetryScope
	}
	activeKeys := map[activeKey]float64{}
	unitIndex := 0
	rawKeys := make([]*float64, 0, len(scored))
	for _, pool := range scored {
		if pool.googleStandbyRank != 0 {
			rawKeys = append(rawKeys, nil)
			continue
		}
		unit := 0.5
		if unitIndex < len(units) {
			unit = units[unitIndex]
		}
		unit = schedulerClamp(unit, schedulerMinPositive, 1.0)
		unitIndex++
		key := math.Inf(-1)
		if pool.tier <= 4 && pool.weight > 0 {
			key = math.Log(unit) / pool.weight
		}
		activeKeys[activeKey{pool.tier, pool.item.AsScheduledCandidate().ProfileID, telemetryScopeOf(pool.bindingScope)}] = key
		rawKeys = append(rawKeys, &key)
	}
	keyed := make([]keyedPool, 0, len(scored))
	for index, pool := range scored {
		key := math.Inf(-1)
		if drawn := rawKeys[index]; drawn != nil {
			key = *drawn
		} else if leader := pool.googleLeader; leader != nil {
			if inherited, ok := activeKeys[activeKey{pool.tier, leader.profileID, telemetryScopeOf(leader.scope)}]; ok {
				key = inherited
			}
		}
		keyed = append(keyed, keyedPool{key: key, pool: pool})
	}
	slices.SortStableFunc(keyed, func(left, right keyedPool) int {
		return cmp.Or(
			cmp.Compare(left.pool.tier, right.pool.tier),
			schedulerTotalCmp(paidCostOrInfinity(left.pool.paidCostUsd), paidCostOrInfinity(right.pool.paidCostUsd)),
			schedulerTotalCmp(right.key, left.key),
			cmp.Compare(left.pool.googleStandbyRank, right.pool.googleStandbyRank),
			telemetryCompareBool(right.pool.isAnchor, left.pool.isAnchor),
			strings.Compare(left.pool.item.AsScheduledCandidate().ProfileID, right.pool.item.AsScheduledCandidate().ProfileID),
		)
	})
	var decision *PlacementDecision
	if len(keyed) > 0 {
		first := keyed[0].pool
		reason := PlacementDecisionReason{Kind: PlacementDecisionUnsafeSubscriptionFallback}
		switch first.tier {
		case 0:
			reason = PlacementDecisionReason{Kind: PlacementDecisionSafeSubscription}
		case 1:
			reason = PlacementDecisionReason{Kind: PlacementDecisionUnknownQuota}
		case 2:
			reason = PlacementDecisionReason{
				Kind:                 PlacementDecisionPaidSpill,
				Sub5hUnsafe:          len(sub5h),
				SubWeeklyUnsafe:      len(subWeekly),
				SubCrossRoleReserved: len(subCrossRoleReserved),
				SubExhaustedOrAbsent: exhausted,
			}
		}
		decision = &PlacementDecision{
			ChosenProfile:    first.item.AsScheduledCandidate().ProfileID,
			ChosenTier:       first.tier,
			Reason:           reason,
			EstimatedCostUsd: first.estimatedCostUsd,
		}
		var binding *profileFailure
		switch first.tier {
		case 2:
			binding = spillBinding
		case 3, 4:
			if first.bindingFailure != nil {
				binding = &profileFailure{decision.ChosenProfile, *first.bindingFailure}
			}
		}
		if binding != nil {
			profile, kind, remaining := binding.profile, binding.failure.kind, binding.failure.remainingPct
			decision.BindingProfile, decision.BindingWindow, decision.BindingRemainingPct = &profile, &kind, &remaining
		}
	}
	ordered := make([]T, 0, len(keyed))
	for _, entry := range keyed {
		ordered = append(ordered, entry.pool.item)
	}
	*candidates = ordered
	return decision
}

// paidCostOrInfinity is Rust's `paid_cost_usd.unwrap_or(f64::INFINITY)`.
func paidCostOrInfinity(cost *float64) float64 {
	if cost == nil {
		return math.Inf(1)
	}
	return *cost
}

// RankScheduledCandidates is the deterministic ranking (no random draw):
// orders surviving pools by tier, descending weight, `ranking_anchor`, and
// `profile_id`.
func RankScheduledCandidates[T ScheduledCandidateRef](candidates *[]T, ctx *SchedulingContext) {
	scored := prepareScoredPools(*candidates, ctx)
	slices.SortStableFunc(scored, compareScoredPools[T])
	ordered := make([]T, 0, len(scored))
	for _, pool := range scored {
		ordered = append(ordered, pool.item)
	}
	*candidates = ordered
}

// compareScoredPools orders pools by tier, descending weight,
// `ranking_anchor`, and `profile_id`.
func compareScoredPools[T ScheduledCandidateRef](left, right scoredPool[T]) int {
	return cmp.Or(
		cmp.Compare(left.tier, right.tier),
		schedulerTotalCmp(paidCostOrInfinity(left.paidCostUsd), paidCostOrInfinity(right.paidCostUsd)),
		schedulerTotalCmp(right.weight, left.weight),
		cmp.Compare(left.googleStandbyRank, right.googleStandbyRank),
		telemetryCompareBool(right.isAnchor, left.isAnchor),
		strings.Compare(left.item.AsScheduledCandidate().ProfileID, right.item.AsScheduledCandidate().ProfileID),
	)
}

// schedulerMinPositive is Rust's `f64::MIN_POSITIVE`, the smallest positive
// normal value.
const schedulerMinPositive = 0x1p-1022

// schedulerTotalCmp is Rust's `f64::total_cmp`.
func schedulerTotalCmp(left, right float64) int {
	key := func(value float64) int64 {
		bits := int64(math.Float64bits(value))
		return bits ^ int64(uint64(bits>>63)>>1)
	}
	return cmp.Compare(key(left), key(right))
}

// schedulerClamp is Rust's `f64::clamp`, which panics when min > max.
func schedulerClamp(value, low, high float64) float64 {
	if !(low <= high) {
		panic(fmt.Sprintf("min > max, or either was NaN. min = %v, max = %v", low, high))
	}
	if value < low {
		value = low
	}
	if value > high {
		value = high
	}
	return value
}

// schedulerMax is Rust's `f64::max`: a NaN argument yields the other.
func schedulerMax(left, right float64) float64 {
	switch {
	case math.IsNaN(left):
		return right
	case math.IsNaN(right):
		return left
	}
	return math.Max(left, right)
}

// schedulerMin is Rust's `f64::min`: a NaN argument yields the other.
func schedulerMin(left, right float64) float64 {
	switch {
	case math.IsNaN(left):
		return right
	case math.IsNaN(right):
		return left
	}
	return math.Min(left, right)
}

// bindingWindowFailure is the quota window that kept a subscription out of
// the safe tier, with how far it fell short.
type bindingWindowFailure struct {
	kind         WindowKind
	remainingPct float64
	marginPct    float64
}

// recordBindingFailure keeps the failure with the least margin, then the
// least remaining quota; the first wins ties.
func recordBindingFailure(slot **bindingWindowFailure, candidate bindingWindowFailure) {
	if *slot == nil || cmp.Or(
		schedulerTotalCmp(candidate.marginPct, (*slot).marginPct),
		schedulerTotalCmp(candidate.remainingPct, (*slot).remainingPct),
	) < 0 {
		*slot = &candidate
	}
}

// googleDrainKey is the deterministic drain priority for Google
// (Antigravity) subscriptions. Lower sorts first: finish whichever
// subscription is already partially consumed (lowest remaining percentage,
// including pending placements) before starting an untouched one; break
// ties by earliest weekly reset, then `profile_id`.
type googleDrainKey struct {
	minRemainingPct      float64
	applyingRemainingPct float64
	earliestReset        int64
}

func (k googleDrainKey) cmpTotal(other googleDrainKey) int {
	return cmp.Or(
		schedulerTotalCmp(k.minRemainingPct, other.minRemainingPct),
		schedulerTotalCmp(k.applyingRemainingPct, other.applyingRemainingPct),
		cmp.Compare(k.earliestReset, other.earliestReset),
	)
}

// googleLeader is the `(leader_profile_id, leader_scope)` whose random draw
// key a standby Google subscription inherits.
type googleLeader struct {
	profileID string
	scope     *string
}

type scoredPool[T ScheduledCandidateRef] struct {
	item             T
	tier             uint8
	weight           float64
	isAnchor         bool
	paidCostUsd      *float64
	estimatedCostUsd *float64
	bindingFailure   *bindingWindowFailure
	// crossRoleReserved: Tier 4 because a cross-role reserve (not the
	// role's own weekly runway) pushed this pool below Paid. Counted
	// separately from weekly-unsafe.
	crossRoleReserved bool
	// bindingScope is the binding window scope `(profile_id,
	// binding_scope)` used for pool dedup and Google single-subscription
	// consolidation.
	bindingScope *string
	// googleDrainKey is populated for Google (Antigravity) non-paid pools to
	// pick the single active subscription to drain until exhausted.
	googleDrainKey *googleDrainKey
	// googleStandbyRank is 0 for normal pools and the single active Google
	// subscription in a tier; 1, 2, ... for standby Google subscriptions
	// held behind it.
	googleStandbyRank int
	googleLeader      *googleLeader
}

type windowEval struct {
	kind         WindowKind
	remainingPct float64
	hW           float64
	uW           float64
	tLeftHours   float64
	modelScope   *string
	resetElapsed bool
	cycleStart   *int64
}

func windowRemainingPct(window *client.QuotaWindow) (float64, bool) {
	if window.Used != nil && window.Limit != nil && *window.Limit > 0 {
		// i64::saturating_sub: plain subtraction clamped at the type's bounds.
		rem := *window.Limit - *window.Used
		if *window.Used < 0 && rem < *window.Limit {
			rem = math.MaxInt64
		} else if *window.Used > 0 && rem > *window.Limit {
			rem = math.MinInt64
		}
		return min(max(100.0*float64(rem)/float64(*window.Limit), 0.0), 100.0), true
	}
	if window.RemainingPercent != nil {
		return float64(*window.RemainingPercent), true
	}
	return 0, false
}

func evaluateApplyingWindows(windows []client.QuotaWindow, model string, nowSeconds int64) []windowEval {
	evals := []windowEval{}
	for index := range windows {
		window := &windows[index]
		if !WindowApplies(window, model) {
			continue
		}
		kind := WindowKindFromWindow(window)
		if window.ResetsAtEpochSeconds != nil && *window.ResetsAtEpochSeconds <= nowSeconds {
			reset := *window.ResetsAtEpochSeconds
			var duration int64
			switch {
			case window.DurationSeconds != nil && *window.DurationSeconds > 0:
				duration = *window.DurationSeconds
			case kind == WindowKindShort5h:
				duration = 5 * 3600
			default:
				duration = 7 * 86_400
			}
			// Never extrapolate an unobserved subsequent reset when probes
			// stay stale past an entire window (rolling 5h windows restart on
			// first use, not at fixed multiples). Keep the cycle start at the
			// observed reset so recent placements stay accounted for, and
			// keep tLeftHours > 0 so the runway gate stays active.
			nextReset := core.SaturatingAddInt64(reset, duration)
			tLeftSeconds := duration
			if nowSeconds < nextReset {
				tLeftSeconds = core.SaturatingSubInt64(nextReset, nowSeconds)
			}
			evals = append(evals, windowEval{
				kind:         kind,
				remainingPct: 100.0,
				hW:           (100.0 - ReserveFloorPct) / 100.0,
				uW:           1.0,
				tLeftHours:   float64(tLeftSeconds) / 3600.0,
				resetElapsed: true,
				cycleStart:   &reset,
				modelScope:   cloneOptionalString(window.ModelScope),
			})
			continue
		}
		remainingPct, ok := windowRemainingPct(window)
		if !ok {
			continue
		}
		hW := schedulerMax(remainingPct-ReserveFloorPct, 0.0) / 100.0
		uW, tLeftHours := hW/0.5, 0.0
		if window.ResetsAtEpochSeconds != nil {
			tLeft := float64(*window.ResetsAtEpochSeconds - nowSeconds)
			var duration int64
			switch {
			case window.DurationSeconds != nil && *window.DurationSeconds > 0:
				duration = *window.DurationSeconds
			case kind == WindowKindShort5h:
				duration = 5 * 3600
			default:
				duration = 7 * 86_400
			}
			dW := float64(duration)
			fW := schedulerClamp(tLeft/dW, minPaceRemainingSeconds/dW, 1.0)
			uW, tLeftHours = hW/fW, tLeft/3600.0
		}
		evals = append(evals, windowEval{
			kind:         kind,
			remainingPct: remainingPct,
			hW:           hW,
			uW:           uW,
			tLeftHours:   tLeftHours,
			modelScope:   cloneOptionalString(window.ModelScope),
		})
	}
	return evals
}

// bindingWindowScope identifies the quota pool `(profile_id,
// binding_window_scope)` for a candidate. If a scoped applying window
// exists, bind to its scope; otherwise nil (the profile's unscoped shared
// pool).
func bindingWindowScope(candidate *ScheduledCandidate) *string {
	if candidate.Quota.Kind != CandidateQuotaSubscription {
		return nil
	}
	for i := range candidate.Quota.Windows {
		window := &candidate.Quota.Windows[i]
		if window.ModelScope != nil && WindowApplies(window, candidate.Model) {
			scope := *window.ModelScope
			return &scope
		}
	}
	return nil
}

// costPriorWeightK is the relative variance ratio at live within-cell
// dispersion σ ≈ 0.65–0.95.
const costPriorWeightK float64 = 3.0
const weeksPerMonth float64 = 4.345

// schedulerPositive is Rust's `v.is_finite() && *v > 0.0` filter.
func schedulerPositive(value *float64) *float64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) || *value <= 0 {
		return nil
	}
	return value
}

func benchmarkTaskUsd(lookup *PowerRankingLookup) *float64 {
	var estimate *float64
	if weeklyBudget, tp200 := schedulerPositive(lookup.WeeklyBudgetUsd), schedulerPositive(lookup.TasksPer200Sub); weeklyBudget != nil && tp200 != nil {
		planPrice := 200.0
		if price := schedulerPositive(lookup.PlanUsdPerMonth); price != nil {
			planPrice = *price
		}
		planScale := planPrice / 200.0
		value := (*weeklyBudget * weeksPerMonth) / (*tp200 * planScale)
		estimate = &value
	} else if tp200 := schedulerPositive(lookup.TasksPer200API); tp200 != nil {
		value := 200.0 / *tp200
		estimate = &value
	}
	return schedulerPositive(estimate)
}

func shrinkCellCostUsd(observation *store.CellCostObservation, priorUsd float64) float64 {
	if observation != nil && positiveCostObservation(observation) {
		return (costPriorWeightK*priorUsd + observation.TotalAPIUsd) /
			(costPriorWeightK + float64(observation.SampleCount))
	}
	return priorUsd
}

func positiveCostObservation(observation *store.CellCostObservation) bool {
	return observation.SampleCount > 0 && !math.IsNaN(observation.TotalAPIUsd) &&
		!math.IsInf(observation.TotalAPIUsd, 0) && observation.TotalAPIUsd > 0
}

// priorCell is one `(bench, obs)` item calibratedPriorScale reads.
type priorCell struct {
	bench       float64
	observation *store.CellCostObservation
}

func calibratedPriorScale(defaultUsd float64, cells []priorCell) float64 {
	logBenchSum, benchCount := 0.0, 0
	// Average the per-sample benchmark-task ratios so expensive models do
	// not dominate cheap ones.
	observedBenchTasks, observedSamples := 0.0, 0.0
	for _, cell := range cells {
		logBenchSum += math.Log(cell.bench)
		benchCount++
		if cell.observation != nil && positiveCostObservation(cell.observation) {
			observedBenchTasks += cell.observation.TotalAPIUsd / cell.bench
			observedSamples += float64(cell.observation.SampleCount)
		}
	}
	switch {
	case observedSamples > 0 && observedBenchTasks > 0:
		return observedBenchTasks / observedSamples
	case benchCount > 0:
		return defaultUsd / math.Exp(logBenchSum/float64(benchCount))
	}
	return 1.0
}

func cellPriorUsd(bench *float64, scale, defaultUsd float64) float64 {
	if bench == nil {
		return defaultUsd
	}
	return schedulerMax(scale**bench, schedulerMinPositive)
}

type subscriptionPricing struct {
	planPrice    *float64
	weeklyBudget *float64
	pEff         *float64
	tp200        *float64
}

func newSubscriptionPricing(monthlyPriceUsd *uint32, lookup *PowerRankingLookup) subscriptionPricing {
	var pricing subscriptionPricing
	if lookup != nil {
		pricing.planPrice = schedulerPositive(lookup.PlanUsdPerMonth)
		pricing.weeklyBudget = schedulerPositive(lookup.WeeklyBudgetUsd)
		if lookup.TasksPer200Sub != nil {
			pricing.tp200 = schedulerPositive(lookup.TasksPer200Sub)
		} else {
			pricing.tp200 = schedulerPositive(lookup.TasksPer200API)
		}
	}
	if monthlyPriceUsd != nil && *monthlyPriceUsd > 0 {
		price := float64(*monthlyPriceUsd)
		pricing.pEff = &price
	} else {
		pricing.pEff = pricing.planPrice
	}
	return pricing
}

func (p *subscriptionPricing) budgetPrice() float64 {
	if p.pEff != nil {
		return *p.pEff
	}
	return 200.0
}

func (p *subscriptionPricing) pricedCapacity(estimateUsd, priorUsd, priorScale float64) *float64 {
	if budget := EffectiveWeeklyBudgetUsd(p.weeklyBudget, p.budgetPrice(), p.planPrice); budget != nil && estimateUsd > 0 {
		capacity := *budget / estimateUsd
		return &capacity
	}
	if p.pEff != nil && p.tp200 != nil {
		coldWeekly := (*p.tp200 * (*p.pEff / 200.0)) / (priorScale * weeksPerMonth)
		if estimateUsd > 0 && priorUsd > 0 {
			coldWeekly *= priorUsd / estimateUsd
		}
		return &coldWeekly
	}
	return nil
}

// pricedPool is one deduplicated pool with its lookup, estimated task cost
// and, for a subscription, its pricing and priced capacity.
type pricedPool[T ScheduledCandidateRef] struct {
	bindingScope *string
	item         T
	lookup       *PowerRankingLookup
	estimateUsd  float64
	subscription *subscriptionPricing
	capacity     *float64
	// paidEstimate is the pool's per-task cost when it spills to paid use:
	// the learned estimate when a benchmark or a positive observation backs
	// it, else 200 / tasks-per-200 (API first), else infinity.
	paidEstimate float64
}

func prepareScoredPools[T ScheduledCandidateRef](rawCandidates []T, ctx *SchedulingContext) []scoredPool[T] {
	// tasksPer200 is the lookup's rate, preferring one column and falling
	// back to the other.
	tasksPer200 := func(lookup *PowerRankingLookup, preferAPI bool) *float64 {
		if lookup == nil {
			return nil
		}
		first, second := lookup.TasksPer200Sub, lookup.TasksPer200API
		if preferAPI {
			first, second = second, first
		}
		if first != nil {
			return first
		}
		return second
	}
	usable := func(value *float64) (float64, bool) {
		if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) || *value <= 0 {
			return 0, false
		}
		return *value, true
	}

	category := "primary"
	if ctx.Category != nil {
		category = *ctx.Category
	}
	catStats := ctx.Telemetry.CategoryStatsFor(category)
	canonicalCategory, ok := store.CanonicalObservedCategory(category)
	if !ok {
		canonicalCategory = category
	}
	// Protection is decided once at refresh time and looked up by role,
	// never inferred from the candidates that survived this draw.
	candidateModels := make([]string, 0, len(rawCandidates))
	for _, item := range rawCandidates {
		candidateModels = append(candidateModels, item.AsScheduledCandidate().Model)
	}
	slices.Sort(candidateModels)
	candidateModels = slices.Compact(candidateModels)
	callerMembership := ctx.Telemetry.ResolveCallerMembership(canonicalCategory, candidateModels, ctx.SessionID)

	// 1. Price every eligible candidate before pool-first deduplication so
	//    live cost observations can beat benchmark throughput on paid pools.
	type eligibleCandidate struct {
		item             T
		lookup           *PowerRankingLookup
		entryTasksPer200 float64
		bench            *float64
		observation      *store.CellCostObservation
	}
	var eligible []eligibleCandidate
	for _, item := range rawCandidates {
		candidate := item.AsScheduledCandidate()
		if ctx.Placement == PlacementOrchestrator && !candidate.Harness.SupportsDelegationTools() {
			continue
		}
		lookup := ctx.PowerRanking.Lookup(candidate.Model, candidate.Effort, candidate.Harness)
		entryTasksPer200 := 1.0
		if rate := tasksPer200(lookup, candidate.Quota.Kind == CandidateQuotaUsagePriced); rate != nil {
			entryTasksPer200 = *rate
		}
		var bench *float64
		if lookup != nil {
			bench = benchmarkTaskUsd(lookup)
		}
		eligible = append(eligible, eligibleCandidate{
			item:             item,
			lookup:           lookup,
			entryTasksPer200: entryTasksPer200,
			bench:            bench,
			observation:      ctx.Telemetry.CellCostObservation(category, candidate.Model, candidate.Effort),
		})
	}
	// Each (model, effort) cell counts once toward the calibration.
	type seenCell struct {
		model  string
		effort telemetryScope
	}
	seenCells := map[seenCell]bool{}
	var priorCells []priorCell
	for _, entry := range eligible {
		if entry.bench == nil {
			continue
		}
		candidate := entry.item.AsScheduledCandidate()
		cell := seenCell{
			model:  core.UsagePricingNormalizeModel(strings.TrimSpace(candidate.Model)),
			effort: telemetryScopeOf(normalizedCellEffort(candidate.Effort)),
		}
		if seenCells[cell] {
			continue
		}
		seenCells[cell] = true
		priorCells = append(priorCells, priorCell{bench: *entry.bench, observation: entry.observation})
	}
	priorScale := calibratedPriorScale(catStats.MeanAPIUsd, priorCells)

	type poolKey struct {
		profileID string
		scope     telemetryScope
	}
	type poolEntry struct {
		entryTasksPer200 float64
		paidEstimate     float64
		isPaidPool       bool
		item             T
		lookup           *PowerRankingLookup
		priorUsd         float64
		estimateUsd      float64
	}
	pools := map[poolKey]poolEntry{}
	for _, entry := range eligible {
		candidate := entry.item.AsScheduledCandidate()
		priorUsd := cellPriorUsd(entry.bench, priorScale, catStats.MeanAPIUsd)
		estimateUsd := shrinkCellCostUsd(entry.observation, priorUsd)
		// The per-task cost when the pool spills to paid use: the learned
		// estimate over the API (else subscription) benchmark prior when a
		// benchmark or a positive observation backs it, else 200 /
		// tasks-per-200 (API first), else infinity.
		// A direct API benchmark prices paid use ahead of the subscription
		// benchmark.
		var apiBench *float64
		if entry.lookup != nil {
			if tasks, ok := usable(entry.lookup.TasksPer200API); ok {
				value := 200.0 / tasks
				apiBench = &value
			}
		}
		paidEstimate := math.Inf(1)
		if apiBench != nil || entry.bench != nil || (entry.observation != nil && positiveCostObservation(entry.observation)) {
			paidPriorBench := apiBench
			if paidPriorBench == nil {
				paidPriorBench = entry.bench
			}
			paidPrior := cellPriorUsd(paidPriorBench, priorScale, catStats.MeanAPIUsd)
			paidEstimate = shrinkCellCostUsd(entry.observation, paidPrior)
		} else if entry.lookup != nil {
			if tasks, ok := usable(entry.lookup.TasksPer200API); ok {
				paidEstimate = 200.0 / tasks
			} else if tasks, ok := usable(entry.lookup.TasksPer200Sub); ok {
				paidEstimate = 200.0 / tasks
			}
		}
		isPaidPool := false
		switch quota := &candidate.Quota; quota.Kind {
		case CandidateQuotaUsagePriced:
			isPaidPool = true
		case CandidateQuotaSubscription:
			evals := evaluateApplyingWindows(quota.Windows, candidate.Model, ctx.NowSeconds)
			exhausted := len(evals) == 0 || slices.ContainsFunc(evals, func(eval windowEval) bool { return eval.remainingPct <= 0 })
			_, credits := paidWeight(quota.PaidCredits)
			isPaidPool = exhausted && credits
		}
		key := poolKey{profileID: candidate.ProfileID, scope: telemetryScopeOf(bindingWindowScope(candidate))}
		next := poolEntry{
			entryTasksPer200: entry.entryTasksPer200,
			paidEstimate:     paidEstimate,
			isPaidPool:       isPaidPool,
			item:             entry.item,
			lookup:           entry.lookup,
			priorUsd:         priorUsd,
			estimateUsd:      estimateUsd,
		}
		existing, occupied := pools[key]
		if !occupied {
			pools[key] = next
			continue
		}
		existingCandidate := existing.item.AsScheduledCandidate()
		byThroughput := func() bool {
			return next.entryTasksPer200 > existing.entryTasksPer200 ||
				(next.entryTasksPer200 == existing.entryTasksPer200 &&
					cmp.Or(
						strings.Compare(candidate.Model, existingCandidate.Model),
						schedulerCompareOptional(candidate.Effort, existingCandidate.Effort),
					) < 0)
		}
		var replace bool
		if isPaidPool && existing.isPaidPool {
			switch order := schedulerTotalCmp(paidEstimate, existing.paidEstimate); {
			case order < 0:
				replace = true
			case order > 0:
				replace = false
			default:
				replace = byThroughput()
			}
		} else {
			replace = byThroughput()
		}
		if replace {
			pools[key] = next
		}
	}
	keys := make([]poolKey, 0, len(pools))
	for key := range pools {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(left, right poolKey) int {
		return cmp.Or(
			strings.Compare(left.profileID, right.profileID),
			telemetryCompareBool(left.scope.present, right.scope.present),
			strings.Compare(left.scope.scope, right.scope.scope),
		)
	})

	// 2. Price subscriptions in tasks per week and use the same units for
	//    peers.
	poolItems := make([]pricedPool[T], 0, len(keys))
	for _, key := range keys {
		entry := pools[key]
		pool := pricedPool[T]{bindingScope: key.scope.pointer(), item: entry.item, lookup: entry.lookup, estimateUsd: entry.estimateUsd, paidEstimate: entry.paidEstimate}
		if quota := &entry.item.AsScheduledCandidate().Quota; quota.Kind == CandidateQuotaSubscription {
			pricing := newSubscriptionPricing(quota.MonthlyPriceUsd, entry.lookup)
			pool.subscription = &pricing
			pool.capacity = pricing.pricedCapacity(entry.estimateUsd, entry.priorUsd, priorScale)
		}
		poolItems = append(poolItems, pool)
	}
	logSum, pricedCount := 0.0, 0
	for _, pool := range poolItems {
		if pool.subscription != nil && pool.capacity != nil {
			logSum += math.Log(*pool.capacity)
			pricedCount++
		}
	}
	peerGeomMeanCapacity := 1.0
	if pricedCount > 0 {
		peerGeomMeanCapacity = math.Exp(logSum / float64(pricedCount))
	}

	// 3. Score each pool, filtering out Exhausted (tier 6) and disallowed
	//    Paid.
	scored := make([]scoredPool[T], 0, len(poolItems))
	for _, pool := range poolItems {
		item, lookup := pool.item, pool.lookup
		candidate := item.AsScheduledCandidate()
		isAnchor := ctx.RankingAnchor != nil && *ctx.RankingAnchor == candidate.ProfileID
		subscriptionRate := func() float64 {
			if rate, ok := usable(tasksPer200(lookup, false)); ok {
				return rate
			}
			return 1.0
		}

		var (
			tier              uint8
			weight            float64
			bindingFailure    *bindingWindowFailure
			crossRoleReserved bool
			applyingRem       *float64
		)
		quota := &candidate.Quota
		switch quota.Kind {
		case CandidateQuotaUnknown:
			tier, weight = 1, 1.0
		case CandidateQuotaUsagePriced:
			rate, ok := usable(tasksPer200(lookup, true))
			if !ok {
				rate = 1.0
			}
			tier, weight = 2, rate
		default:
			evals := evaluateApplyingWindows(quota.Windows, candidate.Model, ctx.NowSeconds)
			exhausted := false
			for _, eval := range evals {
				if eval.remainingPct <= 0 {
					exhausted = true
				}
			}
			switch {
			case len(evals) == 0:
				if creditWeight, ok := paidWeight(quota.PaidCredits); ok {
					if !candidate.MayConsumeCredits {
						continue
					}
					tier, weight = 2, subscriptionRate()*creditWeight
				} else if len(quota.Windows) == 0 && quota.PaidCredits != nil {
					// Exhausted paid-only subscription with 0 credits.
					continue
				} else {
					tier, weight = 1, 1.0
				}
			case exhausted:
				// Exhausted subscription: fall back to Paid credits if
				// allowed, else drop (tier 6).
				creditWeight, ok := paidWeight(quota.PaidCredits)
				if !ok || !candidate.MayConsumeCredits {
					continue
				}
				tier, weight = 2, subscriptionRate()*creditWeight
			default:
				scoring := subscriptionScoring{
					ctx:                  ctx,
					candidate:            candidate,
					pricing:              pool.subscription,
					capacity:             pool.capacity,
					estimateUsd:          pool.estimateUsd,
					peerGeomMeanCapacity: peerGeomMeanCapacity,
					priorScale:           priorScale,
					catStats:             catStats,
					canonicalCategory:    canonicalCategory,
					callerMembership:     callerMembership,
				}
				tier, weight, bindingFailure, crossRoleReserved, applyingRem = scoring.score(evals)
			}
		}

		var paidCostUsd, estimatedCostUsd *float64
		if tier == 2 {
			paid := pool.paidEstimate
			paidCostUsd = &paid
			if !math.IsInf(paid, 0) && !math.IsNaN(paid) {
				estimatedCostUsd = &paid
			}
		} else if estimate := pool.estimateUsd; !math.IsInf(estimate, 0) && !math.IsNaN(estimate) {
			estimatedCostUsd = &estimate
		}
		var drainKey *googleDrainKey
		if candidate.Harness == core.HarnessKindAntigravity && tier != 2 {
			key := googleDrainKeyForCandidate(candidate, applyingRem, ctx.NowSeconds)
			drainKey = &key
		}
		scored = append(scored, scoredPool[T]{
			item:              item,
			tier:              tier,
			weight:            weight,
			isAnchor:          isAnchor,
			paidCostUsd:       paidCostUsd,
			estimatedCostUsd:  estimatedCostUsd,
			bindingFailure:    bindingFailure,
			crossRoleReserved: crossRoleReserved,
			bindingScope:      pool.bindingScope,
			googleDrainKey:    drainKey,
		})
	}

	consolidateGoogleSubscriptions(scored, ctx)

	// Deterministic pre-draw order so `units[i]` binds to a stable pool
	// order.
	slices.SortStableFunc(scored, compareScoredPools[T])
	return scored
}

func googleDrainKeyForCandidate(candidate *ScheduledCandidate, applyingRem *float64, nowSeconds int64) googleDrainKey {
	applyingRemainingPct := 100.0
	if applyingRem != nil {
		applyingRemainingPct = *applyingRem
	}
	if candidate.Quota.Kind != CandidateQuotaSubscription {
		return googleDrainKey{minRemainingPct: applyingRemainingPct, applyingRemainingPct: applyingRemainingPct, earliestReset: math.MaxInt64}
	}
	windows := candidate.Quota.Windows
	windowState := func(window *client.QuotaWindow) (*float64, int64) {
		kind := WindowKindFromWindow(window)
		defaultDuration := int64(7 * 86_400)
		if kind == WindowKindShort5h {
			defaultDuration = 5 * 3600
		}
		remaining := func() *float64 {
			if value, ok := windowRemainingPct(window); ok {
				return &value
			}
			return nil
		}
		if reset := window.ResetsAtEpochSeconds; reset != nil {
			if *reset <= nowSeconds {
				duration := defaultDuration
				if window.DurationSeconds != nil && *window.DurationSeconds > 0 {
					duration = *window.DurationSeconds
				}
				full := 100.0
				return &full, core.SaturatingAddInt64(*reset, duration)
			}
			return remaining(), *reset
		}
		return remaining(), math.MaxInt64
	}
	hasLong := slices.ContainsFunc(windows, func(window client.QuotaWindow) bool {
		return WindowKindFromWindow(&window) == WindowKindLong
	})
	var accountMinRem *float64
	var applyingEarliestReset, accountEarliestReset *int64
	for index := range windows {
		window := &windows[index]
		isLong := WindowKindFromWindow(window) == WindowKindLong
		if hasLong && !isLong {
			continue
		}
		rem, reset := windowState(window)
		if rem != nil {
			value := *rem
			if accountMinRem != nil {
				value = schedulerMin(*accountMinRem, value)
			}
			accountMinRem = &value
		}
		earliest := reset
		if accountEarliestReset != nil {
			earliest = min(*accountEarliestReset, reset)
		}
		accountEarliestReset = &earliest
		if WindowApplies(window, candidate.Model) {
			applying := reset
			if applyingEarliestReset != nil {
				applying = min(*applyingEarliestReset, reset)
			}
			applyingEarliestReset = &applying
		}
	}
	minRemainingPct := applyingRemainingPct
	if accountMinRem != nil {
		minRemainingPct = schedulerMin(*accountMinRem, applyingRemainingPct)
	}
	earliestReset := int64(math.MaxInt64)
	switch {
	case applyingEarliestReset != nil:
		earliestReset = *applyingEarliestReset
	case accountEarliestReset != nil:
		earliestReset = *accountEarliestReset
	}
	return googleDrainKey{minRemainingPct: minRemainingPct, applyingRemainingPct: applyingRemainingPct, earliestReset: earliestReset}
}

// consolidateGoogleSubscriptions is a special cautious rule for Google
// (Antigravity) subscriptions: consume one subscription at a time until it
// is exhausted/ineligible instead of load balancing across multiple Google
// subscriptions concurrently, because Google's TOS could be interpreted as
// prohibiting multi-subscription load balancing. We hope this restriction
// can be removed if Google's TOS is clarified.
//
// Google still competes against other providers at its full combined pool
// weight: for each tier, all distinct Google accounts' weights fold into
// the single active Google subscription (exact Efraimidis-Spirakis
// equivalence), while standby Google subscriptions inherit the leader's draw
// key and sort strictly behind it.
func consolidateGoogleSubscriptions[T ScheduledCandidateRef](scored []scoredPool[T], ctx *SchedulingContext) {
	byTier := map[uint8][]int{}
	for index, pool := range scored {
		if pool.item.AsScheduledCandidate().Harness == core.HarnessKindAntigravity && pool.tier != 2 {
			byTier[pool.tier] = append(byTier[pool.tier], index)
		}
	}
	drainKeyOf := func(pool *scoredPool[T]) googleDrainKey {
		if pool.googleDrainKey != nil {
			return *pool.googleDrainKey
		}
		return googleDrainKey{minRemainingPct: 100.0, applyingRemainingPct: 100.0, earliestReset: math.MaxInt64}
	}
	compareDrain := func(a, b int) int {
		pa, pb := &scored[a], &scored[b]
		return cmp.Or(
			drainKeyOf(pa).cmpTotal(drainKeyOf(pb)),
			strings.Compare(pa.item.AsScheduledCandidate().ProfileID, pb.item.AsScheduledCandidate().ProfileID),
			schedulerCompareOptional(pa.bindingScope, pb.bindingScope),
		)
	}
	for _, tier := range slices.Sorted(maps.Keys(byTier)) {
		indices := byTier[tier]
		if len(indices) <= 1 {
			continue
		}
		// Iterator::min_by keeps the first minimum.
		activeIndex := indices[0]
		for _, index := range indices[1:] {
			if compareDrain(index, activeIndex) < 0 {
				activeIndex = index
			}
		}
		activeProfileID := scored[activeIndex].item.AsScheduledCandidate().ProfileID

		var activeIndices, standbyIndices []int
		for _, index := range indices {
			if scored[index].item.AsScheduledCandidate().ProfileID == activeProfileID {
				activeIndices = append(activeIndices, index)
			} else {
				standbyIndices = append(standbyIndices, index)
			}
		}
		if len(standbyIndices) == 0 {
			continue
		}

		// Sum weight across distinct physical Google accounts per scope so
		// two profile aliases sharing one Google login never double-count
		// weight.
		type accountScope struct {
			account string
			scope   telemetryScope
		}
		accountScopeWeight := map[accountScope]float64{}
		for _, index := range indices {
			pool := &scored[index]
			candidate := pool.item.AsScheduledCandidate()
			accountKey := candidate.ProfileID
			if identity, ok := ctx.Telemetry.weeklyReservePlan().PoolIdentityForProfile(candidate.ProfileID, pool.bindingScope); ok {
				accountKey = identity.AccountKey
			}
			key := accountScope{accountKey, telemetryScopeOf(pool.bindingScope)}
			if existing, ok := accountScopeWeight[key]; ok {
				accountScopeWeight[key] = schedulerMax(existing, pool.weight)
			} else {
				accountScopeWeight[key] = pool.weight
			}
		}
		compareScope := func(left, right telemetryScope) int {
			return cmp.Or(telemetryCompareBool(left.present, right.present), strings.Compare(left.scope, right.scope))
		}
		accountScopes := slices.SortedFunc(maps.Keys(accountScopeWeight), func(left, right accountScope) int {
			return cmp.Or(strings.Compare(left.account, right.account), compareScope(left.scope, right.scope))
		})
		weightByScope := map[telemetryScope]float64{}
		for _, key := range accountScopes {
			weightByScope[key.scope] += accountScopeWeight[key]
		}

		activeLeaderByScope := map[telemetryScope]int{}
		for _, index := range activeIndices {
			scope := telemetryScopeOf(scored[index].bindingScope)
			activeLeaderByScope[scope] = index
			if total, ok := weightByScope[scope]; ok {
				scored[index].weight = schedulerMax(total, schedulerMinPositive)
			}
		}
		// Any standby scope not available on the active profile still adds
		// to Google's total priority weight on the active profile's primary
		// pool.
		for _, scope := range slices.SortedFunc(maps.Keys(weightByScope), compareScope) {
			if _, ok := activeLeaderByScope[scope]; !ok {
				scored[activeIndex].weight = schedulerMax(scored[activeIndex].weight+weightByScope[scope], schedulerMinPositive)
			}
		}

		slices.SortStableFunc(standbyIndices, compareDrain)
		for rankOffset, index := range standbyIndices {
			leaderIndex, ok := activeLeaderByScope[telemetryScopeOf(scored[index].bindingScope)]
			if !ok {
				leaderIndex = activeIndex
			}
			leader := &scored[leaderIndex]
			scored[index].googleStandbyRank = rankOffset + 1
			scored[index].googleLeader = &googleLeader{profileID: leader.item.AsScheduledCandidate().ProfileID, scope: leader.bindingScope}
			scored[index].weight = leader.weight
		}
	}
}

// subscriptionScoring holds what scoring a subscription pool reads.
type subscriptionScoring struct {
	ctx                  *SchedulingContext
	candidate            *ScheduledCandidate
	pricing              *subscriptionPricing
	capacity             *float64
	estimateUsd          float64
	peerGeomMeanCapacity float64
	priorScale           float64
	catStats             CategoryBurnStats
	canonicalCategory    string
	callerMembership     RoleReserveMembership
}

// placementCost is the estimated USD cost of a recent placement: the
// learned cell cost, with a same-category placement priced against this
// draw's calibrated benchmark prior and a cross-category placement against
// its own category's scale.
func (s *subscriptionScoring) placementCost(placement *RecentPlacement) float64 {
	pCat := placement.Category
	canonical, ok := store.CanonicalObservedCategory(pCat)
	if !ok {
		canonical = pCat
	}
	sameCategory := canonical == s.canonicalCategory
	if placement.Model == nil {
		if sameCategory {
			return s.estimateUsd
		}
		return s.ctx.Telemetry.CategoryStatsFor(pCat).MeanAPIUsd
	}
	model, effort := *placement.Model, placement.Effort
	observation := s.ctx.Telemetry.CellCostObservation(pCat, model, effort)
	var prior float64
	if sameCategory {
		var bench *float64
		if lookup := s.ctx.PowerRanking.Lookup(model, effort, s.candidate.Harness); lookup != nil {
			bench = benchmarkTaskUsd(lookup)
		}
		prior = cellPriorUsd(bench, s.priorScale, s.catStats.MeanAPIUsd)
	} else {
		prior = s.ctx.Telemetry.CategoryStatsFor(pCat).MeanAPIUsd
	}
	return shrinkCellCostUsd(observation, prior)
}

// score is the tier and weight of a subscription pool with quota left on
// every applying window, whether only a cross-role reserve demoted it, and
// the least remaining percentage after pending placements across its
// applying long windows (else all applying windows).
func (s *subscriptionScoring) score(evals []windowEval) (uint8, float64, *bindingWindowFailure, bool, *float64) {
	ctx, candidate, pricing, catStats := s.ctx, s.candidate, s.pricing, s.catStats
	var baseCapacity float64
	switch {
	case s.capacity != nil:
		baseCapacity = *s.capacity
	case pricing.pEff != nil:
		baseCapacity = s.peerGeomMeanCapacity * (*pricing.pEff / 200.0)
	default:
		baseCapacity = s.peerGeomMeanCapacity
	}

	var uLong, u5h *float64
	allAboveReserve, fiveHourSafe := true, true
	// Kept apart so a pool demoted earlier for its own runway or floor
	// never counts as a cross-role spill.
	unreservedWeeklySafe, crossRoleReserveFailed := true, false
	var failingTier3, failingTier4 *bindingWindowFailure
	var applyingLongRem, applyingAnyRem *float64
	for _, eval := range evals {
		isLong := eval.kind == WindowKindLong
		crossRoleReserve := 0.0
		if isLong {
			crossRoleReserve = ctx.Telemetry.CrossRoleReservePct(candidate.ProfileID, eval.modelScope, s.callerMembership)
		}
		// Smooth reserve taper: `u_w = h_w / f_w`, so scaling by the
		// effective headroom over the raw headroom keeps the same pace
		// fraction while the quadratic weight collapses as unreserved
		// surplus shrinks.
		effHW := schedulerMax(eval.remainingPct-ReserveFloorPct-crossRoleReserve, 0.0) / 100.0
		evUW := eval.uW
		if crossRoleReserve > 0.0 {
			if eval.hW > 0.0 {
				evUW = eval.uW * (effHW / eval.hW)
			} else {
				evUW = 0.0
			}
		}
		switch eval.kind {
		case WindowKindLong:
			value := evUW
			if uLong != nil {
				value = schedulerMin(*uLong, evUW)
			}
			uLong = &value
		case WindowKindShort5h:
			value := eval.uW
			if u5h != nil {
				value = schedulerMin(*u5h, eval.uW)
			}
			u5h = &value
		}
		telemetry := ctx.Telemetry.WindowTelemetry(candidate.ProfileID, candidate.CacheIdentity, eval.kind, eval.modelScope)
		v60m := 0.0
		var secondToLast *int64
		var ratio *float64
		if telemetry != nil && !eval.resetElapsed {
			v60m = telemetry.Trailing60mPctPerHour
		}
		if telemetry != nil {
			secondToLast = telemetry.SecondToLastCleanTs
			ratio = telemetry.FiveHourToWeeklyRatio
		}
		burn := func(usd float64) float64 {
			return MeanBurnForWindowPct(usd, eval.kind, pricing.weeklyBudget, pricing.budgetPrice(), pricing.planPrice, ratio)
		}
		// Placements are recorded per profile, but one physical account's
		// members share a single allowance: a draw on a peer profile spends
		// the same pool and must be charged to it here. A placement only
		// spends a scoped window when its recorded model belongs to that
		// window's scope; without a model it stays conservatively charged.
		reserved := 0.0
		for _, member := range ctx.Telemetry.weeklyReservePlan().PoolMemberProfiles(candidate.ProfileID, eval.modelScope) {
			for _, placement := range ctx.Telemetry.QualifyingPlacements(member, secondToLast, eval.cycleStart, ctx.NowSeconds) {
				if eval.modelScope != nil && placement.Model != nil && !core.ModelMatchesScope(*placement.Model, *eval.modelScope) {
					continue
				}
				reserved += burn(s.placementCost(placement))
			}
		}
		remainingAfterPending := schedulerMax(eval.remainingPct-reserved, 0.0)
		anyRem := remainingAfterPending
		if applyingAnyRem != nil {
			anyRem = schedulerMin(*applyingAnyRem, remainingAfterPending)
		}
		applyingAnyRem = &anyRem
		if isLong {
			longRem := remainingAfterPending
			if applyingLongRem != nil {
				longRem = schedulerMin(*applyingLongRem, remainingAfterPending)
			}
			applyingLongRem = &longRem
		}
		newBurn := burn(s.estimateUsd)
		remEff := eval.remainingPct - ReserveFloorPct - reserved - newBurn
		required := 0.0
		var runwayMargin *float64
		if eval.tLeftHours > 0 {
			required = v60m * schedulerMin(catStats.RunwayDurationHours, eval.tLeftHours)
			margin := remEff - required
			runwayMargin = &margin
			if margin < 0 {
				failure := bindingWindowFailure{kind: eval.kind, remainingPct: eval.remainingPct, marginPct: margin}
				switch eval.kind {
				case WindowKindShort5h:
					fiveHourSafe = false
					recordBindingFailure(&failingTier3, failure)
				case WindowKindLong:
					unreservedWeeklySafe = false
					recordBindingFailure(&failingTier4, failure)
				}
			}
		}
		if isLong {
			effAboveReserve := eval.remainingPct-ReserveFloorPct-crossRoleReserve > 0.0
			margin := remEff - crossRoleReserve - required
			if crossRoleReserve > 0.0 && (!effAboveReserve || margin < 0.0) {
				crossRoleReserveFailed = true
				recordBindingFailure(&failingTier4, bindingWindowFailure{kind: eval.kind, remainingPct: eval.remainingPct, marginPct: margin})
			}
		}
		if eval.hW <= 0 {
			allAboveReserve = false
			reserveMargin := eval.remainingPct - ReserveFloorPct
			if runwayMargin != nil {
				reserveMargin = schedulerMin(*runwayMargin, reserveMargin)
			}
			recordBindingFailure(&failingTier4, bindingWindowFailure{kind: eval.kind, remainingPct: eval.remainingPct, marginPct: reserveMargin})
		}
	}

	var weight float64
	switch {
	case uLong != nil && u5h != nil:
		weight = baseCapacity * math.Pow(*uLong, PaceExponentAlpha) * schedulerMin(*u5h, 1.0)
	case uLong != nil:
		weight = baseCapacity * math.Pow(*uLong, PaceExponentAlpha)
	case u5h != nil:
		weight = baseCapacity * math.Pow(*u5h, PaceExponentAlpha)
	default:
		weight = baseCapacity
	}
	weight = schedulerMax(weight, schedulerMinPositive)

	// A pool is a cross-role spill only when the reserve is what demoted
	// it: it must sit above the floor and pass its own weekly runway
	// unaided.
	weeklySafe := unreservedWeeklySafe && !crossRoleReserveFailed
	crossRoleReserved := allAboveReserve && unreservedWeeklySafe && crossRoleReserveFailed
	// Tier 2 (unified paid) intentionally precedes tier 3/4 single-task
	// runway-unsafe and 1%-floor subscriptions so bursts spill before
	// stranding turns. A pool whose only failure is the cross-role reserve
	// is demoted below Paid (Tier 4) so flexible roles route to unreserved
	// subscriptions and paid API first.
	applyingRem := applyingLongRem
	if applyingRem == nil {
		applyingRem = applyingAnyRem
	}
	switch {
	case !allAboveReserve || !weeklySafe:
		return 4, weight, failingTier4, crossRoleReserved, applyingRem
	case fiveHourSafe:
		return 0, weight, nil, crossRoleReserved, applyingRem
	}
	return 3, weight, failingTier3, crossRoleReserved, applyingRem
}

// schedulerCompareOptional orders optional strings as Rust's Option does:
// None first.
func schedulerCompareOptional(left, right *string) int {
	switch {
	case left == nil && right == nil:
		return 0
	case left == nil:
		return -1
	case right == nil:
		return 1
	}
	return strings.Compare(*left, *right)
}
