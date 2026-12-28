package tui

import (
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
