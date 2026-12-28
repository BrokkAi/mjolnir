package cli

import (
	"context"
	"io"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// A saved configuration change can reach Settings before the runtime feed.
func TestResumeAcrossSettingsSave(t *testing.T) {
	if rerunWithoutDaemon(t, "MJ_TEST_RESUME_SETTINGS_CHILD") {
		return
	}
	t.Run("replacement/own write", func(t *testing.T) { testResumeSaveOrder(t, "replacement", "feed first", "own write") })
	for _, order := range []string{"save first", "feed first"} {
		t.Run("raw/"+order+"/destination", func(t *testing.T) { testResumeSaveOrder(t, "raw", order, "destination") })
		for _, edit := range []string{"second origin", "both origins", "first origin only"} {
			t.Run("replacement/"+order+"/"+edit, func(t *testing.T) { testResumeSaveOrder(t, "replacement", order, edit) })
		}
		for _, answer := range []string{"editable", "ready", "replacement"} {
			t.Run(answer+"/"+order+"/added project", func(t *testing.T) { testResumeSaveOrder(t, answer, order, "added project") })
		}
		for _, answer := range []string{"moved", "editable"} {
			t.Run(answer+"/"+order+"/origin", func(t *testing.T) { testResumeSaveOrder(t, answer, order, "origin") })
		}
		t.Run("editable/"+order+"/unrelated", func(t *testing.T) { testResumeSaveOrder(t, "editable", order, "unrelated") })
	}
	for _, edit := range []string{"no feed", "missing receipt", "wrong incarnation"} {
		t.Run(edit, func(t *testing.T) { testResumeSaveOrder(t, "ready", "save first", edit) })
	}
	for _, answer := range []string{"ready", "mount"} {
		for _, edit := range []string{"rejected", "handoff", "timeout", "EOF", "server error", "unmarked 503", "unconfirmed delivery"} {
			t.Run(answer+"/"+edit, func(t *testing.T) { testResumeSaveOrder(t, answer, "save first", edit) })
		}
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

func settingsLaunchFeed(c *dashboardContext) *async.WatchCell[daemonfeed.RuntimeLaunchConfig] {
	feed := async.NewWatchCell(daemonfeed.RuntimeLaunchConfig{Config: c.controller.Config, Incarnation: "daemon", Revision: 1})
	c.runtimeConfig = daemonfeed.NewFeed(daemonfeed.NewWatchSource(feed))
	return feed
}

func settingsProject(config core.Config, github string) core.Config {
	config.Bundles = map[string]core.ProjectBundle{
		"hel": {PrimaryRepo: "project", Repositories: []core.ProjectRepository{{ID: "project", Github: &github, Destination: "project"}}},
	}
	return config
}

func testResumeSaveOrder(t *testing.T, answer, order, edit string) {
	c := noticeOperations()
	notices := chat.NewNotices()
	c.dashboard.ShareNotices(notices)
	tracker, changes := client.NewCriticalOperationTracker()
	c.criticalOperations = tracker
	c.autoAfk = &autoAfkReporter{}
	d := c.dashboard
	const id = "session-1"
	record := d.SessionRecord(id)
	if record == nil || record.Project != nil {
		t.Fatal("expected a legacy session without a project snapshot")
	}
	withOrigins := func(config core.Config, first, second string) core.Config {
		config.Bundles = maps.Clone(config.Bundles)
		config.Bundles[record.BundleID] = core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{
			{ID: "project", Github: &first, Destination: "project"},
			{ID: "lib", Github: &second, Destination: "lib"},
		}}
		return config
	}
	secondChanged := edit == "second origin" || edit == "both origins"
	heldReplacement := secondChanged || edit == "first origin only" || (edit == "added project" && answer == "replacement")
	if heldReplacement {
		d.SetConfig(withOrigins(*d.Config(), "owner/project", "owner/lib"))
	}
	c.controller.Config = *d.Config()
	feed := settingsLaunchFeed(c)
	initial := c.runtimeConfig.Latest()

	pre := startResumeCheck(t, d)
	held := dashboardIoUpdateResumeRepositoryPreflight{generation: d.SessionPreflightGeneration(), launch: pre.Launch}
	held.apply.preflight = core.ResumeRepositorySourcePreflightReady{}
	switch answer {
	case "moved":
		held.apply.preflight = core.ResumeRepositorySourcePreflightRepositoryMoved{Value: core.ResumeRepositorySourceMismatch{
			SessionID: id, RepositoryID: "project", MissingCommit: "abc", ArchivedOrigin: "old", ConfiguredOrigin: "owner/project",
		}}
	case "replacement", "editable":
		d.ShowRepositoryOriginDialog(id, "project", "abc", "old", "owner/project", pre.Launch)
		d.HandlePaste("owner/repo")
		held.generation = d.SessionPreflightGeneration()
		if answer == "editable" {
			break
		}
		submit := d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter}).(tui.DashboardActionReplaceResumeRepositoryOrigin)
		held.submittedRepositoryID = &submit.RepositoryID
		if secondChanged {
			held.apply.preflight = core.ResumeRepositorySourcePreflightRepositoryMoved{Value: core.ResumeRepositorySourceMismatch{
				SessionID: id, RepositoryID: "lib", MissingCommit: "def", ArchivedOrigin: "old", ConfiguredOrigin: "owner/lib",
			}}
		}
	case "raw":
		held.apply.preflight = core.ResumeRepositorySourcePreflightConvertingRawCheckout{Receipt: core.ResumeRepositorySourceReceipt{CheckpointSha256: "sha"}, Preview: &core.RawConversionPreview{}}
		c.applyDashboardIoUpdate(held)
		held.generation = d.SessionPreflightGeneration()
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
	case "destination":
		ack.config = settingsProject(initial.Config, "owner/project")
		ack.config.Bundles[record.BundleID].Repositories[0].Destination = "new-directory"
	case "origin":
		ack.config = settingsProject(initial.Config, "owner/changed")
	case "second origin", "both origins":
		ack.config = withOrigins(initial.Config, "owner/project", "owner/new-lib")
	case "added project":
		ack.config = initial.Config
		ack.config.Bundles = maps.Clone(initial.Config.Bundles)
		ack.config.Bundles["extra"] = settingsProject(initial.Config, "other/project").Bundles["hel"]
	case "unrelated", "own write", "first origin only":
		ack.config = initial.Config
		ack.config.Advanced.AutoAfkMinutes++
	case "missing receipt":
		ack.receipt = nil
	case "wrong incarnation":
		receipt.Incarnation = "previous"
	case "rejected":
		ack.err = &client.HttpApiError{Status: http.StatusBadRequest, Message: "refused"}
	case "handoff":
		ack.err = &client.HttpApiError{Status: http.StatusServiceUnavailable, Code: pointer("daemon_handoff"), Message: "restarting"}
	case "server error":
		ack.err = &client.HttpApiError{Status: http.StatusInternalServerError}
	case "unmarked 503":
		ack.err = &client.HttpApiError{Status: http.StatusServiceUnavailable}
	case "unconfirmed delivery":
		ack.err = &client.HttpApiError{Status: http.StatusConflict, Code: pointer(client.DeliveryUnconfirmedCode)}
	case "timeout":
		ack.err = context.DeadlineExceeded
	case "EOF":
		ack.err = io.EOF
	}
	if ack.err != nil {
		ack.receipt = nil
	}

	publish := func() {
		next := daemonfeed.RuntimeLaunchConfig{Config: ack.config, Incarnation: initial.Incarnation, Revision: 2}
		switch edit {
		case "both origins", "first origin only":
			// The watch coalesced Settings and the replacement's own write.
			second := "owner/lib"
			if secondChanged {
				second = "owner/new-lib"
			}
			next.Config = withOrigins(ack.config, "owner/repo", second)
			next.Revision = 3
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
	if answer == "ready" || answer == "mount" || answer == "moved" || heldReplacement {
		check(t, c.dashboardIoTx.Send(result))
		c.drainDashboardIo()
		if len(c.heldLaunchChecks) != 1 {
			t.Fatal("expected launch check held during save")
		}
	}
	if order == "feed first" {
		publish()
	}
	if changes.Borrow() != 0 {
		t.Fatal("submitted before acknowledgement")
	}
	check(t, c.dashboardIoTx.Send(ack))
	c.drainDashboardIo()
	if edit == "own write" {
		// The replacement publishes its own origin before returning Ready.
		feed.SendReplace(daemonfeed.RuntimeLaunchConfig{Config: settingsProject(ack.config, "owner/repo"), Incarnation: initial.Incarnation, Revision: 3})
		c.drainRuntimeConfig()
		c.drainDashboardIo()
	}
	if answer == "replacement" && !heldReplacement {
		check(t, c.dashboardIoTx.Send(held))
		c.drainDashboardIo()
	}
	if order == "save first" && ack.err == nil {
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
	unconfirmed := edit == "missing receipt" || edit == "wrong incarnation" || edit == "no feed"
	if unconfirmed {
		checkUnconfirmedSave(t, c, notices, edit != "missing receipt")
	}
	if _, saving := d.SavingOverWizard(); saving || len(c.pendingRuntimeUpdates) != 0 || len(c.heldLaunchChecks) != 0 {
		t.Fatal("save or launch check still pending")
	}
	if secondChanged || edit == "destination" || answer == "editable" || answer == "moved" {
		if changes.Borrow() != 0 || c.lifecycleOperations[id] != nil {
			t.Fatal("unexpected resume")
		}
		if edit == "unrelated" || edit == "added project" {
			action := d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
			if submit, ok := action.(tui.DashboardActionReplaceResumeRepositoryOrigin); !ok || submit.Replacement != "owner/repo" {
				t.Fatalf("lost editable origin after unrelated save: %#v", action)
			}
			return
		}
		if d.LaunchCheckCurrent(held.generation) || !d.LaunchCheckCurrent(d.SessionPreflightGeneration()) {
			t.Fatal("expected Resume with a fresh generation")
		}
		action := d.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		retry, ok := action.(tui.DashboardActionPreflightResumeRepositories)
		if !ok {
			t.Fatalf("expected a fresh preflight from Resume review, got %T", action)
		}
		if launch, ok := retry.Launch.(tui.DashboardActionResumeSession); !ok || launch.SessionID != id {
			t.Fatalf("lost original Resume: %#v", retry.Launch)
		}
		return
	}
	valid := edit == "added project" || edit == "first origin only" || edit == "own write" || edit == "unrelated" || edit == "reverted" || edit == "rejected" || edit == "handoff"
	if answer == "raw" {
		acceptRaw()
	} else {
		// A duplicate after confirmation must not submit again.
		if valid && changes.Borrow() == 0 {
			t.Fatal("lost a valid launch result during save")
		}
		check(t, c.dashboardIoTx.Send(result))
		c.drainDashboardIo()
	}
	operation := c.lifecycleOperations[id]
	if !valid {
		if operation != nil || changes.Borrow() != 0 {
			t.Error("started resume for the previous machine")
		}
		if d.LaunchCheckCurrent(held.generation) || !d.LaunchCheckCurrent(d.SessionPreflightGeneration()) {
			t.Error("expected Resume with a fresh generation")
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
			feed := settingsLaunchFeed(c)
			d.DispatchCommand(tui.CommandIdNewSessionWizard)
			generation := d.SessionPreflightGeneration()
			openSettingsFromLaunchFailure(d)
			save := d.HandleKey(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl}).(tui.DashboardActionSaveSetup)
			ack := dashboardIoUpdateSetupSaved{
				generation: save.Generation, config: settingsProject(*d.Config(), "owner/B"),
				receipt: &client.SetupSaveReceipt{Incarnation: "daemon", Revision: 2},
			}
			publish := func() {
				feed.SendReplace(daemonfeed.RuntimeLaunchConfig{Config: settingsProject(*d.Config(), "owner/C"), Incarnation: "daemon", Revision: 3})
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

func checkUnconfirmedSave(t *testing.T, c *dashboardContext, notices chat.Notices, waiting bool) {
	t.Helper()
	if waiting {
		if len(c.pendingRuntimeUpdates) != 1 {
			t.Fatal("expected the save to wait for the runtime feed")
		}
		c.pendingRuntimeUpdates[0].deadline = time.Now().Add(-time.Second)
		c.drainDashboardIo()
	}
	if !slices.ContainsFunc(notices.History(), func(n chat.NoticeRecord) bool { return n.Text == runtimeConfirmationMissing }) {
		t.Errorf("missing runtime confirmation notice in %+v", notices.History())
	}
}

func TestSettingsSaveKeepsNewWithoutConfirmation(t *testing.T) {
	for _, missing := range []string{"receipt", "feed"} {
		t.Run(missing, func(t *testing.T) {
			c := noticeOperations()
			d := c.dashboard
			notices := chat.NewNotices()
			d.ShareNotices(notices)
			c.controller.Config = *d.Config()
			settingsLaunchFeed(c)
			d.DispatchCommand(tui.CommandIdNewSessionWizard)
			generation := d.SessionPreflightGeneration()
			d.BeginRemoteSessionPreflight(generation)
			openSettingsFromLaunchFailure(d)
			save := d.HandleKey(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl}).(tui.DashboardActionSaveSetup)
			ack := dashboardIoUpdateSetupSaved{generation: save.Generation, config: c.controller.Config}
			if missing == "feed" {
				ack.receipt = &client.SetupSaveReceipt{Incarnation: "daemon", Revision: 2}
			}
			c.applyDashboardIoUpdate(ack)
			checkUnconfirmedSave(t, c, notices, missing == "feed")
			if _, saving := d.SavingOverWizard(); saving || d.LaunchCheckCurrent(generation) || !d.LaunchCheckCurrent(d.SessionPreflightGeneration()) {
				t.Fatal("expected a fresh check on the retained New draft")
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
	if c.dashboard.ModalOpen() || len(c.heldLaunchChecks) != 0 || len(c.pendingRuntimeUpdates) != 0 {
		t.Fatal("a save without a launch wizard waited for a feed")
	}
}
