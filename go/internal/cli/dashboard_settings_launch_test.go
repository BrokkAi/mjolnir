package cli

import (
	"context"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// A saved machine change can reach Settings before the runtime feed.
func TestResumeAcrossSettingsSave(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_RESUME_SETTINGS_CHILD") {
		return
	}
	t.Run("unconfirmed", func(t *testing.T) {
		testResumeSaveOrder(t, "ready", "no feed", "machine")
	})
	for _, answer := range []string{"ready", "raw", "replacement"} {
		for _, order := range []string{"save first", "feed first"} {
			for _, edit := range []string{"machine", "unrelated"} {
				t.Run(answer+"/"+order+"/"+edit, func(t *testing.T) {
					testResumeSaveOrder(t, answer, order, edit)
				})
			}
		}
	}
}

func startResumeCheck(t *testing.T, d *tui.DashboardState) tui.DashboardActionPreflightResumeRepositories {
	t.Helper()
	const id = "session-1"
	verdicts := core.NewSnapshotMap[string, wiretypes.SessionVerdict]()
	verdicts.Insert(id, wiretypes.SessionVerdict{Resume: wiretypes.SessionOfferReady})
	d.SetSessionVerdicts(verdicts)
	request := d.BeginResumeFor(id)
	for range 5 {
		if _, ok := request.(tui.DashboardActionPreflightResumeRepositories); ok {
			break
		}
		request = d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	pre, ok := request.(tui.DashboardActionPreflightResumeRepositories)
	if !ok {
		n, _ := d.Notice()
		t.Fatalf("expected preflight, got %T %s", request, n)
	}
	return pre
}

func testResumeSaveOrder(t *testing.T, answer, order, edit string) {
	c := noticeOperations()
	tracker, changes := client.NewCriticalOperationTracker()
	c.criticalOperations = tracker
	c.autoAfk = &autoAfkReporter{}
	d := c.dashboard
	c.controller.Config = *d.Config()
	feed := async.NewUnbounded[daemonfeed.RuntimeLaunchConfig]()
	c.runtimeConfig = daemonfeed.NewFeed(daemonfeed.NewUnboundedSource(feed))

	const id = "session-1"
	pre := startResumeCheck(t, d)
	held := dashboardIoUpdateResumeRepositoryPreflight{generation: d.SessionPreflightGeneration(), launch: pre.Launch}
	held.apply.preflight = core.ResumeRepositorySourcePreflightReady{}
	switch answer {
	case "replacement":
		d.ShowRepositoryOriginDialog(id, "project", "abc", "old", "new", pre.Launch)
		d.HandlePaste("owner/repo")
		submit := d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter}).(tui.DashboardActionReplaceResumeRepositoryOrigin)
		held.generation = d.SessionPreflightGeneration()
		held.submittedRepositoryID = &submit.RepositoryID
	case "raw":
		held.apply.preflight = core.ResumeRepositorySourcePreflightConvertingRawCheckout{Receipt: core.ResumeRepositorySourceReceipt{CheckpointSha256: "sha"}, Preview: &core.RawConversionPreview{}}
		c.applyDashboardIoUpdate(held)
	}

	openSettingsFromLaunchFailure(d)
	action := d.HandleKey(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	save, ok := action.(tui.DashboardActionSaveSetup)
	if !ok {
		t.Fatalf("expected save, got %T", action)
	}
	updated := c.controller.Config
	if edit == "machine" {
		local := updated.Targets["podman"].(core.TargetTemplateLocalPodman)
		updated.Targets = map[string]core.TargetTemplate{"podman": core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: "other"}, ContainerTemplate: local.ContainerTemplate}}
	} else {
		updated.Advanced.AutoAfkMinutes++
	}

	publish := func() {
		check(t, feed.Send(daemonfeed.RuntimeLaunchConfig{Config: updated}))
		c.drainRuntimeConfig()
		c.drainDashboardIo()
	}
	if order == "feed first" {
		publish()
	}
	check(t, c.dashboardIoTx.Send(dashboardIoUpdateSetupSaved{generation: save.Generation, config: updated}))
	c.drainDashboardIo()
	if answer != "raw" {
		check(t, c.dashboardIoTx.Send(held))
		check(t, c.dashboardIoTx.Send(held)) // A duplicate Ready must not launch twice.
		c.drainDashboardIo()
	} else {
		d.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
		if confirm, ok := d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter}).(tui.DashboardActionConfirmRawConversion); ok {
			check(t, applyDashboardAction(t.Context(), c, confirm))
		}
	}

	switch order {
	case "save first":
		publish()
	case "no feed":
		if len(c.pendingRuntimeUpdates) != 1 {
			t.Fatal("expected the save to wait for the runtime feed")
		}
		c.pendingRuntimeUpdates[0].deadline = time.Now().Add(-time.Second)
		c.drainDashboardIo()
		if d.ModalOpen() {
			t.Fatal("left a stale wizard after the runtime wait expired")
		}
	}
	c.drainDashboardIo()
	if len(c.pendingRuntimeUpdates) != 0 {
		t.Fatal("save still waiting after the runtime feed")
	}
	operation := c.lifecycleOperations[id]
	if edit == "machine" {
		if operation != nil || changes.Borrow() != 0 {
			t.Error("started resume for the previous machine")
		}
		return
	}
	if operation == nil || operation.kind != tui.SessionOperationKindResuming {
		t.Fatal("expected resume")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Each submission advances the tracker once on entry and once on release.
	_, err := changes.Reader().WaitFor(ctx, func(n uint64) bool { return n >= 2 })
	check(t, err)
	if len(tracker.Blockers()) != 0 || changes.Borrow() != 2 {
		t.Fatal("resume submitted more than once")
	}
}
