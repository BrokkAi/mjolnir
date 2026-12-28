// Port of the tests in mj-import/src/project_catalog.rs.

package mjimport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func catalogGit(t *testing.T, directory string, purpose string, args ...string) {
	t.Helper()
	command := core.NewCommandSpec("git", append([]string{"-C", directory}, args...)).WithPurpose(purpose)
	output, err := core.ProcessExecutor{}.Execute(&command)
	if err != nil {
		t.Fatal(err)
	}
	if output.Status != 0 {
		t.Fatalf("git %q: %s", args, output.Stderr)
	}
}

func memoryRoot(key string) string {
	return filepath.Join(core.CurrentDataLayout().ProjectsDir(), key, "memory")
}

func mustMemoryKey(t *testing.T, identity core.ProjectMemoryIdentity, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	key, err := core.ProjectMemoryIdentityKey(identity)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func mustSnapshot(t *testing.T, root string) core.ProjectMemorySnapshot {
	t.Helper()
	store := core.NewProjectMemoryStore(root)
	snapshot, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestUnavailableHistoryIsRetiredAndRenamedRepositoriesKeepMemory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1291: local bare fixture; a Windows controller runs no local bare sessions")
	}
	const child = "MJ_DISCOVERY_RECOVERY_TEST_CHILD"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("project_catalog::tests", "TestUnavailableHistoryIsRetiredAndRenamedRepositoriesKeepMemory")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	root := t.TempDir()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	checkout := filepath.Join(root, "healthy-checkout")
	if err := os.Mkdir(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "https://github.com/Example/new-name.git"},
		{"config", "user.name", "Discovery Test"},
		{"config", "user.email", "discovery@example.invalid"},
		{"commit", "--allow-empty", "-qm", "initial"},
	} {
		catalogGit(t, checkout, "initialize discovery recovery checkout", args...)
	}
	github := "Example/legacy-repository"
	legacyBundle := core.ProjectBundle{
		PrimaryRepo: "old-id",
		Repositories: []core.ProjectRepository{{
			ID:          "old-id",
			Github:      &github,
			Destination: "old-id",
		}},
	}
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		clear(config.Profiles)
		config.Bundles = map[string]core.ProjectBundle{"old-project": legacyBundle}
		config.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	legacyMember, err := core.RepositoryMemoryIdentityFromConfigured(&legacyBundle.Repositories[0])
	if err != nil {
		t.Fatal(err)
	}
	legacyKey := mustMemoryKey(t, core.NewProjectMemoryIdentityBundle(legacyMember, []core.RepositoryMemoryIdentity{legacyMember}), nil)
	legacyRoot := memoryRoot(legacyKey)
	bundleMemory := core.ProjectMemorySnapshot{Files: map[string]string{"/bundle.md": "Unrelated configured project memory"}}
	legacyStore := core.NewProjectMemoryStore(legacyRoot)
	if _, err := legacyStore.InstallSnapshot(&bundleMemory); err != nil {
		t.Fatal(err)
	}
	record := store.TestSession("healthy", "old-project")
	record.ProjectDirectory = &checkout
	record.TargetTemplateID = "localhost"
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(root, "workers", record.ID)}
	rawIdentity, err := core.ProjectMemoryIdentityForLegacySession(&record, record.RecordCheckout(), &legacyBundle, nil)
	rawKey := mustMemoryKey(t, rawIdentity, err)
	pinnedKey := strings.Repeat("b", 64)
	if rawKey == pinnedKey {
		t.Fatal("the pinned key is the raw key")
	}
	rawRoot := memoryRoot(pinnedKey)
	memory := core.ProjectMemorySnapshot{Files: map[string]string{"/notes.md": "Keep this raw-session memory"}}
	rawStore := core.NewProjectMemoryStore(rawRoot)
	if _, err := rawStore.InstallSnapshot(&memory); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	if err := store.PinSessionMemoryKey(record.ID, pinnedKey); err != nil {
		t.Fatal(err)
	}

	missing := filepath.Join(root, "deleted-checkout")
	nongit := filepath.Join(root, "not-a-repository")
	if err := os.Mkdir(nongit, 0o755); err != nil {
		t.Fatal(err)
	}
	for index, path := range []string{missing, nongit} {
		message := "old unavailable error"
		if err := store.SeedFailure(`"codex"`, root, path, false, &message); err != nil {
			t.Fatal(err)
		}
		record := store.TestSession(fmt.Sprintf("stale-%d", index), "old-project")
		record.ProjectDirectory = &path
		record.TargetTemplateID = "localhost"
		if err := store.SaveSession(&record); err != nil {
			t.Fatal(err)
		}
	}
	executor := core.CancellableProcessExecutorWithTimeout(30 * time.Second)
	changes, err := store.ProjectDiscoveryChanges(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range changes {
		message := "previous discovery failure"
		if err := store.FinishProjectDiscovery(change.Sequence, &message); err != nil {
			t.Fatal(err)
		}
	}
	// All candidates are behind the durable progress frontier. Starting a
	// new daemon's catalog must retry them without a user pressing Retry.
	catalog := &Catalog{}
	ctx, shutdown := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		catalog.Run(ctx)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		time.Sleep(25 * time.Millisecond)
		view, err := catalog.View()
		if err != nil {
			t.Fatal(err)
		}
		if view.Status.State != core.ProjectCatalogStateRefreshing {
			if view.Status.State != core.ProjectCatalogStateReady {
				t.Fatalf("status = %+v", view.Status)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the catalog did not finish refreshing within ten seconds")
		}
	}
	shutdown()
	<-done
	if errs, err := store.DiscoveryErrors(); err != nil || len(errs) != 0 {
		t.Fatalf("discovery errors = %q, %v", errs, err)
	}
	if failures, err := store.SeedFailures(); err != nil || len(failures) != 0 {
		t.Fatalf("seed failures = %+v, %v", failures, err)
	}
	if changes, err := store.ProjectDiscoveryChanges(false); err != nil || len(changes) != 0 {
		t.Fatalf("changes = %+v, %v", changes, err)
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if state.Sessions.Len() != 3 {
		t.Fatalf("retiring candidates preserves session history: %d sessions", state.Sessions.Len())
	}
	healthy, _ := state.Sessions.Get("healthy")
	accepted := healthy.Project
	if accepted == nil || accepted.Bundle.PrimaryRepo != "new-name" {
		t.Fatalf("accepted = %+v", accepted)
	}
	acceptedIdentity, err := accepted.MemoryIdentity()
	canonicalRoot := memoryRoot(mustMemoryKey(t, acceptedIdentity, err))
	if got := mustSnapshot(t, canonicalRoot); !reflect.DeepEqual(got, memory) {
		t.Fatalf("canonical memory = %+v", got)
	}
	if resolved, err := core.ResolveCanonicalRoot(rawRoot); err != nil || resolved != canonicalRoot {
		t.Fatalf("raw root resolves to %q, %v", resolved, err)
	}
	if got := mustSnapshot(t, legacyRoot); !reflect.DeepEqual(got, bundleMemory) {
		t.Fatalf("legacy memory = %+v", got)
	}
	// An explicit configured-project migration uses its old source, even
	// when the new snapshot has a different repository ID.
	if err := migrateMemory(accepted, &legacyBundle, nil); err != nil {
		t.Fatal(err)
	}
	merged := core.ProjectMemorySnapshot{Files: maps.Clone(memory.Files)}
	maps.Copy(merged.Files, bundleMemory.Files)
	if got := mustSnapshot(t, canonicalRoot); !reflect.DeepEqual(got, merged) {
		t.Fatalf("merged memory = %+v", got)
	}
	if resolved, err := core.ResolveCanonicalRoot(legacyRoot); err != nil || resolved != canonicalRoot {
		t.Fatalf("legacy root resolves to %q, %v", resolved, err)
	}

	// A location already accepted into the catalog must be checked again:
	// deleting its Git metadata cannot leave it falsely discoverable.
	if err := os.RemoveAll(filepath.Join(checkout, ".git")); err != nil {
		t.Fatal(err)
	}
	var unavailable core.RepositoryUnavailable
	if err := discoverLocal(checkout, executor); !errors.As(err, &unavailable) {
		t.Fatalf("error = %v", err)
	}
	if historicalDiscoveryError(errors.New("permission denied"), checkout) == nil {
		t.Fatal("a real failure was treated as unavailable")
	}
	malformed := filepath.Join(root, "malformed-native-session.jsonl")
	if err := os.WriteFile(malformed, []byte("{\"cwd\": broken JSON\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	message := "old parse failure"
	if err := store.SeedFailure(`"codex"`, root, malformed, true, &message); err != nil {
		t.Fatal(err)
	}
	errs, err := refresh(executor, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 1 {
		t.Fatalf("real discovery failures must remain visible: %q", errs)
	}
	if !strings.Contains(errs[0], "malformed-native-session.jsonl") {
		t.Fatalf("error = %q", errs[0])
	}
}

func TestDiscoverySeedsTenSessionsOnceAndRefreshesOnlyMjolnirChanges(t *testing.T) {
	const child = "MJ_PROJECT_CATALOG_TEST_CHILD"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("project_catalog::tests", "TestDiscoverySeedsTenSessionsOnceAndRefreshesOnlyMjolnirChanges")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	root := t.TempDir()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	home := filepath.Join(root, "codex")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	index, err := sql.Open("sqlite", filepath.Join(home, "state_5.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := index.Exec("CREATE TABLE threads(id TEXT,rollout_path TEXT,updated_at INTEGER,name TEXT,title TEXT,cwd TEXT,git_branch TEXT,history_mode TEXT,archived INTEGER,source TEXT,preview TEXT)"); err != nil {
		t.Fatal(err)
	}
	initialize := func(path string) {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"init", "-q"},
			{"config", "user.name", "Discovery Test"},
			{"config", "user.email", "discovery@example.invalid"},
			{"commit", "--allow-empty", "-qm", "initial"},
		} {
			catalogGit(t, path, "initialize discovery fixture", args...)
		}
	}
	for i := range 12 {
		project := filepath.Join(root, fmt.Sprintf("project-%02d", i))
		initialize(project)
		log := filepath.Join(home, fmt.Sprintf("session-%d.jsonl", i))
		if err := os.WriteFile(log, []byte("conversation deliberately unreadable"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := index.Exec("INSERT INTO threads VALUES(?1,?2,?3,'title','title',?4,'main','paginated',0,'cli','preview')",
			fmt.Sprintf("session-%d", i), log, i, project); err != nil {
			t.Fatal(err)
		}
	}
	profile := func(kind core.HarnessKind, home string) core.HarnessProfile {
		profile := core.NewHarnessProfile(kind, home)
		profile.Enabled = true
		profile.MjolnirGuardian = true
		return profile
	}
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Profiles = map[string]core.HarnessProfile{
			"codex":          profile(core.HarnessKindCodex, home),
			"missing-claude": profile(core.HarnessKindClaude, filepath.Join(root, "missing")),
		}
		config.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	errs, err := refresh(core.CancellableProcessExecutorWithTimeout(30*time.Second), false)
	if err != nil {
		t.Fatal(err)
	}
	// The missing-claude profile has no local home, so it seeds nothing
	// instead of failing every refresh until someone creates the folder.
	for _, message := range errs {
		if strings.Contains(message, "missing") {
			t.Fatalf("absent profile home must seed empty, errors = %q", errs)
		}
	}
	view, err := store.ReadProjectCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Projects) != 10 || len(view.Locations) != 10 {
		t.Fatalf("projects = %d locations = %d", len(view.Projects), len(view.Locations))
	}
	// Discovered projects belong to the catalog. config.toml holds only the
	// bundles the user saved.
	if config, err := core.ConfigLoad(); err != nil || len(config.Bundles) != 0 {
		t.Fatalf("bundles = %+v, %v", config.Bundles, err)
	}
	for _, location := range view.Locations {
		if base := filepath.Base(location.Directory); base == "project-00" || base == "project-01" {
			t.Fatalf("the two oldest sessions were seeded: %+v", location)
		}
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "state_5.sqlite"), []byte("broken index that must never be scanned again"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := refresh(core.CancellableProcessExecutorWithTimeout(30*time.Second), false); err != nil {
		t.Fatal(err)
	}
	if view, err := store.ReadProjectCatalog(); err != nil || len(view.Locations) != 10 {
		t.Fatalf("locations = %d, %v", len(view.Locations), err)
	}
	path := filepath.Join(root, "new-mj-project")
	initialize(path)
	selected := filepath.Join(path, "src")
	if err := os.Mkdir(selected, 0o755); err != nil {
		t.Fatal(err)
	}
	record := store.TestSession("new-mj-session", "legacy-raw")
	record.ProjectDirectory = &selected
	record.TargetTemplateID = "localhost"
	record.LastProfile = "codex"
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	if _, err := refresh(core.CancellableProcessExecutorWithTimeout(30*time.Second), false); err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	loaded, _ := state.Sessions.Get(record.ID)
	if loaded.ProjectDirectory == nil || *loaded.ProjectDirectory != selected {
		t.Fatalf("project directory = %v", loaded.ProjectDirectory)
	}
	canonical, err := core.Canonicalize(path)
	if err != nil {
		t.Fatal(err)
	}
	var identity core.RepositoryIdentity
	for _, id := range sortedIdentityKeys(loaded.Project) {
		identity = loaded.Project.Identities[id]
		break
	}
	if identity != (core.RepositoryIdentityLocal{Root: canonical}) {
		t.Fatalf("identity = %#v", identity)
	}
	if view, err := store.ReadProjectCatalog(); err != nil || len(view.Locations) != 11 {
		t.Fatalf("locations = %d, %v", len(view.Locations), err)
	}
	if config, err := core.ConfigLoad(); err != nil || len(config.Bundles) != 0 {
		t.Fatalf("bundles = %+v, %v", config.Bundles, err)
	}
	if changes, err := store.ProjectDiscoveryChanges(false); err != nil || len(changes) != 0 {
		t.Fatalf("changes = %+v, %v", changes, err)
	}
}

// sortedIdentityKeys is a snapshot's repository ids in order (Rust's
// BTreeMap iteration); none for a missing project.
func sortedIdentityKeys(project *core.ProjectBundleSnapshot) []string {
	if project == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(project.Identities))
}

// A managed checkout stores no project directory, so its discovery change
// carries the descriptor; the source project is still found when the session
// is deleted before discovery runs.
func TestDiscoveryFindsAManagedCheckoutsSourceAfterItsSessionIsDeleted(t *testing.T) {
	const child = "MJ_PROJECT_CATALOG_MANAGED_TEST_CHILD"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("project_catalog::tests", "TestDiscoveryFindsAManagedCheckoutsSourceAfterItsSessionIsDeleted")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	root := t.TempDir()
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	repository := filepath.Join(root, "repo")
	if err := os.MkdirAll(repository, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.name", "Discovery Test"},
		{"config", "user.email", "discovery@example.invalid"},
		{"commit", "--allow-empty", "-qm", "initial"},
	} {
		catalogGit(t, repository, "initialize managed discovery repository", args...)
	}
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		clear(config.Profiles)
		clear(config.Bundles)
		config.Targets = map[string]core.TargetTemplate{"localhost": core.TargetTemplateLocalBare{}}
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	record := store.TestSession("managed-gone", "legacy-raw")
	record.ProjectDirectory = nil
	record.TargetTemplateID = "localhost"
	sourceRepository := repository
	record.ManagedWorktree = &core.ManagedWorktree{
		Kind:                   core.ManagedCheckoutKindClone,
		SourceProjectDirectory: sourceRepository,
		SourceRepository:       sourceRepository,
		WorktreeRoot:           core.Join(sourceRepository, ".mj/clones/managed-gone"),
		Branch:                 "main",
		Target:                 core.ManagedWorktreeTargetLocal{},
		BaseCommit:             nil,
	}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	queued, err := store.ProjectDiscoveryChanges(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 {
		t.Fatalf("a pathless managed checkout is queued: %d changes", len(queued))
	}
	if queued[0].Directory != nil {
		t.Fatalf("queued directory %q", *queued[0].Directory)
	}
	if err := store.DeleteSession(record.ID); err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if state.Sessions.ContainsKey(record.ID) {
		t.Fatal("the deleted session is still loaded")
	}
	queued, err = store.ProjectDiscoveryChanges(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(queued) != 1 {
		t.Fatalf("%d queued changes", len(queued))
	}
	if managed := queued[0].ManagedWorktree; managed == nil || managed.SourceProjectDirectory != sourceRepository {
		t.Fatalf("queued managed checkout %+v", queued[0].ManagedWorktree)
	}

	// Local discovery operates on the actual POSIX target's files. Windows
	// still exercises the durable queued descriptor and session deletion.
	if runtime.GOOS == "windows" {
		return
	}

	errs, err := refresh(core.CancellableProcessExecutorWithTimeout(30*time.Second), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 0 {
		t.Fatalf("%q", errs)
	}
	view, err := store.ReadProjectCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Locations) != 1 {
		t.Fatalf("%d locations", len(view.Locations))
	}
	canonical, err := core.Canonicalize(repository)
	if err != nil {
		t.Fatal(err)
	}
	if view.Locations[0].RepositoryRoot != canonical {
		t.Fatalf("repository root %q, want %q", view.Locations[0].RepositoryRoot, canonical)
	}
}

// Alias consolidation installs the canonical entry (the catalog snapshot,
// which carries repositories only, when config has none) and deletes the
// alias entry; a canonical size wins, otherwise the alias's size moves to
// the canonical id instead of being silently dropped from config.toml.
func TestAliasConsolidationPreservesTheAliasBundleSizing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("#1291: local bare fixture; a Windows controller runs no local bare sessions")
	}
	const child = "MJ_ALIAS_SIZING_TEST_CHILD"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("project_catalog::tests", "TestAliasConsolidationPreservesTheAliasBundleSizing")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()

	ptr := func(value string) *string { return &value }
	cases := []struct {
		name string
		// canonical is the canonical id's config entry before
		// consolidation; nil when only the alias is configured.
		canonical *core.ProjectBundle
		cpus, mem string
	}{
		{name: "only the alias is configured", cpus: "20", mem: "64g"},
		{name: "the canonical entry has no size", canonical: &core.ProjectBundle{}, cpus: "20", mem: "64g"},
		{name: "the canonical entry's own size wins", canonical: &core.ProjectBundle{CPUs: ptr("8"), Memory: ptr("16g")}, cpus: "8", mem: "16g"},
	}
	for index, tc := range cases {
		canonicalID, aliasID := fmt.Sprintf("canon-%d", index), fmt.Sprintf("alias-%d", index)
		github := fmt.Sprintf("https://github.com/example/p%d.git", index)
		repoBundle := core.ProjectBundle{
			PrimaryRepo: "app",
			Repositories: []core.ProjectRepository{{
				ID:          "app",
				Github:      &github,
				Destination: "app",
			}},
		}
		snapshot := core.ProjectBundleSnapshot{
			Bundle:         repoBundle,
			Identities:     map[string]core.RepositoryIdentity{"app": core.RepositoryIdentityFromRemote(github)},
			NetworkSources: map[string]core.NetworkGitSource{},
		}
		if stored, err := store.StoreCatalogProject(canonicalID, &snapshot, true); err != nil || stored != canonicalID {
			t.Fatalf("%s: canonical store = %q, %v", tc.name, stored, err)
		}
		if stored, err := store.StoreCatalogProject(aliasID, &snapshot, true); err != nil || stored != canonicalID {
			t.Fatalf("%s: alias store canonical = %q, %v", tc.name, stored, err)
		}

		config, err := core.ConfigLoad()
		if err != nil {
			t.Fatal(err)
		}
		if config.Bundles == nil {
			config.Bundles = map[string]core.ProjectBundle{}
		}
		aliasCPUs, aliasMemory := "20", "64g"
		sized := repoBundle
		sized.CPUs, sized.Memory = &aliasCPUs, &aliasMemory
		config.Bundles[aliasID] = sized
		if tc.canonical != nil {
			entry := repoBundle
			entry.CPUs, entry.Memory = tc.canonical.CPUs, tc.canonical.Memory
			config.Bundles[canonicalID] = entry
		}
		if err := config.Save(); err != nil {
			t.Fatal(err)
		}

		aliases, err := store.PendingProjectAliases()
		if err != nil {
			t.Fatal(err)
		}
		var alias *store.ProjectAlias
		for i := range aliases {
			if aliases[i].BundleID == aliasID {
				alias = &aliases[i]
			}
		}
		if alias == nil || alias.CanonicalID != canonicalID {
			t.Fatalf("%s: pending alias = %+v, want %s -> %s", tc.name, alias, aliasID, canonicalID)
		}
		if err := consolidateAlias(alias); err != nil {
			t.Fatal(err)
		}

		reloaded, err := core.ConfigLoad()
		if err != nil {
			t.Fatal(err)
		}
		if _, present := reloaded.Bundles[aliasID]; present {
			t.Fatalf("%s: the alias entry survives consolidation", tc.name)
		}
		entry, present := reloaded.Bundles[canonicalID]
		if !present {
			t.Fatalf("%s: the canonical bundle was not installed", tc.name)
		}
		if entry.CPUs == nil || *entry.CPUs != tc.cpus || entry.Memory == nil || *entry.Memory != tc.mem {
			t.Fatalf("%s: canonical bundle sizing = %v/%v, want %s/%s", tc.name, entry.CPUs, entry.Memory, tc.cpus, tc.mem)
		}
		if len(entry.Repositories) != 1 || entry.Repositories[0].ID != "app" {
			t.Fatalf("%s: canonical bundle repositories = %+v", tc.name, entry.Repositories)
		}
	}
}

func TestLaunchSnapshotOmitsOriginCredentials(t *testing.T) {
	const (
		https     = "https://example.com/org/repo.git"
		ssh       = "ssh://git@example.com/org/repo.git"
		scp       = "git@example.com:org/repo.git"
		authHTTPS = "https://user:secret@example.com/org/repo.git"
		authSSH   = "ssh://git:secret@example.com/org/repo.git"
	)
	for _, tc := range []struct {
		name, fetch string
		pushes      []string
		want        core.NetworkGitSource
	}{
		{"credentials", authHTTPS, []string{authHTTPS, authSSH}, core.NetworkGitSource{FetchURL: https, PushURLs: []string{https, ssh}}},
		{"SSH logins", ssh, []string{ssh, scp}, core.NetworkGitSource{FetchURL: ssh, PushURLs: []string{ssh, scp}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			catalogGit(t, dir, "initialize checkout", "init", "-q")
			catalogGit(t, dir, "add origin", "remote", "add", "origin", tc.fetch)
			for _, push := range tc.pushes {
				catalogGit(t, dir, "add push URL", "config", "--add", "remote.origin.pushurl", push)
			}
			bundle := core.ProjectBundle{PrimaryRepo: "project", Repositories: []core.ProjectRepository{{ID: "project", Local: &dir, Destination: "project"}}}
			project, err := Snapshot(&bundle, core.ProcessExecutor{}, true)
			if err != nil {
				t.Fatal(err)
			}
			if got := project.NetworkSources["project"]; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("network source = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Requests racing the refresh loop must leave a finished status once they
// stop: a Refreshing written after the refresh that served it would keep
// every poller waiting.
func TestCatalogSettlesAfterRequestsRaceTheRefreshLoop(t *testing.T) {
	const child = "MJ_PROJECT_CATALOG_TEST_CHILD"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("project_catalog::tests", "TestCatalogSettlesAfterRequestsRaceTheRefreshLoop")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	ctx, cancel := context.WithCancel(t.Context())
	catalog := new(Catalog)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		catalog.Run(ctx)
	}()
	defer func() {
		cancel()
		<-stopped
	}()
	// One refresh is bounded by projectDiscoveryDeadline, so a status still
	// Refreshing after that is stuck.
	settled := func() core.ProjectCatalogStatus {
		t.Helper()
		deadline := time.Now().Add(projectDiscoveryDeadline)
		for time.Now().Before(deadline) {
			catalog.mu.Lock()
			status := catalog.status
			catalog.mu.Unlock()
			if status.State != core.ProjectCatalogStateRefreshing {
				return status
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("the catalog stayed Refreshing after requests stopped")
		return core.ProjectCatalogStatus{}
	}
	for round := range 20 {
		done := make(chan struct{})
		for worker := range 4 {
			go func() {
				defer func() { done <- struct{}{} }()
				for range 50 {
					catalog.Request((round+worker)%2 == 0)
					runtime.Gosched()
				}
			}()
		}
		for range 4 {
			<-done
		}
		if status := settled(); status.State != core.ProjectCatalogStateReady {
			t.Fatalf("round %d settled as %+v, want Ready", round, status)
		}
	}
}

// A refresh reads the config when it starts and writes each configured
// bundle's row later. A delete or a replacement that commits in between
// must win: the stale scan may neither show the deleted bundle again nor
// put the old definition back over the new one.
func TestStaleRefreshLeavesARemovedOrReplacedBundleAlone(t *testing.T) {
	const child = "MJ_STALE_REFRESH_TEST_CHILD"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("project_catalog::tests", "TestStaleRefreshLeavesARemovedOrReplacedBundleAlone")).
			Env(child, "1").
			IsolatedStore(t.TempDir()).
			Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer func() { _ = writer.Shutdown() }()
	root := t.TempDir()
	repository := func(name string) core.ProjectBundle {
		directory := filepath.Join(root, name)
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"init", "-q"},
			{"-c", "user.name=Catalog Test", "-c", "user.email=catalog@example.invalid", "commit", "--allow-empty", "-qm", "initial"},
		} {
			catalogGit(t, directory, "initialize stale refresh repository", args...)
		}
		return store.LocalBundle(directory)
	}
	executor := core.CancellableProcessExecutorWithTimeout(30 * time.Second)
	visible := func(id string) (core.ProjectBundleSnapshot, bool) {
		t.Helper()
		catalog, err := store.ReadProjectCatalog()
		if err != nil {
			t.Fatal(err)
		}
		for _, saved := range catalog.Projects {
			if saved.BundleID == id {
				return saved.Project, true
			}
		}
		return core.ProjectBundleSnapshot{}, false
	}
	// save configures id and stores its row in one config transaction, as
	// controller.PersistProjectSources does.
	save := func(id string, bundle core.ProjectBundle) {
		t.Helper()
		if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			config.ReplaceBundle(id, bundle)
			project, err := Snapshot(&bundle, &executor, false)
			if err != nil {
				return struct{}{}, err
			}
			_, err = store.StoreCatalogProject(id, &project, true)
			return struct{}{}, err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		clear(config.Profiles)
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	original, replacement := repository("original"), repository("replacement")
	save("removed", repository("removed"))
	save("replaced", original)
	stale, err := core.ConfigLoad()
	if err != nil {
		t.Fatal(err)
	}

	// The delete and the replacement commit after the scan read the config.
	// The delete is controller.RemoveBundle's transaction.
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		delete(config.Bundles, "removed")
		delete(config.Images.Bundles, "removed")
		return struct{}{}, store.HideCatalogProject("removed")
	}); err != nil {
		t.Fatal(err)
	}
	save("replaced", replacement)

	var failures []string
	if err := reconcileConfig(&stale, &executor, &failures); err != nil {
		t.Fatal(err)
	}
	if len(failures) != 0 {
		t.Fatalf("reconcile failures: %v", failures)
	}
	if project, shown := visible("removed"); shown {
		t.Errorf("the stale scan showed the removed bundle again: %+v", project.Bundle)
	}
	project, shown := visible("replaced")
	if !shown {
		catalog, err := store.ReadProjectCatalog()
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, saved := range catalog.Projects {
			ids = append(ids, saved.BundleID)
		}
		t.Fatalf("the stale scan retired the replaced bundle; the catalog shows %v", ids)
	}
	if !project.Bundle.SameRepositoryDefinition(replacement) {
		t.Errorf("the stale scan put the old definition back: catalog has %+v, config has %+v", project.Bundle.Repositories, replacement.Repositories)
	}
}

func TestProjectDisplayCatalog(t *testing.T) {
	const child = "MJ_PROJECT_DISPLAY_TEST_CHILD"
	if os.Getenv(child) == "" {
		targets.NewIsolatedTest(targets.TestName("project_catalog::tests", t.Name())).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const raw = "https://host/repo?access_token=secret"
	url := raw
	identity := core.RepositoryIdentityFromRemote(url)
	project := core.ProjectBundleSnapshot{
		Bundle:         core.ProjectBundle{PrimaryRepo: "app", Repositories: []core.ProjectRepository{{ID: "app", Github: &url, Destination: "app"}}},
		Identities:     map[string]core.RepositoryIdentity{"app": identity},
		NetworkSources: map[string]core.NetworkGitSource{"app": {FetchURL: url, PushURLs: []string{url}}},
	}
	if _, err := store.StoreCatalogProject("app", &project, true); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := store.StoreProjectLocation(&core.ProjectLocation{Host: "local", Directory: root, CheckoutRoot: root, RepositoryRoot: root, Identity: identity}); err != nil {
		t.Fatal(err)
	}
	view, err := new(Catalog).View()
	if err != nil {
		t.Fatal(err)
	}
	data, err := core.SerdeJSON(view)
	if err != nil || len(view.Locations) != 1 || len(view.Projects) != 1 || view.Projects[0].Name != "repo" || strings.Contains(string(data), "secret") {
		t.Fatalf("catalog = %s, %v", data, err)
	}
	created := ShownProject("app", project)
	if *created.Project.Bundle.Repositories[0].Github != raw || created.Name != "repo" {
		t.Fatalf("creation reply = %+v", created)
	}
	if *project.Bundle.Repositories[0].Github != raw || project.Identities["app"] != identity || project.NetworkSources["app"].PushURLs[0] != raw {
		t.Fatal("display modified accepted project")
	}
}
