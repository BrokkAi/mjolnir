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
	Catalogs       *core.ModelCatalogs
	ProfileBilling map[string]wiretypes.QuotaBilling
}

func newValuation() *core.ValuationMetadata {
	return &core.ValuationMetadata{PricingSchedule: core.PricingScheduleLabel, PricingBasis: core.PricingBasisAPIList, Exclusions: core.PricingEstimateExclusions()}
}

type usageValuationAcc struct {
	metadata *core.ValuationMetadata
	pricing  UsagePricingContext
}

// add values a full-turn report. Source 1 is provider, 2 is an estimate,
// and 0 is unknown. Provider session-cumulative totals never enter this path.
func (a *usageValuationAcc) add(usage *core.TokenUsage, selection core.UsageSelection, profile *string) (uint64, int, error) {
	sources := &a.metadata.CostSources
	if usage.ProviderDetails != nil && usage.ProviderDetails.Cost != nil && !usage.ProviderDetails.Cost.IsPartial {
		ticks := usage.ProviderDetails.Cost.UsdTicks
		if sources.ProviderUsdTicks > math.MaxUint64-ticks {
			return 0, 0, errors.New("provider cost overflow")
		}
		sources.ProviderUsdTicks += ticks
		sources.ProviderTurns++
		return ticks, 1, nil
	}
	var groups usageGroups
	if err := attribute(usage, selection, &groups); err != nil {
		return 0, 0, err
	}
	var sum uint64
	known, alias := len(groups) > 0, false
	for _, group := range groups {
		model := group.selection.Model
		if model != nil && a.pricing.Catalogs != nil {
			priced := a.pricing.Catalogs.PricedModel(profile, *model)
			if priced != *model {
				alias = true
			}
			model = &priced
		}
		ticks, err := estimateModelCost(usage, model, group.totals)
		if err != nil {
			return 0, 0, err
		}
		if ticks == nil {
			known = false
			continue
		}
		if sum > math.MaxUint64-*ticks {
			return 0, 0, errors.New("turn cost overflow")
		}
		sum += *ticks
	}
	if !known {
		sources.MissingCostTurns++
		return 0, 0, nil
	}
	if sources.EstimatedUsdTicks > math.MaxUint64-sum {
		return 0, 0, errors.New("estimated cost overflow")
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
	default:
		assumptions.BillingUnknownTurns++
	}
	return sum, 2, nil
}
