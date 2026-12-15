package store

import (
	"errors"
	"math"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// UsagePricingContext is a point-in-time snapshot of pricing inputs.
type UsagePricingContext struct {
	Targets        map[string]core.TargetTemplate
	Catalogs       *core.ModelCatalogs
	ProfileBilling map[string]wiretypes.QuotaBilling
	ProfileHarness map[string]core.HarnessKind
}

func (p UsagePricingContext) compatibleProfile(profile, harness *string) *string {
	if profile != nil && harness != nil {
		if current, ok := p.ProfileHarness[*profile]; ok && current.ID() != *harness {
			return nil
		}
	}
	return profile
}

func newValuation() *core.ValuationMetadata {
	return &core.ValuationMetadata{PricingSchedule: core.PricingScheduleLabel, PricingBasis: core.PricingBasisAPIList, Exclusions: core.PricingEstimateExclusions()}
}

type usageValuationAcc struct {
	metadata *core.ValuationMetadata
	pricing  UsagePricingContext
}

// turnModelResolver prices the recorded launch alias through its snapshot.
// Only turns predating snapshots need the current catalog.
func turnModelResolver(catalogs *core.ModelCatalogs, profile, launch, identity *string) func(*string) *string {
	if resolve := snapshotBreakdownResolver(launch, identity); resolve != nil {
		return resolve
	}
	return func(model *string) *string {
		if catalogs == nil || model == nil {
			return model
		}
		priced := catalogs.PricedModel(profile, *model)
		return &priced
	}
}

type turnCostSource uint8

const (
	turnCostUnknown turnCostSource = iota
	turnCostProvider
	turnCostEstimated
)

type turnValuation struct {
	cost   uint64
	source turnCostSource
	groups usageGroups
}

func addFullTurn(summary *core.UsageSummary, pricing UsagePricingContext, usage *core.TokenUsage, selection core.UsageSelection, profile, identity *string) (turnValuation, error) {
	summary.Coverage.FullTurnReports++
	if err := addCounters(summary.Totals, counters(usage)); err != nil {
		return turnValuation{}, err
	}
	acc := usageValuationAcc{metadata: summary.Valuation, pricing: pricing}
	value, err := acc.add(usage, selection, profile, identity)
	if err != nil {
		return turnValuation{}, err
	}
	switch value.source {
	case turnCostProvider:
		summary.Coverage.ProviderCostTurns++
	case turnCostEstimated:
		summary.Coverage.EstimatedCostTurns++
	case turnCostUnknown:
		summary.Coverage.MissingCostTurns++
	}
	if summary.TurnCostUsdTicks > math.MaxUint64-value.cost {
		return turnValuation{}, errors.New("turn cost overflow")
	}
	summary.TurnCostUsdTicks += value.cost
	return value, nil
}

// add attributes counters once and keeps the component estimates that made
// up the full turn. A partial estimate contributes no cost to any model.
func (a *usageValuationAcc) add(usage *core.TokenUsage, selection core.UsageSelection, profile, identity *string) (turnValuation, error) {
	var groups usageGroups
	if err := attribute(usage, selection, &groups); err != nil {
		return turnValuation{}, err
	}
	sources := &a.metadata.CostSources
	if usage.ProviderDetails != nil && usage.ProviderDetails.Cost != nil && !usage.ProviderDetails.Cost.IsPartial {
		ticks := usage.ProviderDetails.Cost.UsdTicks
		if sources.ProviderUsdTicks > math.MaxUint64-ticks {
			return turnValuation{}, errors.New("provider cost overflow")
		}
		sources.ProviderUsdTicks += ticks
		sources.ProviderTurns++
		return turnValuation{cost: ticks, source: turnCostProvider, groups: groups}, nil
	}
	if usage.ProviderDetails != nil && usage.ProviderDetails.Cost != nil {
		sources.PartialProviderCostTurns++
	}
	resolve := turnModelResolver(a.pricing.Catalogs, profile, selection.Model, identity)
	var sum uint64
	known, alias := len(groups) > 0, false
	for i := range groups {
		group := &groups[i]
		model := resolve(group.selection.Model)
		if model != nil && group.selection.Model != nil && *model != *group.selection.Model {
			alias = true
		}
		ticks, err := estimateModelCost(usage, model, group.totals)
		if err != nil {
			return turnValuation{}, err
		}
		if ticks == nil {
			known = false
			continue
		}
		if sum > math.MaxUint64-*ticks {
			return turnValuation{}, errors.New("turn cost overflow")
		}
		group.estimatedTicks = *ticks
		sum += *ticks
	}
	if !known {
		sources.MissingCostTurns++
		return turnValuation{source: turnCostUnknown, groups: groups}, nil
	}
	if sources.EstimatedUsdTicks > math.MaxUint64-sum {
		return turnValuation{}, errors.New("estimated cost overflow")
	}
	sources.EstimatedUsdTicks += sum
	sources.EstimatedTurns++
	assumptions := &a.metadata.Assumptions
	if alias {
		assumptions.CatalogAliasRepricedTurns++
	}
	if (usage.ProviderDetails == nil || len(usage.ProviderDetails.ModelUsage) == 0) && selection.Model != nil {
		assumptions.RequestedModelFallbackTurns++
	}
	billing := wiretypes.QuotaBillingUnknown
	if profile != nil {
		if value, ok := a.pricing.ProfileBilling[*profile]; ok {
			billing = value
		}
	}
	switch billing {
	case wiretypes.QuotaBillingSubscription:
		assumptions.SubscriptionAPIEquivalentTurns++
		if profile != nil && !slices.Contains(assumptions.SubscriptionProfiles, *profile) {
			assumptions.SubscriptionProfiles = append(assumptions.SubscriptionProfiles, *profile)
			slices.Sort(assumptions.SubscriptionProfiles)
		}
	case wiretypes.QuotaBillingUsage:
		assumptions.UsageBilledTurns++
	default:
		assumptions.BillingUnknownTurns++
	}
	return turnValuation{cost: sum, source: turnCostEstimated, groups: groups}, nil
}
