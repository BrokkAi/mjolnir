package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestConcurrentQuotaDestinationReservationsSpillToPeerAndDropReleases(t *testing.T) {
	if (core.TargetTemplateLocalBare{}).HostOS().IsWindows() {
		t.Skip("Windows Move is unsupported (#1791)")
	}
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	root := t.TempDir()
	config := core.DefaultConfig()
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	for _, id := range []string{"source", "nearly-empty", "peer"} {
		home := filepath.Join(root, id)
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindClaude, home)
	}
	checkout := filepath.Join(root, "checkout")
	if err := os.MkdirAll(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	session := runtimeTestSession("one", core.DefaultWorkspaceID, core.SessionStateParked)
	session.HarnessKind = core.HarnessKindClaude
	session.LastProfile = "source"
	session.ProjectDirectory = &checkout
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot("one")}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot("parent")}
	parent.ProjectDirectory = &checkout
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	relation := runtimeTestSubagent("one", "parent")
	if err := store.RegisterSubagentWithStartup(&session, &relation, nil, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: loaded})
	// A measured price makes the in-flight reservation affect the tier.
	model := "claude-opus-5-5"
	ranking := accounts.PowerRankingSnapshotBaseline()
	priced := ranking.Lookup(model, nil, core.HarnessKindClaude)
	if priced == nil || priced.WeeklyBudgetUsd == nil || priced.PlanUsdPerMonth == nil {
		t.Fatalf("missing baseline pricing for %s: %#v", model, priced)
	}
	const taskCost = 20.0
	burn := accounts.MeanBurnWeeklyPct(taskCost, priced.WeeklyBudgetUsd, *priced.PlanUsdPerMonth, priced.PlanUsdPerMonth)
	// At 4% remaining, one estimated task stays above the 1% floor;
	// a held placement plus another estimated task falls below it.
	if burn <= 1.5 || burn >= 3 {
		t.Fatalf("weekly burn = %v%%; fixture needs 1.5%% < burn < 3%%", burn)
	}
	state.quotaTelemetry.ReplaceCategoryStats(map[string]accounts.CategoryBurnStats{"straightforward": {MeanAPIUsd: taskCost, RunwayDurationHours: 1}})
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: 1}, nil
		}
	})
	catalog.SyncNow(t.Context(), &config)
	if !state.profileCatalog.Set(catalog) {
		t.Fatal("catalog already installed")
	}
	now := core.EpochMillis() / 1000
	reset, duration := now+86400, int64(604800)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	reports := accounts.QuotaReportMap{}
	for _, spec := range []struct {
		id  string
		pct uint8
	}{{"nearly-empty", 4}} {
		profile := config.Profiles[spec.id]
		request := accounts.QuotaRefreshRequestForProfile(spec.id, &profile, cwd)
		report := wiretypes.ProfileQuota{ProfileID: spec.id, Harness: core.HarnessKindClaude, Windows: []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &spec.pct, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}}, RefreshedAtEpochSeconds: uint64(now)}
		reports[spec.id] = accounts.QuotaReportPublication{CacheIdentity: request.CacheIdentity(), Report: &report}
	}
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.withQuotaReports(async.NewMutex(reports))
	state.installReportBackend(&backend)
	choose := func() planMove {
		t.Helper()
		fallback := core.QuotaRecovery{ProfileID: "source"}
		selected, err := prepareQuotaMovePlan(t.Context(), state, "one", endedTurn{}, core.HarnessKindClaude, model, &fallback, quotaMoveShape{child: true}, nil, now*1000)
		if err != nil {
			t.Fatal(err)
		}
		move, ok := selected.(planMove)
		if !ok || move.reservation == nil {
			t.Fatalf("plan = %#v, notice = %s", selected, fallback.Notice)
		}
		return move
	}
	first := choose()
	if first.destination != "nearly-empty" {
		t.Fatalf("first destination = %s", first.destination)
	}
	defer first.reservation.Release()
	// An unknown-quota peer ranks between a safe and an unsafe subscription.
	// Keeping both candidates unchanged makes the held reservation the only
	// reason that nearly-empty falls below the peer.
	telemetry := state.quotaTelemetry.Snapshot()
	held := telemetry.ReservedPct("nearly-empty", accounts.WindowKindLong, nil, priced.WeeklyBudgetUsd, *priced.PlanUsdPerMonth, priced.PlanUsdPerMonth, nil, now)
	if held <= 1.5 || held >= 3 {
		t.Fatalf("held weekly reservation = %v%%", held)
	}
	second := choose()
	if second.destination != "peer" {
		t.Fatalf("second destination = %s", second.destination)
	}
	defer second.reservation.Release()
	first.reservation.Release()
	third := choose()
	if third.destination != "nearly-empty" {
		t.Fatalf("after release destination = %s", third.destination)
	}
	third.reservation.Release()
	second.reservation.Release()
	total := 0
	for _, placements := range state.quotaTelemetry.Snapshot().RecentPlacements {
		total += len(placements)
	}
	if total != 0 {
		t.Fatalf("reservations remaining = %d", total)
	}
}
