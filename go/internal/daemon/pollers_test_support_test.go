// Helpers of mj-daemon/src/pollers/tests.rs that the poller tests share.

package daemon

import (
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/daemonfeed"
)

// podmanController is `podman_controller`: one session of the given state,
// on a local Podman target, with its profile and bundle.
func podmanController(state core.SessionState) controller.Controller {
	sessionID := "0123456789abcdef0123456789abcdef"
	config := core.DefaultConfig()
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, "/home/dev/.codex")
	config.Targets["podman"] = core.TargetTemplateLocalPodman{
		ContainerTemplate: core.ContainerTemplate{Image: "ubuntu:24.04"},
	}
	github := "owner/project"
	config.Bundles["project"] = core.ProjectBundle{
		PrimaryRepo: "project",
		Repositories: []core.ProjectRepository{{
			ID:          "project",
			Github:      &github,
			Destination: "project",
		}},
	}
	appState := core.NewStateState()
	appState.Sessions.Insert(sessionID, core.SessionRecord{
		Oracle:           true,
		WorkspaceID:      core.DefaultWorkspaceID,
		ID:               sessionID,
		Title:            "poll target",
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex",
		BundleID:         "project",
		TargetTemplateID: "podman",
		AdditionalMounts: []core.AdditionalMount{},
		State:            state,
		Target: core.TargetLocatorLocalPodman{
			ContainerID:      strings.Repeat("a", 64),
			WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{},
		},
		CreatedAt: "2026-08-27T00:00:00Z",
		UpdatedAt: "2026-08-27T00:00:00Z",
	})
	return controller.Controller{Config: config, State: appState}
}

// refreshReports is `RefreshReports`: what the daemon would have told the
// user about a download.
type refreshReports struct {
	mu      sync.Mutex
	reports []daemonfeed.ImageRefreshReport
}

func (r *refreshReports) record() func(daemonfeed.ImageRefreshReport) {
	return func(report daemonfeed.ImageRefreshReport) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.reports = append(r.reports, report)
	}
}

func (r *refreshReports) taken() []daemonfeed.ImageRefreshReport {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := r.reports
	r.reports = nil
	return taken
}

// notice is `CredentialSyncNotices::notice`, which Rust compiles for tests
// only: healthy no-op cycles stay out of the UI; only actions, new failures,
// and answers to an event-triggered reconciliation are worth a notice.
func (c *CredentialSyncNotices) notice(result *core.CredentialSyncResult, state *core.StateState) (string, bool) {
	notice, ok := c.LeveledNotice(result, state, nil)
	return notice.Text, ok
}

// requireNoError fails t when err is not nil, as Rust's `unwrap()` panics.
func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
