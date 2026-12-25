package tui

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// An answer that arrives while dialogs cover the wizard or dialog that waits
// for it leaves them on screen, and does to its screen what it does uncovered.
// Hard-won: #2442: an answer under a dialog was dropped or closed the dialog
func TestAnAnswerUnderDialogsReachesItsScreen(t *testing.T) {
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	attached := func(name string) func(*testing.T) *DashboardState {
		return func(t *testing.T) *DashboardState { return attachedWizards(t, configuration)[name] }
	}
	checking := func(name string) func(*testing.T) *DashboardState {
		return func(t *testing.T) *DashboardState {
			dashboard := attached(name)(t)
			if name == "new session" {
				if check, _ := dashboard.TakePrerequisiteCheck(); !isValidateSessionMounts(check) {
					t.Fatalf("launch check %s", wzDebug(check))
				}
				dashboard.BeginRemoteSessionPreflight(dashboard.SessionPreflightGeneration())
				return dashboard
			}
			dashboard.openWizard().Form().Focus(WizardControlSubmit)
			if check := readyKey(dashboard, key(tea.KeyEnter)); !isValidateSessionMounts(check) {
				t.Fatalf("launch check %s", wzDebug(check))
			}
			return dashboard
		}
	}
	launch := dialogsResumeLaunch()
	origin := func(dashboard *DashboardState) {
		dashboard.ShowRepositoryOriginDialog("session-1", "bifrost", "b41dc78", "https://github.com/a/b.git", "a/b", launch)
	}
	unavailable := errors.New("remote unavailable")
	var context string
	capacity := func(dashboard *DashboardState, known bool) {
		setLocalContainerCapacity(dashboard, core.HostContainerSize{Cpus: 12, MemoryBytes: 64 << 30},
			core.HostContainerSize{}, core.HostContainerSize{Cpus: 12, MemoryBytes: 48 << 30}, known)
	}
	answers := map[string]coveredAnswer{
		"new: repositories": {checking("new session"), func(d *DashboardState) {
			d.ApplyRemoteSessionPreflight(d.SessionPreflightGeneration(), wzRemoteHel(), nil)
		}},
		"new: repositories failed": {checking("new session"), func(d *DashboardState) {
			d.ApplyRemoteSessionPreflight(d.SessionPreflightGeneration(), nil, unavailable)
		}},
		"new: repositories asked": {attached("new session"), func(d *DashboardState) {
			d.BeginRemoteSessionPreflight(d.SessionPreflightGeneration())
		}},
		"new: tracking needs repair": {checking("new session"), func(d *DashboardState) {
			d.ShowRemoteRepairConfirmation("hel", []core.LocalRemoteRepair{dialogsTestRepair()}, DashboardActionPreflightCreateSession{})
		}},
		"new: tracking repair failed": {checking("new session"), func(d *DashboardState) {
			d.ShowRemoteRepairFailure("no remote", DashboardActionPreflightCreateSession{})
		}},
		"new: directory failed": {checking("new session"), func(d *DashboardState) {
			d.ApplySessionMountPreflightFailure("/opt/cache", "missing")
		}},
		"new: capacity": {func(t *testing.T) *DashboardState {
			configuration := config()
			configuration.Targets["podman"] = wzAppleContainerTarget()
			dashboard := wzNewDashboard(configuration, core.NewStateState())
			capacity(dashboard, true)
			readyOpenNewWizard(dashboard)
			readyKey(dashboard, key(tea.KeyEnter))
			readyKey(dashboard, key(tea.KeyTab))
			readyKey(dashboard, key(tea.KeyBackspace))
			readyKey(dashboard, key('2'))
			if wizard := newWizard(dashboard); wizard.resourceAllocation == nil {
				t.Fatalf("size error %v", *wizard.sizingError)
			}
			return dashboard
		}, func(d *DashboardState) { capacity(d, false) }},
		"new: provider profile": {func(t *testing.T) *DashboardState {
			dashboard := wzNewDashboard(config(), core.NewStateState())
			readyOpenNewWizard(dashboard)
			readyKey(dashboard, key(tea.KeyLeft))
			if _, ok := readyKey(dashboard, key(tea.KeyEnter)).(DashboardActionSelectProviderProfile); !ok {
				t.Fatal("no provider selection")
			}
			return dashboard
		}, func(d *DashboardState) {
			d.ApplyProviderProfileSelection(d.SessionPreflightGeneration(), "claude-1", nil)
		}},
		"new: projects": {func(t *testing.T) *DashboardState {
			dashboard := dashboardAtProjectPicker(t)
			activateProjectControl(dashboard, WizardControlProjectGithub)
			takeProjectRequest(t, dashboard)
			return dashboard
		}, func(d *DashboardState) {
			d.underConfirmations(func() { context = projectWizard(d).projectPicker.context() })
			d.ApplyProjectDiscovery(context, discoveredProjects([]core.ProjectEntry{discoveredRepository("owner/app")}), nil)
		}},
		"new: project history": {func(t *testing.T) *DashboardState {
			dashboard := wzNewDashboard(singleRawConfig(), core.NewStateState())
			readyOpenNewWizard(dashboard)
			return dashboard
		}, func(d *DashboardState) {
			stored := core.NewStateState()
			stored.RememberProjectDirectory("local", "/work/recent")
			d.ApplyMountHistory(wzMountHistory(&stored))
		}},
		"resume: failed":           {checking("resume"), func(d *DashboardState) { d.FailResumePreflight("offline") }},
		"resume: directory failed": {checking("resume"), func(d *DashboardState) { d.ApplySessionMountPreflightFailure("/opt/cache", "missing") }},
		"resume: checked":          {checking("resume"), func(d *DashboardState) { d.FinishLaunchCheck() }},
		"resume: origin moved":     {checking("resume"), origin},
		"resume: raw checkout": {checking("resume"), func(d *DashboardState) {
			d.ShowRawConversionConfirmation(launch, resumeReceipt(), rawConversionPreview())
		}},
		"resume: origin still absent": {func(t *testing.T) *DashboardState { d := checking("resume")(t); origin(d); return d }, func(d *DashboardState) { d.ApplyRepositoryOriginFailure("bifrost", "absent") }},
		"resume: failed while opening": {func(t *testing.T) *DashboardState {
			dashboard := checking("resume")(t)
			dashboard.openWizard().SetStep(WizardStepLaunching)
			return dashboard
		}, func(d *DashboardState) { d.FailResumePreflight("offline") }},
		"restore: failed":           {checking("restore"), func(d *DashboardState) { d.FailResumePreflight("offline") }},
		"restore: directory failed": {checking("restore"), func(d *DashboardState) { d.ApplySessionMountPreflightFailure("/opt/cache", "missing") }},
		"restore: checked": {checking("restore"), func(d *DashboardState) {
			d.StartArchiveRestore(DashboardActionRestoreArchivedSession{WikiID: "wiki-1"})
		}},
	}
	maps.Copy(answers, dialogAnswers())
	for name, test := range answers {
		t.Run(name, func(t *testing.T) {
			screen := func(dashboard *DashboardState) []string {
				lines := capturedDrawn(dashboard, 120, 40)
				if origin, ok := dashboard.mode.(ModeRepositoryOrigin); ok && origin.error != nil {
					lines = append(lines, *origin.error)
				}
				return lines
			}
			open := test.open(t)
			open.notices.ClearAny()
			before := screen(open)
			test.answer(open)
			want := screen(open)
			if slices.Equal(before, want) {
				t.Fatal("the answer changes nothing on screen")
			}
			covered := test.open(t)
			coverWizard(covered)
			covered.notices.ClearAny()
			over := screen(covered)
			test.answer(covered)
			if got := screen(covered); !strings.Contains(strings.Join(got, "\n"), "Import failed") {
				t.Errorf("the dialog closed:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(over, "\n"))
			}
			uncoverWizard(covered)
			if got := screen(covered); !slices.Equal(got, want) {
				t.Errorf("after the dialogs:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// Opening Settings from a dialog leaves the wizard under it, as Cancel does.
func TestALaunchCheckEndsWhenSettingsReplaceItsWizard(t *testing.T) {
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	for name, dashboard := range attachedWizards(t, configuration) {
		generation := dashboard.SessionPreflightGeneration()
		dashboard.ShowLaunchFailure("failed", DashboardActionNone{})
		if !dashboard.LaunchCheckCurrent(generation) {
			t.Errorf("%s: a dialog ended the check", name)
		}
		dashboard.HandleKey(key(tea.KeyEsc))
		dashboard.ShowLaunchFailure("failed", nil)
		dashboard.activateConfirmationButton(dashboard.mode.(ModeConfirm).confirmation, 1)
		if dashboard.openWizard() != nil {
			t.Fatalf("%s: Settings did not open", name)
		}
		if dashboard.LaunchCheckCurrent(generation) {
			t.Errorf("%s: the check outlived its wizard", name)
		}
	}
}
