package tui

import (
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func openSettingsFromLaunchFailure(t *testing.T, d *DashboardState) {
	t.Helper()
	d.ShowLaunchFailure("failed", nil)
	d.HandleKey(key('s'))
	if !isMode[ModeSetup](d.mode) {
		t.Fatalf("Settings did not open: %T", d.mode)
	}
}

func TestSettingsOverlayReturnsToImportQuestion(t *testing.T) {
	for _, exit := range []string{"Save", "Discard"} {
		t.Run(exit, func(t *testing.T) {
			d := dashboardWithSession(stoppedSession())
			d.ShowImportProgress("Chosen session")
			d.ShowImportBundleConfirmation(nil, nil, nil, nil, core.ManagedWorktreeOptions{}, "/work/repo")
			openSettingsFromLaunchFailure(t, d)
			setupChoose(t, d, "phone")
			setupChoose(t, d, "enabled")
			d.HandleKey(key(tea.KeyEscape))
			if exit == "Save" {
				save, saved := setupSave(t, d, "Save and Close")
				d.SetupSaved(save.Generation, saved, false, nil)
			} else {
				d.HandleKey(key(tea.KeyEscape))
				if !isMode[ModeConfirm](d.mode) {
					t.Fatalf("expected discard prompt, got %T", d.mode)
				}
				d.HandleKey(key(tea.KeyRight))
				d.HandleKey(key(tea.KeyEnter))
			}
			action := d.HandleKey(key(tea.KeyEnter))
			answer, ok := action.(DashboardActionConfirmImportBundle)
			if !ok || !answer.Accepted || answer.ProjectRoot != "/work/repo" {
				t.Fatalf("expected Continue on original import, got %#v", action)
			}
		})
	}
}

func TestSettingsOverlayDeliversResumeFailure(t *testing.T) {
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	d := attachedWizards(t, configuration)["resume"]
	wizard := resumeWizard(d)
	d.openWizard().Form().Focus(WizardControlSubmit)
	if check := readyKey(d, key(tea.KeyEnter)); !isValidateSessionMounts(check) {
		t.Fatalf("launch check %s", wzDebug(check))
	}
	openSettingsFromLaunchFailure(t, d)
	d.FailResumePreflight("offline")
	if !isMode[ModeSetup](d.mode) {
		t.Errorf("result closed Settings: %T", d.mode)
	}
	if wizard.preflightError == nil || *wizard.preflightError != "offline" {
		t.Error("Resume did not receive its preflight failure")
	}
	d.HandleKey(key(tea.KeyEscape))
	if mode, ok := d.mode.(ModeResume); !ok || mode.ResumeWizard != wizard {
		t.Errorf("expected original Resume after closing Settings, got %T", d.mode)
	}
}

func TestRemoteRepairUnderSettings(t *testing.T) {
	for _, dialog := range []string{"confirmation", "failure"} {
		for _, change := range []string{"unchanged", "unknown save", "target replaced", "project removed", "project edited", "no targets"} {
			t.Run(dialog+"/"+change, func(t *testing.T) {
				configuration := config()
				configuration.Targets["podman"] = containerTarget("alpha", "image")
				d := attachedWizards(t, configuration)["new session"]
				draft := newWizard(d)
				if check, _ := d.TakePrerequisiteCheck(); !isValidateSessionMounts(check) {
					t.Fatalf("launch check %s", wzDebug(check))
				}
				generation := d.SessionPreflightGeneration()
				d.BeginRemoteSessionPreflight(generation)
				openSettingsFromLaunchFailure(t, d)
				retry := DashboardActionPreflightCreateSession{Launch: d.createSessionActionWithoutClosing(draft)}
				failure := "Git tracking needs repair"
				d.ApplyRemoteSessionPreflight(generation, nil, nil, &failure)
				if dialog == "confirmation" {
					d.ShowRemoteRepairConfirmation("hel", []core.LocalRemoteRepair{dialogsTestRepair()}, retry)
				} else {
					d.ShowLaunchFailure("no remote", retry)
				}
				changed := configuration
				switch change {
				case "unknown save":
					d.RetireWizardLaunchChecks()
				case "target replaced", "no targets":
					changed = config()
					delete(changed.Targets, "podman")
					if change == "target replaced" {
						changed.Targets["spare"] = containerTarget("", "image")
					}
				case "project removed":
					changed = wzConfigWithoutBundle(&configuration, "hel")
				case "project edited":
					changed.Bundles = config().Bundles
					changed.Bundles["hel"].Repositories[0].Github = new("someone/else")
				}
				d.SetConfig(changed)
				if !isMode[ModeSetup](d.mode) {
					t.Fatalf("lost Settings, got %T", d.mode)
				}
				if action := d.HandleKey(key(tea.KeyEscape)); !wizardActionIsNone(action) {
					t.Fatalf("closing Settings dispatched %T", action)
				}
				if change == "unchanged" {
					mode, ok := d.mode.(ModeConfirm)
					if !ok || !d.LaunchCheckCurrent(generation) {
						t.Fatalf("lost repair dialog or check, got %T", d.mode)
					}
					if dialog == "confirmation" {
						if _, ok := mode.confirmation.(ConfirmationRepairRepositoryRemotes); !ok {
							t.Fatalf("got %T", mode.confirmation)
						}
					} else if _, ok := mode.confirmation.(ConfirmationLaunchFailed); !ok {
						t.Fatalf("got %T", mode.confirmation)
					}
					return
				}
				if d.LaunchCheckCurrent(generation) {
					t.Error("obsolete launch check survived")
				}
				if change == "no targets" {
					if d.ModalOpen() {
						t.Fatalf("want dashboard, got %T", d.mode)
					}
					return
				}
				if mode, ok := d.mode.(ModeNew); !ok || mode.NewWizard != draft {
					t.Fatalf("want original New draft, got %T", d.mode)
				}
				switch change {
				case "target replaced":
					if draft.Step() != WizardStepTarget || draft.TargetID(d) != "spare" {
						t.Fatal("expected replacement target")
					}
				case "project removed":
					if draft.Step() != WizardStepBundle || draft.bundle != "" {
						t.Fatal("expected project selection without the removed project")
					}
				case "project edited", "unknown save":
					if draft.Step() != WizardStepReview || draft.remotePreflightError != nil {
						t.Fatal("expected a fresh check of the edited project")
					}
				}
			})
		}
	}
}

func TestRawConversionUnderSettings(t *testing.T) {
	d := dashboardWithSession(stoppedSession())
	launch := resumeLaunch(t, pressResume(t, d))
	draft := resumeWizard(d)
	openSettingsFromLaunchFailure(t, d)
	d.ShowRawConversionConfirmation(launch, resumeReceipt(), rawConversionPreview())
	changed := config()
	changed.Targets["podman"] = containerTarget("elsewhere", "image")
	d.SetupSaved(d.mode.(ModeSetup).generation, changed, false, nil)
	if mode, ok := d.mode.(ModeResume); !ok || mode.ResumeWizard != draft || draft.step != WizardStepTarget {
		t.Fatalf("stale conversion after target change: got %T at step %v", d.mode, draft.step)
	}
}

func TestResumeOriginSettings(t *testing.T) {
	for _, exit := range []string{"Save", "Discard", "failed Save"} {
		t.Run(exit, func(t *testing.T) {
			d, draft := resumeOrigin(t, false)
			d.HandlePaste("/srv/b")
			d.HandleKey(dialogsControlKey(' '))
			context := d.PathInputContext()
			openSettingsFromLaunchFailure(t, d)
			d.ApplyPathCompletions(context, "/srv/b", core.PathCompletion{Candidates: []string{"/srv/bifrost/", "/srv/bridge/"}}, nil)
			setupChoose(t, d, "phone")
			setupChoose(t, d, "enabled")
			d.HandleKey(key(tea.KeyEscape))
			if exit != "Discard" {
				save, saved := setupSave(t, d, "Save and Close")
				if exit == "Save" {
					d.SetupSaved(save.Generation, saved, false, nil)
				} else {
					d.SetupSaved(save.Generation, saved, false, errors.New("offline"))
					if !isMode[ModeSetup](d.mode) {
						t.Fatal("failed Save closed Settings")
					}
				}
			}
			if exit != "Save" {
				d.HandleKey(key(tea.KeyEscape))
				d.HandleKey(key(tea.KeyRight))
				d.HandleKey(key(tea.KeyEnter))
			}
			origin := dialogsRepositoryOrigin(t, d)
			if origin.replacement.Value() != "/srv/b" || !origin.replacement.IsCompleting() {
				t.Fatal("lost typed path or its completion")
			}
			d.underOverlays(func() {
				if d.openWizard() != draft {
					t.Errorf("expected Resume under origin, got %T", d.mode)
				}
			})
		})
	}
}

func TestRetireWizardLaunchChecks(t *testing.T) {
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	for _, name := range []string{"new session", "resume"} {
		t.Run(name, func(t *testing.T) {
			d := attachedWizards(t, configuration)[name]
			draft := d.openWizard()
			profile := draft.Profile(d)
			generation := d.SessionPreflightGeneration()
			switch w := draft.(type) {
			case *NewWizard:
				d.BeginRemoteSessionPreflight(generation)
			case *ResumeWizard:
				d.beginResumePreflight(w)
			default:
				t.Fatal("unexpected wizard")
			}
			draft.FormMut().SetSubmissionPending(true)
			openSettingsFromLaunchFailure(t, d)
			d.RetireWizardLaunchChecks()
			d.ApplyRemoteSessionPreflight(generation, nil, nil, nil)
			if !isMode[ModeSetup](d.mode) || d.LaunchCheckCurrent(generation) || d.resumePreflightInFlight() {
				t.Fatal("lost Settings or kept the launch check")
			}
			d.HandleKey(key(tea.KeyEscape))
			if d.openWizard() != draft || draft.Profile(d) != profile || draft.TargetID(d) != "podman" ||
				len(draft.Mounts().mounts) != 1 || draft.Mounts().mounts[0].Source != cacheMount().Source || draft.Form().SubmissionPending() {
				t.Fatal("expected the same editable draft")
			}
			var check DashboardAction
			if name == "new session" {
				check, _ = d.TakePrerequisiteCheck()
			} else {
				draft.FormMut().Focus(WizardControlSubmit)
				check = readyKey(d, key(tea.KeyEnter))
			}
			if !isValidateSessionMounts(check) {
				t.Fatalf("expected fresh mount check, got %T", check)
			}
		})
	}
}

func TestRetireSkippedResumeUnderSettings(t *testing.T) {
	for _, prompt := range []string{"origin", "conversion", "none"} {
		t.Run(prompt, func(t *testing.T) {
			d := dashboardWithSession(stoppedSession())
			launch := resumeLaunch(t, pressResume(t, d))
			w := resumeWizard(d)
			w.step = WizardStepLaunching
			w.profileStepSkipped, w.targetStepSkipped = true, true
			openSettingsFromLaunchFailure(t, d)
			switch prompt {
			case "origin":
				d.ShowRepositoryOriginDialog("session-1", "hel", "b41dc78", "old", "configured", launch)
			case "conversion":
				d.ShowRawConversionConfirmation(launch, resumeReceipt(), rawConversionPreview())
			}
			d.RetireWizardLaunchChecks()
			d.HandleKey(key(tea.KeyEscape))
			if d.openWizard() != w || w.SkipsReview() || w.step != WizardStepReview || d.resumePreflightInFlight() {
				t.Fatal("expected explicit Resume review")
			}
			resumeLaunch(t, readyKey(d, key(tea.KeyEnter)))
		})
	}
}

func TestRetireSkippedNewUnderSettings(t *testing.T) {
	configuration := config()
	configuration.Targets["podman"] = containerTarget("alpha", "image")
	d := attachedWizards(t, configuration)["new session"]
	w := newWizard(d)
	w.mounts.mounts = nil
	w.step = WizardStepLaunching
	w.profileStepSkipped, w.targetStepSkipped = true, true
	d.ApplyRemoteSessionPreflight(d.SessionPreflightGeneration(), nil, nil, nil)
	openSettingsFromLaunchFailure(t, d)
	d.RetireWizardLaunchChecks()
	d.HandleKey(key(tea.KeyEscape))
	if d.openWizard() != w || w.SkipsReview() || w.step != WizardStepReview || w.checkedPlan != nil {
		t.Fatal("expected explicit New review without the old plan")
	}
	check, _ := d.TakePrerequisiteCheck()
	if _, ok := check.(DashboardActionPreflightCreateSession); !ok {
		t.Fatalf("expected a fresh check before Create, got %T", check)
	}
}
