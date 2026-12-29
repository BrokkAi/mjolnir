// Port of mj-import/src/project_catalog.rs.

// Daemon-owned project discovery. Reads are immediate; refreshes coalesce
// and run off the event loop. The durable catalog owns canonical project
// IDs.

package mjimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Snapshot resolves a configured bundle's repository identities, and with
// launch also its network sources.
func Snapshot(bundle *core.ProjectBundle, executor core.CommandExecutor, launch bool) (core.ProjectBundleSnapshot, error) {
	project, _, err := snapshot(bundle, executor, launch)
	return project, err
}

// LaunchSnapshot also reports whether reading the network sources removed credentials.
func LaunchSnapshot(bundle *core.ProjectBundle, executor core.CommandExecutor) (core.ProjectBundleSnapshot, bool, error) {
	return snapshot(bundle, executor, true)
}

func snapshot(bundle *core.ProjectBundle, executor core.CommandExecutor, launch bool) (core.ProjectBundleSnapshot, bool, error) {
	var credentialsRemoved bool
	project := core.ProjectBundleSnapshot{
		Bundle: core.ProjectBundle{
			PrimaryRepo:  bundle.PrimaryRepo,
			Repositories: slices.Clone(bundle.Repositories),
		},
		Identities:     map[string]core.RepositoryIdentity{},
		NetworkSources: map[string]core.NetworkGitSource{},
	}
	for index := range bundle.Repositories {
		repository := &bundle.Repositories[index]
		var identity core.RepositoryIdentity
		if repository.Github != nil {
			identity = core.RepositoryIdentityFromRemote(*repository.Github)
			if identity == nil {
				return core.ProjectBundleSnapshot{}, false, errors.New("invalid project remote")
			}
		} else {
			if repository.Local == nil {
				return core.ProjectBundleSnapshot{}, false, errors.New("project source is missing")
			}
			var err error
			identity, err = core.LocalIdentity(*repository.Local, executor)
			if err != nil {
				return core.ProjectBundleSnapshot{}, false, err
			}
		}
		project.Identities[repository.ID] = identity
		if launch {
			source, err := core.ResolveRepositorySource(repository, executor)
			if err != nil {
				return core.ProjectBundleSnapshot{}, false, err
			}
			project.NetworkSources[repository.ID] = source.Network
			credentialsRemoved = credentialsRemoved || source.CredentialsRemoved
		}
	}
	if _, err := project.Key(); err != nil {
		return core.ProjectBundleSnapshot{}, false, err
	}
	return project, credentialsRemoved, nil
}

func hasNoRecordedCheckoutDirectory(state *core.StateState, session *core.SessionRecord) bool {
	checkout, err := state.Checkout(session.ID)
	if err != nil {
		return false
	}
	_, ok := checkout.ProjectDirectory()
	return !ok
}

// ResolveDirectory resolves a directory on a bare target, returning the
// host it lives on ("local" for this machine) and its checkout.
func ResolveDirectory(target core.TargetTemplate, path string, executor core.CommandExecutor) (string, core.ResolvedDirectory, error) {
	switch template := target.(type) {
	case core.TargetTemplateLocalBare:
		resolved, err := core.ResolveLocalDirectory(path, executor)
		if err != nil {
			return "", core.ResolvedDirectory{}, err
		}
		return "local", resolved, nil
	case core.TargetTemplateSshBare:
		host, ok := core.ProjectHistoryHost(target)
		if !ok {
			return "", core.ResolvedDirectory{}, errors.New("project host is missing")
		}
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		resolved, err := core.ResolveDirectory(path, &core.RemoteProjectHost{Name: host, OS: template.SSH.Os}, workerstaging.ProjectGitExecutor(executor, &ssh))
		if err != nil {
			return "", core.ResolvedDirectory{}, err
		}
		return host, resolved, nil
	default:
		return "", core.ResolvedDirectory{}, errors.New("directory projects require a bare target")
	}
}

// DirectorySnapshot is the one-repository project of a resolved directory.
func DirectorySnapshot(resolved *core.ResolvedDirectory) core.ProjectBundleSnapshot {
	id := SetupStyleID(resolved.Identity.Name())
	local := resolved.CheckoutRoot
	project := core.ProjectBundleSnapshot{
		Bundle: core.ProjectBundle{
			PrimaryRepo: id,
			Repositories: []core.ProjectRepository{{
				ID:          id,
				Local:       &local,
				Destination: id,
			}},
		},
		Identities:     map[string]core.RepositoryIdentity{id: resolved.Identity},
		NetworkSources: map[string]core.NetworkGitSource{},
	}
	if resolved.IsPlain() {
		project.PlainDirectories = []string{id}
		project.PlainDirectoryReasons = map[string]core.PlainDirectoryReason{id: resolved.Plain}
	}
	if resolved.NetworkSource != nil {
		project.NetworkSources[id] = *resolved.NetworkSource
	}
	return project
}

// AcceptDirectory resolves directory on target and records it in the
// catalog, returning the project's id and snapshot.
func AcceptDirectory(target core.TargetTemplate, directory string, executor core.CommandExecutor) (string, core.ProjectBundleSnapshot, error) {
	type projectResolution struct {
		host     string
		resolved core.ResolvedDirectory
	}
	result, err := workerstaging.WithPreparedProject(executor, target, func() (projectResolution, error) {
		host, resolved, err := ResolveDirectory(target, directory, executor)
		return projectResolution{host: host, resolved: resolved}, err
	})
	if err != nil {
		return "", core.ProjectBundleSnapshot{}, err
	}
	return AcceptResolvedDirectory(result.host, directory, result.resolved)
}

// AcceptResolvedDirectory records an already resolved directory in the
// catalog, returning the project's id and snapshot.
func AcceptResolvedDirectory(host string, directory string, resolved core.ResolvedDirectory) (string, core.ProjectBundleSnapshot, error) {
	project := DirectorySnapshot(&resolved)
	id, err := store.StoreDirectoryProject(&project)
	if err != nil {
		return "", core.ProjectBundleSnapshot{}, err
	}
	location := DirectoryLocation(host, directory, resolved)
	if err := store.StoreProjectLocation(&location); err != nil {
		return "", core.ProjectBundleSnapshot{}, err
	}
	return id, project, nil
}

// DirectoryLocation records where a resolved checkout was observed.
func DirectoryLocation(host, directory string, resolved core.ResolvedDirectory) core.ProjectLocation {
	return core.ProjectLocation{
		Host:           host,
		Directory:      directory,
		CheckoutRoot:   resolved.CheckoutRoot,
		RepositoryRoot: resolved.RepositoryRoot,
		Identity:       resolved.Identity,
		SeenAt:         core.FormatChronoRFC3339(time.Now()),
	}
}

var errProjectDiscoveryCancelled = errors.New("project discovery cancelled")

// reconcileConfig resolves changed TOML inputs only. Previously accepted
// definitions are used for unchanged inputs, including sources temporarily
// unavailable offline. Failures that discovery reports go to failures.
func reconcileConfig(config *core.Config, executor core.CommandExecutor, failures *[]string) error {
	catalog, err := store.ReadProjectCatalog()
	if err != nil {
		return err
	}
	state, err := store.LoadState()
	if err != nil {
		return err
	}
	sessionCount := func(id string) int {
		count := 0
		for session := range state.Sessions.Values() {
			if session.BundleID == id {
				count++
			}
		}
		return count
	}
	configured := make([]string, 0, len(config.Bundles))
	for id := range config.Bundles {
		configured = append(configured, id)
	}
	counts := map[string]int{}
	for _, id := range configured {
		counts[id] = sessionCount(id)
	}
	sort.Slice(configured, func(left, right int) bool {
		a, b := configured[left], configured[right]
		if counts[a] != counts[b] {
			return counts[a] > counts[b]
		}
		return a < b
	})
	needsLaunch := func(id string) bool {
		for session := range state.Sessions.Values() {
			if session.BundleID == id && session.Project == nil && hasNoRecordedCheckoutDirectory(&state, session) {
				return true
			}
		}
		return false
	}
	for _, id := range configured {
		bundle := config.Bundles[id]
		if executor.CancellationRequested() {
			return errProjectDiscoveryCancelled
		}
		var existing *core.SavedProject
		for index := range catalog.Projects {
			saved := &catalog.Projects[index]
			if saved.BundleID == id && saved.Project.Bundle.SameRepositoryDefinition(bundle) {
				existing = saved
				break
			}
		}
		var project core.ProjectBundleSnapshot
		var resolveErr error
		// A configured bundle is never a plain directory, so a saved plain
		// project, even one that records its remote, is not reused for it.
		if existing != nil && len(existing.Project.PlainDirectories) == 0 && (len(existing.Project.NetworkSources) != 0 || !needsLaunch(id)) {
			project = existing.Project
		} else {
			project, resolveErr = Snapshot(&bundle, executor, needsLaunch(id))
		}
		var unavailable core.RepositoryUnavailable
		switch {
		case resolveErr == nil:
			cataloged := false
			for index := range catalog.Projects {
				if catalog.Projects[index].BundleID == id {
					cataloged = true
					break
				}
			}
			if !cataloged {
				var sessions []sessionCheckout
				for session := range state.Sessions.Values() {
					if session.BundleID == id && hasNoRecordedCheckoutDirectory(&state, session) {
						checkout, err := state.Checkout(session.ID)
						if err != nil {
							continue
						}
						sessions = append(sessions, sessionCheckout{
							session:  session,
							checkout: checkout,
							owner:    workspaceOwnerOrNil(&state, session.ID),
						})
					}
				}
				if err := migrateMemory(&project, &bundle, sessions); err != nil {
					return err
				}
			}
			if err := storeIfStillConfigured(id, bundle, &project); err != nil {
				return err
			}
		case errors.As(resolveErr, &unavailable):
			slog.Debug("configured project is unavailable", "project", id, "error", resolveErr)
		default:
			*failures = append(*failures, fmt.Sprintf("Project %s: %v", id, resolveErr))
		}
	}
	// Aliases are durable before deleting duplicate TOML entries. Compare
	// the fresh definition so concurrent manual edits are never removed.
	aliases, err := store.PendingProjectAliases()
	if err != nil {
		return err
	}
	for _, alias := range aliases {
		if executor.CancellationRequested() {
			return errProjectDiscoveryCancelled
		}
		if err := consolidateAlias(&alias); err != nil {
			return err
		}
	}
	return nil
}

// storeIfStillConfigured writes a configured bundle's catalog row only while
// the config still defines id as bundle. The scan read its config before
// resolving the bundle, and every bundle edit that writes or hides the row
// (controller.RemoveBundle, controller.PersistProjectSources) does so inside
// its config transaction. Deciding under the same lock means a bundle removed
// or replaced since the scan read the config cannot be written back. The lock
// covers only the row write, never Git or memory migration.
func storeIfStillConfigured(id string, bundle core.ProjectBundle, project *core.ProjectBundleSnapshot) error {
	fresh, guard, err := core.ConfigLoadLocked()
	if err != nil {
		return err
	}
	defer guard.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
	if current, ok := fresh.Bundles[id]; !ok || !current.SameRepositoryDefinition(bundle) {
		return nil
	}
	_, err = store.StoreCatalogProject(id, project, true)
	return err
}

// consolidateAlias removes one durable alias's duplicate configured bundle,
// holding upgrade admission until the alias is finished.
func consolidateAlias(alias *store.ProjectAlias) error {
	commit, err := core.UpgradeActivityUnlessDraining("project consolidation config")
	if err != nil {
		return err
	}
	defer commit.Release()
	_, _, err = core.ConfigUpdate(func(fresh *core.Config) (struct{}, error) {
		current, ok := fresh.Bundles[alias.BundleID]
		if !ok || !current.SameRepositoryDefinition(alias.Project.Bundle) {
			return struct{}{}, nil
		}
		canonical, ok := fresh.Bundles[alias.CanonicalID]
		if !ok {
			view, err := store.ReadProjectCatalog()
			if err != nil {
				return struct{}{}, err
			}
			var saved *core.SavedProject
			for index := range view.Projects {
				if view.Projects[index].BundleID == alias.CanonicalID {
					saved = &view.Projects[index]
					break
				}
			}
			if saved == nil {
				return struct{}{}, errors.New("alias canonical project is missing")
			}
			canonical = saved.Project.Bundle
		}
		// The canonical entry keeps its own size; the alias's size carries
		// over only when the canonical has none.
		fresh.ReplaceBundle(alias.CanonicalID, canonical, alias.BundleID)
		delete(fresh.Bundles, alias.BundleID)
		fresh.Images.ConsolidateBundle(alias.BundleID, alias.CanonicalID)
		return struct{}{}, nil
	})
	if err != nil {
		return err
	}
	return store.FinishProjectAlias(alias.BundleID)
}

// discoverLocal records a local directory found in history in the catalog.
// Discovery never writes `config.toml`: saved bundles are the ones the user
// created, and a discovered project becomes one only when the user chooses
// it.
//
// Discovery stays strict about Git. Any directory a harness recorded is not
// necessarily a project - a person may have run an agent from a scratch
// folder - so only a checkout is listed automatically. A plain folder is
// still openable: the project-directory dialog accepts one when a person
// names it, which is a deliberate choice rather than a guess from history.
func discoverLocal(path string, executor core.CommandExecutor) error {
	resolved, err := core.ResolveLocalDirectory(path, executor)
	if err != nil {
		return err
	}
	if resolved.IsPlain() {
		return core.RepositoryUnavailableNotRepository{Path: path}
	}
	_, _, err = AcceptDirectory(core.TargetTemplateLocalBare{}, path, executor)
	return err
}

// historicalDiscoveryError is the error to report for one historical
// directory, or nil when it succeeded or is merely unavailable.
func historicalDiscoveryError(result error, path string) *string {
	if result == nil {
		return nil
	}
	var unavailable core.RepositoryUnavailable
	if errors.As(result, &unavailable) {
		slog.Debug("historical project is unavailable", "directory", path, "error", result)
		return nil
	}
	message := fmt.Sprintf("%s: %v", path, result)
	return &message
}

func refresh(executor core.CommandExecutor, retry bool) ([]string, error) {
	var errs []string
	config, err := core.ConfigLoad()
	if err != nil {
		return nil, err
	}
	if err := reconcileConfig(&config, executor, &errs); err != nil {
		return nil, err
	}
	type seededHome struct{ harness, home string }
	homes := map[seededHome]bool{}
	profileIDs := make([]string, 0, len(config.Profiles))
	for id := range config.Profiles {
		profileIDs = append(profileIDs, id)
	}
	sort.Strings(profileIDs)
	for _, id := range profileIDs {
		profile := config.Profiles[id]
		if !profile.Enabled {
			continue
		}
		home, err := core.Canonicalize(profile.Home)
		if err != nil {
			home = profile.Home
		}
		encoded, err := json.Marshal(profile.Kind)
		if err != nil {
			return nil, err
		}
		harness := string(encoded)
		key := seededHome{harness, home}
		if homes[key] {
			continue
		}
		homes[key] = true
		seeded, err := store.ProjectSeeded(harness, home)
		if err != nil {
			return nil, err
		}
		if seeded {
			continue
		}
		if executor.CancellationRequested() {
			return nil, errProjectDiscoveryCancelled
		}
		seed, err := RecentProjectDirectories(profile.Kind, home, 10, executor)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s profile %s: %v", profile.Kind.DisplayName(), home, err))
			continue
		}
		for _, failure := range seed.Errors {
			message := failure[1]
			if err := store.SeedFailure(harness, home, failure[0], true, &message); err != nil {
				return nil, err
			}
			errs = append(errs, message)
		}
		for _, path := range seed.Directories {
			if executor.CancellationRequested() {
				return nil, errProjectDiscoveryCancelled
			}
			if message := historicalDiscoveryError(discoverLocal(path, executor), path); message != nil {
				if err := store.SeedFailure(harness, home, path, false, message); err != nil {
					return nil, err
				}
				errs = append(errs, *message)
			}
		}
		if executor.CancellationRequested() {
			return nil, errProjectDiscoveryCancelled
		}
		if err := store.FinishProjectSeed(harness, home); err != nil {
			return nil, err
		}
	}
	if retry {
		failures, err := store.SeedFailures()
		if err != nil {
			return nil, err
		}
		for _, failure := range failures {
			if executor.CancellationRequested() {
				return nil, errProjectDiscoveryCancelled
			}
			var result error
			if failure.SourceFile {
				var kind core.HarnessKind
				if err := json.Unmarshal([]byte(failure.Harness), &kind); err != nil {
					return nil, err
				}
				directory, err := NativeProjectDirectory(failure.Directory, kind, executor)
				if err == nil {
					err = discoverLocal(directory, executor)
				}
				result = err
			} else {
				result = discoverLocal(failure.Directory, executor)
			}
			message := historicalDiscoveryError(result, failure.Directory)
			if message != nil {
				errs = append(errs, *message)
			}
			if err := store.SeedFailure(failure.Harness, failure.Home, failure.Directory, failure.SourceFile, message); err != nil {
				return nil, err
			}
		}
	}
	for {
		changes, err := store.ProjectDiscoveryChanges(retry)
		if err != nil {
			return nil, err
		}
		if len(changes) == 0 {
			break
		}
		// Failed candidates are visited once per explicit retry, not in
		// every batch of the same pass.
		for _, change := range changes {
			if executor.CancellationRequested() {
				return nil, errProjectDiscoveryCancelled
			}
			discoveredDirectory := ""
			if change.Directory != nil {
				discoveredDirectory = *change.Directory
			}
			result := discoverChange(&config, &change, executor, &discoveredDirectory)
			if executor.CancellationRequested() {
				return nil, errProjectDiscoveryCancelled
			}
			message := historicalDiscoveryError(result, discoveredDirectory)
			if message != nil {
				errs = append(errs, *message)
			}
			if err := store.FinishProjectDiscovery(change.Sequence, message); err != nil {
				return nil, err
			}
		}
		if retry || len(changes) < 128 {
			break
		}
	}
	stored, err := store.DiscoveryErrors()
	if err != nil {
		return nil, err
	}
	errs = append(errs, stored...)
	sort.Strings(errs)
	return slices.Compact(errs), nil
}

// discoverChange binds one session recorded by Mjolnir to its project,
// setting discoveredDirectory to the directory it resolved.
func discoverChange(config *core.Config, change *store.ProjectDiscoveryChange, executor core.CommandExecutor, discoveredDirectory *string) error {
	storedState, err := store.LoadState()
	if err != nil {
		return err
	}
	known, hasKnown := storedState.Sessions.Get(change.SessionID)
	var found *string
	if checkout, err := storedState.Checkout(change.SessionID); err == nil {
		switch checkout := checkout.(type) {
		case core.CheckoutManagedWorktree:
			found = &checkout.Worktree.SourceProjectDirectory
		case core.CheckoutAttached:
			found = &checkout.Path
		default:
			found = change.Directory
		}
	}
	// The session can be gone before discovery runs; the change still names
	// its source project.
	if found == nil && change.ManagedWorktree != nil {
		found = &change.ManagedWorktree.SourceProjectDirectory
	}
	if found == nil {
		found = change.Directory
	}
	if found == nil {
		return errors.New("session records no project directory to discover")
	}
	path := *found
	*discoveredDirectory = path
	var recorded core.TargetTemplate
	if hasKnown && known.TargetRuntime != nil {
		switch connection := known.TargetRuntime.Connection.(type) {
		case core.TargetConnectionLocal:
			recorded = core.TargetTemplateLocalBare{}
		case core.TargetConnectionSsh:
			recorded = core.TargetTemplateSshBare{
				SSH:             connection.SSH,
				Permissions:     core.PermissionModeGuardian,
				WorkspacePrefix: "/tmp/mj-workspaces",
			}
		default:
		}
	}
	target := recorded
	if target == nil {
		configured, ok := config.Targets[change.TargetID]
		if !ok {
			return errors.New("historical project target is unavailable")
		}
		target = configured
	}
	var id string
	var project core.ProjectBundleSnapshot
	if hasKnown && known.Project != nil {
		id, project = known.BundleID, *known.Project
	} else {
		id, project, err = AcceptDirectory(target, path, executor)
		if err != nil {
			return err
		}
	}
	if hasKnown && known.Project == nil {
		checkout, err := storedState.Checkout(known.ID)
		if err != nil {
			checkout = known.RecordCheckout()
		}
		if err := migrateMemory(&project, nil, []sessionCheckout{{
			session:  &known,
			checkout: checkout,
			owner:    workspaceOwnerOrNil(&storedState, known.ID),
		}}); err != nil {
			return err
		}
	}
	if err := store.BindSessionProject(change.SessionID, id, &project); err != nil {
		return err
	}
	if _, ok := target.(core.TargetTemplateLocalBare); ok {
		return discoverLocal(path, executor)
	}
	return nil
}

// sessionCheckout is a session and the checkout State resolved for it.
type sessionCheckout struct {
	session  *core.SessionRecord
	checkout core.Checkout
	// owner is the session whose workspace this one works in; nil when it
	// cannot be resolved.
	owner *core.SessionRecord
}

// workspaceOwnerOrNil is Rust's `state.workspace_owner(id).ok()`.
func workspaceOwnerOrNil(state *core.StateState, sessionID string) *core.SessionRecord {
	owner, err := state.WorkspaceOwner(sessionID)
	if err != nil {
		return nil
	}
	return owner
}

// migrateMemory merges the project memory of a configured bundle's legacy
// key and of sessions' legacy keys into project's canonical store.
func migrateMemory(project *core.ProjectBundleSnapshot, bundle *core.ProjectBundle, sessions []sessionCheckout) error {
	identity, err := project.MemoryIdentity()
	if err != nil {
		return err
	}
	canonical, err := core.ProjectMemoryIdentityKey(identity)
	if err != nil {
		return err
	}
	root := func(key string) string {
		return filepath.Join(core.CurrentDataLayout().ProjectsDir(), key, "memory")
	}
	var legacy []string
	if bundle != nil {
		primaryRepository := bundle.Primary()
		if primaryRepository == nil {
			return errors.New("legacy primary is missing")
		}
		primary, err := core.RepositoryMemoryIdentityFromConfigured(primaryRepository)
		if err != nil {
			return err
		}
		members := make([]core.RepositoryMemoryIdentity, 0, len(bundle.Repositories))
		for index := range bundle.Repositories {
			member, err := core.RepositoryMemoryIdentityFromConfigured(&bundle.Repositories[index])
			if err != nil {
				return err
			}
			members = append(members, member)
		}
		key, err := core.ProjectMemoryIdentityKey(core.NewProjectMemoryIdentityBundle(primary, members))
		if err != nil {
			return err
		}
		legacy = append(legacy, key)
	}
	for _, entry := range sessions {
		var pinned *string
		if entry.session.Project == nil {
			key, err := store.ReadPinnedMemoryKey(entry.session.ID)
			if err != nil {
				return err
			}
			if key != nil {
				pinned = key
			} else if owner := entry.owner; owner != nil && owner.ID != entry.session.ID {
				if pinned, err = store.ReadPinnedMemoryKey(owner.ID); err != nil {
					return err
				}
			}
		}
		if pinned != nil {
			legacy = append(legacy, *pinned)
			continue
		}
		identity, err := core.ProjectMemoryIdentityForLegacySession(entry.session, entry.checkout, bundle, nil)
		if err != nil {
			return err
		}
		key, err := core.ProjectMemoryIdentityKey(identity)
		if err != nil {
			return err
		}
		legacy = append(legacy, key)
	}
	for _, key := range legacy {
		conflicts, err := core.MergeCanonicalStores(root(key), root(canonical))
		if err != nil {
			return err
		}
		for _, conflict := range conflicts {
			slog.Warn("project memory merge preserved conflicting documents", "conflict", conflict)
		}
	}
	return nil
}

// Catalog coalesces refresh requests and serves the catalog view. Its zero
// value is ready to use (Rust: Catalog::default()).
type Catalog struct {
	// notify holds at most one pending wake-up, as tokio's Notify stores
	// one permit for notify_one. Created on first use.
	notifyOnce sync.Once
	notify     chan struct{}
	// mu is the one decision point for whether a refresh is owed and what
	// status is shown, so a request and the end of a refresh cannot
	// interleave between those two facts.
	mu        sync.Mutex
	requested bool
	retry     bool
	status    core.ProjectCatalogStatus
}

func (c *Catalog) wake() chan struct{} {
	c.notifyOnce.Do(func() { c.notify = make(chan struct{}, 1) })
	return c.notify
}

// Request asks for a refresh; retry also revisits durable failures.
func (c *Catalog) Request(retry bool) {
	c.mu.Lock()
	if retry {
		c.retry = true
	}
	c.requested = true
	c.status = core.ProjectCatalogStatus{State: core.ProjectCatalogStateRefreshing}
	c.mu.Unlock()
	select {
	case c.wake() <- struct{}{}:
	default:
	}
}

// ShownProject formats the name and network sources for API responses.
// Creation replies keep the exact bundle for the dashboard to match
// against the runtime configuration (awaitingRuntime).
func ShownProject(bundleID string, project core.ProjectBundleSnapshot) core.SavedProject {
	sources := make(map[string]core.NetworkGitSource, len(project.NetworkSources))
	for key, source := range project.NetworkSources {
		source.FetchURL = core.DisplayNetworkURL(source.FetchURL)
		source.PushURLs = core.DisplayNetworkURLs(source.PushURLs)
		sources[key] = source
	}
	project.NetworkSources = sources
	return core.SavedProject{BundleID: bundleID, Name: project.DisplayName(), Project: project}
}

// View is the stored catalog with network URLs made displayable, and the
// current refresh status.
//
// The status is read before the rows. Run commits a refresh's rows before it
// publishes that refresh's Ready or Failed status under mu, so rows read after
// a finished status are at least as new as the refresh it reports. Reading
// the rows first could pair rows from before a refresh with the status it
// ends with, and a poller would stop with the scan's projects missing.
func (c *Catalog) View() (core.ProjectCatalogView, error) {
	c.mu.Lock()
	status := core.ProjectCatalogStatus{State: c.status.State, Errors: slices.Clone(c.status.Errors)}
	c.mu.Unlock()
	view, err := store.ReadProjectCatalog()
	if err != nil {
		return core.ProjectCatalogView{}, err
	}
	for index := range view.Projects {
		saved := &view.Projects[index]
		*saved = ShownProject(saved.BundleID, saved.Project)
		for i, repository := range saved.Project.Bundle.Repositories {
			saved.Project.Bundle.Repositories[i].Github = repository.DisplayGithub()
		}
		for key, identity := range saved.Project.Identities {
			saved.Project.Identities[key] = core.DisplayRepositoryIdentity(identity)
		}
	}
	for i, location := range view.Locations {
		view.Locations[i].Identity = core.DisplayRepositoryIdentity(location.Identity)
	}
	view.Status = status
	return view, nil
}

// refreshOutcome is one refresh's result as its goroutine reports it.
type refreshOutcome struct {
	panicMessage string
	errors       []string
	err          error
}

// runRefresh runs one refresh on its own goroutine and reports its outcome,
// a panic included, on the returned channel.
func runRefresh(executor core.CommandExecutor, retry bool) <-chan refreshOutcome {
	done := make(chan refreshOutcome, 1)
	go func() {
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("project discovery task panicked", "panic", p.Error(), "stack", p.Stack)
				done <- refreshOutcome{panicMessage: fmt.Sprintf("project discovery task panicked: %v", p)}
			}
		}()
		errs, err := refresh(executor, retry)
		done <- refreshOutcome{errors: errs, err: err}
	}()
	return done
}

// projectDiscoveryCleanup is how long shutdown waits for a cancelled
// refresh before leaving it to finish on its own; unfinished discovery
// resumes at the next startup.
const projectDiscoveryCleanup = 2 * time.Second

// projectDiscoveryDeadline bounds each refresh, so a wedged child becomes a
// reported failure.
const projectDiscoveryDeadline = 120 * time.Second

// Run refreshes the catalog whenever one is requested until ctx (the
// daemon's shutdown) is cancelled. It reconciles durable failures once at
// startup: an upgraded resolver or restored checkout must recover without
// requiring a manual retry.
func (c *Catalog) Run(ctx context.Context) {
	c.Request(true)
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake():
		}
		c.mu.Lock()
		requested, retry := c.requested, c.retry
		c.requested, c.retry = false, false
		c.mu.Unlock()
		if !requested {
			continue
		}
		cancelled := new(atomic.Bool)
		executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(projectDiscoveryDeadline)
		done := runRefresh(executor, retry)
		var outcome refreshOutcome
		select {
		case outcome = <-done:
		case <-ctx.Done():
			cancelled.Store(true)
			timer := time.NewTimer(projectDiscoveryCleanup)
			defer timer.Stop()
			select {
			case outcome := <-done:
				if outcome.err != nil {
					slog.Warn("project discovery stopped during cancellation", "error", outcome.err)
				}
			case <-timer.C:
				slog.Warn("project discovery cleanup exceeded two seconds; unfinished discovery will resume at startup")
				go func() {
					if outcome := <-done; outcome.err != nil {
						slog.Warn("cancelled project discovery failed", "error", outcome.err)
					}
				}()
			}
			return
		}
		status := core.ProjectCatalogStatus{State: core.ProjectCatalogStateReady}
		switch {
		case outcome.panicMessage != "":
			status = core.ProjectCatalogStatus{State: core.ProjectCatalogStateFailed, Errors: []string{outcome.panicMessage}}
		case outcome.err != nil:
			status = core.ProjectCatalogStatus{State: core.ProjectCatalogStateFailed, Errors: []string{outcome.err.Error()}}
		case len(outcome.errors) != 0:
			status = core.ProjectCatalogStatus{State: core.ProjectCatalogStateFailed, Errors: outcome.errors}
		}
		if status.State == core.ProjectCatalogStateFailed && outcome.panicMessage == "" {
			for _, message := range status.Errors {
				slog.Warn("project discovery failed", "error", message)
			}
		}
		c.mu.Lock()
		if c.requested {
			c.status = core.ProjectCatalogStatus{State: core.ProjectCatalogStateRefreshing}
		} else {
			c.status = status
		}
		c.mu.Unlock()
	}
}
