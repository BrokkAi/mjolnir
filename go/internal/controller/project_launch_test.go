package controller

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestPrepareLaunchProjectKeepsHiddenCanonicalUntilRegistration(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PREPARE_LAUNCH_PROJECT") {
		return
	}
	installIsolatedWriter(t)
	config, err := core.ConfigLoad()
	requireNoError(t, err)
	sources := []string{"https://github.com/org/repo.git"}
	initial, err := PrepareLaunchProject(config, sources, true)
	requireNoError(t, err)
	alias := initial.BundleID
	if _, ok := config.Bundles[alias]; ok {
		t.Fatal("preparation edited the caller's bundles")
	}
	key, err := initial.Project.Key()
	requireNoError(t, err)
	_, _, found, err := store.CatalogProjectByKey(key)
	requireNoError(t, err)
	if found {
		t.Fatal("preparation registered the project")
	}

	const canonical = "original"
	_, err = store.StoreCatalogProject(canonical, &initial.Project, true)
	requireNoError(t, err)
	requireNoError(t, store.HideCatalogProject(canonical))
	config = initial.Config
	config.Images.Bundles = map[string]map[string]string{alias: {"linux/amd64": "example/image"}}
	prepared, err := PrepareLaunchProject(config, sources, true)
	requireNoError(t, err)
	if prepared.BundleID != canonical || prepared.Config.Images.Bundles[canonical]["linux/amd64"] != "example/image" {
		t.Fatal("did not prepare consolidation into the hidden canonical project")
	}
	if _, ok := config.Bundles[alias]; !ok || config.Images.Bundles[alias]["linux/amd64"] != "example/image" {
		t.Fatal("preparation consolidated the input in place")
	}
	if _, visible := catalogShows(t, canonical); visible {
		t.Fatal("preparation unhid the project")
	}
	fresh := cloneProjectConfig(config)
	fresh.Advanced.AutoAfkMinutes++
	changed, err := prepared.Apply(&fresh)
	requireNoError(t, err)
	if !changed {
		t.Fatal("expected an edit to install the canonical project")
	}
	changed, err = prepared.Apply(&fresh)
	requireNoError(t, err)
	if changed {
		t.Fatal("repeated discovery should not rewrite the config")
	}
	if fresh.Advanced.AutoAfkMinutes == config.Advanced.AutoAfkMinutes || fresh.Images.Bundles[canonical]["linux/amd64"] != "example/image" {
		t.Fatal("applying the candidate lost settings")
	}
	config.Images.Bundles[alias]["linux/amd64"] = "other/image"
	if _, err := prepared.Apply(&config); err == nil || config.Images.Bundles[alias]["linux/amd64"] != "other/image" {
		t.Fatal("concurrent image edit was lost")
	}
}

func TestLaunchProjectRefusesOrchestratorCredentialsEnabledAfterPreparation(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_ORCHESTRATOR_CREDENTIAL_DRIFT") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	config.Github.SessionCredentials = false
	requireNoError(t, config.SaveTo(core.ConfigPath()))
	original, err := core.ConfigLoad()
	requireNoError(t, err)
	p, err := PrepareLaunchProject(original, []string{"https://github.com/org/discovered.git"}, true)
	requireNoError(t, err)

	// The standalone orchestrator builds its record from the later settings.
	config.Github.SessionCredentials = true
	requireNoError(t, config.SaveTo(core.ConfigPath()))
	session := core.SessionRecord{LastProfile: "codex", TargetTemplateID: "podman", BundleID: p.BundleID, NoGithubCredentials: false}
	_, err = admitLaunchProject(p, &session, func(store.RegisterProject) (bool, error) {
		t.Fatal("registration reached with unvalidated GitHub credentials")
		return false, nil
	})
	if refusal, ok := core.RefusalOf(err); !ok || refusal.Kind() != core.RefusalKindPrecondition || !strings.Contains(err.Error(), "Launch settings changed") {
		t.Fatalf("expected launch settings refusal, got %v", err)
	}
}

// Both launches prepare before either acquires the config lock. Interleave
// settings saves at that boundary without relying on goroutine scheduling.
func TestLaunchProjectAdmissionRechecksTargetAndReusesDiscovery(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_LAUNCH_PROJECT_ADMISSION") {
		return
	}
	installIsolatedWriter(t)
	const targetID = "launch-container"
	config := registrationConfig()
	delete(config.Bundles, "project")
	container := config.Targets["podman"]
	config.Targets[targetID] = container
	delete(config.Targets, "podman")
	requireNoError(t, config.SaveTo(core.ConfigPath()))
	original, err := core.ConfigLoad()
	requireNoError(t, err)
	controller := launchController(t, original)
	prepare := func() *LaunchProject {
		p, err := PrepareLaunchProject(original, []string{"https://github.com/org/discovered.git"}, true)
		requireNoError(t, err)
		return p
	}
	first, second := prepare(), prepare()
	key, err := first.Project.Key()
	requireNoError(t, err)
	launch := func(p *LaunchProject, title string) (string, error) {
		controller.Config = p.Config
		options := launchOptions(nil)
		options.LaunchProject = p
		registration, err := controller.RegisterSessionReportingReview("codex", p.BundleID, targetID, title, options)
		if registration.ProjectNoticeWords != nil {
			t.Fatalf("unexpected settings warning: %v", registration.ProjectNoticeWords)
		}
		return registration.ID, err
	}
	changeTarget := func(target core.TargetTemplate) {
		_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			if target == nil {
				delete(config.Targets, targetID)
			} else {
				config.Targets[targetID] = target
			}
			return struct{}{}, nil
		})
		requireNoError(t, err)
	}
	for _, tc := range []struct {
		target core.TargetTemplate
		want   string
	}{
		{nil, "unknown runtime"},
		{core.TargetTemplateLocalBare{}, "configuration changed"},
	} {
		changeTarget(tc.target)
		_, err := launch(first, "refused")
		if _, ok := core.RefusalOf(err); !ok || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("expected refusal containing %q, got %v", tc.want, err)
		}
		fresh, err := core.ConfigLoad()
		requireNoError(t, err)
		_, _, found, err := store.CatalogProjectByKey(key)
		requireNoError(t, err)
		durable, err := store.LoadState()
		requireNoError(t, err)
		if len(fresh.Bundles) != 0 || found || durable.Sessions.Len() != 0 || controller.State.Sessions.Len() != 0 {
			t.Fatalf("after %q refusal: bundles %v, cataloged %v, sessions durable %d in memory %d", tc.want, fresh.Bundles, found, durable.Sessions.Len(), controller.State.Sessions.Len())
		}
	}
	changeTarget(container)
	for i, p := range []*LaunchProject{first, second} {
		id, err := launch(p, []string{"first", "second"}[i])
		requireNoError(t, err)
		fresh, err := core.ConfigLoad()
		requireNoError(t, err)
		saved, shown := catalogShows(t, first.BundleID)
		if len(fresh.Bundles) != 1 || !shown || !saved.Bundle.SameRepositoryDefinition(first.Project.Bundle) || !fresh.Bundles[first.BundleID].SameRepositoryDefinition(saved.Bundle) {
			t.Fatalf("launch %d: config %v, catalog %v, visible %v", i, fresh.Bundles, saved.Bundle, shown)
		}
		durable, err := store.LoadState()
		requireNoError(t, err)
		session, ok := durable.Sessions.Get(id)
		if !ok || session.BundleID != first.BundleID || durable.Sessions.Len() != i+1 {
			t.Fatalf("launch %d failed to reuse project %s for session %s", i, first.BundleID, id)
		}
	}
}

func TestLaunchProjectAdmissionPreservesUnrelatedRegistrationsAndImages(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_LAUNCH_PROJECT_UNRELATED") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	requireNoError(t, config.SaveTo(core.ConfigPath()))
	original, err := core.ConfigLoad()
	requireNoError(t, err)
	controller := launchController(t, original)
	prepare := func(name string) *LaunchProject {
		p, err := PrepareLaunchProject(original, []string{"https://github.com/org/" + name + ".git"}, true)
		requireNoError(t, err)
		return p
	}
	first, second := prepare("alpha"), prepare("beta")
	launch := func(p *LaunchProject) {
		controller.Config = p.Config
		options := launchOptions(nil)
		options.LaunchProject = p
		_, err := controller.RegisterSessionWithResources("codex", p.BundleID, "podman", p.BundleID, options)
		requireNoError(t, err)
	}
	launch(first)
	const repository = "example/images"
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Images.Repository = ctlStr(repository)
		config.Images.Bundles = map[string]map[string]string{first.BundleID: {"linux/amd64": "example/image"}}
		return struct{}{}, nil
	})
	requireNoError(t, err)
	launch(second)
	fresh, err := core.ConfigLoad()
	requireNoError(t, err)
	for _, p := range []*LaunchProject{first, second} {
		saved, shown := catalogShows(t, p.BundleID)
		if !shown || !saved.Bundle.SameRepositoryDefinition(p.Project.Bundle) || !fresh.Bundles[p.BundleID].SameRepositoryDefinition(saved.Bundle) {
			t.Fatalf("missing registration for %s", p.BundleID)
		}
	}
	if fresh.Images.Repository == nil || *fresh.Images.Repository != repository || fresh.Images.Bundles[first.BundleID]["linux/amd64"] != "example/image" {
		t.Fatalf("lost concurrent image edits: %+v", fresh.Images)
	}
}

func TestLaunchProjectCanonicalCollision(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_LAUNCH_PROJECT_COLLISION") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	prepare := func(owner string) *LaunchProject {
		p, err := PrepareLaunchProject(config, []string{"https://github.com/" + owner + "/widget.git"}, false)
		requireNoError(t, err)
		if p.BundleID != "widget" {
			t.Fatalf("predicted %q", p.BundleID)
		}
		return p
	}
	old := prepare("old")
	id, err := store.StoreDirectoryProject(&old.Project)
	requireNoError(t, err)
	if id != "widget" {
		t.Fatalf("allocated %q", id)
	}
	c := launchController(t, old.Config)
	sid, err := c.RegisterSessionWithResources("codex", id, "podman", "old", launchOptions(nil))
	requireNoError(t, err)
	saveBundles(t, config.Bundles)

	// A bare launch takes the next available ID after explicit preparation.
	p := prepare("new")
	winner, err := store.StoreDirectoryProject(&p.Project)
	requireNoError(t, err)
	if winner != "widget-2" {
		t.Fatalf("bare launch allocated %q", winner)
	}
	_, err = store.WriteCatalogProjects(nil, func(tx *store.Transaction) (struct{}, error) {
		return struct{}{}, p.storeProjects(tx, nil)
	})
	if _, ok := core.RefusalOf(err); !ok {
		t.Fatalf("expected refusal, got %v", err)
	}
	for want, project := range map[string]*LaunchProject{id: old, winner: p} {
		got, _, found, err := store.CatalogProjectByKey(project.projectKey)
		requireNoError(t, err)
		if !found || got != want {
			t.Errorf("catalog ID %q, want %q", got, want)
		}
		aliases, err := store.ProjectAliasesOf(want)
		requireNoError(t, err)
		if len(aliases) != 0 {
			t.Errorf("unexpected aliases for %s: %v", want, aliases)
		}
	}
	state, err := store.LoadState()
	requireNoError(t, err)
	if s, ok := state.Sessions.Get(sid); !ok || s.BundleID != id {
		t.Error("old session lost its project")
	}
}

func TestLaunchProjectAdmissionWarnsOnlyAfterCommittedSettingsFailure(t *testing.T) {
	checkLaunchRecovery(t, false)
}

func TestLaunchProjectRecoveryPreservesURLAliasForLocalCheckout(t *testing.T) {
	checkLaunchRecovery(t, true)
}

func checkLaunchRecovery(t *testing.T, local bool) {
	t.Helper()
	if !inRegistrationChild(t, "MJ_TEST_PROJECT_SETTINGS_FAILURE") {
		return
	}
	installIsolatedWriter(t)
	config := registrationConfig()
	config.Profiles["codex"] = loggedInCodexProfile(t, t.TempDir())
	sources := []string{"https://github.com/org/discovered.git"}
	initial, err := PrepareLaunchProject(config, sources, true)
	requireNoError(t, err)
	const canonical = "original"
	_, err = store.StoreCatalogProject(canonical, &initial.Project, true)
	requireNoError(t, err)
	config = initial.Config
	alias := initial.BundleID
	requireNoError(t, config.SaveTo(core.ConfigPath()))
	original, err := core.ConfigLoad()
	requireNoError(t, err)
	if local {
		dir := t.TempDir()
		store.TestGit(dir, []string{"init", "-q"})
		store.TestGit(dir, []string{"remote", "add", "origin", sources[0]})
		sources = []string{dir}
	}
	p, err := PrepareLaunchProject(original, sources, !local)
	requireNoError(t, err)
	if p.BundleID != canonical {
		t.Fatalf("expected canonical project, got %q", p.BundleID)
	}
	session := sampleSessionRecord(t, core.SessionStateProvisioning, nil)
	session.NativeSessionID = nil
	session.LastProfile, session.TargetTemplateID = "codex", "podman"
	snapshot, _, err := mjimport.LaunchSnapshot(&p.Project.Bundle, core.ProcessExecutor{})
	requireNoError(t, err)
	session.BundleID, session.Project = p.BundleID, &snapshot
	notice, err := admitLaunchProject(p, &session, func(register store.RegisterProject) (bool, error) {
		_, err := store.SaveNewSessionWithPreferences(&session, nil, store.NewSessionPreferences{RegisterProject: register})
		requireNoError(t, err)
		// Break the locked settings reload after the session and project commit.
		requireNoError(t, os.WriteFile(core.ConfigPath(), []byte("["), 0600))
		return true, nil
	})
	requireNoError(t, err)
	want := "Session created. Mjolnir couldn't confirm that project " + p.BundleID + " was saved to settings. Check your saved projects before the next launch."
	if notice == nil || notice.In(l10n.For("en")) != want {
		t.Fatalf("settings warning = %v", notice)
	}

	requireNoError(t, config.SaveTo(core.ConfigPath()))
	replayNotice, err := admitLaunchProject(p, &session, func(store.RegisterProject) (bool, error) { return false, nil })
	requireNoError(t, err)
	if replayNotice != nil {
		t.Fatalf("warning repeated on replay: %v", replayNotice)
	}
	durable, err := store.LoadState()
	requireNoError(t, err)
	saved, ok := durable.Sessions.Get(session.ID)
	catalog, err := store.ReadProjectCatalog()
	requireNoError(t, err)
	if !ok || saved.BundleID != p.BundleID || durable.Sessions.Len() != 1 || len(catalog.Projects) != 1 || catalog.Projects[0].BundleID != p.BundleID {
		t.Fatal("expected the original session and its catalog entry")
	}

	if local {
		aliases, err := store.PendingProjectAliases()
		requireNoError(t, err)
		if p.previous == nil || len(aliases) != 1 || !aliases[0].Project.Bundle.SameRepositoryDefinition(original.Bundles[alias]) {
			t.Fatalf("expected saved URL alias, previous=%v aliases=%v", p.previous, aliases)
		}
	}
	intent, err := store.HasSessionCreateIntent(saved.ID)
	requireNoError(t, err)
	if !intent || saved.Project == nil || !saved.Project.Bundle.SameRepositoryDefinition(snapshot.Bundle) {
		t.Fatal("expected committed launch intent and project snapshot")
	}
	loaded, err := ControllerLoad()
	requireNoError(t, err)
	if _, ok := loaded.Config.Bundles[canonical]; ok {
		t.Fatal("expected canonical project to be missing from settings")
	}
	executor := provRecordingExecutorSucceeding()
	err = store.WorkerTestScopeAsync(t.Context(), saved.ID, func(ctx context.Context) error {
		return loaded.RunCreate(ctx, saved.ID, executor, false, true, func() error { panic("unexpected commit") }, func() bool { return false })
	})
	// Reaching Podman preflight requires recovering the project from the snapshot.
	wantPreflight := "podman --version"
	if runtime.GOOS == "darwin" {
		wantPreflight = targets.PodmanUnsupportedOnMacosMessage
	}
	if err == nil || !strings.Contains(err.Error(), wantPreflight) {
		t.Fatalf("expected Podman preflight failure (%q), got %v", wantPreflight, err)
	}
}

func TestPersistProjectNameConflict(t *testing.T) {
	if !inRegistrationChild(t, "MJ_TEST_PERSIST_PROJECT_CONFLICT") {
		return
	}
	installIsolatedWriter(t)
	prepare := func(sources []string) *LaunchProject {
		t.Helper()
		p, err := PrepareProjectSources(sources, false, core.ProcessExecutor{})
		requireNoError(t, err)
		return p
	}
	first := prepare([]string{"https://github.com/one/widget.git"})
	sources := []string{"https://github.com/two/widget.git"}
	second := prepare(sources)
	_, err := first.Persist(nil)
	requireNoError(t, err)
	if _, err := second.Persist(nil); !errors.Is(err, ErrProjectNameTaken) {
		t.Fatalf("expected name conflict, got %v", err)
	}
	_, _, found, err := store.CatalogProjectByKey(second.projectKey)
	requireNoError(t, err)
	if found {
		t.Fatal("conflicting save registered the second project")
	}

	for range 2 {
		created, err := PersistProjectSources(sources, false)
		requireNoError(t, err)
		if created.BundleID != "widget-2" {
			t.Fatalf("expected widget-2, got %q", created.BundleID)
		}
	}
	config, err := core.ConfigLoad()
	requireNoError(t, err)
	for want, p := range map[string]*LaunchProject{"widget": first, "widget-2": second} {
		if !core.ValueEqual(config.Bundles[want], p.Config.Bundles[p.BundleID]) {
			t.Errorf("wrong bundle saved for %s", want)
		}
		id, _, found, err := store.CatalogProjectByKey(p.projectKey)
		requireNoError(t, err)
		if !found || id != want {
			t.Errorf("catalog ID %q, want %q", id, want)
		}
	}

	existing := prepare(sources)
	delete(config.Bundles, existing.BundleID)
	saveBundles(t, config.Bundles)
	if _, err := existing.Persist(nil); err == nil || errors.Is(err, ErrProjectNameTaken) {
		t.Fatalf("expected a non-retryable removal error, got %v", err)
	}
}
