//! Controller-side lifecycle transitions and canonical-to-backend conversion.

pub mod backend;
pub use cache_host::{CacheHost, resolve_target_input_path};
pub(crate) use mj_build_cache::cache_host;
pub mod checkpoint;
mod container_upgrade;
pub mod environment;
pub use crate::database::SessionResumeOptions;
use crate::github_app;
pub(crate) use mj_build_cache::git_cache;
pub mod credential_targets;
mod github_tokens;
mod interrupted;
pub use interrupted::interrupted_lifecycle_cause;
pub mod lifecycle;
pub use crate::local_profile_homes;
pub use lifecycle::LifecycleFailureReason;
pub use mj_build_cache::mbx;
pub mod move_session;
mod network_git;
mod new_session_preflight;
pub(crate) use mj_build_cache::tool_cache;
pub use new_session_preflight::{NewSessionPreflight, NewSessionRepository};
mod path_completion;
pub use crate::profile_config;
mod provisioning;
pub mod publication;
pub(crate) use mj_session_runtime::readiness;
pub use readiness::HarnessPreparationFailure;
pub use readiness::NATIVE_SESSION_STARTUP_TIMEOUT;
mod recovery_scan;
pub use recovery_scan::{
    AdoptionControl, AdoptionInstall, AdoptionOutcome, AdoptionPublication,
    adoption_destroy_command, recovery_destroy_command,
};
pub mod resume;
mod reviewer;
mod subagent_park;
pub use subagent_park::ParkOutcome;
pub use subagent_park::{FAILED_STARTUP_CLEANUP_TIMEOUT, failed_launch_cleanup_executor};
mod subagents;
pub use subagents::recover_registered_subagent_startup;
// Shared fixtures; the `test-support` feature lends them to mj-daemon's tests.
#[doc(hidden)]
pub mod test_support;
pub mod update;
pub(crate) use mj_worker_staging::worker_binary;
#[cfg(test)]
mod session_runtime_tests;
mod worker_launch;
mod worker_restart;
#[cfg(test)]
mod worker_staging_tests;
mod worktree;

/// Refusal code for an archive that must retain its recovery data.
pub const ARCHIVE_RECOVERY_REFUSAL: &str = "archive_recovery_unavailable";
pub fn is_archive_recovery_refusal(error: &str) -> bool {
    error.starts_with("Archive kept this session and its recovery data because")
}

use std::collections::{BTreeMap, BTreeSet};
use std::fs::{self, OpenOptions};
use std::path::{Path, PathBuf};

pub(crate) use crate::targets::{removable_profile_root, target_profile_home};
pub(crate) use mj_targets::command_checks::execute_checked;

use anyhow::{Context, Result, bail, ensure};
use chrono::Utc;

use mj_core::config::{
    Config, ProjectBundle, ProjectRepository, TargetTemplate, atomic_write, container_size_host,
    is_bare_project_target, mount_history_host,
};

use crate::import::{RepositoryIdentity, setup_style_id};
use mj_core::remote_git::{Shorthand, display_url, project_source};

#[derive(Debug, Clone, Copy, serde::Serialize, serde::Deserialize)]
#[serde(rename_all = "snake_case")]
enum ConfigRenameKind {
    Profile,
    Target,
}

#[derive(Debug, serde::Serialize, serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct ConfigRenameJournal {
    kind: ConfigRenameKind,
    old_id: String,
    new_id: String,
}
use mj_core::state::{
    HostContainerSize, SessionRecord, SessionResourceAllocation, SessionState, State,
    new_session_id, normalize_session_title,
};

#[cfg(test)]
use crate::targets::CommandSpec;
use crate::targets::{self, AdditionalMount, CommandExecutor, SshTarget};

pub use crate::targets::image_refresh_plan;
pub use crate::targets::path_exists_on_managed_target;
pub use backend::backend_locator;
pub use backend::is_missing_command;
pub use backend::validate_resource_allocation;
pub use backend::{wait_for_ec2_reboot, wait_for_ec2_ssh};
pub use github_app::GithubBundleSelectionError;
pub use github_app::{
    GithubAppTokenProvider, github_token_for_session, install_configured_session_github_token,
    renew_session_github_app_token,
};
pub use mbx::install::{
    MbxInstallKind, MbxInstallResult, install_kind as mbx_install_kind, install_mbx,
};
pub use mbx::release::{FAILURE_REPORT_SECS, ReleaseFailure, recent_release_failures};
pub use mbx::{DoctorHostMbxStatus, doctor_host_mbx};
pub use mbx::{MBX_VERSION, preview_build_cache};
pub use mj_client::daemon::GitIdentity;
pub use mj_session_runtime::host_git_config::{
    controller_git_identity, set_controller_git_identity,
};
pub use worker_binary::{
    ControlWorker, image_worker_label, prepare_recovery_worker_binary,
    prestage_host_container_worker, prewarm_profile_content, profile_upload_generation,
    recorded_exit_reason, refresh_target_worker_binary_if_stale, run_control_command,
    shared_content_ssh, worker_source_problem, write_session_github_token,
};

pub use checkpoint::{
    CheckpointArtifact, CheckpointBundle, CheckpointDeferred, CheckpointExportError,
    CheckpointPatch, HOST_SNAPSHOT_CACHE_TTL, IdleWorkspaceLease, SessionExportLayout,
    checkpoint_bundle, checkpoint_patch, checkpoint_was_deferred, export_reads_checkpoint,
    host_snapshot_cache_wakeup, reconcile_managed_checkpoint_archives,
    retire_host_snapshot_cache_for_ssh_identity, sweep_expired_host_snapshot_cache,
    sweep_local_checkpoint_leftovers,
};
pub use lifecycle::{
    BeforeClose, BranchDisposition, CheckoutDisposition, DestroyOutcome, has_nothing_to_checkpoint,
};
pub use mj_store::database::subagent_has_handed_back;
pub use recovery_scan::{RecoveryCandidate, RecoveryScan};
pub use resume::InPlaceRestartError;
pub use resume::{
    ResumeRepositorySourceMismatch, ResumeRepositorySourcePreflight, ResumeRepositorySourceReceipt,
    raw_conversion_preview_for,
};
pub use subagents::{
    OrchestratorPlacement, RegisterSubagentRequest, stopped_subagent, stopped_subagent_titled,
};
pub use worker_binary::ensure_microvm_engine;
pub use worker_binary::{
    WorkerBinaryAvailability, native_worker_binary_prerequisite, pin_worker_binary_sources,
    ssh_worker_binary_prerequisite, warm_worker_binary_sources,
    worker_binary_prerequisite_for_arch,
};
pub use worker_restart::WorkerUpgradeOutcome;
pub use worktree::{
    ResumePlan, local_project_repository, resume_compatibility, resume_compatibility_with_checkout,
};

pub struct Controller {
    pub config: Config,
    pub state: State,
}

/// Machine-wide advisory lock for one controller data store. This prevents a
/// dashboard, server, or CLI lifecycle command from concurrently acting as a
/// second controller against the same SQLite state and relay sessions.
#[derive(Debug)]
pub struct ControllerStoreGuard {
    _file: mj_core::file_lock::FileLock,
    instance_identity: mj_core::config::InstanceIdentity,
}

#[derive(Debug)]
pub struct StoreAlreadyOwnedError {
    pub data_dir: PathBuf,
}

impl std::fmt::Display for StoreAlreadyOwnedError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "another Mjolnir controller is already using {}; stop it before starting this command",
            self.data_dir.display()
        )
    }
}

impl std::error::Error for StoreAlreadyOwnedError {}

impl ControllerStoreGuard {
    pub fn acquire() -> Result<Self> {
        let directory = mj_core::config::DataLayout::current();
        Self::acquire_at(directory.root())
    }

    fn acquire_at(directory: &Path) -> Result<Self> {
        let Some(guard) = Self::try_acquire_at(directory)? else {
            return Err(StoreAlreadyOwnedError {
                data_dir: directory.to_path_buf(),
            }
            .into());
        };
        Ok(guard)
    }

    /// Probe exclusivity without treating an owner that is still exiting as an error.
    pub fn try_acquire() -> Result<Option<Self>> {
        Self::try_acquire_at(mj_core::config::DataLayout::current().root())
    }

    /// Probe the existing store lock without creating or validating identity.
    pub fn lock_is_free() -> Result<bool> {
        Self::lock_is_free_at(mj_core::config::DataLayout::current().root())
    }

    fn lock_is_free_at(directory: &Path) -> Result<bool> {
        let path = mj_core::config::DataLayout::at(directory).controller_lock();
        let file = match OpenOptions::new().read(true).write(true).open(&path) {
            Ok(file) => file,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(true),
            Err(error) => {
                return Err(error)
                    .with_context(|| format!("open controller lock {}", path.display()));
            }
        };
        match file.try_lock() {
            Ok(()) => {
                mj_core::file_lock::FileLock::new(file).release()?;
                Ok(true)
            }
            Err(std::fs::TryLockError::WouldBlock) => Ok(false),
            Err(std::fs::TryLockError::Error(error)) => {
                Err(error).with_context(|| format!("probe controller lock {}", path.display()))
            }
        }
    }

    fn try_acquire_at(directory: &Path) -> Result<Option<Self>> {
        // The lock holder starts the database writer, which migrates the store.
        mj_core::config::ensure_may_control_store(directory, "own this data store")?;
        mj_core::config::create_owner_only_directory(directory)
            .with_context(|| format!("create controller data directory {}", directory.display()))?;
        let path = mj_core::config::DataLayout::at(directory).controller_lock();
        let mut options = OpenOptions::new();
        options.create(true).read(true).write(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.mode(0o600);
        }
        let file = options
            .open(&path)
            .with_context(|| format!("open controller lock {}", path.display()))?;
        match file.try_lock() {
            Ok(()) => {}
            Err(std::fs::TryLockError::WouldBlock) => return Ok(None),
            Err(std::fs::TryLockError::Error(error)) => {
                return Err(error)
                    .with_context(|| format!("lock controller store {}", directory.display()));
            }
        }
        // Own the lock before any fallible work, so an inherited descriptor
        // cannot retain it if identity validation fails.
        let file = mj_core::file_lock::FileLock::new(file);
        // Resolved once, under the lock that serializes every writer of the
        // file. A corrupt identity fails the acquisition, naming the file.
        let instance_identity = mj_core::config::ensure_instance_identity_at(
            mj_core::config::instance_name().as_deref(),
            directory,
        )?;
        Ok(Some(Self {
            _file: file,
            instance_identity,
        }))
    }

    /// Take `controller.lock` for a migration that publishes a store into
    /// `directory`. Unlike [`Self::acquire`] this does not create
    /// `instance-identity`: the migration brings the source store's identity,
    /// and a random one made here would have to be overwritten.
    pub fn acquire_migration_lock_at(directory: &Path) -> Result<mj_core::file_lock::FileLock> {
        mj_core::config::ensure_may_control_store(directory, "own this data store")?;
        mj_core::config::create_owner_only_directory(directory)
            .with_context(|| format!("create controller data directory {}", directory.display()))?;
        let path = mj_core::config::DataLayout::at(directory).controller_lock();
        let mut options = OpenOptions::new();
        options.create(true).read(true).write(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.mode(0o600);
        }
        let file = options
            .open(&path)
            .with_context(|| format!("open controller lock {}", path.display()))?;
        match file.try_lock() {
            Ok(()) => Ok(mj_core::file_lock::FileLock::new(file)),
            Err(std::fs::TryLockError::WouldBlock) => Err(StoreAlreadyOwnedError {
                data_dir: directory.to_path_buf(),
            }
            .into()),
            Err(std::fs::TryLockError::Error(error)) => {
                Err(error).with_context(|| format!("lock controller store {}", directory.display()))
            }
        }
    }

    /// The ownership identity of this store, from `<data_dir>/instance-identity`.
    pub fn instance_identity(&self) -> &mj_core::config::InstanceIdentity {
        &self.instance_identity
    }

    /// Start the sole production SQLite writer after controller exclusivity
    /// has been established by this guard.
    pub fn start_database_writer(&self) -> Result<crate::database::DatabaseWriterOwner> {
        crate::database::start_database_writer(self.instance_identity.clone())
    }
}

/// The durable result of creating a quick bundle. The returned config is the
/// same fresh config that was written, allowing a serving projection to publish
/// the new bundle before acknowledging the request that created it.
#[derive(Debug)]
pub struct QuickBundleCreation {
    pub config: Config,
    pub bundle_id: String,
}

/// Failure stages exposed to a viewer request without exposing the underlying
/// filesystem/configuration error. The detailed error remains available to
/// the caller for logs and terminal notices.
#[derive(Debug)]
pub enum QuickBundleFailure {
    InvalidSource(anyhow::Error),
    Persistence(anyhow::Error),
}

impl std::fmt::Display for QuickBundleFailure {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::InvalidSource(error) => write!(formatter, "invalid repository source: {error}"),
            Self::Persistence(error) => write!(formatter, "persist quick bundle: {error}"),
        }
    }
}

impl std::error::Error for QuickBundleFailure {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::InvalidSource(error) | Self::Persistence(error) => Some(error.root_cause()),
        }
    }
}

/// Create a quick bundle from a local repository or GitHub source and persist
/// it as one serialized fresh-config transaction. Identical sources reuse the
/// existing configured bundle, matching the terminal's behavior. The returned
/// config is the same fresh config that was written, allowing a serving
/// projection to publish the new bundle before acknowledging the request.
pub fn create_quick_bundle(
    source: &str,
) -> std::result::Result<QuickBundleCreation, QuickBundleFailure> {
    create_bundle_from_sources(&[source.to_owned()])
}

/// Add a quick bundle to an already-loaded config. The helper still performs
/// the local repository canonicalization/GitHub-source parsing, but callers
/// that persist a config should use [`create_quick_bundle`] so concurrent saves
/// cannot clobber one another.
pub fn create_quick_bundle_in_config(config: &mut Config, source: &str) -> Result<String> {
    create_bundle_from_sources_in_config(config, &[source.to_owned()])
}

/// Create one bundle from one or more local repositories or GitHub sources.
///
/// All sources are interpreted and checked before the config transaction can
/// write anything. An existing bundle is reused only when its repository set
/// and primary repository exactly match the request; this keeps selecting one
/// repository from a larger bundle from silently changing the wizard's choice.
pub fn create_bundle_from_sources(
    sources: &[String],
) -> std::result::Result<QuickBundleCreation, QuickBundleFailure> {
    persist_project_sources(sources, false)
}

pub fn persist_project_sources(
    sources: &[String],
    discovered: bool,
) -> std::result::Result<QuickBundleCreation, QuickBundleFailure> {
    let (config, bundle_id) = Config::update(|config| {
        let previous = config.bundles.clone();
        let id = add_project_sources(config, sources, discovered)
            .map_err(|error| anyhow::Error::new(QuickBundleFailure::InvalidSource(error)))?;
        if let Some(old) = previous.get(&id)
            && config.bundles.get(&id) != Some(old)
        {
            let accepted = crate::project_catalog::snapshot(
                old,
                &targets::CancellableProcessExecutor::with_timeout(std::time::Duration::from_secs(
                    15,
                )),
                true,
            )?;
            crate::database::store_catalog_project(&id, &accepted, true)?;
        }
        let project = crate::project_catalog::snapshot(
            config
                .bundles
                .get(&id)
                .context("created project is missing")?,
            &targets::CancellableProcessExecutor::with_timeout(std::time::Duration::from_secs(15)),
            false,
        )?;
        let canonical = crate::database::store_catalog_project(&id, &project, true)?;
        if canonical != id {
            let mut saved = crate::database::read_project_catalog()?
                .projects
                .into_iter()
                .find(|entry| entry.bundle_id == canonical)
                .context("canonical project is missing")?
                .project;
            let configured = config.bundles.get(&canonical);
            let preserve_saved = discovered && configured.is_some();
            if let Some(configured) = configured {
                check_bundle_ssh_logins(&canonical, configured, &project.bundle)?;
                if discovered {
                    saved.bundle = configured.clone();
                }
            }
            for repository in saved
                .bundle
                .repositories
                .iter_mut()
                .filter(|_| !preserve_saved)
            {
                let identity = saved
                    .identities
                    .get(&repository.id)
                    .context("canonical repository identity is missing")?;
                if let Some(source) = project.bundle.repositories.iter().find(|source| {
                    project.identities.get(&source.id) == Some(identity)
                        && source.destination == repository.destination
                }) {
                    repository.local = source.local.clone();
                    repository.github = source.github.clone();
                }
            }
            config
                .bundles
                .insert(canonical.clone(), saved.bundle.clone());
            config.bundles.remove(&id);
            config.images.consolidate_bundle(&id, &canonical);
            if !preserve_saved {
                crate::database::store_catalog_project(&canonical, &saved, true)?;
            }
        }
        Ok(canonical)
    })
    .map_err(|error| {
        error
            .downcast::<QuickBundleFailure>()
            .unwrap_or_else(QuickBundleFailure::Persistence)
    })?;
    Ok(QuickBundleCreation { config, bundle_id })
}

/// Remove a saved project from the config. Only the config entry goes: no
/// checkout, clone or file is touched. Refused while any session still uses
/// the project, checked against fresh state so a dashboard's stale view
/// cannot remove a project a new session just started with.
pub fn remove_bundle(bundle_id: &str) -> Result<Config> {
    let state = crate::database::load_state()?;
    if let Some(refusal) = state.bundle_removal_refusal(bundle_id) {
        bail!(refusal);
    }
    let (config, ()) = Config::update(|config| {
        ensure!(
            config.bundles.remove(bundle_id).is_some(),
            "project {bundle_id:?} is no longer saved"
        );
        config.images.bundles.remove(bundle_id);
        config.validate()?;
        crate::database::hide_catalog_project(bundle_id)?;
        Ok(())
    })?;
    Ok(config)
}

/// Add a bundle for all `sources` to an already-loaded config. The source
/// interpretation is shared with the persisted [`create_bundle_from_sources`]
/// entry point and the legacy quick-bundle helper.
pub fn create_bundle_from_sources_in_config(
    config: &mut Config,
    sources: &[String],
) -> Result<String> {
    add_project_sources(config, sources, false)
}

fn add_project_sources(
    config: &mut Config,
    sources: &[String],
    discovered: bool,
) -> Result<String> {
    let sources = sources
        .iter()
        .map(|source| {
            if discovered {
                interpret_network_source(source, Shorthand::Rejected)
            } else {
                interpret_repository_source(source)
            }
        })
        .collect::<Result<Vec<_>>>()?;
    if sources.is_empty() {
        bail!("at least one repository source is required");
    }

    let mut identities = BTreeSet::new();
    for source in &sources {
        if !identities.insert(source.identity()) {
            bail!("duplicate repository source {:?}", source.display_name);
        }
    }

    if let Some(existing) = exact_configured_bundle(config, &sources)? {
        if discovered {
            return Ok(existing);
        }
        let bundle = config
            .bundles
            .get_mut(&existing)
            .expect("matched project exists");
        // Local selection carries its own fetch/push settings. Keep the saved
        // repository IDs and layout; earlier sessions hold accepted snapshots.
        for repository in &mut bundle.repositories {
            let Some(identity) =
                crate::import::configured_repository_identity_for_lookup(&existing, repository)
            else {
                continue;
            };
            if let Some(source) = sources.iter().find(|source| {
                source.identity == identity && matches!(source.kind, RepositorySourceKind::Local(_))
            }) && let RepositorySourceKind::Local(root) = &source.kind
            {
                repository.local = Some(root.clone());
                repository.github = None;
            }
        }
        return Ok(existing);
    }

    // Build and validate a candidate before replacing the caller's config, so
    // a later validation error cannot leave an in-memory partial mutation.
    let mut updated = config.clone();
    let mut used_repository_ids = BTreeSet::new();
    let mut repositories = Vec::with_capacity(sources.len());
    for source in sources {
        let base = setup_style_id(&source.name);
        let repository_id = unique_id(&base, |candidate| used_repository_ids.contains(candidate));
        used_repository_ids.insert(repository_id.clone());
        repositories.push(source.into_project_repository(repository_id));
    }
    let primary_repo = repositories
        .first()
        .map(|repository| repository.id.clone())
        .context("at least one repository source is required")?;
    let bundle_id = unique_id(&primary_repo, |candidate| {
        updated.bundles.contains_key(candidate)
    });
    updated.bundles.insert(
        bundle_id.clone(),
        ProjectBundle {
            primary_repo,
            repositories,
        },
    );
    updated.validate()?;
    *config = updated;
    Ok(bundle_id)
}

#[derive(Debug, Clone)]
enum RepositorySourceKind {
    Network(String),
    Local(PathBuf),
}

#[derive(Debug, Clone)]
struct InterpretedRepositorySource {
    display_name: String,
    name: String,
    kind: RepositorySourceKind,
    identity: RepositoryIdentity,
}

impl InterpretedRepositorySource {
    fn identity(&self) -> RepositoryIdentity {
        self.identity.clone()
    }

    fn into_project_repository(self, id: String) -> ProjectRepository {
        let (github, local) = match self.kind {
            RepositorySourceKind::Network(source) => (Some(source), None),
            RepositorySourceKind::Local(root) => (None, Some(root)),
        };
        ProjectRepository {
            id: id.clone(),
            github,
            local,
            destination: PathBuf::from(id),
            git_ref: None,
            mbx_namespace: None,
        }
    }
}

/// Interpret a source once, including local Git canonicalization and GitHub
/// parsing, so all creation paths use exactly the same source semantics.
fn interpret_repository_source(source: &str) -> Result<InterpretedRepositorySource> {
    let source = source.trim();
    if source.is_empty() {
        bail!("repository source cannot be empty");
    }
    let expanded = mj_core::path_input::expand_local(Path::new(source))?;
    let candidate = expanded.as_path();
    if candidate.exists() {
        // Local Git reads only; like `root_identity`, they get no deadline.
        let resolved = mj_core::repository::resolve_directory(
            candidate,
            None,
            &mj_core::targets::ProcessExecutor,
        )?;
        let identity = resolved.identity;
        let name = identity.name();
        return Ok(InterpretedRepositorySource {
            display_name: source.to_owned(),
            name,
            identity,
            kind: RepositorySourceKind::Local(resolved.checkout_root),
        });
    }
    if candidate.is_absolute() || source.starts_with('.') || source.starts_with('~') {
        bail!("local repository path {source:?} does not exist");
    }
    interpret_network_source(source, Shorthand::Allowed)
}

fn interpret_network_source(
    source: &str,
    shorthand: Shorthand,
) -> Result<InterpretedRepositorySource> {
    let source = project_source(source, shorthand)
        .context("use a Git URL, GitHub owner/repository, or an existing local repository")?;
    if matches!(source, std::borrow::Cow::Owned(_)) {
        tracing::warn!("{}", mj_core::remote_git::HTTP_USERINFO_REMOVED);
    }
    let identity = RepositoryIdentity::from_remote_with(&source, shorthand)
        .context("Git source has no repository identity")?;
    Ok(InterpretedRepositorySource {
        display_name: display_url(&source),
        name: mj_core::remote_git::project_source_name(&source).unwrap_or_else(|| identity.name()),
        identity,
        kind: RepositorySourceKind::Network(source.into_owned()),
    })
}

fn check_bundle_ssh_logins(
    id: &str,
    saved: &ProjectBundle,
    requested: &ProjectBundle,
) -> Result<()> {
    for source in &requested.repositories {
        let Some(url) = source.github.as_deref() else {
            continue;
        };
        if let Some(existing) = saved
            .repositories
            .iter()
            .find(|repo| repo.destination == source.destination)
        {
            check_ssh_login(id, existing, url)?;
        }
    }
    Ok(())
}

fn check_ssh_login(id: &str, saved: &ProjectRepository, requested: &str) -> Result<()> {
    if !matches!(
        RepositoryIdentity::from_remote(requested),
        Some(RepositoryIdentity::Network(_))
    ) {
        return Ok(());
    }
    let Some(requested_login) = mj_core::remote_git::ssh_login(requested) else {
        return Ok(());
    };
    let source = mj_core::remote_git::resolve_repository(saved, &targets::ProcessExecutor)?;
    let saved_login = mj_core::remote_git::ssh_login(&source.fetch_url);
    if let Some(login) = saved_login
        && login != requested_login
    {
        let login = if login.is_empty() {
            "from SSH configuration".to_owned()
        } else {
            format!("{login:?}")
        };
        return Err(mj_core::refusal::Refusal::unusable(format!(
            "Project {id:?} uses a different SSH login ({login}). Select project {id:?} to use that login, or configure a project with a different checkout folder for the other login."
        )).into());
    }
    Ok(())
}

fn exact_configured_bundle(
    config: &Config,
    requested: &[InterpretedRepositorySource],
) -> Result<Option<String>> {
    let primary = requested
        .first()
        .context("no repository sources")?
        .identity();
    let mut used = BTreeSet::new();
    let requested_layout = requested
        .iter()
        .map(|source| {
            let id = unique_id(&setup_style_id(&source.name), |id| used.contains(id));
            used.insert(id.clone());
            (source.identity(), PathBuf::from(id))
        })
        .collect::<BTreeSet<_>>();
    for (id, bundle) in &config.bundles {
        if bundle.repositories.len() != requested.len()
            || bundle
                .repositories
                .iter()
                .any(|repository| repository.git_ref.is_some())
        {
            continue;
        }
        let identity_results = bundle
            .repositories
            .iter()
            .map(|repo| crate::import::configured_repository_identity_for_lookup(id, repo))
            .collect::<Vec<_>>();
        if identity_results.iter().any(Option::is_none) {
            continue;
        }
        let identities = identity_results.into_iter().flatten().collect::<Vec<_>>();
        let layout = bundle
            .repositories
            .iter()
            .zip(&identities)
            .map(|(repository, identity)| (identity.clone(), repository.destination.clone()))
            .collect::<BTreeSet<_>>();
        let Some(primary_index) = bundle
            .repositories
            .iter()
            .position(|repository| repository.id == bundle.primary_repo)
        else {
            continue;
        };
        if layout == requested_layout && identities.get(primary_index) == Some(&primary) {
            for (repo, identity) in bundle.repositories.iter().zip(&identities) {
                if let Some(source) = requested.iter().find(|source| &source.identity == identity)
                    && let RepositorySourceKind::Network(url) = &source.kind
                {
                    check_ssh_login(id, repo, url)?;
                }
            }
            return Ok(Some(id.clone()));
        }
    }
    Ok(None)
}

fn unique_id(base: &str, mut is_used: impl FnMut(&str) -> bool) -> String {
    if !is_used(base) {
        return base.to_owned();
    }
    for suffix in 2_u32.. {
        let suffix = format!("-{suffix}");
        let prefix_len = 64usize.saturating_sub(suffix.len());
        let prefix = base.chars().take(prefix_len).collect::<String>();
        let candidate = format!("{prefix}{suffix}");
        if !is_used(&candidate) {
            return candidate;
        }
    }
    unreachable!("u32 repository/bundle id suffixes exhausted")
}

/// A newly registered session, and whether registration turned its review
/// off because its folder has no Git commits.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SessionRegistration {
    pub id: String,
    pub review_notice: Option<&'static str>,
    pub oracle_notice: Option<String>,
}

pub struct SessionLaunchOptions {
    /// The provider preference key resolved alongside the admitted profile.
    pub provider_key: Option<String>,
    /// Allow this interactive launch to seed later new-session forms.
    pub remember_launch_choices: bool,
    /// How an interactive launch may update the provider's delegation default.
    pub subagent_preference: crate::database::SubagentPreferenceWrite,
    /// Save the selected container size for this physical host.
    pub remember_container_size: bool,
    pub create_managed_worktree: Option<bool>,
    /// Full commit ID to start the bundle's primary repository at.
    pub at: Option<String>,
    /// With `at`, the new branch created there; otherwise an existing branch.
    pub branch: Option<String>,
    /// Diff base; defaults to `at`.
    pub base: Option<String>,
    /// With `at`, start the workspace with `at`, `base` and their ancestors
    /// only; see `ExactCheckout::no_later_history`.
    pub no_later_history: bool,
    pub subagents: Option<mj_core::subagent::SubagentPolicy>,
    pub oracle: Option<bool>,
    pub oracle_default: bool,
    pub oracle_choice: Option<mj_core::config::SubagentChoice>,
    /// Turn review for this session; `None` follows `[review]`.
    pub review: Option<mj_core::config::SessionReview>,
    /// Start with no project memory; see `SessionRecord::no_project_memory`.
    pub no_project_memory: bool,
    /// Exclude this session from GitHub watcher delivery targets; see `SessionRecord::no_github_events`.
    pub no_github_events: bool,
    /// Withhold GitHub credentials; inherited by children.
    pub no_github_credentials: bool,
    /// Start with notifications ignored; see `SessionRecord::notifications_ignored`.
    pub notifications_ignored: bool,
    pub initial_prompt: Option<String>,
    pub workspace_id: String,
    pub additional_mounts: Vec<AdditionalMount>,
    pub resource_allocation: Option<SessionResourceAllocation>,
    pub project_directory: Option<PathBuf>,
    pub session_title_override: Option<String>,
}

fn selected_host_container_size(
    template: &TargetTemplate,
    allocation: Option<&SessionResourceAllocation>,
) -> Option<(String, HostContainerSize)> {
    let host = container_size_host(template)?;
    let SessionResourceAllocation::Container { cpus, memory_bytes } = allocation? else {
        return None;
    };
    Some((
        host.to_owned(),
        HostContainerSize {
            cpus: *cpus,
            memory_bytes: *memory_bytes,
        },
    ))
}

impl Controller {
    /// Refuse `operation` for a session that runs on a Windows host, or for a
    /// move or resume toward one (`destination`), before anything is
    /// mutated or probed. A Windows worker cannot yet checkpoint, suspend,
    /// resume or move, and their POSIX commands would only fail later.
    pub fn ensure_supported_on_windows_target(
        &self,
        session_id: &str,
        destination: Option<&str>,
        operation: &str,
    ) -> Result<()> {
        let source_is_windows = self
            .state
            .sessions
            .get(session_id)
            .and_then(|session| session.target_runtime.as_deref())
            .is_some_and(|runtime| runtime.host_os().is_windows());
        let destination_is_windows = destination
            .and_then(|target| self.config.targets.get(target))
            .is_some_and(|template| template.ssh_host_os().is_windows());
        if source_is_windows || destination_is_windows {
            // The person asked for it, so they are told why it cannot run.
            return Err(mj_core::refusal::Refusal::unusable(format!(
                "{operation} is not yet supported on Windows targets"
            ))
            .into());
        }
        Ok(())
    }

    pub fn load() -> Result<Self> {
        let (config, state) = crate::database::load_config_and_state()?;
        Ok(Self { config, state })
    }

    /// Startup-only traversal for legacy metadata and configuration diagnostics.
    /// Ordinary readers consume the writer's committed snapshot directly.
    pub fn prepare_persisted_sessions(&mut self) -> Result<()> {
        // Missing session dependencies must not lock users out of the tools
        // needed to repair them. Operations validate the session they act on.
        self.state.validate()?;
        for session in self.state.sessions.values() {
            if let Some(issue) = self.state.configuration_issue(session, &self.config) {
                tracing::warn!(session_id = %session.id, "{issue}");
            }
        }
        self.backfill_target_runtime()?;
        self.backfill_machine_ids()
    }

    pub fn reload(&mut self) -> Result<()> {
        // Capture legacy settings from the previous config before a manual
        // edit removes them. Only fill missing metadata, never overwrite it.
        self.backfill_target_runtime()?;
        self.backfill_machine_ids()?;
        *self = Self::load()?;
        Ok(())
    }

    fn backfill_target_runtime(&mut self) -> Result<()> {
        let missing: Vec<_> = self
            .state
            .sessions
            .values()
            .filter(|session| session.target_runtime.is_none())
            .map(|session| session.id.clone())
            .collect();
        for id in missing {
            let session = self.state.sessions.get_mut(&id).expect("collected session");
            match session.target_runtime_settings(&self.config) {
                Ok(runtime) => {
                    let runtime = runtime.into_owned();
                    session.target_runtime = crate::database::backfill_target_runtime(
                        &session.id,
                        &session.target_template_id,
                        &runtime,
                    )?;
                }
                Err(error) => {
                    tracing::warn!(session_id = %session.id, %error, "target access needs configuration repair")
                }
            }
        }
        Ok(())
    }

    /// Fill the machine on placements that have none: local placements by
    /// kind, SSH placements from the machine their target template names,
    /// when that machine is where the placement recorded itself to be. A
    /// placement whose template was removed or repointed, and every legacy
    /// EC2 placement, keeps no machine; migrate maps those by hand.
    fn backfill_machine_ids(&mut self) -> Result<()> {
        let templates = self
            .config
            .targets
            .keys()
            .filter_map(|id| {
                let machine_id = self.config.template_machine_id(id)?;
                let machine = self.config.machines.get(&machine_id)?;
                (!machine_id.is_local()).then(|| (id.clone(), (machine_id, machine.clone())))
            })
            .collect();
        for (session_id, machine_id) in crate::database::backfill_machine_ids(&templates)? {
            if let Some(session) = self.state.sessions.get_mut(&session_id) {
                session.machine_id.get_or_insert(machine_id);
            }
        }
        Ok(())
    }

    fn persist_session_state(&self, session_id: &str) -> Result<()> {
        match self.state.sessions.get(session_id) {
            Some(session) => crate::database::save_lifecycle_session(session),
            None => crate::database::delete_session(session_id),
        }
    }

    fn persist_session_transition_or_restore(
        &mut self,
        session_id: &str,
        previous: &SessionRecord,
        context: &'static str,
    ) -> Result<()> {
        persist_session_record_transition_or_restore(
            &mut self.state,
            session_id,
            previous,
            context,
            &crate::database::save_lifecycle_session,
        )
    }

    fn restore_prior_session_after_persistence_failure(
        &mut self,
        session_id: &str,
        previous: &SessionRecord,
        primary: anyhow::Error,
    ) -> anyhow::Error {
        restore_session_after_persistence_failure(
            &mut self.state,
            session_id,
            previous,
            primary,
            crate::database::save_lifecycle_session,
        )
    }

    /// Resolve an entered path on its owning host. Call only from background work.
    pub fn resolve_input_path(
        &self,
        target_id: &str,
        path: &Path,
        executor: &impl CommandExecutor,
    ) -> Result<PathBuf> {
        let target = self
            .config
            .targets
            .get(target_id)
            .context("Unknown path target")?;
        resolve_target_input_path(target, path, executor)
    }

    /// Verify a mount source on the host where Mjolnir will consume it, and report
    /// why copy-on-write would become read-only, if there is one.
    ///
    /// A failed capability probe leaves the editor without a downgrade reason.
    pub fn validate_mount_source(
        &self,
        target_id: &str,
        source: &Path,
        executor: &impl CommandExecutor,
    ) -> Result<Option<String>> {
        let target = self
            .config
            .targets
            .get(target_id)
            .with_context(|| format!("unknown target template {target_id:?}"))?;
        let exists = match target {
            TargetTemplate::LocalPodman { .. }
            | TargetTemplate::LocalDocker { .. }
            | TargetTemplate::AppleContainer { .. }
            | TargetTemplate::AwsEc2 { .. } => std::fs::metadata(source)
                .map(|metadata| metadata.is_dir())
                .or_else(|error| {
                    if error.kind() == std::io::ErrorKind::NotFound {
                        Ok(false)
                    } else {
                        Err(error)
                    }
                })
                .with_context(|| format!("inspect resource source {}", source.display()))?,
            TargetTemplate::SshPodman { ssh, .. }
            | TargetTemplate::SshDocker { ssh, .. }
            | TargetTemplate::SshAppleContainer { ssh, .. }
            | TargetTemplate::SshNitro { ssh, .. } => {
                targets::ssh_directory_exists(&SshTarget::from(ssh), source, executor)?
            }
            TargetTemplate::LocalBare | TargetTemplate::SshBare { .. } => {
                bail!("resource attachments are unsupported for bare targets")
            }
        };
        ensure!(
            exists,
            "source path {} does not exist or is not a directory",
            source.display()
        );
        Ok(self.forced_read_only_reason(target, source, executor))
    }

    /// Why the runtime cannot overlay this source.
    fn forced_read_only_reason(
        &self,
        target: &TargetTemplate,
        source: &Path,
        executor: &impl CommandExecutor,
    ) -> Option<String> {
        target.container()?;
        let target = backend::backend_target(target, None, Default::default()).ok()?;
        targets::overlay_read_only_reasons(&target, &[source.to_path_buf()], executor)
            .map_err(|error| {
                tracing::debug!(
                    source = %source.display(),
                    error = format!("{error:#}"),
                    "could not determine overlay support for a mount source"
                );
            })
            .ok()?
            .pop()?
    }

    pub fn register_session_with_resources(
        &mut self,
        profile_id: &str,
        bundle_id: &str,
        target_id: &str,
        title: impl Into<String>,
        options: SessionLaunchOptions,
    ) -> Result<String> {
        self.register_session_reporting_review(profile_id, bundle_id, target_id, title, options)
            .map(|registration| registration.id)
    }

    /// Register a session and report what registration decided about its
    /// review, so the caller tells the person instead of guessing from the
    /// stored record.
    pub fn register_session_reporting_review(
        &mut self,
        profile_id: &str,
        bundle_id: &str,
        target_id: &str,
        title: impl Into<String>,
        options: SessionLaunchOptions,
    ) -> Result<SessionRegistration> {
        self.register_session_with_executor(
            profile_id,
            bundle_id,
            target_id,
            title,
            options,
            &targets::CancellableProcessExecutor::with_timeout(std::time::Duration::from_secs(15)),
        )
    }

    fn register_session_with_executor(
        &mut self,
        profile_id: &str,
        bundle_id: &str,
        target_id: &str,
        title: impl Into<String>,
        options: SessionLaunchOptions,
        executor: &impl CommandExecutor,
    ) -> Result<SessionRegistration> {
        let options_oracle_explicit = options.oracle_choice.is_some();
        let SessionLaunchOptions {
            provider_key,
            remember_launch_choices,
            subagent_preference,
            remember_container_size,
            create_managed_worktree,
            at,
            branch,
            base,
            no_later_history,
            subagents,
            oracle,
            oracle_default,
            mut oracle_choice,
            review,
            no_project_memory,
            no_github_events,
            no_github_credentials,
            notifications_ignored,
            initial_prompt,
            workspace_id,
            additional_mounts,
            resource_allocation,
            project_directory,
            session_title_override,
        } = options;
        let launch_base = match base {
            Some(base) => {
                let base = base.trim();
                if base.is_empty() {
                    bail!("`base` must not be empty");
                }
                Some(base.to_owned())
            }
            None => None,
        };
        let branch = match branch {
            Some(branch) => {
                let branch = branch.trim();
                ensure!(!branch.is_empty(), "`branch` must not be empty");
                Some(branch.to_owned())
            }
            None => None,
        };
        if launch_base.is_some() && create_managed_worktree == Some(false) {
            bail!("`base` requires a managed worktree or a bundle session");
        }
        let session_title_override = match session_title_override {
            Some(title) => {
                Some(normalize_session_title(&title).context("session name cannot be empty")?)
            }
            None => None,
        };
        let profile = self.config.named_profile(profile_id)?;
        let template = self.config.ensure_target_enabled(target_id)?;
        let _ = template.is_yolo();
        if create_managed_worktree == Some(true) && !is_bare_project_target(template) {
            bail!("managed worktree creation requires a bare Git project");
        }
        if template.ssh_host_os().is_windows() {
            // Before any session record: a harness with no Windows launch
            // would otherwise fail only when the worker starts.
            mj_core::harness_runtime::windows_ambient_launch(
                profile.kind,
                mj_core::config::ExecutionPolicy::ConfiguredApprovals,
            )
            .map_err(|error| mj_core::refusal::Refusal::unusable(error.to_string()))?;
        }
        if template.ssh_host_os().is_windows() && (branch.is_some() || launch_base.is_some()) {
            return Err(mj_core::refusal::Refusal::unusable(
                "a Windows target runs in the selected checkout (managed clones are not yet \
                 supported, #1791), so `branch` and `base` cannot choose its starting revision",
            )
            .into());
        }
        if create_managed_worktree == Some(true) && template.ssh_host_os().is_windows() {
            return Err(mj_core::refusal::Refusal::unusable(
                "a managed clone is not yet supported on Windows targets (#1791); \
                 omit `create_managed_worktree` to run in the selected checkout",
            )
            .into());
        }
        if project_directory.is_some() != is_bare_project_target(template) {
            bail!("raw project directories require a bare target, and bare targets require one");
        }
        if let Some(path) = &project_directory {
            targets::validate_bare_project_path(template.ssh_host_os(), path)?;
        }
        let bundle = project_directory
            .is_none()
            .then(|| self.config.bundles.get(bundle_id))
            .flatten();
        if project_directory.is_none() && bundle.is_none() {
            bail!("unknown bundle {bundle_id:?}");
        }
        // `at` becomes an exact checkout of the bundle's primary repository,
        // which then owns the branch. Without it, the branch is an existing
        // one to check out.
        let (checkout, launch_branch) = match at {
            Some(at) => {
                let bundle = bundle.context("`at` requires a bundle-backed session")?;
                ensure!(
                    create_managed_worktree != Some(false),
                    "`at` requires an isolated workspace"
                );
                let mut checkout = mj_core::remote_git::ExactCheckout {
                    repository_id: bundle.primary_repo.clone(),
                    commit: at.trim().to_owned(),
                    branch,
                    no_later_history,
                };
                checkout.validate()?;
                checkout.commit.make_ascii_lowercase();
                (Some(checkout), None)
            }
            None => {
                ensure!(!no_later_history, "`no_later_history` requires `at`");
                (None, branch)
            }
        };
        let launch_base = if no_later_history {
            // The other repositories would start with their whole history.
            ensure!(
                bundle.is_some_and(|bundle| bundle.repositories.len() == 1),
                "`no_later_history` requires a single-repository bundle"
            );
            launch_base
                .map(|base| {
                    ensure!(
                        mj_core::remote_git::is_object_id(&base),
                        "with `no_later_history`, `base` must be a full commit object ID; the workspace has no remote branches or tags to name it by"
                    );
                    Ok(base.to_ascii_lowercase())
                })
                .transpose()?
        } else {
            launch_base
        };
        if profile.kind == mj_core::config::HarnessKind::Muse
            && (!additional_mounts.is_empty()
                || bundle.is_some_and(|bundle| bundle.repositories.len() > 1))
        {
            bail!(
                "{} ACP supports one workspace root; use a single-repository bundle without attached directories",
                profile.kind.display_name()
            );
        }
        let mut plain_directory = false;
        let (bundle_id, project) = if let Some(bundle) = bundle {
            let project = crate::project_catalog::snapshot(bundle, executor, true)?;
            let canonical = crate::database::store_catalog_project(bundle_id, &project, true)?;
            (canonical, Some(project))
        } else if let Some(directory) = project_directory.as_deref() {
            // A bare local session may run in any directory, including one
            // without a committed Git checkout; such a project is identified
            // by its path.
            // A remote bare session must still be a repository, and its
            // validation has already refused anything else.
            let (host, resolved) =
                crate::project_catalog::resolve_directory(template, directory, executor)?;
            plain_directory = resolved.plain_directory;
            let (id, project) =
                crate::project_catalog::accept_resolved_directory(host, directory, resolved)?;
            (id, Some(project))
        } else {
            (bundle_id.to_owned(), None)
        };
        // The choice is stored as requested. The automatic rules apply at
        // every launch; this reports what they do to this one.
        let review_notice = if let Some(notice) = worktree::direct_checkout_notice(template) {
            // The one notice a Windows session gets; it also says there is no review gate.
            Some(notice)
        } else {
            mj_core::review::settings::automatic_review_off(
                &self.config.review,
                review.as_ref(),
                plain_directory,
            )
            .map(mj_core::review::settings::AutomaticReviewOff::notice)
        };
        validate_resource_allocation(template, resource_allocation.as_ref())?;
        let selected_container_size =
            selected_host_container_size(template, resource_allocation.as_ref())
                .filter(|_| remember_container_size);
        if !additional_mounts.is_empty() && mount_history_host(template).is_none() {
            bail!("attached resources are unsupported for this target");
        }
        targets::validate_additional_mounts(&additional_mounts)?;
        let id = new_session_id()?;
        let now = now();
        let subagents = subagents
            .unwrap_or_else(|| mj_core::subagent::SubagentPolicy::default_for(profile.kind));
        let mut oracle_enabled = oracle.unwrap_or_else(|| {
            oracle_choice.is_some()
                || self
                    .state
                    .remembered_oracle_choice_for(profile_id, provider_key.as_deref())
                    .unwrap_or(oracle_default)
        });
        let mut oracle_notice = None;
        // Only an explicit request is turned off here; an implicit one keeps
        // the stored and remembered values for when a model is configured.
        if oracle_enabled
            && (oracle == Some(true) || options_oracle_explicit)
            && oracle_choice
                .as_ref()
                .is_none_or(|choice| choice.model.trim().is_empty())
            && !self.config.subagents.oracle_configured()
        {
            oracle_enabled = false;
            oracle_choice = None;
            oracle_notice = Some(mj_core::state::ORACLE_UNAVAILABLE_NOTICE.to_owned());
        }
        let record = SessionRecord {
            published_mirror_at_ms: None,
            lifecycle_generation_pinned: false,
            oracle_choice: oracle_choice.map(Box::new),
            oracle: oracle_enabled,
            notifications_ignored,
            project: project.map(std::sync::Arc::new),
            target_runtime: Some(
                mj_core::state::TargetRuntimeSettings::from_template_with_guardian(
                    template,
                    &self.config.guardian,
                )
                .into(),
            ),
            // The machine is recorded with the placement, which does not exist
            // yet; provisioning fills it in when it creates the target.
            machine_id: None,
            build_cache: None,
            create_managed_worktree,
            launch_base,
            launch_branch,
            checkout: checkout.map(Box::new),
            publication: None,
            subagents: Some(subagents),
            archived: false,
            // Recorded for every new session, container-backed or not, so a
            // later move into a container already knows the path its checkout
            // will occupy. Only sessions that predate per-session container
            // workspaces leave it unset.
            container_workspace: Some(targets::new_container_workspace(&id)?),
            id: id.clone(),
            workspace_id,
            title: title.into(),
            harness_kind: profile.kind,
            last_profile: profile_id.to_string(),
            staged_aws_profile: None,
            bundle_id,
            project_directory,
            managed_worktree: None,
            review: review.map(Box::new),
            // A Windows worker has no project-memory endpoint to sync.
            no_project_memory: no_project_memory || template.ssh_host_os().is_windows(),
            no_github_events,
            no_github_credentials: no_github_credentials || !self.config.github.session_credentials,
            target_template_id: target_id.to_string(),
            resource_allocation,
            additional_mounts: additional_mounts.clone(),
            state: SessionState::Provisioning,
            target: None,
            native_session_id: None,
            acp_session_title: None,
            session_title_override,
            created_at: now.clone(),
            updated_at: now,
            viewed_through_event_ordinal: 0,
            draft_input: initial_prompt.unwrap_or_default(),
            last_error: None,
            dismissed_failure: None,
            failure_generation: 0,
            last_checkpoint_error: None,
            checkpoint: None,
        };
        // Creation authors the whole record, so it writes the whole row. The
        // record reaches memory only once it is durable: a session this process
        // alone knows about is one the database can never resume or clean up.
        let saved = crate::database::save_new_session_with_preferences(
            &record,
            selected_container_size.clone(),
            crate::database::NewSessionPreferences {
                remember_launch_choices,
                remember_container_size,
                subagent_policy: subagent_preference,
                replace_oracle: oracle.is_some() || options_oracle_explicit,
                preference_key: provider_key.clone().filter(|_| remember_launch_choices),
            },
        )?;
        let policy = record.subagents.clone().unwrap_or_default();
        if let Some(key) = provider_key.filter(|_| remember_launch_choices) {
            if saved.subagent_policy {
                self.state
                    .last_subagent_policies
                    .insert(key.clone(), policy);
            }
            if saved.oracle {
                self.state.last_oracle_choices.insert(key, record.oracle);
            }
        }
        self.state.environment_owners.insert(id.clone(), id.clone());
        self.state.sessions.insert(id.clone(), record);
        if let Some((host, size)) = selected_container_size {
            self.state.remember_container_size(&host, size);
        }
        if let Some(host) = mount_history_host(template) {
            // Mount history only seeds the attach dialog's suggestions. The
            // session row is already committed, so a failed suggestion write is
            // reported rather than turned into a failed registration.
            match crate::database::remember_mount_sources(host, &additional_mounts) {
                Ok(()) => self.state.remember_mount_sources(host, &additional_mounts),
                Err(error) => tracing::warn!(
                    session_id = id,
                    error = format!("{error:#}"),
                    "could not remember the attached resource directories for later suggestions"
                ),
            }
        }
        Ok(SessionRegistration {
            id,
            review_notice,
            oracle_notice,
        })
    }

    pub fn rename_session(&mut self, session_id: &str, title: &str) -> Result<String> {
        let title = normalize_session_title(title).context("session name cannot be empty")?;
        ensure!(
            self.state.sessions.contains_key(session_id),
            "unknown session {session_id}"
        );
        let updated_at = now();
        crate::database::set_session_title_override(session_id, &title, &updated_at)?;
        let record = self
            .state
            .sessions
            .get_mut(session_id)
            .expect("session was checked before updating its title");
        record.session_title_override = Some(title.clone());
        record.updated_at = updated_at;
        Ok(title)
    }

    /// Change only whether the session raises notifications. Archiving-style
    /// display preference: the durable write and the in-memory record move
    /// together, and nothing else about the session is rewritten.
    pub fn set_session_notifications_ignored(
        &mut self,
        session_id: &str,
        ignored: bool,
    ) -> Result<()> {
        ensure!(
            self.state.sessions.contains_key(session_id),
            "unknown session {session_id}"
        );
        crate::database::set_session_notifications_ignored(session_id, ignored)?;
        self.state
            .sessions
            .get_mut(session_id)
            .expect("session was checked before updating its flag")
            .notifications_ignored = ignored;
        Ok(())
    }

    /// Move a session, and the sub-agents under it, to another workspace.
    /// Returns how many sessions moved.
    pub fn set_session_workspace(&mut self, session_id: &str, workspace_id: &str) -> Result<usize> {
        ensure!(
            self.state.sessions.contains_key(session_id),
            "unknown session {session_id}"
        );
        let mut ids = vec![session_id.to_owned()];
        ids.extend(
            self.state
                .subagents
                .values()
                .filter(|child| child.parent_session_id == session_id)
                .map(|child| child.child_session_id.clone()),
        );
        crate::database::set_sessions_workspace(&ids, workspace_id)?;
        for id in &ids {
            if let Some(record) = self.state.sessions.get_mut(id) {
                record.workspace_id = workspace_id.to_owned();
            }
        }
        Ok(ids.len())
    }

    pub fn rename_profile_id(&mut self, old_id: &str, new_id: &str) -> Result<()> {
        mj_core::config::validate_id("profile", new_id)?;
        if old_id == new_id {
            ensure!(
                self.config.profiles.contains_key(old_id),
                "unknown profile {old_id:?}"
            );
            return Ok(());
        }
        // Serialize config replacement and row migration with dependent installs.
        let (_, config_owner) = Config::load_locked()?;
        let journal = ConfigRenameJournal {
            kind: ConfigRenameKind::Profile,
            old_id: old_id.to_owned(),
            new_id: new_id.to_owned(),
        };
        write_config_rename_journal(&journal)?;
        let (config, ()) = match Config::update_locked(&config_owner, |config| {
            ensure!(
                config.profiles.contains_key(old_id),
                "unknown profile {old_id:?}"
            );
            ensure!(
                !config.profiles.contains_key(new_id),
                "profile {new_id:?} already exists"
            );
            let profile = config
                .profiles
                .remove(old_id)
                .expect("profile was checked in the transaction");
            config.profiles.insert(new_id.to_owned(), profile);
            Ok(())
        }) {
            Ok(result) => result,
            Err(error) => {
                remove_config_rename_journal()
                    .context("remove profile rename journal after config save failed")?;
                return Err(error).context("save renamed profile configuration");
            }
        };
        self.config = config;
        mj_core::test_hooks::reach_test_hook("config_replacement_before_reference_migration")?;
        if let Err(error) = crate::database::rename_profile_references(old_id, new_id) {
            let restore = Config::update_locked(&config_owner, |config| {
                let profile = config
                    .profiles
                    .remove(new_id)
                    .with_context(|| format!("renamed profile {new_id:?} is missing"))?;
                ensure!(
                    !config.profiles.contains_key(old_id),
                    "cannot restore profile rename: both {old_id:?} and {new_id:?} exist"
                );
                config.profiles.insert(old_id.to_owned(), profile);
                Ok(())
            });
            let restored = match restore {
                Ok((config, ())) => config,
                Err(restore_error) => {
                    return Err(error).context(format!(
                        "rename profile references; additionally failed to restore config: {restore_error:#}"
                    ));
                }
            };
            self.config = restored;
            if let Err(restore_error) = remove_config_rename_journal() {
                return Err(error).context(format!(
                    "rename profile references; additionally failed to remove rename journal: {restore_error:#}"
                ));
            }
            return Err(error).context("rename profile references");
        }
        let affected: Vec<_> = self
            .state
            .sessions
            .values()
            .filter(|session| session.last_profile == old_id)
            .map(|session| session.id.clone())
            .collect();
        for id in affected {
            self.state
                .sessions
                .get_mut(&id)
                .expect("collected session")
                .last_profile = new_id.to_owned();
        }
        if let Some(oracle) = self.state.last_oracle_choices.remove(old_id) {
            self.state
                .last_oracle_choices
                .insert(new_id.to_owned(), oracle);
        }
        if let Some(policy) = self.state.last_subagent_policies.remove(old_id) {
            self.state
                .last_subagent_policies
                .insert(new_id.to_owned(), policy);
        }
        remove_config_rename_journal()?;
        Ok(())
    }

    pub fn rename_target_id(&mut self, old_id: &str, new_id: &str) -> Result<()> {
        mj_core::config::validate_id("target template", new_id)?;
        if old_id == new_id {
            ensure!(
                self.config.targets.contains_key(old_id),
                "unknown target {old_id:?}"
            );
            return Ok(());
        }
        let (_, config_owner) = Config::load_locked()?;
        let journal = ConfigRenameJournal {
            kind: ConfigRenameKind::Target,
            old_id: old_id.to_owned(),
            new_id: new_id.to_owned(),
        };
        write_config_rename_journal(&journal)?;
        let (config, ()) = match Config::update_locked(&config_owner, |config| {
            ensure!(
                config.targets.contains_key(old_id),
                "unknown target {old_id:?}"
            );
            ensure!(
                !config.targets.contains_key(new_id),
                "target {new_id:?} already exists"
            );
            let target = config
                .targets
                .remove(old_id)
                .expect("target was checked in the transaction");
            config.targets.insert(new_id.to_owned(), target);
            // A runtime switched off stays off under its new name.
            if config.disabled_targets.remove(old_id) {
                config.disabled_targets.insert(new_id.to_owned());
            }
            Ok(())
        }) {
            Ok(result) => result,
            Err(error) => {
                remove_config_rename_journal()
                    .context("remove target rename journal after config save failed")?;
                return Err(error).context("save renamed target configuration");
            }
        };
        self.config = config;
        mj_core::test_hooks::reach_test_hook("config_replacement_before_reference_migration")?;
        if let Err(error) = crate::database::rename_target_references(old_id, new_id) {
            let restore = Config::update_locked(&config_owner, |config| {
                let target = config
                    .targets
                    .remove(new_id)
                    .with_context(|| format!("renamed target {new_id:?} is missing"))?;
                ensure!(
                    !config.targets.contains_key(old_id),
                    "cannot restore target rename: both {old_id:?} and {new_id:?} exist"
                );
                config.targets.insert(old_id.to_owned(), target);
                Ok(())
            });
            let restored = match restore {
                Ok((config, ())) => config,
                Err(restore_error) => {
                    return Err(error).context(format!(
                        "rename target references; additionally failed to restore config: {restore_error:#}"
                    ));
                }
            };
            self.config = restored;
            if let Err(restore_error) = remove_config_rename_journal() {
                return Err(error).context(format!(
                    "rename target references; additionally failed to remove rename journal: {restore_error:#}"
                ));
            }
            return Err(error).context("rename target references");
        }
        let affected: Vec<_> = self
            .state
            .sessions
            .values()
            .filter(|session| session.target_template_id == old_id)
            .map(|session| session.id.clone())
            .collect();
        for id in affected {
            self.state
                .sessions
                .get_mut(&id)
                .expect("collected session")
                .target_template_id = new_id.to_owned();
        }
        remove_config_rename_journal()?;
        Ok(())
    }

    /// Finish a profile/target id rename interrupted between the atomic config
    /// replacement and SQLite transaction. Each step is idempotent, so a
    /// second crash leaves the same intent available for the next startup.
    pub fn recover_config_id_rename() -> Result<bool> {
        let path = config_rename_journal_path();
        let body = match fs::read(&path) {
            Ok(body) => body,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(false),
            Err(error) => return Err(error).context(format!("read {}", path.display())),
        };
        let journal: ConfigRenameJournal =
            serde_json::from_slice(&body).with_context(|| format!("parse {}", path.display()))?;
        match journal.kind {
            ConfigRenameKind::Profile => {
                Config::update(|config| {
                    finish_config_map_rename(
                        &mut config.profiles,
                        &journal.old_id,
                        &journal.new_id,
                        "profile",
                    )?;
                    Ok(())
                })?;
                crate::database::rename_profile_references(&journal.old_id, &journal.new_id)?;
            }
            ConfigRenameKind::Target => {
                // The file's own entries, not `Config::update`'s view: that one
                // adds the standard local targets, so after a built-in id such
                // as `localhost` was renamed away, its default would reappear
                // beside the new id and read as a rename that cannot finish.
                Config::update_to(&mj_core::config::config_path(), |config| {
                    finish_config_map_rename(
                        &mut config.targets,
                        &journal.old_id,
                        &journal.new_id,
                        "target",
                    )?;
                    Ok(())
                })?;
                crate::database::rename_target_references(&journal.old_id, &journal.new_id)?;
            }
        }
        remove_config_rename_journal()?;
        Ok(true)
    }

    pub fn validate_session_container_settings(
        &self,
        session_id: &str,
        resource_allocation: Option<&SessionResourceAllocation>,
        additional_mounts: &[targets::AdditionalMount],
        executor: &impl CommandExecutor,
    ) -> Result<()> {
        let session = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?;
        // A directory the runtime cannot find is created by Docker, owned by
        // root, when the container is recreated (launch finding J-24). Check
        // each newly attached source where the container will read it: on
        // this host for a local runtime, over the machine's connection for an
        // SSH one. A directory already attached was checked when it was
        // added, and a size change must not fail because it has since gone.
        for mount in additional_mounts {
            if session
                .additional_mounts
                .iter()
                .any(|attached| attached.source == mount.source)
            {
                continue;
            }
            self.validate_mount_source(&session.target_template_id, &mount.source, executor)?;
        }
        let template = self
            .config
            .targets
            .get(&session.target_template_id)
            .context("session target template is missing")?;
        backend::validate_resource_allocation(template, resource_allocation)?;
        if resource_allocation != session.resource_allocation.as_ref()
            && let Some(allocation) = resource_allocation
        {
            allocation.validate_minimum_useful_container()?;
        }
        targets::validate_additional_mounts(additional_mounts)
    }

    /// Record the per-session container size overrides and attached
    /// directories. Nothing is applied to a running container: the values are
    /// read the next time the session's container is created.
    pub fn update_session_container_settings(
        &mut self,
        session_id: &str,
        resource_allocation: Option<SessionResourceAllocation>,
        additional_mounts: Vec<targets::AdditionalMount>,
        mount_history: Option<Vec<std::path::PathBuf>>,
        executor: &impl CommandExecutor,
    ) -> Result<()> {
        self.validate_session_container_settings(
            session_id,
            resource_allocation.as_ref(),
            &additional_mounts,
            executor,
        )?;
        let _admission =
            crate::upgrade::activity_unless_draining("save deferred container settings")?;
        self.save_validated_session_container_settings(
            session_id,
            resource_allocation,
            additional_mounts,
            mount_history,
        )
    }

    /// Persist settings after validation. The caller holds upgrade admission.
    pub fn save_validated_session_container_settings(
        &mut self,
        session_id: &str,
        resource_allocation: Option<SessionResourceAllocation>,
        additional_mounts: Vec<targets::AdditionalMount>,
        mount_history: Option<Vec<std::path::PathBuf>>,
    ) -> Result<()> {
        let record = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?;
        let host = self
            .config
            .targets
            .get(&record.target_template_id)
            .and_then(mj_core::config::mount_history_host);
        let updated_at = now();
        crate::database::set_session_container_settings(
            session_id,
            resource_allocation.as_ref(),
            &additional_mounts,
            &updated_at,
        )?;
        if let Some(host) = host {
            // The dialog owns the suggestion list, so forgetting a directory
            // there has to survive the mounts being remembered right after.
            if let Some(history) = mount_history {
                crate::database::replace_mount_history(host, &history)?;
                self.state.mount_history.insert(host.to_owned(), history);
            }
            crate::database::remember_mount_sources(host, &additional_mounts)?;
            self.state.remember_mount_sources(host, &additional_mounts);
        }
        let record = self
            .state
            .sessions
            .get_mut(session_id)
            .expect("session was checked before updating its container settings");
        record.resource_allocation = resource_allocation;
        record.additional_mounts = additional_mounts;
        record.updated_at = updated_at;
        Ok(())
    }
}

fn config_rename_journal_path() -> PathBuf {
    mj_core::config::DataLayout::current().config_rename_journal()
}

fn write_config_rename_journal(journal: &ConfigRenameJournal) -> Result<()> {
    let path = config_rename_journal_path();
    let body = serde_json::to_vec(journal).context("serialize config rename journal")?;
    atomic_write(&path, &body).with_context(|| format!("write {}", path.display()))
}

fn remove_config_rename_journal() -> Result<()> {
    let path = config_rename_journal_path();
    match fs::remove_file(&path) {
        Ok(()) => Ok(()),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(error) => Err(error).with_context(|| format!("remove {}", path.display())),
    }
}

fn finish_config_map_rename<T>(
    entries: &mut BTreeMap<String, T>,
    old_id: &str,
    new_id: &str,
    kind: &str,
) -> Result<()> {
    if let Some(entry) = entries.remove(old_id) {
        ensure!(
            !entries.contains_key(new_id),
            "cannot recover {kind} rename: both {old_id:?} and {new_id:?} exist"
        );
        entries.insert(new_id.to_owned(), entry);
    } else {
        ensure!(
            entries.contains_key(new_id),
            "cannot recover {kind} rename: neither {old_id:?} nor {new_id:?} exists"
        );
    }
    Ok(())
}

/// Resolve the login home on a configured machine, for the Settings screen's
/// path fields. A machine, not a runtime, is what owns a home directory.
pub fn resolve_machine_input_path(
    machine: &mj_core::config::Machine,
    path: &Path,
    executor: &impl CommandExecutor,
) -> Result<PathBuf> {
    if !mj_core::path_input::needs_home(path)? {
        return Ok(path.to_path_buf());
    }
    // An EC2 instance does not exist until a session starts, so the only home
    // this screen can resolve is this machine's.
    let host = cache_host::CacheHost::for_path_machine(machine)?;
    mj_core::path_input::expand_home(path, Some(&host.home(executor)?))
}

fn now() -> String {
    Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Secs, true)
}

fn restore_session_after_persistence_failure(
    state: &mut State,
    session_id: &str,
    previous: &SessionRecord,
    primary: anyhow::Error,
    persist: impl FnOnce(&SessionRecord) -> Result<()>,
) -> anyhow::Error {
    state
        .sessions
        .insert(session_id.to_owned(), previous.clone());
    let restored = state
        .sessions
        .get(session_id)
        .expect("restored session record disappeared");
    match persist(restored) {
        Ok(()) => primary,
        Err(error) => primary.context(format!(
            "restored prior session state in memory, but failed to persist the rollback: {error:#}"
        )),
    }
}

fn persist_session_record_transition_or_restore(
    state: &mut State,
    session_id: &str,
    previous: &SessionRecord,
    context: &'static str,
    persist: &impl Fn(&SessionRecord) -> Result<()>,
) -> Result<()> {
    let result = persist(
        state
            .sessions
            .get(session_id)
            .expect("checkpoint session disappeared before persistence"),
    );
    match result {
        Ok(()) => Ok(()),
        Err(error) => Err(restore_session_after_persistence_failure(
            state,
            session_id,
            previous,
            error.context(context),
            persist,
        )),
    }
}

pub fn config_only_controller(config: Config) -> Controller {
    Controller {
        config,
        state: State::default(),
    }
}

#[cfg(test)]
mod tests;

#[cfg(target_os = "linux")]
#[doc(hidden)]
pub use mbx::install::MBX_TEST_RELEASE_URL;
