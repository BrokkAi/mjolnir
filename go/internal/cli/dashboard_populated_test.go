// Port of the populated_dashboard fixture of mj-cli/src/dashboard/tests.rs.
//
// Shared by every dashboard test that needs a dashboard with profiles, a
// target and two sessions.

package cli

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/tui"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// populatedDashboard is a dashboard with profiles and a target, so the
// adaptive layout draws its three panes with text in them. The Codex
// profile's provider is already read, so no draw finds it changed.
func populatedDashboard() *tui.DashboardState {
	return populatedDashboardWith(func(*core.StateState) {})
}

// populatedDashboardWith is populatedDashboard with its two sessions
// adjusted before the dashboard first sees them.
func populatedDashboardWith(adjust func(*core.StateState)) *tui.DashboardState {
	config := core.DefaultConfig()
	for _, profile := range []struct {
		id   string
		kind core.HarnessKind
	}{
		{"claude-1", core.HarnessKindClaude},
		{"codex-1", core.HarnessKindCodex},
	} {
		config.Profiles[profile.id] = core.NewHarnessProfile(profile.kind, "/profiles/"+profile.id)
	}
	config.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: core.ContainerTemplate{Image: "ubuntu:24.04"},
	}
	github := "owner/project"
	config.Bundles["hel"] = core.ProjectBundle{
		PrimaryRepo: "project",
		Repositories: []core.ProjectRepository{{
			ID:          "project",
			Github:      &github,
			Destination: "project",
		}},
	}
	state := core.NewStateState()
	for _, session := range []struct{ id, title string }{{"session-1", "First"}, {"session-2", "Second"}} {
		state.Sessions.Insert(session.id, core.SessionRecord{

			WorkspaceID:      core.DefaultWorkspaceID,
			ID:               session.id,
			Title:            session.title,
			HarnessKind:      core.HarnessKindCodex,
			LastProfile:      "codex-1",
			BundleID:         "hel",
			TargetTemplateID: "podman",
			State:            core.SessionStateRunning,
			CreatedAt:        "2026-08-14T00:00:00Z",
			UpdatedAt:        "2026-08-14T00:00:00Z",
		})
	}
	adjust(&state)
	dashboard := tui.NewDashboardState(config, state, map[string]wiretypes.ProfileQuota{})
	dashboard.SettleQuotaProvidersForTest()
	return dashboard
}
