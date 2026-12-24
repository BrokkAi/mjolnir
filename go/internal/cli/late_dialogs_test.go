package cli

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// lateDashboard is a dashboard whose one import reports through updates.
func lateDashboard() (*dashboardContext, chan dashboardImportUpdate) {
	updates := make(chan dashboardImportUpdate, 1)
	c := &dashboardContext{
		dashboard:    actionsPopulatedDashboard(),
		importTasks:  daemonfeed.NewFeed[dashboardImportUpdate](daemonfeed.NewChannelSource(updates)),
		activeImport: &activeDashboardImport{taskID: 1},
	}
	c.dashboard.ShowImportProgress("Chosen session")
	return c, updates
}

// The end of an import the person has left keeps what they opened since.
func TestTheEndOfAnImportKeepsWhatIsOpen(t *testing.T) {
	for name, update := range map[string]dashboardImportUpdateFinished{
		"cancelled": {taskID: 1, result: dashboardImportTaskResultCancelled{}},
		"question":  {taskID: 1, result: dashboardImportTaskResultNeedsBundle{}},
		"failed":    {taskID: 1, err: errors.New("offline")},
	} {
		t.Run(name, func(t *testing.T) {
			c, updates := lateDashboard()
			// Esc asks whether to cancel the import; the second button does.
			c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
			c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyRight})
			c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
			if c.dashboard.ModalOpen() {
				t.Fatal("the import is still open")
			}
			c.dashboard.BeginGo(tui.GoMode{}, true, nil)
			wizard := importDialogText(t, c.dashboard)
			emptyBar(c.dashboard)
			updates <- update
			c.drainImportTasks()
			if update.err != nil {
				c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
			}
			if got := importDialogText(t, c.dashboard); !strings.Contains(got, "New session") || !strings.Contains(wizard, "New session") {
				t.Errorf("the wizard closed:\n%s", got)
			}
			if c.pendingImport != nil {
				t.Error("an import nobody sees waits for an answer")
			}
		})
	}
}

// The Resume wizard of a session just imported opens on the dashboard only.
func TestAnImportedSessionDoesNotReplaceAnOpenWizard(t *testing.T) {
	c, _ := lateDashboard()
	c.dashboard.FinishImport()
	session := lifecycleSession("imported", core.DefaultWorkspaceID, core.SessionStateStopped)
	workspace := core.DefaultWorkspaceID
	c.dashboard.SetActiveWorkspace(&workspace)
	c.workspaceID = workspace
	bundle := core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{}}
	c.controller.Config.Bundles = map[string]core.ProjectBundle{session.BundleID: bundle}
	c.dashboard.BeginGo(tui.GoMode{}, true, nil)
	c.applyDashboardIoUpdate(dashboardIoUpdateImportedSessionApplied{applied: importedDashboardSessionApply{
		verdict: wiretypes.SessionVerdict{Resume: wiretypes.SessionOfferReady}, harness: "codex", nativeSessionID: "native", session: session, bundle: bundle,
	}})
	if got := importDialogText(t, c.dashboard); !strings.Contains(got, "New session") {
		t.Errorf("the wizard was replaced:\n%s", got)
	}
}
