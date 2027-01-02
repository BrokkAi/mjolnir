package daemon

import (
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Hard-won: #1487: quota recovery queried providers again and could lose model-scoped poller data.
func TestQuotaRecoveryReadsFullOwnerReportsWithoutRequestingAnotherProbe(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	profile := core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"claude": profile}
	session := runtimeTestSession("one", "workspace", core.SessionStateRunning)
	session.LastProfile = "claude"
	session.HarnessKind = core.HarnessKindClaude
	stateData := core.NewStateState()
	stateData.Sessions.Insert("one", session)
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: stateData})
	now := core.EpochMillis() / 1000
	reset := now + 2*3600
	window := func(label string, scope *string, remaining uint8, reset int64) wiretypes.QuotaWindow {
		duration := int64(5 * 3600)
		return wiretypes.QuotaWindow{Label: label, ModelScope: scope, RemainingPercent: &remaining, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}
	}
	stored := wiretypes.ProfileQuota{AccountIdentityHash: new("old"), ProfileID: "claude", Harness: core.HarnessKindClaude, Windows: []wiretypes.QuotaWindow{window("5H", nil, 0, now+3*3600)}, RefreshedAtEpochSeconds: uint64(now)}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	request := accounts.QuotaRefreshRequestForProfile("claude", &profile, cwd)
	identity := request.CacheIdentity()
	if err := store.SaveQuotaReport(identity, &stored); err != nil {
		t.Fatal(err)
	}
	reports := async.NewMutex(accounts.QuotaReportMap{})
	publications, feed := async.NewWatch(accounts.QuotaReportMap{})
	catalog := profilecatalog.NewProfileCatalogWithProbe(profilecatalog.CountingProbe(new(atomic.Int64)))
	catalog.Sync(&config)
	refresh := async.NewUnbounded[quotaRefreshIntent]()
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.withQuotaReports(reports)
	backend = backend.withQuotaPublications(feed)
	backend = backend.withQuotaRefresh(refresh)
	backend = backend.WithProfileCatalog(catalog)
	state.installReportBackend(&backend)
	state.attachQuotaRefresh(refresh)
	blocked := continuationTestView("one", true)
	blocked.Snapshot.Operational.Mut().Config = map[string]string{"model": "claude-opus"}
	blocked.Snapshot.Materialized.LastTurnOutcome.CompletedAtMs = now * 1000
	for _, remaining := range []uint8{0, 17} {
		observed := core.DeepClone(stored)
		observed.AccountIdentityHash = new("new")
		opus, sonnet := "opus", "sonnet"
		observed.Windows = []wiretypes.QuotaWindow{window("5H (Opus)", &opus, remaining, reset), window("5H (Sonnet)", &sonnet, 0, now+1800)}
		if got := accounts.SurfaceQuotaReport(&observed); len(got.Windows) != 0 {
			t.Fatalf("surface windows = %v", got.Windows)
		}
		held := reports.Lock()
		(*held)["claude"] = accounts.QuotaReportPublication{CacheIdentity: identity, Report: &observed}
		snapshot := core.DeepClone(*held)
		reports.Unlock()
		publications.SendReplace(snapshot)
		result, err := prepare(t.Context(), state, "one", &blocked, false)
		if err != nil {
			t.Fatal(err)
		}
		wait, ok := result.(planWait)
		if !ok {
			t.Fatalf("plan = %#v", result)
		}
		if wait.value.ResetAtMs == nil || *wait.value.ResetAtMs != reset*1000 || wait.value.RetryAtMs == nil || *wait.value.RetryAtMs != (reset+60)*1000 || !strings.Contains(wait.value.Notice, "using last-known quota reset times") {
			t.Fatalf("recovery = %#v", wait.value)
		}
		if _, ok, _ := refresh.TryRecv(); ok {
			t.Fatal("recovery requested a probe")
		}
	}
	held := reports.Lock()
	delete(*held, "claude")
	snapshot := core.DeepClone(*held)
	reports.Unlock()
	publications.SendReplace(snapshot)
	result, err := prepare(t.Context(), state, "one", &blocked, false)
	if err != nil {
		t.Fatal(err)
	}
	wait, ok := result.(planWait)
	if !ok || wait.value.ResetAtMs == nil || *wait.value.ResetAtMs != (now+3*3600)*1000 || !strings.Contains(wait.value.Notice, "using last-known quota reset times") {
		t.Fatalf("cached plan = %#v", result)
	}
	for {
		intent, ok, _ := refresh.TryRecv()
		if !ok {
			break
		}
		if _, ok := intent.(quotaRefreshIntentReconcileSources); !ok {
			t.Fatalf("refresh = %#v", intent)
		}
	}
}
