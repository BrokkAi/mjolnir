// Port of mj-core/src/usage/report.rs.
//
// Read-only session accounting report shared by the daemon and terminal.

package core

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

const HourMs int64 = 3_600_000

// UsageGraphHours is how many whole clock hours the graph shows, ending with
// the current one.
const UsageGraphHours int64 = 24

// HourStartMs is the start of the clock hour (UTC) that contains ms.
func HourStartMs(ms int64) int64 {
	// An API caller can send any i64; the extremes saturate.
	hours := ms / HourMs
	if ms%HourMs < 0 {
		hours--
	}
	if hours > math.MaxInt64/HourMs {
		return math.MaxInt64
	}
	if hours < math.MinInt64/HourMs {
		return math.MinInt64
	}
	return hours * HourMs
}

// GraphStartMs is the start of the oldest hour the graph shows when nowMs is
// the current time.
func GraphStartMs(nowMs int64) int64 {
	return HourStartMs(nowMs) - (UsageGraphHours-1)*HourMs
}

// SessionUsageQuery ignores unknown fields: a client from before the hour
// graph still sends period, and the report it gets back is the graph's 24
// hours.
type SessionUsageQuery struct {
	// Provider counts only turns on profiles attributed to this provider
	// display name.
	Provider *string `json:"provider,omitempty" serde:"default"`
	// Profile counts only turns recorded on this profile, anywhere in a
	// parent's sub-agent tree; nil counts every turn. Rows remain whole
	// parents.
	Profile *string `json:"profile"`
	// HourStartMs is the start of one clock hour (see HourStartMs) whose
	// turns the rows cover. Nil covers every hour the graph shows.
	HourStartMs *int64 `json:"hour_start_ms"`
	// HourStartsMs is the selected clock hours; when present, it overrides
	// HourStartMs. An empty set selects no hours.
	HourStartsMs     *UsageHours `json:"hour_starts_ms,omitempty"`
	IncludeSuspended bool        `json:"include_suspended" serde:"default"`
}

// UsageHours is a set of hour starts (Rust's BTreeSet<i64>): ascending,
// without repeats. It is written as the decimal hours joined by commas,
// and an empty string reads as the empty set.
type UsageHours []int64

// NewUsageHours is the set of the given hours.
func NewUsageHours(hours ...int64) UsageHours {
	// A set always exists, even when empty: never nil.
	set := append(UsageHours{}, hours...)
	slices.Sort(set)
	return slices.Compact(set)
}

// String is the hours joined by commas, as the query writes them.
func (h UsageHours) String() string {
	parts := make([]string, len(h))
	for index, hour := range h {
		parts[index] = strconv.FormatInt(hour, 10)
	}
	return strings.Join(parts, ",")
}

// ParseUsageHours reads the comma-joined form.
func ParseUsageHours(value string) (UsageHours, error) {
	if value == "" {
		return UsageHours{}, nil
	}
	var hours []int64
	for part := range strings.SplitSeq(value, ",") {
		hour, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, err
		}
		hours = append(hours, hour)
	}
	return NewUsageHours(hours...), nil
}

func (h UsageHours) MarshalJSON() ([]byte, error) {
	return json.Marshal(h.String())
}

func (h *UsageHours) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	hours, err := ParseUsageHours(value)
	if err != nil {
		return err
	}
	*h = hours
	return nil
}

// IncludesProfile reports whether a turn recorded on profile is in the
// query: it is on the query's profile, if there is one, and on a profile
// attributed to the query's provider in providers, if there is one.
func (q *SessionUsageQuery) IncludesProfile(profile *string, providers map[string]string) bool {
	if q.Profile != nil && (profile == nil || *profile != *q.Profile) {
		return false
	}
	if q.Provider != nil {
		if profile == nil {
			return false
		}
		name, ok := providers[*profile]
		return ok && name == *q.Provider
	}
	return true
}

// SelectedIntervals is the inclusive selected intervals, clipped to now.
// Adjacent clock hours are merged so their shared boundary is not treated as
// missing coverage.
func (q *SessionUsageQuery) SelectedIntervals(nowMs int64) [][2]int64 {
	var starts []int64
	switch {
	case q.HourStartsMs != nil:
		for _, hour := range *q.HourStartsMs {
			starts = append(starts, HourStartMs(hour))
		}
		starts = []int64(NewUsageHours(starts...))
	case q.HourStartMs != nil:
		starts = []int64{HourStartMs(*q.HourStartMs)}
	default:
		return [][2]int64{{GraphStartMs(nowMs), nowMs}}
	}
	var intervals [][2]int64
	for _, start := range starts {
		if start > nowMs {
			break
		}
		end := min(nowMs, SaturatingAddInt64(start, HourMs-1))
		if last := len(intervals) - 1; last >= 0 && start <= SaturatingAddInt64(intervals[last][1], 1) {
			intervals[last][1] = max(intervals[last][1], end)
		} else {
			intervals = append(intervals, [2]int64{start, end})
		}
	}
	return intervals
}

// SaturatingSubInt64 is Rust's i64::saturating_sub.
func SaturatingSubInt64(a, b int64) int64 {
	difference := a - b
	if (b > 0 && difference > a) || (b < 0 && difference < a) {
		if b > 0 {
			return math.MinInt64
		}
		return math.MaxInt64
	}
	return difference
}

// SaturatingAddInt64 is Rust's i64::saturating_add.
func SaturatingAddInt64(a, b int64) int64 {
	sum := a + b
	if (b > 0 && sum < a) || (b < 0 && sum > a) {
		if b > 0 {
			return math.MaxInt64
		}
		return math.MinInt64
	}
	return sum
}

// SaturatingMulInt64 is Rust's i64::saturating_mul.
func SaturatingMulInt64(a, b int64) int64 {
	if a == 0 || b == 0 {
		return 0
	}
	product := a * b
	if product/b != a || (a == -1 && b == math.MinInt64) || (b == -1 && a == math.MinInt64) {
		if (a < 0) != (b < 0) {
			return math.MinInt64
		}
		return math.MaxInt64
	}
	return product
}

// SaturatingAddUint64 is Rust's u64::saturating_add.
func SaturatingAddUint64(a, b uint64) uint64 {
	if a > math.MaxUint64-b {
		return math.MaxUint64
	}
	return a + b
}

// SaturatingMulUint64 is Rust's u64::saturating_mul.
func SaturatingMulUint64(a, b uint64) uint64 {
	if a != 0 && b > math.MaxUint64/a {
		return math.MaxUint64
	}
	return a * b
}

func (q *SessionUsageQuery) UnmarshalJSON(data []byte) error {
	type plain SessionUsageQuery
	return transcriptStrictDecode(data, (*plain)(q), false)
}

// HourlyUsage is one bar of the usage graph: the turns that completed in one
// clock hour.
type HourlyUsage struct {
	StartMs int64 `json:"start_ms"`
	// KnownCostUsdTicks is the sum of the costs that are known.
	KnownCostUsdTicks uint64 `json:"known_cost_usd_ticks"`
	// HasUnknownCost: some turn in the hour used a model that cannot be
	// priced, so the known sum is a lower bound.
	HasUnknownCost bool `json:"has_unknown_cost"`
}

func (h *HourlyUsage) UnmarshalJSON(data []byte) error {
	type plain HourlyUsage
	return transcriptStrictDecode(data, (*plain)(h), false)
}

// UnknownCost marks recorded tokens that cannot be priced: the model has no
// known rate, or its counters do not say how many tokens of each kind it
// used. It serializes as null, like Rust's unit struct.
type UnknownCost struct{}

func (UnknownCost) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

// CostUsdTicks is a token cost in 10^-10 USD, or why it cannot be known
// (Rust Result<u64, UnknownCost>). The zero value is a known cost of 0.
// Serialized as serde writes a Result: {"Ok":n} or {"Err":null}.
type CostUsdTicks struct {
	Ticks   uint64
	Unknown bool
}

func KnownCost(ticks uint64) CostUsdTicks { return CostUsdTicks{Ticks: ticks} }

func (c CostUsdTicks) MarshalJSON() ([]byte, error) {
	if c.Unknown {
		return transcriptMarshalMembers([]transcriptMember{{"Err", UnknownCost{}}})
	}
	return transcriptMarshalMembers([]transcriptMember{{"Ok", c.Ticks}})
}

func (c *CostUsdTicks) UnmarshalJSON(data []byte) error {
	members, err := transcriptObject(data)
	if err != nil {
		return err
	}
	if len(members) != 1 {
		return errors.New("invalid type: map, expected map with a single key")
	}
	if raw, ok := members["Ok"]; ok {
		var ticks uint64
		if err := json.Unmarshal(raw, &ticks); err != nil {
			return err
		}
		*c = CostUsdTicks{Ticks: ticks}
		return nil
	}
	if raw, ok := members["Err"]; ok {
		if string(raw) != "null" {
			return errors.New("invalid type, expected unit struct UnknownCost")
		}
		*c = CostUsdTicks{Unknown: true}
		return nil
	}
	for tag := range members {
		return transcriptUnknownVariant(tag, "Ok", "Err")
	}
	return nil
}

// AddCost adds cost to total; an unknown part makes the whole sum unknown.
func AddCost(total, cost CostUsdTicks) (CostUsdTicks, error) {
	if total.Unknown || cost.Unknown {
		return CostUsdTicks{Unknown: true}, nil
	}
	if total.Ticks > math.MaxUint64-cost.Ticks {
		return CostUsdTicks{}, errors.New("cost overflow")
	}
	return CostUsdTicks{Ticks: total.Ticks + cost.Ticks}, nil
}

// DescendingCost orders costs from highest to lowest, with unknown costs
// last. It returns a negative number when a sorts first.
func DescendingCost(a, b CostUsdTicks) int {
	switch {
	case a.Unknown && b.Unknown:
		return 0
	case a.Unknown:
		return 1
	case b.Unknown:
		return -1
	case a.Ticks > b.Ticks:
		return -1
	case a.Ticks < b.Ticks:
		return 1
	}
	return 0
}

type ModelUsageEstimate struct {
	Model  *string                      `json:"model"`
	Totals map[string]UsageCounterTotal `json:"totals"`
	// UnreportedTurns counts completed turns on this model whose usage was
	// missing, unspecified, or last-request-only. Their cost is unknown, so
	// CostUsdTicks is a lower bound: the known sum of full-turn reports,
	// never poisoned to unknown by them.
	UnreportedTurns uint64       `json:"unreported_turns" serde:"default"`
	CostUsdTicks    CostUsdTicks `json:"cost_usd_ticks"`
}

func (e *ModelUsageEstimate) UnmarshalJSON(data []byte) error {
	type plain ModelUsageEstimate
	return transcriptStrictDecode(data, (*plain)(e), false)
}

type SessionUsageEstimate struct {
	SessionID     string               `json:"session_id"`
	Title         string               `json:"title"`
	Profile       string               `json:"profile"`
	Suspended     bool                 `json:"suspended"`
	SubagentCount int                  `json:"subagent_count"`
	Models        []ModelUsageEstimate `json:"models"`
	Coverage      UsageCoverage        `json:"coverage"`
	// CostUsdTicks is the sum of Models; unknown when any model's cost is
	// unknown.
	CostUsdTicks CostUsdTicks `json:"cost_usd_ticks"`
}

func (e *SessionUsageEstimate) UnmarshalJSON(data []byte) error {
	type plain SessionUsageEstimate
	return transcriptStrictDecode(data, (*plain)(e), false)
}

// IsPartial: some turns in the period are still running or reported no
// full usage, so a known cost is a lower bound.
func (e *SessionUsageEstimate) IsPartial() bool {
	return e.Coverage.IsPartial()
}

type UsageAgentRole string

const (
	UsageAgentRolePrimary              UsageAgentRole = "primary"
	UsageAgentRoleOrchestrator         UsageAgentRole = "orchestrator"
	UsageAgentRoleSubtle               UsageAgentRole = "subtle"
	UsageAgentRoleStraightforward      UsageAgentRole = "straightforward"
	UsageAgentRoleOracle               UsageAgentRole = "oracle"
	UsageAgentRoleReviewer             UsageAgentRole = "reviewer"
	UsageAgentRoleSubagent             UsageAgentRole = "subagent"
	UsageAgentRoleUnclassifiedSubagent UsageAgentRole = "unclassified_subagent"
	UsageAgentRoleInternalGuardian     UsageAgentRole = "internal_guardian"
	UsageAgentRoleInternalCompaction   UsageAgentRole = "internal_compaction"
	UsageAgentRoleInternalUtility      UsageAgentRole = "internal_utility"
)

// UsageAgentRoleForInternalUse maps an internal-use purpose to the usage role
// its calls appear under.
func UsageAgentRoleForInternalUse(purpose InternalUsePurpose) UsageAgentRole {
	switch purpose {
	case InternalUseGuardian:
		return UsageAgentRoleInternalGuardian
	case InternalUseCompaction:
		return UsageAgentRoleInternalCompaction
	case InternalUseUtility:
		return UsageAgentRoleInternalUtility
	}
	panic("unclassified internal use purpose " + string(purpose))
}

// Label is the role's heading in the usage report, in the interface's
// language; only the terminal shows it.
func (r UsageAgentRole) Label() string {
	switch r {
	case UsageAgentRolePrimary:
		return l10n.T("Primary agents")
	case UsageAgentRoleOrchestrator:
		return l10n.T("Orchestrators")
	case UsageAgentRoleSubtle:
		return l10n.T("Subtle subagents")
	case UsageAgentRoleStraightforward:
		return l10n.T("Straightforward subagents")
	case UsageAgentRoleOracle:
		return l10n.T("Oracles")
	case UsageAgentRoleReviewer:
		return l10n.T("Reviewers")
	case UsageAgentRoleSubagent:
		return l10n.T("Other subagents")
	case UsageAgentRoleUnclassifiedSubagent:
		return l10n.T("Unclassified subagents")
	case UsageAgentRoleInternalGuardian:
		return InternalUseGuardian.Label()
	case UsageAgentRoleInternalCompaction:
		return InternalUseCompaction.Label()
	case UsageAgentRoleInternalUtility:
		return InternalUseUtility.Label()
	}
	panic(fmt.Sprintf("unclassified usage agent role %q", string(r)))
}

// Compare is UsageAgentRole's Ord: declaration order.
func (r UsageAgentRole) Compare(other UsageAgentRole) int {
	return cmp.Compare(r.usageAgentRoleOrder(), other.usageAgentRoleOrder())
}

// usageAgentRoleOrder is the Rust declaration order, which Ord follows.
func (r UsageAgentRole) usageAgentRoleOrder() int {
	switch r {
	case UsageAgentRolePrimary:
		return 0
	case UsageAgentRoleOrchestrator:
		return 1
	case UsageAgentRoleSubtle:
		return 2
	case UsageAgentRoleStraightforward:
		return 3
	case UsageAgentRoleOracle:
		return 4
	case UsageAgentRoleReviewer:
		return 5
	case UsageAgentRoleSubagent:
		return 6
	case UsageAgentRoleUnclassifiedSubagent:
		return 7
	case UsageAgentRoleInternalGuardian:
		return 8
	case UsageAgentRoleInternalCompaction:
		return 9
	case UsageAgentRoleInternalUtility:
		return 10
	}
	panic(fmt.Sprintf("unclassified usage agent role %q", string(r)))
}

type AgentUsageEstimate struct {
	Role         UsageAgentRole       `json:"role"`
	Models       []ModelUsageEstimate `json:"models"`
	CostUsdTicks CostUsdTicks         `json:"cost_usd_ticks"`
}

func (e *AgentUsageEstimate) UnmarshalJSON(data []byte) error {
	type plain AgentUsageEstimate
	return transcriptStrictDecode(data, (*plain)(e), false)
}

// ProfileUsageEstimate is the usage of the turns recorded on one profile,
// whichever parent or sub-agent ran them. The zero value is Rust's Default.
type ProfileUsageEstimate struct {
	// Profile is the profile each turn recorded when it started; nil for
	// turns that recorded none.
	Profile *string `json:"profile"`
	// Coverage is counted exactly as a session's coverage, over this
	// profile's turns, so Coverage.IsPartial() says whether the cost is a
	// lower bound.
	Coverage UsageCoverage `json:"coverage"`
	// CostUsdTicks is the sum of the turns' model costs; unknown when any is
	// unknown.
	CostUsdTicks CostUsdTicks `json:"cost_usd_ticks"`
}

func (e *ProfileUsageEstimate) UnmarshalJSON(data []byte) error {
	type plain ProfileUsageEstimate
	return transcriptStrictDecode(data, (*plain)(e), false)
}

// ProfileQuotaUsage is how much of one profile's unscoped weekly quota was
// consumed during the report's span, as the daemon read it from the
// profile's quota history. Not a dollar value: it never converts API cost to
// quota.
type ProfileQuotaUsage struct {
	Profile string `json:"profile"`
	// NoAllowance distinguishes a recorded API or unsupported quota
	// response from a subscription whose consumption is unknown.
	NoAllowance bool `json:"no_allowance,omitempty" serde:"default"`
	// ConsumedBasisPoints: 10,000 is all of one weekly allowance. An
	// estimate from the probes the history holds. Nil when no part of the
	// span could be measured.
	ConsumedBasisPoints *uint64 `json:"consumed_basis_points"`
	CoveredSeconds      *uint64 `json:"covered_seconds,omitempty"`
	// Partial: the probes did not cover the whole span (no reading before
	// the start or after the end, a reset whose earlier use was lost, or an
	// interval that could not be read), so the figure covers only part of
	// it.
	Partial bool `json:"partial" serde:"default"`
	// MonthlyPriceUsd is the plan price when a single price applies.
	MonthlyPriceUsd *uint32 `json:"monthly_price_usd"`
	// PlanWeights preserves the interval prices when a profile changed
	// plans during the selected hours. The raw counters above still apply
	// when the provider has to use equal weights.
	PlanWeights *QuotaPlanWeights `json:"plan_weights,omitempty" serde:"default"`
}

// QuotaPlanWeights sums monthly price times consumption and coverage.
// Divide both by the profile's covered seconds before pooling profiles.
type QuotaPlanWeights struct {
	PriceBasisPoints float64 `json:"price_basis_points"`
	PriceSeconds     float64 `json:"price_seconds"`
}

func (u *ProfileQuotaUsage) UnmarshalJSON(data []byte) error {
	type plain ProfileQuotaUsage
	return transcriptStrictDecode(data, (*plain)(u), false)
}

// InternalInferenceUsageEstimate is Mjolnir's own model usage (Guardian
// reviews, handoff summaries, utility work) grouped by the profile it spent
// and the purpose, with model totals inside.
type InternalInferenceUsageEstimate struct {
	Profile      string               `json:"profile"`
	Purpose      InternalUsePurpose   `json:"purpose"`
	Calls        uint64               `json:"calls"`
	Models       []ModelUsageEstimate `json:"models"`
	CostUsdTicks CostUsdTicks         `json:"cost_usd_ticks"`
}

func (e *InternalInferenceUsageEstimate) UnmarshalJSON(data []byte) error {
	type plain InternalInferenceUsageEstimate
	return transcriptStrictDecode(data, (*plain)(e), false)
}

// ProfileQuotaProjection is one quota window's burn-rate projection,
// computed when quota refreshes.
type ProfileQuotaProjection struct {
	ProfileID                       string   `json:"profile_id"`
	WindowLabel                     string   `json:"window_label"`
	IsShortWindow                   bool     `json:"is_short_window" serde:"default"`
	IsWeeklyWindow                  *bool    `json:"is_weekly_window,omitempty"`
	RemainingPercent                uint8    `json:"remaining_percent"`
	ResetsAtEpochSeconds            *int64   `json:"resets_at_epoch_seconds"`
	ObservedPctPerHour              *float64 `json:"observed_pct_per_hour"`
	SustainablePctPerHour           *float64 `json:"sustainable_pct_per_hour"`
	PaceRatio                       *float64 `json:"pace_ratio"`
	ProjectedExhaustionEpochSeconds *int64   `json:"projected_exhaustion_epoch_seconds"`
	// ReservedPercent is the weekly percentage points reserved for
	// subscription-only roles on this profile's physical pool at the last
	// telemetry refresh. Nil for short windows, unreserved pools, and older
	// daemons (additive wire field).
	ReservedPercent *uint8 `json:"reserved_percent,omitempty"`
}

// MarshalJSON writes the f64 members as serde_json does, always with a
// decimal point or an exponent.
func (p ProfileQuotaProjection) MarshalJSON() ([]byte, error) {
	optionalFloat := func(value *float64) any {
		if value == nil {
			return nil
		}
		return *value
	}
	optionalInt := func(value *int64) any {
		if value == nil {
			return nil
		}
		return *value
	}
	object := jsonvalue.Object{
		{Key: "profile_id", Value: p.ProfileID},
		{Key: "window_label", Value: p.WindowLabel},
	}
	// skip_serializing_if = "std::ops::Not::not"
	if p.IsShortWindow {
		object = append(object, jsonvalue.Member{Key: "is_short_window", Value: true})
	}
	// skip_serializing_if = "Option::is_none"
	if p.IsWeeklyWindow != nil {
		object = append(object, jsonvalue.Member{Key: "is_weekly_window", Value: *p.IsWeeklyWindow})
	}
	object = append(object, jsonvalue.Object{
		{Key: "remaining_percent", Value: p.RemainingPercent},
		{Key: "resets_at_epoch_seconds", Value: optionalInt(p.ResetsAtEpochSeconds)},
		{Key: "observed_pct_per_hour", Value: optionalFloat(p.ObservedPctPerHour)},
		{Key: "sustainable_pct_per_hour", Value: optionalFloat(p.SustainablePctPerHour)},
		{Key: "pace_ratio", Value: optionalFloat(p.PaceRatio)},
		{Key: "projected_exhaustion_epoch_seconds", Value: optionalInt(p.ProjectedExhaustionEpochSeconds)},
	}...)
	// skip_serializing_if = "Option::is_none"
	if p.ReservedPercent != nil {
		object = append(object, jsonvalue.Member{Key: "reserved_percent", Value: *p.ReservedPercent})
	}
	return jsonvalue.Marshal(object)
}

func (p *ProfileQuotaProjection) UnmarshalJSON(data []byte) error {
	type plain ProfileQuotaProjection
	return transcriptStrictDecode(data, (*plain)(p), false)
}

type ProfileRoleUsageEstimate struct {
	Profile      *string              `json:"profile"`
	Role         UsageAgentRole       `json:"role"`
	Models       []ModelUsageEstimate `json:"models"`
	CostUsdTicks CostUsdTicks         `json:"cost_usd_ticks"`
}

func (e *ProfileRoleUsageEstimate) UnmarshalJSON(data []byte) error {
	type plain ProfileRoleUsageEstimate
	return SerdeDecodeStruct(data, (*plain)(e), false)
}

type RoleAssignmentChange struct {
	ID          int64  `json:"id"`
	ChangedAtMs int64  `json:"changed_at_ms"`
	Summary     string `json:"summary"`
}

func (c *RoleAssignmentChange) UnmarshalJSON(data []byte) error {
	type plain RoleAssignmentChange
	return SerdeDecodeStruct(data, (*plain)(c), false)
}

type SessionUsageReport struct {
	// SinceMs and UntilMs are the enclosing bounds of the selected hours;
	// gaps do not contribute usage.
	SinceMs int64 `json:"since_ms"`
	UntilMs int64 `json:"until_ms"`
	// Hours has one bar per hour the graph shows, oldest first, for the
	// same profile and suspended filters but regardless of the selected hour.
	Hours []HourlyUsage `json:"hours" serde:"default"`
	// Profiles lists names with activity in the selected hours before profile
	// filtering. The daemon adds configured profiles and selected quota history.
	Profiles         []string               `json:"profiles"`
	ProfileProviders map[string]string      `json:"profile_providers,omitempty" serde:"default"`
	Sessions         []SessionUsageEstimate `json:"sessions"`
	// AgentUsage is filtered model totals grouped by each session's
	// retained role. Children destroyed before kind retention was introduced
	// remain unclassified.
	AgentUsage []AgentUsageEstimate `json:"agent_usage" serde:"default"`
	// ProfileUsage is the same turns grouped by the profile each was
	// recorded on, which can differ from its parent session's profile.
	ProfileUsage     []ProfileUsageEstimate     `json:"profile_usage" serde:"default"`
	ProfileRoleUsage []ProfileRoleUsageEstimate `json:"profile_role_usage,omitempty" serde:"default"`
	RoleChanges      []RoleAssignmentChange     `json:"role_changes,omitempty" serde:"default"`
	// QuotaUsage is the weekly quota consumed in the selected intervals,
	// filled by the daemon.
	QuotaUsage []ProfileQuotaUsage `json:"quota_usage" serde:"default"`
	// LiveQuotaUsage limits forecast rates to the login behind each balance.
	LiveQuotaUsage   map[string]ProfileQuotaUsage `json:"live_quota_usage,omitempty" serde:"default"`
	QuotaProjections []ProfileQuotaProjection     `json:"quota_projections,omitempty" serde:"default"`
	// InternalUsage is Mjolnir's own model calls (Guardian, handoff
	// summaries, utility work) in the selected intervals, grouped by the
	// profile and purpose that spent them.
	InternalUsage []InternalInferenceUsageEstimate `json:"internal_usage,omitempty" serde:"default"`
	// CostUsdTicks is the sum of Sessions; unknown when any session's cost
	// is unknown.
	CostUsdTicks CostUsdTicks `json:"cost_usd_ticks"`
}

func (r *SessionUsageReport) UnmarshalJSON(data []byte) error {
	type plain SessionUsageReport
	return transcriptStrictDecode(data, (*plain)(r), false)
}
