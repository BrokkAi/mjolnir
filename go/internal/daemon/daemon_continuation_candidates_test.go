package daemon

import (
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestQuotaMoveCandidatesFilterModelHealthAndKeepUsagePricedLast(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{}
	var candidates []accounts.SubagentCandidate
	for _, id := range []string{"source", "api", "healthy", "unknown", "paid", "empty", "unhealthy", "other", "wrong-model", "windowed"} {
		kind := core.HarnessKindCodex
		if id == "other" {
			kind = core.HarnessKindClaude
		}
		profile := core.NewHarnessProfile(kind, "")
		profile.Enabled = true
		config.Profiles[id] = profile
		model := "model"
		if id == "wrong-model" {
			model = "another-model"
		}
		c := accounts.SubagentCandidate{ProfileID: id, Harness: kind, Choices: core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: 1}, MayConsumeCredits: true, Unhealthy: map[string]accounts.Unhealthy{}}
		if id == "unhealthy" {
			c.Unhealthy["model"] = accounts.Unhealthy{Until: time.Now().Add(time.Minute), Message: "quota"}
		}
		switch id {
		case "api":
			c.Quota.Kind = accounts.CandidateQuotaUsagePriced
		case "unknown":
			c.Quota.Kind = accounts.CandidateQuotaUnknown
		default:
			pct := uint8(10)
			label := "Week"
			if id == "paid" || id == "empty" || id == "unhealthy" {
				pct = 0
			}
			if id == "windowed" {
				pct = 90
				label = "5h"
			}
			c.Quota = accounts.CandidateQuota{Kind: accounts.CandidateQuotaSubscription, Windows: []wiretypes.QuotaWindow{{Label: label, RemainingPercent: &pct}}}
			if id == "paid" || id == "unhealthy" {
				c.Quota.PaidCredits = wiretypes.NewPaidCreditsLimited(75)
			}
		}
		candidates = append(candidates, c)
	}
	ordered := wrapDestinations(eligibleDestinations(&config, "source", core.HarnessKindCodex, "model", candidates, 1), "model")
	category := "primary"
	telemetry := accounts.NewQuotaTelemetryStore().Snapshot()
	err := accounts.DrawScheduledCandidates(&ordered, &accounts.SchedulingContext{Placement: accounts.PlacementTopLevel, Category: &category, Telemetry: &telemetry, PowerRanking: accounts.PowerRankingSnapshotBaseline(), NowSeconds: 1})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, c := range ordered {
		ids = append(ids, c.candidate.ProfileID)
	}
	if len(ids) != 5 {
		t.Fatalf("ids = %v, want 5", ids)
	}
	if !slices.Contains(ids[:2], "healthy") || !slices.Contains(ids[:2], "windowed") || ids[2] != "unknown" {
		t.Fatalf("ids = %v", ids)
	}
	last := slices.Clone(ids[3:])
	slices.Sort(last)
	if !slices.Equal(last, []string{"api", "paid"}) {
		t.Fatalf("usage-priced = %v", last)
	}
}

func TestWrapDestinationsCanonicalizesLaunchModelIdentity(t *testing.T) {
	launchValue := "opus"
	candidates := []accounts.SubagentCandidate{{
		ProfileID: "claude-2",
		Harness:   core.HarnessKindClaude,
		Choices: core.ProfileConfig{
			Model:      &launchValue,
			Models:     []core.SessionConfigChoice{{Value: "opus", Name: "Opus 5.5"}},
			ObservedAt: 1,
		},
	}}
	wrapped := wrapDestinations(candidates, launchValue)
	if len(wrapped) != 1 || wrapped[0].AsScheduledCandidate().Model != "claude-opus-5-5" {
		t.Fatalf("wrapped scheduled model = %+v, want claude-opus-5-5", wrapped)
	}
}
