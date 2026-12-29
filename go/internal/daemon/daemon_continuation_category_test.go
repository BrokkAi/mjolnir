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

func TestQuotaMovePreservesTheChildsStoredCategory(t *testing.T) {
	if !isolatedTestStore(t, quotaTestsModule) {
		return
	}
	root := t.TempDir()
	config := core.DefaultConfig()
	config.Targets["local"] = controller.ResumeCompatibilityConfig().Targets["ssh-bare"]
	for _, id := range []string{"source", "subscription", "peer"} {
		home := filepath.Join(root, id)
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		config.Profiles[id] = core.NewHarnessProfile(core.HarnessKindClaude, home)
	}
	parent := runtimeTestSession("parent", core.DefaultWorkspaceID, core.SessionStateRunning)
	parent.Target = quotaChildPlacement(parent.ID)
	parent.ProjectDirectory = &root
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	subtle := "subtle"
	brief := "brief_writer"
	for _, spec := range []struct {
		id       string
		category *string
	}{{"subtle-child", &subtle}, {"legacy-child", nil}, {"writer-role", nil}, {"writer-task", &brief}} {
		child := runtimeTestSession(spec.id, core.DefaultWorkspaceID, core.SessionStateParked)
		child.HarnessKind = core.HarnessKindClaude
		child.LastProfile = "source"
		child.Target = quotaChildPlacement(child.ID)
		child.ProjectDirectory = &root
		relation := runtimeTestSubagent(spec.id, "parent")
		if spec.id == "writer-role" {
			relation.Kind = core.SubagentKindReviewer
			relation.ReviewerLaunch = &core.ReviewerLaunchConfig{Role: core.ReviewChildRoleBriefWriter, Harness: core.HarnessKindClaude, ExecutionPolicy: core.ExecutionPolicyConfiguredApprovals}
		}
		if spec.id == "writer-task" {
			relation.Kind = core.SubagentKindReviewer
			relation.TaskType = &brief
		}
		if err := store.RegisterSubagentWithStartup(&child, &relation, nil, nil, spec.category, false); err != nil {
			t.Fatal(err)
		}
	}
	conn, err := store.OpenConnection(store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`INSERT INTO session_turn_selections(session_id, command_id, category) VALUES ('legacy-child', 'turn', 'straightforward')`); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct{ id, category string }{{"subtle-child", "subtle"}, {"legacy-child", "straightforward"}} {
		if got, ok := storedChildCategory(t.Context(), spec.id); !ok || got != spec.category {
			t.Fatalf("%s category = %q, %v", spec.id, got, ok)
		}
	}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateWith(t, controller.Controller{Config: config, State: loaded})
	model := "claude-opus-5-5"
	priced := accounts.PowerRankingSnapshotBaseline().Lookup(model, nil, core.HarnessKindClaude)
	if priced == nil || priced.WeeklyBudgetUsd == nil || priced.PlanUsdPerMonth == nil {
		t.Fatalf("pricing = %#v", priced)
	}
	low := accounts.MeanBurnWeeklyPct(5, priced.WeeklyBudgetUsd, *priced.PlanUsdPerMonth, priced.PlanUsdPerMonth)
	high := accounts.MeanBurnWeeklyPct(40, priced.WeeklyBudgetUsd, *priced.PlanUsdPerMonth, priced.PlanUsdPerMonth)
	if low >= 3 || high <= 3 {
		t.Fatalf("burn low=%v high=%v", low, high)
	}
	state.quotaTelemetry.ReplaceCategoryStats(map[string]accounts.CategoryBurnStats{"straightforward": {MeanAPIUsd: 5, RunwayDurationHours: 1}, "subtle": {MeanAPIUsd: 40, RunwayDurationHours: 1}, "brief_writer": {MeanAPIUsd: 40, RunwayDurationHours: 1}})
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
	pct := uint8(4)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	profile := config.Profiles["subscription"]
	request := accounts.QuotaRefreshRequestForProfile("subscription", &profile, cwd)
	report := wiretypes.ProfileQuota{ProfileID: "subscription", Harness: core.HarnessKindClaude, Windows: []wiretypes.QuotaWindow{{Label: "weekly", RemainingPercent: &pct, ResetsAtEpochSeconds: &reset, DurationSeconds: &duration}}, RefreshedAtEpochSeconds: uint64(now)}
	reports := async.NewMutex(accounts.QuotaReportMap{"subscription": {CacheIdentity: request.CacheIdentity(), Report: &report}})
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, delegationExports{state})
	backend = backend.WithProfileCatalog(catalog)
	backend = backend.withQuotaReports(reports)
	state.installReportBackend(&backend)
	for _, spec := range []struct{ id, want string }{{"legacy-child", "subscription"}, {"subtle-child", "peer"}, {"writer-role", "peer"}, {"writer-task", "peer"}} {
		fallback := core.QuotaRecovery{ProfileID: "source"}
		chosen, err := prepareQuotaMovePlan(t.Context(), state, spec.id, endedTurn{}, core.HarnessKindClaude, model, &fallback, quotaMoveShape{child: true}, nil, now*1000)
		if err != nil {
			t.Fatal(err)
		}
		move, ok := chosen.(planMove)
		if !ok || move.reservation == nil {
			t.Fatalf("%s plan=%#v notice=%s", spec.id, chosen, fallback.Notice)
		}
		if move.destination != spec.want {
			move.reservation.Release()
			t.Fatalf("%s destination=%s want %s", spec.id, move.destination, spec.want)
		}
		move.reservation.Release()
	}
}

// Use a bare POSIX target even on Windows, where Move cannot use local bare.
func quotaChildPlacement(id string) core.TargetLocator {
	return core.TargetLocatorSshBare{Host: "builder", Workspace: ".local/share/hel/workspaces/" + id}
}
