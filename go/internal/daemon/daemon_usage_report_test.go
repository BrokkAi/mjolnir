package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestUsageReportReadsDisabledProfileHistoryWithoutPoller(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	config := core.DefaultConfig()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	request := accounts.QuotaRefreshRequestForProfile("work", &profile, currentDirectory())
	now := core.EpochMillis() / 1000
	reset, duration, price := now+86400, int64(604800), uint32(100)
	for i, pct := range []uint8{90, 85} {
		observation := wiretypes.ProfileQuota{
			ProfileID: "work", Harness: profile.Kind, MonthlyPriceUsd: &price,
			RefreshedAtEpochSeconds: uint64(now - 600 + int64(i)*300),
			Windows:                 []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &pct, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}},
		}
		if err := store.SaveQuotaReport(request.CacheIdentity(), &observation); err != nil {
			t.Fatal(err)
		}
	}
	profile.Enabled = false
	config.Profiles["work"] = profile
	catalog := profilecatalog.NewProfileCatalog(t.Context())
	catalog.SyncNow(t.Context(), &config)
	state := testRuntimeStateWith(t, controller.Controller{Config: config})
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	provider := profile.QuotaProvider().DisplayName()
	report, err := backend.UsageReport(t.Context(), core.SessionUsageQuery{Provider: &provider})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.QuotaUsage) != 1 || report.QuotaUsage[0].Profile != "work" {
		t.Fatalf("quota usage = %+v", report.QuotaUsage)
	}
	q := report.QuotaUsage[0]
	if q.ConsumedBasisPoints == nil || *q.ConsumedBasisPoints != 500 || q.MonthlyPriceUsd == nil || *q.MonthlyPriceUsd != price {
		t.Fatalf("want 5%% consumed on the $100 plan, got %+v", q)
	}

	delete(config.Profiles, "work")
	catalog.SyncNow(t.Context(), &config)
	id := "work"
	report, err = backend.UsageReport(t.Context(), core.SessionUsageQuery{Profile: &id})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Profiles) != 1 || report.Profiles[0] != id || report.ProfileProviders[id] != "" ||
		len(report.QuotaUsage) != 1 || report.QuotaUsage[0].ConsumedBasisPoints == nil || *report.QuotaUsage[0].ConsumedBasisPoints != 500 {
		t.Fatalf("removed profile history = %+v", report)
	}
}
