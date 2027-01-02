package cli

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
)

// A Resume whose session directory is gone ends in a launch that names the
// directory the person chose and whether to restore the saved edits, and the
// daemon request carries both. The dialog opens from the preflight's answer,
// and the daemon's answer about the typed directory reaches it.
func TestMissingDirectoryResumeCarriesTheChosenDirectoryToTheRequest(t *testing.T) {
	c := noticeOperations()
	pre := startResumeCheck(t, c.dashboard)
	launch := pre.Launch
	receipt := core.ResumeRepositorySourceReceipt{CheckpointSha256: "abc123"}
	c.applyDashboardIoUpdate(dashboardIoUpdateResumeRepositoryPreflight{
		generation: c.dashboard.SessionPreflightGeneration(),
		launch:     launch,
		apply: resumeRepositoryPreflightApply{preflight: core.ResumeRepositorySourcePreflightMissingDirectory{
			Receipt:                  receipt,
			OriginalDirectory:        "/home/dev/gone",
			TargetID:                 "podman",
			HasSavedUncommittedEdits: true,
		}},
	})

	c.dashboard.HandlePaste("/srv/replacement")
	check, ok := c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter}).(tui.DashboardActionValidateReplacementDirectory)
	if !ok || check.TargetTemplateID != "podman" || check.Directory != "/srv/replacement" {
		t.Fatalf("Enter checks the typed directory on the session's target: %#v", check)
	}
	c.applyDashboardIoUpdate(dashboardIoUpdateReplacementDirectoryValidation{
		context:  c.dashboard.PathInputContext(),
		resolved: "/srv/real/replacement",
	})
	terminal := newDashboardTerminal(120, 40)
	draw := func() {
		terminal.draw(func(frame *chat.Frame) { tui.RenderCombined(frame, c.dashboard, nil, nil, false) })
	}
	draw()
	// The answer moved focus to the opt-in; tick it and move to Resume.
	c.dashboard.HandleKey(tea.KeyPressMsg{Code: ' ', Text: " "})
	for range 2 {
		draw()
		c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyTab})
	}
	confirmed, ok := c.dashboard.HandleKey(tea.KeyPressMsg{Code: tea.KeyEnter}).(tui.DashboardActionConfirmMissingDirectoryResume)
	if !ok {
		t.Fatal("Resume confirms the chosen directory")
	}
	if confirmed.Receipt.CheckpointSha256 != receipt.CheckpointSha256 {
		t.Fatalf("receipt %#v", confirmed.Receipt)
	}
	request := resumeSessionRequest(confirmed.Launch, &confirmed.Receipt)
	if request.ProjectDirectory == nil || *request.ProjectDirectory != "/srv/real/replacement" || !request.RestoreUncommittedEdits {
		t.Fatalf("request %#v", request)
	}
	if request.SessionID != "session-1" || request.RepositoryPreflight == nil || request.RepositoryPreflight.CheckpointSha256 != receipt.CheckpointSha256 {
		t.Fatalf("request lost the launch's own fields: %#v", request)
	}

	// An ordinary resume names no directory and restores nothing.
	plain := resumeSessionRequest(launch.(tui.DashboardActionResumeSession), nil)
	if plain.ProjectDirectory != nil || plain.RestoreUncommittedEdits {
		t.Fatalf("an ordinary resume carries %#v", plain)
	}
}
