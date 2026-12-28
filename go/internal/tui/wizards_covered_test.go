package tui

import (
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
	unavailable := "remote unavailable"
	var context string
	capacity := func(dashboard *DashboardState, known bool) {
		setLocalContainerCapacity(dashboard, core.HostContainerSize{Cpus: 12, MemoryBytes: 64 << 30},
			core.HostContainerSize{}, core.HostContainerSize{Cpus: 12, MemoryBytes: 48 << 30}, known)
	}
	answers := map[string]coveredAnswer{
		"new: repositories": {checking("new session"), func(d *DashboardState) {
			d.ApplyRemoteSessionPreflight(d.SessionPreflightGeneration(), wzRemoteHel(), nil, nil)
		}},
		"new: repositories failed": {checking("new session"), func(d *DashboardState) {
			d.ApplyRemoteSessionPreflight(d.SessionPreflightGeneration(), nil, nil, &unavailable)
		}},
		"new: repositories asked": {attached("new session"), func(d *DashboardState) {
			d.BeginRemoteSessionPreflight(d.SessionPreflightGeneration())
		}},
		"new: tracking needs repair": {checking("new session"), func(d *DashboardState) {
			d.ShowRemoteRepairConfirmation("hel", []core.LocalRemoteRepair{dialogsTestRepair()}, DashboardActionPreflightCreateSession{})
		}},
		"new: tracking repair failed": {checking("new session"), func(d *DashboardState) {
			d.ShowLaunchFailure("no remote", DashboardActionPreflightCreateSession{})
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
			d.underOverlays(func() { context = projectWizard(d).projectPicker.context() })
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
			settings := !isMode[ModeSetup](covered.mode)
			if settings {
				openSettingsFromLaunchFailure(t, covered)
			}
			coverWizard(covered)
			covered.notices.ClearAny()
			over := screen(covered)
			test.answer(covered)
			if got := screen(covered); !strings.Contains(strings.Join(got, "\n"), "Import failed") {
				t.Errorf("the dialog closed:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(over, "\n"))
			}
			uncoverWizard(covered)
			if settings {
				if !isMode[ModeSetup](covered.mode) {
					t.Fatalf("the answer closed Settings: %T", covered.mode)
				}
				covered.HandleKey(key(tea.KeyEscape))
			}
			if got := screen(covered); !slices.Equal(got, want) {
				t.Errorf("after the dialogs:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// Hard-won: #2442, #2620: Settings opened from Launch Failed covers the
// draft. Only cancelling the draft or finishing its check closes it.
func TestLaunchCheckUnderSettings(t *testing.T) {
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	for _, outcome := range []string{"cancel", "success", "target removed", "no targets", "profiles disabled"} {
		for name, d := range attachedWizards(t, configuration) {
			if outcome == "profiles disabled" && name == "move" {
				// Move can choose a provider without a profile.
				continue
			}
			t.Run(name+"/"+outcome, func(t *testing.T) {
				draft := d.openWizard()
				switch wizard := draft.(type) {
				case *NewWizard:
					d.BeginRemoteSessionPreflight(d.SessionPreflightGeneration())
				case *ResumeWizard:
					d.beginResumePreflight(wizard)
				default:
					t.Fatalf("unexpected wizard %T", draft)
				}
				generation := d.SessionPreflightGeneration()
				openSettingsFromLaunchFailure(t, d)
				if !d.LaunchCheckCurrent(generation) {
					t.Fatal("Settings ended the launch check")
				}
				switch outcome {
				case "success":
					d.FinishLaunchCheck()
				case "target removed", "no targets":
					changed := config()
					delete(changed.Targets, "podman")
					if outcome == "target removed" {
						changed.Targets["spare"] = containerTarget("", "image")
					}
					d.SetConfig(changed)
				case "profiles disabled":
					changed := config()
					changed.Targets = configuration.Targets
					for id, profile := range changed.Profiles {
						profile.Enabled = false
						changed.Profiles[id] = profile
					}
					d.SetConfig(changed)
				}
				if outcome != "cancel" && d.LaunchCheckCurrent(generation) {
					t.Fatal("the check survived its wizard under Settings")
				}
				if !isMode[ModeSetup](d.mode) {
					t.Fatalf("lost Settings, got %T", d.mode)
				}
				d.HandleKey(key(tea.KeyEscape))
				if outcome == "target removed" {
					if d.openWizard() != draft || draft.TargetID(d) != "spare" || draft.Step() != WizardStepTarget {
						t.Fatal("expected the same draft at the replacement target")
					}
					return
				}
				if outcome == "cancel" {
					if d.openWizard() != draft || !d.LaunchCheckCurrent(generation) {
						t.Fatal("closing Settings lost the original draft or its check")
					}
					d.CancelModal()
				}
				if d.ModalOpen() || d.LaunchCheckCurrent(generation) {
					t.Fatalf("expected the dashboard and a stale check, got %T", d.mode)
				}
			})
		}
	}
}

func resumeOrigin(t *testing.T, duringSettings bool) (*DashboardState, *ResumeWizard) {
	t.Helper()
	d := dashboardWithSession(stoppedSession())
	launch := resumeLaunch(t, pressResume(t, d))
	draft := resumeWizard(d)
	if duringSettings {
		openSettingsFromLaunchFailure(t, d)
	}
	d.ShowRepositoryOriginDialog("session-1", "hel", "b41dc78", "old", "configured", launch)
	return d, draft
}

func TestResumeOriginDestinationChanged(t *testing.T) {
	for _, change := range []string{"host", "target", "profile", "no targets", "no profiles", "submitted"} {
		for _, when := range []string{"before", "during"} {
			if change == "submitted" && when == "during" {
				continue
			}
			t.Run(change+"/"+when, func(t *testing.T) {
				d, draft := resumeOrigin(t, when == "during")
				if when == "before" {
					if change == "submitted" {
						d.HandlePaste("owner/repo")
						if _, ok := d.HandleKey(key(tea.KeyEnter)).(DashboardActionReplaceResumeRepositoryOrigin); !ok {
							t.Fatal("replacement not submitted")
						}
					}
					openSettingsFromLaunchFailure(t, d)
				}
				generation := d.SessionPreflightGeneration()
				changed := config()
				switch change {
				case "host", "submitted":
					changed.Targets["podman"] = containerTarget("elsewhere", "image")
				case "target":
					delete(changed.Targets, "podman")
					changed.Targets["spare"] = containerTarget("", "image")
				case "profile":
					delete(changed.Profiles, draft.destinationProfile())
				case "no targets":
					clear(changed.Targets)
				case "no profiles":
					clear(changed.Profiles)
				}
				d.SetupSaved(d.mode.(ModeSetup).generation, changed, false, nil)
				if d.LaunchCheckCurrent(generation) {
					t.Error("old origin check can still launch")
				}
				if change == "no targets" || change == "no profiles" {
					wzInDashboard(t, d)
					return
				}
				if mode, ok := d.mode.(ModeResume); !ok || mode.ResumeWizard != draft {
					t.Fatalf("want original Resume, got %T", d.mode)
				}
				if change == "profile" {
					if draft.step != WizardStepProfile || !d.profileOffered(draft.destinationProfile()) {
						t.Fatalf("step %v profile %q", draft.step, draft.destinationProfile())
					}
				} else if draft.step != WizardStepTarget || (change == "target" && draft.TargetID(d) != "spare") {
					t.Fatalf("step %v target %q", draft.step, draft.TargetID(d))
				}
			})
		}
	}
}
