package daemon

import (
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestUsageReportFollowsSelectedProfileHistoryAcrossLoginAndStatusChanges(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	config := core.DefaultConfig()
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	request := accounts.QuotaRefreshRequestForProfile("work", &profile, currentDirectory())
	now := core.EpochMillis() / 1000
	reset, duration, price := now+86400, int64(604800), uint32(100)
	currentHash := wiretypes.HashAccountIdentity(profile.Kind, "current")
	for i, pct := range []uint8{90, 85} {
		observation := wiretypes.ProfileQuota{
			ProfileID: "work", Harness: profile.Kind, MonthlyPriceUsd: &price, AccountIdentityHash: &currentHash,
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
	catalog.Sync(&config)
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
	catalog.Sync(&config)
	id := "work"
	report, err = backend.UsageReport(t.Context(), core.SessionUsageQuery{Profile: &id})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Profiles) != 1 || report.Profiles[0] != id || report.ProfileProviders[id] != "" ||
		len(report.QuotaUsage) != 1 || report.QuotaUsage[0].ConsumedBasisPoints == nil || *report.QuotaUsage[0].ConsumedBasisPoints != 500 {
		t.Fatalf("removed profile history = %+v", report)
	}

	other := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	previous := accounts.QuotaRefreshRequestForProfile(id, &other, currentDirectory())
	for i, pct := range []uint8{80, 70} {
		observation := wiretypes.ProfileQuota{
			ProfileID: id, Harness: other.Kind, MonthlyPriceUsd: &price,
			RefreshedAtEpochSeconds: uint64(now - 1800 + int64(i)*900),
			Windows:                 []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &pct, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}},
		}
		if err := store.SaveQuotaReport(previous.CacheIdentity(), &observation); err != nil {
			t.Fatal(err)
		}
	}
	report, err = backend.UsageReport(t.Context(), core.SessionUsageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.QuotaUsage) != 1 {
		t.Fatalf("wanted one profile across logins, got %+v", report.QuotaUsage)
	}
	q = report.QuotaUsage[0]
	if q.ConsumedBasisPoints == nil || *q.ConsumedBasisPoints != 1500 || q.CoveredSeconds == nil || *q.CoveredSeconds != 1200 {
		t.Fatalf("want 15%% over 1200 seconds, got %+v", q)
	}

	single := accounts.QuotaRefreshRequestForProfile("single", &other, currentDirectory())
	pct := uint8(50)
	observation := wiretypes.ProfileQuota{
		ProfileID: "single", Harness: other.Kind, RefreshedAtEpochSeconds: uint64(now - 60),
		Windows: []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &pct, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}},
	}
	if err := store.SaveQuotaReport(single.CacheIdentity(), &observation); err != nil {
		t.Fatal(err)
	}
	// An old account with no plan price must not add a subscription or
	// change the price of a different login that used the same name.
	for _, name := range []string{"stale", "work"} {
		observation.ProfileID = name
		observation.RefreshedAtEpochSeconds = uint64(now - 90*86400)
		if err := store.SaveQuotaReport("stale-"+name, &observation); err != nil {
			t.Fatal(err)
		}
	}
	report, err = backend.UsageReport(t.Context(), core.SessionUsageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.QuotaUsage) != 2 || report.QuotaUsage[0].Profile != "single" || report.QuotaUsage[0].ConsumedBasisPoints != nil ||
		report.QuotaUsage[1].Profile != "work" || report.QuotaUsage[1].MonthlyPriceUsd == nil || *report.QuotaUsage[1].MonthlyPriceUsd != price {
		t.Fatalf("want one unmeasured subscription and one $100 plan, got %+v", report.QuotaUsage)
	}

	// A different account signs in without moving the profile home.
	// Its first reading jumps from 85% to 50% remaining. Only the next
	// two percentage points are consumption by this account.
	newHash := wiretypes.HashAccountIdentity(profile.Kind, "replacement")
	observation.ProfileID = id
	observation.MonthlyPriceUsd = &price
	observation.AccountIdentityHash = &newHash
	for i, left := range []uint8{50, 48} {
		observation.Windows[0].RemainingPercent = &left
		observation.RefreshedAtEpochSeconds = uint64(now - 240 + int64(i)*180)
		if err := store.SaveQuotaReport(request.CacheIdentity(), &observation); err != nil {
			t.Fatal(err)
		}
	}
	reports := backend.quotaReports.Lock()
	(*reports)[id] = accounts.QuotaReportPublication{CacheIdentity: request.CacheIdentity(), Report: &observation, LastGood: &observation}
	backend.quotaReports.Unlock()
	for _, enabled := range []bool{false, true} {
		profile.Enabled = enabled
		config.Profiles[id] = profile
		catalog.Sync(&config)
		report, err = backend.UsageReport(t.Context(), core.SessionUsageQuery{Profile: &id})
		if err != nil {
			t.Fatal(err)
		}
		if len(report.QuotaUsage) != 1 || report.QuotaUsage[0].ConsumedBasisPoints == nil || *report.QuotaUsage[0].ConsumedBasisPoints != 1700 {
			t.Fatalf("enabled=%t: want all three logins, got %+v", enabled, report.QuotaUsage)
		}
		current, ok := report.LiveQuotaUsage[id]
		if ok != enabled || ok && (current.ConsumedBasisPoints == nil || *current.ConsumedBasisPoints != 200 || current.CoveredSeconds == nil || *current.CoveredSeconds != 180) {
			t.Fatalf("enabled=%t: live usage %+v", enabled, report.LiveQuotaUsage)
		}
	}

	// Zooming into an hour surrounded by unidentified readings must not
	// turn an account switch outside the selection into measured usage.
	hour := core.HourStartMs(now*1000) - 4*core.HourMs
	for i, offset := range []int64{-900, -300, 300, 3300, 3900, 4500} {
		left := uint8(95 - 10*i)
		observation.Windows[0].RemainingPercent = &left
		observation.RefreshedAtEpochSeconds = uint64(hour/1000 + offset)
		observation.AccountIdentityHash = nil
		if i == 0 {
			observation.AccountIdentityHash = &currentHash
		} else if i == 5 {
			observation.AccountIdentityHash = &newHash
		}
		if err := store.SaveQuotaReport(request.CacheIdentity(), &observation); err != nil {
			t.Fatal(err)
		}
	}
	report, err = backend.UsageReport(t.Context(), core.SessionUsageQuery{Profile: &id, HourStartMs: &hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.QuotaUsage) != 1 || report.QuotaUsage[0].ConsumedBasisPoints != nil || report.LiveQuotaUsage[id].ConsumedBasisPoints != nil {
		t.Fatalf("expected unmeasured hour across login switch, got %+v", report.QuotaUsage)
	}

	// A removed profile may have made calls before the first quota poll.
	id = "never-polled"
	if _, err := store.RecordInternalInferenceUsage(&core.InternalInferenceUsage{
		CreatedAtMs: now * 1000, Purpose: core.InternalUseGuardian, ProfileID: id,
		Model: "muse-ember-1.1", InputTokens: 100, OutputTokens: 20,
	}); err != nil {
		t.Fatal(err)
	}
	report, err = backend.UsageReport(t.Context(), core.SessionUsageQuery{Profile: &id})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.InternalUsage) != 1 || len(report.QuotaUsage) != 1 || report.QuotaUsage[0].Profile != id ||
		report.QuotaUsage[0].ConsumedBasisPoints != nil || report.ProfileProviders[id] != "" {
		t.Fatalf("want an unmeasured removed profile, got %+v", report.QuotaUsage)
	}

	if !slices.Equal(report.Profiles, []string{"never-polled", "single", "work"}) {
		t.Fatalf("filtered picker = %v", report.Profiles)
	}
	api := wiretypes.APILabel
	if err := store.SaveQuotaReport("former-api", &wiretypes.ProfileQuota{
		ProfileID: "former-api", Harness: profile.Kind, RefreshedAtEpochSeconds: uint64(now - 60), Extra: &api,
	}); err != nil {
		t.Fatal(err)
	}
	id = "former-api"
	report, err = backend.UsageReport(t.Context(), core.SessionUsageQuery{Profile: &id})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(report.Profiles, id) || len(report.QuotaUsage) != 1 || !report.QuotaUsage[0].NoAllowance {
		t.Fatalf("missing API profile in %v or %+v", report.Profiles, report.QuotaUsage)
	}
	for _, selected := range []string{"never-polled", "stale", "single", "former-api"} {
		report, err = backend.UsageReport(t.Context(), core.SessionUsageQuery{Profile: &selected, HourStartMs: &hour})
		if err != nil {
			t.Fatal(err)
		}
		if len(report.QuotaUsage) != 0 || slices.Contains(report.Profiles, selected) {
			t.Fatalf("quiet hour retained %q in %v or %+v", selected, report.Profiles, report.QuotaUsage)
		}
	}
}

func TestUsageReportDisabledMuseAcrossHomeHashTransition(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	config := core.DefaultConfig()
	id := "disabled-muse"
	profile := core.NewHarnessProfile(core.HarnessKindMuse, t.TempDir())
	profile.Enabled = false
	config.Profiles[id] = profile
	request := accounts.QuotaRefreshRequestForProfile(id, &profile, currentDirectory())
	source := request.CacheIdentity()
	now := core.EpochMillis() / 1000
	reset, duration := now+86400, int64(604800)
	for i, left := range []uint8{90, 87, 85} {
		q := wiretypes.ProfileQuota{
			ProfileID: id, Harness: profile.Kind,
			RefreshedAtEpochSeconds: uint64(now - 900 + int64(i)*300),
			Windows:                 []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &left, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}},
		}
		if i == 0 {
			q.AccountIdentityHash = accounts.QuotaAccountIdentity(&profile, nil)
		}
		if err := store.SaveQuotaReport(source, &q); err != nil {
			t.Fatal(err)
		}
	}
	catalog := profilecatalog.NewProfileCatalog(t.Context())
	catalog.Sync(&config)
	state := testRuntimeStateWith(t, controller.Controller{Config: config})
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	report, err := backend.UsageReport(t.Context(), core.SessionUsageQuery{Profile: &id})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.QuotaUsage) != 1 || report.QuotaUsage[0].ConsumedBasisPoints == nil || *report.QuotaUsage[0].ConsumedBasisPoints != 500 {
		t.Fatalf("want 5%% across both intervals, got %+v", report.QuotaUsage)
	}
}
