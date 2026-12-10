package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestPolicyCredentialChangesReprobeDiscovery(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	skipWhenUnported(t, func() {
		state := testRuntimeState(t)
		stop, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := newPolicy(state, &state.sessionManager, stop, func(controller.Controller) []accounts.QuotaRefreshRequest { return nil })
		{
			var target, other atomic.Int64
			probe := func(id string) profilecatalog.ProbeRun {
				return func(context.Context) (core.ProfileConfig, error) {
					if id == "target" {
						target.Add(1)
					} else {
						other.Add(1)
					}
					return core.ProfileConfig{}, profilecatalog.DiscoveryLoginRefused{Err: errors.New("expired")}
				}
			}
			catalog := profilecatalog.BuildProfileCatalog(t.Context(), probe, func(id, _ string) profilecatalog.ProbeRun { return probe(id) })
			config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "target", Kind: core.HarnessKindClaude}, {ID: "other", Kind: core.HarnessKindClaude}})
			catalog.SyncNow(t.Context(), &config)
			for _, id := range []string{"target", "other"} {
				key := config.Profiles[id].CapabilitiesKey(id)
				if got := catalog.Snapshot().Get().Profiles[key].Choices.Kind; got != core.CapabilityStateFailed {
					t.Fatalf("%s state = %v", id, got)
				}
			}
			p.catalog = catalog
			check := func(want int64) {
				t.Helper()
				catalog.SyncNow(t.Context(), &config)
				if got := target.Load(); got != want {
					t.Fatalf("target probes = %d, want %d", got, want)
				}
				if got := other.Load(); got != 1 {
					t.Fatalf("other probes = %d, want 1", got)
				}
			}
			check(1)
			report := accounts.QuotaRefreshOutcome{Report: wiretypes.ProfileQuota{ProfileID: "target", Harness: core.HarnessKindClaude}}
			p.Quota(QuotaUpdateReport{Value: report})
			check(1)
			report.CredentialsChanged = true
			p.Quota(QuotaUpdateReport{Value: report})
			check(2)
			request := accounts.QuotaRefreshRequest{ProfileID: "target", Harness: core.HarnessKindClaude}
			p.batch.Profiles = []accounts.QuotaRefreshRequest{request}
			p.Quota(QuotaUpdateClaudeGrant{Request: request, Check: accounts.ClaudeGrantCheckRenewed{}})
			check(3)
			// The policy constructs its own catalog; bind the same observer to
			// this counting catalog to exercise the real adoption path.
			sessionruntime.SetLoginAdoptionObserver(catalog.NotifyCredentialsChanged)
			t.Cleanup(func() { sessionruntime.SetLoginAdoptionObserver(nil) })
			profile := core.NewHarnessProfile(core.HarnessKindCodex, t.TempDir())
			login := []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"access","refresh_token":"refresh","id_token":"id","account_id":"account"},"last_refresh":"2026-02-01T00:00:00Z"}`)
			installed, err := sessionruntime.AdoptCopiedLogin(t.Context(), "target", &profile, login)
			if err != nil || !installed {
				t.Fatalf("adopt login: installed=%v, err=%v", installed, err)
			}
			check(4)
			installed, err = sessionruntime.AdoptCopiedLogin(t.Context(), "target", &profile, login)
			if err != nil || installed {
				t.Fatalf("adopt identical login: installed=%v, err=%v", installed, err)
			}
			check(4)

		}
	})
}

func TestAPICredentialChangesReprobeDiscovery(t *testing.T) {
	if isolateRuntimeFeedTest(t, policyTestModule) {
		return
	}
	skipWhenUnported(t, func() {
		var target, other atomic.Int64
		probe := func(id string) profilecatalog.ProbeRun {
			return func(context.Context) (core.ProfileConfig, error) {
				if id == "target" {
					target.Add(1)
				} else {
					other.Add(1)
				}
				return core.ProfileConfig{}, profilecatalog.DiscoveryLoginRefused{Err: errors.New("expired")}
			}
		}
		catalog := profilecatalog.BuildProfileCatalog(t.Context(), probe, func(id, _ string) profilecatalog.ProbeRun { return probe(id) })
		config := profilecatalog.TestConfig([]profilecatalog.ProfileCandidate{{ID: "target", Kind: core.HarnessKindClaude}, {ID: "other", Kind: core.HarnessKindClaude}})
		catalog.SyncNow(t.Context(), &config)
		state := testRuntimeState(t)
		if !state.profileCatalog.Set(catalog) {
			t.Fatal("catalog already installed")
		}
		api := startTestDashboardHTTPAPI(t, state)
		defer api.Stop(t)
		if err := api.HTTP.NotifyCredentialsChanged(t.Context(), "target"); err != nil {
			t.Fatal(err)
		}
		catalog.SyncNow(t.Context(), &config)
		if target.Load() != 2 || other.Load() != 1 {
			t.Fatalf("probes target=%d other=%d", target.Load(), other.Load())
		}
	})
}
