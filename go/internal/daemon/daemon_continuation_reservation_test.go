package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestConcurrentQuotaDestinationReservationsSpillToPeerAndDropReleases(t *testing.T) {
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
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, "one")}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	parent.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, "parent")}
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
	model := "model"
	catalog := profilecatalog.NewProfileCatalogWithProbe(func(string) profilecatalog.ProbeRun {
		return func(context.Context) (core.ProfileConfig, error) {
			return core.ProfileConfig{Model: &model, Models: []core.SessionConfigChoice{{Value: model, Name: model}}, ObservedAt: 1}, nil
		}
	})
	onlyNear := core.DeepClone(config)
	peer := onlyNear.Profiles["peer"]
	peer.Enabled = false
	onlyNear.Profiles["peer"] = peer
	catalog.SyncNow(t.Context(), &onlyNear)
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
	}{{"nearly-empty", 3}, {"peer", 80}} {
		profile := config.Profiles[spec.id]
		request := accounts.QuotaRefreshRequestForProfile(spec.id, &profile, cwd)
		report := client.ProfileQuota{ProfileID: spec.id, Harness: core.HarnessKindClaude, Windows: []client.QuotaWindow{{Label: "weekly", RemainingPercent: &spec.pct, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}}, RefreshedAtEpochSeconds: uint64(now)}
		reports[spec.id] = accounts.QuotaReportPublication{CacheIdentity: request.CacheIdentity(), Report: &report}
	}
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.withQuotaReports(controller.NewMutex(reports))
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
	catalog.SyncNow(t.Context(), &config)
	second := choose()
	if second.destination != "peer" {
		t.Fatalf("second destination = %s", second.destination)
	}
	defer second.reservation.Release()
	first.reservation.Release()
	catalog.SyncNow(t.Context(), &onlyNear)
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
