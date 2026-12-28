package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// waits draws the wizard and reports whether it waits. The directory editor
// draws no "Working…" of its own.
func waits(dashboard *DashboardState) bool {
	drawn := strings.Join(capturedDrawn(dashboard, 120, 40), "\n")
	return dashboard.openWizard().Form().SubmissionPending() || strings.Contains(drawn, "Working…")
}

// leaveEditor presses Back in the directory editor and discards its draft.
func leaveEditor(dashboard *DashboardState) {
	dashboard.openWizard().Form().Focus(WizardControlBack)
	readyKey(dashboard, key(tea.KeyEnter))
	if dashboard.openWizard().Form().ConfirmationOpen() {
		readyKey(dashboard, key(tea.KeyTab))
		readyKey(dashboard, key(tea.KeyEnter))
	}
}

// A wizard waits for a path check only while its draft is the one the check
// was asked for, and takes no answer it does not wait for.
// Hard-won: #2468: a changed draft kept waiting, or took the old answer
func TestAWizardPathCheckEndsWhenItsDraftChanges(t *testing.T) {
	complete := func(t *testing.T, dashboard *DashboardState, insert string) {
		t.Helper()
		action, ok := readyKey(dashboard, wizardsCtrlSpace()).(DashboardActionCompletePath)
		if !ok {
			t.Fatal("no completion")
		}
		dashboard.ApplyPathCompletions(dashboard.PathInputContext(), action.Prefix, core.PathCompletion{Insert: &insert}, nil)
	}
	retype := func(t *testing.T, dashboard *DashboardState) {
		readyKey(dashboard, key('x'))
		readyKey(dashboard, key(tea.KeyBackspace))
	}
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	for change, edit := range map[string]func(*testing.T, *DashboardState){
		"typed and deleted": retype,
		"completed":         func(t *testing.T, dashboard *DashboardState) { complete(t, dashboard, "/opt/other/deep/") },
		"left":              func(t *testing.T, dashboard *DashboardState) { leaveEditor(dashboard) },
	} {
		for name, dashboard := range attachedWizards(t, configuration) {
			t.Run("directory editor/"+change+"/"+name, func(t *testing.T) {
				dashboard.activateWizardControl(dashboard.openWizard(), WizardControlAdd)
				wizard := dashboard.openWizard()
				wizard.MountsMut().source = chat.PathInputFromValue("/opt/other")
				wizard.MountsMut().destination = chat.PathInputFromValue("/mnt/other")
				context := askPath(t, dashboard)
				wizard.Form().Focus(WizardControlMountSource)
				if !waits(dashboard) {
					t.Fatal("the wait is not shown")
				}
				// Moving in the text changes nothing the check was asked for.
				readyKey(dashboard, key(tea.KeyLeft))
				readyKey(dashboard, key(tea.KeyEnd))
				if !waits(dashboard) {
					t.Error("moving the cursor ended the wait")
				}
				edit(t, dashboard)
				if waits(dashboard) {
					t.Fatal("still waiting for the check of another draft")
				}
				dashboard.ApplyResolvedMountSource(context, "/opt/other", "", nil, errors.New("machine request cancelled"))
				dashboard.ApplyResolvedMountSource(context, "/opt/other", "/opt/other", nil, nil)
				if mounts := dashboard.openWizard().Mounts(); len(mounts.mounts) != 1 || mounts.error != nil {
					t.Fatalf("directories %v, error %v", mounts.mounts, mounts.error)
				}
				if change != "left" {
					askPath(t, dashboard)
				}
			})
		}
	}
	for change, edit := range map[string]func(*testing.T, *DashboardState){
		"typed and deleted": retype,
		"completed":         func(t *testing.T, dashboard *DashboardState) { complete(t, dashboard, "/work/project/") },
		"new repository": func(t *testing.T, dashboard *DashboardState) {
			focusProjectControl(dashboard, WizardControlNewRepository)
			readyKey(dashboard, key(' '))
		},
	} {
		t.Run("project directory/"+change, func(t *testing.T) {
			dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
			readyOpenNewWizard(dashboard)
			typeSource(dashboard, "/work/p")
			if action := readyKey(dashboard, key(tea.KeyEnter)); !isValidateProjectDirectory(action) {
				t.Fatalf("path check %s", wzDebug(action))
			}
			context := dashboard.PathInputContext()
			if !waits(dashboard) {
				t.Fatal("the wait is not shown")
			}
			edit(t, dashboard)
			dashboard.ApplyResolvedProjectDirectory(context, "/work/p", "", core.ManagedWorktreeOptions{}, nil, errors.New("machine request cancelled"))
			dashboard.ApplyResolvedProjectDirectory(context, "/work/p", "/work/p", core.ManagedWorktreeOptions{}, nil, nil)
			if action, ok := dashboard.TakePrerequisiteCheck(); ok {
				t.Fatalf("the old answer went on to %s", wzDebug(action))
			}
			wizard := newWizard(dashboard)
			if waits(dashboard) || wizard.step != WizardStepProjectDirectory || wizard.projectDirectoryError != nil {
				t.Fatalf("waiting %t, step %v, error %v", waits(dashboard), wizard.step, wizard.projectDirectoryError)
			}
			action := activateProjectControl(dashboard, WizardControlNext)
			if _, creates := action.(DashboardActionCreateProject); creates != (change == "new repository") || wizardActionIsNone(action) {
				t.Fatalf("action %s", wzDebug(action))
			}
		})
	}
}

// A path check and a completion can both return while Settings has focus.
func TestWizardPathRepliesUnderSettings(t *testing.T) {
	dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
	readyOpenNewWizard(dashboard)
	typeSource(dashboard, "/work/p")
	if action := readyKey(dashboard, key(tea.KeyEnter)); !isValidateProjectDirectory(action) {
		t.Fatalf("path check %s", wzDebug(action))
	}
	wizard := newWizard(dashboard)
	action, ok := readyKey(dashboard, wizardsCtrlSpace()).(DashboardActionCompletePath)
	if !ok {
		t.Fatal("no completion")
	}
	draft := dashboard.PathInputContext()
	dashboard.BeginSetup()
	settings := dashboard.PathInputContext()
	if settings == draft || !dashboard.HasPathDraft(draft) {
		t.Fatal("Settings displaced the wizard path draft")
	}
	dashboard.ApplyResolvedProjectDirectory(draft, "/work/p", "", core.ManagedWorktreeOptions{}, nil, errors.New("unavailable"))
	if wizard.projectDirectoryError == nil || wizard.form.SubmissionPending() {
		t.Fatal("the hidden wizard missed its path check")
	}
	insert := "/work/project/"
	dashboard.ApplyPathCompletions(draft, action.Prefix, core.PathCompletion{Insert: &insert}, nil)
	if wizard.projectDirectory.Value() != insert || dashboard.HasPathDraft(draft) || dashboard.PathInputContext() != settings {
		t.Fatal("the completion should change only the wizard draft")
	}
}
