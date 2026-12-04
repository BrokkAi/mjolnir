// Port of mj-accounts/src/weekly_reserve.rs.

// Cross-role weekly quota reservation: the Milestone 1 measurement
// foundation. This module calibrates empirical weekly subscription budgets
// from measured `quota_history` consumption paired with priced
// `session_turn_usage` API-USD, computes uncensored hourly group demand rates
// from the rolling bucket cache, and defines the core plan types the
// Milestone 2 reserve solver fills in.

package accounts

import (
	"cmp"
	"math"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// PoolIdentity is a unique physical weekly subscription allowance: one real
// provider account plus an optional model-scoped window (such as
// Antigravity's scoped weekly buckets). It is comparable so it can key a Go
// map; ModelScope with HasModelScope false is Rust's `None`.
type PoolIdentity struct {
	// AccountKey is the hashed provider account id, or a coalesced
	// reset/reading key, else the profile id when the account cannot be
	// identified.
	AccountKey    string
	ModelScope    string
	HasModelScope bool
}

// NewPoolIdentity builds an identity from an optional model scope.
func NewPoolIdentity(accountKey string, modelScope *string) PoolIdentity {
	identity := PoolIdentity{AccountKey: accountKey}
	if modelScope != nil {
		identity.ModelScope, identity.HasModelScope = *modelScope, true
	}
	return identity
}

// Scope is the identity's model scope, nil when it has none.
func (p PoolIdentity) Scope() *string {
	if !p.HasModelScope {
		return nil
	}
	scope := p.ModelScope
	return &scope
}

// Compare orders identities as Rust's derived Ord does (a missing scope
// first).
func (p PoolIdentity) Compare(other PoolIdentity) int {
	return cmp.Or(
		cmp.Compare(p.AccountKey, other.AccountKey),
		telemetryCompareBool(p.HasModelScope, other.HasModelScope),
		cmp.Compare(p.ModelScope, other.ModelScope),
	)
}

// ProtectedGroupKey is the exact sorted set of pools a protected role (or
// merged group of protected roles) is eligible to draw from: Rust's
// BTreeSet<PoolIdentity>, kept sorted and free of duplicates.
type ProtectedGroupKey []PoolIdentity

// NewProtectedGroupKey is the sorted, deduplicated set of pools.
func NewProtectedGroupKey(pools ...PoolIdentity) ProtectedGroupKey {
	key := slices.Clone(pools)
	slices.SortFunc(key, PoolIdentity.Compare)
	return slices.Compact(key)
}

// Compare orders keys as Rust's BTreeSet Ord does: element by element, a
// prefix first.
func (k ProtectedGroupKey) Compare(other ProtectedGroupKey) int {
	return slices.CompareFunc(k, other, PoolIdentity.Compare)
}

// Contains reports whether pool is in the set.
func (k ProtectedGroupKey) Contains(pool PoolIdentity) bool {
	_, found := slices.BinarySearchFunc(k, pool, PoolIdentity.Compare)
	return found
}

// GroupMap is Rust's BTreeMap<ProtectedGroupKey, V>: its entries sorted by
// key. Go maps cannot key on a set.
type GroupMap[V any] []GroupEntry[V]

// GroupEntry is one entry of a GroupMap.
type GroupEntry[V any] struct {
	Key   ProtectedGroupKey
	Value V
}

func (m GroupMap[V]) search(key ProtectedGroupKey) (int, bool) {
	return slices.BinarySearchFunc(m, key, func(entry GroupEntry[V], target ProtectedGroupKey) int {
		return entry.Key.Compare(target)
	})
}

// Get is the value stored under key.
func (m GroupMap[V]) Get(key ProtectedGroupKey) (V, bool) {
	if index, found := m.search(key); found {
		return m[index].Value, true
	}
	var zero V
	return zero, false
}

// Insert stores value under key, replacing any earlier value.
func (m *GroupMap[V]) Insert(key ProtectedGroupKey, value V) {
	index, found := m.search(key)
	if found {
		(*m)[index].Value = value
		return
	}
	*m = slices.Insert(*m, index, GroupEntry[V]{Key: key, Value: value})
}

// Entry is the value stored under key, inserted as the zero value when
// absent (Rust's entry(..).or_default()).
func (m *GroupMap[V]) Entry(key ProtectedGroupKey) *V {
	index, found := m.search(key)
	if !found {
		var zero V
		*m = slices.Insert(*m, index, GroupEntry[V]{Key: key, Value: zero})
	}
	return &(*m)[index].Value
}

// RoleReserveMembership is whether a role has a paid fallback (flexible,
// steered away from reserved quota) or is subscription-only (protected,
// drawing against its own reserved share). Decided once at telemetry
// refresh, never from a draw's surviving candidates. The zero value is
// Flexible.
type RoleReserveMembership struct {
	// Protected is false for Rust's `Flexible`.
	Protected bool
	Group     ProtectedGroupKey
}

// RoleReserveFlexible is Rust's RoleReserveMembership::Flexible.
var RoleReserveFlexible = RoleReserveMembership{}

// RoleReserveProtected is Rust's RoleReserveMembership::Protected(group).
func RoleReserveProtected(group ProtectedGroupKey) RoleReserveMembership {
	return RoleReserveMembership{Protected: true, Group: group}
}

// Equal is Rust's derived PartialEq.
func (m RoleReserveMembership) Equal(other RoleReserveMembership) bool {
	return m.Protected == other.Protected && m.Group.Compare(other.Group) == 0
}

// PoolReserveAllocation is the quota reserved on one pool, in weekly
// percentage points, split by the protected group it was reserved for.
type PoolReserveAllocation struct {
	TotalReservedPct float64
	ByGroupPct       GroupMap[float64]
}

// ReserveSolveStatusKind names the variant of a ReserveSolveStatus.
type ReserveSolveStatusKind int

const (
	ReserveSolveSkippedNoProtectedDemand ReserveSolveStatusKind = iota
	ReserveSolveSolved
	ReserveSolveFailed
)

// ReserveSolveStatus is what the last reserve solve did. Pivots and
// SolveMicros belong to Solved, Reason to Failed. The zero value is
// SkippedNoProtectedDemand.
type ReserveSolveStatus struct {
	Kind        ReserveSolveStatusKind
	Pivots      int
	SolveMicros uint64
	Reason      string
}

// ProfilePoolKey is Rust's `(profile_id, model_scope)` key; ModelScope with
// HasModelScope false is `None`.
type ProfilePoolKey struct {
	ProfileID     string
	ModelScope    string
	HasModelScope bool
}

// NewProfilePoolKey builds a key from an optional model scope.
func NewProfilePoolKey(profileID string, modelScope *string) ProfilePoolKey {
	key := ProfilePoolKey{ProfileID: profileID}
	if modelScope != nil {
		key.ModelScope, key.HasModelScope = *modelScope, true
	}
	return key
}

// EmpiricalBudgetKey is Rust's `(provider_name, monthly_price_usd)` key;
// MonthlyPriceUsd with HasMonthlyPrice false is `None`.
type EmpiricalBudgetKey struct {
	ProviderName    string
	MonthlyPriceUsd uint32
	HasMonthlyPrice bool
}

// NewEmpiricalBudgetKey builds a key from an optional plan price.
func NewEmpiricalBudgetKey(providerName string, monthlyPriceUsd *uint32) EmpiricalBudgetKey {
	key := EmpiricalBudgetKey{ProviderName: providerName}
	if monthlyPriceUsd != nil {
		key.MonthlyPriceUsd, key.HasMonthlyPrice = *monthlyPriceUsd, true
	}
	return key
}

// ConnectedShortfall is one connected set of protected groups and the
// API-USD of demand they cannot serve together.
type ConnectedShortfall struct {
	Groups []ProtectedGroupKey
	Usd    float64
}

// CrossRoleReservePlan is the refresh-time cross-role reserve plan the draw
// path consults. Produced outside the telemetry write lock and swapped in
// atomically.
type CrossRoleReservePlan struct {
	ComputedAtEpochSeconds int64
	SafetyFactorK          float64
	Status                 ReserveSolveStatus
	ProfileToPool          map[ProfilePoolKey]PoolIdentity
	RoleMembership         map[string]RoleReserveMembership
	ReviewerLegMembership  map[string]RoleReserveMembership
	Pools                  map[PoolIdentity]PoolReserveAllocation
	EmpiricalBudgets       map[EmpiricalBudgetKey]float64
	ConnectedShortfallsUsd []ConnectedShortfall
}

// ReserveAgainst is the reserve a draw must leave untouched on pool. A
// flexible caller respects every group's reserve; a protected caller may
// draw against its own group's share but respects every other group's.
func (p *CrossRoleReservePlan) ReserveAgainst(pool PoolIdentity, caller RoleReserveMembership) float64 {
	allocation, ok := p.Pools[pool]
	if !ok {
		return 0.0
	}
	if !caller.Protected {
		return allocation.TotalReservedPct
	}
	own, _ := allocation.ByGroupPct.Get(caller.Group)
	return schedulerMax(allocation.TotalReservedPct-own, 0.0)
}

// reserveFinite is Rust's f64::is_finite.
func reserveFinite(value float64) bool {
	return !math.IsInf(value, 0) && !math.IsNaN(value)
}

// EmpiricalBudgetInput is one physical account's measured weekly
// consumption over the 7-day coverage window, paired with the API-USD its
// completed turns price to.
type EmpiricalBudgetInput struct {
	ProviderName    string
	MonthlyPriceUsd *uint32
	// ConsumedPct is the weekly percentage points consumed over the
	// covered window.
	ConsumedPct   float64
	PricedUsd     float64
	PricedTurns   uint64
	UnpricedTurns uint64
}

// EmpiricalBudgetCalibration is the pooled empirical weekly budget of one
// `(provider, plan_price)` group: the API-USD one account buys with 100% of
// its weekly allowance.
type EmpiricalBudgetCalibration struct {
	Accounts                 int
	ConsumedPct              float64
	PricedUsd                float64
	AdjustedUsd              float64
	PricedTurnCoverage       float64
	EmpiricalWeeklyBudgetUsd float64
}

// EmpiricalMinConsumedPct: below this many pooled weekly percentage points
// the consumption-to-USD ratio is too noisy to calibrate from, and the group
// falls back to the static `power_ranking` weekly budget.
const EmpiricalMinConsumedPct = 20.0

// CalibrateEmpiricalWeeklyBudgets pools every physical account's measured
// weekly consumption and priced API-USD across accounts sharing
// `(provider_name, monthly_price_usd)`. A group calibrates only with at
// least 20 pooled percentage points consumed, positive priced USD, and at
// least 90% priced turns (scaled to all turns); otherwise it is omitted so
// callers fall back to the `power_ranking` weekly budget.
func CalibrateEmpiricalWeeklyBudgets(inputs []EmpiricalBudgetInput) map[EmpiricalBudgetKey]EmpiricalBudgetCalibration {
	type pool struct {
		accounts      int
		consumedPct   float64
		pricedUsd     float64
		pricedTurns   uint64
		unpricedTurns uint64
	}
	pools := map[EmpiricalBudgetKey]*pool{}
	for _, input := range inputs {
		key := NewEmpiricalBudgetKey(input.ProviderName, input.MonthlyPriceUsd)
		entry, ok := pools[key]
		if !ok {
			entry = &pool{}
			pools[key] = entry
		}
		entry.accounts++
		entry.consumedPct += input.ConsumedPct
		entry.pricedUsd += input.PricedUsd
		entry.pricedTurns += input.PricedTurns
		entry.unpricedTurns += input.UnpricedTurns
	}
	calibrations := map[EmpiricalBudgetKey]EmpiricalBudgetCalibration{}
	for key, entry := range pools {
		totalTurns := core.SaturatingAddUint64(entry.pricedTurns, entry.unpricedTurns)
		covered := core.SaturatingMulUint64(entry.pricedTurns, 10) >= core.SaturatingMulUint64(totalTurns, 9)
		if entry.consumedPct < EmpiricalMinConsumedPct || entry.pricedUsd <= 0.0 || entry.pricedTurns == 0 || !covered {
			continue
		}
		adjustedUsd := entry.pricedUsd * (float64(totalTurns) / float64(entry.pricedTurns))
		budget := adjustedUsd / (entry.consumedPct / 100.0)
		if !(reserveFinite(budget) && budget > 0.0) {
			continue
		}
		calibrations[key] = EmpiricalBudgetCalibration{
			Accounts:                 entry.accounts,
			ConsumedPct:              entry.consumedPct,
			PricedUsd:                entry.pricedUsd,
			AdjustedUsd:              adjustedUsd,
			PricedTurnCoverage:       float64(entry.pricedTurns) / float64(max(totalTurns, 1)),
			EmpiricalWeeklyBudgetUsd: budget,
		}
	}
	return calibrations
}

// UncensoredMinHours24h: fewer uncensored hours than this makes a window's
// censored-hour exclusion unreliable, so the rate falls back to the full
// window.
const UncensoredMinHours24h = 6

// UncensoredMinHours7d is UncensoredMinHours24h for the 7-day window, which
// needs a fuller day.
const UncensoredMinHours7d = 24

// GroupDemandRates is a protected group's measured hourly demand in API-USD
// over the trailing 24 hours and 7 days, excluding censored hours (in which
// every pool of the group sat at 0% remaining, so observed demand reflects
// starvation rather than the true arrival rate).
type GroupDemandRates struct {
	Rate24h            float64
	Rate7d             float64
	UncensoredHours24h int
	UncensoredHours7d  int
	// CensoredFallback24h: the window had too few uncensored hours, so the
	// rate uses the full window, censored hours included.
	CensoredFallback24h bool
	CensoredFallback7d  bool
}

// coverageAdjustedUsd prices a window's turns: at or above 90% priced-turn
// coverage the priced sample scales to all turns; below it unpriced turns
// price at the category fallback mean instead of counting as zero.
func coverageAdjustedUsd(pricedUsd float64, pricedTurns, unpricedTurns uint64, fallbackMeanTurnUsd float64) float64 {
	totalTurns := core.SaturatingAddUint64(pricedTurns, unpricedTurns)
	if totalTurns == 0 {
		return 0.0
	}
	if core.SaturatingMulUint64(pricedTurns, 10) >= core.SaturatingMulUint64(totalTurns, 9) {
		return pricedUsd * (float64(totalTurns) / float64(pricedTurns))
	}
	return pricedUsd + fallbackMeanTurnUsd*float64(unpricedTurns)
}

// ComputeUncensoredGroupRates computes a protected group's uncensored hourly
// demand rates from its hourly buckets. censoredHours holds the clock-hour
// starts in which all of the group's pools were at 0% remaining; those
// hours are excluded from both the demand sum and the hour denominator,
// unless that leaves too few hours (6 for 24h, 24 for 7d), in which case
// the full window is used.
func ComputeUncensoredGroupRates(buckets []store.HourlyRoleDemandBucket, censoredHours map[int64]bool, nowMs int64, fallbackMeanTurnUsd float64) GroupDemandRates {
	currentHour := core.HourStartMs(nowMs)
	rate := func(windowHours int64, minUncensored int) (float64, int, bool) {
		windowStart := currentHour - (windowHours-1)*core.HourMs
		uncensored := 0
		for n := int64(0); n < windowHours; n++ {
			if !censoredHours[windowStart+n*core.HourMs] {
				uncensored++
			}
		}
		fallback := uncensored < minUncensored
		pricedUsd := 0.0
		var pricedTurns, unpricedTurns uint64
		for _, bucket := range buckets {
			if bucket.HourStartMs < windowStart || bucket.HourStartMs > currentHour {
				continue
			}
			if !fallback && censoredHours[bucket.HourStartMs] {
				continue
			}
			pricedUsd += bucket.PricedUsd
			pricedTurns += bucket.PricedTurns
			unpricedTurns += bucket.UnpricedTurns
		}
		usd := coverageAdjustedUsd(pricedUsd, pricedTurns, unpricedTurns, fallbackMeanTurnUsd)
		hours := uncensored
		if fallback {
			hours = int(windowHours)
		}
		return usd / float64(hours), uncensored, fallback
	}
	rates := GroupDemandRates{}
	rates.Rate24h, rates.UncensoredHours24h, rates.CensoredFallback24h = rate(24, UncensoredMinHours24h)
	rates.Rate7d, rates.UncensoredHours7d, rates.CensoredFallback7d = rate(168, UncensoredMinHours7d)
	return rates
}
