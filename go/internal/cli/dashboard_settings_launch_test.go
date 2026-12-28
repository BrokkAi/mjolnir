package cli

import (
	"context"
	"errors"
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
	for _, edit := range []string{"no feed", "missing receipt", "wrong incarnation"} {
		t.Run(edit, func(t *testing.T) { testResumeSaveOrder(t, "ready", "save first", edit) })
	}
	for _, answer := range []string{"ready", "mount"} {
		t.Run(answer+"/rejected", func(t *testing.T) { testResumeSaveOrder(t, answer, "save first", "rejected") })
	}
	for _, answer := range []string{"ready", "mount", "raw", "replacement"} {
		for _, order := range []string{"save first", "feed first"} {
			for _, edit := range []string{"machine", "unrelated", "superseded", "reverted"} {
				t.Run(answer+"/"+order+"/"+edit, func(t *testing.T) { testResumeSaveOrder(t, answer, order, edit) })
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
	initial := daemonfeed.RuntimeLaunchConfig{Config: c.controller.Config, Incarnation: "daemon", Revision: 1}
	feed := async.NewWatchCell(initial)
	c.runtimeConfig = daemonfeed.NewFeed(daemonfeed.NewWatchSource(feed))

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
	machine := func(host string) core.Config {
		updated := initial.Config
		local := updated.Targets["podman"].(core.TargetTemplateLocalPodman)
		updated.Targets = map[string]core.TargetTemplate{"podman": core.TargetTemplateSshPodman{SSH: core.SshConnection{Host: host}, ContainerTemplate: local.ContainerTemplate}}
		return updated
	}
	receipt := &client.SetupSaveReceipt{Incarnation: initial.Incarnation, Revision: 2}
	ack := dashboardIoUpdateSetupSaved{generation: save.Generation, config: machine("B"), receipt: receipt}
	switch edit {
	case "unrelated":
		ack.config = initial.Config
		ack.config.Advanced.AutoAfkMinutes++
	case "missing receipt":
		ack.receipt = nil
	case "wrong incarnation":
		receipt.Incarnation = "previous"
	case "rejected":
		ack.receipt = nil
		ack.err = errors.New("refused")
	}

	publish := func() {
		next := daemonfeed.RuntimeLaunchConfig{Config: ack.config, Incarnation: initial.Incarnation, Revision: 2}
		switch edit {
		case "superseded":
			next.Config = machine("C")
			next.Revision = 3
		case "reverted":
			// The watch coalesced A → B → A. Only the revision advanced.
			feed.SendIfModified(func(v *daemonfeed.RuntimeLaunchConfig) bool { v.Revision = 3; return false })
		}
		if edit != "reverted" {
			feed.SendReplace(next)
		}
		c.drainRuntimeConfig()
		c.drainDashboardIo()
	}
	acceptRaw := func() {
		d.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
		if confirm, ok := d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter}).(tui.DashboardActionConfirmRawConversion); ok {
			check(t, applyDashboardAction(t.Context(), c, confirm))
		}
	}
	// The answer can arrive while the save is still in flight.
	var result dashboardIoUpdate = held
	if answer == "mount" {
		result = dashboardIoUpdateSessionMountValidation{generation: held.generation, launch: pre.Launch}
	}
	if answer == "ready" || answer == "mount" {
		check(t, c.dashboardIoTx.Send(result))
		c.drainDashboardIo()
	}
	if order == "feed first" {
		publish()
	}
	if changes.Borrow() != 0 {
		t.Fatal("submitted before acknowledgement")
	}
	check(t, c.dashboardIoTx.Send(ack))
	c.drainDashboardIo()
	if answer == "replacement" {
		check(t, c.dashboardIoTx.Send(held))
		c.drainDashboardIo()
	}
	if order == "save first" && edit != "rejected" {
		if answer == "raw" {
			acceptRaw()
		}
		if changes.Borrow() != 0 {
			t.Fatal("submitted before runtime confirmation")
		}
		if edit != "no feed" {
			publish()
		}
	}
	invalid := edit == "missing receipt" || edit == "wrong incarnation" || edit == "no feed"
	if invalid {
		if edit == "no feed" && len(c.pendingRuntimeUpdates) == 0 {
			t.Fatal("expected the save to wait for the runtime feed")
		}
		for i := range c.pendingRuntimeUpdates {
			c.pendingRuntimeUpdates[i].deadline = time.Now().Add(-time.Second)
		}
		c.drainDashboardIo()
		if d.ModalOpen() {
			t.Fatal("left an unconfirmed wizard open")
		}
	}
	if len(c.pendingRuntimeUpdates) != 0 {
		t.Fatal("save still waiting after the runtime feed")
	}
	if answer == "raw" {
		acceptRaw()
	} else {
		// A duplicate after confirmation must not submit again.
		if (edit == "unrelated" || edit == "reverted" || edit == "rejected") && changes.Borrow() == 0 {
			t.Fatal("lost a valid launch result during save")
		}
		check(t, c.dashboardIoTx.Send(result))
		c.drainDashboardIo()
	}
	operation := c.lifecycleOperations[id]
	if invalid || edit == "machine" || edit == "superseded" {
		if operation != nil || changes.Borrow() != 0 {
			t.Error("started resume for the previous machine")
		}
		if !invalid && !d.LaunchCheckCurrent(d.SessionPreflightGeneration()) {
			t.Error("lost wizard after machine changed")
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

// The config watch can skip the saved project entirely when another client
// edits it again. New should keep its draft and use the latest checkout.
func TestSettingsSaveSupersededProject(t *testing.T) {
	for _, order := range []string{"feed first", "save first"} {
		t.Run(order, func(t *testing.T) {
			c := noticeOperations()
			c.autoAfk = &autoAfkReporter{}
			d := c.dashboard
			c.controller.Config = *d.Config()
			project := func(github string) core.Config {
				config := *d.Config()
				config.Bundles = map[string]core.ProjectBundle{
					"hel": {PrimaryRepo: "project", Repositories: []core.ProjectRepository{{ID: "project", Github: &github, Destination: "project"}}},
				}
				return config
			}
			feed := async.NewWatchCell(daemonfeed.RuntimeLaunchConfig{Config: c.controller.Config, Incarnation: "daemon", Revision: 1})
			c.runtimeConfig = daemonfeed.NewFeed(daemonfeed.NewWatchSource(feed))
			d.DispatchCommand(tui.CommandIdNewSessionWizard)
			generation := d.SessionPreflightGeneration()
			openSettingsFromLaunchFailure(d)
			save := d.HandleKey(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl}).(tui.DashboardActionSaveSetup)
			ack := dashboardIoUpdateSetupSaved{
				generation: save.Generation, config: project("owner/B"),
				receipt: &client.SetupSaveReceipt{Incarnation: "daemon", Revision: 2},
			}
			publish := func() {
				feed.SendReplace(daemonfeed.RuntimeLaunchConfig{Config: project("owner/C"), Incarnation: "daemon", Revision: 3})
				c.drainRuntimeConfig()
				c.drainDashboardIo()
			}
			if order == "feed first" {
				publish()
			}
			c.applyDashboardIoUpdate(ack)
			if order == "save first" {
				if _, saving := d.SavingOverWizard(); !saving {
					t.Fatal("released New before the runtime feed")
				}
				publish()
			}
			if _, saving := d.SavingOverWizard(); saving || len(c.pendingRuntimeUpdates) != 0 {
				t.Fatal("still waiting for the superseded project")
			}
			if d.LaunchCheckCurrent(generation) || !d.LaunchCheckCurrent(d.SessionPreflightGeneration()) {
				t.Fatal("expected New with a fresh generation")
			}
			if got := *d.Config().Bundles["hel"].Repositories[0].Github; got != "owner/C" {
				t.Fatalf("project after save = %s", got)
			}
		})
	}
}

func TestSettingsSaveWithoutWizardNeedsNoFeed(t *testing.T) {
	c := noticeOperations()
	c.controller.Config = *c.dashboard.Config()
	openSettingsFromLaunchFailure(c.dashboard)
	save := c.dashboard.HandleKey(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl}).(tui.DashboardActionSaveSetup)
	c.applyDashboardIoUpdate(dashboardIoUpdateSetupSaved{
		generation: save.Generation, config: c.controller.Config,
		receipt: &client.SetupSaveReceipt{Incarnation: "daemon", Revision: 2},
	})
	if c.dashboard.ModalOpen() || len(c.pendingRuntimeUpdates) != 0 {
		t.Fatal("a save without a launch wizard waited for a feed")
	}
}
