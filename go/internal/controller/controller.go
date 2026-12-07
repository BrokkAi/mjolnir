// Port of mj-controller/src/controller.rs (only the store ownership guard
// so far).

// Package controller is the daemon's session controller (mj-controller).
//
// Only ControllerStoreGuard is here so far, declared from the Rust source at
// 3dde0c11b because the `mj` CLI probes store ownership with it before it
// starts or replaces a daemon. The rest of the crate arrives with the Go
// daemon (milestone 3), in the same files. Items mj-controller re-exports
// from other crates are used from their own Go packages
// (store.CheckReadCompatibility, store.DatabasePath,
// workerstaging.WarmWorkerBinarySources, ...).
package controller

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// ArchiveRecoveryRefusal is the refusal code for an archive that must retain
// its recovery data.
const ArchiveRecoveryRefusal = "archive_recovery_unavailable"

// IsArchiveRecoveryRefusal reports whether error is the archive refusal that
// kept the session and its recovery data.
func IsArchiveRecoveryRefusal(error string) bool {
	return strings.HasPrefix(error, "Archive kept this session and its recovery data because")
}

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
		file.Close()
		return false, fmt.Errorf("probe controller lock %s: %w", path, err)
	}
	if !locked {
		file.Close()
		return false, nil
	}
	if err := core.NewFileLock(file).Release(); err != nil {
		file.Close()
		return false, err
	}
	file.Close()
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
		file.Close()
		return nil, fmt.Errorf("lock controller store %s: %w", directory, err)
	}
	if !locked {
		file.Close()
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
		file.Close()
		return nil, fmt.Errorf("lock controller store %s: %w", directory, err)
	}
	if !locked {
		file.Close()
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
	kind  configRenameKind `json:"kind"`
	oldID string           `json:"old_id"`
	newID string           `json:"new_id"`
}

// The durable result of creating a quick bundle. The returned config is the
// same fresh config that was written, allowing a serving projection to publish
// the new bundle before acknowledging the request that created it.
type QuickBundleCreation struct {
	Config   core.Config
	BundleID string
}

// Failure stages exposed to a viewer request without exposing the underlying
// filesystem/configuration error. The detailed error remains available to
// the caller for logs and terminal notices.
type QuickBundleFailure interface{ isQuickBundleFailure() }

type QuickBundleFailureInvalidSource struct {
	Value error
}

type QuickBundleFailurePersistence struct {
	Value error
}

func (QuickBundleFailureInvalidSource) isQuickBundleFailure() {}
func (QuickBundleFailurePersistence) isQuickBundleFailure()   {}

// Rust: `Display::fmt` for `QuickBundleFailure`.
func QuickBundleFailureError(self QuickBundleFailure) string {
	panic("unported: mj-controller/src/controller.rs QuickBundleFailure::fmt")
}

// Rust: `Error::source` for `QuickBundleFailure`.
func QuickBundleFailureUnwrap(self QuickBundleFailure) error {
	panic("unported: mj-controller/src/controller.rs QuickBundleFailure::source")
}

// Create a quick bundle from a local repository or GitHub source and persist
// it as one serialized fresh-config transaction. Identical sources reuse the
// existing configured bundle, matching the terminal's behavior. The returned
// config is the same fresh config that was written, allowing a serving
// projection to publish the new bundle before acknowledging the request.
func CreateQuickBundle(source string) (QuickBundleCreation, error) {
	panic("unported: mj-controller/src/controller.rs create_quick_bundle")
}

// Add a quick bundle to an already-loaded config. The helper still performs
// the local repository canonicalization/GitHub-source parsing, but callers
// that persist a config should use [`create_quick_bundle`] so concurrent saves
// cannot clobber one another.
func CreateQuickBundleInConfig(config *core.Config, source string) (string, error) {
	panic("unported: mj-controller/src/controller.rs create_quick_bundle_in_config")
}

// Create one bundle from one or more local repositories or GitHub sources.
//
// All sources are interpreted and checked before the config transaction can
// write anything. An existing bundle is reused only when its repository set
// and primary repository exactly match the request; this keeps selecting one
// repository from a larger bundle from silently changing the wizard's choice.
func CreateBundleFromSources(sources []string) (QuickBundleCreation, error) {
	panic("unported: mj-controller/src/controller.rs create_bundle_from_sources")
}

func PersistProjectSources(sources []string, discovered bool) (QuickBundleCreation, error) {
	panic("unported: mj-controller/src/controller.rs persist_project_sources")
}

// Remove a saved project from the config. Only the config entry goes: no
// checkout, clone or file is touched. Refused while any session still uses
// the project, checked against fresh state so a dashboard's stale view
// cannot remove a project a new session just started with.
func RemoveBundle(bundleID string) (core.Config, error) {
	panic("unported: mj-controller/src/controller.rs remove_bundle")
}

// Add a bundle for all `sources` to an already-loaded config. The source
// interpretation is shared with the persisted [`create_bundle_from_sources`]
// entry point and the legacy quick-bundle helper.
func CreateBundleFromSourcesInConfig(config *core.Config, sources []string) (string, error) {
	panic("unported: mj-controller/src/controller.rs create_bundle_from_sources_in_config")
}

func addProjectSources(config *core.Config, sources []string, discovered bool) (string, error) {
	panic("unported: mj-controller/src/controller.rs add_project_sources")
}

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
	displayName   string
	name          string
	kind          repositorySourceKind
	identityField mjimport.RepositoryIdentity
}

func (i *interpretedRepositorySource) identity() mjimport.RepositoryIdentity {
	panic("unported: mj-controller/src/controller.rs InterpretedRepositorySource::identity")
}

func (i *interpretedRepositorySource) intoProjectRepository(id string) core.ProjectRepository {
	panic("unported: mj-controller/src/controller.rs InterpretedRepositorySource::into_project_repository")
}

// Interpret a source once, including local Git canonicalization and GitHub
// parsing, so all creation paths use exactly the same source semantics.
func interpretRepositorySource(source string) (interpretedRepositorySource, error) {
	panic("unported: mj-controller/src/controller.rs interpret_repository_source")
}

func interpretNetworkSource(source string, shorthand core.Shorthand) (interpretedRepositorySource, error) {
	panic("unported: mj-controller/src/controller.rs interpret_network_source")
}

func checkBundleSSHLogins(id string, saved *core.ProjectBundle, requested *core.ProjectBundle) error {
	panic("unported: mj-controller/src/controller.rs check_bundle_ssh_logins")
}

func checkSSHLogin(id string, saved *core.ProjectRepository, requested string) error {
	panic("unported: mj-controller/src/controller.rs check_ssh_login")
}

func exactConfiguredBundle(config *core.Config, requested []interpretedRepositorySource) (string, bool, error) {
	panic("unported: mj-controller/src/controller.rs exact_configured_bundle")
}

func uniqueID(base string, isUsed func(string) bool) string {
	panic("unported: mj-controller/src/controller.rs unique_id")
}

// A newly registered session, and whether registration turned its review
// off because its folder has no Git commits.
type SessionRegistration struct {
	ID           string
	ReviewNotice *string
	OracleNotice *string
}

type SessionLaunchOptions struct {
	// The provider preference key resolved alongside the admitted profile.
	ProviderKey *string
	// Allow this interactive launch to seed later new-session forms.
	RememberLaunchChoices bool
	// How an interactive launch may update the provider's delegation default.
	SubagentPreference store.SubagentPreferenceWrite
	// Save the selected container size for this physical host.
	RememberContainerSize bool
	CreateManagedWorktree *bool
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
	Oracle         *bool
	OracleDefault  bool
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
	InitialPrompt        *string
	WorkspaceID          string
	AdditionalMounts     []core.AdditionalMount
	ResourceAllocation   core.SessionResourceAllocation
	ProjectDirectory     *string
	SessionTitleOverride *string
}

func selectedHostContainerSize(template core.TargetTemplate, allocation core.SessionResourceAllocation) (string, core.HostContainerSize, bool) {
	panic("unported: mj-controller/src/controller.rs selected_host_container_size")
}

// Rust: `Controller::load`.
func ControllerLoad() (Controller, error) {
	panic("unported: mj-controller/src/controller.rs Controller::load")
}

// Startup-only traversal for legacy metadata and configuration diagnostics.
// Ordinary readers consume the writer's committed snapshot directly.
func (c *Controller) PreparePersistedSessions() error {
	panic("unported: mj-controller/src/controller.rs Controller::prepare_persisted_sessions")
}

func (c *Controller) Reload() error {
	panic("unported: mj-controller/src/controller.rs Controller::reload")
}

func (c *Controller) backfillTargetRuntime() error {
	panic("unported: mj-controller/src/controller.rs Controller::backfill_target_runtime")
}

// Fill the machine on placements that have none: local placements by
// kind, SSH placements from the machine their target template names,
// when that machine is where the placement recorded itself to be. A
// placement whose template was removed or repointed, and every legacy
// EC2 placement, keeps no machine; migrate maps those by hand.
func (c *Controller) backfillMachineIDs() error {
	panic("unported: mj-controller/src/controller.rs Controller::backfill_machine_ids")
}

func (c *Controller) persistSessionState(sessionID string) error {
	panic("unported: mj-controller/src/controller.rs Controller::persist_session_state")
}

func (c *Controller) persistSessionTransitionOrRestore(sessionID string, previous *core.SessionRecord, contextArg string) error {
	panic("unported: mj-controller/src/controller.rs Controller::persist_session_transition_or_restore")
}

func (c *Controller) restorePriorSessionAfterPersistenceFailure(sessionID string, previous *core.SessionRecord, primary error) error {
	panic("unported: mj-controller/src/controller.rs Controller::restore_prior_session_after_persistence_failure")
}

// Resolve an entered path on its owning host. Call only from background work.
func (c *Controller) ResolveInputPath(targetID string, path string, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller.rs Controller::resolve_input_path")
}

// Verify a mount source on the host where Mjolnir will consume it, and report
// why copy-on-write would become read-only, if there is one.
//
// A failed capability probe leaves the editor without a downgrade reason.
func (c *Controller) ValidateMountSource(targetID string, source string, executor core.CommandExecutor) (string, bool, error) {
	panic("unported: mj-controller/src/controller.rs Controller::validate_mount_source")
}

// Why the runtime cannot overlay this source.
func (c *Controller) forcedReadOnlyReason(target core.TargetTemplate, source string, executor core.CommandExecutor) (string, bool) {
	panic("unported: mj-controller/src/controller.rs Controller::forced_read_only_reason")
}

func (c *Controller) RegisterSessionWithResources(profileID string, bundleID string, targetID string, title string, options SessionLaunchOptions) (string, error) {
	panic("unported: mj-controller/src/controller.rs Controller::register_session_with_resources")
}

// Register a session and report what registration decided about its
// review, so the caller tells the person instead of guessing from the
// stored record.
func (c *Controller) RegisterSessionReportingReview(profileID string, bundleID string, targetID string, title string, options SessionLaunchOptions) (SessionRegistration, error) {
	panic("unported: mj-controller/src/controller.rs Controller::register_session_reporting_review")
}

func (c *Controller) registerSessionWithExecutor(profileID string, bundleID string, targetID string, title string, options SessionLaunchOptions, executor core.CommandExecutor) (SessionRegistration, error) {
	panic("unported: mj-controller/src/controller.rs Controller::register_session_with_executor")
}

func (c *Controller) RenameSession(sessionID string, title string) (string, error) {
	panic("unported: mj-controller/src/controller.rs Controller::rename_session")
}

// Change only whether the session raises notifications. Archiving-style
// display preference: the durable write and the in-memory record move
// together, and nothing else about the session is rewritten.
func (c *Controller) SetSessionNotificationsIgnored(sessionID string, ignored bool) error {
	panic("unported: mj-controller/src/controller.rs Controller::set_session_notifications_ignored")
}

// Move a session, and the sub-agents under it, to another workspace.
// Returns how many sessions moved.
func (c *Controller) SetSessionWorkspace(sessionID string, workspaceID string) (int, error) {
	panic("unported: mj-controller/src/controller.rs Controller::set_session_workspace")
}

func (c *Controller) RenameProfileID(oldID string, newID string) error {
	panic("unported: mj-controller/src/controller.rs Controller::rename_profile_id")
}

func (c *Controller) RenameTargetID(oldID string, newID string) error {
	panic("unported: mj-controller/src/controller.rs Controller::rename_target_id")
}

// Finish a profile/target id rename interrupted between the atomic config
// replacement and SQLite transaction. Each step is idempotent, so a
// second crash leaves the same intent available for the next startup.
// Rust: `Controller::recover_config_id_rename`.
func ControllerRecoverConfigIDRename() (bool, error) {
	panic("unported: mj-controller/src/controller.rs Controller::recover_config_id_rename")
}

func (c *Controller) ValidateSessionContainerSettings(sessionID string, resourceAllocation core.SessionResourceAllocation, additionalMounts []core.AdditionalMount, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller.rs Controller::validate_session_container_settings")
}

// Record the per-session container size overrides and attached
// directories. Nothing is applied to a running container: the values are
// read the next time the session's container is created.
func (c *Controller) UpdateSessionContainerSettings(sessionID string, resourceAllocation core.SessionResourceAllocation, additionalMounts []core.AdditionalMount, mountHistory *[]string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller.rs Controller::update_session_container_settings")
}

// Persist settings after validation. The caller holds upgrade admission.
func (c *Controller) SaveValidatedSessionContainerSettings(sessionID string, resourceAllocation core.SessionResourceAllocation, additionalMounts []core.AdditionalMount, mountHistory *[]string) error {
	panic("unported: mj-controller/src/controller.rs Controller::save_validated_session_container_settings")
}

func configRenameJournalPath() string {
	panic("unported: mj-controller/src/controller.rs config_rename_journal_path")
}

func writeConfigRenameJournal(journal *configRenameJournal) error {
	panic("unported: mj-controller/src/controller.rs write_config_rename_journal")
}

func removeConfigRenameJournal() error {
	panic("unported: mj-controller/src/controller.rs remove_config_rename_journal")
}

func finishConfigMapRename(entries map[string]any, oldID string, newID string, kind string) error {
	panic("unported: mj-controller/src/controller.rs finish_config_map_rename")
}

// Resolve the login home on a configured machine, for the Settings screen's
// path fields. A machine, not a runtime, is what owns a home directory.
func ResolveMachineInputPath(machine core.Machine, path string, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller.rs resolve_machine_input_path")
}

func now() string {
	panic("unported: mj-controller/src/controller.rs now")
}

func restoreSessionAfterPersistenceFailure(state *core.StateState, sessionID string, previous *core.SessionRecord, primary error, persist func(*core.SessionRecord) error) error {
	panic("unported: mj-controller/src/controller.rs restore_session_after_persistence_failure")
}

func persistSessionRecordTransitionOrRestore(state *core.StateState, sessionID string, previous *core.SessionRecord, contextArg string, persist func(*core.SessionRecord) error) error {
	panic("unported: mj-controller/src/controller.rs persist_session_record_transition_or_restore")
}

func ConfigOnlyController(config core.Config) Controller {
	panic("unported: mj-controller/src/controller.rs config_only_controller")
}
