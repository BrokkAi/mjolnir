package core

import (
	"encoding/json"
	"time"
)

type UsageRollupQuery struct {
	Project    *string    `json:"project,omitempty"`
	Workspace  *string    `json:"workspace,omitempty"`
	Provider   *string    `json:"provider,omitempty"`
	Profile    *string    `json:"profile,omitempty"`
	Since      *string    `json:"since,omitempty"`
	Until      *string    `json:"until,omitempty"`
	SinceTime  *time.Time `json:"-"`
	UntilTime  *time.Time `json:"-"`
	Top        int        `json:"top"`
	ActiveOnly bool       `json:"active_only,omitempty"`
	Details    bool       `json:"details,omitempty"`
}

type UsageRollupSession struct {
	SessionID                 string                       `json:"session_id"`
	Title                     string                       `json:"title"`
	State                     *SessionState                `json:"state,omitempty"`
	OperationalSessionPresent bool                         `json:"operational_session_present"`
	Project                   *string                      `json:"project,omitempty"`
	WorkspaceID               *string                      `json:"workspace_id,omitempty"`
	WorkspaceName             *string                      `json:"workspace_name,omitempty"`
	SubagentCount             uint64                       `json:"subagent_count"`
	Totals                    map[string]UsageCounterTotal `json:"totals"`
	Coverage                  UsageCoverage                `json:"coverage"`
	TurnCostUsdTicks          uint64                       `json:"turn_cost_usd_ticks"`
	HasKnownCost              bool                         `json:"has_known_cost"`
	IsLowerBound              bool                         `json:"is_lower_bound"`
	Valuation                 ValuationMetadata            `json:"valuation"`
}

func (s UsageRollupSession) MarshalJSON() ([]byte, error) {
	type plain UsageRollupSession
	s.Totals = storageNonNilMap(s.Totals)
	s.Valuation.Exclusions = storageNonNilSlice(s.Valuation.Exclusions)
	return json.Marshal(plain(s))
}

type UsageRollupModel struct {
	Model             *string                      `json:"model"`
	Effort            *string                      `json:"effort,omitempty"`
	UnsplitProvider   bool                         `json:"unsplit_provider,omitempty"`
	Totals            map[string]UsageCounterTotal `json:"totals"`
	ProviderUsdTicks  uint64                       `json:"provider_usd_ticks,omitempty"`
	EstimatedUsdTicks uint64                       `json:"estimated_usd_ticks,omitempty"`
	TurnCostUsdTicks  uint64                       `json:"turn_cost_usd_ticks"`
	PricedTurns       uint64                       `json:"priced_turns"`
}

func (m UsageRollupModel) MarshalJSON() ([]byte, error) {
	type plain UsageRollupModel
	m.Totals = storageNonNilMap(m.Totals)
	return json.Marshal(plain(m))
}

type UsageRollupReport struct {
	// Lifetime session amounts are separate from per-turn USD ticks and
	// cannot be attributed to a time window or individual turn selection.
	CumulativeProviderCosts     map[string]float64           `json:"cumulative_provider_costs,omitempty"`
	Query                       UsageRollupQuery             `json:"query"`
	SessionCount                uint64                       `json:"session_count"`
	DestroyedSessionCount       uint64                       `json:"destroyed_session_count"`
	UnknownCostSessions         uint64                       `json:"unknown_cost_sessions"`
	UnresolvedProviderTurns     uint64                       `json:"unresolved_provider_turns,omitempty"`
	CurrentProfileProviderTurns uint64                       `json:"current_profile_provider_turns,omitempty"`
	UnresolvedProjectRoots      uint64                       `json:"unresolved_project_roots,omitempty"`
	Totals                      map[string]UsageCounterTotal `json:"totals"`
	Coverage                    UsageCoverage                `json:"coverage"`
	TurnCostUsdTicks            uint64                       `json:"turn_cost_usd_ticks"`
	HasKnownCost                bool                         `json:"has_known_cost"`
	IsLowerBound                bool                         `json:"is_lower_bound"`
	Valuation                   ValuationMetadata            `json:"valuation"`
	Sessions                    []UsageRollupSession         `json:"sessions"`
	ByModel                     []UsageRollupModel           `json:"by_model"`
}

func (r UsageRollupReport) MarshalJSON() ([]byte, error) {
	type plain UsageRollupReport
	r.Totals = storageNonNilMap(r.Totals)
	r.Sessions = storageNonNilSlice(r.Sessions)
	r.ByModel = storageNonNilSlice(r.ByModel)
	r.Valuation.Exclusions = storageNonNilSlice(r.Valuation.Exclusions)
	return json.Marshal(plain(r))
}
