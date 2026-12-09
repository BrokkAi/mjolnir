//! Hel: a session control plane for ACP coding agents.
//!
//! This file owns the command-line surface and the one-shot subcommands. The
//! long-running surfaces live beside it: [`dashboard`] drives the terminal UI,
//! [`server`] implements the daemon-owned phone control, [`pollers`] the background
//! feeds both of them read, and [`import`] session adoption.

#[cfg(test)]
mj_core::enable_test_fixtures_on_startup!();

// glibc retained tens of GiB of freed heap across the daemon's session tasks.
// jemalloc also replaces `malloc` for C code (see the Cargo.toml feature).
#[cfg(target_os = "linux")]
#[global_allocator]
static GLOBAL_ALLOCATOR: tikv_jemallocator::Jemalloc = tikv_jemallocator::Jemalloc;

// jemalloc defaults to four arenas per CPU: 480 on a 120-vCPU host. The daemon
// runs hundreds of mostly idle blocking-pool threads, each bound to its own
// arena, so freed memory sat in partly used slabs across ~260 arenas (measured
// 2026-11-12: 380 MB of slab fragmentation and 198 MB of metadata against
// 1.6 GB live). The daemon averages under one core, so a few arenas do not
// contend. `MALLOC_CONF` still overrides this per process.
#[cfg(target_os = "linux")]
#[unsafe(export_name = "malloc_conf")]
static JEMALLOC_CONF: Option<&'static std::ffi::c_char> = Some(unsafe { &*c"narenas:8".as_ptr() });

mod acp;
mod api_client;
mod api_commands;
mod app_command;
mod daemon;
mod dashboard;
mod ec2;
mod go;
mod hints;
mod import;
mod mcp;
mod migrate;
mod pollers;
mod session_presentation;
mod simple;
mod splash;
mod terminal_background;
mod ui_command;

#[cfg(test)]
mod test_support;

use anyhow::{Context, Result, bail, ensure};
use clap::{ArgGroup, Args, Parser, Subcommand, ValueEnum};
use crossterm::clipboard::CopyToClipboard;
use crossterm::event::{
    DisableBracketedPaste, DisableMouseCapture, EnableBracketedPaste, EnableMouseCapture,
    KeyboardEnhancementFlags, PopKeyboardEnhancementFlags, PushKeyboardEnhancementFlags,
};
use crossterm::execute;
use crossterm::terminal::{
    EnterAlternateScreen, LeaveAlternateScreen, disable_raw_mode, enable_raw_mode,
};
use mj_client::logging;
use mj_core::config::Config;
use mj_core::state::{MoveSelection, MoveSessionRequest, ResumeQueueDisposition};
use std::collections::BTreeMap;
use std::io::{self, Write};

use mj_controller::controller::update::StartupUpdateNotice;
#[cfg(test)]
use mj_controller::targets::ProcessExecutor;
use ratatui::Terminal;
use ratatui::backend::CrosstermBackend;

use crate::dashboard::{DashboardExit, DetachedSessions, run_dashboard_for_workspace};
use crate::import::{ImportArgs, import};

#[derive(Debug, Parser)]
// `mj --version` names the build too (`mj 3.1.0 (rust)`), so a bug report
// says whether the Rust or the Go client was running.
#[command(
    name = "mj",
    version = mj_core::config::Implementation::running_version(),
    about = "ACP session control plane"
)]
struct Cli {
    /// Isolate configuration, database, daemon, and logs under
    /// `instances/<name>`. This is a different `mj` world, not a harness
    /// profile; explicit `MJ_CONFIG_DIR`/`MJ_DATA_DIR` still take precedence.
    #[arg(
        short = 'i',
        long,
        global = true,
        env = "MJ_INSTANCE",
        value_name = "NAME"
    )]
    instance: Option<String>,
    /// Start the dashboard without the animated startup splash, for example
    /// over a slow remote connection.
    #[arg(long, global = true, env = "MJ_NO_SPLASH")]
    no_splash: bool,
    /// Open the dashboard in this workspace, by name. Given before a command,
    /// it applies to that command when the command works in a workspace.
    #[arg(long, value_name = "NAME")]
    workspace: Option<String>,
    #[command(subcommand)]
    command: Option<Command>,
}

#[derive(Debug, Subcommand)]
// Parsed once per process, so the size of the largest subcommand's arguments
// costs nothing; the variants' sizes differ by target because their platform
// argument types do.
#[allow(clippy::large_enum_variant)]
enum Command {
    /// Build and inspect project session images from mise recipes.
    Image(image_commands::ImageArgs),
    /// Work in a folder using remembered account and target settings.
    Go(go::GoArgs),
    /// Open a minimal local session with direct Ctrl-key commands.
    Simple(simple::SimpleArgs),
    /// Open the Mjolnir Desktop app, downloading its installer first when it is not installed.
    App(app_command::AppArgs),
    /// Open the workspace selector even when Mjolnir could auto-attach, or
    /// list and create workspaces without a terminal.
    Workspaces(WorkspacesArgs),
    /// Inspect or control the persistent per-user daemon.
    Daemon(DaemonArgs),
    /// Internal persistent controller process.
    #[command(hide = true)]
    DaemonRun(DaemonRunArgs),
    #[command(hide = true)]
    DaemonWaitExit(daemon::wait_exit::DaemonWaitExitArgs),
    /// Move this Mjolnir store to another Unix host.
    Migrate(migrate::MigrateArgs),
    #[command(hide = true)]
    MigrateReceive(migrate::MigrateReceiveArgs),
    #[command(hide = true)]
    MigratePin(migrate::MigratePinArgs),
    /// Serve the Agent Client Protocol on standard input and output, running
    /// each session it creates through this daemon.
    Acp(acp::AcpArgs),
    /// Diagnose platform and configuration prerequisites.
    Doctor(DoctorArgs),
    /// Create, list, or destroy persistent EC2 hosts with rootless Podman.
    Ec2(ec2::Ec2Args),
    /// Former spelling of `mj doctor instructions`.
    #[command(hide = true)]
    Setup(SetupArgs),
    /// Adopt a native coding-agent session as a stopped Mjolnir session.
    Import(ImportArgs),
    /// Find, adopt, or explicitly destroy managed workers missing from state.
    Recover(RecoverArgs),
    /// Removed; suspend saves the session.
    #[command(hide = true)]
    Checkpoint(RemovedCommandArgs),
    /// Move a session to another configured profile and/or target.
    Move(MoveArgs),
    /// Preview or explicitly queue a storage-preserving container upgrade.
    UpgradeContainer {
        /// Session whose existing container should be inspected or upgraded.
        #[arg(long)]
        session: String,
        /// Accept loss of writable-layer state after reviewing the image preview.
        #[arg(long, conflicts_with = "cancel")]
        acknowledge_writable_layer_loss: bool,
        /// Cancel a pending upgrade before replacement starts.
        #[arg(long)]
        cancel: bool,
    },
    /// Inspect stopped sources retained by Move, or explicitly remove one.
    MoveSources {
        /// Session whose retained Move sources should be listed or cleaned up.
        #[arg(long)]
        session: String,
        /// Operation ID of the retained source to delete.
        #[arg(long)]
        cleanup: Option<String>,
        /// Confirm deletion of the retained source and its excluded files.
        #[arg(long)]
        yes: bool,
    },
    /// Sign in a profile, installing its pinned harness when needed. Live
    /// sessions pick up fresh credentials.
    Login(LoginArgs),
    /// Create a session through the API and print its id.
    New(api_commands::NewArgs),
    /// Send a prompt as the user and wait for its turn to end.
    Prompt(api_commands::PromptArgs),
    /// Cancel queued prompts while preserving the session and its current turn.
    ClearQueue(api_commands::ClearQueueArgs),
    /// Queue an external event in a session's durable mailbox.
    Event(api_commands::EventArgs),
    /// Send a message and return: from your shell, a prompt; inside a
    /// session, a message to another session or one of your sub-agents.
    Message(api_commands::MessageArgs),
    /// Block until a turn ends and print how it ended.
    Wait(api_commands::WaitArgs),
    /// Page through a session's transcript.
    Transcript(api_commands::TranscriptArgs),
    /// Read recorded token usage and coverage.
    Usage(api_commands::UsageArgs),
    /// Follow durable session events as line-delimited JSON.
    Events(api_commands::EventsArgs),
    /// Atomically upload a file to an idle session workspace.
    PutFile(api_commands::PutFileArgs),
    /// Copy a file, or a directory as a zip archive, from a session's target
    /// into this machine's temporary directory and print where it landed.
    Fetch(api_commands::FetchArgs),
    /// List structured input requests from a session.
    Elicitations(api_commands::ElicitationsArgs),
    /// Respond to a structured input request.
    Respond(api_commands::RespondArgs),
    /// Summarize a session's changes or print the diff for selected paths.
    Diff(api_commands::DiffArgs),
    /// Get a session's work out as a patch, a pushed branch, or a git bundle.
    Export(api_commands::ExportArgs),
    /// List the sessions the daemon holds.
    Sessions(api_commands::SessionsArgs),
    /// Save a recovery copy and release the environment for later Resume.
    Suspend(api_commands::SuspendArgs),
    /// Remove legacy untracked checkpoint payloads from stopped sessions.
    PurgeUntracked(api_commands::PurgeUntrackedArgs),
    /// Permanently destroy a session, its environment, and recovery archive.
    Destroy(api_commands::DestroyArgs),
    /// Read recent cleanup notices, including after a session was destroyed.
    Notices(api_commands::NoticesArgs),
    /// Resume a stopped session from its checkpoint.
    Resume(api_commands::ResumeArgs),
    /// Restart a running session's agent (replaces pre-release workers in place).
    Restart(api_commands::SessionArgs),
    /// Cancel the turn a session is running.
    InterruptTurn(api_commands::SessionArgs),
    /// Review a session's committed work, or show the review it has open.
    Review(api_commands::ReviewArgs),
    /// Stop a session's background task, or all tasks the worker can stop.
    StopTask(api_commands::StopTaskArgs),
    /// Print the API base URL.
    ApiInfo(api_commands::ApiInfoArgs),
    /// Print only the API bearer token for external HTTP clients.
    ApiToken,
    /// Print a valid GitHub App token for an owner or repository.
    GithubToken(api_commands::GithubTokenArgs),
    /// Change what the person's dashboard shows: pane sizes, which session
    /// is open, or Settings with changes staged for them to save.
    Ui(ui_command::UiArgs),
    /// Discover available models and efforts for a profile.
    Models(api_commands::ModelsArgs),
    /// Show each profile's remaining quota as the daemon last read it.
    Quota(api_commands::QuotaArgs),
    /// Show each host's CPU, RAM and disk space as the daemon last read it.
    Hosts(api_commands::HostsArgs),
    /// Apply a session configuration setting.
    SetConfig(api_commands::SetConfigArgs),
    /// Add, list, or remove the MCP servers every session receives.
    Mcp(mcp::McpArgs),
    /// Removed; kept so the old name says what replaced it.
    #[command(hide = true)]
    Close(RemovedCommandArgs),
    /// Removed; kept so the old name says what replaced it.
    #[command(hide = true)]
    CancelTurn(RemovedCommandArgs),
}

/// `--workspace` for the commands that work in a workspace. It was a global
/// option, so `--help` showed it on every command, including the many where
/// it did nothing (F-16).
#[derive(Debug, Clone, Default, Args)]
pub(crate) struct WorkspaceName {
    /// Workspace to work in, by name. `mj new` and `mj acp` require it.
    /// `mj sessions` and `mj events` show only that workspace when it is
    /// given, and every workspace when it is not. `mj import`, and `mj resume
    /// --history` when it imports another tool's session, put the session in it,
    /// and need it when the instance has more than one workspace.
    #[arg(long = "workspace", id = "workspace_name", value_name = "NAME")]
    pub(crate) name: Option<String>,
}

impl WorkspaceName {
    /// The name given with the command, or else the one given before it.
    pub(crate) fn or(&self, before_command: Option<String>) -> Option<String> {
        self.name.clone().or(before_command)
    }
}

/// Whatever was passed to a removed command. It is accepted only so the
/// command can name its replacement instead of failing on its arguments.
#[derive(Debug, Args)]
struct RemovedCommandArgs {
    #[arg(trailing_var_arg = true, allow_hyphen_values = true, hide = true)]
    rest: Vec<String>,
}

/// What a removed command was replaced by, for a command that was removed.
fn replacement_notice(command: Option<&Command>) -> Option<&'static str> {
    match command {
        Some(Command::Checkpoint(_)) => {
            Some("`mj checkpoint` was removed; `mj suspend` saves the session")
        }
        Some(Command::Close(_)) => Some("`mj close` was replaced by `mj suspend` and `mj destroy`"),
        Some(Command::CancelTurn(_)) => {
            Some("`mj cancel-turn` was replaced by `mj interrupt-turn`")
        }
        _ => None,
    }
}

/// `mj workspaces` on its own opens the workspace manager in the dashboard, as
/// it always has. The subcommands are the non-interactive form a script uses.
#[derive(Debug, Args)]
struct WorkspacesArgs {
    #[command(subcommand)]
    command: Option<WorkspacesCommand>,
}

#[derive(Debug, Subcommand)]
enum WorkspacesCommand {
    /// List the workspaces sessions can be created in.
    List(api_commands::WorkspacesListArgs),
    /// Create a workspace, or select the one that already has the name.
    Create(api_commands::WorkspaceCreateArgs),
}

#[derive(Debug, Args)]
struct DaemonArgs {
    #[command(subcommand)]
    command: DaemonCommand,
}

#[derive(Debug, Subcommand)]
enum DaemonCommand {
    /// Print the local authenticated control endpoint for an SSH client.
    Endpoint {
        /// Emit exactly one JSON object containing control credentials.
        #[arg(long, required = true)]
        json: bool,
        /// Fail if no daemon is running; never start one.
        #[arg(long)]
        existing: bool,
    },
    /// Set or show whether the operator is away.
    Afk {
        #[command(subcommand)]
        command: AfkCommand,
    },
    /// Show daemon PID, version, start time, and client count.
    Status,
    /// Stop the daemon. A graceful stop leaves detached workers running
    /// unless `--suspend-sessions` suspends them first.
    Stop(DaemonStopArgs),
    /// Gracefully replace the daemon with this Mjolnir build.
    Restart,
    /// Stop the daemon and mark its store as moved to another machine, so no
    /// daemon starts on it and no client spawns one until `mj daemon unfence`.
    /// The mark travels with a copy of the database, so a copy refuses to
    /// start too until it is unfenced there. Fences only this instance's
    /// store: named instances (`--instance`) are separate stores and are not
    /// fenced.
    Fence(DaemonFenceArgs),
    /// Remove the fence from this instance's store. Does not start a daemon.
    Unfence,
}

#[derive(Debug, Args)]
struct DaemonFenceArgs {
    /// Where the store is going, for example `ssh://host`. Shown in the
    /// refusal on this host.
    #[arg(long)]
    to: String,
    /// A note shown with the refusal.
    #[arg(long)]
    note: Option<String>,
}

#[derive(Debug, Subcommand)]
enum AfkCommand {
    On,
    Off,
    Status,
}

#[derive(Debug, Args)]
struct DaemonStopArgs {
    /// Stop an unresponsive or still-starting daemon, including workers in
    /// its container, or clear an unreachable legacy container record.
    #[arg(long)]
    force: bool,
    /// Suspend every active session first, saving a recovery copy of each,
    /// then stop the daemon. A session that does not suspend keeps the
    /// daemon running and is named.
    #[arg(long)]
    suspend_sessions: bool,
    /// Discard untracked files, nested repositories, untracked stashes, and
    /// `.mj/keep/` contents when suspending sessions.
    #[arg(long, requires = "suspend_sessions")]
    discard_untracked: bool,
}

/// Move a session to another target or profile.
///
/// Cross-target moves keep only Git state (branches, tags, stashes, commits,
/// staged and unstaged changes to tracked files, and linked worktrees inside the
/// checkout) plus scratch in `$MJ_KEEP_DIR`. Untracked files are lost unless you
/// `git add` them first; Git-ignored files are never kept.
#[derive(Debug, Args)]
#[command(group(
    ArgGroup::new("destination")
        .args(["target", "profile", "cpus"])
        .multiple(true)
))]
struct MoveArgs {
    /// Cancel a dormant Move whose lifecycle is no longer running. A Move that
    /// already released dispatch finishes rather than cancelling.
    #[arg(long, conflicts_with = "destination")]
    cancel: bool,
    /// Destination delegation policy: native, mjolnir, or none (no
    /// delegation tools). Omit to retain the session's policy,
    /// or the recorded policy when retrying a sealed Move.
    #[arg(long)]
    subagents: Option<String>,
    /// Oracle availability for this session.
    #[arg(long, value_parser = ["enabled", "disabled"])]
    oracle: Option<String>,
    /// Enable orchestrators (requires Mjolnir delegation).
    #[arg(long)]
    orchestrators: bool,
    /// Override the configured model for straightforward Mjolnir sub-agents.
    #[arg(long)]
    subagent_straightforward: Option<String>,
    /// Override straightforward sub-agent effort (requires --subagent-straightforward).
    #[arg(long)]
    subagent_straightforward_effort: Option<String>,
    /// Override the configured model for subtle Mjolnir sub-agents.
    #[arg(long)]
    subagent_subtle: Option<String>,
    /// Override subtle sub-agent effort (requires --subagent-subtle).
    #[arg(long)]
    subagent_subtle_effort: Option<String>,
    /// Override the oracle model for this session.
    #[arg(long)]
    subagent_oracle: Option<String>,
    /// Oracle effort; requires --subagent-oracle.
    #[arg(long, requires = "subagent_oracle")]
    subagent_oracle_effort: Option<String>,
    /// Retired; use the four per-type sub-agent flags.
    #[arg(long, hide = true)]
    subagent_model: Option<String>,
    /// Discard untracked files, nested repositories, and untracked stashes on cross-target Move.
    #[arg(long)]
    discard_untracked: bool,
    /// Abort any in-progress Git operation before moving.
    #[arg(long)]
    abort_operation: bool,
    /// Inspect what would be moved and what would be lost without changing anything.
    #[arg(long)]
    dry_run: bool,
    /// Retired; use the four per-type sub-agent flags.
    #[arg(long, hide = true)]
    subagent_effort: Option<String>,
    /// Skip a relative path under `.mj/keep/<session-id>/` during cross-target Move (repeatable).
    /// Skipped paths are deleted when a managed source is retired, or kept on a raw checkout.
    #[arg(long = "skip")]
    skip_keep_paths: Vec<std::path::PathBuf>,
    /// Session to move. The session identity is retained by the operation.
    #[arg(long)]
    session: String,
    /// Destination target template. Omit to retain the current target.
    #[arg(long)]
    target: Option<String>,
    /// Destination profile. Omit to retain the current profile.
    #[arg(long)]
    profile: Option<String>,
    /// Container CPU limit for the destination, with --memory-gib. Omit both
    /// to keep the source size, or to take the destination host's remembered
    /// size (else 4 CPUs) when the source has none. Given alone, they resize
    /// the container on the target the session already names.
    #[arg(
        long,
        requires = "memory_gib",
        conflicts_with = "clear_resources",
        value_parser = clap::value_parser!(u64).range(1..)
    )]
    cpus: Option<u64>,
    /// Container memory limit in GiB for the destination, with --cpus.
    #[arg(
        long = "memory-gib",
        requires = "cpus",
        conflicts_with = "clear_resources",
        value_name = "GIB",
        value_parser = clap::value_parser!(u64).range(1..)
    )]
    memory_gib: Option<u64>,
    /// What to do with prompts/configuration commands already queued.
    #[arg(long, value_enum)]
    queue: Option<MoveQueue>,
    /// Confirm interruption and run without an interactive prompt.
    #[arg(long)]
    yes: bool,
    /// Print exactly one structured outcome to stdout.
    #[arg(long)]
    json: bool,
    /// Remove inherited container sizing: use a fixed host's resources, or
    /// the destination's default size for a container.
    #[arg(long)]
    clear_resources: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, ValueEnum)]
enum MoveQueue {
    Discard,
    Start,
}

impl From<MoveQueue> for ResumeQueueDisposition {
    fn from(queue: MoveQueue) -> Self {
        match queue {
            MoveQueue::Discard => Self::Discard,
            MoveQueue::Start => Self::Start,
        }
    }
}

#[derive(Debug, Args)]
struct LoginArgs {
    #[arg(long, hide = true)]
    daemon_local: bool,
    /// Profile to authenticate. Optional when exactly one profile exists.
    #[arg(long)]
    profile: Option<String>,
    /// Claude profiles only: mint a long-lived subscription token with
    /// `claude setup-token` and store it for every session of this profile.
    #[arg(long, conflicts_with_all = ["method", "cli"])]
    setup_token: bool,
    /// ACP authentication method id. Sign-in normally picks an interactive
    /// method itself; use this to choose one when a bridge offers several.
    #[arg(long, value_name = "ID")]
    method: Option<String>,
    /// Use the harness command on PATH instead of the pinned ACP login.
    #[arg(long, conflicts_with = "method")]
    cli: bool,
}

#[derive(Debug, Args)]
struct RecoverArgs {
    #[command(subcommand)]
    command: RecoverCommand,
}

#[derive(Debug, Subcommand)]
enum RecoverCommand {
    /// List managed worker resources not present in controller state.
    Scan {
        /// Print the response as JSON instead of text.
        #[arg(long)]
        json: bool,
        /// Also list workers created by other Mjolnir instances, or by builds
        /// that left no instance stamp.
        #[arg(long)]
        all_instances: bool,
    },
    /// Probe a managed worker and add it back to controller state.
    Adopt {
        /// Session id of the worker, as `mj recover scan` lists it.
        #[arg(long)]
        session: String,
        /// Target the worker runs on, as `mj recover scan` lists it.
        #[arg(long)]
        target: String,
        /// Required only for current-v1 workers created before ownership markers.
        #[arg(long)]
        profile: Option<String>,
        /// Required only for current-v1 workers created before ownership markers.
        #[arg(long)]
        bundle: Option<String>,
        /// Allow adopting a worker another instance created, or one with no
        /// instance stamp.
        #[arg(long)]
        all_instances: bool,
    },
    /// Destroy an untracked managed resource after exact-ID confirmation.
    Destroy {
        /// Session id of the worker, as `mj recover scan` lists it.
        #[arg(long)]
        session: String,
        /// Target the worker runs on, as `mj recover scan` lists it.
        #[arg(long)]
        target: String,
        /// The session id again, to confirm the destruction.
        #[arg(long)]
        confirm: String,
        /// Allow destroying a worker another instance created, or one with no
        /// instance stamp.
        #[arg(long)]
        all_instances: bool,
    },
}

#[derive(Debug, Args)]
struct DoctorArgs {
    #[command(subcommand)]
    command: Option<DoctorCommand>,
    /// Emit a machine-readable array of prerequisite checks.
    #[arg(long)]
    json: bool,
    /// Run disposable container smoke tests where supported.
    #[arg(long)]
    smoke: bool,
}

#[derive(Debug, Args)]
struct SetupArgs {
    #[command(subcommand)]
    command: DoctorCommand,
}

#[derive(Debug, Subcommand)]
enum DoctorCommand {
    /// Print coding-agent instructions for preparing a host.
    Instructions {
        /// Platform to prepare.
        #[arg(long, value_enum)]
        platform: SetupPlatform,
    },
}

#[derive(Debug, Clone, Copy, ValueEnum)]
enum SetupPlatform {
    Linux,
    Macos,
}

#[derive(Debug, clap::Args)]
struct DaemonRunArgs {
    #[arg(long, hide = true)]
    launch_id: Option<String>,
}

fn main() -> Result<()> {
    let cli = Cli::parse();
    if let Some(notice) = replacement_notice(cli.command.as_ref()) {
        // Exit 2, the status clap uses for a usage error, which this is.
        eprintln!("error: {notice}");
        std::process::exit(2);
    }
    if let Some(Command::DaemonWaitExit(args)) = cli.command {
        return daemon::wait_exit::run(args);
    }
    if let Some(Command::MigratePin(args)) = cli.command {
        return migrate::run_pin(args);
    }
    // First, before any thread or child: every child inherits the limit.
    mj_core::subprocess::raise_open_file_limit();
    mj_core::worker_build::install(mj_build_id::identity());
    #[cfg(feature = "test-hooks")]
    mj_core::test_hooks::enable_test_hooks();
    mj_daemon::server::install_rustls_crypto_provider();
    // Apply before logging, daemon startup, or any path lookup: everything
    // derives its directories from the instance environment, and the daemon
    // child inherits it. This also covers `daemon-run`, which is this same
    // binary, so a per-instance daemon validates its own environment on boot.
    if let Some(Command::MigrateReceive(args)) = cli.command {
        migrate::apply_receive_env(&args, cli.instance.as_deref())?;
        return migrate::run_receive(args);
    }
    mj_core::config::apply_instance_flag(cli.instance.as_deref())?;
    if cli.command.is_none()
        && (!std::io::IsTerminal::is_terminal(&std::io::stdin())
            || !std::io::IsTerminal::is_terminal(&std::io::stdout()))
    {
        print_noninteractive_welcome();
        return Ok(());
    }
    if matches!(cli.command, Some(Command::DaemonRun(_))) {
        // Set this before starting threads: the launcher's session checkout
        // can be removed while the daemon is still running.
        let home = mj_core::path_input::user_home()
            .context("locate the background process's home directory")?;
        std::env::set_current_dir(&home)
            .with_context(|| format!("set background working directory to {}", home.display()))?;
    }
    let log = if matches!(&cli.command, Some(Command::Migrate(args)) if args.dry_run) {
        None
    } else {
        Some(logging::ControllerLog::start(
            command_name(cli.command.as_ref()),
            process_kind(cli.command.as_ref()),
        )?)
    };
    install_panic_logging();
    let daemon_run = matches!(cli.command, Some(Command::DaemonRun(_)));
    let log_file = log.as_ref().and_then(logging::ControllerLog::file_name);
    let result = run(cli, log_file.as_deref());
    if let Err(error) = &result {
        tracing::error!(error = format!("{error:#}"), "Mjolnir exited with an error");
    }
    if result.is_ok() {
        tracing::info!("Mjolnir stopped");
    }
    drop(log);
    if daemon_run
        && let Err(error) = &result
        && error
            .chain()
            .any(|cause| cause.is::<mj_controller::controller::StoreAlreadyOwnedError>())
    {
        eprintln!("Error: {error:?}");
        std::process::exit(mj_core::daemon_exit::STORE_OWNED_EXIT_CODE);
    }
    if daemon_run
        && let Err(error) = &result
        && error
            .chain()
            .any(|cause| cause.is::<mj_core::daemon_exit::SupersededDaemonLaunch>())
    {
        eprintln!("Error: {error:?}");
        std::process::exit(mj_core::daemon_exit::SUPERSEDED_LAUNCH_EXIT_CODE);
    }
    result
}

/// Tokio starts one worker per CPU by default. The daemon mostly waits on I/O,
/// and on a 120-CPU host the idle workers' wakeups cost more than they add.
const MAX_RUNTIME_THREADS: usize = 16;

fn run(cli: Cli, log_file: Option<&str>) -> Result<()> {
    let cores = std::thread::available_parallelism().map_or(1, std::num::NonZeroUsize::get);
    let daemon = matches!(cli.command, Some(Command::DaemonRun(_)));
    let workers = cores.min(MAX_RUNTIME_THREADS);
    let runtime = if daemon {
        mj_core::runtime::daemon_runtime_builder(workers).build()
    } else {
        tokio::runtime::Builder::new_multi_thread()
            .worker_threads(workers)
            .enable_all()
            .build()
    }
    .context("build Tokio runtime")?;
    let update_notice = if matches!(
        cli.command,
        None | Some(Command::Workspaces(WorkspacesArgs { command: None }))
    ) {
        // Interactive dashboard startup is the one place an update may be
        // checked, prompted for, and applied on every launch. The whole flow
        // finishes before daemon startup and the TUI takes over the terminal; a
        // successful upgrade never returns because the process re-execs. A
        // failure is reported inside the dashboard, which starts regardless.
        runtime
            .block_on(mj_controller::controller::update::check_prompt_and_apply())
            .dashboard_notice()
    } else {
        None
    };
    let result = runtime.block_on(run_command(
        cli.command,
        cli.workspace,
        update_notice,
        cli.no_splash,
        log_file,
    ));
    let runtime_shutdown_started = std::time::Instant::now();
    if daemon {
        shutdown_daemon_runtime(runtime);
    } else if matches!(
        &result,
        Ok(DashboardExit::Detached(_) | DashboardExit::Interrupted | DashboardExit::Restart { .. })
    ) {
        let detached = match &result {
            Ok(DashboardExit::Detached(sessions)) => Some(detach_notice(*sessions)),
            _ => None,
        };
        // A dashboard has already drained durable mutations and restored its
        // terminal. Do not let disposable blocking reads delay process exit.
        shutdown_dashboard_runtime(runtime);
        if let Some(notice) = detached {
            println!("{notice}");
        }
    } else {
        mj_core::runtime::shutdown(
            runtime,
            mj_core::runtime::BlockingWork::Await,
            RUNTIME_SHUTDOWN_GRACE,
        );
    }
    dashboard::log_quit_timings(runtime_shutdown_started);
    match result? {
        DashboardExit::Restart { target, resume } => resume.restart(&target),
        _ => Ok(()),
    }
}

/// What a detaching terminal says it leaves behind: the daemon, how many
/// sessions it is still running, and the command that stops them all.
fn detach_notice(sessions: DetachedSessions) -> String {
    let stop_all = mj_command("daemon stop --suspend-sessions");
    match sessions {
        DetachedSessions::Known(0) => format!(
            "The Mjolnir daemon is still running with no active sessions. \
             `{}` stops it.",
            mj_command("daemon stop")
        ),
        DetachedSessions::Known(count) => format!(
            "The Mjolnir daemon is still running, and {count} active session{} keep{} working; \
             Mjolnir reattaches to them on your next invocation.\n\
             `{stop_all}` suspends every session and stops the daemon.",
            if count == 1 { "" } else { "s" },
            if count == 1 { "s" } else { "" },
        ),
        DetachedSessions::DaemonNotRunning => format!(
            "The Mjolnir daemon is not running. Sessions whose workers are still running \
             keep working; `{stop_all}` suspends them."
        ),
        DetachedSessions::Unknown => {
            format!(
                "Active sessions keep working; Mjolnir reattaches to them on your next invocation.\n\
                 `{stop_all}` suspends every session and stops the daemon."
            )
        }
    }
}

/// An `mj` command line for this instance, for a message to suggest.
fn mj_command(arguments: &str) -> String {
    match mj_core::config::instance_name() {
        Some(instance) => format!("mj --instance {instance} {arguments}"),
        None => format!("mj {arguments}"),
    }
}

/// A session as a stop or detach message names it.
struct ListedSession {
    title: String,
    lifecycle: mj_daemon::server::ViewerLifecycleCategory,
}

/// Every session that suspending stands for itself, in every workspace,
/// read from the runtime feed the dashboard itself follows: each session but
/// a sub-agent whose parent is active, since suspending the parent stops it.
/// A sub-agent left behind by a parent that is not is its own root, as a
/// workspace close counts it. The loopback API works even when
/// the web viewer is disabled.
async fn session_roots(
    client: &mut daemon::DaemonClient,
) -> Result<BTreeMap<String, ListedSession>> {
    let mj_client::runtime_feed::RuntimeFrame::Snapshot { projection, .. } =
        client.runtime_changes(None, false).await?
    else {
        bail!("the daemon answered a request for its sessions without a snapshot");
    };
    Ok(session_roots_from_projection(
        &projection.records,
        &projection.subagents,
    ))
}

fn session_roots_from_projection(
    records: &mj_core::snapshot_map::SnapshotMap<String, mj_core::state::SessionRecord>,
    subagents: &mj_core::snapshot_map::SnapshotMap<String, mj_core::subagent::SubagentMetadata>,
) -> BTreeMap<String, ListedSession> {
    use mj_daemon::server::ViewerLifecycleCategory;
    let active = |id: &str| {
        records
            .get(id)
            .is_some_and(|record| ViewerLifecycleCategory::of(record.state).is_dashboard_visible())
    };
    records
        .values()
        .filter(|record| {
            !subagents
                .get(&record.id)
                .is_some_and(|child| active(&child.parent_session_id))
        })
        .map(|record| {
            (
                record.id.clone(),
                ListedSession {
                    title: record.listed_title().to_owned(),
                    lifecycle: ViewerLifecycleCategory::of(record.state),
                },
            )
        })
        .collect()
}

/// The roots the daemon still holds on its dashboard: the same lifecycle
/// category the web API and the dashboard call active.
async fn active_sessions(
    client: &mut daemon::DaemonClient,
) -> Result<BTreeMap<String, ListedSession>> {
    let mut sessions = session_roots(client).await?;
    sessions.retain(|_, session| session.lifecycle.is_dashboard_visible());
    Ok(sessions)
}

/// Wait for a session that is already suspending, or being destroyed, to
/// leave the dashboard, and say how it ended. The daemon owns that operation
/// and decides when it ends; this only reads its outcome.
async fn await_stopping_session(session_id: &str) -> Result<&'static str> {
    use mj_daemon::server::ViewerLifecycleCategory;
    let mut client = daemon::connect_existing().await?;
    loop {
        let lifecycle = session_roots(&mut client)
            .await?
            .remove(session_id)
            .map(|session| session.lifecycle);
        match lifecycle {
            Some(lifecycle) if lifecycle.is_dashboard_visible() => {
                tokio::time::sleep(std::time::Duration::from_secs(1)).await;
            }
            Some(ViewerLifecycleCategory::Suspended) => return Ok("Suspended"),
            // Only a destroy removes a session's record.
            None => return Ok("Destroyed"),
            Some(_) => bail!(
                "it failed to stop; `{}` says why",
                mj_command(&format!("sessions --session {session_id}"))
            ),
        }
    }
}

/// Suspend every active session, together, and return once each one has
/// stopped, as `mj daemon stop --suspend-sessions` does before it stops the
/// daemon. Suspending a parent stops its sub-agents. A session already
/// suspending or being destroyed is waited for, not suspended again. Fails,
/// naming each session, when any of them did not stop; those that did stay
/// stopped, so running the command again picks up only what is left. The
/// sessions are those active when it is asked: one another client starts
/// meanwhile is not among them. Returns how many sessions it stopped.
async fn suspend_all_sessions(discard_untracked: bool) -> Result<usize> {
    // Workers outlive a stopped daemon, so this starts one when none is
    // running: only a daemon can suspend them.
    let sessions = active_sessions(&mut daemon::connect_or_start().await?).await?;
    let count = sessions.len();
    if count == 0 {
        return Ok(0);
    }
    println!(
        "Suspending {count} active session{}…",
        if count == 1 { "" } else { "s" }
    );
    let mut jobs = tokio::task::JoinSet::new();
    for (id, session) in sessions {
        let name = format!("{id} ({})", session.title);
        // A suspension answers when it has ended, which takes as long as its
        // recovery copy, so each one has its own connection.
        jobs.spawn(async move {
            let result =
                if session.lifecycle == mj_daemon::server::ViewerLifecycleCategory::Suspending {
                    await_stopping_session(&id).await
                } else {
                    async {
                        daemon::connect_existing()
                            .await?
                            .suspend_session_with_consent(
                                id,
                                mj_core::suspend_consent::SuspendConsent {
                                    discard_untracked: if discard_untracked {
                                        mj_core::suspend_consent::UntrackedConsent::Any
                                    } else {
                                        mj_core::suspend_consent::UntrackedConsent::None
                                    },
                                    ..Default::default()
                                },
                            )
                            .await
                    }
                    .await
                    .map(|()| "Suspended")
                };
            (name, result)
        });
    }
    let mut failures = Vec::new();
    while let Some(joined) = jobs.join_next().await {
        match joined {
            Ok((name, Ok(outcome))) => println!("{outcome} {name}."),
            Ok((name, Err(error))) => failures.push(format!(
                "{name}: {:#}",
                api_commands::name_suspend_flags(error)
            )),
            Err(error) => failures.push(format!("a suspension task failed: {error}")),
        }
    }
    if failures.is_empty() {
        return Ok(count);
    }
    bail!(
        "the Mjolnir daemon was left running; {} session{} did not stop:\n  {}",
        failures.len(),
        if failures.len() == 1 { "" } else { "s" },
        failures.join("\n  ")
    )
}

fn install_panic_logging() {
    // A default hook writes to detached stderr, which may itself be full.
    let _ = std::panic::take_hook();
    std::panic::set_hook(Box::new(|info| {
        logging::panic_log(&format!(
            "Mjolnir panicked: {}",
            mj_core::logging::panic_message(info)
        ));
    }));
}

/// Classifies a command for log retention: the persistent daemon and any
/// terminal-owning interactive surface each get their own retained window so
/// short CLI invocations never push a long-running process's log out of it.
fn process_kind(command: Option<&Command>) -> logging::ProcessKind {
    match command {
        Some(Command::DaemonRun(_)) => logging::ProcessKind::Daemon,
        None
        | Some(Command::Go(_))
        | Some(Command::Simple(_))
        | Some(Command::Workspaces(WorkspacesArgs { command: None })) => logging::ProcessKind::Tui,
        _ => logging::ProcessKind::Cli,
    }
}

fn command_name(command: Option<&Command>) -> &'static str {
    match command {
        None => "dashboard",
        Some(Command::Image(_)) => "image",
        Some(Command::Go(_)) => "go",
        Some(Command::Simple(_)) => "simple",
        Some(Command::Workspaces(_)) => "workspaces",
        Some(Command::Daemon(_)) => "daemon",
        Some(Command::DaemonRun(_)) => "daemon-run",
        Some(Command::DaemonWaitExit(_)) => "daemon-wait-exit",
        Some(Command::Migrate(_)) => "migrate",
        Some(Command::MigrateReceive(_)) => "migrate-receive",
        Some(Command::MigratePin(_)) => "migrate-pin",
        Some(Command::Acp(_)) => "acp",
        Some(Command::Doctor(_)) => "doctor",
        Some(Command::Ec2(_)) => "ec2",
        Some(Command::Setup(_)) => "setup",
        Some(Command::Import(_)) => "import",
        Some(Command::App(_)) => "app",
        Some(Command::Recover(_)) => "recover",
        Some(Command::Checkpoint(_)) => "checkpoint",
        Some(Command::Move(_)) => "move",
        Some(Command::UpgradeContainer { .. }) => "upgrade-container",
        Some(Command::MoveSources { .. }) => "move-sources",
        Some(Command::Login(_)) => "login",
        Some(Command::New(_)) => "new",
        Some(Command::Prompt(_)) => "prompt",
        Some(Command::ClearQueue(_)) => "clear-queue",
        Some(Command::Event(_)) => "event",
        Some(Command::Message(_)) => "message",
        Some(Command::Wait(_)) => "wait",
        Some(Command::Transcript(_)) => "transcript",
        Some(Command::Usage(_)) => "usage",
        Some(Command::Events(_)) => "events",
        Some(Command::PutFile(_)) => "put-file",
        Some(Command::Fetch(_)) => "fetch",
        Some(Command::Elicitations(_)) => "elicitations",
        Some(Command::Respond(_)) => "respond",
        Some(Command::Diff(_)) => "diff",
        Some(Command::Export(_)) => "export",
        Some(Command::Sessions(_)) => "sessions",
        Some(Command::Suspend(_)) => "suspend",
        Some(Command::Restart(_)) => "restart",
        Some(Command::PurgeUntracked(_)) => "purge-untracked",
        Some(Command::Destroy(_)) => "destroy",
        Some(Command::Notices(_)) => "notices",
        Some(Command::Resume(_)) => "resume",
        Some(Command::InterruptTurn(_)) => "interrupt-turn",
        Some(Command::Review(_)) => "review",
        Some(Command::StopTask(_)) => "stop-task",
        Some(Command::ApiInfo(_)) => "api-info",
        Some(Command::ApiToken) => "api-token",
        Some(Command::GithubToken(_)) => "github-token",
        Some(Command::Ui(_)) => "ui",
        Some(Command::Models(_)) => "models",
        Some(Command::Quota(_)) => "quota",
        Some(Command::Hosts(_)) => "hosts",
        Some(Command::SetConfig(_)) => "set-config",
        Some(Command::Mcp(_)) => "mcp",
        Some(Command::Close(_)) => "close",
        Some(Command::CancelTurn(_)) => "cancel-turn",
    }
}

/// How long runtime shutdown waits for blocking threads that are awaiting
/// runtime work through `mj_core::runtime::block_on`. Those threads must stop
/// polling their timers before the runtime's timer driver goes away, or tokio
/// asserts.
const RUNTIME_SHUTDOWN_GRACE: std::time::Duration = std::time::Duration::from_secs(5);

/// How long the daemon's exit waits for guarded blocking awaits, and then for
/// the rest of the blocking pool.
///
/// By the time the runtime shuts down, the daemon's epilogue has stopped every
/// task it owns and the database writer has committed every accepted write.
/// What still runs on the blocking pool is work no owner waits for, such as
/// the `spawn_blocking` half of a task the epilogue aborted. Waiting for it
/// without a bound kept the old daemon alive, and the next one waiting, for
/// seconds after its epilogue had finished.
const DAEMON_BLOCKING_GRACE: std::time::Duration = std::time::Duration::from_secs(1);

/// The daemon's runtime shutdown: bounded, and it names what it leaves behind.
fn shutdown_daemon_runtime(runtime: tokio::runtime::Runtime) {
    let started = std::time::Instant::now();
    let report = mj_core::runtime::shutdown(
        runtime,
        mj_core::runtime::BlockingWork::AwaitFor(DAEMON_BLOCKING_GRACE),
        DAEMON_BLOCKING_GRACE,
    );
    if report != mj_core::runtime::ShutdownReport::default() {
        // Subprocesses and SSH admissions register their waits by name; other
        // blocking work has no name, so the counts stand for it.
        let operations = mj_core::targets::active_blocking_operations()
            .unwrap_or_default()
            .into_iter()
            .map(|operation| {
                format!(
                    "{} ({}, {} ms)",
                    operation.purpose, operation.program, operation.elapsed_ms
                )
            })
            .collect::<Vec<_>>();
        tracing::warn!(
            awaits_left = report.awaits_left,
            blocking_left = report.blocking_left,
            ?operations,
            "the daemon exited leaving blocking work that no owner waits for"
        );
    }
    let took = started.elapsed();
    if took >= std::time::Duration::from_millis(250) {
        tracing::info!(
            duration_ms = took.as_millis(),
            "daemon runtime shutdown finished"
        );
    }
}

fn shutdown_dashboard_runtime(runtime: tokio::runtime::Runtime) {
    mj_core::runtime::shutdown(
        runtime,
        mj_core::runtime::BlockingWork::Abandon,
        RUNTIME_SHUTDOWN_GRACE,
    );
}

async fn run_command(
    command: Option<Command>,
    requested_workspace: Option<String>,
    update_notice: Option<StartupUpdateNotice>,
    no_splash: bool,
    log_file: Option<&str>,
) -> Result<DashboardExit> {
    // A computer that has never run a daemon is asked where it runs before
    // anything connects to one. `go` and `simple` prepare their project
    // against the daemon, so the answer has to come before they do.
    // `go` and `simple` refuse `--workspace` below; that usage error comes
    // before a question whose answer would be saved.
    let refused_workspace = requested_workspace.is_some()
        && matches!(command, Some(Command::Go(_) | Command::Simple(_)));
    if !refused_workspace
        && matches!(
            command,
            None | Some(Command::Go(_) | Command::Simple(_))
                | Some(Command::Workspaces(WorkspacesArgs { command: None }))
        )
        && std::io::IsTerminal::is_terminal(&std::io::stdin())
        && std::io::IsTerminal::is_terminal(&std::io::stdout())
        && matches!(
            daemon::choice::ask_where_daemon_runs().await?,
            daemon::choice::PlacementChoice::Cancelled
        )
    {
        return Ok(DashboardExit::Interrupted);
    }
    match command {
        None => {
            run_workspace_dashboard(
                requested_workspace.as_deref(),
                false,
                None,
                update_notice,
                no_splash,
            )
            .await
        }
        Some(Command::Go(args)) => {
            ensure!(
                requested_workspace.is_none(),
                "mj go selects its workspace from the folder; omit --workspace"
            );
            let setup = args.setup || args.global_default;
            let mode = mj_core::runtime::spawn_blocking(move || go::prepare(args))
                .await
                .context("prepare fast start")??;
            // `mj go` never runs the startup update check.
            run_workspace_dashboard(None, false, Some((mode, setup)), None, no_splash).await
        }
        Some(Command::Simple(args)) => {
            ensure!(
                requested_workspace.is_none(),
                "mj simple selects its workspace from the folder; omit --workspace"
            );
            let mode = mj_core::runtime::spawn_blocking(move || simple::prepare(args))
                .await
                .context("prepare simple mode")??;
            // `mj simple` never runs the startup update check or setup flow.
            run_workspace_dashboard(None, false, Some((mode, false)), None, no_splash).await
        }
        Some(Command::Workspaces(args)) => match args.command {
            None => {
                run_workspace_dashboard(
                    requested_workspace.as_deref(),
                    true,
                    None,
                    update_notice,
                    no_splash,
                )
                .await
            }
            Some(WorkspacesCommand::List(args)) => api_commands::workspaces_list(args)
                .await
                .map(|()| DashboardExit::Normal),
            Some(WorkspacesCommand::Create(args)) => api_commands::workspaces_create(args)
                .await
                .map(|()| DashboardExit::Normal),
        },
        Some(Command::Daemon(args)) => daemon_command(args).await.map(|()| DashboardExit::Normal),
        Some(Command::DaemonRun(args)) => {
            daemon::run_daemon_process(args.launch_id.as_deref(), log_file)
                .await
                .map(|()| DashboardExit::Normal)
        }
        Some(Command::DaemonWaitExit(_) | Command::MigrateReceive(_) | Command::MigratePin(_)) => {
            unreachable!("internal command runs before Tokio starts")
        }
        Some(Command::Migrate(args)) => migrate::run_migrate(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Acp(args)) => {
            let Some(workspace) = args.workspace.or(requested_workspace) else {
                return Err(workspace_required("mj acp").await);
            };
            // A running daemon's list, or the store's when none runs, as for
            // `mj new`: an unknown name is refused before anything is served
            // and without starting a daemon (launch finding R6-2).
            refuse_unknown_workspace(&workspace).await?;
            let workspace = Some(workspace);
            acp::serve(args, workspace)
                .await
                .map(|()| DashboardExit::Normal)
        }
        Some(Command::Ec2(args)) => {
            if daemon::run_where_daemon_lives(&daemon_forwarded_args(), false).await? {
                return Ok(DashboardExit::Normal);
            }
            ec2::run(args).await.map(|()| DashboardExit::Normal)
        }
        Some(Command::Doctor(DoctorArgs {
            command: Some(command),
            ..
        })) => {
            print_setup_instructions(command);
            Ok(DashboardExit::Normal)
        }
        Some(Command::Doctor(args)) => {
            if daemon::run_where_daemon_lives(&daemon_forwarded_args(), false).await? {
                return Ok(DashboardExit::Normal);
            }
            doctor(args).await.map(|()| DashboardExit::Normal)
        }
        Some(Command::Setup(args)) => {
            print_setup_instructions(args.command);
            Ok(DashboardExit::Normal)
        }
        Some(Command::App(args)) => {
            app_command::app(args).await?;
            Ok(DashboardExit::Normal)
        }
        Some(Command::Import(args)) => {
            let workspace_id =
                resolve_store_workspace(args.workspace().or(requested_workspace).as_deref())
                    .await?;
            mj_core::runtime::spawn_blocking(move || import(args, &workspace_id))
                .await
                .context("import task panicked")??;
            Ok(DashboardExit::Normal)
        }
        Some(Command::Recover(args)) => recover(args).await.map(|()| DashboardExit::Normal),
        Some(Command::UpgradeContainer {
            session,
            acknowledge_writable_layer_loss,
            cancel,
        }) => {
            let daemon = daemon::connect_or_start().await?.http().await?;
            if cancel {
                daemon.cancel_container_upgrade(&session).await?;
                println!("cancelled pending container upgrade");
            } else {
                let preview = daemon.preview_container_upgrade(&session).await?;
                println!(
                    "Current image: {} ({})\nTarget image: {} ({})\n{}",
                    preview.current_image,
                    preview.current_image_id,
                    preview.target_image,
                    preview.target_image_id.as_deref().unwrap_or("not cached"),
                    mj_core::state::CONTAINER_UPGRADE_WARNING
                );
                if acknowledge_writable_layer_loss {
                    daemon
                        .upgrade_container(&mj_core::state::ContainerUpgradeRequest {
                            selection: preview,
                            acknowledge_writable_layer_loss: true,
                        })
                        .await?;
                    println!("container upgrade pending; accepted work will finish first");
                } else {
                    println!(
                        "Review this preview, then pass --acknowledge-writable-layer-loss to queue the upgrade."
                    );
                }
            }
            Ok(DashboardExit::Normal)
        }
        Some(Command::Move(args)) => move_session(args).await.map(|()| DashboardExit::Normal),
        Some(Command::MoveSources {
            session,
            cleanup,
            yes,
        }) => {
            anyhow::ensure!(
                cleanup.is_none() || yes,
                "Inspect with mj move-sources --session {session}, then pass --cleanup OPERATION --yes to delete that source and its excluded files"
            );
            let mut daemon = daemon::connect_or_start().await?;
            let sources = daemon.move_sources(session, cleanup).await?;
            println!("{}", serde_json::to_string_pretty(&sources)?);
            Ok(DashboardExit::Normal)
        }
        Some(Command::Login(args)) => {
            let mut forwarded = vec!["login".to_owned()];
            if let Some(profile) = &args.profile {
                forwarded.push("--profile".to_owned());
                forwarded.push(profile.clone());
            }
            if args.setup_token {
                forwarded.push("--setup-token".to_owned());
            }
            if let Some(method) = &args.method {
                forwarded.push("--method".to_owned());
                forwarded.push(method.clone());
            }
            if args.cli {
                forwarded.push("--cli".to_owned());
            }
            if !args.daemon_local && daemon::run_where_daemon_lives(&forwarded, true).await? {
                return Ok(DashboardExit::Normal);
            }
            login(args).await.map(|()| DashboardExit::Normal)
        }
        Some(Command::Image(args)) => image_commands::run(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::New(args)) => {
            let workspace = args.workspace.or(requested_workspace);
            api_commands::new_session(args, workspace)
                .await
                .map(|()| DashboardExit::Normal)
        }
        Some(Command::Prompt(args)) => api_commands::prompt(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::ClearQueue(args)) => api_commands::clear_queue(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Event(args)) => api_commands::event(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Message(args)) => api_commands::message(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Wait(args)) => api_commands::wait(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::PutFile(args)) => api_commands::put_file(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Fetch(args)) => api_commands::fetch(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Elicitations(args)) => api_commands::elicitations(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Respond(args)) => api_commands::respond(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Events(args)) => {
            let workspace = args.workspace.or(requested_workspace);
            api_commands::events(args, workspace)
                .await
                .map(|()| DashboardExit::Normal)
        }
        Some(Command::Usage(args)) => api_commands::usage(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Transcript(args)) => api_commands::transcript(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Diff(args)) => api_commands::diff(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Export(args)) => api_commands::export(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Sessions(args)) => {
            let workspace = args.workspace.or(requested_workspace);
            api_commands::sessions(args, workspace)
                .await
                .map(|()| DashboardExit::Normal)
        }
        Some(Command::Suspend(args)) => api_commands::suspend(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Restart(args)) => api_commands::restart_session(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::PurgeUntracked(args)) => api_commands::purge_untracked(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Destroy(args)) => api_commands::destroy(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Notices(args)) => api_commands::notices(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Resume(mut args)) => {
            args.workspace.name = args.workspace.or(requested_workspace);
            api_commands::resume(args)
                .await
                .map(|()| DashboardExit::Normal)
        }
        Some(Command::InterruptTurn(args)) => api_commands::interrupt_turn(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Review(args)) => api_commands::review(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::StopTask(args)) => api_commands::stop_task(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Ui(args)) => ui_command::ui(args).await.map(|()| DashboardExit::Normal),
        Some(Command::Models(args)) => api_commands::models(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Quota(args)) => api_commands::quota(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Hosts(args)) => api_commands::hosts(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::SetConfig(args)) => api_commands::set_config(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::Mcp(args)) => mcp::run(args).map(|()| DashboardExit::Normal),
        Some(Command::ApiToken) => api_commands::api_token()
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::ApiInfo(args)) => api_commands::api_info(args)
            .await
            .map(|()| DashboardExit::Normal),
        Some(Command::GithubToken(args)) => api_commands::github_token(args)
            .await
            .map(|()| DashboardExit::Normal),
        // Answered in `main` before anything starts.
        Some(command @ (Command::Close(_) | Command::CancelTurn(_) | Command::Checkpoint(_))) => {
            bail!("{}", replacement_notice(Some(&command)).unwrap_or_default())
        }
    }
}

/// Run the daemon-owned move operation from the one-shot CLI.
///
/// Preparation is deliberately a separate request: it lets unattended callers
/// prove that a queue choice is explicit and lets interactive callers show the
/// interruption warning before the source is stopped. Once admitted, a lost
/// CLI connection does not cancel the daemon operation; only an explicit
/// Ctrl-C does.
async fn move_session(args: MoveArgs) -> Result<()> {
    if args.cancel {
        let mut daemon = daemon::connect_or_start()
            .await
            .context("connect to move daemon")?;
        daemon.cancel_move(args.session.clone(), None).await?;
        if args.json {
            println!(
                "{}",
                serde_json::to_string(&serde_json::json!({
                    "session_id": args.session,
                    "outcome": "cancel-requested",
                }))?
            );
        } else {
            println!(
                "Move cancellation requested for {}. If its dispatch release was already committed, the Move is finishing rather than cancelling.",
                args.session
            );
        }
        return Ok(());
    }
    anyhow::ensure!(
        args.target.is_some() || args.profile.is_some() || args.cpus.is_some(),
        "name a destination with --target, --profile, or --cpus/--memory-gib; or pass --cancel to cancel a dormant Move"
    );
    let subagents = api_commands::subagent_policy(
        args.subagents.as_deref(),
        args.subagent_straightforward.as_deref(),
        args.subagent_straightforward_effort.as_deref(),
        args.subagent_subtle.as_deref(),
        args.subagent_subtle_effort.as_deref(),
        args.subagent_model.as_deref(),
        args.subagent_effort.as_deref(),
        args.orchestrators,
    )?;
    let oracle_choice = api_commands::oracle_override(
        args.subagent_oracle.as_deref(),
        args.subagent_oracle_effort.as_deref(),
        args.oracle.as_deref(),
    )?;
    let oracle_enabled = args
        .oracle
        .as_deref()
        .map(|choice| choice == "enabled")
        .or_else(|| oracle_choice.as_ref().map(|_| true));
    if !args.yes
        && !args.dry_run
        && (!std::io::IsTerminal::is_terminal(&std::io::stdin())
            || !std::io::IsTerminal::is_terminal(&std::io::stdout()))
    {
        let error = anyhow::anyhow!("non-interactive moves require --yes");
        if args.json {
            print_move_json(&mj_core::state::MoveOutcome {
                operation_id: String::new(),
                session_id: args.session.clone(),
                profile_id: args.profile.clone().unwrap_or_default(),
                target_template_id: args.target.clone().unwrap_or_default(),
                outcome: "failed".to_owned(),
                error: Some(error.to_string()),
                public_error: None,
                recovery: None,
            })?;
        }
        return Err(error);
    }
    let mut daemon = match daemon::connect_or_start().await {
        Ok(daemon) => daemon,
        Err(error) => {
            if args.json {
                print_move_json(&mj_core::state::MoveOutcome {
                    operation_id: String::new(),
                    session_id: args.session.clone(),
                    profile_id: args.profile.clone().unwrap_or_default(),
                    target_template_id: args.target.clone().unwrap_or_default(),
                    outcome: "failed".to_owned(),
                    error: Some(format!("{error:#}")),
                    public_error: None,
                    recovery: None,
                })?;
            }
            return Err(error).context("connect to move daemon");
        }
    };
    let resource_allocation = match (args.cpus, args.memory_gib) {
        (Some(cpus), Some(memory_gib)) => {
            let memory_bytes = match memory_gib.checked_mul(1 << 30) {
                Some(bytes) => bytes,
                None => {
                    let error = anyhow::anyhow!("--memory-gib is too large");
                    if args.json {
                        print_move_json(&mj_core::state::MoveOutcome {
                            operation_id: String::new(),
                            session_id: args.session.clone(),
                            profile_id: args.profile.clone().unwrap_or_default(),
                            target_template_id: args.target.clone().unwrap_or_default(),
                            outcome: "failed".to_owned(),
                            error: Some(error.to_string()),
                            public_error: None,
                            recovery: None,
                        })?;
                    }
                    return Err(error);
                }
            };
            Some(mj_core::state::SessionResourceAllocation::Container { cpus, memory_bytes })
        }
        _ => None,
    };
    let sized_by_flags = resource_allocation.is_some();
    let mut selection = MoveSelection {
        subagents,
        oracle: oracle_enabled,
        oracle_choice,
        consent: mj_core::suspend_consent::SuspendConsent {
            interrupt: false,
            discard_untracked: if args.discard_untracked {
                mj_core::suspend_consent::UntrackedConsent::Any
            } else {
                mj_core::suspend_consent::UntrackedConsent::None
            },
            abort_operations: if args.abort_operation {
                mj_core::suspend_consent::OperationConsent::Any
            } else {
                mj_core::suspend_consent::OperationConsent::None
            },
            without_checkpoint: false,
            confirm_no_checkpoint: false,
            history_only: false,
        },
        skip_keep_paths: args.skip_keep_paths.clone(),
        session_id: args.session.clone(),
        profile_id: args.profile.clone(),
        target_template_id: args.target.clone(),
        additional_mounts: None,
        resource_allocation,
        clear_resource_allocation: args.clear_resources,
    };
    let prepared = async {
        // With no policy or model flags, the opt-in only changes the
        // orchestrator choice in the session's existing policy.
        if args.orchestrators
            && args.subagents.is_none()
            && args.subagent_straightforward.is_none()
            && args.subagent_subtle.is_none()
            && let Some(record) = daemon
                .http()
                .await?
                .session_record(args.session.clone())
                .await?
            && let Some(mj_core::subagent::SubagentPolicy::Mjolnir {
                straightforward,
                subtle,
                ..
            }) = record.subagents
        {
            selection.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
                straightforward,
                subtle,
                orchestrators: true,
            });
        }
        daemon.http().await?.prepare_move_session(selection).await
    }
    .await;
    let preparation = match prepared {
        Ok(preparation) => preparation,
        Err(error) => {
            if args.json {
                print_move_json(&mj_core::state::MoveOutcome {
                    operation_id: String::new(),
                    session_id: args.session.clone(),
                    profile_id: args.profile.clone().unwrap_or_default(),
                    target_template_id: args.target.clone().unwrap_or_default(),
                    outcome: "failed".to_owned(),
                    error: Some(format!("{error:#}")),
                    public_error: None,
                    recovery: None,
                })?;
            }
            return Err(with_clear_resources_hint(error, sized_by_flags)).context("prepare move");
        }
    };
    if let Some(hint) = preparation.recovery_hint() {
        if args.json {
            print_move_json(&move_error_outcome(&preparation, hint.clone()))?;
        }
        anyhow::bail!("{hint}");
    }
    if args.dry_run {
        if args.json {
            println!("{}", serde_json::to_string_pretty(&preparation)?);
        } else {
            print!(
                "{}",
                format_move_dry_run(
                    preparation.route_preview,
                    &preparation.skip_keep_sizes,
                    preparation.suspend_preflight.as_deref(),
                )
            );
        }
        return Ok(());
    }
    if let Some(preview) = preparation.container_upgrade.clone() {
        anyhow::ensure!(
            args.queue.is_none(),
            "Container settings replacement waits for accepted work. Omit --queue or clear the queue before confirming."
        );
        if args.yes {
            eprintln!("{}", preview.warning);
        } else if !prompt_move_confirmation(&preparation, None).await? {
            bail!("container settings replacement cancelled");
        }
        daemon
            .http()
            .await?
            .upgrade_container(&mj_core::state::ContainerUpgradeRequest {
                selection: *preview,
                acknowledge_writable_layer_loss: true,
            })
            .await?;
        if args.json {
            let mut outcome = move_error_outcome(&preparation, String::new());
            outcome.outcome = "container-upgrade-pending".into();
            outcome.error = None;
            outcome.recovery = None;
            print_move_json(&outcome)?;
        } else {
            eprintln!("Container settings replacement pending; accepted work will finish first.");
        }
        return Ok(());
    }
    if !args.json
        && preparation.destination_checks == mj_core::state::DestinationChecks::AfterProvisioning
    {
        eprintln!("{}", mj_core::state::EC2_MOVE_PREPARATION_NOTICE);
    }
    if !args.json && !preparation.skip_keep_sizes.is_empty() {
        eprintln!(
            "Skipped .mj/keep/ paths (deleted when managed source is retired; kept on raw checkout):"
        );
        for (path, bytes) in &preparation.skip_keep_sizes {
            eprintln!(
                "  {} ({})",
                path.display(),
                mj_core::move_workspace::format_bytes(*bytes)
            );
        }
    }
    let pending = preparation.queued_commands.len();
    let queue = match (args.queue, preparation.locked_queue, pending, args.yes) {
        (Some(queue), _, _, _) => Some(queue.into()),
        (None, Some(locked), _, _) => Some(locked),
        (None, None, 0, _) => None,
        (None, None, _, true) => {
            let error = anyhow::anyhow!(queued_commands_need_choice(pending));
            if args.json {
                print_move_json(&move_error_outcome(&preparation, error.to_string()))?;
            }
            return Err(error);
        }
        (None, None, _, false) => Some(prompt_queue_choice(pending).await?),
    };

    print_move_conversion(&preparation);
    if !args.json {
        print_move_destination_size(&preparation);
    }
    if args.yes {
        // --yes acknowledges interruption, but intentionally does not choose
        // what happens to queued work; that choice was handled above.
    } else if !prompt_move_confirmation(&preparation, queue).await? {
        let error = anyhow::anyhow!("move cancelled before interruption");
        if args.json {
            print_move_json(&move_error_outcome(&preparation, error.to_string()))?;
        }
        return Err(error);
    }

    if !args.json {
        eprintln!(
            "Moving {} to {}/{} (operation {})…",
            preparation.selection.session_id,
            preparation
                .selection
                .profile_id
                .as_deref()
                .unwrap_or(&preparation.source_profile_id),
            preparation
                .selection
                .target_template_id
                .as_deref()
                .unwrap_or(&preparation.source_target_template_id),
            preparation.operation_id
        );
    }
    let request = MoveSessionRequest {
        preparation: preparation.clone(),
        queue,
        acknowledge_interruption: true,
    };
    let mut warnings = LaunchWarnings::new().await;
    let mut notice_poll = Box::pin(async {
        let mut interval = tokio::time::interval(std::time::Duration::from_secs(1));
        loop {
            interval.tick().await;
            warnings.report(&args.session).await;
        }
    });
    let mut operation = Box::pin(daemon.move_session(request));
    let outcome = tokio::select! {
        result = &mut operation => result.map_err(with_daemon_handoff_move_hint)?,
        _ = &mut notice_poll => bail!("launch notice polling stopped unexpectedly"),
        signal = tokio::signal::ctrl_c() => {
            signal.context("listen for Ctrl-C while moving session")?;
            // Dropping the request future only detaches this client. Ask the
            // daemon explicitly, then bound the wait so a wedged target does
            // not make Ctrl-C appear ineffective.
            drop(operation);
            let cancel = async {
                let mut client = daemon::connect_or_start().await?;
                client.cancel_lifecycle(args.session.clone()).await
            };
            match tokio::time::timeout(std::time::Duration::from_secs(10), cancel).await {
                Ok(Ok(())) => {}
                Ok(Err(error)) => tracing::warn!(error = format!("{error:#}"), "move cancellation request failed"),
                Err(_) => tracing::warn!("timed out requesting move cancellation"),
            }
            let error = anyhow::anyhow!("move cancellation requested for {}", args.session);
            let cancelled = mj_core::state::MoveOutcome {
                operation_id: preparation.operation_id.clone(),
                session_id: preparation.selection.session_id.clone(),
                profile_id: preparation.selection.profile_id.clone().unwrap_or_else(|| preparation.source_profile_id.clone()),
                target_template_id: preparation.selection.target_template_id.clone().unwrap_or_else(|| preparation.source_target_template_id.clone()),
                outcome: "cancelled".to_owned(),
                error: Some(error.to_string()),
                public_error: None,
                recovery: Some("Reconnect to observe the daemon-owned move operation.".to_owned()),
            };
            if args.json {
                print_move_json(&cancelled)?;
            } else {
                print_move_human(&cancelled);
            }
            return Err(error);
        }
    };
    drop(notice_poll);
    warnings.report(&args.session).await;
    if args.json {
        print_move_json(&outcome)?;
    } else {
        print_move_human(&outcome);
    }
    if matches!(outcome.outcome.as_str(), "failed" | "cancelled") {
        bail!(
            "move {}: {}",
            outcome.outcome,
            outcome.error.as_deref().unwrap_or("no further details")
        );
    }
    Ok(())
}

/// A Move outlives the daemon that accepted it: a handoff cancels its file
/// copy and the next daemon resumes it from the durable record. A client that
/// loses its connection mid-Move cannot tell that from a failure, so say so
/// instead of leaving the bare transport error.
fn with_daemon_handoff_move_hint(error: anyhow::Error) -> anyhow::Error {
    if error.is::<mj_client::daemon::DaemonTransportLost>() {
        error.context("the daemon connection ended while the Move was running, usually a daemon upgrade or restart; an accepted Move continues under the next daemon, so do not start another one: watch the session, and run `mj move` again with the same options only if it stays disconnected")
    } else {
        error
    }
}

/// The daemon owns the bare-target refusal text; the flag that resolves it is
/// specific to this command line, so it is added here. A Move that named a
/// size with flags needs the opposite advice: the fixed host sizes itself.
fn with_clear_resources_hint(error: anyhow::Error, sized_by_flags: bool) -> anyhow::Error {
    if !format!("{error:#}").contains(mj_core::state::BARE_TARGET_FIXED_RESOURCES) {
        return error;
    }
    if sized_by_flags {
        error.context("drop --cpus and --memory-gib: a fixed host uses its own CPU and memory")
    } else {
        error.context("add --clear-resources to remove the inherited container sizing when moving to a fixed host")
    }
}

fn queued_commands_need_choice(pending: usize) -> String {
    format!(
        "{pending} queued command{} {} an explicit --queue discard|start with --yes",
        if pending == 1 { "" } else { "s" },
        if pending == 1 { "requires" } else { "require" }
    )
}

/// Reads daemon-produced launch notices without changing the daemon protocol.
struct LaunchWarnings {
    client: Option<daemon::DaemonClient>,
    cursor: Option<mj_client::runtime_feed::RuntimeCursor>,
    last_notice: u64,
}

impl LaunchWarnings {
    async fn new() -> Self {
        match Self::connect().await {
            Ok(warnings) => warnings,
            Err(error) => {
                eprintln!("Could not read launch notices: {error:#}");
                Self {
                    client: None,
                    cursor: None,
                    last_notice: 0,
                }
            }
        }
    }

    async fn connect() -> Result<Self> {
        let mut client = daemon::connect_or_start().await?;
        let mj_client::runtime_feed::RuntimeFrame::Snapshot { cursor, projection } =
            client.runtime_changes(None, false).await?
        else {
            bail!("the daemon did not return a runtime snapshot");
        };
        Ok(Self {
            client: Some(client),
            cursor: Some(cursor),
            last_notice: projection
                .metadata
                .notices
                .iter()
                .map(|notice| notice.id)
                .max()
                .unwrap_or(0),
        })
    }

    async fn report(&mut self, session_id: &str) {
        if let Err(error) = self.read(session_id).await {
            eprintln!("Could not read launch notices: {error:#}");
        }
    }

    async fn read(&mut self, session_id: &str) -> Result<()> {
        use mj_client::runtime_feed::RuntimeFrame;
        let Some(client) = self.client.as_mut() else {
            return Ok(());
        };
        let metadata = match client.runtime_changes(self.cursor.clone(), false).await? {
            RuntimeFrame::Snapshot { cursor, projection } => {
                self.cursor = Some(cursor);
                Some(projection.metadata)
            }
            RuntimeFrame::Delta {
                cursor, changes, ..
            } => {
                self.cursor = Some(cursor);
                changes.metadata
            }
            RuntimeFrame::ResetRequired => {
                self.cursor = None;
                return Ok(());
            }
        };
        if let Some(metadata) = metadata {
            for notice in metadata.notices {
                if notice.id > self.last_notice && notice.session_id == session_id {
                    eprintln!(
                        "{}",
                        mj_core::transcript::sanitize_terminal_text(&notice.text)
                    );
                }
                self.last_notice = self.last_notice.max(notice.id);
            }
        }
        Ok(())
    }
}

async fn prompt_queue_choice(pending: usize) -> Result<ResumeQueueDisposition> {
    let answer = mj_core::runtime::spawn_blocking(move || {
        eprint!(
            "{pending} queued command{} found. [D]iscard queued work (default) or [S]tart after move? ",
            if pending == 1 { "" } else { "s" }
        );
        io::stderr().flush()?;
        let mut line = String::new();
        io::stdin().read_line(&mut line)?;
        Ok::<_, io::Error>(line)
    })
    .await
    .context("queue choice prompt task failed")??;
    Ok(if answer.trim().eq_ignore_ascii_case("s") {
        ResumeQueueDisposition::Start
    } else {
        ResumeQueueDisposition::Discard
    })
}

/// Say what moving a local checkout into an isolated workspace will do. This
/// prints for `--yes` too: the checkout stays behind and uncommitted work is
/// copied, which a person should be able to read in the transcript of the
/// command afterwards.
fn print_move_conversion(preparation: &mj_core::state::MovePreparation) {
    let Some(conversion) = preparation.conversion.as_deref() else {
        return;
    };
    eprintln!("{}", conversion.summary_line());
    for warning in conversion.warning_lines() {
        eprintln!("{warning}");
    }
}

/// The size the destination container will have. `mj move` shows it for
/// `--yes` too, because the default a Move picks is not something the person
/// typed and has to be readable afterwards.
fn print_move_destination_size(preparation: &mj_core::state::MovePreparation) {
    if preparation.in_place {
        return;
    }
    let Some(mj_core::state::SessionResourceAllocation::Container { cpus, memory_bytes }) =
        &preparation.selection.resource_allocation
    else {
        return;
    };
    eprintln!(
        "Destination container size: {cpus} CPUs, {} GiB.",
        mj_core::state::floor_gib_tenths(*memory_bytes)
    );
}

async fn prompt_move_confirmation(
    preparation: &mj_core::state::MovePreparation,
    queue: Option<ResumeQueueDisposition>,
) -> Result<bool> {
    let settings_warning = preparation
        .container_upgrade
        .as_ref()
        .map(|preview| preview.warning.clone());
    let active = preparation.active;
    let source_profile = preparation.source_profile_id.clone();
    let source_target = preparation.source_target_template_id.clone();
    let profile = preparation
        .selection
        .profile_id
        .clone()
        .unwrap_or_else(|| source_profile.clone());
    let target = preparation
        .selection
        .target_template_id
        .clone()
        .unwrap_or_else(|| source_target.clone());
    let cross_harness = preparation.cross_harness;
    let in_place = preparation.in_place;
    let clear_resource_allocation = preparation.selection.clear_resource_allocation;
    let queued_commands = preparation.queued_commands.clone();
    let session_id = preparation.selection.session_id.clone();
    mj_core::runtime::spawn_blocking(move || {
        if let Some(warning) = settings_warning {
            eprintln!("Apply container settings and restart?\n{warning}");
            return confirm_move_prompt();
        }
        eprintln!(
            "Move session {} from {source_profile}/{source_target} to {profile}/{target}.",
            session_id
        );
        if cross_harness {
            eprintln!(
                "This changes the harness or model service; the transcript handoff is text-only."
            );
        }
        if in_place {
            eprintln!(
                "Only the harness and profile are replaced; the environment and workspace are kept."
            );
        }
        if active {
            if in_place {
                eprintln!("Active work will be interrupted; the session keeps its environment.");
            } else {
                eprintln!("Active work will be interrupted and restored into a fresh environment.");
            }
        }
        if clear_resource_allocation {
            eprintln!(
                "Destination uses fixed/default resources; inherited sizing will be removed."
            );
        }
        if let Some(queue) = queue {
            if !queued_commands.is_empty() {
                eprintln!(
                    "Queued work ({} command{}):",
                    queued_commands.len(),
                    if queued_commands.len() == 1 { "" } else { "s" }
                );
                for (index, command) in queued_commands.iter().enumerate() {
                    let (kind, text) = match &command.kind {
                        mj_core::state::QueuedCommandKind::Prompt => (
                            "prompt",
                            mj_core::transcript::materialized_content_text(&command.content),
                        ),
                        mj_core::state::QueuedCommandKind::SetConfig { key, value } => {
                            ("config", mj_core::state::config_command_text(key, value))
                        }
                    };
                    let text = text.replace('\n', " ");
                    let text = if text.chars().count() > 180 {
                        format!("{}…", text.chars().take(179).collect::<String>())
                    } else {
                        text
                    };
                    eprintln!("  {}. {kind}: {text}", index + 1);
                }
            }
            eprintln!(
                "Queued work will {} after destination readiness.",
                match queue {
                    ResumeQueueDisposition::Discard => "be discarded",
                    ResumeQueueDisposition::Start => "start",
                }
            );
        }
        confirm_move_prompt()
    })
    .await
    .context("move confirmation prompt task failed")?
    .map_err(Into::into)
}

fn confirm_move_prompt() -> io::Result<bool> {
    eprint!("Continue? [y/N] ");
    io::stderr().flush()?;
    let mut line = String::new();
    io::stdin().read_line(&mut line)?;
    Ok(line.trim().eq_ignore_ascii_case("y"))
}

fn format_move_dry_run(
    route: Option<mj_core::state::RoutePreview>,
    skip_keep_sizes: &[(std::path::PathBuf, u64)],
    preflight: Option<&mj_core::suspend_consent::SuspendPreflight>,
) -> String {
    use std::fmt::Write;

    let mut out = String::new();
    if let Some(route) = route {
        let _ = writeln!(out, "Route: {}", route.label());
    }
    if !skip_keep_sizes.is_empty() {
        let _ = writeln!(
            out,
            "Skipped .mj/keep/ paths (deleted when managed source is retired; kept on raw checkout):"
        );
        for (path, bytes) in skip_keep_sizes {
            let _ = writeln!(
                out,
                "  {} ({})",
                path.display(),
                mj_core::move_workspace::format_bytes(*bytes)
            );
        }
    }
    if let Some(preflight) = preflight {
        let _ = writeln!(
            out,
            "Untracked files: {}, nested repositories: {}, untracked stashes: {}",
            preflight.untracked.len() + preflight.keep_dir_entries.len(),
            preflight.nested_repositories.len(),
            preflight.untracked_stashes.len()
        );
        if preflight.has_blockers() {
            let _ = writeln!(out, "Blockers:");
            for blocker in &preflight.blockers {
                let _ = writeln!(out, "  {}", blocker.title());
                for path in &blocker.paths {
                    let _ = writeln!(out, "    - {path}");
                }
                let _ = writeln!(out, "    fix: {}", blocker.remedy);
            }
        }
    }
    out
}

fn move_error_outcome(
    preparation: &mj_core::state::MovePreparation,
    error: String,
) -> mj_core::state::MoveOutcome {
    mj_core::state::MoveOutcome {
        operation_id: preparation.operation_id.clone(),
        session_id: preparation.selection.session_id.clone(),
        profile_id: preparation
            .selection
            .profile_id
            .clone()
            .unwrap_or_else(|| preparation.source_profile_id.clone()),
        target_template_id: preparation
            .selection
            .target_template_id
            .clone()
            .unwrap_or_else(|| preparation.source_target_template_id.clone()),
        outcome: "failed".to_owned(),
        error: Some(error),
        public_error: None,
        recovery: None,
    }
}

fn print_move_json(outcome: &mj_core::state::MoveOutcome) -> Result<()> {
    println!("{}", serde_json::to_string(outcome)?);
    Ok(())
}

fn print_move_human(outcome: &mj_core::state::MoveOutcome) {
    let destination = format!("{}/{}", outcome.profile_id, outcome.target_template_id);
    match outcome.outcome.as_str() {
        "completed" => println!(
            "Moved {} to {destination}; ready and idle. (operation {})",
            outcome.session_id, outcome.operation_id
        ),
        "unchanged" => println!(
            "{} is already on {destination}; unchanged. (operation {})",
            outcome.session_id, outcome.operation_id
        ),
        "interrupted" if outcome.error.is_some() || outcome.recovery.is_some() => println!(
            "Move interrupted for {} (operation {}){}{}",
            outcome.session_id,
            outcome.operation_id,
            outcome
                .error
                .as_deref()
                .map_or(String::new(), |error| format!(": {error}")),
            outcome
                .recovery
                .as_deref()
                .map_or(String::new(), |recovery| format!(" Recovery: {recovery}")),
        ),
        "interrupted" => println!(
            "Move for {} will continue after daemon upgrade. (operation {})",
            outcome.session_id, outcome.operation_id
        ),
        other => println!(
            "Move {} for {} (operation {}){}{}",
            other,
            outcome.session_id,
            outcome.operation_id,
            outcome
                .error
                .as_deref()
                .map_or(String::new(), |error| format!(": {error}")),
            outcome
                .recovery
                .as_deref()
                .map_or(String::new(), |recovery| format!(" Recovery: {recovery}")),
        ),
    }
}

async fn run_workspace_dashboard(
    requested_workspace: Option<&str>,
    open_workspace_manager: bool,
    mut go: Option<(mj_tui::GoMode, bool)>,
    update_notice: Option<StartupUpdateNotice>,
    no_splash: bool,
) -> Result<DashboardExit> {
    let resume = dashboard::UpgradeResume::load().await?;
    if resume.is_some() {
        go = None;
    }
    let interactive = std::io::IsTerminal::is_terminal(&std::io::stdin())
        && std::io::IsTerminal::is_terminal(&std::io::stdout());
    let client_id = if let Some(resume) = &resume {
        resume.client_id.clone()
    } else {
        format!(
            "tui-{}-{}",
            std::process::id(),
            mj_core::workspace::new_workspace_id()?
        )
    };
    let (go_mode, go_setup) = go.map_or((None, false), |(mode, setup)| (Some(mode), setup));
    let mut screen = if interactive && !no_splash && resume.is_none() && splash::wanted() {
        Some(dashboard::DashboardScreen::enter()?)
    } else {
        None
    };
    let startup = mj_core::runtime::spawn(start_dashboard(
        resume.as_ref().map(|resume| resume.workspace_id.clone()),
        requested_workspace
            .filter(|_| resume.is_none())
            .map(str::to_owned),
        go_mode,
        client_id.clone(),
        interactive,
    ));
    // The splash takes the terminal first and plays while startup runs. A
    // terminal resuming after an upgrade goes straight back to work.
    let (startup, screen) = if let Some(mut screen) = screen.take() {
        let outcome =
            splash::play_until_loaded(&mut screen, startup, |startup: &DashboardStartup| {
                startup
                    .loaded
                    .as_ref()
                    .map_or(ratatui::style::Color::Reset, |loaded| loaded.background())
            })
            .await?;
        match outcome {
            // The dashboard plays the rest of the splash while it starts.
            splash::SplashOutcome::Ready((startup, playback)) => {
                screen.splash = Some(playback);
                (startup, Some(screen))
            }
            // Dropping the screen first puts the error in the normal scrollback.
            splash::SplashOutcome::Failed(error) => {
                drop(screen);
                return Err(error);
            }
            splash::SplashOutcome::Cancelled => return Ok(DashboardExit::Interrupted),
        }
    } else {
        let startup = startup.await.context("dashboard startup task failed")??;
        (startup, None)
    };
    let DashboardStartup {
        http,
        go: go_mode,
        loaded,
    } = startup;
    let go = go_mode.map(|mode| (mode, go_setup));

    // Attach only once the dashboard is certain to run, so a startup that
    // fails or is cancelled never leaves an attachment behind.
    http.attach(client_id.clone()).await?;
    let attachment_cancellation = tokio_util::sync::CancellationToken::new();
    let attachment =
        daemon::maintain_attachment(client_id.clone(), attachment_cancellation.clone());
    let result = match loaded {
        Some(loaded) => {
            let screen = match screen {
                Some(screen) => Ok(screen),
                None => dashboard::DashboardScreen::enter(),
            };
            match screen {
                Ok(screen) => {
                    run_dashboard_for_workspace(
                        loaded,
                        screen,
                        open_workspace_manager,
                        go,
                        dashboard::DaemonReports {
                            presence: attachment.presence,
                            build: attachment.daemon_build,
                        },
                        resume,
                        update_notice,
                    )
                    .await
                }
                Err(error) => Err(error),
            }
        }
        None => {
            print_noninteractive_welcome();
            Ok(DashboardExit::Normal)
        }
    };
    let dashboard_drop_finished_at = std::time::Instant::now();
    let attachment_shutdown_started_at = std::time::Instant::now();
    attachment_cancellation.cancel();
    if let Err(error) = attachment.task.await {
        tracing::warn!(%error, "workspace attachment task failed");
    }
    let attachment_shutdown = attachment_shutdown_started_at.elapsed();
    let detach_connect_started_at = std::time::Instant::now();
    let detach_connect;
    let mut detach_request = std::time::Duration::ZERO;
    match async { daemon::connect_existing().await?.http().await }.await {
        Ok(current_daemon) => {
            detach_connect = detach_connect_started_at.elapsed();
            let detach_request_started_at = std::time::Instant::now();
            if let Err(error) = current_daemon.detach(client_id).await {
                tracing::warn!(%error, "could not detach dashboard from workspace");
            }
            detach_request = detach_request_started_at.elapsed();
        }
        Err(error) => {
            detach_connect = detach_connect_started_at.elapsed();
            tracing::warn!(%error, "daemon unavailable while dashboard detached");
        }
    }
    dashboard::record_attachment_teardown(
        dashboard_drop_finished_at,
        attachment_shutdown,
        detach_connect,
        detach_request,
    );
    result
}

fn print_noninteractive_welcome() {
    println!("Welcome to Mjolnir");
    println!("Run `mj doctor` for non-interactive validation.");
}

/// What the dashboard needs before it can draw.
struct DashboardStartup {
    http: mj_client::http::HttpDaemonClient,
    go: Option<mj_tui::GoMode>,
    /// The store as the dashboard first shows it; absent without a terminal.
    loaded: Option<dashboard::LoadedDashboard>,
}

/// Connects to the daemon, chooses the workspace, and loads the store. It
/// runs as its own task so the splash can animate meanwhile.
async fn start_dashboard(
    resumed_workspace: Option<String>,
    requested_workspace: Option<String>,
    mut go: Option<mj_tui::GoMode>,
    client_id: String,
    interactive: bool,
) -> Result<DashboardStartup> {
    let mut daemon = daemon::connect_or_start().await?;
    let http = daemon.http().await?;
    let workspaces = http.list_workspaces().await?;
    let selected = if let Some(resumed) = resumed_workspace
        .filter(|resumed| workspaces.iter().any(|workspace| workspace.id == *resumed))
    {
        resumed
    } else if let Some(mode) = &mut go {
        go::resolve_workspace(&http, mode).await?
    } else if let Some(requested) = requested_workspace {
        workspaces
            .iter()
            .find(|candidate| candidate.name.to_lowercase() == requested.trim().to_lowercase())
            .map(|candidate| candidate.id.clone())
            .ok_or_else(|| unknown_workspace(&requested, workspaces.iter()))?
    } else if let Some(workspace) = workspaces
        .iter()
        .max_by_key(|candidate| &candidate.last_opened_at)
    {
        // The listing is alphabetical; reopen the most recently opened one.
        workspace.id.clone()
    } else {
        http.create_workspace(suggested_workspace_name(&workspaces)?)
            .await?
            .id
    };
    http.touch_workspace(selected.clone()).await?;
    let startup_workspaces = if interactive {
        // Listed again: choosing may have created a workspace.
        Some(http.list_workspaces().await?)
    } else {
        None
    };
    let loaded = if let Some(workspaces) = startup_workspaces {
        let startup = http
            .dashboard_startup(client_id.clone(), selected.clone())
            .await?;
        Some(dashboard::LoadedDashboard::from_daemon(
            &selected, &client_id, workspaces, startup,
        ))
    } else {
        None
    };
    Ok(DashboardStartup { http, go, loaded })
}

async fn resolve_store_workspace(requested: Option<&str>) -> Result<String> {
    let mut daemon = daemon::connect_or_start().await?;
    let http = daemon.http().await?;
    let workspaces = http.list_workspaces().await?;
    if let Some(requested) = requested {
        return workspaces
            .iter()
            .find(|candidate| candidate.name.to_lowercase() == requested.trim().to_lowercase())
            .map(|candidate| candidate.id.clone())
            .ok_or_else(|| unknown_workspace(requested, workspaces.iter()));
    }
    match workspaces.as_slice() {
        [workspace] => Ok(workspace.id.clone()),
        [] => bail!("no workspace exists; run `mj` to create one"),
        _ => bail!("several workspaces exist; pass `--workspace NAME`"),
    }
}

/// The refusal for a command that creates a session without `--workspace`.
///
/// There is no hidden workspace to fall back on: every session lives in one
/// the dashboard and the viewer list, so the command has to name it (launch
/// finding H-3). The refusal lists what exists and how to make one.
///
/// It never starts a daemon: starting one only to refuse cost `mj new` more
/// than a second (launch finding R2-14), and `mj acp` must not start one
/// before a client has asked it for a session. A running daemon supplies the
/// list; without one the list is read from the store, and a store that does
/// not exist yet has none. A list that cannot be read is left out rather than
/// hiding the reason.
pub(crate) async fn workspace_required(command: &str) -> anyhow::Error {
    let workspaces = listed_workspaces_without_starting().await;
    let workspaces = workspaces.map(|workspaces| {
        workspaces
            .into_iter()
            .map(|workspace| (workspace.name, workspace.session_count))
            .collect::<Vec<_>>()
    });
    anyhow::anyhow!(workspace_required_message(command, workspaces.as_deref()))
}

/// The workspaces as a running daemon lists them or, when none runs and the
/// daemon's store lives on this computer, as that store holds them. Never
/// starts a daemon. `None` when no list could be read, which includes a store
/// in a daemon container's volume.
async fn listed_workspaces_without_starting() -> Option<Vec<mj_core::workspace::WorkspaceRecord>> {
    match daemon::connect_existing().await {
        Ok(mut daemon) => async { daemon.http().await?.list_workspaces().await }
            .await
            .map_err(|error| {
                tracing::warn!(%error, "could not list workspaces for the refusal");
            })
            .ok(),
        Err(error) if daemon::daemon_not_running(&error).is_some() => {
            mj_core::runtime::spawn_blocking(stored_workspaces_on_this_computer)
                .await
                .ok()
                .flatten()
        }
        Err(error) => {
            tracing::warn!(%error, "could not reach the daemon to list workspaces");
            None
        }
    }
}

/// The workspaces in a host daemon's store, read while no daemon runs. Only
/// a host placement has its store here; a container's is in its volume. A
/// store that does not exist yet has none; one that cannot be read answers
/// `None`.
fn stored_workspaces_on_this_computer() -> Option<Vec<mj_core::workspace::WorkspaceRecord>> {
    let placement = mj_core::config::DaemonConfig::load_placement(&mj_core::config::config_path())
        .ok()?
        .runtime;
    if placement != mj_core::config::DaemonRuntime::Host {
        return None;
    }
    if !mj_controller::database::database_path().exists() {
        return Some(Vec::new());
    }
    mj_controller::database::list_workspaces()
        .map_err(|error| {
            tracing::warn!(%error, "could not read the workspaces from the store");
        })
        .ok()
}

/// Refuse a `--workspace` name that no workspace carries, before anything
/// starts a daemon (launch findings R5-9 and R6-2). The list comes from a
/// running daemon or, when none runs, from the store, as in
/// [`workspace_required`]. A name that cannot be checked is let through; the
/// daemon refuses it later if it is unknown.
pub(crate) async fn refuse_unknown_workspace(name: &str) -> Result<()> {
    let Some(workspaces) = listed_workspaces_without_starting().await else {
        return Ok(());
    };
    let wanted = name.trim().to_lowercase();
    if workspaces
        .iter()
        .any(|workspace| workspace.name.to_lowercase() == wanted)
    {
        return Ok(());
    }
    Err(unknown_workspace(name, &workspaces))
}

fn workspace_required_message(command: &str, workspaces: Option<&[(String, u64)]>) -> String {
    let mut message =
        format!("{command} needs --workspace NAME: every session lives in a workspace");
    push_workspace_list(&mut message, workspaces);
    message
}

/// The refusal for a `--workspace` name no workspace carries: the daemon's
/// workspaces and how to make one, as [`workspace_required_message`] gives
/// them (launch finding R2-5).
pub(crate) fn unknown_workspace_message(
    name: &str,
    workspaces: Option<&[(String, u64)]>,
) -> String {
    let mut message = format!("unknown workspace {name:?}");
    push_workspace_list(&mut message, workspaces);
    message
}

/// The same refusal from a daemon's workspace listing.
pub(crate) fn unknown_workspace<'a>(
    name: &str,
    workspaces: impl IntoIterator<Item = &'a mj_core::workspace::WorkspaceRecord>,
) -> anyhow::Error {
    let listed = workspaces
        .into_iter()
        .map(|workspace| (workspace.name.clone(), workspace.session_count))
        .collect::<Vec<_>>();
    anyhow::anyhow!(unknown_workspace_message(name, Some(&listed)))
}

/// Append the listed workspaces with their session counts, or say there are
/// none, and end with how to make one. `None` means the list could not be
/// read, so only the hint is added.
fn push_workspace_list(message: &mut String, workspaces: Option<&[(String, u64)]>) {
    match workspaces {
        Some([]) => message.push_str("; this instance has none yet"),
        Some(workspaces) => {
            message.push_str(". Workspaces:");
            for (name, sessions) in workspaces {
                let noun = if *sessions == 1 {
                    "session"
                } else {
                    "sessions"
                };
                message.push_str(&format!("\n  {name}  ({sessions} {noun})"));
            }
        }
        None => {}
    }
    message.push_str("\nCreate one with `mj workspaces create NAME`.");
}

/// The name plain `mj` gives the workspace it creates in `directory`: the
/// folder's own name. `mj go` looks for a workspace by this name, so the two
/// commands share one workspace per folder.
fn workspace_name_for_directory(directory: &std::path::Path) -> String {
    directory
        .file_name()
        .and_then(|name| name.to_str())
        .filter(|name| !name.trim().is_empty())
        .unwrap_or("workspace")
        .trim()
        .chars()
        .take(64)
        .collect::<String>()
}

fn suggested_workspace_name(workspaces: &[mj_core::workspace::WorkspaceRecord]) -> Result<String> {
    let base = if mj_core::config::DaemonConfig::load_placement(&mj_core::config::config_path())?
        .runtime
        == mj_core::config::DaemonRuntime::Ssh
    {
        "workspace".to_owned()
    } else {
        workspace_name_for_directory(
            &std::env::current_dir().context("read current directory for workspace name")?,
        )
    };
    // The store keeps the name `default` for sessions made before a
    // workspace was required, even while that workspace is not listed.
    let names = workspaces
        .iter()
        .map(|candidate| candidate.name.to_lowercase())
        .chain([mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned()])
        .collect::<std::collections::BTreeSet<_>>();
    if !names.contains(&base.to_lowercase()) {
        return Ok(base);
    }
    for number in 2..=10_000 {
        let suffix = format!("-{number}");
        let prefix_length = 64_usize.saturating_sub(suffix.chars().count());
        let candidate = format!(
            "{}{}",
            base.chars().take(prefix_length).collect::<String>(),
            suffix
        );
        if !names.contains(&candidate.to_lowercase()) {
            return Ok(candidate);
        }
    }
    Ok("workspace-1".to_owned())
}

async fn daemon_command(args: DaemonArgs) -> Result<()> {
    if matches!(
        args.command,
        DaemonCommand::Status
            | DaemonCommand::Stop(_)
            | DaemonCommand::Restart
            | DaemonCommand::Fence(_)
            | DaemonCommand::Unfence
    ) && daemon::run_where_daemon_lives(&daemon_forwarded_args(), false).await?
    {
        return Ok(());
    }

    match args.command {
        DaemonCommand::Endpoint { existing, .. } => daemon::print_endpoint(existing).await?,
        DaemonCommand::Afk { command } => {
            let mut client = daemon::connect_or_start().await?;
            if !matches!(command, AfkCommand::Status) {
                let away = matches!(command, AfkCommand::On);
                let http = client.http().await?;
                let instance = http.instance_id().await;
                http.set_operator_away(away).await?;
                if http.instance_id().await != instance {
                    client = daemon::connect_existing().await?;
                }
            }
            let mj_client::runtime_feed::RuntimeFrame::Snapshot { projection, .. } =
                client.runtime_changes(None, false).await?
            else {
                bail!("daemon did not return a runtime snapshot");
            };
            println!(
                "Operator away: {}",
                if projection.metadata.operator_presence.away {
                    "on"
                } else {
                    "off"
                }
            );
            return Ok(());
        }
        DaemonCommand::Status => {
            let mut daemon = match daemon::connect_management().await {
                Ok(daemon) => daemon,
                // No endpoint file is the ordinary stopped state.
                Err(error) => {
                    if let Some(stopped) = daemon::daemon_not_running(&error) {
                        println!(
                            "Mjolnir daemon is stopped (no {}).",
                            stopped.metadata_path.display()
                        );
                        match daemon::read_store_fence().await {
                            Ok(Some(fence)) => println!(
                                "The store is fenced. {}",
                                fence.refusal(mj_core::config::DataLayout::current().root())
                            ),
                            Ok(None) => {}
                            Err(error) => println!("Could not read the store fence: {error:#}"),
                        }
                        return Ok(());
                    }
                    return Err(error.context("Mjolnir daemon is not answering"));
                }
            };
            let status = daemon.status().await?;
            let identity = daemon.identity().await?;
            let location = match &identity.placement {
                daemon::DaemonPlacement::Host => status.pid.to_string(),
                daemon::DaemonPlacement::Container { name, .. } => {
                    format!("in container {name}")
                }
            };
            println!(
                "Mjolnir daemon {location} (version {}) started {}; {} attached client{}; web viewer {}",
                mj_client::build_identity::BuildIdentity::parse(&status.build_version)
                    .map_or_else(|_| status.build_version.clone(), |build| build.describe()),
                status.started_at,
                status.attached_clients,
                if status.attached_clients == 1 {
                    ""
                } else {
                    "s"
                },
                status.phone_status
            );
            if matches!(identity.placement, daemon::DaemonPlacement::Host)
                && let Some(worker) = mj_core::daemon_ancestry::worker_ancestor(status.pid)
            {
                println!("{}", mj_core::daemon_ancestry::warning(&worker));
            }
            // Two builds can report the same version, so the version line
            // cannot answer "is my rebuilt code running?". The build identity
            // the daemon reports can, and it is the question a development
            // restart turns on.
            match daemon::daemon_runs_this_build(&identity)? {
                Some(true) => println!("This daemon runs this build."),
                Some(false) => {
                    let daemon_build =
                        mj_client::build_identity::BuildIdentity::parse(&identity.build_version)
                            .map_or_else(
                                |_| identity.build_version.clone(),
                                |build| build.describe(),
                            );
                    println!(
                        "This daemon runs build {daemon_build}, not this client's build ({}); \
                         commands work, but code you rebuilt is not running. \
                         Run `mj daemon restart` from this build.",
                        mj_client::build_identity::this_build().describe()
                    );
                }
                None => {}
            }
            if daemon.protocol_version() != daemon::PROTOCOL_VERSION {
                println!(
                    "The daemon speaks protocol {} while this build speaks {}; \
                     status/stop/restart work, and other commands will replace it on next use.",
                    daemon.protocol_version(),
                    daemon::PROTOCOL_VERSION
                );
            }
        }
        DaemonCommand::Stop(stop) => {
            mj_core::config::ensure_may_control_store(
                mj_core::config::DataLayout::current().root(),
                "stop the Mjolnir daemon",
            )?;
            if stop.suspend_sessions {
                let stopped = suspend_all_sessions(stop.discard_untracked).await?;
                daemon::stop_instance(stop.force).await?;
                match stopped {
                    0 => println!("Mjolnir daemon stopped; no sessions were active."),
                    1 => println!("Mjolnir daemon stopped after stopping its active session."),
                    n => println!("Mjolnir daemon stopped after stopping its {n} active sessions."),
                }
                return Ok(());
            }
            if !daemon::stop_instance(stop.force).await? {
                println!("Mjolnir daemon is already stopped.");
                return Ok(());
            }
            if stop.force {
                println!("Mjolnir daemon stopped.");
                return Ok(());
            }
            println!(
                "Mjolnir daemon stopped; detached workers remain active. \
                 `{}` suspends them too.",
                mj_command("daemon stop --suspend-sessions")
            );
        }
        DaemonCommand::Fence(fence) => {
            let outcome = daemon::fence_store(fence.to, fence.note).await?;
            if outcome.stopped_daemon {
                println!("Stopped the Mjolnir daemon.");
            }
            if let Some(previous) = &outcome.replaced {
                println!("Replaced an earlier fence to {}.", previous.destination);
            }
            println!(
                "Fenced the store in {} to {}. No daemon will start on it, and clients will not \
                 spawn one, until `{}`. Detached workers keep running.",
                outcome.fence.fenced_data_dir.display(),
                outcome.fence.destination,
                mj_command("daemon unfence")
            );
        }
        DaemonCommand::Unfence => match daemon::unfence_store().await? {
            Some(previous) => println!(
                "Removed the fence to {}. The next `mj` command starts a daemon on this store.",
                previous.destination
            ),
            None => println!("The store is not fenced."),
        },
        DaemonCommand::Restart => {
            let restarted = daemon::restart_daemon().await?;
            // A restart onto another build is an error, so reaching here means
            // the daemon is either proved to be this build or unidentifiable;
            // say which, because "restarted" alone is what used to mislead.
            let checked = match restarted.runs_this_build {
                Some(true) => ", running this build",
                _ => "",
            };
            println!(
                "Mjolnir daemon restarted as PID {}{checked}.",
                restarted.pid
            );
        }
    }
    Ok(())
}

/// The command line to replay where the daemon lives. Placement supplies
/// the destination instance, so the client instance selector is removed; every
/// other argument keeps its meaning.
fn daemon_forwarded_args() -> Vec<String> {
    let mut args = std::env::args().skip(1);
    let mut forwarded = Vec::new();
    while let Some(argument) = args.next() {
        if argument == "-i" || argument == "--instance" {
            let _ = args.next();
            continue;
        }
        if argument.starts_with("--instance=") || (argument.starts_with("-i") && argument.len() > 2)
        {
            continue;
        }
        forwarded.push(argument);
    }
    forwarded
}

/// Run the harness's own interactive login against a profile's canonical home.
/// Hel never sees the credential contents; it compares fingerprints before and
/// after so it can tell the operator whether anything changed.
async fn login(args: LoginArgs) -> Result<()> {
    let coordinator = args
        .daemon_local
        .then(mj_controller::termination::Coordinator::install_login);
    let cancellation = coordinator
        .as_ref()
        .map(|owner| owner.token())
        .unwrap_or_default();
    let result =
        mj_core::subprocess::with_preparation_cancellation(cancellation, login_inner(args)).await;
    if let Some(coordinator) = coordinator {
        coordinator.finish_login();
    }
    result
}

async fn login_inner(args: LoginArgs) -> Result<()> {
    // Signing in only needs the configuration and the profile's own home. It
    // must also work before the daemon or its database exists, which is the
    // first thing a freshly configured machine does.
    let config = Config::load()?;
    let profile_id = resolve_login_profile(&config, args.profile.as_deref())?;
    let profile = config.profiles.get(&profile_id).with_context(|| {
        format!(
            "unknown profile {profile_id:?}; configured profiles: {}",
            profile_ids(&config)
        )
    })?;
    let status = mj_controller::harness_login::login(
        &profile_id,
        profile,
        mj_controller::harness_login::LoginOptions {
            setup_token: args.setup_token,
            cli: args.cli,
            method: args.method,
        },
    )
    .await?;
    if status != 0 {
        std::process::exit(status);
    }
    Ok(())
}

fn profile_ids(config: &Config) -> String {
    config
        .enabled_profiles()
        .map(|(id, _)| id.to_owned())
        .collect::<Vec<_>>()
        .join(", ")
}

fn resolve_login_profile(config: &Config, requested: Option<&str>) -> Result<String> {
    if let Some(profile) = requested {
        config.named_profile(profile)?;
        return Ok(profile.to_owned());
    }
    let mut profiles = config.enabled_profiles().map(|(id, _)| id);
    match (profiles.next(), profiles.next()) {
        (Some(only), None) => Ok(only.to_owned()),
        (Some(_), Some(_)) => bail!(
            "several profiles are configured; pass --profile with one of: {}",
            profile_ids(config)
        ),
        (None, _) => {
            bail!("no enabled agent profiles are configured; add one in Settings → Agent Profiles")
        }
    }
}

async fn recover(args: RecoverArgs) -> Result<()> {
    let mut daemon = daemon::connect_or_start().await?;
    match args.command {
        RecoverCommand::Scan {
            json,
            all_instances,
        } => {
            let scan = daemon.scan_recovery(all_instances).await?;
            if json {
                println!("{}", serde_json::to_string_pretty(&scan)?);
            } else {
                // An empty scan printed nothing, which reads the same as a
                // command that did not run (F-16).
                if scan.candidates.is_empty() {
                    match scan.hidden_other_instances {
                        0 => println!("nothing to recover"),
                        _ => println!("nothing to recover for this instance"),
                    }
                }
                for candidate in &scan.candidates {
                    let instance = match candidate.instance_id.as_deref() {
                        Some(instance) if instance == scan.instance_id => {
                            "this instance".to_owned()
                        }
                        Some(instance) => format!("instance {instance}"),
                        None => "unknown instance".to_owned(),
                    };
                    let metadata = if candidate.ownership.is_some() {
                        "ownership verified"
                    } else {
                        "v1 resource; profile and bundle unknown"
                    };
                    // A resource left behind by a session Hel still tracks
                    // cannot be adopted under that session id, so say which
                    // of the two recovery actions applies to it.
                    let metadata = match candidate.tracked_session {
                        Some(state) => format!(
                            "left by tracked session in state {}; destroy only",
                            state.as_str()
                        ),
                        None => metadata.to_owned(),
                    };
                    println!(
                        "{}\t{}\t{}\t{}",
                        candidate.session_id, candidate.target_template_id, instance, metadata
                    );
                }
                if scan.hidden_other_instances > 0 {
                    eprintln!(
                        "note: {} created by other or unknown instances were not listed; pass --all-instances to include them",
                        mj_core::text::counted(scan.hidden_other_instances, "worker", "workers")
                    );
                }
                for warning in &scan.warnings {
                    eprintln!("warning: {warning}");
                }
            }
            Ok(())
        }
        RecoverCommand::Adopt {
            session,
            target,
            profile,
            bundle,
            all_instances,
        } => {
            let installed = std::cell::Cell::new(false);
            tokio::select! {
                result = daemon.adopt_recovery(mj_client::daemon::RecoveryAdoptionRequest { session_id: session.clone(), target_id: target, profile, bundle, all_instances }, |event| {
                    match event {
                        mj_client::daemon::RecoveryAdoptionProgress::Waiting { blockers, destroy_command } => {
                            eprintln!("Waiting for {}.", mj_core::transcript::sanitize_terminal_text(&blockers.join("; ")));
                            if let Some(command) = destroy_command { eprintln!("If the worker never becomes idle, the only way forward is to destroy it: {command}"); }
                        }
                        mj_client::daemon::RecoveryAdoptionProgress::Installed { session_id } => {
                            installed.set(true);
                            eprintln!("adopted worker {session_id}; reattaching");
                        }
                    }
                }) => result?,
                signal = tokio::signal::ctrl_c() => {
                    signal?;
                    if installed.get() { anyhow::bail!("worker adopted; reattaching interrupted; check this instance's session state"); }
                    anyhow::bail!("adoption outcome unknown: no final reply was received; the install may still complete. Check this instance's session state before retrying recover adopt");
                }
            }
            println!("adopted worker {session}");
            Ok(())
        }
        RecoverCommand::Destroy {
            session,
            target,
            confirm,
            all_instances,
        } => {
            daemon
                .destroy_recovery(session.clone(), target, confirm, all_instances)
                .await?;
            println!("destroyed orphan worker resource {session}");
            Ok(())
        }
    }
}

fn print_setup_instructions(command: DoctorCommand) {
    let DoctorCommand::Instructions { platform } = command;
    let platform = match platform {
        SetupPlatform::Linux => mj_setup::doctor::InstructionsPlatform::Linux,
        SetupPlatform::Macos => mj_setup::doctor::InstructionsPlatform::Macos,
    };
    print!("{}", mj_setup::doctor::setup_instructions(platform));
}

/// How long doctor waits for the daemon to report one profile's catalogue.
/// A profile whose discovery is still running is reported as not checked.
const CATALOG_WAIT: std::time::Duration = std::time::Duration::from_secs(10);

/// The catalogues each enabled profile advertises, read from a daemon that is
/// already running. Doctor never starts one: it is a diagnostic, and the
/// answer "not checked" is accurate when nothing has discovered the models.
async fn doctor_catalogs(config: &mj_core::config::Config) -> mj_setup::doctor::Catalogs {
    use mj_setup::doctor::Catalogs;
    let ids = mj_setup::doctor::catalog_profile_ids(config);
    if ids.is_empty() {
        return Catalogs::Read(Default::default());
    }
    let client = match tokio::time::timeout(CATALOG_WAIT, api_client::ApiClient::connect_running())
        .await
    {
        Ok(Ok(client)) => client,
        Ok(Err(_)) | Err(_) => {
            return Catalogs::NotChecked("no running Mjolnir daemon reported the models".into());
        }
    };
    let read = futures::future::join_all(ids.iter().map(|id| async {
        match tokio::time::timeout(CATALOG_WAIT, client.models(id, None, true, false)).await {
            Ok(Ok(choices)) => Ok(choices),
            Ok(Err(error)) => Err(format!("{error:#}")),
            Err(_) => Err(format!(
                "its models were still being discovered after {} seconds",
                CATALOG_WAIT.as_secs()
            )),
        }
    }))
    .await;
    Catalogs::Read(ids.into_iter().zip(read).collect())
}

async fn doctor(args: DoctorArgs) -> Result<()> {
    let mut checks =
        mj_setup::doctor::run_current(mj_setup::doctor::DoctorOptions { smoke: args.smoke });
    // An unreadable configuration is already reported by the checks above.
    if let Ok(config) = mj_core::config::Config::load_from(&mj_core::config::config_path()) {
        let catalogs = doctor_catalogs(&config).await;
        checks.extend(mj_setup::doctor::catalog_checks(&config, &catalogs));
    }
    if let Ok(client) = api_client::ApiClient::connect_running().await {
        match client.profile_login_errors().await {
            Ok(failures) => checks.extend(mj_setup::doctor::login_checks(&failures)),
            Err(error) => checks.push(mj_setup::doctor::DoctorCheck {
                id: "harness.logins".into(),
                title: "Profile login status".into(),
                status: mj_setup::doctor::CheckStatus::Warning,
                detail: format!(
                    "The running daemon did not report profile login status: {error:#}"
                ),
                remediation: None,
            }),
        }
    }
    if let Ok(mut daemon) = daemon::connect_management().await
        && let Ok(status) = daemon.status().await
        && let Ok(identity) = daemon.identity().await
        && matches!(identity.placement, daemon::DaemonPlacement::Host)
        && let Some(worker) = mj_core::daemon_ancestry::worker_ancestor(status.pid)
    {
        checks.push(mj_setup::doctor::DoctorCheck {
            id: "daemon.ancestry".into(),
            title: "Daemon ancestry".into(),
            status: mj_setup::doctor::CheckStatus::Warning,
            detail: mj_core::daemon_ancestry::warning(&worker),
            remediation: None,
        });
    }
    if args.json {
        println!("{}", serde_json::to_string_pretty(&checks)?);
    } else {
        mj_setup::doctor::render_human(&checks, &mut io::stdout())?;
    }
    if mj_setup::doctor::all_ready(&checks) {
        Ok(())
    } else {
        Err(doctor_failure(args.json))
    }
}

fn doctor_failure(json: bool) -> anyhow::Error {
    if json {
        anyhow::anyhow!(
            "Mjolnir has fixable prerequisites; follow the `remediation` of each `fixable` check."
        )
    } else {
        anyhow::anyhow!(
            "Mjolnir has fixable prerequisites; follow the remediation lines under each `fixable` check above."
        )
    }
}

/// The prefix every message uses when it names a session, so notices stay
/// readable without losing which session they are about.
pub(crate) use mj_core::state::short_id;

pub(crate) struct TerminalGuard {
    /// Private so every frame goes through [`TerminalGuard::draw`].
    terminal: Terminal<CrosstermBackend<io::Stdout>>,
    _notice_ownership: daemon::TerminalNoticeOwnership,
    keyboard_enhancement: bool,
    /// The window title last written, so it is only rewritten when it
    /// changes and cleared on exit only if it was ever set.
    title: Option<String>,
}

impl TerminalGuard {
    pub(crate) fn enter() -> Result<Self> {
        let notice_ownership = daemon::TerminalNoticeOwnership::claim();
        enable_raw_mode().context("enable terminal raw mode")?;
        // Restore terminal modes on every error after raw mode is enabled.
        let mut keyboard_pushed = false;
        let result = (|| -> Result<_> {
            // Auto reads this answer whenever it resolves, including after a
            // switch to Auto in Settings, when crossterm owns the input and the
            // terminal can no longer be asked. So the first entry asks, before
            // crossterm reads anything, whatever theme is configured.
            mj_chat::theme::terminal_background_or_probe(terminal_background::query);
            let mut stdout = io::stdout();
            // Legacy terminal input encodes Ctrl+I as the same byte as Tab. Ask
            // capable terminals to report them distinctly so both bindings work.
            let keyboard_enhancement = matches!(
                crossterm::terminal::supports_keyboard_enhancement(),
                Ok(true)
            );
            if keyboard_enhancement {
                execute!(
                    stdout,
                    PushKeyboardEnhancementFlags(
                        KeyboardEnhancementFlags::DISAMBIGUATE_ESCAPE_CODES
                    )
                )
                .context("enable unambiguous terminal key reporting")?;
                keyboard_pushed = true;
            }
            // Capture stays on for every surface: the app owns wheel scrolling
            // because terminal scrollback repaints whole TUI frames and is
            // unusably slow on long sessions, and pane-scoped selection needs the
            // button and drag reports too. Shift+drag still reaches the
            // terminal's own selection.
            execute!(
                stdout,
                EnterAlternateScreen,
                EnableMouseCapture,
                EnableBracketedPaste
            )
            .context("enter alternate screen and enable terminal input modes")?;
            let terminal = Terminal::new(CrosstermBackend::new(stdout))?;
            Ok((terminal, keyboard_enhancement))
        })();
        if result.is_err() {
            if keyboard_pushed
                && let Err(error) = execute!(io::stdout(), PopKeyboardEnhancementFlags)
            {
                tracing::warn!(%error, "could not restore terminal keyboard enhancement flags");
            }
            if let Err(error) = execute!(
                io::stdout(),
                DisableBracketedPaste,
                DisableMouseCapture,
                LeaveAlternateScreen
            ) {
                tracing::warn!(%error, "could not restore terminal screen and input modes");
            }
            if let Err(error) = disable_raw_mode() {
                tracing::warn!(%error, "could not disable terminal raw mode");
            }
            if let Err(error) = execute!(io::stdout(), crossterm::cursor::Show) {
                tracing::warn!(%error, "could not show terminal cursor");
            }
        }
        let (terminal, keyboard_enhancement) = result?;
        Ok(Self {
            terminal,
            _notice_ownership: notice_ownership,
            keyboard_enhancement,
            title: None,
        })
    }

    /// Draws one frame as a synchronized update (DEC mode 2026).
    ///
    /// ratatui writes a frame as many small writes, and only the cells that
    /// changed. Under Windows Terminal with WSL, a frame applied piecemeal
    /// left rows of the composer drawn at column 0 over the Sessions pane, and
    /// since those cells never changed again they stayed there. Inside a
    /// synchronized update the terminal applies the frame as a whole.
    /// Terminals without the mode ignore it.
    pub(crate) fn draw(&mut self, render: impl FnOnce(&mut ratatui::Frame<'_>)) -> Result<()> {
        crossterm::queue!(
            self.terminal.backend_mut(),
            crossterm::terminal::BeginSynchronizedUpdate
        )
        .context("begin a synchronized terminal update")?;
        let drawn = self.terminal.draw(render).map(drop);
        // End the update even when the frame failed, or a supporting terminal
        // keeps showing the old screen until it times the update out.
        let ended = execute!(
            self.terminal.backend_mut(),
            crossterm::terminal::EndSynchronizedUpdate
        );
        drawn.context("draw the terminal frame")?;
        ended.context("end the synchronized terminal update")
    }

    /// Rings the terminal bell. Terminals, multiplexers, and SSH clients
    /// pass BEL through, which is what makes it the one signal that works
    /// everywhere.
    pub(crate) fn ring_bell(&mut self) -> Result<()> {
        execute!(self.terminal.backend_mut(), crossterm::style::Print("\x07"))
            .context("ring the terminal bell")
    }

    /// Sets the terminal window title, writing only when it changed.
    pub(crate) fn set_title(&mut self, title: &str) -> Result<()> {
        if self.title.as_deref() == Some(title) {
            return Ok(());
        }
        execute!(
            self.terminal.backend_mut(),
            crossterm::terminal::SetTitle(title)
        )
        .context("set the terminal title")?;
        self.title = Some(title.to_owned());
        Ok(())
    }

    /// Hands `text` to the terminal's own clipboard with OSC 52.
    ///
    /// This is the path that works over SSH and inside multiplexers, where
    /// the desktop clipboard the process can reach is the wrong machine's.
    pub(crate) fn copy_to_terminal_clipboard(&mut self, text: &str) -> Result<()> {
        execute!(
            self.terminal.backend_mut(),
            CopyToClipboard::to_clipboard_from(text)
        )
        .context("copy selection to the terminal clipboard")
    }
}

impl Drop for TerminalGuard {
    fn drop(&mut self) {
        // A title this process set would otherwise outlive it in the tab.
        if self.title.is_some()
            && let Err(error) = execute!(
                self.terminal.backend_mut(),
                crossterm::terminal::SetTitle("")
            )
        {
            tracing::warn!(%error, "could not clear the terminal title");
        }
        if self.keyboard_enhancement
            && let Err(error) = execute!(self.terminal.backend_mut(), PopKeyboardEnhancementFlags)
        {
            tracing::warn!(%error, "could not restore terminal keyboard enhancement flags");
        }
        if let Err(error) = execute!(
            self.terminal.backend_mut(),
            DisableBracketedPaste,
            DisableMouseCapture,
            LeaveAlternateScreen
        ) {
            tracing::warn!(%error, "could not restore terminal screen and input modes");
        }
        if let Err(error) = disable_raw_mode() {
            tracing::warn!(%error, "could not disable terminal raw mode");
        }
        if let Err(error) = self.terminal.show_cursor() {
            tracing::warn!(%error, "could not show terminal cursor");
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use mj_controller::controller::Controller;
    use mj_core::state::{SessionRecord, SessionState, State};

    // Hard-won: #1659: Move dry-run discarded the inventory's outside-worktree blocker.
    #[test]
    fn golden_move_dry_run_reports_snapshot_blockers() {
        let preflight = mj_core::suspend_consent::SuspendPreflight {
            blockers: vec![mj_core::suspend_consent::SuspendBlocker {
                kind: "unrepresented_git_state".into(),
                paths: vec!["/workspace/outside".into()],
                remedy: "unrepresented worktree /workspace/outside; push or copy out anything wanted, then run `git -C /workspace/clone worktree remove --force /workspace/outside` or move it inside the clone before suspending".into(),
            }],
            keep_dir_entries: vec![mj_core::suspend_consent::KeepDirEntry {
                checkout: Default::default(),
                path: "legacy.txt".into(),
                bytes: 8,
                identity: mj_core::suspend_consent::FileIdentity::new("abc".into()),
            }],
            ..Default::default()
        };
        let output = format_move_dry_run(
            Some(mj_core::state::RoutePreview::DirectOrDaemonStream),
            &[],
            Some(&preflight),
        );
        mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "move-dry-run", &output);
    }

    // Hard-won: 0475c51230: Launch finding C-7 found the refusal say “1 queued command require”; this checks singular and plural counts agree.
    #[test]
    fn queued_command_refusal_agrees_in_number() {
        assert_eq!(
            queued_commands_need_choice(1),
            "1 queued command requires an explicit --queue discard|start with --yes"
        );
        assert_eq!(
            queued_commands_need_choice(2),
            "2 queued commands require an explicit --queue discard|start with --yes"
        );
    }

    #[test]
    fn suspend_fix_blockers_conflicts_with_dry_run() {
        let error =
            Cli::try_parse_from(["mj", "suspend", "--fix-blockers", "--dry-run"]).unwrap_err();
        assert_eq!(error.kind(), clap::error::ErrorKind::ArgumentConflict);
    }

    /// F-16: `--session`, `--json`, and other flags had no description in
    /// `--help`. Every visible argument of every command now says what it is.
    // Hard-won: 820ba5c7eb: Finding F-16 found dozens of visible flags without help text; the recursive command-tree check rejects every undescribed argument.
    #[test]
    fn every_visible_argument_is_described_in_help() {
        fn undescribed(command: &clap::Command, path: &str, missing: &mut Vec<String>) {
            for arg in command.get_arguments() {
                if arg.is_hide_set() || ["help", "version"].contains(&arg.get_id().as_str()) {
                    continue;
                }
                if arg.get_help().is_none() && arg.get_long_help().is_none() {
                    missing.push(format!("{path} --{}", arg.get_id()));
                }
            }
            for subcommand in command.get_subcommands() {
                if subcommand.is_hide_set() {
                    continue;
                }
                undescribed(
                    subcommand,
                    &format!("{path} {}", subcommand.get_name()),
                    missing,
                );
            }
        }
        let mut missing = Vec::new();
        undescribed(
            &<Cli as clap::CommandFactory>::command(),
            "mj",
            &mut missing,
        );
        assert!(missing.is_empty(), "undescribed arguments: {missing:#?}");
    }

    /// R2-5: `mj new --workspace nosuch` said only `unknown workspace
    /// "nosuch"`. It now lists what exists and how to make one, in the shape
    /// the missing-flag refusal uses.
    // Hard-won: f0e899a4bf: Launch finding R2-5 found unknown workspace errors omitted available workspaces and creation guidance; the test checks the repaired refusal text.
    #[test]
    fn an_unknown_workspace_is_refused_with_the_workspaces_and_how_to_make_one() {
        let listed = [("beta".to_owned(), 0), ("alpha".to_owned(), 1)];
        let message = unknown_workspace_message("nosuch", Some(&listed));
        assert_eq!(
            message,
            "unknown workspace \"nosuch\". Workspaces:\n  beta  (0 sessions)\n  alpha  (1 session)\n\
             Create one with `mj workspaces create NAME`."
        );

        let message = unknown_workspace_message("nosuch", Some(&[]));
        assert_eq!(
            message,
            "unknown workspace \"nosuch\"; this instance has none yet\n\
             Create one with `mj workspaces create NAME`."
        );
    }

    /// F-16: `--workspace` was global, so every command's help offered it.
    // Hard-won: 820ba5c7eb: Finding F-16 found `--workspace` exposed globally on commands that ignore it; this checks acceptance only on commands that use it.
    #[test]
    fn workspace_is_offered_only_where_it_selects_something() {
        for argv in [
            vec!["mj", "new", "--workspace", "w", "--project-directory", "/p"],
            vec!["mj", "sessions", "--workspace", "w"],
            vec!["mj", "events", "--workspace", "w"],
            vec!["mj", "resume", "--history", "x", "--workspace", "w"],
            vec!["mj", "import", "codex", "--latest", "--workspace", "w"],
            vec!["mj", "acp", "--workspace", "w"],
            vec!["mj", "--workspace", "w", "new", "--project-directory", "/p"],
            vec!["mj", "--workspace", "w"],
        ] {
            assert!(Cli::try_parse_from(&argv).is_ok(), "{argv:?}");
        }
        for argv in [
            vec!["mj", "prompt", "--session", "s", "hi", "--workspace", "w"],
            vec!["mj", "wait", "--session", "s", "--workspace", "w"],
            vec!["mj", "doctor", "--workspace", "w"],
        ] {
            assert!(Cli::try_parse_from(&argv).is_err(), "{argv:?}");
        }
        let cli = Cli::try_parse_from(["mj", "sessions", "--workspace", "w"]).unwrap();
        let Some(Command::Sessions(args)) = cli.command else {
            panic!("expected the sessions command");
        };
        assert_eq!(args.workspace.or(None).as_deref(), Some("w"));
    }

    /// R2-10: the help said commands other than `mj new` and `mj acp` "need
    /// it when the instance has more than one", but with two workspaces
    /// `mj sessions` without it lists every session.
    // Hard-won: 12dc56b2e8: Launch finding R2-10 found help falsely saying `mj sessions` needs a workspace; the test checks required-command and filter descriptions.
    #[test]
    fn workspace_help_says_which_commands_require_it_and_which_filter() {
        let command = <Cli as clap::CommandFactory>::command();
        let argument = command
            .find_subcommand("sessions")
            .expect("the sessions command")
            .get_arguments()
            .find(|argument| argument.get_id() == "workspace_name")
            .expect("the --workspace option");
        let help = argument
            .get_long_help()
            .or(argument.get_help())
            .expect("the --workspace help")
            .to_string();
        assert!(!help.contains("other commands need it"), "{help}");
        assert!(help.contains("`mj new` and `mj acp` require it"), "{help}");
        assert!(
            help.contains("`mj sessions` and `mj events` show only that workspace"),
            "{help}"
        );
    }

    /// F-16: `mj acp` is documented, so `mj --help` lists it.
    // Hard-won: 820ba5c7eb: Finding F-16 found `mj acp` hidden from `mj --help`; this checks the public command list includes it.
    #[test]
    fn acp_is_listed_in_help() {
        let help = <Cli as clap::CommandFactory>::command()
            .render_help()
            .to_string();
        assert!(help.contains("acp"), "{help}");
    }

    /// F-10: the removed names got clap's generic "unrecognized subcommand".
    // Hard-won: e5db6edb36: Finding F-10 found removed `close` and `cancel-turn` names yielded generic clap errors; the test checks replacement guidance for both spellings and keeps them hidden from help.
    #[test]
    fn a_removed_command_names_its_replacement_whatever_it_was_given() {
        for (argv, replacement) in [
            (
                vec!["mj", "checkpoint", "--session", "s1"],
                "`mj suspend` saves the session",
            ),
            (
                vec!["mj", "close", "--session", "s1"],
                "`mj suspend` and `mj destroy`",
            ),
            (vec!["mj", "close"], "`mj suspend` and `mj destroy`"),
            (
                vec!["mj", "cancel-turn", "--session", "s1"],
                "`mj interrupt-turn`",
            ),
        ] {
            let cli = Cli::try_parse_from(&argv).expect("the old name still parses");
            let notice = replacement_notice(cli.command.as_ref()).expect("a notice");
            assert!(notice.contains(replacement), "{argv:?}: {notice}");
        }
        let help = <Cli as clap::CommandFactory>::command()
            .render_help()
            .to_string();
        assert!(
            !help.contains("cancel-turn")
                && !help
                    .lines()
                    .any(|line| line.trim_start().starts_with("checkpoint ")),
            "the old names stay out of --help"
        );
    }

    /// The human report already prints every fix, so its closing line must
    /// point at them rather than send the user to `--json` for the same text.
    // Hard-won: 36382afd92: Launch finding J-5 found human doctor output printed fixes then pointed users to JSON; the test checks the closing guidance refers to the printed remediations.
    #[test]
    fn human_doctor_failure_points_at_the_printed_fixes() {
        let human = doctor_failure(false).to_string();
        assert!(!human.contains("--json"), "{human}");
        assert!(human.contains("remediation"), "{human}");
        assert!(doctor_failure(true).to_string().contains("remediation"));
    }

    #[test]
    fn failed_archive_removal_retains_session_metadata_for_retry() {
        let directory = tempfile::tempdir().unwrap();
        let archive_path = directory.path().join("checkpoint.hel.zip");
        std::fs::create_dir(&archive_path).unwrap();
        let session_id = "1123456789abcdef0123456789abcdef";
        let mut state = State::default();
        state.sessions.insert(
            session_id.into(),
            SessionRecord {
                published_mirror_at_ms: None,
                lifecycle_generation_pinned: false,
                oracle_choice: None,
                oracle: true,
                notifications_ignored: false,
                project: None,
                target_runtime: None,
                machine_id: None,
                launch_base: None,
                launch_branch: None,
                checkout: None,
                publication: None,
                build_cache: None,
                container_workspace: None,
                subagents: None,
                create_managed_worktree: None,
                workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
                archived: false,
                id: session_id.into(),
                title: "stopped".into(),
                harness_kind: mj_core::config::HarnessKind::Codex,
                last_profile: "codex".into(),
                staged_aws_profile: None,
                bundle_id: "project".into(),
                project_directory: None,
                managed_worktree: None,
                review: None,
                no_project_memory: false,
                no_github_events: false,
                no_github_credentials: false,
                target_template_id: "podman".into(),
                resource_allocation: None,
                additional_mounts: Vec::new(),
                state: SessionState::Stopped,
                target: None,
                native_session_id: Some("native-session".into()),
                acp_session_title: None,
                session_title_override: None,
                created_at: "2026-08-12T00:00:00Z".into(),
                updated_at: "2026-08-12T00:00:00Z".into(),
                viewed_through_event_ordinal: 0,
                draft_input: String::new(),
                last_error: None,
                dismissed_failure: None,
                failure_generation: 0,
                last_checkpoint_error: None,
                checkpoint: Some(Box::new(mj_core::state::CheckpointMetadata {
                    archive_path,
                    sha256: "a".repeat(64),
                    created_at: "2026-08-12T00:00:00Z".into(),
                    event_frontier: 7,
                })),
            },
        );
        let mut controller = Controller {
            config: Config::default(),
            state,
        };

        assert!(
            controller
                .destroy_session_controlled(session_id, &ProcessExecutor)
                .is_err()
        );
        assert!(controller.state.sessions.contains_key(session_id));
    }
}

mod image_commands;
