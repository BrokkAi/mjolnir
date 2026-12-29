package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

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

// refreshCatalog runs one project catalog refresh, as the daemon's catalog
// loop does, and waits for it to finish.
func refreshCatalog(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	catalog := new(mjimport.Catalog)
	catalog.Request(false)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		catalog.Run(ctx)
	}()
	defer func() {
		cancel()
		<-stopped
	}()
	for {
		view, err := catalog.View()
		requireNoError(t, err)
		if view.Status.State != core.ProjectCatalogStateRefreshing {
			if view.Status.State != core.ProjectCatalogStateReady {
				t.Fatalf("the catalog refresh ended as %+v", view.Status)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Two saved IDs name one catalog project while the duplicate waits for
// consolidation. Removing the project removes both: a duplicate left in the
// config would let the next launch or refresh store it again, which shows
// the removed project and puts it back in the config.
func TestProjectRemovalRemovesItsConfiguredAlias(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PROJECT_REMOVAL_WITH_ALIAS") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	config.Bundles["alias"] = config.Bundles["project"]
	// The launch's controller holds the config as read before the removal.
	controller := launchController(t, config)
	saveProject(t, "project", config.Bundles["project"])
	saveProject(t, "alias", config.Bundles["alias"])
	if canonical, _, ok, err := store.SavedProject("alias"); err != nil || !ok || canonical != "project" {
		t.Fatalf("alias resolves to %q (found %v, %v), want the project", canonical, ok, err)
	}

	_, err := RemoveBundle("project")
	requireNoError(t, err)

	_, err = controller.RegisterSessionWithResources("codex", "alias", "podman", "raced", launchOptions(nil))
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "was removed while the session was starting") {
		t.Errorf("launching the alias after the removal: got %v, want a precondition refusal", err)
	}
	refreshCatalog(t)
	current, err := core.ConfigLoad()
	requireNoError(t, err)
	for _, id := range []string{"project", "alias"} {
		if _, kept := current.Bundles[id]; kept {
			t.Errorf("the configuration still saves %s after the project was removed", id)
		}
	}
	if _, shown := catalogShows(t, "project"); shown {
		t.Error("the catalog shows the removed project again")
	}
}

// The alias rule's edges, each on its own repository: an alias edited by
// hand to another repository is a different project and stays; a project ID
// edited by hand to another repository no longer names its old project, so
// removing it leaves that project's alias saved, shown and pending; a project
// saved so far only under its pending alias is still removable; and a
// session launched through the alias, which the launch recorded under the
// project, refuses the removal and leaves everything as it was. No removal
// leaves a pending alias pointing at the hidden project.
func TestProjectRemovalAliasEdges(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PROJECT_REMOVAL_ALIAS_EDGES") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	repository := func(name string) core.ProjectBundle {
		bundle := cloneBundle(config.Bundles["project"])
		bundle.Repositories[0].Github = ctlStr("owner/" + name)
		return bundle
	}
	for _, name := range []string{"edited", "repointed", "pending", "used"} {
		config.Bundles[name] = repository(name)
		config.Bundles[name+"-alias"] = repository(name)
	}
	controller := launchController(t, config)
	for _, name := range []string{"edited", "repointed", "pending", "used"} {
		saveProject(t, name, config.Bundles[name])
		saveProject(t, name+"-alias", config.Bundles[name+"-alias"])
	}
	configured := func(id string) bool {
		t.Helper()
		current, err := core.ConfigLoad()
		requireNoError(t, err)
		_, ok := current.Bundles[id]
		return ok
	}
	noPendingAliasOf := func(canonical string) {
		t.Helper()
		pending, err := store.PendingProjectAliases()
		requireNoError(t, err)
		for _, alias := range pending {
			if alias.CanonicalID == canonical {
				t.Errorf("removing %s left the pending alias %s", canonical, alias.BundleID)
			}
		}
	}

	elsewhere := repository("elsewhere")
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Bundles["edited-alias"] = elsewhere
		config.Bundles["repointed"] = repository("moved")
		delete(config.Bundles, "pending")
		return struct{}{}, nil
	})
	requireNoError(t, err)

	_, err = RemoveBundle("edited")
	requireNoError(t, err)
	if configured("edited") || !configured("edited-alias") {
		t.Errorf("removing edited: edited configured %v, the alias edited to another repository configured %v; want false, true",
			configured("edited"), configured("edited-alias"))
	}
	noPendingAliasOf("edited")

	_, err = RemoveBundle("repointed")
	requireNoError(t, err)
	if configured("repointed") || !configured("repointed-alias") {
		t.Errorf("removing the repointed ID: it is configured %v, its old project's alias configured %v; want false, true",
			configured("repointed"), configured("repointed-alias"))
	}
	if _, shown := catalogShows(t, "repointed"); !shown {
		t.Error("removing the repointed ID hid the old project its alias still saves")
	}
	pending, err := store.PendingProjectAliases()
	requireNoError(t, err)
	if !slices.ContainsFunc(pending, func(alias store.ProjectAlias) bool {
		return alias.BundleID == "repointed-alias" && alias.CanonicalID == "repointed"
	}) {
		t.Errorf("removing the repointed ID finished its old project's pending alias; pending %+v", pending)
	}

	_, err = RemoveBundle("pending")
	requireNoError(t, err)
	if configured("pending-alias") {
		t.Error("removing a project saved only under its pending alias kept the alias")
	}
	if _, shown := catalogShows(t, "pending"); shown {
		t.Error("removing a project saved only under its pending alias left it in the catalog")
	}
	noPendingAliasOf("pending")

	_, err = controller.RegisterSessionWithResources("codex", "used-alias", "podman", "on alias", launchOptions(nil))
	requireNoError(t, err)
	_, err = RemoveBundle("used")
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), `"on alias"`) {
		t.Errorf("removing a project with a session launched through its alias: got %v, want a precondition refusal naming the session", err)
	}
	if !configured("used") || !configured("used-alias") {
		t.Errorf("the refused removal changed the config: used %v, used-alias %v", configured("used"), configured("used-alias"))
	}
	if _, shown := catalogShows(t, "used"); !shown {
		t.Error("the refused removal hid the project")
	}
}

func TestLaunchRefusesTargetDisabledAfterPreparation(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_DISABLED_TARGET_AFTER_PREPARATION") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	requireNoError(t, config.Save())
	prepared, err := ControllerLoad()
	requireNoError(t, err)
	_, _, err = core.ConfigUpdate(func(current *core.Config) (struct{}, error) {
		current.DisabledTargets["podman"] = struct{}{}
		return struct{}{}, nil
	})
	requireNoError(t, err)
	_, err = prepared.RegisterSessionWithResources("codex", "project", "podman", "raced", launchOptions(nil))
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition {
		t.Errorf("disabled target: expected precondition, got %v", err)
	}
	after, err := store.LoadState()
	requireNoError(t, err)
	_, shown := catalogShows(t, "project")
	if shown || after.Sessions.Len() != 0 || len(after.LastSubagentPolicies) != 0 || after.ContainerSizes.Len() != 0 {
		t.Error("refused launch committed a project, session or preference")
	}
}
