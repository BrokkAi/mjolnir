// Port of mj-controller/src/controller.rs.

// Controller-side lifecycle transitions and canonical-to-backend conversion.
//
// The store ownership guard (ControllerStoreGuard) was written first, because
// the `mj` CLI probes store ownership with it before it starts or replaces a
// daemon; its bodies are real. Items this Rust module re-exports from other
// crates (`pub use` of mj_build_cache, mj_client, mj_session_runtime,
// mj_worker_staging and the crate's own submodules) are used from their own
// Go packages.

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// ArchiveRecoveryRefusal is the refusal code for an archive that must retain
// its recovery data.
const ArchiveRecoveryRefusal = "archive_recovery_unavailable"

// ControllerStoreGuard is the machine-wide advisory lock for one controller
// data store. This prevents a dashboard, server, or CLI lifecycle command
// from concurrently acting as a second controller against the same SQLite
// state and relay sessions.
//
// Rust releases it on drop; Go callers Release it (or defer Drop) on every
// path.
type ControllerStoreGuard struct {
	file             *core.FileLock
	instanceIdentity core.InstanceIdentity
}

// StoreAlreadyOwnedError is returned when another controller owns the
// store.
type StoreAlreadyOwnedError struct {
	DataDir string
}

func (e *StoreAlreadyOwnedError) Error() string {
	return fmt.Sprintf("another Mjolnir controller is already using %s; stop it before starting this command", e.DataDir)
}

// AcquireDaemonStoreFence serializes the first database open with EC2
// destroy, which must preserve a machine's first-launch state.
func AcquireDaemonStoreFence() (*core.FileLock, error) {
	layout := core.CurrentDataLayout()
	if err := core.CreateOwnerOnlyDirectory(layout.Root()); err != nil {
		return nil, err
	}
	return core.AcquireFileLockBlocking(layout.DaemonStoreFenceLock())
}

// ControllerStoreGuardAcquire takes the guard for this instance's data
// directory, or fails with StoreAlreadyOwnedError.
func ControllerStoreGuardAcquire() (*ControllerStoreGuard, error) {
	return controllerStoreGuardAcquireAt(core.CurrentDataLayout().Root())
}

func controllerStoreGuardAcquireAt(directory string) (*ControllerStoreGuard, error) {
	guard, err := controllerStoreGuardTryAcquireAt(directory)
	if err != nil {
		return nil, err
	}
	if guard == nil {
		return nil, &StoreAlreadyOwnedError{DataDir: directory}
	}
	return guard, nil
}

// ControllerStoreGuardTryAcquire probes exclusivity without treating an
// owner that is still exiting as an error: nil, nil when another process
// holds the store.
func ControllerStoreGuardTryAcquire() (*ControllerStoreGuard, error) {
	return controllerStoreGuardTryAcquireAt(core.CurrentDataLayout().Root())
}

// ControllerStoreGuardLockIsFree probes the existing store lock without
// creating or validating identity.
func ControllerStoreGuardLockIsFree() (bool, error) {
	return controllerStoreGuardLockIsFreeAt(core.CurrentDataLayout().Root())
}

func controllerStoreGuardLockIsFreeAt(directory string) (bool, error) {
	path := core.DataLayoutAt(directory).ControllerLock()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("open controller lock %s: %w", path, err)
	}
	locked, err := core.TryLockFile(file, false)
	if err != nil {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return false, fmt.Errorf("probe controller lock %s: %w", path, err)
	}
	if !locked {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return false, nil
	}
	if err := core.NewFileLock(file).Release(); err != nil {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return false, err
	}
	file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
	return true, nil
}

func controllerStoreGuardTryAcquireAt(directory string) (*ControllerStoreGuard, error) {
	// The lock holder starts the database writer, which migrates the store.
	if err := core.EnsureMayControlStore(directory, "own this data store"); err != nil {
		return nil, err
	}
	if err := core.CreateOwnerOnlyDirectory(directory); err != nil {
		return nil, fmt.Errorf("create controller data directory %s: %w", directory, err)
	}
	path := core.DataLayoutAt(directory).ControllerLock()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open controller lock %s: %w", path, err)
	}
	locked, err := core.TryLockFile(file, false)
	if err != nil {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, fmt.Errorf("lock controller store %s: %w", directory, err)
	}
	if !locked {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, nil
	}
	lock := core.NewFileLock(file)
	// Resolved once, under the lock that serializes every writer of the
	// file. A corrupt identity fails the acquisition, naming the file.
	instance, _ := core.InstanceName()
	instanceIdentity, err := core.EnsureInstanceIdentityAt(instance, directory)
	if err != nil {
		lock.Drop()
		return nil, err
	}
	return &ControllerStoreGuard{file: lock, instanceIdentity: instanceIdentity}, nil
}

// AcquireMigrationLockAt takes `controller.lock` for a migration that
// publishes a store into directory. Unlike ControllerStoreGuardAcquire this
// does not create `instance-identity`: the migration brings the source
// store's identity, and a random one made here would have to be
// overwritten.
func AcquireMigrationLockAt(directory string) (*core.FileLock, error) {
	if err := core.EnsureMayControlStore(directory, "own this data store"); err != nil {
		return nil, err
	}
	if err := core.CreateOwnerOnlyDirectory(directory); err != nil {
		return nil, fmt.Errorf("create controller data directory %s: %w", directory, err)
	}
	path := core.DataLayoutAt(directory).ControllerLock()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open controller lock %s: %w", path, err)
	}
	locked, err := core.TryLockFile(file, false)
	if err != nil {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, fmt.Errorf("lock controller store %s: %w", directory, err)
	}
	if !locked {
		file.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
		return nil, &StoreAlreadyOwnedError{DataDir: directory}
	}
	return core.NewFileLock(file), nil
}

// InstanceIdentity is the ownership identity of this store, from
// `<data_dir>/instance-identity`.
func (g *ControllerStoreGuard) InstanceIdentity() core.InstanceIdentity {
	return g.instanceIdentity
}

// StartDatabaseWriter starts the sole production SQLite writer after
// controller exclusivity has been established by this guard.
func (g *ControllerStoreGuard) StartDatabaseWriter() (*store.DatabaseWriterOwner, error) {
	return store.StartDatabaseWriter(g.instanceIdentity)
}

// Release releases the store now and reports an unlock failure.
func (g *ControllerStoreGuard) Release() error {
	return g.file.Release()
}

// Drop is Rust's Drop: release if still held, logging a failure.
func (g *ControllerStoreGuard) Drop() {
	g.file.Drop()
}

// Controller is the configuration and session state the controller acts on.
//
// The dashboard holds one built from the daemon's runtime publication
// (mj-cli's LoadedDashboard::from_daemon) and edits only its local copy of
// the state; the operations on a controller arrive with the Go daemon.
type Controller struct {
	Config core.Config
	State  core.StateState
}

// Rust: #[serde(rename_all = "snake_case")]
type configRenameKind string

const (
	configRenameKindProfile configRenameKind = "profile"
	configRenameKindTarget  configRenameKind = "target"
)

// Rust derives: Debug, Serialize, Deserialize
//
// Rust: #[serde(deny_unknown_fields)]
type configRenameJournal struct {
	Kind  configRenameKind `json:"kind"`
	OldID string           `json:"old_id"`
	NewID string           `json:"new_id"`
}

// The durable result of creating a quick bundle. The returned config is the
// same fresh config that was written, allowing a serving projection to publish
// the new bundle before acknowledging the request that created it. Project is
// the snapshot the project catalog holds for BundleID after the same
// transaction, so an answer needs no second read of the repositories.
type QuickBundleCreation struct {
	Notices  []l10n.Message
	Config   core.Config
	BundleID string
	Project  core.ProjectBundleSnapshot
}

// Create a quick bundle from a local repository or GitHub source and persist
// it as one serialized fresh-config transaction. Identical sources reuse the
// existing configured bundle, matching the terminal's behavior. The returned
// config is the same fresh config that was written, allowing a serving
// projection to publish the new bundle before acknowledging the request.
func CreateQuickBundle(source string) (QuickBundleCreation, error) {
	return CreateBundleFromSources([]string{source})
}

// Add a quick bundle to an already-loaded config. The helper still performs
// the local repository canonicalization/GitHub-source parsing, but callers
// that persist a config should use [`create_quick_bundle`] so concurrent saves
// cannot clobber one another.
func CreateQuickBundleInConfig(config *core.Config, source string) (string, error) {
	return CreateBundleFromSourcesInConfig(config, []string{source})
}

// Create one bundle from one or more local repositories or GitHub sources.
//
// All sources are interpreted and checked before the config transaction can
// write anything. An existing bundle is reused only when its repository set
// and primary repository exactly match the request; this keeps selecting one
// repository from a larger bundle from silently changing the wizard's choice.
func CreateBundleFromSources(sources []string) (QuickBundleCreation, error) {
	return PersistProjectSources(sources, false)
}

func PersistProjectSources(sources []string, discovered bool) (QuickBundleCreation, error) {
	for {
		p, err := PrepareProjectSources(sources, discovered, projectCatalogExecutor())
		if err != nil {
			return QuickBundleCreation{}, err
		}
		created, err := p.Persist(nil)
		if !errors.Is(err, ErrProjectNameTaken) {
			return created, err
		}
	}
}

// PrepareProjectSources reads the current config and checks the sources
// without holding a config lock over Git or SSH.
func PrepareProjectSources(sources []string, discovered bool, executor core.CommandExecutor) (*LaunchProject, error) {
	config, err := core.ConfigLoad()
	if err != nil {
		return nil, err
	}
	return PrepareLaunchProjectWithExecutor(config, sources, discovered, executor)
}

// ErrProjectNameTaken means another save claimed a newly proposed name.
// No write was attempted. Prepare again against the updated configuration.
var ErrProjectNameTaken = errors.New("proposed project name was taken")

// Persist rechecks the prepared edit against the latest config and returns
// the exact config saved, including unrelated changes made during discovery.
func (p *LaunchProject) Persist(creation *core.UpgradeWork) (QuickBundleCreation, error) {
	config, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		if _, err := p.Apply(config); err != nil {
			_, known := p.original.Bundles[p.sourceID]
			_, taken := config.Bundles[p.sourceID]
			// Never retry a change to an existing project or canonical alias.
			if !known && taken && (p.sourceID == p.BundleID || sameProjectSettings(config, &p.original, p.BundleID)) {
				return struct{}{}, ErrProjectNameTaken
			}
			return struct{}{}, err
		}
		return store.WriteCatalogProjects(creation, func(tx *store.Transaction) (struct{}, error) {
			return struct{}{}, p.storeProjects(tx, nil)
		})
	})
	if err != nil {
		return QuickBundleCreation{}, err
	}
	created := p.QuickBundleCreation
	created.Config = config
	return created, nil
}

// ProjectCatalogNetworkTimeout preserves the catalog's limit for an uncached
// remote HEAD. Reading the checkout itself has no network deadline.
const ProjectCatalogNetworkTimeout = 15 * time.Second

func projectCatalogExecutor() core.CommandExecutor {
	return core.NewCancellableProcessExecutor(new(atomic.Bool)).WithIdentityProbeTimeout(ProjectCatalogNetworkTimeout)
}

// cloneBundle copies a bundle so editing the copy's repositories leaves the
// original alone.
func cloneBundle(bundle core.ProjectBundle) core.ProjectBundle {
	bundle.Repositories = slices.Clone(bundle.Repositories)
	return bundle
}

// cloneBundles is `BTreeMap<String, ProjectBundle>::clone`.
func cloneBundles(bundles map[string]core.ProjectBundle) map[string]core.ProjectBundle {
	cloned := make(map[string]core.ProjectBundle, len(bundles))
	for id, bundle := range bundles {
		cloned[id] = cloneBundle(bundle)
	}
	return cloned
}

// repositoryIdentityKey is a map key for the derived equality of
// RepositoryIdentity.
func repositoryIdentityKey(identity core.RepositoryIdentity) string {
	return fmt.Sprintf("%T:%s", identity, identity.Key())
}

// Remove a saved project from the config. Only the config entries go: no
// checkout, clone or file is touched. Refused while any session still uses
// the project. The sessions are read under the config lock, which a launch
// holds while it records its session (recordLaunch), so the check and the
// removal are one decision: a launch either records its session first and
// is seen here, or sees the removal and refuses.
//
// A configured bundle the catalog records as an alias of bundleID, still
// defined as the catalog saw it, is the same project waiting for
// consolidation (consolidateAlias), so it goes too, even when it is the
// project's only configured entry so far. Left behind, the next refresh or
// launch would store it again, which shows the hidden project and puts it
// back in the config. Aliases are written only under the config lock
// (storeIfStillConfigured, recordLaunch, PersistProjectSources), so this
// read is part of the same decision.
//
// A bundleID edited to another repository since the catalog stored it no
// longer names that project. Only bundleID goes then; its old project's
// aliases stay saved, so its catalog row stays shown and their pending
// consolidation stays due.
func RemoveBundle(bundleID string) (core.Config, error) {
	config, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		canonical, saved, cataloged, err := store.SavedProject(bundleID)
		if err != nil {
			return struct{}{}, err
		}
		current, configured := config.Bundles[bundleID]
		sameProject := !configured || cataloged && canonical == bundleID && current.SameRepositoryDefinition(saved.Bundle)
		aliases, err := store.ProjectAliasesOf(bundleID)
		if err != nil {
			return struct{}{}, err
		}
		var savedAliases []string
		for _, alias := range aliases {
			if entry, ok := config.Bundles[alias.BundleID]; ok && entry.SameRepositoryDefinition(alias.Project.Bundle) {
				savedAliases = append(savedAliases, alias.BundleID)
			}
		}
		var removed []string
		if configured {
			removed = append(removed, bundleID)
		}
		if sameProject {
			removed = append(removed, savedAliases...)
		}
		state, err := store.LoadState()
		if err != nil {
			return struct{}{}, err
		}
		// Storing an alias moves its sessions to bundleID, so bundleID's
		// sessions count even when only an alias is configured.
		for _, id := range append([]string{bundleID}, removed...) {
			if refusal, ok := state.BundleRemovalRefusal(id); ok {
				return struct{}{}, refusal
			}
		}
		if len(removed) == 0 {
			return struct{}{}, fmt.Errorf("project %s is no longer saved", core.RustDebugString(bundleID))
		}
		for _, id := range removed {
			delete(config.Bundles, id)
			delete(config.Images.Bundles, id)
		}
		if err := config.Validate(); err != nil {
			return struct{}{}, err
		}
		if !sameProject && len(savedAliases) != 0 {
			// The aliases still save the old project.
			return struct{}{}, nil
		}
		return struct{}{}, store.HideCatalogProject(bundleID)
	})
	if err != nil {
		return core.Config{}, err
	}
	return config, nil
}

// Add a bundle for all `sources` to an already-loaded config. The source
// interpretation is shared with the persisted [`create_bundle_from_sources`]
// entry point and the legacy quick-bundle helper.
func CreateBundleFromSourcesInConfig(config *core.Config, sources []string) (string, error) {
	id, _, err := addProjectSources(config, sources, false, &core.ProcessExecutor{})
	return id, err
}

func addProjectSources(config *core.Config, sources []string, discovered bool, executor core.CommandExecutor) (string, []l10n.Message, error) {
	var notices []l10n.Message
	interpreted := make([]interpretedRepositorySource, 0, len(sources))
	for _, source := range sources {
		var result interpretedRepositorySource
		var err error
		if discovered {
			result, err = interpretNetworkSource(source, core.ShorthandRejected)
		} else {
			result, err = interpretRepositorySource(source, executor)
		}
		if err != nil {
			return "", nil, err
		}
		if result.credentialsRemoved && len(notices) == 0 {
			notices = []l10n.Message{core.GitURLCredentialsRemoved()}
		}
		interpreted = append(interpreted, result)
	}
	if len(interpreted) == 0 {
		return "", nil, core.RefusalUnusablef("at least one repository source is required")
	}

	identities := map[string]struct{}{}
	for i := range interpreted {
		key := repositoryIdentityKey(interpreted[i].identity())
		if _, duplicate := identities[key]; duplicate {
			return "", nil, core.RefusalUnusablef("duplicate repository source %s", core.RustDebugString(interpreted[i].displayName))
		}
		identities[key] = struct{}{}
	}

	existing, found, err := exactConfiguredBundle(config, interpreted, executor)
	if err != nil {
		return "", nil, err
	}
	if found {
		if discovered {
			return existing, notices, nil
		}
		bundle := config.Bundles[existing]
		// Local selection carries its own fetch/push settings. Keep the saved
		// repository IDs and layout; earlier sessions hold accepted snapshots.
		repositories := slices.Clone(bundle.Repositories)
		for i := range repositories {
			repository := &repositories[i]
			identity, err := mjimport.ConfiguredRepositoryIdentityForLookup(existing, repository, executor)
			if err != nil {
				return "", nil, err
			}
			if identity == nil {
				continue
			}
			for j := range interpreted {
				source := &interpreted[j]
				local, isLocal := source.kind.(repositorySourceKindLocal)
				if repositoryIdentityKey(source.identityField) == repositoryIdentityKey(identity) && isLocal {
					root := local.value
					repository.Local = &root
					repository.Github = nil
					break
				}
			}
		}
		bundle.Repositories = repositories
		config.ReplaceBundle(existing, bundle)
		return existing, notices, nil
	}

	// Build and validate a candidate before replacing the caller's config, so
	// a later validation error cannot leave an in-memory partial mutation.
	updated := *config
	updated.Bundles = cloneBundles(config.Bundles)
	usedRepositoryIDs := map[string]struct{}{}
	repositories := make([]core.ProjectRepository, 0, len(interpreted))
	for i := range interpreted {
		source := &interpreted[i]
		base := mjimport.SetupStyleID(source.name)
		repositoryID := uniqueID(base, func(candidate string) bool {
			_, used := usedRepositoryIDs[candidate]
			return used
		})
		usedRepositoryIDs[repositoryID] = struct{}{}
		repositories = append(repositories, source.intoProjectRepository(repositoryID))
	}
	primaryRepo := repositories[0].ID
	bundleID := uniqueID(primaryRepo, func(candidate string) bool {
		_, used := updated.Bundles[candidate]
		return used
	})
	updated.ReplaceBundle(bundleID, core.ProjectBundle{
		PrimaryRepo:  primaryRepo,
		Repositories: repositories,
	})
	if err := updated.Validate(); err != nil {
		return "", nil, err
	}
	*config = updated
	return bundleID, notices, nil
}

//sumtype:decl
type repositorySourceKind interface{ isRepositorySourceKind() }

type repositorySourceKindNetwork struct {
	value string
}

type repositorySourceKindLocal struct {
	value string
}

func (repositorySourceKindNetwork) isRepositorySourceKind() {}
func (repositorySourceKindLocal) isRepositorySourceKind()   {}

type interpretedRepositorySource struct {
	credentialsRemoved bool
	displayName        string
	name               string
	kind               repositorySourceKind
	identityField      mjimport.RepositoryIdentity
}

func (i *interpretedRepositorySource) identity() mjimport.RepositoryIdentity {
	return i.identityField
}

func (i *interpretedRepositorySource) intoProjectRepository(id string) core.ProjectRepository {
	var github, local *string
	switch kind := i.kind.(type) {
	case repositorySourceKindNetwork:
		source := kind.value
		github = &source
	case repositorySourceKindLocal:
		root := kind.value
		local = &root
	}
	return core.ProjectRepository{
		ID:           id,
		Github:       github,
		Local:        local,
		Destination:  id,
		GitRef:       nil,
		MbxNamespace: nil,
	}
}

// Interpret a source once, including local Git canonicalization and GitHub
// parsing, so all creation paths use exactly the same source semantics.
func interpretRepositorySource(source string, executor core.CommandExecutor) (interpretedRepositorySource, error) {
	// The source is a local path exactly as given, since a name may end in
	// spaces or line breaks (#3297). The dashboard and the web viewer trim
	// what a person typed, and core.ProjectSource trims a URL or shorthand.
	if strings.TrimSpace(source) == "" {
		return interpretedRepositorySource{}, core.RefusalUnusablef("repository source cannot be empty")
	}
	expanded, err := core.ExpandLocal(source)
	if err != nil {
		return interpretedRepositorySource{}, err
	}
	// Only what shows the source itself is wrong is refused; a failure to
	// inspect it (Git cannot start, a directory cannot be read) stays an error.
	_, statErr := os.Stat(expanded)
	switch {
	case statErr == nil:
		resolved, err := core.ResolveDirectory(expanded, nil, executor)
		var unavailable core.RepositoryUnavailable
		switch {
		case errors.As(err, &unavailable):
			if _, missing := unavailable.(core.RepositoryUnavailableDirectory); missing {
				return interpretedRepositorySource{}, core.RefusalUnusablef("local repository path %s does not exist", core.RustDebugString(source)).Wrap(err)
			}
			return interpretedRepositorySource{}, core.RefusalUnusablef("%s is not a Git repository; choose another directory", core.RustDebugString(source)).Wrap(err)
		case err != nil:
			return interpretedRepositorySource{}, err
		}
		identity := resolved.Identity
		return interpretedRepositorySource{
			displayName:   source,
			name:          identity.Name(),
			identityField: identity,
			kind:          repositorySourceKindLocal{value: resolved.CheckoutRoot},
		}, nil
	case !core.PathAbsent(statErr):
		// Text that could be a GitHub owner/repository is read as one only when
		// nothing is at that relative path, not when the path cannot be read.
		// The source may be a URL with credentials, so neither it nor the
		// path error that repeats it is logged whole.
		var pathErr *fs.PathError
		if errors.As(statErr, &pathErr) {
			statErr = pathErr.Err
		}
		return interpretedRepositorySource{}, fmt.Errorf("inspect local repository path %s: %w", core.RustDebugString(core.DisplayURL(source)), statErr)
	case filepath.IsAbs(expanded) || strings.HasPrefix(source, ".") || strings.HasPrefix(source, "~"):
		return interpretedRepositorySource{}, core.RefusalUnusablef("local repository path %s does not exist", core.RustDebugString(source)).Wrap(statErr)
	}
	return interpretNetworkSource(source, core.ShorthandAllowed)
}

func interpretNetworkSource(source string, shorthand core.Shorthand) (interpretedRepositorySource, error) {
	accepted, stripped, err := core.ProjectSource(source, shorthand)
	if err != nil {
		if _, ok := core.RefusalOf(err); ok {
			return interpretedRepositorySource{}, err
		}
		return interpretedRepositorySource{}, core.RefusalUnusablef("use a Git URL, GitHub owner/repository, or an existing Git checkout on the controller host").Wrap(err)
	}
	if stripped {
		slog.Warn("Git URL credentials removed", "detail", core.GitURLCredentialsRemoved().English())
	}
	identity := core.RepositoryIdentityFromRemoteWith(accepted, shorthand)
	if identity == nil {
		return interpretedRepositorySource{}, core.RefusalUnusablef("Git source has no repository identity")
	}
	name, ok := core.ProjectSourceName(accepted)
	if !ok {
		name = identity.Name()
	}
	return interpretedRepositorySource{
		credentialsRemoved: stripped,
		displayName:        core.DisplayURL(accepted),
		name:               name,
		identityField:      identity,
		kind:               repositorySourceKindNetwork{value: accepted},
	}, nil
}

func checkBundleSSHLogins(id string, saved *core.ProjectBundle, requested *core.ProjectBundle, executor core.CommandExecutor) error {
	for i := range requested.Repositories {
		source := &requested.Repositories[i]
		if source.Github == nil {
			continue
		}
		for j := range saved.Repositories {
			existing := &saved.Repositories[j]
			if existing.Destination == source.Destination {
				if err := checkSSHLogin(id, existing, *source.Github, executor); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

func checkSSHLogin(id string, saved *core.ProjectRepository, requested string, executor core.CommandExecutor) error {
	if _, network := core.RepositoryIdentityFromRemote(requested).(core.RepositoryIdentityNetwork); !network {
		return nil
	}
	requestedLogin, ok := core.SSHLogin(requested)
	if !ok {
		return nil
	}
	source, err := core.ResolveRepository(saved, executor)
	if err != nil {
		return err
	}
	if login, ok := core.SSHLogin(source.FetchURL); ok && login != requestedLogin {
		var described string
		if login == "" {
			described = "from SSH configuration"
		} else {
			described = core.RustDebugString(login)
		}
		return core.RefusalUnusablef(
			"Project %s uses a different SSH login (%s). Select project %s to use that login, or configure a project with a different checkout folder for the other login.",
			core.RustDebugString(id), described, core.RustDebugString(id))
	}
	return nil
}

func exactConfiguredBundle(config *core.Config, requested []interpretedRepositorySource, executor core.CommandExecutor) (string, bool, error) {
	if len(requested) == 0 {
		return "", false, errors.New("no repository sources")
	}
	primary := repositoryIdentityKey(requested[0].identity())
	used := map[string]struct{}{}
	requestedLayout := map[string]struct{}{}
	for i := range requested {
		source := &requested[i]
		id := uniqueID(mjimport.SetupStyleID(source.name), func(id string) bool {
			_, taken := used[id]
			return taken
		})
		used[id] = struct{}{}
		requestedLayout[repositoryIdentityKey(source.identity())+"\x00"+filepath.Clean(id)] = struct{}{}
	}
	for _, id := range sortedKeys(config.Bundles) {
		bundle := config.Bundles[id]
		if len(bundle.Repositories) != len(requested) {
			continue
		}
		if slices.ContainsFunc(bundle.Repositories, func(repository core.ProjectRepository) bool { return repository.GitRef != nil }) {
			continue
		}
		identities := make([]core.RepositoryIdentity, 0, len(bundle.Repositories))
		missing := false
		for i := range bundle.Repositories {
			identity, err := mjimport.ConfiguredRepositoryIdentityForLookup(id, &bundle.Repositories[i], executor)
			if err != nil {
				return "", false, err
			}
			if identity == nil {
				missing = true
				continue
			}
			identities = append(identities, identity)
		}
		if missing {
			continue
		}
		layout := map[string]struct{}{}
		for i := range bundle.Repositories {
			layout[repositoryIdentityKey(identities[i])+"\x00"+filepath.Clean(bundle.Repositories[i].Destination)] = struct{}{}
		}
		primaryIndex := slices.IndexFunc(bundle.Repositories, func(repository core.ProjectRepository) bool {
			return repository.ID == bundle.PrimaryRepo
		})
		if primaryIndex < 0 {
			continue
		}
		if maps.Equal(layout, requestedLayout) && repositoryIdentityKey(identities[primaryIndex]) == primary {
			for i := range bundle.Repositories {
				for j := range requested {
					source := &requested[j]
					if repositoryIdentityKey(source.identityField) != repositoryIdentityKey(identities[i]) {
						continue
					}
					if network, ok := source.kind.(repositorySourceKindNetwork); ok {
						if err := checkSSHLogin(id, &bundle.Repositories[i], network.value, executor); err != nil {
							return "", false, err
						}
					}
					break
				}
			}
			return id, true, nil
		}
	}
	return "", false, nil
}

func uniqueID(base string, isUsed func(string) bool) string {
	if !isUsed(base) {
		return base
	}
	for suffixNumber := uint32(2); ; suffixNumber++ {
		suffix := fmt.Sprintf("-%d", suffixNumber)
		prefixLen := max(64-len(suffix), 0)
		runes := []rune(base)
		if len(runes) > prefixLen {
			runes = runes[:prefixLen]
		}
		candidate := string(runes) + suffix
		if !isUsed(candidate) {
			return candidate
		}
		if suffixNumber == math.MaxUint32 {
			panic("u32 repository/bundle id suffixes exhausted")
		}
	}
}

// A newly registered session and any notice about its review settings,
// which the request that asked for the session words.
type SessionRegistration struct {
	ProjectNoticeWords       *l10n.Message
	GitURLCredentialsRemoved bool
	ID                       string
	ReviewNotice             *l10n.Message
}

type SessionLaunchOptions struct {
	// Resolve raw directory input on the prepared target before registration.
	// Callers supplying a resolved directory leave this false.
	ResolveProjectDirectory bool
	DrawnProfile            bool
	ExpectedHarness         *core.HarnessKind
	SourceProfile           *string
	InitialStartup          []store.StartupStepEntry
	LaunchProject           *LaunchProject
	// The provider preference key resolved alongside the admitted profile.
	ProviderKey *string
	// Allow this interactive launch to seed later new-session forms.
	RememberLaunchChoices bool
	// How an interactive launch may update the provider's delegation default.
	SubagentPreference store.SubagentPreferenceWrite
	// Save the selected container size for this physical host.
	RememberContainerSize bool
	CreateManagedWorktree *bool
	// Ask for a managed worktree when the project folder can have one;
	// registration records its decision as CreateManagedWorktree.
	ManagedWorktreeWhenAvailable bool
	// Full commit ID to start the bundle's primary repository at.
	At *string
	// With `at`, the new branch created there; otherwise an existing branch.
	Branch *string
	// Diff base; defaults to `at`.
	Base *string
	// With `at`, start the workspace with `at`, `base` and their ancestors
	// only; see `ExactCheckout::no_later_history`.
	NoLaterHistory bool
	Subagents      *core.SubagentPolicy
	OracleChoice   *core.SubagentChoice
	// Turn review for this session; `None` follows `[review]`.
	Review core.SessionReview
	// Start with no project memory; see `SessionRecord::no_project_memory`.
	NoProjectMemory bool
	// Exclude this session from GitHub watcher delivery targets; see `SessionRecord::no_github_events`.
	NoGithubEvents bool
	// Withhold GitHub credentials; inherited by children.
	NoGithubCredentials bool
	// Start with notifications ignored; see `SessionRecord::notifications_ignored`.
	NotificationsIgnored bool
	// Start with answers and work completions ignored in Decisions; see
	// `SessionRecord::work_complete_ignored`.
	WorkCompleteIgnored  bool
	InitialPrompt        *string
	WorkspaceID          string
	AdditionalMounts     []core.AdditionalMount
	ResourceAllocation   core.SessionResourceAllocation
	MachineFingerprint   string
	ProjectDirectory     *string
	SessionTitleOverride *string
}

func selectedHostContainerSize(template core.TargetTemplate, allocation core.SessionResourceAllocation) (string, core.HostContainerSize, bool) {
	host, ok := core.ContainerSizeHost(template)
	if !ok {
		return "", core.HostContainerSize{}, false
	}
	container, ok := allocation.(core.SessionResourceAllocationContainer)
	if !ok {
		return "", core.HostContainerSize{}, false
	}
	return host, core.HostContainerSize{Cpus: container.Cpus, MemoryBytes: container.MemoryBytes}, true
}

// Rust: `Controller::load`.
func ControllerLoad() (Controller, error) {
	config, state, err := store.LoadConfigAndState()
	if err != nil {
		return Controller{}, err
	}
	return Controller{Config: config, State: state}, nil
}

// RequireManagedCloneTarget checks the target before recording a managed clone.
func RequireManagedCloneTarget(template core.TargetTemplate) error {
	if !core.ManagedCloneSupported(template) {
		return core.RefusalUnusablef("a Windows host reached over SSH cannot have a managed clone yet (#1791); omit `create_managed_worktree` to run in the selected checkout")
	}
	return nil
}

// windowsTargetUnsupported marks the confirmed Windows policy refusal while
// preserving its underlying refusal for callers and error reporting.
type windowsTargetUnsupported struct{ error }

func (e windowsTargetUnsupported) Unwrap() error { return e.error }

func IsWindowsTargetUnsupported(err error) bool {
	var unsupported windowsTargetUnsupported
	return errors.As(err, &unsupported)
}

// windowsPlacement reads where a session runs and where an operation would
// send it: the session, whether its recorded placement is Windows (and whether
// the record says), whether the destination is, and the configured destination
// template (nil when none is named or configured).
func (c *Controller) windowsPlacement(sessionID string, destination *string) (session *core.SessionRecord, sourceWindows, sourceKnown, destinationWindows bool, target core.TargetTemplate) {
	session = c.State.Sessions.GetShared(sessionID)
	if session != nil {
		if session.TargetRuntime != nil {
			sourceWindows, sourceKnown = session.TargetRuntime.HostOS().IsWindows(), true
		} else if session.Target != nil {
			if backend, err := targets.BackendLocator(session.Target, session, &c.Config); err == nil {
				sourceWindows, sourceKnown = backend.HostOS().IsWindows(), true
			}
		}
	}
	destinationWindows = sourceWindows
	if destination != nil && *destination != "" {
		if selected, ok := c.Config.Targets[*destination]; ok {
			target = selected
			destinationWindows = selected.HostOS().IsWindows()
		}
	}
	return session, sourceWindows, sourceKnown, destinationWindows, target
}

// EnsureWindowsMoveInPlace refuses a Move that involves a Windows target
// unless preparation resolved it in place. Only a Move that keeps the
// session's environment (a profile, model or harness switch on the same
// machine) is supported there; a Move between targets is not (#1795). The
// in-place decision is MoveInPlaceForRecord's; this does not repeat it.
func (c *Controller) EnsureWindowsMoveInPlace(sessionID string, destination *string, inPlace bool) error {
	_, sourceWindows, _, destinationWindows, _ := c.windowsPlacement(sessionID, destination)
	if !inPlace && (sourceWindows || destinationWindows) {
		return windowsTargetUnsupported{core.RefusalPreconditionf("Moving a session to another target is not yet supported when a Windows host is involved (#1795). Choose a profile on the session's own target instead.")}
	}
	return nil
}

// EnsureSupportedOnWindowsTarget decides whether an operation is supported on
// the recorded placement and requested destination before target work. A Move
// is checked again by EnsureWindowsMoveInPlace once preparation knows whether
// it keeps the session's environment; this refuses only what no Move supports.
func (c *Controller) EnsureSupportedOnWindowsTarget(sessionID string, destination *string, operation string) error {
	session, sourceWindows, sourceKnown, destinationWindows, target := c.windowsPlacement(sessionID, destination)
	if operation == "resume" && (sourceKnown && sourceWindows != destinationWindows || !sourceKnown && destinationWindows) {
		return windowsTargetUnsupported{core.RefusalPreconditionf("Resuming between Windows and another operating system is not supported because checkout and harness state compatibility has not been proven (#1957). Resume on the original target instead.").Final()}
	}
	if sourceWindows && c.State.Subagents.ContainsKey(sessionID) {
		if owns, known := c.State.OwnsEnvironment(sessionID); known && owns {
			return windowsTargetUnsupported{core.RefusalPreconditionf("Orchestrators with their own placement are not yet supported on Windows targets (#1791)")}
		}
	}
	if operation == "resume" && sourceWindows && session != nil && target != nil {
		same := destination != nil && *destination == session.TargetTemplateID
		connectionChanged := false
		if session.TargetRuntime != nil {
			switch connection := session.TargetRuntime.Connection.(type) {
			case core.TargetConnectionSsh:
				if ssh := target.SSHConnection(); ssh != nil {
					same = core.SameSshConnection(connection.SSH, *ssh)
					connectionChanged = !same
				} else {
					same = false
				}
			case core.TargetConnectionLocal:
				_, same = target.(core.TargetTemplateLocalBare)
			default:
				same = false
			}
		}
		if connectionChanged {
			return windowsTargetUnsupported{core.RefusalPreconditionf("The target's connection settings changed since the session was suspended; restore them to resume, or destroy the session")}
		}
		if !same {
			return windowsTargetUnsupported{core.RefusalPreconditionf("Resuming a Windows session on another target is not yet supported; resume on its original target")}
		}
	}
	return nil
}

// Startup-only traversal for legacy metadata and configuration diagnostics.
// Ordinary readers consume the writer's committed snapshot directly.
func (c *Controller) PreparePersistedSessions() error {
	// Missing session dependencies must not lock users out of the tools
	// needed to repair them. Operations validate the session they act on.
	if err := c.State.Validate(); err != nil {
		return err
	}
	for _, session := range c.State.Sessions.All() {
		if issue, ok := c.State.ConfigurationIssue(session, &c.Config); ok {
			slog.Warn("session configuration issue", "session_id", session.ID, "detail", issue)
		}
	}
	if err := c.backfillTargetRuntime(); err != nil {
		return err
	}
	return c.backfillMachineIDs()
}

func (c *Controller) Reload() error {
	// Capture legacy settings from the previous config before a manual
	// edit removes them. Only fill missing metadata, never overwrite it.
	if err := c.backfillTargetRuntime(); err != nil {
		return err
	}
	if err := c.backfillMachineIDs(); err != nil {
		return err
	}
	loaded, err := ControllerLoad()
	if err != nil {
		return err
	}
	*c = loaded
	return nil
}

func (c *Controller) backfillTargetRuntime() error {
	missing := []string{}
	for _, session := range c.State.Sessions.All() {
		if session.TargetRuntime == nil {
			missing = append(missing, session.ID)
		}
	}
	for _, id := range missing {
		session := c.State.Sessions.GetMut(id)
		recordedTarget := session.Target
		var recordedRuntime *core.TargetRuntimeSettings
		if recordedTarget == nil {
			// A stopped raw session clears its live locator but keeps its
			// environment placement, which recorded the host it ran on.
			environment, err := store.SessionEnvironment(session.ID)
			if err != nil {
				// Without the record, today's template may name another host,
				// so nothing is saved; the next start tries again.
				slog.Warn("saved environment is unreadable, so target access is not backfilled", "session_id", session.ID, "error", err.Error())
				continue
			}
			if environment != nil {
				if environment.Placement.Runtime != nil {
					copied := *environment.Placement.Runtime
					recordedRuntime = &copied
				}
				if recordedTarget == nil {
					recordedTarget = environment.Placement.Target
				}
			}
		}
		var runtime *core.TargetRuntimeSettings
		if recordedRuntime != nil {
			runtime = recordedRuntime
		} else {
			var err error
			runtime, err = c.backfillRuntimeForRecordedTarget(session, recordedTarget)
			if err != nil {
				slog.Warn("target access needs configuration repair", "session_id", session.ID, "error", err.Error())
				continue
			}
		}
		owned := *runtime
		backfilled, err := store.BackfillTargetRuntime(session.ID, session.TargetTemplateID, &owned)
		if err != nil {
			return err
		}
		session.TargetRuntime = backfilled
	}
	return nil
}

// backfillRuntimeForRecordedTarget fills a missing runtime without trusting a
// repointed target template when the recorded placement still identifies the
// host it ran on.
func (c *Controller) backfillRuntimeForRecordedTarget(session *core.SessionRecord, recordedTarget core.TargetLocator) (*core.TargetRuntimeSettings, error) {
	runtime, err := core.TargetRuntimeSettingsFor(
		session.ID, session.TargetTemplateID, session.MachineID, recordedTarget, nil, &c.Config)
	if err == nil || recordedTarget == nil {
		return runtime, err
	}
	switch locator := recordedTarget.(type) {
	case core.TargetLocatorLocalBare:
		synthesized := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalBare{})
		return &synthesized, nil
	case core.TargetLocatorSshBare:
		if synthesized := c.backfillSSHBareRuntime(locator.Host); synthesized != nil {
			return synthesized, nil
		}
	case core.TargetLocatorSshHostBare:
		if synthesized := c.backfillSSHBareRuntime(locator.Host); synthesized != nil {
			return synthesized, nil
		}
	default:
	}
	return nil, err
}

func (c *Controller) backfillSSHBareRuntime(host string) *core.TargetRuntimeSettings {
	for _, id := range sortedKeys(c.Config.Targets) {
		template, ok := c.Config.Targets[id].(core.TargetTemplateSshBare)
		if !ok || template.SSH.Host != host {
			continue
		}
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		return &runtime
	}
	for _, id := range sortedKeys(c.Config.Machines) {
		machine, ok := c.Config.Machines[id].(core.MachineSsh)
		if !ok || machine.SSH.Host != host {
			continue
		}
		template := core.TargetTemplateSshBare{
			SSH:             machine.SSH,
			Permissions:     core.PermissionModeGuardian,
			WorkspacePrefix: machine.WorkspacePrefix,
		}
		runtime := core.TargetRuntimeSettingsFromTemplate(template)
		return &runtime
	}
	return nil
}

// Fill the machine on placements that have none: local placements by
// kind, SSH placements from the machine their target template names,
// when that machine is where the placement recorded itself to be. A
// placement whose template was removed or repointed, and every legacy
// EC2 placement, keeps no machine; migrate maps those by hand.
func (c *Controller) backfillMachineIDs() error {
	templates := map[string]store.TemplateMachine{}
	for _, id := range sortedKeys(c.Config.Targets) {
		machineID, ok := c.Config.TemplateMachineID(id)
		if !ok {
			continue
		}
		machine, ok := c.Config.Machines[machineID]
		if !ok || machineID.IsLocal() {
			continue
		}
		templates[id] = store.TemplateMachine{MachineID: machineID, Machine: machine}
	}
	filled, err := store.BackfillMachineIDs(templates)
	if err != nil {
		return err
	}
	for _, sessionID := range sortedKeys(filled) {
		if session := c.State.Sessions.GetMut(sessionID); session != nil && session.MachineID == nil {
			machineID := filled[sessionID]
			session.MachineID = &machineID
		}
	}
	return nil
}

func (c *Controller) persistSessionState(sessionID string) error {
	if session := c.State.Sessions.GetShared(sessionID); session != nil {
		return store.SaveLifecycleSession(session)
	}
	return store.DeleteSession(sessionID)
}

func (c *Controller) persistSessionTransitionOrRestore(sessionID string, previous *core.SessionRecord, contextArg string) error {
	return persistSessionRecordTransitionOrRestore(&c.State, sessionID, previous, contextArg, store.SaveLifecycleSession)
}

func (c *Controller) restorePriorSessionAfterPersistenceFailure(sessionID string, previous *core.SessionRecord, primary error) error {
	return restoreSessionAfterPersistenceFailure(&c.State, sessionID, previous, primary, store.SaveLifecycleSession)
}

// Resolve an entered path on its owning host. Call only from background work.
func (c *Controller) ResolveInputPath(targetID string, path string, executor core.CommandExecutor) (string, error) {
	target, err := c.Config.ConfiguredTarget(targetID)
	if err != nil {
		return "", err
	}
	return buildcache.ResolveTargetInputPath(target, path, executor)
}

// Verify a mount source on the host where Mjolnir will consume it, and report
// why copy-on-write would become read-only, if there is one.
//
// A failed capability probe leaves the editor without a downgrade reason.
func (c *Controller) ValidateMountSource(targetID string, source string, executor core.CommandExecutor) (string, bool, error) {
	target, err := c.Config.ConfiguredTarget(targetID)
	if err != nil {
		return "", false, err
	}
	var exists bool
	switch target := target.(type) {
	case core.TargetTemplateLocalPodman, core.TargetTemplateLocalDocker, core.TargetTemplateAppleContainer, core.TargetTemplateAwsEc2:
		info, err := os.Stat(source)
		switch {
		case err == nil:
			exists = info.IsDir()
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
			exists = false
		default:
			return "", false, fmt.Errorf("inspect resource source %s: %w", source, err)
		}
	case core.TargetTemplateSshPodman, core.TargetTemplateSshDocker, core.TargetTemplateSshAppleContainer:
		connection := templateSSH(target)
		ssh := core.SshTargetFromSshConnection(&connection)
		var err error
		exists, err = core.SSHDirectoryExists(&ssh, source, executor)
		if err != nil {
			return "", false, err
		}
	case core.TargetTemplateSshNitro:
		// Provisioning starts a sandbox without its attached directories and
		// says so (dropNitroHostDirectories), so none has to exist.
		return "", false, nil
	case core.TargetTemplateLocalBare, core.TargetTemplateSshBare:
		return "", false, core.RefusalUnusablef("resource attachments are unsupported for bare targets")
	}
	if !exists {
		return "", false, core.RefusalUnusablef("source path %s does not exist or is not a directory", source)
	}
	reason, found := c.forcedReadOnlyReason(target, source, executor)
	return reason, found, nil
}

// Why the runtime cannot overlay this source.
func (c *Controller) forcedReadOnlyReason(target core.TargetTemplate, source string, executor core.CommandExecutor) (string, bool) {
	if target.Container() == nil {
		return "", false
	}
	backend, err := backendTarget(target, nil, containerOverrides{})
	if err != nil {
		return "", false
	}
	reasons, err := targets.OverlayReadOnlyReasons(&backend, []string{source}, executor)
	if err != nil {
		slog.Debug("could not determine overlay support for a mount source", "source", source, "error", err.Error())
		return "", false
	}
	if len(reasons) == 0 || reasons[len(reasons)-1] == nil {
		return "", false
	}
	return reasons[len(reasons)-1].English(), true
}

func (c *Controller) RegisterSessionWithResources(profileID string, bundleID string, targetID string, title string, options SessionLaunchOptions) (string, error) {
	registration, err := c.RegisterSessionReportingReview(profileID, bundleID, targetID, title, options)
	if err != nil {
		return "", err
	}
	return registration.ID, nil
}

// Register a session and report what registration decided about its
// review, so the caller tells the person instead of guessing from the
// stored record.
func (c *Controller) RegisterSessionReportingReview(profileID string, bundleID string, targetID string, title string, options SessionLaunchOptions) (SessionRegistration, error) {
	return c.registerSessionWithExecutor(profileID, bundleID, targetID, title, options, projectCatalogExecutor())
}

func (c *Controller) registerSessionWithExecutor(profileID string, bundleID string, targetID string, title string, options SessionLaunchOptions, executor core.CommandExecutor) (SessionRegistration, error) {
	prepared, err := c.PrepareSessionRegistration(profileID, bundleID, targetID, title, options, executor)
	if err != nil {
		return SessionRegistration{}, err
	}
	return c.RegisterPreparedSession(prepared, options.ResourceAllocation, options.MachineFingerprint)
}

// PreparedSessionRegistration holds the results of read-only preparation.
// No process or capacity reservation survives in it.
type PreparedSessionRegistration struct {
	admission          launchAdmission
	record             core.SessionRecord
	registerProject    store.RegisterProject
	reviewNotice       *l10n.Message
	credentialsRemoved bool
}

// PrepareSessionRegistration validates the launch and reads its checkout
// before the daemon reserves capacity or admits the session write.
func (c *Controller) PrepareSessionRegistration(profileID, bundleID, targetID, title string, options SessionLaunchOptions, executor core.CommandExecutor) (*PreparedSessionRegistration, error) {
	oracleChoice := options.OracleChoice
	launchBase := (*string)(nil)
	if options.Base != nil {
		base := strings.TrimSpace(*options.Base)
		if base == "" {
			return nil, core.RefusalUnusablef("`base` must not be empty; name a branch, tag or commit, or omit `base`")
		}
		launchBase = &base
	}
	var sessionTitleOverride *string
	if options.SessionTitleOverride != nil {
		normalized, ok := core.NormalizeSessionTitle(*options.SessionTitleOverride)
		if !ok {
			return nil, core.RefusalUnusablef("the session name cannot be empty; give it a name, or leave it unset")
		}
		sessionTitleOverride = &normalized
	}
	profile, err := c.Config.NamedProfile(profileID)
	if err != nil {
		return nil, err
	}
	template, err := c.Config.EnsureTargetEnabled(targetID)
	if err != nil {
		return nil, err
	}
	_ = template.IsYolo()
	// A raw project starts at `branch` or `base` only in a managed worktree.
	// A container checks them out in its own workspace whatever
	// `create_managed_worktree` says.
	noManagedWorktree := options.CreateManagedWorktree != nil && !*options.CreateManagedWorktree
	if noManagedWorktree && core.IsBareProjectTarget(template) {
		if launchBase != nil {
			return nil, core.RefusalUnusablef("`base` chooses where the session's managed worktree starts, so it cannot be combined with `create_managed_worktree: false`. Omit `base`, or omit `create_managed_worktree`.")
		}
		// With `at`, `branch` names the branch created there, and `at`
		// refuses the pair itself.
		if options.Branch != nil && options.At == nil {
			return nil, core.RefusalUnusablef("`branch` names the branch the session's managed worktree checks out, so it cannot be combined with `create_managed_worktree: false`. Omit `branch`, or omit `create_managed_worktree`.")
		}
	}
	if options.CreateManagedWorktree != nil && *options.CreateManagedWorktree && !core.IsBareProjectTarget(template) {
		return nil, core.RefusalUnusablef("managed worktree creation requires a bare Git project")
	}
	if options.ManagedWorktreeWhenAvailable {
		if options.CreateManagedWorktree != nil {
			return nil, core.RefusalUnusablef("`managed_worktree_when_available` decides the managed worktree itself, so it cannot be combined with `create_managed_worktree`. Omit `create_managed_worktree`.")
		}
		if !core.IsBareProjectTarget(template) {
			return nil, core.RefusalUnusablef("managed worktree creation requires a bare Git project")
		}
	}
	// Before any session record: a harness with no launch on this host
	// would otherwise fail only when the worker starts.
	if err := profile.CheckRiverPlacement(targetID, template.Container() != nil); err != nil {
		return nil, core.RefusalUnusablef("River Pilot profile %s: %s", profileID, err)
	}
	if refusal, refused := core.TemplateLaunchRefusal(profile.Kind, template); refused {
		return nil, core.RefusalUnusableMsg(refusal)
	}
	if !core.ManagedCloneSupported(template) && (options.Branch != nil || launchBase != nil) {
		return nil, core.RefusalUnusablef(
			"a Windows host reached over SSH cannot have a managed clone yet (#1791), so `branch` and `base` cannot choose its starting revision")
	}
	if options.At != nil {
		if noManagedWorktree {
			return nil, core.RefusalUnusablef("`at` checks out its commit in an isolated workspace, so it cannot be combined with `create_managed_worktree: false`. Omit `create_managed_worktree`.")
		}
		if core.IsBareProjectTarget(template) {
			managed := true
			options.CreateManagedWorktree = &managed
		}
	}
	if options.CreateManagedWorktree != nil && *options.CreateManagedWorktree {
		if err := RequireManagedCloneTarget(template); err != nil {
			return nil, err
		}
	}
	var bundle *core.ProjectBundle
	if options.ProjectDirectory == nil {
		if configured, ok := c.Config.Bundles[bundleID]; ok {
			bundle = &configured
		}
	}
	admission := launchAdmission{
		prepared: &c.Config, options: &options,
		profileID: profileID, targetID: targetID, bundleID: bundleID, bundle: bundle,
		withhold: c.Config.Github.WithholdsCredentials(options.NoGithubCredentials),
	}
	if (options.ProjectDirectory != nil) != core.IsBareProjectTarget(template) {
		return nil, core.RefusalUnusablef("`project_directory` is required exactly for bare targets")
	}
	if _, ok := core.MountHistoryHost(template); len(options.AdditionalMounts) != 0 && !ok {
		return nil, core.RefusalUnusablef("attached directories are unsupported for bare targets")
	}
	if options.ProjectDirectory != nil && options.ResolveProjectDirectory {
		resolved, err := c.ResolveProjectDirectory(targetID, *options.ProjectDirectory, executor)
		if err != nil {
			return nil, err
		}
		options.ProjectDirectory = &resolved
	}
	if options.ProjectDirectory == nil && bundle == nil {
		return nil, core.RefusalUnusablef("unknown bundle %s", core.RustDebugString(bundleID))
	}
	attached := core.AttachesDirectories(template, len(options.AdditionalMounts) != 0)
	if words, refused := core.WorkspaceLaunchRefusal(profile.Kind, bundle, attached); refused {
		return nil, core.RefusalUnusableMsg(words)
	}
	var plainDirectory core.PlainDirectoryReason
	primaryCheckout := false
	var registerProject store.RegisterProject
	var project *core.ProjectBundleSnapshot
	var credentialsRemoved bool
	if bundle != nil {
		snapshot, removed, err := mjimport.LaunchSnapshot(bundle, executor)
		credentialsRemoved = removed
		if err != nil {
			return nil, err
		}
		project = &snapshot
	} else if options.ProjectDirectory != nil {
		// A bare local session may run in any directory, including one
		// without a committed Git checkout; such a project is identified
		// by its path.
		// A remote bare session must still be a repository, and its
		// validation has already refused anything else.
		directory := *options.ProjectDirectory
		preparedDirectory, err := PrepareDirectoryProject(template, directory, executor)
		if err != nil {
			return nil, err
		}
		plainDirectory = preparedDirectory.Plain
		if options.ManagedWorktreeWhenAvailable {
			// Decided from the reading that also records the project, so on
			// a target that supports managed clones the session is plain
			// exactly when it has no worktree.
			managed := options.At != nil || (plainDirectory == "" && core.ManagedCloneSupported(template))
			options.CreateManagedWorktree = &managed
		}
		// Refuse before the session exists, rather than fail at launch.
		if plainDirectory != "" {
			if err := plainDirectoryCheckoutRefusal(options.CreateManagedWorktree, options.Branch, launchBase, false, plainDirectory); err != nil {
				return nil, err
			}
		}
		primaryCheckout = preparedDirectory.PrimaryCheckout
		project = preparedDirectory.Project
		registerProject = preparedDirectory.Register
	}
	// The choice is stored as requested. The automatic rules apply at
	// every launch; this reports what they do to this one.
	managedClone := wantsManagedClone(options.CreateManagedWorktree, options.Branch, launchBase, primaryCheckout) &&
		core.ManagedCloneSupported(template)
	var reviewNotice *l10n.Message
	if notice, ok := directCheckoutNotice(template, managedClone); ok {
		// The one notice a Windows session gets; it also says there is no review gate.
		reviewNotice = &notice
	} else if off, ok := core.AutomaticReviewOffFor(&c.Config.Review, options.Review, plainDirectory != ""); ok {
		notice := off.Notice(plainDirectory)
		reviewNotice = &notice
	}
	if err := core.ValidateAdditionalMounts(options.AdditionalMounts); err != nil {
		return nil, err
	}
	id, err := core.NewSessionID()
	if err != nil {
		return nil, err
	}
	var subagents core.SubagentPolicy
	if options.Subagents != nil {
		subagents = *options.Subagents
	} else {
		subagents = core.SubagentPolicyDefaultFor(profile.Kind)
	}
	containerWorkspace, err := core.NewContainerWorkspace(id)
	if err != nil {
		return nil, err
	}
	targetRuntime := core.TargetRuntimeSettingsFromTemplateWithGuardian(template, c.Config.Guardian)
	var draftInput string
	if options.InitialPrompt != nil {
		draftInput = *options.InitialPrompt
	}
	var review core.SessionReview = options.Review
	var storedReview *core.SessionReview
	if review != nil {
		storedReview = &review
	}
	record := core.SessionRecord{
		PublishedMirrorAtMs:       nil,
		LifecycleGenerationPinned: false,
		OracleChoice:              oracleChoice,
		NotificationsIgnored:      options.NotificationsIgnored,
		WorkCompleteIgnored:       options.WorkCompleteIgnored,
		Project:                   project,
		TargetRuntime:             &targetRuntime,
		// The machine is recorded with the placement, which does not exist
		// yet; provisioning fills it in when it creates the target.
		MachineID:             nil,
		BuildCache:            nil,
		CreateManagedWorktree: options.CreateManagedWorktree,
		LaunchBase:            launchBase,
		Publication:           nil,
		Subagents:             &subagents,
		Archived:              false,
		// Recorded for every new session, container-backed or not, so a
		// later move into a container already knows the path its checkout
		// will occupy. Only sessions that predate per-session container
		// workspaces leave it unset.
		ContainerWorkspace:   &containerWorkspace,
		ID:                   id,
		WorkspaceID:          options.WorkspaceID,
		Title:                title,
		HarnessKind:          profile.Kind,
		LastProfile:          profileID,
		StagedAwsProfile:     nil,
		BundleID:             bundleID,
		ProjectDirectory:     options.ProjectDirectory,
		ManagedWorktree:      nil,
		Review:               storedReview,
		NoProjectMemory:      options.NoProjectMemory,
		NoGithubEvents:       options.NoGithubEvents,
		NoGithubCredentials:  admission.withhold,
		TargetTemplateID:     targetID,
		AdditionalMounts:     slices.Clone(options.AdditionalMounts),
		State:                core.SessionStateProvisioning,
		Target:               nil,
		NativeSessionID:      nil,
		ACPSessionTitle:      nil,
		SessionTitleOverride: sessionTitleOverride,
		DraftInput:           draftInput,
		LastError:            nil,
		DismissedFailure:     nil,
		LastCheckpointError:  nil,
		Checkpoint:           nil,
	}
	if err := applyLaunchSelection(&record, options); err != nil {
		return nil, err
	}
	return &PreparedSessionRegistration{
		admission: admission, record: record, registerProject: registerProject,
		reviewNotice: reviewNotice, credentialsRemoved: credentialsRemoved,
	}, nil
}

// PreparedDirectoryProject keeps the launch snapshot and catalog write tied to
// the same reading of the target's checkout.
type PreparedDirectoryProject struct {
	Directory       string
	Project         *core.ProjectBundleSnapshot
	Plain           core.PlainDirectoryReason
	PrimaryCheckout bool
	Register        store.RegisterProject
}

func PrepareDirectoryProject(template core.TargetTemplate, directory string, executor core.CommandExecutor) (*PreparedDirectoryProject, error) {
	validate := func(path string) error { return core.ValidateBareProjectPath(template.HostOS(), path) }
	if _, local := template.(core.TargetTemplateLocalBare); local {
		validate = core.ValidateLocalBareProjectPath
	}
	if err := validate(directory); err != nil {
		return nil, err
	}
	host, resolved, err := mjimport.ResolveDirectory(template, directory, executor)
	if err != nil {
		return nil, err
	}
	project := mjimport.DirectorySnapshot(&resolved)
	location := mjimport.DirectoryLocation(host, directory, resolved)
	return &PreparedDirectoryProject{
		Directory:       directory,
		Project:         &project,
		Plain:           resolved.Plain,
		PrimaryCheckout: !resolved.IsPlain() && core.HostPathEqual(resolved.CheckoutRoot, resolved.RepositoryRoot),
		Register: func(tx *store.Transaction, session *core.SessionRecord) error {
			id, err := tx.StoreDirectoryProject(&project)
			if err != nil {
				return err
			}
			session.BundleID = id
			return tx.StoreProjectLocation(&location)
		},
	}, nil
}

// Both standalone sessions and orchestrators select from the accepted
// project. With a pin, the exact checkout owns the new branch. Otherwise
// the clone selects an existing branch.
func applyLaunchSelection(record *core.SessionRecord, options SessionLaunchOptions) error {
	branch := (*string)(nil)
	if options.Branch != nil {
		trimmed := strings.TrimSpace(*options.Branch)
		if trimmed == "" {
			return core.RefusalUnusablef("`branch` must not be empty; name a branch, or omit `branch`")
		}
		branch = &trimmed
	}
	if options.At != nil {
		if record.Project == nil {
			return errors.New("exact checkout requires a recorded project")
		}
		exact := core.ExactCheckout{
			RepositoryID:   record.Project.Bundle.PrimaryRepo,
			Commit:         strings.TrimSpace(*options.At),
			Branch:         branch,
			NoLaterHistory: options.NoLaterHistory,
		}
		if err := exact.Validate(); err != nil {
			return err
		}
		exact.Commit = asciiLower(exact.Commit)
		record.Checkout = &exact
	} else {
		if options.NoLaterHistory {
			return core.RefusalUnusablef("`no_later_history` requires `at`: it limits the history of that checkout")
		}
		record.LaunchBranch = branch
	}
	if options.NoLaterHistory {
		// The other repositories would start with their whole history.
		if len(record.Project.Bundle.Repositories) != 1 {
			return core.RefusalUnusablef("`no_later_history` requires a single-repository bundle: the other repositories would start with their whole history")
		}
		if record.LaunchBase != nil {
			if !core.IsObjectID(*record.LaunchBase) {
				return core.RefusalUnusablef("with `no_later_history`, `base` must be a full commit object ID; the workspace has no remote branches or tags to name it by")
			}
			lowered := asciiLower(*record.LaunchBase)
			record.LaunchBase = &lowered
		}
	}
	return nil
}

// RegisterPreparedSession applies the admitted placement and rechecks the
// prepared configuration under the config lock before saving.
func (c *Controller) RegisterPreparedSession(p *PreparedSessionRegistration, allocation core.SessionResourceAllocation, fingerprint string) (SessionRegistration, error) {
	options := p.admission.options
	providerKey := options.ProviderKey
	template := p.admission.prepared.Targets[p.admission.targetID]
	if err := targets.ValidateResourceAllocation(core.ResourceAllocationKindFrom(template), allocation); err != nil {
		return SessionRegistration{}, err
	}
	var selectedContainerSize *store.HostContainerSizeChoice
	if host, size, ok := selectedHostContainerSize(template, allocation); ok && options.RememberContainerSize {
		selectedContainerSize = &store.HostContainerSizeChoice{Host: host, Size: size}
	}
	record := p.record
	id := record.ID
	record.ResourceAllocation = allocation
	record.TargetRuntime.MachineFingerprint = fingerprint
	record.CreatedAt = now()
	record.UpdatedAt = record.CreatedAt
	// Creation authors the whole record, so it writes the whole row. The
	// record reaches memory only once it is durable: a session this process
	// alone knows about is one the database can never resume or clean up.
	var preferenceKey *string
	if options.RememberLaunchChoices {
		preferenceKey = providerKey
	}
	startup, err := encodeStartupDeliveries(record.ID, nil, options.InitialStartup)
	if err != nil {
		return SessionRegistration{}, err
	}
	var saved store.SavedLaunchPreferences
	save := func(register store.RegisterProject) (bool, error) {
		var err error
		saved, err = store.SaveNewSessionWithPreferences(&record, selectedContainerSize, store.NewSessionPreferences{
			RegisterProject:       register,
			Startup:               startup,
			RememberLaunchChoices: options.RememberLaunchChoices,
			RememberContainerSize: options.RememberContainerSize,
			SubagentPolicy:        options.SubagentPreference,
			PreferenceKey:         preferenceKey,
		})
		return err == nil, err
	}
	projectNoticeWords, err := p.admission.commit(id, p.registerProject, save)
	if err != nil {
		return SessionRegistration{}, err
	}
	policy := *record.Subagents
	if providerKey != nil && options.RememberLaunchChoices {
		key := *providerKey
		if saved.SubagentPolicy {
			if c.State.LastSubagentPolicies == nil {
				c.State.LastSubagentPolicies = map[string]core.SubagentPolicy{}
			}
			c.State.LastSubagentPolicies[key] = policy
		}

	}
	c.State.EnvironmentOwners.Insert(id, id)
	c.State.Sessions.Insert(id, record)
	if selectedContainerSize != nil {
		c.State.RememberContainerSize(selectedContainerSize.Host, selectedContainerSize.Size)
	}
	if mountHost, ok := core.MountHistoryHost(template); ok {
		// Mount history only seeds the attach dialog's suggestions. The
		// session row is already committed, so a failed suggestion write is
		// reported rather than turned into a failed registration.
		if err := store.RememberMountSources(mountHost, options.AdditionalMounts); err != nil {
			slog.Warn("could not remember the attached resource directories for later suggestions", "session_id", id, "error", err.Error())
		} else {
			c.State.RememberMountSources(mountHost, options.AdditionalMounts)
		}
	}
	return SessionRegistration{
		GitURLCredentialsRemoved: p.credentialsRemoved,
		ID:                       id,
		ReviewNotice:             p.reviewNotice,
		ProjectNoticeWords:       projectNoticeWords,
	}, nil
}

// recordLaunch checks a previously saved project under the same lock as
// RemoveBundle, then records its catalog row and session together.
func recordLaunch(bundle core.ProjectBundle, record *core.SessionRecord, save func(store.RegisterProject) (bool, error)) error {
	fresh, guard, err := core.ConfigLoadLocked()
	if err != nil {
		return err
	}
	defer guard.Close() //nolint:errcheck // Closing releases the file lock.
	if err := checkSavedBundle(&fresh, record.BundleID, bundle); err != nil {
		return err
	}
	_, err = save(registerSavedProject)
	return err
}

func registerSavedProject(tx *store.Transaction, session *core.SessionRecord) error {
	canonical, err := tx.StoreCatalogProject(session.BundleID, session.Project, true)
	session.BundleID = canonical
	return err
}

func checkSavedBundle(fresh *core.Config, bundleID string, bundle core.ProjectBundle) error {
	current, ok := fresh.Bundles[bundleID]
	if !ok {
		return core.RefusalPreconditionf(
			"Project %s was removed while the session was starting, so no session was created.", core.RustDebugString(bundleID))
	}
	if !current.SameRepositoryDefinition(bundle) {
		return core.RefusalPreconditionf(
			"Project %s changed while the session was starting, so no session was created. Start the session again.", core.RustDebugString(bundleID))
	}
	return nil
}

// asciiLower is `make_ascii_lowercase`: only A to Z change.
func asciiLower(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, text)
}

func (c *Controller) RenameSession(sessionID string, title string) (string, error) {
	title, ok := core.NormalizeSessionTitle(title)
	if !ok {
		return "", errors.New("session name cannot be empty")
	}
	if !c.State.Sessions.ContainsKey(sessionID) {
		return "", fmt.Errorf("unknown session %s", sessionID)
	}
	updatedAt := now()
	if err := store.SetSessionTitleOverride(sessionID, title, updatedAt); err != nil {
		return "", err
	}
	record := c.State.Sessions.GetMut(sessionID)
	override := title
	record.SessionTitleOverride = &override
	record.UpdatedAt = updatedAt
	return title, nil
}

// Change only whether the session raises notifications. Archiving-style
// display preference: the durable write and the in-memory record move
// together, and nothing else about the session is rewritten.
func (c *Controller) SetSessionNotificationsIgnored(sessionID string, change core.NotificationIgnoreChange) error {
	if !c.State.Sessions.ContainsKey(sessionID) {
		return fmt.Errorf("unknown session %s", sessionID)
	}
	if err := store.SetSessionNotificationsIgnored(sessionID, change); err != nil {
		return err
	}
	session := c.State.Sessions.GetMut(sessionID)
	if change.WorkCompleteOnly {
		session.WorkCompleteIgnored = change.Ignored
	} else {
		session.NotificationsIgnored = change.Ignored
	}
	return nil
}

// Move a session, and the sub-agents under it, to another workspace.
// Returns how many sessions moved.
func (c *Controller) SetSessionWorkspace(sessionID string, workspaceID string) (int, error) {
	if !c.State.Sessions.ContainsKey(sessionID) {
		return 0, fmt.Errorf("unknown session %s", sessionID)
	}
	ids := []string{sessionID}
	for _, child := range c.State.Subagents.All() {
		if child.ParentSessionID == sessionID {
			ids = append(ids, child.ChildSessionID)
		}
	}
	if err := store.SetSessionsWorkspace(ids, workspaceID); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if record := c.State.Sessions.GetMut(id); record != nil {
			record.WorkspaceID = workspaceID
		}
	}
	return len(ids), nil
}

func (c *Controller) RenameProfileID(oldID string, newID string) error {
	if err := core.ValidateID("profile", newID); err != nil {
		return err
	}
	if oldID == newID {
		if _, ok := c.Config.Profiles[oldID]; !ok {
			return fmt.Errorf("unknown profile %s", core.RustDebugString(oldID))
		}
		return nil
	}
	// Serialize config replacement and row migration with dependent installs.
	_, configOwner, err := core.ConfigLoadLocked()
	if err != nil {
		return err
	}
	defer configOwner.Close() //nolint:errcheck // config lock: closing releases the lock; nothing is written
	journal := configRenameJournal{Kind: configRenameKindProfile, OldID: oldID, NewID: newID}
	if err := writeConfigRenameJournal(&journal); err != nil {
		return err
	}
	config, _, err := core.ConfigUpdateLocked(configOwner, func(config *core.Config) (struct{}, error) {
		if _, ok := config.Profiles[oldID]; !ok {
			return struct{}{}, fmt.Errorf("unknown profile %s", core.RustDebugString(oldID))
		}
		if _, ok := config.Profiles[newID]; ok {
			return struct{}{}, fmt.Errorf("profile %s already exists", core.RustDebugString(newID))
		}
		profile := config.Profiles[oldID]
		delete(config.Profiles, oldID)
		config.Profiles[newID] = profile
		return struct{}{}, nil
	})
	if err != nil {
		if removeErr := removeConfigRenameJournal(); removeErr != nil {
			return fmt.Errorf("remove profile rename journal after config save failed: %w", removeErr)
		}
		return fmt.Errorf("save renamed profile configuration: %w", err)
	}
	c.Config = config
	if err := core.ReachTestHook("config_replacement_before_reference_migration"); err != nil {
		return err
	}
	if _, err := store.RenameProfileReferences(oldID, newID); err != nil {
		restored, _, restoreErr := core.ConfigUpdateLocked(configOwner, func(config *core.Config) (struct{}, error) {
			profile, ok := config.Profiles[newID]
			if !ok {
				return struct{}{}, fmt.Errorf("renamed profile %s is missing", core.RustDebugString(newID))
			}
			delete(config.Profiles, newID)
			if _, ok := config.Profiles[oldID]; ok {
				return struct{}{}, fmt.Errorf("cannot restore profile rename: both %s and %s exist", core.RustDebugString(oldID), core.RustDebugString(newID))
			}
			config.Profiles[oldID] = profile
			return struct{}{}, nil
		})
		if restoreErr != nil {
			return fmt.Errorf("rename profile references; additionally failed to restore config: %v: %w", restoreErr, err)
		}
		c.Config = restored
		if removeErr := removeConfigRenameJournal(); removeErr != nil {
			return fmt.Errorf("rename profile references; additionally failed to remove rename journal: %v: %w", removeErr, err)
		}
		return fmt.Errorf("rename profile references: %w", err)
	}
	affected := []string{}
	for _, session := range c.State.Sessions.All() {
		if session.LastProfile == oldID {
			affected = append(affected, session.ID)
		}
	}
	for _, id := range affected {
		c.State.Sessions.GetMut(id).LastProfile = newID
	}

	if policy, ok := c.State.LastSubagentPolicies[oldID]; ok {
		delete(c.State.LastSubagentPolicies, oldID)
		c.State.LastSubagentPolicies[newID] = policy
	}
	return removeConfigRenameJournal()
}

func (c *Controller) RenameTargetID(oldID string, newID string) error {
	if err := core.ValidateID("target template", newID); err != nil {
		return err
	}
	if oldID == newID {
		if _, ok := c.Config.Targets[oldID]; !ok {
			return fmt.Errorf("unknown target %s", core.RustDebugString(oldID))
		}
		return nil
	}
	_, configOwner, err := core.ConfigLoadLocked()
	if err != nil {
		return err
	}
	defer configOwner.Close() //nolint:errcheck // config lock: closing releases the lock; nothing is written
	journal := configRenameJournal{Kind: configRenameKindTarget, OldID: oldID, NewID: newID}
	if err := writeConfigRenameJournal(&journal); err != nil {
		return err
	}
	config, _, err := core.ConfigUpdateLocked(configOwner, func(config *core.Config) (struct{}, error) {
		if _, ok := config.Targets[oldID]; !ok {
			return struct{}{}, fmt.Errorf("unknown target %s", core.RustDebugString(oldID))
		}
		if _, ok := config.Targets[newID]; ok {
			return struct{}{}, fmt.Errorf("target %s already exists", core.RustDebugString(newID))
		}
		target := config.Targets[oldID]
		delete(config.Targets, oldID)
		config.Targets[newID] = target
		// A runtime switched off stays off under its new name.
		if _, disabled := config.DisabledTargets[oldID]; disabled {
			delete(config.DisabledTargets, oldID)
			config.DisabledTargets[newID] = struct{}{}
		}
		return struct{}{}, nil
	})
	if err != nil {
		if removeErr := removeConfigRenameJournal(); removeErr != nil {
			return fmt.Errorf("remove target rename journal after config save failed: %w", removeErr)
		}
		return fmt.Errorf("save renamed target configuration: %w", err)
	}
	c.Config = config
	if err := core.ReachTestHook("config_replacement_before_reference_migration"); err != nil {
		return err
	}
	if _, err := store.RenameTargetReferences(oldID, newID); err != nil {
		restored, _, restoreErr := core.ConfigUpdateLocked(configOwner, func(config *core.Config) (struct{}, error) {
			target, ok := config.Targets[newID]
			if !ok {
				return struct{}{}, fmt.Errorf("renamed target %s is missing", core.RustDebugString(newID))
			}
			delete(config.Targets, newID)
			if _, ok := config.Targets[oldID]; ok {
				return struct{}{}, fmt.Errorf("cannot restore target rename: both %s and %s exist", core.RustDebugString(oldID), core.RustDebugString(newID))
			}
			config.Targets[oldID] = target
			return struct{}{}, nil
		})
		if restoreErr != nil {
			return fmt.Errorf("rename target references; additionally failed to restore config: %v: %w", restoreErr, err)
		}
		c.Config = restored
		if removeErr := removeConfigRenameJournal(); removeErr != nil {
			return fmt.Errorf("rename target references; additionally failed to remove rename journal: %v: %w", removeErr, err)
		}
		return fmt.Errorf("rename target references: %w", err)
	}
	affected := []string{}
	for _, session := range c.State.Sessions.All() {
		if session.TargetTemplateID == oldID {
			affected = append(affected, session.ID)
		}
	}
	for _, id := range affected {
		c.State.Sessions.GetMut(id).TargetTemplateID = newID
	}
	return removeConfigRenameJournal()
}

// Finish a profile/target id rename interrupted between the atomic config
// replacement and SQLite transaction. Each step is idempotent, so a
// second crash leaves the same intent available for the next startup.
// Rust: `Controller::recover_config_id_rename`.
func ControllerRecoverConfigIDRename() (bool, error) {
	path := configRenameJournalPath()
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", path, err)
	}
	journal, err := decodeConfigRenameJournal(body)
	if err != nil {
		return false, fmt.Errorf("parse %s: %w", path, err)
	}
	switch journal.Kind {
	case configRenameKindProfile:
		_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			return struct{}{}, finishConfigMapRename(config.Profiles, journal.OldID, journal.NewID, "profile")
		})
		if err != nil {
			return false, err
		}
		if _, err := store.RenameProfileReferences(journal.OldID, journal.NewID); err != nil {
			return false, err
		}
	case configRenameKindTarget:
		// The file's own entries, not `Config::update`'s view: that one
		// adds the standard local targets, so after a built-in id such
		// as `localhost` was renamed away, its default would reappear
		// beside the new id and read as a rename that cannot finish.
		_, _, err := core.ConfigUpdateTo(core.ConfigPath(), func(config *core.Config) (struct{}, error) {
			return struct{}{}, finishConfigMapRename(config.Targets, journal.OldID, journal.NewID, "target")
		})
		if err != nil {
			return false, err
		}
		if _, err := store.RenameTargetReferences(journal.OldID, journal.NewID); err != nil {
			return false, err
		}
	}
	if err := removeConfigRenameJournal(); err != nil {
		return false, err
	}
	return true, nil
}

// decodeConfigRenameJournal is serde's decode of `ConfigRenameJournal`:
// every field required, none unknown, and a `kind` of `profile` or `target`.
func decodeConfigRenameJournal(body []byte) (configRenameJournal, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return configRenameJournal{}, err
	}
	for name := range fields {
		switch name {
		case "kind", "old_id", "new_id":
		default:
			return configRenameJournal{}, fmt.Errorf("unknown field `%s`, expected one of `kind`, `old_id`, `new_id`", name)
		}
	}
	for _, name := range []string{"kind", "old_id", "new_id"} {
		if _, ok := fields[name]; !ok {
			return configRenameJournal{}, fmt.Errorf("missing field `%s`", name)
		}
	}
	var journal configRenameJournal
	if err := json.Unmarshal(body, &journal); err != nil {
		return configRenameJournal{}, err
	}
	switch journal.Kind {
	case configRenameKindProfile, configRenameKindTarget:
	default:
		return configRenameJournal{}, fmt.Errorf("unknown variant `%s`, expected `profile` or `target`", journal.Kind)
	}
	return journal, nil
}

// ValidateSessionContainerSettings checks settings against the session's
// record and returns the baseline it read, which the save must still find.
func (c *Controller) ValidateSessionContainerSettings(sessionID string, resourceAllocation core.SessionResourceAllocation, additionalMounts []core.AdditionalMount, executor core.CommandExecutor) (store.ContainerSettingsBaseline, error) {
	session, err := c.containerSettingsSession(sessionID)
	if err != nil {
		return store.ContainerSettingsBaseline{}, err
	}
	baseline := store.ContainerSettingsBaselineOf(session)
	// A directory the runtime cannot find is created by Docker, owned by
	// root, when the container is recreated (launch finding J-24). Check
	// each newly attached source where the container will read it: on
	// this host for a local runtime, over the machine's connection for an
	// SSH one. A directory already attached was checked when it was
	// added, and a size change must not fail because it has since gone.
	for _, mount := range additionalMounts {
		if slices.ContainsFunc(session.AdditionalMounts, func(attached core.AdditionalMount) bool {
			return attached.Source == mount.Source
		}) {
			continue
		}
		if _, _, err := c.ValidateMountSource(session.TargetTemplateID, mount.Source, executor); err != nil {
			return store.ContainerSettingsBaseline{}, err
		}
	}
	template, err := c.Config.ConfiguredTarget(session.TargetTemplateID)
	if err != nil {
		return store.ContainerSettingsBaseline{}, err
	}
	if err := targets.ValidateResourceAllocation(core.ResourceAllocationKindFrom(template), resourceAllocation); err != nil {
		return store.ContainerSettingsBaseline{}, err
	}
	if resourceAllocation != nil && !reflect.DeepEqual(resourceAllocation, session.ResourceAllocation) {
		if err := resourceAllocation.ValidateMinimumUsefulContainer(); err != nil {
			return store.ContainerSettingsBaseline{}, err
		}
	}
	if err := core.ValidateRequestedAdditionalMounts(template, session.AdditionalMounts, additionalMounts); err != nil {
		return store.ContainerSettingsBaseline{}, err
	}
	return baseline, nil
}

// Record the per-session container size overrides and attached
// directories. Nothing is applied to a running container: the values are
// read the next time the session's container is created.
func (c *Controller) UpdateSessionContainerSettings(sessionID string, resourceAllocation core.SessionResourceAllocation, additionalMounts []core.AdditionalMount, forgottenSources []string, executor core.CommandExecutor) error {
	baseline, err := c.ValidateSessionContainerSettings(sessionID, resourceAllocation, additionalMounts, executor)
	if err != nil {
		return err
	}
	admission, err := core.UpgradeActivityUnlessDraining("save deferred container settings")
	if err != nil {
		return err
	}
	defer admission.Release()
	return c.SaveValidatedSessionContainerSettings(sessionID, store.ValidatedContainerSettings{
		Baseline: baseline,
		Change:   core.ContainerSettingsChange{ResourceAllocation: resourceAllocation, Mounts: additionalMounts, ForgottenMountSources: forgottenSources},
	})
}

// Persist settings after validation. The caller holds upgrade admission.
// baseline is what validation read; the save is refused if the stored record
// has changed since.
func (c *Controller) SaveValidatedSessionContainerSettings(sessionID string, settings store.ValidatedContainerSettings) error {
	if _, err := c.containerSettingsSession(sessionID); err != nil {
		return err
	}
	if template, ok := c.Config.Targets[settings.Baseline.TargetTemplateID]; ok {
		if host, hasHost := core.MountHistoryHost(template); hasHost {
			settings.MountHistoryHost = &host
		}
	}
	updatedAt := now()
	history, err := store.SetSessionContainerSettings(sessionID, settings, updatedAt)
	if err != nil {
		return err
	}
	if history != nil {
		host := *settings.MountHistoryHost
		if len(history) == 0 {
			c.State.MountHistory.Remove(host)
		} else {
			c.State.MountHistory.Insert(host, history)
		}
	}
	updated := c.State.Sessions.GetMut(sessionID)
	updated.ResourceAllocation = settings.Change.ResourceAllocation
	updated.AdditionalMounts = settings.Change.Mounts
	updated.UpdatedAt = updatedAt
	return nil
}

func configRenameJournalPath() string {
	return core.CurrentDataLayout().ConfigRenameJournal()
}

func writeConfigRenameJournal(journal *configRenameJournal) error {
	path := configRenameJournalPath()
	body, err := core.SerdeJSON(journal)
	if err != nil {
		return fmt.Errorf("serialize config rename journal: %w", err)
	}
	if err := core.AtomicWrite(path, body); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func removeConfigRenameJournal() error {
	path := configRenameJournalPath()
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}

// finishConfigMapRename is the idempotent last step of a rename. It is
// generic over the map's value type, which the generated declaration could
// not express (`map[string]any` cannot take `config.Profiles`).
func finishConfigMapRename[T any](entries map[string]T, oldID string, newID string, kind string) error {
	if entry, ok := entries[oldID]; ok {
		delete(entries, oldID)
		if _, exists := entries[newID]; exists {
			return fmt.Errorf("cannot recover %s rename: both %s and %s exist", kind, core.RustDebugString(oldID), core.RustDebugString(newID))
		}
		entries[newID] = entry
		return nil
	}
	if _, ok := entries[newID]; !ok {
		return fmt.Errorf("cannot recover %s rename: neither %s nor %s exists", kind, core.RustDebugString(oldID), core.RustDebugString(newID))
	}
	return nil
}

func now() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}

func restoreSessionAfterPersistenceFailure(state *core.StateState, sessionID string, previous *core.SessionRecord, primary error, persist func(*core.SessionRecord) error) error {
	state.Sessions.Insert(sessionID, *previous)
	restored := state.Sessions.GetShared(sessionID)
	if restored == nil {
		panic("restored session record disappeared")
	}
	if err := persist(restored); err != nil {
		return fmt.Errorf("restored prior session state in memory, but failed to persist the rollback: %v: %w", err, primary)
	}
	return primary
}

func persistSessionRecordTransitionOrRestore(state *core.StateState, sessionID string, previous *core.SessionRecord, contextArg string, persist func(*core.SessionRecord) error) error {
	current := state.Sessions.GetShared(sessionID)
	if current == nil {
		panic("checkpoint session disappeared before persistence")
	}
	if err := persist(current); err != nil {
		return restoreSessionAfterPersistenceFailure(state, sessionID, previous, fmt.Errorf("%s: %w", contextArg, err), persist)
	}
	return nil
}

func ConfigOnlyController(config core.Config) Controller {
	return Controller{Config: config, State: core.NewStateState()}
}
