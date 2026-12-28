package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestGitIdentitySaveUnderSettingsAfterAvailabilityLoss(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume GitIdentityResume
	}{
		{"BeginNewWithoutProfiles", GitIdentityResumeBeginNew{}},
		{"CopiedWizardWithoutTargets", GitIdentityResumeNewSessionWizard{Reason: "Project unavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dashboardWithSession(runningSession())
			d.RequireGitIdentityCheck()
			d.holdForGitIdentity(tc.resume)
			name, email := "Ada", "ada@example.com"
			d.ApplyGitIdentityCheck(client.GitIdentity{Name: &name}, nil)
			for _, r := range email {
				d.HandleKey(key(r))
			}
			action := d.HandleKey(key(tea.KeyEnter))
			if _, ok := action.(DashboardActionSaveGitIdentity); !ok {
				t.Fatalf("expected Git save, got %T", action)
			}
			openSettingsFromLaunchFailure(t, d)
			settings := setupDialogMut(d.mode)
			answer := availabilityAnswer(d, nil, nil)
			choices := answer.Profiles
			if _, copyWizard := tc.resume.(GitIdentityResumeNewSessionWizard); copyWizard {
				choices = answer.Targets
			}
			if len(choices) == 0 {
				t.Fatal("fixture has no choices to lose")
			}
			for id := range choices {
				choices[id] = wiretypes.AvailabilityVerdict{Kind: wiretypes.AvailabilityVerdictMissing, Reason: "unavailable"}
			}
			d.SetRuntimeConfig(*d.config.Get(), core.NewSharedSnapshot(answer))
			d.ApplyGitIdentitySave(client.GitIdentity{Name: &name, Email: &email}, nil)
			if setupDialogMut(d.mode) != settings {
				t.Fatal("Git save replaced the visible Settings draft")
			}
			d.HandleKey(key(tea.KeyEscape))
			if !isMode[ModeDashboard](d.mode) {
				t.Fatalf("closing Settings after Git save revealed %T, want dashboard", d.mode)
			}
		})
	}
}
