package store

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestUsageValuationProviderAndBilling(t *testing.T) {
	model, profile := "gpt-5.6-sol", "sub"
	pricing := UsagePricingContext{ProfileBilling: map[string]wiretypes.QuotaBilling{"sub": wiretypes.QuotaBillingSubscription, "api": wiretypes.QuotaBillingUsage}}
	meta := newValuation()
	acc := usageValuationAcc{metadata: meta, pricing: pricing}
	usage := &core.TokenUsage{Scope: core.UsageScopeTurn, InputTokens: 10, OutputTokens: 5, TotalTokens: 15, ProviderDetails: &core.ProviderTurnUsage{Cost: &core.ProviderTurnCost{}}}
	selection := core.UsageSelection{Model: &model}
	if value, err := acc.add(usage, selection, &profile, nil); err != nil || value.cost != 0 || value.source != turnCostProvider {
		t.Fatalf("provider zero: %d %d %v", value.cost, value.source, err)
	}
	if meta.Assumptions.SubscriptionAPIEquivalentTurns != 0 {
		t.Fatal("provider cost counted as subscription estimate")
	}
	usage.ProviderDetails.Cost.IsPartial = true
	if value, err := acc.add(usage, selection, &profile, nil); err != nil || value.source != turnCostEstimated {
		t.Fatalf("partial fallback: %d %v", value.source, err)
	}
	profile = "api"
	if value, err := acc.add(usage, selection, &profile, nil); err != nil || value.source != turnCostEstimated {
		t.Fatalf("API estimate: %d %v", value.source, err)
	}
	profile = "removed"
	if value, err := acc.add(usage, selection, &profile, nil); err != nil || value.source != turnCostEstimated {
		t.Fatalf("unknown billing: %d %v", value.source, err)
	}
	a := meta.Assumptions
	if a.SubscriptionAPIEquivalentTurns != 1 || a.BillingUnknownTurns != 1 || a.RequestedModelFallbackTurns != 3 || len(a.SubscriptionProfiles) != 1 || a.SubscriptionProfiles[0] != "sub" {
		t.Fatalf("assumptions: %+v", a)
	}
}

func TestUsageValuationAliasAndFallbackOnlyWhenEstimated(t *testing.T) {
	profile, model := "claude", "opus"
	catalogs := core.ModelCatalogs{"claude": {{Value: "opus", Name: "Opus 5.5"}}}
	meta := newValuation()
	acc := usageValuationAcc{metadata: meta, pricing: UsagePricingContext{Catalogs: &catalogs}}
	usage := &core.TokenUsage{Scope: core.UsageScopeTurn, InputTokens: 10, OutputTokens: 5, TotalTokens: 15}
	if value, err := acc.add(usage, core.UsageSelection{Model: &model}, &profile, nil); err != nil || value.source != turnCostEstimated {
		t.Fatalf("estimate: %d %v", value.source, err)
	}
	if meta.Assumptions.CatalogAliasRepricedTurns != 1 || meta.Assumptions.RequestedModelFallbackTurns != 1 || meta.Assumptions.BillingUnknownTurns != 1 {
		t.Fatalf("assumptions: %+v", meta.Assumptions)
	}
	cost := core.ProviderTurnCostFromUsdTicks(0, false)
	usage.ProviderDetails = &core.ProviderTurnUsage{Cost: &cost}
	if value, err := acc.add(usage, core.UsageSelection{Model: &model}, &profile, nil); err != nil || value.source != turnCostProvider {
		t.Fatalf("provider: %d %v", value.source, err)
	}
	if meta.Assumptions.CatalogAliasRepricedTurns != 1 || meta.Assumptions.RequestedModelFallbackTurns != 1 {
		t.Fatalf("provider altered assumptions: %+v", meta.Assumptions)
	}
}

func TestUsageValuationMergeDeduplicatesProfiles(t *testing.T) {
	a, b := newValuation(), newValuation()
	a.Assumptions.SubscriptionProfiles = []string{"z", "a"}
	a.Assumptions.SubscriptionAPIEquivalentTurns = 2
	b.Assumptions.SubscriptionProfiles = []string{"a", "b"}
	b.Assumptions.SubscriptionAPIEquivalentTurns = 2
	target := core.UsageSummary{Valuation: a}
	source := core.UsageSummary{Valuation: b}
	if err := mergeSummary(&target, &source); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(target.Valuation.Assumptions.SubscriptionProfiles, []string{"a", "b", "z"}) || target.Valuation.Assumptions.SubscriptionAPIEquivalentTurns != 4 {
		t.Fatalf("merged: %+v", target.Valuation)
	}
}
