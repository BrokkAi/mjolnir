package daemon

import (
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: #2250: scheduled probes kept using the account from the last config scan.
func TestATimerProbeDetectsALoginChangeWithoutAConfigEdit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newAgyAccount(t)
		a.signIn("a@example.test", "1")
		request := a.request()
		old := storedReport("agy", uint64(accounts.QuotaRefreshInterval/time.Second)-30)
		old.Harness = core.HarnessKindAntigravity
		now := core.EpochSeconds()
		old.RateLimitedUntilEpochSeconds = new(now + 20)
		old.NextCheckAtEpochSeconds = new(now + 30)
		profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{old})
		batch := quotaBatch(1, false)
		batch.Profiles = []accounts.QuotaRefreshRequest{request}
		profiles.SendReplace(batch)
		requireReport(t, nextQuotaUpdate(t, updates))

		a.signIn("b@example.test", "2")
		time.Sleep(25 * time.Second)
		// The watcher reports the replaced login while the hold lasts. This
		// test is about the probe, so it only consumes the notice.
		if changed := requireLoginChanged(t, nextQuotaUpdate(t, updates)); changed.ProfileID != "agy" {
			t.Fatalf("login change names profile %q", changed.ProfileID)
		}
		assertQuotaQuiet(t, updates)
		requireRefreshing(t, nextQuotaUpdate(t, updates), "agy")
		outcome := requireReport(t, nextQuotaUpdate(t, updates))
		requireFinished(t, nextQuotaUpdate(t, updates), 1)
		report := outcome.Report
		if !outcome.SourceChanged || outcome.CacheIdentity != request.CacheIdentity() ||
			report.Error == nil || len(report.Windows) != 0 || report.RateLimitedUntilEpochSeconds != nil {
			t.Fatalf("stale check returned a reading or hold: %+v", outcome)
		}
		// An unrelated batch wake must not spin on the overdue request.
		batch.Generation++
		profiles.SendReplace(batch)
		time.Sleep(9 * time.Minute)
		assertQuotaQuiet(t, updates)
	})
}

func requireLoginChanged(t *testing.T, update QuotaUpdate) QuotaUpdateLocalLoginChanged {
	t.Helper()
	changed, ok := update.(QuotaUpdateLocalLoginChanged)
	if !ok {
		t.Fatalf("update = %+v, want a local login change", update)
	}
	return changed
}

// A switch during a provider hold must reach the launch policy without
// waiting for a probe. The source scan alone decides which account is live.
func TestQuotaLoginWatcherReconcilesDuringAHold(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	for _, signOut := range []bool{false, true} {
		a := newAgyAccount(t)
		a.signIn("a@example.test", "1")
		p := agyScanPolicy(t, a)
		old := p.batch.Profiles[0].CacheIdentity()
		p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
			CacheIdentity: old,
			Report: wiretypes.ProfileQuota{
				ProfileID: "agy", Harness: core.HarnessKindAntigravity,
				Error: new("verify"), AccountVerificationURL: new("https://accounts.google.com/v3/signin/continue"),
			},
		}})
		refused := func() bool {
			_, held := p.Services.Backend.accountRefusal("agy")
			return held
		}
		if !refused() {
			t.Fatal("the verification hold was not published")
		}
		synctest.Test(t, func(t *testing.T) {
			// Keep the poller on a future deadline while policy holds the refusal.
			cached := storedReport("agy", 60)
			cached.Harness = core.HarnessKindAntigravity
			cached.RateLimitedUntilEpochSeconds = new(core.EpochSeconds() + 3600)
			cached.NextCheckAtEpochSeconds = cached.RateLimitedUntilEpochSeconds
			profiles, updates := quotaPollerWithStore(t, []wiretypes.ProfileQuota{cached})
			profiles.SendReplace(p.batch.clone())
			requireReport(t, nextQuotaUpdate(t, updates))

			marker := core.HarnessAuthenticationMarker(core.HarnessKindAntigravity, a.home)
			quiet := func() {
				time.Sleep(time.Minute)
				assertQuotaQuiet(t, updates)
				if !refused() {
					t.Fatal("the old hold was cleared without a confirmed switch")
				}
			}
			quiet()
			a.signIn("a@example.test", "2")
			quiet()
			if err := os.WriteFile(marker, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			quiet()

			replace := func() {
				if signOut {
					if err := os.Remove(marker); err != nil {
						t.Fatal(err)
					}
				} else {
					a.signIn("b@example.test", "3")
				}
				time.Sleep(quotaPollMinimumWait + time.Second)
				notice := requireLoginChanged(t, nextQuotaUpdate(t, updates))
				if notice.ProfileID != "agy" || notice.CacheIdentity != old {
					t.Fatalf("notice names the wrong source: %+v", notice)
				}
				p.Quota(notice)
				queued, ok := p.quotaSources.(quotaSourceScanQueued)
				if !ok || queued.value != quotaRefreshIntent(quotaRefreshIntentReconcileSources{}) {
					t.Fatalf("wanted a reconcile-only scan, got %+v", p.quotaSources)
				}
			}
			// No duplicate notice while a slow scan runs. A reversion before
			// the scan preserves the hold and rearms even without a new batch.
			generation, sequence := p.batch.Generation, p.batch.RefreshSequence
			replace()
			quiet()
			a.signIn("a@example.test", "4")
			quotaExtraScan(t, p)
			if p.batch.Generation != generation || p.batch.RefreshSequence != sequence || !refused() {
				t.Fatal("a scan of the restored login changed the held profile")
			}
			replace()
			quotaExtraScan(t, p)
			current := a.request()
			if p.batch.Profiles[0].CacheIdentity() != current.CacheIdentity() || current.CacheIdentity() == old || refused() {
				t.Fatal("the scan did not retire the replaced login and verification hold")
			}
			if p.batch.ForcedProbes["agy"] != 0 || len(p.probing) != 0 || p.batch.RefreshSequence != sequence {
				t.Fatal("the notice forced a provider probe")
			}
		})
	}
}

func agyScanPolicy(t *testing.T, a *agyAccount) *policy {
	t.Helper()
	p, _ := quotaExtraTestPolicy(t)
	withOwner(p.state, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(a.config.Config)
		return struct{}{}
	})
	p.Sync(false)
	quotaExtraScan(t, p)
	return p
}

func TestAChangedLoginOwesOneNewProbeEvenIfItRevertsBeforeTheScan(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	for _, email := range []string{"b@example.test", "a@example.test"} {
		a := newAgyAccount(t)
		a.signIn("a@example.test", "1")
		p := agyScanPolicy(t, a)
		old := p.batch.Profiles[0].CacheIdentity()
		a.signIn("b@example.test", "2")
		// The watcher started a scan while a scheduled probe was running.
		// Only the scan that also answers the failed probe may adopt B.
		p.Quota(QuotaUpdateLocalLoginChanged{ProfileID: "agy", CacheIdentity: old})
		finish := quotaExtraStartScan(t, p)
		p.Quota(QuotaUpdateRefreshing{ProfileIDs: []string{"agy"}})
		p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
			CacheIdentity: old, Report: wiretypes.ProfileQuota{ProfileID: "agy"}, SourceChanged: true,
		}})
		finish()
		if p.batch.Profiles[0].CacheIdentity() != old {
			t.Fatal("the watcher admitted a new probe before the retry scan")
		}
		a.signIn(email, "3")
		quotaExtraScan(t, p)
		current := a.request()
		if p.batch.Profiles[0].CacheIdentity() != current.CacheIdentity() || p.batch.ForcedProbes["agy"] == 0 {
			t.Fatalf("no probe of the rescanned login %s", email)
		}
		if _, _, owed := p.StartQuotaSourceScan(); owed || len(p.probing) != 0 {
			t.Fatal("obsolete probe or scan still pending")
		}
	}
}

func TestAnUnreadableAntigravityLoginDuringAScanKeepsTheKnownVerification(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	a := newAgyAccount(t)
	a.signIn("a@example.test", "1")
	p := agyScanPolicy(t, a)
	page := "https://accounts.google.com/v3/signin/continue"
	p.Quota(QuotaUpdateReport{Value: accounts.QuotaRefreshOutcome{
		CacheIdentity: p.batch.Profiles[0].CacheIdentity(),
		Report:        wiretypes.ProfileQuota{ProfileID: "agy", Harness: core.HarnessKindAntigravity, Error: new("verify"), AccountVerificationURL: &page},
	}})
	marker := core.HarnessAuthenticationMarker(core.HarnessKindAntigravity, a.home)
	if err := os.WriteFile(marker, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.Sync(true)
	quotaExtraScan(t, p)
	var manager accounts.QuotaManager
	result := manager.StartProbe(p.batch.Profiles[0])(t.Context())
	defer result.Discard(t.Context())
	if result.Outcome.SourceChanged || result.Outcome.Report.Error == nil {
		t.Fatal("unreadable login did not produce an ordinary failure")
	}
	p.Quota(QuotaUpdateReport{Value: result.Outcome})
	reports := p.reports.Lock()
	defer p.reports.Unlock()
	if report := (*reports)["agy"].Report; report == nil || report.AccountVerificationURL == nil || *report.AccountVerificationURL != page {
		t.Fatalf("lost the verification hold: %+v", report)
	}
}

// No provider ID accompanies a 429. Only the rescanned request can tell the
// manager whether it may show the previous windows while the hold lasts.
func TestAntigravityAccountStateOnTheFirstRateLimit(t *testing.T) {
	for _, email := range []string{"a@example.test", "b@example.test", ""} {
		a := newAgyAccount(t)
		a.signIn("a@example.test", "1")
		old := a.request()
		var manager accounts.QuotaManager
		manager.Seed(wiretypes.ProfileQuota{ProfileID: "agy", Harness: old.Harness, Windows: agyWindows(3, nil)})
		a.signIn(email, "2")
		current := a.request()
		batch := QuotaRefreshBatch{Profiles: []accounts.QuotaRefreshRequest{current}}
		cache := func(*accounts.QuotaRefreshRequest) (wiretypes.ProfileQuota, bool) {
			return wiretypes.ProfileQuota{}, false
		}
		identities := map[string]string{"agy": old.CacheIdentity()}
		if !adoptProfiles(t.Context(), &manager, identities, &batch, cache, async.MpscSender[QuotaUpdate]{}) {
			t.Fatal("could not adopt the login")
		}
		result := accounts.FailedCheck(&current, "rate limited")
		result.Outcome.Report.RateLimitedUntilEpochSeconds = new(core.EpochSeconds() + 60)
		manager.FinishProbe(&result)
		if held := result.Outcome.Report; held.RateLimitedUntilEpochSeconds == nil || (len(held.Windows) > 0) != (email == "a@example.test") {
			t.Fatalf("wrong windows during hold for %q: %+v", email, held)
		}
	}
}
