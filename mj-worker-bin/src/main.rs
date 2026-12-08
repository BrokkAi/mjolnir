//! Portable target-side entry point for Mjolnir session workers.

#[cfg(test)]
mj_core::enable_test_fixtures_on_startup!();

#[cfg(all(target_os = "linux", target_env = "musl"))]
#[global_allocator]
static GLOBAL_ALLOCATOR: mimalloc::MiMalloc = mimalloc::MiMalloc;

use std::path::{Path, PathBuf};

use anyhow::{Context, Result};
use clap::{Args, Parser, Subcommand};
use mj_checkpoint::archive::{EXPORT_REFUSED_EXIT_CODE, PushBranchError, SessionExportError};
use mj_core::worker_launch::WorkerLaunchConfig;
use mj_worker::worker_runtime::{
    AcpSupervisorSpec, ExitRecordGate, WorkerRootOwner, lead_process_group,
    prepare_managed_harness, proxy, record_startup_step, run_acp_supervisor, run_daemon_owned,
};
use tracing_subscriber::EnvFilter;

#[derive(Debug, Parser)]
#[command(name = "mj-worker", version, about = "Mjolnir target-side worker")]
struct Cli {
    /// Internal handoff: the parent explicitly supplied the clean login snapshot.
    #[arg(long, hide = true, global = true)]
    login_environment_ready: bool,
    /// Descriptor transferred by login-environment re-exec.
    #[arg(long, hide = true, global = true)]
    worker_root_lock_fd: Option<i32>,
    #[command(subcommand)]
    command: Command,
}

#[derive(Debug, Subcommand)]
enum Command {
    /// Internal target-side worker commands.
    #[command(hide = true)]
    Worker(WorkerArgs),
}

#[derive(Debug, Args)]
struct WorkerArgs {
    #[command(subcommand)]
    command: WorkerCommand,
}

#[derive(Debug, Args)]
struct AuthorizedKeysArgs {
    #[command(subcommand)]
    command: AuthorizedKeysCommand,
}

#[derive(Debug, Subcommand)]
enum AuthorizedKeysCommand {
    /// Install a restricted temporary Move key under an exclusive flock.
    Install {
        #[arg(long)]
        path: PathBuf,
        #[arg(long)]
        operation_id: String,
        #[arg(long)]
        from: String,
        #[arg(long)]
        command: String,
        #[arg(long)]
        public_key: String,
    },
    /// Remove a temporary Move key by its operation ID.
    Remove {
        #[arg(long)]
        path: PathBuf,
        #[arg(long)]
        operation_id: String,
    },
    /// Remove stale `mj-move-*` keys not listed in `--keep-operation`.
    Reconcile {
        #[arg(long)]
        path: PathBuf,
        #[arg(long = "keep-operation")]
        keep_operations: Vec<String>,
    },
}

#[derive(Debug, Subcommand)]
enum WorkerCommand {
    /// Inspect a stopped worker root without modifying it.
    InspectRoot {
        #[arg(long)]
        root: PathBuf,
        #[arg(long)]
        mode: String,
        #[arg(long = "command-id")]
        command_ids: Vec<String>,
    },
    /// Locked `~/.ssh/authorized_keys` editor for direct Move transfers.
    #[command(hide = true)]
    AuthorizedKeys(AuthorizedKeysArgs),
    /// Write a framed Move stream (archive + optional `.mj/keep/` tar) to stdout.
    #[command(hide = true)]
    ExportMoveStream {
        #[arg(long)]
        archive: PathBuf,
        #[arg(long)]
        keep_dir: Option<PathBuf>,
        #[arg(long = "skip")]
        skip: Vec<PathBuf>,
    },
    /// Receive and verify a framed Move stream from stdin.
    #[command(hide = true)]
    ReceiveMoveStream {
        #[arg(long)]
        archive: PathBuf,
        #[arg(long)]
        expected_sha256: String,
        #[arg(long)]
        keep_dir: Option<PathBuf>,
    },
    /// Print `alive`, `starting` or `dead` for the worker that owns a root,
    /// decided by the lock on its `worker.lock`.
    #[command(hide = true)]
    Liveness {
        #[arg(long)]
        root: PathBuf,
    },
    /// Print the pid of the worker holding a root's lock, or nothing.
    #[command(hide = true)]
    Holder {
        #[arg(long)]
        root: PathBuf,
    },
    /// Stop the worker that owns a root and every process it started, and
    /// return only when its lock is free and none of them is left.
    #[command(hide = true)]
    Stop {
        #[arg(long)]
        root: PathBuf,
        /// Kill at once instead of allowing the TERM grace.
        #[arg(long)]
        kill: bool,
    },
    /// Ask a live worker to stop every process for a managed suspend.
    #[command(hide = true)]
    Quiesce {
        #[arg(long)]
        root: PathBuf,
        #[arg(long)]
        operation: String,
        #[arg(long)]
        checkout: PathBuf,
        #[arg(long = "child-session")]
        child_sessions: Vec<String>,
    },
    /// Print `alive` or `dead` for a recorded worker process identity in this
    /// target's PID namespace.
    #[command(hide = true)]
    IdentityAlive {
        #[arg(long)]
        pid: u32,
        #[arg(long)]
        start: u64,
    },
    /// Print this worker's compatibility identity. The controller asks an
    /// image's worker this before linking a session to it.
    #[command(hide = true)]
    BuildId,
    /// Discover profile model choices without submitting a prompt.
    DiscoverConfig {
        #[arg(long)]
        spec: PathBuf,
    },
    /// Launch a detached native worker.
    #[cfg(windows)]
    Launch {
        #[arg(long)]
        root: PathBuf,
        #[arg(long)]
        config: PathBuf,
    },
    /// Own an ACP bridge and durable session event log.
    Run {
        #[arg(long)]
        root: PathBuf,
        #[arg(long)]
        config: PathBuf,
    },
    /// Prepare an exact managed harness without starting a session worker.
    PrepareHarness {
        #[arg(long)]
        config: PathBuf,
    },
    /// Proxy JSON-lines between stdio and a detached worker.
    Proxy {
        #[arg(long)]
        root: PathBuf,
    },
    /// Supervise the ACP bridge process tree for a worker daemon.
    AcpSupervisor {
        #[arg(long)]
        spec: PathBuf,
    },
    /// Build a target-side archive for verified controller transfer.
    ExportCheckpoint {
        /// Export specification path, or `-` to read it from standard input.
        #[arg(long)]
        spec: PathBuf,
    },
    /// Clear hidden index flags and move eligible external worktrees inside the clone.
    ResolveSuspendBlockers {
        #[arg(long)]
        spec: PathBuf,
    },
    /// Run read-only workspace inventory and optional dry-run size estimate on the target.
    SuspendPreflight {
        /// Preflight specification path, or `-` to read it from standard input.
        #[arg(long)]
        spec: PathBuf,
    },
    /// Seal target-owned checkpoint inputs while ACP dispatch is frozen.
    #[command(hide = true)]
    CaptureCheckpoint,
    /// Package a sealed checkpoint after ACP dispatch has resumed.
    #[command(hide = true)]
    PackCheckpoint,
    /// Restore a verified archive into a freshly cloned target.
    RestoreCheckpoint {
        #[arg(long)]
        spec: PathBuf,
        /// Restore only missing parent state; never modify checkout or child reports.
        #[arg(long, conflicts_with = "missing_checkout")]
        missing_parent: bool,
        #[arg(long)]
        missing_checkout: bool,
        /// Current controller-owned queue/frontier, for partial parent recovery.
        #[arg(long, requires = "missing_parent")]
        relay_seed: Option<PathBuf>,
    },
    /// Journal queue discard while the worker is stopped, before any dispatch.
    #[command(hide = true)]
    DiscardQueuedPrompts {
        #[arg(long)]
        root: PathBuf,
        #[arg(long)]
        session_id: String,
        #[arg(long)]
        command_id: String,
    },
    /// Install one streamed resource directory on a remote target.
    InstallResource {
        #[arg(long)]
        destination: PathBuf,
    },
    /// Serve selective worker utility tools over MCP stdio.
    UtilMcp {
        #[arg(long)]
        github_subscribe: bool,
        #[arg(long)]
        socket: PathBuf,
        #[arg(long)]
        harness: mj_core::config::HarnessKind,
    },
    /// Serve project history tools over MCP stdio.
    MemoryMcp {
        /// Accepted for staged Kimi profiles created by older controllers.
        #[arg(long, hide = true)]
        _root: Option<PathBuf>,
        #[arg(long)]
        history_socket: Option<PathBuf>,
    },
    /// Drain mailbox events for one harness tool hook.
    MailboxHook {
        #[arg(long)]
        socket: PathBuf,
        #[arg(long, value_parser = ["PostToolUse", "PostToolBatch", "Stop"])]
        event: String,
        #[arg(long, default_value = "standard", value_parser = ["standard", "antigravity"])]
        format: String,
    },
    /// Exchange one mailbox lease request for a durable harness inbox.
    MailboxRequest {
        #[arg(long)]
        socket: PathBuf,
    },
    /// Serve Mjolnir-owned delegation tools over MCP stdio.
    SubagentMcp {
        #[arg(long)]
        socket: PathBuf,
        /// Harness used to choose the MCP server instructions.
        #[arg(long)]
        harness: Option<mj_core::config::HarnessKind>,
        /// `parent` serves the delegation tools; `child` serves only
        /// `handback`, a child's report to the session that started it.
        #[arg(long, default_value_t = mj_core::subagent::SubagentMcpRole::Parent)]
        role: mj_core::subagent::SubagentMcpRole,
        /// Accepted for older launch arguments.
        #[arg(long, hide = true, default_value_t = true, action = clap::ArgAction::Set)]
        agent_mailboxes_enabled: bool,
        /// False when only the straightforward task type is configured: the
        /// spawn_worker tool then offers no task type.
        #[arg(long, default_value_t = true, action = clap::ArgAction::Set)]
        subtle_subagents: bool,
        /// Accepted for configurations written by older workers; the review
        /// tools now belong to the `--review-server` server.
        #[arg(long, hide = true)]
        review_gate: bool,
        /// Serve the before-push review tools as `mj-review` instead of the
        /// delegation tools.
        #[arg(long)]
        review_server: bool,
    },
    /// Summarize changes or print a patch for selected paths in a session checkout.
    Diff {
        #[arg(long)]
        repository: PathBuf,
        /// The commit the session started from, when the controller recorded one.
        #[arg(long)]
        base: Option<String>,
        /// The session branch, whose reflog names the commit it was created at.
        #[arg(long)]
        branch: Option<String>,
        /// Tracked checkout-relative paths to diff.
        #[arg(long = "path")]
        paths: Vec<String>,
        /// Export the unified patch of all tracked changes.
        #[arg(long, conflicts_with_all = ["paths", "json"])]
        patch: bool,
        /// Include the resolved base and HEAD commit in JSON output.
        #[arg(long)]
        json: bool,
    },
    /// Write the session's committed history as a Git bundle to standard
    /// output.
    Bundle {
        #[arg(long)]
        repository: PathBuf,
        /// The commit the session started from, when the controller recorded one.
        #[arg(long)]
        base: Option<String>,
        /// The session branch, whose reflog names the commit it was created at.
        #[arg(long)]
        branch: Option<String>,
    },
    /// Write one file from the session workspace to standard output.
    ReadFile {
        #[arg(long)]
        root: PathBuf,
        /// Path relative to the workspace root.
        #[arg(long)]
        path: PathBuf,
    },
    /// Write a file, a zip archive of a directory, or a JSON listing of either
    /// to standard output, after one JSON line naming which it is and where
    /// it resolved.
    Fetch {
        /// The file or directory to fetch.
        #[arg(long)]
        path: PathBuf,
        /// A directory the path may resolve inside; repeatable.
        #[arg(long = "root")]
        roots: Vec<PathBuf>,
        /// Also allow this machine's temporary directory.
        #[arg(long)]
        temp: bool,
        /// List the path instead of reading it.
        #[arg(long)]
        list: bool,
    },
    /// Save fetched bytes in this target's temporary directory.
    StoreFetch {
        #[arg(long)]
        session: String,
        #[arg(long)]
        source: String,
        #[arg(long)]
        directory: bool,
        #[arg(long)]
        length: usize,
    },
    /// Atomically publish stdin as a file in the session workspace.
    WriteFile {
        #[arg(long)]
        root: PathBuf,
        #[arg(long)]
        path: PathBuf,
        #[arg(long)]
        overwrite: bool,
        /// Expected input length; when present, premature EOF or trailing bytes
        /// must not publish a partial file.
        #[arg(long)]
        length: Option<u64>,
    },
    /// Push the repository's current HEAD to a branch on its push remote.
    PushBranch {
        /// Worker root containing the session's existing Git authentication.
        #[arg(long)]
        root: PathBuf,
        #[arg(long)]
        repository: PathBuf,
        #[arg(long)]
        branch: String,
    },
}

fn write_worker_exit_record(root: &Path, reason: &str) {
    if !root.is_dir() {
        return;
    }
    if let Err(error) = mj_worker::exit_record::write_with_recent_log(
        root,
        reason,
        None,
        None,
        &mj_core::logging::stderr_writer().recent_log(),
    ) {
        mj_core::diagnostic_stderr!("Mjolnir: could not write worker exit record: {error:#}");
    }
}

fn install_worker_last_words(root: &Path, gate: ExitRecordGate) {
    let root = root.to_path_buf();
    // Do not chain the default hook: stderr is a disk-backed worker log.
    let _ = std::panic::take_hook();
    std::panic::set_hook(Box::new(move |info| {
        let reason = format!("panic: {}", mj_core::logging::panic_message(info));
        mj_core::diagnostic_stderr!("{reason}");
        gate.record_once_nonblocking(|| write_worker_exit_record(&root, &reason));
    }));
}

fn install_stderr_logging() -> Result<()> {
    let (filter, filter_error) = match std::env::var("RUST_LOG") {
        Ok(value) => match EnvFilter::try_new(value) {
            Ok(filter) => (filter, None),
            Err(error) => (
                EnvFilter::new(mj_worker::DEFAULT_WORKER_LOG_FILTER),
                Some(error.to_string()),
            ),
        },
        Err(std::env::VarError::NotPresent) => {
            (EnvFilter::new(mj_worker::DEFAULT_WORKER_LOG_FILTER), None)
        }
        Err(error @ std::env::VarError::NotUnicode(_)) => (
            EnvFilter::new(mj_worker::DEFAULT_WORKER_LOG_FILTER),
            Some(error.to_string()),
        ),
    };
    tracing_subscriber::fmt()
        .with_ansi(false)
        .with_env_filter(filter)
        .with_writer(mj_core::logging::stderr_writer)
        .try_init()
        .map_err(|error| anyhow::anyhow!("install Mjolnir stderr subscriber: {error}"))?;
    if let Some(error) = filter_error {
        tracing::warn!(%error, "ignored invalid RUST_LOG filter");
    }
    Ok(())
}

/// Clean the worker itself as well as its harnesses: Git and other target-side
/// helpers must not inherit controller or build-tool variables either.
#[cfg(unix)]
fn bootstrap_login_environment(
    cli: &Cli,
    // The root lock descriptor only crosses the login re-exec, which is a Unix
    // process detail; the non-Unix arm below reports the missing worker.
    #[cfg_attr(not(unix), allow(unused_variables))] owner: Option<&WorkerRootOwner>,
) -> Result<()> {
    if cli.login_environment_ready {
        return mj_harness_install::login_environment::initialize_from_parent();
    }
    let Command::Worker(args) = &cli.command;
    let needs_login = match &args.command {
        WorkerCommand::Run { config, .. } => Some(
            mj_core::worker_launch::WorkerLaunchConfig::read(config)?.run_mode
                != mj_core::worker_launch::WorkerRunMode::CheckpointOnly,
        ),
        WorkerCommand::PrepareHarness { .. }
        | WorkerCommand::DiscoverConfig { .. }
        | WorkerCommand::Diff { .. }
        | WorkerCommand::Bundle { .. }
        | WorkerCommand::PushBranch { .. } => Some(true),
        _ => None,
    };
    if needs_login.is_none() {
        return Ok(());
    }
    #[cfg(unix)]
    {
        use std::os::unix::process::CommandExt;
        let needs_login = needs_login.expect("login requirement was checked");
        let mut environment = if needs_login {
            mj_harness_install::login_environment::discover()?
        } else {
            mj_harness_install::login_environment::bootstrap()?
        };
        if let WorkerCommand::Run { config, .. } | WorkerCommand::PrepareHarness { config } =
            &args.command
        {
            let launch = WorkerLaunchConfig::read(config)?;
            // On a container target the worker's own environment is the image's
            // declared `ENV`, which a minimal-seed login shell cannot reproduce.
            // Restore it before the deliberate target settings, which win.
            // This runs before the environment-clearing re-exec, so the ambient
            // environment is still the container's.
            if launch.seed_image_environment {
                mj_harness_install::login_environment::overlay_image_environment(
                    &mut environment,
                    std::env::vars(),
                );
                if let WorkerCommand::Run { root, .. } = &args.command
                    && !launch.no_github_credentials
                {
                    mj_worker::worker_runtime::seed_container_github_token(root, std::env::vars())?;
                }
            }
            let mut target_environment = launch.target_environment;
            if target_environment
                .remove(mj_core::worker_launch::SESSION_NITRO_MBX_ENV)
                .is_some()
            {
                environment.remove("MJ_MBX_CONFIG_DIR");
                // Drop settings inherited from login scripts and the image
                // overlay, then restore only the engine's remote settings.
                environment.retain(|name, _| {
                    !name.starts_with(mj_core::worker_launch::MBX_REMOTE_ENV_PREFIX)
                });
                for name in mj_core::worker_launch::MBX_REMOTE_ENVIRONMENT {
                    if let Ok(value) = std::env::var(name) {
                        environment.insert(name.to_owned(), value);
                    }
                }
            }
            environment.extend(target_environment);
            if launch.no_github_credentials {
                mj_core::credentials::remove_github_authentication_environment(&mut environment);
            }
        }
        if let WorkerCommand::PushBranch { root, .. } = &args.command {
            let launch =
                WorkerLaunchConfig::read(&root.join("launch.json")).with_context(|| {
                    let guidance = mj_worker::worker_runtime::SESSION_SETUP_GUIDANCE;
                    format!("load branch export target settings; {guidance}")
                })?;
            environment.extend(launch.target_environment);
            mj_worker::worker_runtime::attach_session_git_environment(
                root,
                &mut environment,
                launch.no_github_credentials,
            )?;
        }
        // The worker consumes this setting from its launch map. It never
        // enters the process environment where subprocesses could inherit it.
        environment.remove(mj_core::jev::FASTINO_KEY_ENVIRONMENT);
        environment.remove(mj_core::worker_launch::SESSION_GIT_CONFIG_INCLUDE_PATH);
        // The reliability lab's crash hooks run inside the worker after this
        // environment-isolating re-exec. Carry only those feature-gated test
        // controls across; ordinary launcher variables must stay excluded.
        #[cfg(feature = "test-hooks")]
        for name in [
            "MJ_CHAOS_ISOLATED",
            "MJ_TEST_HOOK",
            "MJ_TEST_HOOK_DIR",
            "MJ_TEST_GLIDE_ENDPOINT",
        ] {
            if let Ok(value) = std::env::var(name) {
                environment.insert(name.to_owned(), value);
            }
        }
        let executable = if cfg!(target_os = "linux") {
            PathBuf::from("/proc/self/exe")
        } else {
            std::env::current_exe()?
        };
        if let WorkerCommand::Run { root, .. } = &args.command {
            record_startup_step(root, "re-exec");
        }
        let mut arguments = std::env::args_os();
        let argv0 = arguments
            .next()
            .context("worker executable argument is missing")?;
        let mut command = std::process::Command::new(executable);
        command
            // Lifecycle probes identify the installed `hel worker run --root`
            // prefix. Keep it intact across re-exec, including argv[0].
            .arg0(argv0)
            .args(arguments)
            .arg("--login-environment-ready")
            .env_clear()
            .envs(environment);
        if let Some(owner) = owner {
            let fd = owner.set_reexec_inheritance(true)?;
            command.arg("--worker-root-lock-fd").arg(fd.to_string());
        }
        let error = command.exec();
        if let Some(owner) = owner {
            owner.set_reexec_inheritance(false)?;
        }
        Err(error).context("start worker with target login environment")
    }
    #[cfg(not(unix))]
    Ok(())
}

#[cfg(windows)]
fn bootstrap_login_environment(_: &Cli, _: Option<&WorkerRootOwner>) -> Result<()> {
    Ok(())
}

/// `mj-worker microvm ...`: the Nitro Sandbox host engine and guest agent.
/// They have their own command line (a Podman-compatible one), so they are
/// dispatched before the worker's parser sees the arguments.
#[cfg(not(target_os = "linux"))]
fn run_microvm() -> Result<()> {
    anyhow::bail!("mj-worker microvm runs only on Linux hosts")
}

#[cfg(target_os = "linux")]
fn run_microvm() -> Result<()> {
    install_stderr_logging()?;
    let arguments: Vec<_> = std::env::args_os().skip(2).collect();
    // Engine failures exit 125, as Podman's do.
    let status = match mj_microvm::main(arguments) {
        Ok(status) => status,
        Err(error) => {
            mj_core::diagnostic_stderr!("Error: {error:#}");
            125
        }
    };
    std::process::exit(status);
}

fn main() -> Result<()> {
    // First, before any thread or child: the harness and its tools inherit it.
    mj_core::subprocess::raise_open_file_limit();
    mj_core::worker_build::install(mj_build_id::identity());
    #[cfg(feature = "test-hooks")]
    {
        mj_core::test_hooks::enable_test_hooks();
        if std::env::var("MJ_CHAOS_ISOLATED").as_deref() == Ok("1")
            && let Ok(endpoint) = std::env::var("MJ_TEST_GLIDE_ENDPOINT")
        {
            mj_core::test_hooks::set_test_glide_endpoint(endpoint);
        }
    }
    std::hint::black_box(mj_build_id::WORKER_BUILD_STAMP);
    if std::env::args_os()
        .nth(1)
        .is_some_and(|word| word == "microvm")
    {
        return run_microvm();
    }
    // The standalone worker uses the same ring provider as the daemon.
    let _ = rustls::crypto::ring::default_provider().install_default();
    install_stderr_logging()?;
    let cli = Cli::parse();
    let Command::Worker(args) = &cli.command;
    if let WorkerCommand::InspectRoot {
        root,
        mode,
        command_ids,
    } = &args.command
    {
        use mj_worker::relay::inspect::{
            INSPECT_ROOT_IN_USE_EXIT_CODE, InspectError, inspect_root,
        };
        match inspect_root(root, mode, command_ids) {
            Ok(value) => println!("{value}"),
            Err(InspectError::InUse) => {
                println!(
                    "{}",
                    serde_json::json!({"error": "root_in_use_by_live_worker"})
                );
                std::process::exit(INSPECT_ROOT_IN_USE_EXIT_CODE);
            }
            Err(InspectError::Unsupported(version)) => {
                println!(
                    "{}",
                    serde_json::json!({"error": "unsupported_schema_version", "format_version": version})
                );
                std::process::exit(1);
            }
            Err(InspectError::Other(error)) => {
                println!("{}", serde_json::json!({"error": format!("{error:#}")}));
                std::process::exit(1);
            }
        }
        return Ok(());
    }
    let discovery = matches!(&args.command, WorkerCommand::DiscoverConfig { .. });
    let root_owner = match &args.command {
        WorkerCommand::Run { root, .. } => {
            #[cfg(unix)]
            let owner = match cli.worker_root_lock_fd {
                Some(fd) => WorkerRootOwner::from_reexec(root, fd)?,
                None => WorkerRootOwner::acquire(root)?,
            };
            #[cfg(not(unix))]
            let owner = WorkerRootOwner::acquire(root)?;
            #[cfg(unix)]
            owner.prepare_startup(cli.login_environment_ready)?;
            #[cfg(windows)]
            owner.clear_startup_records();
            Some(owner)
        }
        _ => None,
    };
    // A detached worker's only channel is its root directory, so the exit
    // record has to cover the whole of startup: a panic or an error in the
    // login-environment bootstrap or in the runtime build happens before
    // `run_command` and would otherwise leave nothing behind at all.
    if let Some(owner) = &root_owner {
        install_worker_last_words(owner.root(), owner.exit_gate());
    }
    #[cfg(windows)]
    let mut worker_job = None;
    #[cfg(windows)]
    let setup = if root_owner.is_some() {
        let pid = std::process::id();
        mj_core::subprocess::process_birth_identity(pid)
            .and_then(|birth| {
                mj_core::subprocess::OwnedJob::assign_current_process_named(
                    &mj_core::subprocess::worker_job_name(pid, &birth),
                )
            })
            .map(|job| worker_job = Some(job))
    } else {
        Ok(())
    };
    #[cfg(not(windows))]
    let setup: Result<()> = Ok(());
    // The exit record is written before the runtime drops: dropping it closes
    // every control.sock client, and a controller that sees that close then
    // reads this file, so it has to be on disk already. Errors from the worker
    // run itself are recorded by `run_daemon_owned` before it disconnects its
    // clients; this covers the rest, serialized through the same exit gate.
    let (result, runtime) = match setup {
        Ok(()) => {
            if let Some(owner) = &root_owner {
                record_startup_step(owner.root(), "start");
            }
            match build_worker_runtime(
                &cli,
                root_owner.as_ref().map(WorkerRootOwner::root),
                root_owner.as_ref(),
            ) {
                Ok(runtime) => (
                    runtime.block_on(run_command(cli.command, root_owner.as_ref())),
                    Some(runtime),
                ),
                Err(error) => (Err(error), None),
            }
        }
        Err(error) => (Err(error), None),
    };
    if let Some(owner) = &root_owner {
        record_worker_exit(owner, &result);
    }
    drop(runtime);
    if discovery && result.is_err() {
        std::process::exit(1);
    }
    if let Err(error) = &result
        && let Some(refusal) = error.downcast_ref::<ExportRefused>()
    {
        // A refusal is a precondition the caller can fix, so it leaves the
        // process with its own exit code and the reason; the daemon turns that
        // pair into a 409 rather than a 500. The reason goes to standard
        // output, which carries nothing else now, because standard error also
        // carries this process's log. It goes to standard error as well for a
        // daemon that predates reading it from standard output.
        mj_core::diagnostic_stdout!("{refusal}");
        let _ = std::io::Write::flush(&mut std::io::stdout());
        mj_core::diagnostic_stderr!("{refusal}");
        let _ = std::io::Write::flush(&mut std::io::stderr());
        // The kernel closes the job at process teardown; dropping it here kills this process prematurely.
        #[cfg(windows)]
        std::mem::forget(worker_job);
        std::process::exit(EXPORT_REFUSED_EXIT_CODE);
    }
    #[cfg(windows)]
    {
        let _ = std::io::Write::flush(&mut std::io::stdout());
        let _ = std::io::Write::flush(&mut std::io::stderr());
        // Keep the self-containing job until process teardown so exit records and status survive.
        std::mem::forget(worker_job);
    }
    result
}

/// Write the worker's exit record for `result`, unless one was already
/// written. An `ExportRefused` is a precondition the caller can fix and has
/// its own exit path, so it leaves no record.
fn record_worker_exit(owner: &WorkerRootOwner, result: &Result<()>) {
    match result {
        Ok(()) => {
            owner
                .exit_gate()
                .record_once(|| write_worker_exit_record(owner.root(), "worker stopped"));
        }
        Err(error) if error.downcast_ref::<ExportRefused>().is_some() => {}
        Err(error) => {
            owner.record_exit_error(error);
        }
    }
}

/// Tokio worker threads for every `hel worker` process. Tokio's default is one
/// per visible CPU, so on a 96-CPU host with no `--cpus` limit each of a
/// session's five worker processes held about 96 threads. With sub-agents
/// that filled the container's pids limit and killed the parent's harness.
/// These processes mostly relay messages and wait on I/O, so a few threads
/// are enough whatever the host size.
const WORKER_RUNTIME_THREADS: usize = 4;

fn build_worker_runtime(
    cli: &Cli,
    exit_root: Option<&Path>,
    owner: Option<&WorkerRootOwner>,
) -> Result<tokio::runtime::Runtime> {
    #[cfg(windows)]
    let _ = exit_root;
    #[cfg(unix)]
    if let Some(root) = exit_root {
        record_startup_step(root, mj_core::relay::WORKER_STARTUP_STEP_LOGIN_ENVIRONMENT);
    }
    #[cfg(unix)]
    let Command::Worker(args) = &cli.command;
    #[cfg(unix)]
    if let WorkerCommand::Run { root, .. } = &args.command {
        mj_worker::worker_runtime::reload_commit::roll_forward_pending_reload_if_any(root)
            .map_err(|error| {
                anyhow::Error::new(mj_core::relay::WorkerHarnessStartupFailure {
                    kind: None,
                    message: format!("recover committed harness reload: {error:#}"),
                })
            })?;
    }
    bootstrap_login_environment(cli, owner).context("initialize worker environment")?;
    if let Some(root) = exit_root {
        record_startup_step(root, "runtime");
    }
    tokio::runtime::Builder::new_multi_thread()
        .worker_threads(WORKER_RUNTIME_THREADS)
        // Tokio's 2 MiB default overflows in debug reload preparation through
        // harness installation and run_bounded_observed; 8 MiB matches the
        // Linux main-thread stack used for initial startup.
        .thread_stack_size(8 * 1024 * 1024)
        .enable_all()
        .build()
        .context("build Tokio runtime")
}

async fn run_command(command: Command, owner: Option<&WorkerRootOwner>) -> Result<()> {
    let Command::Worker(args) = command;
    match args.command {
        #[cfg(windows)]
        WorkerCommand::Launch { root, config } => {
            let log = root.join(format!(
                "worker-launch-{}.log",
                mj_core::state::new_session_id()?
            ));
            let mut command = std::process::Command::new(std::env::current_exe()?);
            command
                .arg("worker")
                .arg("run")
                .arg("--root")
                .arg(&root)
                .arg("--config")
                .arg(&config);
            let pid = mj_core::subprocess::spawn_detached_worker_windows(&mut command, &log)?;
            println!("{pid}");
            Ok(())
        }
        WorkerCommand::InspectRoot { .. } => {
            unreachable!("inspection is handled before runtime startup")
        }
        WorkerCommand::Run { config, .. } => {
            lead_process_group();
            #[cfg(target_os = "linux")]
            let _orphan_reaper = {
                use mj_core::subprocess::orphans;
                let mut children =
                    tokio::signal::unix::signal(tokio::signal::unix::SignalKind::child())?;
                orphans::become_subreaper()?;
                mj_core::runtime::spawn(async move {
                    while children.recv().await.is_some() {
                        match mj_core::runtime::spawn_blocking(orphans::reap_adopted_children).await
                        {
                            Ok(Ok(())) => {}
                            error => tracing::warn!(?error, "worker orphan reaper failed"),
                        }
                    }
                })
            };
            // `main` installed the panic hook and writes the exit record for
            // every error this returns.
            run_daemon_owned(
                owner.context("worker run has no root ownership")?,
                WorkerLaunchConfig::read(&config)?,
            )
            .await
        }
        WorkerCommand::PrepareHarness { config } => {
            prepare_managed_harness(WorkerLaunchConfig::read(&config)?).await
        }
        WorkerCommand::Proxy { root } => proxy(root).await,
        WorkerCommand::DiscoverConfig { spec } => {
            let spec = serde_json::from_slice(&std::fs::read(spec)?)?;
            match mj_worker::worker_runtime::discover_profile_config(spec).await {
                Ok(config) => {
                    println!("{}", serde_json::to_string(&config)?);
                    Ok(())
                }
                // The caller reads stdout for the reason it may show; the
                // log on stderr stays diagnostics.
                Err(error) => {
                    mj_core::diagnostic_stdout!("{error:#}");
                    let _ = std::io::Write::flush(&mut std::io::stdout());
                    Err(error)
                }
            }
        }
        WorkerCommand::AcpSupervisor { spec } => {
            let result = run_acp_supervisor(AcpSupervisorSpec::read(&spec)?).await;
            #[cfg(windows)]
            {
                // Tokio stdin uses a blocking reader which can outlive a child that exited first.
                if let Err(error) = result {
                    tracing::error!(%error, "ACP supervisor failed");
                    std::process::exit(1);
                }
                std::process::exit(0);
            }
            #[cfg(unix)]
            result
        }
        WorkerCommand::AuthorizedKeys(args) => match args.command {
            AuthorizedKeysCommand::Install {
                path,
                operation_id,
                from,
                command,
                public_key,
            } => mj_worker::authorized_keys::install_key(
                &path,
                &operation_id,
                &from,
                &command,
                &public_key,
            ),
            AuthorizedKeysCommand::Remove { path, operation_id } => {
                mj_worker::authorized_keys::remove_key(&path, &operation_id).map(|_| ())
            }
            AuthorizedKeysCommand::Reconcile {
                path,
                keep_operations,
            } => {
                let keep = keep_operations.into_iter().collect();
                let removed = mj_worker::authorized_keys::reconcile_keys(&path, &keep)?;
                println!("{removed}");
                Ok(())
            }
        },
        WorkerCommand::ExportMoveStream {
            archive,
            keep_dir,
            skip,
        } => {
            let mut stdout = std::io::stdout().lock();
            mj_checkpoint::move_stream::write_move_stream(
                &mut stdout,
                &archive,
                keep_dir.as_deref(),
                &skip,
            )?;
            Ok(())
        }
        WorkerCommand::ReceiveMoveStream {
            archive,
            expected_sha256,
            keep_dir,
        } => {
            let mut stdin = std::io::stdin().lock();
            let receipt = mj_checkpoint::move_stream::receive_move_stream(
                &mut stdin,
                &archive,
                &expected_sha256,
                keep_dir.as_deref(),
            )?;
            println!("{}", serde_json::to_string(&receipt)?);
            Ok(())
        }
        WorkerCommand::Liveness { root } => {
            println!("{}", mj_worker::worker_stop::liveness(&root)?.token());
            Ok(())
        }
        WorkerCommand::Holder { root } => {
            if let Some(pid) = mj_worker::worker_stop::holder(&root)? {
                println!("{pid}");
            }
            Ok(())
        }
        WorkerCommand::Stop { root, kill } => mj_worker::worker_stop::stop(
            &root,
            if kill {
                std::time::Duration::ZERO
            } else {
                mj_worker::worker_stop::TERM_GRACE
            },
        ),
        WorkerCommand::Quiesce {
            root,
            operation,
            checkout,
            child_sessions,
        } => {
            #[cfg(any(target_os = "linux", target_os = "macos"))]
            return mj_worker::worker_stop::suspension::request(
                &root,
                &operation,
                &checkout,
                child_sessions,
            );
            #[cfg(not(any(target_os = "linux", target_os = "macos")))]
            {
                let _ = (root, operation, checkout, child_sessions);
                anyhow::bail!("managed checkout quiescence requires Linux or macOS");
            }
        }
        WorkerCommand::IdentityAlive { pid, start } => {
            let alive = mj_core::worker_suspend::WorkerIdentity { pid, start }.is_alive()?;
            println!("{}", if alive { "alive" } else { "dead" });
            Ok(())
        }
        WorkerCommand::BuildId => {
            println!("{}", mj_core::worker_build::worker_build_id());
            Ok(())
        }
        WorkerCommand::ResolveSuspendBlockers { spec } => {
            let result = mj_worker::checkpoint::resolve_suspend_blockers_from_spec_file(&spec)?;
            println!("{}", serde_json::to_string(&result)?);
            Ok(())
        }
        WorkerCommand::SuspendPreflight { spec } => {
            let result = mj_worker::checkpoint::suspend_preflight_from_spec_file(&spec)?;
            println!("{}", serde_json::to_string(&result)?);
            Ok(())
        }
        WorkerCommand::ExportCheckpoint { spec } => {
            let checkpoint =
                mj_worker::checkpoint::export_from_spec_file(&spec).map_err(|error| {
                    if let Some(reason) =
                        error.downcast_ref::<mj_checkpoint::snapshot::SnapshotRefused>()
                    {
                        anyhow::Error::new(ExportRefused(reason.to_string()))
                    } else {
                        error
                    }
                })?;
            println!("{}", serde_json::to_string(&checkpoint)?);
            Ok(())
        }
        WorkerCommand::CaptureCheckpoint => {
            let checkpoint =
                mj_worker::checkpoint::capture_from_spec_reader(&mut std::io::stdin().lock())?;
            println!("{}", serde_json::to_string(&checkpoint)?);
            Ok(())
        }
        WorkerCommand::PackCheckpoint => {
            let checkpoint =
                mj_worker::checkpoint::pack_from_spec_reader(&mut std::io::stdin().lock())?;
            println!("{}", serde_json::to_string(&checkpoint)?);
            Ok(())
        }
        WorkerCommand::RestoreCheckpoint {
            spec,
            missing_parent,
            missing_checkout,
            relay_seed,
        } => {
            if missing_parent {
                mj_worker::checkpoint::restore_missing_from_spec_file(&spec, relay_seed.as_deref())
            } else if missing_checkout {
                mj_worker::checkpoint::restore_checkout_from_spec_file(&spec)
            } else {
                mj_worker::checkpoint::restore_from_spec_file(&spec)
            }
        }
        WorkerCommand::DiscardQueuedPrompts {
            root,
            session_id,
            command_id,
        } => mj_worker::checkpoint::discard_queued_prompts_before_start(
            &root,
            &session_id,
            &command_id,
        ),
        WorkerCommand::InstallResource { destination } => {
            mj_checkpoint::resources::install_resource_stream(std::io::stdin(), &destination)
        }
        WorkerCommand::UtilMcp {
            socket,
            harness,
            github_subscribe,
        } => mj_worker_mcp::util_mcp::serve_stdio(&socket, harness, github_subscribe),
        WorkerCommand::MemoryMcp {
            _root: _,
            history_socket,
        } => mj_worker_mcp::memory_mcp::run_mcp_stdio(history_socket),
        WorkerCommand::MailboxHook {
            socket,
            event,
            format,
        } => {
            let format = match format.as_str() {
                "antigravity" => mj_worker::mailbox_hook::HookOutputFormat::Antigravity,
                _ => mj_worker::mailbox_hook::HookOutputFormat::Standard,
            };
            mj_worker::mailbox_hook::run_with_format(&socket, &event, format)
        }
        WorkerCommand::MailboxRequest { socket } => mj_worker::mailbox_hook::request(&socket),

        WorkerCommand::SubagentMcp {
            socket,
            harness,
            role,
            agent_mailboxes_enabled: _,
            subtle_subagents,
            review_gate: _,
            review_server,
        } => {
            if review_server {
                mj_worker_mcp::subagent_mcp::run_review_mcp_stdio(&socket, harness, role)
            } else {
                mj_worker_mcp::subagent_mcp::run_mcp_stdio(
                    &socket,
                    harness,
                    role,
                    mj_worker_mcp::subagent_mcp::ParentTools {
                        oracle: false,
                        subtle_subagents,
                        orchestrators_enabled: false,
                    },
                )
            }
        }
        WorkerCommand::Diff {
            repository,
            base,
            branch,
            paths,
            patch,
            json,
        } => {
            if patch {
                let patch = mj_checkpoint::archive::session_diff_patch_bytes(
                    &mj_checkpoint::archive::SystemGit,
                    &repository,
                    base.as_deref(),
                    branch.as_deref(),
                )
                .map_err(export_error)?;
                return write_stdout(&patch);
            }
            let result = mj_checkpoint::archive::session_diff_details(
                &mj_checkpoint::archive::SystemGit,
                &repository,
                base.as_deref(),
                branch.as_deref(),
                &paths,
            )
            .map_err(export_error)?;
            if json {
                write_stdout(&serde_json::to_vec(&result)?)
            } else {
                write_stdout(result.diff.as_bytes())
            }
        }
        WorkerCommand::Bundle {
            repository,
            base,
            branch,
        } => {
            let bundle = mj_checkpoint::archive::session_bundle_bytes(
                &mj_checkpoint::archive::SystemGit,
                &repository,
                base.as_deref(),
                branch.as_deref(),
                // A checkout that recorded no launch base is bundled against
                // what its origin already has, as a suspended session's is.
                true,
                None,
            )
            .map_err(export_error)?;
            write_stdout(&bundle)
        }
        WorkerCommand::ReadFile { root, path } => write_stdout(
            &mj_checkpoint::archive::read_session_file(&root, &path).map_err(export_error)?,
        ),
        WorkerCommand::Fetch {
            path,
            mut roots,
            temp,
            list,
        } => {
            let mode = if list {
                mj_checkpoint::archive::FetchMode::Listing
            } else {
                mj_checkpoint::archive::FetchMode::Content
            };
            // The session temporary directory is part of the caller's `--temp`
            // permission. An older worker never wrote this file; `--temp` then
            // keeps today's rule: this process's temporary directory and `/tmp`.
            if temp && let Some(session_temp) = recorded_session_temp_dir() {
                roots.push(session_temp);
            }
            let fetched = mj_checkpoint::archive::fetch_session_path(
                &path,
                &roots,
                temp,
                mode,
                mj_checkpoint::archive::create_fetch_spool()?,
            )
            .map_err(export_error)?;
            mj_core::test_hooks::reach_test_hook("fetch_source_ready")?;
            fetched.write_to(std::io::stdout().lock())
        }
        WorkerCommand::StoreFetch {
            session,
            source,
            directory,
            length,
        } => {
            let kind = if directory {
                mj_checkpoint::archive::FetchedKind::Directory
            } else {
                mj_checkpoint::archive::FetchedKind::File
            };
            let saved = mj_checkpoint::archive::FetchedPath::store(
                kind,
                source,
                &std::env::temp_dir(),
                &session,
                length as u64,
                std::io::stdin().lock(),
            )?;
            write_stdout(&serde_json::to_vec(&saved)?)
        }
        WorkerCommand::WriteFile {
            root,
            path,
            overwrite,
            length,
        } => {
            let mut stdin = std::io::stdin().lock();
            mj_checkpoint::archive::write_session_file_from_reader(
                &root, &path, &mut stdin, length, overwrite,
            )
            .map(|_| ())
            .map_err(export_error)
        }
        WorkerCommand::PushBranch {
            repository, branch, ..
        } => {
            let pushed = mj_checkpoint::archive::push_branch(
                &mj_checkpoint::archive::SystemGit,
                &repository,
                &branch,
            )
            .map_err(push_error)?;
            println!("{}", serde_json::to_string(&pushed)?);
            Ok(())
        }
    }
}

/// A precondition an export could not meet, carried out of `run_command` so
/// `main` can answer with [`EXPORT_REFUSED_EXIT_CODE`].
#[derive(Debug)]
struct ExportRefused(String);

impl std::fmt::Display for ExportRefused {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.0)
    }
}

impl std::error::Error for ExportRefused {}

fn export_error(error: SessionExportError) -> anyhow::Error {
    match error {
        SessionExportError::Refused(reason) => anyhow::Error::new(ExportRefused(reason)),
        SessionExportError::Failed(error) => error,
    }
}

fn push_error(error: PushBranchError) -> anyhow::Error {
    match error {
        refusal @ (PushBranchError::NoRemote | PushBranchError::InvalidBranch(_)) => {
            anyhow::Error::new(ExportRefused(refusal.to_string()))
        }
        PushBranchError::Failed(error) => error,
    }
}

/// File name, beside the installed `hel`, of the session temporary directory.
const SESSION_TEMP_DIR_FILE: &str = "session-temp-dir";

/// The session temporary directory recorded next to this worker binary.
///
/// `argv[0]` is `{worker root}/hel` even when that path is a symlink. The
/// file is absent when an older worker started the session.
fn recorded_session_temp_dir() -> Option<PathBuf> {
    let argv0 = PathBuf::from(std::env::args_os().next()?);
    let parent = argv0.parent()?;
    // SSH and EC2 targets launch `.local/share/hel/workers/<id>/hel` relative to
    // the directory the command runs in, so resolve a relative parent against
    // it. An empty parent means `hel` came from a `PATH` search: there is no
    // worker root to read, and the working directory must not stand in for it.
    let install_dir = if parent.is_absolute() {
        parent.to_path_buf()
    } else if parent.as_os_str().is_empty() {
        return None;
    } else {
        std::env::current_dir().ok()?.join(parent)
    };
    let directory = std::fs::read_to_string(install_dir.join(SESSION_TEMP_DIR_FILE)).ok()?;
    if directory.is_empty() {
        None
    } else {
        Some(PathBuf::from(directory))
    }
}

/// Write an export payload to standard output unchanged. A diff and a file are
/// bytes the caller reassembles, so nothing may add or trim a newline.
fn write_stdout(bytes: &[u8]) -> Result<()> {
    use std::io::Write as _;
    let mut stdout = std::io::stdout().lock();
    stdout
        .write_all(bytes)
        .context("write to standard output")?;
    stdout.flush().context("flush standard output")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn memory_mcp_ignores_the_legacy_root_argument() {
        let cli = Cli::try_parse_from([
            "hel",
            "worker",
            "memory-mcp",
            "--root",
            "/profile/projects/session/memory",
            "--history-socket",
            "/worker/control.sock",
        ])
        .unwrap();
        assert!(matches!(
            cli.command,
            Command::Worker(WorkerArgs {
                command: WorkerCommand::MemoryMcp { history_socket: Some(socket), .. }
            }) if socket == Path::new("/worker/control.sock")
        ));
    }

    // Hard-won: d7ca109e4: a panic hook writing to a full stderr must preserve the reserved record without aborting.
    // /dev/full exists only on Linux; macOS has no equivalent full device, so this
    // real-disk worker check is scoped to Linux.
    #[cfg(target_os = "linux")]
    #[test]
    fn full_stderr_keeps_worker_diagnostics_alive_and_panic_records_the_tail() {
        const CHILD_ROOT: &str = "MJ_TEST_FULL_STDERR_ROOT";
        if let Some(root) = std::env::var_os(CHILD_ROOT) {
            let root = PathBuf::from(root);
            use std::io::Write;
            use std::os::fd::AsRawFd;
            let full = std::fs::OpenOptions::new()
                .write(true)
                .open("/dev/full")
                .unwrap();
            // SAFETY: this isolated child owns stderr, and the descriptor is open.
            assert!(unsafe { libc::dup2(full.as_raw_fd(), libc::STDERR_FILENO) } >= 0);
            assert_eq!(
                std::io::stderr()
                    .write_all(b"ENOSPC probe\n")
                    .unwrap_err()
                    .raw_os_error(),
                Some(libc::ENOSPC)
            );
            install_worker_last_words(&root, ExitRecordGate::default());
            install_stderr_logging().unwrap();
            mj_worker::exit_record::reserve(&root).unwrap();
            for index in 0..1000 {
                mj_core::diagnostic_stderr!("startup diagnostic {index}");
                tracing::warn!(index, "still running with full stderr");
            }
            assert_eq!(
                mj_core::logging::stderr_writer()
                    .dropped_lines()
                    .unwrap()
                    .count,
                2000
            );
            assert!(
                mj_core::logging::stderr_writer()
                    .recent_log()
                    .concat()
                    .contains("still running with full stderr")
            );
            std::fs::write(root.join("survived"), "alive").unwrap();
            let result = std::panic::catch_unwind(|| panic!("intentional full-stderr panic"));
            assert!(result.is_err());
            return;
        }
        let root = tempfile::tempdir().unwrap();
        let mut command = std::process::Command::new(std::env::current_exe().unwrap());
        command
            .args([
                "--exact",
                "tests::full_stderr_keeps_worker_diagnostics_alive_and_panic_records_the_tail",
                "--nocapture",
            ])
            .env(CHILD_ROOT, root.path())
            .env("MJ_DATA_DIR", root.path().join("data"))
            .env("RUST_BACKTRACE", "1");
        let output = mj_core::subprocess::run_capturing_stdout(&mut command).unwrap();
        assert!(output.status.success(), "{output:?}");
        assert!(root.path().join("survived").exists());
        let bytes = std::fs::read(root.path().join(mj_core::relay::WORKER_EXIT_FILE)).unwrap();
        assert_eq!(
            bytes.len(),
            mj_worker::exit_record::RESERVED_EXIT_RECORD_BYTES
        );
        let record: serde_json::Value = serde_json::from_slice(&bytes).unwrap();
        assert!(
            record["reason"]
                .as_str()
                .unwrap()
                .contains("intentional full-stderr panic")
        );
        let tail = record["recent_log"].to_string();
        let diagnostics = format!("{}{tail}", record["reason"].as_str().unwrap());
        assert!(diagnostics.contains("mj_core::logging::panic_message"));
    }

    /// A precondition failure leaves its reason on the process, not a generic
    /// error: the daemon maps this exit code to a 409 carrying that reason.
    // Hard-won: 5d4d3a8: Caller-fixable export refusals were returned as server errors indistinguishable from broken git.
    #[test]
    fn an_export_precondition_failure_carries_the_refusal_exit_code() {
        let root = tempfile::tempdir().unwrap();
        let error = export_error(
            mj_checkpoint::archive::read_session_file(root.path(), Path::new("../secret.txt"))
                .unwrap_err(),
        );
        let refusal = error
            .downcast_ref::<ExportRefused>()
            .expect("a path leaving the workspace is a refusal");
        assert!(
            refusal.to_string().contains(".."),
            "the refusal names the reason: {refusal}"
        );
        assert_eq!(EXPORT_REFUSED_EXIT_CODE, 3);

        let missing_remote = push_error(PushBranchError::NoRemote);
        assert_eq!(
            missing_remote
                .downcast_ref::<ExportRefused>()
                .map(ToString::to_string),
            Some("no push remote configured".to_owned())
        );

        // A push that actually ran and failed is not a refusal; it stays an
        // ordinary error so the daemon reports it as a failure.
        let failed = push_error(PushBranchError::Failed(anyhow::anyhow!("git exploded")));
        assert!(failed.downcast_ref::<ExportRefused>().is_none());
    }

    // Hard-won: #1543: the receiving worker also capped fetched artifacts at 16 MiB.
    #[test]
    fn fetch_storage_accepts_large_files_and_refuses_truncated_input() {
        use mj_core::targets::{CancellableProcessExecutor, CommandExecutor, CommandSpec};
        const CHILD_ROOT: &str = "MJ_TEST_FETCH_STORAGE_ROOT";
        const SOURCE: &str = "/workspace/λ binary.dat";
        const SESSION: &str = "source-session";
        const LENGTH: usize = 17 * 1024 * 1024;
        if std::env::var_os(CHILD_ROOT).is_some() {
            tokio::runtime::Runtime::new()
                .unwrap()
                .block_on(run_command(
                    Command::Worker(WorkerArgs {
                        command: WorkerCommand::StoreFetch {
                            session: SESSION.into(),
                            source: SOURCE.into(),
                            directory: false,
                            length: LENGTH,
                        },
                    }),
                    None,
                ))
                .unwrap();
            write_stdout(b"\n").unwrap();
            return;
        }
        let root = tempfile::tempdir().unwrap();
        let bytes: Vec<u8> = (0..LENGTH).map(|i| (i % 251) as u8).collect();
        let name = "tests::fetch_storage_accepts_large_files_and_refuses_truncated_input";
        let mut command = CommandSpec::new(
            std::env::current_exe().unwrap().to_string_lossy(),
            ["--exact", name, "--nocapture", "--quiet"],
        )
        .with_sensitive_stdin(bytes.clone());
        for key in [CHILD_ROOT, "TMPDIR", "TEMP", "TMP", "MJ_DATA_DIR"] {
            command
                .env
                .insert(key.into(), root.path().to_string_lossy().into());
        }
        let execute = |command: &CommandSpec| {
            CancellableProcessExecutor::with_timeout(std::time::Duration::from_secs(30))
                .execute(command)
                .unwrap()
        };
        let output = execute(&command);
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        let saved: mj_checkpoint::archive::SavedFetch = String::from_utf8(output.stdout)
            .unwrap()
            .lines()
            .find_map(|line| serde_json::from_str(line).ok())
            .expect("worker returns saved-file metadata");
        assert!(
            saved
                .path
                .starts_with(root.path().join("mjolnir").join(SESSION))
        );
        assert_eq!(saved.source, SOURCE);
        assert_eq!(saved.bytes, LENGTH as u64);
        assert_eq!(std::fs::read(&saved.path).unwrap(), bytes);
        let truncated = command.with_sensitive_stdin(vec![0; 128 * 1024]);
        let output = execute(&truncated);
        assert_ne!(output.status, 0);
        assert!(
            String::from_utf8_lossy(&output.stdout).contains("incomplete fetch transfer")
                || String::from_utf8_lossy(&output.stderr).contains("incomplete fetch transfer")
        );
        assert_eq!(std::fs::read(&saved.path).unwrap(), bytes);
    }

    // Hard-won: #1661: fetch refused the session's own TMPDIR.
    #[test]
    fn fetch_allows_the_session_temp_dir_when_the_process_temp_dir_differs() {
        use mj_core::targets::{CancellableProcessExecutor, CommandExecutor, CommandSpec};
        const CHILD: &str = "MJ_TEST_FETCH_SESSION_TEMP";
        let mode = std::env::var(CHILD).ok();
        if let Some(mode) = mode.as_deref() {
            let path = PathBuf::from(std::env::var("MJ_TEST_FETCH_PATH").unwrap());
            let outcome = tokio::runtime::Runtime::new()
                .unwrap()
                .block_on(run_command(
                    Command::Worker(WorkerArgs {
                        command: WorkerCommand::Fetch {
                            path,
                            roots: Vec::new(),
                            temp: true,
                            list: false,
                        },
                    }),
                    None,
                ));
            match (mode, outcome) {
                ("allow", Ok(())) => return,
                ("allow", Err(error)) => panic!("{error:#}"),
                ("refuse", Err(error)) => {
                    let message = format!("{error:#}");
                    assert!(
                        message.contains("outside the directories a session shares"),
                        "{message}"
                    );
                    return;
                }
                ("refuse", Ok(())) => panic!("a path outside every fetch root was fetched"),
                _ => panic!("unknown fetch child mode {mode}"),
            }
        }

        let scratch = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
        let session_temp = tempfile::TempDir::new_in(&scratch).unwrap();
        let process_temp = tempfile::TempDir::new_in(&scratch).unwrap();
        let outside = tempfile::TempDir::new_in(&scratch).unwrap();
        let evidence = session_temp.path().join("evidence.txt");
        std::fs::write(&evidence, b"session-temp-ok").unwrap();
        let secret = outside.path().join("secret.txt");
        std::fs::write(&secret, b"no").unwrap();
        let marker = std::env::current_exe()
            .unwrap()
            .parent()
            .unwrap()
            .join(SESSION_TEMP_DIR_FILE);
        std::fs::write(&marker, session_temp.path().to_str().unwrap()).unwrap();
        struct Remove(PathBuf);
        impl Drop for Remove {
            fn drop(&mut self) {
                let _ = std::fs::remove_file(&self.0);
            }
        }
        let _remove = Remove(marker);

        let name = "tests::fetch_allows_the_session_temp_dir_when_the_process_temp_dir_differs";
        let run = |mode: &str, path: &Path| {
            let command = CommandSpec::new(
                std::env::current_exe().unwrap().to_string_lossy(),
                ["--exact", name, "--nocapture", "--quiet"],
            );
            let mut command = command;
            command.env.insert(CHILD.into(), mode.into());
            command.env.insert(
                "MJ_TEST_FETCH_PATH".into(),
                path.to_string_lossy().into_owned(),
            );
            for key in ["TMPDIR", "TEMP", "TMP"] {
                command.env.insert(
                    key.into(),
                    process_temp.path().to_string_lossy().into_owned(),
                );
            }
            CancellableProcessExecutor::with_timeout(std::time::Duration::from_secs(30))
                .execute(&command)
                .unwrap()
        };
        let allowed = run("allow", &evidence);
        assert_eq!(
            allowed.status,
            0,
            "{}",
            String::from_utf8_lossy(&allowed.stderr)
        );
        assert!(
            allowed
                .stdout
                .windows(b"session-temp-ok".len())
                .any(|window| window == b"session-temp-ok"),
            "fetched payload missing: {}",
            String::from_utf8_lossy(&allowed.stdout)
        );
        let refused = run("refuse", &secret);
        assert_eq!(
            refused.status,
            0,
            "the refusal is asserted in the child: {}",
            String::from_utf8_lossy(&refused.stderr)
        );
    }

    #[test]
    fn file_injection_streams_large_stdin_while_draining_worker_output() {
        use mj_core::targets::{CancellableProcessExecutor, CommandExecutor, CommandSpec};
        const CHILD_ROOT: &str = "MJ_TEST_FILE_INPUT_ROOT";
        if let Some(root) = std::env::var_os(CHILD_ROOT) {
            // A noisy worker must not deadlock the controller's full stdin.
            write_stdout(&vec![b'x'; 128 * 1024]).unwrap();
            tokio::runtime::Runtime::new()
                .unwrap()
                .block_on(run_command(
                    Command::Worker(WorkerArgs {
                        command: WorkerCommand::WriteFile {
                            root: root.into(),
                            path: PathBuf::from("nested/input.bin"),
                            overwrite: false,
                            length: Some(512 * 1024),
                        },
                    }),
                    None,
                ))
                .unwrap();
            return;
        }
        let root = tempfile::tempdir().unwrap();
        let bytes: Vec<u8> = (0..512 * 1024).map(|i| (i % 251) as u8).collect();
        let name = format!(
            "{}::file_injection_streams_large_stdin_while_draining_worker_output",
            module_path!()
                .strip_prefix("mj_worker::")
                .unwrap_or(module_path!())
        );
        let mut command = CommandSpec::new(
            std::env::current_exe().unwrap().to_string_lossy(),
            ["--exact", &name, "--nocapture"],
        )
        .with_sensitive_stdin(bytes.clone());
        command
            .env
            .insert(CHILD_ROOT.into(), root.path().to_string_lossy().into());
        let output = CancellableProcessExecutor::with_timeout(std::time::Duration::from_secs(30))
            .execute(&command)
            .unwrap();
        assert_eq!(
            output.status,
            0,
            "{}",
            String::from_utf8_lossy(&output.stderr)
        );
        assert!(output.stdout.len() >= 128 * 1024);
        assert_eq!(
            std::fs::read(root.path().join("nested/input.bin")).unwrap(),
            bytes
        );
        let interrupted = tempfile::tempdir().unwrap();
        command.env.insert(
            CHILD_ROOT.into(),
            interrupted.path().to_string_lossy().into(),
        );
        let truncated = command.with_sensitive_stdin(vec![0; 128 * 1024]);
        let output = CancellableProcessExecutor::with_timeout(std::time::Duration::from_secs(30))
            .execute(&truncated)
            .unwrap();
        assert_ne!(output.status, 0, "premature EOF must fail");
        assert!(
            !interrupted.path().join("nested/input.bin").exists(),
            "an interrupted upload must not publish a partial file"
        );
    }
}
