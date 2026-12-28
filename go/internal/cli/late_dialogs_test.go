package cli

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/client"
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

// The question of an import survives Settings on a failed launch that came
// before or after it, and its answer still ends the import.
func TestSettingsOnAFailedLaunchKeepsTheImportQuestion(t *testing.T) {
	for _, failureFirst := range []bool{true, false} {
		c, updates := lateDashboard()
		if failureFirst {
			c.dashboard.ShowLaunchFailure("failed", tui.DashboardActionNone{})
		}
		updates <- dashboardImportUpdateFinished{taskID: 1, result: dashboardImportTaskResultNeedsBundle{}}
		c.drainImportTasks()
		if !failureFirst {
			c.dashboard.ShowLaunchFailure("failed", tui.DashboardActionNone{})
		}
		c.dashboard.HandleKey(tea.KeyPressMsg{Code: 's', Text: "s"})
		if got := importDialogText(t, c.dashboard); !strings.Contains(got, "Save and Close") {
			t.Errorf("failure first %v: Settings editor did not appear:\n%s", failureFirst, got)
		}
		c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
		answer := c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEscape})
		if _, ok := answer.(tui.DashboardActionConfirmImportBundle); !ok {
			t.Fatalf("failure first %v: the question is gone: %T", failureFirst, answer)
		}
		if err := applyDashboardAction(t.Context(), c, answer); err != nil {
			t.Fatal(err)
		}
		if c.pendingImport != nil || c.dashboard.ModalOpen() {
			t.Errorf("failure first %v: the import did not end", failureFirst)
		}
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

// A Resume with nothing left to choose starts its checks as soon as its record
// arrives, which only the host can do.
func TestARecordThatArrivesStartsTheChecksOfItsResume(t *testing.T) {
	config := core.DefaultConfig()
	config.Profiles = map[string]core.HarnessProfile{"codex-1": core.NewHarnessProfile(core.HarnessKindCodex, "/profiles/codex-1")}
	config.Targets = map[string]core.TargetTemplate{"local": core.TargetTemplateLocalBare{}}
	session := lifecycleSession("stopped", core.DefaultWorkspaceID, core.SessionStateStopped)
	directory := "/work/project"
	session.LastProfile, session.TargetTemplateID, session.ProjectDirectory = "codex-1", "local", &directory
	c := &dashboardContext{dashboard: tui.NewDashboardState(config, core.NewStateState(), map[string]wiretypes.ProfileQuota{})}
	c.dashboard.ShowResumeDialog(1, nil)
	c.applyDashboardIoUpdate(dashboardIoUpdateResumeCandidates{discoveryID: 1, candidates: client.ResumeCandidates{
		Candidates: []client.ResumeCandidate{client.ResumeCandidateOf(&session, &config)},
	}})
	c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyRight})
	action := c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if _, ok := action.(tui.DashboardActionLoadResumeRecord); !ok {
		t.Fatalf("Enter on the session: %T\n%s", action, importDialogText(t, c.dashboard))
	}
	c.applyDashboardIoUpdate(dashboardIoUpdateResumeRecord{sessionID: session.ID, record: &client.SessionRecordWithVerdict{
		Record: session, Verdict: wiretypes.SessionVerdict{Resume: wiretypes.SessionOfferReady},
	}})
	if len(c.uiRequestActions) != 1 {
		t.Fatalf("actions %v", c.uiRequestActions)
	}
	if _, ok := c.uiRequestActions[0].(tui.DashboardActionPreflightResumeRepositories); !ok {
		t.Errorf("the host is asked for %T", c.uiRequestActions[0])
	}
}
