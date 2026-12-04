// Port of mj-tui/src/dashboard_sessions.rs tests (verdict_tests).

package tui

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Hard-won: e569a20c5: unread output hid working sessions.
func TestUnreadNeverMasksServedPersonFacingAttention(t *testing.T) {
	dashboard := NewDashboardState(
		core.DefaultConfig(),
		core.StateState{Version: core.StateVersion},
		map[string]client.ProfileQuota{},
	)
	*dashboard.sessionDetails.Mut() = map[string]*SessionDetail{
		"session": {unreadAgentMessages: 1},
	}
	for _, check := range []struct {
		served   core.SessionAttention
		expected AttentionLevel
	}{
		{core.SessionAttentionNeedsInput, AttentionLevelWaiting},
		{core.SessionAttentionImportant, AttentionLevelImportant},
		{core.SessionAttentionWorking, AttentionLevelWorking},
		{core.SessionAttentionInactive, AttentionLevelInactive},
		{core.SessionAttentionUnread, AttentionLevelUnread},
		{core.SessionAttentionIdle, AttentionLevelIdle},
	} {
		served := core.NewSnapshotMap[string, core.SessionAttention]()
		served.Insert("session", check.served)
		dashboard.SetSessionAttention(served)
		if got := presentationAttention(dashboard, "session"); got != check.expected {
			t.Fatalf("served %s: attention = %v, want %v", check.served, got, check.expected)
		}
	}
}

func TestDashboardPredictionRanksUsagePricedAheadOfReserveFloorSubscription(t *testing.T) {
	dashboard := NewDashboardState(
		core.DefaultConfig(),
		core.StateState{Version: core.StateVersion},
		map[string]client.ProfileQuota{},
	)
	subReport := func(profileID string, remaining uint8) client.ProfileQuota {
		duration := int64(7 * 86_400)
		return client.ProfileQuota{
			ProfileID: profileID,
			Harness:   core.HarnessKindCodex,
			Windows: []client.QuotaWindow{{
				Label:            "Week",
				RemainingPercent: &remaining,
				DurationSeconds:  &duration,
			}},
			RefreshedAtEpochSeconds: 100,
		}
	}
	apiLabel := client.APILabel
	dashboard.quotas["sub-floor"] = subReport("sub-floor", 1)
	dashboard.quotas["dsf"] = client.ProfileQuota{
		ProfileID:               "dsf",
		Harness:                 core.HarnessKindDsh,
		Windows:                 []client.QuotaWindow{},
		Extra:                   &apiLabel,
		RefreshedAtEpochSeconds: 100,
	}
	if got, ok := dashboard.predictedProfileForCandidates([]string{"sub-floor", "dsf"}); !ok || got != "dsf" {
		t.Fatalf("prediction = %q, %v", got, ok)
	}
	dashboard.quotas["sub-safe"] = subReport("sub-safe", 50)
	if got, ok := dashboard.predictedProfileForCandidates([]string{"sub-floor", "dsf", "sub-safe"}); !ok || got != "sub-safe" {
		t.Fatalf("prediction = %q, %v", got, ok)
	}
	dashboard.quotas["sub-more"] = subReport("sub-more", 90)
	candidates := []string{"sub-safe", "sub-more"}
	if got, ok := dashboard.predictedProfileForCandidates(candidates); !ok || got != "sub-more" {
		t.Fatalf("prediction = %q, %v", got, ok)
	}
	dashboard.QuotaPreferred["sub-safe"] = struct{}{}
	if got, ok := dashboard.predictedProfileForCandidates(candidates); !ok || got != "sub-safe" {
		t.Fatalf("prediction = %q, %v", got, ok)
	}
	// A preference never promotes an exhausted tier over usable headroom.
	dashboard.QuotaPreferred = map[string]struct{}{"sub-floor": {}}
	if got, ok := dashboard.predictedProfileForCandidates([]string{"sub-floor", "sub-more"}); !ok || got != "sub-more" {
		t.Fatalf("prediction = %q, %v", got, ok)
	}
}
