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
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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
	return m.Compare(other) == 0
}

// Compare orders memberships as Rust's derived Ord does: Flexible first,
// then protected groups by their pool sets.
func (m RoleReserveMembership) Compare(other RoleReserveMembership) int {
	return cmp.Or(telemetryCompareBool(m.Protected, other.Protected), m.Group.Compare(other.Group))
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

// ReviewerLegKey identifies the configured reviewer leg requested for a draw.
// An empty Harness is an unqualified legacy choice; an empty Model is a
// wildcard used only by historical demand attribution.
type ReviewerLegKey struct {
	Harness   core.HarnessKind
	Model     string
	Effort    string
	HasEffort bool
}

func NewReviewerLegKey(choice *core.SubagentChoice) ReviewerLegKey {
	key := ReviewerLegKey{Model: strings.TrimSpace(choice.Model)}
	if choice.Harness != nil {
		key.Harness = *choice.Harness
	}
	if choice.Effort != nil {
		if effort := strings.ToLower(strings.TrimSpace(*choice.Effort)); effort != "" {
			key.Effort, key.HasEffort = effort, true
		}
	}
	return key
}

func newReserveReviewerLegKey(choice *ReserveRoleChoice) ReviewerLegKey {
	return NewReviewerLegKey(&core.SubagentChoice{Harness: choice.Harness, Model: choice.Model, Effort: choice.Effort})
}

func (k ReviewerLegKey) Compare(other ReviewerLegKey) int {
	return cmp.Or(
		cmp.Compare(k.Harness, other.Harness),
		cmp.Compare(k.Model, other.Model),
		telemetryCompareBool(k.HasEffort, other.HasEffort),
		cmp.Compare(k.Effort, other.Effort),
	)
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
	ReviewerLegMembership  map[ReviewerLegKey]RoleReserveMembership
	// PinnedSessionMembership is the synthetic membership of each active
	// pinned session, keyed by session id. A draw for that session uses it
	// before its role's entry so a Move onto a peer stays inside the
	// session's own pinned reserve.
	PinnedSessionMembership map[string]RoleReserveMembership
	Pools                   map[PoolIdentity]PoolReserveAllocation
	EmpiricalBudgets        map[EmpiricalBudgetKey]float64
	ConnectedShortfallsUsd  []ConnectedShortfall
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

// PoolIdentityForProfile is the physical pool one profile's `(profile_id,
// model_scope)` window belongs to, as resolved at refresh. False means the
// profile has no mapped weekly pool and carries no reserve.
func (p *CrossRoleReservePlan) PoolIdentityForProfile(profileID string, modelScope *string) (PoolIdentity, bool) {
	identity, ok := p.ProfileToPool[NewProfilePoolKey(profileID, modelScope)]
	return identity, ok
}

// PoolMemberProfiles is every profile whose window belongs to the same
// physical pool as profileID, sorted and deduplicated. A profile with no
// mapped pool stands alone, so callers can always sum its placements.
func (p *CrossRoleReservePlan) PoolMemberProfiles(profileID string, modelScope *string) []string {
	pool, ok := p.ProfileToPool[NewProfilePoolKey(profileID, modelScope)]
	if !ok {
		return []string{profileID}
	}
	var members []string
	for key, memberPool := range p.ProfileToPool {
		if memberPool == pool {
			members = append(members, key.ProfileID)
		}
	}
	slices.Sort(members)
	return slices.Compact(members)
}

// HorizonHours is the rolling reservation horizon: one weekly allowance
// cycle.
const HorizonHours = 168.0

// DefaultSafetyFactorK is the safety multiplier on measured protected
// demand, locked from the Milestone 1 stationary multi-day P80–P85
// actual-over-forecast measurement. Applied per group as `k_eff(G)` (see
// BuildCrossRoleReservePlan).
const DefaultSafetyFactorK = 1.50

// CoalesceResetToleranceSeconds: two same-harness weekly readings whose
// reset epochs differ by at most this many seconds (provider jitter) and
// whose remaining percentages agree are treated as one physical account
// when no stable account id is exposed.
const CoalesceResetToleranceSeconds int64 = 120

// CoalesceRemainingTolerancePct is CoalesceResetToleranceSeconds' agreement
// on remaining percentage, in percentage points.
const CoalesceRemainingTolerancePct = 0.5

// MaxSimplexPivots is the hard bound on total simplex pivots across both
// stages of one solve, set from measurement rather than guesswork. Measured
// on 2026-11-28 by this module's benchmarks
// (`seventeen_pool_real_topology_benchmark` and
// `randomized_stress_benchmark`): the real 17-pool production topology
// solves in 120 pivots, and the worst of 1,000 deterministic randomized
// instances (5–17 pools, 1–5 overlapping groups) takes 707 pivots. The cap
// carries ~28x headroom over that observed maximum; cycling is already
// impossible once the Bland fallback engages.
const MaxSimplexPivots = 20_000

// degenerateBlandThreshold: after this many consecutive degenerate pivots
// the entering-variable rule switches from Dantzig's most-negative reduced
// cost to Bland's smallest index, which cannot cycle.
const degenerateBlandThreshold = 16

// ReserveRoleChoice is a configured model choice for one role. Harness is
// nil when the choice may run on any harness that offers the model, so
// every eligible pool participates in classification and paid-fallback
// checks. Effort is the configured effort a profile must be known to serve,
// when one is set.
type ReserveRoleChoice struct {
	Harness *core.HarnessKind
	Model   string
	Effort  *string
}

// ReserveRoleInput is one configured role and its ordered choices.
// `reviewer` carries one choice per configured reviewer leg.
type ReserveRoleInput struct {
	Role    string
	Choices []ReserveRoleChoice
}

// ReserveProfileInput is one enabled profile with its advertised models and
// latest quota report, as far as reserve planning reads it.
type ReserveProfileInput struct {
	ProfileID         string
	Harness           core.HarnessKind
	Home              string
	MayConsumeCredits bool
	// Models is the advertised model choices from profile discovery,
	// preserving launch values and display names so aliases resolve through
	// model_catalog.
	Models []core.SessionConfigChoice
	// ModelEfforts is the known effort values keyed by launch value. An
	// absent value means the profile's efforts for that model are unknown;
	// an empty slice means a completed discovery found none.
	ModelEfforts map[string][]string
	// Report is the latest quota report, when the daemon has one.
	Report *wiretypes.ProfileQuota
}

// PhysicalPool is one physical subscription account's weekly allowance as
// the LP sees it: merged across every configured profile that shares the
// login.
type PhysicalPool struct {
	Identity PoolIdentity
	// MemberProfiles is the configured profiles sharing this account,
	// sorted.
	MemberProfiles []string
	Harness        core.HarnessKind
	// Models is the union of the member profiles' advertised choices,
	// deduplicated by `(value, name)`.
	Models          []core.SessionConfigChoice
	MonthlyPriceUsd *uint32
	// ResetHours is the hours until the weekly reset, cycle-aligned into
	// `(0, 168]`.
	ResetHours float64
	// HasKnownFutureReset: the reset time came from a real provider reading
	// (so the post-reset refill is credited), as opposed to an undated
	// window.
	HasKnownFutureReset bool
	// RemainingPct is the remaining percentage of the current cycle, with
	// elapsed resets accounted as a fresh 100%.
	RemainingPct float64
}

// PhysicalPoolResolution is the physical-pool view of the configured
// profiles: one pool per real account, plus the `(profile_id, model_scope)
// -> PoolIdentity` map the draw path and demand attribution share.
type PhysicalPoolResolution struct {
	Pools         []PhysicalPool
	ProfileToPool map[ProfilePoolKey]PoolIdentity
}

// reserveWindowRemainingPct is a window's remaining percentage from either
// representation the provider reports.
func reserveWindowRemainingPct(window *wiretypes.QuotaWindow) (float64, bool) {
	if window.Used != nil && window.Limit != nil && *window.Limit > 0 {
		remaining := core.SaturatingSubInt64(*window.Limit, *window.Used)
		return schedulerClamp(float64(100.0*float64(remaining))/float64(*window.Limit), 0.0, 100.0), true
	}
	if window.RemainingPercent != nil {
		return float64(*window.RemainingPercent), true
	}
	return 0, false
}

// poolReading is one profile's weekly reading before physical-account
// merging.
type poolReading struct {
	profileID    string
	modelScope   *string
	harness      core.HarnessKind
	identityHash *string
	// remainingPct is the cycle-aligned remaining percentage: a window whose
	// reset already passed reads as a fresh 100%, exactly as
	// profile_scheduler's `evaluate_applying_windows` treats elapsed resets.
	// Coalescing compares this value, since profiles sharing a login reset
	// together.
	remainingPct        float64
	resetsAt            *int64
	resetHours          float64
	hasKnownFutureReset bool
	monthlyPriceUsd     *uint32
	models              []core.SessionConfigChoice
}

// reserveFind is the union-find root of x, halving the path as it goes.
func reserveFind(parent []int, x int) int {
	for parent[x] != x {
		parent[x] = parent[parent[x]]
		x = parent[x]
	}
	return x
}

// ResolvePhysicalPools maps every enabled subscription profile's
// `(profile_id, model_scope)` with a known `WindowKind::Long` weekly reading
// to a physical pool. Profiles sharing a provider login (via
// `account_identity_hash`, or the same-harness reset/reading coalescing
// fallback when the harness exposes no stable id) collapse into ONE pool so
// capacity and refills are never double-counted. Windows with unknown
// remaining supply are excluded from the returned pools (they contribute no
// LP capacity) but still map to an identity so the draw path resolves them
// consistently.
func ResolvePhysicalPools(profiles []ReserveProfileInput, nowSeconds int64) PhysicalPoolResolution {
	type unknownWindow struct {
		profileID    string
		modelScope   *string
		identityHash *string
	}
	var readings []poolReading
	var unknown []unknownWindow
	seen := map[ProfilePoolKey]bool{}
	for _, profile := range profiles {
		report := profile.Report
		if report == nil || report.BillingClass() != wiretypes.QuotaBillingSubscription {
			continue
		}
		identity := QuotaAccountIdentity(&core.HarnessProfile{Kind: profile.Harness, Home: profile.Home}, report)
		for index := range report.Windows {
			window := &report.Windows[index]
			if WindowKindFromWindow(window) != WindowKindLong || !window.IsWeeklyOrLonger() {
				continue
			}
			key := NewProfilePoolKey(profile.ProfileID, window.ModelScope)
			if seen[key] {
				continue
			}
			seen[key] = true
			remainingPct, ok := reserveWindowRemainingPct(window)
			if !ok {
				unknown = append(unknown, unknownWindow{profile.ProfileID, window.ModelScope, identity})
				continue
			}
			reset := window.ResetsAtEpochSeconds
			var resetHours float64
			var hasKnownFutureReset bool
			switch {
			case reset != nil && *reset > nowSeconds:
				hours := float64(*reset-nowSeconds) / 3600.0
				resetHours, hasKnownFutureReset = schedulerClamp(hours, 0.0, HorizonHours), true
			case reset != nil:
				// Elapsed reset: cycle-align into `(0, 168]` exactly like
				// profile_scheduler's elapsed-reset branch. A window stale
				// past one full duration keeps the full horizon as its time
				// left; the scheduler never extrapolates further unobserved
				// resets, and neither does the reserve.
				duration := int64(604_800)
				if window.DurationSeconds != nil && *window.DurationSeconds > 0 {
					duration = *window.DurationSeconds
				}
				nextReset := core.SaturatingAddInt64(*reset, duration)
				hours := HorizonHours
				if nowSeconds < nextReset {
					hours = float64(nextReset-nowSeconds) / 3600.0
				}
				resetHours, hasKnownFutureReset, remainingPct = schedulerClamp(hours, 0.0, HorizonHours), true, 100.0
			default:
				resetHours, hasKnownFutureReset = HorizonHours, false
			}
			readings = append(readings, poolReading{
				profileID:           profile.ProfileID,
				modelScope:          window.ModelScope,
				harness:             profile.Harness,
				identityHash:        identity,
				remainingPct:        remainingPct,
				resetsAt:            reset,
				resetHours:          resetHours,
				hasKnownFutureReset: hasKnownFutureReset,
				monthlyPriceUsd:     report.MonthlyPriceUsd,
				models:              slices.Clone(profile.Models),
			})
		}
	}

	// Fallback coalescing: union-find over readings without a stable account
	// id, linking same-harness, same-scope readings whose resets agree within
	// the provider jitter tolerance and whose remaining percentages match.
	n := len(readings)
	parent := make([]int, n)
	for index := range parent {
		parent[index] = index
	}
	for a := 0; a < n; a++ {
		if readings[a].identityHash != nil {
			continue
		}
		for b := a + 1; b < n; b++ {
			if readings[b].identityHash != nil {
				continue
			}
			ra, rb := &readings[a], &readings[b]
			agree := ra.harness == rb.harness &&
				reserveOptionalEqual(ra.modelScope, rb.modelScope) &&
				ra.resetsAt != nil && rb.resetsAt != nil &&
				reserveAbsInt64(*ra.resetsAt-*rb.resetsAt) <= CoalesceResetToleranceSeconds &&
				math.Abs(ra.remainingPct-rb.remainingPct) <= CoalesceRemainingTolerancePct
			if agree {
				fa, fb := reserveFind(parent, a), reserveFind(parent, b)
				if fa != fb {
					parent[max(fa, fb)] = min(fa, fb)
				}
			}
		}
	}

	resolution := PhysicalPoolResolution{ProfileToPool: map[ProfilePoolKey]PoolIdentity{}}
	poolIndex := map[PoolIdentity]int{}
	// The canonical member of a coalesced class is its minimum profile id,
	// so the coalesced key is stable across refreshes.
	canonicalOfClass := map[int]string{}
	for index, reading := range readings {
		root := reserveFind(parent, index)
		entry, ok := canonicalOfClass[root]
		if !ok || reading.profileID < entry {
			canonicalOfClass[root] = reading.profileID
		}
	}
	for index, reading := range readings {
		var accountKey string
		if reading.identityHash != nil {
			accountKey = "acct:" + *reading.identityHash
		} else {
			root := reserveFind(parent, index)
			classSize := 0
			for other := 0; other < n; other++ {
				if reserveFind(parent, other) == root {
					classSize++
				}
			}
			if classSize > 1 {
				canonical, ok := canonicalOfClass[root]
				if !ok {
					canonical = reading.profileID
				}
				accountKey = "coalesced:" + core.HarnessKindDebug(reading.harness) + ":" + canonical
			} else {
				accountKey = "profile:" + reading.profileID
			}
		}
		identity := NewPoolIdentity(accountKey, reading.modelScope)
		resolution.ProfileToPool[NewProfilePoolKey(reading.profileID, reading.modelScope)] = identity
		slot, ok := poolIndex[identity]
		if !ok {
			resolution.Pools = append(resolution.Pools, PhysicalPool{
				Identity:            identity,
				Harness:             reading.harness,
				MonthlyPriceUsd:     reading.monthlyPriceUsd,
				ResetHours:          reading.resetHours,
				HasKnownFutureReset: reading.hasKnownFutureReset,
				RemainingPct:        reading.remainingPct,
			})
			slot = len(resolution.Pools) - 1
			poolIndex[identity] = slot
		}
		pool := &resolution.Pools[slot]
		pool.MemberProfiles = append(pool.MemberProfiles, reading.profileID)
		for _, model := range reading.models {
			if !slices.ContainsFunc(pool.Models, func(existing core.SessionConfigChoice) bool {
				return existing.Value == model.Value && existing.Name == model.Name
			}) {
				pool.Models = append(pool.Models, model)
			}
		}
		// The canonical (minimum) member profile's reading decides the
		// pool's capacity figures; members of one physical account report
		// the same allowance, so any member would do, but the minimum keeps
		// refreshes deterministic.
		if reading.profileID == slices.Min(pool.MemberProfiles) {
			pool.ResetHours = reading.resetHours
			pool.HasKnownFutureReset = reading.hasKnownFutureReset
			pool.RemainingPct = reading.remainingPct
			pool.MonthlyPriceUsd = reading.monthlyPriceUsd
		}
	}
	for index := range resolution.Pools {
		pool := &resolution.Pools[index]
		slices.Sort(pool.MemberProfiles)
		slices.SortStableFunc(pool.Models, func(a, b core.SessionConfigChoice) int {
			return cmp.Or(cmp.Compare(a.Value, b.Value), cmp.Compare(a.Name, b.Name))
		})
	}
	// Unknown-supply windows still resolve to an identity (the hashed
	// account when known, else the profile itself) without entering the LP
	// pools.
	for _, window := range unknown {
		accountKey := "profile:" + window.profileID
		if window.identityHash != nil {
			accountKey = "acct:" + *window.identityHash
		}
		key := NewProfilePoolKey(window.profileID, window.modelScope)
		if _, ok := resolution.ProfileToPool[key]; !ok {
			resolution.ProfileToPool[key] = NewPoolIdentity(accountKey, window.modelScope)
		}
	}
	return resolution
}

func reserveOptionalEqual[T comparable](left, right *T) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func reserveAbsInt64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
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
		adjustedUsd := float64(entry.pricedUsd * (float64(totalTurns) / float64(entry.pricedTurns)))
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
		return float64(pricedUsd * (float64(totalTurns) / float64(pricedTurns)))
	}
	return pricedUsd + float64(fallbackMeanTurnUsd*float64(unpricedTurns))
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

// ReserveLpPool is one LP pool: a physical account's weekly allowance with
// its refill.
type ReserveLpPool struct {
	Identity PoolIdentity
	// ResetHours is the hours until the weekly reset, clamped to
	// `[0, 168]`.
	ResetHours float64
	// CurrentCap is the current-cycle headroom in percentage points
	// (remaining minus the 1% floor, floored at zero).
	CurrentCap float64
	// NextCap is the post-reset prorated refill in percentage points.
	NextCap float64
	// PctPerUsd is the weekly percentage points one API-USD of demand burns
	// on this pool.
	PctPerUsd float64
}

// ReserveLpGroup is one LP group: a protected role (or merged roles) and
// the pools it may draw from.
type ReserveLpGroup struct {
	Key ProtectedGroupKey
	// PriorityWeight is 1.0 for single-provider groups, 0.95 for
	// multi-provider subscription-only groups (see the plan's Decision Log).
	PriorityWeight float64
	// PoolIndices are indices into the pools slice this group may draw
	// from.
	PoolIndices []int
}

// ReserveSolveOutcome is what a solve produced. On Failed the allocations
// are always empty: uncertified reserves are never published.
type ReserveSolveOutcome struct {
	Status                 ReserveSolveStatus
	Allocations            map[PoolIdentity]PoolReserveAllocation
	ConnectedShortfallsUsd []ConnectedShortfall
	// CertificateResiduals is the `(stage1, stage2)` maximum of the primal,
	// dual and duality-gap residuals, for diagnostics and tests; nil when
	// absent.
	CertificateResiduals *[2]float64
}

const lpEps = 1e-10

// certTolerance is the residual tolerance for the primal/dual/strong-duality
// certificate checked after both stages. Any solve missing it is discarded.
const certTolerance = 1e-7

// The LP below keeps Rust's floating-point operations in the same order.
// Each product is wrapped in float64() so the Go compiler never fuses a
// multiply and an add into one FMA, which Rust (LLVM) does not do either.

func reservePivot(tab [][]float64, basis []int, i, j int) {
	scale := tab[i][j]
	for k := range tab[i] {
		tab[i][k] /= scale
	}
	row := slices.Clone(tab[i])
	for k, r := range tab {
		if k == i {
			continue
		}
		q := r[j]
		if math.Abs(q) > 1e-15 {
			for c := 0; c < min(len(r), len(row)); c++ {
				r[c] -= float64(q * row[c])
			}
		}
	}
	basis[i] = j
}

// reserveOptimize runs the primal simplex method over a tableau whose last
// row holds reduced costs. Dantzig's most-negative reduced cost chooses the
// entering variable; after degenerateBlandThreshold consecutive degenerate
// pivots the rule switches to Bland's smallest index, which terminates
// without cycling. The leaving variable is always the smallest-basis-index
// row among ratio ties.
func reserveOptimize(tab [][]float64, basis []int, pivots *int) error {
	degenerateStreak := 0
	bland := false
	for {
		width := len(tab[0])
		objective := tab[len(tab)-1]
		entering := -1
		for j := 0; j < width-1; j++ {
			if !(objective[j] < -lpEps) {
				continue
			}
			if bland {
				entering = j
				break
			}
			// min_by keeps the first of equal minima.
			if entering < 0 || schedulerTotalCmp(objective[j], objective[entering]) < 0 {
				entering = j
			}
		}
		if entering < 0 {
			return nil
		}
		j := entering
		leaving := -1
		var bestTheta float64
		var bestBasis int
		for i := 0; i < len(tab)-1; i++ {
			row := tab[i]
			a := row[j]
			if a > lpEps {
				theta := row[width-1] / a
				replace := leaving < 0 ||
					theta < bestTheta-1e-12 ||
					(math.Abs(theta-bestTheta) <= 1e-12 && basis[i] < bestBasis)
				if replace {
					bestTheta, bestBasis, leaving = theta, basis[i], i
				}
			}
		}
		if leaving < 0 {
			return errors.New("simplex is unbounded")
		}
		theta := bestTheta
		reservePivot(tab, basis, leaving, j)
		*pivots++
		if *pivots >= MaxSimplexPivots {
			return fmt.Errorf("simplex exceeded %d pivots", MaxSimplexPivots)
		}
		if theta <= 1e-12 {
			degenerateStreak++
		} else {
			degenerateStreak = 0
		}
		if degenerateStreak >= degenerateBlandThreshold {
			bland = true
		}
	}
}

// reserveSetObjective writes the negated objective c into the tableau's
// last row, canonicalized against the current basis.
func reserveSetObjective(tab [][]float64, basis []int, c []float64) {
	objective := make([]float64, 0, len(c)+1)
	for _, v := range c {
		objective = append(objective, -v)
	}
	objective = append(objective, 0.0)
	for i, j := range basis {
		q := objective[j]
		if math.Abs(q) > 1e-15 {
			row := slices.Clone(tab[i])
			for k := 0; k < min(len(objective), len(row)); k++ {
				objective[k] -= float64(q * row[k])
			}
		}
	}
	tab[len(tab)-1] = objective
}

// reserveDot is Rust's `a.iter().zip(b).map(|(a, b)| a * b).sum()`.
func reserveDot(a, b []float64) float64 {
	sum := 0.0
	for k := 0; k < min(len(a), len(b)); k++ {
		sum += float64(a[k] * b[k])
	}
	return sum
}

// reserveColumnDot is Rust's `a.iter().zip(y).map(|(row, y)| row[j] * y)
// .sum()`.
func reserveColumnDot(a [][]float64, y []float64, j int) float64 {
	sum := 0.0
	for k := 0; k < min(len(a), len(y)); k++ {
		sum += float64(a[k][j] * y[k])
	}
	return sum
}

func reserveAllFinite(values []float64) bool {
	for _, value := range values {
		if !reserveFinite(value) {
			return false
		}
	}
	return true
}

// reserveResidual is the primal/dual/strong-duality residual of x and y
// against `max c.x, A.x <= b, x >= 0`, in Rust's order of operations.
func reserveResidual(a [][]float64, b, c, x, y []float64) float64 {
	residual := 0.0
	for _, v := range x {
		residual = schedulerMax(residual, -v)
	}
	for k := 0; k < min(len(a), len(b)); k++ {
		residual = schedulerMax(residual, reserveDot(a[k], x)-b[k])
	}
	for _, v := range y {
		residual = schedulerMax(residual, -v)
	}
	for j, cj := range c {
		residual = schedulerMax(residual, cj-reserveColumnDot(a, y, j))
	}
	primalObj := reserveDot(c, x)
	dualObj := reserveDot(b, y)
	return schedulerMax(residual, math.Abs(primalObj-dualObj))
}

// reserveCertificate is the primal/dual/strong-duality residuals of the
// current basis against the original `max c.x, A.x <= b, x >= 0`
// formulation. slackCols maps each constraint row to its slack column,
// whose reduced cost is the dual value.
func reserveCertificate(tab [][]float64, basis []int, a [][]float64, b, c []float64, n int, slackCols []int) ([]float64, float64, error) {
	width := len(tab[0])
	objective := tab[len(tab)-1]
	x := make([]float64, n)
	for i, j := range basis {
		if j < n {
			x[j] = tab[i][width-1]
		}
	}
	y := make([]float64, 0, len(slackCols))
	for _, col := range slackCols {
		y = append(y, objective[col])
	}
	residual := reserveResidual(a, b, c, x, y)
	if !reserveFinite(residual) || !reserveAllFinite(x) || !reserveAllFinite(y) {
		return nil, 0, errors.New("non-finite value in simplex certificate")
	}
	if residual >= certTolerance {
		return nil, 0, fmt.Errorf("simplex certificate residual %s", reserveLowerExp(residual))
	}
	return x, residual, nil
}

// reserveLowerExp is Rust's `{:e}` for f64: the shortest digits, no `+`
// and no padding in the exponent (`1e-7`, `1.5e0`).
func reserveLowerExp(value float64) string {
	switch {
	case math.IsNaN(value):
		return "NaN"
	case math.IsInf(value, 1):
		return "inf"
	case math.IsInf(value, -1):
		return "-inf"
	}
	text := strconv.FormatFloat(value, 'e', -1, 64)
	mantissa, exponent, _ := strings.Cut(text, "e")
	power, _ := strconv.Atoi(exponent)
	return mantissa + "e" + strconv.Itoa(power)
}

// ReserveDemand is a group's API-USD demand over one horizon interval:
// `demand(group, t_start, t_end)`.
type ReserveDemand func(group int, tStart, tEnd float64) float64

// SolveWeeklyReserveLp solves the certified two-stage
// volume-over-horizon-with-refills LP, ported from the reference prototype
// `.mj/agents/915d7fde717e2fae0af46e87ac627305/weekly_lp.py`.
//
// Stage 1 maximizes priority-weighted served demand subject to per-interval
// demand bounds and pre/post-reset pool capacities. Stage 2 warm-starts
// from the Stage 1 basis, preserves its optimum, and minimizes the maximum
// current-cycle pool utilization (with a 1e-4 sum-of-utilizations
// tie-breaker) so reserves spread evenly across peer accounts. Both stages
// are certified: primal feasibility, dual feasibility, and a strong-duality
// gap below 1e-7, or the solve fails and publishes nothing.
func SolveWeeklyReserveLp(pools []ReserveLpPool, groups []ReserveLpGroup, demand ReserveDemand) ReserveSolveOutcome {
	return solveWeeklyReserveLpInner(pools, groups, demand, false)
}

// solveWeeklyReserveLpInner takes Rust's `#[cfg(test)]` parameter
// sabotageCertificate, which only tests set, as an ordinary argument.
func solveWeeklyReserveLpInner(pools []ReserveLpPool, groups []ReserveLpGroup, demand ReserveDemand, sabotageCertificate bool) ReserveSolveOutcome {
	started := time.Now()
	pivots := 0
	allocations, shortfalls, residuals, err := solveLpStages(pools, groups, demand, &pivots, sabotageCertificate)
	if err != nil {
		reason := err.Error()
		slog.Warn("weekly cross-role reserve solve failed", "reason", reason)
		return ReserveSolveOutcome{Status: ReserveSolveStatus{Kind: ReserveSolveFailed, Reason: reason}}
	}
	return ReserveSolveOutcome{
		Status: ReserveSolveStatus{
			Kind:        ReserveSolveSolved,
			Pivots:      pivots,
			SolveMicros: uint64(time.Since(started).Microseconds()),
		},
		Allocations:            allocations,
		ConnectedShortfallsUsd: shortfalls,
		CertificateResiduals:   &residuals,
	}
}

// componentDemand is the total demand of a connected set of groups over
// every interval, summed per group first as Rust does.
func componentDemand(component []int, intervals int, times []float64, demand ReserveDemand) float64 {
	total := 0.0
	for _, g := range component {
		groupTotal := 0.0
		for j := 0; j < intervals; j++ {
			groupTotal += demand(g, times[j], times[j+1])
		}
		total += groupTotal
	}
	return total
}

func componentKeys(component []int, groups []ReserveLpGroup) []ProtectedGroupKey {
	keys := make([]ProtectedGroupKey, 0, len(component))
	for _, g := range component {
		keys = append(keys, groups[g].Key)
	}
	return keys
}

func solveLpStages(pools []ReserveLpPool, groups []ReserveLpGroup, demand ReserveDemand, pivots *int, sabotageCertificate bool) (map[PoolIdentity]PoolReserveAllocation, []ConnectedShortfall, [2]float64, error) {
	// Sorted distinct breakpoints `{0, resets..., 168}` into K intervals.
	times := []float64{0.0, HorizonHours}
	for _, pool := range pools {
		reset := schedulerClamp(pool.ResetHours, 0.0, HorizonHours)
		if !slices.Contains(times, reset) {
			times = append(times, reset)
		}
	}
	slices.SortStableFunc(times, schedulerTotalCmp)
	intervals := len(times) - 1

	// Decision variables x[group, pool, interval] in API-USD served.
	type variable struct{ g, p, j int }
	var keys []variable
	for g, group := range groups {
		for _, p := range group.PoolIndices {
			for j := 0; j < intervals; j++ {
				keys = append(keys, variable{g, p, j})
			}
		}
	}
	n := len(keys)
	if n == 0 {
		// Nothing to allocate (no protected group has an LP pool): every
		// group's demand is a shortfall.
		var shortfalls []ConnectedShortfall
		for _, component := range connectedComponents(groups, pools) {
			totalDemand := componentDemand(component, intervals, times, demand)
			if totalDemand > 1e-6 {
				shortfalls = append(shortfalls, ConnectedShortfall{Groups: componentKeys(component, groups), Usd: totalDemand})
			}
		}
		return map[PoolIdentity]PoolReserveAllocation{}, shortfalls, [2]float64{0.0, 0.0}, nil
	}
	m0 := len(groups)*intervals + 2*len(pools)

	a := make([][]float64, 0, m0)
	b := make([]float64, 0, m0)
	for g := range groups {
		for j := 0; j < intervals; j++ {
			row := make([]float64, n)
			for k, key := range keys {
				if key.g == g && key.j == j {
					row[k] = 1.0
				}
			}
			a = append(a, row)
			b = append(b, demand(g, times[j], times[j+1]))
		}
	}
	preReset := func(p, j int) bool { return times[j+1] <= pools[p].ResetHours+lpEps }
	for p, pool := range pools {
		for _, side := range []struct {
			before bool
			cap    float64
		}{{true, pool.CurrentCap}, {false, pool.NextCap}} {
			row := make([]float64, n)
			for k, key := range keys {
				if key.p == p && preReset(p, key.j) == side.before {
					row[k] = pool.PctPerUsd
				}
			}
			a = append(a, row)
			b = append(b, side.cap)
		}
	}
	c := make([]float64, n)
	for k, key := range keys {
		c[k] = groups[key.g].PriorityWeight
	}

	// The all-slack basis is immediately feasible: every constraint is `<=`
	// with a non-negative right-hand side.
	tab := make([][]float64, 0, m0+1)
	for i, row := range a {
		full := make([]float64, 0, n+m0+1)
		full = append(full, row...)
		for k := 0; k < m0; k++ {
			if i == k {
				full = append(full, 1.0)
			} else {
				full = append(full, 0.0)
			}
		}
		full = append(full, b[i])
		tab = append(tab, full)
	}
	basis := make([]int, 0, m0)
	slackCols := make([]int, 0, m0)
	for col := n; col < n+m0; col++ {
		basis = append(basis, col)
		slackCols = append(slackCols, col)
	}
	tab = append(tab, make([]float64, n+m0+1))
	cPadded := append(slices.Clone(c), make([]float64, m0)...)
	reserveSetObjective(tab, basis, cPadded)
	if err := reserveOptimize(tab, basis, pivots); err != nil {
		return nil, nil, [2]float64{}, err
	}
	x, residual1, err := reserveCertificate(tab, basis, a, b, c, n, slackCols)
	if err != nil {
		return nil, nil, [2]float64{}, err
	}
	optimum := reserveDot(c, x)

	// Stage 2: append z and one minimax row per active pool, warm-started
	// from the Stage 1 optimal basis.
	var active []int
	for p := range pools {
		if pools[p].CurrentCap > 1e-9 {
			active = append(active, p)
		}
	}
	extra := 1 + len(active)
	z := n + m0
	firstSlack := z + 1
	for index, row := range tab {
		rhs := row[len(row)-1]
		row = append(row[:len(row)-1:len(row)-1], make([]float64, 1+extra)...)
		tab[index] = append(row, rhs)
	}
	objective2 := make([]float64, n+m0+1+extra)
	objective2[z] = -1.0
	rows := make([][]float64, 0, extra)
	bs := make([]float64, 0, extra)
	// Preserve the Stage 1 optimum: `-sum w*x <= -optimum + 1e-9`.
	preserve := make([]float64, 0, n+1)
	for _, v := range c {
		preserve = append(preserve, -v)
	}
	rows = append(rows, append(preserve, 0.0))
	bs = append(bs, -optimum+1e-9)
	for _, p := range active {
		pool := &pools[p]
		load := make([]float64, n)
		for k, key := range keys {
			if key.p == p && preReset(p, key.j) {
				load[k] = pool.PctPerUsd / pool.CurrentCap
			}
		}
		rows = append(rows, append(slices.Clone(load), -1.0))
		bs = append(bs, 0.0)
		for k, v := range load {
			objective2[k] -= float64(1e-4 * v)
		}
	}
	// Canonicalize the new rows against the warm basis and append them with
	// their own slacks.
	for k := 0; k < min(len(rows), len(bs)); k++ {
		row := rows[k]
		full := make([]float64, 0, n+m0+1+extra+1)
		full = append(full, row[:n]...)
		full = append(full, make([]float64, m0)...)
		full = append(full, row[n])
		for i := 0; i < extra; i++ {
			if i == k {
				full = append(full, 1.0)
			} else {
				full = append(full, 0.0)
			}
		}
		full = append(full, bs[k])
		for i, j := range basis {
			q := full[j]
			if math.Abs(q) > 1e-15 {
				tabRow := slices.Clone(tab[i])
				for v := 0; v < min(len(full), len(tabRow)); v++ {
					full[v] -= float64(q * tabRow[v])
				}
			}
		}
		tab = slices.Insert(tab, len(tab)-1, full)
		basis = append(basis, firstSlack+k)
	}
	// z can satisfy every violated minimax inequality in one pivot at the
	// pool with the maximum current-cycle load.
	width := len(tab[0])
	mostViolated := -1
	for i := m0 + 1; i < m0+extra; i++ {
		if !(tab[i][width-1] < -lpEps) {
			continue
		}
		if mostViolated < 0 || schedulerTotalCmp(tab[i][width-1], tab[mostViolated][width-1]) < 0 {
			mostViolated = i
		}
	}
	if mostViolated >= 0 {
		reservePivot(tab, basis, mostViolated, z)
		*pivots++
		if *pivots >= MaxSimplexPivots {
			return nil, nil, [2]float64{}, fmt.Errorf("simplex exceeded %d pivots", MaxSimplexPivots)
		}
	}
	warmMin := math.Inf(1)
	for _, row := range tab[:len(tab)-1] {
		warmMin = schedulerMin(warmMin, row[width-1])
	}
	if warmMin < -certTolerance {
		return nil, nil, [2]float64{}, fmt.Errorf("warm-start basis infeasible (rhs %s)", reserveLowerExp(warmMin))
	}
	reserveSetObjective(tab, basis, objective2)
	if err := reserveOptimize(tab, basis, pivots); err != nil {
		return nil, nil, [2]float64{}, err
	}

	// Explicit Stage 2 certificate: z is not contiguous with the original x
	// in the tableau, so rebuild the expanded formulation directly.
	a2 := make([][]float64, 0, len(a)+len(rows))
	for _, row := range a {
		a2 = append(a2, append(slices.Clone(row), 0.0))
	}
	for _, row := range rows {
		a2 = append(a2, slices.Clone(row))
	}
	b2 := append(slices.Clone(b), bs...)
	c2 := append(slices.Clone(objective2[:n]), objective2[z])
	values := make([]float64, n+1)
	for i, j := range basis {
		if j < n {
			values[j] = tab[i][width-1]
		} else if j == z {
			values[n] = tab[i][width-1]
		}
	}
	dual := make([]float64, 0, m0+extra)
	for col := n; col < n+m0; col++ {
		dual = append(dual, tab[len(tab)-1][col])
	}
	for col := firstSlack; col < firstSlack+extra; col++ {
		dual = append(dual, tab[len(tab)-1][col])
	}
	residual2 := reserveResidual(a2, b2, c2, values, dual)
	if sabotageCertificate {
		residual2 = certTolerance
	}
	if !reserveFinite(residual2) || !reserveAllFinite(values) || !reserveAllFinite(dual) {
		return nil, nil, [2]float64{}, errors.New("non-finite value in stage-2 certificate")
	}
	if residual2 >= certTolerance {
		return nil, nil, [2]float64{}, fmt.Errorf("stage-2 certificate residual %s", reserveLowerExp(residual2))
	}

	// Extract per-group reserves against the current cycle, and each
	// group's total served demand, in one pass over the decision variables.
	allocatedPct := make([]map[int]float64, len(pools))
	for p := range allocatedPct {
		allocatedPct[p] = map[int]float64{}
	}
	served := make([]float64, len(groups))
	for index, key := range keys {
		served[key.g] += values[index]
		if preReset(key.p, key.j) {
			allocatedPct[key.p][key.g] += float64(pools[key.p].PctPerUsd * values[index])
		}
	}
	allocations := map[PoolIdentity]PoolReserveAllocation{}
	for p, pool := range pools {
		allocation := PoolReserveAllocation{}
		for _, g := range slices.Sorted(maps.Keys(allocatedPct[p])) {
			allocated := allocatedPct[p][g]
			if allocated > 0.0 {
				allocated = schedulerClamp(allocated, 0.0, pool.CurrentCap)
				allocation.ByGroupPct.Insert(groups[g].Key, allocated)
				allocation.TotalReservedPct += allocated
			}
		}
		allocation.TotalReservedPct = schedulerClamp(allocation.TotalReservedPct, 0.0, pool.CurrentCap)
		allocations[pool.Identity] = allocation
	}

	// Connected-component shortfalls: groups overlapping through shared
	// pools report one combined shortfall rather than arbitrary per-group
	// splits.
	var shortfalls []ConnectedShortfall
	for _, component := range connectedComponents(groups, pools) {
		totalDemand := componentDemand(component, intervals, times, demand)
		totalServed := 0.0
		for _, g := range component {
			totalServed += served[g]
		}
		shortfall := totalDemand - totalServed
		if shortfall > 1e-6 {
			shortfalls = append(shortfalls, ConnectedShortfall{Groups: componentKeys(component, groups), Usd: shortfall})
		}
	}
	return allocations, shortfalls, [2]float64{residual1, residual2}, nil
}

// connectedComponents is union-find over groups that share at least one
// pool, each component in group order, components by their smallest group.
func connectedComponents(groups []ReserveLpGroup, pools []ReserveLpPool) [][]int {
	n := len(groups)
	parent := make([]int, n)
	for index := range parent {
		parent[index] = index
	}
	owner := map[PoolIdentity]int{}
	for g, group := range groups {
		for _, p := range group.PoolIndices {
			identity := pools[p].Identity
			if other, ok := owner[identity]; ok {
				fa, fb := reserveFind(parent, g), reserveFind(parent, other)
				if fa != fb {
					parent[max(fa, fb)] = min(fa, fb)
				}
			} else {
				owner[identity] = g
			}
		}
	}
	components := map[int][]int{}
	for g := 0; g < n; g++ {
		root := reserveFind(parent, g)
		components[root] = append(components[root], g)
	}
	result := make([][]int, 0, len(components))
	for _, root := range slices.Sorted(maps.Keys(components)) {
		result = append(result, components[root])
	}
	return result
}

// providerNameForHarness is the provider name an empirical budget is pooled
// under for the subscription harnesses, matching PowerRankingSnapshot and
// `QuotaProvider::display_name`. Usage-priced harnesses (dsh, OpenCode)
// never carry subscription pools, so they map to none.
func providerNameForHarness(harness core.HarnessKind) (string, bool) {
	switch harness {
	case core.HarnessKindCodex:
		return "OpenAI", true
	case core.HarnessKindClaude:
		return "Anthropic", true
	case core.HarnessKindAntigravity:
		return "Google", true
	case core.HarnessKindGrok:
		return "xAI", true
	case core.HarnessKindKimi:
		return "Moonshot", true
	default:
		return "", false
	}
}

// creditsPositive is whether the credits a subscription profile reports are
// usable paid funds (positive, unlimited, or explicitly confirmed
// available).
func creditsPositive(credits *wiretypes.PaidCredits) bool {
	switch credits.Kind {
	case wiretypes.PaidCreditsLimited:
		balance, ok := jvF64(credits.Balance, true)
		return ok && reserveFinite(balance) && balance > 0.0
	case wiretypes.PaidCreditsUnlimited, wiretypes.PaidCreditsAvailable:
		return true
	}
	panic(fmt.Sprintf("unclassified paid credits kind %d", credits.Kind))
}

// profileIsPaidFallback is whether the profile is a globally eligible paid
// fallback: usage-priced by report or harness, or a windowless subscription
// allowed to spend usable credits. A subscription that still carries
// included windows is a subscription pool, not a paid fallback: the
// scheduler must drain the included balance before it may divert load onto
// credits, so a subscription-only role keeps its protection.
func profileIsPaidFallback(profile *ReserveProfileInput) bool {
	billing := wiretypes.HarnessBilling(profile.Harness)
	if profile.Report != nil {
		billing = profile.Report.BillingClass()
	}
	switch billing {
	case wiretypes.QuotaBillingUsage:
		return true
	case wiretypes.QuotaBillingSubscription:
		return profile.MayConsumeCredits && profile.Report != nil && len(profile.Report.Windows) == 0 &&
			profile.Report.PaidCredits != nil && creditsPositive(profile.Report.PaidCredits)
	case wiretypes.QuotaBillingUnknown:
		return false
	}
	panic(fmt.Sprintf("unclassified quota billing %d", billing))
}

// reserveEqualIgnoreASCIICase is Rust's str::eq_ignore_ascii_case.
func reserveEqualIgnoreASCIICase(left, right string) bool {
	return len(left) == len(right) && core.ASCIILowercase(left) == core.ASCIILowercase(right)
}

// choiceMatchesHarness: a choice without an explicit harness applies to
// every harness offering it.
func choiceMatchesHarness(harness core.HarnessKind, choice *ReserveRoleChoice) bool {
	return choice.Harness == nil || *choice.Harness == harness
}

// poolOffersChoice is one pool's launch value for an already resolved
// choice identity, when the pool runs an allowed harness, advertises the
// model, and its scoped weekly window covers either the identity or the
// launch value.
func poolOffersChoice(pool *PhysicalPool, choice *ReserveRoleChoice, identity string) (core.ModelCatalogModelOffer, bool) {
	if !choiceMatchesHarness(pool.Harness, choice) {
		return core.ModelCatalogModelOffer{}, false
	}
	offer, ok := core.Offer(pool.Models, identity, choice.Model)
	if !ok {
		return core.ModelCatalogModelOffer{}, false
	}
	if pool.Identity.HasModelScope &&
		!core.ModelMatchesScope(identity, pool.Identity.ModelScope) &&
		!core.ModelMatchesScope(offer.Value, pool.Identity.ModelScope) {
		return core.ModelCatalogModelOffer{}, false
	}
	return offer, true
}

func poolMatchesChoice(pool *PhysicalPool, choice *ReserveRoleChoice, identity string) bool {
	_, ok := poolOffersChoice(pool, choice, identity)
	return ok
}

// profileOffersChoice: a profile is eligible for a role choice when it runs
// an allowed harness, advertises the resolved model identity, and is known
// to serve the configured effort. Unknown efforts (no completed discovery
// for the launch value) stay eligible, matching the server's subagent
// selection; a known list, including an empty one meaning no efforts, must
// contain the request.
func profileOffersChoice(profile *ReserveProfileInput, choice *ReserveRoleChoice, identity string) (core.ModelCatalogModelOffer, bool) {
	if !choiceMatchesHarness(profile.Harness, choice) {
		return core.ModelCatalogModelOffer{}, false
	}
	offer, ok := core.Offer(profile.Models, identity, choice.Model)
	if !ok {
		return core.ModelCatalogModelOffer{}, false
	}
	if choice.Effort != nil {
		if known, ok := profile.ModelEfforts[offer.Value]; ok && !slices.Contains(known, *choice.Effort) {
			return core.ModelCatalogModelOffer{}, false
		}
	}
	return offer, true
}

// reservePositive is Rust's `v.is_finite() && v > 0.0` filter on an
// optional value.
func reservePositive(value *float64) *float64 {
	if value == nil || !reserveFinite(*value) || *value <= 0.0 {
		return nil
	}
	return value
}

// poolWeeklyBudgetUsd is the API-USD one account buys with 100% of a pool's
// weekly allowance: the empirical pooled calibration when it exists for the
// pool's `(provider, plan price)`, otherwise the `power_ranking` weekly
// budget scaled by the plan price. Nil excludes the pool from LP supply.
func poolWeeklyBudgetUsd(pool *PhysicalPool, empiricalBudgets map[EmpiricalBudgetKey]float64, powerRanking *PowerRankingSnapshot) *float64 {
	if provider, ok := providerNameForHarness(pool.Harness); ok {
		if budget, ok := empiricalBudgets[NewEmpiricalBudgetKey(provider, pool.MonthlyPriceUsd)]; ok && reserveFinite(budget) && budget > 0.0 {
			return &budget
		}
	}
	// A pool may advertise aliases whose launch values have no benchmark, so
	// fall back across its choices to the first priced identity. A model
	// with only API pricing has no weekly budget, which must not stop the
	// search before a later model that has one.
	for index := range pool.Models {
		lookup := powerRanking.Lookup(core.ChoiceModelID(&pool.Models[index]), nil, pool.Harness)
		if lookup == nil {
			continue
		}
		pEff := 200.0
		if pool.MonthlyPriceUsd != nil && *pool.MonthlyPriceUsd > 0 {
			pEff = float64(*pool.MonthlyPriceUsd)
		} else if plan := reservePositive(lookup.PlanUsdPerMonth); plan != nil {
			pEff = *plan
		}
		if budget := EffectiveWeeklyBudgetUsd(lookup.WeeklyBudgetUsd, pEff, lookup.PlanUsdPerMonth); budget != nil {
			return budget
		}
	}
	return nil
}

// roleResolution is a role's protection decision plus the model its
// historical demand is scaled to.
type roleResolution struct {
	role       string
	membership RoleReserveMembership
	// eligiblePools is the role's eligible subscription pools, even when it
	// is Flexible. Legacy pin detection uses them to tell a still-configured
	// primary pool from one the current config no longer offers.
	eligiblePools    ProtectedGroupKey
	requestedHarness *core.HarnessKind
	requestedModel   string
	requestedEffort  *string
	targetHarness    *core.HarnessKind
	targetModel      *string
}

// reserveTarget is the `(model, harness)` a role's demand is scaled to.
type reserveTarget struct {
	model   string
	harness core.HarnessKind
}

// target is Rust's `target_model.as_deref().zip(target_harness)`.
func (r *roleResolution) target() *reserveTarget {
	if r.targetModel == nil || r.targetHarness == nil {
		return nil
	}
	return &reserveTarget{model: *r.targetModel, harness: *r.targetHarness}
}

// reserveCollectGroup is Rust's `.collect::<BTreeSet<PoolIdentity>>()` over
// pools that pass keep.
func reserveCollectGroup(pools []PhysicalPool, keep func(*PhysicalPool) bool) ProtectedGroupKey {
	var identities []PoolIdentity
	for index := range pools {
		if keep(&pools[index]) {
			identities = append(identities, pools[index].Identity)
		}
	}
	return NewProtectedGroupKey(identities...)
}

// resolveRole classifies one role's choices: Protected with the exact pool
// set when at least one eligible subscription pool exists and no globally
// eligible paid fallback does, else Flexible. Decided once here from global
// config and live reports, never from a draw's surviving candidates. With
// delegationOnly, only pools and profiles whose harness receives Mjolnir's
// delegation tools can serve the role.
func resolveRole(role string, choices []ReserveRoleChoice, pools []PhysicalPool, profiles []ReserveProfileInput, delegationOnly bool) roleResolution {
	harnessAllowed := func(harness core.HarnessKind) bool {
		return !delegationOnly || harness.SupportsDelegationTools()
	}
	type resolvedChoice struct {
		identity         string
		choice           *ReserveRoleChoice
		requestedHarness *core.HarnessKind
	}
	resolved := make([]resolvedChoice, 0, len(choices))
	for index := range choices {
		choice := &choices[index]
		var catalogs []core.SessionConfigChoice
		for profileIndex := range profiles {
			profile := &profiles[profileIndex]
			if harnessAllowed(profile.Harness) && choiceMatchesHarness(profile.Harness, choice) {
				catalogs = append(catalogs, profile.Models...)
			}
		}
		resolved = append(resolved, resolvedChoice{
			identity:         core.ModelID(catalogs, choice.Model),
			choice:           choice,
			requestedHarness: core.CloneHarness(choice.Harness),
		})
	}
	profileByID := map[string]*ReserveProfileInput{}
	for index := range profiles {
		profileByID[profiles[index].ProfileID] = &profiles[index]
	}
	// A pool is eligible only when at least one of its member profiles can
	// actually serve the choice. Pools advertise the union of their
	// members' models, so this keeps one effort (and harness) rule for
	// subscription pools and paid fallbacks alike.
	eligible := reserveCollectGroup(pools, func(pool *PhysicalPool) bool {
		if !harnessAllowed(pool.Harness) {
			return false
		}
		for _, entry := range resolved {
			if !poolMatchesChoice(pool, entry.choice, entry.identity) {
				continue
			}
			for _, member := range pool.MemberProfiles {
				if profile, ok := profileByID[member]; ok {
					if _, offers := profileOffersChoice(profile, entry.choice, entry.identity); offers {
						return true
					}
				}
			}
		}
		return false
	})
	hasPaidFallback := false
	for index := range profiles {
		profile := &profiles[index]
		if !harnessAllowed(profile.Harness) {
			continue
		}
		offers := false
		for _, entry := range resolved {
			if _, ok := profileOffersChoice(profile, entry.choice, entry.identity); ok {
				offers = true
				break
			}
		}
		if offers && profileIsPaidFallback(profile) {
			hasPaidFallback = true
			break
		}
	}
	membership := RoleReserveFlexible
	if len(eligible) > 0 && !hasPaidFallback {
		membership = RoleReserveProtected(eligible)
	}
	resolution := roleResolution{role: role, membership: membership, eligiblePools: eligible}
	if len(resolved) > 0 {
		first := resolved[0]
		identity := first.identity
		resolution.requestedHarness = core.CloneHarness(first.requestedHarness)
		resolution.requestedModel = strings.TrimSpace(first.choice.Model)
		resolution.requestedEffort = cloneOptionalString(first.choice.Effort)
		resolution.targetModel = &identity
		switch {
		case first.choice.Harness != nil:
			harness := *first.choice.Harness
			resolution.targetHarness = &harness
		default:
			for index := range pools {
				if harnessAllowed(pools[index].Harness) && poolMatchesChoice(&pools[index], first.choice, first.identity) {
					harness := pools[index].Harness
					resolution.targetHarness = &harness
					break
				}
			}
			if resolution.targetHarness == nil {
				for index := range profiles {
					if !harnessAllowed(profiles[index].Harness) {
						continue
					}
					if _, ok := profileOffersChoice(&profiles[index], first.choice, first.identity); ok {
						harness := profiles[index].Harness
						resolution.targetHarness = &harness
						break
					}
				}
			}
		}
	}
	return resolution
}

// benchmarkScale is the benchmark ratio a historical turn's API-USD is
// scaled by when the role's configured model differs from the model the
// turn ran on: both models priced by `power_ranking`, clamped to
// `[0.25, 4.0]`.
func benchmarkScale(powerRanking *PowerRankingSnapshot, target *reserveTarget, sourceModel *string, sourceHarness core.HarnessKind) float64 {
	if target == nil || sourceModel == nil {
		return 1.0
	}
	bench := func(model string, harness core.HarnessKind) *float64 {
		lookup := powerRanking.Lookup(model, nil, harness)
		if lookup == nil {
			return nil
		}
		return benchmarkTaskUsd(lookup)
	}
	if target.harness == sourceHarness && core.UsagePricingNormalizeModel(target.model) == core.UsagePricingNormalizeModel(*sourceModel) {
		return 1.0
	}
	targetUsd, sourceUsd := bench(target.model, target.harness), bench(*sourceModel, sourceHarness)
	if targetUsd == nil || sourceUsd == nil {
		return 1.0
	}
	return schedulerClamp(*targetUsd / *sourceUsd, 0.25, 4.0)
}

// PinnedSession is an active pinned session's `(profile_id, model)`.
type PinnedSession struct {
	ProfileID string
	Model     *string
}

// reservePinnedGroup is one synthetic pinned group and the target its
// demand is scaled to.
type reservePinnedGroup struct {
	key    ProtectedGroupKey
	target *reserveTarget
}

// reserveDisjoint is BTreeSet::is_disjoint.
func reserveDisjoint(left, right ProtectedGroupKey) bool {
	for _, pool := range left {
		if right.Contains(pool) {
			return false
		}
	}
	return true
}

// reserveIntersection is BTreeSet::intersection over hour sets.
func reserveIntersection(left, right map[int64]bool) map[int64]bool {
	result := map[int64]bool{}
	for hour := range left {
		if right[hour] {
			result[hour] = true
		}
	}
	return result
}

// BuildCrossRoleReservePlan builds the refresh-time cross-role reserve plan.
// All inputs are resolved by the caller (telemetry refresh) so this function
// is pure and testable; it never touches the store, the network, or the
// telemetry lock.
//
// Roles (`primary` covering `primary` + `orchestrator`, `reviewer` split by
// configured leg model, `brief_writer`, `oracle`, `straightforward`,
// `subtle`) are classified once as Flexible or Protected(exact pool set).
// `orchestrator` shares `[subagents].primary`'s choices but resolves only
// over harnesses that receive delegation tools, so a non-delegating paid
// peer cannot strip protection from its subscription pools. Active
// `primary`/`orchestrator` sessions pinned to a subscription profile
// outside the eligible primary pools get a synthetic protected group over
// their same-provider Move peer set, and their turns are excluded from
// `Configured(primary)` demand. Each protected group's uncensored demand
// rate (`max(rate_24h, rate_7d)` times `k_eff(G)`) feeds the certified
// two-stage LP; groups with zero demand are skipped.
func BuildCrossRoleReservePlan(
	roles []ReserveRoleInput,
	profiles []ReserveProfileInput,
	powerRanking *PowerRankingSnapshot,
	demandBuckets []store.HourlyRoleDemandBucket,
	censoredHours map[ProfilePoolKey]map[int64]bool,
	empiricalBudgets map[EmpiricalBudgetKey]float64,
	pinnedSessions map[string]PinnedSession,
	fallbackMeanTurnUsd float64,
	nowSeconds int64,
) CrossRoleReservePlan {
	resolution := ResolvePhysicalPools(profiles, nowSeconds)
	pools := resolution.Pools
	poolByIdentity := map[PoolIdentity]int{}
	for index, pool := range pools {
		poolByIdentity[pool.Identity] = index
	}
	budgets := make([]*float64, len(pools))
	for index := range pools {
		budgets[index] = poolWeeklyBudgetUsd(&pools[index], empiricalBudgets, powerRanking)
	}
	harnessByProfile := map[string]core.HarnessKind{}
	modelsByHarness := map[core.HarnessKind][]core.SessionConfigChoice{}
	var allChoices []core.SessionConfigChoice
	for _, profile := range profiles {
		harnessByProfile[profile.ProfileID] = profile.Harness
		modelsByHarness[profile.Harness] = append(modelsByHarness[profile.Harness], profile.Models...)
		allChoices = append(allChoices, profile.Models...)
	}

	// Role classification. `reviewer` splits by configured leg model; every
	// leg is resolved as a single-choice role so one cooled peer cannot drop
	// a protected leg to Flexible at draw time.
	roleMembership := map[string]RoleReserveMembership{}
	reviewerLegMembership := map[ReviewerLegKey]RoleReserveMembership{}
	var resolutions []roleResolution
	for _, input := range roles {
		if input.Role == "reviewer" {
			legs := make([]roleResolution, 0, len(input.Choices))
			for index := range input.Choices {
				legs = append(legs, resolveRole("reviewer", input.Choices[index:index+1], pools, profiles, false))
			}
			for index := range legs {
				choice := &input.Choices[index]
				leg := &legs[index]
				if leg.targetModel == nil {
					continue
				}
				reviewerLegMembership[newReserveReviewerLegKey(choice)] = leg.membership
			}
			// With one leg (or identical legs) the role-level membership is
			// that leg's; otherwise draws look legs up by configured model.
			var identical []RoleReserveMembership
			for _, leg := range legs {
				if !slices.ContainsFunc(identical, leg.membership.Equal) {
					identical = append(identical, leg.membership)
				}
			}
			if len(identical) == 1 && len(legs) > 0 {
				roleMembership["reviewer"] = legs[0].membership
			}
			resolutions = append(resolutions, legs...)
		} else {
			resolved := resolveRole(input.Role, input.Choices, pools, profiles, false)
			if input.Role == "primary" {
				// `orchestrator` uses `[subagents].primary` (config.rs), but
				// only a harness that receives delegation tools can run
				// orchestrator turns.
				orchestratorResolved := resolveRole("orchestrator", input.Choices, pools, profiles, true)
				roleMembership["orchestrator"] = orchestratorResolved.membership
				resolutions = append(resolutions, orchestratorResolved)
			}
			roleMembership[input.Role] = resolved.membership
			resolutions = append(resolutions, resolved)
		}
	}
	primaryMembership, ok := roleMembership["primary"]
	if !ok {
		primaryMembership = RoleReserveFlexible
	}
	orchestratorMembership, ok := roleMembership["orchestrator"]
	if !ok {
		orchestratorMembership = RoleReserveFlexible
	}
	// Every pool the configured primary choices can still reach, whether the
	// role is protected or made flexible by a paid fallback. A primary
	// session already running on one of these is not a legacy pin.
	var primaryEligible []PoolIdentity
	for _, resolution := range resolutions {
		if resolution.role == "primary" || resolution.role == "orchestrator" {
			primaryEligible = append(primaryEligible, resolution.eligiblePools...)
		}
	}
	primaryEligiblePools := NewProtectedGroupKey(primaryEligible...)

	// Synthetic pinned groups: an active primary/orchestrator session on a
	// subscription profile disjoint from the pools the current primary
	// configuration can still reach reserves across its same-provider Move
	// peer set (every enabled subscription pool of that harness offering the
	// session's model).
	pinnedGroups := map[string]reservePinnedGroup{}
	for _, sessionID := range slices.Sorted(maps.Keys(pinnedSessions)) {
		pinned := pinnedSessions[sessionID]
		profileIndex := slices.IndexFunc(profiles, func(profile ReserveProfileInput) bool { return profile.ProfileID == pinned.ProfileID })
		if profileIndex < 0 {
			continue
		}
		profile := &profiles[profileIndex]
		model := pinned.Model
		if model == nil && len(profile.Models) > 0 {
			first := core.ChoiceModelID(&profile.Models[0])
			model = &first
		}
		if model == nil {
			continue
		}
		sessionModel := *model
		sessionIdentity := core.ModelID(profile.Models, sessionModel)
		// Only the pools scoped to the pinned session's own model can hold
		// its reserve. A profile serving several scoped pools (Antigravity's
		// Gemini and Claude/GPT allowances) must not hide a pinned model
		// behind a pool that belongs to the current primary role.
		sessionProfilePools := reserveCollectGroup(pools, func(pool *PhysicalPool) bool {
			return slices.Contains(pool.MemberProfiles, pinned.ProfileID) &&
				(!pool.Identity.HasModelScope ||
					core.ModelMatchesScope(sessionIdentity, pool.Identity.ModelScope) ||
					core.ModelMatchesScope(sessionModel, pool.Identity.ModelScope))
		})
		if len(sessionProfilePools) == 0 || !reserveDisjoint(sessionProfilePools, primaryEligiblePools) {
			continue
		}
		harness := profile.Harness
		sessionChoice := ReserveRoleChoice{Harness: &harness, Model: sessionModel}
		peerSet := reserveCollectGroup(pools, func(pool *PhysicalPool) bool {
			return poolMatchesChoice(pool, &sessionChoice, sessionIdentity)
		})
		if len(peerSet) == 0 {
			peerSet = sessionProfilePools
		}
		pinnedGroups[sessionID] = reservePinnedGroup{
			key:    peerSet,
			target: &reserveTarget{model: sessionIdentity, harness: profile.Harness},
		}
	}

	findResolution := func(role string) *roleResolution {
		for index := range resolutions {
			if resolutions[index].role == role {
				return &resolutions[index]
			}
		}
		return nil
	}
	resolutionTarget := func(role string) *reserveTarget {
		if resolution := findResolution(role); resolution != nil {
			return resolution.target()
		}
		return nil
	}

	// Attribute hourly demand to protected groups, scaling each turn's
	// API-USD to the role's configured model.
	var groupBuckets GroupMap[[]store.HourlyRoleDemandBucket]
	for _, bucket := range demandBuckets {
		knownHarness := core.CloneHarness(bucket.Harness)
		scaleHarness := core.CloneHarness(knownHarness)
		if scaleHarness == nil && bucket.ProfileID != nil {
			if harness, ok := harnessByProfile[*bucket.ProfileID]; ok {
				scaleHarness = &harness
			}
		}
		attribute := func(key ProtectedGroupKey, target *reserveTarget, bucket store.HourlyRoleDemandBucket) {
			scale := 1.0
			if scaleHarness != nil {
				scaleModel := bucket.Model
				if bucket.ModelIdentity != nil {
					scaleModel = bucket.ModelIdentity
				}
				scale = benchmarkScale(powerRanking, target, scaleModel, *scaleHarness)
			}
			scaled := bucket
			scaled.PricedUsd = float64(scaled.PricedUsd * scale)
			entry := groupBuckets.Entry(key)
			*entry = append(*entry, scaled)
		}
		switch bucket.Role {
		case "primary", "orchestrator":
			if bucket.PinnedSessionID != nil {
				if pinned, ok := pinnedGroups[*bucket.PinnedSessionID]; ok {
					attribute(pinned.key, pinned.target, bucket)
					continue
				}
			}
			membership, role := primaryMembership, "primary"
			if bucket.Role == "orchestrator" {
				membership, role = orchestratorMembership, "orchestrator"
			}
			if membership.Protected {
				attribute(membership.Group, resolutionTarget(role), bucket)
			}
		case "reviewer":
			// Every configured reviewer leg participates, paid or
			// subscription: demand that belongs to a usage-priced leg must
			// never inflate a subscription leg's reserve.
			var reviewerLegs []*roleResolution
			for index := range resolutions {
				if resolutions[index].role == "reviewer" {
					reviewerLegs = append(reviewerLegs, &resolutions[index])
				}
			}
			// The target model to scale by, keyed by protected group so a
			// turn is attributed at most once even when two legs share a
			// provider or pool group.
			var matchedTargets GroupMap[*reserveTarget]
			if len(reviewerLegs) > 0 {
				var bucketIdentity *string
				if bucket.ModelIdentity != nil {
					identity := strings.TrimSpace(*bucket.ModelIdentity)
					if identity != "" {
						bucketIdentity = &identity
					}
				} else if bucket.Model != nil {
					catalogs := allChoices
					if knownHarness != nil {
						catalogs = modelsByHarness[*knownHarness]
					}
					identity := core.ModelID(catalogs, *bucket.Model)
					bucketIdentity = &identity
				}
				harnessMatches := func(leg *roleResolution) bool {
					return knownHarness == nil || leg.requestedHarness == nil || *leg.requestedHarness == *knownHarness
				}
				effortMatches := func(leg *roleResolution) bool {
					return bucket.Effort == nil || leg.requestedEffort == nil || strings.EqualFold(strings.TrimSpace(*bucket.Effort), strings.TrimSpace(*leg.requestedEffort))
				}
				matchesModel := func(leg *roleResolution) bool {
					if !harnessMatches(leg) || !effortMatches(leg) || leg.requestedModel == "" || bucketIdentity == nil || leg.targetModel == nil {
						return false
					}
					identity, target := *bucketIdentity, *leg.targetModel
					return target == identity ||
						core.NormalizeModel(target) == core.NormalizeModel(identity) ||
						(bucket.ModelIdentity == nil && bucket.Model != nil && reserveEqualIgnoreASCIICase(target, *bucket.Model))
				}
				var matching []*roleResolution
				for _, leg := range reviewerLegs {
					if matchesModel(leg) {
						matching = append(matching, leg)
					}
				}
				if len(matching) == 0 {
					for _, leg := range reviewerLegs {
						if leg.requestedModel == "" && harnessMatches(leg) && effortMatches(leg) {
							matching = append(matching, leg)
						}
					}
				}
				modelForProvider := bucket.Model
				if bucketIdentity != nil {
					modelForProvider = bucketIdentity
				}
				if len(matching) == 0 && modelForProvider != nil {
					// No leg matched by model: split by provider, across
					// paid and protected legs alike, within the turn's harness.
					if provider := core.ModelProvider(*modelForProvider); provider != nil {
						for _, leg := range reviewerLegs {
							if harnessMatches(leg) && effortMatches(leg) && leg.targetModel != nil && core.ModelProvider(*leg.targetModel) == provider {
								matching = append(matching, leg)
							}
						}
					}
				}
				// A turn matching only flexible leg(s) is paid demand and adds
				// nothing to any protected group; a turn whose provider
				// matches both a flexible and a protected leg conservatively
				// attributes to the protected leg.
				matched := len(matching) > 0
				for _, leg := range matching {
					if leg.membership.Protected {
						if _, ok := matchedTargets.Get(leg.membership.Group); !ok {
							matchedTargets.Insert(leg.membership.Group, leg.target())
						}
					}
				}
				if !matched {
					// Unknown turns stay conservative, but a known harness never
					// charges a positively mismatched harness-pinned leg.
					for _, leg := range reviewerLegs {
						if harnessMatches(leg) && leg.membership.Protected {
							if _, ok := matchedTargets.Get(leg.membership.Group); !ok {
								matchedTargets.Insert(leg.membership.Group, leg.target())
							}
						}
					}
				}
			}
			for _, entry := range matchedTargets {
				attribute(entry.Key, entry.Value, bucket)
			}
		default:
			if membership, ok := roleMembership[bucket.Role]; ok && membership.Protected {
				attribute(membership.Group, resolutionTarget(bucket.Role), bucket)
			}
		}
	}
	// Pinned groups with no historical turns still reserve nothing, but a
	// pinned group must exist in the LP when its session has demand.
	for _, pinned := range pinnedGroups {
		groupBuckets.Entry(pinned.key)
	}

	// Per-pool censored hours: any member profile reading 0% that hour means
	// the physical account was exhausted.
	poolCensored := map[PoolIdentity]map[int64]bool{}
	for _, pool := range pools {
		hours := map[int64]bool{}
		for _, profileID := range pool.MemberProfiles {
			for hour := range censoredHours[NewProfilePoolKey(profileID, pool.Identity.Scope())] {
				hours[hour] = true
			}
		}
		poolCensored[pool.Identity] = hours
	}

	nowMs := core.SaturatingMulInt64(nowSeconds, 1000)
	var lpPools []ReserveLpPool
	lpIndexOf := map[int]int{}
	for index, pool := range pools {
		budget := budgets[index]
		if budget == nil {
			continue
		}
		lpIndexOf[index] = len(lpPools)
		nextCap := 0.0
		if pool.HasKnownFutureReset {
			nextCap = float64((100.0 - ReserveFloorPct) * (schedulerMax(HorizonHours-pool.ResetHours, 0.0) / HorizonHours))
		}
		lpPools = append(lpPools, ReserveLpPool{
			Identity:   pool.Identity,
			ResetHours: pool.ResetHours,
			CurrentCap: schedulerMax(pool.RemainingPct-ReserveFloorPct, 0.0),
			NextCap:    nextCap,
			PctPerUsd:  100.0 / *budget,
		})
	}

	var lpGroups []ReserveLpGroup
	var rates []float64
	for _, entry := range groupBuckets {
		key, buckets := entry.Key, entry.Value
		// An hour is censored for the group when every pool was exhausted.
		censored := map[int64]bool{}
		if len(key) > 0 {
			censored = maps.Clone(poolCensored[key[0]])
			if censored == nil {
				censored = map[int64]bool{}
			}
			for _, pool := range key[1:] {
				censored = reserveIntersection(censored, poolCensored[pool])
			}
		}
		groupRates := ComputeUncensoredGroupRates(buckets, censored, nowMs, fallbackMeanTurnUsd)
		uninflated := schedulerMax(groupRates.Rate24h, groupRates.Rate7d)
		if !reserveFinite(uninflated) || uninflated <= 0.0 {
			continue
		}
		totalBudget := 0.0
		providers := map[string]bool{}
		var poolIndices []int
		for _, identity := range key {
			index, ok := poolByIdentity[identity]
			if !ok {
				continue
			}
			if budgets[index] != nil {
				totalBudget += *budgets[index]
			}
			if provider, ok := providerNameForHarness(pools[index].Harness); ok {
				providers[provider] = true
			}
			if lpIndex, ok := lpIndexOf[index]; ok {
				poolIndices = append(poolIndices, lpIndex)
			}
		}
		share := 0.0
		if totalBudget > 0.0 {
			share = (float64(uninflated * HorizonHours)) / totalBudget
		}
		kEff := DefaultSafetyFactorK
		switch {
		case share >= 1.0:
			kEff = 1.0
		case share > 0.0:
			kEff = schedulerMax(schedulerMin(DefaultSafetyFactorK, 0.95/share), 1.0)
		}
		priorityWeight := 1.0
		if len(providers) > 1 {
			priorityWeight = 0.95
		}
		lpGroups = append(lpGroups, ReserveLpGroup{Key: key, PriorityWeight: priorityWeight, PoolIndices: poolIndices})
		rates = append(rates, float64(uninflated*kEff))
	}

	plan := CrossRoleReservePlan{
		ComputedAtEpochSeconds:  nowSeconds,
		SafetyFactorK:           DefaultSafetyFactorK,
		Status:                  ReserveSolveStatus{Kind: ReserveSolveSkippedNoProtectedDemand},
		ProfileToPool:           maps.Clone(resolution.ProfileToPool),
		RoleMembership:          roleMembership,
		ReviewerLegMembership:   reviewerLegMembership,
		PinnedSessionMembership: map[string]RoleReserveMembership{},
		Pools:                   map[PoolIdentity]PoolReserveAllocation{},
		EmpiricalBudgets:        maps.Clone(empiricalBudgets),
	}
	for sessionID, pinned := range pinnedGroups {
		plan.PinnedSessionMembership[sessionID] = RoleReserveProtected(pinned.key)
	}
	if len(lpGroups) == 0 {
		return plan
	}
	outcome := SolveWeeklyReserveLp(lpPools, lpGroups, func(group int, tStart, tEnd float64) float64 {
		return float64(rates[group] * (tEnd - tStart))
	})
	plan.Status = outcome.Status
	if outcome.Status.Kind == ReserveSolveSolved {
		plan.Pools = outcome.Allocations
		plan.ConnectedShortfallsUsd = outcome.ConnectedShortfallsUsd
	}
	return plan
}
