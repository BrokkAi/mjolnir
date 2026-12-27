package controller

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// catalogShows is the visible catalog row for bundleID, as
// GET /api/v1/projects lists it.
func catalogShows(t *testing.T, bundleID string) (core.ProjectBundleSnapshot, bool) {
	t.Helper()
	catalog, err := store.ReadProjectCatalog()
	requireNoError(t, err)
	for _, saved := range catalog.Projects {
		if saved.BundleID == bundleID {
			return saved.Project, true
		}
	}
	return core.ProjectBundleSnapshot{}, false
}

// saveProject configures id and stores its catalog row in one config
// transaction, as PersistProjectSources does.
func saveProject(t *testing.T, id string, bundle core.ProjectBundle) {
	t.Helper()
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.ReplaceBundle(id, bundle)
		project, err := mjimport.Snapshot(&bundle, projectCatalogExecutor(), false)
		if err != nil {
			return struct{}{}, err
		}
		_, err = store.StoreCatalogProject(id, &project, true)
		return struct{}{}, err
	})
	requireNoError(t, err)
}

// A launch reads its bundle, then does slow work before it records the
// session. A removal or a replacement that commits in between must win: the
// launch refuses, records no session, and leaves the catalog row as the
// edit left it.
func TestLaunchRefusesAProjectRemovedOrReplacedWhileItStarts(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_LAUNCH_RACING_PROJECT_REMOVAL") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	original := config.Bundles["project"]
	config.Bundles["replaced"] = original
	// The launch's controller holds the config as read before either edit.
	controller := launchController(t, config)
	saveProject(t, "project", original)
	saveProject(t, "replaced", original)

	_, err := RemoveBundle("project")
	requireNoError(t, err)
	replacement := cloneBundle(original)
	replacement.Repositories[0].Github = ctlStr("owner/replacement")
	saveProject(t, "replaced", replacement)

	for _, tc := range []struct{ bundleID, want string }{
		{"project", "was removed while the session was starting"},
		{"replaced", "changed while the session was starting"},
	} {
		_, err := controller.RegisterSessionWithResources("codex", tc.bundleID, "podman", "raced", launchOptions(nil))
		if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("launching %s after its edit: got %v, want a precondition refusal containing %q", tc.bundleID, err, tc.want)
		}
	}
	if controller.State.Sessions.Len() != 0 {
		t.Errorf("the refused launches left %d sessions in memory", controller.State.Sessions.Len())
	}
	durable, err := store.LoadState()
	requireNoError(t, err)
	if durable.Sessions.Len() != 0 {
		t.Errorf("the refused launches recorded %d sessions", durable.Sessions.Len())
	}
	if _, shown := catalogShows(t, "project"); shown {
		t.Error("the launch showed the removed project in the catalog again")
	}
	if project, shown := catalogShows(t, "replaced"); !shown || !project.Bundle.SameRepositoryDefinition(replacement) {
		t.Errorf("the launch put the old definition back: shown %v, catalog has %+v", shown, project.Bundle.Repositories)
	}
}

// A launch that records its session before the removal decides keeps the
// project: the removal sees the session and refuses.
func TestProjectRemovalRefusesWhileALaunchedSessionUsesIt(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PROJECT_REMOVAL_AFTER_LAUNCH") {
		return
	}
	installIsolatedWriter(t)
	controller := launchController(t, registrationConfig())
	saveProject(t, "project", controller.Config.Bundles["project"])
	register(t, controller, "launched", launchOptions(nil))

	_, err := RemoveBundle("project")
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), `"launched"`) {
		t.Fatalf("removal after the launch: got %v, want a precondition refusal naming the session", err)
	}
	current, err := core.ConfigLoad()
	requireNoError(t, err)
	if _, kept := current.Bundles["project"]; !kept {
		t.Error("the refused removal dropped the project from the configuration")
	}
	if _, shown := catalogShows(t, "project"); !shown {
		t.Error("the refused removal hid the project's catalog row")
	}
}
