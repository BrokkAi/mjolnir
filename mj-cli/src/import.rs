//! Adopting a native coding-agent session as a stopped Mjolnir session.
//!
//! One implementation serves every harness: the `mj import <harness>`
//! subcommands differ only in which agent home they read and what they call the
//! session file, and the dashboard's background import runs the same steps with
//! progress reporting and cancellation.

use std::collections::HashMap;
use std::io::{self, IsTerminal};
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant, SystemTime};

use anyhow::{Context, Result, bail, ensure};
use clap::{ArgGroup, Args, Subcommand};
use mj_core::config::{Config, HarnessKind};
use mj_core::state::{SessionRecord, State};

use mj_controller::controller::Controller;
use mj_controller::import::{
    BundleResolution, ClaudeSessionSelection, ClaudeTranscript, ImportArchiveProgress,
    ImportControl, ImportedClaudeSession, NativeImportRequest, NativeScanCache, SessionEditTargets,
    import_native_session, import_safety_issues, locate_native_session, native_source_file,
    native_source_import_issue, read_native_transcript, resolve_bundle, scan_native_sessions,
    session_edit_targets,
};
use mj_tui::{ImportProfileOption, ImportScan, ImportSessionOption};

const IMPORT_CANCELLED_MESSAGE: &str = "Import cancelled; no Mjolnir files were changed.";
const DIRTY_IMPORT_WARNING: &str = "These Git checkouts have uncommitted changes:";
const IMPORT_RUNTIME_CONTEXT: &str = "import persistence requires the Mjolnir async runtime";

#[derive(Debug, Args)]
pub(crate) struct ImportArgs {
    #[command(subcommand)]
    command: ImportCommand,
}

#[derive(Debug, Subcommand)]
enum ImportCommand {
    /// Import a session created by vanilla Claude Code.
    Claude(NativeImportArgs),
    /// Import a session created by vanilla Codex.
    Codex(NativeImportArgs),
    /// Import a session created by vanilla Kimi Code.
    Kimi(NativeImportArgs),
    /// Import a session created by vanilla Grok Build.
    Grok(NativeImportArgs),
    /// Import a session created by Muse Code.
    Muse(NativeImportArgs),
    /// Import a session from Antigravity CLI.
    #[command(visible_alias = "agy")]
    Antigravity(NativeImportArgs),
    /// Import a session from OpenCode.
    #[command(name = "opencode")]
    OpenCode(NativeImportArgs),
    /// Import a session from dsh-acp.
    Dsh(NativeImportArgs),
}

/// The arguments every `mj import <harness>` subcommand takes. The harness is
/// the subcommand name, so the remaining options are shared.
#[derive(Debug, Args)]
#[command(group(
    ArgGroup::new("import-session-selection")
        .required(true)
        .args(["session", "latest"])
))]
pub(crate) struct NativeImportArgs {
    /// Native session UUID to import.
    #[arg(long)]
    session: Option<String>,
    /// Import the most recently modified session.
    #[arg(long)]
    latest: bool,
    /// Daemon profile to associate with the session. Needed when several
    /// enabled profiles run this harness.
    #[arg(long)]
    profile: Option<String>,
    /// Existing configured bundle to associate with the imported session.
    #[arg(long)]
    bundle: Option<String>,
    /// Project directory on the daemon host (defaults to the recorded directory).
    #[arg(long)]
    path: Option<PathBuf>,
    /// Title displayed in Mjolnir's dashboard.
    #[arg(long)]
    title: Option<String>,
    /// Proceed after acknowledging dirty detected Git roots.
    #[arg(long = "allow-dirty", visible_alias = "allow-dirty-local")]
    allow_dirty_local: bool,
    /// Proceed after acknowledging edited non-Git or scratch directories will be omitted.
    #[arg(long)]
    allow_omitted_non_git: bool,
    /// Reviewer model and optional effort; final colon suffix is effort only for known efforts (minimal, low, medium, high, xhigh, max); trailing colon escapes it. Repeat up to three times.
    #[arg(long = "reviewer", value_name = "MODEL[:EFFORT]")]
    reviewers: Vec<String>,
    /// Whether the imported session is reviewed before push (`push`) or not
    /// (`off`). Omitted follows `[review]`: review runs when reviewers are
    /// configured.
    #[arg(long, value_name = "off|push")]
    review: Option<String>,
    #[command(flatten)]
    pub(crate) workspace: crate::WorkspaceName,
}

impl ImportArgs {
    /// The workspace named with the command.
    pub(crate) fn workspace(&self) -> &crate::WorkspaceName {
        match &self.command {
            ImportCommand::Claude(args)
            | ImportCommand::Codex(args)
            | ImportCommand::Kimi(args)
            | ImportCommand::Grok(args)
            | ImportCommand::Muse(args)
            | ImportCommand::Antigravity(args)
            | ImportCommand::OpenCode(args)
            | ImportCommand::Dsh(args) => &args.workspace,
        }
    }
}

impl ImportCommand {
    /// The harness the subcommand names, and the arguments it took.
    fn split(self) -> (HarnessKind, NativeImportArgs) {
        match self {
            ImportCommand::Claude(args) => (HarnessKind::Claude, args),
            ImportCommand::Codex(args) => (HarnessKind::Codex, args),
            ImportCommand::Kimi(args) => (HarnessKind::Kimi, args),
            ImportCommand::Grok(args) => (HarnessKind::Grok, args),
            ImportCommand::Muse(args) => (HarnessKind::Muse, args),
            ImportCommand::Antigravity(args) => (HarnessKind::Antigravity, args),
            ImportCommand::OpenCode(args) => (HarnessKind::OpenCode, args),
            ImportCommand::Dsh(args) => (HarnessKind::Dsh, args),
        }
    }
}

pub(crate) fn import(args: ImportArgs, workspace_id: &str) -> Result<()> {
    let (harness, args) = args.command.split();
    let config = daemon_config()?;
    let source = import_source(&config, harness, args.profile.as_deref())?;
    import_native(harness, args, &source, workspace_id, &config).map(|_| ())
}

/// Read the configuration from the daemon that owns it. Import runs on a
/// blocking task inside the runtime, so this can wait for the daemon.
fn daemon_config() -> Result<Config> {
    mj_core::runtime::block_on(async { crate::daemon::connect_or_start().await?.config().await })?
}

/// Placement is reported by its owner. The connector must also exclude SSH.
pub(crate) fn daemon_shares_this_machine() -> Result<bool> {
    mj_core::runtime::block_on(async {
        let mut client = crate::daemon::connect_or_start().await?;
        if client
            .connector()
            .is_some_and(|connector| connector.is_ssh())
        {
            return Ok(false);
        }
        Ok(matches!(
            client.identity().await?.placement,
            crate::daemon::DaemonPlacement::Host
        ))
    })?
}

pub(crate) fn client_native_homes(
    harness: HarnessKind,
    configured: Option<&std::path::Path>,
    shares_machine: bool,
) -> Result<Vec<PathBuf>> {
    let mut homes = vec![harness_config_home(harness)?];
    if shares_machine
        && let Some(home) = configured
        && !homes.iter().any(|path| path == home)
    {
        homes.push(home.to_owned());
    }
    Ok(homes)
}

fn locate_client_native_session(
    harness: HarnessKind,
    homes: Vec<PathBuf>,
    selection: &ClaudeSessionSelection,
) -> Result<(PathBuf, mj_controller::import::LocatedNativeSession)> {
    let mut candidates = Vec::new();
    let mut errors = Vec::new();
    for home in homes {
        match locate_native_session(harness, &home, selection) {
            Ok(located) => candidates.push((home, located)),
            Err(error) => errors.push(format!("{}: {error:#}", home.display())),
        }
    }
    candidates.sort_by_key(|(_, located)| located.modified_at);
    candidates
        .pop()
        .with_context(|| format!("no importable native session: {}", errors.join("; ")))
}

/// Where one import reads its session from.
#[derive(Debug, PartialEq, Eq)]
struct ImportSource {
    /// The daemon profile used for registration, when one is.
    profile_id: Option<String>,
    home: PathBuf,
}

/// Select the default client home and registration profile; local profile homes are added by client_native_homes.
fn import_source(
    config: &Config,
    harness: HarnessKind,
    requested: Option<&str>,
) -> Result<ImportSource> {
    if let Some(profile_id) = requested {
        let profile = config.named_profile(profile_id)?;
        ensure!(
            profile.kind == harness,
            "profile {profile_id:?} runs {}, not {}",
            profile.kind.display_name(),
            harness.display_name()
        );
        return Ok(ImportSource {
            profile_id: Some(profile_id.to_owned()),
            home: harness_config_home(harness)?,
        });
    }
    let candidates: Vec<(&String, &mj_core::config::HarnessProfile)> = config
        .profiles
        .iter()
        .filter(|(_, profile)| profile.enabled && profile.kind == harness)
        .collect();
    match candidates.as_slice() {
        [] => Ok(ImportSource {
            profile_id: None,
            home: harness_config_home(harness)?,
        }),
        [(profile_id, _)] => Ok(ImportSource {
            profile_id: Some((*profile_id).clone()),
            home: harness_config_home(harness)?,
        }),
        several => bail!(
            "several profiles run {}; select the registration profile with --profile: {}",
            harness.display_name(),
            several
                .iter()
                .map(|(profile_id, _)| profile_id.as_str())
                .collect::<Vec<_>>()
                .join(", ")
        ),
    }
}

/// Resolve the indexed source when its home is available on this machine.
fn indexed_import_source(
    config: &Config,
    harness: HarnessKind,
    indexed_path: &std::path::Path,
    default_home: PathBuf,
    shares_machine: bool,
) -> ImportSource {
    let mut source = ImportSource {
        profile_id: None,
        home: default_home,
    };
    if !shares_machine {
        return source;
    }

    let file = native_source_file(harness, indexed_path);
    for (id, profile) in config
        .enabled_profiles()
        .filter(|(_, profile)| profile.kind == harness)
    {
        let root = harness
            .nested_data_dir(&profile.home)
            .unwrap_or_else(|| profile.home.clone());
        let contains =
            file.starts_with(&root) || root.canonicalize().is_ok_and(|root| file.starts_with(root));
        if contains {
            return ImportSource {
                profile_id: Some(id.to_owned()),
                home: profile.home.clone(),
            };
        }
    }

    if harness == HarnessKind::Dsh
        && native_source_import_issue(harness, file).is_none()
        && let Some(data_dir) = file.parent().and_then(std::path::Path::parent)
        && !data_dir.as_os_str().is_empty()
    {
        source.home = data_dir.to_owned();
    }
    source
}

/// Adopt one named native session, answering with the Mjolnir session id the
/// import produced, or `None` when the person declined the safety prompt.
pub(crate) fn import_named_native_session(
    harness: HarnessKind,
    native_session_id: String,
    indexed_path: &std::path::Path,
    workspace_id: &str,
) -> Result<Option<String>> {
    let config = daemon_config()?;
    let source = indexed_import_source(
        &config,
        harness,
        indexed_path,
        harness_config_home(harness)?,
        daemon_shares_this_machine()?,
    );
    import_native(
        harness,
        NativeImportArgs {
            session: Some(native_session_id),
            latest: false,
            profile: None,
            bundle: None,
            path: None,
            title: None,
            allow_dirty_local: false,
            allow_omitted_non_git: false,
            reviewers: Vec::new(),
            review: None,
            workspace: crate::WorkspaceName::default(),
        },
        &source,
        workspace_id,
        &config,
    )
}

/// How the CLI names a harness while it reports what it selected.
const fn import_label(harness: HarnessKind) -> &'static str {
    match harness {
        HarnessKind::Claude => "Claude",
        HarnessKind::Codex => "Codex",
        HarnessKind::Kimi => "Kimi",
        HarnessKind::Grok => "Grok Build",
        HarnessKind::Muse => "Muse Code",
        HarnessKind::MuseNative => "Muse Code (native)",
        HarnessKind::OpenCode => "OpenCode",
        HarnessKind::Dsh => "DSH",
        HarnessKind::Antigravity => "Antigravity",
        HarnessKind::Mcode => "MiniMax Code",
    }
}

/// Where a harness keeps the sessions Mjolnir may read. Never modified.
pub(crate) fn harness_config_home(harness: HarnessKind) -> Result<PathBuf> {
    mj_controller::import::harness_config_home(harness)
}

/// Adopt one native session from the command line. Every harness takes these
/// same steps; only the locator and the importer bound in [`LocatedImport`]
/// differ.
fn import_native(
    harness: HarnessKind,
    args: NativeImportArgs,
    source: &ImportSource,
    workspace_id: &str,
    config: &Config,
) -> Result<Option<String>> {
    let review = crate::api_commands::session_review(args.review.as_deref(), &args.reviewers)?;
    let mut config = config.clone();
    let selection = match args.session {
        Some(session) => ClaudeSessionSelection::NativeSessionId(session),
        None => ClaudeSessionSelection::Latest,
    };
    let mut homes = client_native_homes(
        harness,
        source
            .profile_id
            .as_ref()
            .and_then(|id| config.profiles.get(id))
            .map(|profile| profile.home.as_path()),
        daemon_shares_this_machine()?,
    )?;
    homes[0] = source.home.clone();
    let (home, located) = locate_client_native_session(harness, homes, &selection)?;
    // Printed before anything is read or written, so a `--latest` that picked
    // the wrong session is seen before it is imported.
    println!(
        "Selected {} session {} at {}{}",
        import_label(harness),
        located.native_session_id,
        native_source_file(harness, &located.source_path).display(),
        match &source.profile_id {
            Some(profile_id) => format!(" (profile {profile_id})"),
            None => String::new(),
        }
    );
    let transcript = read_native_transcript(harness, &located.source_path)?;
    println!("Original cwd: {}", transcript.cwd.display());

    // Import only adds its session; the daemon persists it. The store is the
    // daemon's alone.
    let mut state = State::default();
    let targets = session_edit_targets(&transcript, &home)?;
    if !confirm_import_safety(&targets, args.allow_dirty_local, args.allow_omitted_non_git)? {
        println!("{IMPORT_CANCELLED_MESSAGE}");
        return Ok(None);
    }
    // Resolve the bundle against the daemon's configuration. The daemon
    // writes a synthesized one with the session, so the client never edits
    // the configuration file.
    let (bundle_id, bundle) =
        resolve_import_bundle(&mut config, &transcript, &targets, args.bundle.as_deref())?;
    let archive_directory = tempfile::tempdir().context("create import staging directory")?;
    let imported = import_native_session(
        &config,
        &mut state,
        NativeImportRequest {
            daemon_project_root: args.path.as_deref(),
            harness,
            harness_home: &home,
            native_session_id: &located.native_session_id,
            source_path: &located.source_path,
            transcript: &transcript,
            bundle_id: &bundle_id,
            profile_id: source.profile_id.as_deref(),
            title: args.title.as_deref(),
            archive_directory: archive_directory.path(),
        },
        None,
    )?;
    let session = state
        .sessions
        .get_mut(&imported.session_id)
        .context("import did not add its session to controller state")?;
    session.workspace_id = workspace_id.to_owned();
    let (review, review_notice) = import_review(&config, review);
    session.review = review.map(Box::new);
    persist_imported_session(
        session,
        imported
            .remapped_bundle
            .clone()
            .or(bundle)
            .map(|bundle| crate::daemon::ImportedBundle {
                bundle_id: imported.bundle_id.clone(),
                bundle,
            }),
    )?;
    println!("{}", import_success_message(&imported));
    if let Some(notice) = review_notice {
        crate::api_commands::write_start_notice(std::io::stderr().lock(), notice)?;
    }
    Ok(Some(imported.session_id))
}

/// The choice is stored as requested; the automatic rules apply at every
/// launch, and this reports what they do to this one.
fn import_review(
    config: &Config,
    review: Option<mj_core::config::SessionReview>,
) -> (Option<mj_core::config::SessionReview>, Option<&'static str>) {
    let notice =
        mj_core::review::settings::automatic_review_off(&config.review, review.as_ref(), false)
            .map(mj_core::review::settings::AutomaticReviewOff::notice);
    (review, notice)
}

#[cfg(test)]
mod import_review_tests {
    use super::*;

    #[test]
    fn explicit_import_review_without_reviewers_reports_session_review_off() {
        let config = Config::default();
        let (review, notice) = import_review(
            &config,
            Some(mj_core::config::SessionReview::Push { reviewers: None }),
        );
        assert_eq!(
            review,
            Some(mj_core::config::SessionReview::Push { reviewers: None })
        );
        assert_eq!(
            notice,
            Some(mj_core::review::settings::NO_REVIEWERS_REVIEW_OFF)
        );
        let mut output = Vec::new();
        crate::api_commands::write_start_notice(&mut output, notice.unwrap()).unwrap();
        assert_eq!(
            String::from_utf8(output).unwrap(),
            format!("{}\n", mj_core::review::settings::NO_REVIEWERS_REVIEW_OFF)
        );
    }
}

fn import_success_message(imported: &ImportedClaudeSession) -> String {
    format!(
        "Imported {} as Mjolnir session {} (bundle {})",
        imported.native_session_id, imported.session_id, imported.bundle_id
    )
}

fn resolve_import_bundle(
    config: &mut Config,
    transcript: &ClaudeTranscript,
    targets: &SessionEditTargets,
    requested_bundle: Option<&str>,
) -> Result<(String, Option<mj_core::config::ProjectBundle>)> {
    match resolve_bundle(config, &transcript.cwd, targets, requested_bundle)? {
        BundleResolution::Existing(bundle_id) => Ok((bundle_id, None)),
        BundleResolution::Synthesized { id, bundle } => {
            config.bundles.insert(id.clone(), bundle.clone());
            Ok((id, Some(bundle)))
        }
    }
}

fn confirm_import_safety(
    targets: &SessionEditTargets,
    allow_dirty: bool,
    allow_omitted_non_git: bool,
) -> Result<bool> {
    let issues = import_safety_issues(targets)?;
    let needs_dirty = !issues.dirty_git_roots.is_empty() && !allow_dirty;
    let needs_omitted = !issues.omitted_non_git_dirs.is_empty() && !allow_omitted_non_git;
    let needs_scratch = !issues.scratch_git_roots.is_empty() && !allow_omitted_non_git;
    if !needs_dirty && !needs_omitted && !needs_scratch {
        return Ok(true);
    }
    if needs_dirty {
        eprintln!("{DIRTY_IMPORT_WARNING}");
        for (root, summary) in &issues.dirty_git_roots {
            eprintln!("  {} — {summary}", root.display());
        }
    }
    if needs_omitted {
        eprintln!("These edited directories are outside Git and cannot be included:");
        for directory in &issues.omitted_non_git_dirs {
            eprintln!("  {}", directory.display());
        }
    }
    if needs_scratch {
        eprintln!(
            "The session wrote to scratch repositories under temporary directories; they will not be part of the session's workspace on resume:"
        );
        for root in &issues.scratch_git_roots {
            eprintln!("  {}", root.display());
        }
    }
    if !io::stdin().is_terminal() {
        let flags = match (needs_dirty, needs_omitted || needs_scratch) {
            (true, true) => "--allow-dirty and --allow-omitted-non-git",
            (true, false) => "--allow-dirty",
            (false, true) => "--allow-omitted-non-git",
            (false, false) => unreachable!(),
        };
        bail!("pass {flags} to acknowledge import safety warnings");
    }
    let answer = mj_controller::readline::LineReader::default()
        .read_line("Proceed? [y/N]: ")?
        .unwrap_or_default();
    Ok(matches!(
        answer.trim().to_ascii_lowercase().as_str(),
        "y" | "yes"
    ))
}

pub(crate) fn persist_imported_session(
    session: &mut SessionRecord,
    bundle: Option<crate::daemon::ImportedBundle>,
) -> Result<()> {
    persist_imported_session_cancellable(session, bundle, None, None).map(|_| ())
}

fn persist_imported_session_cancellable(
    session: &mut SessionRecord,
    bundle: Option<crate::daemon::ImportedBundle>,
    cancelled: Option<&AtomicBool>,
    registering: Option<(u64, &tokio::sync::mpsc::Sender<DashboardImportUpdate>)>,
) -> Result<bool> {
    let prepared = session.clone();
    tokio::runtime::Handle::try_current().context(IMPORT_RUNTIME_CONTEXT)?;
    let installed = mj_core::runtime::block_on(async {
        let mut client = crate::daemon::connect_or_start().await?;
        let session = prepared;
        let session_id = session.id.clone();
        let path = &session
            .checkpoint
            .as_ref()
            .context("import has no archive")?
            .archive_path;
        let mut file = tokio::fs::File::open(path).await?;
        let upload_cancelled = std::cell::Cell::new(false);
        let http = client.http().await?;
        let result = http
            .import_session_observed(
                mj_client::http::ImportSessionMetadata {
                    session: Box::new(session),
                    bundle,
                },
                &mut file,
                |uploading| async move {
                    if let Some((task_id, updates)) = registering {
                        updates
                            .send(if uploading {
                                DashboardImportUpdate::Uploading { task_id }
                            } else {
                                DashboardImportUpdate::Registering { task_id }
                            })
                            .await
                            .context("import progress consumer closed")?;
                    }
                    Ok(())
                },
                async {
                    loop {
                        if cancelled.is_some_and(|flag| flag.load(Ordering::Acquire)) {
                            upload_cancelled.set(true);
                            break;
                        }
                        tokio::time::sleep(Duration::from_millis(25)).await;
                    }
                },
            )
            .await;
        match result {
            Ok(()) => {}
            Err(_) if upload_cancelled.get() => {
                return Ok(None);
            }
            Err(error) => return Err(error),
        }
        http.session_record(session_id)
            .await?
            .context("imported session disappeared")
            .map(Some)
    })??;
    if let Some(installed) = installed {
        *session = installed;
        Ok(true)
    } else {
        Ok(false)
    }
}

#[derive(Clone)]
pub(crate) struct PendingDashboardImport {
    pub(crate) profile_id: String,
    pub(crate) native_session_id: String,
    pub(crate) display_title: String,
}

#[derive(Clone)]
pub(crate) struct DashboardImportSafety {
    pub(crate) create_managed_worktree: Option<bool>,
    pub(crate) accepted: bool,
    pub(crate) project_root: Option<PathBuf>,
}

pub(crate) struct ImportBundlePrompt {
    pub(crate) recorded_root: PathBuf,
    pub(crate) managed_worktree: mj_core::state::ManagedWorktreeOptions,
    pub(crate) dirty_git_roots: Vec<String>,
    pub(crate) omitted_non_git_dirs: Vec<String>,
    pub(crate) scratch_git_roots: Vec<String>,
}

pub(crate) struct DashboardImportSuccess {
    pub(crate) harness: &'static str,
    pub(crate) _archive_directory: tempfile::TempDir,
    pub(crate) session_id: String,
    pub(crate) controller: Controller,
}

pub(crate) enum DashboardImportTaskResult {
    NeedsBundle(ImportBundlePrompt),
    Imported(Box<DashboardImportSuccess>),
    Cancelled,
}

pub(crate) enum DashboardImportUpdate {
    Uploading {
        task_id: u64,
    },
    Registering {
        task_id: u64,
    },
    Progress {
        task_id: u64,
        step: usize,
        total: Option<usize>,
        message: String,
    },
    Finished {
        task_id: u64,
        pending: PendingDashboardImport,
        result: Box<Result<DashboardImportTaskResult>>,
    },
}

pub(crate) struct DashboardImportRequest {
    pub(crate) workspace_id: String,
    pub(crate) pending: PendingDashboardImport,
    pub(crate) safety: DashboardImportSafety,
    pub(crate) task_id: u64,
    pub(crate) cancelled: Arc<AtomicBool>,
}

/// How often a running scan publishes the profile it is building. Publishing
/// after every file clones the whole growing list each time, which is
/// quadratic in the session count; the dialog cannot show more than a few
/// updates a second anyway.
const SCAN_PUBLISH_INTERVAL: Duration = Duration::from_millis(100);

pub(crate) fn discover_client_import_profile(
    profile_id: String,
    profile: mj_core::config::HarnessProfile,
    cache: &NativeScanCache,
    publish: impl FnMut(&ImportProfileOption),
) -> ImportProfileOption {
    let homes = daemon_shares_this_machine()
        .and_then(|shares| client_native_homes(profile.kind, Some(&profile.home), shares));
    match homes {
        Ok(homes) => discover_import_homes(profile_id, profile.kind, homes, cache, publish),
        Err(error) => ImportProfileOption {
            profile_id,
            harness_kind: profile.kind,
            sessions: Vec::new(),
            scan: ImportScan::Failed(format!("{error:#}")),
        },
    }
}

fn discover_import_homes(
    profile_id: String,
    harness_kind: mj_core::config::HarnessKind,
    homes: Vec<PathBuf>,
    cache: &NativeScanCache,
    mut publish: impl FnMut(&ImportProfileOption),
) -> ImportProfileOption {
    let mut combined = ImportProfileOption {
        profile_id: profile_id.clone(),
        harness_kind,
        sessions: Vec::new(),
        scan: ImportScan::Pending,
    };
    let mut finished_total = 0;
    let mut error = None;
    let count = homes.len();
    for (index, home) in homes.into_iter().enumerate() {
        let mut home_total = 0;
        let scanned =
            discover_import_profile(profile_id.clone(), harness_kind, home, cache, |partial| {
                let mut view = partial.clone();
                match &partial.scan {
                    ImportScan::Running { scanned, total } => {
                        home_total = *total;
                        view.scan = ImportScan::Running {
                            scanned: finished_total + scanned,
                            total: finished_total + total,
                        };
                    }
                    ImportScan::Done { total } => {
                        home_total = *total;
                        view.scan = ImportScan::Running {
                            scanned: finished_total + total,
                            total: finished_total + total,
                        };
                    }
                    ImportScan::Failed(_) | ImportScan::Pending => {
                        view.scan = ImportScan::Running {
                            scanned: finished_total,
                            total: finished_total + home_total,
                        };
                    }
                }
                for session in &combined.sessions {
                    push_unique_session(&mut view.sessions, session.clone());
                }
                publish(&view);
            });
        finished_total += home_total;
        for session in scanned.sessions {
            push_unique_session(&mut combined.sessions, session);
        }
        if let ImportScan::Failed(home_error) = scanned.scan {
            error = Some(home_error);
        }
        combined.scan = if index + 1 < count {
            ImportScan::Running {
                scanned: finished_total,
                total: finished_total,
            }
        } else if let Some(error) = error.take() {
            ImportScan::Failed(error)
        } else {
            ImportScan::Done {
                total: finished_total,
            }
        };
        publish(&combined);
    }
    if count == 0 {
        combined.scan = ImportScan::Done { total: 0 };
        publish(&combined);
    }
    combined
}

pub(crate) fn discover_import_profile(
    profile_id: String,
    harness_kind: mj_core::config::HarnessKind,
    home: PathBuf,
    cache: &NativeScanCache,
    mut publish: impl FnMut(&ImportProfileOption),
) -> ImportProfileOption {
    let mut profile = ImportProfileOption {
        profile_id,
        harness_kind,
        sessions: Vec::new(),
        scan: ImportScan::Pending,
    };
    let mut last_publish: Option<Instant> = None;
    let mut git_availability = HashMap::new();
    let discovered = scan_native_sessions(harness_kind, &home, cache, |progress| {
        profile.scan = ImportScan::Running {
            scanned: progress.scanned,
            total: progress.total,
        };
        if let Some(session) = progress.session {
            let cwd = session.cwd.clone();
            let mut option = import_session_option(session);
            if option.unavailable_reason.is_none() {
                option.unavailable_reason = git_availability
                    .entry(cwd.clone())
                    .or_insert_with(|| match mj_controller::import::git_root_for_path(&cwd) {
                        Ok(Some(_)) => None,
                        Ok(None) => Some("missing Git repo".to_owned()),
                        Err(error) => Some(format!("could not inspect Git repo: {error:#}")),
                    })
                    .clone();
            }
            push_unique_session(&mut profile.sessions, option);
        }
        if last_publish.is_none_or(|last| last.elapsed() >= SCAN_PUBLISH_INTERVAL) {
            last_publish = Some(Instant::now());
            publish(&profile);
        }
    });
    profile.scan = match discovered {
        Err(error) => ImportScan::Failed(format!("{error:#}")),
        Ok(_) => ImportScan::Done {
            total: match profile.scan {
                ImportScan::Running { total, .. } => total,
                _ => 0,
            },
        },
    };
    // The last state always reaches the dialog, whatever the throttle skipped.
    publish(&profile);
    profile
}

/// Adds one scanned session unless the profile already lists it. A harness
/// can keep one native session under more than one working-directory entry
/// (Grok Build did, I2-16); scans run newest first, so the first listing is
/// the one kept.
fn push_unique_session(sessions: &mut Vec<ImportSessionOption>, option: ImportSessionOption) {
    if sessions
        .iter()
        .any(|listed| listed.native_session_id == option.native_session_id)
    {
        return;
    }
    sessions.push(option);
}

fn import_session_option(
    session: mj_controller::import::NativeSessionListing,
) -> ImportSessionOption {
    let project_directory = display_home_relative(&session.cwd);
    let details = format!(
        "{} · {} · {}",
        session.git_branch,
        format_byte_size(session.size_bytes),
        project_directory
    );
    ImportSessionOption {
        native_session_id: session.native_session_id,
        title: session.title,
        cwd: session.cwd,
        project_directory,
        details,
        unavailable_reason: session.unavailable_reason.map(ToOwned::to_owned),
        last_activity_ms: system_time_epoch_ms(session.modified_at),
        natively_archived: session.natively_archived,
    }
}

/// Epoch milliseconds for a file timestamp. Times before the epoch clamp to
/// zero rather than sorting as though they were in the future.
fn system_time_epoch_ms(time: SystemTime) -> i64 {
    time.duration_since(SystemTime::UNIX_EPOCH)
        .ok()
        .and_then(|since| i64::try_from(since.as_millis()).ok())
        .unwrap_or(0)
}

fn format_byte_size(bytes: u64) -> String {
    const KIB: f64 = 1024.0;
    const MIB: f64 = KIB * 1024.0;
    if bytes < 1024 {
        format!("{bytes}B")
    } else if bytes < 1024 * 1024 {
        format!("{:.1}KB", bytes as f64 / KIB)
    } else {
        format!("{:.1}MB", bytes as f64 / MIB)
    }
}

fn display_home_relative(path: &std::path::Path) -> String {
    mj_core::path_input::user_home()
        .and_then(|home| path.strip_prefix(home).ok().map(PathBuf::from))
        .map(|relative| format!("~/{}", relative.display()))
        .unwrap_or_else(|| path.display().to_string())
}

pub(crate) fn spawn_dashboard_import(
    controller: &Controller,
    request: DashboardImportRequest,
    updates: tokio::sync::mpsc::Sender<DashboardImportUpdate>,
    tracker: crate::dashboard::CriticalOperationTracker,
) {
    let DashboardImportRequest {
        workspace_id,
        pending,
        safety,
        task_id,
        cancelled,
    } = request;
    let guard = tracker.begin_cancellable("importing session", cancelled.clone());
    let worker_controller = Controller {
        config: controller.config.clone(),
        state: controller.state.clone(),
    };
    mj_core::runtime::spawn_blocking(move || {
        let last_detail_update = Mutex::new(Instant::now() - Duration::from_secs(1));
        let report = |step: usize, total: Option<usize>, message: &str, force: bool| {
            if cancelled.load(Ordering::Acquire) {
                return;
            }
            if force {
                if let Err(error) = updates.blocking_send(DashboardImportUpdate::Progress {
                    task_id,
                    step,
                    total,
                    message: message.into(),
                }) {
                    tracing::debug!(task_id, %error, "import progress consumer closed");
                }
                return;
            }
            let mut last_update = last_detail_update.lock().expect("import progress lock");
            let now = Instant::now();
            if now.duration_since(*last_update) < Duration::from_millis(250) {
                return;
            }
            match updates.try_send(DashboardImportUpdate::Progress {
                task_id,
                step,
                total,
                message: message.into(),
            }) {
                Ok(()) => *last_update = now,
                Err(tokio::sync::mpsc::error::TrySendError::Full(_)) => {}
                Err(tokio::sync::mpsc::error::TrySendError::Closed(_)) => {
                    tracing::debug!(task_id, "import progress consumer closed");
                }
            }
        };
        let mut result = import_session_from_profile(
            worker_controller,
            &pending,
            safety,
            daemon_shares_this_machine(),
            &cancelled,
            report,
        );
        if let Ok(DashboardImportTaskResult::Imported(imported)) = &mut result
            && let Some(session) = imported
                .controller
                .state
                .sessions
                .get_mut(&imported.session_id)
        {
            session.workspace_id = workspace_id;
        }
        if let Ok(DashboardImportTaskResult::Imported(imported)) = &mut result {
            let session = imported
                .controller
                .state
                .sessions
                .get_mut(&imported.session_id)
                .expect("imported record");
            let bundle = crate::daemon::ImportedBundle {
                bundle_id: session.bundle_id.clone(),
                bundle: imported.controller.config.bundles[&session.bundle_id].clone(),
            };
            match persist_imported_session_cancellable(
                session,
                Some(bundle),
                Some(&cancelled),
                Some((task_id, &updates)),
            ) {
                Ok(true) => {}
                Ok(false) => result = Ok(DashboardImportTaskResult::Cancelled),
                Err(error) => result = Err(error),
            }
        } else if cancelled.load(Ordering::Acquire) {
            result = Ok(DashboardImportTaskResult::Cancelled);
        }
        if let Err(error) = updates.blocking_send(DashboardImportUpdate::Finished {
            task_id,
            pending,
            result: Box::new(result),
        }) {
            tracing::debug!(task_id, %error, "import completion consumer closed");
        }
        drop(guard);
    });
}

enum BackgroundBundleResolution {
    Ready(String),
    NeedsConfirmation(ImportBundlePrompt),
}

fn report_import_archive_progress(
    progress: ImportArchiveProgress,
    report: &(impl Fn(usize, Option<usize>, &str, bool) + Sync),
) {
    match progress {
        ImportArchiveProgress::Repository { current, total, id } => report(
            current,
            Some(total),
            &format!("Preparing repository {current}/{total}: {id}"),
            true,
        ),
        ImportArchiveProgress::UntrackedFile {
            current,
            total,
            path,
            ..
        } => report(
            current,
            Some(total),
            &format!("Preparing file {current}/{total}: {}", path.display()),
            current == 1 || current == total,
        ),
        ImportArchiveProgress::WritingArchive => report(1, None, "Saving imported session…", true),
    }
}

fn resolve_background_import_bundle(
    config: &mut Config,
    transcript: &ClaudeTranscript,
    profile_home: &std::path::Path,
    safety_accepted: bool,
) -> Result<BackgroundBundleResolution> {
    let targets = session_edit_targets(transcript, profile_home)?;
    let bundle_id = match resolve_bundle(config, &transcript.cwd, &targets, None)? {
        BundleResolution::Existing(bundle_id) => bundle_id,
        BundleResolution::Synthesized { id, bundle } => {
            config.bundles.insert(id.clone(), bundle);
            id
        }
    };
    let managed_worktree = match mj_controller::import::raw_project_import(config, &targets) {
        Some((directory, target)) => Controller {
            config: config.clone(),
            state: State::default(),
        }
        .managed_worktree_options(
            &target,
            &directory,
            &mj_controller::targets::CancellableProcessExecutor::with_timeout(Duration::from_secs(
                30,
            )),
        )?,
        None => mj_core::state::ManagedWorktreeOptions::default(),
    };
    let issues = import_safety_issues(&targets)?;
    if !safety_accepted {
        return Ok(BackgroundBundleResolution::NeedsConfirmation(
            ImportBundlePrompt {
                recorded_root: mj_controller::import::import_project_root(transcript, &targets),
                managed_worktree,
                dirty_git_roots: issues
                    .dirty_git_roots
                    .into_iter()
                    .map(|(root, summary)| format!("{} — {summary}", root.display()))
                    .collect(),
                omitted_non_git_dirs: issues
                    .omitted_non_git_dirs
                    .into_iter()
                    .map(|path| path.display().to_string())
                    .collect(),
                scratch_git_roots: issues
                    .scratch_git_roots
                    .into_iter()
                    .map(|path| path.display().to_string())
                    .collect(),
            },
        ));
    }
    Ok(BackgroundBundleResolution::Ready(bundle_id))
}

fn import_session_from_profile(
    mut controller: Controller,
    pending: &PendingDashboardImport,
    safety: DashboardImportSafety,
    shares_machine: Result<bool>,
    cancelled: &AtomicBool,
    report: impl Fn(usize, Option<usize>, &str, bool) + Sync,
) -> Result<DashboardImportTaskResult> {
    let PendingDashboardImport {
        profile_id,
        native_session_id,
        display_title,
    } = pending;
    report(1, None, "Locating native session…", true);
    let profile = controller.config.named_profile(profile_id)?.clone();
    let homes = client_native_homes(profile.kind, Some(&profile.home), shares_machine?)?;
    let (home, source) = locate_client_native_session(
        profile.kind,
        homes,
        &ClaudeSessionSelection::NativeSessionId(native_session_id.into()),
    )?;
    let transcript = read_native_transcript(profile.kind, &source.source_path)?;
    report(2, Some(4), "Native session parsed.", true);
    let bundle_id = match resolve_background_import_bundle(
        &mut controller.config,
        &transcript,
        &home,
        safety.accepted,
    )? {
        BackgroundBundleResolution::Ready(bundle_id) => bundle_id,
        BackgroundBundleResolution::NeedsConfirmation(prompt) => {
            return Ok(DashboardImportTaskResult::NeedsBundle(prompt));
        }
    };
    let archive_progress = |progress| report_import_archive_progress(progress, &report);
    let control = ImportControl {
        cancelled,
        progress: &archive_progress,
        include_untracked: false,
    };
    let archive_directory = tempfile::tempdir().context("create import staging directory")?;
    let imported = import_native_session(
        &controller.config,
        &mut controller.state,
        NativeImportRequest {
            daemon_project_root: safety.project_root.as_deref(),
            harness: profile.kind,
            harness_home: &home,
            native_session_id: &source.native_session_id,
            source_path: &source.source_path,
            transcript: &transcript,
            bundle_id: &bundle_id,
            profile_id: Some(profile_id),
            title: Some(display_title),
            archive_directory: archive_directory.path(),
        },
        Some(&control),
    )?;
    if let Some(bundle) = imported.remapped_bundle {
        controller
            .config
            .bundles
            .insert(imported.bundle_id.clone(), bundle);
    }
    controller
        .state
        .sessions
        .get_mut(&imported.session_id)
        .context("import did not add its session to controller state")?
        .create_managed_worktree = safety.create_managed_worktree;
    report(4, Some(4), "Finalizing imported session…", true);
    Ok(DashboardImportTaskResult::Imported(Box::new(
        DashboardImportSuccess {
            _archive_directory: archive_directory,
            harness: profile.kind.display_name(),
            session_id: imported.session_id,
            controller,
        },
    )))
}

#[cfg(test)]
mod tests {
    use super::*;
    use clap::Parser;

    #[test]
    fn indexed_dsh_import_uses_standalone_home_on_the_same_machine() {
        let directory = tempfile::tempdir().unwrap();
        let default_home = directory.path().join("this-workspace/.dsh-acp");
        let other_home = directory.path().join("other-workspace/.dsh-acp");
        let indexed_record = other_home.join("sessions/id.json");
        let resolve = |shares_machine| {
            indexed_import_source(
                &Config::default(),
                HarnessKind::Dsh,
                &indexed_record,
                default_home.clone(),
                shares_machine,
            )
        };
        assert_eq!(
            resolve(true),
            ImportSource {
                profile_id: None,
                home: other_home
            }
        );
        assert_eq!(
            resolve(false),
            ImportSource {
                profile_id: None,
                home: default_home
            }
        );
    }

    #[test]
    fn import_latest_opencode_session_across_homes_uses_session_timestamp() {
        use std::fs;
        use std::time::{Duration, SystemTime};

        let directory = tempfile::tempdir().unwrap();
        let home_a = directory.path().join("home-a");
        let home_b = directory.path().join("home-b");
        for (home, id, updated_at, file_mtime) in [
            (
                &home_a,
                "older-session",
                1_794_272_400_000_i64,
                1_800_000_000,
            ),
            (
                &home_b,
                "newer-session",
                1_794_272_500_000_i64,
                1_700_000_000,
            ),
        ] {
            let data = home.join(".data/opencode");
            fs::create_dir_all(&data).unwrap();
            let database = data.join("opencode.db");
            let connection = rusqlite::Connection::open(&database).unwrap();
            connection
                .execute_batch(
                    "CREATE TABLE session_v2 (id TEXT, title TEXT, directory TEXT,
                    time_created INTEGER, time_updated INTEGER, parent_id TEXT);",
                )
                .unwrap();
            connection
                .execute(
                    "INSERT INTO session_v2 VALUES (?1, 'Session', '/work/app', ?2, ?2, NULL)",
                    rusqlite::params![id, updated_at],
                )
                .unwrap();
            drop(connection);
            fs::OpenOptions::new()
                .write(true)
                .open(database)
                .unwrap()
                .set_modified(SystemTime::UNIX_EPOCH + Duration::from_secs(file_mtime))
                .unwrap();
        }
        let (home, located) = locate_client_native_session(
            HarnessKind::OpenCode,
            vec![home_a, home_b.clone()],
            &ClaudeSessionSelection::Latest,
        )
        .unwrap();
        assert_eq!(home, home_b);
        assert_eq!(located.native_session_id, "newer-session");
    }

    // Hard-won: 9ca25dbd2: Sessions Open kept scanning forever after skipping DSH's native store.
    // Hard-won: 9913663aa: the multi-home Import scan never reported completion, so "scanning 0/0" stayed forever.
    #[test]
    fn native_discovery_settles_the_dialog_without_local_history() {
        use std::collections::BTreeMap;

        use crossterm::event::{KeyCode, KeyEvent, KeyModifiers};
        use mj_client::daemon::{WikiIndexState, WikiSearchPage, WikiStatus};
        use mj_tui::DashboardState;
        use ratatui::{Terminal, backend::TestBackend};

        let directory = tempfile::tempdir().unwrap();
        let home = directory.path().join("profile");
        std::fs::create_dir(&home).unwrap();
        let home2 = directory.path().join("profile2");
        std::fs::create_dir(&home2).unwrap();
        let profiles = [
            ("bedrock-claude".to_owned(), HarnessKind::Claude),
            ("dsh".to_owned(), HarnessKind::Dsh),
        ];
        let mut dashboard =
            DashboardState::new(Config::default(), State::default(), BTreeMap::new());
        dashboard.show_resume_dialog(1, mj_tui::resume_profile_placeholders(profiles.clone()));
        dashboard.apply_resume_candidates(1, Ok(Default::default()));
        let request = dashboard.resume_search_request_id().unwrap();
        dashboard.apply_wiki_search(
            request,
            WikiSearchPage {
                rows: Vec::new(),
                status: WikiStatus {
                    state: WikiIndexState::Ready,
                },
            },
        );
        for _ in 0..2 {
            dashboard.handle_key(KeyEvent::new(KeyCode::Right, KeyModifiers::NONE));
        }
        let render = |dashboard: &mut DashboardState| {
            let mut terminal = Terminal::new(TestBackend::new(120, 40)).unwrap();
            terminal
                .draw(|frame| {
                    mj_tui::render_combined(
                        frame,
                        dashboard,
                        &mut BTreeMap::new(),
                        &BTreeMap::new(),
                        false,
                    );
                })
                .unwrap();
            terminal
                .backend()
                .buffer()
                .content()
                .iter()
                .map(|cell| cell.symbol())
                .collect::<String>()
        };
        assert!(render(&mut dashboard).contains("scanning"));
        let cache = NativeScanCache::new();
        for (profile_id, kind) in profiles {
            let completed = discover_import_homes(
                profile_id,
                kind,
                vec![home.clone(), home2.clone()],
                &cache,
                |partial| {
                    dashboard.apply_resume_profile(1, partial.clone());
                    if matches!(partial.scan, ImportScan::Running { .. }) {
                        assert!(render(&mut dashboard).contains("scanning"));
                    }
                },
            );
            assert!(
                matches!(completed.scan, ImportScan::Done { .. }),
                "{completed:?}"
            );
            dashboard.apply_resume_profile(1, completed);
        }
        let rendered = render(&mut dashboard);
        assert!(rendered.contains("No importable sessions"), "{rendered}");
        assert!(!rendered.to_lowercase().contains("scanning"), "{rendered}");
        assert!(!rendered.contains("Scan failed"), "{rendered}");
        let tab_tail = rendered
            .split_once("Import")
            .unwrap()
            .1
            .split_once("Archived")
            .unwrap()
            .0;
        assert!(
            tab_tail.trim().is_empty(),
            "unexpected Import tab indicator: {tab_tail:?}"
        );

        // An absent store is empty; an existing, unreadable store still fails visibly.
        std::fs::write(home.join("projects"), "not a directory").unwrap();
        let failed = discover_import_homes(
            "bedrock-claude".into(),
            HarnessKind::Claude,
            vec![home2, home],
            &cache,
            |_| {},
        );
        assert!(matches!(failed.scan, ImportScan::Failed(_)));
        dashboard.apply_resume_profile(1, failed);
        let rendered = render(&mut dashboard);
        assert!(
            rendered.contains("Scan failed for bedrock-claude"),
            "{rendered}"
        );
        assert!(!rendered.to_lowercase().contains("scanning"), "{rendered}");
    }

    // Hard-won: 1fe0c7aa4f: Launch finding I2-16 saw one native Grok session twice in import discovery; this checks the deduplicated session listing.
    #[test]
    fn a_native_session_is_listed_once() {
        let option = |id: &str, title: &str| ImportSessionOption {
            native_session_id: id.into(),
            title: title.into(),
            cwd: PathBuf::new(),
            project_directory: String::new(),
            details: String::new(),
            unavailable_reason: None,
            last_activity_ms: 0,
            natively_archived: false,
        };
        let mut sessions = Vec::new();
        push_unique_session(&mut sessions, option("c8180e55", "newest"));
        push_unique_session(&mut sessions, option("7459ec1d", "other"));
        push_unique_session(&mut sessions, option("c8180e55", "older copy"));
        let titles: Vec<_> = sessions.iter().map(|s| s.title.as_str()).collect();
        assert_eq!(titles, ["newest", "other"]);
    }

    #[test]
    fn discovery_checks_current_git_availability_even_with_cached_session_metadata() {
        let directory = tempfile::tempdir().unwrap();
        let home = directory.path().join("profile");
        let project = directory.path().join("project");
        std::fs::create_dir_all(&project).unwrap();
        let sessions = home.join("projects/test");
        std::fs::create_dir_all(&sessions).unwrap();
        std::fs::write(
            sessions.join("native-test.jsonl"),
            serde_json::json!({
                "type": "user", "cwd": project, "sessionId": "native-test",
                "message": {"role": "user", "content": "Investigate a hang"}
            })
            .to_string(),
        )
        .unwrap();
        let cache = NativeScanCache::new();
        let scan = || {
            discover_import_profile(
                "test".into(),
                HarnessKind::Claude,
                home.clone(),
                &cache,
                |_| {},
            )
        };
        let profile = scan();
        assert!(
            matches!(profile.scan, ImportScan::Done { .. }),
            "{:?}",
            profile.scan
        );
        // Hard-won: DSH campaign 2026-10-23: Import tab reported unsupported DSH scans as failures
        for kind in [HarnessKind::Dsh, HarnessKind::OpenCode] {
            let skipped =
                discover_import_profile("empty".into(), kind, home.clone(), &cache, |_| {});
            assert!(
                matches!(skipped.scan, ImportScan::Done { .. }),
                "{kind:?}: {:?}",
                skipped.scan
            );
            assert!(skipped.sessions.is_empty());
        }
        assert_eq!(profile.sessions.len(), 1);
        assert_eq!(
            profile.sessions[0].unavailable_reason.as_deref(),
            Some("missing Git repo")
        );

        assert!(
            mj_core::subprocess::run_with_input(
                std::process::Command::new("git")
                    .arg("init")
                    .arg("--quiet")
                    .arg(&project),
                &[],
            )
            .unwrap()
            .status
            .success()
        );
        assert_eq!(scan().sessions[0].unavailable_reason, None);

        std::fs::write(project.join(".git/config"), "[broken").unwrap();
        let profile = scan();
        let reason = profile.sessions[0].unavailable_reason.as_deref().unwrap();
        assert!(reason.contains("could not inspect Git repo"), "{reason}");
        assert!(reason.contains("bad config"), "{reason}");
    }

    fn parse_import(arguments: &[&str]) -> (HarnessKind, NativeImportArgs) {
        let cli = crate::Cli::try_parse_from(arguments).expect("import subcommand parses");
        let Some(crate::Command::Import(args)) = cli.command else {
            panic!("{arguments:?} did not parse as an import command");
        };
        args.command.split()
    }

    /// All harnesses share one implementation, so each subcommand must
    /// still name its own harness and take the same selection arguments.
    #[test]
    fn an_import_uses_client_history_with_daemon_profile_selection() {
        let profile = |kind: HarnessKind, home: &str| mj_core::config::HarnessProfile {
            enabled: true,
            environment: Default::default(),
            context_window_bytes: None,
            models: Default::default(),
            legacy_subagents: Default::default(),
            guardian_review_model: None,
            legacy_muse_auto_review: None,
            load_balancing_may_consume_credits: false,
            claude_permission_mode: None,
            mjolnir_guardian: true,
            aws: None,
            codex_profile: None,
            ..mj_core::config::HarnessProfile::new(kind, PathBuf::from(home))
        };
        let mut config = Config::default();
        config
            .profiles
            .insert("fake".into(), profile(HarnessKind::Codex, "/lab/profile"));
        config
            .profiles
            .insert("claude".into(), profile(HarnessKind::Claude, "/lab/claude"));

        assert_eq!(
            import_source(&config, HarnessKind::Codex, None).unwrap(),
            ImportSource {
                profile_id: Some("fake".into()),
                home: harness_config_home(HarnessKind::Codex).unwrap(),
            }
        );

        config
            .profiles
            .insert("work".into(), profile(HarnessKind::Codex, "/lab/work"));
        let error = import_source(&config, HarnessKind::Codex, None).unwrap_err();
        assert!(
            error.to_string().contains("--profile") && error.to_string().contains("work"),
            "two candidate homes are not guessed between: {error}"
        );
        assert_eq!(
            import_source(&config, HarnessKind::Codex, Some("work"))
                .unwrap()
                .home,
            harness_config_home(HarnessKind::Codex).unwrap()
        );
        assert!(
            import_source(&config, HarnessKind::Codex, Some("claude")).is_err(),
            "a profile for another harness holds none of its sessions"
        );
    }

    /// An imported session can choose its own review settings, with the flags
    /// `mj new` takes, and they build the same stored choice.
    // Hard-won: 06cfc1cfe: reviewer-only flags replaced before-push review with end-of-turn.
    #[test]
    fn an_import_can_choose_the_sessions_review() {
        use mj_core::config::{ReviewConfig, ReviewTrigger, SessionReview, SubagentChoice};
        let (_, args) = parse_import(&[
            "mj",
            "import",
            "codex",
            "--session",
            "native-1",
            "--reviewer",
            "gpt-6-terra:xhigh",
        ]);
        let inherited =
            crate::api_commands::session_review(args.review.as_deref(), &args.reviewers).unwrap();
        let choice = SubagentChoice {
            model: "gpt-6-terra".into(),
            effort: Some("xhigh".into()),
        };
        assert_eq!(
            inherited,
            Some(SessionReview::Inherit {
                reviewers: Some(vec![choice.clone()])
            })
        );
        for (global_reviewers, trigger) in [
            (Vec::new(), ReviewTrigger::Push),
            (vec![choice.clone()], ReviewTrigger::Push),
        ] {
            let global = ReviewConfig {
                reviewers: global_reviewers,
                ..Default::default()
            };
            let effective = global.for_session(inherited.as_ref());
            assert_eq!(effective.trigger(), trigger);
            assert_eq!(effective.reviewers, vec![choice.clone()]);
        }
        let (_, turn) = parse_import(&[
            "mj",
            "import",
            "codex",
            "--session",
            "native-1",
            "--review",
            "turn",
        ]);
        let refused = crate::api_commands::session_review(turn.review.as_deref(), &turn.reviewers)
            .unwrap_err()
            .to_string();
        assert!(refused.contains("--review push"), "{refused}");
        assert!(
            crate::Cli::try_parse_from([
                "mj",
                "import",
                "codex",
                "--session",
                "native-1",
                "--review-count",
                "2"
            ])
            .is_err()
        );
    }

    #[test]
    fn invalid_review_flags_stop_import_before_archive_creation() {
        let temp = tempfile::tempdir().unwrap();
        let (_, args) = parse_import(&[
            "mj",
            "import",
            "codex",
            "--session",
            "native-1",
            "--reviewer",
            "a",
            "--reviewer",
            "b",
            "--reviewer",
            "c",
            "--reviewer",
            "d",
        ]);
        let source = ImportSource {
            profile_id: None,
            home: temp.path().to_path_buf(),
        };
        let error = import_native(
            HarnessKind::Codex,
            args,
            &source,
            "workspace",
            &Config::default(),
        )
        .unwrap_err();
        assert!(
            error.to_string().contains("at most three --reviewer"),
            "{error}"
        );
        assert_eq!(std::fs::read_dir(temp.path()).unwrap().count(), 0);
    }

    #[test]
    fn raw_imports_offer_worktree_choice_and_report_dirty_source_changes() {
        if crate::test_support::rerun_in_isolated_child(
            "MJ_TEST_IMPORT_WORKTREE_CHOICE",
            "import::tests::raw_imports_offer_worktree_choice_and_report_dirty_source_changes",
        ) {
            return;
        }
        let directory = tempfile::tempdir().unwrap();
        let root = directory.path().join("project");
        std::fs::create_dir(&root).unwrap();
        for args in [
            vec!["init", "-b", "main"],
            vec!["config", "user.name", "Import Test"],
            vec!["config", "user.email", "test@example.invalid"],
            vec!["commit", "--allow-empty", "-m", "base"],
        ] {
            let mut command = std::process::Command::new("git");
            command.arg("-C").arg(&root).args(args);
            let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
            assert!(
                output.status.success(),
                "{}",
                String::from_utf8_lossy(&output.stderr)
            );
        }
        std::fs::write(root.join("tracked.txt"), "committed\n").unwrap();
        let mut command = std::process::Command::new("git");
        command.arg("-C").arg(&root).args(["add", "tracked.txt"]);
        let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
        assert!(output.status.success());
        let mut command = std::process::Command::new("git");
        command
            .arg("-C")
            .arg(&root)
            .args(["commit", "-m", "tracked file"]);
        let output = mj_core::subprocess::run_with_input(&mut command, &[]).unwrap();
        assert!(
            output.status.success(),
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        let home = directory.path().join("codex");
        let native_id = "11111111-2222-4333-8444-555555555555";
        let rollout = home
            .join("sessions/2026/09/13")
            .join(format!("rollout-{native_id}.jsonl"));
        std::fs::create_dir_all(rollout.parent().unwrap()).unwrap();
        let records = [
            serde_json::json!({"timestamp":"2026-09-13T12:00:00Z", "type":"session_meta", "payload":{"id":native_id,"cwd":root,"history_mode":"paginated"}}),
            serde_json::json!({"timestamp":"2026-09-13T12:00:01Z", "type":"event_msg", "payload":{"type":"item_completed","item":{"type":"UserMessage","content":[{"type":"text","text":"import this"}]}}}),
        ];
        std::fs::write(
            rollout,
            records
                .iter()
                .map(ToString::to_string)
                .collect::<Vec<_>>()
                .join("\n"),
        )
        .unwrap();
        // This test runs alone in an isolated child; native history belongs to the client.
        unsafe { std::env::set_var("CODEX_HOME", &home) };
        let mut config = Config::default();
        config
            .targets
            .insert("local".into(), mj_core::config::TargetTemplate::LocalBare);
        config.profiles.insert(
            "codex".into(),
            mj_core::config::HarnessProfile {
                enabled: true,
                environment: Default::default(),
                context_window_bytes: None,
                models: Default::default(),
                legacy_subagents: Default::default(),
                guardian_review_model: None,
                legacy_muse_auto_review: None,
                load_balancing_may_consume_credits: false,
                claude_permission_mode: None,
                mjolnir_guardian: true,
                aws: None,
                codex_profile: None,
                ..mj_core::config::HarnessProfile::new(HarnessKind::Codex, home)
            },
        );
        let controller = Controller {
            config: config.clone(),
            state: State::default(),
        };
        let result = import_session_from_profile(
            controller,
            &PendingDashboardImport {
                profile_id: "codex".into(),
                native_session_id: native_id.into(),
                display_title: "Imported".into(),
            },
            DashboardImportSafety {
                project_root: None,
                accepted: false,
                create_managed_worktree: None,
            },
            Ok(false),
            &AtomicBool::new(false),
            |_, _, _, _| {},
        )
        .unwrap();
        let DashboardImportTaskResult::NeedsBundle(prompt) = result else {
            panic!("clean import must offer worktree choice")
        };
        assert!(prompt.dirty_git_roots.is_empty());
        assert!(prompt.managed_worktree.available);
        assert!(prompt.managed_worktree.default_create);
        for choice in [false, true] {
            let controller = Controller {
                config: config.clone(),
                state: State::default(),
            };
            let result = import_session_from_profile(
                controller,
                &PendingDashboardImport {
                    profile_id: "codex".into(),
                    native_session_id: native_id.into(),
                    display_title: "Imported".into(),
                },
                DashboardImportSafety {
                    project_root: None,
                    accepted: true,
                    create_managed_worktree: Some(choice),
                },
                Ok(false),
                &AtomicBool::new(false),
                |_, _, _, _| {},
            )
            .unwrap();
            let DashboardImportTaskResult::Imported(imported) = result else {
                panic!("accepted import must complete")
            };
            let record = &imported.controller.state.sessions[&imported.session_id];
            assert_eq!(record.create_managed_worktree, Some(choice));
            assert_eq!(record.project_directory, Some(root.canonicalize().unwrap()));
            assert!(record.managed_worktree.is_none());
            let database = directory.path().join(format!("import-{choice}.sqlite3"));
            mj_controller::database::save_state_to(&database, &imported.controller.state).unwrap();
            assert_eq!(
                mj_controller::database::load_state_from(&database)
                    .unwrap()
                    .sessions[&record.id]
                    .create_managed_worktree,
                Some(choice)
            );
        }

        std::fs::write(root.join("tracked.txt"), "modified\n").unwrap();
        std::fs::write(root.join("untracked.txt"), "untracked\n").unwrap();
        let result = import_session_from_profile(
            Controller {
                config: config.clone(),
                state: State::default(),
            },
            &PendingDashboardImport {
                profile_id: "codex".into(),
                native_session_id: native_id.into(),
                display_title: "Imported".into(),
            },
            DashboardImportSafety {
                project_root: None,
                accepted: false,
                create_managed_worktree: None,
            },
            Ok(false),
            &AtomicBool::new(false),
            |_, _, _, _| {},
        )
        .unwrap();
        let DashboardImportTaskResult::NeedsBundle(prompt) = result else {
            panic!("dirty import must report changes and offer worktree choice")
        };
        assert_eq!(prompt.dirty_git_roots.len(), 1);
        assert!(prompt.dirty_git_roots[0].contains("1 tracked change"));
        assert!(prompt.dirty_git_roots[0].contains("1 untracked path"));

        let result = import_session_from_profile(
            Controller {
                config,
                state: State::default(),
            },
            &PendingDashboardImport {
                profile_id: "codex".into(),
                native_session_id: native_id.into(),
                display_title: "Imported".into(),
            },
            DashboardImportSafety {
                project_root: None,
                accepted: true,
                create_managed_worktree: Some(false),
            },
            Ok(false),
            &AtomicBool::new(false),
            |_, _, _, _| {},
        )
        .unwrap();
        assert!(matches!(result, DashboardImportTaskResult::Imported(_)));
        assert_eq!(
            std::fs::read_to_string(root.join("tracked.txt")).unwrap(),
            "modified\n"
        );
        assert_eq!(
            std::fs::read_to_string(root.join("untracked.txt")).unwrap(),
            "untracked\n"
        );
    }
}
